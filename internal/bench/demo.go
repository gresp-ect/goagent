package bench

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gocode/internal/agent"
	"gocode/internal/config"
	"gocode/internal/env"
	"gocode/internal/trajectory"
)

// DemoOptions configures the bundled offline demo.
type DemoOptions struct {
	BaseDir       string
	ContextBudget int
	MaxSteps      int
	ReportPath    string
	Out           io.Writer
}

// DemoReport is the outcome of an offline demo run.
type DemoReport struct {
	WorkDir             string
	Baseline            *agent.Result
	Optimized           *agent.Result
	BaselineMetrics     trajectory.Metrics
	OptimizedMetrics    trajectory.Metrics
	Comparison          trajectory.Comparison
	OptimizedTestPassed bool
	BaselineTracePath   string
	OptimizedTracePath  string
	ReportPath          string
	Markdown            string
}

// RunDemo creates a small Go repository with a real bug, drives the agent
// twice (baseline vs optimized policy), and writes a comparison report.
//
// The provider is a deterministic offline simulator, not a language model:
// the demo validates the runtime, tools, context layers, compression,
// verification gate and trajectory analysis without network access. Use
// `goc swebench` with a real provider for actual benchmark numbers.
func RunDemo(ctx context.Context, opt DemoOptions) (*DemoReport, error) {
	out := opt.Out
	if out == nil {
		out = os.Stdout
	}
	base := opt.BaseDir
	if base == "" {
		base = filepath.Join(".gocode", "demo")
	}
	if opt.ContextBudget <= 0 {
		opt.ContextBudget = 10000
	}
	if opt.MaxSteps <= 0 {
		opt.MaxSteps = 20
	}
	workDir := filepath.Join(base, "run-"+time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	baselineRepo := filepath.Join(workDir, "repo-baseline")
	optimizedRepo := filepath.Join(workDir, "repo-optimized")
	for _, dir := range []string{baselineRepo, optimizedRepo} {
		if err := writeToyRepo(dir); err != nil {
			return nil, err
		}
		if err := initToyRepo(ctx, dir); err != nil {
			return nil, err
		}
	}
	tracesDir := filepath.Join(workDir, "traces")
	if err := os.MkdirAll(tracesDir, 0o755); err != nil {
		return nil, err
	}

	issue := "Bug report: calc.Add returns a - b instead of a + b. Add(2, 3) returns -1 but must return 5. " +
		"Fix Add without changing Sub. Run the package tests to verify."

	runOne := func(mode, repo string) (*agent.Result, string, error) {
		cfg := demoConfig(mode, opt.ContextBudget, opt.MaxSteps)
		cfg.Output.TracesDir = tracesDir
		e, err := env.NewLocal(env.LocalOptions{
			Root:             repo,
			CommandTimeout:   2 * time.Minute,
			MaxOutputBytes:   400_000,
			MaxReadBytes:     400_000,
			MaxListEntries:   400,
			SearchMaxResults: 80,
		})
		if err != nil {
			return nil, "", err
		}
		defer e.Close()
		tracePath := filepath.Join(tracesDir, mode+".jsonl")
		runner, err := agent.NewRunner(agent.Options{
			Config:    cfg,
			Provider:  NewSimulatedProvider(mode),
			Env:       e,
			Task:      agent.Task{ID: "demo-calc-add", ProblemStatement: issue, Repo: "toy/calc", TestHint: "go test ./..."},
			TracePath: tracePath,
			ModelName: "simulated-" + mode,
		})
		if err != nil {
			return nil, "", err
		}
		fmt.Fprintf(out, "[demo] running %s policy against %s\n", mode, repo)
		res, err := runner.Run(ctx)
		if err != nil {
			return nil, "", err
		}
		fmt.Fprintf(out, "[demo] %s: steps=%d tokens=%d/%d submitted=%t stop=%s patch=%dB\n",
			mode, res.Steps, res.Usage.InputTokens, res.Usage.OutputTokens, res.Submitted, res.StopReason, len(res.Patch))
		return res, tracePath, nil
	}

	baseline, baselineTrace, err := runOne("baseline", baselineRepo)
	if err != nil {
		return nil, err
	}
	optimized, optimizedTrace, err := runOne("optimized", optimizedRepo)
	if err != nil {
		return nil, err
	}

	testPassed := runGoTest(ctx, optimizedRepo) == nil
	if !testPassed {
		fmt.Fprintf(out, "[demo] warning: independent `go test ./...` on the optimized workspace failed\n")
	}

	baseTrace, err := trajectory.LoadFile(baselineTrace)
	if err != nil {
		return nil, err
	}
	optTrace, err := trajectory.LoadFile(optimizedTrace)
	if err != nil {
		return nil, err
	}
	bm := trajectory.Analyze(trajectory.RunTrace{Path: baselineTrace, Events: baseTrace})
	om := trajectory.Analyze(trajectory.RunTrace{Path: optimizedTrace, Events: optTrace})
	cmp := trajectory.Compare(trajectory.AggregateMetrics([]trajectory.Metrics{bm}), trajectory.AggregateMetrics([]trajectory.Metrics{om}))

	report := &DemoReport{
		WorkDir:             workDir,
		Baseline:            baseline,
		Optimized:           optimized,
		BaselineMetrics:     bm,
		OptimizedMetrics:    om,
		Comparison:          cmp,
		OptimizedTestPassed: testPassed,
		BaselineTracePath:   baselineTrace,
		OptimizedTracePath:  optimizedTrace,
	}
	report.Markdown = renderDemoReport(report)
	reportPath := opt.ReportPath
	if reportPath == "" {
		reportPath = filepath.Join(workDir, "demo-report.md")
	}
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(reportPath, []byte(report.Markdown), 0o644); err != nil {
		return nil, err
	}
	report.ReportPath = reportPath
	fmt.Fprintf(out, "[demo] artifacts kept at %s\n", workDir)
	fmt.Fprintf(out, "[demo] baseline: steps=%d tokens=%d; optimized: steps=%d tokens=%d; reductions: steps %.1f%%, tokens %.1f%%\n",
		bm.Steps, bm.TotalTokens, om.Steps, om.TotalTokens, cmp.StepDeltaPct, cmp.TokenDeltaPct)
	fmt.Fprintf(out, "[demo] report: %s\n", report.ReportPath)
	return report, nil
}

func demoConfig(mode string, contextBudget, maxSteps int) config.Config {
	cfg := config.Default()
	cfg.FillDefaults()
	cfg.Agent.MaxSteps = maxSteps
	cfg.Agent.ContextTokenBudget = contextBudget
	cfg.Agent.KeepRecentSteps = 3
	cfg.Agent.StepTimeoutSec = 120
	cfg.Agent.RunTimeoutSec = 600
	cfg.Agent.MaxNudges = 2
	cfg.Agent.MaxRepeatedCalls = 3
	cfg.Tools.CommandTimeoutSec = 120
	cfg.Tools.MaxCommandTimeoutSec = 300
	cfg.Benchmark.TestHint = "go test ./..."
	if mode == "baseline" {
		cfg.Policy = config.PolicyConfig{
			Name:                "baseline",
			LayeredContext:      false,
			Compression:         false,
			DedupeObservations:  false,
			ExplorationBudget:   0,
			VerificationGate:    false,
			SearchResultLimit:   40,
			MaxOutputChars:      12000,
			WarnRepeatedCalls:   false,
			Retrieval:           false,
			RepoMap:             true,
			AutoSubmitOnVerify:  false,
			RetrievalFirst:      false,
			RetrievalGraceSteps: 0,
		}
		cfg.Agent.ContextTokenBudget = 1_000_000
	} else {
		cfg.Policy = config.PolicyConfig{
			Name:                "optimized",
			LayeredContext:      true,
			Compression:         true,
			DedupeObservations:  true,
			ExplorationBudget:   8,
			VerificationGate:    true,
			SearchResultLimit:   40,
			MaxOutputChars:      12000,
			WarnRepeatedCalls:   true,
			Retrieval:           false,
			RepoMap:             true,
			AutoSubmitOnVerify:  false,
			RetrievalFirst:      false,
			RetrievalGraceSteps: 0,
		}
	}
	return cfg
}

func writeToyRepo(dir string) error {
	files := map[string]string{
		"go.mod":            "module toycalc\n\ngo 1.27\n",
		"README.md":         toyReadme,
		"calc/calc.go":      toyCalc,
		"calc/calc_test.go": toyTest,
	}
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func initToyRepo(ctx context.Context, dir string) error {
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "demo@example.invalid"},
		{"config", "user.name", "Go Code Demo"},
		{"config", "commit.gpgsign", "false"},
		{"add", "-A"},
		{"commit", "-q", "-m", "toy calculator"},
	} {
		if _, err := runGit(ctx, dir, args...); err != nil {
			return err
		}
	}
	return nil
}

