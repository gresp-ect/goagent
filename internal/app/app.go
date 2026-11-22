// Package app wires configuration, providers, environments and the agent
// runtime together for the CLI.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gocode/internal/agent"
	"gocode/internal/config"
	"gocode/internal/env"
	"gocode/internal/llm"
	"gocode/internal/session"
	"gocode/internal/tools"
	"gocode/internal/trajectory"
)

// BuildProvider creates the configured LLM provider with retry semantics.
func BuildProvider(cfg config.Config) (llm.Provider, error) {
	p := cfg.Provider
	switch strings.ToLower(p.Type) {
	case "anthropic":
		key := os.Getenv(p.APIKeyEnv)
		if strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("provider.anthropic: environment variable %s is not set", p.APIKeyEnv)
		}
		inner, err := llm.NewAnthropic(llm.AnthropicOptions{
			BaseURL:     p.BaseURL,
			APIKey:      key,
			Model:       p.Model,
			AuthHeader:  p.AuthHeader,
			MaxTokens:   p.MaxTokens,
			Temperature: p.Temperature,
			Timeout:     time.Duration(p.TimeoutSec) * time.Second,
			PromptCache: p.PromptCache,
		})
		if err != nil {
			return nil, err
		}
		return llm.NewRetryProvider(inner, llm.RetryOptions{
			MaxRetries: p.MaxRetries,
			BaseDelay:  time.Duration(p.RetryBaseSec) * time.Second,
		}), nil
	case "openai":
		key := os.Getenv(p.APIKeyEnv)
		if strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("provider.openai: environment variable %s is not set", p.APIKeyEnv)
		}
		inner, err := llm.NewOpenAI(llm.OpenAIOptions{
			BaseURL:     p.BaseURL,
			APIKey:      key,
			Model:       p.Model,
			AuthHeader:  p.AuthHeader,
			MaxTokens:   p.MaxTokens,
			Temperature: p.Temperature,
			Timeout:     time.Duration(p.TimeoutSec) * time.Second,
		})
		if err != nil {
			return nil, err
		}
		return llm.NewRetryProvider(inner, llm.RetryOptions{
			MaxRetries: p.MaxRetries,
			BaseDelay:  time.Duration(p.RetryBaseSec) * time.Second,
		}), nil
	case "mock":
		if strings.TrimSpace(p.MockScript) == "" {
			return &llm.ScriptedMock{Model: p.Model, Turns: nil}, nil
		}
		turns, err := llm.LoadMockScript(p.MockScript)
		if err != nil {
			return nil, err
		}
		return &llm.ScriptedMock{Model: p.Model, Turns: turns}, nil
	default:
		return nil, fmt.Errorf("unknown provider type %q", p.Type)
	}
}

// RunTaskOptions configures a single coding task.
type RunTaskOptions struct {
	Config    config.Config
	Task      agent.Task
	TracePath string
	TestHint  string
}

// RunTask executes one task against the configured environment.
func RunTask(ctx context.Context, opt RunTaskOptions) (*agent.Result, error) {
	cfg := opt.Config
	provider, err := BuildProvider(cfg)
	if err != nil {
		return nil, err
	}
	e, err := buildEnvironment(ctx, cfg, cfg.Env.Workdir)
	if err != nil {
		return nil, err
	}
	defer e.Close()

	tracePath := opt.TracePath
	if tracePath == "" {
		tracePath = filepath.Join(cfg.Output.TracesDir, "task-"+time.Now().Format("20060102-150405")+".jsonl")
	}
	runner, err := agent.NewRunner(agent.Options{
		Config:    cfg,
		Provider:  provider,
		Env:       e,
		Task:      opt.Task,
		TracePath: tracePath,
		ModelName: cfg.Provider.ModelName,
		TestHint:  firstNonEmpty(opt.TestHint, cfg.Benchmark.TestCommand),
	})
	if err != nil {
		return nil, err
	}
	result, err := runner.Run(ctx)
	if err != nil {
		return nil, err
	}
	fmt.Printf("run=%s steps=%d tokens(in/out)=%d/%d submitted=%t stop=%s patch=%dB\n",
		result.RunID, result.Steps, result.Usage.InputTokens, result.Usage.OutputTokens,
		result.Submitted, result.StopReason, len(result.Patch))
	if result.TracePath != "" {
		fmt.Printf("trace=%s\n", result.TracePath)
	}
	if result.Error != "" {
		fmt.Printf("warning=%s\n", result.Error)
	}
	return result, nil
}

