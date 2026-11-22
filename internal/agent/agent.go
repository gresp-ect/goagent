// Package agent implements the autonomous coding loop: inspect, plan, edit,
// verify, submit. It depends only on the llm.Provider and env.Environment
// interfaces, so the same runtime works with any model and with local or
// Docker-isolated execution.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"
	"unicode"

	"gocode/internal/config"
	"gocode/internal/ctxengine"
	"gocode/internal/env"
	"gocode/internal/llm"
	"gocode/internal/retrieval"
	"gocode/internal/session"
	"gocode/internal/tools"
	"gocode/internal/trajectory"
)

// Task is the unit of work given to the agent.
type Task struct {
	ID               string
	ProblemStatement string
	Repo             string
	TestHint         string
	ExtraContext     string
}

// Options configures a Runner.
type Options struct {
	Config    config.Config
	Provider  llm.Provider
	Env       env.Environment
	Task      Task
	TracePath string
	ModelName string
	TestHint  string
}

// Result is the outcome of a run.
type Result struct {
	RunID      string
	InstanceID string
	Submitted  bool
	Summary    string
	Patch      string
	DiffError  string
	StopReason string
	Error      string
	Steps      int
	Usage      llm.Usage
	Duration   time.Duration
	TracePath  string
	State      session.Snapshot
	ToolStats  map[string]tools.Stats
}

// Runner executes one task. Create a new Runner per task.
type Runner struct {
	cfg      config.Config
	provider llm.Provider
	env      env.Environment
	task     Task
	state    *session.State
	registry *tools.Registry
	recorder *trajectory.Recorder
	conv     *ctxengine.Conversation

	toolSpecs       []llm.ToolSpec
	gatedToolSpecs  []llm.ToolSpec
	toolsTokens     int
	gatedToolTokens int
	retrievalFirst  bool
	repoMap         string
	retrieval       string
	testHint        string
	modelName       string
	runID           string

	totalUsage llm.Usage
	steps      int
	stopReason string
	runErr     string
}

// NewRunner wires a runner for one task.
func NewRunner(opt Options) (*Runner, error) {
	if opt.Provider == nil {
		return nil, fmt.Errorf("agent: provider is required")
	}
	if opt.Env == nil {
		return nil, fmt.Errorf("agent: environment is required")
	}
	runID := newRunID()
	if opt.Task.ID != "" {
		runID = sanitizeID(opt.Task.ID) + "-" + runID
	}
	state := session.New(runID, opt.Task.ID, opt.Task.ProblemStatement)
	regCfg := tools.Config{
		CommandTimeout:    time.Duration(opt.Config.Tools.CommandTimeoutSec) * time.Second,
		MaxCommandTimeout: time.Duration(opt.Config.Tools.MaxCommandTimeoutSec) * time.Second,
		SearchMaxResults:  opt.Config.Tools.SearchMaxResults,
		MaxReadBytes:      opt.Config.Tools.MaxReadBytes,
		MaxListEntries:    opt.Config.Tools.MaxListEntries,
		MaxFileReadLines:  opt.Config.Agent.MaxFileReadLines,
		MaxResultChars:    opt.Config.Agent.MaxToolResultChars,
		RetryAttempts:     opt.Config.Tools.RetryAttempts,
		RetryBackoff:      time.Duration(opt.Config.Tools.RetryBackoffMS) * time.Millisecond,
	}
	if p := opt.Config.Policy; p.SearchResultLimit > 0 && p.SearchResultLimit < regCfg.SearchMaxResults {
		regCfg.SearchMaxResults = p.SearchResultLimit
	}
	if p := opt.Config.Policy; p.MaxOutputChars > 0 && p.MaxOutputChars < regCfg.MaxResultChars {
		regCfg.MaxResultChars = p.MaxOutputChars
	}
	registry := tools.NewRegistry(regCfg, state)
	modelName := opt.ModelName
	if modelName == "" {
		modelName = opt.Provider.Name()
	}
	rec, err := trajectory.NewRecorder(opt.TracePath, runID)
	if err != nil {
		return nil, fmt.Errorf("trace recorder: %w", err)
	}
	r := &Runner{
		cfg:       opt.Config,
		provider:  opt.Provider,
		env:       opt.Env,
		task:      opt.Task,
		state:     state,
		registry:  registry,
		recorder:  rec,
		modelName: modelName,
		runID:     runID,
	}
	if opt.TestHint != "" {
		r.testHint = opt.TestHint
	} else if opt.Task.TestHint != "" {
		r.testHint = opt.Task.TestHint
	} else if opt.Config.Benchmark.TestHint != "" {
		r.testHint = opt.Config.Benchmark.TestHint
	}
	for _, spec := range registry.Specs() {
		raw, err := json.Marshal(spec.Schema)
		if err != nil {
			return nil, fmt.Errorf("marshal schema for %s: %w", spec.Name, err)
		}
		specCopy := llm.ToolSpec{Name: spec.Name, Description: spec.Description, InputSchema: raw}
		r.toolSpecs = append(r.toolSpecs, specCopy)
		tokens := llm.EstimateTokens(spec.Name) + llm.EstimateTokens(spec.Description) + llm.EstimateTokens(string(raw))
		r.toolsTokens += tokens
		if !searchLikeTool[spec.Name] {
			r.gatedToolSpecs = append(r.gatedToolSpecs, specCopy)
			r.gatedToolTokens += tokens
		}
	}
	return r, nil
}

