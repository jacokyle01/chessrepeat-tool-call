// Package engine runs Stockfish processes and turns their UCI output into
// analysis results.
//
// One Stockfish process handles one search at a time, so an Analyzer owns a
// small pool of them and hands one out per request.
package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// stopGrace is how long a cancelled search is given to answer "bestmove"
// after "stop" before the process is treated as wedged and killed.
const stopGrace = 2 * time.Second

// process is a single Stockfish instance. A reader goroutine pumps every line
// of its stdout into lines, so a search can select on a context while the
// engine talks.
type process struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   chan string
	name    string // "id name" reported at handshake, e.g. "Stockfish 16.1"
	multipv int    // last value written with setoption, to skip redundant writes
	broken  bool   // killed or out of sync; must not be reused
}

// rawLine is one "info ... multipv N ... pv ..." line, still in UCI terms and
// still scored from the moving side's point of view.
type rawLine struct {
	multipv int
	depth   int
	cp      int
	mate    int
	isMate  bool
	pv      []string
}

func start(path string, threads, hashMB int) (*process, error) {
	cmd := exec.Command(path)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", path, err)
	}

	p := &process{cmd: cmd, stdin: stdin, lines: make(chan string, 256)}
	go func() {
		defer close(p.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			p.lines <- sc.Text()
		}
	}()

	if err := p.handshake(threads, hashMB); err != nil {
		p.kill()
		return nil, err
	}
	return p, nil
}

// handshake completes the UCI startup dialogue and applies the fixed options.
func (p *process) handshake(threads, hashMB int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := p.write("uci"); err != nil {
		return err
	}
	err := p.readUntil(ctx, func(line string) bool {
		if rest, ok := strings.CutPrefix(line, "id name "); ok {
			p.name = rest
		}
		return line == "uciok"
	})
	if err != nil {
		return fmt.Errorf("uci handshake: %w", err)
	}

	if err := p.write("setoption name Threads value " + strconv.Itoa(threads)); err != nil {
		return err
	}
	if err := p.write("setoption name Hash value " + strconv.Itoa(hashMB)); err != nil {
		return err
	}
	return p.sync(ctx)
}

// sync waits for the engine to acknowledge everything sent so far, discarding
// any output left over from an earlier search.
func (p *process) sync(ctx context.Context) error {
	if err := p.write("isready"); err != nil {
		return err
	}
	return p.readUntil(ctx, func(line string) bool { return line == "readyok" })
}

func (p *process) readUntil(ctx context.Context, done func(string) bool) error {
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				p.broken = true
				return errors.New("engine exited")
			}
			if done(line) {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *process) write(cmd string) error {
	if _, err := io.WriteString(p.stdin, cmd+"\n"); err != nil {
		p.broken = true
		return fmt.Errorf("write %q: %w", cmd, err)
	}
	return nil
}

// search runs one search and returns the deepest info line per MultiPV rank.
func (p *process) search(ctx context.Context, fen string, moves []string, depth int, moveTime time.Duration, multipv int) ([]rawLine, error) {
	if p.multipv != multipv {
		if err := p.write("setoption name MultiPV value " + strconv.Itoa(multipv)); err != nil {
			return nil, err
		}
		p.multipv = multipv
	}
	if err := p.write("ucinewgame"); err != nil {
		return nil, err
	}
	// Draining to readyok guarantees the lines below belong to this search.
	if err := p.sync(ctx); err != nil {
		return nil, err
	}

	pos := "position fen " + fen
	if len(moves) > 0 {
		pos += " moves " + strings.Join(moves, " ")
	}
	if err := p.write(pos); err != nil {
		return nil, err
	}

	goCmd := "go depth " + strconv.Itoa(depth)
	if moveTime > 0 {
		goCmd = "go movetime " + strconv.Itoa(int(moveTime.Milliseconds()))
	}
	if err := p.write(goCmd); err != nil {
		return nil, err
	}

	best := map[int]rawLine{}
	collect := func(line string) bool {
		if strings.HasPrefix(line, "info ") {
			if l, ok := parseInfo(line); ok {
				if prev, seen := best[l.multipv]; !seen || l.depth >= prev.depth {
					best[l.multipv] = l
				}
			}
			return false
		}
		return strings.HasPrefix(line, "bestmove")
	}

	if err := p.readUntil(ctx, collect); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		// The engine is mid-search; stop it and drain to bestmove, otherwise
		// its output would bleed into whoever gets this process next.
		if werr := p.write("stop"); werr == nil {
			grace, cancel := context.WithTimeout(context.Background(), stopGrace)
			defer cancel()
			if p.readUntil(grace, collect) != nil {
				p.kill()
			}
		} else {
			p.kill()
		}
		return nil, err
	}

	out := make([]rawLine, 0, len(best))
	for _, l := range best {
		out = append(out, l)
	}
	// Ascending MultiPV rank: 1 is the engine's preferred move.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].multipv < out[j-1].multipv; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// parseInfo pulls the fields worth keeping out of an info line. Lines without
