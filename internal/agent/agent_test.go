package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gocode/internal/contextctl"
	"gocode/internal/llm"
	"gocode/internal/security"
	"gocode/internal/session"
	"gocode/internal/tools"
)

func TestPlainChatPersistsToSession(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, AllowWriteAuto: true})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol, CommandTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(t.TempDir(), dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("New session")
	if err != nil {
		t.Fatal(err)
	}
	mock := &llm.ScriptedMock{
		Model: "mock",
		Turns: []llm.MockTurn{{Text: "你好！有什么我可以帮你的？"}},
	}
	ag, err := New(Options{
		Provider: mock,
		Tools:    reg,
		Session:  sess,
		Context:  contextctl.New(10000, t.TempDir()),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "你好")
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 1 || res.StopReason != "done" || !strings.Contains(res.Text, "你好") {
		t.Fatalf("unexpected res: %+v", res)
	}
	reloaded, err := store.Open(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Title != "你好" || len(reloaded.RebuildMessages()) != 2 {
		t.Fatalf("session not persisted properly: title=%q msgs=%d", reloaded.Title, len(reloaded.RebuildMessages()))
	}
}

func TestToolLoopWithRejectionFeedback(t *testing.T) {
	dir := t.TempDir()
	reg, err := tools.NewRegistry(tools.Options{
		Root: dir,
		OnApprove: func(_ context.Context, _ tools.ApprovalRequest) (tools.ApprovalDecision, error) {
			return tools.ApprovalDecision{Allow: false, Feedback: "use fmt instead"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mock := &llm.ScriptedMock{
		Model: "mock",
		Turns: []llm.MockTurn{
			{
				Text: "Writing a.go",
				ToolCalls: []llm.MockToolCall{{
					Name:  "write_file",
					Input: json.RawMessage(`{"path":"a.go","content":"package a\n"}`),
				}},
			},
			{Text: "<final>Understood, I will use fmt instead.</final>"},
		},
	}
	var sawError bool
	ag, err := New(Options{
		Provider: mock,
		Tools:    reg,
		OnEvent: func(ev Event) {
			if ev.Kind == EventToolEnd && ev.IsError && strings.Contains(ev.Output, "use fmt instead") {
				sawError = true
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "create a.go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Steps != 2 || !sawError {
		t.Fatalf("expected rejection feedback forwarded to model: steps=%d sawError=%t", res.Steps, sawError)
	}
}

func TestAskUserInterruptsExecutionAndResumes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(t.TempDir(), dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("New session")
	if err != nil {
		t.Fatal(err)
	}
	mock := &llm.ScriptedMock{
		Model: "mock",
		Turns: []llm.MockTurn{
			{
				Text: "Need clarification before writing.",
				ToolCalls: []llm.MockToolCall{
					{Name: "read_file", Input: json.RawMessage(`{"path":"a.txt"}`)},
					{Name: "ask_user", Input: json.RawMessage(`{"question":"Choose output format","options":["JSON (Recommended)","YAML"]}`)},
					{Name: "write_file", Input: json.RawMessage(`{"path":"should_not_run.txt","content":"nope"}`)},
				},
			},
			{Text: "<final>Got it, using JSON.</final>"},
		},
	}
	ag, err := New(Options{
		Provider: mock,
		Tools:    reg,
		Session:  sess,
		Context:  contextctl.New(10000, t.TempDir()),
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.RunTurn(context.Background(), "convert a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopWaitingInput || res.PendingAsk == nil {
		t.Fatalf("expected StopWaitingInput with PendingAsk, got %+v", res)
	}
	if res.PendingAsk.Request.Question != "Choose output format" {
		t.Fatalf("unexpected pending question: %+v", res.PendingAsk)
	}
	if ag.PendingAsk() == nil {
		t.Fatal("expected ag.PendingAsk() to be non-nil while waiting")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "should_not_run.txt")); !os.IsNotExist(statErr) {
		t.Fatal("expected write_file after ask_user NOT to execute")
	}

	// Blank answer is rejected while keeping pending clarification intact.
	if _, rerr := ag.ResumeAsk(context.Background(), "   "); rerr == nil || ag.PendingAsk() == nil {
		t.Fatalf("expected empty ResumeAsk to fail and keep PendingAsk, err=%v", rerr)
	}

	// Numeric choice resolves option 1 and resumes loop cleanly.
	res2, err := ag.ResumeAsk(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if res2.StopReason != StopDone || res2.Text != "Got it, using JSON." {
		t.Fatalf("unexpected resume result: %+v", res2)
	}
	if ag.PendingAsk() != nil {
		t.Fatal("expected PendingAsk to be cleared after resume")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "should_not_run.txt")); !os.IsNotExist(statErr) {
		t.Fatal("expected skipped write_file still not to exist")
	}

	reloaded, err := store.Open(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	msgs := reloaded.RebuildMessages()
	if len(msgs) != 4 {
		t.Fatalf("expected 4 persisted messages (user, asst+tools, tool_results, asst), got %d", len(msgs))
	}
	if len(msgs[2].ToolResults) != 3 || msgs[2].ToolResults[1].Content != "User answer: JSON (Recommended)" || !msgs[2].ToolResults[2].IsError {
		t.Fatalf("unexpected tool results in session: %+v", msgs[2].ToolResults)
	}
}

func TestAskUserCancelAndDanglingSessionRepair(t *testing.T) {
	dir := t.TempDir()
	reg, err := tools.NewRegistry(tools.Options{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(t.TempDir(), dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("New session")
	if err != nil {
		t.Fatal(err)
	}
	mock := &llm.ScriptedMock{
		Model: "mock",
		Turns: []llm.MockTurn{
			{ToolCalls: []llm.MockToolCall{{Name: "ask_user", Input: json.RawMessage(`{"question":"Proceed?"}`)}}},
			{Text: "Okay, moving on."},
		},
	}
	ag, err := New(Options{Provider: mock, Tools: reg, Session: sess})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "start")
	if err != nil || res.StopReason != StopWaitingInput {
		t.Fatalf("expected StopWaitingInput, got res=%+v err=%v", res, err)
	}
	if err := ag.CancelPendingAsk(); err != nil {
		t.Fatal(err)
	}
	if ag.PendingAsk() != nil {
		t.Fatal("expected PendingAsk cleared after CancelPendingAsk")
	}

	// Simulate an unclosed ask_user persisted before crash by creating a second waiting turn
	// and reopening the session in a fresh Agent without calling CancelPendingAsk.
	mock2 := &llm.ScriptedMock{
		Model: "mock",
		Turns: []llm.MockTurn{
			{ToolCalls: []llm.MockToolCall{{Name: "ask_user", Input: json.RawMessage(`{"question":"Which branch?"}`)}}},
			{Text: "Resumed safely."},
		},
	}
	ag2, err := New(Options{Provider: mock2, Tools: reg, Session: sess})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := ag2.RunTurn(context.Background(), "new prompt")
	if err != nil || res2.StopReason != StopWaitingInput {
		t.Fatalf("expected StopWaitingInput, got res=%+v err=%v", res2, err)
	}

	reopened, err := store.Open(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	ag3, err := New(Options{Provider: mock2, Tools: reg, Session: reopened})
	if err != nil {
		t.Fatal(err)
	}
	res3, err := ag3.RunTurn(context.Background(), "continue after restart")
	if err != nil || res3.StopReason != StopDone || res3.Text != "Resumed safely." {
		t.Fatalf("expected repaired session turn to succeed, got res=%+v err=%v", res3, err)
	}
}

func TestUnlimitedStepsAndFallbacks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	// 1. MaxSteps=0 runs > 30 steps without artificial cap.
	var turns []llm.MockTurn
	for i := 0; i < 35; i++ {
		turns = append(turns, llm.MockTurn{
			ToolCalls: []llm.MockToolCall{{
				Name:  "read_file",
				Input: json.RawMessage(`{"path":"a.txt","offset":` + strconv.Itoa(i+1) + `}`),
			}},
		})
	}
	turns = append(turns, llm.MockTurn{Text: "<final>Finished 36 steps.</final>"})
	agUnlimited, err := New(Options{
		Provider: &llm.ScriptedMock{Model: "mock", Turns: turns},
		Tools:    reg,
		MaxSteps: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := agUnlimited.RunTurn(context.Background(), "audit")
	if err != nil || res1.StopReason != StopDone || res1.Steps != 36 {
		t.Fatalf("expected 36 steps with StopDone, got res=%+v err=%v", res1, err)
	}

	// 2. Finite MaxSteps triggers tool-free final wrap-up summary.
	var sawNoTools bool
	stepCount := 0
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			stepCount++
			if len(req.Tools) == 0 {
				sawNoTools = true
				return &llm.Response{Content: "Final summary at cap."}, nil
			}
			return &llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"a.txt","offset":` + string(rune('1'+(stepCount%2))) + `}`),
				}},
			}, nil
		},
	}
	agCapped, err := New(Options{Provider: hp, Tools: reg, MaxSteps: 2})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := agCapped.RunTurn(context.Background(), "scan")
	if err != nil || res2.StopReason != StopMaxSteps || !sawNoTools || res2.Text != "Final summary at cap." {
		t.Fatalf("expected StopMaxSteps with tool-free summary, got res=%+v sawNoTools=%t err=%v", res2, sawNoTools, err)
	}

	// 3. Repeated identical tool calls trigger nudge on 3rd and StopLoopDetected on 4th.
	var sawNudge bool
	var sawLoopWrap bool
	loopProvider := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			if len(req.Tools) == 0 {
				sawLoopWrap = true
				return &llm.Response{Content: "Wrapped up after loop."}, nil
			}
			last := req.Messages[len(req.Messages)-1]
			if strings.Contains(last.Content, "tool-call pattern") {
				sawNudge = true
			}
			return &llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"a.txt"}`),
				}},
			}, nil
		},
	}
	agLoop, err := New(Options{Provider: loopProvider, Tools: reg, MaxSteps: 0})
	if err != nil {
		t.Fatal(err)
	}
	res3, err := agLoop.RunTurn(context.Background(), "loop test")
	if err != nil || res3.StopReason != StopLoopDetected || !sawNudge || !sawLoopWrap || res3.Text != "Wrapped up after loop." {
		t.Fatalf("expected StopLoopDetected with nudge & wrap-up, got res=%+v nudge=%t wrap=%t err=%v", res3, sawNudge, sawLoopWrap, err)
	}

	// 4. Multi-step cycle (A -> B -> C -> A -> B -> C -> ...) triggers StopLoopDetected + read dedup guard.
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "c.txt"), []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cycleStep := 0
	var sawCycleNudge, sawCycleWrap bool
	cycleFiles := []string{"a.txt", "b.txt", "c.txt"}
	cycleProvider := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			if len(req.Tools) == 0 {
				sawCycleWrap = true
				return &llm.Response{Content: "Cycle stopped cleanly."}, nil
			}
			last := req.Messages[len(req.Messages)-1]
			if strings.Contains(last.Content, "3-step tool-call pattern") {
				sawCycleNudge = true
			}
			target := cycleFiles[cycleStep%len(cycleFiles)]
			cycleStep++
			return &llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"` + target + `"}`),
				}},
			}, nil
		},
	}
	agCycle, err := New(Options{Provider: cycleProvider, Tools: reg, MaxSteps: 0})
	if err != nil {
		t.Fatal(err)
	}
	res4, err := agCycle.RunTurn(context.Background(), "cycle test")
	if err != nil || res4.StopReason != StopLoopDetected || !sawCycleNudge || !sawCycleWrap || res4.Steps > 8 {
		t.Fatalf("expected multi-step cycle stopped fast with nudge/wrap, got res=%+v nudge=%t wrap=%t err=%v",
			res4, sawCycleNudge, sawCycleWrap, err)
	}

	// 5. Non-periodic duplicate reads of unmodified files are blocked on 3rd read.
	seqFiles := []string{"a.txt", "b.txt", "a.txt", "c.txt", "a.txt"}
	seqIdx := 0
	var sawDedupNotice bool
	dedupProvider := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			for _, tr := range last.ToolResults {
				if strings.Contains(tr.Content, "already read multiple times") {
					sawDedupNotice = true
				}
			}
			if seqIdx >= len(seqFiles) {
				return &llm.Response{Content: "<final>Done without re-reading.</final>"}, nil
			}
			target := seqFiles[seqIdx]
			seqIdx++
			return &llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"` + target + `"}`),
				}},
			}, nil
		},
	}
	agDedup, err := New(Options{Provider: dedupProvider, Tools: reg, MaxSteps: 0})
	if err != nil {
		t.Fatal(err)
	}
	res5, err := agDedup.RunTurn(context.Background(), "dedup test")
	if err != nil || res5.StopReason != StopDone || !sawDedupNotice {
		t.Fatalf("expected duplicate read guard on 3rd read, got res=%+v sawDedup=%t err=%v", res5, sawDedupNotice, err)
	}
}

