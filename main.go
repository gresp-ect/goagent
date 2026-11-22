// Command goc is an autonomous software-engineering agent.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gocode/internal/agent"
	"gocode/internal/app"
	"gocode/internal/bench"
	"gocode/internal/config"
)

const version = "0.1.0"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 2
	}
	cmd := args[0]
	rest := args[1:]
	switch cmd {
	case "run":
		return cmdRun(rest)
	case "swebench":
		return cmdSwebench(rest)
	case "eval":
		return cmdEval(rest)
	case "analyze":
		return cmdAnalyze(rest)
	case "experiment":
		return cmdExperiment(rest)
	case "demo":
		return cmdDemo(rest)
	case "tools":
		return cmdTools(rest)
	case "validate":
		return cmdValidate(rest)
	case "version", "--version", "-v":
		fmt.Printf("goc %s\n", version)
		return 0
	case "help", "--help", "-h":
		printUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		printUsage()
		return 2
	}
}

func printUsage() {
	fmt.Print(`Go Code - autonomous coding agent

Usage:
  goc <command> [flags]

Commands:
  run        Run one task against a repository
  swebench   Solve SWE-bench instances and write predictions.jsonl
  eval       Invoke the official SWE-bench evaluation harness
  analyze    Build a trajectory report from recorded runs
  experiment Run baseline vs optimized on SWE-bench instances (optionally official eval)
  demo       Run the offline end-to-end demo / policy ablation
  tools      Print the tool JSON schemas
  validate   Validate configuration and print a summary
  version    Print the version

Global:
  -config path    JSON config file (default: ./gocode.json if present)

Examples:
  goc run -task "Fix Add returning a-b" -repo ./repo
  goc swebench -dataset verified.jsonl -instances django__django-11099 -limit 1
  goc eval -predictions .gocode/predictions.jsonl -dry-run
  goc experiment -dataset verified.jsonl -instances django__django-11099 -eval
  goc analyze -traces .gocode/traces -out report.md
  goc demo
`)
}

// loadConfig resolves the config path and merges defaults.
func loadConfig(path string) (config.Config, string, error) {
	if path == "" {
		if _, err := os.Stat("gocode.json"); err == nil {
			path = "gocode.json"
		}
	}
	if path == "" {
		cfg := config.Default()
		cfg.FillDefaults()
		return cfg, "", cfg.Validate()
	}
	cfg, err := config.Load(path)
	if err != nil {
		return config.Config{}, path, err
	}
	return cfg, path, nil
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

func applyRunOverrides(cfg *config.Config, policy string, maxSteps, budget int) error {
	if policy != "" && !cfg.ApplyPolicyName(policy) {
		return fmt.Errorf("unknown policy %q (use baseline or optimized)", policy)
	}
	if maxSteps > 0 {
		cfg.Agent.MaxSteps = maxSteps
	}
	if budget > 0 {
		cfg.Agent.ContextTokenBudget = budget
	}
	cfg.FillDefaults()
	return cfg.Validate()
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func cmdRun(args []string) int {
	fs := newFlagSet("run")
	configPath := fs.String("config", "", "config JSON path")
	taskText := fs.String("task", "", "task / issue description")
	taskFile := fs.String("task-file", "", "read the task description from a file")
	taskID := fs.String("id", "task", "task identifier")
	repo := fs.String("repo", "", "repository path (overrides environment.workdir)")
	testHint := fs.String("test-hint", "", "suggested test command")
	tracePath := fs.String("trace", "", "trace output path")
	patchOut := fs.String("patch-out", "", "write the final patch to this file")
	policy := fs.String("policy", "", "policy preset: baseline or optimized")
	maxSteps := fs.Int("max-steps", 0, "override agent.max_steps")
	budget := fs.Int("context-budget", 0, "override agent.context_token_budget")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, used, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if err := applyRunOverrides(&cfg, *policy, *maxSteps, *budget); err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if *taskFile != "" {
		data, err := os.ReadFile(*taskFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "read task file:", err)
			return 2
		}
		*taskText = string(data)
	}
	if strings.TrimSpace(*taskText) == "" {
		fmt.Fprintln(os.Stderr, "run: -task or -task-file is required")
		return 2
	}
	if *repo != "" {
		cfg.Env.Workdir = *repo
	}
	if *tracePath == "" {
		*tracePath = filepath.Join(cfg.Output.TracesDir, "task-"+time.Now().Format("20060102-150405")+".jsonl")
	}
	fmt.Print(app.DescribeConfig(cfg, used))

	ctx, cancel := signalContext()
	defer cancel()
	result, err := app.RunTask(ctx, app.RunTaskOptions{
		Config: cfg,
		Task: agent.Task{
			ID:               *taskID,
			ProblemStatement: *taskText,
			Repo:             *repo,
			TestHint:         *testHint,
		},
		TracePath: *tracePath,
		TestHint:  *testHint,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "run failed:", err)
		return 1
	}
	if *patchOut != "" {
		if err := os.MkdirAll(filepath.Dir(*patchOut), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "write patch:", err)
			return 1
		}
		if err := os.WriteFile(*patchOut, []byte(result.Patch), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "write patch:", err)
			return 1
		}
		fmt.Printf("patch written to %s (%d bytes)\n", *patchOut, len(result.Patch))
	}
	if result.Submitted {
		return 0
	}
	return 1
}

