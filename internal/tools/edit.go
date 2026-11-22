package tools

import (
	"context"
	"fmt"
	"strings"

	"gocode/internal/env"
	"gocode/internal/session"
)

// --- edit_file ---

type editFileTool struct {
	cfg   Config
	state *session.State
}

func (t *editFileTool) Spec() Spec {
	return Spec{
		Name:        "edit_file",
		Description: "Replace an exact string in a text file. old_string must match exactly once unless replace_all is true. Keep old_string small but unique.",
		Schema: objectSchema([]string{"path", "old_string", "new_string"}, map[string]any{
			"path":        map[string]any{"type": "string", "minLength": 1},
			"old_string":  map[string]any{"type": "string", "minLength": 1},
			"new_string":  map[string]any{"type": "string"},
			"replace_all": map[string]any{"type": "boolean"},
		}),
	}
}

func (t *editFileTool) Validate(args map[string]any) error {
	oldS := stringArg(args, "old_string")
	newS := stringArg(args, "new_string")
	if oldS == "" {
		return fmt.Errorf("old_string must not be empty")
	}
	if oldS == newS {
		return fmt.Errorf("old_string and new_string are identical; no change would be made")
	}
	return nil
}

func (t *editFileTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	p := stringArg(args, "path")
	oldS := stringArg(args, "old_string")
	newS := stringArg(args, "new_string")
	replaceAll := boolArg(args, "replace_all")
	data, err := e.ReadFile(ctx, p)
	if err != nil {
		return Result{}, err
	}
	if env.IsLikelyBinary(data) {
		return Result{IsError: true, Content: p + " is a binary file; edit_file only supports text files."}, nil
	}
	content := string(data)
	count := strings.Count(content, oldS)
	if count == 0 {
		return Result{
			IsError: true,
			Content: fmt.Sprintf("old_string was not found in %s. Re-read the file and copy the exact text, including indentation and line endings.", p),
			Meta:    map[string]any{"path": p, "matches": 0},
		}, nil
	}
	if count > 1 && !replaceAll {
		return Result{
			IsError: true,
			Content: fmt.Sprintf("old_string occurs %d times in %s. Add more surrounding context to make it unique, or set replace_all=true.", count, p),
			Meta:    map[string]any{"path": p, "matches": count},
		}, nil
	}
	var updated string
	if replaceAll {
		updated = strings.ReplaceAll(content, oldS, newS)
	} else {
		updated = strings.Replace(content, oldS, newS, 1)
	}
	if updated == content {
		return Result{IsError: true, Content: "patch produced no change."}, nil
	}
	if err := e.WriteFile(ctx, p, []byte(updated)); err != nil {
		return Result{}, err
	}
	line := lineOfIndex(content, strings.Index(content, oldS))
	replaced := count
	if !replaceAll {
		replaced = 1
	}
	adds := countLines(newS)
	dels := countLines(oldS)
	t.state.RecordEdit(p, "edit_file", adds, dels, t.state.StepValue())
	return Result{
		Content: fmt.Sprintf("Edited %s at line %d (%d replacement(s), +%d/-%d lines).", p, line, replaced, adds, dels),
		Meta: map[string]any{
			"path": p, "line": line, "replacements": replaced,
			"additions": adds, "deletions": dels, "edits": 1,
		},
	}, nil
}

func lineOfIndex(s string, idx int) int {
	if idx < 0 {
		return 0
	}
	if idx > len(s) {
		idx = len(s)
	}
	return strings.Count(s[:idx], "\n") + 1
}

// --- apply_patch ---

type patchFile struct {
	OldPath  string
	NewPath  string
	Hunks    []patchHunk
	IsNew    bool
	IsDelete bool
}

type patchHunk struct {
	OldStart int
	OldCount int
	NewStart int
	NewCount int
	Lines    []patchLine
}

type patchLine struct {
	Kind byte // ' ', '-', '+'
	Text string
}

type applyPatchTool struct {
	cfg   Config
	state *session.State
}

