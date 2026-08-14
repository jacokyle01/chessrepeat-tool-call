package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jacokyle01/chessrepeat-tool-call/internal/engine"
)

// fakeAnalyzer stands in for Stockfish: it records what it was asked and
// returns whatever the test set up.
type fakeAnalyzer struct {
	gotReq  engine.Request
	gotMove string
	result  *engine.Result
	eval    *engine.MoveEval
	err     error
}

func (f *fakeAnalyzer) Analyze(_ context.Context, req engine.Request) (*engine.Result, error) {
	f.gotReq = req
	if f.err != nil {
		return nil, f.err
	}
	if f.result != nil {
		return f.result, nil
	}
	return &engine.Result{FEN: req.FEN, Depth: 18, Lines: []engine.Line{{Rank: 1, Move: "Bc4", Score: "+0.34"}}}, nil
}

func (f *fakeAnalyzer) EvaluateMove(_ context.Context, req engine.Request, move string) (*engine.MoveEval, error) {
	f.gotReq, f.gotMove = req, move
	if f.err != nil {
		return nil, f.err
	}
	if f.eval != nil {
		return f.eval, nil
	}
	return &engine.MoveEval{Move: move, BestMove: "Nf6", Verdict: "mistake"}, nil
}

func (f *fakeAnalyzer) Name() string { return "FakeFish 1.0" }

func testServer(t *testing.T, f *fakeAnalyzer, apiKey string) http.Handler {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(f, apiKey, 5*time.Second, log).Handler()
}

func do(t *testing.T, h http.Handler, method, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthNeedsNoKey(t *testing.T) {
	h := testServer(t, &fakeAnalyzer{}, "secret")
	rec := do(t, h, "GET", "/healthz", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "FakeFish") {
		t.Errorf("health should report the engine: %s", rec.Body.String())
	}
}

func TestAuth(t *testing.T) {
	h := testServer(t, &fakeAnalyzer{}, "secret")
	if rec := do(t, h, "POST", "/analyze", `{}`, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key: status = %d, want 401", rec.Code)
	}
	if rec := do(t, h, "POST", "/analyze", `{}`, "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong key: status = %d, want 401", rec.Code)
	}
	if rec := do(t, h, "POST", "/analyze", `{}`, "secret"); rec.Code != http.StatusOK {
		t.Errorf("right key: status = %d, want 200", rec.Code)
	}

	// No key configured leaves the service open, which is how it runs behind
	// the LLM on a private network.
	open := testServer(t, &fakeAnalyzer{}, "")
	if rec := do(t, open, "POST", "/analyze", `{}`, ""); rec.Code != http.StatusOK {
		t.Errorf("open server: status = %d, want 200", rec.Code)
	}
}

func TestToolsAreOpenAIShaped(t *testing.T) {
	h := testServer(t, &fakeAnalyzer{}, "")
	rec := do(t, h, "GET", "/tools", "", "")

	var body struct{ Tools []Tool }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Tools) != 2 {
		t.Fatalf("got %d tools, want 2", len(body.Tools))
	}
	names := map[string]bool{}
	for _, tool := range body.Tools {
		if tool.Type != "function" {
			t.Errorf("%s: type = %q", tool.Function.Name, tool.Type)
		}
		if tool.Function.Description == "" || tool.Function.Parameters == nil {
			t.Errorf("%s: incomplete definition", tool.Function.Name)
		}
		names[tool.Function.Name] = true
	}
	if !names[ToolAnalyzePosition] || !names[ToolEvaluateMove] {
		t.Errorf("missing tools: %v", names)
	}
}

func TestAnalyzeEndpoint(t *testing.T) {
	f := &fakeAnalyzer{}
	h := testServer(t, f, "")
	rec := do(t, h, "POST", "/analyze", `{"fen":"8/8/8/8/8/8/8/8 w - - 0 1","depth":22,"multipv":3}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if f.gotReq.Depth != 22 || f.gotReq.MultiPV != 3 || f.gotReq.FEN == "" {
		t.Errorf("request reached the engine as %+v", f.gotReq)
	}
	if rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("content type = %q", rec.Header().Get("Content-Type"))
	}
}

func TestEvaluateMoveRequiresAMove(t *testing.T) {
	h := testServer(t, &fakeAnalyzer{}, "")
	rec := do(t, h, "POST", "/evaluate-move", `{"fen":"8/8/8/8/8/8/8/8 w - - 0 1"}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestErrorsAreClassified(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		// The caller can fix these, so the message goes back.
		{"bad fen", errors.New("invalid FEN: must have 6 sections"), http.StatusBadRequest},
		{"illegal move", errors.New(`"Qh8" is not a legal move here`), http.StatusBadRequest},
		{"timeout", context.DeadlineExceeded, http.StatusGatewayTimeout},
		// Engine trouble must not leak process or path detail.
		{"engine died", errors.New("write \"go depth 18\": broken pipe: /usr/games/stockfish"), http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := testServer(t, &fakeAnalyzer{err: tt.err}, "")
			rec := do(t, h, "POST", "/analyze", `{}`, "")
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
			if tt.want == http.StatusBadGateway && strings.Contains(rec.Body.String(), "stockfish") {
				t.Errorf("engine detail leaked: %s", rec.Body)
			}
		})
	}
}

