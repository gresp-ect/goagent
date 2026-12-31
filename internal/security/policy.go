package security

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Mode controls how aggressively the Policy auto-approves or blocks operations.
type Mode string

const (
	// ModePlan is read-only: workspace reads and read-only commands are allowed;
	// file modifications and mutating commands are denied.
	ModePlan Mode = "plan"
	// ModeAsk is the default interactive mode: reads and safe read-only commands
	// are auto-allowed; file edits and other commands require approval.
	ModeAsk Mode = "ask"
	// ModeAutoEdit auto-approves file edits inside the workspace while still
	// asking before non-whitelisted shell commands and sensitive files.
	ModeAutoEdit Mode = "auto-edit"
	// ModeAuto auto-approves workspace edits and common dev/build/test commands
	// while still asking for high-risk actions, sensitive files, and outside-workspace access.
	ModeAuto Mode = "auto"
	// ModeYolo bypasses all approval prompts and workspace path restrictions.
	ModeYolo Mode = "yolo"
)

// AllModes returns permission modes in cycle order.
func AllModes() []Mode {
	return []Mode{ModePlan, ModeAsk, ModeAutoEdit, ModeAuto, ModeYolo}
}

// ParseMode parses a permission mode name or common alias.
func ParseMode(raw string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "ask", "default", "confirm", "normal":
		return ModeAsk, nil
	case "plan", "read-only", "readonly", "ro":
		return ModePlan, nil
	case "auto-edit", "autoedit", "auto_edit", "edit", "accept-edits", "acceptedits":
		return ModeAutoEdit, nil
	case "auto", "smart":
		return ModeAuto, nil
	case "yolo", "full", "bypass", "danger", "dangerous", "all", "skip":
		return ModeYolo, nil
	default:
		return "", fmt.Errorf("unknown permission mode %q (valid: plan, ask, auto-edit, auto, yolo)", raw)
	}
}

// Next returns the next permission mode in cycle order.
func (m Mode) Next() Mode {
	all := AllModes()
	for i, cur := range all {
		if cur == m {
			return all[(i+1)%len(all)]
		}
	}
	return ModeAsk
}

// Description returns a short human-readable summary of the mode.
func (m Mode) Description() string {
	switch m {
	case ModePlan:
		return "read-only exploration (writes and mutating commands denied)"
	case ModeAsk:
		return "confirm edits and non-safe commands (default)"
	case ModeAutoEdit:
		return "auto-approve workspace edits; confirm commands"
	case ModeAuto:
		return "auto-approve edits and dev commands; confirm high-risk actions"
	case ModeYolo:
		return "bypass all permission prompts and workspace boundaries"
	default:
		return string(m)
	}
}

// Decision is the outcome of a policy check.
type Decision int

const (
	DecisionAllow Decision = iota
	DecisionAsk
	DecisionDeny
)

// Review describes the policy evaluation for a path or command.
type Review struct {
	Decision Decision
	Reason   string
}

// Policy enforces mode-aware path and command boundaries.
type Policy struct {
	mu              sync.RWMutex
	mode            Mode
	root            string
	rootResolved    string
	safeExecutables []string
	autoExecutables []string
	allowRules      []string // multi-word configured prefixes such as "go test"
	denyCommands    []string
	allowReadExtra  []string
}

// Options configures a security Policy.
type Options struct {
	Root           string
	Mode           Mode
	AllowCommands  []string
	DenyCommands   []string
	AllowWriteAuto bool // legacy alias for ModeAutoEdit when Mode is empty
	AllowReadExtra []string
}

// defaultSafeCommands lists executables whose read-only invocations may run
// without approval in ask/auto-edit/auto/plan modes. Subcommand or flag level
// checks (see isReadOnlyCommand) decide whether a concrete call is read-only.
var defaultSafeCommands = []string{
	"pwd", "ls", "dir", "echo", "whoami", "date", "which", "where",
	"cat", "type", "head", "tail", "wc", "findstr", "grep", "rg",
	"tree", "stat", "file", "uname", "hostname",
	"git", "go", "find", "sed",
}

