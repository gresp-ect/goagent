package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// GoalStatus describes the lifecycle state of a multi-turn GoalController run.
type GoalStatus string

const (
	GoalIdle      GoalStatus = "idle"
	GoalActive    GoalStatus = "active"
	GoalPaused    GoalStatus = "paused"
	GoalCompleted GoalStatus = "completed"
	GoalFailed    GoalStatus = "failed"
)

// GoalOptions configures a GoalController.
type GoalOptions struct {
	MaxRounds int // Maximum autonomous turns before pausing (default 6).
	OnRound   func(round int, res TurnResult)
}

// GoalSnapshot captures the current GoalController state.
type GoalSnapshot struct {
	Description string
	Status      GoalStatus
	Rounds      int
	MaxRounds   int
	LastText    string
	StopReason  string
	UpdatedAt   time.Time
}

// GoalController drives multi-turn autonomous execution over an Agent, treating
// each <final> as a turn boundary rather than unconditional completion until
// verification passes, open todos are resolved, and the model confirms the goal
// is complete (with explicit <goal_complete> or clean post-review confirmation).
type GoalController struct {
	agent     *Agent
	maxRounds int
	onRound   func(round int, res TurnResult)

	mu   sync.Mutex
	snap GoalSnapshot
}

// NewGoalController wraps agent in a multi-turn GoalController.
func NewGoalController(ag *Agent, opt GoalOptions) *GoalController {
	maxRounds := opt.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 6
	}
	return &GoalController{
		agent:     ag,
		maxRounds: maxRounds,
		onRound:   opt.OnRound,
		snap: GoalSnapshot{
			Status:    GoalIdle,
			MaxRounds: maxRounds,
			UpdatedAt: time.Now(),
		},
	}
}

// Snapshot returns a copy of the current goal state.
func (g *GoalController) Snapshot() GoalSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.snap
}

// Pause marks an active goal as paused.
func (g *GoalController) Pause(reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.snap.Status == GoalActive {
		g.snap.Status = GoalPaused
		g.snap.StopReason = reason
		g.snap.UpdatedAt = time.Now()
	}
}

// Start runs a new goal from description through multi-turn evaluation and refinement.
func (g *GoalController) Start(ctx context.Context, description string) (GoalSnapshot, error) {
	description = strings.TrimSpace(description)
	if description == "" {
		return g.Snapshot(), fmt.Errorf("goal description must not be empty")
	}
	g.mu.Lock()
	g.snap = GoalSnapshot{
		Description: description,
		Status:      GoalActive,
		MaxRounds:   g.maxRounds,
		UpdatedAt:   time.Now(),
	}
	g.mu.Unlock()

	prompt := fmt.Sprintf(
		"Goal mode active. Accomplish the following goal thoroughly with planning, execution, verification, and critique/refinement:\n\n%s\n\nWhen all verification and refinement rounds are complete and no todo items remain open, conclude your turn with <goal_complete>.",
		description,
	)
	return g.drive(ctx, prompt, false)
}

// Answer supplies a clarification answer for a paused goal waiting on ask_user
// and resumes autonomous goal execution.
func (g *GoalController) Answer(ctx context.Context, answer string) (GoalSnapshot, error) {
	g.mu.Lock()
	if g.snap.Status != GoalPaused {
		st := g.snap.Status
		g.mu.Unlock()
		return g.Snapshot(), fmt.Errorf("goal is not paused (status=%s)", st)
	}
	g.snap.Status = GoalActive
	g.snap.StopReason = ""
	g.snap.UpdatedAt = time.Now()
	g.mu.Unlock()

	return g.drive(ctx, answer, true)
}

// Resume continues a paused goal without a pending ask_user prompt.
func (g *GoalController) Resume(ctx context.Context) (GoalSnapshot, error) {
	g.mu.Lock()
	if g.snap.Status != GoalPaused {
		st := g.snap.Status
		g.mu.Unlock()
		return g.Snapshot(), fmt.Errorf("goal is not paused (status=%s)", st)
	}
	g.snap.Status = GoalActive
	g.snap.StopReason = ""
	g.snap.UpdatedAt = time.Now()
	g.mu.Unlock()

	if g.agent.PendingAsk() != nil {
		return g.Snapshot(), fmt.Errorf("goal has a pending ask_user question; call Answer instead")
	}
	return g.drive(ctx, g.continuationPrompt(), false)
}

