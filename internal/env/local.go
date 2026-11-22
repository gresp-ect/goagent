package env

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// LocalOptions configures a LocalEnvironment.
type LocalOptions struct {
	Root             string
	CommandTimeout   time.Duration
	MaxOutputBytes   int
	MaxReadBytes     int
	MaxListEntries   int
	SearchMaxResults int
}

// LocalEnvironment executes against the host filesystem inside Root.
type LocalEnvironment struct {
	root string
	opts LocalOptions
}

// NewLocal creates a local environment rooted at opt.Root.
func NewLocal(opt LocalOptions) (*LocalEnvironment, error) {
	abs, err := filepath.Abs(opt.Root)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("workspace %s: %w", abs, err)
	} else if !st.IsDir() {
		return nil, fmt.Errorf("workspace %s: %w", abs, ErrNotDir)
	}
	if opt.CommandTimeout <= 0 {
		opt.CommandTimeout = 3 * time.Minute
	}
	if opt.MaxOutputBytes <= 0 {
		opt.MaxOutputBytes = 400_000
	}
	if opt.MaxReadBytes <= 0 {
		opt.MaxReadBytes = 400_000
	}
	if opt.MaxListEntries <= 0 {
		opt.MaxListEntries = 400
	}
	if opt.SearchMaxResults <= 0 {
		opt.SearchMaxResults = 80
	}
	return &LocalEnvironment{root: filepath.Clean(abs), opts: opt}, nil
}

func (l *LocalEnvironment) Kind() string       { return "local" }
func (l *LocalEnvironment) WorkingDir() string { return l.root }
func (l *LocalEnvironment) Close() error       { return nil }

func (l *LocalEnvironment) ReadFile(ctx context.Context, p string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	abs, err := ResolveLocal(l.root, p)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, p)
		}
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s: %w", p, ErrIsDir)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	if len(data) > l.opts.MaxReadBytes {
		data = data[:l.opts.MaxReadBytes]
	}
	return data, nil
}

func (l *LocalEnvironment) WriteFile(ctx context.Context, p string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	abs, err := ResolveLocal(l.root, p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(abs); err == nil {
		mode = st.Mode().Perm()
	}
	tmp := abs + ".gocode-tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, abs); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (l *LocalEnvironment) Remove(ctx context.Context, p string) error {
	abs, err := ResolveLocal(l.root, p)
	if err != nil {
		return err
	}
	if abs == l.root {
		return errors.New("refusing to remove workspace root")
	}
	return os.RemoveAll(abs)
}

var skipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true,
	"vendor": true, "__pycache__": true, ".venv": true, "venv": true,
	".tox": true, ".mypy_cache": true, ".pytest_cache": true, ".ruff_cache": true,
	".idea": true, ".vscode": true, "dist": true, "build": true, "target": true,
	".gradle": true, ".next": true, ".cache": true,
}

func (l *LocalEnvironment) ListDir(ctx context.Context, p string, depth int) ([]Entry, error) {
	abs, err := ResolveLocal(l.root, p)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, p)
		}
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s: %w", p, ErrNotDir)
	}
	if depth <= 0 {
		depth = 1
	}
	if depth > 4 {
		depth = 4
	}
	var out []Entry
	var walk func(dir string, level int) error
	walk = func(dir string, level int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].IsDir() != entries[j].IsDir() {
				return entries[i].IsDir()
			}
			return entries[i].Name() < entries[j].Name()
		})
		for _, e := range entries {
			if len(out) >= l.opts.MaxListEntries {
				return nil
			}
			name := e.Name()
			if e.IsDir() && skipDirs[name] {
				continue
			}
			full := filepath.Join(dir, name)
			info, err := e.Info()
			size := int64(0)
			if err == nil {
				size = info.Size()
			}
			out = append(out, Entry{Path: RelSlash(l.root, full), IsDir: e.IsDir(), Size: size})
			if e.IsDir() && level < depth {
				if err := walk(full, level+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(abs, 1); err != nil {
		return nil, err
	}
	return out, nil
}

func (l *LocalEnvironment) Grep(ctx context.Context, req GrepRequest) ([]Match, error) {
	root, err := ResolveLocal(l.root, req.Path)
	if err != nil {
		return nil, err
	}
	if req.MaxResults <= 0 {
		req.MaxResults = l.opts.SearchMaxResults
	}
	expr := req.Pattern
	if !req.CaseSensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid search pattern: %w", err)
	}
	st, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, req.Path)
		}
		return nil, err
	}
	var matches []Match
	looksBinary := IsLikelyBinary
	visit := func(p string, info os.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(matches) >= req.MaxResults {
			return filepath.SkipAll
		}
		if info.IsDir() {
			if skipDirs[info.Name()] && p != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() || info.Size() > 2_000_000 {
			return nil
		}
		rel := RelSlash(l.root, p)
		if req.Glob != "" && !MatchGlob(req.Glob, rel) {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		head := make([]byte, 8192)
		n, _ := io.ReadFull(f, head)
		f.Close()
		if looksBinary(head[:n]) {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		for i, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				text := line
				if len(text) > 500 {
					text = text[:500] + "..."
				}
				matches = append(matches, Match{Path: rel, Line: i + 1, Text: text})
				if len(matches) >= req.MaxResults {
					return filepath.SkipAll
				}
			}
		}
		return nil
	}
	if st.IsDir() {
		err = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			return visit(p, info)
		})
	} else {
		err = visit(root, st)
	}
	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return nil, err
	}
	return matches, nil
}