// searchLikeTool names tools that become redundant once retrieval has already
// identified candidate files.
var searchLikeTool = map[string]bool{
	"list_dir":    true,
	"find_files":  true,
	"search_code": true,
	// A separate planning turn is low value when retrieval already produced a
	// concrete file and edit anchor.
	"update_plan": true,
}

func newRunID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("run-%s-%s", time.Now().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

func sanitizeID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-.")
	if len(s) > 80 {
		s = s[:80]
	}
	if s == "" {
		return "task"
	}
	return s
}

// Run executes the task to completion or until a limit is reached.
func (r *Runner) Run(ctx context.Context) (*Result, error) {
	defer r.recorder.Close()
	start := time.Now()
	task := r.task

	taskPrompt := ctxengine.BuildTaskPrompt(ctxengine.TaskInfo{
		ID: task.ID, ProblemStatement: task.ProblemStatement, Repo: task.Repo,
		TestHint: r.testHint, ExtraContext: task.ExtraContext,
	})
	r.conv = ctxengine.NewConversation(taskPrompt)

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(r.cfg.Agent.RunTimeoutSec)*time.Second)
	defer cancel()

	fullRepoMap := r.buildRepoMap(runCtx)
	if r.testHint == "" {
		r.testHint = detectTestCommand(fullRepoMap)
	}
	// The repository map is a context-engineering lever: the control arm must
	// discover the layout with tools instead of receiving it up front.
	if r.cfg.Policy.RepoMap {
		r.repoMap = fullRepoMap
	}
	if r.cfg.Policy.Retrieval {
		rr := retrieval.Build(runCtx, r.env, task.ProblemStatement+"\n"+r.testHint, retrieval.Options{})
		r.retrieval = rr.Text
		r.retrievalFirst = r.cfg.Policy.RetrievalFirst && len(rr.Files) > 0
		_ = r.recorder.Record(trajectory.EventRetrieval, 0, "explore", map[string]any{
			"terms":   rr.Terms,
			"files":   rr.Files,
			"matches": rr.Matches,
			"chars":   len(rr.Text),
			"error":   rr.Error,
		})
		if rr.Error != "" {
			fmt.Fprintf(os.Stderr, "retrieval: %s\n", rr.Error)
		}
	}

	_ = r.recorder.Record(trajectory.EventRunStart, 0, "start", map[string]any{
		"instance_id":     task.ID,
		"model":           r.modelName,
		"provider":        r.provider.Name(),
		"policy":          r.cfg.Policy.Name,
		"max_steps":       r.cfg.Agent.MaxSteps,
		"env":             r.env.Kind(),
		"task_chars":      len(task.ProblemStatement),
		"test_hint":       r.testHint,
		"context_budget":  r.cfg.Agent.ContextTokenBudget,
		"layered":         r.cfg.Policy.LayeredContext,
		"compression":     r.cfg.Policy.Compression,
		"retrieval":       r.cfg.Policy.Retrieval,
		"retrieval_first": r.cfg.Policy.RetrievalFirst,
		"repo_map":        r.cfg.Policy.RepoMap,
		"auto_submit":     r.cfg.Policy.AutoSubmitOnVerify,
		"gate":            r.cfg.Policy.VerificationGate,
	})

	phase := "explore"
	r.state.SetPhase(phase)
	llmFailures := 0
	nudges := 0
	exploreNudges := 0
	stepsSinceEdit := 0
	lastExploreNudge := -100
	callSeen := map[string]int{}
	repeatedBlocked := 0
	planStep := 0

	for step := 1; step <= r.cfg.Agent.MaxSteps; step++ {
		if runCtx.Err() != nil {
			r.stopReason = "run_timeout"
			break
		}
		// A plan is a one-turn artifact: once recorded, move into edit mode.
		if phase == "plan" && planStep > 0 && step > planStep {
			from := phase
			phase = "edit"
			r.state.SetPhase(phase)
			_ = r.recorder.Record(trajectory.EventPhase, step, phase, map[string]any{"from": from, "to": phase, "reason": "plan recorded; start implementing"})
		}
		r.steps = step
		r.state.SetStep(step)
		r.state.SetPhase(phase)

		systemStatic, systemDynamic, messages, estimated := r.prepareContext(step, phase)
		gatedTools := r.retrievalFirst && !r.state.HasEdits() &&
			step <= r.cfg.Policy.RetrievalGraceSteps && len(r.gatedToolSpecs) > 0
		tools := r.toolSpecs
		if gatedTools {
			tools = r.gatedToolSpecs
		}
		_ = r.recorder.Record(trajectory.EventStepStart, step, phase, map[string]any{
			"phase":               phase,
			"gated_tools":         gatedTools,
			"messages":            len(messages),
			"system_tokens":       llm.EstimateTokens(systemStatic) + llm.EstimateTokens(systemDynamic),
			"message_tokens":      ctxengine.EstimateMessages(messages),
			"tool_tokens":         r.toolsTokens,
			"estimated_tokens":    estimated,
			"memory_chars":        len(r.conv.Memory),
			"context_utilization": float64(estimated) / float64(r.cfg.Agent.ContextTokenBudget),
		})

		req := llm.Request{
			SystemPrefix: systemStatic,
			System:       systemDynamic,
			Messages:     messages,
			Tools:        tools,
			MaxTokens:    r.cfg.Provider.MaxTokens,
			Temperature:  r.cfg.Provider.Temperature,
			PromptCache:  r.cfg.Provider.PromptCache && r.cfg.Policy.LayeredContext,
		}
		stepCtx, stepCancel := context.WithTimeout(runCtx, time.Duration(r.cfg.Agent.StepTimeoutSec)*time.Second)
		resp, err := r.provider.Complete(stepCtx, req)
		stepCancel()
		if err != nil {
			_ = r.recorder.Record(trajectory.EventError, step, phase, map[string]any{"where": "llm", "error": err.Error()})
			if runCtx.Err() != nil {
				r.stopReason = "run_timeout"
				break
			}
			var apiErr *llm.APIError
			if errors.As(err, &apiErr) && !apiErr.Retryable() {
				// Authentication, malformed request and not-found errors will
				// not improve by retrying the next step.
				r.runErr = err.Error()
				r.stopReason = "llm_error"
				break
			}
			llmFailures++
			if llmFailures > 2 {
				r.runErr = err.Error()
				r.stopReason = "llm_error"
				break
			}
			r.conv.AppendUser(fmt.Sprintf("Your previous response failed (%v). Continue the task. If the task is already complete, call submit.", err))
			continue
		}
		llmFailures = 0
		r.totalUsage.Add(resp.Usage)
		_ = r.recorder.Record(trajectory.EventLLMResponse, step, phase, map[string]any{
			"usage": map[string]any{
				"input_tokens":       resp.Usage.InputTokens,
				"output_tokens":      resp.Usage.OutputTokens,
				"cache_read_tokens":  resp.Usage.CacheReadTokens,
				"cache_write_tokens": resp.Usage.CacheWriteTokens,
			},
			"tool_calls":               len(resp.ToolCalls),
			"text_len":                 len(resp.Content),
			"stop_reason":              resp.StopReason,
			"latency_ms":               resp.Latency.Milliseconds(),
			"estimated_request_tokens": llm.EstimateRequest(req),
		})
		r.conv.AppendAssistant(resp)

		if len(resp.ToolCalls) == 0 {
			if r.state.Submitted() {
				r.stopReason = "submitted"
				break
			}
			nudges++
			if nudges > r.cfg.Agent.MaxNudges {
				r.stopReason = "no_tool_calls"
				break
			}
			msg := "Continue the task using tools. Do not stop with prose: either call a tool or, if the work is complete and verified, call submit."
			if phase == "verify" {
				msg = "Run the relevant tests now with run_command, then call submit once they pass."
			}
			r.conv.AppendUser(msg)
			_ = r.recorder.Record(trajectory.EventNudge, step, phase, map[string]any{"reason": "no_tool_calls", "text": msg})
			continue
		}

		var results []llm.ToolResult
		editedThisStep := false
		submittedInStep := false
		autoVerified := false
		autoTestCommand := ""
		for _, call := range resp.ToolCalls {
			if runCtx.Err() != nil {
				msg := "Tool not executed: the run deadline was reached."
				results = append(results, llm.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true})
				_ = r.recorder.Record(trajectory.EventToolResult, step, phase, map[string]any{"name": call.Name, "is_error": true, "skipped": true})
				continue
			}
			if submittedInStep {
				msg := "Tool not executed: the task was already submitted earlier in this turn."
				results = append(results, llm.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true})
				_ = r.recorder.Record(trajectory.EventToolResult, step, phase, map[string]any{"name": call.Name, "is_error": true, "skipped_after_submit": true})
				continue
			}
			if gatedTools && searchLikeTool[call.Name] {
				msg := fmt.Sprintf("%s is temporarily disabled: retrieval already identified the candidate files. Use read_file on a candidate or apply the edit, then verify.", call.Name)
				results = append(results, llm.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true})
				_ = r.recorder.Record(trajectory.EventToolResult, step, phase, map[string]any{
					"name": call.Name, "is_error": true, "gated": true,
				})
				continue
			}
			argsText := string(call.Input)
			callKey := call.Name + "\x00" + argsText
			readOnly := call.Name == "read_file" || call.Name == "list_dir" || call.Name == "search_code" || call.Name == "find_files"
			callSeen[callKey]++
			_ = r.recorder.Record(trajectory.EventToolCall, step, phase, map[string]any{
				"name":    call.Name,
				"args":    truncate(argsText, 3000),
				"path":    argString(argsText, "path"),
				"command": argString(argsText, "command"),
				"pattern": argString(argsText, "pattern"),
				"range":   rangeFromArgs(argsText),
			})
			if readOnly && (r.cfg.Policy.DedupeObservations || r.cfg.Policy.WarnRepeatedCalls) && callSeen[callKey] >= r.cfg.Agent.MaxRepeatedCalls {
				msg := fmt.Sprintf("Repeated identical %s call refused (%d times). Use the observation you already have, change the arguments, or make a progress step.", call.Name, callSeen[callKey])
				results = append(results, llm.ToolResult{ToolCallID: call.ID, Name: call.Name, Content: msg, IsError: true})
				_ = r.recorder.Record(trajectory.EventToolResult, step, phase, map[string]any{"name": call.Name, "is_error": true, "refused_repeat": true})
				repeatedBlocked++
				continue
			}
			if call.Name == "submit" {
				if reason := r.submitBlocker(); reason != "" {
					msg := "submit rejected: " + reason
					results = append(results, llm.ToolResult{ToolCallID: call.ID, Name: "submit", Content: msg, IsError: true})
					_ = r.recorder.Record(trajectory.EventToolResult, step, phase, map[string]any{"name": "submit", "is_error": true, "rejected": true, "reason": reason})
					if phase != "verify" {
						from := phase
						phase = "verify"
						r.state.SetPhase(phase)
						_ = r.recorder.Record(trajectory.EventPhase, step, phase, map[string]any{"from": from, "to": phase, "reason": "submit gate"})
					}
					continue
				}
			}
			res := r.registry.Execute(runCtx, call.Name, call.Input, r.env)
			results = append(results, llm.ToolResult{
				ToolCallID: call.ID, Name: call.Name, Content: res.Content, IsError: res.IsError,
			})
			data := map[string]any{}
			for k, v := range res.Meta {
				data[k] = v
			}
			data["name"] = call.Name
			data["is_error"] = res.IsError
			data["content_len"] = len(res.Content)
			_ = r.recorder.Record(trajectory.EventToolResult, step, phase, data)

			if !res.IsError && (call.Name == "edit_file" || call.Name == "apply_patch" || call.Name == "write_file") {
				editedThisStep = true
			}
			if !res.IsError && call.Name == "run_command" && r.cfg.Policy.AutoSubmitOnVerify {
				if isTest, _ := res.Meta["is_test"].(bool); isTest {
					exit, _ := res.Meta["exit_code"].(int)
					timedOut, _ := res.Meta["timed_out"].(bool)
					if exit == 0 && !timedOut && r.state.HasEdits() && r.state.VerifiedAfterLastEdit() {
						autoVerified = true
						autoTestCommand = argString(argsText, "command")
					}
				}
			}
			if newPhase, reason := nextPhase(phase, call.Name, res, r.state); newPhase != phase {
				_ = r.recorder.Record(trajectory.EventPhase, step, newPhase, map[string]any{"from": phase, "to": newPhase, "reason": reason})
				phase = newPhase
				r.state.SetPhase(phase)
				if phase == "plan" {
					planStep = step
				}
			}
			if r.state.Submitted() {
				submittedInStep = true
			}
		}
		r.conv.AppendToolResults(results)

		if editedThisStep {
			stepsSinceEdit = 0
			callSeen = map[string]int{} // file contents changed; prior observations are stale
		} else {
			stepsSinceEdit++
		}

		if r.state.Submitted() {
			r.stopReason = "submitted"
			break
		}
		// Execution optimization: the success condition is already met, so do
		// not spend another model turn merely to call submit.
		if autoVerified && r.state.HasEdits() && r.state.VerifiedAfterLastEdit() {
			summary := "Automatic submit: " + truncate(autoTestCommand, 200) + " exited 0 after the final edit."
			r.state.MarkSubmitted(summary)
			_ = r.recorder.Record(trajectory.EventPhase, step, "submit", map[string]any{
				"from": phase, "to": "submit", "reason": "auto submit after verification", "command": autoTestCommand,
			})
			r.stopReason = "auto_submitted"
			break
		}

		// Exploration budget: stop the agent from burning steps without acting.
		if r.cfg.Policy.ExplorationBudget > 0 && (phase == "explore" || phase == "plan") &&
			stepsSinceEdit > r.cfg.Policy.ExplorationBudget && exploreNudges < 2 &&
			step-lastExploreNudge > 1 {
			exploreNudges++
			lastExploreNudge = step
			msg := fmt.Sprintf("You have explored for %d steps without editing. Stop exploring: state your best hypothesis and make a minimal edit now, or call submit with a concrete blocker.", stepsSinceEdit)
			r.conv.AppendUser(msg)
			_ = r.recorder.Record(trajectory.EventNudge, step, phase, map[string]any{"reason": "exploration_budget", "steps_without_edit": stepsSinceEdit})
		}

		if repeatedBlocked >= 4 {
			_ = r.recorder.Record(trajectory.EventNudge, step, phase, map[string]any{"reason": "too_many_repeated_calls"})
			r.stopReason = "repeated_calls"
			break
		}
	}
	if r.stopReason == "" {
		if r.state.Submitted() {
			r.stopReason = "submitted"
		} else {
			r.stopReason = "max_steps"
		}
	}

	// Diff is computed with a fresh context so a canceled run still yields a
	// patch if the workspace is a git repository.
	diffCtx, diffCancel := context.WithTimeout(context.Background(), 90*time.Second)
	patch, diffErr := r.env.Diff(diffCtx)
	diffCancel()
	if diffErr != nil {
		r.runErr = joinErr(r.runErr, "diff: "+diffErr.Error())
	}

	duration := time.Since(start)
	snap := r.state.Snapshot()
	result := &Result{
		RunID:      r.runID,
		InstanceID: task.ID,
		Submitted:  snap.Submitted,
		Summary:    snap.SubmitSummary,
		Patch:      patch,
		DiffError:  errString(diffErr),
		StopReason: r.stopReason,
		Error:      r.runErr,
		Steps:      r.steps,
		Usage:      r.totalUsage,
		Duration:   duration,
		TracePath:  r.recorder.Path(),
		State:      snap,
		ToolStats:  r.registry.StatsSnapshot(),
	}
	_ = r.recorder.Record(trajectory.EventRunEnd, r.steps, phase, map[string]any{
		"steps":       r.steps,
		"submitted":   snap.Submitted,
		"summary":     truncate(snap.SubmitSummary, 1000),
		"patch_bytes": len(patch),
		"diff_error":  errString(diffErr),
		"duration_ms": duration.Milliseconds(),
		"stop_reason": r.stopReason,
		"error":       r.runErr,
		"usage": map[string]any{
			"input_tokens":       r.totalUsage.InputTokens,
			"output_tokens":      r.totalUsage.OutputTokens,
			"cache_read_tokens":  r.totalUsage.CacheReadTokens,
			"cache_write_tokens": r.totalUsage.CacheWriteTokens,
		},
		"tool_stats": r.registry.StatsSnapshot(),
	})
	return result, nil
}