func cmdSwebench(args []string) int {
	fs := newFlagSet("swebench")
	configPath := fs.String("config", "", "config JSON path")
	dataset := fs.String("dataset", "", "instances JSONL (exported SWE-bench dataset)")
	instanceIDs := fs.String("instances", "", "comma-separated instance ids")
	limit := fs.Int("limit", 0, "max instances")
	predictions := fs.String("predictions", "", "predictions JSONL output")
	traces := fs.String("traces", "", "trace directory")
	workRoot := fs.String("work-root", "", "workspace directory")
	mirror := fs.String("mirror", "", "repo mirror directory")
	keep := fs.Bool("keep", false, "keep workspaces after the run")
	resume := fs.Bool("resume", false, "skip instances already in predictions")
	policy := fs.String("policy", "", "policy preset: baseline or optimized")
	maxSteps := fs.Int("max-steps", 0, "override agent.max_steps")
	budget := fs.Int("context-budget", 0, "override agent.context_token_budget")
	modelName := fs.String("model-name", "", "model_name_or_path in predictions")
	testHint := fs.String("test-hint", "", "suggested test command")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, used, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if err := applyRunOverrides(&cfg, *policy, *maxSteps, *budget); err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if *dataset == "" {
		*dataset = cfg.Benchmark.DatasetPath
	}
	if *dataset == "" {
		fmt.Fprintln(os.Stderr, "swebench: -dataset is required (export SWE-bench Verified to JSONL; see README)")
		return 2
	}
	if *predictions == "" {
		*predictions = cfg.Benchmark.PredictionsPath
	}
	if *traces == "" {
		*traces = cfg.Output.TracesDir
	}
	if *workRoot == "" {
		*workRoot = cfg.Benchmark.WorkRoot
	}
	if *mirror == "" {
		*mirror = cfg.Benchmark.RepoMirror
	}
	if *modelName == "" {
		*modelName = cfg.Benchmark.ModelName
	}
	cfg.Benchmark.ModelName = *modelName
	cfg.Benchmark.PredictionsPath = *predictions

	instances, err := bench.LoadInstances(*dataset)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load dataset:", err)
		return 1
	}
	var ids []string
	if strings.TrimSpace(*instanceIDs) != "" {
		for _, id := range strings.Split(*instanceIDs, ",") {
			ids = append(ids, strings.TrimSpace(id))
		}
	} else {
		ids = cfg.Benchmark.Instances
	}
	effectiveLimit := *limit
	if effectiveLimit == 0 {
		effectiveLimit = cfg.Benchmark.Limit
	}
	instances = bench.Filter(instances, ids, effectiveLimit)
	if len(instances) == 0 {
		fmt.Fprintln(os.Stderr, "swebench: no instances selected")
		return 1
	}
	provider, err := app.BuildProvider(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "provider:", err)
		return 2
	}
	fmt.Print(app.DescribeConfig(cfg, used))
	fmt.Printf("instances: %d, predictions: %s, traces: %s\n", len(instances), *predictions, *traces)

	ctx, cancel := signalContext()
	defer cancel()
	summary, err := bench.Run(ctx, bench.RunOptions{
		Config:          cfg,
		Instances:       instances,
		Provider:        provider,
		PredictionsPath: *predictions,
		TracesDir:       *traces,
		WorkRoot:        *workRoot,
		Mirror:          *mirror,
		KeepWorkspaces:  *keep || cfg.Benchmark.KeepWorkspaces,
		TestHint:        *testHint,
		SkipCompleted:   *resume || cfg.Benchmark.SkipCompleted,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		return 1
	}
	ran, failed, skipped, submitted := 0, 0, 0, 0
	for _, o := range summary.Outcomes {
		switch {
		case o.Skipped:
			skipped++
		case o.Err != nil:
			failed++
		default:
			ran++
			if o.Result != nil && o.Result.Submitted {
				submitted++
			}
		}
	}
	fmt.Printf("done: ran=%d failed=%d skipped=%d submitted=%d duration=%s\n", ran, failed, skipped, submitted, summary.FinishedAt.Sub(summary.StartedAt).Round(time.Second))
	if failed > 0 && ran == 0 {
		return 1
	}
	return 0
}

