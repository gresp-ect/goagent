package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"gocode/internal/mcp"
	"gocode/internal/security"
)

// --- 11. ask_user ---

type askUserTool struct{ r *Registry }

func (t askUserTool) Name() string { return "ask_user" }
func (t askUserTool) Description() string {
	return "Ask the user a structured clarification question and interrupt execution until the user answers. Supports single/multi-select options, recommended choice marking, context, and automatic custom-input fallback."
}
func (t askUserTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"question": map[string]any{"type": "string", "description": "Question to ask the user."},
			"context":  map[string]any{"type": "string", "description": "Optional brief context or trade-off summary."},
			"options": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional list of suggested choices (put the recommended choice first and mark it with '(Recommended)'; a custom 'Other' input fallback is added automatically).",
			},
			"recommended":  map[string]any{"type": "string", "description": "Optional recommended choice label when not already tagged in options."},
			"multi_select": map[string]any{"type": "boolean", "description": "Allow selecting multiple options (comma-separated numbers or text)."},
			"default":      map[string]any{"type": "string", "description": "Optional default answer used if the user submits empty input."},
		},
		"required": []string{"question"},
	}
}

// ParseAskUserRequest decodes and validates ask_user tool arguments.
func ParseAskUserRequest(raw json.RawMessage) (AskUserRequest, error) {
	var args AskUserRequest
	if err := json.Unmarshal(raw, &args); err != nil {
		return AskUserRequest{}, fmt.Errorf("invalid args: %w", err)
	}
	if strings.TrimSpace(args.Question) == "" {
		return AskUserRequest{}, fmt.Errorf("question must not be empty")
	}
	return args, nil
}

// HasRecommendedTag reports whether option text already carries a recommendation marker.
func HasRecommendedTag(opt string) bool {
	low := strings.ToLower(opt)
	return strings.Contains(low, "(recommended)") ||
		strings.Contains(low, "[recommended]") ||
		strings.Contains(opt, "（推荐）") ||
		strings.Contains(opt, "[推荐]") ||
		strings.Contains(opt, "(推荐)")
}

// IsRecommendedOption reports whether options[idx] is marked as recommended.
func IsRecommendedOption(opt string, req AskUserRequest) bool {
	if HasRecommendedTag(opt) {
		return true
	}
	rec := strings.TrimSpace(req.Recommended)
	if rec == "" {
		return false
	}
	trimmed := strings.TrimSpace(opt)
	return strings.EqualFold(trimmed, rec) || strings.Contains(strings.ToLower(trimmed), strings.ToLower(rec))
}

// RecommendedOptionIndex returns the 0-based index of the recommended option, or -1 if none.
func RecommendedOptionIndex(req AskUserRequest) int {
	for i, opt := range req.Options {
		if IsRecommendedOption(opt, req) {
			return i
		}
	}
	return -1
}

func (t askUserTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := ParseAskUserRequest(raw)
	if err != nil {
		return "", err
	}
	if t.r.onAskUser == nil {
		return "", fmt.Errorf("ask_user is unavailable in non-interactive mode")
	}
	ans, err := t.r.onAskUser(ctx, args)
	if err != nil {
		return "", err
	}
	ans = ResolveAskAnswer(ans, args)
	if ans == "" {
		ans = "(no answer provided)"
	}
	return "User answer: " + ans, nil
}

// ResolveAskAnswer normalizes option indices (single or multi-select comma/space separated)
// and applies the default fallback when raw input is empty.
func ResolveAskAnswer(raw string, req AskUserRequest) string {
	ans := strings.TrimSpace(raw)
	if ans == "" {
		ans = strings.TrimSpace(req.Default)
	}
	if ans == "" || len(req.Options) == 0 {
		return ans
	}
	if !req.MultiSelect {
		var idx int
		if _, err := fmt.Sscanf(ans, "%d", &idx); err == nil && fmt.Sprintf("%d", idx) == ans && idx >= 1 && idx <= len(req.Options) {
			return req.Options[idx-1]
		}
		return ans
	}
	parts := strings.FieldsFunc(ans, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';'
	})
	if len(parts) == 0 {
		return ans
	}
	var chosen []string
	for _, p := range parts {
		var idx int
		if _, err := fmt.Sscanf(p, "%d", &idx); err != nil || fmt.Sprintf("%d", idx) != p || idx < 1 || idx > len(req.Options) {
			return ans
		}
		chosen = append(chosen, req.Options[idx-1])
	}
	return strings.Join(chosen, ", ")
}

// --- 12. todo_write ---

type todoWriteTool struct{ r *Registry }

func (t todoWriteTool) Name() string { return "todo_write" }
func (t todoWriteTool) Description() string {
	return "Maintain a structured task list to plan and track progress across multi-step work (3+ steps; skip for trivial 1-2 step edits)."
}
func (t todoWriteTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"todos": map[string]any{
				"type":        "array",
				"description": "Complete updated task list.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":       map[string]any{"type": "string", "description": "Short unique task identifier."},
						"content":  map[string]any{"type": "string", "description": "Actionable task description."},
						"status":   map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed", "cancelled"}},
						"priority": map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}},
					},
					"required": []string{"id", "content", "status"},
				},
			},
		},
		"required": []string{"todos"},
	}
}

