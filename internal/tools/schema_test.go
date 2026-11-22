package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateArgs(t *testing.T) {
	schema := objectSchema([]string{"path"}, map[string]any{
		"path":  map[string]any{"type": "string", "minLength": 1},
		"depth": map[string]any{"type": "integer", "minimum": 1, "maximum": 4},
	})
	cases := []struct {
		name string
		raw  string
		ok   bool
	}{
		{"valid", `{"path":"a.go","depth":2}`, true},
		{"empty defaults to empty object", ``, false},
		{"missing required", `{"depth":2}`, false},
		{"wrong type", `{"path":1}`, false},
		{"out of range", `{"path":"a","depth":9}`, false},
		{"unexpected property", `{"path":"a","extra":true}`, false},
		{"not an object", `[]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateArgs("test", json.RawMessage(tc.raw), schema)
			if tc.ok && err != nil {
				t.Fatalf("expected valid, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestValidateEnumAndNested(t *testing.T) {
	schema := objectSchema([]string{"steps"}, map[string]any{
		"steps": map[string]any{
			"type": "array", "minItems": 1,
			"items": objectSchema([]string{"description", "status"}, map[string]any{
				"description": map[string]any{"type": "string"},
				"status":      map[string]any{"type": "string", "enum": []any{"pending", "in_progress", "done"}},
			}),
		},
	})
	if _, err := ValidateArgs("plan", json.RawMessage(`{"steps":[{"description":"x","status":"done"}]}`), schema); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}
	_, err := ValidateArgs("plan", json.RawMessage(`{"steps":[{"description":"x","status":"nope"}]}`), schema)
	if err == nil || !strings.Contains(err.Error(), "must be one of") {
		t.Fatalf("expected enum error, got %v", err)
	}
}

func TestApplyUnifiedDiff(t *testing.T) {
	patch := `--- a/foo.txt
+++ b/foo.txt
@@ -1,3 +1,3 @@
 one
-two
+TWO
 three
`
	files, err := parseUnifiedDiff(patch)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(files))
	}
	out, adds, dels, err := applyFileHunks("one\ntwo\nthree\n", files[0])
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if out != "one\nTWO\nthree\n" {
		t.Fatalf("unexpected output %q", out)
	}
	if adds != 1 || dels != 1 {
		t.Fatalf("adds/dels = %d/%d", adds, dels)
	}
}

func TestApplyNewFileAndMultiHunk(t *testing.T) {
	newFile := `--- /dev/null
+++ b/new.txt
@@ -0,0 +1,2 @@
+hello
+world
`
	files, err := parseUnifiedDiff(newFile)
	if err != nil {
		t.Fatalf("parse new file: %v", err)
	}
	out, _, _, err := applyFileHunks("", files[0])
	if err != nil {
		t.Fatalf("apply new file: %v", err)
	}
	if out != "hello\nworld\n" {
		t.Fatalf("unexpected new file content %q", out)
	}

	multi := `--- a/f.txt
+++ b/f.txt
@@ -1,2 +1,2 @@
-a
+A
 b
@@ -4,2 +4,2 @@
-d
+D
 e
`
	files, err = parseUnifiedDiff(multi)
	if err != nil {
		t.Fatalf("parse multi: %v", err)
	}
	out, _, _, err = applyFileHunks("a\nb\nc\nd\ne\n", files[0])
	if err != nil {
		t.Fatalf("apply multi: %v", err)
	}
	if out != "A\nb\nc\nD\ne\n" {
		t.Fatalf("unexpected multi output %q", out)
	}
}

func TestPatchContextMismatchRejected(t *testing.T) {
	patch := `--- a/f.txt
+++ b/f.txt
@@ -1,2 +1,2 @@
-wrong
+X
 b
`
	files, err := parseUnifiedDiff(patch)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, _, _, err := applyFileHunks("a\nb\n", files[0]); err == nil {
		t.Fatal("expected context mismatch error")
	}
}

func TestPatchRemovedLineStartingWithDashes(t *testing.T) {
	// A removed line whose content starts with "--" renders as "--- comment".
	// It must not be mistaken for a new file header.
	patch := `--- a/f.txt
+++ b/f.txt
@@ -1,2 +1,2 @@
--- comment
+// comment
 keep
`
	files, err := parseUnifiedDiff(patch)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, _, _, err := applyFileHunks("-- comment\nkeep\n", files[0])
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if out != "// comment\nkeep\n" {
		t.Fatalf("unexpected output %q", out)
	}
}
