package agent

import (
	"fmt"
	"runtime"
	"strings"

	"gocode/internal/contextctl"
	"gocode/internal/skills"
	"gocode/internal/tools"
)

func buildStaticSystemPrompt(workdir string, sk *skills.Registry, loadProjectDocs bool) string {
	shellName := "sh"
	if runtime.GOOS == "windows" {
		shellName = "cmd.exe"
	}

	var b strings.Builder
	fmt.Fprintf(&b, `You are Go Code, a lightweight coding agent running in the user's terminal.
Workspace: %s | OS: %s | Shell: %s

Guidelines:
- Reply concisely in the user's language. Answer greetings/questions directly without tools.
- Read before editing; trace callers and edge cases first. Batch independent read-only calls and avoid re-reading unmodified files. Prefer read_file/grep_files over cat/head/tail/grep.
- Make minimal, root-cause edits with edit_file (use write_file/delete_file/move_file as needed) and avoid unrelated refactors. On failure, inspect the error and re-read target lines before retrying.
- Execute requested changes directly instead of stopping at a plan (except in read-only plan mode).
- Verify your work against real runtime behavior—run targeted tests, builds, linters, or checks covering the changed code path (syntax/tag checks or dir/copy/echo alone are not complete verification). For multi-file edits, review git diff before concluding. Fix concrete defects revealed by checks and report only observed results. Keep temporary scripts/artifacts under .gocode/tool-outputs/.
- Use spawn_subagent only for multi-file exploration (readonly) or parallel/risky edits (worktree). Handle trivial 1-2 step tasks directly.
- Save durable project-wide build/test commands to .gocode/MEMORY.md via memory when useful. Load a matching skill via load_skill first.
- Use todo_write for 3+ step tasks and update milestones as you go. Use ask_user only for genuine ambiguity.

Response protocol:
- Prefix intermediate updates with <progress> while continuing with tool calls.
- Prefix final replies in plain text with <final> only when the task is actually complete and verified (do not call a tool named final).`, workdir, runtime.GOOS, shellName)

	if loadProjectDocs {
		if docs := contextctl.LoadProjectDocs(workdir); len(docs) > 0 {
			b.WriteString("\n\n")
			b.WriteString(contextctl.FormatProjectDocs(docs))
		}
	}
	if sk != nil {
		if summary := sk.PromptSummary(); summary != "" {
			b.WriteString("\n\n")
			b.WriteString(summary)
		}
	}
	return b.String()
}

// buildVolatileSystemPrompt emits only cache-stable session headers that
// do not churn on every step (permission mode). Dynamic todos, modified files,
// and budget notices are appended to the message tail so prefix caching stays intact.
func (a *Agent) buildVolatileSystemPrompt(_ int) string {
	if a.tools != nil && a.tools.Policy() != nil {
		mode := a.tools.Mode()
		return fmt.Sprintf("Active permission mode: %s (%s).", mode, mode.Description())
	}
	return ""
}

func (a *Agent) buildTailStateNotice(turnTokens int, includeTodos, includeModified bool) string {
	var parts []string
	if includeTodos && a.tools != nil {
		if todos := a.tools.Todos(); len(todos) > 0 {
			parts = append(parts, "Current todo list (source of truth for multi-step work):\n"+formatTodosForPrompt(todos))
		}
	}
	if includeModified {
		if ws := contextctl.ExtractWorkingSet(a.history); len(ws.Modified) > 0 {
			parts = append(parts, "Modified files in active context: "+strings.Join(ws.Modified, ", "))
		}
	}
	if a.maxTurnTokens > 0 && turnTokens > 0 && turnTokens*100/a.maxTurnTokens >= 85 {
		parts = append(parts, fmt.Sprintf("Token budget notice: %d/%d turn tokens used; wrap up efficiently and conclude with <final> once verified.", turnTokens, a.maxTurnTokens))
	}
	return strings.Join(parts, "\n\n")
}

func formatTodosForPrompt(todos []tools.TodoItem) string {
	var b strings.Builder
	for _, t := range todos {
		fmt.Fprintf(&b, "- [%s] (%s) %s\n", t.Status, t.ID, t.Content)
	}
	return strings.TrimRight(b.String(), "\n")
}
