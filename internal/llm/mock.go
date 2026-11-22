package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// MockToolCall describes a scripted tool invocation.
type MockToolCall struct {
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// MockTurn is one scripted assistant response.
type MockTurn struct {
	Text       string         `json:"text,omitempty"`
	ToolCalls  []MockToolCall `json:"tool_calls,omitempty"`
	StopReason string         `json:"stop_reason,omitempty"`
}

// ScriptedMock replays a fixed list of turns. It is used for offline demos
// and for smoke-testing the runtime without network access.
type ScriptedMock struct {
	Model string
	Turns []MockTurn

	mu   sync.Mutex
	next int
}

// LoadMockScript reads a JSON array of MockTurn values.
func LoadMockScript(path string) ([]MockTurn, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var turns []MockTurn
	if err := json.Unmarshal(data, &turns); err != nil {
		return nil, fmt.Errorf("parse mock script %s: %w", path, err)
	}
	return turns, nil
}

// Complete replays the next scripted turn.
func (m *ScriptedMock) Name() string { return "mock:" + m.ModelOrDefault() }

func (m *ScriptedMock) ModelOrDefault() string {
	if m.Model == "" {
		return "scripted"
	}
	return m.Model
}

func (m *ScriptedMock) Complete(ctx context.Context, req Request) (*Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	var turn MockTurn
	if m.next < len(m.Turns) {
		turn = m.Turns[m.next]
		m.next++
	} else {
		turn = MockTurn{Text: "No further scripted actions. Call submit when the task is complete.", StopReason: "end_turn"}
	}
	m.mu.Unlock()

	resp := &Response{
		Content:    turn.Text,
		StopReason: turn.StopReason,
		Model:      m.ModelOrDefault(),
		Latency:    time.Millisecond,
	}
	if resp.StopReason == "" {
		if len(turn.ToolCalls) > 0 {
			resp.StopReason = "tool_use"
		} else {
			resp.StopReason = "end_turn"
		}
	}
	for _, tc := range turn.ToolCalls {
		input := tc.Input
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		resp.ToolCalls = append(resp.ToolCalls, ToolCall{
			ID:    NewCallID(),
			Name:  tc.Name,
			Input: NormalizeToolInput(input),
		})
	}
	resp.Usage = Usage{
		InputTokens:  EstimateRequest(req),
		OutputTokens: EstimateResponse(resp),
	}
	return resp, nil
}

// HandlerProvider adapts a function into a Provider. It is used by the
// offline policy simulation in the benchmark package.
type HandlerProvider struct {
	ModelName string
	Handler   func(ctx context.Context, req Request) (*Response, error)
}

func (h *HandlerProvider) Name() string { return "handler:" + h.ModelName }

func (h *HandlerProvider) Complete(ctx context.Context, req Request) (*Response, error) {
	start := time.Now()
	resp, err := h.Handler(ctx, req)
	if resp != nil {
		resp.Latency = time.Since(start)
		if resp.Model == "" {
			resp.Model = h.ModelName
		}
		if resp.Usage.InputTokens == 0 {
			resp.Usage.InputTokens = EstimateRequest(req)
		}
		if resp.Usage.OutputTokens == 0 {
			resp.Usage.OutputTokens = EstimateResponse(resp)
		}
	}
	return resp, err
}

// TextResponse is a small helper for mock handlers.
func TextResponse(text, stopReason string) *Response {
	if stopReason == "" {
		stopReason = "end_turn"
	}
	return &Response{Content: text, StopReason: stopReason}
}

// ToolResponse is a small helper for mock handlers.
func ToolResponse(text string, calls ...ToolCall) *Response {
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = NewCallID()
		}
		calls[i].Input = NormalizeToolInput(calls[i].Input)
	}
	return &Response{Content: strings.TrimSpace(text), ToolCalls: calls, StopReason: "tool_use"}
}

// MakeCall builds a ToolCall from a name and a compact JSON string.
func MakeCall(name, inputJSON string) ToolCall {
	if strings.TrimSpace(inputJSON) == "" {
		inputJSON = "{}"
	}
	return ToolCall{ID: NewCallID(), Name: name, Input: json.RawMessage(inputJSON)}
}
