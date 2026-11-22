package bench

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"gocode/internal/agent"
	"gocode/internal/config"
	"gocode/internal/env"
	"gocode/internal/llm"
)

// RunOptions configures a SWE-bench solving run.
type RunOptions struct {
	Config          config.Config
	Instances       []Instance
	Provider        llm.Provider
	PredictionsPath string
	TracesDir       string
	WorkRoot        string
	Mirror          string
	KeepWorkspaces  bool
	TestHint        string
	SkipCompleted   bool
	Limit           int
	Logf            func(format string, args ...any)
}

// InstanceOutcome is the result of one instance.
type InstanceOutcome struct {
	InstanceID string
	Result     *agent.Result
	TracePath  string
	Workspace  string
	Err        error
	Skipped    bool
}

// RunSummary aggregates a solving run.
type RunSummary struct {
	StartedAt       time.Time
	FinishedAt      time.Time
	Outcomes        []InstanceOutcome
	PredictionsPath string
}

// Run solves each instance and writes SWE-bench predictions.
//
// The agent's patch is extracted with `git diff` from the prepared workspace
// (or the preloaded container), so the output is directly consumable by the
// official `swebench.harness.run_evaluation` command.
func Run(ctx context.Context, opt RunOptions) (*RunSummary, error) {
	if opt.Provider == nil {
		return nil, fmt.Errorf("bench: provider is required")
	}
	sum := &RunSummary{StartedAt: time.Now(), PredictionsPath: opt.PredictionsPath}
	logf := opt.Logf
	if logf == nil {
		logf = func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	}
	done := map[string]bool{}
	if opt.SkipCompleted {
		var err error
		done, err = CompletedIDs(opt.PredictionsPath)
		if err != nil {
			return nil, fmt.Errorf("read existing predictions: %w", err)
		}
	}
	instances := opt.Instances
	if opt.Limit > 0 && len(instances) > opt.Limit {
		instances = instances[:opt.Limit]
	}
	for idx, inst := range instances {
		if ctx.Err() != nil {
			return sum, ctx.Err()
		}
		if done[inst.InstanceID] {
			sum.Outcomes = append(sum.Outcomes, InstanceOutcome{InstanceID: inst.InstanceID, Skipped: true})
			logf("[%d/%d] %s: skipped (already in predictions)", idx+1, len(instances), inst.InstanceID)
			continue
		}
		if err := inst.Validate(); err != nil {
			sum.Outcomes = append(sum.Outcomes, InstanceOutcome{InstanceID: inst.InstanceID, Err: err})
			logf("[%d/%d] %s: invalid instance: %v", idx+1, len(instances), inst.InstanceID, err)
			continue
		}
		logf("[%d/%d] %s: preparing workspace...", idx+1, len(instances), inst.InstanceID)
		outcome := solveInstance(ctx, opt.Config, inst, opt, logf)
		sum.Outcomes = append(sum.Outcomes, outcome)
		if outcome.Err != nil {
			logf("[%d/%d] %s: FAILED: %v", idx+1, len(instances), inst.InstanceID, outcome.Err)
			continue
		}
		r := outcome.Result
		if r != nil {
			logf("[%d/%d] %s: steps=%d in/out=%d/%d submitted=%t patch=%dB stop=%s trace=%s",
				idx+1, len(instances), inst.InstanceID, r.Steps, r.Usage.InputTokens, r.Usage.OutputTokens,
				r.Submitted, len(r.Patch), r.StopReason, r.TracePath)
		}
	}
	sum.FinishedAt = time.Now()
	return sum, nil
}

