package tui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"gocode/internal/agent"
	"gocode/internal/contextctl"
	"gocode/internal/llm"
	"gocode/internal/security"
	"gocode/internal/session"
	"gocode/internal/tools"
)

func renderFrame(m *model, w, h int) tea.View {
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return m.View()
}

func renderTranscriptText(m *model, w int) string {
	return strings.Join(m.transcriptLines(max(44, w-1)), "\n")
}

func TestSingleColumnClaudeStyleAndApproval(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	m.ctxStats = contextctl.Stats{UsedTokens: 12000, Budget: 60000, Percent: 20, Source: "usage+tail"}
	m.addTranscript("❯ hi")
	m.ingestEvent(agent.Event{Kind: agent.EventText, Text: "Hello!"})
	m.ingestEvent(agent.Event{Kind: agent.EventContext, Context: m.ctxStats, Usage: llm.Usage{OutputTokens: 200}, Elapsed: 500 * time.Millisecond})
	m.ingestEvent(agent.Event{Kind: agent.EventToolStart, Tool: "edit_file", Input: json.RawMessage(`{"path":"a.go"}`)})
	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Tool: "edit_file", Output: "updated a.go", Elapsed: 100 * time.Millisecond})

	v := renderFrame(m, 130, 30)
	frame := v.Content
	transcript := renderTranscriptText(m, 130)
	if !strings.Contains(transcript, "Welcome to Go Code!") || !strings.Contains(transcript, "Hello!") || !strings.Contains(transcript, "edit_file") {
		t.Fatalf("transcript missing expected content:\n%s", transcript)
	}
	if !strings.Contains(frame, "12k/60k (20%)") || !strings.Contains(frame, "Out: 400.0 t/s") {
		t.Fatalf("inline view missing expected statusline content:\n%s", frame)
	}
	if v.AltScreen || v.MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("expected inline mode (!AltScreen + MouseModeCellMotion for wheel history scrolling), got alt=%t mouse=%v", v.AltScreen, v.MouseMode)
	}

	m.setInput("你好")
	idleView := renderFrame(m, 100, 26)
	if idleView.Cursor == nil || idleView.Cursor.Shape != tea.CursorBlock || !idleView.Cursor.Blink {
		t.Fatalf("expected blinking block cursor for IME, got %+v", idleView.Cursor)
	}
	// Full-height frame with bottom panel pinned: status, hint, rule, prompt,
	// rule occupy the last 5 rows, so the prompt sits at row height-2.
	if idleView.Cursor.Position.X != 6 || idleView.Cursor.Position.Y != 24 {
		t.Fatalf("expected cursor at (6,24), got (%d,%d)", idleView.Cursor.Position.X, idleView.Cursor.Position.Y)
	}

	reply := make(chan tools.ApprovalDecision, 1)
	m.pendingAppr = &ApprovalPrompt{
		Req:   tools.ApprovalRequest{Tool: "edit_file", Target: "a.go", Reason: "file modification", Diff: "--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,1 @@\n-old\n+new\n"},
		Reply: reply,
	}
	m.overlay = overlayApprove
	apprFrame := renderFrame(m, 100, 26).Content
	if !strings.Contains(apprFrame, "APPROVAL REQUIRED") || !strings.Contains(apprFrame, "+new") {
		t.Fatalf("approval frame missing diff:\n%s", apprFrame)
	}
	if !strings.Contains(apprFrame, "Auto mode") || !strings.Contains(apprFrame, "Shift+Tab") {
		t.Fatalf("approval frame missing mode hints:\n%s", apprFrame)
	}
	m.resolveApproval(tools.ApprovalDecision{Allow: false, Feedback: "keep old"})
	dec := <-reply
	if dec.Allow || dec.Feedback != "keep old" {
		t.Fatalf("unexpected approval decision: %+v", dec)
	}

	modeHints := map[security.Mode]string{
		security.ModePlan:     "plan mode on",
		security.ModeAsk:      "ask permissions on",
		security.ModeAutoEdit: "accept edits on",
		security.ModeAuto:     "auto permissions on",
		security.ModeYolo:     "bypass permissions on",
	}
	for md, want := range modeHints {
		m.overlay = overlayNone
		m.mode = md
		f := renderFrame(m, 110, 26).Content
		if !strings.Contains(f, want) || !strings.Contains(f, "(shift+tab to cycle)") {
			t.Fatalf("mode %s hint %q missing from frame:\n%s", md, want, f)
		}
	}
}

func TestInputAnchoredToBottomOfVisibleTerminal(t *testing.T) {
	for _, size := range [][2]int{{100, 30}, {80, 20}, {60, 14}} {
		w, h := size[0], size[1]
		m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
		m.setInput("hi")
		v := renderFrame(m, w, h)
		lines := strings.Split(v.Content, "\n")
		if len(lines) != h {
			t.Fatalf("%dx%d: expected full-height frame of %d rows, got %d", w, h, h, len(lines))
		}
		if !strings.Contains(lines[h-2], "❯") || !strings.Contains(lines[h-2], "hi") || !strings.Contains(lines[h-1], "─") {
			t.Fatalf("%dx%d: expected input bar on the last rows, got:\n%q", w, h, lines[max(0, h-6):])
		}
		if v.Cursor == nil || v.Cursor.Position.Y != h-2 {
			t.Fatalf("%dx%d: expected cursor on input row %d, got %+v", w, h, h-2, v.Cursor)
		}
		if h >= 20 && !strings.Contains(strings.Join(lines[:min(14, h)], "\n"), "Welcome to Go Code!") {
			t.Fatalf("%dx%d: expected fixed welcome header on top:\n%s", w, h, v.Content)
		}
	}

	// Middle viewport fills top-down, then keeps the latest rows visible while
	// older history stays reachable via PgUp/PgDn or the mouse wheel; the
	// header and bottom input bar stay fixed.
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	m.setInput("hi")
	renderFrame(m, 100, 30)
	capacity := m.viewportHeight()
	total := capacity + 10
	for i := 0; i < total; i++ {
		m.addTranscript("L" + strconv.Itoa(i))
	}
	hasLine := func(content, want string) bool {
		for _, l := range strings.Split(content, "\n") {
			if strings.TrimSpace(l) == want {
				return true
			}
		}
		return false
	}
	v := renderFrame(m, 100, 30)
	lines := strings.Split(v.Content, "\n")
	if len(lines) != 30 {
		t.Fatalf("expected full-height frame, got %d rows", len(lines))
	}
	top := strings.Join(lines[:8], "\n")
	if !strings.Contains(top, "Welcome to Go Code!") {
		t.Fatalf("fixed header missing after scroll:\n%s", top)
	}
	if !hasLine(v.Content, "L10") || !hasLine(v.Content, "L"+strconv.Itoa(total-1)) {
		t.Fatalf("expected newest transcript lines in viewport:\n%s", v.Content)
	}
	if hasLine(v.Content, "L0") {
		t.Fatalf("oldest line should be scrolled out of the bottom view:\n%s", v.Content)
	}
	if !strings.Contains(lines[28], "❯") || !strings.Contains(lines[29], "─") || v.Cursor == nil || v.Cursor.Position.Y != 28 {
		t.Fatalf("bottom input bar should stay fixed at the bottom:\n%s", v.Content)
	}
	// PgUp scrolls back through history without dropping any message.
	_, _ = m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyPgUp})
	v = renderFrame(m, 100, 30)
	if !hasLine(v.Content, "L0") || !hasLine(v.Content, "L"+strconv.Itoa(capacity-1)) {
		t.Fatalf("PgUp should reveal older history in the viewport:\n%s", v.Content)
	}
	if !strings.Contains(v.Content, "history +10 lines") {
		t.Fatalf("expected scroll indicator hint while browsing history:\n%s", v.Content)
	}
	lines = strings.Split(v.Content, "\n")
	if !strings.Contains(strings.Join(lines[:8], "\n"), "Welcome to Go Code!") || !strings.Contains(lines[28], "❯") || !strings.Contains(lines[29], "─") || v.Cursor == nil || v.Cursor.Position.Y != 28 {
		t.Fatalf("header and bottom bar should stay fixed while scrolling:\n%s", v.Content)
	}
	// PgDn returns to the latest output.
	_, _ = m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyPgDown})
	v = renderFrame(m, 100, 30)
	if m.scrollOffset != 0 || !hasLine(v.Content, "L"+strconv.Itoa(total-1)) {
		t.Fatalf("PgDown should return to latest output (offset=%d):\n%s", m.scrollOffset, v.Content)
	}

	// Slash autocomplete expands above the input; the input stays at the bottom.
	ms := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	ms.setInput("/")
	vs := renderFrame(ms, 100, 28)
	sl := strings.Split(vs.Content, "\n")
	if len(sl) != 28 || !strings.Contains(sl[26], "❯") || !strings.Contains(sl[27], "─") || vs.Cursor == nil || vs.Cursor.Position.Y != 26 {
		t.Fatalf("slash menu should render above bottom-anchored input, got:\n%s", strings.Join(sl[max(0, len(sl)-12):], "\n"))
	}
}

