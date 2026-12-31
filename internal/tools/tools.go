// Package tools provides the standardized built-in toolchain with inline
// security policy review, Unified Diff approval previews, Skills, and MCP helpers.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gocode/internal/llm"
	"gocode/internal/mcp"
	"gocode/internal/security"
	"gocode/internal/skills"
	"gocode/internal/worktree"
)

// ApprovalRequest describes an action awaiting user review (file diff or command).
type ApprovalRequest struct {
	Tool    string
	Target  string
	Reason  string
	Diff    string // Standard Unified Diff for file mutations
	Command string // Full shell command for run_command
}

// ApprovalDecision is returned by the interactive approval handler.
type ApprovalDecision struct {
	Allow        bool
	AllowSession bool
	SetMode      security.Mode // Optional runtime permission mode change (e.g. switch to auto)
	Feedback     string        // Optional correction sent back to the model on rejection
}

// AskUserRequest is a structured clarification prompt from the model.
type AskUserRequest struct {
	Question    string   `json:"question"`
	Options     []string `json:"options,omitempty"`
	MultiSelect bool     `json:"multi_select,omitempty"`
	Default     string   `json:"default,omitempty"`
	Context     string   `json:"context,omitempty"`
	Recommended string   `json:"recommended,omitempty"`
}

// TodoItem represents one tracked task entry managed by todo_write.
type TodoItem struct {
	ID       string `json:"id"`
	Content  string `json:"content"`
	Status   string `json:"status"` // pending | in_progress | completed | cancelled
	Priority string `json:"priority,omitempty"`
}

// Options wires runtime dependencies and approval hooks into the Registry.
type Options struct {
	Root            string
	CommandTimeout  time.Duration
	Policy          *security.Policy
	Skills          *skills.Registry
	MCP             *mcp.Manager
	SubagentRunner  SubagentRunner
	WorktreeManager *worktree.Manager
	SanitizeEnv     bool
	EnableMemory    bool
	AllowedTools    []string // Optional allowlist restricting exposed and callable tools.
	OnApprove       func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
	OnAskUser       func(ctx context.Context, req AskUserRequest) (string, error)
}

// RichResult holds text output plus optional multimodal image attachments.
type RichResult struct {
	Output string
	Images []llm.ImagePart
}

// Tool is a single callable capability exposed to the LLM.
type Tool interface {
	Name() string
	Description() string
	Schema() map[string]any
	Run(ctx context.Context, args json.RawMessage) (string, error)
}

// RichTool is an optional Tool extension that can return multimodal images
// alongside textual tool output.
type RichTool interface {
	Tool
	RunRich(ctx context.Context, args json.RawMessage) (RichResult, error)
}

type specCacheKey struct {
	planMode    bool
	hasSkills   bool
	hasMCP      bool
	hasSubagent bool
	hasMemory   bool
}

// Registry holds all built-in tools, security policy, and session-scoped approvals.
type Registry struct {
	root           string
	commandTimeout time.Duration
	policy         *security.Policy
	skills         *skills.Registry
	mcp            *mcp.Manager
	onApprove      func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
	onAskUser      func(ctx context.Context, req AskUserRequest) (string, error)

	tools map[string]Tool
	order []string

	sanitizeEnv  bool
	enableMemory bool
	allowedTools map[string]bool

	mu             sync.Mutex
	subagentRunner SubagentRunner
	worktreeMgr    *worktree.Manager
	allowToolSess  map[string]bool
	mcpToolMap     map[string]mcp.Tool
	mcpOrder       []string
	specCache      map[specCacheKey][]llm.ToolSpec
	todos          []TodoItem
}

// NewRegistry builds the standardized built-in tool registry (plus any mounted MCP tools).
func NewRegistry(opt Options) (*Registry, error) {
	if opt.Root == "" {
		opt.Root = "."
	}
	pol := opt.Policy
	if pol == nil {
		var err error
		pol, err = security.NewPolicy(security.Options{Root: opt.Root})
		if err != nil {
			return nil, err
		}
	}
	timeout := opt.CommandTimeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	var allowed map[string]bool
	if len(opt.AllowedTools) > 0 {
		allowed = make(map[string]bool, len(opt.AllowedTools))
		for _, name := range opt.AllowedTools {
			n := strings.TrimSpace(name)
			if n != "" {
				allowed[n] = true
			}
		}
	}
	r := &Registry{
		root:           pol.Root(),
		commandTimeout: timeout,
		policy:         pol,
		skills:         opt.Skills,
		mcp:            opt.MCP,
		onApprove:      opt.OnApprove,
		onAskUser:      opt.OnAskUser,
		subagentRunner: opt.SubagentRunner,
		worktreeMgr:    opt.WorktreeManager,
		sanitizeEnv:    opt.SanitizeEnv,
		enableMemory:   opt.EnableMemory,
		allowedTools:   allowed,
		tools:          map[string]Tool{},
		allowToolSess:  map[string]bool{},
		mcpToolMap:     map[string]mcp.Tool{},
	}

	builtins := []Tool{
		listFilesTool{r},
		grepFilesTool{r},
		readFileTool{r},
		writeFileTool{r},
		editFileTool{r},
		deleteFileTool{r},
		moveFileTool{r},
		runCommandTool{r},
		webFetchTool{r},
		webSearchTool{r},
		askUserTool{r},
		todoWriteTool{r},
		loadSkillTool{r},
		mcpHelperTool{r},
		spawnSubagentTool{r},
		worktreeTool{r},
		memoryTool{r},
	}
	for _, t := range builtins {
		r.tools[t.Name()] = t
		r.order = append(r.order, t.Name())
	}
	return r, nil
}