func (t *applyPatchTool) Spec() Spec {
	return Spec{
		Name: "apply_patch",
		Description: "Apply a unified diff (git-style, with ---/+++/@@ hunks) to one or more files. " +
			"Context lines must match the current file exactly. Supports file creation and deletion.",
		Schema: objectSchema([]string{"patch"}, map[string]any{
			"patch": map[string]any{"type": "string", "minLength": 1},
		}),
	}
}

func (t *applyPatchTool) Validate(args map[string]any) error {
	if strings.TrimSpace(stringArg(args, "patch")) == "" {
		return fmt.Errorf("patch must not be empty")
	}
	return nil
}

func (t *applyPatchTool) Execute(ctx context.Context, e env.Environment, args map[string]any) (Result, error) {
	patchText := stringArg(args, "patch")
	files, err := parseUnifiedDiff(patchText)
	if err != nil {
		return Result{IsError: true, Content: "Could not parse patch: " + err.Error()}, nil
	}
	if len(files) == 0 {
		return Result{IsError: true, Content: "No file sections found. A unified diff needs '--- old' and '+++ new' headers."}, nil
	}
	// Two-phase apply: compute all results first, then write, so a bad hunk
	// does not leave a half-applied patch.
	type pending struct {
		path    string
		content string
		remove  bool
		adds    int
		dels    int
	}
	var writes []pending
	for _, pf := range files {
		target := pf.NewPath
		if pf.IsDelete {
			target = pf.OldPath
		}
		target = cleanPatchPath(target)
		if target == "" {
			return Result{IsError: true, Content: "Patch contains an empty file path."}, nil
		}
		var oldContent string
		if !pf.IsNew {
			data, err := e.ReadFile(ctx, pf.OldPath)
			if err != nil {
				return Result{IsError: true, Content: fmt.Sprintf("Cannot read %s for patching: %v", pf.OldPath, err)}, nil
			}
			oldContent = string(data)
		}
		newContent, adds, dels, err := applyFileHunks(oldContent, pf)
		if err != nil {
			return Result{IsError: true, Content: fmt.Sprintf("Patch failed for %s: %v", target, err)}, nil
		}
		writes = append(writes, pending{path: target, content: newContent, remove: pf.IsDelete, adds: adds, dels: dels})
	}
	var written []string
	for _, w := range writes {
		if w.remove {
			if err := e.Remove(ctx, w.path); err != nil {
				return Result{}, err
			}
		} else {
			if err := e.WriteFile(ctx, w.path, []byte(w.content)); err != nil {
				return Result{}, err
			}
		}
		t.state.RecordEdit(w.path, "apply_patch", w.adds, w.dels, t.state.StepValue())
		written = append(written, w.path)
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Applied patch to %d file(s):\n", len(writes)))
	paths := make([]any, 0, len(writes))
	for _, w := range writes {
		action := "modified"
		if w.remove {
			action = "deleted"
		}
		b.WriteString(fmt.Sprintf("- %s (%s, +%d/-%d)\n", w.path, action, w.adds, w.dels))
		paths = append(paths, w.path)
	}
	return Result{Content: b.String(), Meta: map[string]any{"paths": paths, "edits": len(writes), "path": written[0]}}, nil
}

func cleanPatchPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "/dev/null" {
		return ""
	}
	if i := strings.IndexAny(p, "\t "); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimPrefix(p, "a/")
	p = strings.TrimPrefix(p, "b/")
	p = normalizeToolPath(p)
	if p == "." {
		return ""
	}
	return p
}