func TestCtrlLRedrawKeepsTranscript(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	renderFrame(m, 100, 30)
	m.addTranscript("❯ earlier question")
	m.ingestEvent(agent.Event{Kind: agent.EventText, Text: "earlier answer"})
	m.printQueue = nil
	m.needClearScreen = false

	_, _ = m.handleKeyPress(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl})
	if !m.needClearScreen {
		t.Fatal("expected Ctrl+L to trigger a clear-screen redraw")
	}
	v := renderFrame(m, 100, 30)
	lines := strings.Split(v.Content, "\n")
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"Welcome to Go Code!", "earlier question", "earlier answer"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Ctrl+L frame missing %q:\n%s", want, joined)
		}
	}
	if len(lines) != 30 || !strings.Contains(lines[len(lines)-1], "─") {
		t.Fatalf("frame misaligned after Ctrl+L:\n%s", v.Content)
	}
}

func TestPowerlineStatusLineAndGitBranch(t *testing.T) {
	repo := t.TempDir()
	gitDir := filepath.Join(repo, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/feat/statusline\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(repo, "sub", "dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: subDir}, NewChannels())
	if m.gitBranch != "feat/statusline" {
		t.Fatalf("detectGitBranch(subDir) = %q, want feat/statusline", m.gitBranch)
	}
	m.ctxStats = contextctl.Stats{UsedTokens: 62000, Budget: 1000000, Percent: 6, Source: "usage+tail"}
	m.outTPS = 409.7
	m.mode = security.ModeYolo

	frame := renderFrame(m, 120, 26).Content
	for _, want := range []string{
		"Model: deepseek-chat",
		"⎇ feat/statusline",
		"Context:",
		"█",
		"▒▒",
		"62k/1M (6%)",
		"Out: 409.7 t/s",
		"bypass permissions on",
		"(shift+tab to cycle)",
		"\uE0B6", "\uE0B0", "\uE0B4",
	} {
		if !strings.Contains(frame, want) {
			t.Fatalf("statusline frame missing %q:\n%s", want, frame)
		}
	}

	narrow := m.renderStatusLine(70)
	if displayWidth(narrow) > 70 {
		t.Fatalf("narrow statusline overflowed width 70: got %d", displayWidth(narrow))
	}
}

func TestSlashAutocompleteMenu(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	m.mode = security.ModeAuto

	m.setInput("/")
	frame := renderFrame(m, 110, 28).Content
	if !strings.Contains(frame, "/mode ›") || !strings.Contains(frame, "/session ›") || !strings.Contains(frame, "Tab:补全") {
		t.Fatalf("slash menu missing expected submenu items:\n%s", frame)
	}
	if opts := m.activeSlashMenu(); len(opts) != 8 {
		t.Fatalf("expected compact 8-item primary menu, got %d: %+v", len(opts), opts)
	}

	m.setInput("/yo")
	if opts := m.activeSlashMenu(); len(opts) != 1 || opts[0].cmd != "/yolo" {
		t.Fatalf("expected '/yo' to match /yolo, got %+v", opts)
	}
	m.setInput("/re")
	reOpts := m.activeSlashMenu()
	if len(reOpts) != 2 || reOpts[0].cmd != "/resume" || reOpts[1].cmd != "/rename" {
		t.Fatalf("expected '/re' to match /resume and /rename, got %+v", reOpts)
	}

	m.enterSubmenu("mode")
	if m.ta.Value() != "/mode " || m.slashIdx != 3 {
		t.Fatalf("enterSubmenu(mode) expected input='/mode ' idx=3 (auto), got %q idx=%d", m.ta.Value(), m.slashIdx)
	}
	modeView := renderFrame(m, 110, 28)
	if !strings.Contains(modeView.Content, "权限模式") || !strings.Contains(modeView.Content, "YOLO") || !strings.Contains(modeView.Content, "[当前]") || !strings.Contains(modeView.Content, "返回上级") {
		t.Fatalf("'/mode ' submenu missing expected header/badges/current tag:\n%s", modeView.Content)
	}
	if modeView.Cursor == nil || modeView.Cursor.Position.X != 8 {
		t.Fatalf("expected cursor at col 8 on '/mode ', got %+v", modeView.Cursor)
	}
	m.backToPrimaryMenu()
	if m.ta.Value() != "/" || m.slashIdx != 0 {
		t.Fatalf("backToPrimaryMenu from mode expected '/' idx=0, got %q idx=%d", m.ta.Value(), m.slashIdx)
	}

	m.enterSubmenu("session")
	sessFrame := renderFrame(m, 110, 28).Content
	if !strings.Contains(sessFrame, "会话管理") || !strings.Contains(sessFrame, "/resume") || !strings.Contains(sessFrame, "/clear") {
		t.Fatalf("'/session ' submenu missing expected items:\n%s", sessFrame)
	}
	if opts := m.activeSlashMenu(); len(opts) != 4 {
		t.Fatalf("expected 4 session sub-options, got %d", len(opts))
	}
	m.backToPrimaryMenu()
	if m.ta.Value() != "/" || m.slashIdx != 1 {
		t.Fatalf("backToPrimaryMenu from session expected '/' idx=1, got %q idx=%d", m.ta.Value(), m.slashIdx)
	}

	m.slashDismissed = true
	if len(m.activeSlashMenu()) != 0 {
		t.Fatal("expected dismissed menu to stay hidden")
	}

	if got := FormatToolCall("move_file", json.RawMessage(`{"source":"a.go","destination":"b.go"}`)); !strings.Contains(got, "a.go -> b.go") {
		t.Fatalf("FormatToolCall(move_file) = %q", got)
	}
	if got := FormatToolCall("todo_write", json.RawMessage(`{"todos":[{"id":"1"},{"id":"2"}]}`)); !strings.Contains(got, "2 items") {
		t.Fatalf("FormatToolCall(todo_write) = %q", got)
	}
	if got := FormatToolCall("mcp_helper", json.RawMessage(`{"action":"read_resource","server":"fs"}`)); !strings.Contains(got, "read_resource fs") {
		t.Fatalf("FormatToolCall(mcp_helper) = %q", got)
	}
}

func TestAskUserClaudeStyleOverlay(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())

	m.openAskPrompt(agent.PendingAsk{
		CallID: "c1",
		Request: tools.AskUserRequest{
			Question: "Which storage backend should we use?",
			Context:  "SQLite is zero-config for local CLI runs.",
			Options:  []string{"PostgreSQL", "SQLite (Recommended)"},
		},
	}, nil)
	if m.askCursor != 1 {
		t.Fatalf("expected cursor to default to recommended index 1, got %d", m.askCursor)
	}
	frame := renderFrame(m, 110, 28).Content
	if !strings.Contains(frame, "ASK USER") || !strings.Contains(frame, "★") || !strings.Contains(frame, "其他（自定义输入") {
		t.Fatalf("ask overlay missing expected elements:\n%s", frame)
	}

	m.handleAskKey(tea.KeyPressMsg{Code: tea.KeyDown})
	if m.askCursor != 2 {
		t.Fatalf("expected cursor on Other row (2), got %d", m.askCursor)
	}
	for _, r := range "DuckDB" {
		m.handleAskKey(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	customView := renderFrame(m, 110, 28)
	if !strings.Contains(customView.Content, "其他（自定义输入）: DuckDB") || customView.Cursor == nil || customView.Cursor.Shape != tea.CursorBlock {
		t.Fatalf("expected custom input text and block cursor:\n%s", customView.Content)
	}
	ans, canceled := m.handleAskKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if canceled || ans != "DuckDB" {
		t.Fatalf("expected custom answer 'DuckDB', got ans=%q canceled=%t", ans, canceled)
	}

	if _, canceled = m.handleAskKey(tea.KeyPressMsg{Code: tea.KeyEsc}); !canceled {
		t.Fatal("expected Esc to cancel clarification")
	}
	if _, canceled = m.handleAskKey(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); !canceled {
		t.Fatal("expected Ctrl+C to cancel clarification")
	}

	m.openAskPrompt(agent.PendingAsk{
		CallID: "c2",
		Request: tools.AskUserRequest{
			Question:    "Enable features?",
			Options:     []string{"Auth", "Metrics"},
			Recommended: "Auth",
			MultiSelect: true,
		},
	}, nil)
	multiFrame := renderFrame(m, 110, 28).Content
	if !strings.Contains(multiFrame, "ASK USER (多选)") || !strings.Contains(multiFrame, "[推荐]") {
		t.Fatalf("multi-select frame missing expected badges:\n%s", multiFrame)
	}
	m.handleAskKey(tea.KeyPressMsg{Code: tea.KeySpace})
	m.handleAskKey(tea.KeyPressMsg{Code: tea.KeyDown})
	m.handleAskKey(tea.KeyPressMsg{Code: tea.KeySpace})
	m.handleAskKey(tea.KeyPressMsg{Code: tea.KeyDown})
	for _, r := range "Audit" {
		m.handleAskKey(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	ans, canceled = m.handleAskKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if canceled || ans != "Auth, Metrics, Audit" {
		t.Fatalf("expected multi-select + custom 'Auth, Metrics, Audit', got ans=%q canceled=%t", ans, canceled)
	}

	m.openAskPrompt(agent.PendingAsk{
		CallID:  "c3",
		Request: tools.AskUserRequest{Question: "Proceed?", Default: "yes"},
	}, nil)
	ans, canceled = m.handleAskKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if canceled || ans != "yes" {
		t.Fatalf("expected default fallback 'yes', got ans=%q canceled=%t", ans, canceled)
	}
}

func TestThinkingFoldedAndDimmedDisplay(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-reasoner", Provider: "anthropic", Workdir: "."}, NewChannels())
	renderFrame(m, 120, 28)
	m.ingestEvent(agent.Event{
		Kind: agent.EventThinking,
		Text: "Step 1: inspect tui.go\nStep 2: verify hidden detail line\nStep 3: finalize",
	})
	m.ingestEvent(agent.Event{
		Kind: agent.EventText,
		Text: "<think>inline line 1\ninline secret thought</think>\nVisible answer!",
	})

	collapsed := renderTranscriptText(m, 120)
	if !strings.Contains(collapsed, ansiDim) || !strings.Contains(collapsed, "▸ Thinking") || !strings.Contains(collapsed, "(3 lines · 73 chars)") || !strings.Contains(collapsed, "[Ctrl+T 展开]") {
		t.Fatalf("expected dimmed collapsed thinking summary in transcript:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "verify hidden detail line") || strings.Contains(collapsed, "inline secret thought") {
		t.Fatalf("expected inner thinking lines to remain collapsed by default:\n%s", collapsed)
	}
	if !strings.Contains(collapsed, "Visible answer!") || strings.Contains(collapsed, "<think>") {
		t.Fatalf("expected clean answer without raw <think> tags:\n%s", collapsed)
	}

	m.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	expanded := renderTranscriptText(m, 120)
	if !strings.Contains(expanded, "▾ Thinking") || !strings.Contains(expanded, "(3 lines · 73 chars)") || !strings.Contains(expanded, "[Ctrl+T 折叠]") || !strings.Contains(expanded, "│ ") {
		t.Fatalf("expected expanded thinking header and guide bar:\n%s", expanded)
	}
	if !strings.Contains(expanded, "verify hidden detail line") || !strings.Contains(expanded, "inline secret thought") {
		t.Fatalf("expected expanded thinking body lines:\n%s", expanded)
	}

	m.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	recollapsed := renderTranscriptText(m, 120)
	if strings.Contains(recollapsed, "verify hidden detail line") {
		t.Fatalf("expected thinking lines to collapse again:\n%s", recollapsed)
	}

	store, err := session.NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("Replay test")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendMessage(llm.Message{
		Role:     llm.RoleAssistant,
		Thinking: "replayed line 1\nreplayed line 2",
		Content:  "replayed answer",
	}); err != nil {
		t.Fatal(err)
	}
	m.replayTranscript(sess)
	replayed := renderTranscriptText(m, 120)
	if !strings.Contains(replayed, "▸ Thinking") || !strings.Contains(replayed, "(2 lines") || strings.Contains(replayed, "replayed line 2") || !strings.Contains(replayed, "replayed answer") {
		t.Fatalf("expected replayed thinking collapsed and answer shown:\n%s", replayed)
	}
}

func TestReadlineComposerAndPaste(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	renderFrame(m, 90, 26)

	// Multi-line bracketed paste inserts into textarea without submitting.
	m.Update(tea.PasteMsg{Content: "line1\nline2"})
	if m.ta.Value() != "line1\nline2" || m.ta.LineCount() != 2 {
		t.Fatalf("expected 2-line pasted content, got val=%q lines=%d", m.ta.Value(), m.ta.LineCount())
	}

	// Cursor remains a blinking block positioned on line 2 of textarea.
	v := renderFrame(m, 90, 26)
	if v.Cursor == nil || v.Cursor.Shape != tea.CursorBlock || !v.Cursor.Blink {
		t.Fatalf("expected blinking block cursor on pasted multi-line composer, got %+v", v.Cursor)
	}
	if v.Cursor.Position.X != 7 { // "  line2" -> X=7
		t.Fatalf("expected cursor X=7 on line2, got %d", v.Cursor.Position.X)
	}
}

func TestMarkdownAndLiveToolAndTodoRendering(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	renderFrame(m, 110, 32)
	m.ingestEvent(agent.Event{
		Kind: agent.EventText,
		Text: "## Summary\n- Checked `tui.go` with **bold** highlight\n> quoted note\n```go\nfmt.Println(\"ok\")\n```\n| 排名 | 话题 | 热度 |\n|---|---|---:|\n| 1 | 热搜测试 | 120万 |",
	})
	transcript := renderTranscriptText(m, 110)
	for _, want := range []string{"Summary", "• ", "tui.go", "bold", "┃ ", "┌─ go", "fmt.Println", "└─", "┌", "┬", "┐", "排名", "热搜测试", "120万", "└", "┴", "┘"} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("markdown transcript missing %q:\n%s", want, transcript)
		}
	}
	if strings.Contains(transcript, "## Summary") || strings.Contains(transcript, "```go") || strings.Contains(transcript, "|---|---|") {
		t.Fatalf("expected raw markdown syntax/table separator to be formatted:\n%s", transcript)
	}
	// Code block lines must NOT have "│ " prefix so mouse-selecting code copies cleanly.
	for _, line := range strings.Split(transcript, "\n") {
		if strings.Contains(line, "fmt.Println") && strings.Contains(line, "│") {
			t.Fatalf("code line should not contain box border char for clean copy: %q", line)
		}
	}

	m.running = true
	m.maxSteps = 120
	m.startedAt = time.Now().Add(-2 * time.Second)
	m.ingestEvent(agent.Event{Kind: agent.EventToolStart, Step: 4, Tool: "read_file", Input: json.RawMessage(`{"path":"internal/tui/tui.go"}`)})
	runningFrame := renderFrame(m, 110, 32).Content
	if !strings.Contains(runningFrame, "Running") || !strings.Contains(runningFrame, "read_file") || !strings.Contains(runningFrame, "internal/tui/tui.go") || !strings.Contains(runningFrame, "step 4/120") {
		t.Fatalf("expected live running tool indicator:\n%s", runningFrame)
	}
	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Tool: "read_file", Output: "ok"})
	m.ingestEvent(agent.Event{Kind: agent.EventToolStart, Tool: "todo_write", Input: json.RawMessage(`{"todos":[{"id":"1"}]}`)})
	m.ingestEvent(agent.Event{
		Kind:  agent.EventToolEnd,
		Tool:  "todo_write",
		Input: json.RawMessage(`{"todos":[{"id":"1","content":"Audit TUI","status":"completed"},{"id":"2","content":"Polish composer","status":"in_progress"},{"id":"3","content":"Ship release","status":"pending"}]}`),
	})
	m.running = false
	todoFrame := renderFrame(m, 110, 32).Content
	todoTranscript := renderTranscriptText(m, 110)
	if strings.Contains(todoTranscript, "Update Todos") || strings.Contains(todoTranscript, "Audit TUI") {
		t.Fatalf("expected active todos to stay out of transcript until completed:\n%s", todoTranscript)
	}
	for _, want := range []string{"Tasks", "1/3", "━━━", "Polish composer"} {
		if !strings.Contains(todoFrame, want) {
			t.Fatalf("expected todo drawer element %q in bottom frame:\n%s", want, todoFrame)
		}
	}
	if strings.Contains(todoTranscript, "todo_write(") || strings.Contains(todoTranscript, "[high]") {
		t.Fatalf("expected clean Claude Code task rendering without raw tool call or [high] noise:\n%s", todoTranscript)
	}

	if res := FormatToolResult("1\tpackage tools\n2\tfunc x() {}", false, 0); strings.Contains(res, "\t") {
		t.Fatalf("expected tabs sanitized from FormatToolResult: %q", res)
	}
	if wfRes := FormatToolResult("URL: https://example.com (status 200)\n\nHeadline today\nMore text", false, 0); !strings.Contains(wfRes, "status 200 · Headline today") || strings.Contains(wfRes, "example.com") {
		t.Fatalf("expected web_fetch summary to skip redundant URL line: %q", wfRes)
	}

	m.toggleTasks()
	collapsedTodoFrame := renderFrame(m, 110, 32).Content
	if !strings.Contains(collapsedTodoFrame, "○ 1/3 tasks") || !strings.Contains(collapsedTodoFrame, "(/tasks)") {
		t.Fatalf("expected collapsed single-line todo summary:\n%s", collapsedTodoFrame)
	}
	m.toggleTasks()

	allDoneInput := json.RawMessage(`{"todos":[{"id":"1","content":"Audit TUI","status":"completed"},{"id":"2","content":"Polish composer","status":"completed"},{"id":"3","content":"Ship release","status":"completed"}]}`)
	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Tool: "todo_write", Input: allDoneInput})
	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Tool: "todo_write", Input: allDoneInput})
	doneTranscript := renderTranscriptText(m, 110)
	for _, want := range []string{"Update Todos", "(3/3)", "⎿", paint("○ ", ansiBGreen), ansiStrike, "Audit TUI", "Polish composer", "Ship release"} {
		if !strings.Contains(doneTranscript, want) {
			t.Fatalf("expected archived completed todo element %q in transcript:\n%s", want, doneTranscript)
		}
	}
	if strings.Count(doneTranscript, "Update Todos") != 1 {
		t.Fatalf("expected single archived todo snapshot without duplicates:\n%s", doneTranscript)
	}
	if len(m.todos) != 0 {
		t.Fatalf("expected bottom todos cleared after completion, got %d", len(m.todos))
	}
	doneFrame := renderFrame(m, 110, 32).Content
	if strings.Contains(doneFrame, "/tasks 折叠") || strings.Contains(doneFrame, "tasks completed") {
		t.Fatalf("expected bottom todo drawer removed after completion:\n%s", doneFrame)
	}

	store, err := session.NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("Todo replay")
	if err != nil {
		t.Fatal(err)
	}
	todoArgs := json.RawMessage(`{"todos":[{"id":"1","content":"Step A","status":"completed"},{"id":"2","content":"Step B","status":"in_progress"}]}`)
	_ = sess.AppendMessage(llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "t1", Name: "todo_write", Input: todoArgs}}})
	_ = sess.AppendMessage(llm.Message{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "t1", Name: "todo_write", Content: "todos updated (2 total)"}}})
	m.replayTranscript(sess)
	replayedTodo := renderTranscriptText(m, 110)
	if strings.Contains(replayedTodo, "Update Todos") || strings.Contains(replayedTodo, "todos updated (2 total)") {
		t.Fatalf("expected active replayed todos not duplicated in transcript:\n%s", replayedTodo)
	}
	if len(m.todos) != 2 || m.todos[1].Content != "Step B" {
		t.Fatalf("expected active replayed todos in bottom drawer, got %+v", m.todos)
	}

	doneTodoArgs := json.RawMessage(`{"todos":[{"id":"1","content":"Step A","status":"completed"},{"id":"2","content":"Step B","status":"completed"}]}`)
	_ = sess.AppendMessage(llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "t2", Name: "todo_write", Input: doneTodoArgs}}})
	_ = sess.AppendMessage(llm.Message{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{ToolCallID: "t2", Name: "todo_write", Content: "todos updated (2 total)"}}})
	m.replayTranscript(sess)
	replayedDone := renderTranscriptText(m, 110)
	if !strings.Contains(replayedDone, "Update Todos") || !strings.Contains(replayedDone, "Step B") || len(m.todos) != 0 {
		t.Fatalf("expected completed replayed todos archived to transcript and cleared from drawer (todos=%d):\n%s", len(m.todos), replayedDone)
	}

	m.resumeItems = []session.Summary{
		{ID: "s111", Title: "Fix parser bug", Messages: 4, UpdatedAt: time.Now()},
		{ID: "s222", Title: "Refactor TUI layout", Messages: 8, UpdatedAt: time.Now()},
	}
	m.resumeFilter = "tui"
	m.overlay = overlayResume
	resumeFrame := renderFrame(m, 110, 32).Content
	if !strings.Contains(resumeFrame, "Refactor TUI layout") || strings.Contains(resumeFrame, "Fix parser bug") {
		t.Fatalf("expected filtered resume overlay:\n%s", resumeFrame)
	}
}

