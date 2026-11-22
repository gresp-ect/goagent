package trajectory

import "testing"

func TestAnalyzeVerificationAndDuplicates(t *testing.T) {
	events := []Event{
		{Type: EventRunStart, Data: map[string]any{"instance_id": "i1", "policy": "optimized", "max_steps": 10}},
		{Type: EventToolCall, Step: 1, Data: map[string]any{"name": "read_file", "path": "a.go", "range": "1-10"}},
		{Type: EventToolResult, Step: 1, Data: map[string]any{"name": "read_file", "path": "a.go", "range": "1-10"}},
		{Type: EventToolCall, Step: 2, Data: map[string]any{"name": "read_file", "path": "a.go", "range": "1-10"}},
		{Type: EventToolResult, Step: 2, Data: map[string]any{"name": "read_file", "path": "a.go", "range": "1-10"}},
		{Type: EventToolCall, Step: 3, Data: map[string]any{"name": "edit_file", "path": "a.go"}},
		{Type: EventToolResult, Step: 3, Data: map[string]any{"name": "edit_file", "path": "a.go", "is_error": false}},
		{Type: EventToolCall, Step: 4, Data: map[string]any{"name": "run_command", "command": "go test ./..."}},
		{Type: EventToolResult, Step: 4, Data: map[string]any{"name": "run_command", "command": "go test ./...", "is_test": true, "exit_code": 0, "timed_out": false}},
		{Type: EventLLMResponse, Step: 4, Data: map[string]any{"usage": map[string]any{"input_tokens": 100, "output_tokens": 10}}},
		{Type: EventRunEnd, Step: 4, Data: map[string]any{"steps": 4, "submitted": true, "stop_reason": "submitted", "usage": map[string]any{"input_tokens": 100, "output_tokens": 10}}},
	}
	m := Analyze(RunTrace{Path: "x.jsonl", Events: events})
	if m.DuplicateReads != 1 {
		t.Fatalf("duplicate reads = %d, want 1", m.DuplicateReads)
	}
	if !m.VerifiedAfterLastEdit {
		t.Fatal("expected verification after last edit")
	}
	if len(m.VerificationDefects) != 0 {
		t.Fatalf("unexpected verification defects: %v", m.VerificationDefects)
	}
	if len(m.InvalidExploration) == 0 {
		t.Fatal("expected a duplicate-read finding")
	}
	if m.TotalTokens != 110 {
		t.Fatalf("tokens = %d, want 110", m.TotalTokens)
	}
}

func TestAnalyzeUnverifiedSubmit(t *testing.T) {
	events := []Event{
		{Type: EventRunStart, Data: map[string]any{"policy": "baseline", "max_steps": 5}},
		{Type: EventToolCall, Step: 1, Data: map[string]any{"name": "edit_file", "path": "a.go"}},
		{Type: EventToolResult, Step: 1, Data: map[string]any{"name": "edit_file", "path": "a.go"}},
		{Type: EventRunEnd, Step: 2, Data: map[string]any{"steps": 2, "submitted": true, "stop_reason": "submitted"}},
	}
	m := Analyze(RunTrace{Path: "y.jsonl", Events: events})
	if m.VerifiedAfterLastEdit {
		t.Fatal("run without tests must not be verified")
	}
	found := false
	for _, defect := range m.VerificationDefects {
		if defect == "edits were made but no test command was ever run" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected missing-test defect, got %v", m.VerificationDefects)
	}
}

func TestCompare(t *testing.T) {
	base := AggregateMetrics([]Metrics{{Steps: 10, InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100, ToolCalls: 10}})
	opt := AggregateMetrics([]Metrics{{Steps: 6, InputTokens: 500, OutputTokens: 50, TotalTokens: 550, ToolCalls: 6}})
	c := Compare(base, opt)
	if c.StepDeltaPct != 40 {
		t.Fatalf("step delta = %v, want 40", c.StepDeltaPct)
	}
	if c.TokenDeltaPct != 50 {
		t.Fatalf("token delta = %v, want 50", c.TokenDeltaPct)
	}
}
