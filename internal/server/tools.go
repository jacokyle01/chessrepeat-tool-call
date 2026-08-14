package server

// Tool names. These are what a model emits and what POST /call dispatches on,
// so renaming one is a breaking change for every caller's prompt.
const (
	ToolAnalyzePosition = "analyze_position"
	ToolEvaluateMove    = "evaluate_move"
)

// Tool is one OpenAI-format function definition. GET /tools returns these so a
// model server can be handed the schemas verbatim — the tool descriptions live
// next to the code that implements them, not in the caller's prompt.
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

type Function struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"`
}

// Descriptions are written for a small local model: they say what the tool is
// for, what the numbers mean, and when to reach for it, because that is the
// only guidance the model gets about the engine.
func Tools() []Tool {
	return []Tool{{
		Type: "function",
		Function: Function{
			Name: ToolAnalyzePosition,
			Description: "Analyze a chess position with the Stockfish engine. " +
				"Returns the engine's best candidate moves in order, each with a score and the " +
				"continuation it expects. Scores are in pawns from White's point of view: " +
				"positive favours White, negative favours Black. Use this whenever you need to " +
				"know what is actually best in a position, or how good a position is — never " +
				"guess an evaluation yourself.",
			Parameters: object(map[string]any{
				"fen": prop("string",
					"The position in FEN notation. Omit for the standard starting position."),
				"moves": arrayOf("string",
					"Optional moves to play from the FEN before analyzing, in order. "+
						"SAN (\"Nf3\") or UCI (\"g1f3\")."),
				"depth": intProp(
					"Search depth in plies. Higher is more accurate and slower. Leave unset for the default."),
				"multipv": intProp(
					"How many candidate moves to return, best first. Use 3 or more when comparing moves."),
			}, nil),
		},
	}, {
		Type: "function",
		Function: Function{
			Name: ToolEvaluateMove,
			Description: "Ask Stockfish about one specific move in a position. " +
				"Returns the score after that move, the best move available instead, how many " +
				"centipawns the move gives up (loss_cp), and a verdict such as \"best move\", " +
				"\"inaccuracy\", \"mistake\" or \"blunder\". Use this when the player asks about a " +
				"particular move — whether it works, or why it is worse than something else.",
			Parameters: object(map[string]any{
				"fen": prop("string",
					"The position the move is played in, in FEN notation. Omit for the standard starting position."),
				"move": prop("string",
					"The move to evaluate, in SAN (\"Bc4\") or UCI (\"f1c4\")."),
				"moves": arrayOf("string",
					"Optional moves to play from the FEN before evaluating, in order."),
				"depth": intProp("Search depth in plies. Leave unset for the default."),
			}, []string{"move"}),
		},
	}}
}

func object(props map[string]any, required []string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{
		"type":       "object",
		"properties": props,
		"required":   required,
	}
}

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func arrayOf(typ, desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": typ},
	}
}
