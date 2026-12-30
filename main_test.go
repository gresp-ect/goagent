package main

import (
	"bufio"
	"bytes"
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