// defaultAutoCommands lists executables auto-approved in ModeAuto (destructive
// invocations are still classified by classifyDangerousCommand and require approval).
var defaultAutoCommands = []string{
	"git", "go", "gofmt", "npm", "npx", "pnpm", "yarn", "bun",
	"pytest", "python", "python3", "pip", "uv",
	"cargo", "rustc", "make", "cmake", "node", "tsc", "eslint", "prettier",
	"dotnet", "mvn", "gradle",
	"mkdir", "cp", "mv", "touch", "copy", "move", "find",
}

var deniedCommandPatterns = []string{
	"rm -rf /",
	"rm -rf /*",
	"rm -rf ~",
	"mkfs.",
	"dd if=",
	":(){:|:&};:",
	"format c:",
	"del /f /s /q c:\\",
	"shutdown ",
	"reboot",
}

var highRiskCommandPatterns = []string{
	"rm -rf",
	"rm -r ",
	"rmdir /s",
	"del /s",
	"git push --force",
	"git push -f",
	"git reset --hard",
	"git clean -fd",
	"chmod 777",
	"curl ",
	"wget ",
	"powershell -enc",
	"invoke-expression",
	"iex ",
	"sudo ",
}

var sensitiveFileNames = []string{
	".env",
	"id_rsa",
	"id_ed25519",
	"credentials",
	"secrets",
	".netrc",
	".npmrc",
	".pypirc",
}

// NewPolicy creates a Policy rooted at the workspace directory.
func NewPolicy(opt Options) (*Policy, error) {
	root := opt.Root
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	rootResolved := abs
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		rootResolved = r
	}

	mode := opt.Mode
	if mode == "" {
		if opt.AllowWriteAuto {
			mode = ModeAutoEdit
		} else {
			mode = ModeAsk
		}
	} else {
		parsed, err := ParseMode(string(mode))
		if err != nil {
			return nil, err
		}
		mode = parsed
	}

	safe := normalizeList(defaultSafeCommands)
	auto := normalizeList(defaultAutoCommands, safe)
	var rules []string
	for _, item := range opt.AllowCommands {
		v := strings.ToLower(strings.TrimSpace(item))
		if v == "" {
			continue
		}
		if strings.ContainsAny(v, " \t") {
			rules = append(rules, v)
			continue
		}
		safe = append(safe, v)
		auto = append(auto, v)
	}
	safe = normalizeList(safe)
	auto = normalizeList(auto)
	deny := normalizeList(deniedCommandPatterns, opt.DenyCommands)

	return &Policy{
		mode:            mode,
		root:            abs,
		rootResolved:    rootResolved,
		safeExecutables: safe,
		autoExecutables: auto,
		allowRules:      rules,
		denyCommands:    deny,
		allowReadExtra:  opt.AllowReadExtra,
	}, nil
}

// Root returns the absolute workspace path.
func (p *Policy) Root() string { return p.root }

// CloneForRoot returns a new Policy rooted at newRoot with the given mode,
// preserving all configured command allow/deny rules and extra read paths.
func (p *Policy) CloneForRoot(newRoot string, mode Mode) (*Policy, error) {
	if strings.TrimSpace(newRoot) == "" {
		newRoot = p.root
	}
	abs, err := filepath.Abs(newRoot)
	if err != nil {
		return nil, err
	}
	rootResolved := abs
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		rootResolved = r
	}
	if mode == "" {
		mode = p.Mode()
	} else {
		parsed, err := ParseMode(string(mode))
		if err != nil {
			return nil, err
		}
		mode = parsed
	}
	return &Policy{
		mode:            mode,
		root:            abs,
		rootResolved:    rootResolved,
		safeExecutables: append([]string(nil), p.safeExecutables...),
		autoExecutables: append([]string(nil), p.autoExecutables...),
		allowRules:      append([]string(nil), p.allowRules...),
		denyCommands:    append([]string(nil), p.denyCommands...),
		allowReadExtra:  append([]string(nil), p.allowReadExtra...),
	}, nil
}

// Mode returns the currently active permission mode.
func (p *Policy) Mode() Mode {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.mode
}