func solveInstance(ctx context.Context, cfg config.Config, inst Instance, opt RunOptions, logf func(string, ...any)) InstanceOutcome {
	out := InstanceOutcome{InstanceID: inst.InstanceID}
	traceDir := opt.TracesDir
	if traceDir == "" {
		traceDir = cfg.Output.TracesDir
	}
	tracePath := filepath.Join(traceDir, sanitizeName(inst.InstanceID)+"-"+sanitizeName(cfg.Policy.Name)+"-"+time.Now().Format("20060102-150405")+".jsonl")
	out.TracePath = tracePath

	workRoot := opt.WorkRoot
	if workRoot == "" {
		workRoot = cfg.Benchmark.WorkRoot
	}
	mirror := opt.Mirror
	if mirror == "" {
		mirror = cfg.Benchmark.RepoMirror
	}
	keep := opt.KeepWorkspaces || cfg.Benchmark.KeepWorkspaces

	task := agent.Task{
		ID:               inst.InstanceID,
		ProblemStatement: inst.ProblemStatement,
		Repo:             inst.Repo,
		TestHint:         firstNonEmpty(opt.TestHint, inst.TestHint(), cfg.Benchmark.TestHint, cfg.Benchmark.TestCommand),
		ExtraContext:     inst.ExtraContext(),
	}

	var e env.Environment
	var workspace string
	var cleanup func()
	if strings.EqualFold(cfg.Env.Type, "docker") {
		image := dockerImage(cfg, inst)
		name := "goc-" + sanitizeName(inst.InstanceID) + "-" + time.Now().Format("150405")
		dockerCfg := cfg.Env.Docker
		var copyFrom string
		if !dockerCfg.PreloadedRepo {
			ws, err := PrepareWorkspace(ctx, inst, WorkspaceOptions{Mirror: mirror, WorkRoot: workRoot, Keep: keep})
			if err != nil {
				out.Err = err
				return out
			}
			workspace = ws
			copyFrom = ws
			cleanup = func() { _ = CleanupWorkspace(ws, keep) }
		}
		denv, err := env.NewDocker(ctx, env.DockerOptions{
			Image:          image,
			Name:           name,
			Workdir:        dockerCfg.Workdir,
			Shell:          dockerCfg.Shell,
			ShellInit:      dockerCfg.ShellInit,
			Network:        dockerCfg.Network,
			CPUs:           dockerCfg.CPUs,
			Memory:         dockerCfg.Memory,
			User:           dockerCfg.User,
			SetupCommand:   dockerCfg.SetupCommand,
			SetupTimeout:   time.Duration(dockerCfg.SetupTimeoutSec) * time.Second,
			Keep:           dockerCfg.KeepContainer || keep,
			CopyFrom:       copyFrom,
			CommandTimeout: time.Duration(cfg.Tools.CommandTimeoutSec) * time.Second,
			MaxOutputBytes: cfg.Tools.MaxExecOutputBytes,
		})
		if err != nil {
			if cleanup != nil {
				cleanup()
			}
			out.Err = err
			return out
		}
		e = denv
		if dockerCfg.PreloadedRepo {
			workspace = "(container " + name + ")"
			// Official images are usually already at the base commit, but make
			// it explicit and clean any leftovers from a previous run.
			checkoutCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			res, cerr := denv.Exec(checkoutCtx, env.ExecRequest{
				Command: fmt.Sprintf("git checkout -f %s && git reset --hard %s && git clean -fd", inst.BaseCommit, inst.BaseCommit),
				Timeout: 3 * time.Minute,
			})
			cancel()
			if cerr != nil || res.ExitCode != 0 {
				logf("warning: %s: could not reset repository to %s: %v", inst.InstanceID, inst.BaseCommit, cerr)
			}
		}
	} else {
		ws, err := PrepareWorkspace(ctx, inst, WorkspaceOptions{Mirror: mirror, WorkRoot: workRoot, Keep: keep})
		if err != nil {
			out.Err = err
			return out
		}
		workspace = ws
		lenv, err := env.NewLocal(env.LocalOptions{
			Root:             ws,
			CommandTimeout:   time.Duration(cfg.Tools.CommandTimeoutSec) * time.Second,
			MaxOutputBytes:   cfg.Tools.MaxExecOutputBytes,
			MaxReadBytes:     cfg.Tools.MaxReadBytes,
			MaxListEntries:   cfg.Tools.MaxListEntries,
			SearchMaxResults: cfg.Tools.SearchMaxResults,
		})
		if err != nil {
			_ = CleanupWorkspace(ws, keep)
			out.Err = err
			return out
		}
		e = lenv
		cleanup = func() { _ = CleanupWorkspace(ws, keep) }
	}
	if cleanup != nil {
		defer cleanup()
	}
	defer e.Close()
	out.Workspace = workspace

	runner, err := agent.NewRunner(agent.Options{
		Config:    cfg,
		Provider:  opt.Provider,
		Env:       e,
		Task:      task,
		TracePath: tracePath,
		ModelName: cfg.Benchmark.ModelName,
		TestHint:  task.TestHint,
	})
	if err != nil {
		out.Err = err
		return out
	}
	result, err := runner.Run(ctx)
	if err != nil {
		out.Err = err
		return out
	}
	out.Result = result

	pred := Prediction{
		InstanceID:      inst.InstanceID,
		ModelNameOrPath: firstNonEmpty(cfg.Benchmark.ModelName, "goc"),
		ModelPatch:      result.Patch,
	}
	if err := AppendPrediction(opt.PredictionsPath, pred); err != nil {
		out.Err = fmt.Errorf("write prediction: %w", err)
		return out
	}
	if result.DiffError != "" {
		logf("warning: %s: patch extraction: %s", inst.InstanceID, result.DiffError)
	}
	return out
}

func dockerImage(cfg config.Config, inst Instance) string {
	// Current SWE-bench datasets name the exact prebuilt image. Prefer it so a
	// naming change in the registry cannot silently break the run.
	if strings.TrimSpace(inst.Image) != "" {
		return inst.Image
	}
	dc := cfg.Env.Docker
	if dc.ImageTemplate == "" {
		return dc.Image
	}
	replacer := strings.NewReplacer(
		"{instance_id}", inst.InstanceID,
		// Docker Hub rejects double underscores in repository names; the
		// published SWE-bench images replace "__" with "_1776_".
		"{image_id}", strings.ReplaceAll(inst.InstanceID, "__", "_1776_"),
		"{repo}", inst.Repo,
		"{repo_slug}", strings.ReplaceAll(inst.Repo, "/", "__"),
		"{base_commit}", inst.BaseCommit,
		"{version}", inst.Version,
	)
	return replacer.Replace(dc.ImageTemplate)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
