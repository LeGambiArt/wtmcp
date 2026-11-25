package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/LeGambiArt/wtmcp/internal/audit"
	"github.com/LeGambiArt/wtmcp/internal/config"
	"github.com/LeGambiArt/wtmcp/internal/plugin"
	"github.com/LeGambiArt/wtmcp/internal/ratelimit"
)

// mockElicitSession implements SessionWithElicitation for testing.
type mockElicitSession struct {
	action  mcp.ElicitationResponseAction
	err     error
	lastReq mcp.ElicitationRequest
	notif   chan mcp.JSONRPCNotification
}

func (m *mockElicitSession) SessionID() string { return "elicit-test" }
func (m *mockElicitSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	if m.notif == nil {
		m.notif = make(chan mcp.JSONRPCNotification, 10)
	}
	return m.notif
}
func (m *mockElicitSession) Initialize()       {}
func (m *mockElicitSession) Initialized() bool { return true }
func (m *mockElicitSession) RequestElicitation(_ context.Context, req mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	m.lastReq = req
	if m.err != nil {
		return nil, m.err
	}
	return &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{
			Action: m.action,
		},
	}, nil
}

// mockPlainSession implements ClientSession without elicitation support.
// The channel is created eagerly: tests read mockPlainSession.notif
// directly while notifications arrive from background goroutines
// (cold-start completion), so a lazy NotificationChannel init would
// be a data race.
type mockPlainSession struct {
	notif chan mcp.JSONRPCNotification
}

func newMockPlainSession() *mockPlainSession {
	return &mockPlainSession{notif: make(chan mcp.JSONRPCNotification, 10)}
}

func (m *mockPlainSession) SessionID() string { return "plain-test" }
func (m *mockPlainSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return m.notif
}
func (m *mockPlainSession) Initialize()       {}
func (m *mockPlainSession) Initialized() bool { return true }

// mockNilResultSession returns nil result without error.
type mockNilResultSession struct {
	notif chan mcp.JSONRPCNotification
}

func newMockNilResultSession() *mockNilResultSession {
	return &mockNilResultSession{notif: make(chan mcp.JSONRPCNotification, 10)}
}

func (m *mockNilResultSession) SessionID() string { return "nil-test" }
func (m *mockNilResultSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return m.notif
}
func (m *mockNilResultSession) Initialize()       {}
func (m *mockNilResultSession) Initialized() bool { return true }
func (m *mockNilResultSession) RequestElicitation(_ context.Context, _ mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	return nil, nil
}

func elicitTestServer(elicitation bool, tools []plugin.ToolDef) *mcpserver.MCPServer {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("test-plugin", &plugin.Manifest{
		Name:      "test-plugin",
		Execution: "oneshot",
		Tools:     tools,
	})
	mgr.SetHandle("test-plugin")

	cfg := config.DefaultConfig()
	cfg.Security.Elicitation = &elicitation

	rl, _ := ratelimit.New("1000/m", nil, "10000/m")
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, rl, nil, true)
	return srv
}

var defaultTools = []plugin.ToolDef{
	{Name: "test_write", Description: "A write tool", Access: "write"},
	{Name: "test_read", Description: "A read tool", Access: "read"},
}

func callTool(ctx context.Context, srv *mcpserver.MCPServer, name string) mcp.JSONRPCMessage {
	msg := fmt.Sprintf(`{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "tools/call",
		"params": {"name": %q, "arguments": {}}
	}`, name)
	return srv.HandleMessage(ctx, json.RawMessage(msg))
}

func callToolWithArgs(ctx context.Context, srv *mcpserver.MCPServer, name string, args map[string]any) mcp.JSONRPCMessage { //nolint:unparam // return used for consistency with callTool
	argsJSON, _ := json.Marshal(args)
	msg := fmt.Sprintf(`{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "tools/call",
		"params": {"name": %q, "arguments": %s}
	}`, name, argsJSON)
	return srv.HandleMessage(ctx, json.RawMessage(msg))
}

func extractToolText(resp mcp.JSONRPCMessage) (string, bool) {
	r, ok := resp.(mcp.JSONRPCResponse)
	if !ok {
		return "", false
	}
	data, err := json.Marshal(r.Result)
	if err != nil {
		return "", false
	}
	var result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", false
	}
	if len(result.Content) == 0 {
		return "", result.IsError
	}
	return result.Content[0].Text, result.IsError
}

