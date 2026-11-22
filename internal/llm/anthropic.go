package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// AnthropicOptions configures the Anthropic Messages API client.
type AnthropicOptions struct {
	BaseURL     string
	APIKey      string
	Model       string
	AuthHeader  string // x-api-key | bearer
	MaxTokens   int
	Temperature float64
	Timeout     time.Duration
	PromptCache bool
	HTTPClient  *http.Client
}

// Anthropic implements Provider against the Messages API.
type Anthropic struct {
	opt    AnthropicOptions
	client *http.Client
}

// NewAnthropic creates an Anthropic provider.
func NewAnthropic(opt AnthropicOptions) (*Anthropic, error) {
	if opt.APIKey == "" {
		return nil, errors.New("anthropic: empty API key (set the configured api_key_env variable)")
	}
	if opt.Model == "" {
		return nil, errors.New("anthropic: model is required")
	}
	if opt.BaseURL == "" {
		opt.BaseURL = "https://api.anthropic.com"
	}
	opt.BaseURL = strings.TrimRight(opt.BaseURL, "/")
	if opt.AuthHeader == "" {
		opt.AuthHeader = "x-api-key"
	}
	if opt.MaxTokens <= 0 {
		opt.MaxTokens = 4096
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 180 * time.Second
	}
	client := opt.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: opt.Timeout}
	}
	return &Anthropic{opt: opt, client: client}, nil
}

