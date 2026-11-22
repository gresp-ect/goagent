// Package config defines the Go Code configuration model, defaults, JSON
// loading with default merging, environment expansion and validation.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Config is the root configuration for the agent, its runtime environment,
// tool layer and benchmark runner.
type Config struct {
	Provider  ProviderConfig    `json:"provider"`
	Agent     AgentConfig       `json:"agent"`
	Policy    PolicyConfig      `json:"policy"`
	Env       EnvironmentConfig `json:"environment"`
	Tools     ToolsConfig       `json:"tools"`
	Benchmark BenchmarkConfig   `json:"benchmark"`
	Output    OutputConfig      `json:"output"`
}

// ProviderConfig selects and configures the LLM provider.
type ProviderConfig struct {
	// Type is one of "anthropic", "openai" or "mock".
	Type         string  `json:"type"`
	Model        string  `json:"model"`
	BaseURL      string  `json:"base_url"`
	APIKeyEnv    string  `json:"api_key_env"`
	AuthHeader   string  `json:"auth_header"` // x-api-key | bearer
	MaxTokens    int     `json:"max_tokens"`
	Temperature  float64 `json:"temperature"`
	TimeoutSec   int     `json:"timeout_sec"`
	MaxRetries   int     `json:"max_retries"`
	RetryBaseSec int     `json:"retry_base_sec"`
	PromptCache  bool    `json:"prompt_cache"`
	// MockScript is a JSON file describing scripted turns for type=mock.
	MockScript string `json:"mock_script"`
	ModelName  string `json:"model_name"`
}

// AgentConfig controls the agent loop limits and budgets.
type AgentConfig struct {
	MaxSteps           int `json:"max_steps"`
	StepTimeoutSec     int `json:"step_timeout_sec"`
	RunTimeoutSec      int `json:"run_timeout_sec"`
	ContextTokenBudget int `json:"context_token_budget"`
	KeepRecentSteps    int `json:"keep_recent_steps"`
	MaxToolResultChars int `json:"max_tool_result_chars"`
	MaxNudges          int `json:"max_nudges"`
	MaxRepeatedCalls   int `json:"max_repeated_calls"`
	MaxFileReadLines   int `json:"max_file_read_lines"`
}

// PolicyConfig contains the levers used for controlled experiments. The
// "baseline" policy leaves most of them off; the "optimized" policy turns on
// layered context, compression, deduplication and the verification gate.
type PolicyConfig struct {
	Name               string `json:"name"`
	LayeredContext     bool   `json:"layered_context"`
	Compression        bool   `json:"compression"`
	DedupeObservations bool   `json:"dedupe_observations"`
	ExplorationBudget  int    `json:"exploration_budget"`
	VerificationGate   bool   `json:"verification_gate"`
	SearchResultLimit  int    `json:"search_result_limit"`
	MaxOutputChars     int    `json:"max_output_chars"`
	WarnRepeatedCalls  bool   `json:"warn_repeated_calls"`
	// Retrieval injects issue-driven code candidates (lexical search over the
	// problem statement and test hint) into the static prompt layer.
	Retrieval bool `json:"retrieval"`
	// RepoMap includes the bounded repository tree in the prompt. Turning it
	// off makes the control arm discover the layout with tools instead.
	RepoMap bool `json:"repo_map"`
	// AutoSubmitOnVerify finishes the run as soon as a test passes after the
	// final edit, instead of spending another model turn on submit.
	AutoSubmitOnVerify bool `json:"auto_submit_on_verify"`
	// RetrievalFirst disables list/search tools for the first grace steps when
	// retrieval has already identified candidate files, so the model reads or
	// edits them instead of re-searching.
	RetrievalFirst      bool `json:"retrieval_first"`
	RetrievalGraceSteps int  `json:"retrieval_grace_steps"`
}

// EnvironmentConfig selects the execution backend.
type EnvironmentConfig struct {
	// Type is "local" or "docker".
	Type    string       `json:"type"`
	Workdir string       `json:"workdir"`
	Docker  DockerConfig `json:"docker"`
}