func TestTurnDoneDrainsQueuedEventsAndCopyCommands(t *testing.T) {
	ch := NewChannels()
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, ch)
	renderFrame(m, 110, 28)

	// Simulate final EventText still sitting in ch.Events when turnDoneMsg arrives.
	ch.Events <- agent.Event{Kind: agent.EventText, Text: "Final answer!\n```go\nprintln(\"hi\")\n```"}
	m.Update(turnDoneMsg{res: agent.TurnResult{Steps: 2, Duration: 1500 * time.Millisecond, Usage: llm.Usage{InputTokens: 100, OutputTokens: 20}}})

	transcript := renderTranscriptText(m, 110)
	ansIdx := strings.Index(transcript, "Final answer!")
	statIdx := strings.Index(transcript, "2 step(s)")
	if ansIdx < 0 || statIdx < 0 || ansIdx > statIdx {
		t.Fatalf("expected Final answer before stats footer (ansIdx=%d statIdx=%d):\n%s", ansIdx, statIdx, transcript)
	}

	// Verify /copy and /copy code extract clean raw text without ANSI or borders.
	origWrite := writeClipboard
	defer func() { writeClipboard = origWrite }()
	var copied string
	writeClipboard = func(text string) error {
		copied = text
		return nil
	}

	m.handleSlash("/copy")
	if !strings.Contains(copied, "Final answer!") || strings.Contains(copied, "● ") {
		t.Fatalf("unexpected /copy output: %q", copied)
	}
	m.handleSlash("/copy code")
	if copied != `println("hi")` {
		t.Fatalf("unexpected /copy code output: %q", copied)
	}
}

