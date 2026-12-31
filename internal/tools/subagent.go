package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"gocode/internal/llm"
	"gocode/internal/security"
	"gocode/internal/worktree"
)

// SubagentRequest configures one isolated or read-only subagent execution.
type SubagentRequest struct {
	Task      string `json:"task"`
	Isolation string `json:"isolation,omitempty"` // "readonly" (default) | "worktree"
	Role      string `json:"role,omitempty"`
	MaxSteps  int    `json:"max_steps,omitempty"`
	BaseRef   string `json:"base_ref,omitempty"`
}

// SubagentResult carries the output and metadata returned by a subagent run.
type SubagentResult struct {
	Role            string
	Isolation       string
	WorktreeID      string
	Branch          string
	WorktreePath    string
	Summary         string
	ChangedFiles    []string
	IgnoredFiles    []string
	DiffStat        string
	InspectError    string
	WorktreeCleaned bool
	Steps           int
	Duration        time.Duration
	StopReason      string
	Usage           llm.Usage
}

// SubagentRunner executes a subagent task on behalf of the parent agent.
type SubagentRunner interface {
	RunSubagent(ctx context.Context, req SubagentRequest) (SubagentResult, error)
}

// --- 15. spawn_subagent (exposed conditionally when SubagentRunner is wired) ---

type spawnSubagentTool struct{ r *Registry }

func (t spawnSubagentTool) Name() string { return "spawn_subagent" }
func (t spawnSubagentTool) Description() string {
	return "Delegate a focused subtask to a subagent. Use isolation='readonly' (default) for concurrent codebase research/analysis without touching files, or isolation='worktree' to run edits and tests in an isolated git worktree branch."
}
func (t spawnSubagentTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task": map[string]any{
				"type":        "string",
				"description": "Clear, self-contained instructions for the subagent, including scope and expected output.",
			},
			"isolation": map[string]any{
				"type":        "string",
				"enum":        []string{"readonly", "worktree"},
				"description": "Execution isolation mode: 'readonly' shares the workspace in read-only plan mode; 'worktree' provisions an isolated git worktree branch for edits and tests.",
			},
			"role": map[string]any{
				"type":        "string",
				"description": "Optional short role label (e.g. 'Codebase Researcher', 'Feature Builder').",
			},
			"max_steps": map[string]any{
				"type":        "integer",
				"description": "Optional max tool-call steps for the subagent (default 25, capped at 80).",
			},
			"base_ref": map[string]any{
				"type":        "string",
				"description": "Optional git ref for worktree creation when isolation='worktree' (default 'HEAD').",
			},
		},
		"required": []string{"task"},
	}
}

func (t spawnSubagentTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var req SubagentRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	req.Task = strings.TrimSpace(req.Task)
	if req.Task == "" {
		return "", fmt.Errorf("task must not be empty")
	}
	req.Isolation = strings.ToLower(strings.TrimSpace(req.Isolation))
	if req.Isolation == "" {
		req.Isolation = "readonly"
	}
	if req.Isolation != "readonly" && req.Isolation != "worktree" {
		return "", fmt.Errorf("invalid isolation %q (must be 'readonly' or 'worktree')", req.Isolation)
	}
	req.Role = strings.TrimSpace(req.Role)
	req.BaseRef = strings.TrimSpace(req.BaseRef)

	runner := t.r.SubagentRunner()
	if runner == nil {
		return "", fmt.Errorf("subagent runner is unavailable")
	}

	if req.Isolation == "worktree" {
		mode := t.r.policy.Mode()
		if mode == security.ModePlan {
			return "", fmt.Errorf("read-only plan mode: worktree subagent is disabled (use isolation=\"readonly\")")
		}
		if mode == security.ModeAsk {
			target := req.Role
			if target == "" {
				target = truncateOneLine(req.Task, 64)
			}
			if err := t.r.requestApproval(ctx, ApprovalRequest{
				Tool:   "spawn_subagent",
				Target: target,
				Reason: "spawn isolated git worktree subagent",
			}); err != nil {
				return "", err
			}
		}
	}

	res, err := runner.RunSubagent(ctx, req)
	if err != nil {
		return "", err
	}
	return formatSubagentResult(res), nil
}

