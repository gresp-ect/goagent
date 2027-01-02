package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gocode/internal/security"
	"gocode/internal/skills"
)

func TestBuiltinToolsAndConditionalExposure(t *testing.T) {
	dir := t.TempDir()
	reg, err := NewRegistry(Options{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	wantCore := map[string]bool{
		"list_files": true, "grep_files": true, "read_file": true,
		"write_file": true, "edit_file": true, "delete_file": true, "move_file": true,
		"run_command": true, "web_fetch": true, "web_search": true,
		"ask_user": true, "todo_write": true,
	}
	specs := reg.Specs()
	if len(specs) != len(wantCore) {
		t.Fatalf("without skills/MCP: got %d tools, want %d", len(specs), len(wantCore))
	}
	for _, s := range specs {
		if !wantCore[s.Name] {
			t.Fatalf("unexpected core tool %q", s.Name)
		}
	}

	// Create a local skill so load_skill becomes visible in Specs().
	skillDir := filepath.Join(dir, ".gocode", "skills", "demo-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo-skill\ndescription: demo\n---\nDo the thing."), 0o644); err != nil {
		t.Fatal(err)
	}
	skReg := skills.Discover(dir)
	regWithSkill, err := NewRegistry(Options{Root: dir, Skills: skReg})
	if err != nil {
		t.Fatal(err)
	}
	specsWithSkill := regWithSkill.Specs()
	if len(specsWithSkill) != len(wantCore)+1 {
		t.Fatalf("with skills: got %d tools, want %d", len(specsWithSkill), len(wantCore)+1)
	}
	out, isErr := regWithSkill.Execute(context.Background(), "load_skill", json.RawMessage(`{"name":"demo-skill"}`))
	if isErr || !strings.Contains(out, "Directory:") || !strings.Contains(out, "Do the thing.") {
		t.Fatalf("load_skill failed: err=%t out=%q", isErr, out)
	}
	out, isErr = regWithSkill.Execute(context.Background(), "load_skill", json.RawMessage(`{"name":"missing"}`))
	if !isErr || !strings.Contains(out, "demo-skill") {
		t.Fatalf("load_skill missing should list available skills: err=%t out=%q", isErr, out)
	}
}

func TestWriteApprovalRejectionWithFeedback(t *testing.T) {
	dir := t.TempDir()
	var gotDiff string
	reg, err := NewRegistry(Options{
		Root: dir,
		OnApprove: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			gotDiff = req.Diff
			return ApprovalDecision{Allow: false, Feedback: "use snake_case"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := reg.Execute(context.Background(), "write_file", json.RawMessage(`{"path":"a.go","content":"package a\n"}`))
	if !isErr || !strings.Contains(out, "use snake_case") {
		t.Fatalf("expected denial with feedback, got err=%t out=%q", isErr, out)
	}
	if !strings.Contains(gotDiff, "+package a") {
		t.Fatalf("expected unified diff in approval request, got %q", gotDiff)
	}
}

func TestFileEditDeleteMoveListReadAndGrep(t *testing.T) {
	dir := t.TempDir()
	reg, err := NewRegistry(Options{
		Root:           dir,
		CommandTimeout: 10 * time.Second,
		Policy:         mustPolicy(t, dir),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// write_file distinguishes created vs updated.
	out, isErr := reg.Execute(ctx, "write_file", json.RawMessage(`{"path":"sub/a.go","content":"  line1\n  line2\n  line1\n"}`))
	if isErr || !strings.Contains(out, "created sub/a.go") {
		t.Fatalf("write_file create: err=%t out=%q", isErr, out)
	}

	// edit_file batch edits + replace_all.
	out, isErr = reg.Execute(ctx, "edit_file", json.RawMessage(`{"path":"sub/a.go","edits":[{"old_text":"line1","new_text":"ONE","replace_all":true},{"old_text":"line2","new_text":"TWO"}]}`))
	if isErr || !strings.Contains(out, "+  ONE") || !strings.Contains(out, "+  TWO") {
		t.Fatalf("edit_file batch: err=%t out=%q", isErr, out)
	}

	// edit_file fuzzy indentation hint on mismatch.
	out, isErr = reg.Execute(ctx, "edit_file", json.RawMessage(`{"path":"sub/a.go","old_text":"TWO","new_text":"two"}`))
	if isErr {
		t.Fatalf("expected substring match to succeed, got %q", out)
	}
	out, isErr = reg.Execute(ctx, "edit_file", json.RawMessage(`{"path":"sub/a.go","old_text":"    two","new_text":"TWO"}`))
	if !isErr || !strings.Contains(out, "near line 2") {
		t.Fatalf("expected fuzzy line hint, got err=%t out=%q", isErr, out)
	}

	// read_file bounded slice + footer.
	out, isErr = reg.Execute(ctx, "read_file", json.RawMessage(`{"path":"sub/a.go","offset":1,"limit":2}`))
	if isErr || !strings.Contains(out, "1\t  ONE") || !strings.Contains(out, "showing 1-2 of 3") {
		t.Fatalf("read_file slice: err=%t out=%q", isErr, out)
	}

	// list_files glob should NOT emit unmatched directories, and finds nested files.
	if err := os.MkdirAll(filepath.Join(dir, "empty_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, isErr = reg.Execute(ctx, "list_files", json.RawMessage(`{"glob":"**/*.go"}`))
	if isErr || !strings.Contains(out, "sub/a.go") || strings.Contains(out, "empty_dir") {
		t.Fatalf("list_files glob: err=%t out=%q", isErr, out)
	}

	// grep_files preserves indentation and supports output_mode & context_lines.
	out, isErr = reg.Execute(ctx, "grep_files", json.RawMessage(`{"pattern":"two","ignore_case":true,"context_lines":1}`))
	if isErr || !strings.Contains(out, "sub/a.go:2:   two") || !strings.Contains(out, "sub/a.go-1-   ONE") {
		t.Fatalf("grep_files context: err=%t out=%q", isErr, out)
	}
	out, isErr = reg.Execute(ctx, "grep_files", json.RawMessage(`{"pattern":"ONE","output_mode":"count"}`))
	if isErr || strings.TrimSpace(out) != "sub/a.go: 2" {
		t.Fatalf("grep_files count: err=%t out=%q", isErr, out)
	}
	out, isErr = reg.Execute(ctx, "grep_files", json.RawMessage(`{"pattern":"two","ignore_case":true,"output_mode":"content"}`))
	if isErr || !strings.Contains(out, "sub/a.go:2:   two") {
		t.Fatalf("grep_files content alias: err=%t out=%q", isErr, out)
	}

	// move_file & delete_file.
	out, isErr = reg.Execute(ctx, "move_file", json.RawMessage(`{"source":"sub/a.go","destination":"moved/b.go"}`))
	if isErr || !strings.Contains(out, "moved sub/a.go -> moved/b.go") {
		t.Fatalf("move_file: err=%t out=%q", isErr, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "a.go")); !os.IsNotExist(err) {
		t.Fatal("expected source file to be removed after move")
	}

	// run_command with workdir.
	out, isErr = reg.Execute(ctx, "run_command", json.RawMessage(`{"command":"echo ok","workdir":"moved"}`))
	if isErr || !strings.Contains(out, "ok") {
		t.Fatalf("run_command workdir: err=%t out=%q", isErr, out)
	}
	// run_command with structured args.
	out, isErr = reg.Execute(ctx, "run_command", json.RawMessage(`{"command":"echo","args":["hello","world"],"workdir":"moved"}`))
	if isErr || !strings.Contains(out, "hello world") {
		t.Fatalf("run_command args: err=%t out=%q", isErr, out)
	}

	out, isErr = reg.Execute(ctx, "delete_file", json.RawMessage(`{"path":"moved/b.go"}`))
	if isErr || !strings.Contains(out, "deleted moved/b.go") {
		t.Fatalf("delete_file: err=%t out=%q", isErr, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "moved", "b.go")); !os.IsNotExist(err) {
		t.Fatal("expected file to be removed after delete_file")
	}
}

func TestModeSwitchCRLFAndBinaryGuards(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte("needle\x00binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	crlfPath := filepath.Join(dir, "win.txt")
	if err := os.WriteFile(crlfPath, []byte("alpha\r\nbeta\r\ngamma\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prompts := 0
	pol, err := security.NewPolicy(security.Options{Root: dir, Mode: security.ModePlan})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(Options{
		Root:   dir,
		Policy: pol,
		OnApprove: func(_ context.Context, _ ApprovalRequest) (ApprovalDecision, error) {
			prompts++
			return ApprovalDecision{Allow: true, AllowSession: true, SetMode: security.ModeAuto}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Plan mode blocks writes, deletes, and moves.
	for _, tc := range []struct {
		name string
		args string
	}{
		{"write_file", `{"path":"x.txt","content":"hi"}`},
		{"delete_file", `{"path":"win.txt"}`},
		{"move_file", `{"source":"win.txt","destination":"win2.txt"}`},
	} {
		out, isErr := reg.Execute(ctx, tc.name, json.RawMessage(tc.args))
		if !isErr || !strings.Contains(out, "plan mode") {
			t.Fatalf("plan %s expected denial, got err=%t out=%q", tc.name, isErr, out)
		}
	}
	// Plan mode rejects mutating command invocations.
	out, isErr := reg.Execute(ctx, "run_command", json.RawMessage(`{"command":"find","args":[".","-delete"]}`))
	if !isErr || !strings.Contains(out, "plan mode") {
		t.Fatalf("plan run_command find -delete expected denial, got err=%t out=%q", isErr, out)
	}

	// read_file handles empty file & rejects binary file.
	out, isErr = reg.Execute(ctx, "read_file", json.RawMessage(`{"path":"empty.txt"}`))
	if isErr || out != "(empty file)" {
		t.Fatalf("empty.txt read = err=%t out=%q", isErr, out)
	}
	out, isErr = reg.Execute(ctx, "read_file", json.RawMessage(`{"path":"bin.dat"}`))
	if !isErr || !strings.Contains(out, "binary") {
		t.Fatalf("bin.dat read expected binary error, got err=%t out=%q", isErr, out)
	}

	// grep_files skips sensitive and binary files outside yolo mode.
	out, isErr = reg.Execute(ctx, "grep_files", json.RawMessage(`{"pattern":"needle"}`))
	if isErr || out != "no matches" {
		t.Fatalf("grep_files should skip .env and binary, got err=%t out=%q", isErr, out)
	}

	// Switch to ask, approve once with SetMode=auto & AllowSession.
	if err := reg.SetMode(security.ModeAsk); err != nil {
		t.Fatal(err)
	}
	out, isErr = reg.Execute(ctx, "edit_file", json.RawMessage(`{"path":"win.txt","old_text":"alpha\nbeta","new_text":"ALPHA\nBETA"}`))
	if isErr || !strings.Contains(out, "updated win.txt") {
		t.Fatalf("edit_file CRLF fallback failed: err=%t out=%q", isErr, out)
	}
	if got, _ := os.ReadFile(crlfPath); string(got) != "ALPHA\r\nBETA\r\ngamma\r\n" {
		t.Fatalf("CRLF not preserved: %q", string(got))
	}
	if prompts != 1 || reg.Mode() != security.ModeAuto {
		t.Fatalf("expected 1 prompt and auto mode, got prompts=%d mode=%s", prompts, reg.Mode())
	}
	if appr := reg.SessionApprovals(); len(appr) != 1 || appr[0] != "edit_file:win.txt" {
		t.Fatalf("unexpected session approvals: %v", appr)
	}
	reg.ClearSessionApprovals()
	if len(reg.SessionApprovals()) != 0 {
		t.Fatal("expected cleared session approvals")
	}

	// Yolo allows sensitive file grep without prompting, still skips binary.
	if err := reg.SetMode(security.ModeYolo); err != nil {
		t.Fatal(err)
	}
	out, isErr = reg.Execute(ctx, "grep_files", json.RawMessage(`{"pattern":"needle"}`))
	if isErr || !strings.Contains(out, ".env:1:") {
		t.Fatalf("yolo grep_files should see .env (not binary), got err=%t out=%q", isErr, out)
	}
	if strings.Contains(out, "bin.dat") {
		t.Fatalf("grep_files should still skip binary file, got %q", out)
	}
	if prompts != 1 {
		t.Fatalf("yolo should not prompt, got prompts=%d", prompts)
	}
}

func TestAskUserTodoWriteAndWebHelpers(t *testing.T) {
	dir := t.TempDir()
	reg, err := NewRegistry(Options{
		Root: dir,
		OnAskUser: func(_ context.Context, req AskUserRequest) (string, error) {
			if req.MultiSelect {
				return "1, 3", nil
			}
			return "", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Multi-select index resolution.
	out, isErr := reg.Execute(ctx, "ask_user", json.RawMessage(`{"question":"Pick tools","options":["edit_file","write_file","delete_file"],"multi_select":true}`))
	if isErr || out != "User answer: edit_file, delete_file" {
		t.Fatalf("ask_user multi_select: err=%t out=%q", isErr, out)
	}
	// Default fallback when user submits empty input.
	out, isErr = reg.Execute(ctx, "ask_user", json.RawMessage(`{"question":"Proceed?","default":"yes"}`))
	if isErr || out != "User answer: yes" {
		t.Fatalf("ask_user default: err=%t out=%q", isErr, out)
	}

	// ParseAskUserRequest & recommended detection helpers.
	if _, err := ParseAskUserRequest(json.RawMessage(`{"question":"   "}`)); err == nil {
		t.Fatal("expected empty question to fail validation")
	}
	parsedReq, err := ParseAskUserRequest(json.RawMessage(`{"question":"DB?","options":["Postgres","SQLite (Recommended)"]}`))
	if err != nil || RecommendedOptionIndex(parsedReq) != 1 {
		t.Fatalf("RecommendedOptionIndex = %d err=%v", RecommendedOptionIndex(parsedReq), err)
	}
	if idx := RecommendedOptionIndex(AskUserRequest{Question: "Mode?", Options: []string{"Fast", "Safe"}, Recommended: "Safe"}); idx != 1 {
		t.Fatalf("Recommended field index = %d, want 1", idx)
	}

	// todo_write tracks and validates todos.
	out, isErr = reg.Execute(ctx, "todo_write", json.RawMessage(`{"todos":[{"id":"t1","content":"Audit tools","status":"completed"},{"id":"t2","content":"Run tests","status":"in_progress","priority":"high"}]}`))
	if isErr || !strings.Contains(out, "1 in_progress") || !strings.Contains(out, "1 completed") {
		t.Fatalf("todo_write: err=%t out=%q", isErr, out)
	}
	if got := reg.Todos(); len(got) != 2 || got[1].ID != "t2" {
		t.Fatalf("Registry.Todos() = %+v", got)
	}
	if _, isErr = reg.Execute(ctx, "todo_write", json.RawMessage(`{"todos":[{"id":"t1","content":"x","status":"bad"}]}`)); !isErr {
		t.Fatal("expected error for invalid todo status")
	}

	// mcp_helper errors cleanly when disconnected.
	out, isErr = reg.Execute(ctx, "mcp_helper", json.RawMessage(`{"action":"list_resources"}`))
	if !isErr || !strings.Contains(out, "no MCP servers") {
		t.Fatalf("mcp_helper disconnected: err=%t out=%q", isErr, out)
	}

	// DuckDuckGo parser unwraps uddg redirect URLs regardless of attribute order.
	sampleHTML := `<a href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2F&amp;rut=123" class="result__a">Go Docs</a>
<div class="result__snippet">Official Go documentation</div>`
	res := parseDDGResults(sampleHTML, 5)
	if len(res) != 1 || res[0].url != "https://go.dev/doc/" || res[0].title != "Go Docs" || res[0].snippet != "Official Go documentation" {
		t.Fatalf("parseDDGResults = %+v", res)
	}

	// limitedBuffer retains head+tail cleanly when output exceeds maxBytes.
	lb := newLimitedBuffer(8)
	_, _ = lb.Write([]byte("HEAD--middle--TAIL!!"))
	formatted := lb.format()
	if !strings.HasPrefix(formatted, "HE") || !strings.HasSuffix(formatted, "TAIL!!") || !strings.Contains(formatted, "20 total bytes") {
		t.Fatalf("limitedBuffer.format() = %q", formatted)
	}
}

func mustPolicy(t *testing.T, dir string) *security.Policy {
	t.Helper()
	p, err := security.NewPolicy(security.Options{Root: dir, AllowWriteAuto: true})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlanModeFiltersMutatingTools(t *testing.T) {
	dir := t.TempDir()
	pol, err := security.NewPolicy(security.Options{Root: dir, Mode: security.ModePlan})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	has := func(name string) bool {
		for _, s := range reg.Specs() {
			if s.Name == name {
				return true
			}
		}
		return false
	}
	for _, hidden := range []string{"write_file", "edit_file", "delete_file", "move_file"} {
		if has(hidden) {
			t.Fatalf("plan mode should hide %s", hidden)
		}
	}
	for _, visible := range []string{"read_file", "grep_files", "run_command", "todo_write", "ask_user"} {
		if !has(visible) {
			t.Fatalf("plan mode should expose %s", visible)
		}
	}
	if err := reg.SetMode(security.ModeAuto); err != nil {
		t.Fatal(err)
	}
	if !has("write_file") || !has("edit_file") {
		t.Fatal("auto mode should expose file mutation tools")
	}
}

func TestWebFetchStripsHTMLErrors(t *testing.T) {
	dir := t.TempDir()
	reg, err := NewRegistry(Options{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	origClient := webHTTPClient
	defer func() { webHTTPClient = origClient }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<!doctype html><html><head><style>body{color:red}</style></head><body><h1>403 Forbidden</h1><p>Access denied by WAF</p></body></html>`))
	}))
	defer srv.Close()
	webHTTPClient = srv.Client()

	out, isErr := reg.Execute(context.Background(), "web_fetch", json.RawMessage(`{"url":"`+srv.URL+`"}`))
	if !isErr {
		t.Fatalf("expected error on HTTP 403, got %q", out)
	}
	if strings.Contains(out, "<style>") || strings.Contains(out, "<!doctype") || !strings.Contains(out, "403 Forbidden") {
		t.Fatalf("expected cleaned HTML error text, got %q", out)
	}
}

func TestSearchByteCapsSpecsCacheAndMCPHelperSchema(t *testing.T) {
	dir := t.TempDir()
	// Create enough long-line matches to trip the 8KB grep/list byte cap.
	longLine := "MATCH_TOKEN " + strings.Repeat("payload_", 30) + "\n"
	var content strings.Builder
	for i := 0; i < 60; i++ {
		content.WriteString(longLine)
	}
	for i := 0; i < 4; i++ {
		name := filepath.Join(dir, "long_directory_prefix_for_testing_byte_cap_"+string(rune('a'+i))+".txt")
		if err := os.WriteFile(name, []byte(content.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	pol := mustPolicy(t, dir)
	reg, err := NewRegistry(Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	out, isErr := reg.Execute(ctx, "grep_files", json.RawMessage(`{"pattern":"MATCH_TOKEN","max_results":200}`))
	if isErr {
		t.Fatalf("grep_files failed: %s", out)
	}
	if len(out) > 9*1024 || !strings.Contains(out, "truncated at 8KB") {
		t.Fatalf("expected grep_files output capped at ~8KB with truncation notice, got len=%d:\n%s", len(out), out[max(0, len(out)-200):])
	}

	// Repeated Specs() calls reuse cached specs consistently across mode changes.
	s1 := reg.Specs()
	s2 := reg.Specs()
	if len(s1) != len(s2) || len(s1) == 0 {
		t.Fatalf("unexpected cached specs length: %d vs %d", len(s1), len(s2))
	}
	if err := reg.SetMode(security.ModePlan); err != nil {
		t.Fatal(err)
	}
	sPlan := reg.Specs()
	if len(sPlan) >= len(s1) {
		t.Fatalf("expected plan mode specs (%d) < full specs (%d)", len(sPlan), len(s1))
	}

	// mcp_helper exposes on-demand list_tools & call_tool actions cleanly.
	rawSchema, _ := json.Marshal(mcpHelperTool{reg}.Schema())
	if !strings.Contains(string(rawSchema), `"list_tools"`) || !strings.Contains(string(rawSchema), `"call_tool"`) {
		t.Fatalf("expected mcp_helper schema to expose list_tools and call_tool, got %s", rawSchema)
	}
}

func TestFindFuzzyLinePrefersInformativeAnchor(t *testing.T) {
	content := strings.Join([]string{
		"package main",
		"func a() {",
		"    return",
		"}",
		"func targetFunc() {",
		"    uniqueTargetMarker := 42",
		"    return",
		"}",
	}, "\n")
	// Starts with generic "}" line which also appears at line 4, but the
	// informative line is inside targetFunc at line 6.
	oldText := "}\nfunc targetFunc() {\n    uniqueTargetMarker := 99\n}"
	if got := findFuzzyLine(content, oldText); got != 4 {
		t.Fatalf("expected consecutive 2-line match at line 4, got %d", got)
	}
	// When no 2-line pair matches, anchor on the longest informative line instead of generic "}".
	oldText2 := "}\n    // slightly different\n    uniqueTargetMarker := 42\n"
	if got := findFuzzyLine(content, oldText2); got != 6 {
		t.Fatalf("expected longest informative line match at line 6, got %d", got)
	}
}

func TestEditMismatchIncludesLineSnippetAndMissingFileHint(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sample.go")
	if err := os.WriteFile(target, []byte("package main\n\nfunc run() {\n    x := 1\n    return\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := NewRegistry(Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	out, isErr := reg.Execute(context.Background(), "edit_file", json.RawMessage(`{"path":"sample.go","old_text":"    x := 2\n    return","new_text":"    x := 3\n    return"}`))
	if !isErr || !strings.Contains(out, "x := 1") || !strings.Contains(out, "4\t") {
		t.Fatalf("expected mismatch error with numbered snippet, got err=%t out=%q", isErr, out)
	}
	out, isErr = reg.Execute(context.Background(), "edit_file", json.RawMessage(`{"path":"missing.go","old_text":"a","new_text":"b"}`))
	if !isErr || !strings.Contains(out, "write_file") {
		t.Fatalf("expected missing-file hint suggesting write_file, got err=%t out=%q", isErr, out)
	}
}

func TestMemoryDedupAndBudgetNotice(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := NewRegistry(Options{Root: dir, Policy: pol, EnableMemory: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	out, isErr := reg.Execute(ctx, "memory", json.RawMessage(`{"action":"append","content":"- test with go test ./..."}`))
	if isErr || !strings.Contains(out, "updated") {
		t.Fatalf("memory append failed: err=%t out=%q", isErr, out)
	}
	// Bullet-normalized duplicate detection avoids duplicating the same fact.
	out, isErr = reg.Execute(ctx, "memory", json.RawMessage(`{"action":"append","content":"test with go test ./..."}`))
	if isErr || !strings.Contains(out, "already contains") {
		t.Fatalf("expected bullet-normalized dedup, got err=%t out=%q", isErr, out)
	}
	// Read emits a budget notice when approaching the 6KB cap.
	big := strings.Repeat("rule line\n", 520)
	rawSet, _ := json.Marshal(map[string]string{"action": "set", "content": big})
	if out, isErr = reg.Execute(ctx, "memory", rawSet); isErr {
		t.Fatalf("memory set failed: %s", out)
	}
	out, isErr = reg.Execute(ctx, "memory", json.RawMessage(`{"action":"read"}`))
	if isErr || !strings.Contains(out, "memory budget notice") {
		t.Fatalf("expected budget notice on near-cap memory read, got err=%t len=%d", isErr, len(out))
	}
}
