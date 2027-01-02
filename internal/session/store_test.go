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

func TestAppendMessageBoundsThinking(t *testing.T) {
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

	reloaded, err := store.Open(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	msgs := reloaded.RebuildMessages()
	if len(msgs) != 1 {
		t.Fatalf("rebuilt len = %d, want 1", len(msgs))
	}
	if len(msgs[0].Thinking) >= len(longThinking) || !strings.Contains(msgs[0].Thinking, "thinking bytes omitted") {
		t.Fatalf("expected persisted thinking truncated, got len=%d", len(msgs[0].Thinking))
	}
}

func TestListStreamingSummaryAndCompactAlternation(t *testing.T) {
	store, err := NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Create("First title")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMessage(llm.Message{Role: llm.RoleUser, Content: "u1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendCompact("summary text", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMessage(llm.Message{Role: llm.RoleAssistant, Content: "a1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Rename("Final title"); err != nil {
		t.Fatal(err)
	}

	list, err := store.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List() = %+v err=%v", list, err)
	}
	if list[0].Title != "Final title" || list[0].Messages != 2 || list[0].Compacts != 1 {
		t.Fatalf("unexpected streaming summary: %+v", list[0])
	}

	// Next message after compact is assistant, so no synthetic ack should be inserted.
	reloaded, err := store.Open(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt := reloaded.RebuildMessages()
	if len(rebuilt) != 2 || rebuilt[0].Role != llm.RoleUser || rebuilt[1].Role != llm.RoleAssistant || rebuilt[1].Content != "a1" {
		t.Fatalf("expected strict user->assistant alternation without dummy ack, got %+v", rebuilt)
	}
}