// SetMode updates the active permission mode atomically.
func (p *Policy) SetMode(m Mode) error {
	parsed, err := ParseMode(string(m))
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.mode = parsed
	p.mu.Unlock()
	return nil
}

// CycleMode advances to the next permission mode and returns it.
func (p *Policy) CycleMode() Mode {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = p.mode.Next()
	return p.mode
}

// IsSensitivePath reports whether abs looks like a sensitive credential/secret file.
func IsSensitivePath(abs string) bool {
	return isSensitiveFile(abs)
}

// ReviewReadPath validates a read path against workspace boundaries and sensitive files.
func (p *Policy) ReviewReadPath(rel string) (string, Review) {
	mode := p.Mode()
	if mode == ModeYolo {
		abs, err := p.resolveAbs(rel)
		if err != nil {
			return "", Review{Decision: DecisionDeny, Reason: err.Error()}
		}
		return abs, Review{Decision: DecisionAllow, Reason: "yolo mode"}
	}

	abs, err := p.resolveInside(rel)
	if err != nil {
		for _, extra := range p.allowReadExtra {
			extraAbs, eErr := filepath.Abs(extra)
			if eErr != nil {
				continue
			}
			candAbs, cErr := p.resolveAbs(rel)
			if cErr == nil && isSubPath(extraAbs, candAbs) {
				if isSensitiveFile(candAbs) {
					return candAbs, Review{Decision: DecisionAsk, Reason: "sensitive file access"}
				}
				return candAbs, Review{Decision: DecisionAllow, Reason: "extra allow_read path"}
			}
		}
		return "", Review{Decision: DecisionDeny, Reason: err.Error()}
	}
	if isSensitiveFile(abs) {
		return abs, Review{Decision: DecisionAsk, Reason: "sensitive file access"}
	}
	return abs, Review{Decision: DecisionAllow, Reason: "inside workspace"}
}

// ReviewWritePath validates a write/edit path against the active permission mode and workspace boundaries.
func (p *Policy) ReviewWritePath(rel string) (string, Review) {
	mode := p.Mode()
	if mode == ModeYolo {
		abs, err := p.resolveAbs(rel)
		if err != nil {
			return "", Review{Decision: DecisionDeny, Reason: err.Error()}
		}
		return abs, Review{Decision: DecisionAllow, Reason: "yolo mode"}
	}
	if mode == ModePlan {
		return "", Review{Decision: DecisionDeny, Reason: "read-only plan mode: file modification is disabled"}
	}

	abs, err := p.resolveInside(rel)
	if err != nil {
		return "", Review{Decision: DecisionDeny, Reason: err.Error()}
	}
	lower := filepath.ToSlash(strings.ToLower(abs))
	if strings.Contains(lower, "/.git/") || strings.HasSuffix(lower, "/.git") {
		return abs, Review{Decision: DecisionDeny, Reason: "refusing to directly modify .git internals"}
	}
	if isSensitiveFile(abs) {
		return abs, Review{Decision: DecisionAsk, Reason: "modifying sensitive file"}
	}
	if mode == ModeAutoEdit || mode == ModeAuto {
		return abs, Review{Decision: DecisionAllow, Reason: fmt.Sprintf("%s mode auto-approve edit", mode)}
	}
	return abs, Review{Decision: DecisionAsk, Reason: "file modification requires diff review"}
}

// ReviewCommand reviews a raw shell command line. It splits simple commands
// into argv and falls back to shell-snippet review when shell operators exist.
func (p *Policy) ReviewCommand(line string) Review {
	cmd, args, shell := SplitCommandLine(line)
	return p.ReviewCommandArgs(cmd, args, p.root, shell)
}

// IsPureReadOnlyCommand reports whether a command invocation is non-shell,
// uses a whitelisted read-only executable, and is auto-allowed without approval.
func (p *Policy) IsPureReadOnlyCommand(command string, args []string, dir string, shellSnippet bool) bool {
	if shellSnippet || strings.TrimSpace(command) == "" {
		return false
	}
	base := normalizeExecutable(command)
	if !isReadOnlyCommand(base, args) || !p.isSafeExecutable(base) {
		return false
	}
	return p.ReviewCommandArgs(command, args, dir, false).Decision == DecisionAllow
}