// DockerConfig configures the Docker-isolated execution environment.
type DockerConfig struct {
	Image           string `json:"image"`
	ImageTemplate   string `json:"image_template"`
	ContainerName   string `json:"container_name"`
	Workdir         string `json:"workdir"`
	Shell           string `json:"shell"`      // sh or bash
	ShellInit       string `json:"shell_init"` // commands prefixed to every shell invocation (e.g. conda activate)
	Network         string `json:"network"`    // "" (default) or "none"
	CPUs            string `json:"cpus"`
	Memory          string `json:"memory"`
	User            string `json:"user"`
	SetupCommand    string `json:"setup_command"`
	SetupTimeoutSec int    `json:"setup_timeout_sec"`
	KeepContainer   bool   `json:"keep_container"`
	CopyRepo        bool   `json:"copy_repo"`
	PreloadedRepo   bool   `json:"preloaded_repo"`
}

// ToolsConfig configures tool execution limits.
type ToolsConfig struct {
	CommandTimeoutSec    int `json:"command_timeout_sec"`
	MaxCommandTimeoutSec int `json:"max_command_timeout_sec"`
	SearchMaxResults     int `json:"search_max_results"`
	MaxReadBytes         int `json:"max_read_bytes"`
	MaxListEntries       int `json:"max_list_entries"`
	MaxExecOutputBytes   int `json:"max_exec_output_bytes"`
	RetryAttempts        int `json:"retry_attempts"`
	RetryBackoffMS       int `json:"retry_backoff_ms"`
}

// BenchmarkConfig configures SWE-bench dataset loading and evaluation.
type BenchmarkConfig struct {
	DatasetPath     string   `json:"dataset_path"`
	DatasetName     string   `json:"dataset_name"`
	RepoMirror      string   `json:"repo_mirror"`
	WorkRoot        string   `json:"work_root"`
	PredictionsPath string   `json:"predictions_path"`
	ModelName       string   `json:"model_name"`
	Instances       []string `json:"instances"`
	Limit           int      `json:"limit"`
	SkipCompleted   bool     `json:"skip_completed"`
	KeepWorkspaces  bool     `json:"keep_workspaces"`
	TestCommand     string   `json:"test_command"`
	TestHint        string   `json:"test_hint"`
	MaxWorkers      int      `json:"max_workers"`
	EvalRunID       string   `json:"eval_run_id"`
	EvalNamespace   string   `json:"eval_namespace"`
	EvalPython      string   `json:"eval_python"`
	EvalLogDir      string   `json:"eval_log_dir"`
	ExtraEvalArgs   []string `json:"extra_eval_args"`
}

// OutputConfig configures trace and report destinations.
type OutputConfig struct {
	TracesDir  string `json:"traces_dir"`
	ReportPath string `json:"report_path"`
	Verbose    bool   `json:"verbose"`
}

// Default returns a fully populated configuration.
func Default() Config {
	return Config{
		Provider: ProviderConfig{
			Type:         "anthropic",
			Model:        "claude-sonnet-5-5",
			BaseURL:      "",
			APIKeyEnv:    "ANTHROPIC_API_KEY",
			AuthHeader:   "x-api-key",
			MaxTokens:    8192,
			Temperature:  0,
			TimeoutSec:   180,
			MaxRetries:   3,
			RetryBaseSec: 2,
			PromptCache:  true,
			ModelName:    "goc",
		},
		Agent: AgentConfig{
			MaxSteps:           50,
			StepTimeoutSec:     240,
			RunTimeoutSec:      3600,
			ContextTokenBudget: 60000,
			KeepRecentSteps:    8,
			MaxToolResultChars: 16000,
			MaxNudges:          2,
			MaxRepeatedCalls:   3,
			MaxFileReadLines:   600,
		},
		Policy: PolicyConfig{
			Name:                "optimized",
			LayeredContext:      true,
			Compression:         true,
			DedupeObservations:  true,
			ExplorationBudget:   10,
			VerificationGate:    true,
			SearchResultLimit:   40,
			MaxOutputChars:      8000,
			WarnRepeatedCalls:   true,
			Retrieval:           true,
			RepoMap:             true,
			AutoSubmitOnVerify:  true,
			RetrievalFirst:      true,
			RetrievalGraceSteps: 2,
		},
		Env: EnvironmentConfig{
			Type:    "local",
			Workdir: ".",
			Docker: DockerConfig{
				Image:           "golang:1.27-bookworm",
				Workdir:         "/workspace",
				Shell:           "bash",
				Network:         "none",
				CPUs:            "2",
				Memory:          "4g",
				SetupTimeoutSec: 300,
				CopyRepo:        true,
			},
		},
		Tools: ToolsConfig{
			CommandTimeoutSec:    180,
			MaxCommandTimeoutSec: 900,
			SearchMaxResults:     80,
			MaxReadBytes:         400000,
			MaxListEntries:       400,
			MaxExecOutputBytes:   400000,
			RetryAttempts:        2,
			RetryBackoffMS:       250,
		},
		Benchmark: BenchmarkConfig{
			DatasetName:     "SWE-bench/SWE-bench_Verified",
			WorkRoot:        ".gocode/work",
			PredictionsPath: ".gocode/predictions.jsonl",
			ModelName:       "goc",
			Limit:           0,
			MaxWorkers:      1,
			EvalRunID:       "goc",
			EvalPython:      "python",
			EvalLogDir:      "logs/run_evaluation",
		},
		Output: OutputConfig{
			TracesDir:  ".gocode/traces",
			ReportPath: ".gocode/report.md",
			Verbose:    true,
		},
	}
}

