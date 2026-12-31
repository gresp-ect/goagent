package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocode/internal/llm"
	"gocode/internal/security"
	"gocode/internal/tools"
)

func TestVerificationGateAndCodeCritiqueAndReadImage(t *testing.T) {
	dir := t.TempDir()
	pol, err := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeYolo})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	step := 0
	var sawVerifyNudge, sawCritiqueNudge bool
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			step++
			last := req.Messages[len(req.Messages)-1]
			if strings.Contains(last.Content, "without running a real verification command") {
				sawVerifyNudge = true
			}
			if strings.Contains(last.Content, "[Harness Evaluator — Critique & Refine Pass]") {
				sawCritiqueNudge = true
			}

			switch step {
			case 1:
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "write_file",
						Input: json.RawMessage(`{"path":"main.go","content":"package main\nfunc main(){}\n"}`),
					}},
				}, nil
			case 2:
				// File utility echo is NOT a verification command.
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "run_command",
						Input: json.RawMessage(`{"command":"echo done"}`),
					}},
				}, nil
			case 3:
				return &llm.Response{Content: "<final>All done!</final>"}, nil
			case 4:
				// Real verification command clears dirtySinceVerify -> next <final> triggers critique pass.
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "run_command",
						Input: json.RawMessage(`{"command":"go","args":["version"]}`),
					}},
				}, nil
			case 5:
				return &llm.Response{Content: "<final>Verified once.</final>"}, nil
			case 6:
				return &llm.Response{
					ToolCalls: []llm.ToolCall{
						{
							ID:    llm.NewCallID(),
							Name:  "write_file",
							Input: json.RawMessage(`{"path":"main.go","content":"package main\n// refined\nfunc main(){}\n"}`),
						},
						{
							ID:    llm.NewCallID(),
							Name:  "run_command",
							Input: json.RawMessage(`{"command":"go","args":["version"]}`),
						},
					},
				}, nil
			default:
				return &llm.Response{Content: "<final>Refined and verified.</final>"}, nil
			}
		},
	}

	ag, err := New(Options{
		Provider:        hp,
		Tools:           reg,
		VerifyAfterEdit: true,
		CritiqueRounds:  1,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "create main.go")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopDone || res.Text != "Refined and verified." {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !sawVerifyNudge || !sawCritiqueNudge {
		t.Fatalf("expected verification and critique gates to fire: verify=%t critique=%t",
			sawVerifyNudge, sawCritiqueNudge)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil || !strings.Contains(string(raw), "// refined") {
		t.Fatalf("expected refined main.go, got err=%v content=%q", err, string(raw))
	}
}

func TestCodeVerificationGateIgnoresNonVerificationCommands(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeYolo})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	step := 0
	var sawVerifyNudge bool
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			step++
			last := req.Messages[len(req.Messages)-1]
			if strings.Contains(last.Content, "without running a real verification command") {
				sawVerifyNudge = true
			}
			switch step {
			case 1:
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "write_file",
						Input: json.RawMessage(`{"path":"a.go","content":"package main\n"}`),
					}},
				}, nil
			case 2:
				// git status is not a verification command.
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "run_command",
						Input: json.RawMessage(`{"command":"git","args":["status"]}`),
					}},
				}, nil
			case 3:
				return &llm.Response{Content: "<final>done</final>"}, nil
			case 4:
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "run_command",
						Input: json.RawMessage(`{"command":"go","args":["version"]}`),
					}},
				}, nil
			default:
				return &llm.Response{Content: "<final>verified done</final>"}, nil
			}
		},
	}

	ag, err := New(Options{
		Provider:        hp,
		Tools:           reg,
		VerifyAfterEdit: true,
		CritiqueRounds:  0,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "create a.go")
	if err != nil {
		t.Fatal(err)
	}
	if !sawVerifyNudge || res.Text != "verified done" {
		t.Fatalf("expected verify nudge after git status, got sawVerify=%t res=%+v", sawVerifyNudge, res)
	}
}

