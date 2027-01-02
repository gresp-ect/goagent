// Package agent implements the multi-turn coding agent execution loop with
// native tool calling, session persistence, multi-tier context compaction/offloading,
// reactive overflow recovery, concurrent read batching, and Skills/MCP integration.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gocode/internal/contextctl"
	"gocode/internal/llm"
	"gocode/internal/security"
	"gocode/internal/session"
	"gocode/internal/skills"
	"gocode/internal/tools"
)

// EventKind identifies updates emitted to the TUI or CLI.
type EventKind string

const (
	EventThinking       EventKind = "thinking"
	EventThinkingDelta  EventKind = "thinking_delta"
	EventText           EventKind = "text"
	EventTextDelta      EventKind = "text_delta"
	EventStreamStatus   EventKind = "stream_status"
	EventToolStart      EventKind = "tool_start"
	EventToolEnd        EventKind = "tool_end"
	EventSubagentStatus EventKind = "subagent_status"
	EventAskUser        EventKind = "ask_user"
	EventCompacted      EventKind = "compacted"
	EventOffloaded      EventKind = "offloaded"
	EventContext        EventKind = "context"
)

// Stop reason values returned in TurnResult.StopReason.
const (
	StopDone         = "done"
	StopWaitingInput = "waiting_input"
	StopMaxSteps     = "max_steps"
	StopTokenBudget  = "token_budget"
	StopLoopDetected = "loop_detected"
	StopCanceled     = "canceled"
	StopError        = "error"
)

// Event carries a single update from the agent loop.
type Event struct {
	Kind    EventKind
	Step    int
	Text    string
	Tool    string
	Input   json.RawMessage
	Output  string
	IsError bool
	Elapsed time.Duration
	Usage   llm.Usage
	Context contextctl.Stats
	Ask     *tools.AskUserRequest
}

// Options configures an Agent.
type Options struct {
	Provider           llm.Provider
	Tools              *tools.Registry
	Skills             *skills.Registry
	Session            *session.Session
	Context            *contextctl.Controller
	MaxSteps           int
	MaxTurnTokens      int
	MaxTokens          int
	Temperature        float64
	PromptCache        bool
	CompactionMode     string // "auto" (default) | "llm" | "structural"
	DisableProjectDocs bool
	DisableSubagent    bool
	VerifyAfterEdit    bool
	CritiqueRounds     int
	OnEvent            func(Event)
}

// PendingAsk describes a clarification question that interrupted execution
// and is waiting for user input.
type PendingAsk struct {
	CallID  string
	Request tools.AskUserRequest
}

// TurnResult summarizes one user -> assistant turn.
type TurnResult struct {
	Text       string
	Steps      int
	Usage      llm.Usage
	Duration   time.Duration
	StopReason string
	PendingAsk *PendingAsk
	Context    contextctl.Stats
}

type pendingAskState struct {
	call             llm.ToolCall
	request          tools.AskUserRequest
	completedResults []llm.ToolResult
	skippedCalls     []llm.ToolCall
}

// Agent executes multi-turn coding workflows with persistent JSONL sessions.
type Agent struct {
	provider        llm.Provider
	tools           *tools.Registry
	skills          *skills.Registry
	session         *session.Session
	ctxCtl          *contextctl.Controller
	toolSpecs       []llm.ToolSpec
	specMode        string
	systemPrefix    string
	maxSteps        int
	maxTurnTokens   int
	maxTokens       int
	temperature     float64
	promptCache     bool
	compactionMode  string
	verifyAfterEdit bool
	critiqueRounds  int
	onEvent         func(Event)

	history           []llm.Message
	usageMu           sync.Mutex
	subagentApproveMu sync.Mutex
	totalUsage        llm.Usage
	pendingAsk        *pendingAskState
	tailStateDirty    bool
}

// New constructs an Agent and restores history and cumulative usage from opt.Session if present.
func New(opt Options) (*Agent, error) {
	if opt.Provider == nil {
		return nil, fmt.Errorf("agent: provider is required")
	}
	if opt.Tools == nil {
		return nil, fmt.Errorf("agent: tools registry is required")
	}
	maxSteps := opt.MaxSteps
	if maxSteps < 0 {
		maxSteps = 0
	}
	maxTurnTokens := opt.MaxTurnTokens
	if maxTurnTokens < 0 {
		maxTurnTokens = 0
	}
	maxTokens := opt.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 32768
	}
	ctxCtl := opt.Context
	if ctxCtl == nil {
		ctxCtl = contextctl.New(60000, "")
	}
	compMode := strings.ToLower(strings.TrimSpace(opt.CompactionMode))
	switch compMode {
	case "", "auto", "llm", "structural":
		if compMode == "" {
			compMode = "auto"
		}
	default:
		compMode = "auto"
	}

	critiqueRounds := opt.CritiqueRounds
	if critiqueRounds < 0 {
		critiqueRounds = 0
	}

	a := &Agent{
		provider:        opt.Provider,
		tools:           opt.Tools,
		skills:          opt.Skills,
		session:         opt.Session,
		ctxCtl:          ctxCtl,
		systemPrefix:    buildStaticSystemPrompt(opt.Tools.Root(), opt.Skills, !opt.DisableProjectDocs),
		maxSteps:        maxSteps,
		maxTurnTokens:   maxTurnTokens,
		maxTokens:       maxTokens,
		temperature:     opt.Temperature,
		promptCache:     opt.PromptCache,
		compactionMode:  compMode,
		verifyAfterEdit: opt.VerifyAfterEdit,
		critiqueRounds:  critiqueRounds,
		onEvent:         opt.OnEvent,
	}
	if !opt.DisableSubagent && opt.Tools.SubagentRunner() == nil {
		opt.Tools.SetSubagentRunner(a)
	}
	if !opt.DisableSubagent && !opt.DisableProjectDocs && !opt.Tools.MemoryEnabled() {
		opt.Tools.SetMemoryEnabled(true)
	}
	a.toolSpecs = opt.Tools.Specs()
	if opt.Tools.Policy() != nil {
		a.specMode = string(opt.Tools.Mode())
	}
	if a.session != nil {
		a.history = a.session.RebuildMessages()
		a.totalUsage = a.session.TotalUsage()
		a.repairDanglingToolCalls("Session interrupted before tool execution completed.")
	}
	a.restoreTodos(a.session)
	return a, nil
}

// RefreshTools updates the cached tool specifications (e.g. after MCP mount).
func (a *Agent) RefreshTools() {
	a.toolSpecs = a.tools.Specs()
	if a.tools.Policy() != nil {
		a.specMode = string(a.tools.Mode())
	}
}

func (a *Agent) syncToolsForMode() {
	mode := ""
	if a.tools.Policy() != nil {
		mode = string(a.tools.Mode())
	}
	if mode != a.specMode {
		a.toolSpecs = a.tools.Specs()
		a.specMode = mode
	}
}

func (a *Agent) restoreTodos(sess *session.Session) {
	if a.tools == nil {
		return
	}
	if sess == nil {
		a.tools.ClearTodos()
		a.tailStateDirty = false
		return
	}
	raw := sess.LatestTodosJSON()
	if len(raw) == 0 {
		a.tools.ClearTodos()
		a.tailStateDirty = false
		return
	}
	var todos []tools.TodoItem
	if json.Unmarshal(raw, &todos) == nil {
		a.tools.SetTodos(todos)
		a.tailStateDirty = len(todos) > 0
	}
}

// MaxSteps returns the per-turn step limit (0 means unlimited).
func (a *Agent) MaxSteps() int { return a.maxSteps }

// SetMaxSteps updates the per-turn step limit (<= 0 means unlimited).
func (a *Agent) SetMaxSteps(n int) {
	if n < 0 {
		n = 0
	}
	a.maxSteps = n
}

// MaxTurnTokens returns the per-turn token budget (0 means unlimited).
func (a *Agent) MaxTurnTokens() int { return a.maxTurnTokens }

// SetMaxTurnTokens updates the per-turn token budget (<= 0 means unlimited).
func (a *Agent) SetMaxTurnTokens(n int) {
	if n < 0 {
		n = 0
	}
	a.maxTurnTokens = n
}

// Session returns the active session (may be nil in stateless mode).
func (a *Agent) Session() *session.Session { return a.session }

// SetSession switches to another session and rebuilds active history and usage.
func (a *Agent) SetSession(sess *session.Session) {
	a.session = sess
	a.pendingAsk = nil
	if sess != nil {
		a.history = sess.RebuildMessages()
		a.totalUsage = sess.TotalUsage()
		a.repairDanglingToolCalls("Session interrupted before tool execution completed.")
	} else {
		a.history = nil
		a.totalUsage = llm.Usage{}
	}
	if a.ctxCtl != nil {
		a.ctxCtl.ResetUsage()
	}
	a.restoreTodos(sess)
	a.emit(Event{Kind: EventContext, Context: a.ContextStats()})
}

