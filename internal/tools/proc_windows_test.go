//go:build windows

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"gocode/internal/security"
)

func TestDecodeOutputGBK(t *testing.T) {
	// GBK bytes for "已复制 1 个文件"
	gbk := []byte{0xD2, 0xD1, 0xB8, 0xB4, 0xD6, 0xC6, 0x20, 0x31, 0x20, 0xB8, 0xF6, 0xCE, 0xC4, 0xBC, 0xFE}
	got := decodeOutput(gbk)
	if !utf8.ValidString(got) || got != "已复制 1 个文件" {
		t.Fatalf("decodeOutput(gbk) = %q, want 已复制 1 个文件", got)
	}

	// Mixed UTF-8 and GBK lines.
	mixed := append([]byte("UTF8: 你好\n"), gbk...)
	gotMixed := decodeOutput(mixed)
	if gotMixed != "UTF8: 你好\n已复制 1 个文件" {
		t.Fatalf("decodeOutput(mixed) = %q", gotMixed)
	}
}

func TestWindowsShellQuotingAndEnvExpansion(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src file.txt")
	dst := filepath.Join(dir, "dst file.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, err := security.NewPolicy(security.Options{Root: dir, Mode: security.ModeYolo})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(Options{Root: dir, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}

	// 1. echo %USERPROFILE% should expand without wrapping quotes.
	out, isErr := reg.Execute(context.Background(), "run_command", json.RawMessage(`{"command":"echo %USERPROFILE%"}`))
	if isErr || strings.Contains(out, `"`) || strings.Contains(out, "%USERPROFILE%") {
		t.Fatalf("echo %%USERPROFILE%% failed: err=%t out=%q", isErr, out)
	}

	// 2. copy with spaces and quoted paths inside cmd.exe should succeed.
	copyCmd, _ := json.Marshal(map[string]string{
		"command": `copy /Y "src file.txt" "dst file.txt"`,
	})
	out, isErr = reg.Execute(context.Background(), "run_command", copyCmd)
	if isErr {
		t.Fatalf("copy failed: out=%q", out)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("copied file missing: %v", err)
	}

	// 3. powershell -NoProfile -Command with parentheses and single quotes executes properly.
	psCmd, _ := json.Marshal(map[string]string{
		"command": `powershell -NoProfile -Command "Write-Output ('ok-' + (1 + 2))"`,
	})
	out, isErr = reg.Execute(context.Background(), "run_command", psCmd)
	if isErr || strings.TrimSpace(out) != "ok-3" {
		t.Fatalf("powershell command failed: err=%t out=%q", isErr, out)
	}
}