func TestGoalControllerMultiTurnAndAskUser(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeYolo})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	round := 0
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			round++
			switch round {
			case 1:
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "ask_user",
						Input: json.RawMessage(`{"question":"Which style?"}`),
					}},
				}, nil
			case 2:
				// First turn finishes with <final>, which GoalController treats as turn boundary.
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "todo_write",
						Input: json.RawMessage(`{"todos":[{"id":"1","content":"Draw","status":"in_progress"}]}`),
					}},
				}, nil
			case 3:
				return &llm.Response{Content: "<final>Draft done.</final>"}, nil
			case 4:
				// GoalController continues -> close todo and emit <goal_complete>.
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "todo_write",
						Input: json.RawMessage(`{"todos":[{"id":"1","content":"Draw","status":"completed"}]}`),
					}},
				}, nil
			default:
				return &llm.Response{Content: "<final>All verified. <goal_complete></final>"}, nil
			}
		},
	}

	ag, err := New(Options{Provider: hp, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}
	gc := NewGoalController(ag, GoalOptions{MaxRounds: 4})
	snap, err := gc.Start(context.Background(), "draw a pelican")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Status != GoalPaused || snap.StopReason != StopWaitingInput {
		t.Fatalf("expected GoalPaused waiting input, got %+v", snap)
	}
	snap, err = gc.Answer(context.Background(), "detailed SVG")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Status != GoalCompleted || snap.Rounds < 2 {
		t.Fatalf("expected GoalCompleted after continuation, got %+v", snap)
	}
}

func TestThinkingRetriesResetAfterProgress(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeYolo})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, _ llm.Request) (*llm.Response, error) {
			calls++
			switch {
			case calls <= 3:
				return &llm.Response{StopReason: "max_tokens", Thinking: "long thought..."}, nil
			case calls == 4:
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "list_files",
					Input: json.RawMessage(`{}`),
				}}}, nil
			case calls <= 6:
				return &llm.Response{StopReason: "max_tokens", Thinking: "another thought..."}, nil
			default:
				return &llm.Response{Content: "<final>done after reset</final>"}, nil
			}
		},
	}

	ag, err := New(Options{Provider: hp, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "work")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopDone || res.Text != "done after reset" {
		t.Fatalf("expected thinking retries to reset after tool step, got %+v", res)
	}
}