func cmdEval(args []string) int {
	fs := newFlagSet("eval")
	configPath := fs.String("config", "", "config JSON path")
	predictions := fs.String("predictions", "", "predictions JSONL")
	dataset := fs.String("dataset", "", "dataset name for the harness")
	runID := fs.String("run-id", "", "harness run id")
	namespace := fs.String("namespace", "", "docker namespace override")
	python := fs.String("python", "", "python executable")
	maxWorkers := fs.Int("max-workers", 0, "harness max workers")
	dryRun := fs.Bool("dry-run", false, "print the harness command without running it")
	reportPath := fs.String("report", "", "write a Markdown evaluation report")
	logDir := fs.String("log-dir", "", "official harness log root to parse")
	extra := fs.String("extra-args", "", "additional harness arguments (space separated)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, _, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if *predictions == "" {
		*predictions = cfg.Benchmark.PredictionsPath
	}
	if *dataset == "" {
		*dataset = cfg.Benchmark.DatasetName
	}
	if *runID == "" {
		*runID = cfg.Benchmark.EvalRunID
	}
	if *namespace == "" {
		*namespace = cfg.Benchmark.EvalNamespace
	}
	if *python == "" {
		*python = cfg.Benchmark.EvalPython
	}
	if *maxWorkers <= 0 {
		*maxWorkers = cfg.Benchmark.MaxWorkers
	}
	if *logDir == "" {
		*logDir = cfg.Benchmark.EvalLogDir
	}
	var extraArgs []string
	if strings.TrimSpace(*extra) != "" {
		extraArgs = strings.Fields(*extra)
	}
	extraArgs = append(extraArgs, cfg.Benchmark.ExtraEvalArgs...)

	ctx, cancel := signalContext()
	defer cancel()
	opt := bench.EvalOptions{
		PredictionsPath: *predictions,
		DatasetName:     *dataset,
		RunID:           *runID,
		Namespace:       *namespace,
		Python:          *python,
		MaxWorkers:      *maxWorkers,
		ExtraArgs:       extraArgs,
		DryRun:          *dryRun,
	}
	if err := bench.RunEval(ctx, opt); err != nil {
		fmt.Fprintln(os.Stderr, "eval:", err)
		return 1
	}
	if *dryRun {
		return 0
	}
	parseRoot := *logDir
	if candidate := filepath.Join(*logDir, *runID); pathExists(candidate) {
		parseRoot = candidate
	}
	report, err := bench.ParseEvalReports(parseRoot)
	if err != nil {
		fmt.Fprintln(os.Stderr, "parse reports:", err)
		return 1
	}
	if len(report.Instances) == 0 {
		fmt.Fprintf(os.Stderr, "no report.json files found under %s; check --log-dir\n", parseRoot)
		return 1
	}
	if *reportPath == "" {
		*reportPath = filepath.Join(filepath.Dir(*predictions), "eval-report.md")
	}
	if err := bench.WriteEvalReport(*reportPath, report); err != nil {
		fmt.Fprintln(os.Stderr, "write report:", err)
		return 1
	}
	fmt.Printf("resolved %d/%d (%.2f%%); report: %s\n", report.Resolved, len(report.Instances), report.ResolvedRate(), *reportPath)
	return 0
}

func cmdAnalyze(args []string) int {
	fs := newFlagSet("analyze")
	traces := fs.String("traces", "", "trace directory")
	out := fs.String("out", "", "Markdown report output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *traces == "" {
		cfg, _, err := loadConfig("")
		if err != nil {
			fmt.Fprintln(os.Stderr, "config error:", err)
			return 2
		}
		*traces = cfg.Output.TracesDir
	}
	if _, err := app.AnalyzeTraces(*traces, *out); err != nil {
		fmt.Fprintln(os.Stderr, "analyze:", err)
		return 1
	}
	return 0
}