// Load reads a JSON configuration file layered on top of the defaults.
// A missing file is an error; use Default directly for defaults.
func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}
	var user map[string]any
	if err := json.Unmarshal(data, &user); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	baseRaw, err := json.Marshal(cfg)
	if err != nil {
		return cfg, err
	}
	var base map[string]any
	if err := json.Unmarshal(baseRaw, &base); err != nil {
		return cfg, err
	}
	merged := mergeMap(base, user)
	mergedRaw, err := json.Marshal(merged)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(mergedRaw, &cfg); err != nil {
		return cfg, fmt.Errorf("decode merged config: %w", err)
	}
	cfg.ExpandEnv()
	cfg.FillDefaults()
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// LoadOptional loads path when it exists, otherwise returns defaults.
func LoadOptional(path string) (Config, string, error) {
	if path == "" {
		return Default(), "", nil
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg := Default()
			cfg.FillDefaults()
			return cfg, "", nil
		}
		return Config{}, "", err
	}
	cfg, err := Load(path)
	return cfg, path, err
}

// FillDefaults repairs zero values that would break the runtime. This is a
// safety net for configs decoded without the merge step.
func (c *Config) FillDefaults() {
	d := Default()
	if c.Provider.Type == "" {
		c.Provider.Type = d.Provider.Type
	}
	if c.Provider.Model == "" {
		c.Provider.Model = d.Provider.Model
	}
	if c.Provider.AuthHeader == "" {
		c.Provider.AuthHeader = d.Provider.AuthHeader
	}
	if c.Provider.APIKeyEnv == "" && c.Provider.Type != "mock" {
		c.Provider.APIKeyEnv = d.Provider.APIKeyEnv
	}
	if c.Provider.MaxTokens <= 0 {
		c.Provider.MaxTokens = d.Provider.MaxTokens
	}
	if c.Provider.TimeoutSec <= 0 {
		c.Provider.TimeoutSec = d.Provider.TimeoutSec
	}
	if c.Provider.RetryBaseSec <= 0 {
		c.Provider.RetryBaseSec = d.Provider.RetryBaseSec
	}
	if c.Provider.ModelName == "" {
		c.Provider.ModelName = d.Provider.ModelName
	}
	if c.Agent.MaxSteps <= 0 {
		c.Agent.MaxSteps = d.Agent.MaxSteps
	}
	if c.Agent.StepTimeoutSec <= 0 {
		c.Agent.StepTimeoutSec = d.Agent.StepTimeoutSec
	}
	if c.Agent.RunTimeoutSec <= 0 {
		c.Agent.RunTimeoutSec = d.Agent.RunTimeoutSec
	}
	if c.Agent.ContextTokenBudget <= 0 {
		c.Agent.ContextTokenBudget = d.Agent.ContextTokenBudget
	}
	if c.Agent.KeepRecentSteps <= 0 {
		c.Agent.KeepRecentSteps = d.Agent.KeepRecentSteps
	}
	if c.Agent.MaxToolResultChars <= 0 {
		c.Agent.MaxToolResultChars = d.Agent.MaxToolResultChars
	}
	if c.Agent.MaxNudges <= 0 {
		c.Agent.MaxNudges = d.Agent.MaxNudges
	}
	if c.Agent.MaxRepeatedCalls <= 0 {
		c.Agent.MaxRepeatedCalls = d.Agent.MaxRepeatedCalls
	}
	if c.Agent.MaxFileReadLines <= 0 {
		c.Agent.MaxFileReadLines = d.Agent.MaxFileReadLines
	}
	if c.Policy.Name == "" {
		c.Policy.Name = d.Policy.Name
	}
	if c.Policy.SearchResultLimit <= 0 {
		c.Policy.SearchResultLimit = d.Policy.SearchResultLimit
	}
	if c.Policy.MaxOutputChars <= 0 {
		c.Policy.MaxOutputChars = d.Policy.MaxOutputChars
	}
	if c.Env.Type == "" {
		c.Env.Type = "local"
	}
	if c.Env.Workdir == "" {
		c.Env.Workdir = "."
	}
	if c.Env.Docker.Image == "" && c.Env.Docker.ImageTemplate == "" {
		c.Env.Docker.Image = d.Env.Docker.Image
	}
	if c.Env.Docker.Workdir == "" {
		c.Env.Docker.Workdir = d.Env.Docker.Workdir
	}
	if c.Env.Docker.Shell == "" {
		c.Env.Docker.Shell = d.Env.Docker.Shell
	}
	if c.Env.Docker.SetupTimeoutSec <= 0 {
		c.Env.Docker.SetupTimeoutSec = d.Env.Docker.SetupTimeoutSec
	}
	if c.Tools.CommandTimeoutSec <= 0 {
		c.Tools.CommandTimeoutSec = d.Tools.CommandTimeoutSec
	}
	if c.Tools.MaxCommandTimeoutSec <= 0 {
		c.Tools.MaxCommandTimeoutSec = d.Tools.MaxCommandTimeoutSec
	}
	if c.Tools.SearchMaxResults <= 0 {
		c.Tools.SearchMaxResults = d.Tools.SearchMaxResults
	}
	if c.Tools.MaxReadBytes <= 0 {
		c.Tools.MaxReadBytes = d.Tools.MaxReadBytes
	}
	if c.Tools.MaxListEntries <= 0 {
		c.Tools.MaxListEntries = d.Tools.MaxListEntries
	}
	if c.Tools.MaxExecOutputBytes <= 0 {
		c.Tools.MaxExecOutputBytes = d.Tools.MaxExecOutputBytes
	}
	if c.Tools.RetryAttempts <= 0 {
		c.Tools.RetryAttempts = d.Tools.RetryAttempts
	}
	if c.Tools.RetryBackoffMS <= 0 {
		c.Tools.RetryBackoffMS = d.Tools.RetryBackoffMS
	}
	if c.Benchmark.DatasetName == "" {
		c.Benchmark.DatasetName = d.Benchmark.DatasetName
	}
	if c.Benchmark.WorkRoot == "" {
		c.Benchmark.WorkRoot = d.Benchmark.WorkRoot
	}
	if c.Benchmark.PredictionsPath == "" {
		c.Benchmark.PredictionsPath = d.Benchmark.PredictionsPath
	}
	if c.Benchmark.ModelName == "" {
		c.Benchmark.ModelName = d.Benchmark.ModelName
	}
	if c.Benchmark.MaxWorkers <= 0 {
		c.Benchmark.MaxWorkers = 1
	}
	if c.Benchmark.EvalPython == "" {
		c.Benchmark.EvalPython = d.Benchmark.EvalPython
	}
	if c.Benchmark.EvalLogDir == "" {
		c.Benchmark.EvalLogDir = d.Benchmark.EvalLogDir
	}
	if c.Benchmark.EvalRunID == "" {
		c.Benchmark.EvalRunID = d.Benchmark.EvalRunID
	}
	if c.Output.TracesDir == "" {
		c.Output.TracesDir = d.Output.TracesDir
	}
	if c.Output.ReportPath == "" {
		c.Output.ReportPath = d.Output.ReportPath
	}
}