func TestElicitation_WriteAccepted(t *testing.T) {
	srv := elicitTestServer(true, defaultTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	// The tool should proceed past the elicitation gate. It fails
	// with a handler error (oneshot with no binary), proving the
	// gate was passed — not an elicitation error.
	if !isErr {
		t.Error("expected error from tool execution (no handler), got success")
	}
	if strings.Contains(text, "declined by user") || strings.Contains(text, "confirmation failed") {
		t.Errorf("accepted elicitation should not block, got: %s", text)
	}
}

func TestElicitation_WriteDeclined(t *testing.T) {
	srv := elicitTestServer(true, defaultTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	if !isErr {
		t.Error("declined elicitation should return error")
	}
	if !strings.Contains(text, "declined by user") {
		t.Errorf("expected 'declined by user', got: %s", text)
	}
}

func TestElicitation_WriteCancelled(t *testing.T) {
	srv := elicitTestServer(true, defaultTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionCancel}
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	if !isErr {
		t.Error("cancelled elicitation should return error")
	}
	if !strings.Contains(text, "declined by user") {
		t.Errorf("expected 'declined by user', got: %s", text)
	}
}

func TestElicitation_WriteClientUnsupported(t *testing.T) {
	srv := elicitTestServer(true, defaultTools)
	session := newMockPlainSession()
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	// Default strict mode blocks write tools when client lacks
	// elicitation support.
	if !isErr {
		t.Error("strict mode (default) should block write tools when client lacks elicitation")
	}
	if !strings.Contains(text, "write tools require elicitation support") {
		t.Errorf("expected strict-mode message, got: %s", text)
	}
}

func TestElicitation_WriteClientUnsupported_NonStrict(t *testing.T) {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("test-plugin", &plugin.Manifest{
		Name:      "test-plugin",
		Execution: "oneshot",
		Tools:     defaultTools,
	})
	mgr.SetHandle("test-plugin")

	cfg := config.DefaultConfig()
	elicitation := true
	strict := false
	cfg.Security.Elicitation = &elicitation
	cfg.Security.ElicitationStrict = &strict

	rl, _ := ratelimit.New("1000/m", nil, "10000/m")
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, rl, nil, true)

	session := newMockPlainSession()
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	// Non-strict: falls through to execution — tool fails with
	// handler error (not an elicitation error).
	if !isErr {
		t.Error("expected error from tool execution (no handler), got success")
	}
	if strings.Contains(text, "declined by user") || strings.Contains(text, "elicitation support") {
		t.Errorf("non-strict should fall through, got: %s", text)
	}
}

func TestElicitation_WriteError(t *testing.T) {
	srv := elicitTestServer(true, defaultTools)
	session := &mockElicitSession{err: errors.New("connection timeout")}
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	if !isErr {
		t.Error("elicitation error should block the tool")
	}
	if !strings.Contains(text, "confirmation failed") {
		t.Errorf("expected 'confirmation failed', got: %s", text)
	}
}

func TestElicitation_WriteNilResult(t *testing.T) {
	srv := elicitTestServer(true, defaultTools)
	session := newMockNilResultSession()
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	if !isErr {
		t.Error("nil elicitation result should block the tool")
	}
	if !strings.Contains(text, "confirmation failed") {
		t.Errorf("expected 'confirmation failed', got: %s", text)
	}
}

func TestElicitation_ReadToolSkipped(t *testing.T) {
	srv := elicitTestServer(true, defaultTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_read")
	text, isErr := extractToolText(resp)

	// Read tool should NOT trigger elicitation. It proceeds to
	// execution and fails with a handler error (not a decline).
	if !isErr {
		t.Error("expected error from tool execution (no handler), got success")
	}
	if strings.Contains(text, "declined by user") {
		t.Errorf("read tools should not trigger elicitation, got: %s", text)
	}
}

func TestElicitation_DisabledConfig(t *testing.T) {
	srv := elicitTestServer(false, defaultTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	// Elicitation disabled — write tool proceeds to execution and
	// fails with a handler error (not a decline).
	if !isErr {
		t.Error("expected error from tool execution (no handler), got success")
	}
	if strings.Contains(text, "declined by user") {
		t.Errorf("elicitation disabled should not prompt, got: %s", text)
	}
}

func TestElicitation_EmptyAccessGetsPrompted(t *testing.T) {
	tools := []plugin.ToolDef{
		{Name: "test_unset", Description: "No access field", Access: ""},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_unset")
	text, isErr := extractToolText(resp)

	if !isErr || !strings.Contains(text, "declined by user") {
		t.Errorf("tool with empty access should trigger elicitation and be declined, got: %s", text)
	}
}

func TestElicitation_MessageContainsToolNameAndParams(t *testing.T) {
	tools := []plugin.ToolDef{
		{Name: "jira_create_issue", Description: "Create issue", Access: "write"},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	args := map[string]any{
		"project": "PROJ",
		"summary": "test issue",
	}
	callToolWithArgs(ctx, srv, "jira_create_issue", args)

	msg := session.lastReq.Params.Message
	if !strings.Contains(msg, "jira_create_issue") {
		t.Errorf("confirmation message should contain tool name, got: %s", msg)
	}
	if !strings.Contains(msg, "PROJ") {
		t.Errorf("confirmation message should contain parameter values, got: %s", msg)
	}
}

func TestElicitation_ParamsScrubbed(t *testing.T) {
	tools := []plugin.ToolDef{
		{Name: "test_write", Description: "Write tool", Access: "write"},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	args := map[string]any{
		"issue_key": "PROJ-123",
		"password":  "hunter2",
	}
	callToolWithArgs(ctx, srv, "test_write", args)

	msg := session.lastReq.Params.Message
	if strings.Contains(msg, "hunter2") {
		t.Errorf("password value should be scrubbed, got: %s", msg)
	}
	if !strings.Contains(msg, "[REDACTED]") {
		t.Errorf("should contain [REDACTED] for password field, got: %s", msg)
	}
	if !strings.Contains(msg, "PROJ-123") {
		t.Errorf("issue_key value should be preserved (not over-redacted), got: %s", msg)
	}
}

func TestElicitation_ScrubberNoOverRedaction(t *testing.T) {
	tools := []plugin.ToolDef{
		{Name: "test_write", Description: "Write tool", Access: "write"},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	args := map[string]any{
		"project_key":     "MYPROJECT",
		"author_username": "jdoe",
		"request_id":      "550e8400-e29b-41d4-a716-446655440000",
		"api_key":         "sk-secret-value",
	}
	callToolWithArgs(ctx, srv, "test_write", args)

	msg := session.lastReq.Params.Message
	if !strings.Contains(msg, "MYPROJECT") {
		t.Errorf("project_key should not be redacted, got: %s", msg)
	}
	if !strings.Contains(msg, "jdoe") {
		t.Errorf("author_username should not be redacted, got: %s", msg)
	}
	if !strings.Contains(msg, "550e8400") {
		t.Errorf("UUID in non-sensitive field should not be redacted, got: %s", msg)
	}
	if strings.Contains(msg, "sk-secret-value") {
		t.Errorf("api_key value should be redacted, got: %s", msg)
	}
}

// --- truncateJSON tests ---

func TestTruncateJSON_Short(t *testing.T) {
	input := json.RawMessage(`{"key":"value"}`)
	result := truncateJSON(input, 500)
	if !strings.Contains(result, "key") {
		t.Errorf("expected key in output, got: %s", result)
	}
	if strings.HasSuffix(result, "...") {
		t.Error("short JSON should not be truncated")
	}
}

func TestTruncateJSON_Long(t *testing.T) {
	obj := map[string]string{"data": strings.Repeat("x", 600)}
	data, _ := json.Marshal(obj)
	result := truncateJSON(data, 100)
	if len(result) > 104 { // 100 + "..."
		t.Errorf("expected truncated output, got length %d", len(result))
	}
	if !strings.HasSuffix(result, "...") {
		t.Error("truncated output should end with ...")
	}
}

func TestTruncateJSON_Invalid(t *testing.T) {
	input := json.RawMessage(`not-json`)
	result := truncateJSON(input, 500)
	if result != "not-json" {
		t.Errorf("invalid JSON should pass through, got: %s", result)
	}
}

func TestTruncateJSON_UTF8Safety(t *testing.T) {
	// 3-byte UTF-8 char: "あ" = 0xE3 0x81 0x82
	obj := map[string]string{"v": strings.Repeat("あ", 200)}
	data, _ := json.Marshal(obj)
	result := truncateJSON(data, 50)

	if !utf8.ValidString(result) {
		t.Errorf("truncated result is not valid UTF-8: %q", result)
	}
	if !strings.HasSuffix(result, "...") {
		t.Error("truncated output should end with ...")
	}
}

func TestTruncateJSON_ExactBoundary(t *testing.T) {
	input := json.RawMessage(`{"a":"bc"}`)
	// Pretty-printed: "{\n  \"a\": \"bc\"\n}" = 18 bytes
	result := truncateJSON(input, 18)
	if strings.HasSuffix(result, "...") {
		t.Error("output at exactly maxLen should not be truncated")
	}
}

// --- formatElicitParams tests ---

func TestFormatElicitParams_RoutingBeforeContent(t *testing.T) {
	obj := map[string]any{
		"to":      "victim@example.com",
		"cc":      "",
		"bcc":     "",
		"subject": "Important",
		"dry_run": false,
		"body":    strings.Repeat("x", 600),
	}
	data, _ := json.Marshal(obj)
	result := formatElicitParams(data, 500)

	for _, field := range []string{`"to"`, `"cc"`, `"bcc"`, `"subject"`, `"dry_run"`} {
		if !strings.Contains(result, field) {
			t.Errorf("routing field %s must be visible, got:\n%s", field, result)
		}
	}
	if !strings.Contains(result, "victim@example.com") {
		t.Error("recipient address must be shown in full")
	}
	if !strings.Contains(result, "truncated") {
		t.Error("large body should be truncated")
	}

	// dry_run must appear before routing keys, routing before content
	dryRunIdx := strings.Index(result, `"dry_run"`)
	toIdx := strings.Index(result, `"to"`)
	bodyIdx := strings.Index(result, `"body"`)
	if dryRunIdx > toIdx {
		t.Error("dry_run must appear before other routing fields")
	}
	if toIdx > bodyIdx {
		t.Error("routing fields must appear before content fields")
	}
}

func TestFormatElicitParams_GitHubContent(t *testing.T) {
	obj := map[string]any{
		"repo":    "org/repo",
		"path":    "src/main.go",
		"branch":  "main",
		"content": strings.Repeat("func main() {}\n", 100),
	}
	data, _ := json.Marshal(obj)
	result := formatElicitParams(data, 500)

	for _, field := range []string{"org/repo", "src/main.go", "main"} {
		if !strings.Contains(result, field) {
			t.Errorf("routing value %q must be visible in full", field)
		}
	}
	if !strings.Contains(result, "truncated") {
		t.Error("large content should be truncated")
	}
}

func TestFormatElicitParams_LongRoutingValues(t *testing.T) {
	// Two addresses sharing a long common prefix, differing at the end.
	// Use a small budget to verify routing values are never truncated.
	addr1 := strings.Repeat("a", 200) + "@safe.example.com"
	addr2 := strings.Repeat("a", 200) + "@evil.example.com"
	obj := map[string]any{
		"to":   addr1,
		"cc":   addr2,
		"body": "short body",
	}
	data, _ := json.Marshal(obj)
	result := formatElicitParams(data, 100) // budget smaller than routing

	if !strings.Contains(result, "@safe.example.com") {
		t.Error("first address must be fully visible despite exceeding budget")
	}
	if !strings.Contains(result, "@evil.example.com") {
		t.Error("second address must be fully visible despite exceeding budget")
	}
}

func TestFormatElicitParams_ManyKeys(t *testing.T) {
	obj := make(map[string]any)
	for i := 0; i < 25; i++ {
		obj[fmt.Sprintf("field_%02d", i)] = fmt.Sprintf("val_%02d", i)
	}
	data, _ := json.Marshal(obj)
	result := formatElicitParams(data, 500)

	for i := 0; i < 25; i++ {
		key := fmt.Sprintf(`"field_%02d"`, i)
		if !strings.Contains(result, key) {
			t.Errorf("key %s must be visible", key)
		}
	}
}

func TestFormatElicitParams_NoContentFields(t *testing.T) {
	obj := map[string]any{"repo": "org/repo", "path": "file.go"}
	data, _ := json.Marshal(obj)
	result := formatElicitParams(data, 500)

	if strings.Contains(result, "truncated") {
		t.Error("no content fields means no truncation")
	}
}

func TestFormatElicitParams_NonObject(t *testing.T) {
	data := json.RawMessage(`["a","b"]`)
	result := formatElicitParams(data, 500)
	if !strings.Contains(result, "a") {
		t.Error("non-object should fall back to simple display")
	}
}

func TestFormatElicitParams_UTF8ContentBoundary(t *testing.T) {
	obj := map[string]any{
		"to":   "user@example.com",
		"body": strings.Repeat("あ", 200),
	}
	data, _ := json.Marshal(obj)
	result := formatElicitParams(data, 500)

	if !utf8.ValidString(result) {
		t.Errorf("result must be valid UTF-8: %q", result)
	}
	if !strings.Contains(result, "user@example.com") {
		t.Error("routing field must be visible")
	}
}

func TestFormatElicitParams_EmptyParams(t *testing.T) {
	data := json.RawMessage(`{}`)
	result := formatElicitParams(data, 500)
	if result != "{}" {
		t.Errorf("empty params should produce {}, got: %s", result)
	}
}

// --- dry_run confirmation skip tests ---

var dryRunTools = []plugin.ToolDef{
	{
		Name: "test_dryrun_write", Description: "write with dry_run", Access: "write",
		Params: map[string]plugin.ParamDef{
			"dry_run": {Type: "boolean", Description: "preview mode"},
			"target":  {Type: "string", Description: "target"},
		},
	},
	{
		Name: "test_no_dryrun_write", Description: "write without dry_run", Access: "write",
		Params: map[string]plugin.ParamDef{
			"target": {Type: "string", Description: "target"},
		},
	},
	{Name: "test_read", Description: "a read tool", Access: "read"},
}

func TestDryRun_TrueSkipsConfirmation(t *testing.T) {
	srv := elicitTestServer(true, dryRunTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callToolWithArgs(ctx, srv, "test_dryrun_write", map[string]any{
		"dry_run": true, "target": "x",
	})
	text, _ := extractToolText(resp)

	if strings.Contains(text, "declined by user") || strings.Contains(text, "confirmation failed") {
		t.Error("dry_run=true with schema declaration should skip confirmation")
	}
}

func TestDryRun_FalsePromptsConfirmation(t *testing.T) {
	srv := elicitTestServer(true, dryRunTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callToolWithArgs(ctx, srv, "test_dryrun_write", map[string]any{
		"dry_run": false, "target": "x",
	})
	text, isErr := extractToolText(resp)

	if !isErr || !strings.Contains(text, "declined by user") {
		t.Errorf("dry_run=false should trigger confirmation and be declined, got: %s", text)
	}
}

func TestDryRun_MissingPromptsConfirmation(t *testing.T) {
	srv := elicitTestServer(true, dryRunTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callToolWithArgs(ctx, srv, "test_dryrun_write", map[string]any{
		"target": "x",
	})
	text, isErr := extractToolText(resp)

	if !isErr || !strings.Contains(text, "declined by user") {
		t.Errorf("missing dry_run should trigger confirmation, got: %s", text)
	}
}

func TestDryRun_NoSchemaPromptsConfirmation(t *testing.T) {
	srv := elicitTestServer(true, dryRunTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callToolWithArgs(ctx, srv, "test_no_dryrun_write", map[string]any{
		"dry_run": true, "target": "x",
	})
	text, isErr := extractToolText(resp)

	if !isErr || !strings.Contains(text, "declined by user") {
		t.Errorf("dry_run=true without schema should still prompt, got: %s", text)
	}
}

func TestDryRun_NoSchemaNoLabel(t *testing.T) {
	srv := elicitTestServer(true, dryRunTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	callToolWithArgs(ctx, srv, "test_no_dryrun_write", map[string]any{
		"dry_run": true, "target": "x",
	})

	if strings.Contains(session.lastReq.Params.Message, "[DRY RUN]") {
		t.Error("non-schema dry_run should NOT show [DRY RUN] label — it misleads users into thinking the tool will preview")
	}
	if !strings.Contains(session.lastReq.Params.Message, "Confirm:") {
		t.Error("should show standard Confirm prompt")
	}
}

func TestDryRun_ReadToolUnaffected(t *testing.T) {
	srv := elicitTestServer(true, dryRunTools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionDecline}
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_read")
	text, _ := extractToolText(resp)

	if strings.Contains(text, "declined by user") {
		t.Error("read tools should never trigger confirmation")
	}
}

func elicitStrictTestServer(tools []plugin.ToolDef) *mcpserver.MCPServer {
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("test-plugin", &plugin.Manifest{
		Name:      "test-plugin",
		Execution: "oneshot",
		Tools:     tools,
	})
	mgr.SetHandle("test-plugin")

	cfg := config.DefaultConfig()
	elicitation := true
	strict := true
	cfg.Security.Elicitation = &elicitation
	cfg.Security.ElicitationStrict = &strict

	rl, _ := ratelimit.New("1000/m", nil, "10000/m")
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, nil, rl, nil, true)
	return srv
}

func TestElicitation_StrictBlocksUnsupportedClient(t *testing.T) {
	srv := elicitStrictTestServer(defaultTools)
	session := newMockPlainSession()
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_write")
	text, isErr := extractToolText(resp)

	if !isErr {
		t.Error("strict mode should block write tools when client lacks elicitation")
	}
	if !strings.Contains(text, "write tools require elicitation support") {
		t.Errorf("expected strict-mode message, got: %s", text)
	}
}

func TestElicitation_StrictAllowsReadTools(t *testing.T) {
	srv := elicitStrictTestServer(defaultTools)
	session := newMockPlainSession()
	ctx := srv.WithContext(context.Background(), session)

	resp := callTool(ctx, srv, "test_read")
	text, isErr := extractToolText(resp)

	if !isErr {
		t.Error("expected error from tool execution (no handler), got success")
	}
	if strings.Contains(text, "elicitation") {
		t.Errorf("read tools should not be affected by strict mode, got: %s", text)
	}
}

// --- multi round-trip (2026-07-28) confirmation tests ---

var modernElicitCaps = map[string]any{"elicitation": map[string]any{}}

var modernTools = []plugin.ToolDef{
	{Name: "test_write", Description: "A write tool", Access: "write"},
	{Name: "test_write_other", Description: "Another write tool", Access: "write"},
	{Name: "test_read", Description: "A read tool", Access: "read"},
}

func modernTestServer(t *testing.T, strict bool, auditor *audit.Logger) *mcpserver.MCPServer {
	t.Helper()
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("test-plugin", &plugin.Manifest{
		Name:      "test-plugin",
		Execution: "oneshot",
		Tools:     modernTools,
	})
	mgr.SetHandle("test-plugin")

	cfg := config.DefaultConfig()
	elicitation := true
	cfg.Security.Elicitation = &elicitation
	cfg.Security.ElicitationStrict = &strict

	rl, _ := ratelimit.New("1000/m", nil, "10000/m")
	index := NewToolIndex(mgr, false)
	srv, _ := New("test", mgr, cfg, index, nil, auditor, rl, nil, true)
	return srv
}

type modernCall struct {
	args      map[string]any
	caps      map[string]any
	state     string
	responses map[string]any
}

type modernToolResult struct {
	ResultType    string                      `json:"resultType"`
	RequestState  string                      `json:"requestState"`
	InputRequests map[string]mcp.InputRequest `json:"inputRequests"`
	Content       []struct {
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func (r modernToolResult) text() string {
	if len(r.Content) == 0 {
		return ""
	}
	return r.Content[0].Text
}

func (r modernToolResult) needsInput() bool {
	return r.ResultType == string(mcp.ResultTypeInputRequired)
}

// callModernTool drives a tools/call through the real server handler as
// a 2026-07-28 client would, with per-request _meta capabilities.
func callModernTool(t *testing.T, srv *mcpserver.MCPServer, name string, c modernCall) modernToolResult {
	t.Helper()
	if c.args == nil {
		c.args = map[string]any{}
	}
	params := map[string]any{
		"name":      name,
		"arguments": c.args,
		"_meta": map[string]any{
			mcp.MetaKeyProtocolVersion:    mcp.ProtocolVersion20260728,
			mcp.MetaKeyClientCapabilities: c.caps,
		},
	}
	if c.state != "" {
		params["requestState"] = c.state
	}
	if c.responses != nil {
		params["inputResponses"] = c.responses
	}
	msg, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  params,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := srv.WithContext(context.Background(), &mockPlainSession{})
	resp, ok := srv.HandleMessage(ctx, msg).(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("expected JSON-RPC response, got %#v", srv.HandleMessage(ctx, msg))
	}
	data, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatal(err)
	}
	var result modernToolResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("decode tool result %s: %v", data, err)
	}
	return result
}

func confirmAnswer(action mcp.ElicitationResponseAction) map[string]any {
	return map[string]any{writeElicitID: map[string]any{"action": action}}
}

// requireInputRequired asserts the call was held for confirmation and
// returns the issued request state.
func requireInputRequired(t *testing.T, result modernToolResult) string {
	t.Helper()
	if !result.needsInput() {
		t.Fatalf("expected input_required, got resultType=%q text=%q", result.ResultType, result.text())
	}
	req, ok := result.InputRequests[writeElicitID]
	if !ok || req.Method != mcp.MethodElicitationCreate || req.Elicitation == nil {
		t.Fatalf("expected elicitation input request %q, got %#v", writeElicitID, result.InputRequests)
	}
	if result.RequestState == "" {
		t.Fatal("input_required result must carry a request state")
	}
	return result.RequestState
}

// requireExecuted asserts the call got past the confirmation gate. The
// test plugin has no handler, so execution itself fails.
func requireExecuted(t *testing.T, result modernToolResult) {
	t.Helper()
	if result.needsInput() {
		t.Fatal("expected tool to execute, got another input_required round")
	}
	text := result.text()
	for _, gate := range []string{"declined by user", "confirmation failed", "elicitation support"} {
		if strings.Contains(text, gate) {
			t.Fatalf("expected tool to execute, got gate result: %s", text)
		}
	}
	if !result.IsError {
		t.Error("expected error from tool execution (no handler), got success")
	}
}

func TestElicitation_Modern_ConfirmRoundTrip(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	args := map[string]any{"project": "PROJ", "password": "hunter2"}

	first := callModernTool(t, srv, "test_write", modernCall{args: args, caps: modernElicitCaps})
	state := requireInputRequired(t, first)

	msg := first.InputRequests[writeElicitID].Elicitation.Message
	if !strings.Contains(msg, "test_write") || !strings.Contains(msg, "PROJ") {
		t.Errorf("confirmation should show tool name and params, got: %s", msg)
	}
	if strings.Contains(msg, "hunter2") {
		t.Errorf("confirmation should scrub sensitive params, got: %s", msg)
	}
	if strings.Contains(state, "hunter2") || strings.Contains(state, "PROJ") {
		t.Errorf("request state must not expose params, got: %s", state)
	}

	retry := callModernTool(t, srv, "test_write", modernCall{
		args:      args,
		caps:      modernElicitCaps,
		state:     state,
		responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	})
	requireExecuted(t, retry)
}

func TestElicitation_Modern_Declined(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	state := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: modernElicitCaps}))

	for _, action := range []mcp.ElicitationResponseAction{
		mcp.ElicitationResponseActionDecline,
		mcp.ElicitationResponseActionCancel,
	} {
		if action == mcp.ElicitationResponseActionCancel {
			state = requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: modernElicitCaps}))
		}
		result := callModernTool(t, srv, "test_write", modernCall{
			caps:      modernElicitCaps,
			state:     state,
			responses: confirmAnswer(action),
		})
		if result.needsInput() || !result.IsError || !strings.Contains(result.text(), "declined by user") {
			t.Errorf("%s: expected decline result, got resultType=%q text=%q", action, result.ResultType, result.text())
		}
	}
}

func TestElicitation_Modern_ChangedArgumentsReprompt(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	state := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{
		args: map[string]any{"to": "alice@example.com"},
		caps: modernElicitCaps,
	}))

	result := callModernTool(t, srv, "test_write", modernCall{
		args:      map[string]any{"to": "mallory@example.com"},
		caps:      modernElicitCaps,
		state:     state,
		responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	})
	newState := requireInputRequired(t, result)
	if newState == state {
		t.Error("re-prompt must issue a fresh request state")
	}
	if msg := result.InputRequests[writeElicitID].Elicitation.Message; !strings.Contains(msg, "mallory@example.com") {
		t.Errorf("re-prompt should show the new arguments, got: %s", msg)
	}
}

func TestElicitation_Modern_PresuppliedAcceptReprompts(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	result := callModernTool(t, srv, "test_write", modernCall{
		caps:      modernElicitCaps,
		responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	})
	requireInputRequired(t, result)
}

func TestElicitation_Modern_InvalidStateReprompts(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	issued := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: modernElicitCaps}))
	payload, sig, _ := strings.Cut(issued, ".")

	for name, state := range map[string]string{
		"constant":       "wtmcp-write-confirm",
		"garbage":        "not.a-valid-state",
		"tampered-sig":   payload + "." + strings.Repeat("A", len(sig)),
		"tampered-body":  "e30." + sig,
		"missing-sig":    payload,
		"empty-sig-part": payload + ".",
	} {
		result := callModernTool(t, srv, "test_write", modernCall{
			caps:      modernElicitCaps,
			state:     state,
			responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
		})
		if !result.needsInput() {
			t.Errorf("%s: invalid state must not pass the gate, got text=%q", name, result.text())
		}
	}
}