func TestInlineProgramStartupAndCursor(t *testing.T) {
	var out strings.Builder
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	p := tea.NewProgram(
		m,
		tea.WithInput(strings.NewReader("")),
		tea.WithOutput(&out),
		tea.WithWindowSize(140, 40),
		tea.WithEnvironment([]string{"TERM=xterm-256color"}),
	)
	go func() {
		time.Sleep(80 * time.Millisecond)
		p.Quit()
	}()
	if _, err := p.Run(); err != nil {
		t.Fatal(err)
	}
	raw := out.String()
	// Must render banner and full-width rule (138 dashes for width=140), and
	// reposition the cursor back onto the prompt line (not left at (0,0)).
	if !strings.Contains(raw, "Welcome to Go Code!") {
		t.Fatalf("expected Welcome banner in startup output:\n%q", raw)
	}
	if !strings.Contains(raw, strings.Repeat("─", 138)) {
		t.Fatalf("expected full-width 138-char divider in startup output:\n%q", raw)
	}
	idx := strings.Index(raw, "╰")
	if idx < 0 {
		t.Fatalf("missing welcome box bottom border")
	}
	afterBanner := raw[idx:]
	if !strings.Contains(afterBanner, "\x1b[2C") && !strings.Contains(afterBanner, "\x1b[3G") {
		t.Fatalf("expected cursor repositioned to X=2 after Println, got:\n%q", afterBanner)
	}
	t.Logf("AFTER BANNER:\n%q", afterBanner)
}

