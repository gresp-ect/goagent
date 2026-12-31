// Package tui implements a Bubble Tea v2 inline terminal UI (matching Claude Code /
// Codex CLI / Antigravity CLI ergonomics) where completed output prints directly
// into native terminal scrollback for effortless mouse selection, while the bottom
// composer, live spinner, task drawer, approval/ask overlays, and status bar stay
// anchored inline.
package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/x/term"

	"gocode/internal/agent"
	"gocode/internal/contextctl"
	"gocode/internal/llm"
	"gocode/internal/mcp"
	"gocode/internal/security"
	"gocode/internal/session"
	"gocode/internal/skills"
	"gocode/internal/tools"
)

var writeClipboard = clipboard.WriteAll

// Options wires the TUI to the running agent and supporting subsystems.
type Options struct {
	Agent         *agent.Agent
	Store         *session.Store
	Skills        *skills.Registry
	MCP           *mcp.Manager
	Policy        *security.Policy
	Tools         *tools.Registry
	Model         string
	Provider      string
	Workdir       string
	InitialPrompt string
}

// ApprovalPrompt passes an approval request from the tool pipeline to the UI thread.
type ApprovalPrompt struct {
	Req   tools.ApprovalRequest
	Reply chan tools.ApprovalDecision
}

// AskPrompt passes an ask_user request from the tool pipeline to the UI thread.
type AskPrompt struct {
	Req   tools.AskUserRequest
	Reply chan string
}

// Channels bridges background agent/tool goroutines with the TUI event loop.
type Channels struct {
	Events    chan agent.Event
	Approvals chan ApprovalPrompt
	Asks      chan AskPrompt
	done      chan turnDoneMsg
}

// NewChannels allocates buffered IPC channels for the TUI.
func NewChannels() Channels {
	return Channels{
		Events:    make(chan agent.Event, 512),
		Approvals: make(chan ApprovalPrompt, 4),
		Asks:      make(chan AskPrompt, 4),
		done:      make(chan turnDoneMsg, 4),
	}
}

type (
	eventBatchMsg []agent.Event
	approvalMsg   ApprovalPrompt
	askMsg        AskPrompt
	turnDoneMsg   struct {
		res      agent.TurnResult
		err      error
		trailing []agent.Event
	}
	pulseTickMsg time.Time
)

var sgrEpochs = [...]string{
	"",
	"\x1b[0m",
	"\x1b[m",
	"\x1b[0;m",
	"\x1b[;0m",
	"\x1b[0;0m",
	"\x1b[;m",
	"\x1b[0;0;0m",
}

type overlayMode int

const (
	overlayNone overlayMode = iota
	overlayApprove
	overlayApproveFeedback
	overlayAskUser
	overlayResume
)

type slashItem struct {
	cmd      string
	args     string
	desc     string
	insert   string
	mode     security.Mode
	submenu  string
	needsArg bool
}

var slashCatalog = []slashItem{
	{cmd: "/mode", desc: "权限模式 (plan / ask / auto-edit / auto / yolo)", insert: "/mode ", submenu: "mode"},
	{cmd: "/session", desc: "会话管理 (resume / rename / fork / clear)", insert: "/session ", submenu: "session"},
	{cmd: "/compact", desc: "压缩并折叠上下文以节省 Token"},
	{cmd: "/status", desc: "查看会话、模式、模型与用量"},
	{cmd: "/skills", desc: "列出已发现的 SKILL.md 技能"},
	{cmd: "/mcp", desc: "查看 MCP 服务状态"},
	{cmd: "/help", desc: "显示帮助与快捷键"},
	{cmd: "/exit", desc: "退出 Go Code"},
}

var sessionSubmenu = []slashItem{
	{cmd: "/resume", desc: "打开会话选择器并恢复历史会话"},
	{cmd: "/rename", args: "<title>", desc: "重命名当前会话", insert: "/rename ", needsArg: true},
	{cmd: "/fork", args: "[title]", desc: "复制当前会话到新分支", insert: "/fork "},
	{cmd: "/clear", desc: "清屏并重置当前上下文"},
}

var slashQuickAliases = []slashItem{
	{cmd: "/plan", desc: "切换到 PLAN 只读模式（禁止修改与写命令）"},
	{cmd: "/ask", desc: "切换到 ASK 确认模式（默认）"},
	{cmd: "/auto-edit", desc: "切换到 AUTO-EDIT 模式（自动改文件，命令需确认）"},
	{cmd: "/auto", desc: "切换到 AUTO 模式（自动改文件与安全开发命令）"},
	{cmd: "/yolo", desc: "切换到 YOLO 模式（跳过所有确认与路径限制）"},
	{cmd: "/think", desc: "折叠/展开思考内容 (Ctrl+T)"},
	{cmd: "/thinking", desc: "折叠/展开思考内容 (Ctrl+T)"},
	{cmd: "/copy", args: "[code|all]", desc: "复制最近一条回复或代码块到剪贴板 (Ctrl+Y)", insert: "/copy "},
	{cmd: "/tasks", desc: "折叠/展开上方任务列表"},
	{cmd: "/todo", desc: "折叠/展开上方任务列表"},
	{cmd: "/todos", desc: "折叠/展开上方任务列表"},
	{cmd: "/memory", desc: "查看已加载的项目指令与持久记忆"},
	{cmd: "/maxsteps", args: "[N]", desc: "查看或设置单轮最大步数上限", insert: "/maxsteps "},
}

func modeSubmenuItems(prefix string, currentMode security.Mode) []slashItem {
	var out []slashItem
	for _, m := range security.AllModes() {
		name := string(m)
		if prefix == "" || strings.HasPrefix(name, prefix) || strings.Contains(name, prefix) {
			desc := m.Description()
			if m == currentMode {
				desc = "[当前] " + desc
			}
			out = append(out, slashItem{
				cmd:    "/mode " + name,
				desc:   desc,
				insert: "/mode " + name,
				mode:   m,
			})
		}
	}
	return out
}

func slashOptions(input string, currentMode security.Mode) []slashItem {
	if !strings.HasPrefix(input, "/") {
		return nil
	}
	lower := strings.ToLower(input)
	if strings.HasPrefix(lower, "/mode ") {
		prefix := strings.TrimSpace(strings.TrimPrefix(lower, "/mode "))
		return modeSubmenuItems(prefix, currentMode)
	}
	if strings.HasPrefix(lower, "/session ") {
		prefix := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(lower, "/session ")), "/")
		return filterSlashItems(prefix, sessionSubmenu)
	}
	if strings.ContainsAny(input, " \t\n\r") {
		return nil
	}
	query := strings.TrimPrefix(lower, "/")
	if query == "" {
		return slashCatalog
	}
	return filterSlashItems(query, slashCatalog, sessionSubmenu, slashQuickAliases)
}

func filterSlashItems(query string, groups ...[]slashItem) []slashItem {
	var prefixHits, subHits []slashItem
	seen := map[string]bool{}
	for _, g := range groups {
		for _, it := range g {
			if seen[it.cmd] {
				continue
			}
			seen[it.cmd] = true
			name := strings.TrimPrefix(strings.ToLower(it.cmd), "/")
			switch {
			case query == "" || strings.HasPrefix(name, query):
				prefixHits = append(prefixHits, it)
			case strings.Contains(name, query):
				subHits = append(subHits, it)
			}
		}
	}
	return append(prefixHits, subHits...)
}

type streamEntry struct {
	lines     []string
	thinking  string
	assistant string
	todos     []tools.TodoItem
	hasTodos  bool
}

type model struct {
	ctx        context.Context
	opt        Options
	ch         Channels
	cancelTurn context.CancelFunc

	model       string
	provider    string
	workdir     string
	gitBranch   string
	mode        security.Mode
	sessID      string
	title       string
	skillsCount int
	mcpCount    int

	width  int
	height int

	ta              textarea.Model
	sp              spinner.Model
	entries         []streamEntry
	scrollOffset    int // viewport lines scrolled up from the latest output
	printQueue      []string
	bannerPrinted   bool
	needClearScreen bool
	renderEpoch     uint64
	lastTermCheck   time.Time
	thinkingOpen    bool
	tasksHidden     bool

	history        []string
	historyIdx     int
	queuedInputs   []string
	slashIdx       int
	slashDismissed bool

	running          bool
	canceling        bool
	startedAt        time.Time
	pulseIdx         int
	currentStep      int
	maxSteps         int
	activeTool       string
	activeToolTarget string
	subagentStatus   string
	streamThinking   string
	streamText       string
	streamStatus     string
	todos            []tools.TodoItem
	lastArchivedTodos []tools.TodoItem
	ctxStats          contextctl.Stats
	totalUsage       llm.Usage
	outTPS           float64
	notice           string
	noticeErr        bool

	overlay       overlayMode
	pendingAppr   *ApprovalPrompt
	pendingAsk    *agent.PendingAsk
	pendingAskCb  chan string
	askCursor     int
	askSelected   []bool
	feedbackInput string
	askInput      string
	resumeItems   []session.Summary
	resumeFilter  string
	resumeIdx     int
}

func newModel(ctx context.Context, opt Options, ch Channels) *model {
	ta := textarea.New()
	ta.Placeholder = "输入任务，或 / 打开菜单 (Shift+Enter / Alt+Enter 换行)"
	ta.ShowLineNumbers = false
	ta.DynamicHeight = true
	ta.MinHeight = 1
	ta.MaxHeight = 5
	ta.EndOfBufferCharacter = ' '
	ta.SetVirtualCursor(false)
	ta.SetPromptFunc(2, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return paint("❯ ", ansiBold, ansiBCyan)
		}
		return "  "
	})
	taStyles := textarea.DefaultDarkStyles()
	taStyles.Cursor = textarea.CursorStyle{
		Shape: tea.CursorBlock,
		Blink: true,
		Color: lipgloss.Color("#7EC4D4"),
	}
	taStyles.Focused.CursorLine = lipgloss.NewStyle()
	taStyles.Blurred.CursorLine = lipgloss.NewStyle()
	taStyles.Focused.Placeholder = lipgloss.NewStyle().Foreground(lipgloss.Color("242"))
	ta.SetStyles(taStyles)
	ta.KeyMap.InsertNewline = key.NewBinding(
		key.WithKeys("shift+enter", "alt+enter", "ctrl+j"),
		key.WithHelp("shift+enter", "newline"),
	)
	ta.SetWidth(96)
	ta.Focus()

	sp := spinner.New(
		spinner.WithSpinner(spinner.MiniDot),
		spinner.WithStyle(lipgloss.NewStyle().Foreground(lipgloss.Color("14"))),
	)

	if ch.done == nil {
		ch.done = make(chan turnDoneMsg, 4)
	}
	m := &model{
		ctx:        ctx,
		opt:        opt,
		ch:         ch,
		model:      opt.Model,
		provider:   opt.Provider,
		workdir:    opt.Workdir,
		gitBranch:  detectGitBranch(opt.Workdir),
		mode:       security.ModeAsk,
		width:      100,
		height:     30,
		ta:         ta,
		sp:         sp,
		historyIdx: -1,
	}
	if opt.Policy != nil {
		m.mode = opt.Policy.Mode()
	} else if opt.Tools != nil {
		m.mode = opt.Tools.Mode()
	}
	if opt.Skills != nil {
		m.skillsCount = len(opt.Skills.List())
	}
	if opt.MCP != nil {
		m.mcpCount = len(opt.MCP.Servers())
	}
	if opt.Tools != nil {
		if todos := opt.Tools.Todos(); hasActiveTodos(todos) {
			m.todos = todos
		}
	}
	if opt.Agent != nil {
		m.maxSteps = opt.Agent.MaxSteps()
		m.ctxStats = opt.Agent.ContextStats()
		if sess := opt.Agent.Session(); sess != nil {
			m.loadSessionMeta(sess)
			m.replayTranscript(sess)
		}
	}
	return m
}