// ExpandEnv expands ${VAR} / $VAR in every string field that may reference the
// environment. The API key itself is looked up lazily by the provider.
func (c *Config) ExpandEnv() {
	c.Provider.BaseURL = os.ExpandEnv(c.Provider.BaseURL)
	c.Provider.Model = os.ExpandEnv(c.Provider.Model)
	c.Provider.APIKeyEnv = strings.TrimSpace(os.ExpandEnv(c.Provider.APIKeyEnv))
	c.Env.Workdir = os.ExpandEnv(c.Env.Workdir)
	c.Env.Docker.Image = os.ExpandEnv(c.Env.Docker.Image)
	c.Env.Docker.ImageTemplate = os.ExpandEnv(c.Env.Docker.ImageTemplate)
	c.Env.Docker.Workdir = os.ExpandEnv(c.Env.Docker.Workdir)
	c.Env.Docker.ContainerName = os.ExpandEnv(c.Env.Docker.ContainerName)
	c.Env.Docker.ShellInit = os.ExpandEnv(c.Env.Docker.ShellInit)
	c.Env.Docker.SetupCommand = os.ExpandEnv(c.Env.Docker.SetupCommand)
	c.Benchmark.DatasetPath = os.ExpandEnv(c.Benchmark.DatasetPath)
	c.Benchmark.DatasetName = os.ExpandEnv(c.Benchmark.DatasetName)
	c.Benchmark.RepoMirror = os.ExpandEnv(c.Benchmark.RepoMirror)
	c.Benchmark.WorkRoot = os.ExpandEnv(c.Benchmark.WorkRoot)
	c.Benchmark.PredictionsPath = os.ExpandEnv(c.Benchmark.PredictionsPath)
	c.Benchmark.TestCommand = os.ExpandEnv(c.Benchmark.TestCommand)
	c.Benchmark.TestHint = os.ExpandEnv(c.Benchmark.TestHint)
	c.Benchmark.EvalRunID = os.ExpandEnv(c.Benchmark.EvalRunID)
	c.Benchmark.EvalNamespace = os.ExpandEnv(c.Benchmark.EvalNamespace)
	c.Benchmark.EvalPython = os.ExpandEnv(c.Benchmark.EvalPython)
	c.Benchmark.EvalLogDir = os.ExpandEnv(c.Benchmark.EvalLogDir)
	c.Output.TracesDir = os.ExpandEnv(c.Output.TracesDir)
	c.Output.ReportPath = os.ExpandEnv(c.Output.ReportPath)
}