func (a *Anthropic) Name() string { return "anthropic:" + a.opt.Model }

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text,omitempty"`
	ID           string                 `json:"id,omitempty"`
	Name         string                 `json:"name,omitempty"`
	Input        json.RawMessage        `json:"input,omitempty"`
	ToolUseID    string                 `json:"tool_use_id,omitempty"`
	Content      any                    `json:"content,omitempty"`
	IsError      bool                   `json:"is_error,omitempty"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description"`
	InputSchema  json.RawMessage        `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicRequest struct {
	Model       string             `json:"model"`
	MaxTokens   int                `json:"max_tokens"`
	Temperature float64            `json:"temperature"`
	System      any                `json:"system,omitempty"`
	Messages    []anthropicMessage `json:"messages"`
	Tools       []anthropicTool    `json:"tools,omitempty"`
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

type anthropicResponse struct {
	Model      string           `json:"model"`
	Content    []anthropicBlock `json:"content"`
	StopReason string           `json:"stop_reason"`
	Usage      anthropicUsage   `json:"usage"`
}

func (a *Anthropic) Complete(ctx context.Context, req Request) (*Response, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	body, err := a.buildRequest(req)
	if err != nil {
		return nil, err
	}
	url := a.endpoint()
	headers := map[string]string{
		"anthropic-version": "2023-06-01",
	}
	if strings.EqualFold(a.opt.AuthHeader, "bearer") {
		headers["Authorization"] = "Bearer " + a.opt.APIKey
	} else {
		headers["x-api-key"] = a.opt.APIKey
	}
	start := time.Now()
	var out anthropicResponse
	raw, err := DoJSON(ctx, a.client, http.MethodPost, url, headers, body, &out)
	if err != nil {
		return nil, err
	}
	resp := &Response{
		StopReason: out.StopReason,
		Model:      out.Model,
		Latency:    time.Since(start),
		Raw:        raw,
		Usage: Usage{
			// Canonical input tokens are the full prompt: uncached input plus
			// cache writes and reads. Cache-specific counts are kept for cost
			// analysis and reporting.
			InputTokens:      out.Usage.InputTokens + out.Usage.CacheReadInputTokens + out.Usage.CacheCreationInputTokens,
			OutputTokens:     out.Usage.OutputTokens,
			CacheReadTokens:  out.Usage.CacheReadInputTokens,
			CacheWriteTokens: out.Usage.CacheCreationInputTokens,
		},
	}
	var text []string
	for _, block := range out.Content {
		switch block.Type {
		case "text":
			text = append(text, block.Text)
		case "tool_use":
			input := NormalizeToolInput(block.Input)
			if !json.Valid(input) {
				input = json.RawMessage(`{}`)
			}
			id := block.ID
			if id == "" {
				id = NewCallID()
			}
			resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: id, Name: block.Name, Input: input})
		}
	}
	resp.Content = strings.Join(text, "\n")
	return resp, nil
}

func (a *Anthropic) endpoint() string {
	base := a.opt.BaseURL
	if strings.HasSuffix(base, "/messages") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/messages"
	}
	return base + "/v1/messages"
}

func (a *Anthropic) buildRequest(req Request) (*anthropicRequest, error) {
	out := &anthropicRequest{
		Model:       a.opt.Model,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = a.opt.MaxTokens
	}
	cache := req.PromptCache
	if req.SystemPrefix != "" || req.System != "" {
		if cache {
			var blocks []anthropicBlock
			if req.SystemPrefix != "" {
				blocks = append(blocks, anthropicBlock{
					Type:         "text",
					Text:         req.SystemPrefix,
					CacheControl: &anthropicCacheControl{Type: "ephemeral"},
				})
			}
			if req.System != "" {
				block := anthropicBlock{Type: "text", Text: req.System}
				if req.SystemPrefix == "" {
					block.CacheControl = &anthropicCacheControl{Type: "ephemeral"}
				}
				blocks = append(blocks, block)
			}
			out.System = blocks
		} else {
			out.System = strings.TrimSpace(req.SystemPrefix + "\n\n" + req.System)
		}
	}
	for _, m := range req.Messages {
		am, err := toAnthropicMessage(m)
		if err != nil {
			return nil, err
		}
		if am == nil {
			continue
		}
		out.Messages = append(out.Messages, *am)
	}
	if len(out.Messages) == 0 {
		return nil, errors.New("anthropic: no non-empty messages")
	}
	// Anthropic requires the first message to be from the user.
	if out.Messages[0].Role != "user" {
		out.Messages = append([]anthropicMessage{{Role: "user", Content: "Begin."}}, out.Messages...)
	}
	for _, t := range req.Tools {
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, anthropicTool{Name: t.Name, Description: t.Description, InputSchema: schema})
	}
	if cache && len(out.Tools) > 0 {
		out.Tools[len(out.Tools)-1].CacheControl = &anthropicCacheControl{Type: "ephemeral"}
	}
	return out, nil
}

func toAnthropicMessage(m Message) (*anthropicMessage, error) {
	switch m.Role {
	case RoleAssistant:
		var blocks []anthropicBlock
		if strings.TrimSpace(m.Content) != "" {
			blocks = append(blocks, anthropicBlock{Type: "text", Text: m.Content})
		}
		for _, tc := range m.ToolCalls {
			input := NormalizeToolInput(tc.Input)
			if !json.Valid(input) {
				input = json.RawMessage(`{}`)
			}
			id := tc.ID
			if id == "" {
				id = NewCallID()
			}
			blocks = append(blocks, anthropicBlock{Type: "tool_use", ID: id, Name: tc.Name, Input: input})
		}
		if len(blocks) == 0 {
			return nil, nil
		}
		return &anthropicMessage{Role: "assistant", Content: blocks}, nil
	case RoleUser:
		if len(m.ToolResults) == 0 {
			if strings.TrimSpace(m.Content) == "" {
				return nil, nil
			}
			return &anthropicMessage{Role: "user", Content: m.Content}, nil
		}
		var blocks []anthropicBlock
		if strings.TrimSpace(m.Content) != "" {
			blocks = append(blocks, anthropicBlock{Type: "text", Text: m.Content})
		}
		for _, tr := range m.ToolResults {
			blocks = append(blocks, anthropicBlock{
				Type:      "tool_result",
				ToolUseID: tr.ToolCallID,
				Content:   tr.Content,
				IsError:   tr.IsError,
			})
		}
		return &anthropicMessage{Role: "user", Content: blocks}, nil
	default:
		return nil, fmt.Errorf("anthropic: unsupported role %q", m.Role)
	}
}
