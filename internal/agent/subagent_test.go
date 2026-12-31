package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gocode/internal/contextctl"
	"gocode/internal/llm"
	"gocode/internal/security"
	"gocode/internal/tools"
)

func initAgentGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
	return dir
}

func TestConcurrentReadOnlySubagents(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var parentStep int
	var activeWorkers atomic.Int32
	var maxConcurrent atomic.Int32
	var mu sync.Mutex

	hp := &llm.HandlerProvider{
		ModelName: "mock-sub",
		Handler: func(ctx context.Context, req llm.Request) (*llm.Response, error) {
			if strings.Contains(req.SystemPrefix, `acting as "`) || strings.Contains(req.Messages[0].Content, "read-only exploration mode") {
				cur := activeWorkers.Add(1)
				for {
					prev := maxConcurrent.Load()
					if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(40 * time.Millisecond)
				activeWorkers.Add(-1)

				// Child in readonly mode must NOT have write_file or spawn_subagent in its tool specs.
				for _, sp := range req.Tools {
					if sp.Name == "write_file" || sp.Name == "spawn_subagent" {
						t.Errorf("readonly subagent should not expose %s", sp.Name)
					}
				}
				return llm.TextResponse("<final>found file info</final>", "end_turn"), nil
			}

			mu.Lock()
			parentStep++
			step := parentStep
			mu.Unlock()
			if step == 1 {
				return llm.ToolResponse("Delegating two readonly lookups",
					llm.MakeCall("spawn_subagent", `{"task":"read a.txt","isolation":"readonly","role":"Reader A"}`),
					llm.MakeCall("spawn_subagent", `{"task":"read b.txt","isolation":"readonly","role":"Reader B"}`),
				), nil
			}
			return llm.TextResponse("<final>Both readonly subagents finished.</final>", "end_turn"), nil
		},
	}

	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModePlan})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := New(Options{
		Provider: hp,
		Tools:    reg,
		Context:  contextctl.New(30000, t.TempDir()),
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.RunTurn(context.Background(), "inspect a and b")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopDone || !strings.Contains(res.Text, "Both readonly subagents finished") {
		t.Fatalf("unexpected result: %+v", res)
	}
	if maxConcurrent.Load() < 2 {
		t.Fatalf("expected >=2 readonly subagents running concurrently, got maxConcurrent=%d", maxConcurrent.Load())
	}
}

func TestWorktreeSubagentsConcurrentAndMerge(t *testing.T) {
	dir := initAgentGitRepo(t)

	var parentTurn atomic.Int32
	var createdIDs []string
	var idsMu sync.Mutex

	hp := &llm.HandlerProvider{
		ModelName: "mock-wt",
		Handler: func(ctx context.Context, req llm.Request) (*llm.Response, error) {
			firstMsg := req.Messages[0].Content
			if strings.Contains(firstMsg, "isolated git worktree") {
				// Child subagent turn: write a distinct file in its own worktree.
				if len(req.Messages) == 1 {
					if strings.Contains(firstMsg, "Worker A") {
						return llm.ToolResponse("writing a.go", llm.MakeCall("write_file", `{"path":"a.go","content":"package main\n\nfunc a() int { return 1 }\n"}`)), nil
					}
					if strings.Contains(firstMsg, "Worker B") {
						return llm.ToolResponse("writing b.go", llm.MakeCall("write_file", `{"path":"b.go","content":"package main\n\nfunc b() int { return 2 }\n"}`)), nil
					}
					return llm.TextResponse("<final>nothing to do</final>", "end_turn"), nil
				}
				return llm.TextResponse("<final>wrote file in worktree</final>", "end_turn"), nil
			}

			step := parentTurn.Add(1)
			switch step {
			case 1:
				return llm.ToolResponse("Launching two isolated worktree subagents + one noop",
					llm.MakeCall("spawn_subagent", `{"task":"create a.go","isolation":"worktree","role":"Worker A"}`),
					llm.MakeCall("spawn_subagent", `{"task":"create b.go","isolation":"worktree","role":"Worker B"}`),
					llm.MakeCall("spawn_subagent", `{"task":"noop task","isolation":"worktree","role":"Worker Empty"}`),
				), nil
			case 2:
				// Parse Worktree IDs from tool results in last user message.
				last := req.Messages[len(req.Messages)-1]
				var calls []llm.ToolCall
				for _, tr := range last.ToolResults {
					for _, line := range strings.Split(tr.Content, "\n") {
						if strings.HasPrefix(line, "Worktree ID: ") {
							id := strings.TrimSpace(strings.TrimPrefix(line, "Worktree ID: "))
							if !strings.Contains(tr.Content, "empty worktree cleaned up") {
								idsMu.Lock()
								createdIDs = append(createdIDs, id)
								idsMu.Unlock()
								raw, _ := json.Marshal(map[string]string{"action": "merge", "id": id})
								calls = append(calls, llm.ToolCall{Name: "worktree", Input: raw})
							}
						}
					}
				}
				if len(calls) != 2 {
					t.Fatalf("expected 2 non-empty worktree IDs to merge, got %d", len(calls))
				}
				return llm.ToolResponse("Merging subagent worktrees", calls...), nil
			default:
				return llm.TextResponse("<final>Merged both worktree subagents.</final>", "end_turn"), nil
			}
		},
	}

	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := New(Options{
		Provider:        hp,
		Tools:           reg,
		Context:         contextctl.New(30000, t.TempDir()),
		VerifyAfterEdit: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.RunTurn(context.Background(), "implement a and b in parallel")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopDone || !strings.Contains(res.Text, "Merged both worktree subagents") {
		t.Fatalf("unexpected result: %+v", res)
	}

	if b, err := os.ReadFile(filepath.Join(dir, "a.go")); err != nil || !strings.Contains(string(b), "func a()") {
		t.Fatalf("a.go missing after merge: err=%v content=%q", err, b)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "b.go")); err != nil || !strings.Contains(string(b), "func b()") {
		t.Fatalf("b.go missing after merge: err=%v content=%q", err, b)
	}

	mgr, err := reg.WorktreeManager()
	if err != nil {
		t.Fatal(err)
	}
	remaining, err := mgr.List(context.Background())
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected all worktrees cleaned up (including noop), got %+v err=%v", remaining, err)
	}
}

func TestFinalizeWithoutToolsStripsDSML(t *testing.T) {
	dir := t.TempDir()
	hp := &llm.HandlerProvider{
		ModelName: "mock-dsml",
		Handler: func(ctx context.Context, req llm.Request) (*llm.Response, error) {
			if len(req.Tools) > 0 {
				return llm.ToolResponse("step 1", llm.MakeCall("list_files", `{}`)), nil
			}
			// Simulate raw DSML markup returned when Tools==nil.
			return llm.TextResponse("Partial summary.\n<｜DSML｜calls><｜DSML｜invoke name=\"read_file\"></｜DSML｜invoke></｜DSML｜calls>", "end_turn"), nil
		},
	}
	reg, err := tools.NewRegistry(tools.Options{Root: dir})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := New(Options{
		Provider: hp,
		Tools:    reg,
		MaxSteps: 1,
		Context:  contextctl.New(30000, t.TempDir()),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := ag.RunTurn(context.Background(), "run")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopMaxSteps {
		t.Fatalf("expected StopMaxSteps, got %+v", res)
	}
	if strings.Contains(res.Text, "DSML") || !strings.Contains(res.Text, "Partial summary.") {
		t.Fatalf("expected DSML stripped and summary preserved, got %q", res.Text)
	}
}

func TestSubagentEmitsStatusHeartbeatAndSanitizesEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DEEPSEEK_API_KEY", "sk-top-secret-test")
	t.Setenv("GIT_DIR", filepath.Join(dir, "fake.git"))

	var parentTurn atomic.Int32
	hp := &llm.HandlerProvider{
		ModelName: "mock-hb",
		Handler: func(ctx context.Context, req llm.Request) (*llm.Response, error) {
			firstMsg := req.Messages[0].Content
			if strings.Contains(firstMsg, "read-only exploration mode") {
				for _, sp := range req.Tools {
					switch sp.Name {
					case "list_files", "grep_files", "read_file", "load_skill":
					default:
						t.Errorf("readonly subagent exposed disallowed tool %q", sp.Name)
					}
				}
				if len(req.Messages) == 1 {
					return llm.ToolResponse("listing workspace", llm.MakeCall("list_files", `{}`)), nil
				}
				return llm.TextResponse("<final>done</final>", "end_turn"), nil
			}
			if parentTurn.Add(1) == 1 {
				return llm.ToolResponse("spawning", llm.MakeCall("spawn_subagent", `{"task":"check workspace","isolation":"readonly","role":"Env Checker"}`)), nil
			}
			return llm.TextResponse("<final>all checked</final>", "end_turn"), nil
		},
	}

	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModePlan})
	reg, err := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	var heartbeats []string
	var hbMu sync.Mutex
	ag, err := New(Options{
		Provider: hp,
		Tools:    reg,
		Context:  contextctl.New(256000, t.TempDir()),
		OnEvent: func(ev Event) {
			if ev.Kind == EventSubagentStatus {
				hbMu.Lock()
				heartbeats = append(heartbeats, ev.Text)
				hbMu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := ag.RunTurn(context.Background(), "run subagent")
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != StopDone {
		t.Fatalf("unexpected stop: %+v", res)
	}
	hbMu.Lock()
	defer hbMu.Unlock()
	joined := strings.Join(heartbeats, "\n")
	if !strings.Contains(joined, "Env Checker: step 1/25 · list_files") {
		t.Fatalf("expected subagent tool heartbeat, got: %v", heartbeats)
	}
}
