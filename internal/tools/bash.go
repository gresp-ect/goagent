package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"gocode/internal/security"
)

// --- 8. run_command ---

type runCommandTool struct{ r *Registry }

func (t runCommandTool) Name() string { return "run_command" }
func (t runCommandTool) Description() string {
	base := "Execute a command in the workspace. Prefer passing the executable in 'command' and arguments in 'args' (no shell quoting needed). A plain command string is accepted for simple invocations; shell operators (&, |, ;, >) may require approval."
	if runtime.GOOS == "windows" {
		base += " On Windows, do NOT wrap commands in 'cmd /c' or pass '-c' to cmd; pass executables whose paths contain spaces directly in 'command' with arguments in 'args'."
	}
	return base
}
func (t runCommandTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":     map[string]any{"type": "string", "description": "Executable name (e.g. 'go', 'git') or a simple command line such as 'go test ./...'."},
			"args":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional argument list for the executable."},
			"workdir":     map[string]any{"type": "string", "description": "Optional working directory relative to workspace root."},
			"timeout_sec": map[string]any{"type": "integer", "description": "Optional timeout in seconds (capped at 600s)."},
		},
		"required": []string{"command"},
	}
}

func (t runCommandTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Command    string   `json:"command"`
		Args       []string `json:"args"`
		Workdir    string   `json:"workdir"`
		TimeoutSec int      `json:"timeout_sec"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	cmdStr := strings.TrimSpace(args.Command)
	if cmdStr == "" {
		return "", fmt.Errorf("command must not be empty")
	}

	dir := t.r.root
	if strings.TrimSpace(args.Workdir) != "" {
		resolved, wRev := t.r.policy.ReviewReadPath(args.Workdir)
		if wRev.Decision == security.DecisionDeny {
			return "", fmt.Errorf("workdir blocked by security policy: %s", wRev.Reason)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return "", fmt.Errorf("invalid workdir %q: %w", args.Workdir, err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("workdir %q is not a directory", args.Workdir)
		}
		dir = resolved
	}

	var cmdName string
	var cmdArgs []string
	var shellSnippet bool
	if len(args.Args) > 0 {
		if strings.ContainsAny(cmdStr, " \t|&;<>`$()\n\r") {
			return "", fmt.Errorf("command must be a single executable when args is provided")
		}
		if runtime.GOOS == "windows" && (strings.EqualFold(cmdStr, "cmd") || strings.EqualFold(cmdStr, "cmd.exe")) && strings.EqualFold(strings.TrimSpace(args.Args[0]), "-c") {
			return "", fmt.Errorf("Windows cmd uses '/c', not '-c'; prefer passing the executable directly in 'command' and arguments in 'args' without wrapping in cmd")
		}
		cmdName = cmdStr
		cmdArgs = args.Args
	} else {
		cmdName, cmdArgs, shellSnippet = security.SplitCommandLine(cmdStr)
		if runtime.GOOS == "windows" && shellSnippet && isBrokenWindowsCmdWrapper(cmdStr) {
			return "", fmt.Errorf("do not wrap commands in 'cmd /c' with backslash-escaped quotes on Windows; run the command directly or pass the executable path in 'command' and arguments in 'args'")
		}
	}

	rev := t.r.policy.ReviewCommandArgs(cmdName, cmdArgs, dir, shellSnippet)
	if rev.Decision == security.DecisionDeny {
		return "", fmt.Errorf("command blocked by security policy: %s", rev.Reason)
	}
	if rev.Decision == security.DecisionAsk {
		target := displayCommand(cmdName, cmdArgs, shellSnippet)
		if dir != t.r.root {
			target = fmt.Sprintf("[%s] %s", args.Workdir, target)
		}
		if err := t.r.requestApproval(ctx, ApprovalRequest{
			Tool:    "run_command",
			Target:  target,
			Reason:  rev.Reason,
			Command: target,
		}); err != nil {
			return "", err
		}
	}

	timeout := t.r.commandTimeout
	maxTimeout := max(t.r.commandTimeout*5, 600*time.Second)
	if args.TimeoutSec > 0 {
		reqTimeout := time.Duration(args.TimeoutSec) * time.Second
		if reqTimeout > maxTimeout {
			reqTimeout = maxTimeout
		}
		timeout = reqTimeout
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	if !shellSnippet {
		if direct, ok := directCommand(cmdCtx, cmdName, cmdArgs); ok {
			cmd = direct
		} else {
			cmd = shellCommand(cmdCtx, joinShellCommand(cmdName, cmdArgs))
		}
	} else {
		cmd = shellCommand(cmdCtx, cmdName)
	}
	cmd.Dir = dir
	stripGit := t.r.sanitizeEnv || t.r.policy == nil || t.r.policy.Mode() != security.ModeYolo
	cmd.Env = buildCommandEnv(os.Environ(), t.r.sanitizeEnv, stripGit)
	configureCommand(cmd)

	out := newLimitedBuffer(512 * 1024)
	cmd.Stdout = out
	cmd.Stderr = out

	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		text := out.format()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return "", fmt.Errorf("[exit %d]\n%s", exitErr.ExitCode(), text)
			}
			return "", err
		}
		if text == "" {
			return "(exit 0, no output)", nil
		}
		return text, nil
	case <-cmdCtx.Done():
		killProcessTree(cmd)
		<-done
		text := out.format()
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("command timed out after %s\n%s", timeout, text)
		}
		return "", cmdCtx.Err()
	}
}

