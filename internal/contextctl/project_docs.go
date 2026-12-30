package contextctl

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxProjectDocBytes      = 8 * 1024
	maxTotalProjectDocBytes = 12 * 1024
)

// ProjectDoc represents an instruction file discovered at the workspace root.
type ProjectDoc struct {
	Name      string
	Path      string
	Content   string
	Truncated bool
}

var projectDocCandidates = []string{
	"AGENTS.md",
	"CLAUDE.md",
	"GOCODE.md",
	".gocode/AGENTS.md",
	".claude/CLAUDE.md",
}

// LoadProjectDocs discovers and loads bounded project-level instruction files
// (such as AGENTS.md or CLAUDE.md) from workdir.
func LoadProjectDocs(workdir string) []ProjectDoc {
	if strings.TrimSpace(workdir) == "" {
		return nil
	}
	absRoot, err := filepath.Abs(workdir)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var docs []ProjectDoc
	totalBytes := 0

	for _, rel := range projectDocCandidates {
		if totalBytes >= maxTotalProjectDocBytes {
			break
		}
		full := filepath.Join(absRoot, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil || info.IsDir() || info.Size() == 0 {
			continue
		}
		canon := strings.ToLower(filepath.Clean(full))
		if resolved, rErr := filepath.EvalSymlinks(full); rErr == nil {
			canon = strings.ToLower(filepath.Clean(resolved))
		}
		if seen[canon] {
			continue
		}
		seen[canon] = true

		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		text := strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
		if text == "" {
			continue
		}
		limit := min(maxProjectDocBytes, maxTotalProjectDocBytes-totalBytes)
		truncated := false
		if len(text) > limit {
			text = ClipPrefixUTF8(text, limit) + "\n... [truncated]"
			truncated = true
		}
		totalBytes += len(text)
		docs = append(docs, ProjectDoc{
			Name:      rel,
			Path:      full,
			Content:   text,
			Truncated: truncated,
		})
	}
	return docs
}

// FormatProjectDocs formats loaded project instruction files for injection into
// the static SystemPrefix.
func FormatProjectDocs(docs []ProjectDoc) string {
	if len(docs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Project instructions (auto-loaded from workspace; follow these conventions):\n")
	for i, doc := range docs {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "--- %s ---\n%s\n", doc.Name, doc.Content)
	}
	return strings.TrimRight(b.String(), "\n")
}
