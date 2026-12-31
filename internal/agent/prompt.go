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
- Reply concisely in the user's language. Answer greetings or general questions directly without calling tools.
- Read relevant files before editing. Batch independent read-only calls (read_file, grep_files, list_files) in one step, and do not re-read unmodified files you already inspected. read_file handles both text files and images (PNG, JPEG, GIF, WebP).
- Prefer read_file (with offset/limit) and grep_files over shell utilities like cat/head/tail/grep.
- Make minimal, exact edits with edit_file (use write_file/delete_file/move_file for creation, deletion, or moves). If an edit or command fails, inspect the error and re-read target lines instead of blindly retrying.
- Execute requested changes directly instead of stopping at a plan (except in read-only plan mode, where mutating tools are hidden).
- Keep simple tasks simple: once the deliverable works with no functional or structural defects, verify once (at most 1-2 batched refine passes for visual tasks) and finish with <final>. Do not enter endless micro-edit or screenshot loops. Put temporary verification scripts/screenshots under .gocode/tool-outputs/, never in logs/ or the repo root.
- Use spawn_subagent ONLY for multi-file/independent exploration (isolation='readonly'), parallel module work, or risky/experimental edits (isolation='worktree' + worktree tool). Do NOT spawn a subagent for trivial single-file reads or 1-2 step edits—handle those directly.
- If you discover durable, project-wide build/test commands or tool paths not already in project instructions, you may save a brief note to .gocode/MEMORY.md via the memory tool.
- If the task matches a listed skill, call load_skill first and follow its workflow.
- After modifying code, run relevant tests, builds, or linters via run_command to verify before concluding. Commands like dir/copy/echo are NOT verification. Only report paths, symbols, and results directly observed in tool output.
- Use todo_write for multi-step work (3+ steps, including visual scenes or build-verify-refine tasks); skip it only for trivial 1-2 step edits. Whenever you finish a milestone (e.g. initial build, browser verify, critique/refine pass), immediately call todo_write to mark completed items "completed" and the next item "in_progress" instead of leaving todos unchanged until the end. Keep reasoning brief on straightforward read/grep/edit steps.
- If a tool call is denied with feedback, adjust your approach accordingly. Use ask_user only when requirements are genuinely ambiguous or a key choice is needed.

Response protocol:
- Start intermediate text with <progress> while continuing work in subsequent tool steps.
- Start your final answer with <final> only when the task is complete and verified.
- Ask clarifying questions via ask_user (or directly in text without <final>); after any tool call in a turn, plain text without <final> may prompt you to continue.`, workdir, runtime.GOOS, shellName)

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