func assertNoLineExceeds(t *testing.T, label, content string, maxW int) {
	t.Helper()
	for i, line := range strings.Split(content, "\n") {
		if w := displayWidth(line); w > maxW {
			t.Fatalf("%s line %d exceeded width %d (got %d): %q", label, i, maxW, w, line)
		}
	}
}

func TestStrictWidthBoundsAndOverlaySanitization(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-flash", Provider: "anthropic", Workdir: "."}, NewChannels())

	// Very narrow terminal (< 46 cols) must never overflow terminal width.
	v := renderFrame(m, 36, 20)
	assertNoLineExceeds(t, "narrow idle(36)", v.Content, 36)

	m.running = true
	m.activeTool = "bash"
	m.activeToolTarget = strings.Repeat("arg_", 20)
	v = renderFrame(m, 36, 20)
	assertNoLineExceeds(t, "narrow running(36)", v.Content, 36)
	m.running = false

	// Approval overlay with long command/reason and nil pendingAppr guard.
	m.overlay = overlayApprove
	_ = renderFrame(m, 80, 24) // must not panic when pendingAppr == nil
	reply := make(chan tools.ApprovalDecision, 1)
	m.pendingAppr = &ApprovalPrompt{
		Req: tools.ApprovalRequest{
			Tool:    "bash",
			Target:  strings.Repeat("target_", 15),
			Reason:  strings.Repeat("reason_", 10),
			Command: strings.Repeat("echo_hello_", 15),
		},
		Reply: reply,
	}
	m.overlay = overlayApprove
	v = renderFrame(m, 80, 24)
	assertNoLineExceeds(t, "approve(80)", v.Content, 78)

	// Ctrl+C in feedback overlay denies cleanly.
	m.overlay = overlayApproveFeedback
	m.feedbackInput = "partial"
	v = renderFrame(m, 60, 24)
	assertNoLineExceeds(t, "approve-feedback(60)", v.Content, 58)
	m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	dec := <-reply
	if dec.Allow {
		t.Fatalf("expected Ctrl+C in feedback overlay to deny, got %+v", dec)
	}

	// Ask overlay with long option wraps cleanly and keeps cursor aligned.
	m.openAskPrompt(agent.PendingAsk{
		CallID: "c-wrap",
		Request: tools.AskUserRequest{
			Question: "Pick?",
			Options:  []string{strings.Repeat("LongOption_", 8), "Short"},
		},
	}, nil)
	v = renderFrame(m, 60, 24)
	assertNoLineExceeds(t, "ask(60)", v.Content, 58)
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	v = renderFrame(m, 60, 24)
	assertNoLineExceeds(t, "ask-other(60)", v.Content, 58)
	if v.Cursor == nil || v.Cursor.Position.Y < 4 {
		t.Fatalf("expected ask custom cursor below wrapped option rows, got %+v", v.Cursor)
	}
	m.clearAskPrompt()

	// Resume overlay with CJK titles at narrow width must not overflow or misalign.
	m.resumeItems = []session.Summary{
		{ID: "abcdef123456", Title: "这是一个非常长的中文会话标题测试宽度截断对齐", Messages: 12, UpdatedAt: time.Now()},
	}
	m.overlay = overlayResume
	v = renderFrame(m, 70, 24)
	assertNoLineExceeds(t, "resume(70)", v.Content, 68)
	m.overlay = overlayNone

	// Slash menus at narrow width must not overflow.
	m.setInput("/")
	assertNoLineExceeds(t, "slash-primary(60)", renderFrame(m, 60, 24).Content, 58)
	m.enterSubmenu("mode")
	assertNoLineExceeds(t, "slash-mode(60)", renderFrame(m, 60, 24).Content, 58)
	m.enterSubmenu("session")
	assertNoLineExceeds(t, "slash-session(60)", renderFrame(m, 60, 24).Content, 58)
	m.setInput("")

	// Tool outputs with raw terminal escape sequences or CR must be sanitized.
	res := FormatToolResult("progress\r\x1b[2J\x1b[Aclean line\x07\nnext", false, 0)
	if strings.ContainsAny(res, "\r\x07") || strings.Contains(res, "\x1b[2J") || strings.Contains(res, "\x1b[A") {
		t.Fatalf("FormatToolResult did not strip unsafe terminal control sequences: %q", res)
	}
	if !strings.Contains(res, "clean line") {
		t.Fatalf("FormatToolResult lost text after sanitizing: %q", res)
	}
}

