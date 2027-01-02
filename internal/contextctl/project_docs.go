package contextctl

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxProjectDocBytes      = 8 * 1024
	maxTotalProjectDocBytes = 16 * 1024
	maxReservedMemoryBytes  = 3 * 1024
	maxIncludeDepth         = 3
)

// ProjectDoc represents an instruction or persistent memory file loaded for a session.
type ProjectDoc struct {
	Name      string
	Path      string
	Scope     string // "global" | "project" | "rules" | "memory"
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

var globalDocCandidates = []string{
	"GOCODE.md",
	"AGENTS.md",
	"CLAUDE.md",
}

// LoadProjectDocs discovers and loads bounded global, project, rules, and
// persistent memory files (.gocode/MEMORY.md) for workdir.
func LoadProjectDocs(workdir string) []ProjectDoc {
	return LoadProjectDocsWithGlobal(workdir, defaultGlobalDocsDir())
}

// LoadProjectDocsWithGlobal behaves like LoadProjectDocs with an explicit global
// configuration directory (e.g. ~/.gocode).
func LoadProjectDocsWithGlobal(workdir, globalDir string) []ProjectDoc {
	var rawDocs []ProjectDoc
	seenPaths := make(map[string]bool)

	if strings.TrimSpace(globalDir) != "" {
		absGlobal, err := filepath.Abs(globalDir)
		if err == nil {
			for _, rel := range globalDocCandidates {
				if doc, ok := loadSingleDoc(absGlobal, absGlobal, rel, "global", seenPaths); ok {
					rawDocs = append(rawDocs, doc)
					break
				}
			}
			for _, rulePath := range discoverRuleFiles(filepath.Join(absGlobal, "rules")) {
				if doc, ok := loadSingleDoc(absGlobal, absGlobal, rulePath, "rules", seenPaths); ok {
					rawDocs = append(rawDocs, doc)
				}
			}
		}
	}

	if strings.TrimSpace(workdir) != "" {
		absRoot, err := filepath.Abs(workdir)
		if err == nil {
			for _, rel := range projectDocCandidates {
				if doc, ok := loadSingleDoc(absRoot, absRoot, rel, "project", seenPaths); ok {
					rawDocs = append(rawDocs, doc)
				}
			}
			for _, rulePath := range discoverRuleFiles(filepath.Join(absRoot, ".gocode", "rules")) {
				if doc, ok := loadSingleDoc(absRoot, absRoot, rulePath, "rules", seenPaths); ok {
					rawDocs = append(rawDocs, doc)
				}
			}
			if doc, ok := loadSingleDoc(absRoot, absRoot, ".gocode/MEMORY.md", "memory", seenPaths); ok {
				rawDocs = append(rawDocs, doc)
			}
		}
	}

	deduped := dedupeDocs(rawDocs)
	// Reserve budget for persistent memory (.gocode/MEMORY.md) so large root
	// instruction files never starve durable project facts, while keeping the
	// deterministic load order intact for prompt caching.
	memoryReserve := 0
	for _, doc := range deduped {
		if doc.Scope == "memory" {
			memoryReserve += min(len(doc.Content), min(maxProjectDocBytes, maxReservedMemoryBytes))
		}
	}
	nonMemBudget := max(0, maxTotalProjectDocBytes-memoryReserve)
	nonMemUsed := 0
	totalBytes := 0
	var out []ProjectDoc
	for _, doc := range deduped {
		if totalBytes >= maxTotalProjectDocBytes {
			break
		}
		var limit int
		if doc.Scope == "memory" {
			limit = min(maxProjectDocBytes, maxTotalProjectDocBytes-totalBytes)
		} else {
			if nonMemUsed >= nonMemBudget {
				continue
			}
			limit = min(maxProjectDocBytes, nonMemBudget-nonMemUsed)
		}
		if len(doc.Content) > limit {
			doc.Content = ClipPrefixUTF8(doc.Content, limit) + "\n... [truncated]"
			doc.Truncated = true
		}
		totalBytes += len(doc.Content)
		if doc.Scope != "memory" {
			nonMemUsed += len(doc.Content)
		}
		out = append(out, doc)
	}
	return out
}

func defaultGlobalDocsDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".gocode")
}

func discoverRuleFiles(rulesDir string) []string {
	entries, err := os.ReadDir(rulesDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".md") {
			continue
		}
		names = append(names, ent.Name())
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, filepath.Join(rulesDir, name))
	}
	return out
}