// Run starts the full-screen Bubble Tea v2 TUI event loop.
func Run(ctx context.Context, opt Options, ch Channels) error {
	m := newModel(ctx, opt, ch)
	p := tea.NewProgram(m, tea.WithContext(ctx))
	_, err := p.Run()
	if m.cancelTurn != nil {
		m.cancelTurn()
	}
	if m.pendingAppr != nil && m.pendingAppr.Reply != nil {
		select {
		case m.pendingAppr.Reply <- tools.ApprovalDecision{Allow: false}:
		default:
		}
		m.pendingAppr = nil
	}
	if m.pendingAskCb != nil {
		select {
		case m.pendingAskCb <- "":
		default:
		}
		m.pendingAskCb = nil
	}
	if opt.Agent != nil && opt.Agent.PendingAsk() != nil {
		_ = opt.Agent.CancelPendingAsk()
	}
	if ctx.Err() != nil && err == tea.ErrProgramKilled {
		return nil
	}
	return err
}

func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{
		textarea.Blink,
		listenEventsCmd(m.ch.Events, m.ch.done),
		listenApprovalsCmd(m.ch.Approvals),
		listenAsksCmd(m.ch.Asks),
	}
	if p := strings.TrimSpace(m.opt.InitialPrompt); p != "" {
		m.pushHistory(p)
		cmds = append(cmds, m.beginTurn(p)...)
	}
	return tea.Batch(cmds...)
}

func listenEventsCmd(ch <-chan agent.Event, doneCh <-chan turnDoneMsg) tea.Cmd {
	if ch == nil && doneCh == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case ev, ok := <-ch:
			if !ok {
				ch = nil
				if doneCh == nil {
					return nil
				}
				done, dok := <-doneCh
				if !dok {
					return nil
				}
				return done
			}
			batch := make([]agent.Event, 1, 33)
			batch[0] = ev
			for i := 0; i < 32; i++ {
				select {
				case next, ok := <-ch:
					if !ok {
						return eventBatchMsg(batch)
					}
					batch = append(batch, next)
				default:
					return eventBatchMsg(batch)
				}
			}
			return eventBatchMsg(batch)
		case done, ok := <-doneCh:
			if !ok {
				return nil
			}
			for ch != nil {
				select {
				case ev, ok := <-ch:
					if !ok {
						ch = nil
					} else {
						done.trailing = append(done.trailing, ev)
					}
				default:
					return done
				}
			}
			return done
		}
	}
}

func listenApprovalsCmd(ch <-chan ApprovalPrompt) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		req, ok := <-ch
		if !ok {
			return nil
		}
		return approvalMsg(req)
	}
}

func listenAsksCmd(ch <-chan AskPrompt) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		req, ok := <-ch
		if !ok {
			return nil
		}
		return askMsg(req)
	}
}

func pulseTickCmd() tea.Cmd {
	return tea.Tick(150*time.Millisecond, func(t time.Time) tea.Msg {
		return pulseTickMsg(t)
	})
}

func syncTermSizeCmd(curW, curH int) tea.Cmd {
	fd := os.Stdout.Fd()
	if !term.IsTerminal(fd) {
		return nil
	}
	w, h, err := term.GetSize(fd)
	if err != nil || w <= 0 || h <= 0 {
		return nil
	}
	if w != curW || h != curH {
		return tea.RequestWindowSize
	}
	return nil
}

func (m *model) beginTurn(prompt string) []tea.Cmd {
	m.running = true
	m.canceling = false
	m.scrollOffset = 0
	m.currentStep = 1
	m.activeTool = ""
	m.activeToolTarget = ""
	m.subagentStatus = ""
	m.streamThinking = ""
	m.streamText = ""
	m.streamStatus = ""
	m.startedAt = time.Now()
	m.notice = ""
	if len(m.todos) > 0 && !hasActiveTodos(m.todos) {
		m.todos = nil
	}
	m.addTranscript(paint("❯ ", ansiBold, ansiBCyan)+paint(prompt, ansiBWhite), "")
	tctx, cancel := context.WithCancel(m.ctx)
	m.cancelTurn = cancel
	ag := m.opt.Agent
	doneCh := m.ch.done
	go func() {
		res, err := ag.RunTurn(tctx, prompt)
		doneCh <- turnDoneMsg{res: res, err: err}
	}()
	return []tea.Cmd{
		m.sp.Tick,
		pulseTickCmd(),
	}
}