func TestRenderEpochAndEventDrainAndResumeBox(t *testing.T) {
	ch := NewChannels()
	m := newModel(context.Background(), Options{
		Model:    "deepseek-flash",
		Provider: "anthropic",
		Workdir:  `D:\Very\Long\Workspace\Path\That\Must\Truncate\Without\Wrapping\go-code`,
	}, ch)
	m.title = "这是一个很长的会话标题用于验证欢迎框不会在内部折行"
	renderFrame(m, 100, 28)

	// Welcome box rows must never wrap internally inside the border:
	// 1 top border + 7 content rows (mascot/info + full-width help row) + 1 bottom border + 1 trailing blank line = 10.
	box := welcomeLines(m, 64)
	if len(box) != 10 {
		t.Fatalf("expected 10 lines from welcomeLines(64) without internal wrap, got %d:\n%s", len(box), strings.Join(box, "\n"))
	}

	// Two consecutive printLineMessages must not cancel out View().Content parity.
	v0 := m.View().Content
	m.Update(tea.KeyPressMsg{}) // no-op
	// Simulate 2 printLineMessage equivalents via renderEpoch increments.
	m.renderEpoch++
	v1 := m.View().Content
	m.renderEpoch++
	v2 := m.View().Content
	if v1 == v0 || v2 == v1 || v2 == v0 {
		t.Fatalf("expected distinct view suffixes across consecutive print epochs to force cursor restore")
	}

	// approvalMsg drains preceding ch.Events before adding approval progress line.
	ch.Events <- agent.Event{Kind: agent.EventToolStart, Step: 2, Tool: "edit_file", Input: json.RawMessage(`{"path":"x.go"}`)}
	m.Update(approvalMsg{
		Req:   tools.ApprovalRequest{Tool: "edit_file", Target: "x.go", Reason: "write"},
		Reply: make(chan tools.ApprovalDecision, 1),
	})
	transcript := renderTranscriptText(m, 100)
	callIdx := strings.Index(transcript, "edit_file")
	waitIdx := strings.Index(transcript, "awaiting approval")
	if callIdx < 0 || waitIdx < 0 || callIdx > waitIdx {
		t.Fatalf("expected EventToolStart drained before awaiting approval (callIdx=%d waitIdx=%d):\n%s", callIdx, waitIdx, transcript)
	}

	// turnDoneMsg clears stale approval overlay.
	m.Update(turnDoneMsg{res: agent.TurnResult{Steps: 2}})
	if m.overlay != overlayNone || m.pendingAppr != nil {
		t.Fatalf("expected turnDoneMsg to clear stale approval overlay, got overlay=%v pending=%v", m.overlay, m.pendingAppr)
	}
}

type stubProvider struct{}

func (stubProvider) Name() string { return "stub" }

func (stubProvider) Complete(_ context.Context, _ llm.Request) (*llm.Response, error) {
	return &llm.Response{}, nil
}