// Root returns the absolute workspace directory.
func (r *Registry) Root() string { return r.root }

// Policy returns the active security policy.
func (r *Registry) Policy() *security.Policy { return r.policy }

// CommandTimeout returns the configured per-command timeout.
func (r *Registry) CommandTimeout() time.Duration { return r.commandTimeout }

// ApprovalFunc returns the configured approval callback (may be nil).
func (r *Registry) ApprovalFunc() func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	return r.onApprove
}

// SubagentRunner returns the active subagent runner, if any.
func (r *Registry) SubagentRunner() SubagentRunner {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.subagentRunner
}

// SetSubagentRunner wires or clears the subagent runner and invalidates cached specs.
func (r *Registry) SetSubagentRunner(runner SubagentRunner) {
	r.mu.Lock()
	r.subagentRunner = runner
	r.specCache = nil
	r.mu.Unlock()
}

// MemoryEnabled reports whether the persistent memory tool is exposed.
func (r *Registry) MemoryEnabled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.enableMemory
}

// SetMemoryEnabled enables or disables the persistent memory tool and invalidates cached specs.
func (r *Registry) SetMemoryEnabled(enabled bool) {
	r.mu.Lock()
	r.enableMemory = enabled
	r.specCache = nil
	r.mu.Unlock()
}

// WorktreeManager returns the lazy-initialized git worktree manager for the workspace.
func (r *Registry) WorktreeManager() (*worktree.Manager, error) {
	r.mu.Lock()
	mgr := r.worktreeMgr
	r.mu.Unlock()
	if mgr != nil {
		return mgr, nil
	}
	created, err := worktree.NewManager(r.root)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.worktreeMgr == nil {
		r.worktreeMgr = created
	}
	mgr = r.worktreeMgr
	r.mu.Unlock()
	return mgr, nil
}

// Mode returns the current permission mode.
func (r *Registry) Mode() security.Mode { return r.policy.Mode() }

// SetMode changes the active permission mode.
func (r *Registry) SetMode(m security.Mode) error {
	return r.policy.SetMode(m)
}

// Todos returns a snapshot of the current task list recorded via todo_write.
func (r *Registry) Todos() []TodoItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]TodoItem, len(r.todos))
	copy(out, r.todos)
	return out
}

// SetTodos restores the task list (e.g., from a resumed session).
func (r *Registry) SetTodos(todos []TodoItem) {
	r.mu.Lock()
	r.todos = append([]TodoItem(nil), todos...)
	r.mu.Unlock()
}

// ClearTodos resets the task list.
func (r *Registry) ClearTodos() {
	r.SetTodos(nil)
}

// SessionApprovals returns sorted names of tools allowed for the current session.
func (r *Registry) SessionApprovals() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.allowToolSess))
	for k, ok := range r.allowToolSess {
		if ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// ClearSessionApprovals revokes all session-scoped tool approvals.
func (r *Registry) ClearSessionApprovals() {
	r.mu.Lock()
	r.allowToolSess = map[string]bool{}
	r.mu.Unlock()
}

// MountMCPTools discovers connected MCP server tools and registers them for
// on-demand discovery and invocation through mcp_helper (without bloating every
// prompt's tool schemas).
func (r *Registry) MountMCPTools(ctx context.Context) int {
	if r.mcp == nil {
		return 0
	}
	list, err := r.mcp.ListTools(ctx)
	if err != nil || len(list) == 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	added := 0
	for _, mt := range list {
		name := fmt.Sprintf("mcp__%s__%s", mt.Server, mt.Name)
		if _, exists := r.tools[name]; exists {
			continue
		}
		r.mcpToolMap[name] = mt
		r.mcpOrder = append(r.mcpOrder, name)
		r.tools[name] = mcpDynamicTool{r: r, fullName: name, tool: mt}
		added++
	}
	if added > 0 {
		r.specCache = nil
	}
	return added
}

// MCPTools returns a snapshot of discovered MCP tools in registration order.
func (r *Registry) MCPTools() []mcp.Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]mcp.Tool, 0, len(r.mcpOrder))
	for _, name := range r.mcpOrder {
		if mt, ok := r.mcpToolMap[name]; ok {
			out = append(out, mt)
		}
	}
	return out
}

