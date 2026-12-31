package security

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnifiedDiffAndApply(t *testing.T) {
	oldText := "line1\nline2\nline3\nline4\n"
	newText := "line1\nline2 modified\nline3\nline4\nline5\n"

	diff := UnifiedDiff("demo.txt", oldText, newText)
	if !strings.Contains(diff, "--- a/demo.txt") || !strings.Contains(diff, "-line2") || !strings.Contains(diff, "+line2 modified") {
		t.Fatalf("unexpected diff:\n%s", diff)
	}
	got, err := ApplyUnifiedPatch(oldText, diff)
	if err != nil {
		t.Fatalf("ApplyUnifiedPatch error: %v", err)
	}
	if got != newText {
		t.Fatalf("patched = %q, want %q", got, newText)
	}
}

func TestPolicyCommandAndPathReview(t *testing.T) {
	dir := t.TempDir()
	pol, err := NewPolicy(Options{Root: dir, AllowCommands: []string{"go test"}})
	if err != nil {
		t.Fatal(err)
	}

	if r := pol.ReviewCommand("git status"); r.Decision != DecisionAllow {
		t.Fatalf("git status = %+v, want Allow", r)
	}
	if r := pol.ReviewCommand("go test ./..."); r.Decision != DecisionAllow {
		t.Fatalf("go test = %+v, want Allow", r)
	}
	if r := pol.ReviewCommand("git status && rm -rf build"); r.Decision != DecisionAsk {
		t.Fatalf("chained command = %+v, want Ask", r)
	}
	if r := pol.ReviewCommand("rm -rf /"); r.Decision != DecisionDeny {
		t.Fatalf("rm -rf / = %+v, want Deny", r)
	}
	if _, r := pol.ReviewWritePath("../outside.txt"); r.Decision != DecisionDeny {
		t.Fatalf("escape path = %+v, want Deny", r)
	}
	if _, r := pol.ReviewWritePath(".env"); r.Decision != DecisionAsk {
		t.Fatalf(".env = %+v, want Ask", r)
	}
}

