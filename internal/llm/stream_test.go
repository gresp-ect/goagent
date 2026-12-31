package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAnthropicCompleteStreamAndFallback(t *testing.T) {
	var sawStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawStream, _ = body["stream"].(bool)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"model":"deepseek-flash","usage":{"input_tokens":100,"cache_read_input_tokens":40,"output_tokens":0}}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan "}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"first"}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Writing file"}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_1","name":"write_file","input":{}}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"a.go\","}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"content\":\"ok\"}"}}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":25}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
			"",
		}, "\n"))
	}))
	defer srv.Close()

	ac, err := NewAnthropic(AnthropicOptions{BaseURL: srv.URL, APIKey: "k", Model: "deepseek-flash"})
	if err != nil {
		t.Fatal(err)
	}
	var thinks, texts []string
	var maxToolBytes int
	var toolName string
	resp, err := ac.CompleteStream(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(ev StreamEvent) {
		switch ev.Kind {
		case StreamThinking:
			thinks = append(thinks, ev.Text)
		case StreamText:
			texts = append(texts, ev.Text)
		case StreamToolDelta:
			toolName = ev.ToolName
			if ev.ToolBytes > maxToolBytes {
				maxToolBytes = ev.ToolBytes
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sawStream {
		t.Fatal("expected stream:true in anthropic request")
	}
	if resp.Thinking != "plan first" || strings.Join(thinks, "") != "plan first" {
		t.Fatalf("unexpected thinking: resp=%q deltas=%v", resp.Thinking, thinks)
	}
	if resp.Content != "Writing file" || strings.Join(texts, "") != "Writing file" {
		t.Fatalf("unexpected text: resp=%q deltas=%v", resp.Content, texts)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "write_file" || resp.ToolCalls[0].ID != "call_1" {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if !strings.Contains(string(resp.ToolCalls[0].Input), `"a.go"`) || toolName != "write_file" || maxToolBytes == 0 {
		t.Fatalf("unexpected tool delta/input: name=%q maxBytes=%d input=%s", toolName, maxToolBytes, string(resp.ToolCalls[0].Input))
	}
	if resp.Usage.InputTokens != 140 || resp.Usage.CacheReadTokens != 40 || resp.Usage.OutputTokens != 25 || resp.StopReason != "tool_use" {
		t.Fatalf("unexpected usage/stop: usage=%+v stop=%q", resp.Usage, resp.StopReason)
	}

	// Non-SSE JSON fallback.
	jsonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"deepseek-flash","content":[{"type":"text","text":"fallback"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	defer jsonSrv.Close()
	acFB, _ := NewAnthropic(AnthropicOptions{BaseURL: jsonSrv.URL, APIKey: "k", Model: "deepseek-flash"})
	fbResp, err := acFB.CompleteStream(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(StreamEvent) {})
	if err != nil || fbResp.Content != "fallback" {
		t.Fatalf("expected non-SSE JSON fallback, got resp=%+v err=%v", fbResp, err)
	}
}

func TestOpenAICompleteStream(t *testing.T) {
	var sawStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawStream, _ = body["stream"].(bool)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, strings.Join([]string{
			`data: {"model":"gpt-4o","choices":[{"delta":{"reasoning_content":"think "}}]}`,
			"",
			`data: {"model":"gpt-4o","choices":[{"delta":{"content":"hello "}}]}`,
			"",
			`data: {"model":"gpt-4o","choices":[{"delta":{"content":"world","tool_calls":[{"index":0,"id":"tc1","function":{"name":"edit_file","arguments":"{\"path\":"}}]}}]}`,
			"",
			`data: {"model":"gpt-4o","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x.go\"}"}}]},"finish_reason":"tool_calls"}]}`,
			"",
			`data: {"model":"gpt-4o","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":12,"prompt_tokens_details":{"cached_tokens":10}}}`,
			"",
			`data: [DONE]`,
			"",
			"",
		}, "\n"))
	}))
	defer srv.Close()

	oc, err := NewOpenAI(OpenAIOptions{BaseURL: srv.URL + "/v1", APIKey: "k", Model: "gpt-4o"})
	if err != nil {
		t.Fatal(err)
	}
	var toolBytes int
	resp, err := oc.CompleteStream(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(ev StreamEvent) {
		if ev.Kind == StreamToolDelta && ev.ToolBytes > toolBytes {
			toolBytes = ev.ToolBytes
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sawStream || resp.Thinking != "think " || resp.Content != "hello world" || resp.StopReason != "tool_calls" {
		t.Fatalf("unexpected openai stream response: sawStream=%t resp=%+v", sawStream, resp)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "edit_file" || toolBytes == 0 {
		t.Fatalf("unexpected openai tool call: %+v toolBytes=%d", resp.ToolCalls, toolBytes)
	}
	if resp.Usage.InputTokens != 30 || resp.Usage.OutputTokens != 12 || resp.Usage.CacheReadTokens != 10 {
		t.Fatalf("unexpected openai usage: %+v", resp.Usage)
	}
}

func TestRetryProviderCompleteStreamStopsAfterEmit(t *testing.T) {
	attempts := 0
	fp := &streamingMock{fn: func(onDelta StreamCallback) (*Response, error) {
		attempts++
		if attempts == 1 {
			return nil, &APIError{StatusCode: 503, Message: "transient"}
		}
		if attempts == 2 {
			onDelta(StreamEvent{Kind: StreamText, Text: "partial"})
			return nil, &APIError{StatusCode: 503, Message: "mid-stream drop"}
		}
		return &Response{Content: "should not reach"}, nil
	}}
	rp := NewRetryProvider(fp, RetryOptions{MaxRetries: 3, BaseDelay: 1})
	_, err := rp.CompleteStream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(StreamEvent) {})
	if err == nil || attempts != 2 {
		t.Fatalf("expected retry once before emit then stop after emit, got attempts=%d err=%v", attempts, err)
	}
}

type streamingMock struct {
	fn func(StreamCallback) (*Response, error)
}

func (s *streamingMock) Name() string { return "stream-mock" }
func (s *streamingMock) Complete(context.Context, Request) (*Response, error) {
	return s.fn(nil)
}
func (s *streamingMock) CompleteStream(_ context.Context, _ Request, onDelta StreamCallback) (*Response, error) {
	return s.fn(onDelta)
}
