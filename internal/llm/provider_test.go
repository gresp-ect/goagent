package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAnthropicRequestAndResponse(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "secret" {
			t.Errorf("missing x-api-key")
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"claude-test",
			"content":[
				{"type":"text","text":"hello"},
				{"type":"tool_use","id":"call-1","name":"read_file","input":{"path":"a.go"}}
			],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":2,"cache_creation_input_tokens":3}
		}`))
	}))
	defer srv.Close()

	client, err := NewAnthropic(AnthropicOptions{
		BaseURL: srv.URL, APIKey: "secret", Model: "claude-test", PromptCache: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Complete(context.Background(), Request{
		SystemPrefix: "static rules",
		System:       "dynamic knowledge",
		Messages:     []Message{{Role: RoleUser, Content: "do it"}},
		Tools: []ToolSpec{{
			Name: "read_file", Description: "read",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		PromptCache: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "hello" || len(resp.ToolCalls) != 1 {
		t.Fatalf("response: %+v", resp)
	}
	if resp.ToolCalls[0].Name != "read_file" || string(resp.ToolCalls[0].Input) != `{"path":"a.go"}` {
		t.Fatalf("tool call: %+v", resp.ToolCalls[0])
	}
	if resp.Usage.InputTokens != 15 || resp.Usage.OutputTokens != 5 || resp.Usage.CacheReadTokens != 2 {
		t.Fatalf("usage: %+v", resp.Usage)
	}

	system, ok := captured["system"].([]any)
	if !ok || len(system) != 2 {
		t.Fatalf("expected two system blocks, got %#v", captured["system"])
	}
	first := system[0].(map[string]any)
	if first["text"] != "static rules" {
		t.Fatalf("static prefix missing: %#v", first)
	}
	if _, ok := first["cache_control"]; !ok {
		t.Fatal("static prefix is not marked for caching")
	}
	tools := captured["tools"].([]any)
	tool := tools[0].(map[string]any)
	if _, ok := tool["cache_control"]; !ok {
		t.Fatal("tool definition is not marked for caching")
	}
}

func TestOpenAIMessageConversion(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("missing bearer token")
		}
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"gpt-test",
			"choices":[{"message":{"content":"done","tool_calls":[
				{"id":"c9","type":"function","function":{"name":"run_command","arguments":"{\"command\":\"go test\"}"}}
			]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":20,"completion_tokens":4}
		}`))
	}))
	defer srv.Close()

	client, err := NewOpenAI(OpenAIOptions{BaseURL: srv.URL + "/v1", APIKey: "secret", Model: "gpt-test"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Complete(context.Background(), Request{
		SystemPrefix: "sys",
		System:       "dyn",
		Messages: []Message{
			{Role: RoleUser, Content: "task"},
			{Role: RoleAssistant, Content: "thinking", ToolCalls: []ToolCall{{ID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"a"}`)}}},
			{Role: RoleUser, ToolResults: []ToolResult{{ToolCallID: "c1", Name: "read_file", Content: "contents"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "done" || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "run_command" {
		t.Fatalf("response: %+v", resp)
	}
	msgs := captured["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("expected system+3 messages, got %d", len(msgs))
	}
	sys := msgs[0].(map[string]any)
	if sys["role"] != "system" || !strings.Contains(sys["content"].(string), "sys") {
		t.Fatalf("system message: %#v", sys)
	}
	toolMsg := msgs[3].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["tool_call_id"] != "c1" {
		t.Fatalf("tool message: %#v", toolMsg)
	}
}

func TestRetryProviderRetriesTransientErrors(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"type":"overloaded","message":"try again"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()

	inner, err := NewAnthropic(AnthropicOptions{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	p := NewRetryProvider(inner, RetryOptions{MaxRetries: 2, BaseDelay: time.Millisecond})
	resp, err := p.Complete(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "ok" || attempts != 2 {
		t.Fatalf("content=%q attempts=%d", resp.Content, attempts)
	}
}
