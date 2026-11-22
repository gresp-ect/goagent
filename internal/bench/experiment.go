package bench

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gocode/internal/config"
	"gocode/internal/llm"
	"gocode/internal/trajectory"
)

// ExperimentOptions configures a controlled baseline-vs-optimized comparison
// on one or more SWE-bench instances.
type ExperimentOptions struct {
	Config         config.Config
	Instances      []Instance
	Provider       llm.Provider
	BaseDir        string
	Name           string
	WorkRoot       string
	Mirror         string
	TestHint       string
	KeepWorkspaces bool
	Policies       []string
	RunEval        bool
	Out            io.Writer
}

// Arm is one policy arm of an experiment.
type Arm struct {
	Policy          string
	Dir             string
	PredictionsPath string
	TracesDir       string
	Summary         *RunSummary
	Metrics         trajectory.Aggregate
	Runs            []trajectory.Metrics
	Eval            *EvalReport
	EvalErr         string
	Err             error
}

// Experiment is the result of a controlled comparison.
type Experiment struct {
	Dir          string
	Name         string
	InstanceIDs  []string
	Model        string
	ProviderName string
	DatasetName  string
	EnvKind      string
	Arms         []Arm
	Baseline     *Arm
	Optimized    *Arm
	Comparison   trajectory.Comparison
	ReportPath   string
	Markdown     string
}