// prepareContext builds the layered system prompt and message list, compressing
// older history when the request exceeds the context budget. The static prefix
// is returned separately from the volatile session knowledge so providers can
// cache the former.
func (r *Runner) prepareContext(step int, phase string) (string, string, []llm.Message, int) {
	osName := runtime.GOOS
	if r.env.Kind() == "docker" {
		osName = "linux"
	}
	build := func() (string, string) {
		return ctxengine.BuildSystemParts(ctxengine.SystemInput{
			Policy:    r.cfg.Policy,
			State:     r.state.Snapshot(),
			Phase:     phase,
			EnvKind:   r.env.Kind(),
			EnvRoot:   r.env.WorkingDir(),
			OS:        osName,
			RepoMap:   r.repoMap,
			Retrieval: r.retrieval,
			TestHint:  r.testHint,
			Model:     r.modelName,
		})
	}
	for attempt := 0; attempt < 3; attempt++ {
		static, dynamic := build()
		messages := r.conv.RequestMessages()
		estimated := llm.EstimateTokens(static) + llm.EstimateTokens(dynamic) + r.toolsTokens + ctxengine.EstimateMessages(messages)
		overBudget := estimated > r.cfg.Agent.ContextTokenBudget*85/100
		overWindow := len(r.conv.Messages) > r.cfg.Agent.KeepRecentSteps*2+6
		if !r.cfg.Policy.Compression || (!overBudget && !overWindow) {
			return static, dynamic, messages, estimated
		}
		budget := r.cfg.Agent.ContextTokenBudget - r.toolsTokens - llm.EstimateTokens(static) - llm.EstimateTokens(dynamic)
		if budget < 2000 {
			budget = 2000
		}
		cr := r.conv.ForceFit(r.state.Snapshot(), r.cfg.Agent.KeepRecentSteps, budget)
		if cr.DroppedMessages == 0 {
			return static, dynamic, messages, estimated
		}
		_ = r.recorder.Record(trajectory.EventCompression, step, phase, map[string]any{
			"dropped_messages": cr.DroppedMessages,
			"memory_chars":     cr.MemoryChars,
			"tokens_before":    cr.TokensBefore,
			"tokens_after":     cr.TokensAfter,
			"reason":           "context_budget",
		})
	}
	static, dynamic := build()
	messages := r.conv.RequestMessages()
	return static, dynamic, messages, llm.EstimateTokens(static) + llm.EstimateTokens(dynamic) + r.toolsTokens + ctxengine.EstimateMessages(messages)
}