// Reset clears active in-memory history, pending clarification state, todos, and cumulative usage.
func (a *Agent) Reset() {
	a.history = nil
	a.pendingAsk = nil
	a.tailStateDirty = false
	a.totalUsage = llm.Usage{}
	if a.ctxCtl != nil {
		a.ctxCtl.ResetUsage()
	}
	if a.tools != nil {
		a.tools.ClearTodos()
	}
	if a.session != nil {
		_ = a.session.AppendTodo([]tools.TodoItem{})
	}
}

// PendingAsk returns the active clarification question waiting for user input, if any.
func (a *Agent) PendingAsk() *PendingAsk {
	if a.pendingAsk == nil {
		return nil
	}
	req := a.pendingAsk.request
	if len(req.Options) > 0 {
		req.Options = append([]string(nil), req.Options...)
	}
	return &PendingAsk{
		CallID:  a.pendingAsk.call.ID,
		Request: req,
	}
}

// CancelPendingAsk aborts any pending clarification question and closes out the
// interrupted tool_call/tool_result pair so conversation history stays valid.
func (a *Agent) CancelPendingAsk() error {
	if a.pendingAsk == nil {
		return nil
	}
	a.finishPendingAsk("Interrupted: user cancelled the clarification question.", true)
	return nil
}

// Usage returns cumulative token usage.
func (a *Agent) Usage() llm.Usage {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	return a.totalUsage
}

func (a *Agent) addUsage(u llm.Usage) {
	a.usageMu.Lock()
	a.totalUsage.Add(u)
	a.usageMu.Unlock()
}

// Messages returns the number of active messages in prompt context.
func (a *Agent) Messages() int { return len(a.history) }

// ContextStats returns current context usage (provider usage + tail estimate).
func (a *Agent) ContextStats() contextctl.Stats {
	return a.ctxCtl.Stats(a.effectiveSystemPrompt(), a.history, a.toolSpecs)
}

func (a *Agent) effectiveSystemPrompt() string {
	volatile := a.buildVolatileSystemPrompt(0)
	if volatile == "" {
		return a.systemPrefix
	}
	return a.systemPrefix + "\n\n" + volatile
}

// Compact manually triggers prune compaction + context folding and persists a checkpoint.
func (a *Agent) Compact() (string, error) {
	return a.CompactWithContext(context.Background())
}

// CompactWithContext runs multi-tier prune compaction and context folding
// (with LLM summarization when enabled, falling back to structural summary).
func (a *Agent) CompactWithContext(ctx context.Context) (string, error) {
	pruned, saved := a.ctxCtl.PruneToFit(a.effectiveSystemPrompt(), a.history, a.toolSpecs)
	a.history = pruned
	summary, folded, dropped := a.ctxCtl.AdaptiveFold(a.history, a.makeSummarizer(ctx))
	if dropped > 0 {
		a.history = folded
		if a.session != nil {
			_ = a.session.AppendCompact(summary, dropped)
		}
		a.emit(Event{Kind: EventCompacted, Text: fmt.Sprintf("folded %d messages (pruned %d chars)", dropped, saved)})
		a.emit(Event{Kind: EventContext, Context: a.ContextStats()})
		return fmt.Sprintf("folded %d messages, pruned %d chars", dropped, saved), nil
	}
	if saved > 0 {
		a.emit(Event{Kind: EventCompacted, Text: fmt.Sprintf("pruned %d chars from old tool outputs", saved)})
		a.emit(Event{Kind: EventContext, Context: a.ContextStats()})
		return fmt.Sprintf("pruned %d chars", saved), nil
	}
	return "nothing to compact yet", nil
}

// RunTurn processes one user message through the model -> tool -> model loop
// until the model replies without tool calls, ask_user interrupts for input,
// maxSteps/tokenBudget is reached, or ctx cancels.
func (a *Agent) RunTurn(ctx context.Context, userText string) (TurnResult, error) {
	if a.pendingAsk != nil {
		a.finishPendingAsk("Interrupted: user started a new request before answering.", true)
	}
	a.repairDanglingToolCalls("Previous turn was interrupted before tool execution completed.")

	start := time.Now()
	content := userText
	if a.tailStateDirty {
		if note := a.buildTailStateNotice(0, true, true); note != "" {
			content = strings.TrimSpace(content) + "\n\n[session state]\n" + note
		}
		a.tailStateDirty = false
	}
	var pendingUserMsg *llm.Message
	userMsg := llm.Message{Role: llm.RoleUser, Content: content}
	a.history = append(a.history, userMsg)
	if a.session != nil {
		if a.session.Title == "New session" {
			title := strings.TrimSpace(strings.ReplaceAll(userText, "\n", " "))
			if len([]rune(title)) > 48 {
				title = string([]rune(title)[:48]) + "…"
			}
			_ = a.session.Rename(title)
		}
		// Defer persisting userMsg until step 1 gets a valid response so failed
		// step-1 API attempts (which roll back a.history) do not leave duplicate
		// orphaned user messages in the JSONL session log.
		cp := userMsg
		pendingUserMsg = &cp
	}

	return a.runLoop(ctx, start, pendingUserMsg)
}

// ResumeAsk supplies the user's answer to a pending ask_user clarification
// question and resumes execution.
func (a *Agent) ResumeAsk(ctx context.Context, rawAnswer string) (TurnResult, error) {
	if a.pendingAsk == nil {
		return TurnResult{StopReason: StopError, Context: a.ContextStats()}, fmt.Errorf("agent: no pending clarification question")
	}
	ans := tools.ResolveAskAnswer(rawAnswer, a.pendingAsk.request)
	if strings.TrimSpace(ans) == "" {
		return TurnResult{
			StopReason: StopWaitingInput,
			PendingAsk: a.PendingAsk(),
			Context:    a.ContextStats(),
		}, fmt.Errorf("agent: clarification answer must not be empty")
	}

	a.finishPendingAsk("User answer: "+ans, false)
	return a.runLoop(ctx, time.Now(), nil)
}

func (a *Agent) finishPendingAsk(askOutput string, isErr bool) {
	p := a.pendingAsk
	if p == nil {
		return
	}
	a.pendingAsk = nil

	results := append([]llm.ToolResult(nil), p.completedResults...)
	results = append(results, llm.ToolResult{
		ToolCallID: p.call.ID,
		Name:       p.call.Name,
		Content:    askOutput,
		IsError:    isErr,
	})
	a.emit(Event{
		Kind:    EventToolEnd,
		Tool:    p.call.Name,
		Input:   p.call.Input,
		Output:  askOutput,
		IsError: isErr,
	})

	skipReason := "Skipped: execution was interrupted by ask_user to wait for user input. Re-issue if still needed."
	if isErr {
		skipReason = "Skipped: clarification was interrupted before executing remaining tools."
	}
	for _, skipped := range p.skippedCalls {
		results = append(results, llm.ToolResult{
			ToolCallID: skipped.ID,
			Name:       skipped.Name,
			Content:    skipReason,
			IsError:    true,
		})
	}

	toolMsg := llm.Message{Role: llm.RoleUser, ToolResults: results}
	a.history = append(a.history, toolMsg)
	if a.session != nil {
		_ = a.session.AppendMessage(toolMsg)
	}
	a.emit(Event{Kind: EventContext, Context: a.ContextStats()})
}

func (a *Agent) repairDanglingToolCalls(reason string) {
	if len(a.history) == 0 {
		return
	}
	last := a.history[len(a.history)-1]
	if last.Role != llm.RoleAssistant || len(last.ToolCalls) == 0 {
		return
	}
	results := make([]llm.ToolResult, 0, len(last.ToolCalls))
	for _, tc := range last.ToolCalls {
		results = append(results, llm.ToolResult{
			ToolCallID: tc.ID,
			Name:       tc.Name,
			Content:    reason,
			IsError:    true,
		})
	}
	toolMsg := llm.Message{Role: llm.RoleUser, ToolResults: results}
	a.history = append(a.history, toolMsg)
	if a.session != nil {
		_ = a.session.AppendMessage(toolMsg)
	}
}

type readTrackerEntry struct {
	path  string
	count int
}

