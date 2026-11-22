package ctxengine

import (
	"encoding/json"
	"strings"
	"testing"

	"gocode/internal/config"
	"gocode/internal/llm"
	"gocode/internal/session"
)

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func configOptimized() config.PolicyConfig { return config.OptimizedPolicy() }

func TestCompressPreservesToolPairing(t *testing.T) {
	conv := NewConversation("do the task")
	for i := 0; i < 6; i++ {
		conv.AppendAssistant(&llm.Response{
			Content:   "step",
			ToolCalls: []llm.ToolCall{{ID: "c", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}},
		})
		conv.AppendToolResults([]llm.ToolResult{{ToolCallID: "c", Name: "read_file", Content: "file line 1\nfile line 2"}})
	}
	before := conv.EstimatedTokens()
	state := session.New("r", "i", "task")
	res := conv.Compress(state.Snapshot(), 2)
	if res.DroppedMessages == 0 {
		t.Fatal("expected compression to drop messages")
	}
	if len(conv.Messages) == 0 || conv.Messages[0].Role != llm.RoleAssistant {
		t.Fatalf("kept history must start with an assistant turn, got %+v", conv.Messages[0])
	}
	// The first kept message must carry tool calls because the next message is
	// its tool result.
	if len(conv.Messages[0].ToolCalls) == 0 || len(conv.Messages[1].ToolResults) == 0 {
		t.Fatalf("tool call/result pairing broken: %+v", conv.Messages[:2])
	}
	if conv.Memory == "" {
		t.Fatal("expected a compressed memory summary")
	}
	after := conv.EstimatedTokens()
	if after >= before {
		t.Fatalf("expected token reduction: before=%d after=%d", before, after)
	}
}

func TestBuildSystemLayers(t *testing.T) {
	state := session.New("r", "i", "task")
	state.RecordRead("pkg/a.go", 1, 20, 2)
	state.RecordEdit("pkg/a.go", "edit_file", 1, 1, 3)
	state.RecordCommand("go test ./...", 0, false, true, 4, 0)
	text := BuildSystem(SystemInput{
		Policy:   configOptimized(),
		State:    state.Snapshot(),
		Phase:    "verify",
		EnvKind:  "local",
		EnvRoot:  "/repo",
		OS:       "linux",
		RepoMap:  "d pkg/\n",
		TestHint: "go test ./...",
	})
	if !contains(text, "## Session knowledge") {
		t.Fatal("missing session knowledge layer")
	}
	if !contains(text, "Files already read") {
		t.Fatal("missing read facts")
	}
	if !contains(text, "VERIFICATION REQUIRED") {
		t.Fatal("missing verification gate instruction")
	}
	if !contains(text, "## Phase: verify") {
		t.Fatal("missing phase layer")
	}
}