// RunExperiment runs each policy preset on the same instances, writes
// per-arm predictions and traces, optionally invokes the official SWE-bench
// harness for each arm, and writes a Markdown comparison report.
func RunExperiment(ctx context.Context, opt ExperimentOptions) (*Experiment, error) {
	if opt.Provider == nil {
		return nil, fmt.Errorf("experiment: provider is required")
	}
	out := opt.Out
	if out == nil {
		out = os.Stdout
	}
	name := strings.TrimSpace(opt.Name)
	if name == "" {
		name = "verified-" + time.Now().Format("20060102-150405")
	}
	base := opt.BaseDir
	if base == "" {
		base = filepath.Join(".gocode", "experiments", name)
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, err
	}
	policies := opt.Policies
	if len(policies) == 0 {
		policies = []string{"baseline", "optimized"}
	}
	exp := &Experiment{
		Dir:          base,
		Name:         name,
		Model:        opt.Config.Benchmark.ModelName,
		ProviderName: opt.Provider.Name(),
		DatasetName:  opt.Config.Benchmark.DatasetName,
		EnvKind:      opt.Config.Env.Type,
	}
	for _, inst := range opt.Instances {
		exp.InstanceIDs = append(exp.InstanceIDs, inst.InstanceID)
	}
	if exp.Model == "" {
		exp.Model = opt.Config.Provider.Model
	}

	started := time.Now()
	for _, policy := range policies {
		armDir := filepath.Join(base, policy)
		tracesDir := filepath.Join(armDir, "traces")
		if err := os.MkdirAll(tracesDir, 0o755); err != nil {
			return nil, err
		}
		cfg := opt.Config
		if !cfg.ApplyPolicyName(policy) {
			return nil, fmt.Errorf("experiment: unknown policy %q", policy)
		}
		cfg.FillDefaults()
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("experiment policy %s: %w", policy, err)
		}
		cfg.Benchmark.PredictionsPath = filepath.Join(armDir, "predictions.jsonl")
		cfg.Output.TracesDir = tracesDir
		workRoot := opt.WorkRoot
		if workRoot == "" {
			workRoot = filepath.Join(armDir, "work")
		}
		// Fresh predictions per arm; Run appends otherwise.
		_ = os.Remove(cfg.Benchmark.PredictionsPath)

		arm := Arm{
			Policy:          policy,
			Dir:             armDir,
			PredictionsPath: cfg.Benchmark.PredictionsPath,
			TracesDir:       tracesDir,
		}
		fmt.Fprintf(out, "[experiment] %s: running %d instance(s) with policy %s\n", name, len(opt.Instances), policy)
		summary, err := Run(ctx, RunOptions{
			Config:          cfg,
			Instances:       opt.Instances,
			Provider:        opt.Provider,
			PredictionsPath: cfg.Benchmark.PredictionsPath,
			TracesDir:       tracesDir,
			WorkRoot:        workRoot,
			Mirror:          opt.Mirror,
			KeepWorkspaces:  opt.KeepWorkspaces,
			TestHint:        opt.TestHint,
			SkipCompleted:   false,
		})
		arm.Summary = summary
		if err != nil {
			arm.Err = err
			exp.Arms = append(exp.Arms, arm)
			continue
		}
		if summary != nil {
			for _, o := range summary.Outcomes {
				if o.Err != nil && arm.Err == nil {
					arm.Err = o.Err
				}
			}
		}
		traces, terr := trajectory.LoadDir(tracesDir)
		if terr != nil {
			arm.Err = terr
		}
		for _, tr := range traces {
			m := trajectory.Analyze(tr)
			arm.Runs = append(arm.Runs, m)
		}
		arm.Metrics = trajectory.AggregateMetrics(arm.Runs)
		if opt.RunEval {
			arm.Eval, arm.EvalErr = runArmEval(ctx, cfg, arm, name)
		}
		exp.Arms = append(exp.Arms, arm)
		fmt.Fprintf(out, "[experiment] %s: steps=%d tokens=%d verified=%d/%d trace_dir=%s\n",
			policy, arm.Metrics.TotalSteps, arm.Metrics.TotalTokens, arm.Metrics.VerifiedRuns, arm.Metrics.Runs, tracesDir)
	}
	for i := range exp.Arms {
		switch exp.Arms[i].Policy {
		case "baseline":
			exp.Baseline = &exp.Arms[i]
		case "optimized":
			exp.Optimized = &exp.Arms[i]
		}
	}
	if exp.Baseline != nil && exp.Optimized != nil {
		exp.Comparison = trajectory.Compare(exp.Baseline.Metrics, exp.Optimized.Metrics)
	}
	exp.Markdown = renderExperimentReport(exp, started)
	exp.ReportPath = filepath.Join(base, "experiment-report.md")
	if err := os.WriteFile(exp.ReportPath, []byte(exp.Markdown), 0o644); err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "[experiment] report: %s\n", exp.ReportPath)
	if exp.Baseline != nil && exp.Optimized != nil {
		fmt.Fprintf(out, "[experiment] steps %d -> %d (%.1f%%), tokens %d -> %d (%.1f%%)\n",
			exp.Baseline.Metrics.TotalSteps, exp.Optimized.Metrics.TotalSteps, exp.Comparison.StepDeltaPct,
			exp.Baseline.Metrics.TotalTokens, exp.Optimized.Metrics.TotalTokens, exp.Comparison.TokenDeltaPct)
	}
	return exp, nil
}

func runArmEval(ctx context.Context, cfg config.Config, arm Arm, name string) (*EvalReport, string) {
	runID := "goc-" + sanitizeName(name) + "-" + sanitizeName(arm.Policy)
	reportDir := filepath.Join(arm.Dir, "eval-reports")
	extra := append([]string{}, cfg.Benchmark.ExtraEvalArgs...)
	extra = append(extra, "--report_dir", reportDir)
	err := RunEval(ctx, EvalOptions{
		PredictionsPath: arm.PredictionsPath,
		DatasetName:     cfg.Benchmark.DatasetName,
		RunID:           runID,
		Python:          cfg.Benchmark.EvalPython,
		MaxWorkers:      cfg.Benchmark.MaxWorkers,
		ExtraArgs:       extra,
	})
	if err != nil {
		return nil, err.Error()
	}
	logsDir := filepath.Join(cfg.Benchmark.EvalLogDir, runID)
	report, perr := ParseEvalReports(logsDir)
	if perr != nil {
		return nil, perr.Error()
	}
	if len(report.Instances) == 0 {
		return nil, "official harness produced no per-instance report.json under " + logsDir
	}
	return report, ""
}

