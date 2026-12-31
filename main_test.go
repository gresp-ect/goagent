package main

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocode/internal/tools"
)

func TestPromptAskUserCLI(t *testing.T) {
	req := tools.AskUserRequest{
		Question:    "Pick database",
		Options:     []string{"SQLite", "Postgres"},
		Recommended: "SQLite",
	}

	// Selecting the built-in Other fallback (index 3) reads custom answer.
	var out bytes.Buffer
	in := bufio.NewReader(strings.NewReader("3\nDuckDB\n"))
	ans, err := promptAskUserCLI(in, &out, req)
	if err != nil {
		t.Fatalf("promptAskUserCLI custom: %v", err)
	}
	if ans != "DuckDB" {
		t.Fatalf("got %q, want DuckDB", ans)
	}
	if !strings.Contains(out.String(), "SQLite (Recommended)") || !strings.Contains(out.String(), "3. Other") {
		t.Fatalf("unexpected CLI prompt output:\n%s", out.String())
	}

	// EOF without input returns an error cleanly.
	out.Reset()
	if _, err := promptAskUserCLI(bufio.NewReader(strings.NewReader("")), &out, req); err == nil {
		t.Fatal("expected error on EOF stdin")
	}
}

func TestFindDefaultConfigIn(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()

	if got := findDefaultConfigIn(cwd, home); got != "" {
		t.Fatalf("expected empty config path, got %q", got)
	}

	globalDir := filepath.Join(home, ".gocode")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	globalCfg := filepath.Join(globalDir, "config.json")
	if err := os.WriteFile(globalCfg, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := findDefaultConfigIn(cwd, home); got != globalCfg {
		t.Fatalf("got %q, want %q", got, globalCfg)
	}

	globalGocode := filepath.Join(globalDir, "gocode.json")
	if err := os.WriteFile(globalGocode, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := findDefaultConfigIn(cwd, home); got != globalGocode {
		t.Fatalf("got %q, want %q", got, globalGocode)
	}

	localCfg := filepath.Join(cwd, "gocode.json")
	if err := os.WriteFile(localCfg, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := findDefaultConfigIn(cwd, home); got != localCfg {
		t.Fatalf("got %q, want %q", got, localCfg)
	}
}
