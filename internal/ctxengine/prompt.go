// Package ctxengine assembles the model context in layers and compresses
// older trajectory steps while retaining the information the agent needs.
//
// Layers:
//  1. static identity + operating rules
//  2. environment facts
//  3. phase-specific instructions
//  4. session knowledge (files read/edited, commands, test status, plan)
//  5. repository map / retrieved context
//  6. recent trajectory verbatim, older trajectory summarized
package ctxengine

import (
	"fmt"
	"sort"
	"strings"

	"gocode/internal/config"
	"gocode/internal/llm"
	"gocode/internal/session"
)

// TaskInfo is the user-facing task description.
type TaskInfo struct {
	ID               string
	ProblemStatement string
	Repo             string
	TestHint         string
	ExtraContext     string
}

// SystemInput carries every layer needed to build the system prompt.
type SystemInput struct {
	Policy  config.PolicyConfig
	State   session.Snapshot
	Phase   string
	EnvKind string
	EnvRoot string
	OS      string
	RepoMap string
	// Retrieval is the rendered issue-driven code candidates layer. It is
	// static for the whole run, so it lives in the cacheable prefix.
	Retrieval string
	TestHint  string
	Model     string
}

// BuildTaskPrompt renders the initial user message (task layer).
func BuildTaskPrompt(t TaskInfo) string {
	var b strings.Builder
	b.WriteString("# Task")
	if t.ID != "" {
		b.WriteString(" " + t.ID)
	}
	b.WriteString("\n\n")
	b.WriteString(strings.TrimSpace(t.ProblemStatement))
	if strings.TrimSpace(t.Repo) != "" {
		b.WriteString("\n\nRepository: " + t.Repo)
	}
	if strings.TrimSpace(t.TestHint) != "" {
		b.WriteString("\n\nTest hint: " + strings.TrimSpace(t.TestHint))
	}
	if strings.TrimSpace(t.ExtraContext) != "" {
		b.WriteString("\n\nAdditional context:\n" + strings.TrimSpace(t.ExtraContext))
	}
	b.WriteString("\n\n## Definition of done\n")
	b.WriteString("- The root cause is fixed with a minimal, correct code change.\n")
	b.WriteString("- Relevant tests have been run after the final edit and pass.\n")
	b.WriteString("- You call the `submit` tool with a short summary.\n")
	return b.String()
}

// BuildSystem assembles the layered system prompt. The static prefix and the
// dynamic session knowledge are returned separately by BuildSystemParts; this
// function joins them for callers that need a single string.
func BuildSystem(in SystemInput) string {
	static, dynamic := BuildSystemParts(in)
	if dynamic == "" {
		return static
	}
	return static + "\n\n" + dynamic
}

