package contextctl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocode/internal/llm"
)

func TestAccountingPruneFoldAndOffload(t *testing.T) {
	dir := t.TempDir()
	c := New(1000, dir)
	c.KeepRecent = 2
	c.MaxToolOutBytes = 100

	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "u1"},
		{Role: llm.RoleAssistant, Content: "a1", ToolCalls: []llm.ToolCall{{ID: "1", Name: "read_file"}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "1", Name: "read_file", Content: strings.Repeat("x", 900)}}},
		{Role: llm.RoleAssistant, Content: "done1"},
		{Role: llm.RoleUser, Content: "u2"},
		{Role: llm.RoleAssistant, Content: "a2"},
	}

	c.RecordUsage(llm.Usage{InputTokens: 700}, 4)
	st := c.Stats("sys", msgs, nil)
	if st.Source != "usage+tail" || st.UsedTokens <= 700 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if c.ShouldPrune(st) {
		t.Fatalf("700/1000 should not exceed PruneRatio %.2f", c.PruneRatio)
	}

	pruned, saved := c.Prune(msgs)
	if saved == 0 || !strings.HasPrefix(pruned[2].ToolResults[0].Content, "[pruned ") {
		t.Fatalf("expected prune to shrink old tool result, saved=%d", saved)
	}

	summary, folded, dropped := c.Fold(msgs)
	if dropped == 0 || summary == "" || len(folded) >= len(msgs) {
		t.Fatalf("expected fold to shrink history: dropped=%d len=%d", dropped, len(folded))
	}

	big := strings.Repeat("abcdefghij", 30)
	preview, path, err := c.OffloadToolOutput("s1", "c1", "run_command", big)
	if err != nil || path == "" || !strings.Contains(preview, path) {
		t.Fatalf("offload failed: err=%v path=%q preview=%q", err, path, preview)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != big {
		t.Fatalf("offloaded content mismatch: err=%v len=%d", err, len(raw))
	}
}

func TestMidTurnFoldMaintainsAlternation(t *testing.T) {
	c := New(1000, t.TempDir())
	c.KeepRecent = 4

	msgs := []llm.Message{{Role: llm.RoleUser, Content: "audit repo"}}
	for i := 0; i < 6; i++ {
		id := string(rune('a' + i))
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Name: "read_file"}}},
			llm.Message{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: id, Name: "read_file", Content: "ok"}}},
		)
	}
	summary, folded, dropped := c.Fold(msgs)
	if dropped == 0 || summary == "" || len(folded) >= len(msgs) {
		t.Fatalf("expected mid-turn fold to shrink history: dropped=%d len=%d", dropped, len(folded))
	}
	if folded[0].Role != llm.RoleUser || len(folded[0].ToolResults) != 0 {
		t.Fatalf("expected folded checkpoint to start with plain user summary, got %+v", folded[0])
	}
	if folded[1].Role != llm.RoleAssistant || len(folded[1].ToolCalls) == 0 {
		t.Fatalf("expected folded[1] to be assistant tool call for valid alternation, got %+v", folded[1])
	}
}

func TestLoadProjectDocsAndFormatting(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/AGENTS.md", []byte("Use go test ./... before finishing."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/CLAUDE.md", []byte("Keep functions small."), 0o644); err != nil {
		t.Fatal(err)
	}
	docs := LoadProjectDocs(dir)
	if len(docs) != 2 {
		t.Fatalf("expected 2 project docs, got %d", len(docs))
	}
	formatted := FormatProjectDocs(docs)
	if !strings.Contains(formatted, "AGENTS.md") || !strings.Contains(formatted, "CLAUDE.md") || !strings.Contains(formatted, "go test") {
		t.Fatalf("unexpected formatted project docs:\n%s", formatted)
	}
}