// ReviewCommandArgs inspects an executable and its arguments. When shellSnippet
// is true, command is the full shell command line and args is ignored.
func (p *Policy) ReviewCommandArgs(command string, args []string, dir string, shellSnippet bool) Review {
	mode := p.Mode()
	raw := strings.TrimSpace(command)
	if shellSnippet {
		if raw == "" {
			return Review{Decision: DecisionDeny, Reason: "empty command"}
		}
		if mode == ModeYolo {
			return Review{Decision: DecisionAllow, Reason: "yolo mode: approval bypassed"}
		}
		norm := strings.ToLower(raw)
		for _, pat := range p.denyCommands {
			if strings.Contains(norm, pat) {
				return Review{Decision: DecisionDeny, Reason: fmt.Sprintf("blocked dangerous pattern %q", pat)}
			}
		}
		if reason := matchHighRisk(norm); reason != "" {
			if mode == ModePlan {
				return Review{Decision: DecisionDeny, Reason: "read-only plan mode: high-risk command blocked"}
			}
			return Review{Decision: DecisionAsk, Reason: reason}
		}
		if mode == ModePlan {
			return Review{Decision: DecisionDeny, Reason: "read-only plan mode: shell composition disabled"}
		}
		if mode == ModeAuto && p.isSafeAutoComposition(raw, dir) {
			return Review{Decision: DecisionAllow, Reason: "auto mode: safe command chain"}
		}
		return Review{Decision: DecisionAsk, Reason: "shell composition requires approval"}
	}

	if raw == "" {
		return Review{Decision: DecisionDeny, Reason: "empty command"}
	}
	if mode == ModeYolo {
		return Review{Decision: DecisionAllow, Reason: "yolo mode: approval bypassed"}
	}
	if dir == "" {
		dir = p.root
	}

	base := normalizeExecutable(raw)
	sig := base
	if len(args) > 0 {
		sig += " " + strings.Join(args, " ")
	}
	norm := strings.ToLower(sig)

	for _, pat := range p.denyCommands {
		if strings.Contains(norm, pat) {
			return Review{Decision: DecisionDeny, Reason: fmt.Sprintf("blocked dangerous pattern %q", pat)}
		}
	}

	readOnly := isReadOnlyCommand(base, args)
	pathRev := p.reviewCommandOperands(base, dir, args, readOnly)
	if pathRev.Decision == DecisionDeny {
		return pathRev
	}

	danger := classifyDangerousCommand(base, args)
	if danger == "" {
		danger = matchHighRisk(norm)
	}

	if mode == ModePlan {
		if danger != "" {
			return Review{Decision: DecisionDeny, Reason: "read-only plan mode: command is not read-only"}
		}
		if p.matchesAllowRule(base, args) {
			if pathRev.Decision == DecisionAsk {
				return pathRev
			}
			return Review{Decision: DecisionAllow, Reason: "configured allow command"}
		}
		if !readOnly || !p.isSafeExecutable(base) {
			return Review{Decision: DecisionDeny, Reason: "read-only plan mode: command is not read-only"}
		}
		if pathRev.Decision == DecisionAsk {
			return pathRev
		}
		return Review{Decision: DecisionAllow, Reason: "whitelisted read-only command"}
	}

	if danger != "" {
		return Review{Decision: DecisionAsk, Reason: danger}
	}
	if pathRev.Decision == DecisionAsk {
		return pathRev
	}
	if p.matchesAllowRule(base, args) {
		return Review{Decision: DecisionAllow, Reason: "configured allow command"}
	}
	if readOnly && p.isSafeExecutable(base) {
		return Review{Decision: DecisionAllow, Reason: "whitelisted read-only command"}
	}
	if mode == ModeAuto && p.isAutoExecutable(base) {
		return Review{Decision: DecisionAllow, Reason: "auto mode: whitelisted dev command"}
	}
	return Review{Decision: DecisionAsk, Reason: "command not in auto-allow whitelist"}
}