// parseUnifiedDiff parses git/unified diff text into file patches.
func parseUnifiedDiff(text string) ([]patchFile, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	var files []patchFile
	i := 0
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(line, "diff --git ") {
			i++
			continue
		}
		if !strings.HasPrefix(line, "--- ") {
			i++
			continue
		}
		oldPath := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
		if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "+++ ") {
			return nil, fmt.Errorf("'---' header at line %d is not followed by '+++'", i+1)
		}
		newPath := strings.TrimSpace(strings.TrimPrefix(lines[i+1], "+++ "))
		pf := patchFile{OldPath: cleanPatchPath(oldPath), NewPath: cleanPatchPath(newPath)}
		if oldPath == "/dev/null" {
			pf.IsNew = true
		}
		if newPath == "/dev/null" {
			pf.IsDelete = true
		}
		if pf.OldPath == "" && !pf.IsNew {
			return nil, fmt.Errorf("invalid old path %q", oldPath)
		}
		if pf.NewPath == "" && !pf.IsDelete {
			return nil, fmt.Errorf("invalid new path %q", newPath)
		}
		i += 2
		for i < len(lines) {
			header := lines[i]
			if strings.HasPrefix(header, "--- ") || strings.HasPrefix(header, "diff --git ") {
				break
			}
			if !strings.HasPrefix(header, "@@ ") {
				if strings.TrimSpace(header) == "" {
					i++
					continue
				}
				return nil, fmt.Errorf("unexpected line outside a hunk at line %d: %q", i+1, header)
			}
			hunk, next, err := parseHunk(lines, i)
			if err != nil {
				return nil, err
			}
			pf.Hunks = append(pf.Hunks, hunk)
			i = next
		}
		if len(pf.Hunks) == 0 {
			return nil, fmt.Errorf("file %s has no hunks", pf.NewPath)
		}
		files = append(files, pf)
	}
	return files, nil
}

func parseHunk(lines []string, start int) (patchHunk, int, error) {
	header := lines[start]
	var h patchHunk
	rest := strings.TrimSuffix(strings.TrimPrefix(header, "@@ "), " @@")
	fields := strings.Fields(rest)
	if len(fields) < 2 {
		return h, start, fmt.Errorf("invalid hunk header at line %d: %q", start+1, header)
	}
	oldSpec, ok1 := strings.CutPrefix(fields[0], "-")
	newSpec, ok2 := strings.CutPrefix(fields[1], "+")
	if !ok1 || !ok2 {
		return h, start, fmt.Errorf("invalid hunk ranges at line %d: %q", start+1, header)
	}
	var err error
	if h.OldStart, h.OldCount, err = parseRange(oldSpec); err != nil {
		return h, start, fmt.Errorf("invalid old range %q: %w", oldSpec, err)
	}
	if h.NewStart, h.NewCount, err = parseRange(newSpec); err != nil {
		return h, start, fmt.Errorf("invalid new range %q: %w", newSpec, err)
	}
	i := start + 1
	oldSeen, newSeen := 0, 0
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(line, "@@ ") || strings.HasPrefix(line, "diff --git ") {
			break
		}
		// A removed line can itself start with "--", producing "--- text".
		// Treat "---" as a file header only when the next line is "+++".
		if strings.HasPrefix(line, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ") {
			break
		}
		if strings.HasPrefix(line, `\ No newline at end of file`) {
			i++
			continue
		}
		if line == "" {
			// The final newline in the patch text produces an empty trailing
			// element. Stop once the declared counts are satisfied; otherwise
			// an empty line is a context line with a dropped leading space.
			if oldSeen >= h.OldCount && newSeen >= h.NewCount {
				break
			}
			h.Lines = append(h.Lines, patchLine{Kind: ' ', Text: ""})
			oldSeen++
			newSeen++
			i++
			continue
		}
		kind := line[0]
		if kind != ' ' && kind != '-' && kind != '+' {
			return h, start, fmt.Errorf("invalid hunk line at line %d: %q", i+1, line)
		}
		h.Lines = append(h.Lines, patchLine{Kind: kind, Text: line[1:]})
		if kind == ' ' || kind == '-' {
			oldSeen++
		}
		if kind == ' ' || kind == '+' {
			newSeen++
		}
		i++
	}
	if h.OldCount > 0 && oldSeen != h.OldCount {
		return h, start, fmt.Errorf("hunk at line %d expected %d old lines, found %d", start+1, h.OldCount, oldSeen)
	}
	if h.NewCount > 0 && newSeen != h.NewCount {
		return h, start, fmt.Errorf("hunk at line %d expected %d new lines, found %d", start+1, h.NewCount, newSeen)
	}
	return h, i, nil
}

