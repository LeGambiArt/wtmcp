package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/LeGambiArt/wtmcp/internal/audit"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
)

// TestDisabledPluginReasonScrubbed is a regression test for secrets in a
// plugin's init error text (the disabled reason) reaching plugin_list and
// the [DISABLED] stub description unscrubbed, while the stub's call result
// was already scrubbed.
func TestDisabledPluginReasonScrubbed(t *testing.T) {
	const jwt = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	auditor, err := audit.New(audit.Config{LogFile: filepath.Join(t.TempDir(), "audit.log")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = auditor.Close() })

	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("gamma", &plugin.Manifest{
		Name:  "gamma",
		Tools: []plugin.ToolDef{{Name: "gamma_op", Description: "Op", Access: "read", Visibility: "primary"}},
	})
	mgr.SetDisabledPlugin("gamma", "init failed: auth rejected "+jwt)

	cfg := config.DefaultConfig()
	cfg.Tools.Discovery = "full"
	srv, _ := New("test", mgr, cfg, NewToolIndex(mgr, false), nil, auditor, nil, nil, true)
	s := &mcpServerWithInit{srv: srv}
	s.initialize(t)
	ctx := context.Background()

	body := s.callToolText(ctx, t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"plugin_list","arguments":{}}}`)
	if strings.Contains(body, "eyJ") {
		t.Errorf("plugin_list leaked the JWT from the disabled reason: %s", body)
	}
	if !strings.Contains(body, "init failed") || !strings.Contains(body, "[REDACTED]") {
		t.Errorf("plugin_list should keep the scrubbed reason, got: %s", body)
	}

	resp := srv.HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	r, ok := resp.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("tools/list: expected JSONRPCResponse, got %T", resp)
	}
	listed, _ := json.Marshal(r.Result)
	var parsed struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(listed, &parsed); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	var found bool
	for _, tl := range parsed.Tools {
		if tl.Name != "gamma_op" {
			continue
		}
		found = true
		if strings.Contains(tl.Description, "eyJ") {
			t.Errorf("stub description leaked the JWT: %s", tl.Description)
		}
		if !strings.Contains(tl.Description, "[REDACTED]") {
			t.Errorf("stub description should carry the scrubbed reason: %s", tl.Description)
		}
	}
	if !found {
		t.Fatalf("gamma_op stub not listed: %s", listed)
	}
}