func (a *Agent) runLoop(ctx context.Context, start time.Time, pendingUserMsg *llm.Message) (TurnResult, error) {
	var turnUsage llm.Usage
	var lastText string
	var recentSigs []string
	seenReads := a.seedSeenReads(a.history)
	cycleStrikes := 0
	dupReadBlocked := 0
	consecutiveErrorSteps := 0
	everMutated := false
	dirtySinceVerify := false
	progressContinuations := 0
	emptyRetries := 0
	thinkingRetries := 0
	thinkingEffortOverride := ""
	stepsSinceTodo := 0
	todoRemindersSent := 0
	todoReminderGap := 6
	lastTodoReminderTokens := 0
	verifyNudges := 0
	critiqueCount := 0
	editCounts := make(map[string]int)
	polishWarned := false
	stepWarned := false

	finishTurn := func(steps int, reason string) TurnResult {
		dur := time.Since(start)
		if a.session != nil && (turnUsage.Total() > 0 || steps > 0) {
			_ = a.session.AppendUsage(session.UsageRecord{
				Usage:      turnUsage,
				Steps:      steps,
				DurationMs: dur.Milliseconds(),
				StopReason: reason,
			})
		}
		return TurnResult{
			Text:       lastText,
			Steps:      steps,
			Usage:      turnUsage,
			Duration:   dur,
			StopReason: reason,
			Context:    a.ContextStats(),
		}
	}

	for step := 1; a.maxSteps <= 0 || step <= a.maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return TurnResult{Text: lastText, Steps: step - 1, Usage: turnUsage, Duration: time.Since(start), StopReason: StopCanceled, Context: a.ContextStats()}, err
		}
		if step > 1 && a.maxTurnTokens > 0 && turnUsage.Total() >= a.maxTurnTokens {
			a.finalizeWithoutTools(ctx, step-1, "Turn token budget reached. Provide a concise final summary of what you completed, key findings, and any remaining next steps in plain text without calling tools.", &turnUsage, &lastText)
			return finishTurn(step-1, StopTokenBudget), nil
		}

		if a.maybeAutoCompact(ctx, step) {
			seenReads = a.seedSeenReads(a.history)
		}
		a.syncToolsForMode()
		a.emit(Event{Kind: EventContext, Step: step, Context: a.ContextStats()})

		resp, compacted, err := a.completeWithOverflowRecovery(ctx, step, turnUsage.Total(), thinkingEffortOverride)
		if compacted {
			seenReads = a.seedSeenReads(a.history)
		}
		if err != nil {
			if step == 1 && len(a.history) > 0 {
				last := a.history[len(a.history)-1]
				if last.Role == llm.RoleUser && len(last.ToolResults) == 0 {
					a.history = a.history[:len(a.history)-1]
				}
			}
			return TurnResult{Text: lastText, Steps: step - 1, Usage: turnUsage, Duration: time.Since(start), StopReason: StopError, Context: a.ContextStats()}, err
		}
		if pendingUserMsg != nil && a.session != nil {
			_ = a.session.AppendMessage(*pendingUserMsg)
			pendingUserMsg = nil
		}

		turnUsage.Add(resp.Usage)
		a.addUsage(resp.Usage)

		kind, cleanContent := parseResponseTag(resp.Content)
		asstMsg := llm.Message{
			Role:      llm.RoleAssistant,
			Content:   cleanContent,
			Thinking:  resp.Thinking,
			ToolCalls: resp.ToolCalls,
		}

		// Empty replies: recover pause_turn / thinking max_tokens and transient
		// empty responses before giving up (lightweight continuation protocol).
		if cleanContent == "" && len(resp.ToolCalls) == 0 {
			if kind == "final" {
				return finishTurn(step, StopDone), nil
			}
			if isRecoverableThinkingStop(resp) && thinkingRetries < 3 {
				thinkingRetries++
				thinkingEffortOverride = thinkingEffortForRetry(thinkingRetries)
				if resp.StopReason == "max_tokens" {
					a.appendUserNotice("Your previous response hit max_tokens during thinking before producing a tool call or reply. Keep your reasoning brief and immediately emit a concise tool call (for large files, write a compact file or skeleton first and refine incrementally with edit_file) or an explicit <final> answer if complete.")
				} else {
					a.appendUserNotice("Your previous response was interrupted during thinking. Resume immediately and continue with the next concrete tool call, code change, or an explicit <final> answer only if the task is complete.")
				}
				continue
			}
			if emptyRetries < 2 {
				emptyRetries++
				a.appendUserNotice("Your last response was empty. Continue immediately with concrete tool calls, code changes, or an explicit <final> answer only if the task is complete.")
				continue
			}
			fallback := "模型返回空响应，已停止当前回合。请重试，或要求模型继续。"
			fallbackMsg := llm.Message{Role: llm.RoleAssistant, Content: fallback}
			a.history = append(a.history, fallbackMsg)
			if a.session != nil {
				_ = a.session.AppendMessage(fallbackMsg)
			}
			lastText = fallback
			a.emit(Event{Kind: EventText, Step: step, Text: fallback, Usage: resp.Usage})
			return finishTurn(step, StopDone), nil
		}
		thinkingRetries = 0
		thinkingEffortOverride = ""
		emptyRetries = 0

		a.history = append(a.history, asstMsg)
		if a.session != nil {
			_ = a.session.AppendMessage(asstMsg)
		}
		if thinking := strings.TrimSpace(resp.Thinking); thinking != "" {
			a.emit(Event{Kind: EventThinking, Step: step, Text: thinking, Usage: resp.Usage})
		}
		if text := strings.TrimSpace(cleanContent); text != "" {
			lastText = text
			a.emit(Event{Kind: EventText, Step: step, Text: text, Usage: resp.Usage})
		}

		st := a.ContextStats()
		a.emit(Event{Kind: EventContext, Step: step, Context: st, Usage: resp.Usage, Elapsed: resp.Latency})

		if len(resp.ToolCalls) == 0 {
			if kind == "progress" && progressContinuations < 6 {
				progressContinuations++
				a.appendUserNotice("Continue immediately from your progress update with concrete tool calls, code changes, or an explicit <final> answer only if the task is complete.")
				continue
			}
			canGate := (a.tools.Policy() == nil || a.tools.Mode() != security.ModePlan) &&
				!looksLikeClarifyingQuestion(cleanContent) &&
				(a.maxSteps <= 0 || step < a.maxSteps-1) &&
				(a.maxTurnTokens <= 0 || turnUsage.Total()*100/a.maxTurnTokens < 85)
			if a.verifyAfterEdit && canGate && dirtySinceVerify && verifyNudges < 2 {
				verifyNudges++
				a.appendUserNotice("You modified files without running a real verification command (such as tests, build, or linter; file utilities like dir/copy/echo do not count) since your last edit. Verify your changes now, then reply in plain text starting with <final> (do not call a tool named final).")
				continue
			}
			if a.verifyAfterEdit && canGate && everMutated && critiqueCount < a.critiqueRounds {
				critiqueCount++
				a.appendUserNotice(buildCodeCritiquePrompt())
				continue
			}
			return finishTurn(step, StopDone), nil
		}

		sig := toolCallSignature(resp.ToolCalls)
		if sig != "" {
			recentSigs = append(recentSigs, sig)
			if len(recentSigs) > 32 {
				recentSigs = recentSigs[len(recentSigs)-32:]
			}
		}
		cyclePeriod, cycleReps := detectToolCycle(recentSigs)
		shouldNudge := (cyclePeriod == 1 && cycleReps == 3) || (cyclePeriod >= 2 && cycleReps >= 2 && cycleStrikes == 0)
		if cyclePeriod >= 2 && cycleReps >= 2 {
			cycleStrikes++
		} else if cyclePeriod == 0 {
			cycleStrikes = 0
		}
		shouldAbortLoop := (cyclePeriod == 1 && cycleReps >= 4) || (cyclePeriod >= 2 && cycleStrikes >= 2) || dupReadBlocked >= 4
		if shouldAbortLoop {
			abortResults := make([]llm.ToolResult, 0, len(resp.ToolCalls))
			for _, call := range resp.ToolCalls {
				abortResults = append(abortResults, llm.ToolResult{
					ToolCallID: call.ID,
					Name:       call.Name,
					Content:    "Aborted: repetitive tool-call cycle detected without forward progress.",
					IsError:    true,
				})
			}
			toolMsg := llm.Message{Role: llm.RoleUser, ToolResults: abortResults}
			a.history = append(a.history, toolMsg)
			if a.session != nil {
				_ = a.session.AppendMessage(toolMsg)
			}
			a.finalizeWithoutTools(ctx, step, "Repetitive tool-call cycle detected. Summarize what you have already found and completed so far, plus what remains, in plain text without requesting tools.", &turnUsage, &lastText)
			return finishTurn(step, StopLoopDetected), nil
		}

		execRes := a.executeToolBatch(ctx, step, resp.ToolCalls, seenReads)
		if a.ctxCtl != nil && a.ctxCtl.MaxBatchToolBytes > 0 {
			if clippedIDs := a.clipBatchWithOffload(step, a.sessionID(), execRes.results, a.ctxCtl.MaxBatchToolBytes); len(clippedIDs) > 0 {
				forgetReadCalls(seenReads, resp.ToolCalls, clippedIDs)
			}
		}
		dupReadBlocked += execRes.dupReadBlocked
		maxEditCount := 0
		if len(execRes.mutatedPaths) > 0 {
			everMutated = true
			dupReadBlocked = 0
			for _, p := range execRes.mutatedPaths {
				if p != "<file>" && p != "<worktree>" {
					editCounts[p]++
					if editCounts[p] > maxEditCount {
						maxEditCount = editCounts[p]
					}
				}
			}
		}
		if execRes.requiresVerify {
			dirtySinceVerify = true
		}
		if execRes.ranVerificationCmd {
			dirtySinceVerify = false
			dupReadBlocked = 0
		}
		if execRes.pendingAsk != nil {
			a.pendingAsk = execRes.pendingAsk
			return TurnResult{
				Text:       lastText,
				Steps:      step,
				Usage:      turnUsage,
				Duration:   time.Since(start),
				StopReason: StopWaitingInput,
				PendingAsk: &PendingAsk{CallID: execRes.pendingAsk.call.ID, Request: execRes.pendingAsk.request},
				Context:    a.ContextStats(),
			}, nil
		}
		if execRes.canceledErr != nil {
			toolMsg := llm.Message{Role: llm.RoleUser, ToolResults: execRes.results}
			a.history = append(a.history, toolMsg)
			if a.session != nil {
				_ = a.session.AppendMessage(toolMsg)
			}
			return TurnResult{Text: lastText, Steps: step, Usage: turnUsage, Duration: time.Since(start), StopReason: StopCanceled, Context: a.ContextStats()}, execRes.canceledErr
		}

		if execRes.allErrors && len(execRes.results) > 0 {
			consecutiveErrorSteps++
		} else if len(execRes.results) > 0 {
			consecutiveErrorSteps = 0
		}

		if consecutiveErrorSteps >= 7 {
			toolMsg := llm.Message{Role: llm.RoleUser, ToolResults: execRes.results}
			a.history = append(a.history, toolMsg)
			if a.session != nil {
				_ = a.session.AppendMessage(toolMsg)
			}
			a.finalizeWithoutTools(ctx, step, "Repeated consecutive tool errors prevented progress. Summarize what you attempted, the blockers encountered, and concrete next steps without requesting tools.", &turnUsage, &lastText)
			return finishTurn(step, StopLoopDetected), nil
		}

		toolMsg := llm.Message{Role: llm.RoleUser, ToolResults: execRes.results}
		switch {
		case shouldNudge:
			toolMsg.Content = fmt.Sprintf("[system notice] You are repeating a %d-step tool-call pattern. Stop re-reading or repeating the same calls; synthesize what you found, update todo_write, and move forward or give your final response.", cyclePeriod)
		case consecutiveErrorSteps == 4:
			toolMsg.Content = "[system notice] Multiple consecutive tool calls failed. Stop repeating failing calls; carefully review the error messages, re-read the target file lines if an edit mismatched, and adjust your approach."
		}
		if execRes.todosUpdated {
			stepsSinceTodo = 0
			todoReminderGap = 6
		} else if hasOpenTodos(a.tools.Todos()) {
			stepsSinceTodo++
		} else {
			stepsSinceTodo = 0
		}
		needTodoAdvanceReminder := !execRes.todosUpdated && hasOpenTodos(a.tools.Todos()) &&
			todoRemindersSent < 2 &&
			stepsSinceTodo >= todoReminderGap &&
			(todoReminderGap == 6 || turnUsage.Total()-lastTodoReminderTokens >= 1500)
		includeBudgetWarn := a.maxTurnTokens > 0 && turnUsage.Total() > 0 && turnUsage.Total()*100/a.maxTurnTokens >= 85
		if execRes.todosUpdated || a.tailStateDirty || includeBudgetWarn {
			if note := a.buildTailStateNotice(turnUsage.Total(), execRes.todosUpdated || a.tailStateDirty, len(execRes.mutatedPaths) > 0); note != "" {
				if toolMsg.Content != "" {
					toolMsg.Content += "\n\n[session state]\n" + note
				} else {
					toolMsg.Content = "[session state]\n" + note
				}
			}
			a.tailStateDirty = false
		}
		if needTodoAdvanceReminder {
			stepsSinceTodo = 0
			todoRemindersSent++
			todoReminderGap = min(14, todoReminderGap+4)
			lastTodoReminderTokens = turnUsage.Total()
			rem := "[todo reminder] You have executed several steps without updating todo_write. Update todo_write now to mark completed milestone(s) as completed and the active milestone as in_progress."
			if toolMsg.Content != "" {
				toolMsg.Content += "\n\n" + rem
			} else {
				toolMsg.Content = rem
			}
		}
		if !polishWarned && maxEditCount >= 12 {
			polishWarned = true
			warn := fmt.Sprintf("[efficiency notice] You have edited the same file %d time(s) in this turn. Batch related changes with edit_file's 'edits' array when possible to reduce churn, and keep verifying concrete defects.", maxEditCount)
			if toolMsg.Content != "" {
				toolMsg.Content += "\n\n" + warn
			} else {
				toolMsg.Content = warn
			}
		}
		if !stepWarned && a.maxSteps >= 10 && step >= (a.maxSteps*4)/5 && step < a.maxSteps {
			stepWarned = true
			warn := fmt.Sprintf("[step budget notice] Step %d/%d reached. Wrap up cleanly, verify once, and respond in plain text starting with <final> (do not call a tool named final).", step, a.maxSteps)
			if toolMsg.Content != "" {
				toolMsg.Content += "\n\n" + warn
			} else {
				toolMsg.Content = warn
			}
		}
		a.history = append(a.history, toolMsg)
		if a.session != nil {
			_ = a.session.AppendMessage(toolMsg)
		}

		if a.maxSteps > 0 && step >= a.maxSteps {
			a.finalizeWithoutTools(ctx, step, "Step limit reached. Provide a concise final summary of what you completed, key findings, and any remaining next steps in plain text without calling tools.", &turnUsage, &lastText)
			return finishTurn(step, StopMaxSteps), nil
		}
	}

	return finishTurn(a.maxSteps, StopMaxSteps), nil
}

