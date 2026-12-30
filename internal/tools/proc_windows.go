//go:build windows

package tools

import (
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"
)

var (
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	procGetOEMCP            = kernel32.NewProc("GetOEMCP")
	procMultiByteToWideChar = kernel32.NewProc("MultiByteToWideChar")
)

func shellCommand(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
		CmdLine:       `cmd.exe /D /S /C "` + command + `"`,
	}
	return cmd
}

func directCommand(ctx context.Context, command string, args []string) (*exec.Cmd, bool) {
	for _, a := range args {
		if strings.Contains(a, "%") {
			return nil, false
		}
	}
	if _, err := exec.LookPath(command); err != nil {
		return nil, false
	}
	return exec.CommandContext(ctx, command, args...), true
}

func configureCommand(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

func joinShellCommand(command string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, quoteCmdArg(command))
	for _, a := range args {
		parts = append(parts, quoteCmdArg(a))
	}
	return strings.Join(parts, " ")
}

func quoteCmdArg(s string) string {
	if s == "" {
		return `""`
	}
	if strings.ContainsAny(s, " \t&|<>^()!\";") {
		return `"` + s + `"`
	}
	return s
}

func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	kill := exec.Command("taskkill", "/T", "/F", "/PID", pid)
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = kill.Run()
	_ = cmd.Process.Kill()
}

// decodeOutput converts Windows console/cmd.exe output to valid UTF-8.
// Lines that are already valid UTF-8 are preserved verbatim; lines containing
// legacy OEM codepage bytes (e.g. GBK/CP936 from `dir` or `copy`) are decoded
// via MultiByteToWideChar(GetOEMCP()).
func decodeOutput(raw []byte) string {
	if len(raw) == 0 || utf8.Valid(raw) {
		return string(raw)
	}
	cp, _, _ := procGetOEMCP.Call()
	if cp == 0 {
		cp = 936
	}
	lines := bytes.Split(raw, []byte("\n"))
	var out bytes.Buffer
	out.Grow(len(raw) * 2)
	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		if len(line) == 0 || utf8.Valid(line) {
			out.Write(line)
			continue
		}
		if decoded, ok := multiByteToUTF8(uint32(cp), line); ok {
			out.WriteString(decoded)
		} else {
			out.Write(line)
		}
	}
	return out.String()
}

func multiByteToUTF8(codepage uint32, src []byte) (string, bool) {
	if len(src) == 0 {
		return "", true
	}
	n, _, _ := procMultiByteToWideChar.Call(
		uintptr(codepage),
		0,
		uintptr(unsafe.Pointer(&src[0])),
		uintptr(len(src)),
		0,
		0,
	)
	if n == 0 {
		return "", false
	}
	wide := make([]uint16, n)
	n2, _, _ := procMultiByteToWideChar.Call(
		uintptr(codepage),
		0,
		uintptr(unsafe.Pointer(&src[0])),
		uintptr(len(src)),
		uintptr(unsafe.Pointer(&wide[0])),
		n,
	)
	if n2 == 0 {
		return "", false
	}
	return syscall.UTF16ToString(wide[:n2]), true
}