// submitBlocker enforces the verification gate.
func (r *Runner) submitBlocker() string {
	if !r.cfg.Policy.VerificationGate {
		return ""
	}
	if !r.state.HasEdits() {
		return "no code change has been made yet. Make the fix first."
	}
	if r.state.VerifiedAfterLastEdit() {
		return ""
	}
	if lt, ok := r.state.LastTest(); ok {
		if lt.TimedOut {
			return fmt.Sprintf("the last test command timed out (`%s`). Rerun with a longer timeout or a narrower test target.", lt.Summary)
		}
		if lt.ExitCode != 0 {
			return fmt.Sprintf("the last test run failed (exit %d: `%s`). Fix the failure and rerun the tests.", lt.ExitCode, lt.Summary)
		}
	}
	return "no passing test run after your last edit. Run the relevant tests with run_command, fix any failures, then submit."
}

// nextPhase maps a tool outcome to the next phase.
func nextPhase(phase, toolName string, res tools.Result, state *session.State) (string, string) {
	if res.IsError {
		if toolName == "run_command" {
			if isTest, _ := res.Meta["is_test"].(bool); isTest {
				return "debug", "test command failed"
			}
		}
		return phase, ""
	}
	switch toolName {
	case "update_plan":
		if phase == "explore" {
			return "plan", "plan recorded"
		}
	case "edit_file", "apply_patch", "write_file":
		return "verify", "edit applied"
	case "run_command":
		isTest, _ := res.Meta["is_test"].(bool)
		exit, _ := res.Meta["exit_code"].(int)
		timedOut, _ := res.Meta["timed_out"].(bool)
		if isTest {
			if exit == 0 && !timedOut {
				if state.HasEdits() && state.VerifiedAfterLastEdit() {
					return "submit", "verification passed"
				}
				return phase, ""
			}
			return "debug", "test command failed"
		}
	case "submit":
		return "submit", "submitted"
	}
	return phase, ""
}