func (a *Agent) completeWithOverflowRecovery(ctx context.Context, step, turnTokens int, thinkingEffortOverride string) (*llm.Response, bool, error) {
	compacted := false
	for attempt := 0; attempt < 3; attempt++ {
		req := llm.Request{
			SystemPrefix:   a.systemPrefix,
			System:         a.buildVolatileSystemPrompt(turnTokens),
			Messages:       a.history,
			Tools:          a.toolSpecs,
			MaxTokens:      a.maxTokens,
			Temperature:    a.temperature,
			PromptCache:    a.promptCache,
			ThinkingEffort: thinkingEffortOverride,
		}
		estPrompt := llm.EstimateRequest(req)
		msgCountBefore := len(a.history)
		resp, err := llm.CompleteWithStream(ctx, a.provider, req, a.makeStreamCallback(step))
		if err == nil {
			a.ctxCtl.RecordUsage(resp.Usage, msgCountBefore)
			a.ctxCtl.RecordCalibrationFromUsage(estPrompt, resp.Usage)
			return resp, compacted, nil
		}
		if attempt < 2 && llm.IsContextOverflow(err) && a.emergencyCompact(step) {
			compacted = true
			continue
		}
		return nil, compacted, err
	}
	return nil, compacted, fmt.Errorf("agent: unreachable completion retry loop")
}

// makeStreamCallback coalesces SSE deltas so the TUI gets smooth real-time
// thinking, text, and tool-argument progress without flooding the event channel.
func (a *Agent) makeStreamCallback(step int) llm.StreamCallback {
	if a.onEvent == nil {
		return nil
	}
	var (
		thinkBuf       strings.Builder
		textBuf        strings.Builder
		tagPrefix      strings.Builder
		tagResolved    bool
		lastThinkFlush time.Time
		lastTextFlush  time.Time
		lastToolFlush  time.Time
		lastToolName   string
		lastToolBytes  int
	)
	flushThink := func(force bool) {
		if thinkBuf.Len() == 0 {
			return
		}
		if force || thinkBuf.Len() >= 256 || time.Since(lastThinkFlush) >= 60*time.Millisecond {
			a.emit(Event{Kind: EventThinkingDelta, Step: step, Text: thinkBuf.String()})
			thinkBuf.Reset()
			lastThinkFlush = time.Now()
		}
	}
	flushText := func(force bool) {
		if textBuf.Len() == 0 {
			return
		}
		if force || textBuf.Len() >= 256 || time.Since(lastTextFlush) >= 60*time.Millisecond {
			a.emit(Event{Kind: EventTextDelta, Step: step, Text: textBuf.String()})
			textBuf.Reset()
			lastTextFlush = time.Now()
		}
	}
	return func(ev llm.StreamEvent) {
		switch ev.Kind {
		case llm.StreamThinking:
			if ev.Text == "" {
				return
			}
			thinkBuf.WriteString(ev.Text)
			flushThink(false)
		case llm.StreamText:
			if ev.Text == "" {
				return
			}
			if !tagResolved {
				tagPrefix.WriteString(ev.Text)
				s := strings.TrimLeft(tagPrefix.String(), " \t\r\n")
				if s == "" {
					return
				}
				if strings.HasPrefix(s, "<progress>") {
					tagResolved = true
					rest := strings.TrimLeft(strings.TrimPrefix(s, "<progress>"), " \t\r\n")
					if rest != "" {
						textBuf.WriteString(rest)
					}
				} else if strings.HasPrefix(s, "<final>") {
					tagResolved = true
					rest := strings.TrimLeft(strings.TrimPrefix(s, "<final>"), " \t\r\n")
					if rest != "" {
						textBuf.WriteString(rest)
					}
				} else if strings.HasPrefix("<progress>", s) || strings.HasPrefix("<final>", s) {
					return
				} else {
					tagResolved = true
					textBuf.WriteString(tagPrefix.String())
				}
				tagPrefix.Reset()
			} else {
				textBuf.WriteString(ev.Text)
			}
			flushText(false)
		case llm.StreamToolDelta:
			// Flush any buffered thinking/text before switching to tool progress.
			flushThink(true)
			flushText(true)
			name := ev.ToolName
			if name == "" {
				name = "tool"
			}
			changedTool := name != lastToolName
			if changedTool || ev.ToolBytes-lastToolBytes >= 2048 || time.Since(lastToolFlush) >= 100*time.Millisecond {
				lastToolName = name
				lastToolBytes = ev.ToolBytes
				lastToolFlush = time.Now()
				label := name
				if ev.ToolBytes > 0 {
					label = fmt.Sprintf("%s · %s", name, formatStreamBytes(ev.ToolBytes))
				}
				a.emit(Event{Kind: EventStreamStatus, Step: step, Text: label})
			}
		}
	}
}

