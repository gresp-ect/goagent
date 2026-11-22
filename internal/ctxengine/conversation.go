package ctxengine

import (
	"fmt"
	"strings"

	"gocode/internal/llm"
	"gocode/internal/session"
)

// Conversation is the mutable message history plus the compressed memory of
// older steps.
type Conversation struct {
	TaskPrompt string
	Memory     string
	Messages   []llm.Message
}

// NewConversation starts a conversation with the task prompt.
func NewConversation(taskPrompt string) *Conversation {
	return &Conversation{TaskPrompt: taskPrompt}
}

// AppendAssistant records a model turn.
func (c *Conversation) AppendAssistant(resp *llm.Response) {
	if resp == nil {
		return
	}
	msg := llm.Message{Role: llm.RoleAssistant, Content: resp.Content}
	for _, tc := range resp.ToolCalls {
		msg.ToolCalls = append(msg.ToolCalls, tc)
	}
	if strings.TrimSpace(msg.Content) == "" && len(msg.ToolCalls) == 0 {
		return
	}
	c.Messages = append(c.Messages, msg)
}

// AppendToolResults records observations for the preceding tool calls.
func (c *Conversation) AppendToolResults(results []llm.ToolResult) {
	if len(results) == 0 {
		return
	}
	c.Messages = append(c.Messages, llm.Message{Role: llm.RoleUser, ToolResults: results})
}

// AppendUser adds a user-role instruction (nudge).
func (c *Conversation) AppendUser(content string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	c.Messages = append(c.Messages, llm.Message{Role: llm.RoleUser, Content: content})
}

// RequestMessages returns the task + memory + recent history.
func (c *Conversation) RequestMessages() []llm.Message {
	return BuildMessages(c.TaskPrompt, c.Memory, c.Messages)
}

// EstimatedTokens estimates the current request size (messages only).
func (c *Conversation) EstimatedTokens() int {
	return EstimateMessages(c.RequestMessages())
}

// CompressionResult describes what compression did.
type CompressionResult struct {
	DroppedMessages int
	MemoryChars     int
	TokensBefore    int
	TokensAfter     int
}

// Compress summarizes all but the most recent keepSteps tool-calling steps
// into Memory and removes them from the verbatim history.
func (c *Conversation) Compress(state session.Snapshot, keepSteps int) CompressionResult {
	res := CompressionResult{TokensBefore: c.EstimatedTokens()}
	if keepSteps < 1 {
		keepSteps = 1
	}
	// Find the boundary: the oldest of the keepSteps most recent assistant
	// turns. Cutting at the assistant message itself keeps its tool calls
	// paired with the following tool-result message.
	seen := 0
	cut := 0
	for i := len(c.Messages) - 1; i >= 0; i-- {
		if c.Messages[i].Role == llm.RoleAssistant {
			seen++
			if seen == keepSteps {
				cut = i
				break
			}
		}
	}
	if cut <= 0 || cut >= len(c.Messages) {
		res.TokensAfter = res.TokensBefore
		return res
	}
	dropped := c.Messages[:cut]
	summary := summarizeMessages(dropped)
	if summary != "" {
		summary += "\n- older tool outputs were compressed; re-read a file if you need its exact text"
		c.Memory = mergeMemory(c.Memory, summary, 50, 4500)
	}
	c.Messages = append([]llm.Message(nil), c.Messages[cut:]...)
	res.DroppedMessages = len(dropped)
	res.MemoryChars = len(c.Memory)
	res.TokensAfter = c.EstimatedTokens()
	return res
}

// ForceFit repeatedly compresses until the request fits budget, or only the
// minimum window remains. It returns the last compression result.
func (c *Conversation) ForceFit(state session.Snapshot, keepSteps, budget int) CompressionResult {
	var last CompressionResult
	for c.EstimatedTokens() > budget && keepSteps > 1 {
		keepSteps = keepSteps / 2
		if keepSteps < 1 {
			keepSteps = 1
		}
		last = c.Compress(state, keepSteps)
		if last.DroppedMessages == 0 {
			break
		}
	}
	return last
}

func summarizeMessages(msgs []llm.Message) string {
	var bullets []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		bullets = append(bullets, "- "+s)
	}
	for _, m := range msgs {
		switch m.Role {
		case llm.RoleAssistant:
			if text := firstLine(m.Content); text != "" {
				add("assistant: " + truncate(text, 180))
			}
			for _, tc := range m.ToolCalls {
				add("requested tool `" + tc.Name + "` with " + truncate(string(tc.Input), 140))
			}
		case llm.RoleUser:
			if len(m.ToolResults) == 0 && strings.TrimSpace(m.Content) != "" {
				add("instruction: " + truncate(firstLine(m.Content), 160))
				continue
			}
			for _, tr := range m.ToolResults {
				add(summarizeToolResult(tr))
			}
		}
	}
	if len(bullets) > 40 {
		bullets = append([]string{"- (earlier steps omitted)"}, bullets[len(bullets)-40:]...)
	}
	return strings.Join(bullets, "\n")
}

func summarizeToolResult(tr llm.ToolResult) string {
	content := strings.TrimSpace(tr.Content)
	status := "ok"
	if tr.IsError {
		status = "ERROR"
	}
	name := tr.Name
	if name == "" {
		name = "tool"
	}
	head := firstLine(content)
	if len(content) > 0 && (tr.IsError || strings.Contains(strings.ToLower(content), "error") || strings.Contains(content, "FAIL")) {
		if key := firstInterestingLine(content); key != "" {
			head = key
		}
	}
	return fmt.Sprintf("%s result [%s]: %s", name, status, truncate(head, 240))
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

func firstInterestingLine(s string) string {
	needles := []string{"error", "Error", "ERROR", "FAIL", "panic", "Traceback", "exception", "exit code", "not found", "cannot", "undefined"}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		for _, needle := range needles {
			if strings.Contains(line, needle) {
				return truncate(line, 240)
			}
		}
	}
	return ""
}

func mergeMemory(old, summary string, maxBullets, maxChars int) string {
	var merged []string
	seen := map[string]bool{}
	for _, block := range []string{old, summary} {
		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || seen[line] {
				continue
			}
			seen[line] = true
			merged = append(merged, line)
		}
	}
	var kept []string
	for _, line := range merged {
		if !strings.HasPrefix(line, "- ") {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) > maxBullets {
		kept = append([]string{"- (earlier progress omitted)"}, kept[len(kept)-maxBullets:]...)
	}
	out := strings.Join(kept, "\n")
	if len(out) > maxChars {
		out = "…" + out[len(out)-maxChars:]
		if i := strings.IndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
		out = "- (older details trimmed)\n" + out
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