func TestProgressFinalContinuation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	step := 0
	sawContinuation := false
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			step++
			last := req.Messages[len(req.Messages)-1]
			if strings.Contains(last.Content, "Continue immediately from your progress update") {
				sawContinuation = true
			}
			switch step {
			case 1:
				return &llm.Response{Content: "<progress>reading a.txt</progress>"}, nil
			case 2:
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"a.txt"}`),
				}}}, nil
			case 3:
				return &llm.Response{Content: "<progress>still investigating</progress>"}, nil
			default:
				return &llm.Response{Content: "<final>All done.</final>"}, nil
			}
		},
	}
	var texts []string
	ag, err := New(Options{
		Provider: hp,
		Tools:    reg,
		OnEvent: func(ev Event) {
			if ev.Kind == EventText {
				texts = append(texts, ev.Text)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "inspect")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopDone || res.Text != "All done." || res.Steps != 4 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !sawContinuation {
		t.Fatal("expected continuation notice after explicit <progress> update")
	}
	for _, tx := range texts {
		if strings.Contains(tx, "<progress>") || strings.Contains(tx, "<final>") {
			t.Fatalf("protocol tag leaked into event text: %q", tx)
		}
	}
}

func TestPlainTextCompletesWithoutImplicitNudge(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, _ llm.Request) (*llm.Response, error) {
			calls++
			if calls == 1 {
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"a.txt"}`),
				}}}, nil
			}
			return &llm.Response{Content: "status update"}, nil
		},
	}
	ag, err := New(Options{Provider: hp, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "inspect")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopDone || res.Steps != 2 || res.Text != "status update" {
		t.Fatalf("expected plain text to finish cleanly at step 2, got %+v", res)
	}
}