func formatStreamBytes(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KB", float64(n)/1024.0)
}

type batchExecResult struct {
	results            []llm.ToolResult
	dupReadBlocked     int
	sawAnyResult       bool
	todosUpdated       bool
	mutatedPaths       []string
	requiresVerify     bool
	ranVerificationCmd bool
	allErrors          bool
	pendingAsk         *pendingAskState
	canceledErr        error
}

func (a *Agent) executeToolBatch(ctx context.Context, step int, calls []llm.ToolCall, seenReads map[string]*readTrackerEntry) batchExecResult {
	var out batchExecResult
	out.results = make([]llm.ToolResult, 0, len(calls))

	sessID := ""
	if a.session != nil {
		sessID = a.session.ID
	}

	for idx := 0; idx < len(calls); {
		if err := ctx.Err(); err != nil {
			for _, rem := range calls[idx:] {
				out.results = append(out.results, llm.ToolResult{
					ToolCallID: rem.ID,
					Name:       rem.Name,
					Content:    "Canceled before execution.",
					IsError:    true,
				})
			}
			out.canceledErr = err
			return out
		}

		// Collect maximal contiguous run of pure read-only, non-approval calls.
		runEnd := idx
		for runEnd < len(calls) && a.canRunConcurrently(calls[runEnd]) {
			runEnd++
		}
		if runEnd-idx >= 2 {
			a.runConcurrentReadSlice(ctx, step, sessID, calls[idx:runEnd], seenReads, &out)
			idx = runEnd
			continue
		}

		call := calls[idx]
		idx++

		if call.Name == "ask_user" {
			askReq, parseErr := tools.ParseAskUserRequest(call.Input)
			if parseErr != nil {
				msg := parseErr.Error()
				a.emit(Event{Kind: EventToolStart, Step: step, Tool: call.Name, Input: call.Input})
				a.emit(Event{Kind: EventToolEnd, Step: step, Tool: call.Name, Input: call.Input, Output: msg, IsError: true})
				out.results = append(out.results, llm.ToolResult{
					ToolCallID: call.ID,
					Name:       call.Name,
					Content:    msg,
					IsError:    true,
				})
				continue
			}
			a.emit(Event{Kind: EventToolStart, Step: step, Tool: call.Name, Input: call.Input})
			a.emit(Event{Kind: EventAskUser, Step: step, Tool: call.Name, Input: call.Input, Ask: &askReq})
			out.pendingAsk = &pendingAskState{
				call:             call,
				request:          askReq,
				completedResults: out.results,
				skippedCalls:     append([]llm.ToolCall(nil), calls[idx:]...),
			}
			return out
		}

		a.emit(Event{Kind: EventToolStart, Step: step, Tool: call.Name, Input: call.Input})
		if call.Name == "read_file" {
			rKey := canonicalReadKey(call.Input)
			if ent := seenReads[rKey]; ent != nil && ent.count >= 2 {
				ent.count++
				out.dupReadBlocked++
				msg := "[already read multiple times in this turn with no intervening file edits; do not re-read unmodified files—use your earlier findings or move on to the next task and update todo_write]"
				a.emit(Event{Kind: EventToolEnd, Step: step, Tool: call.Name, Input: call.Input, Output: msg, IsError: false})
				out.results = append(out.results, llm.ToolResult{
					ToolCallID: call.ID,
					Name:       call.Name,
					Content:    msg,
					IsError:    false,
				})
				continue
			}
		}

		t0 := time.Now()
		resOut, isErr := a.tools.Execute(ctx, call.Name, call.Input)
		elapsed := time.Since(t0)
		out.sawAnyResult = true

		if call.Name == "read_file" && !isErr {
			recordReadSuccess(seenReads, call.Input)
		} else if !isErr {
			a.invalidateReadsAfterMutation(call.Name, call.Input, seenReads, resOut, &out)
		}
		if call.Name == "todo_write" && !isErr {
			out.todosUpdated = true
			if a.session != nil {
				_ = a.session.AppendTodo(a.tools.Todos())
			}
		}

		resOut = a.maybeOffloadResult(step, sessID, call, resOut, isErr)
		a.emit(Event{Kind: EventToolEnd, Step: step, Tool: call.Name, Input: call.Input, Output: resOut, IsError: isErr, Elapsed: elapsed})
		out.results = append(out.results, llm.ToolResult{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    resOut,
			IsError:    isErr,
		})
	}

	out.allErrors = len(out.results) > 0
	for _, r := range out.results {
		if !r.IsError {
			out.allErrors = false
			break
		}
	}
	return out
}

func (a *Agent) runConcurrentReadSlice(ctx context.Context, step int, sessID string, slice []llm.ToolCall, seenReads map[string]*readTrackerEntry, out *batchExecResult) {
	type itemResult struct {
		deduped bool
		output  string
		isErr   bool
		elapsed time.Duration
	}
	results := make([]itemResult, len(slice))
	toRun := make([]int, 0, len(slice))

	for i, call := range slice {
		a.emit(Event{Kind: EventToolStart, Step: step, Tool: call.Name, Input: call.Input})
		if call.Name == "read_file" {
			rKey := canonicalReadKey(call.Input)
			if ent := seenReads[rKey]; ent != nil && ent.count >= 2 {
				ent.count++
				out.dupReadBlocked++
				results[i] = itemResult{
					deduped: true,
					output:  "[already read multiple times in this turn with no intervening file edits; do not re-read unmodified files—use your earlier findings or move on to the next task and update todo_write]",
				}
				continue
			}
		}
		toRun = append(toRun, i)
	}

	if len(toRun) > 0 {
		const maxWorkers = 6
		sem := make(chan struct{}, maxWorkers)
		var wg sync.WaitGroup
		for _, idx := range toRun {
			wg.Add(1)
			go func(pos int, c llm.ToolCall) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				t0 := time.Now()
				resOut, isErr := a.tools.Execute(ctx, c.Name, c.Input)
				results[pos] = itemResult{
					output:  resOut,
					isErr:   isErr,
					elapsed: time.Since(t0),
				}
			}(idx, slice[idx])
		}
		wg.Wait()
	}

	for i, call := range slice {
		r := results[i]
		if !r.deduped {
			out.sawAnyResult = true
			if call.Name == "read_file" && !r.isErr {
				recordReadSuccess(seenReads, call.Input)
			}
			r.output = a.maybeOffloadResult(step, sessID, call, r.output, r.isErr)
		}
		a.emit(Event{Kind: EventToolEnd, Step: step, Tool: call.Name, Input: call.Input, Output: r.output, IsError: r.isErr, Elapsed: r.elapsed})
		out.results = append(out.results, llm.ToolResult{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    r.output,
			IsError:    r.isErr,
		})
	}
}

func (a *Agent) isReadOnlyRunCommand(input json.RawMessage) bool {
	if a.tools == nil || a.tools.Policy() == nil {
		return false
	}
	var args struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Workdir string   `json:"workdir"`
	}
	if json.Unmarshal(input, &args) != nil || strings.TrimSpace(args.Command) == "" {
		return false
	}
	dir := a.tools.Root()
	if strings.TrimSpace(args.Workdir) != "" {
		resolved, wRev := a.tools.Policy().ReviewReadPath(args.Workdir)
		if wRev.Decision != security.DecisionAllow {
			return false
		}
		dir = resolved
	}
	cmdName := strings.TrimSpace(args.Command)
	cmdArgs := args.Args
	shellSnippet := false
	if len(cmdArgs) == 0 {
		cmdName, cmdArgs, shellSnippet = security.SplitCommandLine(cmdName)
	}
	return a.tools.Policy().IsPureReadOnlyCommand(cmdName, cmdArgs, dir, shellSnippet)
}

func (a *Agent) sessionID() string {
	if a.session != nil {
		return a.session.ID
	}
	return "turn"
}