func (t todoWriteTool) Run(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Todos []TodoItem `json:"todos"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	seen := make(map[string]bool, len(args.Todos))
	counts := map[string]int{}
	for i := range args.Todos {
		item := &args.Todos[i]
		item.ID = strings.TrimSpace(item.ID)
		item.Content = strings.TrimSpace(item.Content)
		item.Status = strings.ToLower(strings.TrimSpace(item.Status))
		item.Priority = strings.ToLower(strings.TrimSpace(item.Priority))
		if item.ID == "" {
			return "", fmt.Errorf("todo %d: id must not be empty", i+1)
		}
		if seen[item.ID] {
			return "", fmt.Errorf("duplicate todo id %q", item.ID)
		}
		seen[item.ID] = true
		if item.Content == "" {
			return "", fmt.Errorf("todo %q: content must not be empty", item.ID)
		}
		switch item.Status {
		case "pending", "in_progress", "completed", "cancelled":
		default:
			return "", fmt.Errorf("todo %q: invalid status %q", item.ID, item.Status)
		}
		if item.Priority != "" {
			switch item.Priority {
			case "low", "medium", "high":
			default:
				return "", fmt.Errorf("todo %q: invalid priority %q", item.ID, item.Priority)
			}
		}
		counts[item.Status]++
	}

	t.r.mu.Lock()
	t.r.todos = append([]TodoItem(nil), args.Todos...)
	t.r.mu.Unlock()

	if len(args.Todos) == 0 {
		return "todos cleared (0 items)", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "todos updated (%d total: %d in_progress, %d pending, %d completed, %d cancelled)\n",
		len(args.Todos), counts["in_progress"], counts["pending"], counts["completed"], counts["cancelled"])
	for _, it := range args.Todos {
		fmt.Fprintf(&b, "- [%s] (%s) %s\n", it.Status, it.ID, it.Content)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// --- 13. load_skill (exposed conditionally when skills exist) ---

type loadSkillTool struct{ r *Registry }

func (t loadSkillTool) Name() string { return "load_skill" }
func (t loadSkillTool) Description() string {
	return "Load the full workflow instructions of a discovered SKILL.md skill."
}
func (t loadSkillTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "description": "Skill name."},
		},
		"required": []string{"name"},
	}
}

func (t loadSkillTool) Run(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	if t.r.skills == nil {
		return "", fmt.Errorf("no skills registry available")
	}
	sk, ok := t.r.skills.Get(args.Name)
	if !ok {
		list := t.r.skills.List()
		if len(list) == 0 {
			return "", fmt.Errorf("skill %q not found (no skills discovered)", args.Name)
		}
		names := make([]string, 0, len(list))
		for _, item := range list {
			names = append(names, item.Name)
		}
		return "", fmt.Errorf("skill %q not found (available: %s)", args.Name, strings.Join(names, ", "))
	}
	dir := filepath.Dir(sk.Path)
	if strings.HasPrefix(sk.Path, "builtin://") {
		dir = "(built-in embedded skill)"
	}
	return fmt.Sprintf("# Skill: %s\nSource: %s\nDirectory: %s\n\n%s",
		sk.Name, sk.Path, dir, sk.Body), nil
}

// --- 14. mcp_helper (consolidated MCP tools/resources/prompts helper, exposed conditionally) ---

type mcpHelperTool struct{ r *Registry }

func (t mcpHelperTool) Name() string { return "mcp_helper" }
func (t mcpHelperTool) Description() string {
	return "Discover and invoke MCP server tools on demand, or inspect MCP resources and prompts."
}
func (t mcpHelperTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"list_tools", "call_tool", "list_resources", "list_templates", "read_resource", "list_prompts", "get_prompt"},
				"description": "MCP operation to perform.",
			},
			"server":    map[string]any{"type": "string", "description": "MCP server name (optional filter for list_*; required for call_tool/read_resource/get_prompt)."},
			"uri":       map[string]any{"type": "string", "description": "Resource URI (required for read_resource)."},
			"name":      map[string]any{"type": "string", "description": "Tool or prompt name (required for call_tool/get_prompt)."},
			"arguments": map[string]any{"type": "object", "description": "Optional JSON arguments for call_tool or string map for get_prompt."},
		},
		"required": []string{"action"},
	}
}

func (t mcpHelperTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Action    string          `json:"action"`
		Server    string          `json:"server"`
		URI       string          `json:"uri"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	if t.r.mcp == nil || len(t.r.mcp.Servers()) == 0 {
		return "", fmt.Errorf("no MCP servers connected")
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	switch action {
	case "list_tools":
		mts := t.r.MCPTools()
		if len(mts) == 0 {
			if mounted := t.r.MountMCPTools(ctx); mounted > 0 {
				mts = t.r.MCPTools()
			}
		}
		var lines []string
		for _, mt := range mts {
			if args.Server != "" && mt.Server != args.Server {
				continue
			}
			desc := strings.TrimSpace(strings.ReplaceAll(mt.Description, "\n", " "))
			if len(desc) > 96 {
				desc = desc[:96] + "…"
			}
			reqKeys := extractMCPRequiredKeys(mt.InputSchema)
			if len(reqKeys) > 0 {
				lines = append(lines, fmt.Sprintf("- %s.%s (required: %s): %s", mt.Server, mt.Name, strings.Join(reqKeys, ","), desc))
			} else {
				lines = append(lines, fmt.Sprintf("- %s.%s: %s", mt.Server, mt.Name, desc))
			}
		}
		if len(lines) == 0 {
			return "(no MCP tools)", nil
		}
		return strings.Join(lines, "\n"), nil

	case "call_tool":
		srv := strings.TrimSpace(args.Server)
		toolName := strings.TrimSpace(args.Name)
		if srv == "" || toolName == "" {
			return "", fmt.Errorf("call_tool requires server and name")
		}
		callArgs := args.Arguments
		if len(bytesTrimSpace(callArgs)) == 0 {
			callArgs = json.RawMessage(`{}`)
		}
		fullName := fmt.Sprintf("mcp__%s__%s", srv, toolName)
		return executeMCPTool(ctx, t.r, fullName, srv, toolName, callArgs)

	case "list_resources":
		res, err := t.r.mcp.ListResources(ctx, args.Server)
		if err != nil {
			return "", err
		}
		if len(res) == 0 {
			return "(no resources)", nil
		}
		out, _ := json.MarshalIndent(res, "", "  ")
		return string(out), nil

	case "list_templates":
		tpls, err := t.r.mcp.ListResourceTemplates(ctx, args.Server)
		if err != nil {
			return "", err
		}
		if len(tpls) == 0 {
			return "(no resource templates)", nil
		}
		out, _ := json.MarshalIndent(tpls, "", "  ")
		return string(out), nil

	case "read_resource":
		if strings.TrimSpace(args.Server) == "" || strings.TrimSpace(args.URI) == "" {
			return "", fmt.Errorf("read_resource requires server and uri")
		}
		return t.r.mcp.ReadResource(ctx, args.Server, args.URI)

	case "list_prompts":
		ps, err := t.r.mcp.ListPrompts(ctx, args.Server)
		if err != nil {
			return "", err
		}
		if len(ps) == 0 {
			return "(no prompts)", nil
		}
		out, _ := json.MarshalIndent(ps, "", "  ")
		return string(out), nil

	case "get_prompt":
		if strings.TrimSpace(args.Server) == "" || strings.TrimSpace(args.Name) == "" {
			return "", fmt.Errorf("get_prompt requires server and name")
		}
		var strArgs map[string]string
		if len(bytesTrimSpace(args.Arguments)) > 0 {
			if err := json.Unmarshal(args.Arguments, &strArgs); err != nil {
				return "", fmt.Errorf("get_prompt arguments must be string map: %w", err)
			}
		}
		return t.r.mcp.GetPrompt(ctx, args.Server, args.Name, strArgs)

	default:
		return "", fmt.Errorf("unknown mcp_helper action %q", args.Action)
	}
}

func bytesTrimSpace(raw []byte) []byte {
	return []byte(strings.TrimSpace(string(raw)))
}

func extractMCPRequiredKeys(schema json.RawMessage) []string {
	var parsed struct {
		Required []string `json:"required"`
	}
	if len(schema) == 0 || json.Unmarshal(schema, &parsed) != nil {
		return nil
	}
	return parsed.Required
}

func executeMCPTool(ctx context.Context, r *Registry, fullName, server, toolName string, raw json.RawMessage) (string, error) {
	rev := r.policy.ReviewMCPTool(server, toolName)
	if rev.Decision == security.DecisionDeny {
		return "", fmt.Errorf("%s", rev.Reason)
	}
	if rev.Decision == security.DecisionAsk {
		if err := r.requestApproval(ctx, ApprovalRequest{
			Tool:   fullName,
			Target: fmt.Sprintf("%s.%s", server, toolName),
			Reason: rev.Reason,
		}); err != nil {
			return "", err
		}
	}
	out, isErr, err := r.mcp.CallTool(ctx, server, toolName, raw)
	if err != nil {
		return "", err
	}
	if isErr {
		return "", fmt.Errorf("%s", out)
	}
	return out, nil
}

// --- dynamic MCP server tools ---

type mcpDynamicTool struct {
	r        *Registry
	fullName string
	tool     mcp.Tool
}

func (t mcpDynamicTool) Name() string        { return t.fullName }
func (t mcpDynamicTool) Description() string { return fmt.Sprintf("[MCP %s] %s", t.tool.Server, t.tool.Description) }
func (t mcpDynamicTool) Schema() map[string]any {
	var m map[string]any
	if len(t.tool.InputSchema) > 0 && json.Unmarshal(t.tool.InputSchema, &m) == nil && m != nil {
		return m
	}
	return map[string]any{"type": "object"}
}

func (t mcpDynamicTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	return executeMCPTool(ctx, t.r, t.fullName, t.tool.Server, t.tool.Name, raw)
}