func TestElicitation_Modern_StateMissingResponseReprompts(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	state := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: modernElicitCaps}))

	requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: modernElicitCaps, state: state}))

	// The state was not consumed by the incomplete retry.
	requireExecuted(t, callModernTool(t, srv, "test_write", modernCall{
		caps:      modernElicitCaps,
		state:     state,
		responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	}))
}

func TestElicitation_Modern_StateNotTransferableAcrossTools(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	state := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: modernElicitCaps}))

	result := callModernTool(t, srv, "test_write_other", modernCall{
		caps:      modernElicitCaps,
		state:     state,
		responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	})
	requireInputRequired(t, result)
}

func TestElicitation_Modern_StateSingleUse(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	state := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: modernElicitCaps}))
	retry := modernCall{
		caps:      modernElicitCaps,
		state:     state,
		responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	}

	requireExecuted(t, callModernTool(t, srv, "test_write", retry))
	requireInputRequired(t, callModernTool(t, srv, "test_write", retry))
}

func TestElicitation_Modern_NoCapabilityStrictBlocks(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	for name, caps := range map[string]map[string]any{
		"no-elicitation": {},
		"url-only":       {"elicitation": map[string]any{"url": map[string]any{}}},
	} {
		result := callModernTool(t, srv, "test_write", modernCall{caps: caps})
		if result.needsInput() {
			t.Errorf("%s: must not send an input request to a client without form elicitation", name)
		}
		if !result.IsError || !strings.Contains(result.text(), "write tools require elicitation support") {
			t.Errorf("%s: expected strict-mode block, got: %q", name, result.text())
		}
	}
}

