// Package retrieval builds a small, issue-driven code-retrieval layer for the
// agent prompt. It is deliberately lexical (no embeddings): terms are taken
// from the problem statement and test hint, matched with the environment's
// grep, ranked per file, and rendered as line-numbered snippets.
//
// The goal is to remove the first few exploratory steps on a large repository:
// the model starts from likely files instead of listing and searching blindly.
package retrieval

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gocode/internal/env"
)

// Options bounds retrieval cost and prompt size.
type Options struct {
	MaxFiles   int
	MaxMatches int
	MaxChars   int
}

// Result is the rendered context layer plus metadata for the trace.
type Result struct {
	Text    string
	Files   []string
	Terms   []string
	Matches int
	Error   string
}

// Build retrieves candidate code for the task text. It never fails the run:
// errors are reported in Result.Error and the text is empty.
func Build(ctx context.Context, e env.Environment, taskText string, opt Options) Result {
	if opt.MaxFiles <= 0 {
		opt.MaxFiles = 3
	}
	if opt.MaxMatches <= 0 {
		opt.MaxMatches = 600
	}
	if opt.MaxChars <= 0 {
		opt.MaxChars = 5000
	}
	terms := ExtractTerms(taskText, 10)
	if len(terms) == 0 {
		return Result{}
	}
	pattern := buildPattern(terms)
	matches, err := searchSources(ctx, e, pattern, opt.MaxMatches)
	if err != nil {
		return Result{Terms: terms, Error: err.Error()}
	}
	if len(matches) == 0 {
		return Result{Terms: terms}
	}

	lowerTerms := make([]string, len(terms))
	for i, t := range terms {
		lowerTerms[i] = strings.ToLower(t)
	}
	type fileHit struct {
		path     string
		lines    []int
		distinct map[string]bool
		score    int
	}
	byPath := map[string]*fileHit{}
	for _, m := range matches {
		p := strings.TrimPrefix(strings.ReplaceAll(m.Path, "\\", "/"), "./")
		if p == "" || skipPath(p) {
			continue
		}
		h := byPath[p]
		if h == nil {
			h = &fileHit{path: p, distinct: map[string]bool{}}
			byPath[p] = h
		}
		h.lines = append(h.lines, m.Line)
		text := strings.ToLower(m.Text)
		for i, term := range lowerTerms {
			if strings.Contains(text, term) {
				h.distinct[terms[i]] = true
			}
		}
	}
	var ranked []*fileHit
	for _, h := range byPath {
		if len(h.distinct) == 0 || len(h.lines) == 0 {
			continue
		}
		h.score = 8*len(h.distinct) + minInt(len(h.lines), 6) + pathScore(h.path, lowerTerms)
		ranked = append(ranked, h)
	}
	if len(ranked) == 0 {
		return Result{Terms: terms, Matches: len(matches)}
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].path < ranked[j].path
	})
	// Test files are useful evidence but poor starting points for a source
	// edit. Keep them only when no implementation candidate matched.
	var codeOnly []*fileHit
	for _, h := range ranked {
		if !isTestPath(strings.ToLower(h.path)) {
			codeOnly = append(codeOnly, h)
		}
	}
	if len(codeOnly) > 0 {
		ranked = codeOnly
	}
	// Drop weak candidates. On a large repository, several unrelated files
	// mention one query term; sending all of them costs tokens every step and
	// distracts the model from the file that matched most terms.
	topScore := ranked[0].score
	var strong []*fileHit
	for _, h := range ranked {
		if h.score*3 >= topScore*2 {
			strong = append(strong, h)
		}
	}
	if len(strong) > 0 {
		ranked = strong
	}
	if len(ranked) > opt.MaxFiles {
		ranked = ranked[:opt.MaxFiles]
	}

	var b strings.Builder
	b.WriteString("## Retrieved code candidates\n\n")
	b.WriteString("Lexical retrieval from the task text selected the files below. They are candidates, not ground truth; confirm them against the tests before editing. ")
	b.WriteString("If a snippet already contains the exact code to change, edit it directly instead of re-reading the whole file.\n\n")
	var files []string
	budget := opt.MaxChars
	for _, h := range ranked {
		if budget <= 200 {
			break
		}
		data, err := e.ReadFile(ctx, h.path)
		if err != nil {
			continue
		}
		section := renderFile(h.path, string(data), h.lines, minInt(budget, 2200))
		if strings.TrimSpace(section) == "" {
			continue
		}
		b.WriteString(section)
		budget -= len(section)
		files = append(files, h.path)
	}
	if len(files) == 0 {
		return Result{Terms: terms, Matches: len(matches)}
	}
	return Result{Text: strings.TrimSpace(b.String()), Files: files, Terms: terms, Matches: len(matches)}
}