func TestResumeOverlayClearAndCursorRestore(t *testing.T) {
	store, err := session.NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("请帮我写个svg的2d动画")
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendMessage(llm.Message{Role: llm.RoleUser, Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := sess.AppendMessage(llm.Message{Role: llm.RoleAssistant, Content: "ok"}); err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewRegistry(tools.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agent.Options{
		Provider: stubProvider{},
		Tools:    reg,
		Session:  sess,
	})
	if err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	ch := NewChannels()
	m := newModel(context.Background(), Options{
		Agent:    ag,
		Store:    store,
		Model:    "deepseek-flash",
		Provider: "anthropic",
		Workdir:  ".",
	}, ch)
	p := tea.NewProgram(
		m,
		tea.WithInput(strings.NewReader("")),
		tea.WithOutput(&out),
		tea.WithWindowSize(140, 40),
		tea.WithEnvironment([]string{"TERM=xterm-256color"}),
	)
	m.resumeItems = []session.Summary{
		{ID: sess.ID, Title: sess.Title, Messages: 2, UpdatedAt: time.Now()},
	}
	m.overlay = overlayResume
	go func() {
		time.Sleep(80 * time.Millisecond)
		p.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
		time.Sleep(100 * time.Millisecond)
		p.Quit()
	}()
	if _, err := p.Run(); err != nil {
		t.Fatal(err)
	}
	raw := out.String()
	if strings.Contains(raw, "\x1b[H\x1b[2J") {
		t.Fatalf("unexpected raw clear-home escape mixed with Println:\n%q", raw)
	}
	idx := strings.Index(raw, "resumed:")
	if idx < 0 {
		t.Fatalf("expected resumed banner in output:\n%q", raw)
	}
	afterResume := raw[idx:]
	if !strings.Contains(afterResume, "\x1b[2C") && !strings.Contains(afterResume, "\x1b[3G") {
		t.Fatalf("expected cursor repositioned to prompt X=2 after /resume, got:\n%q", afterResume)
	}
}

func TestLiveInputAndQueueWhileRunning(t *testing.T) {
	reg, err := tools.NewRegistry(tools.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mock := &llm.ScriptedMock{
		Model: "mock",
		Turns: []llm.MockTurn{
			{Text: "<final>second turn done</final>"},
		},
	}
	ag, err := agent.New(agent.Options{Provider: mock, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}
	ch := NewChannels()
	m := newModel(context.Background(), Options{
		Agent:    ag,
		Model:    "deepseek-flash",
		Provider: "anthropic",
		Workdir:  ".",
	}, ch)
	renderFrame(m, 100, 28)

	// Simulate active running turn.
	m.running = true
	m.startedAt = time.Now()

	// Typing & pasting into composer must still work while running.
	m.Update(tea.KeyPressMsg{Code: 'h', Text: "h"})
	m.Update(tea.KeyPressMsg{Code: 'i', Text: "i"})
	m.Update(tea.PasteMsg{Content: " follow-up"})
	if m.ta.Value() != "hi follow-up" {
		t.Fatalf("expected composer to accept input while running, got %q", m.ta.Value())
	}
	v := m.View()
	if v.Cursor == nil {
		t.Fatal("expected composer cursor to remain visible while running")
	}

	// Pressing Enter queues the message and renders queue preview.
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.queuedInputs) != 1 || m.queuedInputs[0] != "hi follow-up" || m.ta.Value() != "" {
		t.Fatalf("expected queued message and cleared composer, got queue=%v val=%q", m.queuedInputs, m.ta.Value())
	}
	queuedFrame := renderFrame(m, 100, 28).Content
	if !strings.Contains(queuedFrame, "Queued:") || !strings.Contains(queuedFrame, "hi follow-up") {
		t.Fatalf("expected queued preview rendered above composer, got:\n%s", queuedFrame)
	}

	// Esc on empty input pops queued message back into composer for editing.
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if len(m.queuedInputs) != 0 || m.ta.Value() != "hi follow-up" {
		t.Fatalf("expected Esc to pop queued message back to input, got queue=%v val=%q", m.queuedInputs, m.ta.Value())
	}

	// Instant slash commands work while running, while context-mutating /clear warns safely.
	m.setInput("/think")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.thinkingOpen {
		t.Fatal("expected /think to toggle immediately while running")
	}
	m.setInput("/clear")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !strings.Contains(m.notice, "turn running") {
		t.Fatalf("expected mutating /clear command blocked safely while running, got notice=%q", m.notice)
	}

	// Re-queue and complete turn normally -> auto-dispatches queued prompt.
	m.setInput("run next")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.Update(turnDoneMsg{res: agent.TurnResult{Steps: 1}})
	select {
	case done := <-ch.done:
		if done.err != nil || done.res.Text != "second turn done" {
			t.Fatalf("unexpected auto-dispatched queued turn result: %+v", done)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for auto-dispatched queued turn")
	}
}

func TestToggleThinkingNoDuplicateAndReplaySanitization(t *testing.T) {
	reg, err := tools.NewRegistry(tools.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agent.Options{
		Provider: &llm.ScriptedMock{Model: "mock", Turns: []llm.MockTurn{{Text: "<final>ok</final>"}}},
		Tools:    reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	ch := NewChannels()
	m := newModel(context.Background(), Options{Agent: ag, Model: "deepseek-flash", Provider: "anthropic", Workdir: "."}, ch)
	renderFrame(m, 110, 28)
	m.flushPrintCmd(nil) // drain initial banner printQueue

	// Duplicate consecutive thinking or identical todo_write must not double-append.
	m.ingestEvent(agent.Event{Kind: agent.EventThinking, Text: "line A\nline B"})
	m.ingestEvent(agent.Event{Kind: agent.EventThinking, Text: "line A\nline B"})
	if len(m.entries) != 1 {
		t.Fatalf("expected consecutive duplicate thinking deduped, got %d entries", len(m.entries))
	}
	todoPayload := json.RawMessage(`{"todos":[{"id":"1","content":"Task 1","status":"in_progress"}]}`)
	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Tool: "todo_write", Input: todoPayload})
	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Tool: "todo_write", Input: todoPayload})
	if len(m.entries) != 1 || len(m.todos) != 1 {
		t.Fatalf("expected active todo_write kept only in bottom drawer (entries=%d todos=%d)", len(m.entries), len(m.todos))
	}
	m.flushPrintCmd(nil)

	// Ctrl+T expand + collapse must redraw the viewport without duplicating blocks.
	m.toggleThinking()
	if !m.thinkingOpen || !m.needClearScreen {
		t.Fatalf("expected expand to set thinkingOpen+needClearScreen, got open=%t clear=%t", m.thinkingOpen, m.needClearScreen)
	}
	expandedFrame := renderFrame(m, 110, 28).Content
	if strings.Count(expandedFrame, "line B") != 1 {
		t.Fatalf("expected exactly 1 expanded thinking body in redraw, got:\n%s", expandedFrame)
	}

	m.toggleThinking()
	if m.thinkingOpen || !m.needClearScreen {
		t.Fatalf("expected collapse to clear thinkingOpen and trigger redraw, got open=%t clear=%t", m.thinkingOpen, m.needClearScreen)
	}
	collapsedFrame := renderFrame(m, 110, 28).Content
	if strings.Contains(collapsedFrame, "line B") || !strings.Contains(collapsedFrame, "▸ Thinking") {
		t.Fatalf("expected collapsed thinking redraw to hide body lines, got:\n%s", collapsedFrame)
	}

	// When all tasks are completed (including normalized "COMPLETED "), archive once to transcript
	// and clear the bottom drawer; toggleTasks reports no active tasks.
	completedPayload := json.RawMessage(`{"todos":[{"id":"1","content":"Task 1","status":"COMPLETED "}]}`)
	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Tool: "todo_write", Input: completedPayload})
	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Tool: "todo_write", Input: completedPayload})
	if len(m.entries) != 2 || len(m.todos) != 0 {
		t.Fatalf("expected completed todos archived once and drawer cleared (entries=%d todos=%d)", len(m.entries), len(m.todos))
	}
	if len(m.lastArchivedTodos) != 1 || m.lastArchivedTodos[0].Status != "completed" {
		t.Fatalf("expected parseTodoInput to normalize status, got %+v", m.lastArchivedTodos)
	}
	doneTranscript := renderTranscriptText(m, 110)
	if !strings.Contains(doneTranscript, "(1/1)") || !strings.Contains(doneTranscript, "Task 1") {
		t.Fatalf("expected archived completed task summary in transcript:\n%s", doneTranscript)
	}
	doneFrame := renderFrame(m, 110, 28).Content
	if strings.Contains(doneFrame, "tasks completed") || strings.Contains(doneFrame, "/tasks 折叠") {
		t.Fatalf("expected bottom drawer cleared after completion:\n%s", doneFrame)
	}
	m.toggleTasks()
	if !strings.Contains(m.notice, "no active tasks") {
		t.Fatalf("expected no active tasks notice when all completed, got %q", m.notice)
	}
	m.beginTurn("next turn")
	if len(m.todos) != 0 {
		t.Fatalf("expected completed todos cleared on new turn, got %+v", m.todos)
	}
	<-ch.done
	m.running = false

	// replayTranscript strips [session state] and avoids showing internal Harness nudges as user prompts.
	store, err := session.NewStore(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("Clean replay")
	if err != nil {
		t.Fatal(err)
	}
	_ = sess.AppendMessage(llm.Message{Role: llm.RoleUser, Content: "draw bike\n\n[session state]\nCurrent todo list:\n- [in_progress] (1) x"})
	_ = sess.AppendMessage(llm.Message{Role: llm.RoleUser, Content: "[Harness Evaluator — Critique & Refine Pass]\nReview..."})
	m.replayTranscript(sess)
	replayed := renderTranscriptText(m, 110)
	if strings.Contains(replayed, "[session state]") {
		t.Fatalf("expected [session state] stripped in replay:\n%s", replayed)
	}
	if strings.Contains(replayed, "❯ [Harness Evaluator") {
		t.Fatalf("expected Harness evaluator notice not rendered as user prompt:\n%s", replayed)
	}
	if !strings.Contains(replayed, "draw bike") {
		t.Fatalf("expected actual user message retained in replay:\n%s", replayed)
	}
}