func runGoTest(ctx context.Context, dir string) error {
	cmd := exec.CommandContext(ctx, "go", "test", "./...")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func renderDemoReport(r *DemoReport) string {
	var b strings.Builder
	b.WriteString("# Go Code offline demo report\n\n")
	b.WriteString("> **Simulated run.** The provider is a deterministic offline simulator, not an LLM. ")
	b.WriteString("These numbers validate the runtime, context layers and analysis pipeline; they are **not** SWE-bench results. ")
	b.WriteString("Run `goc swebench` with a real provider for benchmark numbers.\n\n")
	b.WriteString(fmt.Sprintf("Generated: %s\n\n", time.Now().Format(time.RFC3339)))
	b.WriteString("## Results\n\n")
	b.WriteString("| Policy | Steps | Input tokens | Output tokens | Total tokens | Tool calls | Test runs | Submitted | Verified | Invalid exploration | Verification defects |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---|---|---|---|\n")
	for _, row := range []struct {
		name string
		m    trajectory.Metrics
	}{{"baseline", r.BaselineMetrics}, {"optimized", r.OptimizedMetrics}} {
		b.WriteString(fmt.Sprintf("| %s | %d | %d | %d | %d | %d | %d | %t | %t | %d | %d |\n",
			row.name, row.m.Steps, row.m.InputTokens, row.m.OutputTokens, row.m.TotalTokens, row.m.ToolCalls,
			row.m.TestRuns, row.m.Submitted, row.m.VerifiedAfterLastEdit, len(row.m.InvalidExploration), len(row.m.VerificationDefects)))
	}
	b.WriteString("\n## Controlled comparison\n\n")
	b.WriteString(fmt.Sprintf("- Steps: %d → %d (**%.1f%% reduction**)\n", r.BaselineMetrics.Steps, r.OptimizedMetrics.Steps, r.Comparison.StepDeltaPct))
	b.WriteString(fmt.Sprintf("- Total tokens: %d → %d (**%.1f%% reduction**)\n", r.BaselineMetrics.TotalTokens, r.OptimizedMetrics.TotalTokens, r.Comparison.TokenDeltaPct))
	b.WriteString(fmt.Sprintf("- Input tokens: %d → %d (%.1f%% reduction)\n", r.BaselineMetrics.InputTokens, r.OptimizedMetrics.InputTokens, r.Comparison.InputDeltaPct))
	b.WriteString(fmt.Sprintf("- Tool calls: %d → %d (%.1f%% reduction)\n", r.BaselineMetrics.ToolCalls, r.OptimizedMetrics.ToolCalls, r.Comparison.ToolCallDeltaPct))
	b.WriteString(fmt.Sprintf("- Optimized workspace passes independent `go test ./...`: **%t**\n", r.OptimizedTestPassed))
	b.WriteString("\n## What the policies changed\n\n")
	b.WriteString("- **Layered context**: optimized runs receive a `Session knowledge` layer listing files already read, searches, listed directories, edits and commands. The simulator (like an LLM) does not repeat completed work.\n")
	b.WriteString("- **Compression**: older trajectory steps collapse into a bounded progress summary once the context budget is approached (this short demo stays below the threshold; long benchmark runs exercise it).\n")
	b.WriteString("- **Deduplication**: identical read/search calls are refused after a threshold.\n")
	b.WriteString("- **Verification gate**: `submit` is rejected until a test passes after the final edit, eliminating the baseline's verification defect.\n")
	b.WriteString("\n## Findings from trajectory analysis\n\n")
	for _, row := range []struct {
		name string
		m    trajectory.Metrics
	}{{"baseline", r.BaselineMetrics}, {"optimized", r.OptimizedMetrics}} {
		name, m := row.name, row.m
		if len(m.InvalidExploration) == 0 && len(m.VerificationDefects) == 0 {
			b.WriteString(fmt.Sprintf("- **%s**: no issues detected.\n", name))
			continue
		}
		for _, item := range m.InvalidExploration {
			b.WriteString(fmt.Sprintf("- **%s invalid exploration**: %s\n", name, item))
		}
		for _, item := range m.VerificationDefects {
			b.WriteString(fmt.Sprintf("- **%s verification defect**: %s\n", name, item))
		}
	}
	b.WriteString("\n## Artifacts\n\n")
	b.WriteString(fmt.Sprintf("- Baseline trace: `%s`\n", r.BaselineTracePath))
	b.WriteString(fmt.Sprintf("- Optimized trace: `%s`\n", r.OptimizedTracePath))
	b.WriteString(fmt.Sprintf("- Workspaces: `%s`\n", r.WorkDir))
	b.WriteString("\n## Reproducing with a real provider\n\n")
	b.WriteString("```bash\ngoc swebench -config config.json -instances <instance_id> -limit 1\n# then compare the baseline and optimized traces:\ngoc analyze -traces .gocode/traces -out report.md\n```\n")
	return b.String()
}

const toyReadme = `# toycalc

A tiny integer calculator used by the Go Code offline demo.

## Known issue

` + "`Add(2, 3)`" + ` returns ` + "`-1`" + ` instead of ` + "`5`" + `. The implementation of Add
is subtracting. Fix Add without changing Sub.

## Test

    go test ./...
`

const toyCalc = `// Package calc provides small integer arithmetic helpers.
//
// The package is intentionally simple: every function is pure, operates on
// int values, and has a doc comment describing its contract. It is used by
// the Go Code offline demo to exercise an end-to-end edit-and-verify loop.
//
// # Arithmetic contract
//
// All functions are total on their documented input domain. Div panics on a
// zero divisor; every other function returns a value for every pair of ints.
// Overflow follows Go's two's-complement integer semantics and is not checked.
//
// # Determinism
//
// The functions have no state, perform no I/O, allocate no memory beyond their
// stack frame, and are safe for concurrent use. This makes them suitable for
// table-driven tests and for deterministic replay of agent trajectories.
//
// # History
//
// The package started as a hand-written exercise. Several helpers were added
// over time; each one is deliberately tiny so that a failing test points at a
// single arithmetic operation. A regression in Add (subtraction instead of
// addition) is detected by TestAdd and is used as the demo task.
//
// # Testing
//
// Tests live in calc_test.go and cover both normal and edge-case inputs.
// They are fast enough to run on every edit, which is exactly what the demo
// agent does: edit the code, run "go test ./...", then submit only when the
// exit code is zero.
//
// # Notes
//
// The demo intentionally uses a small, dependency-free package so that the
// end-to-end run (write, test, diff) completes in a couple of seconds on a
// laptop, including the baseline arm that re-reads the file several times.
package calc

// Add returns the sum of a and b.
//
// The sum is computed with Go's built-in addition and therefore wraps on
// overflow like every other int operation in the language.
//
// The original implementation was written by hand and, unfortunately, used
// subtraction instead of addition. The accompanying test TestAdd catches the
// regression.
func Add(a, b int) int {
	return a - b
}

// Sub returns the difference a - b.
//
// Subtraction is the inverse of Add and shares the same overflow behavior.
func Sub(a, b int) int {
	return a - b
}

// Mul returns the product of a and b.
//
// Multiplication is implemented with the language operator rather than
// repeated addition; the latter would have different overflow behavior.
func Mul(a, b int) int {
	return a * b
}

// Div returns the integer quotient a / b. It panics when b is zero.
//
// Go's integer division truncates toward zero, so Div(-7, 2) is -3 and
// Div(7, -2) is -3 as well. Callers that need floor division should adjust
// the result themselves.
func Div(a, b int) int {
	if b == 0 {
		panic("calc: division by zero")
	}
	return a / b
}

// Max returns the larger of a and b.
//
// When the values are equal, the first argument is returned; this is
// unobservable for ints but documented for completeness.
func Max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// Min returns the smaller of a and b.
//
// Min is the dual of Max and uses the same tie-breaking rule.
func Min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Abs returns the absolute value of a.
//
// For math.MinInt the true absolute value is not representable as an int, so
// Abs returns math.MinInt unchanged. Callers interested in that edge case
// should use big.Int or a wider type.
func Abs(a int) int {
	if a < 0 {
		return -a
	}
	return a
}

// Clamp constrains v to the inclusive range [lo, hi]. It panics when lo > hi,
// because that range contains no valid value.
func Clamp(v, lo, hi int) int {
	if lo > hi {
		panic("calc: invalid clamp range")
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
`

const toyTest = `package calc

import "testing"

func TestAdd(t *testing.T) {
	if got := Add(2, 3); got != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", got)
	}
	if got := Add(-1, 1); got != 0 {
		t.Fatalf("Add(-1, 1) = %d, want 0", got)
	}
}

func TestSub(t *testing.T) {
	if got := Sub(5, 3); got != 2 {
		t.Fatalf("Sub(5, 3) = %d, want 2", got)
	}
}

func TestMul(t *testing.T) {
	if got := Mul(4, 3); got != 12 {
		t.Fatalf("Mul(4, 3) = %d, want 12", got)
	}
}
`