// searchSources greps source-like top-level directories before falling back to
// the whole workspace. A plain recursive grep can exhaust its result budget on
// tests/docs in repositories where those directories come first, which hides
// the implementation from the ranking stage.
func searchSources(ctx context.Context, e env.Environment, pattern string, maxMatches int) ([]env.Match, error) {
	roots := sourceRoots(ctx, e)
	perRoot := maxMatches
	if len(roots) > 1 {
		perRoot = maxMatches / len(roots)
		if perRoot < 150 {
			perRoot = 150
		}
	}
	var all []env.Match
	for _, root := range roots {
		matches, err := e.Grep(ctx, env.GrepRequest{
			Pattern:       pattern,
			Path:          root,
			CaseSensitive: false,
			MaxResults:    perRoot,
		})
		if err != nil {
			if len(all) == 0 {
				return nil, err
			}
			continue
		}
		all = append(all, matches...)
		if len(all) >= maxMatches {
			break
		}
	}
	if len(all) == 0 {
		return e.Grep(ctx, env.GrepRequest{
			Pattern:       pattern,
			Path:          ".",
			CaseSensitive: false,
			MaxResults:    maxMatches,
		})
	}
	if len(all) > maxMatches {
		all = all[:maxMatches]
	}
	return all, nil
}

// sourceRoots lists top-level directories that may contain implementation
// code, with conventional source roots first.
func sourceRoots(ctx context.Context, e env.Environment) []string {
	entries, err := e.ListDir(ctx, ".", 1)
	if err != nil {
		return []string{"."}
	}
	priority := map[string]int{"src": 0, "lib": 1, "pkg": 2, "app": 3, "internal": 4}
	var roots []string
	for _, entry := range entries {
		if !entry.IsDir {
			continue
		}
		name := strings.ToLower(strings.TrimSuffix(entry.Path, "/"))
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		if skipRoot[name] {
			continue
		}
		roots = append(roots, entry.Path)
	}
	if len(roots) == 0 {
		return []string{"."}
	}
	sort.SliceStable(roots, func(i, j int) bool {
		return rootPriority(roots[i], priority) < rootPriority(roots[j], priority)
	})
	if len(roots) > 8 {
		roots = roots[:8]
	}
	return roots
}

func rootPriority(root string, priority map[string]int) int {
	name := strings.ToLower(strings.TrimSuffix(root, "/"))
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if p, ok := priority[name]; ok {
		return p
	}
	return 10
}

var skipRoot = map[string]bool{
	"tests": true, "test": true, "testing": true, "docs": true, "doc": true,
	"examples": true, "example": true, "benchmarks": true, "benchmark": true,
	"vendor": true, "node_modules": true, "build": true, "dist": true,
	"scripts": true, "bin": true, ".github": true, ".gitlab": true,
	"site-packages": true, "__pycache__": true,
}

func buildPattern(terms []string) string {
	parts := make([]string, 0, len(terms))
	for _, t := range terms {
		parts = append(parts, regexp.QuoteMeta(t))
	}
	return strings.Join(parts, "|")
}