func formatSubagentResult(res SubagentResult) string {
	var b strings.Builder
	role := res.Role
	if role == "" {
		role = "subagent"
	}
	fmt.Fprintf(&b, "Subagent completed (%s | isolation=%s | steps=%d | duration=%s | stop=%s)\n",
		role, res.Isolation, res.Steps, res.Duration.Round(time.Millisecond), res.StopReason)
	if res.WorktreeID != "" {
		fmt.Fprintf(&b, "Worktree ID: %s\n", res.WorktreeID)
		fmt.Fprintf(&b, "Branch: %s\n", res.Branch)
		fmt.Fprintf(&b, "Path: %s\n", res.WorktreePath)
		switch {
		case res.InspectError != "":
			fmt.Fprintf(&b, "Changes: inspect failed (%s); worktree preserved for manual inspection\n", res.InspectError)
		case len(res.ChangedFiles) == 0 && len(res.IgnoredFiles) == 0:
			if res.WorktreeCleaned {
				b.WriteString("Changes: none (empty worktree cleaned up)\n")
			} else {
				b.WriteString("Changes: none (worktree preserved)\n")
			}
		default:
			if len(res.ChangedFiles) > 0 {
				fmt.Fprintf(&b, "Changed files (%d): %s\n", len(res.ChangedFiles), strings.Join(res.ChangedFiles, ", "))
			}
			if len(res.IgnoredFiles) > 0 {
				fmt.Fprintf(&b, "Ignored files (%d): %s\n", len(res.IgnoredFiles), strings.Join(res.IgnoredFiles, ", "))
			}
			if strings.TrimSpace(res.DiffStat) != "" {
				b.WriteString("Diff stat:\n")
				b.WriteString(res.DiffStat)
				b.WriteByte('\n')
			}
			b.WriteString("Next: inspect with worktree(action=\"diff\", id=\"" + res.WorktreeID + "\"), apply with worktree(action=\"merge\", id=\"" + res.WorktreeID + "\"), or clean up with worktree(action=\"discard\", id=\"" + res.WorktreeID + "\").\n")
		}
	}
	b.WriteString("\nSummary:\n")
	b.WriteString(strings.TrimSpace(res.Summary))
	return strings.TrimRight(b.String(), "\n")
}

// --- 16. worktree (inspect, merge, or discard subagent git worktrees) ---

type worktreeTool struct{ r *Registry }

func (t worktreeTool) Name() string { return "worktree" }
func (t worktreeTool) Description() string {
	return "Manage isolated subagent git worktrees: list active worktrees, inspect unified diffs, merge changes back into the main workspace, or discard a worktree."
}
func (t worktreeTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"list", "diff", "merge", "discard"},
				"description": "Worktree operation to perform.",
			},
			"id": map[string]any{
				"type":        "string",
				"description": "Worktree ID or branch name (required for diff, merge, discard).",
			},
			"keep_worktree": map[string]any{
				"type":        "boolean",
				"description": "For action='merge': keep the temporary worktree and branch after applying changes (default false).",
			},
			"stat_only": map[string]any{
				"type":        "boolean",
				"description": "For action='diff': return only changed file names and diffstat without full patch.",
			},
		},
		"required": []string{"action"},
	}
}

