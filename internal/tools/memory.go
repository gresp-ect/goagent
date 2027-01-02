package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gocode/internal/security"
)

const maxProjectMemoryBytes = 6 * 1024

// --- 17. memory (conditional persistent project memory under .gocode/MEMORY.md) ---

type memoryTool struct{ r *Registry }

func (t memoryTool) Name() string { return "memory" }
func (t memoryTool) Description() string {
	return "Read or update persistent project memory in .gocode/MEMORY.md (durable build/test commands, environment paths, and project conventions for future sessions)."
}
func (t memoryTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"read", "append", "set"},
				"description": "Memory operation: read current MEMORY.md, append a concise note, or replace its contents.",
			},
			"content": map[string]any{
				"type":        "string",
				"description": "Concise markdown note to append or full contents to store (required for append/set; capped at 6KB).",
			},
		},
		"required": []string{"action"},
	}
}

func (t memoryTool) Run(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Action  string `json:"action"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	memPath := filepath.Join(t.r.root, ".gocode", "MEMORY.md")

	switch action {
	case "read":
		data, err := os.ReadFile(memPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "(no .gocode/MEMORY.md yet)", nil
			}
			return "", err
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			return "(.gocode/MEMORY.md is empty)", nil
		}
		if len(text) >= (maxProjectMemoryBytes*4)/5 {
			return fmt.Sprintf("%s\n\n[memory budget notice: %d/%d bytes used; consolidate with action=\"set\" before appending more]", text, len(text), maxProjectMemoryBytes), nil
		}
		return text, nil

	case "append", "set":
		if t.r.policy != nil {
			if t.r.policy.Mode() == security.ModePlan {
				return "", fmt.Errorf("read-only plan mode: memory updates are disabled")
			}
			if safePath, rev := t.r.policy.ReviewWritePath(".gocode/MEMORY.md"); rev.Decision == security.DecisionDeny {
				return "", fmt.Errorf("memory write blocked: %s", rev.Reason)
			} else if safePath != "" {
				memPath = safePath
			}
		}
		note := strings.TrimSpace(strings.ReplaceAll(args.Content, "\r\n", "\n"))
		if note == "" {
			return "", fmt.Errorf("content must not be empty for %s", action)
		}
		next := note
		if action == "append" {
			existing, err := os.ReadFile(memPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			cur := strings.TrimSpace(strings.ReplaceAll(string(existing), "\r\n", "\n"))
			if cur != "" {
				if memoryContainsEntry(cur, note) {
					return "memory already contains this entry", nil
				}
				next = cur + "\n" + note
			}
		}
		if len(next) > maxProjectMemoryBytes {
			return "", fmt.Errorf("memory exceeds %d byte limit (%d bytes); use action=\"set\" to consolidate", maxProjectMemoryBytes, len(next))
		}
		if err := os.MkdirAll(filepath.Dir(memPath), 0o755); err != nil {
			return "", err
		}
		if err := atomicWriteFile(memPath, []byte(next+"\n")); err != nil {
			return "", err
		}
		return fmt.Sprintf("updated .gocode/MEMORY.md (%d bytes)", len(next)+1), nil

	default:
		return "", fmt.Errorf("unknown memory action %q (expected read, append, or set)", args.Action)
	}
}

func memoryContainsEntry(existing, note string) bool {
	if strings.Contains(note, "\n") {
		return strings.Contains(existing, note)
	}
	norm := normalizeMemoryLine(note)
	if norm == "" {
		return false
	}
	for _, line := range strings.Split(existing, "\n") {
		if normalizeMemoryLine(line) == norm {
			return true
		}
	}
	return false
}

func normalizeMemoryLine(line string) string {
	s := strings.TrimSpace(line)
	if strings.HasPrefix(s, "- ") || strings.HasPrefix(s, "* ") {
		s = strings.TrimSpace(s[2:])
	}
	return s
}