func TestCallUnwrapsArguments(t *testing.T) {
	// A model emits arguments as a JSON string; a human curling the endpoint
	// writes an object. Both must work.
	for _, args := range []string{
		`"{\"fen\":\"8/8/8/8/8/8/8/8 w - - 0 1\",\"depth\":20}"`,
		`{"fen":"8/8/8/8/8/8/8/8 w - - 0 1","depth":20}`,
	} {
		f := &fakeAnalyzer{}
		h := testServer(t, f, "")
		rec := do(t, h, "POST", "/call", `{"name":"analyze_position","arguments":`+args+`}`, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
		if f.gotReq.Depth != 20 {
			t.Errorf("arguments %s did not reach the engine: %+v", args, f.gotReq)
		}

		var res callResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Errorf("unexpected tool error: %s", res.Content)
		}
		// Content must be JSON text, ready to drop into a tool message.
		var parsed engine.Result
		if err := json.Unmarshal([]byte(res.Content), &parsed); err != nil {
			t.Fatalf("content is not JSON: %v", err)
		}
		if len(parsed.Lines) != 1 || parsed.Lines[0].Move != "Bc4" {
			t.Errorf("content = %s", res.Content)
		}
	}
}

func TestCallMissingArguments(t *testing.T) {
	f := &fakeAnalyzer{}
	h := testServer(t, f, "")
	// A model that wants the starting position may send nothing at all.
	rec := do(t, h, "POST", "/call", `{"name":"analyze_position"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if f.gotReq.FEN != "" {
		t.Errorf("fen = %q, want empty", f.gotReq.FEN)
	}
}

func TestCallReturnsModelFixableErrorsAsContent(t *testing.T) {
	tests := []struct {
		name string
		body string
		f    *fakeAnalyzer
		want string
	}{{
		name: "unknown tool",
		body: `{"name":"do_the_thing","arguments":{}}`,
		f:    &fakeAnalyzer{},
		want: "unknown tool",
	}, {
		name: "missing move",
		body: `{"name":"evaluate_move","arguments":{}}`,
		f:    &fakeAnalyzer{},
		want: "required",
	}, {
		name: "unparseable arguments",
		body: `{"name":"analyze_position","arguments":"{not json"}`,
		f:    &fakeAnalyzer{},
		want: "not valid JSON",
	}, {
		name: "illegal move",
		body: `{"name":"evaluate_move","arguments":{"move":"Qh8"}}`,
		f:    &fakeAnalyzer{err: errors.New(`"Qh8" is not a legal move here`)},
		want: "not a legal move",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := testServer(t, tt.f, "")
			rec := do(t, h, "POST", "/call", tt.body, "")
			// 200 with the problem described in content: the model reads it on
			// the next turn and can correct itself. An HTTP error could not be
			// fed back into the conversation.
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
			}
			var res callResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if !res.IsError {
				t.Errorf("is_error = false, want true: %s", res.Content)
			}
			if !strings.Contains(res.Content, tt.want) {
				t.Errorf("content = %s, want it to mention %q", res.Content, tt.want)
			}
		})
	}
}

func TestCallEngineFailureIsNotModelVisible(t *testing.T) {
	// An engine that is down is not something the model can retry its way out
	// of, so it must surface as an HTTP failure to the caller instead.
	h := testServer(t, &fakeAnalyzer{err: errors.New("engine exited")}, "")
	rec := do(t, h, "POST", "/call", `{"name":"analyze_position","arguments":{}}`, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

func TestBadJSONBody(t *testing.T) {
	h := testServer(t, &fakeAnalyzer{}, "")
	for _, path := range []string{"/analyze", "/evaluate-move", "/call"} {
		if rec := do(t, h, "POST", path, `{`, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, rec.Code)
		}
	}
}
