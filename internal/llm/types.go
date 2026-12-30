// Package llm defines a provider-agnostic chat/tool-calling interface.
//
// The agent runtime depends only on Provider. Anthropic's Messages API and
// OpenAI-compatible chat completions are implemented, plus a scripted mock
// provider used for offline tests and demos.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Role identifies the author of a message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolSpec is a JSON-schema-described callable tool.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ToolCall is a model request to invoke a tool.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ImagePart attaches a base64-encoded image (such as a rendered browser
// screenshot) to a ToolResult for vision-capable providers.
type ImagePart struct {
	MediaType string `json:"media_type"`
	Data      string `json:"data,omitempty"`
	Path      string `json:"path,omitempty"`
}

// ToolResult is the observation returned to the model for a ToolCall.
type ToolResult struct {
	ToolCallID string      `json:"tool_call_id"`
	Name       string      `json:"name,omitempty"`
	Content    string      `json:"content"`
	Images     []ImagePart `json:"images,omitempty"`
	IsError    bool        `json:"is_error,omitempty"`
}

// Message is one conversation turn. Assistant messages may carry tool calls;
// user messages may carry tool results (rendered as tool_result blocks for
// Anthropic, or separate role=tool messages for OpenAI).
type Message struct {
	Role        Role         `json:"role"`
	Content     string       `json:"content,omitempty"`
	Thinking    string       `json:"thinking,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolResults []ToolResult `json:"tool_results,omitempty"`
}

// Request is a provider-neutral completion request.
type Request struct {
	// SystemPrefix is the stable part of the system prompt. Providers may
	// cache it (Anthropic cache_control) and concatenate it before System.
	SystemPrefix string
	// System is the volatile part of the system prompt (session knowledge).
	System         string
	Messages       []Message
	Tools          []ToolSpec
	MaxTokens      int
	Temperature    float64
	PromptCache    bool
	ThinkingMode   string // "" (provider default) | "enabled" | "disabled"
	ThinkingEffort string // "" (provider default) | "low" | "medium" | "high" | "max"
}

// Usage reports token consumption. InputTokens is the full prompt size
// (including cache reads/writes when the provider reports them separately).
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// Add accumulates another usage record.
func (u *Usage) Add(o Usage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
}

// Total is input + output tokens.
func (u Usage) Total() int { return u.InputTokens + u.OutputTokens }

// Response is a provider-neutral completion.
type Response struct {
	Content    string
	Thinking   string
	ToolCalls  []ToolCall
	StopReason string
	Usage      Usage
	Latency    time.Duration
	Model      string
	Raw        json.RawMessage
}

// Provider is the sole dependency of the agent runtime on an LLM.
type Provider interface {
	Name() string
	Complete(ctx context.Context, req Request) (*Response, error)
}

// EstimateTokens is a fast, provider-independent token estimate.
// ASCII text uses ~4 bytes/token while multi-byte UTF-8 (e.g. CJK) uses
// ~2 bytes/token so mixed code and natural-language prompts stay calibrated.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	asciiBytes := 0
	nonASCIIBytes := 0
	for i := 0; i < len(s); i++ {
		if s[i] < 0x80 {
			asciiBytes++
		} else {
			nonASCIIBytes++
		}
	}
	n := (asciiBytes+3)/4 + (nonASCIIBytes+1)/2
	if n < 1 {
		n = 1
	}
	return n
}

// EstimatedImageTokens is the conservative per-image token estimate used
// alongside auto-resized (<=1568px long edge) attachments.
const EstimatedImageTokens = 1400

// EstimateRequest estimates the prompt size of a request.
func EstimateRequest(req Request) int {
	total := EstimateTokens(req.System) + EstimateTokens(req.SystemPrefix)
	for _, m := range req.Messages {
		total += EstimateTokens(m.Content) + 4
		for _, tc := range m.ToolCalls {
			total += EstimateTokens(tc.Name) + EstimateTokens(string(tc.Input)) + 8
		}
		for _, tr := range m.ToolResults {
			total += EstimateTokens(tr.Content) + 8 + len(tr.Images)*EstimatedImageTokens
		}
	}
	for _, t := range req.Tools {
		total += EstimateTokens(t.Name) + EstimateTokens(t.Description) + EstimateTokens(string(t.InputSchema)) + 8
	}
	return total
}

// EstimateResponse estimates completion tokens.
func EstimateResponse(resp *Response) int {
	if resp == nil {
		return 0
	}
	n := EstimateTokens(resp.Content) + EstimateTokens(resp.Thinking)
	for _, tc := range resp.ToolCalls {
		n += EstimateTokens(tc.Name) + EstimateTokens(string(tc.Input)) + 8
	}
	return n
}

// MessageText flattens a message for logging.
func MessageText(m Message) string {
	var b strings.Builder
	b.WriteString(m.Content)
	for _, tr := range m.ToolResults {
		b.WriteString("\n[tool_result " + tr.ToolCallID + "] " + tr.Content)
	}
	return b.String()
}

// Validate checks a request for structural problems before sending it.
func (r Request) Validate() error {
	if len(r.Messages) == 0 {
		return fmt.Errorf("request has no messages")
	}
	for i, m := range r.Messages {
		if m.Role == RoleSystem {
			return fmt.Errorf("message %d: system messages must use Request.System", i)
		}
		if m.Role == RoleTool {
			return fmt.Errorf("message %d: use RoleUser with ToolResults", i)
		}
	}
	return nil
}