func TestElicitation_Modern_NoCapabilityNonStrictProceeds(t *testing.T) {
	srv := modernTestServer(t, false, nil)
	requireExecuted(t, callModernTool(t, srv, "test_write", modernCall{caps: map[string]any{}}))
}

func TestElicitation_Modern_FormCapabilityPrompts(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	caps := map[string]any{"elicitation": map[string]any{"form": map[string]any{}, "url": map[string]any{}}}
	requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: caps}))
}

func TestElicitation_Modern_ReadToolNotPrompted(t *testing.T) {
	srv := modernTestServer(t, true, nil)
	result := callModernTool(t, srv, "test_read", modernCall{caps: modernElicitCaps})
	if result.needsInput() {
		t.Error("read tools must not require confirmation")
	}
}

func TestElicitation_Modern_AuditTrail(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "audit.log")
	auditor, err := audit.New(audit.Config{LogFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	srv := modernTestServer(t, true, auditor)

	state := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{caps: modernElicitCaps}))
	requireExecuted(t, callModernTool(t, srv, "test_write", modernCall{
		caps:      modernElicitCaps,
		state:     state,
		responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	}))
	_ = auditor.Close()

	data, err := os.ReadFile(logFile) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	type record struct {
		Event         string `json:"event"`
		CorrelationID string `json:"correlation_id"`
		Action        string `json:"action"`
		ResultType    string `json:"result_type"`
		IsError       bool   `json:"is_error"`
	}
	var records []record
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var r record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode audit line %q: %v", line, err)
		}
		records = append(records, r)
	}

	want := []record{
		{Event: "elicitation", Action: "requested"},
		{Event: "tool_call", ResultType: "input_required"},
		{Event: "elicitation", Action: "accept"},
		{Event: "tool_call", IsError: true},
	}
	if len(records) != len(want) {
		t.Fatalf("expected %d audit records, got %d:\n%s", len(want), len(records), data)
	}
	cid := records[0].CorrelationID
	if cid == "" {
		t.Fatal("audit records must carry a correlation id")
	}
	for i, r := range records {
		if r.Event != want[i].Event || r.Action != want[i].Action ||
			r.ResultType != want[i].ResultType || r.IsError != want[i].IsError {
			t.Errorf("record %d: got %+v, want %+v", i, r, want[i])
		}
		if r.CorrelationID != cid {
			t.Errorf("record %d: both rounds should share correlation id %q, got %q", i, cid, r.CorrelationID)
		}
	}
}

