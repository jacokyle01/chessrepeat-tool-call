# chessrepeat-tool-call

Stockfish over HTTP, shaped so a language model can call it as a tool.

`chessrepeat-llm` runs a small local model that writes chess explanations. That
model cannot calculate, so it does not try: every evaluation, best move and
variation in its answers comes from here. This service is the engine half of
that split — it owns the Stockfish processes, the UCI protocol, and the move
notation, and it publishes its own tool schemas so the prompt on the other side
does not have to describe them.

```
chessrepeat-llm ──▶ POST /call ──▶ chessrepeat-tool-call ──▶ stockfish (UCI)
                └── GET /tools ──▶ the schemas it hands the model
```

## Quick start

```sh
make run                                  # :8081, uses the stockfish on PATH
curl -sS localhost:8081/healthz
```

Analyze a position:

```sh
curl -sS localhost:8081/analyze -d '{
  "fen": "r1bqkbnr/pppp1ppp/2n5/4p3/2B1P3/5N2/PPPP1PPP/RNBQK2R b KQkq - 3 3",
  "depth": 18,
  "multipv": 3
}'
```

```json
{
  "fen": "r1bqkbnr/pppp1ppp/2n5/4p3/2B1P3/5N2/PPPP1PPP/RNBQK2R b KQkq - 3 3",
  "side_to_move": "black",
  "engine": "Stockfish 16.1",
  "depth": 18,
  "lines": [
    {"rank": 1, "move": "Nf6", "uci": "g8f6", "score": "+0.25", "cp": 25,
     "pv": "Nf6 d3 Bc5 O-O d6 c3 O-O a4 a6"},
    {"rank": 2, "move": "Bc5", "uci": "f8c5", "score": "+0.31", "cp": 31,
     "pv": "Bc5 c3 Nf6 d3 d6 O-O O-O h3"}
  ]
}
```

Ask about one move:

```sh
curl -sS localhost:8081/evaluate-move -d '{
  "fen": "r1bqkbnr/pppp1ppp/2n5/4p3/2B1P3/5N2/PPPP1PPP/RNBQK2R b KQkq - 3 3",
  "move": "Nd4"
}'
```

```json
{"move": "Nd4", "score": "+1.76", "cp": 176,
 "best_move": "Nf6", "best_score": "+0.27",
 "loss_cp": 149, "verdict": "mistake",
 "pv": "Nd4 Nxd4 exd4 O-O Nf6 Re1 d6 c3"}
```

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/tools` | OpenAI-format schemas for the two tools below |
| `POST` | `/call` | Run one tool call: `{"name":…,"arguments":…}` |
| `POST` | `/analyze` | Engine analysis of a position |
| `POST` | `/evaluate-move` | The engine's verdict on one move |
| `GET` | `/healthz` | Liveness, engine identity, uptime |

Set `API_KEY` to require `Authorization: Bearer <key>` on everything except
`/healthz`. Left unset, the service is open, which is the normal shape when it
sits on a private network behind `chessrepeat-llm`.

### Request fields

`/analyze` and `/evaluate-move` take the same body:

| Field | Notes |
| --- | --- |
| `fen` | The position. Omit or send `"startpos"` for the starting position. Four- and five-field FENs are accepted. |
| `moves` | Moves to play from `fen` first, in SAN or UCI. Handy for "the position after 1.e4 e5 2.Nf3". |
| `depth` | Plies. Defaults to `DEFAULT_DEPTH`, clamped to `MAX_DEPTH`. |
| `multipv` | Candidate lines to return, clamped to `MAX_MULTIPV`. `/analyze` only. |
| `move` | The move to judge. `/evaluate-move` only, required. |

### Reading the output

**Scores are from White's point of view**, the way chess writing quotes them:
`+0.34` favours White, `-1.20` favours Black, whoever is to move. Stockfish
itself reports from the moving side's perspective; this service flips it, so
Black's best move is the one with the *lowest* score.

**Moves come back in SAN** (`Nf6`, `Bxf7+`, `Ra8#`), with UCI alongside in
`uci`. Principal variations are a single space-separated SAN string, which is
both what a chess player reads and what costs the fewest tokens on the way into
a model.

