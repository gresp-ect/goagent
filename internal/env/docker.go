package env

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DockerOptions configures a DockerEnvironment.
type DockerOptions struct {
	Image          string
	Name           string
	Workdir        string
	Shell          string // bash | sh
	ShellInit      string // appended before every command (e.g. conda activate)
	Network        string // "", "none", "host", ...
	CPUs           string
	Memory         string
	User           string
	SetupCommand   string
	SetupTimeout   time.Duration
	Keep           bool
	CopyFrom       string // host directory copied into the container
	CommandTimeout time.Duration
	MaxOutputBytes int
}

// DockerEnvironment executes agent operations inside a long-lived container.
type DockerEnvironment struct {
	opts      DockerOptions
	container string
	root      string
	closed    bool
}

// NewDocker starts (or reuses) a container and prepares the workspace.
func NewDocker(ctx context.Context, opt DockerOptions) (*DockerEnvironment, error) {
	if opt.Image == "" {
		return nil, errors.New("docker: image is required")
	}
	opt.Workdir = path.Clean("/" + strings.TrimPrefix(opt.Workdir, "/"))
	if opt.Workdir == "/" {
		return nil, errors.New("docker: workdir must not be /")
	}
	if opt.Shell == "" {
		opt.Shell = "bash"
	}
	if opt.CommandTimeout <= 0 {
		opt.CommandTimeout = 3 * time.Minute
	}
	if opt.MaxOutputBytes <= 0 {
		opt.MaxOutputBytes = 400_000
	}
	if opt.SetupTimeout <= 0 {
		opt.SetupTimeout = 5 * time.Minute
	}
	name := opt.Name
	if name == "" {
		name = "goc-" + randomSuffix()
	}
	d := &DockerEnvironment{opts: opt, container: name, root: opt.Workdir}

	if err := d.ensureImage(ctx); err != nil {
		return nil, err
	}
	// Remove a stale container with the same name before starting a new one.
	_, _ = d.docker(ctx, 30*time.Second, nil, "rm", "-f", name)

	args := []string{"run", "-d", "--name", name}
	if opt.Network != "" {
		args = append(args, "--network", opt.Network)
	}
	if opt.CPUs != "" {
		args = append(args, "--cpus", opt.CPUs)
	}
	if opt.Memory != "" {
		args = append(args, "--memory", opt.Memory)
	}
	if opt.User != "" {
		args = append(args, "--user", opt.User)
	}
	args = append(args, "-w", opt.Workdir, opt.Image, "sleep", "infinity")
	res, err := d.docker(ctx, 2*time.Minute, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("docker run: %w", err)
	}
	if res.exitCode != 0 {
		return nil, fmt.Errorf("docker run failed (exit %d): %s", res.exitCode, strings.TrimSpace(string(res.stderr)))
	}
	// Make sure the workdir exists even if the image lacks it.
	if res, err = d.docker(ctx, 30*time.Second, nil, "exec", name, "mkdir", "-p", opt.Workdir); err != nil || res.exitCode != 0 {
		_ = d.Close()
		return nil, fmt.Errorf("docker mkdir workspace: %v %s", err, containerErr(res))
	}
	if opt.CopyFrom != "" {
		if err := d.copyIn(ctx, opt.CopyFrom); err != nil {
			_ = d.Close()
			return nil, err
		}
	}
	if opt.SetupCommand != "" {
		setupCtx, cancel := context.WithTimeout(ctx, opt.SetupTimeout)
		defer cancel()
		res, err := d.Exec(setupCtx, ExecRequest{Command: opt.SetupCommand, Workdir: opt.Workdir})
		if err != nil {
			_ = d.Close()
			return nil, fmt.Errorf("docker setup command: %w", err)
		}
		if res.ExitCode != 0 {
			_ = d.Close()
			return nil, fmt.Errorf("docker setup command failed (exit %d): %s", res.ExitCode, tail(res.Stderr, 2000))
		}
	}
	return d, nil
}

func randomSuffix() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (d *DockerEnvironment) Kind() string          { return "docker" }
func (d *DockerEnvironment) WorkingDir() string    { return d.root }
func (d *DockerEnvironment) ContainerName() string { return d.container }

func (d *DockerEnvironment) ensureImage(ctx context.Context) error {
	res, err := d.docker(ctx, 60*time.Second, nil, "image", "inspect", d.opts.Image)
	if err != nil {
		return fmt.Errorf("docker image inspect: %w", err)
	}
	if res.exitCode != 0 {
		return fmt.Errorf("docker image %q not found locally; run `docker pull %s` first", d.opts.Image, d.opts.Image)
	}
	return nil
}

func (d *DockerEnvironment) copyIn(ctx context.Context, hostDir string) error {
	// "src/." copies the contents rather than the directory itself.
	src := strings.TrimRight(hostDir, "/\\") + "/."
	dst := d.container + ":" + d.opts.Workdir
	res, err := d.docker(ctx, 10*time.Minute, nil, "cp", src, dst)
	if err != nil {
		return fmt.Errorf("docker cp: %w", err)
	}
	if res.exitCode != 0 {
		return fmt.Errorf("docker cp failed (exit %d): %s", res.exitCode, strings.TrimSpace(string(res.stderr)))
	}
	return nil
}