// ReviewMCPTool checks whether an external MCP tool invocation requires approval.
func (p *Policy) ReviewMCPTool(server, tool string) Review {
	mode := p.Mode()
	switch mode {
	case ModeYolo:
		return Review{Decision: DecisionAllow, Reason: "yolo mode"}
	case ModeAuto:
		return Review{Decision: DecisionAllow, Reason: "auto mode"}
	case ModePlan:
		return Review{Decision: DecisionAsk, Reason: fmt.Sprintf("read-only plan mode: approve MCP call %s.%s", server, tool)}
	default:
		return Review{Decision: DecisionAsk, Reason: fmt.Sprintf("MCP tool %s.%s requires approval", server, tool)}
	}
}

// --- command parsing and classification ---

// SplitCommandLine turns a command string into an executable and arguments.
// When shell operators appear outside quotes, it returns the raw line with
// shell=true so callers can route it to a shell snippet review.
func SplitCommandLine(raw string) (command string, args []string, shell bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, false
	}
	if hasShellMetaOutsideQuotes(trimmed) {
		return trimmed, nil, true
	}
	tokens, ok := tokenizeCommand(trimmed)
	if !ok || len(tokens) == 0 {
		return trimmed, nil, true
	}
	return tokens[0], tokens[1:], false
}

func hasShellMetaOutsideQuotes(s string) bool {
	var quote rune
	for _, r := range s {
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			continue
		}
		switch r {
		case '|', '&', ';', '<', '>', '`', '$', '(', ')', '\n', '\r':
			return true
		}
	}
	return quote != 0
}