func (m *model) beginResumeAsk(answer string) []tea.Cmd {
	m.running = true
	m.canceling = false
	m.currentStep = 1
	m.activeTool = ""
	m.activeToolTarget = ""
	m.subagentStatus = ""
	m.streamThinking = ""
	m.streamText = ""
	m.streamStatus = ""
	m.startedAt = time.Now()
	m.notice = ""
	tctx, cancel := context.WithCancel(m.ctx)
	m.cancelTurn = cancel
	ag := m.opt.Agent
	doneCh := m.ch.done
	go func() {
		res, err := ag.ResumeAsk(tctx, answer)
		doneCh <- turnDoneMsg{res: res, err: err}
	}()
	return []tea.Cmd{
		m.sp.Tick,
		pulseTickCmd(),
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.updateInner(msg)
	return next, m.flushPrintCmd(cmd)
}

func (m *model) updateInner(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		resized := msg.Width != m.width || msg.Height != m.height
		m.width = msg.Width
		m.height = msg.Height
		w := m.frameWidth()
		m.ta.SetWidth(max(4, w-2))
		m.renderEpoch++
		if !m.bannerPrinted {
			m.bannerPrinted = true
		} else if resized {
			m.redrawScreen()
		}
		return m, nil

	case eventBatchMsg:
		for _, ev := range msg {
			m.ingestEvent(ev)
		}
		return m, listenEventsCmd(m.ch.Events, m.ch.done)

	case approvalMsg:
		m.drainPendingEvents()
		r := ApprovalPrompt(msg)
		m.pendingAppr = &r
		m.feedbackInput = ""
		m.overlay = overlayApprove
		m.addProgress(paint("  ? awaiting approval: "+r.Req.Tool+" on "+r.Req.Target, ansiBYellow))
		return m, listenApprovalsCmd(m.ch.Approvals)

	case askMsg:
		m.drainPendingEvents()
		m.openAskPrompt(agent.PendingAsk{Request: msg.Req}, msg.Reply)
		m.addProgress(paint("  ? awaiting input: "+msg.Req.Question, ansiBCyan))
		return m, listenAsksCmd(m.ch.Asks)

	case spinner.TickMsg:
		if !m.running {
			return m, nil
		}
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		return m, cmd

	case pulseTickMsg:
		if !m.running {
			return m, nil
		}
		m.pulseIdx++
		cmds := []tea.Cmd{pulseTickCmd()}
		if time.Since(m.lastTermCheck) >= 500*time.Millisecond {
			m.lastTermCheck = time.Now()
			if syncCmd := syncTermSizeCmd(m.width, m.height); syncCmd != nil {
				cmds = append(cmds, syncCmd)
			}
		}
		return m, tea.Batch(cmds...)

	case turnDoneMsg:
		// Process any events serialized ahead of turnDoneMsg plus any still in ch.Events.
		for _, ev := range msg.trailing {
			m.ingestEvent(ev)
		}
		m.drainPendingEvents()
		if m.cancelTurn != nil {
			m.cancelTurn()
			m.cancelTurn = nil
		}
		wasCanceling := m.canceling
		m.running = false
		m.canceling = false
		m.currentStep = 0
		m.activeTool = ""
		m.activeToolTarget = ""
		m.streamThinking = ""
		m.streamText = ""
		m.streamStatus = ""
		if m.overlay == overlayApprove || m.overlay == overlayApproveFeedback {
			m.pendingAppr = nil
			m.feedbackInput = ""
			m.overlay = overlayNone
		} else if m.overlay == overlayAskUser && msg.res.StopReason != agent.StopWaitingInput {
			m.clearAskPrompt()
		}
		m.gitBranch = detectGitBranch(m.opt.Workdir)
		if m.opt.Agent != nil {
			m.totalUsage = m.opt.Agent.Usage()
			if sess := m.opt.Agent.Session(); sess != nil {
				m.loadSessionMeta(sess)
			}
		}
		if msg.res.Context.Budget > 0 {
			m.ctxStats = msg.res.Context
		}
		switch {
		case msg.err != nil:
			m.addTranscript(paint("✗ "+msg.err.Error(), ansiBRed), "")
		case msg.res.StopReason == agent.StopWaitingInput && msg.res.PendingAsk != nil:
			m.openAskPrompt(*msg.res.PendingAsk, nil)
			m.addProgress(paint("  ⏸ waiting for user input: "+msg.res.PendingAsk.Request.Question, ansiBCyan))
		case msg.res.StopReason == agent.StopMaxSteps:
			m.addProgress(
				paint(fmt.Sprintf("  ⚠ 已达到单轮步数上限 (%d steps)，已输出阶段性总结；可输入「继续」接着执行，或用 /maxsteps 0 设为不限", msg.res.Steps), ansiBYellow),
				paint(fmt.Sprintf("  · %s · %d step(s) · %s/%s tok",
					fmtDuration(msg.res.Duration), msg.res.Steps,
					fmtTokens(msg.res.Usage.InputTokens), fmtTokens(msg.res.Usage.OutputTokens)), ansiDim),
				"",
			)
			m.setNotice(fmt.Sprintf("stopped at max_steps (%d) — type 继续 or /maxsteps 0", msg.res.Steps), true)
		case msg.res.StopReason == agent.StopTokenBudget:
			m.addProgress(
				paint(fmt.Sprintf("  ⚠ 已达到单轮 Token 预算上限 (%d steps)，已输出阶段性总结", msg.res.Steps), ansiBYellow),
				paint(fmt.Sprintf("  · %s · %d step(s) · %s/%s tok",
					fmtDuration(msg.res.Duration), msg.res.Steps,
					fmtTokens(msg.res.Usage.InputTokens), fmtTokens(msg.res.Usage.OutputTokens)), ansiDim),
				"",
			)
			m.setNotice("stopped at max_turn_tokens budget", true)
		case msg.res.StopReason == agent.StopLoopDetected:
			m.addProgress(
				paint(fmt.Sprintf("  ⚠ 检测到连续重复工具调用循环（step %d），已自动安全中止并生成汇总", msg.res.Steps), ansiBYellow),
				paint(fmt.Sprintf("  · %s · %d step(s) · %s/%s tok",
					fmtDuration(msg.res.Duration), msg.res.Steps,
					fmtTokens(msg.res.Usage.InputTokens), fmtTokens(msg.res.Usage.OutputTokens)), ansiDim),
				"",
			)
			m.setNotice("stopped safely on repeated tool-call loop", true)
		default:
			m.addProgress(paint(fmt.Sprintf("  · %s · %d step(s) · %s/%s tok",
				fmtDuration(msg.res.Duration), msg.res.Steps,
				fmtTokens(msg.res.Usage.InputTokens), fmtTokens(msg.res.Usage.OutputTokens)), ansiDim), "")
		}
		if m.overlay == overlayNone {
			if len(m.queuedInputs) > 0 && !wasCanceling && msg.err == nil && msg.res.StopReason != agent.StopWaitingInput {
				nextPrompt := m.queuedInputs[0]
				m.queuedInputs = m.queuedInputs[1:]
				m.pushHistory(nextPrompt)
				cmds := append([]tea.Cmd{listenEventsCmd(m.ch.Events, m.ch.done), textarea.Blink}, m.beginTurn(nextPrompt)...)
				return m, tea.Batch(cmds...)
			}
			return m, tea.Batch(listenEventsCmd(m.ch.Events, m.ch.done), textarea.Blink)
		}
		return m, listenEventsCmd(m.ch.Events, m.ch.done)

	case tea.MouseWheelMsg:
		if m.overlay == overlayResume {
			filtered := m.filteredResumeItems()
			switch msg.Mouse().Button {
			case tea.MouseWheelUp:
				if m.resumeIdx > 0 {
					m.resumeIdx--
				}
			case tea.MouseWheelDown:
				if m.resumeIdx < len(filtered)-1 {
					m.resumeIdx++
				}
			}
			return m, nil
		}
		if m.overlay == overlayNone {
			switch msg.Mouse().Button {
			case tea.MouseWheelUp:
				m.scrollViewportBy(3)
			case tea.MouseWheelDown:
				m.scrollViewportBy(-3)
			}
		}
		return m, nil

	case tea.PasteMsg:
		switch m.overlay {
		case overlayApproveFeedback:
			m.feedbackInput += strings.ReplaceAll(strings.ReplaceAll(msg.Content, "\r\n", " "), "\n", " ")
			return m, nil
		case overlayAskUser:
			m.askInput += strings.ReplaceAll(strings.ReplaceAll(msg.Content, "\r\n", " "), "\n", " ")
			return m, nil
		case overlayResume:
			m.resumeFilter += strings.ReplaceAll(strings.ReplaceAll(msg.Content, "\r\n", " "), "\n", " ")
			m.resumeIdx = 0
			return m, nil
		}
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		m.slashIdx = 0
		m.slashDismissed = false
		return m, cmd

	case tea.KeyPressMsg:
		return m.handleKeyPress(msg)
	}

	if strings.HasSuffix(fmt.Sprintf("%T", msg), "printLineMessage") {
		m.renderEpoch++
	}
	if m.overlay == overlayNone {
		var cmd tea.Cmd
		m.ta, cmd = m.ta.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *model) handleKeyPress(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	ks := msg.String()

	// Ctrl+L redraws the screen while keeping the fixed header, bottom panel
	// and all transcript content produced so far.
	if ks == "ctrl+l" {
		m.redrawScreen()
		return m, nil
	}

	switch m.overlay {
	case overlayApprove:
		switch ks {
		case "y", "Y", "enter":
			m.resolveApproval(tools.ApprovalDecision{Allow: true})
		case "a", "A":
			m.resolveApproval(tools.ApprovalDecision{Allow: true, AllowSession: true})
		case "o", "O":
			if m.opt.Policy != nil {
				_ = m.opt.Policy.SetMode(security.ModeAuto)
			}
			m.mode = security.ModeAuto
			m.resolveApproval(tools.ApprovalDecision{Allow: true, SetMode: security.ModeAuto})
		case "n", "N", "esc", "ctrl+c":
			m.resolveApproval(tools.ApprovalDecision{Allow: false})
		case "f", "F":
			m.overlay = overlayApproveFeedback
			m.feedbackInput = ""
		case "shift+tab":
			m.applyMode(m.mode.Next())
		}
		if m.overlay == overlayNone && !m.running {
			return m, textarea.Blink
		}
		return m, nil

	case overlayApproveFeedback:
		switch ks {
		case "enter":
			m.resolveApproval(tools.ApprovalDecision{Allow: false, Feedback: m.feedbackInput})
			if !m.running {
				return m, textarea.Blink
			}
		case "esc":
			m.overlay = overlayApprove
		case "ctrl+c":
			m.resolveApproval(tools.ApprovalDecision{Allow: false})
			if !m.running {
				return m, textarea.Blink
			}
		case "backspace":
			m.feedbackInput = popRune(m.feedbackInput)
		case "ctrl+u":
			m.feedbackInput = ""
		default:
			if txt := msg.Key().Text; txt != "" {
				m.feedbackInput += txt
			}
		}
		return m, nil

	case overlayAskUser:
		ans, canceled := m.handleAskKey(msg)
		switch {
		case canceled:
			cb := m.pendingAskCb
			m.clearAskPrompt()
			if cb != nil {
				cb <- ""
			} else if m.opt.Agent != nil {
				_ = m.opt.Agent.CancelPendingAsk()
			}
			m.addProgress(paint("  ✗ clarification interrupted by user", ansiBRed))
			m.setNotice("clarification interrupted", false)
			if !m.running {
				return m, textarea.Blink
			}
		case ans != "":
			cb := m.pendingAskCb
			m.clearAskPrompt()
			m.addProgress(paint("  ↳ user: "+ans, ansiGreen))
			if cb != nil {
				cb <- ans
			} else {
				return m, tea.Batch(m.beginResumeAsk(ans)...)
			}
		}
		return m, nil

	case overlayResume:
		filtered := m.filteredResumeItems()
		if m.resumeIdx >= len(filtered) {
			m.resumeIdx = max(0, len(filtered)-1)
		}
		switch ks {
		case "up":
			if m.resumeIdx > 0 {
				m.resumeIdx--
			}
		case "down":
			if m.resumeIdx < len(filtered)-1 {
				m.resumeIdx++
			}
		case "backspace":
			m.resumeFilter = popRune(m.resumeFilter)
			m.resumeIdx = 0
		case "ctrl+u":
			m.resumeFilter = ""
			m.resumeIdx = 0
		case "enter":
			if m.resumeIdx >= 0 && m.resumeIdx < len(filtered) && m.opt.Store != nil && m.opt.Agent != nil {
				chosen := filtered[m.resumeIdx]
				sess, err := m.opt.Store.Open(chosen.ID)
				if err != nil {
					m.setNotice("open session failed: "+err.Error(), true)
				} else {
					m.opt.Agent.SetSession(sess)
					m.loadSessionMeta(sess)
					m.ctxStats = m.opt.Agent.ContextStats()
					m.totalUsage = m.opt.Agent.Usage()
					m.outTPS = 0
					m.queuedInputs = nil
					m.replayTranscript(sess)
					m.resetTranscriptView()
					m.setNotice("resumed: "+sess.Title, false)
				}
			}
			m.resumeFilter = ""
			m.overlay = overlayNone
		case "esc":
			if m.resumeFilter != "" {
				m.resumeFilter = ""
				m.resumeIdx = 0
			} else {
				m.overlay = overlayNone
			}
		case "ctrl+c":
			m.resumeFilter = ""
			m.overlay = overlayNone
		default:
			if txt := msg.Key().Text; txt != "" {
				m.resumeFilter += txt
				m.resumeIdx = 0
			}
		}
		if m.overlay == overlayNone && !m.running {
			return m, textarea.Blink
		}
		return m, nil
	}

	// Normal interactive mode.
	switch ks {
	case "shift+tab":
		m.applyMode(m.mode.Next())
		return m, nil
	case "pgup":
		m.scrollViewportBy(max(1, m.viewportHeight()-1))
		return m, nil
	case "pgdown":
		m.scrollViewportBy(-max(1, m.viewportHeight()-1))
		return m, nil
	case "ctrl+t":
		m.toggleThinking()
		return m, nil
	case "ctrl+y":
		m.copyReply("")
		return m, nil
	case "ctrl+c":
		if m.running {
			if !m.canceling {
				m.canceling = true
				if m.cancelTurn != nil {
					m.cancelTurn()
				}
				m.setNotice("canceling turn... (Ctrl+C again to exit)", true)
				return m, nil
			}
			if m.cancelTurn != nil {
				m.cancelTurn()
			}
			return m, tea.Quit
		}
		if m.ta.Value() != "" {
			m.setInput("")
			m.historyIdx = -1
			m.slashIdx = 0
			m.slashDismissed = false
			return m, nil
		}
		return m, tea.Quit
	case "ctrl+d":
		if !m.running && m.ta.Value() == "" {
			return m, tea.Quit
		}
		return m, nil
	case "esc":
		if m.activeSubmenuKind() != "" && len(m.activeSlashMenu()) > 0 {
			m.backToPrimaryMenu()
			return m, nil
		}
		if len(m.activeSlashMenu()) > 0 {
			m.slashDismissed = true
			return m, nil
		}
		if strings.TrimSpace(m.ta.Value()) == "" && len(m.queuedInputs) > 0 {
			last := m.queuedInputs[len(m.queuedInputs)-1]
			m.queuedInputs = m.queuedInputs[:len(m.queuedInputs)-1]
			m.setInput(last)
			m.setNotice("popped queued message back to input", false)
			return m, nil
		}
	case "left":
		if m.activeSubmenuKind() != "" && len(m.activeSlashMenu()) > 0 {
			m.backToPrimaryMenu()
			return m, nil
		}
	case "right":
		if opts := m.activeSlashMenu(); len(opts) > 0 && opts[m.slashIdx].submenu != "" {
			m.enterSubmenu(opts[m.slashIdx].submenu)
			return m, nil
		}
	case "tab":
		if opts := m.activeSlashMenu(); len(opts) > 0 {
			chosen := opts[m.slashIdx]
			if chosen.submenu != "" {
				m.enterSubmenu(chosen.submenu)
				return m, nil
			}
			ins := chosen.insert
			if ins == "" {
				ins = chosen.cmd
			}
			m.setInput(ins)
			m.slashIdx = 0
			m.slashDismissed = false
			return m, nil
		}
	case "up":
		if opts := m.activeSlashMenu(); len(opts) > 0 {
			m.slashIdx = (m.slashIdx - 1 + len(opts)) % len(opts)
			return m, nil
		}
		if m.ta.LineCount() <= 1 && (m.ta.Value() == "" || m.historyIdx >= 0) && len(m.history) > 0 {
			if m.historyIdx < 0 {
				m.historyIdx = len(m.history) - 1
			} else if m.historyIdx > 0 {
				m.historyIdx--
			}
			m.setInput(m.history[m.historyIdx])
			return m, nil
		}
	case "down":
		if opts := m.activeSlashMenu(); len(opts) > 0 {
			m.slashIdx = (m.slashIdx + 1) % len(opts)
			return m, nil
		}
		if m.ta.LineCount() <= 1 && m.historyIdx >= 0 {
			m.historyIdx++
			if m.historyIdx >= len(m.history) {
				m.historyIdx = -1
				m.setInput("")
			} else {
				m.setInput(m.history[m.historyIdx])
			}
			return m, nil
		}
	case "enter":
		if opts := m.activeSlashMenu(); len(opts) > 0 {
			chosen := opts[m.slashIdx]
			if chosen.submenu != "" {
				m.enterSubmenu(chosen.submenu)
				return m, nil
			}
			if chosen.needsArg {
				ins := chosen.insert
				if ins == "" {
					ins = chosen.cmd + " "
				}
				m.setInput(ins)
				m.slashIdx = 0
				m.slashDismissed = false
				return m, nil
			}
			m.setInput("")
			m.historyIdx = -1
			m.slashIdx = 0
			m.slashDismissed = false
			m.pushHistory(chosen.cmd)
			if m.handleSlash(chosen.cmd) {
				return m, tea.Quit
			}
			return m, nil
		}
		text := strings.TrimSpace(m.ta.Value())
		m.setInput("")
		m.historyIdx = -1
		m.slashIdx = 0
		m.slashDismissed = false
		if text == "" {
			return m, nil
		}
		if strings.HasPrefix(text, "/") {
			m.pushHistory(text)
			if m.handleSlash(text) {
				return m, tea.Quit
			}
			return m, nil
		}
		if m.running {
			m.queuedInputs = append(m.queuedInputs, text)
			m.setNotice(fmt.Sprintf("queued message (%d pending — Esc with empty input to edit)", len(m.queuedInputs)), false)
			return m, nil
		}
		m.pushHistory(text)
		return m, tea.Batch(m.beginTurn(text)...)
	}

	prevVal := m.ta.Value()
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	if m.ta.Value() != prevVal {
		m.slashIdx = 0
		m.slashDismissed = false
	}
	return m, cmd
}

func (m *model) frameWidth() int {
	if m.width <= 0 {
		return 80
	}
	if m.width <= 4 {
		return m.width
	}
	return m.width - 2
}

func (m *model) View() tea.View {
	if !m.bannerPrinted {
		v := tea.NewView("")
		v.AltScreen = false
		v.MouseMode = tea.MouseModeNone
		return v
	}

	w := m.frameWidth()
	H := m.height
	if H <= 0 {
		H = max(14, m.height)
	}
	// Fixed top bar: gopher logo + session info stay visible at all times.
	header := m.headerLines(w)

	var sections []string
	if m.running {
		sections = append(sections, m.renderRunningLine(w))
	}
	bottom, promptYInBottom, overlayCursor := m.renderBottom(w, max(6, H-len(header)))
	runningOffset := len(sections)
	sections = append(sections, bottom...)

	if len(sections) > H {
		drop := len(sections) - H
		sections = sections[drop:]
		runningOffset = max(0, runningOffset-drop)
		promptYInBottom = max(0, promptYInBottom-(drop-runningOffset))
		if overlayCursor != nil {
			overlayCursor.Position.Y = max(0, overlayCursor.Position.Y-drop)
		}
	}
	if avail := H - len(sections); avail < len(header) {
		if avail > 0 {
			header = header[:avail]
		} else {
			header = nil
		}
	}

	// Middle viewport: transcript fills top-down; once full, the viewport keeps
	// the latest rows and can be scrolled up through history with PgUp/PgDn or
	// the mouse wheel without losing any messages.
	avail := H - len(header) - len(sections)
	entries := m.entryLines(w)
	offset := min(max(0, m.scrollOffset), max(0, len(entries)-avail))
	end := len(entries) - offset
	start := max(0, end-avail)
	visible := entries[start:end]
	lines := make([]string, 0, H)
	lines = append(lines, header...)
	lines = append(lines, visible...)
	for len(lines) < H-len(sections) {
		lines = append(lines, "")
	}
	lines = append(lines, sections...)

	full := strings.Join(lines, "\n") + sgrEpochs[m.renderEpoch%uint64(len(sgrEpochs))]
	v := tea.NewView(full)
	v.AltScreen = false
	v.MouseMode = tea.MouseModeCellMotion

	bottomY := len(lines) - len(sections)
	if m.overlay == overlayNone {
		if cur := m.ta.Cursor(); cur != nil {
			cur.Position.Y += bottomY + runningOffset + promptYInBottom
			cur.Shape = tea.CursorBlock
			cur.Blink = true
			v.Cursor = cur
		}
	} else if overlayCursor != nil {
		overlayCursor.Position.Y += bottomY + runningOffset
		overlayCursor.Shape = tea.CursorBlock
		overlayCursor.Blink = true
		v.Cursor = overlayCursor
	}
	return v
}

func (m *model) streamWidth() int {
	w := m.frameWidth()
	if w <= 6 {
		return max(1, w)
	}
	return w - 2
}

func (m *model) renderRunningLine(width int) string {
	spin := m.sp.View()
	var statusLine string
	switch {
	case m.canceling:
		statusLine = paint(spin+" Canceling... ", ansiBYellow)
	case m.activeTool != "":
		tLabel := paint("Running ", ansiBCyan) + paint(m.activeTool, ansiBold, ansiBWhite)
		if m.activeToolTarget != "" {
			tLabel += paint("("+truncateWidth(m.activeToolTarget, 36)+")", ansiGray)
		}
		if m.subagentStatus != "" && m.activeTool == "spawn_subagent" {
			tLabel += paint(" · ["+truncateWidth(m.subagentStatus, 40)+"]", ansiBYellow)
		}
		statusLine = spin + " " + tLabel + " "
	case m.streamStatus != "":
		statusLine = spin + " " + paint("Generating ", ansiBCyan) + paint(truncateWidth(m.streamStatus, 42), ansiBold, ansiBWhite) + " "
	case m.streamText != "":
		statusLine = spin + " " + paint("Writing... ", ansiBCyan)
	case m.streamThinking != "":
		statusLine = spin + " " + paint(fmt.Sprintf("Thinking... %.1f KB ", float64(len(m.streamThinking))/1024.0), ansiBCyan)
	default:
		statusLine = spin + " " + paint("Thinking... ", ansiBCyan)
	}
	stepMeta := ""
	if m.currentStep > 0 {
		if m.maxSteps > 0 {
			stepMeta = fmt.Sprintf("step %d/%d · ", m.currentStep, m.maxSteps)
		} else {
			stepMeta = fmt.Sprintf("step %d · ", m.currentStep)
		}
	}
	maxW := width
	if width > 10 {
		maxW = width - 2
	}
	return truncateWidth(statusLine+paint("("+stepMeta+fmtDuration(time.Since(m.startedAt))+")", ansiGray), max(1, maxW))
}

func (m *model) renderEntryLines(entry streamEntry, streamW int) []string {
	blinkOn := !m.running || (m.pulseIdx/3)%2 == 0
	switch {
	case entry.thinking != "":
		return formatThinkingEntry(entry.thinking, m.thinkingOpen, streamW)
	case entry.assistant != "":
		return formatMarkdownEntry(entry.assistant, streamW)
	case entry.hasTodos:
		return formatTodoStreamEntry(entry.todos, blinkOn, streamW)
	case len(entry.lines) > 0:
		return wrapANSI(entry.lines, streamW)
	}
	return nil
}

// transcriptLines renders the welcome banner plus all committed transcript
// entries at the current terminal width (used for initial/resume replay and tests).
func (m *model) transcriptLines(width int) []string {
	streamW := max(4, width-2)
	if width <= 6 {
		streamW = max(1, width)
	}
	out := append([]string(nil), welcomeLines(m, streamW)...)
	for _, entry := range m.entries {
		out = append(out, m.renderEntryLines(entry, streamW)...)
	}
	if m.running {
		if strings.TrimSpace(m.streamThinking) != "" {
			if m.thinkingOpen {
				out = append(out, formatThinkingEntry(strings.TrimSpace(m.streamThinking), true, streamW)...)
			} else {
				out = append(out, formatLiveThinkingPreview(m.streamThinking, streamW, 4)...)
			}
		}
		if strings.TrimSpace(m.streamText) != "" {
			out = append(out, formatMarkdownEntry(strings.TrimSpace(m.streamText), streamW)...)
		}
		if m.streamStatus != "" && m.activeTool == "" {
			out = append(out, truncateWidth(paint("  ⋯ Generating ", ansiBCyan)+paint(m.streamStatus, ansiBold, ansiBWhite), streamW))
		}
	}
	return out
}

func (m *model) entryLines(width int) []string {
	streamW := max(4, width-2)
	if width <= 6 {
		streamW = max(1, width)
	}
	out := make([]string, 0, len(m.entries)*4)
	for _, entry := range m.entries {
		out = append(out, m.renderEntryLines(entry, streamW)...)
	}
	if m.running {
		if strings.TrimSpace(m.streamThinking) != "" {
			if m.thinkingOpen {
				out = append(out, formatThinkingEntry(strings.TrimSpace(m.streamThinking), true, streamW)...)
			} else {
				out = append(out, formatLiveThinkingPreview(m.streamThinking, streamW, 4)...)
			}
		}
		if strings.TrimSpace(m.streamText) != "" {
			out = append(out, formatMarkdownEntry(strings.TrimSpace(m.streamText), streamW)...)
		}
		if m.streamStatus != "" && m.activeTool == "" {
			out = append(out, truncateWidth(paint("  ⋯ Generating ", ansiBCyan)+paint(m.streamStatus, ansiBold, ansiBWhite), streamW))
		}
	}
	return out
}

// headerLines returns the fixed top bar (welcome box with gopher logo and
// session info). It falls back to a compact single line on short terminals.
func (m *model) headerLines(w int) []string {
	streamW := max(4, w-2)
	if w <= 6 {
		streamW = max(1, w)
	}
	full := welcomeLines(m, streamW)
	for len(full) > 0 && full[len(full)-1] == "" {
		full = full[:len(full)-1]
	}
	if m.height <= 0 || len(full)+8 <= m.height {
		return full
	}
	line := paint("✻ ", ansiBCyan, ansiBold) + paint("Go Code", ansiBold, ansiBWhite) +
		paint(" · "+m.model+" ("+m.provider+")", ansiGray) +
		paint(" · "+m.workdir, ansiGray)
	return []string{truncateWidth(line, w)}
}

// baseBottomLines is the idle bottom panel height (status, mode hint, two
// rules, single-line input).
const baseBottomLines = 5

// viewportHeight returns how many transcript rows fit in the middle region.
func (m *model) viewportHeight() int {
	if m.height <= 0 {
		return 0
	}
	return max(0, m.height-len(m.headerLines(m.frameWidth()))-baseBottomLines)
}

// maxScrollOffset returns how far the viewport can scroll up through history.
func (m *model) maxScrollOffset() int {
	return max(0, len(m.entryLines(m.frameWidth()))-m.viewportHeight())
}

// scrollViewportBy scrolls the middle viewport by delta lines (positive = up
// toward older history, negative = down toward latest output).
func (m *model) scrollViewportBy(delta int) {
	m.scrollOffset = max(0, min(m.maxScrollOffset(), m.scrollOffset+delta))
}

func (m *model) redrawScreen() {
	m.needClearScreen = true
	m.printQueue = nil
}

func (m *model) resetTranscriptView() {
	m.scrollOffset = 0
	m.redrawScreen()
}

func (m *model) flushPrintCmd(extra tea.Cmd) tea.Cmd {
	var printCmd tea.Cmd
	if m.needClearScreen {
		m.needClearScreen = false
		if len(m.printQueue) > 0 {
			text := strings.Join(m.printQueue, "\n")
			m.printQueue = nil
			printCmd = tea.Sequence(tea.ClearScreen, tea.Println(text))
		} else {
			printCmd = tea.ClearScreen
		}
	} else if len(m.printQueue) > 0 {
		text := strings.Join(m.printQueue, "\n")
		m.printQueue = nil
		printCmd = tea.Println(text)
	}
	switch {
	case printCmd != nil && extra != nil:
		return tea.Batch(printCmd, extra)
	case printCmd != nil:
		return printCmd
	default:
		return extra
	}
}

func (m *model) drainPendingEvents() {
	if m.ch.Events == nil {
		return
	}
	for {
		select {
		case ev, ok := <-m.ch.Events:
			if !ok {
				return
			}
			m.ingestEvent(ev)
		default:
			return
		}
	}
}

func (m *model) renderBottom(width, maxOverlayH int) (lines []string, promptY int, cur *tea.Cursor) {
	rule := paint(strings.Repeat("─", width), ansiGray)
	switch m.overlay {
	case overlayApprove, overlayApproveFeedback:
		if m.pendingAppr == nil {
			return nil, 0, nil
		}
		req := m.pendingAppr.Req
		header := paint(" APPROVAL REQUIRED ", ansiBold, ansiBlack, ansiBgYel) + " " + paint(req.Tool+" → "+req.Target, ansiBold, ansiBWhite) + paint(" ("+req.Reason+")", ansiGray)
		lines = []string{
			paint(strings.Repeat("─", width), ansiBYellow),
			truncateWidth(header, width),
		}
		if req.Command != "" {
			lines = append(lines, truncateWidth("  $ "+paint(req.Command, ansiBYellow), width))
		}
		if req.Diff != "" {
			diffLines := colorDiff(req.Diff)
			capH := max(3, min(12, maxOverlayH-5))
			if len(diffLines) > capH {
				diffLines = append(diffLines[:capH], paint(fmt.Sprintf("  ... (+%d diff lines)", len(diffLines)-capH), ansiGray))
			}
			for _, dl := range diffLines {
				lines = append(lines, truncateWidth(dl, width))
			}
		}
		if m.overlay == overlayApproveFeedback {
			prefix := "Feedback to model › "
			shown := tailWidth(m.feedbackInput, max(4, width-displayWidth(prefix)-1))
			curY := len(lines)
			curX := min(width-1, displayWidth(prefix+shown))
			lines = append(lines, truncateWidth(paint(prefix, ansiBold, ansiBCyan)+shown, width))
			lines = append(lines, truncateWidth(paint("Enter:Deny+Send  Esc:Back", ansiDim), width))
			return lines, 0, tea.NewCursor(curX, curY)
		}
		lines = append(lines, truncateWidth(paint("[y] Allow  [a] Session  [o] Auto mode  [n] Deny  [f] Feedback  [Shift+Tab] Mode", ansiBold, ansiBCyan), width))
		return lines, 0, nil

	case overlayAskUser:
		return m.renderAskOverlay(width)

	case overlayResume:
		filtered := m.filteredResumeItems()
		header := truncateWidth(paint(" RESUME SESSION ", ansiBold, ansiBlack, ansiBgCyan)+paint("  ↑/↓:Select  Enter:Open  Esc:Cancel", ansiGray), width)
		filterLine := paint("  Filter: ", ansiBold, ansiBCyan)
		if m.resumeFilter != "" {
			filterLine += paint(m.resumeFilter, ansiBWhite)
		} else {
			filterLine += paint("键入标题或 ID 过滤...", ansiDim, ansiGray)
		}
		lines = []string{
			paint(strings.Repeat("─", width), ansiBCyan),
			header,
			truncateWidth(filterLine, width),
		}
		if len(filtered) == 0 {
			lines = append(lines, truncateWidth(paint("  (no matching sessions)", ansiGray), width))
			return lines, 0, nil
		}
		capH := max(3, min(10, maxOverlayH-3))
		idx := min(max(0, m.resumeIdx), len(filtered)-1)
		start := max(0, idx-capH/2)
		if start+capH > len(filtered) {
			start = max(0, len(filtered)-capH)
		}
		end := min(len(filtered), start+capH)
		titleW := min(26, max(10, width-34))
		for i := start; i < end; i++ {
			it := filtered[i]
			shortID := it.ID
			if len(shortID) > 8 {
				shortID = shortID[:8]
			}
			rowBody := fmt.Sprintf("%s  %3d msgs  %-9s  %s",
				padRight(it.Title, titleW), it.Messages, fmtRelativeTime(it.UpdatedAt), paint(shortID, ansiGray))
			var row string
			if i == idx {
				row = paint("> ", ansiBold, ansiBCyan) + paint(rowBody, ansiBold, ansiBWhite)
			} else {
				row = "  " + rowBody
			}
			lines = append(lines, truncateWidth(row, width))
		}
		return lines, 0, nil
	}

	blinkOn := !m.running || (m.pulseIdx/3)%2 == 0
	baseLines := 5 // status + mode hint + two rules + one input row
	if m.running {
		baseLines++
	}
	queuedShown := min(len(m.queuedInputs), 2)
	if drawerLines := maxOverlayH - baseLines - queuedShown; drawerLines >= 3 {
		if todoLines := renderTodoDrawer(m.todos, m.tasksHidden, blinkOn, width, drawerLines); len(todoLines) > 0 {
			lines = append(lines, todoLines...)
		}
	}
	if queuedShown > 0 {
		for i := 0; i < queuedShown; i++ {
			q := m.queuedInputs[i]
			prefix := "  ↳ Queued: "
			if i > 0 {
				prefix = fmt.Sprintf("  ↳ Queued #%d: ", i+1)
			}
			lines = append(lines, truncateWidth(paint(prefix, ansiBold, ansiBCyan)+paint(oneLinePreview(q), ansiBWhite), width))
		}
	}

	// Input bar is always anchored at the very bottom: status, hints and
	// slash autocomplete render above it, like Claude Code.
	if menuLines := m.renderSlashMenuLines(width, maxOverlayH); len(menuLines) > 0 {
		lines = append(lines, menuLines...)
	} else {
		lines = append(lines, m.renderStatusLine(width), m.renderModeHintLine(width))
	}

	lines = append(lines, rule)
	promptY = len(lines)
	taView := strings.Split(m.ta.View(), "\n")
	for _, tl := range taView {
		lines = append(lines, truncateWidth(tl, width))
	}
	lines = append(lines, rule)
	return lines, promptY, nil
}

// renderSlashMenuLines renders slash autocomplete above the input bar.
func (m *model) renderSlashMenuLines(width, maxOverlayH int) []string {
	menuOpts := m.activeSlashMenu()
	if len(menuOpts) == 0 {
		return nil
	}
	var lines []string
	subKind := m.activeSubmenuKind()
	if subKind == "mode" {
		lines = append(lines, truncateWidth(paint("  权限模式 ", ansiBold, ansiBWhite)+paint("/mode ›", ansiBCyan), width))
		capH := max(1, min(8, maxOverlayH-5))
		start := max(0, m.slashIdx-capH/2)
		if start+capH > len(menuOpts) {
			start = max(0, len(menuOpts)-capH)
		}
		end := min(len(menuOpts), start+capH)
		for i := start; i < end; i++ {
			it := menuOpts[i]
			badge := padRight(modeBadge(it.mode), 11)
			if i == m.slashIdx {
				lines = append(lines, truncateWidth(paint("❯ ", ansiBold, ansiBCyan)+badge+paint(it.desc, ansiBWhite), width))
			} else {
				lines = append(lines, truncateWidth("  "+badge+paint(it.desc, ansiGray), width))
			}
		}
		hint := fmt.Sprintf("  ↑/↓:选择  Enter:切换  ←/Esc:返回上级  (%d/%d)", m.slashIdx+1, len(menuOpts))
		lines = append(lines, truncateWidth(paint(hint, ansiDim), width))
		return lines
	}

	if subKind == "session" {
		lines = append(lines, truncateWidth(paint("  会话管理 ", ansiBold, ansiBWhite)+paint("/session ›", ansiBCyan), width))
	}
	capH := max(1, min(8, maxOverlayH-4))
	if subKind == "session" {
		capH = max(1, min(8, maxOverlayH-5))
	}
	start := max(0, m.slashIdx-capH/2)
	if start+capH > len(menuOpts) {
		start = max(0, len(menuOpts)-capH)
	}
	end := min(len(menuOpts), start+capH)
	colW := 14
	for _, it := range menuOpts {
		label := it.cmd
		if it.args != "" {
			label += " " + it.args
		}
		if it.submenu != "" {
			label += " ›"
		}
		if w := displayWidth(label); w+2 > colW && w+2 <= 24 {
			colW = w + 2
		}
	}
	for i := start; i < end; i++ {
		it := menuOpts[i]
		label := it.cmd
		if it.args != "" {
			label += " " + it.args
		}
		if it.submenu != "" {
			label += " ›"
		}
		if i == m.slashIdx {
			lines = append(lines, truncateWidth(paint("❯ ", ansiBold, ansiBCyan)+paint(padRight(label, colW), ansiBold, ansiBCyan)+paint(it.desc, ansiBWhite), width))
		} else {
			lines = append(lines, truncateWidth("  "+paint(padRight(label, colW), ansiBWhite)+paint(it.desc, ansiGray), width))
		}
	}
	var hint string
	if subKind == "session" {
		hint = fmt.Sprintf("  ↑/↓:选择  Enter:执行  ←/Esc:返回上级  (%d/%d)", m.slashIdx+1, len(menuOpts))
	} else {
		hint = fmt.Sprintf("  ↑/↓:选择  Enter/→:进入或执行  Tab:补全  Esc:关闭  (%d/%d)", m.slashIdx+1, len(menuOpts))
	}
	lines = append(lines, truncateWidth(paint(hint, ansiDim), width))
	return lines
}

func (m *model) renderAskOverlay(width int) (lines []string, promptY int, cur *tea.Cursor) {
	if m.pendingAsk == nil {
		return nil, 0, nil
	}
	req := m.pendingAsk.Request
	badge := paint(" ASK USER ", ansiBold, ansiBlack, ansiBgCyan)
	if req.MultiSelect {
		badge = paint(" ASK USER (多选) ", ansiBold, ansiBlack, ansiBgCyan)
	}
	lines = []string{paint(strings.Repeat("─", width), ansiBCyan)}
	cleanQ := sanitizeTerminalText(strings.ReplaceAll(req.Question, "\t", "    "))
	lines = append(lines, wrapANSI([]string{badge + " " + paint(cleanQ, ansiBold, ansiBWhite)}, width)...)
	if ctxText := strings.TrimSpace(sanitizeTerminalText(strings.ReplaceAll(req.Context, "\t", "    "))); ctxText != "" {
		lines = append(lines, wrapANSI([]string{paint("  "+ctxText, ansiGray)}, width)...)
	}

	nOpts := len(req.Options)
	if nOpts > 0 {
		recIdx := tools.RecommendedOptionIndex(req)
		for i, opt := range req.Options {
			cursor := "  "
			if i == m.askCursor {
				cursor = paint("❯ ", ansiBold, ansiBCyan)
			}
			check := ""
			if req.MultiSelect {
				if i < len(m.askSelected) && m.askSelected[i] {
					check = paint("[✓] ", ansiBGreen)
				} else {
					check = paint("[ ] ", ansiGray)
				}
			}
			num := fmt.Sprintf("%d. ", i+1)
			label := opt
			if i == recIdx {
				if tools.HasRecommendedTag(opt) {
					label = paint("★ ", ansiBold, ansiBGreen) + opt
				} else {
					label = opt + " " + paint("[推荐]", ansiBold, ansiBGreen)
				}
			}
			var row string
			if i == m.askCursor {
				row = cursor + check + paint(num, ansiBold, ansiBCyan) + paint(label, ansiBold, ansiBWhite)
			} else {
				row = cursor + check + paint(num, ansiGray) + label
			}
			lines = append(lines, wrapANSI([]string{row}, width)...)
		}

		otherIdx := nOpts
		cursor := "  "
		if m.askCursor == otherIdx {
			cursor = paint("❯ ", ansiBold, ansiBCyan)
		}
		check := ""
		checkPlain := ""
		if req.MultiSelect {
			if strings.TrimSpace(m.askInput) != "" {
				check = paint("[✓] ", ansiBGreen)
			} else {
				check = paint("[ ] ", ansiGray)
			}
			checkPlain = "[ ] "
		}
		num := fmt.Sprintf("%d. ", otherIdx+1)
		otherLabel := "其他（自定义输入）: "
		plainPrefix := "  " + checkPlain + num + otherLabel
		shown := tailWidth(m.askInput, max(4, width-displayWidth(plainPrefix)-1))
		inputY := len(lines)
		if m.askCursor == otherIdx || m.askInput != "" {
			lines = append(lines, truncateWidth(cursor+check+paint(num, ansiBold, ansiBCyan)+paint(otherLabel+shown, ansiBWhite), width))
			if m.askCursor == otherIdx {
				cur = tea.NewCursor(min(width-1, displayWidth(plainPrefix+shown)), inputY)
			}
		} else {
			lines = append(lines, truncateWidth(cursor+check+paint(num+"其他（自定义输入，直接键入即可）", ansiGray), width))
		}
	} else {
		prefix := "Answer › "
		shown := tailWidth(m.askInput, max(4, width-displayWidth(prefix)-1))
		inputY := len(lines)
		lines = append(lines, truncateWidth(paint(prefix, ansiBold, ansiBCyan)+shown, width))
		cur = tea.NewCursor(min(width-1, displayWidth(prefix+shown)), inputY)
	}

	if m.notice != "" {
		c := ansiGreen
		if m.noticeErr {
			c = ansiBRed
		}
		lines = append(lines, paint(truncateWidth(m.notice, width), c))
	} else {
		var hint string
		switch {
		case nOpts == 0:
			hint = "Enter:提交  Esc/Ctrl+C:中断等待"
		case req.MultiSelect:
			hint = "↑/↓:移动  Space:勾选  Enter:确认提交  Esc/Ctrl+C:中断等待"
		default:
			hint = fmt.Sprintf("↑/↓:选择  1-%d:定位  Enter:确认  Esc/Ctrl+C:中断等待", nOpts+1)
		}
		if strings.TrimSpace(req.Default) != "" {
			hint += "  [default: " + req.Default + "]"
		}
		lines = append(lines, truncateWidth(paint(hint, ansiDim), width))
	}
	return lines, 0, cur
}

func (m *model) openAskPrompt(ask agent.PendingAsk, reply chan string) {
	a := ask
	m.pendingAsk = &a
	m.pendingAskCb = reply
	m.askInput = ""
	m.askSelected = make([]bool, len(a.Request.Options))
	m.askCursor = 0
	if recIdx := tools.RecommendedOptionIndex(a.Request); recIdx >= 0 {
		m.askCursor = recIdx
	} else if def := strings.TrimSpace(a.Request.Default); def != "" {
		for i, o := range a.Request.Options {
			if strings.EqualFold(strings.TrimSpace(o), def) {
				m.askCursor = i
				break
			}
		}
	}
	m.notice = ""
	m.overlay = overlayAskUser
}

func (m *model) clearAskPrompt() {
	m.pendingAsk = nil
	m.pendingAskCb = nil
	m.askInput = ""
	m.askSelected = nil
	m.askCursor = 0
	m.notice = ""
	m.overlay = overlayNone
}

func (m *model) handleAskKey(msg tea.KeyPressMsg) (ans string, canceled bool) {
	if m.pendingAsk == nil {
		return "", true
	}
	req := m.pendingAsk.Request
	nOpts := len(req.Options)
	otherIdx := nOpts
	ks := msg.String()

	switch ks {
	case "up":
		if nOpts > 0 {
			m.askCursor = (m.askCursor - 1 + (nOpts + 1)) % (nOpts + 1)
			m.notice = ""
		}
	case "down":
		if nOpts > 0 {
			m.askCursor = (m.askCursor + 1) % (nOpts + 1)
			m.notice = ""
		}
	case "esc", "ctrl+c":
		return "", true
	case "backspace":
		m.askInput = popRune(m.askInput)
		m.notice = ""
	case "ctrl+u":
		m.askInput = ""
		m.notice = ""
	case "enter":
		switch {
		case nOpts == 0:
			ans = strings.TrimSpace(m.askInput)
			if ans == "" {
				ans = strings.TrimSpace(req.Default)
			}
		case !req.MultiSelect:
			if m.askCursor < nOpts {
				ans = req.Options[m.askCursor]
			} else {
				ans = strings.TrimSpace(m.askInput)
				if ans == "" {
					ans = strings.TrimSpace(req.Default)
				}
			}
		default:
			var chosen []string
			for i, o := range req.Options {
				if i < len(m.askSelected) && m.askSelected[i] {
					chosen = append(chosen, o)
				}
			}
			if custom := strings.TrimSpace(m.askInput); custom != "" {
				chosen = append(chosen, custom)
			}
			if len(chosen) == 0 && strings.TrimSpace(req.Default) != "" {
				ans = strings.TrimSpace(req.Default)
			} else {
				ans = strings.Join(chosen, ", ")
			}
		}
		if ans == "" {
			if req.MultiSelect && nOpts > 0 {
				m.setNotice("请用 Space 勾选至少一项，或在「其他」中输入内容（Esc 中断）", true)
			} else {
				m.setNotice("请输入回答后按 Enter 提交（Esc 中断）", true)
			}
			return "", false
		}
		return ans, false
	default:
		if ks == "space" && req.MultiSelect && nOpts > 0 && m.askCursor < nOpts {
			if m.askCursor >= 0 && m.askCursor < len(m.askSelected) {
				m.askSelected[m.askCursor] = !m.askSelected[m.askCursor]
			}
			m.notice = ""
			return "", false
		}
		if txt := msg.Key().Text; txt != "" {
			m.notice = ""
			r := []rune(txt)[0]
			switch {
			case nOpts == 0, m.askCursor == otherIdx:
				m.askInput += txt
			case r >= '1' && r <= '9':
				idx := int(r - '1')
				if idx < nOpts {
					m.askCursor = idx
					if req.MultiSelect && idx < len(m.askSelected) {
						m.askSelected[idx] = !m.askSelected[idx]
					}
				} else if idx == otherIdx {
					m.askCursor = otherIdx
				} else {
					m.askCursor = otherIdx
					m.askInput += txt
				}
			default:
				m.askCursor = otherIdx
				m.askInput += txt
			}
		}
	}
	return "", false
}

func (m *model) resolveApproval(dec tools.ApprovalDecision) {
	if m.pendingAppr == nil {
		m.overlay = overlayNone
		return
	}
	req := m.pendingAppr.Req
	m.pendingAppr.Reply <- dec
	if dec.Allow {
		label := "allowed"
		if dec.SetMode != "" {
			m.mode = dec.SetMode
			label = fmt.Sprintf("allowed (mode → %s)", dec.SetMode)
		} else if dec.AllowSession {
			label = "allowed (session)"
		}
		m.addProgress(paint("  ✓ "+label+": "+req.Tool+" "+req.Target, ansiGreen))
	} else {
		msg := "denied: " + req.Tool + " " + req.Target
		if strings.TrimSpace(dec.Feedback) != "" {
			msg += " (feedback: " + dec.Feedback + ")"
		}
		m.addProgress(paint("  ✗ "+msg, ansiBRed))
	}
	m.pendingAppr = nil
	m.feedbackInput = ""
	m.overlay = overlayNone
}

func (m *model) applyMode(mode security.Mode) {
	if m.opt.Policy != nil {
		_ = m.opt.Policy.SetMode(mode)
	} else if m.opt.Tools != nil {
		_ = m.opt.Tools.SetMode(mode)
	}
	m.mode = mode
	m.setNotice(fmt.Sprintf("mode → %s (%s)", mode, mode.Description()), mode == security.ModeYolo)
	m.addProgress(paint("  ◆ mode → ", ansiGray) + modeBadge(mode) + paint(" ("+mode.Description()+")", ansiGray))
}

func (m *model) handleSlash(raw string) bool {
	parts := strings.Fields(raw)
	name := strings.ToLower(parts[0])
	arg := strings.TrimSpace(strings.TrimPrefix(raw, parts[0]))
	switch name {
	case "/help", "/h":
		helpLines := []string{paint("Commands:", ansiBold, ansiBWhite)}
		for _, it := range slashCatalog {
			label := it.cmd
			if it.submenu != "" {
				label += " ›"
			}
			helpLines = append(helpLines, fmt.Sprintf("  %s  %s", padRight(label, 14), it.desc))
		}
		helpLines = append(helpLines,
			paint("  快捷直达: /plan /ask /auto-edit /auto /yolo /think /copy /tasks /maxsteps /resume /rename /fork /clear", ansiGray),
			paint("  菜单与视图: / 菜单 · ↑/↓ 选择 · Enter/→ 进入或执行 · ←/Esc 返回 · Shift+Tab 模式 · Ctrl+T 思考 · Ctrl+Y 复制 · Ctrl+L 重绘 · PgUp/PgDn/滚轮 历史 · Shift+拖选复制", ansiGray),
			paint("  输入编辑: ←/→ 移动 · Home/Ctrl+A 行首 · End/Ctrl+E 行尾 · Ctrl+W 删词 · Ctrl+K 删至末尾 · Shift+Enter / Alt+Enter 换行", ansiGray),
			"",
		)
		m.addTranscript(helpLines...)
	case "/session":
		m.addTranscript(
			paint("Session commands:", ansiBold, ansiBWhite),
			"  /resume           打开会话选择器并恢复历史会话",
			"  /rename <title>   重命名当前会话",
			"  /fork [title]     复制当前会话到新分支",
			"  /clear            清屏并重置当前上下文",
			"",
		)
	case "/mode":
		if arg == "" {
			m.addTranscript(paint("Permission mode:", ansiBold, ansiBWhite)+" "+modeBadge(m.mode)+" — "+m.mode.Description())
			for _, md := range security.AllModes() {
				mark := "  "
				if md == m.mode {
					mark = paint("▸ ", ansiBCyan)
				}
				m.addTranscript(fmt.Sprintf("  %s%-10s %s", mark, md, md.Description()))
			}
			m.addTranscript(paint("  Tip: press Shift+Tab anytime to cycle modes.", ansiGray), "")
			return false
		}
		parsed, err := security.ParseMode(arg)
		if err != nil {
			m.setNotice(err.Error(), true)
			return false
		}
		m.applyMode(parsed)
	case "/plan", "/readonly", "/read-only":
		m.applyMode(security.ModePlan)
	case "/ask":
		m.applyMode(security.ModeAsk)
	case "/auto-edit", "/autoedit":
		m.applyMode(security.ModeAutoEdit)
	case "/auto":
		m.applyMode(security.ModeAuto)
	case "/yolo":
		m.applyMode(security.ModeYolo)
	case "/resume":
		if m.running {
			m.setNotice("turn running — wait for completion or Ctrl+C before /resume", true)
			return false
		}
		if m.opt.Store == nil {
			m.setNotice("session store unavailable", true)
			return false
		}
		list, err := m.opt.Store.List()
		if err != nil {
			m.setNotice("list sessions failed: "+err.Error(), true)
			return false
		}
		if len(list) == 0 {
			m.setNotice("no saved sessions yet", false)
			return false
		}
		m.resumeItems = list
		m.resumeFilter = ""
		m.resumeIdx = 0
		m.overlay = overlayResume
	case "/rename":
		if m.opt.Agent == nil || m.opt.Agent.Session() == nil {
			m.setNotice("no active session", true)
			return false
		}
		if arg == "" {
			m.setNotice("usage: /rename <new title>", true)
			return false
		}
		if err := m.opt.Agent.Session().Rename(arg); err != nil {
			m.setNotice("rename failed: "+err.Error(), true)
			return false
		}
		m.title = arg
		m.setNotice("renamed session to: "+arg, false)
	case "/fork":
		if m.running {
			m.setNotice("turn running — wait for completion or Ctrl+C before /fork", true)
			return false
		}
		if m.opt.Agent == nil || m.opt.Agent.Session() == nil {
			m.setNotice("no active session", true)
			return false
		}
		forked, err := m.opt.Agent.Session().Fork(arg)
		if err != nil {
			m.setNotice("fork failed: "+err.Error(), true)
			return false
		}
		m.opt.Agent.SetSession(forked)
		m.loadSessionMeta(forked)
		m.ctxStats = m.opt.Agent.ContextStats()
		m.totalUsage = m.opt.Agent.Usage()
		m.outTPS = 0
		m.queuedInputs = nil
		m.replayTranscript(forked)
		m.resetTranscriptView()
		m.setNotice("forked to "+forked.ID+" ("+forked.Title+")", false)
	case "/compact":
		if m.running {
			m.setNotice("turn running — wait for completion or Ctrl+C before /compact", true)
			return false
		}
		if m.opt.Agent == nil {
			return false
		}
		msg, err := m.opt.Agent.Compact()
		if err != nil {
			m.setNotice("compact failed: "+err.Error(), true)
			return false
		}
		m.ctxStats = m.opt.Agent.ContextStats()
		m.setNotice("compact: "+msg, false)
	case "/status":
		if m.opt.Agent == nil {
			return false
		}
		u := m.opt.Agent.Usage()
		statusLines := []string{
			paint("Status:", ansiBold, ansiBWhite),
			fmt.Sprintf("  session:  %s (%s)", m.sessID, m.title),
			fmt.Sprintf("  mode:     %s — %s", modeBadge(m.mode), m.mode.Description()),
			fmt.Sprintf("  model:    %s (%s)", m.model, m.provider),
			fmt.Sprintf("  workdir:  %s", m.workdir),
			fmt.Sprintf("  messages: %d  usage: %s in / %s out  ctx: %d%% (%s)",
				m.opt.Agent.Messages(), fmtTokens(u.InputTokens), fmtTokens(u.OutputTokens), m.ctxStats.Percent, m.ctxStats.Source),
		}
		if m.opt.Tools != nil {
			if appr := m.opt.Tools.SessionApprovals(); len(appr) > 0 {
				statusLines = append(statusLines, "  session-approved tools: "+strings.Join(appr, ", "))
			}
		}
		statusLines = append(statusLines, "")
		m.addTranscript(statusLines...)
	case "/memory":
		docs := contextctl.LoadProjectDocs(m.workdir)
		report := contextctl.FormatMemoryReport(docs, m.workdir)
		for _, line := range strings.Split(report, "\n") {
			m.addTranscript("  " + line)
		}
		m.addTranscript("")
	case "/skills":
		if m.opt.Skills == nil {
			return false
		}
		list := m.opt.Skills.List()
		if len(list) == 0 {
			m.addTranscript(paint("  (no SKILL.md files discovered)", ansiGray), "")
			return false
		}
		m.addTranscript(paint("Skills:", ansiBold, ansiBWhite))
		for _, sk := range list {
			m.addTranscript(fmt.Sprintf("  - %s: %s", sk.Name, sk.Description))
		}
		m.addTranscript("")
	case "/mcp":
		if m.opt.MCP == nil {
			return false
		}
		servers := m.opt.MCP.Servers()
		errs := m.opt.MCP.Errors()
		if len(servers) == 0 && len(errs) == 0 {
			m.addTranscript(paint("  (no MCP servers configured in gocode.json)", ansiGray), "")
			return false
		}
		m.addTranscript(paint("MCP Servers:", ansiBold, ansiBWhite))
		for _, srv := range servers {
			m.addTranscript(paint("  ● "+srv+" (connected)", ansiGreen))
		}
		for srv, em := range errs {
			m.addTranscript(paint("  ✗ "+srv+": "+em, ansiBRed))
		}
		m.addTranscript("")
	case "/think", "/thinking":
		m.toggleThinking()
	case "/copy", "/cp":
		m.copyReply(arg)
	case "/tasks", "/todo", "/todos":
		m.toggleTasks()
	case "/maxsteps", "/steps":
		if arg == "" {
			label := "unlimited (0)"
			if m.maxSteps > 0 {
				label = fmt.Sprintf("%d", m.maxSteps)
			}
			m.setNotice("max_steps = "+label+" (usage: /maxsteps <N>, 0 = unlimited)", false)
			return false
		}
		n, err := strconv.Atoi(arg)
		if err != nil {
			m.setNotice("usage: /maxsteps <N> (0 or negative = unlimited)", true)
			return false
		}
		if n < 0 {
			n = 0
		}
		if m.opt.Agent != nil {
			m.opt.Agent.SetMaxSteps(n)
		}
		m.maxSteps = n
		if n == 0 {
			m.setNotice("max_steps → unlimited (0)", false)
		} else {
			m.setNotice(fmt.Sprintf("max_steps → %d", n), false)
		}
	case "/clear":
		if m.running {
			m.setNotice("turn running — wait for completion or Ctrl+C before /clear", true)
			return false
		}
		if m.opt.Agent != nil {
			m.opt.Agent.Reset()
			m.ctxStats = m.opt.Agent.ContextStats()
		}
		m.entries = nil
		m.todos = nil
		m.lastArchivedTodos = nil
		m.queuedInputs = nil
		m.historyIdx = -1
		m.thinkingOpen = false
		m.tasksHidden = false
		m.outTPS = 0
		m.totalUsage = llm.Usage{}
		m.resetTranscriptView()
		m.setNotice("cleared active context", false)
	case "/exit", "/quit", "/q":
		return true
	default:
		m.setNotice("unknown command: "+name+" (try /help)", true)
	}
	return false
}

func (m *model) activeSubmenuKind() string {
	lower := strings.ToLower(m.ta.Value())
	switch {
	case strings.HasPrefix(lower, "/mode "):
		return "mode"
	case strings.HasPrefix(lower, "/session "):
		return "session"
	default:
		return ""
	}
}

func (m *model) enterSubmenu(kind string) {
	m.slashDismissed = false
	m.slashIdx = 0
	switch kind {
	case "mode":
		m.setInput("/mode ")
		for i, md := range security.AllModes() {
			if md == m.mode {
				m.slashIdx = i
				break
			}
		}
	case "session":
		m.setInput("/session ")
	}
}

func (m *model) backToPrimaryMenu() {
	parent := m.activeSubmenuKind()
	m.setInput("/")
	m.slashDismissed = false
	m.slashIdx = 0
	for i, it := range slashCatalog {
		if it.submenu == parent {
			m.slashIdx = i
			break
		}
	}
}

func (m *model) activeSlashMenu() []slashItem {
	if m.overlay != overlayNone || m.slashDismissed {
		return nil
	}
	opts := slashOptions(m.ta.Value(), m.mode)
	if len(opts) == 0 {
		return nil
	}
	if m.slashIdx >= len(opts) {
		m.slashIdx = len(opts) - 1
	}
	if m.slashIdx < 0 {
		m.slashIdx = 0
	}
	return opts
}

func (m *model) setInput(val string) {
	m.ta.SetValue(val)
	m.ta.MoveToEnd()
}

func (m *model) pushHistory(entry string) {
	if entry == "" {
		return
	}
	if n := len(m.history); n > 0 && m.history[n-1] == entry {
		return
	}
	m.history = append(m.history, entry)
}

func (m *model) filteredResumeItems() []session.Summary {
	q := strings.ToLower(strings.TrimSpace(m.resumeFilter))
	if q == "" {
		return m.resumeItems
	}
	var out []session.Summary
	for _, it := range m.resumeItems {
		if strings.Contains(strings.ToLower(it.Title), q) || strings.Contains(strings.ToLower(it.ID), q) {
			out = append(out, it)
		}
	}
	return out
}

func (m *model) loadSessionMeta(sess *session.Session) {
	if sess == nil {
		return
	}
	m.sessID = sess.ID
	m.title = sess.Title
}

func (m *model) replayTranscript(sess *session.Session) {
	m.entries = nil
	m.todos = nil
	m.lastArchivedTodos = nil
	if sess == nil {
		return
	}
	msgs := sess.Transcript()
	skipTodoResult := make(map[string]bool)
	todoCallErr := make(map[string]bool)
	for _, msg := range msgs {
		for _, tr := range msg.ToolResults {
			if tr.IsError {
				todoCallErr[tr.ToolCallID] = true
			}
		}
	}
	for _, msg := range msgs {
		switch {
		case msg.Role == llm.RoleUser && len(msg.ToolResults) == 0 && strings.TrimSpace(msg.Content) != "":
			if cleanUser, isHarness := cleanUserTranscriptText(msg.Content); cleanUser != "" {
				if isHarness {
					m.addProgress(paint("  · "+truncateWidth(strings.ReplaceAll(cleanUser, "\n", " "), 80), ansiDim, ansiGray))
				} else {
					m.addTranscript(paint("❯ ", ansiBold, ansiBCyan)+paint(cleanUser, ansiBWhite), "")
				}
			}
		case msg.Role == llm.RoleAssistant:
			if strings.TrimSpace(msg.Thinking) != "" {
				m.addThinking(msg.Thinking)
			}
			if strings.TrimSpace(msg.Content) != "" {
				m.addAssistantText(msg.Content)
			}
			for _, tc := range msg.ToolCalls {
				if tc.Name == "todo_write" && !todoCallErr[tc.ID] {
					if todos, ok := parseTodoInput(tc.Input); ok {
						skipTodoResult[tc.ID] = true
						m.applyTodoUpdate(todos)
						continue
					}
				}
				m.addProgress(FormatToolCall(tc.Name, tc.Input))
			}
		case len(msg.ToolResults) > 0:
			for _, tr := range msg.ToolResults {
				if skipTodoResult[tr.ToolCallID] {
					continue
				}
				m.addProgress(FormatToolResult(tr.Content, tr.IsError, 0))
			}
		}
	}
}

func (m *model) appendLines(items ...string) {
	var split []string
	for _, l := range items {
		norm := strings.ReplaceAll(strings.ReplaceAll(l, "\r\n", "\n"), "\t", "    ")
		split = append(split, strings.Split(norm, "\n")...)
	}
	if len(split) == 0 {
		return
	}
	entry := streamEntry{lines: split}
	m.entries = append(m.entries, entry)
	m.trimEntries()
}

func (m *model) addTranscript(lines ...string) {
	m.appendLines(lines...)
}

func (m *model) addThinking(text string) {
	norm := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if norm == "" {
		return
	}
	if n := len(m.entries); n > 0 && m.entries[n-1].thinking == norm {
		return
	}
	entry := streamEntry{thinking: norm}
	m.entries = append(m.entries, entry)
	m.trimEntries()
}

func (m *model) addAssistantText(text string) {
	think, answer := splitThinkingTags(text)
	if think != "" {
		m.addThinking(think)
	}
	trimmed := strings.TrimSpace(answer)
	if trimmed == "" {
		return
	}
	entry := streamEntry{assistant: trimmed}
	m.entries = append(m.entries, entry)
	m.trimEntries()
}

func (m *model) addProgress(lines ...string) {
	m.appendLines(lines...)
}

func (m *model) addTodoSnapshot(todos []tools.TodoItem) {
	cp := append([]tools.TodoItem(nil), todos...)
	entry := streamEntry{todos: cp, hasTodos: true}
	m.entries = append(m.entries, entry)
	m.trimEntries()
}

// applyTodoUpdate keeps active todos exclusively in the bottom drawer, and
// archives the completed list to the transcript once all items are finished.
func (m *model) applyTodoUpdate(todos []tools.TodoItem) {
	if len(todos) == 0 {
		m.todos = nil
		m.tasksHidden = false
		return
	}
	if !hasActiveTodos(todos) {
		if !todosEqual(m.lastArchivedTodos, todos) {
			m.addTodoSnapshot(todos)
			m.lastArchivedTodos = append([]tools.TodoItem(nil), todos...)
		}
		m.todos = nil
		m.tasksHidden = false
		return
	}
	m.lastArchivedTodos = nil
	if !todosEqual(m.todos, todos) {
		m.todos = append([]tools.TodoItem(nil), todos...)
	}
}

func (m *model) trimEntries() {
	if len(m.entries) > 2000 {
		m.entries = m.entries[len(m.entries)-2000:]
		m.scrollOffset = 0
	}
}

func (m *model) toggleTasks() {
	if !hasActiveTodos(m.todos) {
		m.setNotice("no active tasks (all completed or empty)", false)
		return
	}
	m.tasksHidden = !m.tasksHidden
	if m.tasksHidden {
		m.setNotice("task list collapsed (/tasks to expand)", false)
	} else {
		m.setNotice("task list expanded (/tasks to collapse)", false)
	}
}

func (m *model) toggleThinking() {
	m.thinkingOpen = !m.thinkingOpen
	hasThinking := false
	for _, e := range m.entries {
		if e.thinking != "" {
			hasThinking = true
			break
		}
	}
	if hasThinking {
		m.resetTranscriptView()
	}
	if m.thinkingOpen {
		if !hasThinking {
			m.setNotice("thinking expanded (no thinking blocks yet)", false)
			return
		}
		m.setNotice("thinking expanded (Ctrl+T to collapse)", false)
	} else {
		m.setNotice("thinking collapsed (Ctrl+T to expand)", false)
	}
}

func (m *model) copyReply(arg string) {
	target, label, err := m.extractCopyText(arg)
	if err != nil {
		m.setNotice(err.Error(), true)
		return
	}
	if err := writeClipboard(target); err != nil {
		m.setNotice("clipboard failed: "+err.Error(), true)
		return
	}
	m.setNotice(fmt.Sprintf("copied %s (%d chars) to clipboard", label, len([]rune(target))), false)
}

func (m *model) extractCopyText(arg string) (string, string, error) {
	mode := strings.ToLower(strings.TrimSpace(arg))
	switch mode {
	case "", "last":
		for i := len(m.entries) - 1; i >= 0; i-- {
			if t := strings.TrimSpace(m.entries[i].assistant); t != "" {
				return t, "last reply", nil
			}
		}
		return "", "", fmt.Errorf("no assistant reply to copy yet")
	case "all":
		var parts []string
		for _, e := range m.entries {
			if t := strings.TrimSpace(e.assistant); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) == 0 {
			return "", "", fmt.Errorf("no assistant replies to copy yet")
		}
		return strings.Join(parts, "\n\n---\n\n"), fmt.Sprintf("%d replies", len(parts)), nil
	case "code":
		for i := len(m.entries) - 1; i >= 0; i-- {
			if code := extractLastCodeBlock(m.entries[i].assistant); code != "" {
				return code, "code block", nil
			}
		}
		return "", "", fmt.Errorf("no fenced code block found in replies")
	default:
		return "", "", fmt.Errorf("usage: /copy [last|code|all]")
	}
}

func extractLastCodeBlock(md string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var last string
	inCode := false
	var cur []string
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if !inCode {
				inCode = true
				cur = nil
			} else {
				last = strings.Join(cur, "\n")
				inCode = false
			}
			continue
		}
		if inCode {
			cur = append(cur, line)
		}
	}
	return last
}

