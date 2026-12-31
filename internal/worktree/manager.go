// Package worktree manages isolated Git worktrees for concurrent subagent execution.
package worktree

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	branchPrefix = "goc/sub-"
	includeFile  = ".worktreeinclude"
)

// Worktree describes one managed subagent git worktree.
type Worktree struct {
	ID            string    `json:"id"`
	Role          string    `json:"role,omitempty"`
	Branch        string    `json:"branch"`
	Path          string    `json:"path"`
	BaseRef       string    `json:"base_ref"`
	BaseCommit    string    `json:"base_commit"`
	IncludedFiles []string  `json:"included_files,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// CreateOptions configures a new subagent worktree.
type CreateOptions struct {
	ID      string
	Role    string
	BaseRef string
}

// Summary describes the changes made inside a worktree relative to its BaseCommit.
type Summary struct {
	Worktree     Worktree
	ChangedFiles []string
	IgnoredFiles []string
	DiffStat     string
	Patch        string
	HasChanges   bool
}

// MergeOptions configures how a worktree is applied back to the main workspace.
type MergeOptions struct {
	KeepWorktree bool
}

// MergeResult summarizes a completed merge back into the main workspace.
type MergeResult struct {
	Worktree     Worktree
	ChangedFiles []string
	IgnoredFiles []string
	DiffStat     string
	Removed      bool
}

// Manager provisions, inspects, merges, and cleans up git worktrees under
// <gitRoot>/.gocode/worktrees.
type Manager struct {
	gitRoot string
	baseDir string
	metaDir string

	mu  sync.Mutex
	seq atomic.Uint64
}

// NewManager initializes a Manager for the Git repository containing root.
func NewManager(root string) (*Manager, error) {
	if strings.TrimSpace(root) == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	topOut, err := runGit(context.Background(), abs, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("worktree requires a git repository: %w", err)
	}
	gitRoot := filepath.Clean(filepath.FromSlash(strings.TrimSpace(topOut)))
	if absTop, err := filepath.Abs(gitRoot); err == nil {
		gitRoot = absTop
	}
	if _, err := runGit(context.Background(), gitRoot, nil, "rev-parse", "--verify", "HEAD"); err != nil {
		return nil, fmt.Errorf("worktree requires an initialized git HEAD commit: %w", err)
	}

	m := &Manager{
		gitRoot: gitRoot,
		baseDir: filepath.Join(gitRoot, ".gocode", "worktrees"),
		metaDir: filepath.Join(gitRoot, ".gocode", "worktrees-meta"),
	}
	m.ensureExcluded()
	return m, nil
}

// GitRoot returns the resolved top-level directory of the Git repository.
func (m *Manager) GitRoot() string { return m.gitRoot }

// Create provisions a new isolated git worktree and copies any .worktreeinclude entries.
func (m *Manager) Create(ctx context.Context, opt CreateOptions) (*Worktree, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := os.MkdirAll(m.baseDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.metaDir, 0o755); err != nil {
		return nil, err
	}

	// Prune stale worktree entries left behind by crashed processes.
	_, _ = runGit(ctx, m.gitRoot, nil, "worktree", "prune")

	baseRef := strings.TrimSpace(opt.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	commitOut, err := runGit(ctx, m.gitRoot, nil, "rev-parse", "--verify", baseRef)
	if err != nil {
		return nil, fmt.Errorf("invalid base_ref %q: %w", baseRef, err)
	}
	baseCommit := strings.TrimSpace(commitOut)

	id := sanitizeID(opt.ID)
	if id == "" {
		id = m.nextID(opt.Role)
	}
	for {
		candDir := filepath.Join(m.baseDir, id)
		if _, err := os.Stat(candDir); os.IsNotExist(err) {
			break
		}
		id = m.nextID(opt.Role)
	}

	branch := branchPrefix + id
	wtDir := filepath.Join(m.baseDir, id)
	if _, err := runGit(ctx, m.gitRoot, nil, "worktree", "add", "-b", branch, wtDir, baseCommit); err != nil {
		return nil, fmt.Errorf("git worktree add failed: %w", err)
	}

	included, err := m.copyIncludedFiles(wtDir)
	if err != nil {
		_, _ = runGit(context.Background(), m.gitRoot, nil, "worktree", "remove", "--force", wtDir)
		_, _ = runGit(context.Background(), m.gitRoot, nil, "branch", "-D", branch)
		return nil, fmt.Errorf("copy %s entries: %w", includeFile, err)
	}

	wt := Worktree{
		ID:            id,
		Role:          strings.TrimSpace(opt.Role),
		Branch:        branch,
		Path:          wtDir,
		BaseRef:       baseRef,
		BaseCommit:    baseCommit,
		IncludedFiles: included,
		CreatedAt:     time.Now().UTC(),
	}
	if err := m.saveMeta(wt); err != nil {
		_, _ = runGit(context.Background(), m.gitRoot, nil, "worktree", "remove", "--force", wtDir)
		_, _ = runGit(context.Background(), m.gitRoot, nil, "branch", "-D", branch)
		return nil, err
	}
	return &wt, nil
}

// List returns active managed worktrees ordered by creation time.
func (m *Manager) List(ctx context.Context) ([]Worktree, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked(ctx)
}

func (m *Manager) listLocked(ctx context.Context) ([]Worktree, error) {
	activePaths, err := m.gitWorktreePaths(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(m.metaDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Worktree
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(m.metaDir, ent.Name()))
		if err != nil {
			continue
		}
		var wt Worktree
		if json.Unmarshal(data, &wt) != nil || wt.ID == "" {
			continue
		}
		if !activePaths[normPathKey(wt.Path)] {
			continue
		}
		out = append(out, wt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// Inspect computes changed files, diffstat, and optional full patch for a worktree
// relative to its BaseCommit without modifying the worktree's real git index.
func (m *Manager) Inspect(ctx context.Context, idOrBranch string, includePatch bool) (*Summary, error) {
	wt, err := m.resolve(ctx, idOrBranch)
	if err != nil {
		return nil, err
	}
	return m.inspectWorktree(ctx, wt, includePatch)
}

func (m *Manager) inspectWorktree(ctx context.Context, wt Worktree, includePatch bool) (*Summary, error) {
	tmpFile, err := os.CreateTemp("", "goc-wt-idx-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	_ = os.Remove(tmpPath)
	defer os.Remove(tmpPath)

	env := append(os.Environ(), "GIT_INDEX_FILE="+tmpPath, "GIT_TERMINAL_PROMPT=0")
	if _, err := runGit(ctx, wt.Path, env, "read-tree", "HEAD"); err != nil {
		return nil, fmt.Errorf("read-tree HEAD in worktree: %w", err)
	}
	// Ensure .gocode/ is ignored before staging so temporary tool outputs inside
	// the worktree are never staged or flagged by negative pathspecs.
	m.ensureExcluded()
	if _, err := runGit(ctx, wt.Path, env, "add", "-A"); err != nil {
		return nil, fmt.Errorf("stage worktree snapshot: %w", err)
	}
	if len(wt.IncludedFiles) > 0 {
		resetArgs := append([]string{"reset", "-q", "--"}, wt.IncludedFiles...)
		_, _ = runGit(ctx, wt.Path, env, resetArgs...)
	}

	namesOut, err := runGit(ctx, wt.Path, env, "diff", "--cached", "--name-only", wt.BaseCommit)
	if err != nil {
		return nil, fmt.Errorf("diff name-only: %w", err)
	}
	var changed []string
	for _, line := range strings.Split(strings.ReplaceAll(namesOut, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			changed = append(changed, line)
		}
	}

	ignored, err := listIgnoredArtifacts(ctx, wt)
	if err != nil {
		return nil, fmt.Errorf("list ignored artifacts: %w", err)
	}

	sum := &Summary{
		Worktree:     wt,
		ChangedFiles: changed,
		IgnoredFiles: ignored,
		HasChanges:   len(changed) > 0 || len(ignored) > 0,
	}
	if !sum.HasChanges {
		return sum, nil
	}

	if len(changed) > 0 {
		statOut, err := runGit(ctx, wt.Path, env, "diff", "--cached", "--stat", wt.BaseCommit)
		if err != nil {
			return nil, fmt.Errorf("diff stat: %w", err)
		}
		sum.DiffStat = strings.TrimRight(statOut, "\r\n")

		if includePatch {
			patchOut, err := runGit(ctx, wt.Path, env, "diff", "--cached", "--binary", wt.BaseCommit)
			if err != nil {
				return nil, fmt.Errorf("diff patch: %w", err)
			}
			sum.Patch = patchOut
		}
	}
	return sum, nil
}

// Merge applies all changes from the worktree onto the main workspace working tree.
// By default, the worktree and temporary branch are removed after a clean apply;
// on conflict or empty diff when KeepWorktree is set, the worktree is preserved.
func (m *Manager) Merge(ctx context.Context, idOrBranch string, opt MergeOptions) (*MergeResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	wt, err := m.resolveLocked(ctx, idOrBranch)
	if err != nil {
		return nil, err
	}
	sum, err := m.inspectWorktree(ctx, wt, true)
	if err != nil {
		return nil, err
	}
	res := &MergeResult{
		Worktree:     wt,
		ChangedFiles: sum.ChangedFiles,
		IgnoredFiles: sum.IgnoredFiles,
		DiffStat:     sum.DiffStat,
	}
	if !sum.HasChanges {
		if !opt.KeepWorktree {
			if remErr := m.removeLocked(ctx, wt); remErr == nil {
				res.Removed = true
			}
		}
		return res, nil
	}

	if len(sum.ChangedFiles) > 0 && sum.Patch != "" {
		if err := runGitWithInput(ctx, m.gitRoot, nil, sum.Patch, "apply", "--check", "--binary"); err != nil {
			return nil, fmt.Errorf("worktree %s cannot be applied cleanly to main workspace (worktree preserved): %w", wt.ID, err)
		}
		if err := runGitWithInput(ctx, m.gitRoot, nil, sum.Patch, "apply", "--binary"); err != nil {
			return nil, fmt.Errorf("git apply failed for worktree %s (worktree preserved): %w", wt.ID, err)
		}
	}

	for _, rel := range sum.IgnoredFiles {
		if err := m.copyArtifactBack(wt.Path, rel); err != nil {
			return nil, fmt.Errorf("copy ignored artifact %s from worktree %s (worktree preserved): %w", rel, wt.ID, err)
		}
	}

	if !opt.KeepWorktree {
		if err := m.removeLocked(ctx, wt); err != nil {
			return res, fmt.Errorf("applied changes, but failed to clean up worktree %s: %w", wt.ID, err)
		}
		res.Removed = true
	}
	return res, nil
}

// Remove deletes a managed worktree directory, its branch, and its metadata.
func (m *Manager) Remove(ctx context.Context, idOrBranch string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	wt, err := m.resolveLocked(ctx, idOrBranch)
	if err != nil {
		return err
	}
	return m.removeLocked(ctx, wt)
}

func (m *Manager) removeLocked(ctx context.Context, wt Worktree) error {
	var errs []string
	if _, err := runGit(ctx, m.gitRoot, nil, "worktree", "remove", "--force", wt.Path); err != nil {
		if remErr := os.RemoveAll(wt.Path); remErr != nil {
			errs = append(errs, fmt.Sprintf("remove worktree dir: %v (fallback: %v)", err, remErr))
		}
		_, _ = runGit(ctx, m.gitRoot, nil, "worktree", "prune")
	}
	if wt.Branch != "" {
		if _, err := runGit(ctx, m.gitRoot, nil, "branch", "-D", wt.Branch); err != nil {
			// Ignore if already deleted.
			if !strings.Contains(strings.ToLower(err.Error()), "not found") {
				errs = append(errs, fmt.Sprintf("delete branch %s: %v", wt.Branch, err))
			}
		}
	}
	_ = os.Remove(filepath.Join(m.metaDir, wt.ID+".json"))
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func (m *Manager) resolve(ctx context.Context, idOrBranch string) (Worktree, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveLocked(ctx, idOrBranch)
}

func (m *Manager) resolveLocked(ctx context.Context, idOrBranch string) (Worktree, error) {
	key := strings.TrimSpace(idOrBranch)
	if key == "" {
		return Worktree{}, fmt.Errorf("worktree id or branch is required")
	}
	list, err := m.listLocked(ctx)
	if err != nil {
		return Worktree{}, err
	}
	for _, wt := range list {
		if wt.ID == key || wt.Branch == key || strings.TrimPrefix(wt.Branch, branchPrefix) == key {
			return wt, nil
		}
	}
	return Worktree{}, fmt.Errorf("worktree %q not found", idOrBranch)
}

func (m *Manager) saveMeta(wt Worktree) error {
	data, err := json.MarshalIndent(wt, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(m.metaDir, wt.ID+".json"), data, 0o644)
}

func (m *Manager) nextID(role string) string {
	n := m.seq.Add(1)
	slug := sanitizeID(role)
	if slug == "" {
		slug = "task"
	}
	if len(slug) > 16 {
		slug = strings.TrimRight(slug[:16], "-")
	}
	return fmt.Sprintf("%s-%s-%d", slug, time.Now().Format("150405"), n)
}

func (m *Manager) gitWorktreePaths(ctx context.Context) (map[string]bool, error) {
	out, err := runGit(ctx, m.gitRoot, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	paths := make(map[string]bool)
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "worktree ") {
			p := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			if p != "" {
				paths[normPathKey(filepath.FromSlash(p))] = true
			}
		}
	}
	return paths, nil
}

func (m *Manager) ensureExcluded() {
	if _, err := runGit(context.Background(), m.gitRoot, nil, "check-ignore", "-q", ".gocode"); err == nil {
		return
	}
	excludePath := filepath.Join(m.gitRoot, ".git", "info", "exclude")
	if info, err := os.Stat(filepath.Dir(excludePath)); err != nil || !info.IsDir() {
		return
	}
	existing, _ := os.ReadFile(excludePath)
	for _, line := range strings.Split(strings.ReplaceAll(string(existing), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == ".gocode" || trimmed == ".gocode/" {
			return
		}
	}
	f, err := os.OpenFile(excludePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	prefix := ""
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		prefix = "\n"
	}
	_, _ = f.WriteString(prefix + ".gocode/\n")
}

func (m *Manager) copyIncludedFiles(dstRoot string) ([]string, error) {
	incPath := filepath.Join(m.gitRoot, includeFile)
	data, err := os.ReadFile(incPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var patterns []string
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		patterns = append(patterns, filepath.ToSlash(trimmed))
	}
	if len(patterns) == 0 {
		return nil, nil
	}

	var copied []string
	err = filepath.WalkDir(m.gitRoot, func(src string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if src == m.gitRoot {
			return nil
		}
		name := d.Name()
		if d.IsDir() && (name == ".git" || name == ".gocode") {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(m.gitRoot, src)
		if err != nil {
			return nil
		}
		slash := filepath.ToSlash(rel)
		if !matchesAnyInclude(patterns, slash, name) {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		dst := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			if err := copyDirRecursive(src, dst); err != nil {
				return err
			}
			copied = append(copied, slash)
			return filepath.SkipDir
		}
		if _, statErr := os.Stat(dst); statErr == nil {
			// Do not overwrite already-tracked files checked out by git worktree.
			return nil
		}
		if err := copySingleFile(src, dst); err != nil {
			return err
		}
		copied = append(copied, slash)
		return nil
	})
	return copied, err
}

func matchesAnyInclude(patterns []string, relSlash, baseName string) bool {
	for _, pat := range patterns {
		pat = strings.TrimPrefix(pat, "./")
		pat = strings.TrimSuffix(pat, "/")
		if pat == "" {
			continue
		}
		if relSlash == pat || strings.HasPrefix(relSlash, pat+"/") {
			return true
		}
		if ok, _ := filepath.Match(pat, relSlash); ok {
			return true
		}
		if !strings.Contains(pat, "/") {
			if ok, _ := filepath.Match(pat, baseName); ok {
				return true
			}
		}
	}
	return false
}

func copyDirRecursive(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copySingleFile(p, target)
	})
}

func copySingleFile(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func sanitizeID(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" {
		return ""
	}
	var b strings.Builder
	prevDash := false
	for _, r := range low {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func listIgnoredArtifacts(ctx context.Context, wt Worktree) ([]string, error) {
	out, err := runGit(ctx, wt.Path, nil, "-c", "core.quotePath=false", "ls-files", "--others", "--ignored", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	var artifacts []string
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		rel := strings.TrimSpace(filepath.ToSlash(line))
		if shouldSkipIgnoredArtifact(rel, wt.IncludedFiles) {
			continue
		}
		artifacts = append(artifacts, rel)
	}
	sort.Strings(artifacts)
	return artifacts, nil
}

func shouldSkipIgnoredArtifact(rel string, included []string) bool {
	if rel == "" || rel == "." {
		return true
	}
	low := strings.ToLower(rel)
	for _, prefix := range []string{".git", ".gocode", "node_modules", ".venv", "venv", "__pycache__", "target"} {
		if low == prefix || strings.HasPrefix(low, prefix+"/") {
			return true
		}
	}
	for _, inc := range included {
		incSlash := strings.TrimSuffix(filepath.ToSlash(inc), "/")
		if incSlash == "" {
			continue
		}
		if rel == incSlash || strings.HasPrefix(rel, incSlash+"/") {
			return true
		}
	}
	return false
}

func (m *Manager) copyArtifactBack(wtRoot, rel string) error {
	cleanRel := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("unsafe artifact path %q", rel)
	}
	src := filepath.Join(wtRoot, cleanRel)
	dst := filepath.Join(m.gitRoot, cleanRel)
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
		return fmt.Errorf("unsupported ignored artifact type for %q", rel)
	}
	return copySingleFile(src, dst)
}

func normPathKey(p string) string {
	c := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(c); err == nil {
		c = resolved
	}
	if runtime.GOOS == "windows" {
		c = strings.ToLower(c)
	}
	return c
}

func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	} else {
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if msg == "" {
			return "", err
		}
		return "", fmt.Errorf("%w: %s", err, msg)
	}
	return out.String(), nil
}

func runGitWithInput(ctx context.Context, dir string, env []string, input string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	} else {
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	}
	cmd.Stdin = strings.NewReader(input)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if msg == "" {
			return err
		}
		return fmt.Errorf("%w: %s", err, msg)
	}
	return nil
}
