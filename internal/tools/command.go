package tools

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gocode/internal/env"
	"gocode/internal/session"
)

// --- run_command ---

type runCommandTool struct {
	cfg   Config
	state *session.State
}

func (t *runCommandTool) Spec() Spec {
	return Spec{
		Name: "run_command",
		Description: "Execute a shell command in the workspace and return exit code, stdout and stderr. " +
			"Use it to run tests, builds and linters. The default timeout is enforced; set timeout_sec for longer suites.",
		Schema: objectSchema([]string{"command"}, map[string]any{
			"command":     map[string]any{"type": "string", "minLength": 1, "maxLength": 20000},
			"workdir":     map[string]any{"type": "string"},
			"timeout_sec": map[string]any{"type": "integer", "minimum": 1, "maximum": 3600},
		}),
	}
}

func (t *runCommandTool) Validate(args map[string]any) error {
	if strings.TrimSpace(stringArg(args, "command")) == "" {
		return fmt.Errorf("command must not be empty")
	}
	return nil
}

func (t *runCommandTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	command := stringArg(args, "command")
	workdir := stringArg(args, "workdir")
	timeout := t.cfg.CommandTimeout
	if secs := intArg(args, "timeout_sec", 0); secs > 0 {
		timeout = time.Duration(secs) * time.Second
		if timeout > t.cfg.MaxCommandTimeout {
			timeout = t.cfg.MaxCommandTimeout
		}
	}
	res, err := e.Exec(ctx, env.ExecRequest{
		Command:        command,
		Workdir:        workdir,
		Timeout:        timeout,
		MaxOutputBytes: 300_000,
	})
	if err != nil {
		return Result{}, err
	}
	isTest := LooksLikeTestCommand(command)
	t.state.RecordCommand(command, res.ExitCode, res.TimedOut, isTest, t.state.StepValue(), res.Duration)

	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	fmt.Fprintf(&b, "duration_ms: %d\n", res.Duration.Milliseconds())
	if res.TimedOut {
		b.WriteString("timed_out: true (the command was killed)\n")
	}
	if res.Truncated {
		b.WriteString("output_truncated: true\n")
	}
	if strings.TrimSpace(res.Stdout) != "" {
		b.WriteString("\n--- stdout ---\n")
		b.WriteString(strings.TrimRight(res.Stdout, "\n"))
		b.WriteString("\n")
	}
	if strings.TrimSpace(res.Stderr) != "" {
		b.WriteString("\n--- stderr ---\n")
		b.WriteString(strings.TrimRight(res.Stderr, "\n"))
		b.WriteString("\n")
	}
	if strings.TrimSpace(res.Stdout) == "" && strings.TrimSpace(res.Stderr) == "" {
		b.WriteString("\n(no output)\n")
	}
	meta := map[string]any{
		"command":     command,
		"exit_code":   res.ExitCode,
		"timed_out":   res.TimedOut,
		"is_test":     isTest,
		"duration_ms": res.Duration.Milliseconds(),
	}
	if isTest {
		meta["test_passed"] = res.ExitCode == 0 && !res.TimedOut
	}
	return Result{Content: b.String(), Meta: meta}, nil
}

// testCommandPatterns is intentionally conservative: a command is treated as
// verification only when it invokes a known test runner.
var testCommandPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bgo\s+test\b`),
	regexp.MustCompile(`(?i)\b(pytest|py\.test)\b`),
	regexp.MustCompile(`(?i)\bpython[0-9.]*\s+-m\s+(pytest|unittest)\b`),
	regexp.MustCompile(`(?i)\btox\b`),
	regexp.MustCompile(`(?i)\b(npm|yarn|pnpm)\s+(run\s+)?test\b`),
	regexp.MustCompile(`(?i)\b(jest|vitest|mocha)\b`),
	regexp.MustCompile(`(?i)\bcargo\s+test\b`),
	regexp.MustCompile(`(?i)\b(mvn|mvnw|gradle|gradlew)\b.*\b(test|check)\b`),
	regexp.MustCompile(`(?i)\bmake\s+(test|check)\b`),
	regexp.MustCompile(`(?i)\b(ctest|rspec|phpunit|dotnet\s+test|swift\s+test|mix\s+test|lein\s+test|sbt\s+test)\b`),
	regexp.MustCompile(`(?i)\bbundle\s+exec\s+\S*test`),
	regexp.MustCompile(`(?i)\bpython[0-9.]*\s+setup\.py\s+test\b`),
}

// LooksLikeTestCommand reports whether cmd invokes a known test runner.
func LooksLikeTestCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	for _, re := range testCommandPatterns {
		if re.MatchString(cmd) {
			return true
		}
	}
	return false
}

// --- update_plan ---

type updatePlanTool struct {
	state *session.State
}

func (t *updatePlanTool) Spec() Spec {
	return Spec{
		Name:        "update_plan",
		Description: "Replace the working plan. Use 3-6 concrete steps; mark exactly one in_progress while working.",
		Schema: objectSchema([]string{"steps"}, map[string]any{
			"steps": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 12,
				"items": objectSchema([]string{"description", "status"}, map[string]any{
					"description": map[string]any{"type": "string", "minLength": 1},
					"status":      map[string]any{"type": "string", "enum": []any{"pending", "in_progress", "done"}},
				}),
			},
		}),
	}
}

func (t *updatePlanTool) Validate(args map[string]any) error { return nil }

func (t *updatePlanTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	raw, _ := args["steps"].([]any)
	var items []session.PlanItem
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		desc, _ := m["description"].(string)
		status, _ := m["status"].(string)
		items = append(items, session.PlanItem{Description: desc, Status: session.PlanStatus(status)})
	}
	if len(items) == 0 {
		return Result{IsError: true, Content: "steps must contain at least one item."}, nil
	}
	t.state.SetPlan(items)
	var b strings.Builder
	b.WriteString("Plan updated:\n")
	for i, it := range items {
		b.WriteString(fmt.Sprintf("%d. [%s] %s\n", i+1, it.Status, it.Description))
	}
	return Result{Content: b.String(), Meta: map[string]any{"plan_items": len(items)}}, nil
}

// --- submit ---

type submitTool struct {
	state *session.State
}

func (t *submitTool) Spec() Spec {
	return Spec{
		Name:        "submit",
		Description: "Finish the task. Provide a concise summary of the root cause, the fix, and the verification command/result. Only call after tests pass.",
		Schema: objectSchema([]string{"summary"}, map[string]any{
			"summary": map[string]any{"type": "string", "minLength": 1, "maxLength": 4000},
		}),
	}
}

func (t *submitTool) Validate(args map[string]any) error {
	if strings.TrimSpace(stringArg(args, "summary")) == "" {
		return fmt.Errorf("summary must not be empty")
	}
	return nil
}

func (t *submitTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	summary := strings.TrimSpace(stringArg(args, "summary"))
	t.state.MarkSubmitted(summary)
	t.state.AddNote("submitted: " + truncateText(summary, 300))
	return Result{
		Content: "Task submitted. Summary recorded:\n" + summary,
		Meta:    map[string]any{"submitted": true},
	}, nil
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
