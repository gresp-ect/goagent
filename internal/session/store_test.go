package session

import (
	"strings"
	"testing"
	"time"

	"gocode/internal/llm"
)

func TestSessionLifecycleAndFork(t *testing.T) {
	base := t.TempDir()
	work := t.TempDir()
	store, err := NewStore(base, work)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Create("Initial")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMessage(llm.Message{Role: llm.RoleUser, Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMessage(llm.Message{Role: llm.RoleAssistant, Content: "hi there"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Rename("Renamed Thread"); err != nil {
		t.Fatal(err)
	}

	reloaded, err := store.Open(s.ID[:8])
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Title != "Renamed Thread" {
		t.Fatalf("title = %q, want Renamed Thread", reloaded.Title)
	}
	if len(reloaded.RebuildMessages()) != 2 {
		t.Fatalf("msgs = %d, want 2", len(reloaded.RebuildMessages()))
	}

	// Fork creates an independent copy.
	fk, err := reloaded.Fork("Forked Thread")
	if err != nil {
		t.Fatal(err)
	}
	if err := fk.AppendMessage(llm.Message{Role: llm.RoleUser, Content: "only in fork"}); err != nil {
		t.Fatal(err)
	}
	if len(reloaded.RebuildMessages()) != 2 || len(fk.RebuildMessages()) != 3 {
		t.Fatalf("expected independent fork histories")
	}

	// Compact creates a summary checkpoint.
	if err := fk.AppendCompact("user greeted assistant", 2); err != nil {
		t.Fatal(err)
	}
	if err := fk.AppendMessage(llm.Message{Role: llm.RoleUser, Content: "next question"}); err != nil {
		t.Fatal(err)
	}
	rebuilt := fk.RebuildMessages()
	if len(rebuilt) != 3 {
		t.Fatalf("after compact rebuilt len = %d, want 3 (checkpoint pair + new msg)", len(rebuilt))
	}

	// Prune removes nothing when fresh.
	n, err := store.Prune(24 * time.Hour)
	if err != nil || n != 0 {
		t.Fatalf("prune fresh = %d, err=%v", n, err)
	}
}

func TestTodoEventPersistAndFork(t *testing.T) {
	store, err := NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Create("todo")
	if err != nil {
		t.Fatal(err)
	}
	todos := []map[string]any{{"id": "t1", "content": "step one", "status": "pending"}}
	if err := s.AppendTodo(todos); err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.Open(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(reloaded.LatestTodosJSON()); !strings.Contains(got, "step one") {
		t.Fatalf("reloaded todos = %s", got)
	}
	fk, err := reloaded.Fork("todo fork")
	if err != nil {
		t.Fatal(err)
	}
	if got := string(fk.LatestTodosJSON()); !strings.Contains(got, "step one") {
		t.Fatalf("fork todo = %s", got)
	}
	if err := fk.AppendTodo([]map[string]any{}); err != nil {
		t.Fatal(err)
	}
	reopenedFork, err := store.Open(fk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(reopenedFork.LatestTodosJSON())); got != "[]" && got != "null" {
		t.Fatalf("cleared fork todo = %q", got)
	}
}

func TestUsagePersistenceAndFork(t *testing.T) {
	store, err := NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Create("usage")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendUsage(UsageRecord{
		Usage:      llm.Usage{InputTokens: 120, OutputTokens: 30, CacheReadTokens: 40},
		Steps:      2,
		DurationMs: 450,
		StopReason: "done",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendUsage(UsageRecord{
		Usage:      llm.Usage{InputTokens: 80, OutputTokens: 20},
		Steps:      1,
		DurationMs: 200,
		StopReason: "done",
	}); err != nil {
		t.Fatal(err)
	}

	reloaded, err := store.Open(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	u := reloaded.TotalUsage()
	if u.InputTokens != 200 || u.OutputTokens != 50 || u.CacheReadTokens != 40 {
		t.Fatalf("reloaded TotalUsage = %+v", u)
	}
	fk, err := reloaded.Fork("usage fork")
	if err != nil {
		t.Fatal(err)
	}
	fu := fk.TotalUsage()
	if fu.InputTokens != 200 || fu.OutputTokens != 50 {
		t.Fatalf("forked TotalUsage = %+v", fu)
	}
}

func TestAppendMessageBoundsThinkingAndStripsImageData(t *testing.T) {
	store, err := NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Create("compact-jsonl")
	if err != nil {
		t.Fatal(err)
	}
	longThinking := strings.Repeat("思考过程片段_", 1000)
	if err := s.AppendMessage(llm.Message{
		Role:     llm.RoleAssistant,
		Thinking: longThinking,
		Content:  "done",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMessage(llm.Message{
		Role: llm.RoleUser,
		ToolResults: []llm.ToolResult{{
			ToolCallID: "c1",
			Name:       "read_file",
			Content:    "Image file: shot.png",
			Images:     []llm.ImagePart{{MediaType: "image/png", Data: strings.Repeat("A", 5000), Path: "shot.png"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	reloaded, err := store.Open(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	msgs := reloaded.RebuildMessages()
	if len(msgs) != 2 {
		t.Fatalf("rebuilt len = %d, want 2", len(msgs))
	}
	if len(msgs[0].Thinking) >= len(longThinking) || !strings.Contains(msgs[0].Thinking, "thinking bytes omitted") {
		t.Fatalf("expected persisted thinking truncated, got len=%d", len(msgs[0].Thinking))
	}
	if msgs[1].ToolResults[0].Images[0].Data != "" || msgs[1].ToolResults[0].Images[0].Path != "shot.png" {
		t.Fatalf("expected persisted image Data stripped while preserving Path: %+v", msgs[1].ToolResults[0].Images[0])
	}
}