func renderFile(path, content string, hitLines []int, maxChars int) string {
	lines := strings.Split(content, "\n")
	if len(lines) == 0 {
		return ""
	}
	// Deduplicate and spread the hit lines across the file. Taking only the
	// first few hits often shows imports/class definitions while hiding the
	// actual edit site near the end of a large function.
	seenLine := map[int]bool{}
	var unique []int
	for _, n := range hitLines {
		if n >= 1 && n <= len(lines) && !seenLine[n] {
			seenLine[n] = true
			unique = append(unique, n)
		}
	}
	sort.Ints(unique)
	const maxWindows = 5
	if len(unique) > maxWindows {
		sampled := make([]int, 0, maxWindows)
		for i := 0; i < maxWindows; i++ {
			idx := i * (len(unique) - 1) / (maxWindows - 1)
			sampled = append(sampled, unique[idx])
		}
		unique = sampled
	}
	type window struct{ start, end int }
	var windows []window
	for _, n := range unique {
		start, end := n-2, n+2
		if start < 1 {
			start = 1
		}
		if end > len(lines) {
			end = len(lines)
		}
		if len(windows) > 0 && start <= windows[len(windows)-1].end+1 {
			if end > windows[len(windows)-1].end {
				windows[len(windows)-1].end = end
			}
			continue
		}
		windows = append(windows, window{start: start, end: end})
	}
	if len(windows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("### " + path + "\n\n```text\n")
	used := 0
	for _, w := range windows {
		for i := w.start; i <= w.end; i++ {
			line := lines[i-1]
			if len(line) > 300 {
				line = line[:300] + " ..."
			}
			entry := fmt.Sprintf("%5d | %s\n", i, line)
			if used+len(entry) > maxChars {
				break
			}
			b.WriteString(entry)
			used += len(entry)
		}
		if used >= maxChars {
			break
		}
	}
	b.WriteString("```\n\n")
	if used == 0 {
		return ""
	}
	return b.String()
}

func skipPath(p string) bool {
	lower := strings.ToLower(p)
	base := lower
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if skipBase[base] {
		return true
	}
	for _, marker := range []string{"/.git/", "node_modules/", "/vendor/", "/.venv/", "/venv/", "/build/", "/dist/", "/.tox/", "__pycache__/"} {
		if strings.Contains("/"+lower, marker) {
			return true
		}
	}
	for _, ext := range []string{
		".png", ".jpg", ".jpeg", ".gif", ".svg", ".ico", ".pdf", ".zip", ".gz", ".tar",
		".pyc", ".so", ".dll", ".exe", ".bin", ".woff", ".woff2", ".ttf", ".eot",
		".lock", ".po", ".pot", ".min.js", ".map",
		// Documentation and serialized config are not code candidates; the
		// repository map and direct search remain available to the model.
		".md", ".rst", ".txt", ".adoc", ".html", ".css", ".xml",
		".json", ".yaml", ".yml", ".toml", ".ini", ".cfg", ".in",
	} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

var skipBase = map[string]bool{
	".flake8": true, ".pylintrc": true, ".pre-commit-config.yaml": true,
	"setup.py": true, "setup.cfg": true, "pyproject.toml": true, "tox.ini": true,
	"noxfile.py": true, "conftest.py": true, "makefile": true, "dockerfile": true,
	"manifest.in": true, "package-lock.json": true, "go.mod": true, "go.sum": true,
	"cargo.toml": true, "cargo.lock": true, "requirements.txt": true,
	"requirements-dev.txt": true, ".gitignore": true, ".editorconfig": true,
}

func pathScore(p string, terms []string) int {
	lower := strings.ToLower(p)
	score := 0
	if strings.HasSuffix(lower, ".py") || strings.HasSuffix(lower, ".go") || strings.HasSuffix(lower, ".js") ||
		strings.HasSuffix(lower, ".ts") || strings.HasSuffix(lower, ".java") || strings.HasSuffix(lower, ".rb") ||
		strings.HasSuffix(lower, ".rs") || strings.HasSuffix(lower, ".c") || strings.HasSuffix(lower, ".cc") ||
		strings.HasSuffix(lower, ".cpp") || strings.HasSuffix(lower, ".h") {
		score += 2
	}
	for _, t := range terms {
		if len(t) >= 4 && strings.Contains(lower, strings.ToLower(t)) {
			score += 2
		}
	}
	if isTestPath(lower) {
		score -= 5
	}
	for _, marker := range []string{"doc/", "docs/", "examples/", "example/", "changelog", "readme", "changes.rst"} {
		if strings.Contains(lower, marker) {
			score -= 3
		}
	}
	return score
}

func isTestPath(lower string) bool {
	return strings.Contains(lower, "/test") || strings.HasPrefix(lower, "test") ||
		strings.Contains(lower, "_test.") || strings.Contains(lower, "/tests/") ||
		strings.Contains(lower, "conftest")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var (
	backtickRE = regexp.MustCompile("`([^`\\n]{1,80})`")
	dottedRE   = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)+`)
	identRE    = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}`)
)

// ExtractTerms selects identifiers from free text, favouring backticked and
// dotted names. It is exported for tests and for the trace report.
func ExtractTerms(text string, limit int) []string {
	weights := map[string]int{}
	display := map[string]string{}
	add := func(raw string, weight int) {
		raw = strings.TrimSpace(raw)
		for _, piece := range splitIdentifier(raw) {
			lower := strings.ToLower(piece)
			if !usefulTerm(lower) {
				continue
			}
			weights[lower] += weight
			if _, ok := display[lower]; !ok {
				display[lower] = piece
			}
		}
	}
	for _, m := range backtickRE.FindAllStringSubmatch(text, -1) {
		add(m[1], 4)
	}
	for _, m := range dottedRE.FindAllString(text, -1) {
		add(m, 3)
	}
	for _, m := range identRE.FindAllString(text, -1) {
		add(m, 1)
	}
	type ranked struct {
		lower string
		score int
	}
	var items []ranked
	for lower, score := range weights {
		items = append(items, ranked{lower: lower, score: score})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		if len(items[i].lower) != len(items[j].lower) {
			return len(items[i].lower) > len(items[j].lower)
		}
		return items[i].lower < items[j].lower
	})
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, display[it.lower])
	}
	return out
}