func TestSeedSeenReadsAndAutoSmallFoldSkipsLLM(t *testing.T) {
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "inspect"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "r1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
			{ID: "r2", Name: "read_file", Input: json.RawMessage(`{"path":"b.go"}`)},
			{ID: "r3", Name: "read_file", Input: json.RawMessage(`{"path":"pruned.go"}`)},
		}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{
			{ToolCallID: "r1", Name: "read_file", Content: "package a"},
			{ToolCallID: "r2", Name: "read_file", Content: "package b"},
			{ToolCallID: "r3", Name: "read_file", Content: "[pruned 900 chars: earlier read]"},
		}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "e1", Name: "edit_file", Input: json.RawMessage(`{"path":"b.go"}`)},
		}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{
			{ToolCallID: "e1", Name: "edit_file", Content: "updated b.go"},
		}},
	}
	seen := seedSeenReadsFromHistory(history)
	if seen[canonicalReadKey(json.RawMessage(`{"path":"a.go"}`))] == nil {
		t.Fatal("expected unedited unpruned a.go to be seeded in seenReads")
	}
	if seen[canonicalReadKey(json.RawMessage(`{"path":"b.go"}`))] != nil {
		t.Fatal("expected edited b.go to be invalidated from seenReads")
	}
	if seen[canonicalReadKey(json.RawMessage(`{"path":"pruned.go"}`))] != nil {
		t.Fatal("expected pruned read_file NOT to be seeded in seenReads")
	}

	// Auto mode summarizer skips LLM call when folded span < 12 messages.
	llmCalls := 0
	hp := &llm.HandlerProvider{
		ModelName: "claude-test",
		Handler: func(_ context.Context, _ llm.Request) (*llm.Response, error) {
			llmCalls++
			return &llm.Response{Content: "summary"}, nil
		},
	}
	reg, err := tools.NewRegistry(tools.Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := New(Options{Provider: hp, Tools: reg, CompactionMode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	sumFn := ag.makeSummarizer(context.Background())
	if got := sumFn(make([]llm.Message, 8), "fallback"); got != "" || llmCalls != 0 {
		t.Fatalf("expected small auto fold (<12) to skip LLM, got %q calls=%d", got, llmCalls)
	}
	if got := sumFn(make([]llm.Message, 12), "fallback"); got != "summary" || llmCalls != 1 {
		t.Fatalf("expected large auto fold (>=12) to invoke LLM once, got %q calls=%d", got, llmCalls)
	}
}

func TestVerificationAcceptsHeadlessRenderAndIgnoresPreviewDelete(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeYolo})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	if !isVerificationCommand(json.RawMessage(`{"command":"chrome.exe --headless=new --screenshot=out.png page.html 2>nul"}`)) {
		t.Fatal("expected headless chrome screenshot shell command to count as verification")
	}
	if isVerificationCommand(json.RawMessage(`{"command":"powershell","args":["-NoProfile","-Command","Remove-Item preview.png"]}`)) {
		t.Fatal("expected Remove-Item powershell command not to count as verification")
	}
	if !isVerificationCommand(json.RawMessage(`{"command":"powershell","args":["-NoProfile","-Command","$x.LoadXml($s)"]}`)) {
		t.Fatal("expected LoadXml powershell command to count as verification")
	}
	for _, probe := range []string{
		`{"command":"node -v"}`,
		`{"command":"go version"}`,
		`{"command":"git --version"}`,
		`{"command":"python","args":["--version"]}`,
	} {
		if isVerificationCommand(json.RawMessage(probe)) {
			t.Fatalf("expected version probe %s NOT to count as verification", probe)
		}
	}

	step := 0
	var sawVerifyNudge bool
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			step++
			last := req.Messages[len(req.Messages)-1]
			if strings.Contains(last.Content, "without running a real verification command") {
				sawVerifyNudge = true
			}
			switch step {
			case 1:
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "write_file",
						Input: json.RawMessage(`{"path":"scene.html","content":"<svg></svg>"}`),
					}},
				}, nil
			case 2:
				// Headless verification clears dirtySinceVerify even with 2>nul shell syntax.
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "run_command",
						Input: json.RawMessage(`{"command":"echo --headless --screenshot=scene.png && echo ok 2>nul"}`),
					}},
				}, nil
			case 3:
				// Cleaning up temporary preview PNG must not re-dirty verification state.
				if err := os.WriteFile(filepath.Join(dir, "preview.png"), []byte("png"), 0o644); err != nil {
					t.Fatal(err)
				}
				return &llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:    llm.NewCallID(),
						Name:  "delete_file",
						Input: json.RawMessage(`{"path":"preview.png"}`),
					}},
				}, nil
			default:
				return &llm.Response{Content: "<final>Rendered and cleaned.</final>"}, nil
			}
		},
	}

	ag, err := New(Options{
		Provider:        hp,
		Tools:           reg,
		VerifyAfterEdit: true,
		CritiqueRounds:  0,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "create scene.html")
	if err != nil {
		t.Fatal(err)
	}
	if sawVerifyNudge {
		t.Fatal("did not expect verify nudge after headless check and preview cleanup")
	}
	if res.Text != "Rendered and cleaned." {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestTodoAdvanceReminderAfterSeveralSteps(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeYolo})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	step := 0
	sawReminder := false
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			step++
			if len(req.Messages) > 0 {
				last := req.Messages[len(req.Messages)-1]
				if strings.Contains(last.Content, "[todo reminder]") {
					sawReminder = true
				}
			}
			switch {
			case step == 1:
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "todo_write",
					Input: json.RawMessage(`{"todos":[{"id":"1","content":"Build","status":"in_progress"},{"id":"2","content":"Done","status":"pending"}]}`),
				}}}, nil
			case step <= 7:
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "write_file",
					Input: json.RawMessage(fmt.Sprintf(`{"path":"step%d.txt","content":"v%d"}`, step, step)),
				}}}, nil
			case step == 8:
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "todo_write",
					Input: json.RawMessage(`{"todos":[{"id":"1","content":"Build","status":"completed"},{"id":"2","content":"Done","status":"completed"}]}`),
				}}}, nil
			default:
				return &llm.Response{Content: "<final>done</final>"}, nil
			}
		},
	}

	ag, err := New(Options{Provider: hp, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "run multi-step task")
	if err != nil || res.StopReason != StopDone {
		t.Fatalf("unexpected result: res=%+v err=%v", res, err)
	}
	if !sawReminder {
		t.Fatal("expected [todo reminder] after 6 non-todo steps while todos stayed open")
	}
}