func TestPermissionModes(t *testing.T) {
	if m, err := ParseMode("read-only"); err != nil || m != ModePlan {
		t.Fatalf("ParseMode(read-only) = %q, %v", m, err)
	}
	if m, err := ParseMode("accept-edits"); err != nil || m != ModeAutoEdit {
		t.Fatalf("ParseMode(accept-edits) = %q, %v", m, err)
	}
	if m, err := ParseMode("bypass"); err != nil || m != ModeYolo {
		t.Fatalf("ParseMode(bypass) = %q, %v", m, err)
	}
	if _, err := ParseMode("invalid-mode"); err == nil {
		t.Fatal("expected error for invalid mode")
	}

	dir := t.TempDir()
	outside := filepath.Join(filepath.Dir(dir), "outside-demo.txt")
	pol, err := NewPolicy(Options{Root: dir, Mode: ModePlan, DenyCommands: []string{"forbidden-cmd"}})
	if err != nil {
		t.Fatal(err)
	}

	// PLAN: read-only
	if _, r := pol.ReviewReadPath("a.go"); r.Decision != DecisionAllow {
		t.Fatalf("plan read = %+v, want Allow", r)
	}
	if _, r := pol.ReviewWritePath("a.go"); r.Decision != DecisionDeny {
		t.Fatalf("plan write = %+v, want Deny", r)
	}
	if r := pol.ReviewCommand("git status"); r.Decision != DecisionAllow {
		t.Fatalf("plan git status = %+v, want Allow", r)
	}
	if r := pol.ReviewCommand("go test ./..."); r.Decision != DecisionDeny {
		t.Fatalf("plan go test = %+v, want Deny", r)
	}
	if r := pol.ReviewCommand("git status | cat"); r.Decision != DecisionDeny {
		t.Fatalf("plan pipe = %+v, want Deny", r)
	}

	// AUTO-EDIT: edits auto, dev commands ask
	if pol.CycleMode() != ModeAsk {
		t.Fatalf("cycle from plan = %s, want ask", pol.Mode())
	}
	if pol.CycleMode() != ModeAutoEdit {
		t.Fatalf("cycle from ask = %s, want auto-edit", pol.Mode())
	}
	if _, r := pol.ReviewWritePath("a.go"); r.Decision != DecisionAllow {
		t.Fatalf("auto-edit write = %+v, want Allow", r)
	}
	if _, r := pol.ReviewWritePath(".env"); r.Decision != DecisionAsk {
		t.Fatalf("auto-edit .env = %+v, want Ask", r)
	}
	if _, r := pol.ReviewWritePath(".git/config"); r.Decision != DecisionDeny {
		t.Fatalf("auto-edit .git = %+v, want Deny", r)
	}
	if r := pol.ReviewCommand("go test ./..."); r.Decision != DecisionAsk {
		t.Fatalf("auto-edit go test = %+v, want Ask", r)
	}

	// AUTO: edits + dev commands + safe chains auto; high-risk/redirects/subshell ask; deny blocked
	if pol.CycleMode() != ModeAuto {
		t.Fatalf("cycle from auto-edit = %s, want auto", pol.Mode())
	}
	if r := pol.ReviewCommand("go test ./..."); r.Decision != DecisionAllow {
		t.Fatalf("auto go test = %+v, want Allow", r)
	}
	if r := pol.ReviewCommand("go test ./... && go vet ./..."); r.Decision != DecisionAllow {
		t.Fatalf("auto safe chain = %+v, want Allow", r)
	}
	if r := pol.ReviewCommand("go test ./... 2>&1 | head -n 20"); r.Decision != DecisionAllow {
		t.Fatalf("auto safe pipe+2>&1 = %+v, want Allow", r)
	}
	if r := pol.ReviewCommand("go test ./... > out.txt"); r.Decision != DecisionAsk {
		t.Fatalf("auto file redirect = %+v, want Ask", r)
	}
	if r := pol.ReviewCommand("echo $(whoami)"); r.Decision != DecisionAsk {
		t.Fatalf("auto subshell = %+v, want Ask", r)
	}
	if r := pol.ReviewCommand("rm -rf build"); r.Decision != DecisionAsk {
		t.Fatalf("auto rm -rf = %+v, want Ask", r)
	}
	if r := pol.ReviewCommand("forbidden-cmd now"); r.Decision != DecisionDeny {
		t.Fatalf("auto custom deny = %+v, want Deny", r)
	}
	if r := pol.ReviewMCPTool("fs", "read"); r.Decision != DecisionAllow {
		t.Fatalf("auto mcp = %+v, want Allow", r)
	}

	// YOLO: bypasses prompts and workspace boundaries
	if pol.CycleMode() != ModeYolo {
		t.Fatalf("cycle from auto = %s, want yolo", pol.Mode())
	}
	if _, r := pol.ReviewReadPath(outside); r.Decision != DecisionAllow {
		t.Fatalf("yolo outside read = %+v, want Allow", r)
	}
	if _, r := pol.ReviewWritePath(outside); r.Decision != DecisionAllow {
		t.Fatalf("yolo outside write = %+v, want Allow", r)
	}
	if _, r := pol.ReviewWritePath(".env"); r.Decision != DecisionAllow {
		t.Fatalf("yolo .env write = %+v, want Allow", r)
	}
	if r := pol.ReviewCommand("rm -rf build && echo done"); r.Decision != DecisionAllow {
		t.Fatalf("yolo high-risk cmd = %+v, want Allow", r)
	}
	if r := pol.ReviewCommand("   "); r.Decision != DecisionDeny {
		t.Fatalf("yolo empty cmd = %+v, want Deny", r)
	}
	if pol.CycleMode() != ModePlan {
		t.Fatalf("cycle from yolo = %s, want plan", pol.Mode())
	}
}