func splitIdentifier(raw string) []string {
	var out []string
	for _, piece := range strings.FieldsFunc(raw, func(r rune) bool {
		return !(r == '_' || r == '.' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}) {
		piece = strings.Trim(piece, ".")
		if piece == "" {
			continue
		}
		if strings.Contains(piece, ".") {
			parts := strings.Split(piece, ".")
			if len(parts) <= 3 {
				out = append(out, piece)
			}
			for _, p := range parts {
				if len(p) >= 3 {
					out = append(out, p)
				}
			}
			continue
		}
		out = append(out, piece)
	}
	return out
}

func usefulTerm(lower string) bool {
	if len(lower) < 3 {
		return false
	}
	if len(lower) > 48 {
		return false
	}
	if _, bad := stopWords[lower]; bad {
		return false
	}
	// Require some code-like signal for generic prose words.
	if strings.ContainsAny(lower, "_.") {
		return true
	}
	return !plainWord[lower] || len(lower) >= 8
}

// plainWord marks common English words that should not become search terms
// unless they came from a backtick/dotted identifier (which adds weight but
// does not override this filter).
var plainWord = map[string]bool{
	"about": true, "above": true, "after": true, "again": true, "against": true,
	"all": true, "also": true, "and": true, "any": true, "are": true, "because": true,
	"been": true, "before": true, "being": true, "below": true, "between": true,
	"both": true, "but": true, "can": true, "could": true, "does": true, "doing": true,
	"done": true, "each": true, "even": true, "every": true, "for": true, "from": true,
	"get": true, "got": true, "had": true, "has": true, "have": true, "here": true,
	"how": true, "however": true, "into": true, "its": true, "just": true, "like": true,
	"make": true, "many": true, "may": true, "more": true, "most": true, "must": true,
	"need": true, "not": true, "now": true, "only": true, "other": true, "our": true,
	"out": true, "over": true, "own": true, "same": true, "see": true, "should": true,
	"some": true, "such": true, "than": true, "that": true, "the": true, "their": true,
	"them": true, "then": true, "there": true, "these": true, "they": true, "this": true,
	"those": true, "through": true, "too": true, "under": true, "until": true, "use": true,
	"used": true, "using": true, "very": true, "was": true, "were": true, "what": true,
	"when": true, "where": true, "which": true, "while": true, "will": true, "with": true,
	"would": true, "you": true, "your": true,
	"actual": true, "error": true, "errors": true, "example": true, "expected": true,
	"function": true, "issue": true, "method": true, "module": true, "problem": true,
	"python": true, "return": true, "returns": true, "test": true,
	"tests": true, "value": true, "values": true, "version": true, "wrong": true,
}

var stopWords = func() map[string]bool {
	m := map[string]bool{}
	for w := range plainWord {
		m[w] = true
	}
	for _, w := range []string{
		"description", "behavior", "behaviour", "currently", "following", "instead",
		"possible", "probably", "reproduce", "reproducer", "traceback", "exception",
		"stacktrace", "expected", "observed", "reported", "solution", "summary",
		"evaluation", "metadata", "hidden", "target", "locate", "affected",
		"existing", "applied", "edit", "e.g", "i.e", "etc",
	} {
		m[w] = true
	}
	return m
}()