func (g *GoalController) drive(ctx context.Context, firstPrompt string, resumeAsk bool) (GoalSnapshot, error) {
	nextPrompt := firstPrompt
	usingResume := resumeAsk
	consecutiveNoTool := 0

	for {
		if err := ctx.Err(); err != nil {
			g.finish(GoalPaused, "canceled", err.Error())
			return g.Snapshot(), err
		}

		g.mu.Lock()
		if g.snap.Status != GoalActive {
			snap := g.snap
			g.mu.Unlock()
			return snap, nil
		}
		if g.snap.Rounds >= g.maxRounds {
			g.snap.Status = GoalPaused
			g.snap.StopReason = "max_rounds"
			g.snap.UpdatedAt = time.Now()
			snap := g.snap
			g.mu.Unlock()
			return snap, nil
		}
		g.snap.Rounds++
		round := g.snap.Rounds
		g.mu.Unlock()

		var (
			res TurnResult
			err error
		)
		if usingResume {
			res, err = g.agent.ResumeAsk(ctx, nextPrompt)
			usingResume = false
		} else {
			res, err = g.agent.RunTurn(ctx, nextPrompt)
		}

		if g.onRound != nil {
			g.onRound(round, res)
		}

		if err != nil {
			st := GoalFailed
			if res.StopReason == StopCanceled {
				st = GoalPaused
			}
			g.finish(st, res.StopReason, res.Text)
			return g.Snapshot(), err
		}

		if res.StopReason == StopWaitingInput && res.PendingAsk != nil {
			g.finish(GoalPaused, StopWaitingInput, res.Text)
			return g.Snapshot(), nil
		}
		if res.StopReason != StopDone {
			g.finish(GoalPaused, res.StopReason, res.Text)
			return g.Snapshot(), nil
		}

		hasOpen := g.agent != nil && g.agent.tools != nil && hasOpenTodos(g.agent.tools.Todos())
		explicitDone := strings.Contains(res.Text, "<goal_complete>")
		if explicitDone && !hasOpen {
			clean := strings.TrimSpace(strings.ReplaceAll(res.Text, "<goal_complete>", ""))
			g.finish(GoalCompleted, "goal_complete", clean)
			return g.Snapshot(), nil
		}

		// Check if the turn executed tools or confirmed completion cleanly after at least one continuation.
		if res.Steps <= 1 && round > 1 && !hasOpen {
			consecutiveNoTool++
		} else {
			consecutiveNoTool = 0
		}
		if consecutiveNoTool >= 2 && !hasOpen {
			g.finish(GoalCompleted, "verified_complete", res.Text)
			return g.Snapshot(), nil
		}

		nextPrompt = g.continuationPrompt()
	}
}

func (g *GoalController) continuationPrompt() string {
	var parts []string
	parts = append(parts, "Continue the active Goal: inspect your latest output and verification results critically. If there are open todos, remaining defects, or improvements, fix and re-verify them. Only if everything is verified and complete, summarize cleanly and include <goal_complete>.")
	if g.agent != nil && g.agent.tools != nil {
		if todos := g.agent.tools.Todos(); hasOpenTodos(todos) {
			parts = append(parts, "Open todo list:\n"+formatTodosForPrompt(todos))
		}
	}
	g.mu.Lock()
	round := g.snap.Rounds
	maxRounds := g.snap.MaxRounds
	g.mu.Unlock()
	if maxRounds > 0 && round >= maxRounds-1 {
		parts = append(parts, fmt.Sprintf("Goal round notice: %d/%d rounds completed; prioritize closing verification and finalizing cleanly.", round, maxRounds))
	}
	return strings.Join(parts, "\n\n")
}

func (g *GoalController) finish(status GoalStatus, reason, lastText string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.snap.Status = status
	g.snap.StopReason = reason
	if strings.TrimSpace(lastText) != "" {
		g.snap.LastText = lastText
	}
	g.snap.UpdatedAt = time.Now()
}