func (d *DockerEnvironment) Close() error {
	if d == nil || d.closed {
		return nil
	}
	d.closed = true
	if d.opts.Keep {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := d.docker(ctx, 60*time.Second, nil, "rm", "-f", d.container)
	return err
}

func (d *DockerEnvironment) ReadFile(ctx context.Context, p string) ([]byte, error) {
	abs, err := ResolveContainer(d.root, p)
	if err != nil {
		return nil, err
	}
	res, err := d.docker(ctx, 2*time.Minute, nil, "exec", d.container, "cat", "--", abs)
	if err != nil {
		return nil, err
	}
	if res.exitCode != 0 {
		return nil, fmt.Errorf("read %s: %s", p, tail(strings.TrimSpace(string(res.stderr)), 500))
	}
	if len(res.stdout) > d.opts.MaxOutputBytes {
		res.stdout = res.stdout[:d.opts.MaxOutputBytes]
	}
	return res.stdout, nil
}

func (d *DockerEnvironment) WriteFile(ctx context.Context, p string, data []byte) error {
	abs, err := ResolveContainer(d.root, p)
	if err != nil {
		return err
	}
	script := `mkdir -p "$(dirname "$1")" && cat > "$1"`
	res, err := d.docker(ctx, 2*time.Minute, data, "exec", "-i", d.container, "sh", "-c", script, "sh", abs)
	if err != nil {
		return err
	}
	if res.exitCode != 0 {
		return fmt.Errorf("write %s: %s", p, tail(strings.TrimSpace(string(res.stderr)), 500))
	}
	return nil
}

func (d *DockerEnvironment) Remove(ctx context.Context, p string) error {
	abs, err := ResolveContainer(d.root, p)
	if err != nil {
		return err
	}
	if abs == d.root {
		return errors.New("refusing to remove workspace root")
	}
	res, err := d.docker(ctx, 2*time.Minute, nil, "exec", d.container, "rm", "-rf", "--", abs)
	if err != nil {
		return err
	}
	if res.exitCode != 0 {
		return fmt.Errorf("remove %s: %s", p, tail(strings.TrimSpace(string(res.stderr)), 500))
	}
	return nil
}

func (d *DockerEnvironment) ListDir(ctx context.Context, p string, depth int) ([]Entry, error) {
	abs, err := ResolveContainer(d.root, p)
	if err != nil {
		return nil, err
	}
	if depth <= 0 {
		depth = 1
	}
	if depth > 4 {
		depth = 4
	}
	cmd := []string{"exec", d.container, "find", abs, "-mindepth", "1", "-maxdepth", strconv.Itoa(depth),
		"-printf", "%y\\t%s\\t%p\\n"}
	res, err := d.docker(ctx, 2*time.Minute, nil, cmd...)
	if err != nil {
		return nil, err
	}
	if res.exitCode != 0 {
		return nil, fmt.Errorf("list %s: %s", p, tail(strings.TrimSpace(string(res.stderr)), 500))
	}
	var out []Entry
	for _, line := range strings.Split(string(res.stdout), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		full := parts[2]
		rel := relativeContainerPath(d.root, full)
		if rel == "." || hasSkippedSegment(rel) {
			continue
		}
		size, _ := strconv.ParseInt(parts[1], 10, 64)
		out = append(out, Entry{Path: rel, IsDir: parts[0] == "d", Size: size})
		if len(out) >= 400 {
			break
		}
	}
	sortLocalEntries(out)
	return out, nil
}

func (d *DockerEnvironment) Grep(ctx context.Context, req GrepRequest) ([]Match, error) {
	abs, err := ResolveContainer(d.root, req.Path)
	if err != nil {
		return nil, err
	}
	if req.MaxResults <= 0 {
		req.MaxResults = 80
	}
	target := "."
	if abs != d.root {
		target = relativeContainerPath(d.root, abs)
	}
	args := []string{"exec", "-w", d.root, d.container, "grep", "-rInE", "--binary-files=without-match"}
	for _, dir := range []string{".git", "node_modules", "vendor", "__pycache__", ".venv", "venv", ".tox", "build", "dist", "target"} {
		args = append(args, "--exclude-dir="+dir)
	}
	if !req.CaseSensitive {
		args = append(args, "-i")
	}
	if req.Glob != "" {
		args = append(args, "--include="+req.Glob)
	}
	args = append(args, "--", req.Pattern, target)
	res, err := d.docker(ctx, 2*time.Minute, nil, args...)
	if err != nil {
		return nil, err
	}
	if res.exitCode == 1 && strings.TrimSpace(string(res.stdout)) == "" {
		return nil, nil
	}
	if res.exitCode != 0 && res.exitCode != 1 {
		return nil, fmt.Errorf("search failed (exit %d): %s", res.exitCode, tail(strings.TrimSpace(string(res.stderr)), 500))
	}
	var matches []Match
	for _, line := range strings.Split(string(res.stdout), "\n") {
		if line == "" || len(matches) >= req.MaxResults {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		text := parts[2]
		if len(text) > 500 {
			text = text[:500] + "..."
		}
		matches = append(matches, Match{Path: strings.TrimPrefix(parts[0], "./"), Line: n, Text: text})
	}
	return matches, nil
}

func (d *DockerEnvironment) Glob(ctx context.Context, pattern, root string, limit int) ([]string, error) {
	abs, err := ResolveContainer(d.root, root)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 1000
	}
	res, err := d.docker(ctx, 2*time.Minute, nil, "exec", d.container, "find", abs, "-type", "f")
	if err != nil {
		return nil, err
	}
	if res.exitCode != 0 {
		return nil, fmt.Errorf("find failed: %s", tail(strings.TrimSpace(string(res.stderr)), 500))
	}
	var out []string
	for _, line := range strings.Split(string(res.stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rel := relativeContainerPath(d.root, line)
		if hasSkippedSegment(rel) {
			continue
		}
		if MatchGlob(pattern, rel) {
			out = append(out, rel)
			if len(out) >= limit {
				break
			}
		}
	}
	sortStrings(out)
	return out, nil
}

func (d *DockerEnvironment) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("empty command")
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = d.opts.CommandTimeout
	}
	dir := d.root
	if req.Workdir != "" {
		abs, err := ResolveContainer(d.root, req.Workdir)
		if err != nil {
			return nil, err
		}
		dir = abs
	}
	seconds := int(timeout / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	shell := d.opts.Shell
	if shell == "" {
		shell = "bash"
	}
	command := req.Command
	if strings.TrimSpace(d.opts.ShellInit) != "" {
		command = d.opts.ShellInit + "\n" + command
	}
	// `timeout` inside the container guarantees the child process is killed
	// even if the docker CLI process is terminated from the host.
	args := []string{"exec", "-w", dir, d.container, "timeout", "-k", "5s", fmt.Sprintf("%ds", seconds), shell, "-lc", command}
	start := time.Now()
	res, err := d.dockerExecRaw(ctx, timeout+15*time.Second, nil, req.MaxOutputBytes, args...)
	if err != nil {
		return nil, err
	}
	out := &ExecResult{
		Stdout:    string(res.stdout),
		Stderr:    string(res.stderr),
		ExitCode:  res.exitCode,
		TimedOut:  res.exitCode == 124,
		Duration:  time.Since(start),
		Truncated: res.truncated,
	}
	return out, nil
}

func (d *DockerEnvironment) Diff(ctx context.Context) (string, error) {
	if _, err := d.Exec(ctx, ExecRequest{
		Command:        "git add -A -N",
		Timeout:        2 * time.Minute,
		MaxOutputBytes: 1_000_000,
	}); err != nil {
		return "", err
	}
	res, err := d.Exec(ctx, ExecRequest{
		Command:        "git diff --no-color --patch",
		Timeout:        2 * time.Minute,
		MaxOutputBytes: 16_000_000,
	})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 && strings.TrimSpace(res.Stdout) == "" {
		return "", fmt.Errorf("git diff failed (exit %d): %s", res.ExitCode, tail(strings.TrimSpace(res.Stderr), 1000))
	}
	return FilterDiff(res.Stdout), nil
}

type dockerResult struct {
	stdout    []byte
	stderr    []byte
	exitCode  int
	truncated bool
}

func (d *DockerEnvironment) docker(ctx context.Context, timeout time.Duration, stdin []byte, args ...string) (*dockerResult, error) {
	return d.dockerExecRaw(ctx, timeout, stdin, d.opts.MaxOutputBytes, args...)
}

func (d *DockerEnvironment) dockerExecRaw(ctx context.Context, timeout time.Duration, stdin []byte, maxOut int, args ...string) (*dockerResult, error) {
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(execCtx, "docker", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := &dockerResult{stdout: stdout.Bytes(), stderr: stderr.Bytes()}
	if maxOut > 0 && len(res.stdout) > maxOut {
		res.stdout = res.stdout[:maxOut]
		res.truncated = true
	}
	if maxOut > 0 && len(res.stderr) > maxOut {
		res.stderr = res.stderr[:maxOut]
		res.truncated = true
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.exitCode = ee.ExitCode()
			return res, nil
		}
		return res, fmt.Errorf("docker %s: %w", firstArg(args), err)
	}
	return res, nil
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return "?"
	}
	return args[0]
}

func containerErr(res *dockerResult) string {
	if res == nil {
		return ""
	}
	return strings.TrimSpace(string(res.stderr))
}

func relativeContainerPath(root, p string) string {
	rel := strings.TrimPrefix(path.Clean(p), path.Clean(root))
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return "."
	}
	return rel
}

func hasSkippedSegment(rel string) bool {
	segments := strings.Split(rel, "/")
	for _, s := range segments {
		if skipDirs[s] {
			return true
		}
	}
	return false
}

func sortLocalEntries(entries []Entry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return entries[i].Path < entries[j].Path
	})
}

func sortStrings(s []string) {
	sort.Strings(s)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}
