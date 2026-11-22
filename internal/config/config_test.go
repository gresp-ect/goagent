package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMergesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.json")
	content := `{"agent":{"max_steps":7},"provider":{"type":"mock"},"policy":{"name":"baseline","layered_context":false}}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Agent.MaxSteps != 7 {
		t.Fatalf("max_steps = %d, want 7", cfg.Agent.MaxSteps)
	}
	if cfg.Agent.StepTimeoutSec != Default().Agent.StepTimeoutSec {
		t.Fatalf("default step timeout was lost: %d", cfg.Agent.StepTimeoutSec)
	}
	if cfg.Provider.TimeoutSec != Default().Provider.TimeoutSec {
		t.Fatalf("default provider timeout was lost: %d", cfg.Provider.TimeoutSec)
	}
	if cfg.Provider.Model != Default().Provider.Model {
		t.Fatalf("default model was lost: %q", cfg.Provider.Model)
	}
	if cfg.Policy.LayeredContext {
		t.Fatal("explicit false policy field was overwritten")
	}
}

func TestApplyPolicyName(t *testing.T) {
	cfg := Default()
	if !cfg.ApplyPolicyName("baseline") {
		t.Fatal("baseline preset not found")
	}
	if cfg.Policy.LayeredContext || cfg.Policy.Compression || cfg.Policy.VerificationGate || cfg.Policy.Retrieval || cfg.Policy.RepoMap || cfg.Policy.AutoSubmitOnVerify || cfg.Policy.RetrievalFirst {
		t.Fatal("baseline policy should disable levers")
	}
	if !cfg.ApplyPolicyName("optimized") {
		t.Fatal("optimized preset not found")
	}
	if !cfg.Policy.LayeredContext || !cfg.Policy.Compression || !cfg.Policy.VerificationGate || !cfg.Policy.Retrieval || cfg.Policy.RepoMap || !cfg.Policy.AutoSubmitOnVerify || !cfg.Policy.RetrievalFirst {
		t.Fatal("optimized policy should enable levers (and rely on retrieval instead of the repo map)")
	}
	if cfg.ApplyPolicyName("nope") {
		t.Fatal("unknown policy accepted")
	}
}