func renderExperimentReport(exp *Experiment, started time.Time) string {
	var b strings.Builder
	b.WriteString("# Go Code SWE-bench Verified experiment\n\n")
	b.WriteString(fmt.Sprintf("Generated: %s  \nDuration: %s\n\n", time.Now().Format(time.RFC3339), time.Since(started).Round(time.Second)))
	b.WriteString("## Setup\n\n")
	b.WriteString(fmt.Sprintf("- Dataset: `%s`\n", exp.DatasetName))
	b.WriteString(fmt.Sprintf("- Instances: `%s`\n", strings.Join(exp.InstanceIDs, "`, `")))
	b.WriteString(fmt.Sprintf("- Model: `%s` (%s)\n", exp.Model, exp.ProviderName))
	b.WriteString(fmt.Sprintf("- Environment: `%s`\n", exp.EnvKind))
	b.WriteString("- Arms share the same model, tools, environment, task text and instance checkout. Only the policy preset differs.\n\n")

	b.WriteString("## Policy levers\n\n")
	b.WriteString("| Lever | baseline | optimized |\n|---|---|---|\n")
	b.WriteString("| layered context | off | on |\n| compression | off | on |\n| duplicate-call dedupe | off | on |\n")
	b.WriteString("| repository map | off | off (retrieval replaces it) |\n")
	b.WriteString("| issue-driven retrieval | off | on |\n")
	b.WriteString("| tool-output cap | 30000 chars | 8000 chars |\n")
	b.WriteString("| exploration budget | 0 | 10 |\n| verification gate | off | on |\n")
	b.WriteString("| auto-submit after verification | off | on |\n")
	b.WriteString("| retrieval-first tool gating | off | on (2 steps) |\n\n")

	b.WriteString("## Results\n\n")
	b.WriteString("| Arm | Runs | Steps | Input tokens | Output tokens | Total tokens | Tool calls | Test runs | Edits | Submitted | Verified | Invalid exploration | Verification defects |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, arm := range exp.Arms {
		m := arm.Metrics
		b.WriteString(fmt.Sprintf("| %s | %d | %d | %d | %d | %d | %.1f | %d | %d | %d | %d | %d | %d |\n",
			arm.Policy, m.Runs, m.TotalSteps, m.TotalInput, m.TotalOutput, m.TotalTokens, m.MeanToolCalls,
			sumRuns(arm.Runs, func(x trajectory.Metrics) int { return x.TestRuns }),
			sumRuns(arm.Runs, func(x trajectory.Metrics) int { return x.Edits }),
			m.SubmittedRuns, m.VerifiedRuns, m.InvalidExplorationRuns, m.VerificationDefectRuns))
	}
	if exp.Baseline != nil && exp.Optimized != nil {
		c := exp.Comparison
		b.WriteString("\n## Controlled comparison\n\n")
		b.WriteString(fmt.Sprintf("- Steps: %d → %d (**%.1f%% reduction**)\n", exp.Baseline.Metrics.TotalSteps, exp.Optimized.Metrics.TotalSteps, c.StepDeltaPct))
		b.WriteString(fmt.Sprintf("- Total tokens: %d → %d (**%.1f%% reduction**)\n", exp.Baseline.Metrics.TotalTokens, exp.Optimized.Metrics.TotalTokens, c.TokenDeltaPct))
		b.WriteString(fmt.Sprintf("- Input tokens: %d → %d (%.1f%% reduction)\n", exp.Baseline.Metrics.TotalInput, exp.Optimized.Metrics.TotalInput, c.InputDeltaPct))
		b.WriteString(fmt.Sprintf("- Tool calls: %.1f → %.1f (%.1f%% reduction)\n", c.Baseline.MeanToolCalls, c.Optimized.MeanToolCalls, c.ToolCallDeltaPct))
		b.WriteString("\n### Design targets\n\n")
		stepsOK := c.StepDeltaPct >= 34
		tokensOK := c.TokenDeltaPct >= 45
		b.WriteString(fmt.Sprintf("- Steps reduced by at least 34%%: **%t** (measured %.1f%%)\n", stepsOK, c.StepDeltaPct))
		b.WriteString(fmt.Sprintf("- Tokens reduced by at least 45%%: **%t** (measured %.1f%%)\n", tokensOK, c.TokenDeltaPct))
		evalStatus := "pending"
		if exp.Optimized.Eval != nil {
			if exp.Optimized.Eval.Resolved == len(exp.Optimized.Eval.Instances) {
				evalStatus = "passed"
			} else {
				evalStatus = "failed"
			}
		}
		b.WriteString(fmt.Sprintf("- Official evaluation on the optimized arm: **%s**\n", evalStatus))
	}
	b.WriteString("\n## Official evaluation\n\n")
	for _, arm := range exp.Arms {
		switch {
		case arm.EvalErr != "":
			b.WriteString(fmt.Sprintf("- **%s**: not evaluated: %s\n", arm.Policy, arm.EvalErr))
		case arm.Eval != nil:
			b.WriteString(fmt.Sprintf("- **%s**: resolved **%d/%d** (%.1f%%)\n", arm.Policy, arm.Eval.Resolved, len(arm.Eval.Instances), arm.Eval.ResolvedRate()))
			for _, inst := range arm.Eval.Instances {
				b.WriteString(fmt.Sprintf("  - `%s`: resolved=%t patch_applied=%t\n", inst.InstanceID, inst.Resolved, inst.PatchApplied))
			}
		default:
			b.WriteString(fmt.Sprintf("- **%s**: not run (use `-eval` to invoke `swebench.harness.run_evaluation`)\n", arm.Policy))
		}
	}
	b.WriteString("\n## Findings from trajectory analysis\n\n")
	for _, arm := range exp.Arms {
		issues := 0
		for _, m := range arm.Runs {
			for _, item := range m.InvalidExploration {
				b.WriteString(fmt.Sprintf("- **%s** (`%s`) invalid exploration: %s\n", arm.Policy, m.InstanceID, item))
				issues++
			}
			for _, item := range m.VerificationDefects {
				b.WriteString(fmt.Sprintf("- **%s** (`%s`) verification defect: %s\n", arm.Policy, m.InstanceID, item))
				issues++
			}
			if m.InstanceID != "" {
				b.WriteString(fmt.Sprintf("- **%s** (`%s`): reads %d (duplicate %d), searches %d (empty %d), listings %d, tests %d (failed %d), first edit step %d\n",
					arm.Policy, m.InstanceID, m.ReadCalls, m.DuplicateReads, m.SearchCalls, m.EmptySearches, m.ListCalls, m.TestRuns, m.FailedTestRuns, m.FirstEditStep))
			}
		}
		if issues == 0 {
			b.WriteString(fmt.Sprintf("- **%s**: no invalid exploration or verification defects detected.\n", arm.Policy))
		}
	}
	b.WriteString("\n## Artifacts\n\n")
	for _, arm := range exp.Arms {
		b.WriteString(fmt.Sprintf("- %s predictions: `%s`\n", arm.Policy, arm.PredictionsPath))
		b.WriteString(fmt.Sprintf("- %s traces: `%s`\n", arm.Policy, arm.TracesDir))
	}
	b.WriteString(fmt.Sprintf("- Experiment directory: `%s`\n", exp.Dir))
	b.WriteString("\n## Reproduce\n\n```bash\n")
	b.WriteString(fmt.Sprintf("goc experiment -config <config> -dataset <verified.jsonl> -instances %s -eval\n", strings.Join(exp.InstanceIDs, ",")))
	b.WriteString("```\n")
	return b.String()
}

func sumRuns(runs []trajectory.Metrics, f func(trajectory.Metrics) int) int {
	total := 0
	for _, m := range runs {
		total += f(m)
	}
	return total
}
