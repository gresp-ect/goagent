// Package config loads Go Code configuration from JSON.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"gocode/internal/llm"
	"gocode/internal/mcp"
	"gocode/internal/security"
)

// Config holds runtime configuration. Unknown fields in legacy JSON files are ignored.
type Config struct {
	Provider   ProviderConfig              `json:"provider"`
	Agent      AgentConfig                 `json:"agent"`
	Env        EnvConfig                   `json:"environment"`
	Tools      ToolsConfig                 `json:"tools"`
	Security   SecurityConfig              `json:"security"`
	Session    SessionConfig               `json:"session"`
	MCPServers map[string]mcp.ServerConfig `json:"mcp_servers,omitempty"`
}

// ProviderConfig selects and configures the LLM provider.
type ProviderConfig struct {
	Type           string  `json:"type"` // anthropic | openai | mock
	Model          string  `json:"model"`
	BaseURL        string  `json:"base_url"`
	APIKeyEnv      string  `json:"api_key_env"`
	AuthHeader     string  `json:"auth_header"` // x-api-key | bearer
	MaxTokens      int     `json:"max_tokens"`
	Temperature    float64 `json:"temperature"`
	TimeoutSec     int     `json:"timeout_sec"`
	MaxRetries     int     `json:"max_retries"`
	RetryBaseSec   int     `json:"retry_base_sec"`
	PromptCache    bool    `json:"prompt_cache"`
	Vision         *bool   `json:"vision,omitempty"`
	ThinkingEffort string  `json:"thinking_effort,omitempty"`
}

// SupportsVision reports whether image tool-result attachments should be
// forwarded to this provider.
func (p ProviderConfig) SupportsVision() bool {
	if p.Vision != nil {
		return *p.Vision
	}
	m := strings.ToLower(strings.TrimSpace(p.Model))
	if strings.Contains(m, "deepseek-v4-pro") {
		return false
	}
	for _, prefix := range []string{
		"deepseek-flash", "deepseek-chat", "deepseek-v4-flash",
		"claude-3", "claude-sonnet-4", "claude-opus-4", "claude-haiku-4",
		"gpt-4o", "gpt-4.1", "gpt-4.5", "gpt-5", "o1", "o3", "o4",
		"gemini-", "qwen-vl", "qwen2-vl", "qwen2.5-vl", "glm-4v",
	} {
		if strings.Contains(m, prefix) {
			return true
		}
	}
	return false
}

// AgentConfig controls loop and context limits.
type AgentConfig struct {
	MaxSteps           int     `json:"max_steps"`
	MaxTurnTokens      int     `json:"max_turn_tokens,omitempty"`
	ContextTokenBudget int     `json:"context_token_budget"`
	KeepRecentMessages int     `json:"keep_recent_messages,omitempty"`
	PruneRatio         float64 `json:"prune_ratio,omitempty"`
	FoldRatio          float64 `json:"fold_ratio,omitempty"`
	CompactionMode     string  `json:"compaction_mode,omitempty"` // auto | llm | structural
	LoadProjectDocs    *bool   `json:"load_project_docs,omitempty"`
	VerifyAfterEdit    bool    `json:"verify_after_edit,omitempty"`
	CritiqueRounds     int     `json:"critique_rounds,omitempty"`
}

// ShouldLoadProjectDocs reports whether workspace AGENTS.md / CLAUDE.md files
// should be auto-loaded into the static system prompt (default true).
func (a AgentConfig) ShouldLoadProjectDocs() bool {
	if a.LoadProjectDocs == nil {
		return true
	}
	return *a.LoadProjectDocs
}

// EnvConfig specifies the workspace root.
type EnvConfig struct {
	Workdir string `json:"workdir"`
}

// ToolsConfig controls tool execution limits.
type ToolsConfig struct {
	CommandTimeoutSec int `json:"command_timeout_sec"`
	MaxOutputBytes    int `json:"max_output_bytes"`
}

// SecurityConfig controls mode-based permission and approval boundaries.
type SecurityConfig struct {
	Mode           string   `json:"mode,omitempty"` // plan | ask | auto-edit | auto | yolo
	AllowCommands  []string `json:"allow_commands,omitempty"`
	DenyCommands   []string `json:"deny_commands,omitempty"`
	AllowReadExtra []string `json:"allow_read_extra,omitempty"`
	AllowWriteAuto bool     `json:"allow_write_auto,omitempty"` // legacy alias for mode=auto-edit
	Yolo           bool     `json:"yolo,omitempty"`             // convenience alias for mode=yolo
}

// EffectiveMode resolves the configured permission mode with legacy fallback.
func (s SecurityConfig) EffectiveMode() (security.Mode, error) {
	if s.Yolo {
		return security.ModeYolo, nil
	}
	if strings.TrimSpace(s.Mode) != "" {
		return security.ParseMode(s.Mode)
	}
	if s.AllowWriteAuto {
		return security.ModeAutoEdit, nil
	}
	return security.ModeAsk, nil
}

// SessionConfig controls JSONL session persistence and retention.
type SessionConfig struct {
	Dir           string `json:"dir,omitempty"`
	MaxAgeDays    int    `json:"max_age_days,omitempty"`
	AutoPruneDays int    `json:"auto_prune_days,omitempty"`
}