func (m *model) setNotice(msg string, isErr bool) {
	m.notice = msg
	m.noticeErr = isErr
}

func (m *model) ingestEvent(ev agent.Event) {
	if ev.Step > 0 {
		m.currentStep = ev.Step
	}
	if ev.Context.Budget > 0 {
		m.ctxStats = ev.Context
	}
	if ev.Usage.OutputTokens > 0 && ev.Elapsed > 0 {
		m.outTPS = float64(ev.Usage.OutputTokens) / ev.Elapsed.Seconds()
	}
	switch ev.Kind {
	case agent.EventThinkingDelta:
		m.streamThinking += ev.Text
	case agent.EventTextDelta:
		m.streamText += ev.Text
	case agent.EventStreamStatus:
		m.streamStatus = ev.Text
	case agent.EventThinking:
		m.streamThinking = ""
		m.addThinking(ev.Text)
	case agent.EventText:
		m.streamText = ""
		m.streamStatus = ""
		m.addAssistantText(ev.Text)
	case agent.EventToolStart:
		m.streamThinking = ""
		m.streamText = ""
		m.streamStatus = ""
		m.activeTool = ev.Tool
		m.activeToolTarget = extractToolTarget(ev.Input)
		if ev.Tool != "spawn_subagent" {
			m.subagentStatus = ""
		}
		if ev.Tool != "todo_write" {
			m.addProgress(FormatToolCall(ev.Tool, ev.Input))
		}
	case agent.EventSubagentStatus:
		m.subagentStatus = ev.Text
	case agent.EventToolEnd:
		m.activeTool = ""
		m.activeToolTarget = ""
		m.subagentStatus = ""
		if ev.Tool == "todo_write" {
			if !ev.IsError {
				if todos, ok := parseTodoInput(ev.Input); ok {
					m.applyTodoUpdate(todos)
					return
				}
			}
			m.addProgress(FormatToolCall(ev.Tool, ev.Input))
		}
		m.addProgress(FormatToolResult(ev.Output, ev.IsError, ev.Elapsed))
	case agent.EventCompacted:
		m.addProgress(paint("  · [compact] "+ev.Text, ansiDim, ansiYellow))
	case agent.EventOffloaded:
		m.addProgress(paint("  · [offload] "+ev.Tool+" "+m.shortenOffloadText(ev.Text), ansiDim, ansiCyan))
	case agent.EventContext:
		if ev.Context.Budget > 0 {
			m.ctxStats = ev.Context
		}
	}
}

