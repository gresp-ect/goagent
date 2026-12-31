package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGitTest(t, dir, "init")
	runGitTest(t, dir, "config", "user.email", "test@example.com")
	runGitTest(t, dir, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc hello() string { return \"hi\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "main.go")
	runGitTest(t, dir, "commit", "-m", "init")
	return dir
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestManagerCreateInspectMergeRemove(t *testing.T) {
	dir := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".worktreeinclude"), []byte(".env.local\ncfg/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env.local"), []byte("PORT=8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "cfg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cfg", "local.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	wt, err := mgr.Create(ctx, CreateOptions{Role: "Feature Builder"})
	if err != nil {
		t.Fatal(err)
	}
	if wt.ID == "" || !strings.HasPrefix(wt.Branch, "goc/sub-") {
		t.Fatalf("unexpected worktree metadata: %+v", wt)
	}

	// .worktreeinclude entries should exist inside the worktree.
	if got, err := os.ReadFile(filepath.Join(wt.Path, ".env.local")); err != nil || string(got) != "PORT=8080\n" {
		t.Fatalf("expected .env.local copied into worktree, got %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(wt.Path, "cfg", "local.json")); err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("expected cfg/local.json copied into worktree, got %q err=%v", got, err)
	}

	// Modify tracked file and create a new untracked file inside the worktree.
	if err := os.WriteFile(filepath.Join(wt.Path, "main.go"), []byte("package main\n\nfunc hello() string { return \"hello worktree\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "extra.go"), []byte("package main\n\nfunc extra() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sum, err := mgr.Inspect(ctx, wt.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.HasChanges || len(sum.ChangedFiles) != 2 {
		t.Fatalf("expected 2 changed files, got %+v", sum.ChangedFiles)
	}
	if !strings.Contains(sum.Patch, "hello worktree") || !strings.Contains(sum.Patch, "func extra()") {
		t.Fatalf("unexpected patch:\n%s", sum.Patch)
	}

	list, err := mgr.List(ctx)
	if err != nil || len(list) != 1 || list[0].ID != wt.ID {
		t.Fatalf("unexpected List output: %+v err=%v", list, err)
	}

	res, err := mgr.Merge(ctx, wt.ID, MergeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Removed || len(res.ChangedFiles) != 2 {
		t.Fatalf("unexpected merge result: %+v", res)
	}

	// Main workspace should now reflect both edits.
	mainBytes, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil || !strings.Contains(string(mainBytes), "hello worktree") {
		t.Fatalf("main.go not updated after merge: %q err=%v", mainBytes, err)
	}
	extraBytes, err := os.ReadFile(filepath.Join(dir, "extra.go"))
	if err != nil || !strings.Contains(string(extraBytes), "func extra()") {
		t.Fatalf("extra.go not created after merge: %q err=%v", extraBytes, err)
	}

	// Worktree list should now be empty.
	after, err := mgr.List(ctx)
	if err != nil || len(after) != 0 {
		t.Fatalf("expected empty list after merge cleanup, got %+v err=%v", after, err)
	}
}

func TestManagerMergeConflictPreservesWorktree(t *testing.T) {
	dir := initTestRepo(t)
	mgr, err := NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	wt, err := mgr.Create(ctx, CreateOptions{Role: "Conflict Test"})
	if err != nil {
		t.Fatal(err)
	}

	// Diverge the exact same line in both main and worktree.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc hello() string { return \"main edit\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "main.go"), []byte("package main\n\nfunc hello() string { return \"wt edit\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.Merge(ctx, wt.ID, MergeOptions{}); err == nil {
		t.Fatal("expected merge conflict error")
	}

	// Main file should remain untouched and worktree should still exist.
	mainBytes, _ := os.ReadFile(filepath.Join(dir, "main.go"))
	if !strings.Contains(string(mainBytes), "main edit") {
		t.Fatalf("main.go should be preserved on conflict, got %q", mainBytes)
	}
	list, err := mgr.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("expected worktree preserved on conflict, got %+v err=%v", list, err)
	}

	if err := mgr.Remove(ctx, wt.ID); err != nil {
		t.Fatal(err)
	}
}

func TestManagerConcurrentCreateAndRemove(t *testing.T) {
	dir := initTestRepo(t)
	mgr, err := NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	const n = 4
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wt, err := mgr.Create(ctx, CreateOptions{Role: "worker"})
			if err != nil {
				errs <- err
				return
			}
			if _, err := os.Stat(filepath.Join(wt.Path, "main.go")); err != nil {
				errs <- err
				return
			}
			if err := mgr.Remove(ctx, wt.ID); err != nil {
				errs <- err
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestManagerWithGitignoredDotGocodeAndIgnoredArtifact(t *testing.T) {
	dir := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".gocode/\n*.html\n.env.local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".worktreeinclude"), []byte(".env.local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env.local"), []byte("TOKEN=abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", ".gitignore", ".worktreeinclude")
	runGitTest(t, dir, "commit", "-m", "add gitignore")

	mgr, err := NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	wt, err := mgr.Create(ctx, CreateOptions{Role: "HTML Builder"})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate subagent tool-outputs under .gocode/ inside the worktree (must not fail git add or leak).
	shotDir := filepath.Join(wt.Path, ".gocode", "tool-outputs", "screenshots")
	if err := os.MkdirAll(shotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shotDir, "full.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate a gitignored output artifact (*.html) created by the subagent.
	if err := os.WriteFile(filepath.Join(wt.Path, "pelican-bicycle.html"), []byte("<html>ok</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	sum, err := mgr.Inspect(ctx, wt.ID, true)
	if err != nil {
		t.Fatalf("Inspect failed when .gocode exists inside worktree: %v", err)
	}
	if !sum.HasChanges {
		t.Fatalf("expected HasChanges=true for gitignored artifact, got %+v", sum)
	}
	if len(sum.IgnoredFiles) != 1 || sum.IgnoredFiles[0] != "pelican-bicycle.html" {
		t.Fatalf("expected IgnoredFiles=[pelican-bicycle.html], got %+v", sum.IgnoredFiles)
	}

	res, err := mgr.Merge(ctx, wt.ID, MergeOptions{})
	if err != nil {
		t.Fatalf("Merge failed: %v", err)
	}
	if !res.Removed || len(res.IgnoredFiles) != 1 {
		t.Fatalf("unexpected MergeResult: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dir, "pelican-bicycle.html"))
	if err != nil || string(got) != "<html>ok</html>" {
		t.Fatalf("ignored artifact not copied back to main workspace: err=%v got=%q", err, got)
	}
}
