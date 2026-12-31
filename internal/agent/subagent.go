package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gocode/internal/contextctl"
	"gocode/internal/security"
	"gocode/internal/tools"
	"gocode/internal/worktree"
)

const (
	defaultSubagentMaxSteps  = 25
	maxSubagentMaxSteps      = 80
	maxSubagentContextBudget = 96000
)

// RunSubagent implements tools.SubagentRunner, executing a focused child agent
// either in read-only shared mode or inside an isolated git worktree.
func (a *Agent) RunSubagent(ctx context.Context, req tools.SubagentRequest) (tools.SubagentResult, error) {
	task := strings.TrimSpace(req.Task)
	if task == "" {
		return tools.SubagentResult{}, fmt.Errorf("subagent task must not be empty")
	}
	isolation := strings.ToLower(strings.TrimSpace(req.Isolation))
	if isolation == "" {
		isolation = "readonly"
	}
	if isolation != "readonly" && isolation != "worktree" {
		return tools.SubagentResult{}, fmt.Errorf("invalid subagent isolation %q", req.Isolation)
	}
	maxSteps := req.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultSubagentMaxSteps
	}
	if maxSteps > maxSubagentMaxSteps {
		maxSteps = maxSubagentMaxSteps
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		if isolation == "worktree" {
			role = "Worktree Implementer"
		} else {
			role = "Codebase Researcher"
		}
	}

	var (
		wtMgr             *worktree.Manager
		wt                *worktree.Worktree
		childRoot         = a.tools.Root()
		childMode         = security.ModePlan
		childAllowedTools []string
		approveFn         func(context.Context, tools.ApprovalRequest) (tools.ApprovalDecision, error)
		taskPrompt        string
	)

	if isolation == "worktree" {
		if a.tools.Policy() != nil && a.tools.Mode() == security.ModePlan {
			return tools.SubagentResult{}, fmt.Errorf("read-only plan mode: worktree subagent is disabled")
		}
		var err error
		wtMgr, err = a.tools.WorktreeManager()
		if err != nil {
			return tools.SubagentResult{}, err
		}
		wt, err = wtMgr.Create(ctx, worktree.CreateOptions{
			Role:    role,
			BaseRef: req.BaseRef,
		})
		if err != nil {
			return tools.SubagentResult{}, err
		}
		childRoot = wt.Path
		childMode = security.ModeAuto
		if a.tools.Policy() != nil && a.tools.Mode() == security.ModeYolo {
			childMode = security.ModeYolo
		}
		if parentApprove := a.tools.ApprovalFunc(); parentApprove != nil {
			approveFn = func(actx context.Context, areq tools.ApprovalRequest) (tools.ApprovalDecision, error) {
				a.subagentApproveMu.Lock()
				defer a.subagentApproveMu.Unlock()
				if areq.Target != "" {
					areq.Target = fmt.Sprintf("[%s] %s", wt.ID, areq.Target)
				} else {
					areq.Target = wt.ID
				}
				return parentApprove(actx, areq)
			}
		}
		taskPrompt = buildWorktreeSubagentPrompt(role, wt, task)
	} else {
		// Mirror MiniCode's minimal read-only worker toolset to cut prompt schema
		// cost and prevent research subagents from running commands or web calls.
		childAllowedTools = []string{"list_files", "grep_files", "read_file", "load_skill"}
		taskPrompt = buildReadOnlySubagentPrompt(role, childRoot, task)
	}

	childPolicy, err := a.buildChildPolicy(childRoot, childMode)
	if err != nil {
		if wt != nil && wtMgr != nil {
			_ = wtMgr.Remove(context.Background(), wt.ID)
		}
		return tools.SubagentResult{}, err
	}

	childReg, err := tools.NewRegistry(tools.Options{
		Root:           childRoot,
		CommandTimeout: a.tools.CommandTimeout(),
		Policy:         childPolicy,
		Skills:         a.skills,
		SanitizeEnv:    true,
		AllowedTools:   childAllowedTools,
		OnApprove:      approveFn,
	})
	if err != nil {
		if wt != nil && wtMgr != nil {
			_ = wtMgr.Remove(context.Background(), wt.ID)
		}
		return tools.SubagentResult{}, err
	}

	budget := 60000
	if a.ctxCtl != nil && a.ctxCtl.Budget > 0 {
		budget = min(a.ctxCtl.Budget, maxSubagentContextBudget)
	}
	var lastHeartbeat time.Time
	childAgent, err := New(Options{
		Provider:        a.provider,
		Tools:           childReg,
		Skills:          a.skills,
		Context:         contextctl.New(budget, ""),
		MaxSteps:        maxSteps,
		MaxTokens:       a.maxTokens,
		Temperature:     a.temperature,
		PromptCache:     a.promptCache,
		CompactionMode:  a.compactionMode,
		VerifyAfterEdit: isolation == "worktree" && a.verifyAfterEdit,
		DisableSubagent: true,
		OnEvent: func(ev Event) {
			switch ev.Kind {
			case EventToolStart:
				lastHeartbeat = time.Now()
				a.emit(Event{
					Kind:  EventSubagentStatus,
					Tool:  ev.Tool,
					Input: ev.Input,
					Text:  fmt.Sprintf("%s: step %d/%d · %s", role, ev.Step, maxSteps, ev.Tool),
				})
			case EventThinking, EventText:
				if ev.Step > 0 && time.Since(lastHeartbeat) >= 350*time.Millisecond {
					lastHeartbeat = time.Now()
					a.emit(Event{
						Kind: EventSubagentStatus,
						Text: fmt.Sprintf("%s: step %d/%d · thinking", role, ev.Step, maxSteps),
					})
				}
			}
		},
	})
	if err != nil {
		if wt != nil && wtMgr != nil {
			_ = wtMgr.Remove(context.Background(), wt.ID)
		}
		return tools.SubagentResult{}, err
	}

	turnRes, runErr := childAgent.RunTurn(ctx, taskPrompt)
	a.addUsage(turnRes.Usage)

	res := tools.SubagentResult{
		Role:       role,
		Isolation:  isolation,
		Summary:    strings.TrimSpace(turnRes.Text),
		Steps:      turnRes.Steps,
		Duration:   turnRes.Duration,
		StopReason: turnRes.StopReason,
		Usage:      turnRes.Usage,
	}

	if wt != nil && wtMgr != nil {
		res.WorktreeID = wt.ID
		res.Branch = wt.Branch
		res.WorktreePath = wt.Path
		inspectCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		sum, inspectErr := wtMgr.Inspect(inspectCtx, wt.ID, false)
		cancel()
		if inspectErr != nil {
			res.InspectError = inspectErr.Error()
		} else {
			res.ChangedFiles = sum.ChangedFiles
			res.IgnoredFiles = sum.IgnoredFiles
			res.DiffStat = sum.DiffStat
			if !sum.HasChanges && runErr == nil {
				if remErr := wtMgr.Remove(context.Background(), wt.ID); remErr == nil {
					res.WorktreeCleaned = true
				}
			}
		}
		if runErr != nil {
			if inspectErr != nil || (sum != nil && sum.HasChanges) {
				return res, fmt.Errorf("subagent failed (%w); worktree %s (branch %s) preserved", runErr, wt.ID, wt.Branch)
			}
			_ = wtMgr.Remove(context.Background(), wt.ID)
			return res, runErr
		}
	} else if runErr != nil {
		return res, runErr
	}

	if res.Summary == "" {
		res.Summary = "(subagent completed without text summary)"
	}
	return res, nil
}

