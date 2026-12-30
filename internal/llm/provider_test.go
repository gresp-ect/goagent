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

func TestAnthropicToolResultBeforeTrailingText(t *testing.T) {
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()

	client, err := NewAnthropic(AnthropicOptions{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Complete(context.Background(), Request{
		SystemPrefix: "static only",
		Messages: []Message{
			{Role: RoleUser, Content: "task"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}}},
			{Role: RoleUser, Content: "## Phase: verify", ToolResults: []ToolResult{{ToolCallID: "c1", Name: "read_file", Content: "code"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if captured["system"] != "static only" {
		t.Fatalf("expected strictly static system string, got %#v", captured["system"])
	}
	msgs := captured["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	blocks := last["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("expected 2 blocks, got %#v", blocks)
	}
	if blocks[0].(map[string]any)["type"] != "tool_result" || blocks[1].(map[string]any)["type"] != "text" {
		t.Fatalf("expected tool_result before trailing text for prefix caching, got %#v", blocks)
	}
}

func TestThinkingExtractionFromProviders(t *testing.T) {
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"claude-thinking",
			"content":[
				{"type":"thinking","thinking":"step 1\nstep 2"},
				{"type":"text","text":"final answer"}
			],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":5,"output_tokens":10}
		}`))
	}))
	defer anthSrv.Close()

	ac, err := NewAnthropic(AnthropicOptions{BaseURL: anthSrv.URL, APIKey: "k", Model: "claude-thinking"})
	if err != nil {
		t.Fatal(err)
	}
	aresp, err := ac.Complete(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if aresp.Thinking != "step 1\nstep 2" || aresp.Content != "final answer" {
		t.Fatalf("anthropic thinking mismatch: thinking=%q content=%q", aresp.Thinking, aresp.Content)
	}

	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"deepseek-reasoner",
			"choices":[{"message":{"content":"42","reasoning_content":"let me think"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":5,"completion_tokens":10}
		}`))
	}))
	defer oaiSrv.Close()

	oc, err := NewOpenAI(OpenAIOptions{BaseURL: oaiSrv.URL + "/v1", APIKey: "k", Model: "deepseek-reasoner"})
	if err != nil {
		t.Fatal(err)
	}
	oresp, err := oc.Complete(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if oresp.Thinking != "let me think" || oresp.Content != "42" {
		t.Fatalf("openai reasoning mismatch: thinking=%q content=%q", oresp.Thinking, oresp.Content)
	}
}

func TestEstimateTokensUTF8AndContextOverflow(t *testing.T) {
	if got := EstimateTokens(strings.Repeat("a", 400)); got != 100 {
		t.Fatalf("ascii EstimateTokens = %d, want 100", got)
	}
	cjk := strings.Repeat("中", 100) // 300 UTF-8 bytes
	if got := EstimateTokens(cjk); got < 140 || got > 160 {
		t.Fatalf("cjk EstimateTokens = %d, expected ~150", got)
	}

	if !IsContextOverflow(&APIError{StatusCode: 400, Message: "This model's maximum context length is 128000 tokens, however you requested 130000 tokens"}) {
		t.Fatal("expected 400 maximum context length to be detected as overflow")
	}
	if !IsContextOverflow(&APIError{StatusCode: 413, Message: "payload too large"}) {
		t.Fatal("expected 413 to be detected as overflow")
	}
	if IsContextOverflow(&APIError{StatusCode: 400, Message: "invalid temperature"}) {
		t.Fatal("did not expect invalid temperature to be treated as context overflow")
	}
	if IsContextOverflow(&APIError{StatusCode: 500, Message: "context_length_exceeded"}) {
		t.Fatal("500 server error should not be classified as deterministic context overflow")
	}
}

func TestAnthropicCoalescesConsecutiveSameRoleAndRetryCallback(t *testing.T) {
	var captured map[string]any
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit","message":"slow down"}}`))
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	defer srv.Close()

	inner, err := NewAnthropic(AnthropicOptions{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var retried int
	p := NewRetryProvider(inner, RetryOptions{
		MaxRetries: 2,
		BaseDelay:  time.Millisecond,
		OnRetry:    func(attempt int, _ time.Duration, _ error) { retried = attempt },
	})
	_, err = p.Complete(context.Background(), Request{
		Messages: []Message{
			{Role: RoleUser, Content: "part 1"},
			{Role: RoleUser, Content: "part 2"},
			{Role: RoleAssistant, Content: "reply"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if retried != 1 {
		t.Fatalf("expected OnRetry called once, got %d", retried)
	}
	msgs := captured["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected consecutive user messages coalesced to 2 messages, got %d: %#v", len(msgs), msgs)
	}
	first := msgs[0].(map[string]any)
	blocks := first["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("expected 2 merged text blocks, got %#v", blocks)
	}
}

func TestMultimodalToolResultImages(t *testing.T) {
	msgWithImage := []Message{
		{Role: RoleUser, Content: "inspect"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"shot.png"}`)}}},
		{Role: RoleUser, ToolCalls: nil, ToolResults: []ToolResult{{
			ToolCallID: "c1",
			Name:       "read_file",
			Content:    "Image file: shot.png",
			Images:     []ImagePart{{MediaType: "image/png", Data: "iVBORw0KGgo=", Path: "shot.png"}},
		}}},
	}

	// 1. Anthropic with Vision=true emits text + image blocks inside tool_result.content.
	var anthVis map[string]any
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&anthVis)
		_, _ = w.Write([]byte(`{"model":"claude-test","content":[{"type":"text","text":"looks good"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	defer anthSrv.Close()

	acVis, _ := NewAnthropic(AnthropicOptions{BaseURL: anthSrv.URL, APIKey: "k", Model: "claude-test", Vision: true})
	if _, err := acVis.Complete(context.Background(), Request{Messages: msgWithImage}); err != nil {
		t.Fatal(err)
	}
	msgs := anthVis["messages"].([]any)
	trBlock := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	trContent, ok := trBlock["content"].([]any)
	if !ok || len(trContent) != 2 || trContent[1].(map[string]any)["type"] != "image" {
		t.Fatalf("expected image block in anthropic tool_result when Vision=true, got %#v", trBlock["content"])
	}

	// Anthropic with Vision=false keeps plain string content.
	acText, _ := NewAnthropic(AnthropicOptions{BaseURL: anthSrv.URL, APIKey: "k", Model: "deepseek-chat", Vision: false})
	if _, err := acText.Complete(context.Background(), Request{Messages: msgWithImage}); err != nil {
		t.Fatal(err)
	}
	msgs = anthVis["messages"].([]any)
	trBlock = msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if _, isStr := trBlock["content"].(string); !isStr {
		t.Fatalf("expected string content when Vision=false, got %#v", trBlock["content"])
	}

	// 2. OpenAI with Vision=true emits tool message followed by user image_url message.
	var oaiCap map[string]any
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&oaiCap)
		_, _ = w.Write([]byte(`{"model":"gpt-4o","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`))
	}))
	defer oaiSrv.Close()

	ocVis, _ := NewOpenAI(OpenAIOptions{BaseURL: oaiSrv.URL + "/v1", APIKey: "k", Model: "gpt-4o", Vision: true})
	if _, err := ocVis.Complete(context.Background(), Request{Messages: msgWithImage}); err != nil {
		t.Fatal(err)
	}
	omsgs := oaiCap["messages"].([]any)
	if len(omsgs) != 4 || omsgs[2].(map[string]any)["role"] != "tool" || omsgs[3].(map[string]any)["role"] != "user" {
		t.Fatalf("expected tool + user image message for OpenAI Vision=true, got %#v", omsgs)
	}
	parts := omsgs[3].(map[string]any)["content"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["type"] != "image_url" {
		t.Fatalf("expected image_url part, got %#v", parts)
	}
}

func TestThinkingControlsForDeepSeek(t *testing.T) {
	var anthCap map[string]any
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthCap = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&anthCap)
		_, _ = w.Write([]byte(`{"model":"deepseek-flash","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	defer anthSrv.Close()

	ac, err := NewAnthropic(AnthropicOptions{
		BaseURL: anthSrv.URL, APIKey: "k", Model: "deepseek-flash", ThinkingEffort: "low",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ac.Complete(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	oc, _ := anthCap["output_config"].(map[string]any)
	if oc == nil || oc["effort"] != "low" {
		t.Fatalf("expected DeepSeek output_config.effort=low, got %#v", anthCap["output_config"])
	}

	if _, err := ac.Complete(context.Background(), Request{
		Messages:     []Message{{Role: RoleUser, Content: "summarize"}},
		ThinkingMode: "disabled",
	}); err != nil {
		t.Fatal(err)
	}
	th, _ := anthCap["thinking"].(map[string]any)
	if th == nil || th["type"] != "disabled" {
		t.Fatalf("expected thinking.type=disabled, got %#v", anthCap["thinking"])
	}
	if _, hasOC := anthCap["output_config"]; hasOC {
		t.Fatalf("expected output_config omitted when thinking is disabled, got %#v", anthCap["output_config"])
	}
}

