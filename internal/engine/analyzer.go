package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/notnil/chess"
)

// StartFEN is the standard starting position, used when a caller omits the FEN.
const StartFEN = "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1"

// mateCP is the centipawn value a forced mate stands in for when comparing two
// scores. Sitting far above any material evaluation keeps "mate in 12" ranked
// ahead of "+9.0", and subtracting the distance keeps a faster mate ahead of a
// slower one.
const mateCP = 100000

// Options configures the Stockfish pool.
type Options struct {
	Path      string // stockfish binary, looked up on PATH if not absolute
	Instances int    // concurrent searches; each is a separate process
	Threads   int    // threads per process
	HashMB    int    // transposition table per process

	DefaultDepth  int           // depth when the caller does not ask for one
	MaxDepth      int           // clamp, so one request cannot occupy a process
	MaxMultiPV    int           // clamp on candidate lines
	SearchTimeout time.Duration // hard cap on a single search
}

func (o *Options) setDefaults() {
	if o.Path == "" {
		o.Path = "stockfish"
	}
	if o.Instances < 1 {
		o.Instances = 2
	}
	if o.Threads < 1 {
		o.Threads = 1
	}
	if o.HashMB < 1 {
		o.HashMB = 128
	}
	if o.DefaultDepth < 1 {
		o.DefaultDepth = 18
	}
	if o.MaxDepth < 1 {
		o.MaxDepth = 30
	}
	if o.MaxMultiPV < 1 {
		o.MaxMultiPV = 5
	}
	if o.SearchTimeout <= 0 {
		o.SearchTimeout = 30 * time.Second
	}
}

// Analyzer answers analysis requests from a pool of Stockfish processes.
type Analyzer struct {
	opts Options
	pool *pool
	name string
}

// New starts the pool. Every process is up and through its UCI handshake
// before New returns, so a bad binary path fails at startup, not on the first
// request.
func New(opts Options) (*Analyzer, error) {
	opts.setDefaults()
	pl, name, err := newPool(opts.Path, opts.Instances, opts.Threads, opts.HashMB)
	if err != nil {
		return nil, err
	}
	return &Analyzer{opts: opts, pool: pl, name: name}, nil
}

// Name is the engine's self-reported identity, e.g. "Stockfish 16.1".
func (a *Analyzer) Name() string { return a.name }

// Close shuts down every process.
func (a *Analyzer) Close() { a.pool.close() }

// Request is one analysis request. FEN may be empty for the starting position;
// Moves are played from it and may be UCI or SAN.
type Request struct {
	FEN     string   `json:"fen"`
	Moves   []string `json:"moves,omitempty"`
	Depth   int      `json:"depth,omitempty"`
	MultiPV int      `json:"multipv,omitempty"`
}

// Line is one candidate move with the engine's verdict on it.
type Line struct {
	Rank  int    `json:"rank"`
	Move  string `json:"move"` // SAN
	UCI   string `json:"uci"`
	Score string `json:"score"` // human-readable, White's point of view
	CP    *int   `json:"cp,omitempty"`
	Mate  *int   `json:"mate,omitempty"`
	PV    string `json:"pv"` // continuation in SAN, space separated
}

// Result is the analysis of one position.
type Result struct {
	FEN        string `json:"fen"`
	SideToMove string `json:"side_to_move"`
	Engine     string `json:"engine"`
	Depth      int    `json:"depth"`
	Status     string `json:"status,omitempty"` // set when the game is already over
	Lines      []Line `json:"lines"`
}

// MoveEval is the engine's verdict on one specific move, against the best move
// available in the same position.
type MoveEval struct {
	FEN        string `json:"fen"`
	SideToMove string `json:"side_to_move"`
	Engine     string `json:"engine"`
	Depth      int    `json:"depth"`

	Move  string `json:"move"` // SAN, as played
	UCI   string `json:"uci"`
	Score string `json:"score"` // after the move, White's point of view
	CP    *int   `json:"cp,omitempty"`
	Mate  *int   `json:"mate,omitempty"`
	PV    string `json:"pv"` // the move and the engine's continuation, SAN

	BestMove  string `json:"best_move"`
	BestScore string `json:"best_score"`
	BestPV    string `json:"best_pv"`

	LossCP  *int   `json:"loss_cp,omitempty"` // centipawns given up versus best
	Verdict string `json:"verdict"`
}

// Analyze searches the position and returns up to MultiPV candidate moves,
// best first.
func (a *Analyzer) Analyze(ctx context.Context, req Request) (*Result, error) {
	fen, moves, pos, err := a.position(req.FEN, req.Moves)
	if err != nil {
		return nil, err
	}

	res := &Result{
		FEN:        pos.String(),
		SideToMove: strings.ToLower(pos.Turn().Name()),
		Engine:     a.name,
		Depth:      a.clampDepth(req.Depth),
		Lines:      []Line{},
	}
	if status := terminal(pos); status != "" {
		// Stockfish would answer "bestmove (none)"; say why instead.
		res.Status = status
		res.Depth = 0
		return res, nil
	}

	multipv := req.MultiPV
	if multipv < 1 {
		multipv = 1
	}
	if multipv > a.opts.MaxMultiPV {
		multipv = a.opts.MaxMultiPV
	}

	raw, err := a.search(ctx, fen, moves, res.Depth, multipv)
	if err != nil {
		return nil, err
	}
	res.Depth = 0
	for _, l := range raw {
		line, ok := a.toLine(pos, l)
		if !ok {
			continue
		}
		res.Lines = append(res.Lines, line)
		if l.depth > res.Depth {
			res.Depth = l.depth
		}
	}
	if len(res.Lines) == 0 {
		return nil, errors.New("engine returned no usable lines")
	}
	return res, nil
}

