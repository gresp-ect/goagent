package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"gocode/internal/llm"
	"gocode/internal/security"
	"gocode/internal/tools"
)

// TestHarnessMiniEval exercises core lightweight harness invariants offline:
// 1. pure greeting uses 0 tools / 1 step;
// 2. deleting static HTML assets skips verify_after_edit;
// 3. editing Go source triggers verify_after_edit and clears on go version/test distinction;
// 4. readonly subagent exposes only minimal inspection tools and blocks disallowed calls.
func TestHarnessMiniEval(t *testing.T) {
	t.Run("greeting_zero_tools", func(t *testing.T) {
		dir := t.TempDir()
		reg, _ := tools.NewRegistry(tools.Options{Root: dir})
		ag, err := New(Options{
			Provider: &llm.ScriptedMock{Turns: []llm.MockTurn{{Text: "你好！"}}},
			Tools:    reg,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := ag.RunTurn(context.Background(), "你好")
		if err != nil || res.Steps != 1 || res.StopReason != StopDone {
			t.Fatalf("unexpected greeting result: res=%+v err=%v", res, err)
		}
	})

	t.Run("delete_static_html_no_verify", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "demo.html"), []byte("<svg/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
		reg, _ := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
		var step atomic.Int32
		hp := &llm.HandlerProvider{
			ModelName: "eval",
			Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
				if step.Add(1) == 1 {
					return llm.ToolResponse("deleting", llm.MakeCall("delete_file", `{"path":"demo.html"}`)), nil
				}
				return llm.TextResponse("Deleted demo.html.", "end_turn"), nil
			},
		}
		ag, err := New(Options{Provider: hp, Tools: reg, VerifyAfterEdit: true})
		if err != nil {
			t.Fatal(err)
		}
		res, err := ag.RunTurn(context.Background(), "delete demo.html")
		if err != nil || res.Steps != 2 || res.StopReason != StopDone {
			t.Fatalf("deleting static html should not trigger verify gate: res=%+v err=%v", res, err)
		}
	})

	t.Run("code_edit_triggers_verify", func(t *testing.T) {
		dir := t.TempDir()
		pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
		reg, _ := tools.NewRegistry(tools.Options{Root: dir, Policy: pol})
		var step atomic.Int32
		sawVerify := false
		hp := &llm.HandlerProvider{
			ModelName: "eval",
			Handler: func(_ context.Context, req llm.Request) (*llm.Response, error) {
				s := step.Add(1)
				if len(req.Messages) > 0 && strings.Contains(req.Messages[len(req.Messages)-1].Content, "without running a real verification command") {
					sawVerify = true
				}
				switch s {
				case 1:
					return llm.ToolResponse("writing", llm.MakeCall("write_file", `{"path":"main.go","content":"package main\nfunc main() {}\n"}`)), nil
				case 2:
					// Plain text without verification must trigger verify_after_edit once.
					return llm.TextResponse("Done editing.", "end_turn"), nil
				case 3:
					return llm.ToolResponse("verifying", llm.MakeCall("run_command", `{"command":"echo","args":["--check"]}`)), nil
				default:
					return llm.TextResponse("<final>Verified.</final>", "end_turn"), nil
				}
			},
		}
		ag, err := New(Options{Provider: hp, Tools: reg, VerifyAfterEdit: true})
		if err != nil {
			t.Fatal(err)
		}
		res, err := ag.RunTurn(context.Background(), "add main.go")
		if err != nil || !sawVerify || res.StopReason != StopDone {
			t.Fatalf("expected verify gate on main.go edit: res=%+v sawVerify=%t err=%v", res, sawVerify, err)
		}
	})

	t.Run("readonly_subagent_blocks_disallowed_tool", func(t *testing.T) {
		dir := t.TempDir()
		pol, _ := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeAuto})
		reg, _ := tools.NewRegistry(tools.Options{
			Root:         dir,
			Policy:       pol,
			AllowedTools: []string{"list_files", "grep_files", "read_file"},
		})
		out, isErr := reg.Execute(context.Background(), "run_command", json.RawMessage(`{"command":"echo hi"}`))
		if !isErr || !strings.Contains(out, "not permitted") {
			t.Fatalf("expected AllowedTools to block run_command, got err=%t out=%q", isErr, out)
		}
		if len(reg.Specs()) != 3 {
			t.Fatalf("expected 3 specs under AllowedTools, got %d", len(reg.Specs()))
		}
	})
}