func TestEmptyResponseRecovery(t *testing.T) {
	dir := t.TempDir()
	reg, err := tools.NewRegistry(tools.Options{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, _ llm.Request) (*llm.Response, error) {
			calls++
			if calls == 1 {
				return &llm.Response{StopReason: "pause_turn"}, nil
			}
			if calls == 2 {
				return &llm.Response{Content: ""}, nil
			}
			return &llm.Response{Content: "<final>recovered</final>"}, nil
		},
	}
	ag, err := New(Options{Provider: hp, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "hi")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopDone || res.Text != "recovered" || res.Steps != 3 {
		t.Fatalf("unexpected recovery result: %+v", res)
	}
}

func TestReadFileOutputIsNotOffloaded(t *testing.T) {
	dir := t.TempDir()
	content := strings.Repeat("line of text\n", 100)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	ctxCtl := contextctl.New(100000, t.TempDir())
	ctxCtl.MaxToolOutBytes = 100
	step := 0
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, _ llm.Request) (*llm.Response, error) {
			step++
			if step == 1 {
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"a.txt"}`),
				}}}, nil
			}
			return &llm.Response{Content: "<final>done</final>"}, nil
		},
	}
	offloaded := 0
	ag, err := New(Options{
		Provider: hp,
		Tools:    reg,
		Context:  ctxCtl,
		OnEvent: func(ev Event) {
			if ev.Kind == EventOffloaded {
				offloaded++
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ag.RunTurn(context.Background(), "read a.txt"); err != nil {
		t.Fatal(err)
	}
	if offloaded != 0 {
		t.Fatalf("read_file output should not be offloaded, got %d offload events", offloaded)
	}
	found := false
	for _, m := range ag.history {
		for _, tr := range m.ToolResults {
			if tr.Name != "read_file" {
				continue
			}
			found = true
			if strings.Contains(tr.Content, "saved to") || !strings.Contains(tr.Content, "line of text") {
				t.Fatalf("read_file result was truncated/offloaded: %q", tr.Content[:min(120, len(tr.Content))])
			}
		}
	}
	if !found {
		t.Fatal("expected a read_file tool result in history")
	}
}

func TestTodoStatePersistsAcrossResumeAndInjectPrompt(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(t.TempDir(), dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("todo")
	if err != nil {
		t.Fatal(err)
	}
	mock := &llm.ScriptedMock{
		Model: "mock",
		Turns: []llm.MockTurn{
			{ToolCalls: []llm.MockToolCall{{
				Name:  "todo_write",
				Input: json.RawMessage(`{"todos":[{"id":"t1","content":"Finish plan","status":"in_progress"}]}`),
			}}},
			{Text: "<final>paused</final>"},
			{Text: "<final>paused</final>"},
		},
	}
	ag, err := New(Options{Provider: mock, Tools: reg, Session: sess})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "plan it")
	if err != nil || res.StopReason != StopDone {
		t.Fatalf("run turn: res=%+v err=%v", res, err)
	}
	if len(reg.Todos()) != 1 || reg.Todos()[0].Content != "Finish plan" {
		t.Fatalf("registry todos = %+v", reg.Todos())
	}

	reopened, err := store.Open(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	reg2, err := tools.NewRegistry(tools.Options{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	ag2, err := New(Options{Provider: &llm.ScriptedMock{Model: "mock"}, Tools: reg2, Session: reopened})
	if err != nil {
		t.Fatal(err)
	}
	if len(reg2.Todos()) != 1 || reg2.Todos()[0].Content != "Finish plan" {
		t.Fatalf("resumed todos = %+v", reg2.Todos())
	}
	if note := ag2.buildTailStateNotice(0, true, false); !strings.Contains(note, "Current todo list") || !strings.Contains(note, "Finish plan") {
		t.Fatalf("todo list missing from resumed tail notice:\n%s", note)
	}
	if prompt := ag2.effectiveSystemPrompt(); strings.Contains(prompt, "Current todo list") {
		t.Fatalf("volatile todo list should not mutate top-level system prompt:\n%s", prompt)
	}

	ag2.Reset()
	if len(reg2.Todos()) != 0 {
		t.Fatalf("Reset should clear todos, got %+v", reg2.Todos())
	}
	reopened2, err := store.Open(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	reg3, _ := tools.NewRegistry(tools.Options{Root: dir})
	if _, err := New(Options{Provider: &llm.ScriptedMock{Model: "mock"}, Tools: reg3, Session: reopened2}); err != nil {
		t.Fatal(err)
	}
	if len(reg3.Todos()) != 0 {
		t.Fatalf("cleared todo state persisted wrong: %+v", reg3.Todos())
	}
}

func TestProjectDocsStaticPrefixAndVolatileSplit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Always run go test before replying."), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	var prefixes []string
	var volatiles []string
	var tails []string
	step := 0
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			prefixes = append(prefixes, req.SystemPrefix)
			volatiles = append(volatiles, req.System)
			if len(req.Messages) > 0 {
				tails = append(tails, req.Messages[len(req.Messages)-1].Content)
			}
			step++
			if step == 1 {
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "todo_write",
					Input: json.RawMessage(`{"todos":[{"id":"1","content":"Check tests","status":"completed"}]}`),
				}}}, nil
			}
			return &llm.Response{Content: "<final>done</final>"}, nil
		},
	}
	ag, err := New(Options{Provider: hp, Tools: reg, PromptCache: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "check")
	if err != nil || res.StopReason != StopDone {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if len(prefixes) != 2 || prefixes[0] != prefixes[1] {
		t.Fatalf("expected SystemPrefix to remain immutable for prompt caching; got %d prefixes", len(prefixes))
	}
	if len(volatiles) != 2 || volatiles[0] != volatiles[1] {
		t.Fatalf("expected req.System to remain cache-stable across todo updates; got %q vs %q", volatiles[0], volatiles[1])
	}
	if !strings.Contains(prefixes[0], "Always run go test before replying.") {
		t.Fatalf("expected AGENTS.md loaded into SystemPrefix")
	}
	if strings.Contains(prefixes[0], "search_files") || !strings.Contains(prefixes[0], "grep_files") {
		t.Fatalf("expected grep_files (not search_files) in SystemPrefix")
	}
	if !strings.Contains(volatiles[0], "Active permission mode:") {
		t.Fatalf("expected System to contain permission mode, got:\n%s", volatiles[0])
	}
	if !strings.Contains(tails[1], "Check tests") || !strings.Contains(tails[1], "Current todo list") {
		t.Fatalf("expected updated todos delivered in tail message, got:\n%s", tails[1])
	}
}

func TestReactiveContextOverflowRecoveryAndTokenBudget(t *testing.T) {
	dir := t.TempDir()
	bigText := strings.Repeat("line of code for context overflow\n", 180)
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(bigText), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Overflow error triggers emergency compaction and retries transparently.
	step := 0
	overflowedOnce := false
	hp := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			step++
			if step == 1 {
				return &llm.Response{ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"big.txt"}`),
				}}}, nil
			}
			if step == 2 {
				overflowedOnce = true
				return nil, &llm.APIError{StatusCode: 400, Type: "invalid_request_error", Message: "context_length_exceeded: prompt is too long"}
			}
			return &llm.Response{Content: "<final>recovered after emergency compact</final>"}, nil
		},
	}
	ctxCtl := contextctl.New(100000, t.TempDir())
	ctxCtl.MaxToolOutBytes = 1000
	var compactEvents int
	ag, err := New(Options{
		Provider:       hp,
		Tools:          reg,
		Context:        ctxCtl,
		CompactionMode: "structural",
		OnEvent: func(ev Event) {
			if ev.Kind == EventCompacted {
				compactEvents++
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "inspect big.txt")
	if err != nil || res.StopReason != StopDone || !overflowedOnce || compactEvents == 0 {
		t.Fatalf("expected reactive overflow recovery: res=%+v overflow=%t compacts=%d err=%v", res, overflowedOnce, compactEvents, err)
	}

	// 2. MaxTurnTokens stops gracefully with StopTokenBudget.
	budgetCalls := 0
	budgetProvider := &llm.HandlerProvider{
		ModelName: "mock",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			budgetCalls++
			if len(req.Tools) == 0 {
				return &llm.Response{Content: "Budget wrap-up.", Usage: llm.Usage{InputTokens: 20, OutputTokens: 10}}, nil
			}
			return &llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"big.txt","limit":5}`),
				}},
				Usage: llm.Usage{InputTokens: 150, OutputTokens: 50},
			}, nil
		},
	}
	agBudget, err := New(Options{
		Provider:      budgetProvider,
		Tools:         reg,
		MaxTurnTokens: 180,
	})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := agBudget.RunTurn(context.Background(), "run within budget")
	if err != nil || resB.StopReason != StopTokenBudget || resB.Text != "Budget wrap-up." {
		t.Fatalf("expected StopTokenBudget, got res=%+v err=%v", resB, err)
	}
}

func TestLLMCompactionAndFallback(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	// Test LLM summarization path via CompactWithContext.
	hp := &llm.HandlerProvider{
		ModelName: "handler-llm",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			if strings.Contains(req.SystemPrefix, "compress coding-agent conversation") {
				if req.ThinkingMode != "disabled" {
					t.Fatalf("expected compaction summarizer to disable thinking, got %q", req.ThinkingMode)
				}
				return &llm.Response{Content: "Concise LLM handoff summary.", Usage: llm.Usage{InputTokens: 30, OutputTokens: 10}}, nil
			}
			return &llm.Response{Content: "<final>ok</final>"}, nil
		},
	}
	ctxCtl := contextctl.New(5000, t.TempDir())
	ctxCtl.KeepRecent = 2
	ag, err := New(Options{Provider: hp, Tools: reg, Context: ctxCtl, CompactionMode: "llm"})
	if err != nil {
		t.Fatal(err)
	}
	ag.history = []llm.Message{
		{Role: llm.RoleUser, Content: "u1"},
		{Role: llm.RoleAssistant, Content: "a1"},
		{Role: llm.RoleUser, Content: "u2"},
		{Role: llm.RoleAssistant, Content: "a2"},
		{Role: llm.RoleUser, Content: "u3"},
		{Role: llm.RoleAssistant, Content: "a3"},
	}
	msg, err := ag.CompactWithContext(context.Background())
	if err != nil || !strings.Contains(msg, "folded") {
		t.Fatalf("CompactWithContext unexpected: msg=%q err=%v", msg, err)
	}
	if !strings.Contains(ag.history[0].Content, "Concise LLM handoff summary.") {
		t.Fatalf("expected LLM summary in history[0], got %q", ag.history[0].Content)
	}
}

func TestConcurrentReadBatchSelectiveInvalidationAndUsageResume(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("content of "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(t.TempDir(), dir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.Create("batch")
	if err != nil {
		t.Fatal(err)
	}

	step := 0
	hp := &llm.HandlerProvider{
		ModelName: "handler-batch",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			step++
			switch step {
			case 1:
				// Batch read a.txt and b.txt together.
				return &llm.Response{
					Usage: llm.Usage{InputTokens: 100, OutputTokens: 20},
					ToolCalls: []llm.ToolCall{
						{ID: "c1", Name: "read_file", Input: json.RawMessage(`{"path":"a.txt"}`)},
						{ID: "c2", Name: "read_file", Input: json.RawMessage(`{"path":"b.txt"}`)},
					},
				}, nil
			case 2:
				// Verify exact order of results, then re-read both (2nd read allowed) and edit a.txt.
				last := req.Messages[len(req.Messages)-1]
				if len(last.ToolResults) != 2 || !strings.Contains(last.ToolResults[0].Content, "a.txt") || !strings.Contains(last.ToolResults[1].Content, "b.txt") {
					t.Fatalf("unexpected batch result order: %+v", last.ToolResults)
				}
				return &llm.Response{
					Usage: llm.Usage{InputTokens: 120, OutputTokens: 25},
					ToolCalls: []llm.ToolCall{
						{ID: "c3", Name: "read_file", Input: json.RawMessage(`{"path":"a.txt"}`)},
						{ID: "c4", Name: "read_file", Input: json.RawMessage(`{"path":"b.txt"}`)},
						{ID: "c5", Name: "edit_file", Input: json.RawMessage(`{"path":"a.txt","old_text":"content of a.txt","new_text":"updated a.txt"}`)},
					},
				}, nil
			case 3:
				// Now re-read a.txt (should succeed because a.txt was edited!) AND b.txt (3rd read -> dedup blocked!).
				return &llm.Response{
					Usage: llm.Usage{InputTokens: 140, OutputTokens: 25},
					ToolCalls: []llm.ToolCall{
						{ID: "c6", Name: "read_file", Input: json.RawMessage(`{"path":"a.txt"}`)},
						{ID: "c7", Name: "read_file", Input: json.RawMessage(`{"path":"b.txt"}`)},
					},
				}, nil
			default:
				last := req.Messages[len(req.Messages)-1]
				if !strings.Contains(last.ToolResults[0].Content, "updated a.txt") {
					t.Fatalf("expected modified a.txt to be re-readable, got %q", last.ToolResults[0].Content)
				}
				if !strings.Contains(last.ToolResults[1].Content, "already read multiple times") {
					t.Fatalf("expected unmodified b.txt 3rd read to be deduped, got %q", last.ToolResults[1].Content)
				}
				return &llm.Response{
					Content: "<final>verified selective invalidation</final>",
					Usage:   llm.Usage{InputTokens: 150, OutputTokens: 15},
				}, nil
			}
		},
	}

	ag, err := New(Options{Provider: hp, Tools: reg, Session: sess})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "batch test")
	if err != nil || res.StopReason != StopDone {
		t.Fatalf("unexpected res=%+v err=%v", res, err)
	}

	// Reopen session and verify cumulative usage restored.
	reloaded, err := store.Open(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	ag2, err := New(Options{Provider: hp, Tools: reg, Session: reloaded})
	if err != nil {
		t.Fatal(err)
	}
	if ag2.Usage().InputTokens != 510 || ag2.Usage().OutputTokens != 85 {
		t.Fatalf("restored usage = %+v, want 510 in / 85 out", ag2.Usage())
	}
}

func TestConsecutiveErrorRecoveryAndAbort(t *testing.T) {
	dir := t.TempDir()
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	step := 0
	sawDiag := false
	hp := &llm.HandlerProvider{
		ModelName: "handler-err",
		Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			if len(req.Tools) == 0 {
				return &llm.Response{Content: "Stopped after repeated tool errors."}, nil
			}
			last := req.Messages[len(req.Messages)-1]
			if strings.Contains(last.Content, "Multiple consecutive tool calls failed") {
				sawDiag = true
			}
			step++
			// Use distinct missing paths so cycle detector doesn't trigger before error detector.
			return &llm.Response{
				ToolCalls: []llm.ToolCall{{
					ID:    llm.NewCallID(),
					Name:  "read_file",
					Input: json.RawMessage(`{"path":"missing_` + strconv.Itoa(step) + `.txt"}`),
				}},
			}, nil
		},
	}
	ag, err := New(Options{Provider: hp, Tools: reg})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "err loop")
	if err != nil || res.StopReason != StopLoopDetected || !sawDiag || res.Steps != 7 {
		t.Fatalf("expected StopLoopDetected at 7 consecutive errors with diag, got res=%+v sawDiag=%t err=%v", res, sawDiag, err)
	}
}