// EvaluateMove scores one candidate move and reports how much it gives up
// against the engine's choice.
func (a *Analyzer) EvaluateMove(ctx context.Context, req Request, move string) (*MoveEval, error) {
	fen, moves, pos, err := a.position(req.FEN, req.Moves)
	if err != nil {
		return nil, err
	}
	if status := terminal(pos); status != "" {
		return nil, fmt.Errorf("no move to evaluate: position is %s", status)
	}
	m, err := decodeMove(pos, move)
	if err != nil {
		return nil, err
	}
	depth := a.clampDepth(req.Depth)

	// The best move in the position, which is also the yardstick for the
	// candidate. MultiPV 1 is enough: the candidate is scored on its own below.
	raw, err := a.search(ctx, fen, moves, depth, 1)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("engine returned no usable lines")
	}
	best, ok := a.toLine(pos, raw[0])
	if !ok {
		return nil, errors.New("engine returned an unplayable best move")
	}

	mover := pos.Turn()
	eval := &MoveEval{
		FEN:        pos.String(),
		SideToMove: strings.ToLower(mover.Name()),
		Engine:     a.name,
		Depth:      raw[0].depth,
		Move:       chess.AlgebraicNotation{}.Encode(pos, m),
		UCI:        chess.UCINotation{}.Encode(pos, m),
		BestMove:   best.Move,
		BestScore:  best.Score,
		BestPV:     best.PV,
	}

	if eval.UCI == best.UCI {
		eval.Score, eval.CP, eval.Mate, eval.PV = best.Score, best.CP, best.Mate, best.PV
		zero := 0
		eval.LossCP = &zero
		eval.Verdict = "best move"
		return eval, nil
	}

	// Score the candidate by searching the position it leads to. The child
	// score is already White's point of view, so it compares directly.
	after := pos.Update(m)
	childRaw, err := a.search(ctx, fen, append(moves, eval.UCI), depth, 1)
	if err != nil {
		return nil, err
	}
	switch {
	case len(childRaw) > 0:
		child, childOK := a.toLine(after, childRaw[0])
		eval.Score, eval.CP, eval.Mate = child.Score, child.CP, child.Mate
		if childOK {
			eval.PV = strings.TrimSpace(eval.Move + " " + child.PV)
		} else {
			eval.PV = eval.Move
		}
		if childRaw[0].depth < eval.Depth {
			eval.Depth = childRaw[0].depth
		}
	case terminal(after) != "":
		// The move ends the game, so there is nothing to search.
		eval.PV = eval.Move
		if terminal(after) == "checkmate" {
			mate := 0
			eval.Mate, eval.Score = &mate, "checkmate: "+strings.ToLower(mover.Name())+" wins"
		} else {
			cp := 0
			eval.CP, eval.Score = &cp, formatCP(0)
		}
	default:
		return nil, errors.New("engine returned no usable lines for the candidate move")
	}

	if loss := lossCP(mover, best, eval); loss != nil {
		eval.LossCP = loss
		eval.Verdict = verdict(*loss)
	}
	return eval, nil
}

// search acquires a process, runs one bounded search, and returns it.
func (a *Analyzer) search(ctx context.Context, fen string, moves []string, depth, multipv int) ([]rawLine, error) {
	p, err := a.pool.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer a.pool.release(p)

	ctx, cancel := context.WithTimeout(ctx, a.opts.SearchTimeout)
	defer cancel()
	return p.search(ctx, fen, moves, depth, 0, multipv)
}

func (a *Analyzer) clampDepth(depth int) int {
	if depth < 1 {
		return a.opts.DefaultDepth
	}
	if depth > a.opts.MaxDepth {
		return a.opts.MaxDepth
	}
	return depth
}

// position validates the FEN and plays the caller's moves onto it. It returns
// the FEN and the moves rewritten as UCI — the engine is given the whole
// sequence rather than the resulting FEN so that it can see repetitions — plus
// the position those moves reach.
func (a *Analyzer) position(fen string, moves []string) (string, []string, *chess.Position, error) {
	if strings.TrimSpace(fen) == "" || fen == "startpos" {
		fen = StartFEN
	}
	pos, err := parseFEN(fen)
	if err != nil {
		return "", nil, nil, err
	}
	uci := make([]string, 0, len(moves))
	for i, mv := range moves {
		m, err := decodeMove(pos, mv)
		if err != nil {
			return "", nil, nil, fmt.Errorf("move %d (%q): %w", i+1, mv, err)
		}
		uci = append(uci, chess.UCINotation{}.Encode(pos, m))
		pos = pos.Update(m)
	}
	return fen, uci, pos, nil
}

