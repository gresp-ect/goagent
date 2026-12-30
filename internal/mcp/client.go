// Package mcp implements a minimal, zero-dependency stdio JSON-RPC 2.0 MCP
// (Model Context Protocol) client and multi-server manager.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ServerConfig describes one stdio MCP server entry.
type ServerConfig struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// Resource is an MCP resource descriptor.
type Resource struct {
	Server      string `json:"server"`
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ResourceTemplate is an MCP parameterized resource URI template descriptor.
type ResourceTemplate struct {
	Server      string `json:"server"`
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// Prompt is an MCP prompt descriptor.
type Prompt struct {
	Server      string `json:"server"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Tool is an MCP tool descriptor.
type Tool struct {
	Server      string          `json:"server"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// Manager owns all mounted stdio MCP server connections.
type Manager struct {
	mu      sync.Mutex
	clients map[string]*Client
	order   []string
	errs    map[string]string
}

// NewManager starts and initializes all configured MCP servers. Failures on
// individual servers are recorded without crashing the session.
func NewManager(ctx context.Context, servers map[string]ServerConfig) *Manager {
	m := &Manager{
		clients: map[string]*Client{},
		errs:    map[string]string{},
	}
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cfg := servers[name]
		if strings.TrimSpace(cfg.Command) == "" {
			continue
		}
		initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		cli, err := DialStdio(initCtx, name, cfg)
		cancel()
		if err != nil {
			m.errs[name] = err.Error()
			continue
		}
		m.clients[name] = cli
		m.order = append(m.order, name)
	}
	return m
}

// Servers returns connected server names in sorted order.
func (m *Manager) Servers() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.order))
	copy(out, m.order)
	return out
}

// Errors returns startup errors keyed by server name.
func (m *Manager) Errors() map[string]string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.errs))
	for k, v := range m.errs {
		out[k] = v
	}
	return out
}

// Close shuts down all MCP servers.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	clients := make([]*Client, 0, len(m.clients))
	for _, c := range m.clients {
		clients = append(clients, c)
	}
	m.clients = map[string]*Client{}
	m.order = nil
	m.mu.Unlock()
	for _, c := range clients {
		_ = c.Close()
	}
}

