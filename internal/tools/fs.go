package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gocode/internal/security"
)

var skipDirs = map[string]bool{
	".git":           true,
	".gocode":       true,
	"node_modules":   true,
	"vendor":         true,
	"__pycache__":    true,
	".venv":          true,
	"dist":           true,
	"target":         true,
	"reference":      true,
	"run_evaluation": true,
}

// --- 1. list_files ---

type listFilesTool struct{ r *Registry }

func (t listFilesTool) Name() string        { return "list_files" }
func (t listFilesTool) Description() string { return "List or find files and directories in the workspace." }
func (t listFilesTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":  map[string]any{"type": "string", "description": "Directory relative to workspace root (default '.')."},
			"depth": map[string]any{"type": "integer", "description": "Max traversal depth (default 3, or 8 when glob is set; max 12)."},
			"glob":  map[string]any{"type": "string", "description": "Optional filename or path glob filter (e.g. '*.go' or 'internal/**/*.go')."},
			"type":  map[string]any{"type": "string", "enum": []string{"all", "file", "dir"}, "description": "Entry type filter (default 'all')."},
		},
	}
}

func (t listFilesTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path  string `json:"path"`
		Depth int    `json:"depth"`
		Glob  string `json:"glob"`
		Type  string `json:"type"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("invalid args: %w", err)
		}
	}
	entryType := strings.ToLower(strings.TrimSpace(args.Type))
	if entryType == "" {
		entryType = "all"
	}
	if entryType != "all" && entryType != "file" && entryType != "dir" {
		return "", fmt.Errorf("invalid type %q (must be all, file, or dir)", args.Type)
	}
	if args.Depth <= 0 {
		if args.Glob != "" {
			args.Depth = 8
		} else {
			args.Depth = 3
		}
	}
	if args.Depth > 12 {
		args.Depth = 12
	}

	base, rev := t.r.policy.ReviewReadPath(args.Path)
	if rev.Decision == security.DecisionDeny {
		return "", errors.New(rev.Reason)
	}
	info, err := os.Stat(base)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is a file, not a directory", args.Path)
	}

	var b strings.Builder
	count := 0
	const maxEntries = 200
	const maxListBytes = 8 * 1024
	truncatedByBytes := false
	walkErr := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || p == base {
			return nil
		}
		if d.IsDir() && skipDirs[d.Name()] {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(base, p)
		slash := filepath.ToSlash(rel)
		depth := strings.Count(slash, "/") + 1
		if depth > args.Depth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if args.Glob != "" {
			if d.IsDir() {
				if entryType == "dir" && matchGlob(args.Glob, slash, d.Name()) {
					// Keep going to record matching dir below.
				} else {
					return nil
				}
			} else if !matchGlob(args.Glob, slash, d.Name()) {
				return nil
			}
		}
		if entryType == "file" && d.IsDir() {
			return nil
		}
		if entryType == "dir" && !d.IsDir() {
			return nil
		}
		if count >= maxEntries || b.Len() >= maxListBytes {
			truncatedByBytes = b.Len() >= maxListBytes
			return fs.SkipAll
		}
		if d.IsDir() {
			b.WriteString(slash + "/\n")
		} else {
			b.WriteString(slash + "\n")
		}
		count++
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return "", walkErr
	}
	if count == 0 {
		return "(no matching files)", nil
	}
	if truncatedByBytes {
		fmt.Fprintf(&b, "... (truncated at %d entries / 8KB; narrow path or glob)\n", count)
	} else if count >= maxEntries {
		fmt.Fprintf(&b, "... (truncated at %d entries; narrow path or glob)\n", maxEntries)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// --- 2. grep_files ---

type grepFilesTool struct{ r *Registry }

func (t grepFilesTool) Name() string { return "grep_files" }
func (t grepFilesTool) Description() string {
	return "Search for literal text or a regular expression across workspace files."
}
func (t grepFilesTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern":       map[string]any{"type": "string", "description": "Substring or regex pattern to search."},
			"path":          map[string]any{"type": "string", "description": "Optional directory or file path (default '.')."},
			"glob":          map[string]any{"type": "string", "description": "Optional file filter glob (e.g. '*.go' or 'internal/**/*.go')."},
			"regex":         map[string]any{"type": "boolean", "description": "Treat pattern as Go regexp (default false)."},
			"ignore_case":   map[string]any{"type": "boolean", "description": "Case-insensitive matching (default false)."},
			"context_lines": map[string]any{"type": "integer", "description": "Lines of context before/after each match (0..5, default 0)."},
			"output_mode":   map[string]any{"type": "string", "enum": []string{"matches", "files", "count"}, "description": "Output format (default 'matches')."},
			"max_results":   map[string]any{"type": "integer", "description": "Max matches/entries to return (default 60, max 200)."},
		},
		"required": []string{"pattern"},
	}
}

func (t grepFilesTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Pattern      string `json:"pattern"`
		Path         string `json:"path"`
		Glob         string `json:"glob"`
		Regex        bool   `json:"regex"`
		IgnoreCase   bool   `json:"ignore_case"`
		ContextLines int    `json:"context_lines"`
		OutputMode   string `json:"output_mode"`
		MaxResults   int    `json:"max_results"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	if args.Pattern == "" {
		return "", fmt.Errorf("pattern must not be empty")
	}
	mode := strings.ToLower(strings.TrimSpace(args.OutputMode))
	switch mode {
	case "", "content":
		mode = "matches"
	}
	if mode != "matches" && mode != "files" && mode != "count" {
		return "", fmt.Errorf("invalid output_mode %q (must be matches, files, or count)", args.OutputMode)
	}
	ctxLines := min(max(0, args.ContextLines), 5)
	maxHits := args.MaxResults
	if maxHits <= 0 {
		maxHits = 60
	}
	if maxHits > 200 {
		maxHits = 200
	}

	base, rev := t.r.policy.ReviewReadPath(args.Path)
	if rev.Decision == security.DecisionDeny {
		return "", errors.New(rev.Reason)
	}
	baseInfo, err := os.Stat(base)
	if err != nil {
		return "", err
	}

	var re *regexp.Regexp
	if args.Regex {
		pat := args.Pattern
		if args.IgnoreCase && !strings.HasPrefix(pat, "(?i)") {
			pat = "(?i)" + pat
		}
		re, err = regexp.Compile(pat)
		if err != nil {
			return "", fmt.Errorf("invalid regex: %w", err)
		}
	}
	lowerPat := strings.ToLower(args.Pattern)
	matchLine := func(line string) bool {
		if re != nil {
			return re.MatchString(line)
		}
		if args.IgnoreCase {
			return strings.Contains(strings.ToLower(line), lowerPat)
		}
		return strings.Contains(line, args.Pattern)
	}

	if !baseInfo.IsDir() {
		if baseInfo.Size() > 2*1024*1024 {
			return "", fmt.Errorf("file %s exceeds 2MB grep limit", args.Path)
		}
		if rev.Decision != security.DecisionAllow {
			return "", fmt.Errorf("access requires approval: %s", rev.Reason)
		}
		if isBinaryFile(base) {
			return "", fmt.Errorf("cannot grep binary file %s", args.Path)
		}
	}

	var b strings.Builder
	hits := 0
	const maxGrepBytes = 8 * 1024
	truncated := false
	truncatedByBytes := false
	walkErr := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(t.r.root, p)
		rel = filepath.ToSlash(rel)
		if args.Glob != "" && !matchGlob(args.Glob, rel, d.Name()) {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > 2*1024*1024 {
			return nil
		}
		if _, frev := t.r.policy.ReviewReadPath(p); frev.Decision != security.DecisionAllow {
			return nil
		}
		if isBinaryFile(p) {
			return nil
		}

		matchedCount, stop, scanErr := grepSingleFile(p, rel, mode, ctxLines, maxHits-hits, maxGrepBytes, matchLine, &b)
		if scanErr != nil {
			return nil
		}
		if mode == "matches" {
			hits += matchedCount
		} else if matchedCount > 0 {
			hits++
		}
		if stop || hits >= maxHits || b.Len() >= maxGrepBytes {
			truncated = true
			truncatedByBytes = b.Len() >= maxGrepBytes
			return fs.SkipAll
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return "", walkErr
	}
	if hits == 0 {
		if !args.Regex && looksLikeRegexPattern(args.Pattern) {
			return "no matches (literal search; pattern contains regex characters — retry with regex: true)", nil
		}
		return "no matches", nil
	}
	if truncatedByBytes {
		fmt.Fprintf(&b, "... (truncated at 8KB after %d results; narrow pattern, path, or glob)\n", hits)
	} else if truncated {
		fmt.Fprintf(&b, "... (truncated at %d results; narrow pattern, path, or glob)\n", maxHits)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func looksLikeRegexPattern(pat string) bool {
	return strings.ContainsAny(pat, "|^$") ||
		strings.Contains(pat, ".*") ||
		strings.Contains(pat, `\s`) ||
		strings.Contains(pat, `\w`) ||
		strings.Contains(pat, `\d`)
}

func grepSingleFile(fullPath, rel, mode string, ctxLines, remaining, maxBytes int, matchFn func(string) bool, out *strings.Builder) (int, bool, error) {
	f, err := os.Open(fullPath)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()

	if mode == "files" || mode == "count" {
		count := 0
		r := bufio.NewReaderSize(f, 64*1024)
		for {
			line, err := readLineText(r)
			if line != "" || err == nil {
				if matchFn(line) {
					count++
					if mode == "files" {
						fmt.Fprintf(out, "%s\n", rel)
						return 1, remaining <= 1, nil
					}
				}
			}
			if err != nil {
				break
			}
		}
		if mode == "count" && count > 0 {
			fmt.Fprintf(out, "%s: %d\n", rel, count)
			return count, remaining <= 1, nil
		}
		return 0, false, nil
	}

	if ctxLines == 0 {
		count := 0
		lineNo := 0
		r := bufio.NewReaderSize(f, 64*1024)
		for {
			line, err := readLineText(r)
			if line != "" || err == nil {
				lineNo++
				if matchFn(line) {
					fmt.Fprintf(out, "%s:%d: %s\n", rel, lineNo, clipLine(line, 300))
					count++
					if count >= remaining || out.Len() >= maxBytes {
						return count, true, nil
					}
				}
			}
			if err != nil {
				break
			}
		}
		return count, false, nil
	}

	// Context lines mode: stream with a ring buffer for before-context.
	type numberedLine struct {
		num  int
		text string
	}
	before := make([]numberedLine, 0, ctxLines)
	afterLeft := 0
	lastPrinted := 0
	count := 0
	lineNo := 0
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, err := readLineText(r)
		if line != "" || err == nil {
			lineNo++
			isMatch := matchFn(line)
			if isMatch {
				if lastPrinted > 0 && lineNo-len(before)-1 > lastPrinted {
					out.WriteString("--\n")
				}
				for _, bLine := range before {
					if bLine.num > lastPrinted {
						fmt.Fprintf(out, "%s-%d- %s\n", rel, bLine.num, clipLine(bLine.text, 300))
						lastPrinted = bLine.num
					}
				}
				fmt.Fprintf(out, "%s:%d: %s\n", rel, lineNo, clipLine(line, 300))
				lastPrinted = lineNo
				afterLeft = ctxLines
				before = before[:0]
				count++
				if count >= remaining || out.Len() >= maxBytes {
					return count, true, nil
				}
			} else if afterLeft > 0 {
				fmt.Fprintf(out, "%s-%d- %s\n", rel, lineNo, clipLine(line, 300))
				lastPrinted = lineNo
				afterLeft--
				if out.Len() >= maxBytes {
					return count, true, nil
				}
			} else {
				if len(before) == ctxLines {
					copy(before, before[1:])
					before[len(before)-1] = numberedLine{num: lineNo, text: line}
				} else {
					before = append(before, numberedLine{num: lineNo, text: line})
				}
			}
		}
		if err != nil {
			break
		}
	}
	return count, false, nil
}

// --- 3. read_file ---

type readFileTool struct{ r *Registry }

func (t readFileTool) Name() string { return "read_file" }
func (t readFileTool) Description() string {
	return "Read a text file with 1-based line numbers."
}
func (t readFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":   map[string]any{"type": "string", "description": "File path relative to workspace root."},
			"offset": map[string]any{"type": "integer", "description": "1-based start line (default 1)."},
			"limit":  map[string]any{"type": "integer", "description": "Max lines to read (default 400, max 1000)."},
		},
		"required": []string{"path"},
	}
}