// Specs returns cached provider-neutral tool specifications in stable order.
// Optional capability tools (load_skill, mcp_helper) are exposed only when
// corresponding skills or MCP servers are present.
func (r *Registry) Specs() []llm.ToolSpec {
	hasSkills := r.skills != nil && len(r.skills.List()) > 0
	hasMCP := r.mcp != nil && len(r.mcp.Servers()) > 0
	planMode := r.policy != nil && r.policy.Mode() == security.ModePlan

	r.mu.Lock()
	hasSubagent := r.subagentRunner != nil
	hasMemory := r.enableMemory
	key := specCacheKey{planMode: planMode, hasSkills: hasSkills, hasMCP: hasMCP, hasSubagent: hasSubagent, hasMemory: hasMemory}
	if r.specCache != nil {
		if cached, ok := r.specCache[key]; ok {
			out := append([]llm.ToolSpec(nil), cached...)
			r.mu.Unlock()
			return out
		}
	}
	order := append([]string(nil), r.order...)
	specs := make([]llm.ToolSpec, 0, len(order))
	for _, name := range order {
		if name == "load_skill" && !hasSkills {
			continue
		}
		if name == "mcp_helper" && !hasMCP {
			continue
		}
		if (name == "spawn_subagent" || name == "worktree") && !hasSubagent {
			continue
		}
		if name == "memory" && !hasMemory {
			continue
		}
		if len(r.allowedTools) > 0 && !r.allowedTools[name] {
			continue
		}
		if planMode && planHiddenTool(name) {
			continue
		}
		t := r.tools[name]
		raw, _ := json.Marshal(t.Schema())
		specs = append(specs, llm.ToolSpec{
			Name:        t.Name(),
			Description: t.Description(),
			InputSchema: raw,
		})
	}
	if r.specCache == nil {
		r.specCache = make(map[specCacheKey][]llm.ToolSpec, 4)
	}
	r.specCache[key] = specs
	out := append([]llm.ToolSpec(nil), specs...)
	r.mu.Unlock()
	return out
}

// Execute invokes a tool by name and returns (output, isError).
func (r *Registry) Execute(ctx context.Context, name string, input json.RawMessage) (string, bool) {
	out, _, isErr := r.ExecuteRich(ctx, name, input)
	return out, isErr
}

// ExecuteRich invokes a tool by name and returns (output, images, isError).
func (r *Registry) ExecuteRich(ctx context.Context, name string, input json.RawMessage) (string, []llm.ImagePart, bool) {
	if len(r.allowedTools) > 0 && !r.allowedTools[name] {
		return fmt.Sprintf("tool %q is not permitted in this context", name), nil, true
	}
	r.mu.Lock()
	t, ok := r.tools[name]
	r.mu.Unlock()
	if !ok {
		return fmt.Sprintf("unknown tool: %s", name), nil, true
	}
	if rt, ok := t.(RichTool); ok {
		res, err := rt.RunRich(ctx, input)
		if err != nil {
			return err.Error(), nil, true
		}
		return res.Output, res.Images, false
	}
	out, err := t.Run(ctx, input)
	if err != nil {
		return err.Error(), nil, true
	}
	return out, nil, false
}

// planHiddenTool reports whether a tool should be omitted from the model's
// tool list in read-only plan mode.
func planHiddenTool(name string) bool {
	switch name {
	case "write_file", "edit_file", "delete_file", "move_file", "worktree":
		return true
	}
	return false
}

func approvalKey(tool, target string) string {
	tool = strings.TrimSpace(tool)
	target = strings.TrimSpace(target)
	if target == "" {
		return tool
	}
	return tool + ":" + target
}

// requestApproval enforces inline user review when policy returns DecisionAsk.
func (r *Registry) requestApproval(ctx context.Context, req ApprovalRequest) error {
	if r.policy.Mode() == security.ModeYolo {
		return nil
	}
	key := approvalKey(req.Tool, req.Target)
	r.mu.Lock()
	allowed := r.allowToolSess[key]
	r.mu.Unlock()
	if allowed {
		return nil
	}
	if r.onApprove == nil {
		return nil
	}
	dec, err := r.onApprove(ctx, req)
	if err != nil {
		return fmt.Errorf("approval aborted: %w", err)
	}
	if dec.SetMode != "" {
		_ = r.policy.SetMode(dec.SetMode)
	}
	if dec.Allow {
		if dec.AllowSession {
			r.mu.Lock()
			r.allowToolSess[key] = true
			r.mu.Unlock()
		}
		return nil
	}
	if fb := strings.TrimSpace(dec.Feedback); fb != "" {
		return fmt.Errorf("user denied %s on %s. Feedback: %s", req.Tool, req.Target, fb)
	}
	return fmt.Errorf("user denied %s on %s", req.Tool, req.Target)
}