func (a *Agent) clipBatchWithOffload(step int, sessID string, results []llm.ToolResult, maxBatchBytes int) map[string]bool {
	if maxBatchBytes <= 0 || len(results) <= 1 || a.ctxCtl == nil {
		return nil
	}
	originals := make([]string, len(results))
	for i := range results {
		originals[i] = results[i].Content
	}
	clipped := contextctl.ClipBatchToolResults(results, maxBatchBytes)
	if clipped == 0 {
		return nil
	}
	clippedIDs := make(map[string]bool, clipped)
	for i := range results {
		if results[i].Content == originals[i] {
			continue
		}
		clippedIDs[results[i].ToolCallID] = true
		if a.ctxCtl.OffloadDir == "" {
			continue
		}
		// Persist the full unclipped output so the model can still inspect any omitted lines.
		if _, offPath, err := a.ctxCtl.OffloadToolOutput(sessID, results[i].ToolCallID+"-batch", results[i].Name, originals[i]); err == nil && offPath != "" {
			results[i].Content += fmt.Sprintf("\n(full output saved to %s)", offPath)
			if a.session != nil {
				_ = a.session.AppendToolOutputRef(results[i].ToolCallID, results[i].Name, offPath, len(originals[i]))
			}
			a.emit(Event{Kind: EventOffloaded, Step: step, Tool: results[i].Name, Text: fmt.Sprintf("batch %dB → %s", len(originals[i]), offPath)})
		}
	}
	return clippedIDs
}

func forgetReadCalls(seenReads map[string]*readTrackerEntry, calls []llm.ToolCall, clippedIDs map[string]bool) {
	if len(seenReads) == 0 || len(clippedIDs) == 0 {
		return
	}
	for _, tc := range calls {
		if tc.Name == "read_file" && clippedIDs[tc.ID] {
			delete(seenReads, canonicalReadKey(tc.Input))
		}
	}
}

func (a *Agent) canRunConcurrently(call llm.ToolCall) bool {
	switch call.Name {
	case "list_files", "grep_files", "web_fetch", "web_search":
		return true
	case "read_file":
		if a.tools.Policy() == nil {
			return true
		}
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(call.Input, &args) != nil {
			return false
		}
		_, rev := a.tools.Policy().ReviewReadPath(args.Path)
		return rev.Decision == security.DecisionAllow
	case "run_command":
		return a.isReadOnlyRunCommand(call.Input)
	case "spawn_subagent":
		var args struct {
			Isolation string `json:"isolation"`
		}
		if json.Unmarshal(call.Input, &args) != nil {
			return false
		}
		iso := strings.ToLower(strings.TrimSpace(args.Isolation))
		if iso == "" || iso == "readonly" {
			return true
		}
		if iso == "worktree" && a.tools.Policy() != nil {
			m := a.tools.Mode()
			return m == security.ModeAutoEdit || m == security.ModeAuto || m == security.ModeYolo
		}
		return false
	}
	return false
}

func (a *Agent) maybeOffloadResult(step int, sessID string, call llm.ToolCall, out string, isErr bool) string {
	if isErr {
		if a.ctxCtl.MaxToolOutBytes > 0 && len(out) > a.ctxCtl.MaxToolOutBytes {
			half := max(120, a.ctxCtl.MaxToolOutBytes/2)
			return contextctl.ClipHeadTailUTF8(out, half/2, half/2, "\n... [error output clipped] ...\n")
		}
		return out
	}
	if !shouldOffloadToolOutput(call.Name) {
		return out
	}
	shown, offPath, offErr := a.ctxCtl.OffloadToolOutput(sessID, call.ID, call.Name, out)
	if offErr == nil && offPath != "" {
		if a.session != nil {
			_ = a.session.AppendToolOutputRef(call.ID, call.Name, offPath, len(out))
		}
		a.emit(Event{Kind: EventOffloaded, Step: step, Tool: call.Name, Text: fmt.Sprintf("%dB → %s", len(out), offPath)})
	}
	return shown
}

func (a *Agent) invalidateReadsAfterMutation(toolName string, input json.RawMessage, seenReads map[string]*readTrackerEntry, output string, out *batchExecResult) {
	switch toolName {
	case "run_command":
		if isVerificationCommand(input) {
			out.ranVerificationCmd = true
		}
		if !a.isReadOnlyRunCommand(input) {
			for k := range seenReads {
				delete(seenReads, k)
			}
		}
	case "write_file", "edit_file", "delete_file":
		p := extractNormalizedPath(input, "path")
		if p != "" {
			out.mutatedPaths = append(out.mutatedPaths, p)
		} else {
			out.mutatedPaths = append(out.mutatedPaths, "<file>")
		}
		if requiresVerification(toolName, p) {
			out.requiresVerify = true
		}
		deleteReadsForPath(seenReads, p)
	case "move_file":
		src := extractNormalizedPath(input, "source")
		dst := extractNormalizedPath(input, "destination")
		if dst != "" {
			out.mutatedPaths = append(out.mutatedPaths, dst)
		} else {
			out.mutatedPaths = append(out.mutatedPaths, "<file>")
		}
		if requiresVerification(toolName, src) || requiresVerification(toolName, dst) {
			out.requiresVerify = true
		}
		deleteReadsForPath(seenReads, src)
		deleteReadsForPath(seenReads, dst)
	case "worktree":
		var args struct {
			Action string `json:"action"`
		}
		if json.Unmarshal(input, &args) == nil && strings.EqualFold(strings.TrimSpace(args.Action), "merge") {
			out.mutatedPaths = append(out.mutatedPaths, "<worktree>")
			out.requiresVerify = true
			for k := range seenReads {
				delete(seenReads, k)
			}
		}
	}
}

// requiresVerification uses a source-code whitelist so editing docs, notes,
// or deleting static/preview assets never forces unnecessary build/test runs.
func requiresVerification(toolName, p string) bool {
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
	if norm == "" {
		return true
	}
	if strings.HasPrefix(norm, ".gocode/") || strings.Contains(norm, "/.gocode/") ||
		strings.HasPrefix(norm, "logs/") || strings.Contains(norm, "/logs/") {
		return false
	}
	if isCodeOrBuildFile(norm) {
		return true
	}
	if toolName != "delete_file" && isWebDeliverableFile(norm) {
		return true
	}
	return false
}

func isCodeOrBuildFile(normPath string) bool {
	base := filepath.Base(normPath)
	switch base {
	case "makefile", "dockerfile", "go.mod", "go.sum", "package.json", "tsconfig.json", "cargo.toml", "pyproject.toml":
		return true
	}
	switch filepath.Ext(normPath) {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs",
		".py", ".rs", ".java", ".kt", ".c", ".h", ".cc", ".cpp", ".hpp",
		".cs", ".rb", ".php", ".sh", ".ps1", ".sql", ".json", ".yaml", ".yml", ".toml":
		return true
	}
	return false
}

func isWebDeliverableFile(normPath string) bool {
	switch filepath.Ext(normPath) {
	case ".html", ".htm", ".css", ".svg":
		return true
	}
	return false
}

func recordReadSuccess(seenReads map[string]*readTrackerEntry, input json.RawMessage) {
	rKey := canonicalReadKey(input)
	p := extractNormalizedPath(input, "path")
	if ent := seenReads[rKey]; ent != nil {
		ent.count++
		return
	}
	seenReads[rKey] = &readTrackerEntry{path: p, count: 1}
}

func deleteReadsForPath(seenReads map[string]*readTrackerEntry, target string) {
	if target == "" {
		for k := range seenReads {
			delete(seenReads, k)
		}
		return
	}
	for k, ent := range seenReads {
		if ent.path == target {
			delete(seenReads, k)
		}
	}
}

// seedSeenReadsFromHistory warms the duplicate-read guard across turns using
// unpruned, unclipped successful read_file calls that have not been invalidated
// by later file mutations or shell commands.
func seedSeenReadsFromHistory(history []llm.Message) map[string]*readTrackerEntry {
	return seedSeenReadsWithPolicy(history, nil)
}

func (a *Agent) seedSeenReads(history []llm.Message) map[string]*readTrackerEntry {
	var isRO func(json.RawMessage) bool
	if a != nil && a.tools != nil && a.tools.Policy() != nil {
		isRO = a.isReadOnlyRunCommand
	}
	return seedSeenReadsWithPolicy(history, isRO)
}

func isIncompleteReadResult(content string) bool {
	return strings.HasPrefix(content, "[pruned ") ||
		strings.Contains(content, "[batch budget clipped ") ||
		strings.Contains(content, "[emergency truncated ")
}

func seedSeenReadsWithPolicy(history []llm.Message, isReadOnlyCmd func(json.RawMessage) bool) map[string]*readTrackerEntry {
	seen := make(map[string]*readTrackerEntry)
	callInputs := make(map[string]llm.ToolCall)
	for _, m := range history {
		for _, tc := range m.ToolCalls {
			callInputs[tc.ID] = tc
		}
		for _, tr := range m.ToolResults {
			tc, ok := callInputs[tr.ToolCallID]
			if !ok {
				continue
			}
			switch tc.Name {
			case "read_file":
				if !tr.IsError && !isIncompleteReadResult(tr.Content) {
					recordReadSuccess(seen, tc.Input)
				}
			case "run_command":
				if isReadOnlyCmd == nil || !isReadOnlyCmd(tc.Input) {
					for k := range seen {
						delete(seen, k)
					}
				}
			case "write_file", "edit_file", "delete_file":
				deleteReadsForPath(seen, extractNormalizedPath(tc.Input, "path"))
			case "move_file":
				deleteReadsForPath(seen, extractNormalizedPath(tc.Input, "source"))
				deleteReadsForPath(seen, extractNormalizedPath(tc.Input, "destination"))
			}
		}
	}
	return seen
}

