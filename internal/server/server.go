// Package server is the HTTP surface over Stockfish.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jacokyle01/chessrepeat-tool-call/internal/engine"
)

// Analyzer is the engine capability the handlers expose. The concrete
// implementation is engine.Analyzer; the interface exists so the handlers can
// be tested without Stockfish installed.
type Analyzer interface {
	Analyze(ctx context.Context, req engine.Request) (*engine.Result, error)
	EvaluateMove(ctx context.Context, req engine.Request, move string) (*engine.MoveEval, error)
	Name() string
}

// Server routes requests to the analyzer.
type Server struct {
	analyzer Analyzer
	apiKey   string // empty leaves the service open
	timeout  time.Duration
	log      *slog.Logger
	started  time.Time
}

func New(a Analyzer, apiKey string, timeout time.Duration, log *slog.Logger) *Server {
	return &Server{analyzer: a, apiKey: apiKey, timeout: timeout, log: log, started: time.Now()}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.Handle("GET /tools", s.auth(http.HandlerFunc(s.handleTools)))
	mux.Handle("POST /call", s.auth(http.HandlerFunc(s.handleCall)))
	mux.Handle("POST /analyze", s.auth(http.HandlerFunc(s.handleAnalyze)))
	mux.Handle("POST /evaluate-move", s.auth(http.HandlerFunc(s.handleEvaluateMove)))
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"engine":    s.analyzer.Name(),
		"uptime_s":  int(time.Since(s.started).Seconds()),
		"tool_call": true,
	})
}

func (s *Server) handleTools(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"tools": Tools()})
}

// analyzeRequest is engine.Request plus the field evaluate_move needs, so both
// endpoints and both tools accept exactly the same JSON shape.
type analyzeRequest struct {
	engine.Request
	Move string `json:"move,omitempty"`
}

func (s *Server) handleAnalyze(w http.ResponseWriter, r *http.Request) {
	var req analyzeRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	res, err := s.analyzer.Analyze(ctx, req.Request)
	if err != nil {
		s.writeEngineError(w, "analyze", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleEvaluateMove(w http.ResponseWriter, r *http.Request) {
	var req analyzeRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Move == "" {
		writeError(w, http.StatusBadRequest, `"move" is required`)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	res, err := s.analyzer.EvaluateMove(ctx, req.Request, req.Move)
	if err != nil {
		s.writeEngineError(w, "evaluate_move", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// callRequest is one tool call from a model. Arguments arrive as the JSON
// string the model emitted; an object is accepted too, so a human can curl the
// endpoint without escaping quotes.
type callRequest struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// callResponse mirrors what goes back into the conversation as the tool
// message. Content is always JSON text, including for failures: a model that
// sent a bad FEN can read the error and retry, which it cannot do with an HTTP
// status code.
type callResponse struct {
	Name    string `json:"name"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

func (s *Server) handleCall(w http.ResponseWriter, r *http.Request) {
	var call callRequest
	if err := decodeJSON(r, &call); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	args := call.Arguments
	// A tool call carries its arguments as a JSON string; unwrap one level when
	// that is what arrived.
	if len(args) > 0 && args[0] == '"' {
		var s string
		if err := json.Unmarshal(args, &s); err != nil {
			s = ""
		}
		args = json.RawMessage(s)
	}
	if len(strings.TrimSpace(string(args))) == 0 {
		args = json.RawMessage("{}")
	}

	var req analyzeRequest
	if err := json.Unmarshal(args, &req); err != nil {
		writeJSON(w, http.StatusOK, toolError(call.Name, "arguments are not valid JSON: "+err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()

	var (
		result any
		err    error
	)
	switch call.Name {
	case ToolAnalyzePosition:
		result, err = s.analyzer.Analyze(ctx, req.Request)
	case ToolEvaluateMove:
		if req.Move == "" {
			writeJSON(w, http.StatusOK, toolError(call.Name, `"move" is required`))
			return
		}
		result, err = s.analyzer.EvaluateMove(ctx, req.Request, req.Move)
	default:
		writeJSON(w, http.StatusOK, toolError(call.Name, "unknown tool; call GET /tools for the available ones"))
		return
	}

	switch {
	case err == nil:
	case isCallerError(err):
		// The model's fault (illegal move, malformed FEN): hand the message
		// back so it can correct itself on the next turn.
		writeJSON(w, http.StatusOK, toolError(call.Name, err.Error()))
		return
	default:
		s.log.Error("tool call failed", "tool", call.Name, "error", err)
		writeError(w, http.StatusBadGateway, "engine unavailable")
		return
	}

	content, err := json.Marshal(result)
	if err != nil {
		s.log.Error("encode tool result", "tool", call.Name, "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, callResponse{Name: call.Name, Content: string(content)})
}

func toolError(name, msg string) callResponse {
	content, _ := json.Marshal(map[string]string{"error": msg})
	return callResponse{Name: name, Content: string(content), IsError: true}
}

// writeEngineError distinguishes a bad request from a broken engine. Only the
// caller's own mistakes carry a message back; anything else could leak process
// or path detail, and is worth a log line instead.
func (s *Server) writeEngineError(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "search timed out")
	case isCallerError(err):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.log.Error(op+" failed", "error", err)
		writeError(w, http.StatusBadGateway, "engine unavailable")
	}
}

// isCallerError reports whether err came from the position the caller gave us
// rather than from the engine. The analyzer produces these from parsing, so
// matching on the message is enough and avoids an error type per case.
func isCallerError(err error) bool {
	msg := err.Error()
	for _, s := range []string{"invalid FEN", "is not a legal move", "no move given", "no move to evaluate"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.apiKey == "" {
			next.ServeHTTP(w, r)
			return
		}
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.TrimSpace(key) != s.apiKey {
			writeError(w, http.StatusUnauthorized, "invalid or missing API key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON body: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