func (t readFileTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	full, rev := t.r.policy.ReviewReadPath(args.Path)
	if rev.Decision == security.DecisionDeny {
		return "", errors.New(rev.Reason)
	}
	if rev.Decision == security.DecisionAsk {
		if err := t.r.requestApproval(ctx, ApprovalRequest{Tool: "read_file", Target: args.Path, Reason: rev.Reason}); err != nil {
			return "", err
		}
	}

	info, err := os.Stat(full)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory; use list_files instead", args.Path)
	}
	if info.Size() == 0 {
		return "(empty file)", nil
	}
	if isBinaryFile(full) {
		return "", fmt.Errorf("cannot read binary file %s (%d bytes)", args.Path, info.Size())
	}

	start := max(1, args.Offset)
	limit := args.Limit
	if limit <= 0 {
		limit = 400
	}
	if limit > 1000 {
		limit = 1000
	}

	f, err := os.Open(full)
	if err != nil {
		return "", err
	}
	defer f.Close()

	const maxReadBytes = 48 * 1024
	const maxLineChars = 2000

	r := bufio.NewReaderSize(f, 64*1024)
	var b strings.Builder
	lineNo := 0
	shown := 0
	byteClipped := false
	eof := false

	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		line, rErr := readLineText(r)
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			return "", rErr
		}
		if errors.Is(rErr, io.EOF) && line == "" {
			eof = true
			break
		}
		lineNo++
		if lineNo >= start {
			formatted := fmt.Sprintf("%4d\t%s\n", lineNo, clipLine(line, maxLineChars))
			if b.Len()+len(formatted) > maxReadBytes && shown > 0 {
				byteClipped = true
				lineNo-- // rewind so footer shows accurate last displayed line
				break
			}
			b.WriteString(formatted)
			shown++
			if shown >= limit {
				break
			}
		}
		if errors.Is(rErr, io.EOF) {
			eof = true
			break
		}
	}

	if shown == 0 {
		return fmt.Sprintf("(empty: offset %d > total %d lines)", start, lineNo), nil
	}

	if !eof {
		// Count remaining lines quickly without retaining line strings.
		rem := 0
		if byteClipped {
			rem = 1 // at least the line that exceeded maxReadBytes
		}
		rem += countRemainingLines(r)
		if rem > 0 {
			lastLine := start + shown - 1
			total := lastLine + rem
			fmt.Fprintf(&b, "... (%d more lines; showing %d-%d of %d, use offset=%d to continue)\n",
				rem, start, lastLine, total, lastLine+1)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// --- 4. write_file ---

type writeFileTool struct{ r *Registry }

func (t writeFileTool) Name() string        { return "write_file" }
func (t writeFileTool) Description() string { return "Create or overwrite a file (shows unified diff for approval)." }
func (t writeFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string", "description": "File path relative to workspace root."},
			"content": map[string]any{"type": "string", "description": "Full file content."},
		},
		"required": []string{"path", "content"},
	}
}

