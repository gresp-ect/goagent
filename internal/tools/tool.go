// Package tools defines the agent's callable surface: file inspection, code
// search, patch editing, command execution and run control.
//
// Every tool is described by a JSON schema. The registry validates arguments
// before execution, returns structured validation errors to the model so it
// can repair the call, and retries transient execution failures.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gocode/internal/env"
	"gocode/internal/session"
)

// Spec describes a tool for the model.
type Spec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
}

// Result is a tool observation.
type Result struct {
	Content string         `json:"content"`
	IsError bool           `json:"is_error"`
	Meta    map[string]any `json:"meta,omitempty"`
}

// Tool is one callable capability.
type Tool interface {
	Spec() Spec
	Validate(args map[string]any) error
	Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error)
}

// Config carries tool execution limits.
type Config struct {
	CommandTimeout    time.Duration
	MaxCommandTimeout time.Duration
	SearchMaxResults  int
	MaxReadBytes      int
	MaxListEntries    int
	MaxFileReadLines  int
	MaxResultChars    int
	RetryAttempts     int
	RetryBackoff      time.Duration
}

// Stats tracks per-tool execution counters.
type Stats struct {
	Calls     int
	Errors    int
	Retries   int
	TotalTime time.Duration
}

// Registry holds the tools and shared session state.
type Registry struct {
	cfg   Config
	state *session.State

	tools map[string]Tool
	order []string

	mu    sync.Mutex
	stats map[string]*Stats
}

// NewRegistry creates the standard tool set.
func NewRegistry(cfg Config, state *session.State) *Registry {
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 3 * time.Minute
	}
	if cfg.MaxCommandTimeout <= 0 {
		cfg.MaxCommandTimeout = 15 * time.Minute
	}
	if cfg.SearchMaxResults <= 0 {
		cfg.SearchMaxResults = 80
	}
	if cfg.MaxReadBytes <= 0 {
		cfg.MaxReadBytes = 400_000
	}
	if cfg.MaxListEntries <= 0 {
		cfg.MaxListEntries = 400
	}
	if cfg.MaxFileReadLines <= 0 {
		cfg.MaxFileReadLines = 600
	}
	if cfg.MaxResultChars <= 0 {
		cfg.MaxResultChars = 16_000
	}
	if cfg.RetryAttempts <= 0 {
		cfg.RetryAttempts = 2
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = 250 * time.Millisecond
	}
	r := &Registry{cfg: cfg, state: state, tools: map[string]Tool{}, stats: map[string]*Stats{}}
	r.register(&readFileTool{cfg: cfg, state: state})
	r.register(&writeFileTool{cfg: cfg, state: state})
	r.register(&listDirTool{cfg: cfg, state: state})
	r.register(&findFilesTool{cfg: cfg})
	r.register(&searchCodeTool{cfg: cfg, state: state})
	r.register(&editFileTool{cfg: cfg, state: state})
	r.register(&applyPatchTool{cfg: cfg, state: state})
	r.register(&runCommandTool{cfg: cfg, state: state})
	r.register(&updatePlanTool{state: state})
	r.register(&submitTool{state: state})
	return r
}

func (r *Registry) register(t Tool) {
	spec := t.Spec()
	if _, exists := r.tools[spec.Name]; exists {
		panic("duplicate tool " + spec.Name)
	}
	r.tools[spec.Name] = t
	r.order = append(r.order, spec.Name)
}

// Specs returns tool specs in registration order.
func (r *Registry) Specs() []Spec {
	out := make([]Spec, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.tools[name].Spec())
	}
	return out
}

// ToolNames returns registered tool names.
func (r *Registry) ToolNames() []string {
	out := append([]string(nil), r.order...)
	sort.Strings(out)
	return out
}

