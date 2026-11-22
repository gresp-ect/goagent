package tools

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"

	"gocode/internal/env"
	"gocode/internal/session"
)

// --- read_file ---

type readFileTool struct {
	cfg   Config
	state *session.State
}

func (t *readFileTool) Spec() Spec {
	return Spec{
		Name:        "read_file",
		Description: "Read a text file from the workspace, with 1-based line numbers. Use start_line/end_line for large files.",
		Schema: objectSchema([]string{"path"}, map[string]any{
			"path":       map[string]any{"type": "string", "minLength": 1},
			"start_line": map[string]any{"type": "integer", "minimum": 1},
			"end_line":   map[string]any{"type": "integer", "minimum": 1},
		}),
	}
}

func (t *readFileTool) Validate(args map[string]any) error {
	start := intArg(args, "start_line", 0)
	end := intArg(args, "end_line", 0)
	if start > 0 && end > 0 && end < start {
		return fmt.Errorf("end_line (%d) must be >= start_line (%d)", end, start)
	}
	return nil
}

func (t *readFileTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	p := stringArg(args, "path")
	data, err := e.ReadFile(ctx, p)
	if err != nil {
		return Result{}, err
	}
	if env.IsLikelyBinary(data) {
		return Result{IsError: true, Content: fmt.Sprintf("%s appears to be a binary file; use search_code to locate text references instead.", p)}, nil
	}
	lines := splitLines(string(data))
	total := len(lines)
	if total == 0 {
		return Result{Content: fmt.Sprintf("%s is empty.", p), Meta: map[string]any{"path": p, "total_lines": 0}}, nil
	}
	start := intArg(args, "start_line", 1)
	if start < 1 {
		start = 1
	}
	end := intArg(args, "end_line", 0)
	if end <= 0 || end > total {
		end = total
	}
	if start > total {
		return Result{IsError: true, Content: fmt.Sprintf("start_line %d is beyond the end of %s (%d lines).", start, p, total)}, nil
	}
	maxLines := t.cfg.MaxFileReadLines
	truncated := false
	if end-start+1 > maxLines {
		end = start + maxLines - 1
		truncated = true
	}
	width := len(fmt.Sprintf("%d", end))
	var b strings.Builder
	for i := start; i <= end; i++ {
		b.WriteString(fmt.Sprintf("%*d\t%s\n", width, i, lines[i-1]))
	}
	if truncated {
		b.WriteString(fmt.Sprintf("\n[showing lines %d-%d of %d; use start_line/end_line to read more]\n", start, end, total))
	} else if start > 1 || end < total {
		b.WriteString(fmt.Sprintf("\n[lines %d-%d of %d]\n", start, end, total))
	}
	t.state.RecordRead(p, start, end, t.state.StepValue())
	return Result{
		Content: b.String(),
		Meta: map[string]any{
			"path": p, "total_lines": total, "start_line": start, "end_line": end,
			"range": fmt.Sprintf("%d-%d", start, end), "truncated": truncated,
		},
	}, nil
}

// --- write_file ---

type writeFileTool struct {
	cfg   Config
	state *session.State
}

func (t *writeFileTool) Spec() Spec {
	return Spec{
		Name:        "write_file",
		Description: "Create or fully overwrite a file. Prefer edit_file for existing files to keep changes minimal.",
		Schema: objectSchema([]string{"path", "content"}, map[string]any{
			"path":    map[string]any{"type": "string", "minLength": 1},
			"content": map[string]any{"type": "string"},
		}),
	}
}

func (t *writeFileTool) Validate(args map[string]any) error { return nil }

func (t *writeFileTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	p := stringArg(args, "path")
	content := stringArg(args, "content")
	old, oldErr := e.ReadFile(ctx, p)
	existed := oldErr == nil
	adds := countLines(content)
	dels := 0
	if existed {
		dels = countLines(string(old))
	}
	if err := e.WriteFile(ctx, p, []byte(content)); err != nil {
		return Result{}, err
	}
	t.state.RecordEdit(p, "write_file", adds, dels, t.state.StepValue())
	verb := "Wrote"
	if existed {
		verb = "Overwrote"
	}
	return Result{
		Content: fmt.Sprintf("%s %s (%d line(s)); old content removed: %d line(s).", verb, p, adds, dels),
		Meta:    map[string]any{"path": p, "edits": 1, "additions": adds, "deletions": dels},
	}, nil
}

// --- list_dir ---

type listDirTool struct {
	cfg   Config
	state *session.State
}

func (t *listDirTool) Spec() Spec {
	return Spec{
		Name:        "list_dir",
		Description: "List a directory tree (default depth 1, max 4). VCS and dependency directories are skipped.",
		Schema: objectSchema(nil, map[string]any{
			"path":  map[string]any{"type": "string"},
			"depth": map[string]any{"type": "integer", "minimum": 1, "maximum": 4},
		}),
	}
}

func (t *listDirTool) Validate(args map[string]any) error { return nil }