func (t writeFileTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	return t.r.commitFileChange(ctx, "write_file", args.Path, func(_ string) (string, error) {
		return args.Content, nil
	})
}

// --- 5. edit_file ---

type editItem struct {
	OldText    string `json:"old_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

type editFileTool struct{ r *Registry }

func (t editFileTool) Name() string { return "edit_file" }
func (t editFileTool) Description() string {
	return "Edit an existing file using exact text replacement (single edit, replace_all, or atomic batch edits)."
}
func (t editFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":       map[string]any{"type": "string", "description": "File path relative to workspace root."},
			"old_text":   map[string]any{"type": "string", "description": "Exact existing text to replace (for single edit)."},
			"new_text":   map[string]any{"type": "string", "description": "Replacement text (for single edit)."},
			"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences of old_text instead of requiring uniqueness."},
			"edits": map[string]any{
				"type":        "array",
				"description": "Atomic list of replacements applied in order (alternative to single old_text/new_text).",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"old_text":    map[string]any{"type": "string"},
						"new_text":    map[string]any{"type": "string"},
						"replace_all": map[string]any{"type": "boolean"},
					},
					"required": []string{"old_text", "new_text"},
				},
			},
		},
		"required": []string{"path"},
	}
}

func (t editFileTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path       string     `json:"path"`
		OldText    string     `json:"old_text"`
		NewText    string     `json:"new_text"`
		ReplaceAll bool       `json:"replace_all"`
		Edits      []editItem `json:"edits"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	hasSingle := args.OldText != "" || args.NewText != "" || args.ReplaceAll
	hasBatch := len(args.Edits) > 0
	if hasSingle && hasBatch {
		return "", fmt.Errorf("provide either old_text/new_text or edits, not both")
	}
	if !hasSingle && !hasBatch {
		return "", fmt.Errorf("must provide old_text/new_text or non-empty edits")
	}
	edits := args.Edits
	if !hasBatch {
		edits = []editItem{{OldText: args.OldText, NewText: args.NewText, ReplaceAll: args.ReplaceAll}}
	}
	for i, ed := range edits {
		if ed.OldText == "" {
			return "", fmt.Errorf("edit %d: old_text must not be empty", i+1)
		}
		if ed.OldText == ed.NewText {
			return "", fmt.Errorf("edit %d: new_text must differ from old_text", i+1)
		}
	}

	return t.r.commitExistingFileChange(ctx, "edit_file", args.Path, func(old string) (string, error) {
		cur := old
		for i, ed := range edits {
			var err error
			cur, err = replaceText(cur, ed.OldText, ed.NewText, ed.ReplaceAll, args.Path)
			if err != nil {
				if len(edits) > 1 {
					return "", fmt.Errorf("edit %d: %w", i+1, err)
				}
				return "", err
			}
		}
		return cur, nil
	})
}