func (a *Agent) buildChildPolicy(root string, mode security.Mode) (*security.Policy, error) {
	if a.tools != nil && a.tools.Policy() != nil {
		return a.tools.Policy().CloneForRoot(root, mode)
	}
	return security.NewPolicy(security.Options{
		Root: root,
		Mode: mode,
	})
}

func buildReadOnlySubagentPrompt(role, root, task string) string {
	return fmt.Sprintf(`You are a subagent acting as "%s" in read-only exploration mode on workspace %s.
Constraints:
- Do not modify files or call ask_user.
- Focus strictly on the delegated task, batch independent read-only searches/reads, and reply in plain text starting with <final> (do not call a tool named final) containing concise, factual findings with exact file paths, symbol names, and line references.

Delegated task:
%s`, role, root, task)
}

func buildWorktreeSubagentPrompt(role string, wt *worktree.Worktree, task string) string {
	return fmt.Sprintf(`You are a subagent acting as "%s" inside an isolated git worktree:
- Worktree path: %s
- Branch: %s (base commit %s)

Constraints:
- Work strictly inside this worktree directory; do not modify or inspect files outside it or use git -C / --git-dir to target the parent workspace.
- Do not call ask_user; resolve implementation details from the repository or note blockers in your final report.
- Make minimal, clean edits, run relevant verification tests/builds inside this worktree, and leave your changes in the worktree (you do not need to merge back to the main workspace).
- Keep your step budget in mind and reply in plain text starting with <final> (do not call a tool named final) summarizing files changed, verification commands run and their exact results, and any remaining caveats.

Delegated task:
%s`, role, wt.Path, wt.Branch, wt.BaseCommit, task)
}
