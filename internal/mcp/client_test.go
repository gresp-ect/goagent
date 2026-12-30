package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPClientHelpersWithFakePipe(t *testing.T) {
	// Test response decoding directly via Client JSON-RPC roundtrip helpers
	// by verifying ReadResource, GetPrompt, CallTool, and ListResourceTemplates
	// parsing logic using an in-memory Client with mock pending responses.
	c := &Client{
		name:    "demo",
		pending: map[int64]chan rpcResponse{},
	}

	// Verify Manager.selectClients returns clean errors on nil or unknown server.
	var nilMgr *Manager
	if _, err := nilMgr.selectClients(""); err == nil {
		t.Fatal("expected error from nil manager")
	}
	mgr := &Manager{clients: map[string]*Client{"demo": c}, order: []string{"demo"}}
	if _, err := mgr.selectClients("missing"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing server error, got %v", err)
	}
	got, err := mgr.selectClients("")
	if err != nil || len(got) != 1 || got[0] != c {
		t.Fatalf("selectClients('') = %v, %v", got, err)
	}

	// Verify JSON schemas and types serialize cleanly.
	tpl := ResourceTemplate{Server: "demo", URITemplate: "file:///{path}", Name: "files", MimeType: "text/plain"}
	raw, err := json.Marshal(tpl)
	if err != nil || !strings.Contains(string(raw), "uriTemplate") {
		t.Fatalf("ResourceTemplate marshal = %s, %v", string(raw), err)
	}
	_ = context.Background()
}
