package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverAndParseSkill(t *testing.T) {
	dir := t.TempDir()
	skDir := filepath.Join(dir, ".gocode", "skills", "review")
	if err := os.MkdirAll(skDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: code-review\ndescription: Run a thorough code review\n---\n\nCheck edge cases and tests."
	if err := os.WriteFile(filepath.Join(skDir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := Discover(dir)
	sk, ok := reg.Get("code-review")
	if !ok {
		t.Fatalf("expected code-review skill to be discovered")
	}
	if sk.Description != "Run a thorough code review" || !strings.Contains(sk.Body, "edge cases") {
		t.Fatalf("unexpected skill: %+v", sk)
	}
	if !strings.Contains(reg.PromptSummary(), "code-review") {
		t.Fatalf("missing skill in summary: %s", reg.PromptSummary())
	}
	emptyReg := Discover(t.TempDir())
	if len(emptyReg.List()) != 0 {
		t.Fatalf("expected no built-in skills by default, got %+v", emptyReg.List())
	}
}