// a score and a principal variation, and bounded scores from an unfinished
// aspiration window, carry nothing usable.
func parseInfo(line string) (rawLine, bool) {
	f := strings.Fields(line)
	l := rawLine{multipv: 1}
	var haveScore, haveDepth bool

	for i := 1; i < len(f); i++ {
		switch f[i] {
		case "depth":
			if i+1 < len(f) {
				l.depth, _ = strconv.Atoi(f[i+1])
				haveDepth = true
			}
		case "multipv":
			if i+1 < len(f) {
				l.multipv, _ = strconv.Atoi(f[i+1])
			}
		case "lowerbound", "upperbound":
			return rawLine{}, false
		case "score":
			if i+2 < len(f) {
				n, err := strconv.Atoi(f[i+2])
				if err != nil {
					return rawLine{}, false
				}
				switch f[i+1] {
				case "cp":
					l.cp, haveScore = n, true
				case "mate":
					l.mate, l.isMate, haveScore = n, true, true
				}
			}
		case "pv":
			l.pv = f[i+1:]
			i = len(f)
		}
	}
	return l, haveScore && haveDepth && len(l.pv) > 0
}

func (p *process) kill() {
	p.broken = true
	_ = p.stdin.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	_ = p.cmd.Wait()
}

func (p *process) quit() {
	_ = p.write("quit")
	done := make(chan struct{})
	go func() { _ = p.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		p.kill()
	}
}

// pool hands out processes one at a time and replaces any that break.
type pool struct {
	free    chan *process
	path    string
	threads int
	hashMB  int
	mu      sync.Mutex
	closed  bool
}

func newPool(path string, instances, threads, hashMB int) (*pool, string, error) {
	pl := &pool{free: make(chan *process, instances), path: path, threads: threads, hashMB: hashMB}
	var name string
	for i := 0; i < instances; i++ {
		p, err := start(path, threads, hashMB)
		if err != nil {
			pl.close()
			return nil, "", err
		}
		name = p.name
		pl.free <- p
	}
	return pl, name, nil
}

func (pl *pool) acquire(ctx context.Context) (*process, error) {
	select {
	case p, ok := <-pl.free:
		if !ok {
			return nil, errors.New("engine pool closed")
		}
		return p, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (pl *pool) release(p *process) {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	if pl.closed {
		if !p.broken {
			p.quit()
		}
		return
	}
	if p.broken {
		// A dead slot would shrink the pool permanently, so replace it. If the
		// replacement also fails the slot is dropped; acquire still works as
		// long as one process survives.
		if fresh, err := start(pl.path, pl.threads, pl.hashMB); err == nil {
			pl.free <- fresh
		}
		return
	}
	pl.free <- p
}

func (pl *pool) close() {
	pl.mu.Lock()
	if pl.closed {
		pl.mu.Unlock()
		return
	}
	pl.closed = true
	pl.mu.Unlock()

	for {
		select {
		case p := <-pl.free:
			p.quit()
		default:
			return
		}
	}
}