func buildEnvironment(ctx context.Context, cfg config.Config, hostWorkdir string) (env.Environment, error) {
	if !strings.EqualFold(cfg.Env.Type, "docker") {
		lenv, err := env.NewLocal(env.LocalOptions{
			Root:             hostWorkdir,
			CommandTimeout:   time.Duration(cfg.Tools.CommandTimeoutSec) * time.Second,
			MaxOutputBytes:   cfg.Tools.MaxExecOutputBytes,
			MaxReadBytes:     cfg.Tools.MaxReadBytes,
			MaxListEntries:   cfg.Tools.MaxListEntries,
			SearchMaxResults: cfg.Tools.SearchMaxResults,
		})
		if err != nil {
			return nil, err
		}
		return lenv, nil
	}
	dc := cfg.Env.Docker
	var copyFrom string
	if dc.CopyRepo && !dc.PreloadedRepo {
		abs, err := filepath.Abs(hostWorkdir)
		if err != nil {
			return nil, err
		}
		copyFrom = abs
	}
	return env.NewDocker(ctx, env.DockerOptions{
		Image:          dc.Image,
		Name:           dc.ContainerName,
		Workdir:        dc.Workdir,
		Shell:          dc.Shell,
		ShellInit:      dc.ShellInit,
		Network:        dc.Network,
		CPUs:           dc.CPUs,
		Memory:         dc.Memory,
		User:           dc.User,
		SetupCommand:   dc.SetupCommand,
		SetupTimeout:   time.Duration(dc.SetupTimeoutSec) * time.Second,
		Keep:           dc.KeepContainer,
		CopyFrom:       copyFrom,
		CommandTimeout: time.Duration(cfg.Tools.CommandTimeoutSec) * time.Second,
		MaxOutputBytes: cfg.Tools.MaxExecOutputBytes,
	})
}

// AnalyzeTraces loads every trace under dir and writes a Markdown report.
func AnalyzeTraces(dir, outPath string) (string, error) {
	traces, err := trajectory.LoadDir(dir)
	if err != nil {
		return "", err
	}
	if len(traces) == 0 {
		return "", fmt.Errorf("no .jsonl traces found under %s", dir)
	}
	report := trajectory.Report(traces)
	if outPath == "" {
		fmt.Print(report)
		return report, nil
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(outPath, []byte(report), 0o644); err != nil {
		return "", err
	}
	fmt.Printf("wrote %s (%d trace(s))\n", outPath, len(traces))
	return report, nil
}

// PrintTools writes the tool specs as JSON.
func PrintTools(cfg config.Config, w io.Writer) error {
	state := session.New("tools", "", "")
	reg := tools.NewRegistry(tools.Config{
		CommandTimeout:    time.Duration(cfg.Tools.CommandTimeoutSec) * time.Second,
		MaxCommandTimeout: time.Duration(cfg.Tools.MaxCommandTimeoutSec) * time.Second,
		SearchMaxResults:  cfg.Tools.SearchMaxResults,
		MaxReadBytes:      cfg.Tools.MaxReadBytes,
		MaxListEntries:    cfg.Tools.MaxListEntries,
		MaxFileReadLines:  cfg.Agent.MaxFileReadLines,
		MaxResultChars:    cfg.Agent.MaxToolResultChars,
		RetryAttempts:     cfg.Tools.RetryAttempts,
		RetryBackoff:      time.Duration(cfg.Tools.RetryBackoffMS) * time.Millisecond,
	}, state)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(reg.Specs())
}

// DescribeConfig prints a compact, secret-free summary.
func DescribeConfig(cfg config.Config, path string) string {
	var b strings.Builder
	if path == "" {
		b.WriteString("config: built-in defaults\n")
	} else {
		b.WriteString("config: " + path + "\n")
	}
	b.WriteString(fmt.Sprintf("provider: %s model=%s base_url=%s key_env=%s\n", cfg.Provider.Type, cfg.Provider.Model, cfg.Provider.BaseURL, cfg.Provider.APIKeyEnv))
	b.WriteString(fmt.Sprintf("environment: %s workdir=%s\n", cfg.Env.Type, cfg.Env.Workdir))
	if cfg.Env.Type == "docker" {
		image := cfg.Env.Docker.Image
		if cfg.Env.Docker.ImageTemplate != "" {
			image = cfg.Env.Docker.ImageTemplate
		}
		b.WriteString(fmt.Sprintf("docker: image=%s workdir=%s copy_repo=%t preloaded=%t\n", image, cfg.Env.Docker.Workdir, cfg.Env.Docker.CopyRepo, cfg.Env.Docker.PreloadedRepo))
	}
	b.WriteString(fmt.Sprintf("policy: %s layered=%t compression=%t dedupe=%t retrieval=%t retrieval_first=%t repo_map=%t auto_submit=%t gate=%t exploration_budget=%d\n",
		cfg.Policy.Name, cfg.Policy.LayeredContext, cfg.Policy.Compression, cfg.Policy.DedupeObservations, cfg.Policy.Retrieval,
		cfg.Policy.RetrievalFirst, cfg.Policy.RepoMap, cfg.Policy.AutoSubmitOnVerify, cfg.Policy.VerificationGate, cfg.Policy.ExplorationBudget))
	b.WriteString(fmt.Sprintf("limits: max_steps=%d context_tokens=%d run_timeout=%ds\n", cfg.Agent.MaxSteps, cfg.Agent.ContextTokenBudget, cfg.Agent.RunTimeoutSec))
	b.WriteString(fmt.Sprintf("benchmark: dataset=%s predictions=%s mirror=%s\n", cfg.Benchmark.DatasetPath, cfg.Benchmark.PredictionsPath, cfg.Benchmark.RepoMirror))
	return b.String()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