func TestCanRunConcurrentlyReadOnlyCommands(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := New(Options{Provider: &llm.ScriptedMock{}, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}

	if !ag.canRunConcurrently(llm.MakeCall("run_command", `{"command":"echo","args":["hi"]}`)) {
		t.Fatal("expected pure read-only echo command to be concurrent-safe")
	}
	if !ag.canRunConcurrently(llm.MakeCall("run_command", `{"command":"git status"}`)) {
		t.Fatal("expected git status to be concurrent-safe")
	}
	if ag.canRunConcurrently(llm.MakeCall("run_command", `{"command":"go test ./..."}`)) {
		t.Fatal("expected mutating/test command go test NOT to run concurrently")
	}
	if ag.canRunConcurrently(llm.MakeCall("run_command", `{"command":"echo a && echo b"}`)) {
		t.Fatal("expected shell composition NOT to run concurrently")
	}
	if !ag.canRunConcurrently(llm.MakeCall("web_search", `{"query":"golang"}`)) {
		t.Fatal("expected web_search to be concurrent-safe")
	}
}

func TestConvergenceGuardStopsScreenshotLoop(t *testing.T) {
	dir := t.TempDir()
	// Minimal valid 1x1 PNG bytes.
	png1x1 := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
	for i := 1; i <= 10; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("shot%d.png", i)), png1x1, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	step := 0
	sawNotice := false
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			if len(req.Tools) == 0 {
				return &llm.Response{Content: "Wrapped up after screenshot cap."}, nil
			}
			step++
			if len(req.Messages) > 0 && strings.Contains(req.Messages[len(req.Messages)-1].Content, "[convergence notice]") {
				sawNotice = true
			}
			return llm.ToolResponse("checking screenshot", llm.MakeCall("read_file", fmt.Sprintf(`{"path":"shot%d.png"}`, step))), nil
		},
	}
	ag, err := New(Options{Provider: hp, Tools: reg, MaxSteps: 0})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "polish visuals forever")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopLoopDetected || !sawNotice || res.Steps != 8 || !strings.Contains(res.Text, "Wrapped up") {
		t.Fatalf("expected convergence guard stop at step 8 with notice, got res=%+v sawNotice=%t", res, sawNotice)
	}
}

func TestDeleteStaticAssetSkipsVerifyGate(t *testing.T) {
	for _, p := range []string{"pelican.html", "docs/note.md", "tmp.txt", "preview.png", "icon.svg", "logs/shot1.png"} {
		if requiresVerification("delete_file", p) {
			t.Fatalf("expected delete_file on %s to skip verify gate", p)
		}
	}
	for _, p := range []string{"README.md", "notes.txt", "assets/img.png", ".gocode/MEMORY.md"} {
		if requiresVerification("write_file", p) {
			t.Fatalf("expected write_file on non-code file %s to skip verify gate", p)
		}
	}
	if !requiresVerification("delete_file", "main.go") {
		t.Fatal("expected delete_file on main.go to still require verify gate")
	}
	if !requiresVerification("write_file", "pelican.html") {
		t.Fatal("expected write_file on pelican.html to still require verify gate")
	}
	if !requiresVerification("edit_file", "Makefile") {
		t.Fatal("expected edit_file on Makefile to require verify gate")
	}
}
