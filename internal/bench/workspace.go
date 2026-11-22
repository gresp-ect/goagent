package bench

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// WorkspaceOptions controls how a per-instance repository checkout is made.
type WorkspaceOptions struct {
	// Mirror is an optional path or URL containing clones per repo, e.g.
	// /data/swebench/<owner>/<name> or file:///data/mirrors/<repo>.
	Mirror       string
	WorkRoot     string
	Keep         bool
	CloneTimeout time.Duration
}

// PrepareWorkspace checks out inst.BaseCommit into WorkRoot/instance_id.
// Existing checkouts are reset; the returned directory can be removed with
// CleanupWorkspace.
func PrepareWorkspace(ctx context.Context, inst Instance, opt WorkspaceOptions) (string, error) {
	if err := inst.Validate(); err != nil {
		return "", err
	}
	if opt.WorkRoot == "" {
		opt.WorkRoot = ".gocode/work"
	}
	if opt.CloneTimeout <= 0 {
		opt.CloneTimeout = 20 * time.Minute
	}
	absRoot, err := filepath.Abs(opt.WorkRoot)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(absRoot, sanitizeName(inst.InstanceID))
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return "", err
	}

	cloneCtx, cancel := context.WithTimeout(ctx, opt.CloneTimeout)
	defer cancel()

	if isGitCheckout(dir) {
		if err := resetCheckout(cloneCtx, dir, inst.BaseCommit); err == nil {
			return dir, nil
		}
		// A stale or damaged checkout is replaced.
		if err := os.RemoveAll(dir); err != nil {
			return "", fmt.Errorf("remove stale workspace %s: %w", dir, err)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("prepare workspace %s: %w", dir, err)
	}
	source, err := repoSource(inst.Repo, opt.Mirror)
	if err != nil {
		return "", err
	}
	if _, err := runGit(cloneCtx, "", "clone", "--quiet", "--no-hardlinks", "--no-checkout", source, dir); err != nil {
		return "", fmt.Errorf("clone %s at %s: %w (set benchmark.repo_mirror for an offline mirror)", inst.Repo, inst.BaseCommit, err)
	}
	if err := resetCheckout(cloneCtx, dir, inst.BaseCommit); err != nil {
		return "", fmt.Errorf("checkout %s in %s: %w", inst.BaseCommit, inst.InstanceID, err)
	}
	return dir, nil
}

// repoSource resolves a repo ("owner/name") to a clone source.
func repoSource(repo, mirror string) (string, error) {
	if mirror == "" {
		return "https://github.com/" + repo + ".git", nil
	}
	if strings.Contains(mirror, "{repo}") {
		return strings.ReplaceAll(mirror, "{repo}", repo), nil
	}
	if strings.Contains(mirror, "://") {
		return strings.TrimRight(mirror, "/") + "/" + repo, nil
	}
	// A mirror root that contains one directory per repo, e.g. for
	// "django/django" the path <mirror>/django/django.
	candidate := filepath.Join(mirror, filepath.FromSlash(repo))
	if st, err := os.Stat(candidate); err == nil && st.IsDir() {
		return candidate, nil
	}
	// A bare or working-tree mirror for one repo.
	if st, err := os.Stat(mirror); err == nil && st.IsDir() {
		if isGitCheckout(mirror) || isBareGitRepo(mirror) {
			return mirror, nil
		}
	}
	return "", fmt.Errorf("repo mirror %q does not contain %s; use {repo} in benchmark.repo_mirror", mirror, repo)
}

func isBareGitRepo(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "objects")); err != nil {
		return false
	}
	return true
}

func resetCheckout(ctx context.Context, dir, commit string) error {
	if commit == "" {
		commit = "HEAD"
	}
	// Configure before the first checkout so Windows hosts do not convert
	// checked-out sources to CRLF; SWE-bench patches and tests assume LF.
	_, _ = runGit(ctx, dir, "config", "core.autocrlf", "false")
	_, _ = runGit(ctx, dir, "config", "core.eol", "lf")
	_, _ = runGit(ctx, dir, "config", "user.email", "goc@example.invalid")
	_, _ = runGit(ctx, dir, "config", "user.name", "Go Code")
	_, _ = runGit(ctx, dir, "config", "commit.gpgsign", "false")
	if _, err := runGit(ctx, dir, "checkout", "-f", commit); err != nil {
		return err
	}
	if _, err := runGit(ctx, dir, "reset", "--hard", commit); err != nil {
		return err
	}
	if _, err := runGit(ctx, dir, "clean", "-fd"); err != nil {
		return err
	}
	return nil
}

func isGitCheckout(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil && st.IsDir()
}

// CleanupWorkspace removes a prepared checkout when Keep is false.
func CleanupWorkspace(dir string, keep bool) error {
	if keep || dir == "" {
		return nil
	}
	cleaned := filepath.Clean(dir)
	base := filepath.Base(cleaned)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return errors.New("refusing to remove suspicious workspace path")
	}
	return os.RemoveAll(cleaned)
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_LFS_SKIP_SMUDGE=1",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	var buf bytes.Buffer
	limited := &limitWriter{w: &buf, max: 1 << 20}
	cmd.Stdout = limited
	cmd.Stderr = limited
	if err := cmd.Run(); err != nil {
		out := strings.TrimSpace(buf.String())
		if out != "" {
			return out, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, out)
		}
		return out, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(buf.String()), nil
}

type limitWriter struct {
	w   *bytes.Buffer
	max int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	remaining := l.max - l.w.Len()
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		l.w.Write(p[:remaining])
		return len(p), nil
	}
	l.w.Write(p)
	return len(p), nil
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if len(out) > 100 {
		out = out[:100]
	}
	if out == "" {
		return "instance"
	}
	return out
}