// --- 6. delete_file ---

type deleteFileTool struct{ r *Registry }

func (t deleteFileTool) Name() string        { return "delete_file" }
func (t deleteFileTool) Description() string { return "Delete a file in the workspace (shows diff preview for approval)." }
func (t deleteFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string", "description": "File path relative to workspace root."},
		},
		"required": []string{"path"},
	}
}

func (t deleteFileTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", fmt.Errorf("path must not be empty")
	}
	full, rev := t.r.policy.ReviewWritePath(args.Path)
	if rev.Decision == security.DecisionDeny {
		return "", errors.New(rev.Reason)
	}
	info, err := os.Stat(full)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("cannot delete directory %s with delete_file", args.Path)
	}

	var diff string
	if info.Size() <= 128*1024 && !isBinaryFile(full) {
		if oldBytes, rErr := os.ReadFile(full); rErr == nil {
			diff = security.UnifiedDiff(filepath.ToSlash(args.Path), string(oldBytes), "")
		}
	} else {
		diff = fmt.Sprintf("--- a/%s\n+++ /dev/null\n(delete %d bytes)\n", filepath.ToSlash(args.Path), info.Size())
	}
	if rev.Decision == security.DecisionAsk {
		if err := t.r.requestApproval(ctx, ApprovalRequest{
			Tool:   "delete_file",
			Target: args.Path,
			Reason: rev.Reason,
			Diff:   diff,
		}); err != nil {
			return "", err
		}
	}
	if err := os.Remove(full); err != nil {
		return "", err
	}
	return fmt.Sprintf("deleted %s", args.Path), nil
}