func loadSingleDoc(scopeRoot, displayRoot, pathOrRel, scope string, seenPaths map[string]bool) (ProjectDoc, bool) {
	full := pathOrRel
	name := filepath.ToSlash(pathOrRel)
	if !filepath.IsAbs(full) {
		full = filepath.Join(scopeRoot, filepath.FromSlash(pathOrRel))
	} else if rel, err := filepath.Rel(displayRoot, full); err == nil {
		name = filepath.ToSlash(rel)
	}

	info, err := os.Stat(full)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return ProjectDoc{}, false
	}
	canon := canonicalDocPath(full)
	if seenPaths[canon] {
		return ProjectDoc{}, false
	}
	seenPaths[canon] = true

	raw, err := os.ReadFile(full)
	if err != nil {
		return ProjectDoc{}, false
	}
	text := strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
	if text == "" {
		return ProjectDoc{}, false
	}
	visited := map[string]bool{canon: true}
	resolved := resolveDocIncludes(text, full, scopeRoot, visited, 0)
	resolved = strings.TrimSpace(resolved)
	if resolved == "" {
		return ProjectDoc{}, false
	}
	return ProjectDoc{
		Name:    name,
		Path:    full,
		Scope:   scope,
		Content: resolved,
	}, true
}

func resolveDocIncludes(content, fromFile, scopeRoot string, visited map[string]bool, depth int) string {
	lines := strings.Split(content, "\n")
	fromDir := filepath.Dir(fromFile)
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "@") || len(trimmed) == 1 || strings.ContainsAny(trimmed[1:], " \t") {
			out = append(out, line)
			continue
		}
		if depth >= maxIncludeDepth {
			out = append(out, fmt.Sprintf("<!-- include skipped: max depth reached (%s) -->", trimmed[1:]))
			continue
		}
		ref := trimmed[1:]
		if filepath.IsAbs(ref) {
			out = append(out, fmt.Sprintf("<!-- include skipped: unsafe path %s -->", ref))
			continue
		}
		target := filepath.Clean(filepath.Join(fromDir, filepath.FromSlash(ref)))
		if !isInsideScope(scopeRoot, target) {
			out = append(out, fmt.Sprintf("<!-- include skipped: outside scope %s -->", ref))
			continue
		}
		canon := canonicalDocPath(target)
		if visited[canon] {
			out = append(out, fmt.Sprintf("<!-- include skipped: cycle detected %s -->", ref))
			continue
		}
		raw, err := os.ReadFile(target)
		if err != nil {
			out = append(out, fmt.Sprintf("<!-- include skipped: not found %s -->", ref))
			continue
		}
		incText := strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
		if incText == "" {
			continue
		}
		visited[canon] = true
		expanded := resolveDocIncludes(incText, target, scopeRoot, visited, depth+1)
		delete(visited, canon)
		out = append(out, fmt.Sprintf("<!-- included from %s -->", ref), expanded, fmt.Sprintf("<!-- end include %s -->", ref))
	}
	return strings.Join(out, "\n")
}

func isInsideScope(root, target string) bool {
	r, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	if rr, err := filepath.EvalSymlinks(r); err == nil {
		r = rr
	}
	t, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	if rt, err := filepath.EvalSymlinks(t); err == nil {
		t = rt
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func canonicalDocPath(p string) string {
	canon := strings.ToLower(filepath.Clean(p))
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		canon = strings.ToLower(filepath.Clean(resolved))
	}
	return canon
}

func dedupeDocs(docs []ProjectDoc) []ProjectDoc {
	if len(docs) <= 1 {
		return docs
	}
	seen := make(map[string]bool, len(docs))
	rev := make([]ProjectDoc, 0, len(docs))
	// Walk in reverse so project/memory entries take precedence over global duplicates.
	for i := len(docs) - 1; i >= 0; i-- {
		sum := sha256.Sum256([]byte(strings.TrimSpace(docs[i].Content)))
		key := hex.EncodeToString(sum[:])
		if seen[key] {
			continue
		}
		seen[key] = true
		rev = append(rev, docs[i])
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// FormatProjectDocs formats loaded project instruction files for injection into
// the static SystemPrefix.
func FormatProjectDocs(docs []ProjectDoc) string {
	if len(docs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Project instructions & memory (auto-loaded; follow project conventions):\n")
	for i, doc := range docs {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "--- %s ---\n%s\n", doc.Name, doc.Content)
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatMemoryReport renders a concise summary of loaded instruction and memory files.
func FormatMemoryReport(docs []ProjectDoc, workdir string) string {
	if len(docs) == 0 {
		return "No project instructions or persistent memory loaded (supports AGENTS.md, CLAUDE.md, GOCODE.md, .gocode/rules/*.md, .gocode/MEMORY.md)."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Loaded memory & instruction files (%d):\n", len(docs))
	for i, doc := range docs {
		displayPath := doc.Path
		if workdir != "" {
			if rel, err := filepath.Rel(workdir, doc.Path); err == nil && !strings.HasPrefix(rel, "..") {
				displayPath = filepath.ToSlash(rel)
			}
		}
		trunc := ""
		if doc.Truncated {
			trunc = " [truncated]"
		}
		scope := doc.Scope
		if scope == "" {
			scope = "project"
		}
		preview := oneLine(doc.Content, 72)
		fmt.Fprintf(&b, "  %d. [%s] %s (%d chars%s) — %s\n", i+1, scope, displayPath, len(doc.Content), trunc, preview)
	}
	return strings.TrimRight(b.String(), "\n")
}