func cmdExperiment(args []string) int {
	fs := newFlagSet("experiment")
	configPath := fs.String("config", "", "config JSON path")
	dataset := fs.String("dataset", "", "instances JSONL (exported SWE-bench dataset)")
	instanceIDs := fs.String("instances", "", "comma-separated instance ids")
	limit := fs.Int("limit", 0, "max instances")
	name := fs.String("name", "", "experiment name (default: timestamp)")
	baseDir := fs.String("base-dir", "", "artifact directory (default: .gocode/experiments/<name>)")
	workRoot := fs.String("work-root", "", "workspace directory")
	mirror := fs.String("mirror", "", "repo mirror directory")
	testHint := fs.String("test-hint", "", "suggested test command")
	policies := fs.String("policies", "baseline,optimized", "comma-separated policy presets")
	runEval := fs.Bool("eval", false, "run the official SWE-bench harness for each arm")
	keep := fs.Bool("keep", false, "keep workspaces after the run")
	maxSteps := fs.Int("max-steps", 0, "override agent.max_steps")
	budget := fs.Int("context-budget", 0, "override agent.context_token_budget")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, used, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if err := applyRunOverrides(&cfg, "", *maxSteps, *budget); err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if *dataset == "" {
		*dataset = cfg.Benchmark.DatasetPath
	}
	if *dataset == "" {
		fmt.Fprintln(os.Stderr, "experiment: -dataset is required (export SWE-bench Verified to JSONL; see README)")
		return 2
	}
	instances, err := bench.LoadInstances(*dataset)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load dataset:", err)
		return 1
	}
	var ids []string
	if strings.TrimSpace(*instanceIDs) != "" {
		for _, id := range strings.Split(*instanceIDs, ",") {
			ids = append(ids, strings.TrimSpace(id))
		}
	} else {
		ids = cfg.Benchmark.Instances
	}
	effectiveLimit := *limit
	if effectiveLimit == 0 {
		effectiveLimit = cfg.Benchmark.Limit
	}
	instances = bench.Filter(instances, ids, effectiveLimit)
	if len(instances) == 0 {
		fmt.Fprintln(os.Stderr, "experiment: no instances selected")
		return 1
	}
	var policyList []string
	for _, p := range strings.Split(*policies, ",") {
		if p = strings.TrimSpace(p); p != "" {
			policyList = append(policyList, p)
		}
	}
	provider, err := app.BuildProvider(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "provider:", err)
		return 2
	}
	fmt.Print(app.DescribeConfig(cfg, used))
	ctx, cancel := signalContext()
	defer cancel()
	exp, err := bench.RunExperiment(ctx, bench.ExperimentOptions{
		Config:         cfg,
		Instances:      instances,
		Provider:       provider,
		BaseDir:        *baseDir,
		Name:           *name,
		WorkRoot:       *workRoot,
		Mirror:         *mirror,
		TestHint:       *testHint,
		KeepWorkspaces: *keep || cfg.Benchmark.KeepWorkspaces,
		Policies:       policyList,
		RunEval:        *runEval,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "experiment:", err)
		return 1
	}
	fmt.Printf("experiment report: %s\n", exp.ReportPath)
	return 0
}

func cmdDemo(args []string) int {
	fs := newFlagSet("demo")
	base := fs.String("base", "", "artifact directory")
	budget := fs.Int("budget", 10000, "optimized context token budget")
	maxSteps := fs.Int("max-steps", 20, "max steps per run")
	report := fs.String("report", "", "report path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, cancel := signalContext()
	defer cancel()
	_, err := bench.RunDemo(ctx, bench.DemoOptions{
		BaseDir:       *base,
		ContextBudget: *budget,
		MaxSteps:      *maxSteps,
		ReportPath:    *report,
		Out:           os.Stdout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		return 1
	}
	return 0
}

func cmdTools(args []string) int {
	fs := newFlagSet("tools")
	configPath := fs.String("config", "", "config JSON path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, _, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if err := app.PrintTools(cfg, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "tools:", err)
		return 1
	}
	return 0
}

func cmdValidate(args []string) int {
	fs := newFlagSet("validate")
	configPath := fs.String("config", "", "config JSON path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, used, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid config:", err)
		return 1
	}
	fmt.Print(app.DescribeConfig(cfg, used))
	fmt.Println("config is valid")
	if err := checkProviderEnv(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
	return 0
}

func checkProviderEnv(cfg config.Config) error {
	if cfg.Provider.Type == "mock" {
		return nil
	}
	if strings.TrimSpace(os.Getenv(cfg.Provider.APIKeyEnv)) == "" {
		return fmt.Errorf("environment variable %s is not set; the provider will fail to start", cfg.Provider.APIKeyEnv)
	}
	return nil
}

func pathExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