func (t worktreeTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Action       string `json:"action"`
		ID           string `json:"id"`
		KeepWorktree bool   `json:"keep_worktree"`
		StatOnly     bool   `json:"stat_only"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	mgr, err := t.r.WorktreeManager()
	if err != nil {
		return "", err
	}

	switch action {
	case "list":
		items, err := mgr.List(ctx)
		if err != nil {
			return "", err
		}
		if len(items) == 0 {
			return "(no active subagent worktrees)", nil
		}
		var b strings.Builder
		for _, wt := range items {
			label := wt.ID
			if wt.Role != "" {
				label += " [" + wt.Role + "]"
			}
			fmt.Fprintf(&b, "- %s | branch=%s | path=%s | base=%s\n",
				label, wt.Branch, wt.Path, shortCommit(wt.BaseCommit))
		}
		return strings.TrimRight(b.String(), "\n"), nil

	case "diff":
		if strings.TrimSpace(args.ID) == "" {
			return "", fmt.Errorf("diff requires id")
		}
		sum, err := mgr.Inspect(ctx, args.ID, !args.StatOnly)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Worktree: %s (branch=%s)\n", sum.Worktree.ID, sum.Worktree.Branch)
		if !sum.HasChanges {
			b.WriteString("No changes relative to base commit.")
			return b.String(), nil
		}
		if len(sum.ChangedFiles) > 0 {
			fmt.Fprintf(&b, "Changed files (%d): %s\n", len(sum.ChangedFiles), strings.Join(sum.ChangedFiles, ", "))
		}
		if len(sum.IgnoredFiles) > 0 {
			fmt.Fprintf(&b, "Ignored files (%d): %s\n", len(sum.IgnoredFiles), strings.Join(sum.IgnoredFiles, ", "))
		}
		if sum.DiffStat != "" {
			b.WriteString(sum.DiffStat)
			b.WriteByte('\n')
		}
		if !args.StatOnly && sum.Patch != "" {
			b.WriteString("\n")
			b.WriteString(clipMiddleUTF8(sum.Patch, 24*1024))
		}
		return strings.TrimRight(b.String(), "\n"), nil

	case "merge":
		if strings.TrimSpace(args.ID) == "" {
			return "", fmt.Errorf("merge requires id")
		}
		mode := t.r.policy.Mode()
		if mode == security.ModePlan {
			return "", fmt.Errorf("read-only plan mode: worktree merge is disabled")
		}
		sum, err := mgr.Inspect(ctx, args.ID, true)
		if err != nil {
			return "", err
		}
		if sum.HasChanges {
			var sensitive []string
			allFiles := make([]string, 0, len(sum.ChangedFiles)+len(sum.IgnoredFiles))
			allFiles = append(allFiles, sum.ChangedFiles...)
			allFiles = append(allFiles, sum.IgnoredFiles...)
			for _, f := range allFiles {
				if _, rev := t.r.policy.ReviewWritePath(f); rev.Decision == security.DecisionDeny {
					return "", fmt.Errorf("worktree merge blocked on %s: %s", f, rev.Reason)
				}
				if security.IsSensitivePath(filepath.Join(t.r.root, f)) {
					sensitive = append(sensitive, f)
				}
			}
			if mode == security.ModeAsk || len(sensitive) > 0 {
				reason := "merge subagent worktree changes into main workspace"
				if len(sensitive) > 0 {
					reason = "merge includes sensitive file(s): " + strings.Join(sensitive, ", ")
				}
				preview := sum.DiffStat
				if sum.Patch != "" {
					preview = clipMiddleUTF8(sum.Patch, 8*1024)
				} else if len(sum.IgnoredFiles) > 0 {
					preview = "Ignored files to copy into workspace:\n- " + strings.Join(sum.IgnoredFiles, "\n- ")
				}
				if err := t.r.requestApproval(ctx, ApprovalRequest{
					Tool:   "worktree",
					Target: fmt.Sprintf("merge %s (%d files)", sum.Worktree.ID, len(allFiles)),
					Reason: reason,
					Diff:   preview,
				}); err != nil {
					return "", err
				}
			}
		}
		res, err := mgr.Merge(ctx, args.ID, worktree.MergeOptions{KeepWorktree: args.KeepWorktree})
		if err != nil {
			return "", err
		}
		total := len(res.ChangedFiles) + len(res.IgnoredFiles)
		if total == 0 {
			return fmt.Sprintf("worktree %s had no changes (removed=%t)", res.Worktree.ID, res.Removed), nil
		}
		var parts []string
		if len(res.ChangedFiles) > 0 {
			parts = append(parts, fmt.Sprintf("changed (%d): %s", len(res.ChangedFiles), strings.Join(res.ChangedFiles, ", ")))
		}
		if len(res.IgnoredFiles) > 0 {
			parts = append(parts, fmt.Sprintf("ignored (%d): %s", len(res.IgnoredFiles), strings.Join(res.IgnoredFiles, ", ")))
		}
		out := fmt.Sprintf("merged worktree %s (%s; removed=%t)", res.Worktree.ID, strings.Join(parts, "; "), res.Removed)
		if res.DiffStat != "" {
			out += "\n" + res.DiffStat
		}
		return out, nil

	case "discard":
		if strings.TrimSpace(args.ID) == "" {
			return "", fmt.Errorf("discard requires id")
		}
		if t.r.policy.Mode() == security.ModePlan {
			return "", fmt.Errorf("read-only plan mode: worktree discard is disabled")
		}
		if err := mgr.Remove(ctx, args.ID); err != nil {
			return "", err
		}
		return fmt.Sprintf("discarded worktree %s", args.ID), nil

	default:
		return "", fmt.Errorf("unknown worktree action %q (expected list, diff, merge, or discard)", args.Action)
	}
}

func shortCommit(hash string) string {
	if len(hash) > 8 {
		return hash[:8]
	}
	return hash
}

func truncateOneLine(s string, maxChars int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if maxChars <= 0 || len([]rune(s)) <= maxChars {
		return s
	}
	r := []rune(s)
	return string(r[:maxChars]) + "…"
}

func clipMiddleUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	half := maxBytes / 2
	head := s[:half]
	for len(head) > 0 && (head[len(head)-1]&0xc0) == 0x80 {
		head = head[:len(head)-1]
	}
	tail := s[len(s)-half:]
	for len(tail) > 0 && (tail[0]&0xc0) == 0x80 {
		tail = tail[1:]
	}
	return head + fmt.Sprintf("\n... [diff truncated (%d bytes total)] ...\n", len(s)) + tail
}