func (t *listDirTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	p := stringArg(args, "path")
	if p == "" {
		p = "."
	}
	depth := intArg(args, "depth", 1)
	entries, err := e.ListDir(ctx, p, depth)
	if err != nil {
		return Result{}, err
	}
	if len(entries) == 0 {
		return Result{Content: fmt.Sprintf("%s is empty.", p), Meta: map[string]any{"path": p, "entries": 0}}, nil
	}
	t.state.RecordList(p, len(entries), t.state.StepValue())
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Listing %s (depth %d):\n", p, depth))
	for i, entry := range entries {
		if i >= t.cfg.MaxListEntries {
			b.WriteString(fmt.Sprintf("... [%d more entries]\n", len(entries)-i))
			break
		}
		if entry.IsDir {
			b.WriteString("d " + entry.Path + "/\n")
		} else {
			b.WriteString(fmt.Sprintf("f %s (%dB)\n", entry.Path, entry.Size))
		}
	}
	return Result{Content: b.String(), Meta: map[string]any{"path": p, "entries": len(entries)}}, nil
}

// --- find_files ---

type findFilesTool struct {
	cfg Config
}

func (t *findFilesTool) Spec() Spec {
	return Spec{
		Name:        "find_files",
		Description: "Find files by glob pattern (supports **, e.g. **/*_test.go). Searches the workspace or a subdirectory.",
		Schema: objectSchema([]string{"pattern"}, map[string]any{
			"pattern": map[string]any{"type": "string", "minLength": 1},
			"path":    map[string]any{"type": "string"},
			"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 1000},
		}),
	}
}

func (t *findFilesTool) Validate(args map[string]any) error { return nil }

func (t *findFilesTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	pattern := stringArg(args, "pattern")
	root := stringArg(args, "path")
	if root == "" {
		root = "."
	}
	limit := intArg(args, "limit", 200)
	if limit > 1000 {
		limit = 1000
	}
	files, err := e.Glob(ctx, pattern, root, limit)
	if err != nil {
		return Result{}, err
	}
	if len(files) == 0 {
		return Result{Content: fmt.Sprintf("No files match %q under %s.", pattern, root), Meta: map[string]any{"pattern": pattern, "matches": 0}}, nil
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("%d file(s) matching %q:\n", len(files), pattern))
	for i, f := range files {
		if i >= 300 {
			b.WriteString(fmt.Sprintf("... [%d more]\n", len(files)-i))
			break
		}
		b.WriteString(f + "\n")
	}
	return Result{Content: b.String(), Meta: map[string]any{"pattern": pattern, "matches": len(files)}}, nil
}

// --- search_code ---

type searchCodeTool struct {
	cfg   Config
	state *session.State
}

func (t *searchCodeTool) Spec() Spec {
	return Spec{
		Name:        "search_code",
		Description: "Search file contents with a regular expression. Returns path:line matches. Use this to locate definitions, call sites and error strings.",
		Schema: objectSchema([]string{"pattern"}, map[string]any{
			"pattern":        map[string]any{"type": "string", "minLength": 1},
			"path":           map[string]any{"type": "string"},
			"glob":           map[string]any{"type": "string"},
			"case_sensitive": map[string]any{"type": "boolean"},
			"max_results":    map[string]any{"type": "integer", "minimum": 1, "maximum": 500},
		}),
	}
}

func (t *searchCodeTool) Validate(args map[string]any) error {
	pattern := stringArg(args, "pattern")
	expr := pattern
	if !boolArg(args, "case_sensitive") {
		expr = "(?i)" + expr
	}
	if _, err := regexp.Compile(expr); err != nil {
		return fmt.Errorf("pattern is not a valid regular expression: %v", err)
	}
	return nil
}

func (t *searchCodeTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	pattern := stringArg(args, "pattern")
	root := stringArg(args, "path")
	if root == "" {
		root = "."
	}
	glob := stringArg(args, "glob")
	maxResults := intArg(args, "max_results", t.cfg.SearchMaxResults)
	if maxResults > 500 {
		maxResults = 500
	}
	matches, err := e.Grep(ctx, env.GrepRequest{
		Pattern:       pattern,
		Path:          root,
		Glob:          glob,
		CaseSensitive: boolArg(args, "case_sensitive"),
		MaxResults:    maxResults,
	})
	if err != nil {
		return Result{}, err
	}
	t.state.RecordSearch(pattern, root, glob, len(matches), t.state.StepValue())
	if len(matches) == 0 {
		return Result{
			Content: fmt.Sprintf("No matches for %q under %s. Try a shorter identifier, check regex escaping, or use find_files.", pattern, root),
			Meta:    map[string]any{"pattern": pattern, "matches": 0},
		}, nil
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("%d match(es) for %q:\n", len(matches), pattern))
	lastPath := ""
	for _, m := range matches {
		if m.Path != lastPath {
			b.WriteString(m.Path + "\n")
			lastPath = m.Path
		}
		b.WriteString(fmt.Sprintf("  %d: %s\n", m.Line, strings.TrimRight(m.Text, "\r")))
	}
	return Result{Content: b.String(), Meta: map[string]any{"pattern": pattern, "matches": len(matches), "path": root, "glob": glob}}, nil
}

// --- helpers ---

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

func normalizeToolPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	return path.Clean(p)
}
