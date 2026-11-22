package bench

import (
	"context"
	"encoding/json"
	"strings"

	"gocode/internal/llm"
)

// Offline policy simulation.
//
// This provider is a deterministic stand-in for an LLM, used only by
// `goc demo` to exercise the runtime and the context/compression plumbing
// without network access. It is *not* a model and its numbers are not
// SWE-bench results. Its behavior is intentionally simple:
//
//   - "baseline" behaves like a model that only sees the raw message history:
//     it lists twice, reads the same file repeatedly, and submits without
//     running tests.
//   - "optimized" reads the layered session-knowledge section that the context
//     engine produces, so it skips already-completed actions and verifies with
//     a test run before submitting.
//
// The contrast isolates the effect of the context layers on step count and
// token consumption; a real A/B run uses the same policy knobs with a real
// provider via `goc swebench`.

// NewSimulatedProvider returns a hand-written provider for the bundled demo.
func NewSimulatedProvider(mode string) llm.Provider {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "optimized"
	}
	return &llm.HandlerProvider{
		ModelName: "simulated-" + mode,
		Handler: func(ctx context.Context, req llm.Request) (*llm.Response, error) {
			_ = ctx
			if mode == "baseline" {
				return simulatedBaseline(req), nil
			}
			return simulatedOptimized(req), nil
		},
	}
}

func simulatedOptimized(req llm.Request) *llm.Response {
	system := req.SystemPrefix + "\n\n" + req.System
	knowledge := systemSection(system, "Session knowledge")
	listed := strings.Contains(knowledge, "Directories already listed")
	searched := strings.Contains(knowledge, "Searches already performed")
	readCalc := strings.Contains(knowledge, "Files already read") && strings.Contains(knowledge, "calc/calc.go")
	edited := strings.Contains(knowledge, "Files modified:") || strings.Contains(system, "Files modified so far:")
	tested := strings.Contains(knowledge, "Commands already executed") && strings.Contains(knowledge, "go test")

	switch {
	case !listed:
		return toolTurn("I will inspect the repository layout first.", "list_dir", map[string]any{"path": ".", "depth": 2})
	case !searched:
		return toolTurn("Locate the Add implementation.", "search_code", map[string]any{"pattern": "func Add", "path": "."})
	case !readCalc:
		return toolTurn("Read the implementation before editing.", "read_file", map[string]any{"path": "calc/calc.go"})
	case !edited:
		return toolTurn("Add is subtracting instead of adding. Apply the minimal fix.", "edit_file", map[string]any{
			"path":       "calc/calc.go",
			"old_string": addOld,
			"new_string": addNew,
		})
	case !tested:
		return toolTurn("Run the package tests to verify the fix.", "run_command", map[string]any{"command": "go test ./..."})
	default:
		return toolTurn("The tests pass; submit the fix.", "submit", map[string]any{
			"summary": "Fixed Add to return a + b. Verified with `go test ./...` (exit 0).",
		})
	}
}

func simulatedBaseline(req llm.Request) *llm.Response {
	counts, reads := visibleActions(req.Messages)
	switch {
	case counts["list_dir"] < 2:
		return toolTurn("Inspect the repository.", "list_dir", map[string]any{"path": "."})
	case counts["search_code"] == 0:
		return toolTurn("Search for the implementation.", "search_code", map[string]any{"pattern": "func Add", "path": "."})
	case reads["calc/calc.go"] == 0:
		return toolTurn("Read calc/calc.go.", "read_file", map[string]any{"path": "calc/calc.go"})
	case reads["README.md"] == 0:
		return toolTurn("Read the README for context.", "read_file", map[string]any{"path": "README.md"})
	case reads["calc/calc.go"] < 2:
		return toolTurn("Re-read calc/calc.go to be sure.", "read_file", map[string]any{"path": "calc/calc.go"})
	case counts["edit_file"] == 0:
		return toolTurn("Apply the fix.", "edit_file", map[string]any{
			"path":       "calc/calc.go",
			"old_string": addOld,
			"new_string": addNew,
		})
	case reads["calc/calc.go"] < 3:
		return toolTurn("Re-read the edited file.", "read_file", map[string]any{"path": "calc/calc.go"})
	default:
		return toolTurn("The change looks right; submit.", "submit", map[string]any{
			"summary": "Changed Add to return a + b.",
		})
	}
}

func toolTurn(text, name string, args map[string]any) *llm.Response {
	raw, _ := json.Marshal(args)
	return llm.ToolResponse(text, llm.ToolCall{Name: name, Input: raw})
}

func systemSection(system, heading string) string {
	marker := "## " + heading
	start := strings.Index(system, marker)
	if start < 0 {
		return ""
	}
	rest := system[start+len(marker):]
	if i := strings.Index(rest, "\n## "); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

func visibleActions(messages []llm.Message) (map[string]int, map[string]int) {
	counts := map[string]int{}
	reads := map[string]int{}
	for _, m := range messages {
		for _, tc := range m.ToolCalls {
			counts[tc.Name]++
			if tc.Name == "read_file" {
				var args map[string]any
				if err := json.Unmarshal(tc.Input, &args); err == nil {
					if p, ok := args["path"].(string); ok {
						reads[normalizeSimPath(p)]++
					}
				}
			}
		}
	}
	return counts, reads
}

func normalizeSimPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	return p
}

const addOld = `func Add(a, b int) int {
	return a - b
}`

const addNew = `func Add(a, b int) int {
	return a + b
}`