// BuildSystemParts returns the stable prefix (identity, rules, environment,
// phase, repository map, tool guidance) separately from the volatile session
// knowledge. Keeping the prefix stable lets providers cache it.
func BuildSystemParts(in SystemInput) (string, string) {
	var b strings.Builder
	b.WriteString("# Go Code\n\n")
	b.WriteString("You are Go Code, an autonomous software engineer. You inspect a repository, diagnose a problem, edit code, run tests and submit a verified patch. Work only through the provided tools.\n\n")

	b.WriteString("## Operating rules\n\n")
	b.WriteString("1. Understand before editing: locate the relevant code with `search_code`, `find_files` and `read_file`.\n")
	b.WriteString("2. Make the smallest change that fixes the root cause. Do not refactor unrelated code.\n")
	b.WriteString("3. After every edit, run the most relevant tests (`run_command`). Read failures carefully and iterate.\n")
	b.WriteString("4. Never claim a test passed unless you ran it and saw exit code 0. Never fabricate output.\n")
	b.WriteString("5. Do not modify test files unless the task explicitly requires it; fix the implementation instead.\n")
	b.WriteString("6. Tool arguments must be valid JSON matching the tool schema. If a tool returns an argument error, fix the arguments and retry.\n")
	b.WriteString("7. Do not repeat an identical search or re-read a file you already read unless it changed since, or its content was compressed out of the context.\n")
	if in.Policy.VerificationGate {
		b.WriteString("8. VERIFICATION REQUIRED: `submit` is rejected until a test command passes after your final edit.\n")
	} else {
		b.WriteString("8. Call `submit` when you believe the task is complete.\n")
	}
	b.WriteString("\n")

	b.WriteString("## Environment\n\n")
	b.WriteString(fmt.Sprintf("- Backend: %s\n- Workspace root: %s\n- Host OS: %s\n", in.EnvKind, in.EnvRoot, in.OS))
	if in.TestHint != "" {
		b.WriteString("- Suggested test command: " + in.TestHint + "\n")
	}
	if in.Model != "" {
		b.WriteString("- Model: " + in.Model + "\n")
	}
	b.WriteString("- All paths are relative to the workspace root unless absolute paths are inside it.\n\n")

	b.WriteString("## Phase: " + in.Phase + "\n\n")
	b.WriteString(phaseInstructions(in.Phase, in.Policy))
	b.WriteString("\n")

	if in.RepoMap != "" {
		b.WriteString("## Repository map\n\n")
		b.WriteString(in.RepoMap)
		b.WriteString("\n\n")
	}

	if strings.TrimSpace(in.Retrieval) != "" {
		b.WriteString(in.Retrieval)
		b.WriteString("\n\n")
		if in.Policy.RetrievalFirst && len(in.State.Edits) == 0 {
			b.WriteString("Search, directory-listing and plan tools are temporarily disabled because retrieval already identified the candidates. Use `read_file` on a candidate or apply the edit directly.\n\n")
		}
	}

	b.WriteString("## Available tools\n\n")
	b.WriteString("Use the tools exactly as described by their JSON schemas. Prefer `edit_file` for surgical replacements and `apply_patch` for multi-hunk unified diffs. `run_command` executes in the workspace.\n")

	var d strings.Builder
	if in.Policy.LayeredContext {
		digest := in.State.KnowledgeDigest(30, 15)
		if digest != "" {
			d.WriteString("## Session knowledge\n\n")
			d.WriteString("This section is authoritative. Trust it instead of re-exploring.\n\n")
			d.WriteString(digest)
			d.WriteString("\n\n")
		}
		if len(in.State.Edits) > 0 {
			d.WriteString("Files modified so far:\n")
			seen := map[string]bool{}
			var paths []string
			for _, e := range in.State.Edits {
				if !seen[e.Path] {
					seen[e.Path] = true
					paths = append(paths, e.Path)
				}
			}
			sort.Strings(paths)
			for _, p := range paths {
				d.WriteString("- " + p + "\n")
			}
			d.WriteString("\n")
		}
	}
	return b.String(), strings.TrimSpace(d.String())
}

func phaseInstructions(phase string, policy config.PolicyConfig) string {
	switch phase {
	case "explore":
		if policy.Retrieval {
			return "Start from the retrieved code candidates: they usually contain the affected file and the lines to change. Read additional files only when the snippets are insufficient. Do not edit until you can name the root cause and the intended fix; for a small fix, edit immediately (a separate `update_plan` turn is optional)."
		}
		return "Explore the repository and identify the root cause. Use search and read tools. Do not edit until you can name the failing code path and the intended fix. When ready, call `update_plan` with a short plan, then edit."
	case "plan":
		return "Turn your findings into a short, ordered plan with `update_plan`. Then start implementing it."
	case "edit":
		return "Apply a minimal edit to the identified code. Prefer `edit_file` (exact old/new strings) or `apply_patch` (unified diff). After editing, immediately run the relevant tests."
	case "verify":
		return "A change has been made. Run the relevant tests now (`run_command`). Inspect failures, fix them, and re-run. Do not call `submit` until a test run after the last edit exits 0."
	case "debug":
		return "The last test run failed. Read the failure output, identify the cause, make a focused fix, and re-run the failing test. Avoid speculative changes."
	case "submit":
		return "Verification passed. Call `submit` with a concise summary of the fix and the verification command. Do not make further edits."
	default:
		return "Continue the task. Use tools rather than prose."
	}
}

// BuildMessages prepends the task and memory to the recent verbatim messages.
func BuildMessages(taskPrompt, memory string, recent []llm.Message) []llm.Message {
	initial := taskPrompt
	if strings.TrimSpace(memory) != "" {
		initial += "\n\n## Progress summary (older steps, compressed)\n\n" + strings.TrimSpace(memory)
	}
	msgs := make([]llm.Message, 0, len(recent)+1)
	msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: initial})
	msgs = append(msgs, recent...)
	return msgs
}

// EstimateMessages estimates the prompt size of a message list.
func EstimateMessages(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += llm.EstimateTokens(m.Content) + 4
		for _, tc := range m.ToolCalls {
			total += llm.EstimateTokens(tc.Name) + llm.EstimateTokens(string(tc.Input)) + 8
		}
		for _, tr := range m.ToolResults {
			total += llm.EstimateTokens(tr.Content) + 8
		}
	}
	return total
}
