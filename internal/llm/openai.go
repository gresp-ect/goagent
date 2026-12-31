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

// OpenAIOptions configures an OpenAI-compatible chat completions client.
type OpenAIOptions struct {
	BaseURL        string
	APIKey         string
	Model          string
	AuthHeader     string // bearer (default) or api-key
	MaxTokens      int
	Temperature    float64
	Timeout        time.Duration
	ThinkingEffort string // optional default reasoning_effort ("low" | "medium" | "high" | "max")
	HTTPClient     *http.Client
}

// OpenAI implements Provider against /chat/completions.
type OpenAI struct {
	opt    OpenAIOptions
	client *http.Client
}

// NewOpenAI creates an OpenAI-compatible provider.
func NewOpenAI(opt OpenAIOptions) (*OpenAI, error) {
	if opt.APIKey == "" {
		return nil, errors.New("openai: empty API key (set the configured api_key_env variable)")
	}
	if opt.Model == "" {
		return nil, errors.New("openai: model is required")
	}
	if opt.BaseURL == "" {
		opt.BaseURL = "https://api.openai.com/v1"
	}
	opt.BaseURL = strings.TrimRight(opt.BaseURL, "/")
	if strings.HasSuffix(opt.BaseURL, "/chat/completions") {
		// Caller passed a full endpoint; strip it back to a base.
		opt.BaseURL = strings.TrimSuffix(opt.BaseURL, "/chat/completions")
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
	return &OpenAI{opt: opt, client: client}, nil
}

func (o *OpenAI) Name() string { return "openai:" + o.opt.Model }

type openAIFunction struct {
	Name        string          `json:"name"`
	Arguments   string          `json:"arguments"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type openAIToolCall struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    any              `json:"content,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type openAIThinking struct {
	Type string `json:"type"`
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIRequest struct {
	Model           string               `json:"model"`
	Messages        []openAIMessage      `json:"messages"`
	Tools           []openAITool         `json:"tools,omitempty"`
	MaxTokens       int                  `json:"max_tokens,omitempty"`
	Temperature     float64              `json:"temperature"`
	Thinking        *openAIThinking      `json:"thinking,omitempty"`
	ReasoningEffort string               `json:"reasoning_effort,omitempty"`
	Stream          bool                 `json:"stream,omitempty"`
	StreamOptions   *openAIStreamOptions `json:"stream_options,omitempty"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type openAIResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content          *string          `json:"content"`
			ReasoningContent *string          `json:"reasoning_content"`
			Reasoning        *string          `json:"reasoning"`
			ToolCalls        []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

func (o *OpenAI) Complete(ctx context.Context, req Request) (*Response, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	body := o.buildRequest(req)
	headers := map[string]string{}
	if strings.EqualFold(o.opt.AuthHeader, "api-key") {
		headers["api-key"] = o.opt.APIKey
	} else {
		headers["Authorization"] = "Bearer " + o.opt.APIKey
	}
	start := time.Now()
	var out openAIResponse
	raw, err := DoJSON(ctx, o.client, http.MethodPost, o.opt.BaseURL+"/chat/completions", headers, body, &out)
	if err != nil {
		return nil, err
	}
	return decodeOpenAIResponse(out, raw, time.Since(start))
}

func decodeOpenAIResponse(out openAIResponse, raw []byte, latency time.Duration) (*Response, error) {
	if len(out.Choices) == 0 {
		return nil, errors.New("openai: response contained no choices")
	}
	choice := out.Choices[0]
	resp := &Response{
		StopReason: choice.FinishReason,
		Model:      out.Model,
		Latency:    latency,
		Raw:        raw,
		Usage: Usage{
			InputTokens:     out.Usage.PromptTokens,
			OutputTokens:    out.Usage.CompletionTokens,
			CacheReadTokens: out.Usage.PromptTokensDetails.CachedTokens,
		},
	}
	if choice.Message.Content != nil {
		resp.Content = *choice.Message.Content
	}
	if choice.Message.ReasoningContent != nil {
		resp.Thinking = *choice.Message.ReasoningContent
	} else if choice.Message.Reasoning != nil {
		resp.Thinking = *choice.Message.Reasoning
	}
	for _, tc := range choice.Message.ToolCalls {
		id := tc.ID
		if id == "" {
			id = NewCallID()
		}
		input := json.RawMessage(tc.Function.Arguments)
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		if !json.Valid(input) {
			// Preserve invalid text so the tool layer can report a repair hint.
			input = json.RawMessage(fmt.Sprintf(`{"_invalid_json":%q}`, tc.Function.Arguments))
		}
		resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: id, Name: tc.Function.Name, Input: input})
	}
	return resp, nil
}

// CompleteStream sends a streaming OpenAI-compatible chat completions request
// and emits reasoning, text, and tool-argument byte-progress deltas via onDelta.
func (o *OpenAI) CompleteStream(ctx context.Context, req Request, onDelta StreamCallback) (*Response, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	body := o.buildRequest(req)
	body.Stream = true
	body.StreamOptions = &openAIStreamOptions{IncludeUsage: true}

	headers := map[string]string{}
	if strings.EqualFold(o.opt.AuthHeader, "api-key") {
		headers["api-key"] = o.opt.APIKey
	} else {
		headers["Authorization"] = "Bearer " + o.opt.APIKey
	}

	type streamCall struct {
		id   string
		name string
		args strings.Builder
	}

	var (
		model        string
		finishReason string
		contentBuf   strings.Builder
		thinkBuf     strings.Builder
		calls        = make(map[int]*streamCall)
		usage        Usage
		start        = time.Now()
	)

	rawJSON, usedSSE, err := DoSSE(ctx, o.client, o.opt.BaseURL+"/chat/completions", headers, body, func(_, data string) error {
		trimmed := strings.TrimSpace(data)
		if trimmed == "" || trimmed == "[DONE]" {
			return nil
		}
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CompletionTokens    int `json:"completion_tokens"`
				PromptTokensDetails struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
			return nil
		}
		if chunk.Error != nil {
			return &APIError{
				StatusCode: http.StatusInternalServerError,
				Type:       chunk.Error.Type,
				Message:    chunk.Error.Message,
				Body:       trimmed,
			}
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			usage = Usage{
				InputTokens:     chunk.Usage.PromptTokens,
				OutputTokens:    chunk.Usage.CompletionTokens,
				CacheReadTokens: chunk.Usage.PromptTokensDetails.CachedTokens,
			}
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		ch := chunk.Choices[0]
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			finishReason = *ch.FinishReason
		}
		thinkDelta := ch.Delta.ReasoningContent
		if thinkDelta == "" {
			thinkDelta = ch.Delta.Reasoning
		}
		if thinkDelta != "" {
			thinkBuf.WriteString(thinkDelta)
			if onDelta != nil {
				onDelta(StreamEvent{Kind: StreamThinking, Text: thinkDelta})
			}
		}
		if ch.Delta.Content != "" {
			contentBuf.WriteString(ch.Delta.Content)
			if onDelta != nil {
				onDelta(StreamEvent{Kind: StreamText, Text: ch.Delta.Content})
			}
		}
		for _, tc := range ch.Delta.ToolCalls {
			sc := calls[tc.Index]
			if sc == nil {
				sc = &streamCall{}
				calls[tc.Index] = sc
			}
			if tc.ID != "" {
				sc.id = tc.ID
			}
			if tc.Function.Name != "" {
				sc.name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				sc.args.WriteString(tc.Function.Arguments)
			}
			if onDelta != nil {
				onDelta(StreamEvent{Kind: StreamToolDelta, ToolName: sc.name, ToolBytes: sc.args.Len()})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !usedSSE {
		var out openAIResponse
		if err := json.Unmarshal(rawJSON, &out); err != nil {
			return nil, fmt.Errorf("decode response: %w (body: %s)", err, truncate(string(rawJSON), 500))
		}
		return decodeOpenAIResponse(out, rawJSON, time.Since(start))
	}

	indices := make([]int, 0, len(calls))
	for idx := range calls {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	resp := &Response{
		Content:    contentBuf.String(),
		Thinking:   thinkBuf.String(),
		StopReason: finishReason,
		Model:      model,
		Latency:    time.Since(start),
		Usage:      usage,
	}
	for _, idx := range indices {
		sc := calls[idx]
		id := sc.id
		if id == "" {
			id = NewCallID()
		}
		rawArgs := sc.args.String()
		input := json.RawMessage(rawArgs)
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		if !json.Valid(input) {
			input = json.RawMessage(fmt.Sprintf(`{"_invalid_json":%q}`, rawArgs))
		}
		resp.ToolCalls = append(resp.ToolCalls, ToolCall{ID: id, Name: sc.name, Input: input})
	}
	return resp, nil
}

func (o *OpenAI) buildRequest(req Request) *openAIRequest {
	out := &openAIRequest{
		Model:       o.opt.Model,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = o.opt.MaxTokens
	}
	mode := strings.ToLower(strings.TrimSpace(req.ThinkingMode))
	if isDeepSeekEndpoint(o.opt.BaseURL, o.opt.Model) && (mode == "disabled" || mode == "enabled") {
		out.Thinking = &openAIThinking{Type: mode}
	}
	effort := strings.ToLower(strings.TrimSpace(req.ThinkingEffort))
	if effort == "" {
		effort = strings.ToLower(strings.TrimSpace(o.opt.ThinkingEffort))
	}
	if effort != "" && mode != "disabled" && isDeepSeekEndpoint(o.opt.BaseURL, o.opt.Model) {
		out.ReasoningEffort = effort
	}
	if req.SystemPrefix != "" || req.System != "" {
		out.Messages = append(out.Messages, openAIMessage{
			Role:    "system",
			Content: strings.TrimSpace(req.SystemPrefix + "\n\n" + req.System),
		})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case RoleAssistant:
			msg := openAIMessage{Role: "assistant", Content: m.Content}
			if strings.TrimSpace(m.Content) == "" {
				msg.Content = nil
			}
			for _, tc := range m.ToolCalls {
				args := string(tc.Input)
				if !json.Valid(tc.Input) {
					args = "{}"
				}
				msg.ToolCalls = append(msg.ToolCalls, openAIToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: openAIFunction{
						Name:      tc.Name,
						Arguments: args,
					},
				})
			}
			if msg.Content == nil && len(msg.ToolCalls) == 0 {
				continue
			}
			out.Messages = append(out.Messages, msg)
		case RoleUser:
			for _, tr := range m.ToolResults {
				out.Messages = append(out.Messages, openAIMessage{
					Role:       "tool",
					ToolCallID: tr.ToolCallID,
					Content:    tr.Content,
				})
			}
			if strings.TrimSpace(m.Content) != "" {
				out.Messages = append(out.Messages, openAIMessage{Role: "user", Content: m.Content})
			}
		}
	}
	for _, t := range req.Tools {
		var ot openAITool
		ot.Type = "function"
		ot.Function.Name = t.Name
		ot.Function.Description = t.Description
		ot.Function.Parameters = t.InputSchema
		if len(ot.Function.Parameters) == 0 {
			ot.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, ot)
	}
	return out
}