// Validate checks structural invariants.
func (c *Config) Validate() error {
	switch strings.ToLower(c.Provider.Type) {
	case "anthropic", "openai", "mock":
	default:
		return fmt.Errorf("provider.type must be anthropic, openai or mock (got %q)", c.Provider.Type)
	}
	switch strings.ToLower(c.Env.Type) {
	case "local", "docker":
	default:
		return fmt.Errorf("environment.type must be local or docker (got %q)", c.Env.Type)
	}
	if c.Agent.MaxSteps < 1 {
		return errors.New("agent.max_steps must be >= 1")
	}
	if c.Agent.ContextTokenBudget < 1000 {
		return errors.New("agent.context_token_budget must be >= 1000")
	}
	if c.Env.Type == "docker" {
		if c.Env.Docker.Image == "" && c.Env.Docker.ImageTemplate == "" {
			return errors.New("environment.docker.image or image_template is required for docker")
		}
		if c.Env.Docker.Workdir == "" || !strings.HasPrefix(c.Env.Docker.Workdir, "/") {
			return errors.New("environment.docker.workdir must be an absolute container path")
		}
	}
	return nil
}

// WorkdirAbs resolves the configured local workdir (or cwd when ".").
func (c *Config) WorkdirAbs() (string, error) {
	wd := c.Env.Workdir
	if wd == "" {
		wd = "."
	}
	abs, err := filepath.Abs(wd)
	if err != nil {
		return "", err
	}
	return abs, nil
}

func mergeMap(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		bv, ok := out[k]
		if !ok {
			out[k] = v
			continue
		}
		bm, bok := bv.(map[string]any)
		vm, vok := v.(map[string]any)
		if bok && vok {
			out[k] = mergeMap(bm, vm)
			continue
		}
		out[k] = v
	}
	return out
}
