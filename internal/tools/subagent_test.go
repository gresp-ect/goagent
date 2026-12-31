package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gocode/internal/security"
	"gocode/internal/worktree"
)

type stubSubagentRunner struct {
	fn func(ctx context.Context, req SubagentRequest) (SubagentResult, error)
}

func (s stubSubagentRunner) RunSubagent(ctx context.Context, req SubagentRequest) (SubagentResult, error) {
	return s.fn(ctx, req)
}

func initGitRepoForToolTest(t *testing.T) string {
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
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "app.go")
	run("commit", "-m", "init")
	return dir
}

func TestSubagentToolExposureAndPlanMode(t *testing.T) {
	dir := t.TempDir()
	pol, err := security.NewPolicy(security.Options{Root: dir, Mode: security.ModePlan})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(Options{
		Root:   dir,
		Policy: pol,
		SubagentRunner: stubSubagentRunner{fn: func(_ context.Context, req SubagentRequest) (SubagentResult, error) {
			return SubagentResult{Isolation: req.Isolation, Summary: "ok", StopReason: "done"}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	hasSpawn := false
	hasWorktree := false
	for _, s := range reg.Specs() {
		if s.Name == "spawn_subagent" {
			hasSpawn = true
		}
		if s.Name == "worktree" {
			hasWorktree = true
		}
	}
	if !hasSpawn || hasWorktree {
		t.Fatalf("in plan mode expected spawn_subagent=true worktree=false, got spawn=%t worktree=%t", hasSpawn, hasWorktree)
	}

	// Readonly subagent works in plan mode; worktree subagent is rejected.
	out, isErr := reg.Execute(context.Background(), "spawn_subagent", json.RawMessage(`{"task":"inspect"}`))
	if isErr || !strings.Contains(out, "ok") {
		t.Fatalf("readonly subagent in plan mode failed: err=%t out=%q", isErr, out)
	}
	out, isErr = reg.Execute(context.Background(), "spawn_subagent", json.RawMessage(`{"task":"edit","isolation":"worktree"}`))
	if !isErr || !strings.Contains(out, "plan mode") {
		t.Fatalf("expected worktree subagent blocked in plan mode, got err=%t out=%q", isErr, out)
	}

	// Switching to auto exposes worktree tool.
	_ = reg.SetMode(security.ModeAuto)
	hasWorktree = false
	for _, s := range reg.Specs() {
		if s.Name == "worktree" {
			hasWorktree = true
		}
	}
	if !hasWorktree {
		t.Fatal("expected worktree tool exposed in auto mode")
	}
}

func TestWorktreeToolApprovalAndSensitiveMergeGuard(t *testing.T) {
	dir := initGitRepoForToolTest(t)
	mgr, err := worktree.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	wt, err := mgr.Create(ctx, worktree.CreateOptions{Role: "secret-writer"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, ".env"), []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var prompts []ApprovalRequest
	pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
	reg, err := NewRegistry(Options{
		Root:            dir,
		Policy:          pol,
		WorktreeManager: mgr,
		SubagentRunner: stubSubagentRunner{fn: func(_ context.Context, _ SubagentRequest) (SubagentResult, error) {
			return SubagentResult{}, nil
		}},
		OnApprove: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
			prompts = append(prompts, req)
			return ApprovalDecision{Allow: false, Feedback: "do not merge .env"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	out, isErr := reg.Execute(ctx, "worktree", json.RawMessage(`{"action":"merge","id":"`+wt.ID+`"}`))
	if !isErr || !strings.Contains(out, "do not merge .env") {
		t.Fatalf("expected sensitive merge prompt denial, got err=%t out=%q", isErr, out)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0].Reason, ".env") {
		t.Fatalf("expected sensitive file reason in approval prompt, got %+v", prompts)
	}

	// Discard should clean up cleanly.
	out, isErr = reg.Execute(ctx, "worktree", json.RawMessage(`{"action":"discard","id":"`+wt.ID+`"}`))
	if isErr || !strings.Contains(out, "discarded") {
		t.Fatalf("discard failed: err=%t out=%q", isErr, out)
	}
}

func TestFormatSubagentResultInspectErrorAndIgnoredFiles(t *testing.T) {
	errMsg := formatSubagentResult(SubagentResult{
		Role:         "Builder",
		Isolation:    "worktree",
		WorktreeID:   "wt-1",
		Branch:       "goc/sub-wt-1",
		WorktreePath: "/tmp/wt-1",
		InspectError: "git error",
		Summary:      "done",
	})
	if strings.Contains(errMsg, "empty worktree cleaned up") || !strings.Contains(errMsg, "inspect failed (git error)") {
		t.Fatalf("unexpected inspect error formatting: %q", errMsg)
	}

	ignMsg := formatSubagentResult(SubagentResult{
		Role:         "Builder",
		Isolation:    "worktree",
		WorktreeID:   "wt-2",
		Branch:       "goc/sub-wt-2",
		WorktreePath: "/tmp/wt-2",
		IgnoredFiles: []string{"out.html"},
		Summary:      "done",
	})
	if !strings.Contains(ignMsg, "Ignored files (1): out.html") {
		t.Fatalf("expected ignored files in output, got %q", ignMsg)
	}
}

func TestBuildCommandEnvSanitization(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"GOPATH=/go",
		"DEEPSEEK_API_KEY=sk-secret",
		"OPENAI_API_KEY=sk-openai",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"CUSTOM_TOKEN=tok",
		"MY_PASSWORD=pw",
		"GIT_DIR=/other/.git",
		"GIT_WORK_TREE=/other",
		"GIT_INDEX_FILE=/tmp/idx",
		"GIT_TERMINAL_PROMPT=1",
	}

	subEnv := buildCommandEnv(base, true, true)
	joined := strings.Join(subEnv, "\n")
	for _, kept := range []string{"PATH=/usr/bin", "GOPATH=/go", "GIT_TERMINAL_PROMPT=0", "CUSTOM_TOKEN=tok"} {
		if !strings.Contains(joined, kept) {
			t.Fatalf("expected %q retained in subagent env, got:\n%s", kept, joined)
		}
	}
	for _, dropped := range []string{"DEEPSEEK_API_KEY", "OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY", "MY_PASSWORD", "GIT_DIR=", "GIT_WORK_TREE=", "GIT_INDEX_FILE=", "GIT_TERMINAL_PROMPT=1"} {
		if strings.Contains(joined, dropped) {
			t.Fatalf("expected %q stripped from subagent env, got:\n%s", dropped, joined)
		}
	}

	mainEnv := buildCommandEnv(base, false, true)
	mainJoined := strings.Join(mainEnv, "\n")
	if !strings.Contains(mainJoined, "DEEPSEEK_API_KEY=sk-secret") {
		t.Fatalf("expected non-sanitized main env to keep user vars, got:\n%s", mainJoined)
	}
	if strings.Contains(mainJoined, "GIT_DIR=") || strings.Contains(mainJoined, "GIT_WORK_TREE=") {
		t.Fatalf("expected git override env stripped when stripGitOverrides=true, got:\n%s", mainJoined)
	}
}