func TestCommandClassificationSafety(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(filepath.Dir(dir), "outside-demo.txt")

	newPol := func(m Mode) *Policy {
		pol, err := NewPolicy(Options{Root: dir, Mode: m})
		if err != nil {
			t.Fatal(err)
		}
		return pol
	}

	plan := newPol(ModePlan)
	planCases := []struct {
		cmd  string
		want Decision
	}{
		{"git status", DecisionAllow},
		{"git diff", DecisionAllow},
		{"git log --oneline", DecisionAllow},
		{"git branch", DecisionAllow},
		{"git branch -a", DecisionAllow},
		{"git tag", DecisionAllow},
		{"git tag -l 'v*'", DecisionAllow},
		{"find . -name '*.go'", DecisionAllow},
		{"go version", DecisionAllow},
		{"git branch -D main", DecisionDeny},
		{"git branch new-branch", DecisionDeny},
		{"git tag -d v1", DecisionDeny},
		{"git tag v1", DecisionDeny},
		{"find . -delete", DecisionDeny},
		{"git diff --output=out.txt", DecisionDeny},
		{"go env -w GOFLAGS=-mod=mod", DecisionDeny},
		{"sed -i 's/a/b/' a.txt", DecisionDeny},
		{"go test ./...", DecisionDeny},
		{"git status | cat", DecisionDeny},
		{"cat .env", DecisionAsk},
		{"cat " + outside, DecisionDeny},
	}
	for _, tc := range planCases {
		if got := plan.ReviewCommand(tc.cmd); got.Decision != tc.want {
			t.Errorf("plan %q = %v (%s), want %v", tc.cmd, got.Decision, got.Reason, tc.want)
		}
	}

	ask := newPol(ModeAsk)
	askCases := []struct {
		cmd  string
		want Decision
	}{
		{"git status", DecisionAllow},
		{"cat .env", DecisionAsk},
		{"cat " + outside, DecisionDeny},
		{"find . -delete", DecisionAsk},
		{"git branch -D main", DecisionAsk},
		{"go test ./...", DecisionAsk},
	}
	for _, tc := range askCases {
		if got := ask.ReviewCommand(tc.cmd); got.Decision != tc.want {
			t.Errorf("ask %q = %v (%s), want %v", tc.cmd, got.Decision, got.Reason, tc.want)
		}
	}

	auto := newPol(ModeAuto)
	autoCases := []struct {
		cmd  string
		want Decision
	}{
		{`go test ./...`, DecisionAllow},
		{`go test ./... && go vet ./...`, DecisionAllow},
		{`git commit -m "fix bug"`, DecisionAllow},
		{`mkdir newdir`, DecisionAllow},
		{`cat .env`, DecisionAsk},
		{`find . -delete`, DecisionAsk},
		{`git branch -D main`, DecisionAsk},
		{`git push --force`, DecisionAsk},
		{`python -c "print(1)"`, DecisionAsk},
		{`node script.js`, DecisionAsk},
		{`sed -i s/a/b/ a.txt`, DecisionAsk},
		{`mkdir ` + outside, DecisionDeny},
	}
	for _, tc := range autoCases {
		if got := auto.ReviewCommand(tc.cmd); got.Decision != tc.want {
			t.Errorf("auto %q = %v (%s), want %v", tc.cmd, got.Decision, got.Reason, tc.want)
		}
	}

	// Structured argv review.
	if got := plan.ReviewCommandArgs("git", []string{"status"}, dir, false); got.Decision != DecisionAllow {
		t.Errorf("plan argv git status = %+v", got)
	}
	if got := plan.ReviewCommandArgs("git", []string{"branch", "-D", "main"}, dir, false); got.Decision != DecisionDeny {
		t.Errorf("plan argv git branch -D = %+v", got)
	}
	if got := auto.ReviewCommandArgs("go", []string{"test", "./..."}, dir, false); got.Decision != DecisionAllow {
		t.Errorf("auto argv go test = %+v", got)
	}
}

func TestCloneForRootAndGitEscapeGuards(t *testing.T) {
	dir := t.TempDir()
	wtDir := filepath.Join(dir, ".gocode", "worktrees", "wt-1")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}

	parent, err := NewPolicy(Options{
		Root:          dir,
		Mode:          ModeAsk,
		AllowCommands: []string{"mytool"},
		DenyCommands:  []string{"forbidden-cmd"},
	})
	if err != nil {
		t.Fatal(err)
	}

	child, err := parent.CloneForRoot(wtDir, ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	if child.Root() != wtDir || child.Mode() != ModeAuto {
		t.Fatalf("unexpected cloned policy: root=%s mode=%s", child.Root(), child.Mode())
	}
	if rev := child.ReviewCommandArgs("mytool", nil, wtDir, false); rev.Decision != DecisionAllow {
		t.Fatalf("expected inherited allow command in child policy, got %+v", rev)
	}
	if rev := child.ReviewCommandArgs("forbidden-cmd", nil, wtDir, false); rev.Decision != DecisionDeny {
		t.Fatalf("expected inherited deny command in child policy, got %+v", rev)
	}

	// Attached git flags pointing outside the worktree must be denied.
	if rev := child.ReviewCommandArgs("git", []string{"--git-dir=" + filepath.Join(dir, ".git"), "status"}, wtDir, false); rev.Decision != DecisionDeny {
		t.Fatalf("expected --git-dir outside worktree to be denied, got %+v", rev)
	}
	if rev := child.ReviewCommandArgs("git", []string{"--work-tree=" + dir, "status"}, wtDir, false); rev.Decision != DecisionDeny {
		t.Fatalf("expected --work-tree outside worktree to be denied, got %+v", rev)
	}
	if rev := child.ReviewCommandArgs("git", []string{"-C" + dir, "status"}, wtDir, false); rev.Decision != DecisionDeny {
		t.Fatalf("expected -C<parent> outside worktree to be denied, got %+v", rev)
	}
}