func TestSupersededReadPrunePressureAndUTF8Clipping(t *testing.T) {
	c := New(1200, "")
	c.KeepRecent = 6
	c.MinKeepRecent = 2
	c.MaxToolOutBytes = 100

	// UTF-8 safe clipping on Chinese text without OffloadDir.
	cjk := strings.Repeat("测试中文截断边界", 30)
	clipped, path, err := c.OffloadToolOutput("s1", "c1", "run_command", cjk)
	if err != nil || path != "" || len(clipped) >= len(cjk) {
		t.Fatalf("expected clipped output when OffloadDir is empty: err=%v path=%q len=%d/%d", err, path, len(clipped), len(cjk))
	}

	// Superseded read + pre-edit stale read + pressure pruning.
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "fix main.go"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "r1", Name: "read_file", Input: []byte(`{"path":"main.go"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "r1", Name: "read_file", Content: strings.Repeat("old\n", 200)}}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "e1", Name: "edit_file", Input: []byte(`{"path":"main.go","old_text":"a","new_text":"b"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "e1", Name: "edit_file", Content: "updated main.go"}}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "r2", Name: "read_file", Input: []byte(`{"path":"main.go"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "r2", Name: "read_file", Content: strings.Repeat("new\n", 500)}}},
	}
	pruned, saved := c.PruneToFit("sys", msgs, nil)
	if saved == 0 {
		t.Fatal("expected PruneToFit to prune stale/bulky read_file outputs")
	}
	if !strings.HasPrefix(pruned[2].ToolResults[0].Content, "[pruned ") {
		t.Fatalf("expected stale pre-edit read pruned, got %q", pruned[2].ToolResults[0].Content)
	}

	// AdaptiveFold shrinks even when len(msgs) <= KeepRecent+2.
	calledSumm := false
	sum, folded, dropped := c.AdaptiveFold(msgs, func(_ []llm.Message, fallback string) string {
		calledSumm = true
		if !strings.Contains(fallback, "main.go") {
			t.Fatalf("expected working set in structural fallback, got:\n%s", fallback)
		}
		return "LLM summary: edited main.go"
	})
	if !calledSumm || dropped == 0 || sum != "LLM summary: edited main.go" || len(folded) >= len(msgs) {
		t.Fatalf("AdaptiveFold unexpected: called=%t dropped=%d sum=%q len=%d", calledSumm, dropped, sum, len(folded))
	}
	// Verify folded never leaves orphaned ToolResults at folded[1].
	if len(folded) > 1 && len(folded[1].ToolResults) > 0 {
		t.Fatalf("folded[1] has orphaned ToolResults: %+v", folded[1])
	}
}

func TestRecordUsageDoesNotDoubleCountCachedTokens(t *testing.T) {
	c := New(1000, "")
	// Provider reports canonical InputTokens=700 (already including 500 cached + 100 cache writes).
	c.RecordUsage(llm.Usage{InputTokens: 700, CacheReadTokens: 500, CacheWriteTokens: 100}, 2)
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "u1"},
		{Role: llm.RoleAssistant, Content: "a1"},
	}
	st := c.Stats("sys", msgs, nil)
	if st.UsedTokens != 700 {
		t.Fatalf("expected UsedTokens=700 (no cache double count), got %d", st.UsedTokens)
	}
	if c.ShouldPrune(st) {
		t.Fatalf("700/1000 should not exceed PruneRatio %.2f", c.PruneRatio)
	}
}

func TestStructuralSummaryPinsGoalErrorsAndHysteresisTarget(t *testing.T) {
	c := New(1000, "")
	c.KeepRecent = 6
	c.MinKeepRecent = 2

	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "Original goal: fix bug in server.go"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "edit_file", Input: []byte(`{"path":"server.go"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "c1", Name: "edit_file", Content: "updated"}}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c2", Name: "run_command", Input: []byte(`{"command":"go test"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "c2", Name: "run_command", Content: "FAIL: TestServer line 42", IsError: true}}},
	}
	for i := 0; i < 14; i++ {
		id := string(rune('d' + i))
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Name: "read_file", Input: []byte(`{"path":"big.go"}`)}}},
			llm.Message{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: id, Name: "read_file", Content: strings.Repeat("noise line ", 40)}}},
		)
	}

	// Hysteresis PruneToFit drives past KeepRecent down to MinKeepRecent when above PruneTargetRatio.
	pruned, saved := c.PruneToFit("sys", msgs, nil)
	if saved == 0 || !strings.HasPrefix(pruned[len(pruned)-5].ToolResults[0].Content, "[pruned ") {
		t.Fatalf("expected hysteresis PruneToFit to prune down to MinKeepRecent=%d (saved=%d)", c.MinKeepRecent, saved)
	}

	sum, _, dropped := c.Fold(msgs)
	if dropped == 0 {
		t.Fatal("expected Fold to drop messages")
	}
	if !strings.Contains(sum, "Primary goal: Original goal: fix bug in server.go") ||
		!strings.Contains(sum, "Files modified: server.go") ||
		!strings.Contains(sum, "Earlier errors:") ||
		!strings.Contains(sum, "FAIL: TestServer line 42") {
		t.Fatalf("structural summary dropped pinned invariants:\n%s", sum)
	}
}