func (m *model) shortenOffloadText(text string) string {
	parts := strings.SplitN(text, " → ", 2)
	if len(parts) != 2 {
		return truncateWidth(text, 64)
	}
	p := strings.TrimSpace(parts[1])
	if m.workdir != "" {
		if absWork, err := filepath.Abs(m.workdir); err == nil {
			if rel, rerr := filepath.Rel(absWork, p); rerr == nil && !strings.HasPrefix(rel, "..") {
				p = filepath.ToSlash(rel)
			}
		}
	}
	if displayWidth(p) > 48 {
		p = "…/" + filepath.Base(p)
	}
	return parts[0] + " → " + p
}

func parseTodoInput(raw json.RawMessage) ([]tools.TodoItem, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var payload struct {
		Todos []tools.TodoItem `json:"todos"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil, false
	}
	for i := range payload.Todos {
		payload.Todos[i].ID = strings.TrimSpace(payload.Todos[i].ID)
		payload.Todos[i].Content = strings.TrimSpace(payload.Todos[i].Content)
		payload.Todos[i].Status = strings.ToLower(strings.TrimSpace(payload.Todos[i].Status))
		payload.Todos[i].Priority = strings.ToLower(strings.TrimSpace(payload.Todos[i].Priority))
	}
	return payload.Todos, true
}

func todosEqual(a, b []tools.TodoItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasActiveTodos(todos []tools.TodoItem) bool {
	for _, it := range todos {
		if it.Status != "completed" && it.Status != "cancelled" {
			return true
		}
	}
	return false
}

func cleanUserTranscriptText(raw string) (text string, isHarness bool) {
	t := strings.TrimSpace(raw)
	if idx := strings.Index(t, "\n\n[session state]\n"); idx >= 0 {
		t = strings.TrimSpace(t[:idx])
	}
	if strings.HasPrefix(t, "[Harness Evaluator") ||
		strings.HasPrefix(t, "Continue immediately from your progress update") ||
		strings.HasPrefix(t, "Continue from your progress update.") ||
		strings.HasPrefix(t, "Some todo items are still pending") ||
		strings.HasPrefix(t, "You created or modified HTML/SVG") ||
		strings.HasPrefix(t, "Your previous inspect_browser verification") ||
		strings.HasPrefix(t, "You modified files without running") ||
		strings.HasPrefix(t, "Your previous response hit max_tokens") ||
		strings.HasPrefix(t, "Your previous response was interrupted") ||
		strings.HasPrefix(t, "Your last response was empty") {
		return t, true
	}
	return t, false
}
