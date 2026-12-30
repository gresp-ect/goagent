package config

import (
	"os"
	"path/filepath"
	"testing"

	"gocode/internal/security"
)

func TestSecurityEffectiveMode(t *testing.T) {
	cases := []struct {
		name string
		cfg  SecurityConfig
		want security.Mode
		err  bool
	}{
		{name: "default", cfg: SecurityConfig{}, want: security.ModeAsk},
		{name: "legacy auto write", cfg: SecurityConfig{AllowWriteAuto: true}, want: security.ModeAutoEdit},
		{name: "explicit auto", cfg: SecurityConfig{Mode: "auto"}, want: security.ModeAuto},
		{name: "explicit plan alias", cfg: SecurityConfig{Mode: "read-only"}, want: security.ModePlan},
		{name: "yolo flag overrides mode", cfg: SecurityConfig{Mode: "plan", Yolo: true}, want: security.ModeYolo},
		{name: "invalid mode", cfg: SecurityConfig{Mode: "bogus"}, err: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.cfg.EffectiveMode()
			if tc.err {
				if err == nil {
					t.Fatalf("expected error for %+v", tc.cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDefaultsAndVisionDetection(t *testing.T) {
	d := Default()
	if !d.Agent.VerifyAfterEdit || d.Agent.CritiqueRounds != 0 {
		t.Fatalf("expected lightweight defaults VerifyAfterEdit=true CritiqueRounds=0, got %+v", d.Agent)
	}
	if !(ProviderConfig{Model: "deepseek-chat"}).SupportsVision() {
		t.Fatal("deepseek-chat should default SupportsVision=true")
	}
	if !(ProviderConfig{Model: "deepseek-flash"}).SupportsVision() {
		t.Fatal("deepseek-flash should default SupportsVision=true")
	}
	if (ProviderConfig{Model: "deepseek-v4-pro"}).SupportsVision() {
		t.Fatal("deepseek-v4-pro should default SupportsVision=false")
	}
	if !(ProviderConfig{Model: "claude-sonnet-4-20250514"}).SupportsVision() {
		t.Fatal("claude-sonnet-4 should default SupportsVision=true")
	}
	if !(ProviderConfig{Model: "gpt-4o"}).SupportsVision() {
		t.Fatal("gpt-4o should default SupportsVision=true")
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "gocode.json")
	if err := os.WriteFile(p, []byte(`{"agent":{"verify_after_edit":false,"critique_rounds":0}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Agent.VerifyAfterEdit || loaded.Agent.CritiqueRounds != 0 {
		t.Fatalf("explicit false/0 should be respected, got %+v", loaded.Agent)
	}
}