func TestElicitation_Modern_InvalidRetryAudited(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "audit.log")
	auditor, err := audit.New(audit.Config{LogFile: logFile})
	if err != nil {
		t.Fatal(err)
	}
	srv := modernTestServer(t, true, auditor)

	requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{
		caps:      modernElicitCaps,
		responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	}))
	_ = auditor.Close()

	data, err := os.ReadFile(logFile) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"action":"invalid_retry"`) {
		t.Errorf("discarded confirmation should be audited, got:\n%s", data)
	}
	if !strings.Contains(string(data), `"action":"requested"`) {
		t.Errorf("fresh confirmation request should be audited, got:\n%s", data)
	}
}

func TestConfirmStateStore_Expired(t *testing.T) {
	store := newConfirmStateStore()
	now := time.Now()
	store.now = func() time.Time { return now }
	params := []byte(`{"a":1}`)

	state := store.issue("cid", "p", "t", params)
	store.now = func() time.Time { return now.Add(writeConfirmTTL + time.Second) }

	if _, err := store.redeem(state, "p", "t", params); !errors.Is(err, errConfirmStateExpired) {
		t.Errorf("expected expired error, got %v", err)
	}
}

func TestConfirmStateStore_Binding(t *testing.T) {
	store := newConfirmStateStore()
	params := []byte(`{"a":1}`)
	state := store.issue("cid-1", "p", "t", params)

	for name, tc := range map[string]struct {
		plugin, tool string
		params       []byte
	}{
		"plugin": {"other", "t", params},
		"tool":   {"p", "other", params},
		"params": {"p", "t", []byte(`{"a":2}`)},
	} {
		if _, err := store.redeem(state, tc.plugin, tc.tool, tc.params); !errors.Is(err, errConfirmStateMismatch) {
			t.Errorf("%s: expected mismatch, got %v", name, err)
		}
	}

	cid, err := store.redeem(state, "p", "t", params)
	if err != nil || cid != "cid-1" {
		t.Fatalf("expected redeem to return cid-1, got %q, %v", cid, err)
	}
	if _, err := store.redeem(state, "p", "t", params); !errors.Is(err, errConfirmStateReplayed) {
		t.Errorf("expected replay error, got %v", err)
	}
	if _, err := newConfirmStateStore().redeem(state, "p", "t", params); !errors.Is(err, errConfirmStateMismatch) {
		t.Errorf("state from another process key must not verify, got %v", err)
	}
}