**Mates are spelled out** — `"score": "mate in 3 for white"`, with `mate: 3`
(White's point of view again) instead of `cp`. Exactly one of `cp` and `mate` is
present on every line.

**`loss_cp` is from the mover's point of view.** It is how much the move gives
up against the engine's own choice, so it is never negative regardless of who is
to move, and `verdict` is the label for it: `best move`, `as good as the best
move` (≤10), `slightly worse than the best move` (≤50), `inaccuracy` (<100),
`mistake` (<200), `blunder`.

**A finished game is a status, not an error.** `/analyze` on a checkmate or
stalemate returns `"status": "checkmate"` with no lines, rather than the
`bestmove (none)` Stockfish would emit.

## Tool calling

`GET /tools` returns the schemas, and `POST /call` runs one. The two together
mean the caller does not need to know that `analyze_position` maps to
`/analyze`, or what its arguments are — it forwards the schemas to the model and
posts back whatever the model emits:

```sh
curl -sS localhost:8081/call -d '{
  "name": "analyze_position",
  "arguments": "{\"fen\": \"…\", \"multipv\": 3}"
}'
```

```json
{"name": "analyze_position", "content": "{\"fen\":\"…\",\"lines\":[…]}"}
```

`arguments` is accepted both as the JSON string a model emits and as a plain
object, so the endpoint is usable by hand.

`content` is always JSON text, ready to become the tool message in the
conversation. That includes failures the model caused — an illegal move, a
malformed FEN, an unknown tool name — which come back as `200` with
`{"error": …}` in `content` and `is_error: true`, because a model can read that
and correct itself on the next turn but cannot read an HTTP status code. Only
genuine engine trouble is an HTTP error: `502` when Stockfish is unreachable,
`504` when a search outruns `SEARCH_TIMEOUT`.

Adding a tool means adding a case to `Tools()` and a case in `handleCall`; the
LLM side picks it up with no change.

## Configuration

All environment variables:

| Variable | Default | Notes |
| --- | --- | --- |
| `ADDR` | `:8081` | Listen address. |
| `API_KEY` | — | Empty leaves the service open. |
| `STOCKFISH_PATH` | `stockfish` | Looked up on `PATH`. Debian and Ubuntu install it at `/usr/games/stockfish`. |
| `ENGINE_INSTANCES` | `2` | Concurrent searches. One Stockfish process each; requests past this queue. |
| `ENGINE_THREADS` | `1` | Threads per process. Keep `instances × threads` at or under your core count. |
| `ENGINE_HASH_MB` | `128` | Transposition table per process, so total memory is this times `instances`. |
| `DEFAULT_DEPTH` | `18` | Used when the caller does not ask for a depth. |
| `MAX_DEPTH` | `30` | Clamp, so one request cannot hold a process indefinitely. |
| `MAX_MULTIPV` | `5` | Clamp on candidate lines. |
| `SEARCH_TIMEOUT` | `30s` | Hard cap on a single search. |

Every process completes its UCI handshake before the server starts listening, so
a wrong `STOCKFISH_PATH` fails at startup rather than on the first request.

## Development

```sh
make test   # unit tests, plus integration tests when stockfish is installed
make race   # the same under the race detector
make lint   # go vet + gofmt
make build  # bin/chessrepeat-tool-call
```

The engine tests skip themselves when Stockfish is missing. The HTTP tests
never need it: `server.Analyzer` is an interface, and the handler tests use a
fake.

```
cmd/chessrepeat-tool-call/   entrypoint, env config, graceful shutdown
internal/engine/engine.go    Stockfish process, UCI dialogue, info parsing, pool
internal/engine/analyzer.go  FEN and move handling, SAN, scores, verdicts
internal/server/server.go    routes, handlers, auth, error classification
internal/server/tools.go     tool schemas — the descriptions the model reads
```

## Notes and limits

- **One process, one search.** UCI is a stateful dialogue over a pipe, so a
  process handles a single search at a time and `ENGINE_INSTANCES` is the real
  concurrency limit. A cancelled search sends `stop` and drains to `bestmove`
  before the process is reused; if it does not answer, the process is killed and
  replaced rather than handed to the next caller with stale output in its pipe.
- **The engine and the position must agree.** Analysis is trusted only after the
  principal variation replays legally from the position given, which is what
  turns UCI into SAN. A line that does not replay is dropped rather than
  reported.
- **`evaluate_move` costs two searches** when the move is not the engine's
  choice: one for the position, one for what the move leads to. Depth applies to
  both.
- **Repetition is visible only through `moves`.** Passing `fen` plus `moves`
  lets Stockfish see the repetition history; passing the resulting FEN alone
  does not, and threefold draws will be missed.
- **No opening book or tablebase.** Depth is the only knob; endgame scores are
  search results, not perfect play.
