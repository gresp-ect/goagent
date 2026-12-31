package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// AnthropicOptions configures the Anthropic Messages API client.
type AnthropicOptions struct {
	BaseURL        string
	APIKey         string
	Model          string
	AuthHeader     string // x-api-key | bearer
	MaxTokens      int
	Temperature    float64
	Timeout        time.Duration
	PromptCache    bool
	ThinkingEffort string // optional default effort ("low" | "medium" | "high" | "max")
	HTTPClient     *http.Client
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
	Thinking     string                 `json:"thinking,omitempty"`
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

type anthropicThinking struct {
	Type string `json:"type"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort"`
}

type anthropicRequest struct {
	Model        string                 `json:"model"`
	MaxTokens    int                    `json:"max_tokens"`
	Temperature  float64                `json:"temperature"`
	System       any                    `json:"system,omitempty"`
	Messages     []anthropicMessage     `json:"messages"`
	Tools        []anthropicTool        `json:"tools,omitempty"`
	Thinking     *anthropicThinking     `json:"thinking,omitempty"`
	OutputConfig *anthropicOutputConfig `json:"output_config,omitempty"`
	Stream       bool                   `json:"stream,omitempty"`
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
	return a.decodeResponse(out, raw, time.Since(start)), nil
}

// CompleteStream sends a streaming Anthropic Messages request (stream:true) and
// emits thinking, text, and tool-argument byte-progress deltas via onDelta.
func (a *Anthropic) CompleteStream(ctx context.Context, req Request, onDelta StreamCallback) (*Response, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	body, err := a.buildRequest(req)
	if err != nil {
		return nil, err
	}
	body.Stream = true

	url := a.endpoint()
	headers := map[string]string{
		"anthropic-version": "2023-06-01",
	}
	if strings.EqualFold(a.opt.AuthHeader, "bearer") {
		headers["Authorization"] = "Bearer " + a.opt.APIKey
	} else {
		headers["x-api-key"] = a.opt.APIKey
	}

	type streamBlock struct {
		kind      string
		id        string
		name      string
		buf       strings.Builder
		hasDelta  bool
		seedInput json.RawMessage
	}

	var (
		model       string
		stopReason  string
		inTok       int
		outTok      int
		cacheRead   int
		cacheWrite  int
		blocks      = make(map[int]*streamBlock)
		start       = time.Now()
	)

	rawJSON, usedSSE, err := DoSSE(ctx, a.client, url, headers, body, func(event, data string) error {
		trimmed := strings.TrimSpace(data)
		if trimmed == "" {
			return nil
		}
		var env struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message struct {
				Model string         `json:"model"`
				Usage anthropicUsage `json:"usage"`
			} `json:"message"`
			ContentBlock struct {
				Type     string          `json:"type"`
				ID       string          `json:"id"`
				Name     string          `json:"name"`
				Text     string          `json:"text"`
				Thinking string          `json:"thinking"`
				Input    json.RawMessage `json:"input"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage anthropicUsage `json:"usage"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
			return nil
		}
		evType := env.Type
		if evType == "" {
			evType = event
		}
		switch evType {
		case "error":
			return &APIError{
				StatusCode: http.StatusInternalServerError,
				Type:       env.Error.Type,
				Message:    env.Error.Message,
				Body:       trimmed,
			}
		case "message_start":
			if env.Message.Model != "" {
				model = env.Message.Model
			}
			inTok = env.Message.Usage.InputTokens
			cacheRead = env.Message.Usage.CacheReadInputTokens
			cacheWrite = env.Message.Usage.CacheCreationInputTokens
			if env.Message.Usage.OutputTokens > outTok {
				outTok = env.Message.Usage.OutputTokens
			}
		case "content_block_start":
			b := &streamBlock{
				kind:      env.ContentBlock.Type,
				id:        env.ContentBlock.ID,
				name:      env.ContentBlock.Name,
				seedInput: env.ContentBlock.Input,
			}
			switch b.kind {
			case "thinking":
				if env.ContentBlock.Thinking != "" {
					b.buf.WriteString(env.ContentBlock.Thinking)
					if onDelta != nil {
						onDelta(StreamEvent{Kind: StreamThinking, Text: env.ContentBlock.Thinking})
					}
				} else if env.ContentBlock.Text != "" {
					b.buf.WriteString(env.ContentBlock.Text)
					if onDelta != nil {
						onDelta(StreamEvent{Kind: StreamThinking, Text: env.ContentBlock.Text})
					}
				}
			case "text":
				if env.ContentBlock.Text != "" {
					b.buf.WriteString(env.ContentBlock.Text)
					if onDelta != nil {
						onDelta(StreamEvent{Kind: StreamText, Text: env.ContentBlock.Text})
					}
				}
			case "tool_use":
				if onDelta != nil && b.name != "" {
					onDelta(StreamEvent{Kind: StreamToolDelta, ToolName: b.name, ToolBytes: 0})
				}
			}
			blocks[env.Index] = b
		case "content_block_delta":
			b := blocks[env.Index]
			if b == nil {
				b = &streamBlock{}
				blocks[env.Index] = b
			}
			switch env.Delta.Type {
			case "thinking_delta":
				if env.Delta.Thinking != "" {
					b.kind = "thinking"
					b.buf.WriteString(env.Delta.Thinking)
					if onDelta != nil {
						onDelta(StreamEvent{Kind: StreamThinking, Text: env.Delta.Thinking})
					}
				}
			case "text_delta":
				if env.Delta.Text != "" {
					b.kind = "text"
					b.buf.WriteString(env.Delta.Text)
					if onDelta != nil {
						onDelta(StreamEvent{Kind: StreamText, Text: env.Delta.Text})
					}
				}
			case "input_json_delta":
				if env.Delta.PartialJSON != "" {
					b.hasDelta = true
					b.buf.WriteString(env.Delta.PartialJSON)
					if onDelta != nil {
						onDelta(StreamEvent{Kind: StreamToolDelta, ToolName: b.name, ToolBytes: b.buf.Len()})
					}
				}
			}
		case "message_delta":
			if env.Delta.StopReason != "" {
				stopReason = env.Delta.StopReason
			}
			if env.Usage.OutputTokens > 0 {
				outTok = env.Usage.OutputTokens
			}
			if env.Usage.InputTokens > 0 {
				inTok = env.Usage.InputTokens
			}
			if env.Usage.CacheReadInputTokens > 0 {
				cacheRead = env.Usage.CacheReadInputTokens
			}
			if env.Usage.CacheCreationInputTokens > 0 {
				cacheWrite = env.Usage.CacheCreationInputTokens
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !usedSSE {
		var out anthropicResponse
		if err := json.Unmarshal(rawJSON, &out); err != nil {
			return nil, fmt.Errorf("decode response: %w (body: %s)", err, truncate(string(rawJSON), 500))
		}
		return a.decodeResponse(out, rawJSON, time.Since(start)), nil
	}

	indices := make([]int, 0, len(blocks))
	for idx := range blocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	resp := &Response{
		StopReason: stopReason,
		Model:      model,
		Latency:    time.Since(start),
		Usage: Usage{
			InputTokens:      inTok + cacheRead + cacheWrite,
			OutputTokens:     outTok,
			CacheReadTokens:  cacheRead,
			CacheWriteTokens: cacheWrite,
		},
	}
	var textParts, thinkParts []string
	for _, idx := range indices {
		b := blocks[idx]
		switch b.kind {
		case "thinking":
			if s := b.buf.String(); s != "" {
				thinkParts = append(thinkParts, s)
			}
		case "text":
			if s := b.buf.String(); s != "" {
				textParts = append(textParts, s)
			}
		case "tool_use":
			var rawInput json.RawMessage
			if b.hasDelta {
				rawInput = json.RawMessage(b.buf.String())
			} else {
				rawInput = b.seedInput
			}
			input := NormalizeToolInput(rawInput)
			if !json.Valid(input) {
				input = json.RawMessage(`{}`)
			}
			id := b.id
			if id == "" {
				id = NewCallID()
			}
			resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: id, Name: b.name, Input: input})
		}
	}
	resp.Content = strings.Join(textParts, "\n")
	resp.Thinking = strings.Join(thinkParts, "\n")
	return resp, nil
}

func (a *Anthropic) decodeResponse(out anthropicResponse, raw []byte, latency time.Duration) *Response {
	resp := &Response{
		StopReason: out.StopReason,
		Model:      out.Model,
		Latency:    latency,
		Raw:        raw,
		Usage: Usage{
			InputTokens:      out.Usage.InputTokens + out.Usage.CacheReadInputTokens + out.Usage.CacheCreationInputTokens,
			OutputTokens:     out.Usage.OutputTokens,
			CacheReadTokens:  out.Usage.CacheReadInputTokens,
			CacheWriteTokens: out.Usage.CacheCreationInputTokens,
		},
	}
	var text, thinking []string
	for _, block := range out.Content {
		switch block.Type {
		case "thinking":
			if block.Thinking != "" {
				thinking = append(thinking, block.Thinking)
			} else if block.Text != "" {
				thinking = append(thinking, block.Text)
			}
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
	resp.Thinking = strings.Join(thinking, "\n")
	return resp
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
	mode := strings.ToLower(strings.TrimSpace(req.ThinkingMode))
	if mode == "disabled" || mode == "enabled" {
		out.Thinking = &anthropicThinking{Type: mode}
	}
	effort := strings.ToLower(strings.TrimSpace(req.ThinkingEffort))
	if effort == "" {
		effort = strings.ToLower(strings.TrimSpace(a.opt.ThinkingEffort))
	}
	if effort != "" && mode != "disabled" && isDeepSeekEndpoint(a.opt.BaseURL, a.opt.Model) {
		out.OutputConfig = &anthropicOutputConfig{Effort: effort}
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
		if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == am.Role {
			out.Messages[n-1].Content = mergeAnthropicContent(out.Messages[n-1].Content, am.Content)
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
	if cache && len(out.Messages) > 0 {
		applyMessageCacheBreakpoints(out.Messages)
	}
	return out, nil
}

// applyMessageCacheBreakpoints marks the last cacheable block of the two most
// recent user messages so Anthropic prefix caching hits across tool loops
// (4 total breakpoints: system prefix, tools, and 2 user boundaries).
func applyMessageCacheBreakpoints(msgs []anthropicMessage) {
	marked := 0
	for i := len(msgs) - 1; i >= 0 && marked < 2; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		switch v := msgs[i].Content.(type) {
		case string:
			if strings.TrimSpace(v) == "" {
				continue
			}
			msgs[i].Content = []anthropicBlock{{
				Type:         "text",
				Text:         v,
				CacheControl: &anthropicCacheControl{Type: "ephemeral"},
			}}
			marked++
		case []anthropicBlock:
			for j := len(v) - 1; j >= 0; j-- {
				if v[j].Type == "text" && strings.TrimSpace(v[j].Text) == "" {
					continue
				}
				if v[j].Type == "text" || v[j].Type == "tool_result" || v[j].Type == "tool_use" {
					v[j].CacheControl = &anthropicCacheControl{Type: "ephemeral"}
					marked++
					break
				}
			}
		}
	}
}

func toAnthropicBlocks(c any) []anthropicBlock {
	switch v := c.(type) {
	case nil:
		return nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return []anthropicBlock{{Type: "text", Text: v}}
	case []anthropicBlock:
		return append([]anthropicBlock(nil), v...)
	default:
		return nil
	}
}

func mergeAnthropicContent(a, b any) any {
	ba := toAnthropicBlocks(a)
	bb := toAnthropicBlocks(b)
	merged := make([]anthropicBlock, 0, len(ba)+len(bb))
	merged = append(merged, ba...)
	merged = append(merged, bb...)
	return merged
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
		for _, tr := range m.ToolResults {
			blocks = append(blocks, anthropicBlock{
				Type:      "tool_result",
				ToolUseID: tr.ToolCallID,
				Content:   tr.Content,
				IsError:   tr.IsError,
			})
		}
		if strings.TrimSpace(m.Content) != "" {
			blocks = append(blocks, anthropicBlock{Type: "text", Text: m.Content})
		}
		return &anthropicMessage{Role: "user", Content: blocks}, nil
	default:
		return nil, fmt.Errorf("anthropic: unsupported role %q", m.Role)
	}
}

func isDeepSeekEndpoint(baseURL, model string) bool {
	b := strings.ToLower(strings.TrimSpace(baseURL))
	m := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(b, "deepseek") || strings.Contains(m, "deepseek")
}
