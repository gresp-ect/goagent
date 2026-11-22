package bench

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocode/internal/config"
	"gocode/internal/llm"
)

func TestRunProducesSWEBenchPrediction(t *testing.T) {
	base := t.TempDir()
	mirrorRepo := filepath.Join(base, "mirror", "acme", "widget")
	writeFile(t, filepath.Join(mirrorRepo, "go.mod"), "module widget\n\ngo 1.27\n")
	writeFile(t, filepath.Join(mirrorRepo, "widget.go"), `package widget

// Double returns twice n.
func Double(n int) int {
	return n + 2
}
`)
	writeFile(t, filepath.Join(mirrorRepo, "widget_test.go"), `package widget

import "testing"

func TestDouble(t *testing.T) {
	if got := Double(3); got != 6 {
		t.Fatalf("Double(3) = %d, want 6", got)
	}
}
`)
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.invalid"},
		{"config", "user.name", "Test"},
		{"config", "commit.gpgsign", "false"},
		{"add", "-A"},
		{"commit", "-q", "-m", "initial"},
	} {
		if _, err := runGit(context.Background(), mirrorRepo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	commit, err := runGit(context.Background(), mirrorRepo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	commit = strings.TrimSpace(commit)

	cfg := config.Default()
	cfg.FillDefaults()
	cfg.Policy = config.OptimizedPolicy()
	cfg.Agent.MaxSteps = 10
	cfg.Agent.ContextTokenBudget = 20000
	cfg.Agent.StepTimeoutSec = 60
	cfg.Agent.RunTimeoutSec = 120
	cfg.Tools.CommandTimeoutSec = 60
	cfg.Benchmark.ModelName = "test-model"

	calls := []map[string]any{
		{"path": "widget.go"},
		{"path": "widget.go", "old_string": "func Double(n int) int {\n\treturn n + 2\n}", "new_string": "func Double(n int) int {\n\treturn n * 2\n}"},
		{"command": "go test ./..."},
		{"summary": "Double now multiplies by two; go test passes."},
	}
	names := []string{"read_file", "edit_file", "run_command", "submit"}
	var turns []llm.MockTurn
	for i, name := range names {
		raw, _ := json.Marshal(calls[i])
		turns = append(turns, llm.MockTurn{Text: name, ToolCalls: []llm.MockToolCall{{Name: name, Input: raw}}})
	}
	provider := &llm.ScriptedMock{Model: "scripted", Turns: turns}

	predPath := filepath.Join(base, "predictions.jsonl")
	traceDir := filepath.Join(base, "traces")
	inst := Instance{
		InstanceID:       "acme__widget-1",
		Repo:             "acme/widget",
		BaseCommit:       commit,
		ProblemStatement: "Double returns n+2 instead of 2*n. Fix it and run the tests.",
	}
	summary, err := Run(context.Background(), RunOptions{
		Config:          cfg,
		Instances:       []Instance{inst},
		Provider:        provider,
		PredictionsPath: predPath,
		TracesDir:       traceDir,
		WorkRoot:        filepath.Join(base, "work"),
		Mirror:          filepath.Join(base, "mirror"),
		Logf:            t.Logf,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(summary.Outcomes) != 1 || summary.Outcomes[0].Err != nil {
		t.Fatalf("outcome: %+v", summary.Outcomes)
	}
	if r := summary.Outcomes[0].Result; r == nil || !r.Submitted {
		t.Fatalf("expected submitted result, got %+v", r)
	}
	preds, err := LoadPredictions(predPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(preds) != 1 {
		t.Fatalf("got %d predictions", len(preds))
	}
	if preds[0].InstanceID != inst.InstanceID || preds[0].ModelNameOrPath != "test-model" {
		t.Fatalf("prediction metadata: %+v", preds[0])
	}
	if !strings.Contains(preds[0].ModelPatch, "return n * 2") {
		t.Fatalf("patch missing fix:\n%s", preds[0].ModelPatch)
	}
	// The prepared workspace is removed after the run by default.
	if _, err := os.Stat(filepath.Join(base, "work", "acme__widget-1")); !os.IsNotExist(err) {
		t.Fatalf("workspace should be cleaned up, stat err=%v", err)
	}
	// The trace records the instance and policy for later analysis.
	traces, err := os.ReadDir(traceDir)
	if err != nil || len(traces) != 1 {
		t.Fatalf("traces: %v %v", traces, err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