func TestSubagentStatusHeartbeatRenderedAndCleared(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-chat", Provider: "anthropic", Workdir: "."}, NewChannels())
	m.running = true
	m.currentStep = 2
	m.startedAt = time.Now()
	m.ingestEvent(agent.Event{Kind: agent.EventToolStart, Step: 2, Tool: "spawn_subagent", Input: json.RawMessage(`{"role":"Builder","isolation":"worktree"}`)})
	m.ingestEvent(agent.Event{Kind: agent.EventSubagentStatus, Tool: "run_command", Text: "Builder: step 5/25 · run_command"})

	if m.currentStep != 2 {
		t.Fatalf("expected parent step preserved as 2, got %d", m.currentStep)
	}
	line := m.renderRunningLine(120)
	if !strings.Contains(line, "spawn_subagent") || !strings.Contains(line, "Builder: step 5/25 · run_command") {
		t.Fatalf("expected subagent heartbeat in running line, got %q", line)
	}

	m.ingestEvent(agent.Event{Kind: agent.EventToolEnd, Step: 2, Tool: "spawn_subagent", Output: "done"})
	if m.subagentStatus != "" {
		t.Fatalf("expected subagentStatus cleared after tool end, got %q", m.subagentStatus)
	}
}

func TestStreamingDeltasRenderLiveAndClearOnCommit(t *testing.T) {
	m := newModel(context.Background(), Options{Model: "deepseek-flash", Provider: "anthropic", Workdir: "."}, NewChannels())
	m.running = true
	m.currentStep = 1
	m.startedAt = time.Now()

	m.ingestEvent(agent.Event{Kind: agent.EventThinkingDelta, Step: 1, Text: "line1\nline2\nline3\nline4\nline5"})
	if line := m.renderRunningLine(100); !strings.Contains(line, "Thinking... ") {
		t.Fatalf("expected live thinking counter, got %q", line)
	}
	// Even when thinkingOpen is false, streaming thinking shows a compact live tail preview.
	collapsedLive := strings.Join(m.entryLines(80), "\n")
	if !strings.Contains(collapsedLive, "line5") || !strings.Contains(collapsedLive, "earlier lines") {
		t.Fatalf("expected live thinking tail preview when collapsed, got %q", collapsedLive)
	}
	m.thinkingOpen = true
	if joined := strings.Join(m.entryLines(80), "\n"); !strings.Contains(joined, "line1") || !strings.Contains(joined, "line5") {
		t.Fatalf("expected full live thinking rendered when expanded")
	}

	m.ingestEvent(agent.Event{Kind: agent.EventTextDelta, Step: 1, Text: "Hello streaming world"})
	if line := m.renderRunningLine(100); !strings.Contains(line, "Writing...") {
		t.Fatalf("expected Writing... status line during text stream, got %q", line)
	}
	if joined := strings.Join(m.entryLines(80), "\n"); !strings.Contains(joined, "Hello streaming world") {
		t.Fatalf("expected live assistant text rendered in viewport")
	}

	m.ingestEvent(agent.Event{Kind: agent.EventStreamStatus, Step: 1, Text: "write_file · 14.2 KB"})
	if line := m.renderRunningLine(100); !strings.Contains(line, "Generating ") || !strings.Contains(line, "write_file · 14.2 KB") {
		t.Fatalf("expected live tool byte progress, got %q", line)
	}
	if joined := strings.Join(m.entryLines(80), "\n"); !strings.Contains(joined, "write_file · 14.2 KB") {
		t.Fatalf("expected live tool progress rendered inside viewport, got %q", joined)
	}

	m.ingestEvent(agent.Event{Kind: agent.EventThinking, Step: 1, Text: "final thought"})
	m.ingestEvent(agent.Event{Kind: agent.EventText, Step: 1, Text: "final reply"})
	if m.streamThinking != "" || m.streamText != "" || m.streamStatus != "" {
		t.Fatalf("expected live stream buffers cleared on commit, got think=%q text=%q status=%q", m.streamThinking, m.streamText, m.streamStatus)
	}
}
