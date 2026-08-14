package engine

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/notnil/chess"
)

func TestParseInfo(t *testing.T) {
	tests := []struct {
		name string
		line string
		want rawLine
		ok   bool
	}{{
		name: "centipawn line",
		line: "info depth 20 seldepth 27 multipv 2 score cp -34 nodes 12345 pv f1c4 f8c5 c2c3",
		want: rawLine{multipv: 2, depth: 20, cp: -34, pv: []string{"f1c4", "f8c5", "c2c3"}},
		ok:   true,
	}, {
		name: "mate line",
		line: "info depth 12 multipv 1 score mate 3 pv a1a8 g8h7 a8h8",
		want: rawLine{multipv: 1, depth: 12, mate: 3, isMate: true, pv: []string{"a1a8", "g8h7", "a8h8"}},
		ok:   true,
	}, {
		name: "multipv defaults to one",
		line: "info depth 5 score cp 10 pv e2e4",
		want: rawLine{multipv: 1, depth: 5, cp: 10, pv: []string{"e2e4"}},
		ok:   true,
	}, {
		// An aspiration window that has not resolved yet reports a bound
		// rather than a score; using it would show a wrong evaluation.
		name: "bounded score rejected",
		line: "info depth 20 multipv 1 score cp 34 upperbound pv f1c4",
		ok:   false,
	}, {
		name: "no pv rejected",
		line: "info depth 20 currmove f1c4 currmovenumber 1",
		ok:   false,
	}, {
		name: "info string rejected",
		line: "info string NNUE evaluation using nn-ad9b42354671.nnue enabled",
		ok:   false,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseInfo(tt.line)
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}
			if !ok {
				return
			}
			if got.multipv != tt.want.multipv || got.depth != tt.want.depth ||
				got.cp != tt.want.cp || got.mate != tt.want.mate || got.isMate != tt.want.isMate ||
				strings.Join(got.pv, " ") != strings.Join(tt.want.pv, " ") {
				t.Errorf("parseInfo() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestScoresAreWhitePOV(t *testing.T) {
	// Stockfish scores from the moving side's point of view, so an identical
	// line means opposite things depending on whose turn it is.
	if got := whitePOV(chess.Black, 34); got != -34 {
		t.Errorf("black +34 = %d, want -34", got)
	}
	if got := whitePOV(chess.White, 34); got != 34 {
		t.Errorf("white +34 = %d, want 34", got)
	}
	if got := formatCP(-125); got != "-1.25" {
		t.Errorf("formatCP(-125) = %q, want %q", got, "-1.25")
	}
	if got := formatMate(chess.Black, 3); got != "mate in 3 for black" {
		t.Errorf("black mating = %q", got)
	}
	if got := formatMate(chess.Black, -3); got != "mate in 3 for white" {
		t.Errorf("black getting mated = %q", got)
	}
}

func TestLossCP(t *testing.T) {
	cp := func(n int) *int { return &n }
	tests := []struct {
		name     string
		mover    chess.Color
		best     Line
		cand     MoveEval
		wantLoss int
		verdict  string
	}{{
		name:     "white gives up material",
		mover:    chess.White,
		best:     Line{CP: cp(50)},
		cand:     MoveEval{CP: cp(-150)},
		wantLoss: 200,
		verdict:  "blunder",
	}, {
		// White-POV scores mean a black mistake is a score going up, not down.
		name:     "black gives up material",
		mover:    chess.Black,
		best:     Line{CP: cp(-50)},
		cand:     MoveEval{CP: cp(20)},
		wantLoss: 70,
		verdict:  "inaccuracy",
	}, {
		name:     "missing a mate",
		mover:    chess.White,
		best:     Line{Mate: cp(2)},
		cand:     MoveEval{CP: cp(400)},
		wantLoss: mateCP - 200 - 400,
		verdict:  "blunder",
	}, {
		name:     "faster mate preferred but not a real loss",
		mover:    chess.White,
		best:     Line{Mate: cp(2)},
		cand:     MoveEval{Mate: cp(2)},
		wantLoss: 0,
		verdict:  "as good as the best move",
	}, {
		// Searching the child position can score a move a shade above the
		// parent search's best; that is search noise, not a better move.
		name:     "negative loss clamped",
		mover:    chess.White,
		best:     Line{CP: cp(30)},
		cand:     MoveEval{CP: cp(35)},
		wantLoss: 0,
		verdict:  "as good as the best move",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := lossCP(tt.mover, tt.best, &tt.cand)
			if got == nil {
				t.Fatal("lossCP() = nil")
			}
			if *got != tt.wantLoss {
				t.Errorf("loss = %d, want %d", *got, tt.wantLoss)
			}
			if v := verdict(*got); v != tt.verdict {
				t.Errorf("verdict = %q, want %q", v, tt.verdict)
			}
		})
	}

	if lossCP(chess.White, Line{}, &MoveEval{CP: cp(10)}) != nil {
		t.Error("loss against an unscored best move should be nil")
	}
}

func TestParseFEN(t *testing.T) {
	// Four- and five-field FENs turn up in engine output and puzzle files.
	for _, fen := range []string{
		"rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq -",
		"rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0",
		StartFEN,
	} {
		if _, err := parseFEN(fen); err != nil {
			t.Errorf("parseFEN(%q) = %v", fen, err)
		}
	}
	if _, err := parseFEN("not a fen"); err == nil {
		t.Error("parseFEN accepted nonsense")
	}
}

func TestDecodeMoveAcceptsBothNotations(t *testing.T) {
	pos, err := parseFEN(StartFEN)
	if err != nil {
		t.Fatal(err)
	}
	for _, mv := range []string{"g1f3", "Nf3"} {
		m, err := decodeMove(pos, mv)
		if err != nil {
			t.Fatalf("decodeMove(%q) = %v", mv, err)
		}
		if got := (chess.UCINotation{}).Encode(pos, m); got != "g1f3" {
			t.Errorf("decodeMove(%q) = %q, want g1f3", mv, got)
		}
	}
	if _, err := decodeMove(pos, "Qh8"); err == nil {
		t.Error("decodeMove accepted an illegal move")
	}
}

func TestPositionNormalizesMovesToUCI(t *testing.T) {
	// Stockfish only understands UCI in a "position ... moves" list; passing
	// SAN through silently leaves it analyzing the wrong position.
	a := &Analyzer{}
	fen, moves, pos, err := a.position("", []string{"e4", "e5", "Nf3"})
	if err != nil {
		t.Fatal(err)
	}
	if fen != StartFEN {
		t.Errorf("fen = %q, want the starting position", fen)
	}
	if got := strings.Join(moves, " "); got != "e2e4 e7e5 g1f3" {
		t.Errorf("moves = %q, want %q", got, "e2e4 e7e5 g1f3")
	}
	if pos.Turn() != chess.Black {
		t.Errorf("turn = %v, want black", pos.Turn())
	}
}

func TestTerminalPositions(t *testing.T) {
	mate, err := parseFEN("rnb1kbnr/pppp1ppp/8/4p3/6Pq/5P2/PPPPP2P/RNBQKBNR w KQkq - 1 3")
	if err != nil {
		t.Fatal(err)
	}
	if got := terminal(mate); got != "checkmate" {
		t.Errorf("terminal() = %q, want checkmate", got)
	}
	start, err := parseFEN(StartFEN)
	if err != nil {
		t.Fatal(err)
	}
	if got := terminal(start); got != "" {
		t.Errorf("terminal(start) = %q, want empty", got)
	}
}

// --- integration: needs a real Stockfish -------------------------------------

func testAnalyzer(t *testing.T) *Analyzer {
	t.Helper()
	path, err := exec.LookPath("stockfish")
	if err != nil {
		// Debian and Ubuntu install it outside a non-login shell's PATH.
		if _, statErr := os.Stat("/usr/games/stockfish"); statErr != nil {
			t.Skip("stockfish not installed")
		}
		path = "/usr/games/stockfish"
	}
	a, err := New(Options{Path: path, Instances: 1, DefaultDepth: 10, SearchTimeout: 20 * time.Second})
	if err != nil {
		t.Fatalf("start engine: %v", err)
	}
	t.Cleanup(a.Close)
	return a
}

func TestAnalyzeIntegration(t *testing.T) {
	a := testAnalyzer(t)
	if !strings.Contains(strings.ToLower(a.Name()), "stockfish") {
		t.Errorf("engine name = %q", a.Name())
	}

	res, err := a.Analyze(context.Background(), Request{Moves: []string{"e4", "e5", "Nf3"}, Depth: 10, MultiPV: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Lines) != 3 {
		t.Fatalf("got %d lines, want 3", len(res.Lines))
	}
	if res.SideToMove != "black" {
		t.Errorf("side_to_move = %q, want black", res.SideToMove)
	}
	for i, l := range res.Lines {
		if l.Rank != i+1 {
			t.Errorf("line %d has rank %d", i, l.Rank)
		}
		if l.Move == "" || l.PV == "" || l.Score == "" {
			t.Errorf("line %d is incomplete: %+v", i, l)
		}
		// SAN, not UCI: "Nc6" rather than "b8c6".
		if l.Move != strings.Fields(l.PV)[0] {
			t.Errorf("line %d move %q does not start its pv %q", i, l.Move, l.PV)
		}
		if l.CP == nil && l.Mate == nil {
			t.Errorf("line %d has no score", i)
		}
	}

	// Mate in one for White, so the top line must be a mate score.
	res, err = a.Analyze(context.Background(), Request{FEN: "6k1/5ppp/8/8/8/8/5PPP/R5K1 w - - 0 1", Depth: 12})
	if err != nil {
		t.Fatal(err)
	}
	if res.Lines[0].Mate == nil || *res.Lines[0].Mate != 1 {
		t.Errorf("expected mate in 1, got %+v", res.Lines[0])
	}
	// SAN carries the check and mate marks, which is what a coach would write.
	if res.Lines[0].Move != "Ra8#" {
		t.Errorf("best move = %q, want Ra8#", res.Lines[0].Move)
	}
}

func TestAnalyzeRejectsBadInput(t *testing.T) {
	a := testAnalyzer(t)
	if _, err := a.Analyze(context.Background(), Request{FEN: "garbage"}); err == nil {
		t.Error("accepted a malformed FEN")
	}
	if _, err := a.Analyze(context.Background(), Request{Moves: []string{"e4", "e4"}}); err == nil {
		t.Error("accepted an illegal move list")
	}

	// A finished game has nothing to search; that is a status, not an error.
	res, err := a.Analyze(context.Background(), Request{FEN: "rnb1kbnr/pppp1ppp/8/4p3/6Pq/5P2/PPPPP2P/RNBQKBNR w KQkq - 1 3"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "checkmate" || len(res.Lines) != 0 {
		t.Errorf("got %+v, want checkmate with no lines", res)
	}
}

func TestEvaluateMoveIntegration(t *testing.T) {
	a := testAnalyzer(t)
	// Black has just been offered the Italian; Nd4 walks into a worse game.
	const fen = "r1bqkbnr/pppp1ppp/2n5/4p3/2B1P3/5N2/PPPP1PPP/RNBQK2R b KQkq - 3 3"

	eval, err := a.EvaluateMove(context.Background(), Request{FEN: fen, Depth: 12}, "Nd4")
	if err != nil {
		t.Fatal(err)
	}
	if eval.Move != "Nd4" || eval.UCI != "c6d4" {
		t.Errorf("move = %q/%q", eval.Move, eval.UCI)
	}
	if eval.BestMove == "Nd4" {
		t.Skip("engine considers Nd4 best at this depth; nothing to compare")
	}
	if eval.LossCP == nil || *eval.LossCP <= 0 {
		t.Errorf("loss_cp = %v, want a positive loss", eval.LossCP)
	}
	if eval.Verdict == "" || eval.Verdict == "best move" {
		t.Errorf("verdict = %q", eval.Verdict)
	}
	if !strings.HasPrefix(eval.PV, "Nd4") {
		t.Errorf("pv = %q, want it to start with the move played", eval.PV)
	}

	// The engine's own choice must come back as the best move, with no loss.
	eval, err = a.EvaluateMove(context.Background(), Request{FEN: fen, Depth: 12}, eval.BestMove)
	if err != nil {
		t.Fatal(err)
	}
	if eval.LossCP == nil || *eval.LossCP != 0 || eval.Verdict != "best move" {
		t.Errorf("best move evaluated as %+v", eval)
	}
}

func TestSearchCancellationLeavesEngineUsable(t *testing.T) {
	a := testAnalyzer(t)
	// One instance, so the next search reuses this exact process: if the
	// aborted search's output were left in the pipe, it would be read as this
	// position's analysis.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := a.Analyze(ctx, Request{Depth: 30}); err == nil {
		t.Fatal("expected the cancelled search to fail")
	}

	res, err := a.Analyze(context.Background(), Request{FEN: "6k1/5ppp/8/8/8/8/5PPP/R5K1 w - - 0 1", Depth: 12})
	if err != nil {
		t.Fatalf("engine unusable after cancellation: %v", err)
	}
	if res.Lines[0].Mate == nil {
		t.Errorf("stale output leaked into the next search: %+v", res.Lines[0])
	}
}