// Execute validates and runs a tool by name.
func (r *Registry) Execute(ctx context.Context, name string, raw json.RawMessage, e env.Environment) Result {
	tool, ok := r.tools[name]
	if !ok {
		return Result{
			IsError: true,
			Content: fmt.Sprintf("unknown tool %q. Available tools: %s", name, strings.Join(r.ToolNames(), ", ")),
			Meta:    map[string]any{"name": name},
		}
	}
	spec := tool.Spec()
	args, err := ValidateArgs(name, raw, spec.Schema)
	if err != nil {
		r.bumpError(name)
		return Result{IsError: true, Content: err.Error() + ". Fix the arguments and retry.", Meta: map[string]any{"name": name, "validation_error": true}}
	}
	if err := tool.Validate(args); err != nil {
		r.bumpError(name)
		return Result{IsError: true, Content: fmt.Sprintf("invalid arguments for %s: %v. Fix the arguments and retry.", name, err), Meta: map[string]any{"name": name, "validation_error": true}}
	}
	start := time.Now()
	var res Result
	var lastErr error
	attempts := r.cfg.RetryAttempts
	used := 0
	for attempt := 1; attempt <= attempts; attempt++ {
		used = attempt
		res, lastErr = tool.Execute(ctx, e, args)
		if lastErr == nil {
			break
		}
		if !isRetryableToolError(lastErr) || attempt == attempts {
			break
		}
		r.bumpRetry(name)
		select {
		case <-ctx.Done():
			lastErr = ctx.Err()
			attempt = attempts
		case <-time.After(r.cfg.RetryBackoff * time.Duration(attempt)):
		}
	}
	dur := time.Since(start)
	r.record(name, dur, lastErr != nil || res.IsError)
	if lastErr != nil {
		msg := lastErr.Error()
		if errors.Is(lastErr, context.DeadlineExceeded) {
			msg = "tool timed out; narrow the operation or increase the timeout"
		}
		return Result{
			IsError: true,
			Content: fmt.Sprintf("%s failed after %d attempt(s): %s", name, used, msg),
			Meta:    map[string]any{"name": name, "duration_ms": dur.Milliseconds(), "error": true},
		}
	}
	if res.Meta == nil {
		res.Meta = map[string]any{}
	}
	res.Meta["name"] = name
	res.Meta["duration_ms"] = dur.Milliseconds()
	if res.Content == "" {
		res.Content = "(no output)"
	}
	if len(res.Content) > r.cfg.MaxResultChars {
		res.Content, _ = env.TruncateString(res.Content, r.cfg.MaxResultChars)
		res.Content += "\n[output truncated by tool result limit]"
		res.Meta["result_truncated"] = true
	}
	return res
}

func isRetryableToolError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false // retrying a timeout is unlikely to help within the step budget
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"docker", "connection reset", "connection refused", "broken pipe",
		"i/o timeout", "temporary failure", "server closed", "eof",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func (r *Registry) record(name string, dur time.Duration, failed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stats[name]
	if s == nil {
		s = &Stats{}
		r.stats[name] = s
	}
	s.Calls++
	s.TotalTime += dur
	if failed {
		s.Errors++
	}
}

func (r *Registry) bumpError(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stats[name]
	if s == nil {
		s = &Stats{}
		r.stats[name] = s
	}
	s.Errors++
}

func (r *Registry) bumpRetry(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stats[name]
	if s == nil {
		s = &Stats{}
		r.stats[name] = s
	}
	s.Retries++
}

// StatsSnapshot returns a copy of per-tool statistics.
func (r *Registry) StatsSnapshot() map[string]Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]Stats, len(r.stats))
	for k, v := range r.stats {
		out[k] = *v
	}
	return out
}

// --- small argument helpers ---

func stringArg(args map[string]any, key string) string {
	v, _ := args[key].(string)
	return v
}

func boolArg(args map[string]any, key string) bool {
	v, _ := args[key].(bool)
	return v
}

func intArg(args map[string]any, key string, def int) int {
	v, ok := args[key]
	if !ok {
		return def
	}
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
		if f, err := n.Float64(); err == nil {
			return int(f)
		}
	case float64:
		return int(n)
	case int:
		return n
	}
	return def
}

func objectSchema(required []string, properties map[string]any) map[string]any {
	req := make([]any, len(required))
	for i, r := range required {
		req[i] = r
	}
	return map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             req,
		"additionalProperties": false,
	}
}