func extractNormalizedPath(raw json.RawMessage, field string) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	v, _ := m[field].(string)
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	return filepath.ToSlash(filepath.Clean(v))
}

func canonicalReadKey(raw json.RawMessage) string {
	return canonicalJSON(raw)
}

func (a *Agent) finalizeWithoutTools(ctx context.Context, step int, note string, turnUsage *llm.Usage, lastText *string) {
	if ctx.Err() != nil {
		return
	}
	a.maybeAutoCompact(ctx, step)
	directive := note + "\n\nTools are disabled for this final summary. Reply in plain text only without tool calls, XML, or DSML markup."
	req := llm.Request{
		SystemPrefix:   a.systemPrefix,
		System:         a.buildVolatileSystemPrompt(turnUsage.Total()),
		Messages:       appendSummaryDirective(a.history, directive),
		Tools:          nil,
		MaxTokens:      a.maxStepsSummaryTokens(),
		Temperature:    a.temperature,
		PromptCache:    a.promptCache,
		ThinkingEffort: "low",
	}
	estPrompt := llm.EstimateRequest(req)
	msgCountBefore := len(a.history)
	resp, err := a.provider.Complete(ctx, req)
	if err != nil && llm.IsContextOverflow(err) && a.emergencyCompact(step) {
		req.Messages = appendSummaryDirective(a.history, directive)
		estPrompt = llm.EstimateRequest(req)
		msgCountBefore = len(a.history)
		resp, err = a.provider.Complete(ctx, req)
	}
	if err != nil {
		return
	}
	turnUsage.Add(resp.Usage)
	a.addUsage(resp.Usage)
	a.ctxCtl.RecordUsage(resp.Usage, msgCountBefore)
	a.ctxCtl.RecordCalibrationFromUsage(estPrompt, resp.Usage)

	_, cleanContent := parseResponseTag(resp.Content)
	cleanContent = stripRawToolMarkup(cleanContent)
	if strings.TrimSpace(cleanContent) == "" && strings.TrimSpace(resp.Content) != "" {
		cleanContent = "Reached execution limit before producing a plain-text summary."
	}
	asstMsg := llm.Message{
		Role:     llm.RoleAssistant,
		Content:  cleanContent,
		Thinking: resp.Thinking,
	}
	a.history = append(a.history, asstMsg)
	if a.session != nil {
		_ = a.session.AppendMessage(asstMsg)
	}
	if thinking := strings.TrimSpace(resp.Thinking); thinking != "" {
		a.emit(Event{Kind: EventThinking, Step: step, Text: thinking, Usage: resp.Usage})
	}
	if text := strings.TrimSpace(cleanContent); text != "" {
		*lastText = text
		a.emit(Event{Kind: EventText, Step: step, Text: text, Usage: resp.Usage})
	}
	a.emit(Event{Kind: EventContext, Step: step, Context: a.ContextStats(), Usage: resp.Usage, Elapsed: resp.Latency})
}

func appendSummaryDirective(history []llm.Message, directive string) []llm.Message {
	msgs := append([]llm.Message(nil), history...)
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == llm.RoleUser {
		last := msgs[len(msgs)-1]
		if strings.TrimSpace(last.Content) != "" {
			last.Content = strings.TrimSpace(last.Content) + "\n\n" + directive
		} else {
			last.Content = directive
		}
		msgs[len(msgs)-1] = last
		return msgs
	}
	return append(msgs, llm.Message{Role: llm.RoleUser, Content: directive})
}

func stripRawToolMarkup(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	for _, marker := range []string{"<｜DSML｜", "<|DSML|"} {
		if idx := strings.Index(trimmed, marker); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
	}
	return trimmed
}

func (a *Agent) maxStepsSummaryTokens() int {
	if a.maxTokens > 0 && a.maxTokens < 2048 {
		return a.maxTokens
	}
	return 2048
}

func canonicalJSON(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return trimmed
	}
	b, err := json.Marshal(v)
	if err != nil {
		return trimmed
	}
	return string(b)
}

func toolCallSignature(calls []llm.ToolCall) string {
	if len(calls) == 0 {
		return ""
	}
	var b strings.Builder
	for i, c := range calls {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(c.Name)
		b.WriteByte(':')
		b.WriteString(canonicalJSON(c.Input))
	}
	return b.String()
}

func detectToolCycle(sigs []string) (period int, reps int) {
	n := len(sigs)
	if n == 0 {
		return 0, 0
	}
	// Period-1 consecutive repeats.
	last := sigs[n-1]
	if last != "" {
		c := 1
		for i := n - 2; i >= 0 && sigs[i] == last; i-- {
			c++
		}
		if c >= 3 {
			return 1, c
		}
	}
	// Multi-step cycle of length 2..8 repeated at least twice back-to-back.
	for k := 2; k <= 8 && 2*k <= n; k++ {
		match := true
		for j := 0; j < k; j++ {
			if sigs[n-2*k+j] != sigs[n-k+j] {
				match = false
				break
			}
		}
		if match {
			return k, 2
		}
	}
	return 0, 0
}

// shouldOffloadToolOutput reports whether a tool's large output should be
// moved to disk. Tools with built-in chunking or that must be read verbatim
// are excluded.
func shouldOffloadToolOutput(name string) bool {
	switch name {
	case "read_file", "list_files", "grep_files", "load_skill":
		return false
	}
	return true
}

func (a *Agent) maybeAutoCompact(ctx context.Context, step int) bool {
	st := a.ContextStats()
	needTokenCompact := a.ctxCtl.ShouldPrune(st) || a.ctxCtl.ShouldFold(st)
	if !needTokenCompact {
		// Lightweight microcompact: at >= 70% budget, clear only already-superseded
		// duplicate/pre-edit read results without touching recent exchanges or
		// triggering full hysteresis pruning.
		if a.ctxCtl.ShouldMicrocompact(st) {
			if mc, saved := a.ctxCtl.Microcompact(a.history); saved > 0 {
				a.history = mc
				a.emit(Event{Kind: EventCompacted, Step: step, Text: fmt.Sprintf("microcompacted %d chars from superseded reads", saved)})
				return true
			}
		}
		return false
	}
	changed := false
	if pruned, saved := a.ctxCtl.PruneToFit(a.effectiveSystemPrompt(), a.history, a.toolSpecs); saved > 0 {
		a.history = pruned
		changed = true
		a.emit(Event{Kind: EventCompacted, Step: step, Text: fmt.Sprintf("auto-pruned %d chars from earlier tool outputs", saved)})
	}
	st = a.ContextStats()
	if a.ctxCtl.ShouldFold(st) {
		if summary, folded, dropped := a.ctxCtl.AdaptiveFold(a.history, a.makeSummarizer(ctx)); dropped > 0 {
			a.history = folded
			changed = true
			if len(a.tools.Todos()) > 0 {
				a.tailStateDirty = true
			}
			if a.session != nil {
				_ = a.session.AppendCompact(summary, dropped)
			}
			a.emit(Event{Kind: EventCompacted, Step: step, Text: fmt.Sprintf("auto-folded %d earlier messages", dropped)})
		}
	}
	return changed
}

func (a *Agent) emergencyCompact(step int) bool {
	changed := false
	if pruned, saved := a.ctxCtl.PruneToFit(a.effectiveSystemPrompt(), a.history, a.toolSpecs); saved > 0 {
		a.history = pruned
		changed = true
	}
	// Structural fold only during overflow recovery so we don't send an oversized prompt to the LLM.
	if summary, folded, dropped := a.ctxCtl.AdaptiveFold(a.history, nil); dropped > 0 {
		a.history = folded
		if a.session != nil {
			_ = a.session.AppendCompact(summary, dropped)
		}
		changed = true
	}
	// Last-resort clip on oversized tool results inside the remaining tail.
	maxEmergencyBytes := max(2048, a.ctxCtl.MaxToolOutBytes/2)
	for i := range a.history {
		if len(a.history[i].ToolResults) == 0 {
			continue
		}
		for j := range a.history[i].ToolResults {
			content := a.history[i].ToolResults[j].Content
			if len(content) > maxEmergencyBytes {
				a.history[i].ToolResults[j].Content = contextctl.ClipHeadTailUTF8(
					content,
					maxEmergencyBytes/3,
					(maxEmergencyBytes*2)/3,
					fmt.Sprintf("\n\n... [emergency truncated %d bytes after context overflow] ...\n\n", len(content)),
				)
				changed = true
			}
		}
	}
	if changed {
		a.emit(Event{Kind: EventCompacted, Step: step, Text: "emergency compacted context after provider limit"})
		a.emit(Event{Kind: EventContext, Context: a.ContextStats()})
	}
	return changed
}

