// Package env abstracts the execution environment used by the agent.
//
// The same tools run against a LocalEnvironment (host filesystem/processes)
// or a DockerEnvironment (an isolated container). The interface deliberately
// exposes file, search and process operations rather than shelling out from
// the tool layer, so tool code is independent from where it executes.
package env

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Common errors.
var (
	ErrOutsideRoot = errors.New("path escapes the workspace root")
	ErrNotDir      = errors.New("not a directory")
	ErrIsDir       = errors.New("is a directory")
	ErrNotFound    = errors.New("file not found")
)

// Entry describes one directory listing entry.
type Entry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

// GrepRequest is a content search request.
type GrepRequest struct {
	Pattern       string
	Path          string
	Glob          string
	CaseSensitive bool
	MaxResults    int
}

// Match is one content-search hit.
type Match struct {
	Path string
	Line int
	Text string
}

// ExecRequest is a shell command request.
type ExecRequest struct {
	Command        string
	Workdir        string
	Timeout        time.Duration
	Env            []string
	MaxOutputBytes int
}

// ExecResult is the outcome of a shell command.
type ExecResult struct {
	Stdout    string        `json:"stdout"`
	Stderr    string        `json:"stderr"`
	ExitCode  int           `json:"exit_code"`
	TimedOut  bool          `json:"timed_out"`
	Duration  time.Duration `json:"duration_ms"`
	Truncated bool          `json:"truncated"`
}

// Environment is a sandbox in which the agent operates.
type Environment interface {
	Kind() string
	WorkingDir() string
	ReadFile(ctx context.Context, path string) ([]byte, error)
	WriteFile(ctx context.Context, path string, data []byte) error
	Remove(ctx context.Context, path string) error
	ListDir(ctx context.Context, path string, depth int) ([]Entry, error)
	Grep(ctx context.Context, req GrepRequest) ([]Match, error)
	Glob(ctx context.Context, pattern, root string, limit int) ([]string, error)
	Exec(ctx context.Context, req ExecRequest) (*ExecResult, error)
	Diff(ctx context.Context) (string, error)
	Close() error
}

// ResolveLocal maps a user-supplied path onto the local workspace root while
// preventing traversal outside it.
func ResolveLocal(root, p string) (string, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	rootAbs = filepath.Clean(rootAbs)
	if strings.TrimSpace(p) == "" {
		p = "."
	}
	p = filepath.FromSlash(p)
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Clean(filepath.Join(rootAbs, p))
	}
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil {
		return "", ErrOutsideRoot
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrOutsideRoot
	}
	return abs, nil
}

// ResolveContainer maps a user-supplied path onto an absolute container
// workdir while preventing traversal outside it.
func ResolveContainer(workdir, p string) (string, error) {
	workdir = path.Clean("/" + strings.TrimPrefix(workdir, "/"))
	if strings.TrimSpace(p) == "" {
		p = "."
	}
	p = strings.ReplaceAll(p, "\\", "/")
	var abs string
	if strings.HasPrefix(p, "/") {
		abs = path.Clean(p)
	} else {
		abs = path.Clean(path.Join(workdir, p))
	}
	rel := strings.TrimPrefix(abs, workdir)
	if abs != workdir && !strings.HasPrefix(rel, "/") {
		return "", ErrOutsideRoot
	}
	return abs, nil
}

// RelSlash returns a workspace-relative slash path for display.
func RelSlash(root, abs string) string {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return filepath.ToSlash(abs)
	}
	return filepath.ToSlash(rel)
}

// MatchGlob matches a slash-separated path against a glob supporting "**".
// A pattern without "/" is matched against the basename as well, so "*.go"
// finds Go files at any depth.
func MatchGlob(pattern, name string) bool {
	pattern = strings.ReplaceAll(strings.TrimSpace(pattern), "\\", "/")
	name = strings.ReplaceAll(name, "\\", "/")
	pattern = strings.TrimPrefix(pattern, "./")
	name = strings.TrimPrefix(name, "./")
	if pattern == "" {
		return false
	}
	if !strings.Contains(pattern, "/") {
		if ok, _ := path.Match(pattern, path.Base(name)); ok {
			return true
		}
	}
	return matchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func matchSegments(pat, parts []string) bool {
	if len(pat) == 0 {
		return len(parts) == 0
	}
	if pat[0] == "**" {
		// Collapse consecutive **.
		i := 0
		for i < len(pat) && pat[i] == "**" {
			i++
		}
		if i == len(pat) {
			return true
		}
		for k := 0; k <= len(parts); k++ {
			if matchSegments(pat[i:], parts[k:]) {
				return true
			}
		}
		return false
	}
	if len(parts) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], parts[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(pat[1:], parts[1:])
}

// IsLikelyBinary reports whether content looks binary.
func IsLikelyBinary(data []byte) bool {
	limit := len(data)
	if limit > 8192 {
		limit = 8192
	}
	for i := 0; i < limit; i++ {
		if data[i] == 0 {
			return true
		}
	}
	return false
}

// FilterDiff removes file sections for harness artifacts (.gocode/) and
// evaluation logs (logs/) from a git diff. It keeps the patch valid even when
// traces or harness logs live inside the repository.
func FilterDiff(diff string) string {
	if diff == "" {
		return ""
	}
	lines := strings.Split(diff, "\n")
	out := make([]string, 0, len(lines))
	skip := false
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			skip = false
			path := diffPath(line)
			probe := "/" + strings.TrimPrefix(path, "./") + "/"
			if strings.Contains(probe, "/.gocode/") || strings.HasPrefix(path, "logs/run_evaluation/") {
				skip = true
			}
		}
		if !skip {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func diffPath(header string) string {
	// "diff --git a/foo b/foo" (paths with spaces are quoted; best effort).
	fields := strings.Fields(header)
	if len(fields) < 4 {
		return ""
	}
	p := fields[len(fields)-1]
	p = strings.TrimPrefix(p, "b/")
	return strings.ReplaceAll(p, "\\", "/")
}

// TruncateString shortens s to max runes with a clear marker.
func TruncateString(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	// Keep the head and tail because test failures often live at both ends.
	head := max * 2 / 3
	tail := max - head
	rs := []rune(s)
	if len(rs) <= max {
		return s, false
	}
	return string(rs[:head]) + fmt.Sprintf("\n... [truncated %d chars] ...\n", len(rs)-max) + string(rs[len(rs)-tail:]), true
}
