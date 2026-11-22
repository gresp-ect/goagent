package env

import (
	"strings"
	"testing"
)

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"*.go", "pkg/a.go", true},
		{"**/*.go", "a/b/c.go", true},
		{"**/*.go", "a.go", true},
		{"pkg/*.go", "pkg/a.go", true},
		{"pkg/*.go", "other/a.go", false},
		{"pkg/**/*.go", "pkg/a/b/c.go", true},
		{"**/test_*.py", "tests/unit/test_x.py", true},
		{"README.md", "README.md", true},
		{"README.md", "docs/README.md", true},
		{"*.md", "docs/README.md", true},
	}
	for _, tc := range cases {
		if got := MatchGlob(tc.pattern, tc.path); got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %t, want %t", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestResolveLocalTraversal(t *testing.T) {
	root := t.TempDir()
	if _, err := ResolveLocal(root, "../escape"); err == nil {
		t.Fatal("expected traversal error")
	}
	if _, err := ResolveLocal(root, "inside/file.go"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFilterDiff(t *testing.T) {
	diff := `diff --git a/src/a.go b/src/a.go
--- a/src/a.go
+++ b/src/a.go
@@ -1 +1 @@
-a
+b
diff --git a/.gocode/traces/x.jsonl b/.gocode/traces/x.jsonl
--- a/.gocode/traces/x.jsonl
+++ b/.gocode/traces/x.jsonl
@@ -1 +1 @@
-old
+new
diff --git a/logs/run_evaluation/report.json b/logs/run_evaluation/report.json
--- a/logs/run_evaluation/report.json
+++ b/logs/run_evaluation/report.json
@@ -1 +1 @@
-old
+new
`
	got := FilterDiff(diff)
	if !strings.Contains(got, "src/a.go") {
		t.Fatal("real source change was filtered out")
	}
	if strings.Contains(got, ".gocode") || strings.Contains(got, "logs/run_evaluation") {
		t.Fatalf("harness artifacts were not filtered:\n%s", got)
	}
}
