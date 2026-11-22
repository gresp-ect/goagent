package retrieval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gocode/internal/env"
)

func TestExtractTerms(t *testing.T) {
	text := "Bug: `pallets.Flask.add_url_rule` ignores the view function when the Blueprint name is empty. " +
		"The function should raise ValueError. See test_add_url_rule."
	terms := ExtractTerms(text, 12)
	joined := strings.ToLower(strings.Join(terms, " "))
	for _, want := range []string{"add_url_rule", "blueprint", "valueerror"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected term %q in %v", want, terms)
		}
	}
	for _, bad := range []string{"should", "function", "the"} {
		for _, term := range terms {
			if strings.EqualFold(term, bad) {
				t.Fatalf("stop word %q leaked into %v", bad, terms)
			}
		}
	}
}

func TestBuildFindsRelevantFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("src/blueprints.py", "def add_url_rule(self, name, view):\n    if not name:\n        raise ValueError('empty name')\n    return name\n")
	// Many test files match the query; a single result-capped recursive grep
	// would spend its whole budget here and never reach src/.
	for i := 0; i < 40; i++ {
		write("tests/test_case_"+string(rune('a'+i%26))+string(rune('a'+i/26))+".py",
			"def test_add_url_rule():\n    # Blueprint add_url_rule empty name ValueError\n    assert True\n")
	}
	write("docs/index.rst", "Blueprints add_url_rule documentation\n")

	e, err := env.NewLocal(env.LocalOptions{
		Root:             dir,
		CommandTimeout:   time.Minute,
		MaxReadBytes:     64 * 1024,
		MaxListEntries:   100,
		SearchMaxResults: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	res := Build(context.Background(), e, "Blueprint.add_url_rule should raise ValueError for an empty name", Options{})
	if res.Error != "" {
		t.Fatalf("retrieval error: %s", res.Error)
	}
	if !strings.Contains(res.Text, "src/blueprints.py") {
		t.Fatalf("expected source file in retrieval output, got:\n%s", res.Text)
	}
	if len(res.Files) == 0 || res.Files[0] != "src/blueprints.py" {
		t.Fatalf("expected source file ranked first, got %v", res.Files)
	}
	if strings.Contains(res.Text, "docs/index.rst") {
		t.Fatalf("docs should not be a top code candidate:\n%s", res.Text)
	}
}