func (r *Runner) buildRepoMap(ctx context.Context) string {
	entries, err := r.env.ListDir(ctx, ".", 2)
	if err != nil {
		return "(repository map unavailable: " + err.Error() + ")"
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Workspace %s (%s), depth 2:\n", r.env.WorkingDir(), r.env.Kind()))
	count := 0
	for _, e := range entries {
		if count >= 180 {
			b.WriteString(fmt.Sprintf("... [%d more entries]\n", len(entries)-count))
			break
		}
		if e.IsDir {
			b.WriteString("d " + e.Path + "/\n")
		} else {
			b.WriteString(fmt.Sprintf("f %s (%dB)\n", e.Path, e.Size))
		}
		count++
	}
	var hints []string
	for _, e := range entries {
		base := e.Path
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
		switch base {
		case "go.mod", "pyproject.toml", "setup.py", "setup.cfg", "package.json", "Cargo.toml", "pom.xml", "build.gradle", "Makefile", "tox.ini", "pytest.ini":
			hints = append(hints, e.Path)
		}
	}
	if len(hints) > 0 {
		b.WriteString("\nProject manifests: " + strings.Join(hints, ", ") + "\n")
	}
	return b.String()
}

func detectTestCommand(repoMap string) string {
	switch {
	case strings.Contains(repoMap, "go.mod"):
		return "go test ./..."
	case strings.Contains(repoMap, "pyproject.toml"), strings.Contains(repoMap, "pytest.ini"), strings.Contains(repoMap, "tox.ini"), strings.Contains(repoMap, "setup.py"):
		return "python -m pytest -q <test targets>"
	case strings.Contains(repoMap, "package.json"):
		return "npm test"
	case strings.Contains(repoMap, "Cargo.toml"):
		return "cargo test"
	case strings.Contains(repoMap, "pom.xml"):
		return "mvn test"
	case strings.Contains(repoMap, "build.gradle"):
		return "./gradlew test"
	}
	return ""
}

func argString(raw, key string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func rangeFromArgs(raw string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return ""
	}
	start, end := 0, 0
	if v, ok := m["start_line"].(float64); ok {
		start = int(v)
	}
	if v, ok := m["end_line"].(float64); ok {
		end = int(v)
	}
	if start == 0 && end == 0 {
		return ""
	}
	return fmt.Sprintf("%d-%d", start, end)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func joinErr(existing, add string) string {
	if existing == "" {
		return add
	}
	return existing + "; " + add
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
