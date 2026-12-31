// Command goc is a minimal, security-aware coding agent CLI and TUI.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gocode/internal/agent"
	"gocode/internal/config"
	"gocode/internal/contextctl"
	"gocode/internal/mcp"
	"gocode/internal/security"
	"gocode/internal/session"
	"gocode/internal/skills"
	"gocode/internal/tools"
	"gocode/internal/tui"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	// Allow both `goc` and `goc tui` to open the interactive TUI.
	if len(args) > 0 && args[0] == "tui" {
		args = args[1:]
	}

	// Normalize bare `--resume` / `-resume` (without value) to `--resume=latest`.
	normArgs := normalizeResumeFlag(args)

	fs := flag.NewFlagSet("goc", flag.ContinueOnError)
	configPath := fs.String("config", "", "config JSON path (default: ./gocode.json, then ~/.gocode/gocode.json if present)")
	repo := fs.String("repo", "", "workspace root directory")
	prompt := fs.String("p", "", "run a single prompt in headless mode and exit")
	goalFlag := fs.Bool("goal", false, "run -p prompt using multi-turn GoalController")
	resumeID := fs.String("resume", "", "resume latest session (no arg) or specific session id/prefix")
	maxSteps := fs.Int("max-steps", 0, "override agent.max_steps (default 0 = unlimited in TUI, 120 in -p)")
	modeFlag := fs.String("mode", "", "permission mode: plan | ask | auto-edit | auto | yolo")
	planFlag := fs.Bool("plan", false, "shorthand for --mode plan (read-only)")
	autoEditFlag := fs.Bool("auto-edit", false, "shorthand for --mode auto-edit")
	autoFlag := fs.Bool("auto", false, "shorthand for --mode auto")
	yoloFlag := fs.Bool("yolo", false, "shorthand for --mode yolo (bypass all approvals)")
	autoYes := fs.Bool("y", false, "auto-approve edits/commands in headless mode")
	if err := fs.Parse(normArgs); err != nil {
		return 2
	}
	maxStepsSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "max-steps" {
			maxStepsSet = true
		}
	})

	cfg, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 2
	}
	if *repo != "" {
		cfg.Env.Workdir = *repo
	}
	if maxStepsSet {
		if *maxSteps < 0 {
			cfg.Agent.MaxSteps = 0
		} else {
			cfg.Agent.MaxSteps = *maxSteps
		}
	}

	provider, err := cfg.BuildProvider()
	if err != nil {
		fmt.Fprintln(os.Stderr, "provider error:", err)
		return 2
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	permMode, err := resolvePermissionMode(cfg.Security, *modeFlag, *planFlag, *autoEditFlag, *autoFlag, *yoloFlag, strings.TrimSpace(*prompt) != "" && *autoYes)
	if err != nil {
		fmt.Fprintln(os.Stderr, "permission mode error:", err)
		return 2
	}

	// Security policy with runtime-switchable permission modes.
	pol, err := security.NewPolicy(security.Options{
		Root:           cfg.Env.Workdir,
		Mode:           permMode,
		AllowCommands:  cfg.Security.AllowCommands,
		DenyCommands:   cfg.Security.DenyCommands,
		AllowReadExtra: cfg.Security.AllowReadExtra,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "security policy error:", err)
		return 2
	}

	// Project-isolated JSONL session store + expiration cleanup.
	store, err := session.NewStore(cfg.Session.Dir, pol.Root())
	if err != nil {
		fmt.Fprintln(os.Stderr, "session store error:", err)
		return 2
	}
	if cfg.Session.MaxAgeDays > 0 {
		_, _ = store.Prune(time.Duration(cfg.Session.MaxAgeDays) * 24 * time.Hour)
	}

	var sess *session.Session
	if strings.TrimSpace(*resumeID) != "" {
		target := *resumeID
		if target == "latest" {
			target = ""
		}
		sess, err = store.Open(target)
		if err != nil {
			fmt.Fprintln(os.Stderr, "resume error:", err)
			return 1
		}
	} else {
		sess, err = store.Create("New session")
		if err != nil {
			fmt.Fprintln(os.Stderr, "create session error:", err)
			return 1
		}
	}

	// Auto-discover SKILL.md workflows and mount stdio MCP servers.
	skillReg := skills.Discover(pol.Root())
	mcpMgr := mcp.NewManager(ctx, cfg.MCPServers)
	defer mcpMgr.Close()

	// Context budget + large tool output offloading directory.
	offloadDir := filepath.Join(pol.Root(), ".gocode", "tool-outputs")
	ctxCtl := contextctl.New(cfg.Agent.ContextTokenBudget, offloadDir)
	ctxCtl.MaxToolOutBytes = cfg.Tools.MaxOutputBytes
	if cfg.Agent.KeepRecentMessages > 0 {
		ctxCtl.KeepRecent = cfg.Agent.KeepRecentMessages
	}
	if cfg.Agent.PruneRatio > 0 && cfg.Agent.PruneRatio < 1 {
		ctxCtl.PruneRatio = cfg.Agent.PruneRatio
	}
	if cfg.Agent.FoldRatio > 0 && cfg.Agent.FoldRatio <= 1 {
		ctxCtl.FoldRatio = cfg.Agent.FoldRatio
	}

	// Headless one-shot mode: `goc -p "..."`.
	if strings.TrimSpace(*prompt) != "" {
		reg, err := tools.NewRegistry(tools.Options{
			Root:           pol.Root(),
			CommandTimeout: time.Duration(cfg.Tools.CommandTimeoutSec) * time.Second,
			Policy:         pol,
			Skills:         skillReg,
			MCP:            mcpMgr,
			OnApprove: func(_ context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
				if *autoYes || pol.Mode() == security.ModeYolo {
					return tools.ApprovalDecision{Allow: true}, nil
				}
				fmt.Fprintf(os.Stderr, "\n[approval required] %s → %s (%s)\n", req.Tool, req.Target, req.Reason)
				if req.Diff != "" {
					fmt.Fprintln(os.Stderr, req.Diff)
				}
				if req.Command != "" {
					fmt.Fprintf(os.Stderr, "$ %s\n", req.Command)
				}
				fmt.Fprint(os.Stderr, "Allow? [y=once / a=session / o=auto / N or type feedback]: ")
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				line = strings.TrimSpace(line)
				switch strings.ToLower(line) {
				case "y", "yes":
					return tools.ApprovalDecision{Allow: true}, nil
				case "a", "always":
					return tools.ApprovalDecision{Allow: true, AllowSession: true}, nil
				case "o", "auto":
					_ = pol.SetMode(security.ModeAuto)
					return tools.ApprovalDecision{Allow: true}, nil
				default:
					return tools.ApprovalDecision{Allow: false, Feedback: line}, nil
				}
			},
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "tools error:", err)
			return 1
		}
		reg.MountMCPTools(ctx)

		headlessMaxSteps := cfg.Agent.MaxSteps
		if headlessMaxSteps <= 0 && !maxStepsSet {
			headlessMaxSteps = 120
		}
		ag, err := agent.New(agent.Options{
			Provider:           provider,
			Tools:              reg,
			Skills:             skillReg,
			Session:            sess,
			Context:            ctxCtl,
			MaxSteps:           headlessMaxSteps,
			MaxTurnTokens:      cfg.Agent.MaxTurnTokens,
			MaxTokens:          cfg.Provider.MaxTokens,
			Temperature:        cfg.Provider.Temperature,
			PromptCache:        cfg.Provider.PromptCache,
			CompactionMode:     cfg.Agent.CompactionMode,
			DisableProjectDocs: !cfg.Agent.ShouldLoadProjectDocs(),
			VerifyAfterEdit:    cfg.Agent.VerifyAfterEdit,
			CritiqueRounds:     cfg.Agent.CritiqueRounds,
			OnEvent: func(ev agent.Event) {
				switch ev.Kind {
				case agent.EventText:
					fmt.Println(ev.Text)
				case agent.EventToolStart:
					fmt.Fprintln(os.Stderr, tui.FormatToolCall(ev.Tool, ev.Input))
				case agent.EventToolEnd:
					fmt.Fprintln(os.Stderr, tui.FormatToolResult(ev.Output, ev.IsError, ev.Elapsed))
				case agent.EventCompacted, agent.EventOffloaded:
					fmt.Fprintf(os.Stderr, "  [%s] %s\n", ev.Kind, ev.Text)
				}
			},
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "agent error:", err)
			return 1
		}
		stdinReader := bufio.NewReader(os.Stdin)
		if *goalFlag {
			gc := agent.NewGoalController(ag, agent.GoalOptions{MaxRounds: 6})
			snap, gerr := gc.Start(ctx, *prompt)
			for gerr == nil && snap.Status == agent.GoalPaused && snap.StopReason == agent.StopWaitingInput && ag.PendingAsk() != nil {
				ans, askErr := promptAskUserCLI(stdinReader, os.Stderr, ag.PendingAsk().Request)
				if askErr != nil {
					_ = ag.CancelPendingAsk()
					fmt.Fprintln(os.Stderr, "clarification interrupted:", askErr)
					return 1
				}
				snap, gerr = gc.Answer(ctx, ans)
			}
			if gerr != nil {
				fmt.Fprintln(os.Stderr, "error:", gerr)
				return 1
			}
			fmt.Fprintf(os.Stderr, "[goal] status=%s rounds=%d stop=%s\n", snap.Status, snap.Rounds, snap.StopReason)
			return 0
		}
		res, err := ag.RunTurn(ctx, *prompt)
		for err == nil && res.StopReason == agent.StopWaitingInput && res.PendingAsk != nil {
			ans, askErr := promptAskUserCLI(stdinReader, os.Stderr, res.PendingAsk.Request)
			if askErr != nil {
				_ = ag.CancelPendingAsk()
				fmt.Fprintln(os.Stderr, "clarification interrupted:", askErr)
				return 1
			}
			res, err = ag.ResumeAsk(ctx, ans)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		if res.StopReason == agent.StopMaxSteps {
			fmt.Fprintf(os.Stderr, "\n[warning] reached max_steps limit (%d steps); re-run with --max-steps or continue in TUI.\n", res.Steps)
		} else if res.StopReason == agent.StopTokenBudget {
			fmt.Fprintf(os.Stderr, "\n[warning] reached max_turn_tokens budget (%d tokens, %d steps).\n", res.Usage.Total(), res.Steps)
		} else if res.StopReason == agent.StopLoopDetected {
			fmt.Fprintf(os.Stderr, "\n[warning] stopped early after repeated identical tool-call loop (%d steps).\n", res.Steps)
		}
		fmt.Fprintf(os.Stderr, "[stats] %d step(s) · %s · %d in / %d out (cache_read=%d)\n",
			res.Steps, res.Duration.Round(time.Millisecond), res.Usage.InputTokens, res.Usage.OutputTokens, res.Usage.CacheReadTokens)
		return 0
	}

	// Interactive full-screen TUI mode.
	ch := tui.NewChannels()
	reg, err := tools.NewRegistry(tools.Options{
		Root:           pol.Root(),
		CommandTimeout: time.Duration(cfg.Tools.CommandTimeoutSec) * time.Second,
		Policy:         pol,
		Skills:         skillReg,
		MCP:            mcpMgr,
		OnApprove: func(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
			reply := make(chan tools.ApprovalDecision, 1)
			select {
			case ch.Approvals <- tui.ApprovalPrompt{Req: req, Reply: reply}:
			case <-ctx.Done():
				return tools.ApprovalDecision{Allow: false}, ctx.Err()
			}
			select {
			case dec := <-reply:
				return dec, nil
			case <-ctx.Done():
				return tools.ApprovalDecision{Allow: false}, ctx.Err()
			}
		},
		OnAskUser: func(ctx context.Context, req tools.AskUserRequest) (string, error) {
			reply := make(chan string, 1)
			select {
			case ch.Asks <- tui.AskPrompt{Req: req, Reply: reply}:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			select {
			case ans := <-reply:
				return ans, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "tools error:", err)
		return 1
	}
	reg.MountMCPTools(ctx)

	ag, err := agent.New(agent.Options{
		Provider:           provider,
		Tools:              reg,
		Skills:             skillReg,
		Session:            sess,
		Context:            ctxCtl,
		MaxSteps:           cfg.Agent.MaxSteps,
		MaxTurnTokens:      cfg.Agent.MaxTurnTokens,
		MaxTokens:          cfg.Provider.MaxTokens,
		Temperature:        cfg.Provider.Temperature,
		PromptCache:        cfg.Provider.PromptCache,
		CompactionMode:     cfg.Agent.CompactionMode,
		DisableProjectDocs: !cfg.Agent.ShouldLoadProjectDocs(),
		VerifyAfterEdit:    cfg.Agent.VerifyAfterEdit,
		CritiqueRounds:     cfg.Agent.CritiqueRounds,
		OnEvent: func(ev agent.Event) {
			switch ev.Kind {
			case agent.EventContext, agent.EventSubagentStatus, agent.EventThinkingDelta, agent.EventTextDelta, agent.EventStreamStatus:
				select {
				case ch.Events <- ev:
				default:
				}
				return
			}
			select {
			case ch.Events <- ev:
			case <-ctx.Done():
			}
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "agent error:", err)
		return 1
	}

	if err := tui.Run(ctx, tui.Options{
		Agent:    ag,
		Store:    store,
		Skills:   skillReg,
		MCP:      mcpMgr,
		Policy:   pol,
		Tools:    reg,
		Model:    cfg.Provider.Model,
		Provider: cfg.Provider.Type,
		Workdir:  pol.Root(),
	}, ch); err != nil {
		fmt.Fprintln(os.Stderr, "tui error:", err)
		return 1
	}
	return 0
}

func promptAskUserCLI(in *bufio.Reader, out io.Writer, req tools.AskUserRequest) (string, error) {
	fmt.Fprintf(out, "\n[ask_user] %s\n", req.Question)
	if strings.TrimSpace(req.Context) != "" {
		fmt.Fprintf(out, "  %s\n", req.Context)
	}
	recIdx := tools.RecommendedOptionIndex(req)
	for i, o := range req.Options {
		label := o
		if i == recIdx && !tools.HasRecommendedTag(o) {
			label += " (Recommended)"
		}
		fmt.Fprintf(out, "  %d. %s\n", i+1, label)
	}
	if len(req.Options) > 0 {
		fmt.Fprintf(out, "  %d. Other (type custom answer)\n", len(req.Options)+1)
	}
	promptLabel := "Answer"
	if req.MultiSelect {
		promptLabel += " (comma-separated)"
	}
	if strings.TrimSpace(req.Default) != "" {
		promptLabel += fmt.Sprintf(" [default: %s]", req.Default)
	}
	fmt.Fprintf(out, "%s: ", promptLabel)
	line, err := in.ReadString('\n')
	line = strings.TrimSpace(line)
	if err != nil && line == "" {
		return "", err
	}
	if len(req.Options) > 0 && line == strconv.Itoa(len(req.Options)+1) {
		fmt.Fprint(out, "Custom answer: ")
		custom, cerr := in.ReadString('\n')
		custom = strings.TrimSpace(custom)
		if cerr != nil && custom == "" {
			return "", cerr
		}
		line = custom
	}
	resolved := tools.ResolveAskAnswer(line, req)
	if strings.TrimSpace(resolved) == "" {
		return "", fmt.Errorf("empty answer")
	}
	return resolved, nil
}

func resolvePermissionMode(sec config.SecurityConfig, modeFlag string, planFlag, autoEditFlag, autoFlag, yoloFlag, headlessAutoYes bool) (security.Mode, error) {
	switch {
	case yoloFlag:
		return security.ModeYolo, nil
	case autoFlag:
		return security.ModeAuto, nil
	case autoEditFlag:
		return security.ModeAutoEdit, nil
	case planFlag:
		return security.ModePlan, nil
	case strings.TrimSpace(modeFlag) != "":
		return security.ParseMode(modeFlag)
	}
	mode, err := sec.EffectiveMode()
	if err != nil {
		return "", err
	}
	if headlessAutoYes && (mode == security.ModeAsk || mode == security.ModeAutoEdit) {
		return security.ModeAuto, nil
	}
	return mode, nil
}

func normalizeResumeFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--resume" || a == "-resume" {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				out = append(out, "--resume=latest")
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func loadConfig(path string) (config.Config, error) {
	if path == "" {
		home, _ := os.UserHomeDir()
		path = findDefaultConfigIn(".", home)
	}
	if path == "" {
		cfg := config.Default()
		cfg.FillDefaults()
		return cfg, cfg.Validate()
	}
	return config.Load(path)
}

func findDefaultConfigIn(cwd, home string) string {
	if info, err := os.Stat(filepath.Join(cwd, "gocode.json")); err == nil && !info.IsDir() {
		return filepath.Join(cwd, "gocode.json")
	}
	if strings.TrimSpace(home) == "" {
		return ""
	}
	for _, name := range []string{"gocode.json", "config.json"} {
		candidate := filepath.Join(home, ".gocode", name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}