// --- 7. move_file ---

type moveFileTool struct{ r *Registry }

func (t moveFileTool) Name() string        { return "move_file" }
func (t moveFileTool) Description() string { return "Move or rename a file within the workspace." }
func (t moveFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"source":      map[string]any{"type": "string", "description": "Existing source file path."},
			"destination": map[string]any{"type": "string", "description": "Target destination file path."},
			"overwrite":   map[string]any{"type": "boolean", "description": "Overwrite destination if it already exists (default false)."},
		},
		"required": []string{"source", "destination"},
	}
}

func (t moveFileTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Source      string `json:"source"`
		Destination string `json:"destination"`
		Overwrite   bool   `json:"overwrite"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	if strings.TrimSpace(args.Source) == "" || strings.TrimSpace(args.Destination) == "" {
		return "", fmt.Errorf("source and destination must not be empty")
	}

	srcFull, revSrc := t.r.policy.ReviewWritePath(args.Source)
	if revSrc.Decision == security.DecisionDeny {
		return "", errors.New(revSrc.Reason)
	}
	dstFull, revDst := t.r.policy.ReviewWritePath(args.Destination)
	if revDst.Decision == security.DecisionDeny {
		return "", errors.New(revDst.Reason)
	}
	if srcFull == dstFull {
		return "", fmt.Errorf("source and destination refer to the same path")
	}

	srcInfo, err := os.Stat(srcFull)
	if err != nil {
		return "", err
	}
	if srcInfo.IsDir() {
		return "", fmt.Errorf("cannot move directory %s with move_file", args.Source)
	}

	var diff string
	if dstInfo, statErr := os.Stat(dstFull); statErr == nil {
		if dstInfo.IsDir() {
			return "", fmt.Errorf("destination %s is a directory", args.Destination)
		}
		if !args.Overwrite {
			return "", fmt.Errorf("destination %s already exists (set overwrite=true to replace)", args.Destination)
		}
		if dstInfo.Size() <= 128*1024 && srcInfo.Size() <= 128*1024 && !isBinaryFile(dstFull) && !isBinaryFile(srcFull) {
			oldDst, _ := os.ReadFile(dstFull)
			newDst, _ := os.ReadFile(srcFull)
			diff = security.UnifiedDiff(filepath.ToSlash(args.Destination), string(oldDst), string(newDst))
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}

	if revSrc.Decision == security.DecisionAsk || revDst.Decision == security.DecisionAsk {
		reason := revSrc.Reason
		if revDst.Decision == security.DecisionAsk {
			reason = revDst.Reason
		}
		if err := t.r.requestApproval(ctx, ApprovalRequest{
			Tool:   "move_file",
			Target: fmt.Sprintf("%s -> %s", args.Source, args.Destination),
			Reason: reason,
			Diff:   diff,
		}); err != nil {
			return "", err
		}
	}

	if err := os.MkdirAll(filepath.Dir(dstFull), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(srcFull, dstFull); err != nil {
		return "", err
	}
	return fmt.Sprintf("moved %s -> %s", args.Source, args.Destination), nil
}

// --- shared commit helper with unified diff preview + approval ---

func (r *Registry) commitExistingFileChange(ctx context.Context, toolName, relPath string, transform func(old string) (string, error)) (string, error) {
	full, rev := r.policy.ReviewWritePath(relPath)
	if rev.Decision == security.DecisionDeny {
		return "", errors.New(rev.Reason)
	}
	oldBytes, err := os.ReadFile(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%s does not exist (use write_file to create a new file)", relPath)
		}
		return "", err
	}
	return r.applyAndConfirm(ctx, toolName, relPath, full, string(oldBytes), true, rev, transform)
}

func (r *Registry) commitFileChange(ctx context.Context, toolName, relPath string, transform func(old string) (string, error)) (string, error) {
	full, rev := r.policy.ReviewWritePath(relPath)
	if rev.Decision == security.DecisionDeny {
		return "", errors.New(rev.Reason)
	}
	oldBytes, err := os.ReadFile(full)
	existed := true
	oldText := ""
	if err == nil {
		oldText = string(oldBytes)
	} else if errors.Is(err, os.ErrNotExist) {
		existed = false
	} else {
		return "", err
	}
	return r.applyAndConfirm(ctx, toolName, relPath, full, oldText, existed, rev, transform)
}

func (r *Registry) applyAndConfirm(ctx context.Context, toolName, relPath, fullPath, oldText string, existed bool, rev security.Review, transform func(string) (string, error)) (string, error) {
	newText, err := transform(oldText)
	if err != nil {
		return "", err
	}
	diff := security.UnifiedDiff(filepath.ToSlash(relPath), oldText, newText)
	if diff == "" && existed {
		return fmt.Sprintf("no changes to %s", relPath), nil
	}
	if rev.Decision == security.DecisionAsk {
		if err := r.requestApproval(ctx, ApprovalRequest{
			Tool:   toolName,
			Target: relPath,
			Reason: rev.Reason,
			Diff:   diff,
		}); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return "", err
	}
	if err := atomicWriteFile(fullPath, []byte(newText)); err != nil {
		return "", err
	}
	verb := "updated"
	if !existed {
		verb = "created"
	}
	if diff == "" {
		return fmt.Sprintf("%s %s (empty file)", verb, relPath), nil
	}
	if toolName == "write_file" {
		return fmt.Sprintf("%s %s (%d lines, %d bytes)", verb, relPath, countTextLines(newText), len(newText)), nil
	}
	const maxInlineDiffBytes = 1500
	if len(diff) > maxInlineDiffBytes {
		added, removed, hunks := summarizeDiffStats(diff)
		return fmt.Sprintf("%s %s (+%d/-%d lines across %d hunk(s))", verb, relPath, added, removed, hunks), nil
	}
	return fmt.Sprintf("%s %s\n%s", verb, relPath, diff), nil
}

func countTextLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n") + 1
	if strings.HasSuffix(s, "\n") {
		n--
	}
	return n
}

func summarizeDiffStats(diff string) (added, removed, hunks int) {
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "@@ "):
			hunks++
		case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ "):
			added++
		case strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "--- "):
			removed++
		}
	}
	return added, removed, hunks
}

// replaceText replaces oldText with newText in content.
// When replaceAll is false, it requires an exact unique match (with CRLF fallback
// and line-number hint on mismatch).
func replaceText(content, oldText, newText string, replaceAll bool, label string) (string, error) {
	if replaceAll {
		if n := strings.Count(content, oldText); n > 0 {
			return strings.ReplaceAll(content, oldText, newText), nil
		}
		if strings.Contains(content, "\r\n") && !strings.Contains(oldText, "\r\n") {
			crlfOld := strings.ReplaceAll(oldText, "\n", "\r\n")
			if n := strings.Count(content, crlfOld); n > 0 {
				crlfNew := strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\n", "\r\n")
				return strings.ReplaceAll(content, crlfOld, crlfNew), nil
			}
		}
		return "", mismatchError(content, oldText, label)
	}

	if n := strings.Count(content, oldText); n == 1 {
		return strings.Replace(content, oldText, newText, 1), nil
	} else if n > 1 {
		return "", fmt.Errorf("old_text matched %d times in %s; provide more context or set replace_all=true", n, label)
	}
	if strings.Contains(content, "\r\n") && !strings.Contains(oldText, "\r\n") {
		crlfOld := strings.ReplaceAll(oldText, "\n", "\r\n")
		if n := strings.Count(content, crlfOld); n == 1 {
			crlfNew := strings.ReplaceAll(strings.ReplaceAll(newText, "\r\n", "\n"), "\n", "\r\n")
			return strings.Replace(content, crlfOld, crlfNew, 1), nil
		} else if n > 1 {
			return "", fmt.Errorf("old_text matched %d times in %s; provide more context or set replace_all=true", n, label)
		}
	}
	return "", mismatchError(content, oldText, label)
}

func mismatchError(content, oldText, label string) error {
	hintLine := findFuzzyLine(content, oldText)
	if hintLine > 0 {
		snippet := formatLineSnippet(content, hintLine, 2, 160)
		if snippet != "" {
			return fmt.Errorf("old_text not found verbatim in %s (whitespace/content mismatch near line %d):\n%s", label, hintLine, snippet)
		}
		return fmt.Errorf("old_text not found verbatim in %s (whitespace/indentation mismatch near line %d; re-read that section)", label, hintLine)
	}
	return fmt.Errorf("old_text not found in %s", label)
}

func formatLineSnippet(content string, centerLine, radius, maxLineBytes int) string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if centerLine < 1 || centerLine > len(lines) {
		return ""
	}
	start := max(1, centerLine-radius)
	end := min(len(lines), centerLine+radius)
	var b strings.Builder
	for i := start; i <= end; i++ {
		if i > start {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%4d\t%s", i, clipLine(lines[i-1], maxLineBytes))
	}
	return b.String()
}

func findFuzzyLine(content, oldText string) int {
	rawOld := strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	trimmedOld := make([]string, 0, len(rawOld))
	for _, l := range rawOld {
		if t := strings.TrimSpace(l); t != "" {
			trimmedOld = append(trimmedOld, t)
		}
	}
	if len(trimmedOld) == 0 {
		return 0
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	trimmedLines := make([]string, len(lines))
	for i, l := range lines {
		trimmedLines[i] = strings.TrimSpace(l)
	}

	// Prefer any consecutive 2-line trimmed match to avoid pointing at generic lines like "}".
	if len(trimmedOld) >= 2 {
		for k := 0; k < len(trimmedOld)-1; k++ {
			for i := 0; i < len(trimmedLines)-1; i++ {
				if trimmedLines[i] == trimmedOld[k] && trimmedLines[i+1] == trimmedOld[k+1] {
					return i + 1
				}
			}
		}
	}

	// Otherwise try matching lines from longest (most informative) to shortest.
	order := make([]string, len(trimmedOld))
	copy(order, trimmedOld)
	sort.SliceStable(order, func(i, j int) bool {
		return len(order[i]) > len(order[j])
	})
	for _, anchor := range order {
		for i, tl := range trimmedLines {
			if tl == anchor {
				return i + 1
			}
		}
	}
	return 0
}

// --- shared file/glob helpers ---

func matchGlob(pattern, relSlash, baseName string) bool {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	if pattern == "" {
		return true
	}
	if !strings.Contains(pattern, "/") {
		matched, err := path.Match(pattern, baseName)
		return err == nil && matched
	}
	return matchDoublestar(strings.Split(pattern, "/"), strings.Split(relSlash, "/"))
}

func matchDoublestar(patParts, pathParts []string) bool {
	if len(patParts) == 0 {
		return len(pathParts) == 0
	}
	if patParts[0] == "**" {
		if matchDoublestar(patParts[1:], pathParts) {
			return true
		}
		if len(pathParts) > 0 {
			return matchDoublestar(patParts, pathParts[1:])
		}
		return false
	}
	if len(pathParts) == 0 {
		return false
	}
	ok, err := path.Match(patParts[0], pathParts[0])
	if err != nil || !ok {
		return false
	}
	return matchDoublestar(patParts[1:], pathParts[1:])
}

func isBinaryFile(fullPath string) bool {
	f, err := os.Open(fullPath)
	if err != nil {
		return false
	}
	defer f.Close()
	var buf [512]byte
	n, _ := f.Read(buf[:])
	return bytes.IndexByte(buf[:n], 0) >= 0
}

func readLineText(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	line = strings.TrimRight(line, "\r\n")
	return line, err
}

func countRemainingLines(r *bufio.Reader) int {
	buf := make([]byte, 32*1024)
	lines := 0
	lastByteNL := true
	hasData := false
	for {
		n, err := r.Read(buf)
		if n > 0 {
			hasData = true
			chunk := buf[:n]
			lines += bytes.Count(chunk, []byte{'\n'})
			lastByteNL = chunk[n-1] == '\n'
		}
		if err != nil {
			break
		}
	}
	if hasData && !lastByteNL {
		lines++
	}
	return lines
}

func clipLine(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

func atomicWriteFile(target string, data []byte) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".gocode-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, mode)
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}