func (m *Manager) selectClients(server string) ([]*Client, error) {
	if m == nil {
		return nil, fmt.Errorf("no MCP servers configured")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if server != "" {
		c, ok := m.clients[server]
		if !ok {
			return nil, fmt.Errorf("MCP server %q is not connected", server)
		}
		return []*Client{c}, nil
	}
	out := make([]*Client, 0, len(m.order))
	for _, name := range m.order {
		out = append(out, m.clients[name])
	}
	return out, nil
}

// ListResources queries resources across one or all connected servers.
func (m *Manager) ListResources(ctx context.Context, server string) ([]Resource, error) {
	clients, err := m.selectClients(server)
	if err != nil {
		return nil, err
	}
	var all []Resource
	for _, c := range clients {
		res, err := c.ListResources(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		all = append(all, res...)
	}
	return all, nil
}

// ListResourceTemplates queries resource templates across one or all connected servers.
func (m *Manager) ListResourceTemplates(ctx context.Context, server string) ([]ResourceTemplate, error) {
	clients, err := m.selectClients(server)
	if err != nil {
		return nil, err
	}
	var all []ResourceTemplate
	for _, c := range clients {
		tpls, err := c.ListResourceTemplates(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		all = append(all, tpls...)
	}
	return all, nil
}

// ReadResource reads a URI from a specific MCP server.
func (m *Manager) ReadResource(ctx context.Context, server, uri string) (string, error) {
	clients, err := m.selectClients(server)
	if err != nil {
		return "", err
	}
	if len(clients) == 0 {
		return "", fmt.Errorf("no connected MCP servers")
	}
	return clients[0].ReadResource(ctx, uri)
}

// ListPrompts queries prompts across one or all connected servers.
func (m *Manager) ListPrompts(ctx context.Context, server string) ([]Prompt, error) {
	clients, err := m.selectClients(server)
	if err != nil {
		return nil, err
	}
	var all []Prompt
	for _, c := range clients {
		ps, err := c.ListPrompts(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		all = append(all, ps...)
	}
	return all, nil
}

// GetPrompt fetches a prompt with arguments from a specific MCP server.
func (m *Manager) GetPrompt(ctx context.Context, server, name string, args map[string]string) (string, error) {
	clients, err := m.selectClients(server)
	if err != nil {
		return "", err
	}
	if len(clients) == 0 {
		return "", fmt.Errorf("no connected MCP servers")
	}
	return clients[0].GetPrompt(ctx, name, args)
}

// ListTools lists all tools exposed by connected MCP servers.
func (m *Manager) ListTools(ctx context.Context) ([]Tool, error) {
	clients, err := m.selectClients("")
	if err != nil {
		return nil, err
	}
	var all []Tool
	for _, c := range clients {
		ts, err := c.ListTools(ctx)
		if err != nil {
			continue
		}
		all = append(all, ts...)
	}
	return all, nil
}

// CallTool invokes an MCP tool on the named server.
func (m *Manager) CallTool(ctx context.Context, server, toolName string, input json.RawMessage) (string, bool, error) {
	clients, err := m.selectClients(server)
	if err != nil {
		return "", true, err
	}
	if len(clients) == 0 {
		return "", true, fmt.Errorf("MCP server %q not connected", server)
	}
	return clients[0].CallTool(ctx, toolName, input)
}

// Client speaks JSON-RPC 2.0 over a stdio child process.
type Client struct {
	name   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader

	writeMu sync.Mutex
	nextID  atomic.Int64
	mu      sync.Mutex
	pending map[int64]chan rpcResponse
	closed  bool
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// DialStdio launches an MCP server subprocess and performs the initialize handshake.
func DialStdio(ctx context.Context, name string, cfg ServerConfig) (*Client, error) {
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = os.Environ()
	for k, v := range cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(v))
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	c := &Client{
		name:    name,
		cmd:     cmd,
		stdin:   stdin,
		stdout:  bufio.NewReader(stdout),
		pending: map[int64]chan rpcResponse{},
	}
	go c.readLoop()

	initParams := map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "gocode", "version": "0.2.0"},
	}
	if _, err := c.call(ctx, "initialize", initParams); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	_ = c.notify("notifications/initialized", map[string]any{})
	return c, nil
}

// Close terminates the underlying subprocess.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
	_ = c.stdin.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	_ = c.cmd.Wait()
	return nil
}

func (c *Client) readLoop() {
	for {
		line, err := c.stdout.ReadString('\n')
		if err != nil {
			c.mu.Lock()
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal([]byte(trimmed), &resp); err != nil || resp.ID == 0 {
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[resp.ID]
		if ok {
			delete(c.pending, resp.ID)
		}
		c.mu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

func (c *Client) writeJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.stdin.Write(append(raw, '\n')); err != nil {
		return err
	}
	return nil
}

func (c *Client) notify(method string, params any) error {
	return c.writeJSON(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("client closed")
	}
	c.pending[id] = ch
	c.mu.Unlock()

	if err := c.writeJSON(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}

	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("MCP server disconnected")
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("RPC error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

// ListResources calls resources/list.
func (c *Client) ListResources(ctx context.Context) ([]Resource, error) {
	raw, err := c.call(ctx, "resources/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Resources []Resource `json:"resources"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	for i := range out.Resources {
		out.Resources[i].Server = c.name
	}
	return out.Resources, nil
}

// ListResourceTemplates calls resources/templates/list.
func (c *Client) ListResourceTemplates(ctx context.Context) ([]ResourceTemplate, error) {
	raw, err := c.call(ctx, "resources/templates/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	for i := range out.ResourceTemplates {
		out.ResourceTemplates[i].Server = c.name
	}
	return out.ResourceTemplates, nil
}

// ReadResource calls resources/read.
func (c *Client) ReadResource(ctx context.Context, uri string) (string, error) {
	raw, err := c.call(ctx, "resources/read", map[string]any{"uri": uri})
	if err != nil {
		return "", err
	}
	var out struct {
		Contents []struct {
			URI      string `json:"uri"`
			MimeType string `json:"mimeType,omitempty"`
			Text     string `json:"text,omitempty"`
			Blob     string `json:"blob,omitempty"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, item := range out.Contents {
		switch {
		case item.Text != "":
			b.WriteString(item.Text)
			b.WriteByte('\n')
		case item.Blob != "":
			mime := item.MimeType
			if mime == "" {
				mime = "application/octet-stream"
			}
			fmt.Fprintf(&b, "[binary resource %s: %s, %d base64 bytes]\n", item.URI, mime, len(item.Blob))
		}
	}
	return strings.TrimSpace(b.String()), nil
}

// ListPrompts calls prompts/list.
func (c *Client) ListPrompts(ctx context.Context) ([]Prompt, error) {
	raw, err := c.call(ctx, "prompts/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Prompts []Prompt `json:"prompts"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	for i := range out.Prompts {
		out.Prompts[i].Server = c.name
	}
	return out.Prompts, nil
}

// GetPrompt calls prompts/get.
func (c *Client) GetPrompt(ctx context.Context, name string, args map[string]string) (string, error) {
	raw, err := c.call(ctx, "prompts/get", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	var out struct {
		Description string `json:"description"`
		Messages    []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	var b strings.Builder
	if strings.TrimSpace(out.Description) != "" {
		fmt.Fprintf(&b, "# %s\n", strings.TrimSpace(out.Description))
	}
	for _, m := range out.Messages {
		var txt struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(m.Content, &txt) == nil && txt.Text != "" {
			fmt.Fprintf(&b, "[%s] %s\n", m.Role, txt.Text)
		} else {
			fmt.Fprintf(&b, "[%s] %s\n", m.Role, string(m.Content))
		}
	}
	return strings.TrimSpace(b.String()), nil
}

// ListTools calls tools/list.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	for i := range out.Tools {
		out.Tools[i].Server = c.name
	}
	return out.Tools, nil
}

// CallTool calls tools/call.
func (c *Client) CallTool(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
	var args any = map[string]any{}
	if len(input) > 0 {
		_ = json.Unmarshal(input, &args)
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", true, err
	}
	var out struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MimeType string `json:"mimeType,omitempty"`
			Data     string `json:"data,omitempty"`
			Resource *struct {
				URI  string `json:"uri"`
				Text string `json:"text,omitempty"`
			} `json:"resource,omitempty"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return string(raw), false, nil
	}
	var b strings.Builder
	for _, item := range out.Content {
		switch {
		case item.Text != "":
			b.WriteString(item.Text)
			b.WriteByte('\n')
		case item.Resource != nil:
			if item.Resource.Text != "" {
				fmt.Fprintf(&b, "[resource %s]\n%s\n", item.Resource.URI, item.Resource.Text)
			} else {
				fmt.Fprintf(&b, "[resource %s]\n", item.Resource.URI)
			}
		case item.Data != "":
			fmt.Fprintf(&b, "[%s %s: %d bytes]\n", item.Type, item.MimeType, len(item.Data))
		}
	}
	return strings.TrimSpace(b.String()), out.IsError, nil
}