func TestHierarchicalMemoryIncludesRulesAndDedupe(t *testing.T) {
	globalDir := t.TempDir()
	projDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(globalDir, "GOCODE.md"), []byte("Shared convention\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".gocode", "rules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte("Shared convention\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "extra.md"), []byte("Included rule body\n@../escape.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".gocode", "rules", "01-style.md"), []byte("@../../extra.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".gocode", "MEMORY.md"), []byte("- test with go test ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	docs := LoadProjectDocsWithGlobal(projDir, globalDir)
	// GOCODE.md in global has identical content to AGENTS.md in proj, so dedupe keeps project AGENTS.md.
	if len(docs) != 3 {
		t.Fatalf("expected 3 deduped docs (AGENTS.md, rules/01-style.md, MEMORY.md), got %d: %+v", len(docs), docs)
	}
	if docs[0].Name != "AGENTS.md" || docs[0].Scope != "project" {
		t.Fatalf("expected project AGENTS.md to win dedupe, got %+v", docs[0])
	}
	if !strings.Contains(docs[1].Content, "Included rule body") || !strings.Contains(docs[1].Content, "outside scope ../escape.md") {
		t.Fatalf("unexpected include resolution in rule doc: %q", docs[1].Content)
	}
	if docs[2].Scope != "memory" || !strings.Contains(docs[2].Content, "go test") {
		t.Fatalf("expected MEMORY.md loaded with memory scope, got %+v", docs[2])
	}
	rep := FormatMemoryReport(docs, projDir)
	if !strings.Contains(rep, ".gocode/MEMORY.md") || !strings.Contains(rep, "[memory]") {
		t.Fatalf("unexpected memory report:\n%s", rep)
	}
}

func TestMicrocompactAndClipBatchToolResults(t *testing.T) {
	c := New(1000, "")
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "inspect"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "r1", Name: "read_file", Input: []byte(`{"path":"a.go"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "r1", Name: "read_file", Content: strings.Repeat("old\n", 150)}}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "r2", Name: "read_file", Input: []byte(`{"path":"b.go"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "r2", Name: "read_file", Content: strings.Repeat("keep\n", 150)}}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "r3", Name: "read_file", Input: []byte(`{"path":"a.go"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "r3", Name: "read_file", Content: strings.Repeat("new\n", 150)}}},
	}

	mc, saved := c.Microcompact(msgs)
	if saved != 0 {
		t.Fatalf("expected tiny microcompact below MinMicrocompactBytes skipped to protect prefix cache, got saved=%d", saved)
	}
	c.MinMicrocompactBytes = 0
	mc, saved = c.Microcompact(msgs)
	if saved == 0 || !strings.HasPrefix(mc[2].ToolResults[0].Content, "[pruned ") {
		t.Fatalf("expected superseded r1 cleared by Microcompact, saved=%d content=%q", saved, mc[2].ToolResults[0].Content)
	}
	if strings.HasPrefix(mc[4].ToolResults[0].Content, "[pruned ") {
		t.Fatalf("expected unrelated b.go read preserved by Microcompact, got %q", mc[4].ToolResults[0].Content)
	}

	batch := []llm.ToolResult{
		{ToolCallID: "1", Name: "read_file", Content: strings.Repeat("A", 12000)},
		{ToolCallID: "2", Name: "grep_files", Content: strings.Repeat("B", 12000)},
		{ToolCallID: "3", Name: "edit_file", Content: "updated ok"},
		{ToolCallID: "4", Name: "run_command", Content: strings.Repeat("E", 5000), IsError: true},
	}
	clipped := ClipBatchToolResults(batch, 8000)
	if clipped == 0 {
		t.Fatal("expected ClipBatchToolResults to shrink oversized batch")
	}
	if !strings.Contains(batch[0].Content, "batch budget clipped") || !strings.Contains(batch[1].Content, "batch budget clipped") {
		t.Fatalf("expected large non-error read/grep clipped")
	}
	if batch[2].Content != "updated ok" || len(batch[3].Content) != 5000 {
		t.Fatalf("expected edit_file and error results protected from batch clipping")
	}
}

func TestMicrocompactNormalizesDotSlashPaths(t *testing.T) {
	c := New(1000, "")
	c.MinMicrocompactBytes = 0
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "fix a.go"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "r1", Name: "read_file", Input: []byte(`{"path":"./internal/a.go"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "r1", Name: "read_file", Content: strings.Repeat("old\n", 150)}}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "e1", Name: "edit_file", Input: []byte(`{"path":"internal/a.go"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "e1", Name: "edit_file", Content: "updated internal/a.go"}}},
	}
	mc, saved := c.Microcompact(msgs)
	if saved == 0 || !strings.HasPrefix(mc[2].ToolResults[0].Content, "[pruned ") {
		t.Fatalf("expected ./internal/a.go read to match internal/a.go edit, saved=%d content=%q", saved, mc[2].ToolResults[0].Content)
	}
}

func TestClipBatchSlackAwareAndStructuralLatestUser(t *testing.T) {
	batch := []llm.ToolResult{
		{ToolCallID: "1", Name: "read_file", Content: strings.Repeat("A", 18000)},
		{ToolCallID: "2", Name: "read_file", Content: strings.Repeat("B", 18000)},
	}
	clipped := ClipBatchToolResults(batch, 32000)
	if clipped == 0 {
		t.Fatal("expected ClipBatchToolResults to trim oversized batch")
	}
	// Slack-aware clipping should keep ~13KB instead of collapsing to 1.4KB.
	if len(batch[0].Content) < 10000 {
		t.Fatalf("expected slack-aware clip to preserve >=10KB, got %d", len(batch[0].Content))
	}
	if len(batch[0].Content)+len(batch[1].Content) > 32000 {
		t.Fatalf("expected total <= 32000 after clipping, got %d", len(batch[0].Content)+len(batch[1].Content))
	}

	old := []llm.Message{
		{Role: llm.RoleUser, Content: "INITIAL_TASK_DESC"},
		{Role: llm.RoleAssistant, Content: "working"},
		{Role: llm.RoleUser, Content: "UPDATED_USER_CONSTRAINT: keep backward compat"},
	}
	summary := buildStructuralSummary(old)
	if !strings.Contains(summary, "INITIAL_TASK_DESC") || !strings.Contains(summary, "Latest user instruction: UPDATED_USER_CONSTRAINT") {
		t.Fatalf("expected both primary goal and latest user instruction pinned, got:\n%s", summary)
	}
}

func TestProjectDocsReservesMemoryBudget(t *testing.T) {
	projDir := t.TempDir()
	globalDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte(strings.Repeat("A", 7900)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "CLAUDE.md"), []byte(strings.Repeat("C", 7900)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "GOCODE.md"), []byte(strings.Repeat("G", 7900)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".gocode"), 0o755); err != nil {
		t.Fatal(err)
	}
	memText := "- IMPORTANT_MEMORY_ENTRY: run go test ./..."
	if err := os.WriteFile(filepath.Join(projDir, ".gocode", "MEMORY.md"), []byte(memText), 0o644); err != nil {
		t.Fatal(err)
	}

	docs := LoadProjectDocsWithGlobal(projDir, globalDir)
	foundMem := false
	for _, doc := range docs {
		if doc.Scope == "memory" && strings.Contains(doc.Content, "IMPORTANT_MEMORY_ENTRY") {
			foundMem = true
		}
	}
	if !foundMem {
		t.Fatalf("expected .gocode/MEMORY.md preserved despite large project docs, got %+v", docs)
	}
}

func TestCalibrationAppliesToTailAndResetsUsageOnSwitch(t *testing.T) {
	c := New(10000, "")
	// First sample initializes calibratedFactor directly instead of blending with 1.0.
	c.RecordCalibrationFromUsage(500, llm.Usage{CacheReadTokens: 600, CacheWriteTokens: 400}) // ratio = 2.0
	if got := c.effectiveFactor(); got != 2.0 {
		t.Fatalf("first calibration factor = %v, want 2.0", got)
	}
	// Second sample smooths via EMA (0.6*2.0 + 0.4*1.0 = 1.6).
	c.RecordCalibrationFromUsage(500, llm.Usage{InputTokens: 500})
	if got := c.effectiveFactor(); got < 1.59 || got > 1.61 {
		t.Fatalf("EMA calibration factor = %v, want ~1.6", got)
	}

	// Tail estimate must be multiplied by calibratedFactor (1.6).
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "hi"},
		{Role: llm.RoleUser, Content: strings.Repeat("a", 400)}, // ~100 + 4 = 104 est tokens
	}
	c.RecordUsage(llm.Usage{InputTokens: 1000}, 1)
	st := c.Stats("", msgs, nil)
	if st.Source != "usage+tail" || st.UsedTokens < 1160 || st.UsedTokens > 1175 {
		t.Fatalf("expected calibrated usage+tail (~1166), got %+v", st)
	}

	// ResetUsage clears server usage snapshot while keeping provider calibration.
	c.ResetUsage()
	st2 := c.Stats("", msgs, nil)
	if st2.Source != "estimate" || c.effectiveFactor() < 1.59 || c.effectiveFactor() > 1.61 {
		t.Fatalf("expected ResetUsage to clear server usage and preserve calibration, got st=%+v factor=%v", st2, c.effectiveFactor())
	}
}