func parseRange(spec string) (start, count int, err error) {
	parts := strings.SplitN(spec, ",", 2)
	start, err = parseInt(parts[0])
	if err != nil {
		return 0, 0, err
	}
	count = 1
	if len(parts) == 2 {
		count, err = parseInt(parts[1])
		if err != nil {
			return 0, 0, err
		}
	}
	if start < 0 || count < 0 {
		return 0, 0, fmt.Errorf("negative range")
	}
	return start, count, nil
}

func parseInt(s string) (int, error) {
	var n int
	if s == "" {
		return 0, fmt.Errorf("empty number")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not a number: %q", s)
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}

// applyFileHunks applies all hunks to the old content and returns the new
// content plus added/removed line counts.
func applyFileHunks(oldContent string, pf patchFile) (string, int, int, error) {
	var oldLines []string
	crlf := strings.Contains(oldContent, "\r\n")
	if !pf.IsNew {
		oldLines = strings.Split(strings.ReplaceAll(oldContent, "\r\n", "\n"), "\n")
		// Keep the trailing empty element to preserve the final newline.
	}
	pos := 0
	var out []string
	adds, dels := 0, 0
	for hi, h := range pf.Hunks {
		want := h.OldStart - 1
		if h.OldCount == 0 {
			want = h.OldStart
		}
		if want < pos {
			want = pos
		}
		matchPos, ok := findHunk(oldLines, h, want)
		if !ok {
			return "", 0, 0, fmt.Errorf("hunk %d does not apply: context not found near old line %d (file may have changed)", hi+1, h.OldStart)
		}
		out = append(out, oldLines[pos:matchPos]...)
		idx := matchPos
		for _, l := range h.Lines {
			switch l.Kind {
			case ' ':
				if idx >= len(oldLines) || oldLines[idx] != l.Text {
					return "", 0, 0, fmt.Errorf("hunk %d context mismatch at old line %d", hi+1, idx+1)
				}
				out = append(out, l.Text)
				idx++
			case '-':
				if idx >= len(oldLines) || oldLines[idx] != l.Text {
					return "", 0, 0, fmt.Errorf("hunk %d removal mismatch at old line %d", hi+1, idx+1)
				}
				idx++
				dels++
			case '+':
				out = append(out, l.Text)
				adds++
			}
		}
		pos = idx
	}
	if pos < len(oldLines) {
		out = append(out, oldLines[pos:]...)
	}
	newContent := strings.Join(out, "\n")
	if pf.IsNew && newContent != "" && !strings.HasSuffix(newContent, "\n") {
		newContent += "\n"
	}
	if !pf.IsNew && strings.HasSuffix(oldContent, "\n") && !strings.HasSuffix(newContent, "\n") {
		newContent += "\n"
	}
	if crlf {
		newContent = strings.ReplaceAll(newContent, "\n", "\r\n")
	}
	return newContent, adds, dels, nil
}

// findHunk locates the position at which the hunk's old lines match. It first
// tries the declared position, then searches nearby to tolerate shifted files.
func findHunk(oldLines []string, h patchHunk, want int) (int, bool) {
	if h.OldCount == 0 {
		if want > len(oldLines) {
			want = len(oldLines)
		}
		if want < 0 {
			want = 0
		}
		return want, true
	}
	if want < 0 {
		want = 0
	}
	limit := len(oldLines)
	if want > limit {
		want = limit
	}
	if hunkMatches(oldLines, h, want) {
		return want, true
	}
	for delta := 1; delta <= 150; delta++ {
		if want-delta >= 0 && hunkMatches(oldLines, h, want-delta) {
			return want - delta, true
		}
		if want+delta <= limit && hunkMatches(oldLines, h, want+delta) {
			return want + delta, true
		}
	}
	return 0, false
}

func hunkMatches(oldLines []string, h patchHunk, pos int) bool {
	idx := pos
	for _, l := range h.Lines {
		switch l.Kind {
		case ' ', '-':
			if idx >= len(oldLines) || oldLines[idx] != l.Text {
				return false
			}
			idx++
		}
	}
	return true
}