func (a *Agent) makeSummarizer(ctx context.Context) contextctl.SummarizeFunc {
	if a.compactionMode == "structural" {
		return nil
	}
	if a.compactionMode == "auto" && strings.HasPrefix(a.provider.Name(), "mock:") {
		return nil
	}
	return func(old []llm.Message, fallback string) string {
		minForLLM := 3
		if a.compactionMode == "auto" {
			// Small fold spans (< 12 messages) use zero-cost structural summary directly.
			minForLLM = 12
		}
		if len(old) < minForLLM || ctx.Err() != nil {
			return ""
		}
		sumCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()

		prompt := buildCompactionPrompt(old, fallback)
		resp, err := a.provider.Complete(sumCtx, llm.Request{
			SystemPrefix: "You compress coding-agent conversation history into a concise, accurate engineering handoff summary.",
			Messages:     []llm.Message{{Role: llm.RoleUser, Content: prompt}},
			MaxTokens:    1600,
			Temperature:  0,
			ThinkingMode: "disabled",
		})
		if err != nil || resp == nil {
			return ""
		}
		a.addUsage(resp.Usage)
		return strings.TrimSpace(resp.Content)
	}
}

func buildCompactionPrompt(old []llm.Message, structuralFallback string) string {
	var b strings.Builder
	b.WriteString("Summarize the following earlier conversation turns into a dense engineering handoff note.\n")
	b.WriteString("Include: (1) user goal and constraints, (2) exact files read/modified, (3) commands/tests run and their pass/fail status, (4) unresolved errors, decisions, and concrete next steps.\n")
	b.WriteString("Be factual and concise; preserve exact file paths, symbol names, and error messages. Output compact markdown bullets only, with no preamble or <progress>/<final> tags.\n\n")
	b.WriteString("Structural trace:\n")
	b.WriteString(structuralFallback)
	start := max(0, len(old)-12)
	if start > 0 {
		for _, m := range old[:start] {
			if m.Role == llm.RoleUser && len(m.ToolResults) == 0 && strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(&b, "\n\nOriginal user request:\n%s", contextctl.ClipPrefixUTF8(strings.TrimSpace(m.Content), 800))
				break
			}
		}
	}
	b.WriteString("\n\nRecent messages in the folded span:\n")
	for _, m := range old[start:] {
		if strings.TrimSpace(m.Content) != "" {
			fmt.Fprintf(&b, "[%s] %s\n", m.Role, contextctl.ClipPrefixUTF8(strings.TrimSpace(m.Content), 800))
		}
		for _, tr := range m.ToolResults {
			content := strings.TrimSpace(tr.Content)
			if tr.IsError {
				content = contextctl.ClipHeadTailUTF8(content, 300, 580, "\n…\n")
			} else {
				content = contextctl.ClipHeadTailUTF8(content, 300, 180, "\n…\n")
			}
			fmt.Fprintf(&b, "[tool_result %s err=%t] %s\n", tr.Name, tr.IsError, content)
		}
	}
	return b.String()
}

func (a *Agent) emit(ev Event) {
	if a.onEvent != nil {
		a.onEvent(ev)
	}
}

// appendUserNotice appends a synthetic user continuation message without
// consuming a tool-call turn, and persists it for session resume.
func (a *Agent) appendUserNotice(text string) {
	msg := llm.Message{Role: llm.RoleUser, Content: text}
	a.history = append(a.history, msg)
	if a.session != nil {
		_ = a.session.AppendMessage(msg)
	}
	a.emit(Event{Kind: EventContext, Context: a.ContextStats()})
}

// parseResponseTag extracts an optional <progress>/<final> directive from the
// assistant text and returns the clean text.
func parseResponseTag(content string) (kind, text string) {
	t := strings.TrimSpace(content)
	low := strings.ToLower(t)
	switch {
	case strings.HasPrefix(low, "<progress>"):
		kind = "progress"
		t = strings.TrimSpace(t[len("<progress>"):])
		t = stripClosingTag(t, "</progress>")
	case strings.HasPrefix(low, "<final>"):
		kind = "final"
		t = strings.TrimSpace(t[len("<final>"):])
		t = stripClosingTag(t, "</final>")
	}
	return kind, t
}

func stripClosingTag(s, closeTag string) string {
	low := strings.ToLower(s)
	if strings.HasSuffix(low, closeTag) {
		return strings.TrimSpace(s[:len(s)-len(closeTag)])
	}
	if idx := strings.Index(low, closeTag); idx >= 0 {
		before := strings.TrimSpace(s[:idx])
		after := strings.TrimSpace(s[idx+len(closeTag):])
		if after == "" {
			return before
		}
		if before == "" {
			return after
		}
		return before + "\n" + after
	}
	return s
}

func thinkingEffortForRetry(attempt int) string {
	switch {
	case attempt <= 0:
		return ""
	case attempt == 1:
		return "medium"
	default:
		return "low"
	}
}

func isRecoverableThinkingStop(resp *llm.Response) bool {
	if resp == nil || strings.TrimSpace(resp.Content) != "" || len(resp.ToolCalls) > 0 {
		return false
	}
	if resp.StopReason == "pause_turn" {
		return true
	}
	return resp.StopReason == "max_tokens" && strings.TrimSpace(resp.Thinking) != ""
}

func looksLikeClarifyingQuestion(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	asksDirectQuestion := strings.HasSuffix(trimmed, "?") ||
		strings.HasSuffix(trimmed, "？") ||
		strings.Contains(lower, "would you like") ||
		strings.Contains(lower, "what would you like") ||
		strings.Contains(trimmed, "请告诉我") ||
		strings.Contains(trimmed, "请选择")
	if !asksDirectQuestion {
		return false
	}
	userHints := []string{"你", "您", "would you", "do you", "which", "what", "prefer", "want", "choose", "confirm"}
	decisionHints := []string{"希望", "想要", "选择", "确认", "决定", "偏好", "prefer", "want", "choose", "confirm", "decide", "preference"}
	return containsAny(lower, trimmed, userHints) && containsAny(lower, trimmed, decisionHints)
}

func containsAny(lower, original string, hints []string) bool {
	for _, hint := range hints {
		if strings.Contains(lower, hint) || strings.Contains(original, hint) {
			return true
		}
	}
	return false
}

func hasOpenTodos(todos []tools.TodoItem) bool {
	for _, t := range todos {
		if t.Status == "pending" || t.Status == "in_progress" {
			return true
		}
	}
	return false
}

func (a *Agent) hasTool(name string) bool {
	for _, sp := range a.toolSpecs {
		if sp.Name == name {
			return true
		}
	}
	return false
}

func isVerificationCommand(raw json.RawMessage) bool {
	var args struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if json.Unmarshal(raw, &args) != nil {
		return false
	}
	cmdStr := strings.TrimSpace(args.Command)
	if cmdStr == "" {
		return false
	}
	var cmdName string
	var cmdArgs []string
	var shellSnippet bool
	if len(args.Args) > 0 {
		cmdName = cmdStr
		cmdArgs = args.Args
	} else {
		cmdName, cmdArgs, shellSnippet = security.SplitCommandLine(cmdStr)
	}
	if shellSnippet {
		// Pure echo commands without chaining are never verification.
		low := strings.ToLower(strings.TrimSpace(cmdStr))
		if strings.HasPrefix(low, "echo ") && !strings.ContainsAny(cmdStr, "&|;") {
			return false
		}
		return containsVerificationKeyword(cmdStr)
	}
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(cmdName, "\\", "/")))
	base = strings.TrimSuffix(base, ".exe")
	switch base {
	case "dir", "ls", "echo", "copy", "cp", "move", "mv", "ren", "rename",
		"mkdir", "md", "cd", "chdir", "pwd", "where", "which", "cat", "type",
		"head", "tail", "stat", "touch", "start", "explorer", "del", "rm", "rmdir",
		"whoami", "date", "hostname", "uname", "cls":
		return false
	case "powershell", "pwsh", "cmd":
		return containsVerificationKeyword(strings.Join(cmdArgs, " "))
	case "git":
		if len(cmdArgs) > 0 {
			switch strings.ToLower(cmdArgs[0]) {
			case "status", "log", "diff", "branch", "tag", "show", "rev-parse", "version":
				return false
			}
		}
	case "go":
		if len(cmdArgs) > 0 && strings.EqualFold(cmdArgs[0], "version") {
			return false
		}
	}
	if isVersionProbeArgs(cmdArgs) {
		return false
	}
	return true
}

func isVersionProbeArgs(args []string) bool {
	if len(args) != 1 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "-v", "-V", "--version", "version":
		return true
	}
	return false
}

func containsVerificationKeyword(cmd string) bool {
	low := strings.ToLower(cmd)
	for _, kw := range []string{
		"test", "vet", "build", "lint", "check", "pytest", "node ", "python",
		"tsc", "eslint", "cargo ", "gofmt", "golangci-lint", "ruff", "mypy",
		"vitest", "jest", "playwright", "--headless", "--screenshot", "--dump-dom",
		"chrome", "msedge", "xmldocument", "loadxml",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func buildCodeCritiquePrompt() string {
	return `[Harness Evaluator — Critique & Refine Pass]
Before concluding, perform one focused self-review of your changes: check edge cases, error handling, unintended side effects, and test coverage. If anything needs improvement or an additional test, apply the fix, re-verify, and update todo_write before replying in plain text starting with <final> (do not call a tool named final).`
}