// toLine converts an engine info line into a Line, replaying the principal
// variation to get SAN. ok is false when the engine's move does not fit the
// position, which means the two disagree and the line must be dropped.
func (a *Analyzer) toLine(pos *chess.Position, l rawLine) (Line, bool) {
	line := Line{Rank: l.multipv}
	if l.isMate {
		mate := whitePOV(pos.Turn(), l.mate)
		line.Mate, line.Score = &mate, formatMate(pos.Turn(), l.mate)
	} else {
		cp := whitePOV(pos.Turn(), l.cp)
		line.CP, line.Score = &cp, formatCP(cp)
	}

	san := make([]string, 0, len(l.pv))
	cur := pos
	for _, uci := range l.pv {
		m, err := decodeMove(cur, uci)
		if err != nil {
			break
		}
		san = append(san, (chess.AlgebraicNotation{}).Encode(cur, m))
		cur = cur.Update(m)
	}
	if len(san) == 0 {
		return line, false
	}
	line.Move, line.UCI, line.PV = san[0], l.pv[0], strings.Join(san, " ")
	return line, true
}

// lossCP is how many centipawns the candidate gives up against the best move,
// from the moving side's point of view. nil when either score is unknown.
func lossCP(mover chess.Color, best Line, eval *MoveEval) *int {
	b, ok := povCP(mover, best.CP, best.Mate)
	if !ok {
		return nil
	}
	c, ok := povCP(mover, eval.CP, eval.Mate)
	if !ok {
		return nil
	}
	loss := b - c
	if loss < 0 {
		// The candidate outscoring the engine's own choice means the two
		// searches disagree at the margin; report no loss rather than a gain.
		loss = 0
	}
	return &loss
}

// povCP collapses a centipawn or mate score into one comparable number from
// mover's point of view.
func povCP(mover chess.Color, cp, mate *int) (int, bool) {
	sign := 1
	if mover == chess.Black {
		sign = -1
	}
	switch {
	case mate != nil:
		n := *mate
		v := mateCP - abs(n)*100
		if n < 0 {
			v = -v
		}
		return sign * v, true
	case cp != nil:
		return sign * *cp, true
	}
	return 0, false
}

// verdict labels a centipawn loss the way annotation tools do: a pawn's worth
// of damage is a mistake, two pawns' worth is a blunder.
func verdict(loss int) string {
	switch {
	case loss <= 10:
		return "as good as the best move"
	case loss <= 50:
		return "slightly worse than the best move"
	case loss < 100:
		return "inaccuracy"
	case loss < 200:
		return "mistake"
	default:
		return "blunder"
	}
}

// whitePOV flips a side-to-move score into White's point of view, which is how
// chess writing quotes evaluations.
func whitePOV(turn chess.Color, score int) int {
	if turn == chess.Black {
		return -score
	}
	return score
}

func formatCP(cp int) string {
	return fmt.Sprintf("%+.2f", float64(cp)/100)
}

// formatMate spells out a mate score, since "+M3" reads as a score while the
// interesting part is who is mating.
func formatMate(turn chess.Color, mate int) string {
	winner := turn
	if mate < 0 {
		winner = turn.Other()
	}
	return "mate in " + strconv.Itoa(abs(mate)) + " for " + strings.ToLower(winner.Name())
}

func terminal(pos *chess.Position) string {
	switch pos.Status() {
	case chess.Checkmate:
		return "checkmate"
	case chess.Stalemate:
		return "stalemate"
	default:
		return ""
	}
}

// parseFEN accepts a full FEN and also the four-field form some tools emit,
// where the move counters are missing.
func parseFEN(fen string) (*chess.Position, error) {
	fen = strings.TrimSpace(fen)
	switch len(strings.Fields(fen)) {
	case 4:
		fen += " 0 1"
	case 5:
		fen += " 1"
	}
	pos := &chess.Position{}
	if err := pos.UnmarshalText([]byte(fen)); err != nil {
		return nil, fmt.Errorf("invalid FEN: %w", err)
	}
	return pos, nil
}

// decodeMove accepts UCI ("g1f3", "e7e8q") and SAN ("Nf3", "e8=Q+"), since a
// model asking for analysis will use whichever notation it saw last.
//
// It resolves the move against the legal moves in the position rather than
// parsing it in isolation: that rejects illegal input, and it returns the move
// with the tags the library sets during generation, without which SAN comes out
// missing its check and mate marks.
func decodeMove(pos *chess.Position, move string) (*chess.Move, error) {
	move = strings.TrimSpace(move)
	if move == "" {
		return nil, errors.New("no move given")
	}
	want := strings.TrimRight(move, "+#!?")
	for _, m := range pos.ValidMoves() {
		if (chess.UCINotation{}).Encode(pos, m) == want {
			return m, nil
		}
		if san := (chess.AlgebraicNotation{}).Encode(pos, m); strings.TrimRight(san, "+#") == want {
			return m, nil
		}
	}
	return nil, fmt.Errorf("%q is not a legal move here", move)
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