func tokenizeCommand(s string) ([]string, bool) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote rune
	for _, r := range s {
		if quote != 0 {
			if r == quote {
				quote = 0
				continue
			}
			cur.WriteRune(r)
			inToken = true
			continue
		}
		switch {
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case r == ' ' || r == '\t' || r == '\r' || r == '\n':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, true
}

func normalizeExecutable(cmd string) string {
	c := strings.ToLower(strings.TrimSpace(cmd))
	c = strings.ReplaceAll(c, "\\", "/")
	c = path.Base(c)
	c = strings.TrimSuffix(c, ".exe")
	return c
}

func (p *Policy) isSafeExecutable(base string) bool {
	return containsString(p.safeExecutables, base)
}

func (p *Policy) isAutoExecutable(base string) bool {
	return containsString(p.autoExecutables, base)
}

func (p *Policy) matchesAllowRule(command string, args []string) bool {
	sig := strings.ToLower(command)
	if len(args) > 0 {
		sig += " " + strings.ToLower(strings.Join(args, " "))
	}
	for _, rule := range p.allowRules {
		if sig == rule || strings.HasPrefix(sig, rule+" ") {
			return true
		}
	}
	return false
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// isReadOnlyCommand reports whether an invocation only reads workspace state.
func isReadOnlyCommand(command string, args []string) bool {
	switch command {
	case "git":
		return isReadOnlyGit(args)
	case "go":
		return isReadOnlyGo(args)
	case "find":
		return !findMutating(args)
	case "sed":
		return !sedInPlace(args)
	case "pwd", "ls", "dir", "echo", "whoami", "date", "which", "where",
		"cat", "type", "head", "tail", "wc", "findstr", "grep", "rg",
		"tree", "stat", "file", "uname", "hostname":
		return true
	}
	return false
}

type gitListingSpec struct {
	mutatingFlags      []string
	mutatingPrefix     string
	mutatingShortRunes string
	valueFlags         []string
	supportsNumList    bool
}

var (
	gitBranchSpec = gitListingSpec{
		mutatingFlags: []string{
			"-d", "-D", "--delete", "-m", "-M", "--move", "-c", "-C", "--copy",
			"-f", "--force", "-u", "--set-upstream-to", "--unset-upstream", "--edit-description",
		},
		mutatingPrefix:     "--set-upstream-to=",
		mutatingShortRunes: "dDmMcCfu",
		valueFlags:         []string{"--contains", "--no-contains", "--merged", "--no-merged", "--points-at", "--sort", "--format"},
	}
	gitTagSpec = gitListingSpec{
		mutatingFlags: []string{
			"-d", "-D", "--delete", "-a", "-s", "--sign", "-f", "--force",
			"-m", "-F", "--file", "-e", "--edit", "-u",
		},
		mutatingShortRunes: "dasfmFu",
		valueFlags:         []string{"--contains", "--no-contains", "--merged", "--no-merged", "--points-at", "--sort", "--format", "--color"},
		supportsNumList:    true,
	}
)

func isReadOnlyGit(args []string) bool {
	sub, rest := extractSubcommand(args, "-C", "-c", "--git-dir", "--work-tree")
	if hasGitOutputFlag(rest) {
		return false
	}
	switch sub {
	case "status", "rev-parse", "describe", "blame", "ls-files", "grep", "diff", "log", "show":
		return true
	case "branch":
		return gitListingReadOnly(rest, gitBranchSpec)
	case "tag":
		return gitListingReadOnly(rest, gitTagSpec)
	}
	return false
}

func isReadOnlyGo(args []string) bool {
	sub, rest := extractSubcommand(args, "-C")
	switch sub {
	case "version", "list", "doc":
		return true
	case "env":
		return !hasAnyArg(rest, "-w", "-u")
	}
	return false
}

func extractSubcommand(args []string, valueFlags ...string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if containsString(valueFlags, a) {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return strings.ToLower(a), args[i+1:]
	}
	return "", nil
}

func gitListingReadOnly(args []string, spec gitListingSpec) bool {
	for _, a := range args {
		if containsString(spec.mutatingFlags, a) || (spec.mutatingPrefix != "" && strings.HasPrefix(a, spec.mutatingPrefix)) {
			return false
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
			for _, r := range a[1:] {
				if strings.ContainsRune(spec.mutatingShortRunes, r) {
					return false
				}
			}
		}
	}
	listing := false
	positional := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-l" || a == "--list" {
			listing = true
			continue
		}
		if spec.supportsNumList && a == "-n" {
			listing = true
			if i+1 < len(args) && isDigits(args[i+1]) {
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			if containsString(spec.valueFlags, a) && !strings.Contains(a, "=") {
				i++
			}
			continue
		}
		positional = true
	}
	return !positional || listing
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func findMutating(args []string) bool {
	for _, a := range args {
		switch a {
		case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fls":
			return true
		}
		if strings.HasPrefix(a, "-fprint") {
			return true
		}
	}
	return false
}

func sedInPlace(args []string) bool {
	for _, a := range args {
		if a == "--in-place" || strings.HasPrefix(a, "--in-place=") {
			return true
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'i') {
			return true
		}
	}
	return false
}

func hasGitOutputFlag(args []string) bool {
	for _, a := range args {
		if a == "--output" || strings.HasPrefix(a, "--output=") {
			return true
		}
	}
	return false
}

func classifyDangerousCommand(command string, args []string) string {
	switch command {
	case "git":
		sub, rest := extractSubcommand(args, "-C", "-c", "--git-dir", "--work-tree")
		switch sub {
		case "reset":
			if hasAnyArg(rest, "--hard") {
				return "git reset --hard can discard local changes"
			}
		case "clean":
			return "git clean can delete untracked files"
		case "checkout":
			if hasAnyArg(rest, "--") {
				return "git checkout -- can overwrite working tree files"
			}
		case "restore":
			if !(hasAnyArg(rest, "--staged") && !hasAnyArg(rest, "--worktree") && !hasAnyArgPrefix(rest, "--source")) {
				return "git restore can overwrite working tree files"
			}
		case "push":
			if hasAnyArg(rest, "--force", "-f") || hasAnyArgPrefix(rest, "--force-with-lease") {
				return "git push --force rewrites remote history"
			}
		case "branch":
			if !gitListingReadOnly(rest, gitBranchSpec) {
				return "git branch mutation can delete or alter branches"
			}
		case "tag":
			if !gitListingReadOnly(rest, gitTagSpec) {
				return "git tag mutation can create or delete tags"
			}
		}
		if hasGitOutputFlag(rest) {
			return "git --output writes to a file"
		}
	case "npm":
		if hasAnyArg(args, "publish") {
			return "npm publish affects a registry outside this machine"
		}
	case "node", "python", "python3", "bun", "bash", "sh", "powershell", "pwsh":
		return command + " can execute arbitrary local code"
	case "find":
		if findMutating(args) {
			return "find with delete/exec can modify files or run commands"
		}
	case "sed":
		if sedInPlace(args) {
			return "sed -i modifies files in place"
		}
	case "go":
		sub, rest := extractSubcommand(args, "-C")
		if sub == "env" && hasAnyArg(rest, "-w", "-u") {
			return "go env -w/-u modifies Go environment configuration"
		}
	}
	return ""
}

func hasAnyArg(args []string, wants ...string) bool {
	for _, a := range args {
		for _, w := range wants {
			if a == w {
				return true
			}
		}
	}
	return false
}

func hasAnyArgPrefix(args []string, prefixes ...string) bool {
	for _, a := range args {
		for _, pre := range prefixes {
			if strings.HasPrefix(a, pre) {
				return true
			}
		}
	}
	return false
}

func matchHighRisk(norm string) string {
	for _, pat := range highRiskCommandPatterns {
		if strings.Contains(norm, pat) {
			return fmt.Sprintf("high-risk command pattern %q requires approval", pat)
		}
	}
	return ""
}

// --- command operand path review ---

func (p *Policy) reviewCommandOperands(base, dir string, args []string, readOnly bool) Review {
	askReason := ""
	for _, arg := range args {
		target := ""
		switch {
		case arg == "" || arg == "-":
			continue
		case strings.HasPrefix(arg, "--output="):
			target = strings.TrimPrefix(arg, "--output=")
		case base == "git" && strings.HasPrefix(arg, "--git-dir="):
			target = strings.TrimPrefix(arg, "--git-dir=")
		case base == "git" && strings.HasPrefix(arg, "--work-tree="):
			target = strings.TrimPrefix(arg, "--work-tree=")
		case base == "git" && strings.HasPrefix(arg, "-C") && len(arg) > 2:
			target = arg[2:]
		case strings.HasPrefix(arg, "-"):
			continue
		default:
			target = arg
		}
		if target == "" {
			continue
		}
		rev := p.reviewOperandPath(dir, target, readOnly)
		switch rev.Decision {
		case DecisionDeny:
			return rev
		case DecisionAsk:
			if askReason == "" {
				askReason = rev.Reason
			}
		}
	}
	if askReason != "" {
		return Review{Decision: DecisionAsk, Reason: askReason}
	}
	return Review{Decision: DecisionAllow, Reason: "operands inside workspace"}
}

func (p *Policy) reviewOperandPath(dir, target string, readOnly bool) Review {
	abs, err := p.resolveInsideFrom(dir, target)
	if err != nil {
		if readOnly {
			cand, cErr := p.resolveAbsFrom(dir, target)
			if cErr == nil {
				for _, extra := range p.allowReadExtra {
					extraAbs, eErr := filepath.Abs(extra)
					if eErr != nil {
						continue
					}
					if isSubPath(extraAbs, cand) {
						if isSensitiveFile(cand) {
							return Review{Decision: DecisionAsk, Reason: "sensitive file access"}
						}
						return Review{Decision: DecisionAllow, Reason: "extra allow_read path"}
					}
				}
			}
		}
		return Review{Decision: DecisionDeny, Reason: err.Error()}
	}
	if !readOnly {
		lower := filepath.ToSlash(strings.ToLower(abs))
		if strings.Contains(lower, "/.git/") || strings.HasSuffix(lower, "/.git") {
			return Review{Decision: DecisionDeny, Reason: "refusing to directly modify .git internals"}
		}
	}
	if isSensitiveFile(abs) {
		return Review{Decision: DecisionAsk, Reason: "sensitive file access"}
	}
	return Review{Decision: DecisionAllow, Reason: "inside workspace"}
}

func (p *Policy) isSafeAutoComposition(raw string, dir string) bool {
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "$(") || strings.ContainsRune(lower, '`') {
		return false
	}
	cleaned := strings.ReplaceAll(lower, "2>&1", "")
	cleaned = strings.ReplaceAll(cleaned, "1>&2", "")
	cleaned = strings.ReplaceAll(cleaned, ">/dev/null", "")
	cleaned = strings.ReplaceAll(cleaned, "> /dev/null", "")
	cleaned = strings.ReplaceAll(cleaned, ">nul", "")
	cleaned = strings.ReplaceAll(cleaned, "> nul", "")
	if strings.ContainsRune(cleaned, '>') {
		return false
	}
	segs := splitShellSegments(raw)
	if len(segs) == 0 {
		return false
	}
	for _, seg := range segs {
		s := strings.TrimSpace(seg)
		s = strings.ReplaceAll(s, "2>&1", "")
		s = strings.ReplaceAll(s, "1>&2", "")
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if strings.ContainsAny(s, "|&;<>`$()") {
			return false
		}
		cmd, args, ok := commandFromTokens(s)
		if !ok {
			return false
		}
		if rev := p.ReviewCommandArgs(cmd, args, dir, false); rev.Decision != DecisionAllow {
			return false
		}
	}
	return true
}

func commandFromTokens(s string) (string, []string, bool) {
	tokens, ok := tokenizeCommand(s)
	if !ok || len(tokens) == 0 {
		return "", nil, false
	}
	return tokens[0], tokens[1:], true
}

func splitShellSegments(cmd string) []string {
	var segs []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if quote != 0 {
			cur.WriteByte(ch)
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == ';' || ch == '|' || ch == '&' {
			// Skip 2>&1 / 1>&2 style fd duplications instead of splitting on &.
			if ch == '&' && i > 0 && cmd[i-1] == '>' {
				cur.WriteByte(ch)
				continue
			}
			segs = append(segs, cur.String())
			cur.Reset()
			if i+1 < len(cmd) && cmd[i+1] == ch {
				i++
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		segs = append(segs, s)
	}
	return segs
}

// --- path resolution helpers ---

func (p *Policy) resolveAbs(rel string) (string, error) {
	return p.resolveAbsFrom(p.root, rel)
}

func (p *Policy) resolveAbsFrom(dir, rel string) (string, error) {
	if rel == "" {
		return p.root, nil
	}
	target := rel
	if !filepath.IsAbs(target) {
		if dir == "" {
			dir = p.root
		}
		target = filepath.Join(dir, target)
	}
	return filepath.Abs(target)
}

func (p *Policy) resolveInside(rel string) (string, error) {
	return p.resolveInsideFrom(p.root, rel)
}

func (p *Policy) resolveInsideFrom(dir, rel string) (string, error) {
	abs, err := p.resolveAbsFrom(dir, rel)
	if err != nil {
		return "", err
	}
	if !isSubPath(p.root, abs) {
		return "", fmt.Errorf("path escapes workspace root: %s", rel)
	}
	// Best-effort symlink escape check on the deepest existing path prefix.
	if resolved, ok := evalExistingPrefix(abs); ok {
		if !isSubPath(p.rootResolved, resolved) {
			return "", fmt.Errorf("path escapes workspace root via symlink: %s", rel)
		}
	}
	return abs, nil
}

func evalExistingPrefix(abs string) (string, bool) {
	cur := filepath.Clean(abs)
	var suffix []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", false
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func isSubPath(root, target string) bool {
	r := filepath.Clean(root)
	t := filepath.Clean(target)
	if runtime.GOOS == "windows" {
		r = strings.ToLower(r)
		t = strings.ToLower(t)
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isSensitiveFile(abs string) bool {
	base := strings.ToLower(filepath.Base(abs))
	for _, s := range sensitiveFileNames {
		if base == s || strings.HasPrefix(base, s+".") || strings.HasSuffix(base, s) {
			return true
		}
	}
	return false
}

func normalizeList(groups ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, g := range groups {
		for _, item := range g {
			v := strings.ToLower(strings.TrimSpace(item))
			if v != "" && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}