func isBrokenWindowsCmdWrapper(cmd string) bool {
	low := strings.ToLower(strings.TrimSpace(cmd))
	isCmdWrap := strings.HasPrefix(low, "cmd /c ") ||
		strings.HasPrefix(low, "cmd.exe /c ") ||
		strings.HasPrefix(low, "cmd /d /s /c ") ||
		strings.HasPrefix(low, "cmd.exe /d /s /c ")
	return isCmdWrap && strings.Contains(cmd, `\"`)
}

func displayCommand(command string, args []string, shellSnippet bool) string {
	if shellSnippet {
		return command
	}
	if len(args) == 0 {
		return command
	}
	return command + " " + strings.Join(args, " ")
}

func buildCommandEnv(base []string, stripSecrets, stripGitOverrides bool) []string {
	env := make([]string, 0, len(base)+1)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(strings.TrimSpace(k))
		if upper == "GIT_TERMINAL_PROMPT" {
			continue
		}
		if stripGitOverrides && isGitOverrideEnv(upper) {
			continue
		}
		if stripSecrets && isSensitiveEnvKey(upper) {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0")
}

func isGitOverrideEnv(upper string) bool {
	switch upper {
	case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
		"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM":
		return true
	}
	return false
}

func isSensitiveEnvKey(upper string) bool {
	switch upper {
	case "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY",
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"GITHUB_TOKEN", "GH_TOKEN", "GITLAB_TOKEN",
		"NPM_TOKEN", "PYPI_TOKEN", "HF_TOKEN", "HUGGINGFACE_TOKEN":
		return true
	}
	for _, prefix := range []string{"DEEPSEEK_", "OPENAI_", "ANTHROPIC_", "AWS_"} {
		if strings.HasPrefix(upper, prefix) && (strings.Contains(upper, "KEY") || strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET")) {
			return true
		}
	}
	for _, suffix := range []string{"_API_KEY", "_SECRET_KEY", "_ACCESS_TOKEN", "_PRIVATE_KEY", "_AUTH_TOKEN", "_SECRET", "_PASSWORD"} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

// limitedBuffer caps captured command output using head+tail retention so
// both initial command context and trailing build/test errors are preserved.
type limitedBuffer struct {
	mu         sync.Mutex
	maxBytes   int
	head       bytes.Buffer
	headMax    int
	tail       []byte
	tailMax    int
	tailPos    int
	tailCount  int
	totalBytes int
}

func newLimitedBuffer(maxBytes int) *limitedBuffer {
	if maxBytes <= 0 {
		maxBytes = 512 * 1024
	}
	headMax := maxBytes / 4
	if headMax < 1 {
		headMax = 1
	}
	tailMax := maxBytes - headMax
	return &limitedBuffer{
		maxBytes: maxBytes,
		headMax:  headMax,
		tailMax:  tailMax,
	}
}

func (b *limitedBuffer) ensureInitLocked() {
	if b.headMax > 0 || b.tailMax > 0 {
		return
	}
	mb := b.maxBytes
	if mb <= 0 {
		mb = 512 * 1024
	}
	b.maxBytes = mb
	b.headMax = mb / 4
	if b.headMax < 1 {
		b.headMax = 1
	}
	b.tailMax = mb - b.headMax
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ensureInitLocked()
	b.totalBytes += origLen

	remHead := b.headMax - b.head.Len()
	if remHead > 0 {
		if len(p) <= remHead {
			_, _ = b.head.Write(p)
			return origLen, nil
		}
		_, _ = b.head.Write(p[:remHead])
		p = p[remHead:]
	}

	if b.tailMax <= 0 || len(p) == 0 {
		return origLen, nil
	}
	if b.tail == nil {
		b.tail = make([]byte, b.tailMax)
	}
	if len(p) >= b.tailMax {
		copy(b.tail, p[len(p)-b.tailMax:])
		b.tailPos = 0
		b.tailCount = b.tailMax
		return origLen, nil
	}
	for _, c := range p {
		b.tail[b.tailPos] = c
		b.tailPos = (b.tailPos + 1) % b.tailMax
		if b.tailCount < b.tailMax {
			b.tailCount++
		}
	}
	return origLen, nil
}

func (b *limitedBuffer) format() string {
	b.mu.Lock()
	headRaw := bytes.Clone(b.head.Bytes())
	var tailRaw []byte
	if b.tailCount > 0 {
		tailRaw = make([]byte, b.tailCount)
		if b.tailCount < b.tailMax {
			copy(tailRaw, b.tail[:b.tailCount])
		} else {
			n := copy(tailRaw, b.tail[b.tailPos:])
			copy(tailRaw[n:], b.tail[:b.tailPos])
		}
	}
	total := b.totalBytes
	kept := len(headRaw) + len(tailRaw)
	b.mu.Unlock()

	if total <= kept {
		combined := append(headRaw, tailRaw...)
		return strings.TrimSpace(decodeOutput(combined))
	}
	omitted := total - kept
	headText := strings.TrimRight(decodeOutput(headRaw), "\r\n")
	tailText := strings.TrimLeft(decodeOutput(tailRaw), "\r\n")
	return strings.TrimSpace(fmt.Sprintf("%s\n\n... [output truncated: omitted %d middle bytes of %d total bytes; showing head+tail] ...\n\n%s",
		headText, omitted, total, tailText))
}