// Default returns sensible defaults.
func Default() Config {
	return Config{
		Provider: ProviderConfig{
			Type:         "anthropic",
			Model:        "deepseek-flash",
			BaseURL:      "https://api.deepseek.com/anthropic",
			APIKeyEnv:    "DEEPSEEK_API_KEY",
			AuthHeader:   "x-api-key",
			MaxTokens:    32768,
			Temperature:  0,
			TimeoutSec:   240,
			MaxRetries:   3,
			RetryBaseSec: 2,
		},
		Agent: AgentConfig{
			MaxSteps:           50,
			ContextTokenBudget: 256000,
			KeepRecentMessages: 20,
			VerifyAfterEdit:    true,
			CritiqueRounds:     0,
		},
		Env: EnvConfig{
			Workdir: ".",
		},
		Tools: ToolsConfig{
			CommandTimeoutSec: 120,
			MaxOutputBytes:    12 * 1024,
		},
		Session: SessionConfig{
			MaxAgeDays: 30,
		},
	}
}

// Load reads path over Default(), expands ${VAR} references, and validates.
func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.Provider.BaseURL = os.ExpandEnv(cfg.Provider.BaseURL)
	cfg.Provider.Model = os.ExpandEnv(cfg.Provider.Model)
	cfg.Provider.APIKeyEnv = strings.TrimSpace(os.ExpandEnv(cfg.Provider.APIKeyEnv))
	cfg.Env.Workdir = os.ExpandEnv(cfg.Env.Workdir)
	cfg.Session.Dir = os.ExpandEnv(cfg.Session.Dir)
	cfg.FillDefaults()
	return cfg, cfg.Validate()
}

// FillDefaults fills zero values safely.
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
	if c.Agent.MaxSteps < 0 {
		c.Agent.MaxSteps = 0
	}
	if c.Agent.MaxTurnTokens < 0 {
		c.Agent.MaxTurnTokens = 0
	}
	if c.Agent.CritiqueRounds < 0 {
		c.Agent.CritiqueRounds = 0
	}
	if c.Agent.ContextTokenBudget <= 0 {
		c.Agent.ContextTokenBudget = d.Agent.ContextTokenBudget
	}
	if strings.TrimSpace(c.Agent.CompactionMode) == "" {
		c.Agent.CompactionMode = "auto"
	} else {
		c.Agent.CompactionMode = strings.ToLower(strings.TrimSpace(c.Agent.CompactionMode))
	}
	if c.Env.Workdir == "" {
		c.Env.Workdir = d.Env.Workdir
	}
	if c.Tools.CommandTimeoutSec <= 0 {
		c.Tools.CommandTimeoutSec = d.Tools.CommandTimeoutSec
	}
	if c.Tools.MaxOutputBytes <= 0 {
		c.Tools.MaxOutputBytes = d.Tools.MaxOutputBytes
	}
	if c.Session.MaxAgeDays <= 0 && c.Session.AutoPruneDays > 0 {
		c.Session.MaxAgeDays = c.Session.AutoPruneDays
	}
	if c.Session.MaxAgeDays <= 0 {
		c.Session.MaxAgeDays = d.Session.MaxAgeDays
	}
}

// Validate checks minimal invariants.
func (c Config) Validate() error {
	switch strings.ToLower(c.Provider.Type) {
	case "anthropic", "openai", "mock":
	default:
		return fmt.Errorf("provider.type must be anthropic, openai, or mock (got %q)", c.Provider.Type)
	}
	if _, err := c.Security.EffectiveMode(); err != nil {
		return fmt.Errorf("security.mode: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(c.Agent.CompactionMode)) {
	case "", "auto", "llm", "structural":
	default:
		return fmt.Errorf("agent.compaction_mode must be auto, llm, or structural (got %q)", c.Agent.CompactionMode)
	}
	return nil
}

// BuildProvider instantiates the configured LLM provider with retries.
func (c Config) BuildProvider() (llm.Provider, error) {
	p := c.Provider
	switch strings.ToLower(p.Type) {
	case "anthropic":
		key := lookupEnv(p.APIKeyEnv)
		if key == "" {
			return nil, fmt.Errorf("environment variable %s is not set", p.APIKeyEnv)
		}
		inner, err := llm.NewAnthropic(llm.AnthropicOptions{
			BaseURL:        p.BaseURL,
			APIKey:         key,
			Model:          p.Model,
			AuthHeader:     p.AuthHeader,
			MaxTokens:      p.MaxTokens,
			Temperature:    p.Temperature,
			Timeout:        time.Duration(p.TimeoutSec) * time.Second,
			PromptCache:    p.PromptCache,
			Vision:         p.SupportsVision(),
			ThinkingEffort: p.ThinkingEffort,
		})
		if err != nil {
			return nil, err
		}
		return llm.NewRetryProvider(inner, llm.RetryOptions{
			MaxRetries: p.MaxRetries,
			BaseDelay:  time.Duration(p.RetryBaseSec) * time.Second,
		}), nil
	case "openai":
		key := lookupEnv(p.APIKeyEnv)
		if key == "" {
			return nil, fmt.Errorf("environment variable %s is not set", p.APIKeyEnv)
		}
		inner, err := llm.NewOpenAI(llm.OpenAIOptions{
			BaseURL:        p.BaseURL,
			APIKey:         key,
			Model:          p.Model,
			AuthHeader:     p.AuthHeader,
			MaxTokens:      p.MaxTokens,
			Temperature:    p.Temperature,
			Timeout:        time.Duration(p.TimeoutSec) * time.Second,
			Vision:         p.SupportsVision(),
			ThinkingEffort: p.ThinkingEffort,
		})
		if err != nil {
			return nil, err
		}
		return llm.NewRetryProvider(inner, llm.RetryOptions{
			MaxRetries: p.MaxRetries,
			BaseDelay:  time.Duration(p.RetryBaseSec) * time.Second,
		}), nil
	case "mock":
		return &llm.ScriptedMock{Model: p.Model}, nil
	default:
		return nil, fmt.Errorf("unknown provider type %q", p.Type)
	}
}