func (l *LocalEnvironment) Glob(ctx context.Context, pattern, root string, limit int) ([]string, error) {
	base, err := ResolveLocal(l.root, root)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 1000
	}
	var out []string
	err = filepath.Walk(base, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if info.IsDir() {
			if skipDirs[info.Name()] && p != base {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if MatchGlob(pattern, RelSlash(l.root, p)) {
			out = append(out, RelSlash(l.root, p))
			if len(out) >= limit {
				return filepath.SkipAll
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

func (l *LocalEnvironment) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("empty command")
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = l.opts.CommandTimeout
	}
	dir := l.root
	if req.Workdir != "" {
		abs, err := ResolveLocal(l.root, req.Workdir)
		if err != nil {
			return nil, err
		}
		dir = abs
	}
	maxOut := req.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = l.opts.MaxOutputBytes
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := shellCommand(execCtx, req.Command)
	cmd.Dir = dir
	envv := os.Environ()
	envv = append(envv, req.Env...)
	cmd.Env = envv
	stdout := newLimitedBuffer(maxOut)
	stderr := newLimitedBuffer(maxOut)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	configureCommand(cmd)

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start command: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var runErr error
	timedOut := false
	select {
	case runErr = <-done:
	case <-execCtx.Done():
		timedOut = execCtx.Err() == context.DeadlineExceeded
		killProcessTree(cmd)
		runErr = <-done
	}
	res := &ExecResult{
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		TimedOut:  timedOut,
		Duration:  time.Since(start),
		Truncated: stdout.Truncated() || stderr.Truncated(),
	}
	if timedOut {
		res.ExitCode = 124
	} else if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = -1
			if res.Stderr == "" {
				res.Stderr = runErr.Error()
			}
		}
	}
	return res, nil
}

func (l *LocalEnvironment) Diff(ctx context.Context) (string, error) {
	if !isGitRepo(l.root) {
		return "", errors.New("workspace is not a git repository; cannot compute patch")
	}
	// Run the two commands separately: ";" and "/dev/null" are not portable
	// across cmd.exe and POSIX shells.
	if _, err := l.Exec(ctx, ExecRequest{
		Command:        "git add -A -N",
		Timeout:        60 * time.Second,
		MaxOutputBytes: 1_000_000,
	}); err != nil {
		return "", err
	}
	res, err := l.Exec(ctx, ExecRequest{
		Command:        "git diff --no-color --patch",
		Timeout:        60 * time.Second,
		MaxOutputBytes: 16_000_000,
	})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 && strings.TrimSpace(res.Stdout) == "" {
		return "", fmt.Errorf("git diff failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return FilterDiff(res.Stdout), nil
}

func isGitRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// limitedBuffer keeps at most max bytes and remembers truncation.
type limitedBuffer struct {
	mu        sync.Mutex
	buf       strings.Builder
	max       int
	truncated bool
}

func newLimitedBuffer(max int) *limitedBuffer { return &limitedBuffer{max: max} }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.max - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *limitedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}
