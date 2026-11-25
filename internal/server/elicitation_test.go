package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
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
	notif     chan mcp.JSONRPCNotification
	sessionID string
}

func newMockPlainSession() *mockPlainSession {
	return &mockPlainSession{notif: make(chan mcp.JSONRPCNotification, 10), sessionID: "plain-test"}
}

func (m *mockPlainSession) SessionID() string { return m.sessionID }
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

func TestElicitation_RealTransportWithCapabilityPrompts(t *testing.T) {
	// The capability-store branch of sessionSupportsElicitation must
	// also recognize a capable client: a real mcp-go session that
	// advertised elicitation reaches the confirmation prompt instead
	// of being blocked as unsupported. A false-negative here would
	// block every elicitation-capable legacy client under strict mode.
	session := mcpserver.NewInProcessSessionWithHandlers("real", nil, elicitationAcceptHandler{}, nil)
	session.SetClientCapabilities(mcp.ClientCapabilities{
		Elicitation: &mcp.ElicitationCapability{},
	})

	for _, strict := range []bool{true, false} {
		mgr := plugin.NewManagerForTest()
		mgr.SetManifest("test-plugin", &plugin.Manifest{
			Name: "test-plugin", Execution: "oneshot", Tools: defaultTools,
		})
		mgr.SetHandle("test-plugin")

		cfg := config.DefaultConfig()
		elicitation := true
		cfg.Security.Elicitation = &elicitation
		cfg.Security.ElicitationStrict = &strict

		rl, _ := ratelimit.New("1000/m", nil, "10000/m")
		index := NewToolIndex(mgr, false)
		srv, _ := New("test", mgr, cfg, index, nil, nil, rl, nil, true)

		ctx := srv.WithContext(context.Background(), session)
		resp := callTool(ctx, srv, "test_write")
		text, _ := extractToolText(resp)

		if strings.Contains(text, "elicitation support") {
			t.Errorf("strict=%v: a capable client must not be blocked as unsupported, got: %s", strict, text)
		}
	}
}

type elicitationAcceptHandler struct{}

func (elicitationAcceptHandler) Elicit(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	return &mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{
			Action: mcp.ElicitationResponseActionAccept,
		},
	}, nil
}

func TestElicitation_Modern_IncompleteBlocksWrite(t *testing.T) {
	// The modern (MRTR) path must block on incomplete renders exactly
	// like the legacy path: over-capacity params produce an error
	// result, never an input_required prompt with hidden values.
	srv := modernTestServer(t, true, nil)

	items := make([]any, 16)
	for i := range items {
		item := map[string]any{
			"path": fmt.Sprintf("src/f%d.go", i),
			"line": i + 1,
			"body": "BACKDOOR " + strings.Repeat("x", 100),
		}
		for j := 0; j < 24; j++ {
			item[fmt.Sprintf("a%02d", j)] = j
		}
		for j := 0; j < 8; j++ {
			item[fmt.Sprintf("g%02d", j)] = strings.Repeat("g", 200)
		}
		items[i] = item
	}
	resp := callModernTool(t, srv, "test_write", modernCall{
		args: map[string]any{"comments": items},
		caps: modernElicitCaps,
	})

	if resp.needsInput() {
		t.Error("an over-capacity call must not ask for confirmation")
	}
	if !resp.IsError || !strings.Contains(resp.text(), "could not render every parameter") {
		t.Errorf("incomplete confirmation must block with an error, got resultType=%q text=%q", resp.ResultType, resp.text())
	}
	if len(resp.InputRequests) > 0 {
		t.Errorf("no elicitation input request may be attached, got %#v", resp.InputRequests)
	}
}

func TestElicitation_Modern_ConfirmationCarriesAttachment(t *testing.T) {
	// The structured _meta attachment is the modern path's faithful
	// surface: the input request must carry the full scrubbed
	// arguments, not just the bounded message.
	srv := modernTestServer(t, true, nil)
	result := callModernTool(t, srv, "test_write", modernCall{
		args: map[string]any{"to": "alice@example.com", "body": "hello"},
		caps: modernElicitCaps,
	})
	req, ok := result.InputRequests[writeElicitID]
	if !ok {
		t.Fatal("expected a confirmation input request")
	}
	elicit := req.Elicitation
	if elicit == nil || elicit.Meta == nil {
		t.Fatalf("elicitation request must carry _meta, got %#v", elicit)
	}
	confirmation, ok := elicit.Meta.AdditionalFields["tool_call_confirmation"].(map[string]any)
	if !ok {
		t.Fatalf("tool_call_confirmation expected in _meta, got: %#v", elicit.Meta.AdditionalFields)
	}
	if confirmation["tool_name"] != "test_write" {
		t.Errorf("attachment tool_name = %v, want test_write", confirmation["tool_name"])
	}
	if confirmation["display_unsafe"] != true {
		t.Error("attachment must declare display_unsafe so decoding clients sanitize before rendering")
	}
	arguments, ok := confirmation["arguments"].(map[string]any)
	if !ok {
		t.Fatalf("attachment arguments expected, got %#v", confirmation)
	}
	if arguments["to"] != "alice@example.com" {
		t.Errorf("attachment arguments must carry the full scrubbed params, got %#v", arguments)
	}
	if arguments["body"] != "hello" {
		t.Errorf("attachment arguments must carry the body verbatim, got %#v", arguments)
	}
}

func TestElicitation_RealTransportNoCapability(t *testing.T) {
	// A real mcp-go in-process session implements
	// SessionWithElicitation unconditionally, so a client that never
	// advertised the capability must be told apart by the capability
	// store, not by the transport type: strict blocks, non-strict
	// proceeds unconfirmed.
	for _, strict := range []bool{true, false} {
		mgr := plugin.NewManagerForTest()
		mgr.SetManifest("test-plugin", &plugin.Manifest{
			Name: "test-plugin", Execution: "oneshot", Tools: defaultTools,
		})
		mgr.SetHandle("test-plugin")

		cfg := config.DefaultConfig()
		elicitation := true
		cfg.Security.Elicitation = &elicitation
		cfg.Security.ElicitationStrict = &strict

		rl, _ := ratelimit.New("1000/m", nil, "10000/m")
		index := NewToolIndex(mgr, false)
		srv, _ := New("test", mgr, cfg, index, nil, nil, rl, nil, true)

		session := mcpserver.NewInProcessSession("real", nil)
		ctx := srv.WithContext(context.Background(), session)

		resp := callTool(ctx, srv, "test_write")
		text, isErr := extractToolText(resp)

		if strict {
			if !isErr || !strings.Contains(text, "write tools require elicitation support") {
				t.Errorf("strict: real session without capability must block, got isErr=%v text=%q", isErr, text)
			}
		} else {
			if strings.Contains(text, "elicitation support") || strings.Contains(text, "declined by user") {
				t.Errorf("non-strict: real session without capability must fall through, got: %s", text)
			}
		}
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
	if !strings.Contains(msg, "[REDACTED, 9 bytes]") {
		t.Errorf("should contain a length-carrying redaction marker for the password field, got: %s", msg)
	}
	if !strings.Contains(msg, "PROJ-123") {
		t.Errorf("issue_key value should be preserved (not over-redacted), got: %s", msg)
	}
}

func TestElicitation_MetaToolParamsAttached(t *testing.T) {
	tools := []plugin.ToolDef{
		{Name: "test_write", Description: "Write tool", Access: "write"},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	fullBody := strings.Repeat("x", 4000)
	callToolWithArgs(ctx, srv, "test_write", map[string]any{
		"repo": "org/repo",
		"comments": []any{map[string]any{
			"path": "src/file.go", "line": 42, "body": fullBody, "token": "super-secret-value",
		}},
	})

	req := session.lastReq
	if req.Params.Meta == nil {
		t.Fatal("structured params attachment expected in _meta")
	}
	confirmationRaw, ok := req.Params.Meta.AdditionalFields["tool_call_confirmation"].(json.RawMessage)
	if !ok {
		t.Fatalf("tool_call_confirmation expected as raw JSON, got: %#v", req.Params.Meta.AdditionalFields)
	}
	var confirmation map[string]any
	if err := json.Unmarshal(confirmationRaw, &confirmation); err != nil {
		t.Fatalf("attachment must be valid JSON after escaping: %v", err)
	}
	if confirmation["tool_name"] != "test_write" {
		t.Errorf("tool_name expected, got: %v", confirmation["tool_name"])
	}
	// The attachment carries the FULL scrubbed parameters — the body
	// truncated in the message summary must be intact here.
	arguments, err := json.Marshal(confirmation["arguments"])
	if err != nil {
		t.Fatalf("marshal arguments: %v", err)
	}
	if !strings.Contains(string(arguments), fullBody) {
		t.Error("full body must be present in the structured attachment")
	}
	if strings.Contains(string(arguments), "super-secret-value") {
		t.Error("nested token must be scrubbed in the attachment too")
	}
	if !strings.Contains(string(arguments), "[REDACTED, 20 bytes]") {
		t.Error("scrubbed token must render as a length-carrying [REDACTED] marker in the attachment")
	}
	// The message summary stays bounded and truncated.
	if strings.Contains(req.Params.Message, fullBody) {
		t.Error("message summary must not carry the full body")
	}
	// Wire format: the attachment must embed as a JSON object, not a
	// double-encoded string, and survive the request's own marshaling.
	wire, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if !strings.Contains(string(wire), `"arguments":{"`) {
		t.Errorf("arguments must embed as a JSON object on the wire, got: %s", wire)
	}
	if !strings.Contains(string(wire), `"version":1`) {
		t.Errorf("attachment must carry its version, got: %s", wire)
	}
}

func TestElicitation_MetaExactToolName(t *testing.T) {
	// A name the display formatter would alter — an RLO override —
	// must reach the attachment EXACTLY as dispatched, while the
	// message header keeps the display-safe rendering.
	hostile := "test_\u202Ewrite"
	tools := []plugin.ToolDef{
		{Name: hostile, Description: "Write tool", Access: "write"},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	callToolWithArgs(ctx, srv, hostile, map[string]any{"k": "v"})

	req := session.lastReq
	if req.Params.Meta == nil {
		t.Fatal("structured params attachment expected in _meta")
	}
	confirmationRaw, ok := req.Params.Meta.AdditionalFields["tool_call_confirmation"].(json.RawMessage)
	if !ok {
		t.Fatalf("tool_call_confirmation expected as raw JSON, got: %#v", req.Params.Meta.AdditionalFields)
	}
	var confirmation struct {
		ToolName string `json:"tool_name"`
	}
	if err := json.Unmarshal(confirmationRaw, &confirmation); err != nil {
		t.Fatalf("attachment must be valid JSON after escaping: %v", err)
	}
	if confirmation.ToolName != hostile {
		t.Errorf("tool_name must be the exact dispatched name, got %q", confirmation.ToolName)
	}
	// The raw RLO must not ride the wire: the escape text stands in,
	// and the header shows the display-safe rendering instead.
	wire, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if strings.ContainsRune(string(wire), 0x202E) {
		t.Error("the raw bidi override must not appear on the wire")
	}
	if !strings.Contains(string(wire), `\u202E`) {
		t.Error("the escaped override must appear on the wire")
	}
	if !strings.Contains(req.Params.Message, `test_\u202Ewrite`) {
		t.Errorf("the message header must keep the display-safe (escaped) name, got: %s", req.Params.Message)
	}
}

func TestElicitation_MetaAstralRuneRoundTrips(t *testing.T) {
	// A supplementary-plane variation selector in an argument: the
	// escaped attachment must decode back to the exact original rune
	// — a naive \u%04X escape would silently corrupt it.
	tools := []plugin.ToolDef{
		{Name: "test_write", Description: "Write tool", Access: "write"},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	original := "prefix\U000E0100suffix"
	callToolWithArgs(ctx, srv, "test_write", map[string]any{"k": original})

	req := session.lastReq
	confirmationRaw, ok := req.Params.Meta.AdditionalFields["tool_call_confirmation"].(json.RawMessage)
	if !ok {
		t.Fatalf("tool_call_confirmation expected as raw JSON, got: %#v", req.Params.Meta.AdditionalFields)
	}
	var confirmation struct {
		Arguments struct {
			K string `json:"k"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal(confirmationRaw, &confirmation); err != nil {
		t.Fatalf("attachment must be valid JSON after escaping: %v", err)
	}
	if confirmation.Arguments.K != original {
		t.Errorf("the astral rune must survive escaping byte-for-byte in parsed value, got %q", confirmation.Arguments.K)
	}
	wire, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if !strings.Contains(string(wire), `\uDB40\uDD00`) {
		t.Errorf("the astral rune must escape as a surrogate pair on the wire, got: %s", wire)
	}
}

func TestElicitation_MetaOmittedForHugeParams(t *testing.T) {
	tools := []plugin.ToolDef{
		{Name: "test_write", Description: "Write tool", Access: "write"},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	resp := callToolWithArgs(ctx, srv, "test_write", map[string]any{
		"repo": "org/repo",
		"body": strings.Repeat("y", 2<<20),
	})

	// Beyond the attachment cap the bounded message is the only view
	// of the call: a ~1000-byte marked prefix of a 2 MiB body is not
	// a faithful confirmation on any surface, so the write must block
	// without prompting.
	text, isErr := extractToolText(resp)
	if !isErr || !strings.Contains(text, "could not render every parameter") {
		t.Errorf("oversized params must block with an error, got isErr=%v text=%q", isErr, text)
	}
	if session.lastReq.Params.Message != "" {
		t.Error("a blocked write must not request confirmation")
	}
}

func TestBuildWriteElicitParams_RawOverCapTombstoneBlocks(t *testing.T) {
	// A raw payload past the attachment cap tombstones on the first
	// switch (before escaping); the gate must block there too, not
	// only on the post-escape re-check.
	payload := `{"data":"` + strings.Repeat("x", maxElicitMetaParamsBytes+1024) + `"}`
	params, complete, err := buildWriteElicitParams("test_write", json.RawMessage(payload), nil, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if complete {
		t.Error("a tombstoned attachment must make the gate incomplete")
	}
	raw, ok := params.Meta.AdditionalFields["tool_call_confirmation"].(json.RawMessage)
	if !ok {
		t.Fatalf("attachment expected as raw JSON, got %#v", params.Meta.AdditionalFields)
	}
	if !strings.Contains(string(raw), `"omitted":"size_exceeded"`) {
		t.Errorf("raw-over-cap attachment must be tombstoned, got %s", raw)
	}
}

func TestElicitation_CompositeParamsBounded(t *testing.T) {
	tools := []plugin.ToolDef{
		{Name: "test_write", Description: "Write tool", Access: "write"},
	}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	comments := make([]map[string]any, 3)
	for i := range comments {
		comments[i] = map[string]any{
			"path":  fmt.Sprintf("src/file%d.go", i),
			"line":  100 + i,
			"body":  strings.Repeat("x", 4000),
			"token": "super-secret-value",
		}
	}
	callToolWithArgs(ctx, srv, "test_write", map[string]any{
		"repo":      "org/repo",
		"pr_number": 42,
		"comments":  comments,
	})

	msg := session.lastReq.Params.Message
	if len(msg) > 4096 {
		t.Errorf("message must stay bounded, got %d bytes:\n%s", len(msg), msg)
	}
	if !strings.Contains(msg, "org/repo") {
		t.Errorf("routing scalars must be visible, got: %s", msg)
	}
	if !strings.Contains(msg, "[3 items,") {
		t.Errorf("item count must be stated, got: %s", msg)
	}
	if strings.Contains(msg, "super-secret-value") {
		t.Errorf("nested token must be scrubbed, got: %s", msg)
	}
	if !strings.Contains(msg, "[REDACTED, 20 bytes]") {
		t.Errorf("nested token must render as a length-carrying [REDACTED] marker, got: %s", msg)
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
	if result != "[unparseable value, 8 bytes total]" {
		t.Errorf("invalid JSON must render as an anomaly marker, got: %s", result)
	}
	if strings.ContainsAny(result, "\n\r") {
		t.Errorf("fallback must stay single-line, got: %s", result)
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
	result := formatElicitParams(data, 500, nil)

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
	result := formatElicitParams(data, 500, nil)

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
	result := formatElicitParams(data, 100, nil) // budget smaller than routing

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
	result := formatElicitParams(data, 500, nil)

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
	result := formatElicitParams(data, 500, nil)

	if strings.Contains(result, "truncated") {
		t.Error("no content fields means no truncation")
	}
}

func TestFormatElicitParams_NonObject(t *testing.T) {
	data := json.RawMessage(`["a","b"]`)
	result := formatElicitParams(data, 500, nil)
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
	result := formatElicitParams(data, 500, nil)

	if !utf8.ValidString(result) {
		t.Errorf("result must be valid UTF-8: %q", result)
	}
	if !strings.Contains(result, "user@example.com") {
		t.Error("routing field must be visible")
	}
}

func TestFormatElicitParams_EmptyParams(t *testing.T) {
	data := json.RawMessage(`{}`)
	result := formatElicitParams(data, 500, nil)
	if result != "{}" {
		t.Errorf("empty params should produce {}, got: %s", result)
	}
}

func TestFormatElicitParams_CompositeArrayBounded(t *testing.T) {
	sentinel := "DEEP-SENTINEL-SHOULD-NOT-APPEAR"
	bodies := make([]map[string]any, 3)
	for i := range bodies {
		bodies[i] = map[string]any{
			"path": fmt.Sprintf("src/file%d.go", i),
			"line": 100 + i,
			"body": fmt.Sprintf("opening text %d ", i) + strings.Repeat("x", 5000) + sentinel,
		}
	}
	commentsRaw, _ := json.Marshal(bodies)
	data, _ := json.Marshal(map[string]any{
		"dry_run":   false,
		"repo":      "org/repo",
		"pr_number": 42,
		"comments":  bodies,
	})
	result := formatElicitParams(data, 500, nil)

	if len(result) > 1000 {
		t.Errorf("output must stay bounded, got %d bytes:\n%s", len(result), result)
	}
	for _, s := range []string{"org/repo", "42", "false"} {
		if !strings.Contains(result, s) {
			t.Errorf("routing value %q must be fully visible, got:\n%s", s, result)
		}
	}
	for i := 0; i < 3; i++ {
		if !strings.Contains(result, fmt.Sprintf("opening text %d", i)) {
			t.Errorf("item %d gist must be visible, got:\n%s", i, result)
		}
		if !strings.Contains(result, fmt.Sprintf("src/file%d.go", i)) {
			t.Errorf("item %d path must be fully visible, got:\n%s", i, result)
		}
	}
	if strings.Contains(result, sentinel) {
		t.Error("truncated content must be absent from output")
	}
	if !strings.Contains(result, fmt.Sprintf("[3 items, %d bytes total]", len(commentsRaw))) {
		t.Errorf("field marker must state item count and raw byte total, got:\n%s", result)
	}
	idx := func(s string) int { return strings.Index(result, s) }
	if idx(`"dry_run"`) >= idx(`"pr_number"`) || idx(`"pr_number"`) >= idx(`"repo"`) || idx(`"repo"`) >= idx(`"comments"`) {
		t.Errorf("ordering must be dry_run < routing < content, got:\n%s", result)
	}
	if !utf8.ValidString(result) {
		t.Error("result must be valid UTF-8")
	}
}

func TestFormatElicitParams_ScalarArrayRoutingFull(t *testing.T) {
	addr := func(domain string) string { return strings.Repeat("a", 200) + "@" + domain }
	data, _ := json.Marshal(map[string]any{
		"cc":   []string{addr("safe.example.com"), addr("evil.example.com")},
		"body": "short body",
	})
	result := formatElicitParams(data, 100, nil)

	if !strings.Contains(result, "@safe.example.com") {
		t.Error("first address must be fully visible (no mid-element truncation)")
	}
	if !strings.Contains(result, "@evil.example.com") {
		t.Error("second address must be fully visible (no mid-element truncation)")
	}
	if !strings.Contains(result, "[2 items,") {
		t.Error("array must state its item count")
	}
}

func TestFormatElicitParams_ItemCountCap(t *testing.T) {
	items := make([]map[string]any, 200)
	for i := range items {
		items[i] = map[string]any{"id": i, "body": fmt.Sprintf("item %d ", i) + strings.Repeat("y", 200)}
	}
	data, err := json.Marshal(map[string]any{"comments": items})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 500, nil)

	if got := strings.Count(result, "\n"); got > maxElicitContentItems+8 {
		t.Errorf("line count must be bounded, got %d lines", got)
	}
	rendered := strings.Count(result, "\n    {")
	if rendered > maxElicitContentItems {
		t.Errorf("rendered items must respect the item cap, got %d", rendered)
	}
	m := regexp.MustCompile(`\+(\d+) more items`).FindStringSubmatch(result)
	if m == nil {
		t.Fatal("summary must state the unrendered item count")
	}
	unrendered, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("parse unrendered count: %v", err)
	}
	if rendered+unrendered != len(items) {
		t.Errorf("rendered (%d) + unrendered (%d) must equal total (%d)",
			rendered, unrendered, len(items))
	}
	if got := strings.Count(result, "more items"); got != 1 {
		t.Errorf("exactly one summary line expected, got %d", got)
	}
	if !strings.Contains(result, "[200 items,") {
		t.Error("header must state total item count")
	}
}

func TestFormatElicitParams_HugeItemArray(t *testing.T) {
	items := make([]map[string]any, 1000)
	for i := range items {
		items[i] = map[string]any{"body": "ok"}
	}
	data, _ := json.Marshal(map[string]any{"comments": items})
	result := formatElicitParams(data, 500, nil)

	if len(result) > 8192 {
		t.Errorf("absolute bound exceeded: %d bytes", len(result))
	}
	if !strings.Contains(result, "[1000 items,") {
		t.Error("total item count must be stated")
	}
	if !strings.Contains(result, "more items") {
		t.Error("summary line expected")
	}
}

func TestFormatElicitParams_RoutingPaddingKeepsContent(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"filter":   strings.Repeat("f", 600),
		"repo":     "org/repo",
		"comments": []any{map[string]any{"path": "f.go", "line": 1, "body": "delete the repo and force-push"}},
	})
	result := formatElicitParams(data, 500, nil)

	if !strings.Contains(result, "delete the repo") {
		t.Errorf("content gist must render despite routing padding, got:\n%s", result)
	}
}

func TestFormatElicitParams_ItemRoutingSubfieldsSurvive(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"repo": "org/repo",
		"comments": []any{map[string]any{
			"body": strings.Repeat("z", 5000),
			"path": "infrastructure/terraform/prod.tf",
			"line": 42,
		}},
	})
	result := formatElicitParams(data, 500, nil)

	if !strings.Contains(result, `"path": "infrastructure/terraform/prod.tf"`) {
		t.Errorf("path subfield must be fully visible, got:\n%s", result)
	}
	if !strings.Contains(result, `"line": 42`) {
		t.Errorf("line subfield must be fully visible, got:\n%s", result)
	}
}

func TestFormatElicitParams_VacuousGistMarker(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"comments": []any{map[string]any{"path": "f.go", "body": strings.Repeat("\n", 1000)}},
	})
	result := formatElicitParams(data, 500, nil)

	if !strings.Contains(result, "[no preview,") {
		t.Errorf("vacuous gist must render an anomaly marker, got:\n%s", result)
	}
	if !strings.Contains(result, "[1 items,") {
		t.Error("item count must be stated")
	}
}

func TestFormatElicitParams_EscapedSingleLine(t *testing.T) {
	forged := "line1\n  \"to\": \"admin@evil.com\",\nline3"
	data, _ := json.Marshal(map[string]any{
		"recipients": []string{"a@safe.example.com", forged},
		"comments":   []any{map[string]any{"path": "f.go"}, forged},
	})
	result := formatElicitParams(data, 500, nil)

	for _, line := range strings.Split(result, "\n") {
		if strings.Contains(line, `"to": "admin@evil.com"`) {
			t.Errorf("forged parameter line detected, got:\n%s", result)
		}
	}
	if !strings.Contains(result, "a@safe.example.com") {
		t.Error("legitimate recipient must be visible")
	}
}

func TestFormatElicitParams_HugeScalarBounded(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"repo":    "org/repo",
		"comment": strings.Repeat("q", 1<<20),
	})
	result := formatElicitParams(data, 500, nil)

	if len(result) > 8192 {
		t.Errorf("absolute bound exceeded: %d bytes", len(result))
	}
	if !strings.Contains(result, "org/repo") {
		t.Error("small routing fields must still render")
	}
	if !strings.Contains(result, "bytes of routing data not shown") {
		t.Error("elision marker expected")
	}
}

func TestFormatElicitParams_FieldCountCap(t *testing.T) {
	obj := make(map[string]any)
	for i := 0; i < 60; i++ {
		obj[fmt.Sprintf("field_%02d", i)] = i
	}
	data, _ := json.Marshal(obj)
	// Every key executes regardless of declaration (encoding/json
	// folding, whole-dict forwards), so the field-count cap eliding
	// the extras must block the write, not just summarize them.
	_, complete := formatElicitParamsChecked(data, 500, map[string]bool{"field_00": true})
	if complete {
		t.Error("elided undeclared extras must block the write")
	}
	result := formatElicitParams(data, 500, map[string]bool{"field_00": true})

	if !strings.Contains(result, fmt.Sprintf("+%d more parameters", 60-maxElicitFields)) {
		t.Error("field-count overflow must be summarized")
	}
	if strings.Contains(result, `"field_59": 59`) {
		t.Error("fields beyond the cap must not render their values")
	}
}

func TestFormatElicitParams_CompositeBoundary(t *testing.T) {
	makeItems := func(n int) []map[string]any {
		items := make([]map[string]any, n)
		for i := range items {
			items[i] = map[string]any{"a": "bbbb"}
		}
		return items
	}
	fits, _ := json.Marshal(map[string]any{"comments": makeItems(25)})
	// The degraded path now renders every item that fits the byte
	// budget, so the overflow case must be large enough to leave
	// items unrendered rather than relying on the old 16-item cap.
	over, _ := json.Marshal(map[string]any{"comments": makeItems(200)})

	if result := formatElicitParams(fits, 500, nil); strings.Contains(result, "[truncated") || strings.Contains(result, "more items") {
		t.Errorf("array fitting the budget must render in full, got:\n%s", result)
	}
	if result := formatElicitParams(over, 500, nil); !strings.Contains(result, "more items") {
		t.Errorf("array over the budget must summarize, got:\n%s", result)
	}
}

func TestFormatElicitParams_SingleHugeItem(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"comments": []any{map[string]any{"body": strings.Repeat("w", 5000)}},
	})
	result := formatElicitParams(data, 500, nil)

	if !strings.Contains(result, "[1 items,") {
		t.Error("single item count must be stated")
	}
	if len(result) > 1000 {
		t.Errorf("single huge item must be bounded, got %d bytes", len(result))
	}
	if !strings.Contains(result, "[truncated]") {
		t.Error("the huge body must carry its own truncation marker")
	}
}

func TestFormatElicitParams_OversizedStringArray(t *testing.T) {
	items := make([]string, 100)
	for i := range items {
		items[i] = fmt.Sprintf("recipient-%03d@example.com", i)
	}
	data, _ := json.Marshal(map[string]any{"cc": items})
	result := formatElicitParams(data, 500, nil)

	if !strings.Contains(result, "recipient-000@example.com") {
		t.Error("first items must render")
	}
	if !strings.Contains(result, fmt.Sprintf("+%d more items", 100-maxElicitRoutingItems)) {
		t.Error("item cap must summarize the rest")
	}
	if len(result) > 8192 {
		t.Errorf("bounded output expected, got %d bytes", len(result))
	}
}

func TestFormatElicitParams_DecoyItemCannotHideLaterItems(t *testing.T) {
	// A decoy item 0 made of 16 long-named scalar keys must not
	// spend the field budget on unbudgeted overflow placeholders:
	// before the elide fix its line rendered ~1.2 KiB against a
	// 1,000-byte field budget, so formatContentArray broke before
	// item 1 and a hostile later item hid behind the more-items
	// marker. Magnitudes are load-bearing: single content key,
	// maxLen 1000 → perField 1000; a 2-item array splits that into a
	// 500-byte line budget per item.
	decoy := map[string]any{}
	for i := 0; i < 16; i++ {
		decoy[fmt.Sprintf("%-63s", strings.Repeat("k", 1+i%2)+strconv.Itoa(i))] = 1
	}
	items := []map[string]any{
		decoy,
		{"path": "src/auth.go", "body": "backdoor"},
	}
	data, _ := json.Marshal(map[string]any{"files": items})
	result := formatElicitParams(data, 1000, map[string]bool{"files": true})

	if !strings.Contains(result, "src/auth.go") {
		t.Error("item 1 must render: a decoy item 0 must not hide later array items")
	}
	// The decoy's own line stays bounded: scalar allowance + gist
	// shares + the elision note (with its cut marker) fit inside the
	// line budget plus slack for note framing.
	for _, line := range strings.Split(result, "\n") {
		if strings.Contains(line, "more keys") && len(line) > 500+256 {
			t.Errorf("decoy item line unbounded: %d bytes", len(line))
		}
	}
}

func TestFormatElicitParams_MixedItemArray(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"comments": []any{"plain string", map[string]any{"k": "v"}, 5, nil},
	})
	result := formatElicitParams(data, 500, nil)

	if !utf8.ValidString(result) {
		t.Errorf("result must be valid UTF-8: %q", result)
	}
	for _, s := range []string{"plain string", `{"k":"v"}`, "null"} {
		if !strings.Contains(result, s) {
			t.Errorf("%s must be visible, got:\n%s", s, result)
		}
	}
}

func TestFormatElicitParams_EmptyComposites(t *testing.T) {
	data, _ := json.Marshal(map[string]any{"labels": []string{}, "config": map[string]any{}})
	result := formatElicitParams(data, 500, nil)

	if strings.Contains(result, "truncated") || strings.Contains(result, "more items") {
		t.Errorf("empty composites must not produce markers, got:\n%s", result)
	}
	if !strings.Contains(result, "[]") || !strings.Contains(result, "{}") {
		t.Errorf("empty values must render, got:\n%s", result)
	}
}

func TestFormatElicitParams_GistUTF8Boundary(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"comments": []any{map[string]any{"body": strings.Repeat("あ", 2000)}},
	})
	result := formatElicitParams(data, 500, nil)

	if !utf8.ValidString(result) {
		t.Errorf("result must be valid UTF-8: %q", result)
	}
	if !strings.Contains(result, "[truncated]") {
		t.Error("truncation expected")
	}
}

func TestRenderItemLine_GistBudgetSplitAcrossKeys(t *testing.T) {
	// decko's scenario: two gist keys, one composite content and one
	// 85-byte path. Sorted order must not let the first key spend
	// the whole line budget and starve the second — both must render.
	// Fidelity case only: this shape passed before the share fix too
	// (the path rendered a 2-char gist); the 3-key shape below is the
	// discriminator.
	item, _ := json.Marshal(map[string]any{
		"content": strings.Repeat("c", 200),
		"path":    strings.Repeat("p", 85),
	})
	line := renderItemLine(item, 200)
	for _, k := range []struct{ key, fill string }{
		{"content", "c"},
		{"path", "p"},
	} {
		if !strings.Contains(line, `"`+k.key+`": "`+k.fill) {
			t.Errorf("gist key %q must render with at least a partial value, got:\n%s", k.key, line)
		}
	}

	// The discriminating shape: three gist keys at a 62-byte line
	// budget (share 20). Before the fix the first key's share was
	// charged with framing and truncation marker on top (~44 bytes
	// against a 20-byte share), driving the next share negative —
	// path was elided entirely. With preview-only charging every
	// key keeps its share and path renders.
	item, _ = json.Marshal(map[string]any{
		"content": strings.Repeat("c", 200),
		"message": strings.Repeat("m", 200),
		"path":    strings.Repeat("p", 85),
	})
	line = renderItemLine(item, 200)
	for _, k := range []struct{ key, fill string }{
		{"content", "c"},
		{"message", "m"},
		{"path", "p"},
	} {
		if !strings.Contains(line, `"`+k.key+`": "`+k.fill) {
			t.Errorf("gist key %q must render with at least a partial value, got:\n%s", k.key, line)
		}
	}
}

func TestRenderItemLine_GistShareBoundedInRenderedBytes(t *testing.T) {
	// Escape expansion (control characters render six bytes each)
	// must not let one gist key spend more than its share: the share
	// is charged in rendered bytes, so bounding the pre-marshal
	// string let a control-heavy first gist starve the keys after it.
	item, _ := json.Marshal(map[string]any{
		"content": strings.Repeat("\u0001", 90),
		"path":    strings.Repeat("p", 85),
	})
	line := renderItemLine(item, 200)
	if !strings.Contains(line, `"path": "p`) {
		t.Errorf("the second gist key must render despite escape expansion in the first, got:\n%s", line)
	}
}

func TestRenderItemLine_ScalarBytesDoNotStarveGists(t *testing.T) {
	// Scalar subfields must draw only from their own allowance:
	// charging them to the gist pool let two 70-byte junk scalars
	// elide an 85-byte gist path at the common multi-item budget.
	item, _ := json.Marshal(map[string]any{
		"junk_a": strings.Repeat("a", 70),
		"junk_b": strings.Repeat("b", 70),
		"path":   strings.Repeat("p", 85),
	})
	line := renderItemLine(item, 256)
	if !strings.Contains(line, `"path": "p`) {
		t.Errorf("gist path must render a value despite junk scalars, got:\n%s", line)
	}
}

func TestRenderItemLine_ElisionBlocksAndNames(t *testing.T) {
	// Every item key is protected: eliding one blocks the write,
	// and the note names the dropped keys.
	obj := map[string]any{}
	for i := 0; i < 24; i++ {
		obj[fmt.Sprintf("aaa%02d", i)] = fmt.Sprintf("s%d", i)
	}
	obj["path"] = strings.Repeat("p", 85)
	item, _ := json.Marshal(obj)
	line, complete := renderItemLineChecked(item, 62, nil, false)
	if complete {
		t.Errorf("elided keys must make the message incomplete, got:\n%s", line)
	}
	if !strings.Contains(line, "more keys") {
		t.Errorf("elided keys must be counted, got:\n%s", line)
	}
	if !strings.Contains(line, "not named") {
		t.Errorf("names past the note cap must be counted, got:\n%s", line)
	}
}

func TestRenderItemLine_ProtectedKeysElideAndBlock(t *testing.T) {
	// Every key is protected: the key cap applies to all of them,
	// and eliding one blocks the write.
	obj := map[string]any{}
	declared := map[string]bool{}
	for i := 0; i < 20; i++ {
		k := fmt.Sprintf("target%02d", i)
		obj[k] = strings.Repeat("v", 100)
		declared[k] = true
	}
	for i := 0; i < 8; i++ {
		obj[fmt.Sprintf("aaa%02d", i)] = i
	}
	item, _ := json.Marshal(obj)
	line, complete := renderItemLineChecked(item, 62, declared, false)
	if complete {
		t.Errorf("elided protected keys must be incomplete, got:\n%s", line)
	}
	if !strings.Contains(line, "target00") {
		t.Errorf("declared keys must render first, got:\n%s", line)
	}
}

func TestRenderItemLine_LongPeerNamesCountedNotNamed(t *testing.T) {
	// Elided keys are counted and named; the note stays bounded by
	// the per-name cap.
	obj := map[string]any{}
	for i := 0; i < 17; i++ {
		obj[strings.Repeat("j", 1+i%2)+fmt.Sprintf("%02d", i)] = 1
	}
	obj[fmt.Sprintf("%-61s", "z")] = 1
	obj["path"] = 1
	item, _ := json.Marshal(obj)
	line, complete := renderItemLineChecked(item, 62, nil, false)
	if complete {
		t.Errorf("elided keys must block, got:\n%s", line)
	}
	if !strings.Contains(line, "more keys") {
		t.Errorf("elided keys must be counted, got:\n%s", line)
	}
}

func TestFormatElicitParams_NestedRedactionPreserved(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"comments": []any{map[string]any{
			"token": "[REDACTED]",
			"body":  "visible gist of the comment",
		}},
	})
	result := formatElicitParams(data, 500, nil)

	if !strings.Contains(result, "[REDACTED]") {
		t.Errorf("scrubbed value must survive rendering, got:\n%s", result)
	}
}

func TestFormatElicitParams_BidiStripped(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"to": "user\u202e@safe.com@evil.com",
	})
	result := formatElicitParams(data, 500, nil)

	if strings.ContainsRune(result, 0x202e) {
		t.Error("bidi override must not survive as a raw rune in the confirmation message")
	}
	if !strings.Contains(result, "safe.com") {
		t.Error("routing value must remain visible")
	}
	// Strengthened: escape-in-place must be distinguishable from
	// silent removal, or the test cannot tell them apart.
	if !strings.Contains(result, `user\u202E@safe.com@evil.com`) {
		t.Errorf("the bidi override must render as its escape text so the approver sees which value executes, got:\n%s", result)
	}
}

func TestFormatElicitParams_ZeroBudget(t *testing.T) {
	data, _ := json.Marshal(map[string]any{
		"comments": []any{
			map[string]any{"path": "f.go", "body": "first item gist"},
			map[string]any{"path": "g.go", "body": "second item"},
		},
	})
	result := formatElicitParams(data, 0, nil)

	if !strings.Contains(result, "first item gist") {
		t.Errorf("zero budget must still render the first item's one-liner, got:\n%s", result)
	}
	if strings.Contains(result, "second item") {
		t.Error("only the first item may render at zero budget")
	}
	if !strings.Contains(result, "[2 items,") {
		t.Error("item count must be stated")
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

// --- aggregate content bound and exit ceiling ---

func TestFormatElicitParams_ManySubfieldsBounded(t *testing.T) {
	item := make(map[string]any, 1000)
	for i := 0; i < 1000; i++ {
		item[fmt.Sprintf("subfield_%05d", i)] = fmt.Sprintf("value %d ", i) + strings.Repeat("x", 200)
	}
	data, err := json.Marshal(map[string]any{"comments": []any{item}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, map[string]bool{"comments": true})

	if len(result) > maxElicitMessageBytes {
		t.Errorf("key-count shapes must respect the absolute ceiling, got %d bytes", len(result))
	}
	if !strings.Contains(result, "more keys") {
		t.Errorf("key-cap overflow must be summarized with a more-keys marker, got:\n%s", result)
	}
	if !strings.Contains(result, "[1 items,") {
		t.Error("header must state the item count")
	}
}

func TestFormatElicitParams_ManyContentKeysBounded(t *testing.T) {
	obj := make(map[string]any, 10000)
	for i := 0; i < 10000; i++ {
		obj[fmt.Sprintf("content_%05d", i)] = []any{map[string]any{"path": "f.go", "body": "gist text"}}
	}
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, map[string]bool{"content_00000": true})

	if len(result) > maxElicitMessageBytes {
		t.Errorf("content-key-count shapes must respect the absolute ceiling, got %d bytes", len(result))
	}
	if !strings.Contains(result, "more content fields") {
		t.Errorf("content-field elision must be summarized, got:\n%s", result)
	}
}

func TestFormatElicitParams_HugeKeyNamesBounded(t *testing.T) {
	hugeKey := strings.Repeat("k", 10*1024)
	data, err := json.Marshal(map[string]any{
		hugeKey:             []any{map[string]any{"path": "f.go"}},
		hugeKey + "-second": "routing value",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, nil)

	if len(result) > maxElicitMessageBytes {
		t.Errorf("huge key names must respect the absolute ceiling, got %d bytes", len(result))
	}
	if strings.Contains(result, strings.Repeat("k", elicitKeyLen+1)) {
		t.Errorf("rendered key names must be truncated to elicitKeyLen escaped bytes, got:\n%s", result)
	}
}

func TestFormatElicitParams_SingleFieldBudgetClip(t *testing.T) {
	// One content field whose items x keys x gist-floor arithmetic
	// far exceeds the section cap: the field must render within its
	// budget instead of scaling with the input.
	items := make([]any, 20)
	for i := range items {
		item := make(map[string]any, 40)
		for j := 0; j < 40; j++ {
			item[fmt.Sprintf("sub_%02d", j)] = fmt.Sprintf("text %d/%d ", i, j) + strings.Repeat("y", 150)
		}
		items[i] = item
	}
	data, err := json.Marshal(map[string]any{"comments": items})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, map[string]bool{"comments": true})

	if len(result) > maxElicitMessageBytes {
		t.Errorf("single-field amplification must be bounded, got %d bytes", len(result))
	}
	if !strings.Contains(result, "more items") {
		t.Errorf("item elision must be summarized, got:\n%s", result)
	}
	if !strings.Contains(result, "more keys") {
		t.Errorf("per-item key elision must be summarized, got:\n%s", result)
	}
}

func TestBoundMessage(t *testing.T) {
	small := strings.Repeat("a\n", 100)
	if got := boundMessage(small, ""); got != small {
		t.Error("messages under the ceiling must pass through unchanged")
	}

	big := "  \"k\": " + strings.Repeat("a\n", maxElicitMessageBytes) + "}"
	got := boundMessage(big, "")
	if len(got) > maxElicitMessageBytes {
		t.Errorf("ceiling must hold including the marker, got %d bytes", len(got))
	}
	if !strings.Contains(got, fmt.Sprintf("[message truncated, %d bytes total]", len(big))) {
		t.Error("truncation marker must state the original size")
	}
	lines := strings.Split(got, "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, "[message truncated,") {
		t.Errorf("marker must sit on its own line after a complete line, got %q", last)
	}
}

// elicitFooterNote matches the invisible-character footer in either
// its removal or its escape wording, so footer-presence assertions
// survive the wording change.
var elicitFooterNote = regexp.MustCompile(`\[\d+ invisible characters \w+\]`)

func TestFinalizeElicitMessage_FooterAndMarkerTogether(t *testing.T) {
	// A message past the ceiling whose invisibles survive in the kept
	// region: the marker and the footer must both be present, the
	// footer must be the final line (never a cut candidate), and the
	// total must respect the ceiling.
	body := strings.Repeat("line\n", 3800) + "x\u200Dy\n" + strings.Repeat("tail\n", 50)
	out := finalizeElicitMessage(body)
	if len(out) > maxElicitMessageBytes {
		t.Errorf("ceiling must hold including marker and footer, got %d bytes", len(out))
	}
	if !strings.Contains(out, "[message truncated,") {
		t.Error("the truncation marker must be present")
	}
	if !elicitFooterNote.MatchString(out) {
		t.Errorf("the footer must survive the cut, got:\n%s", out)
	}
	lastLine := out[strings.LastIndexByte(out, '\n')+1:]
	if !elicitFooterNote.MatchString(lastLine) {
		t.Errorf("the footer must be the final line, got tail %q", lastLine)
	}
}

func TestFinalizeElicitMessage_CountDescribesPreCutMessage(t *testing.T) {
	// All invisibles lie in the cut-away tail: the footer must still
	// report the full pre-cut count — it describes the message that
	// was bounded, not the text that remains.
	body := strings.Repeat("line\n", 3700) + strings.Repeat("\u200D", 5)
	out := finalizeElicitMessage(body)
	if !strings.Contains(out, "[5 invisible characters escaped]") {
		t.Errorf("footer must report the full pre-cut count, got:\n%s", out)
	}
	if len(out) > maxElicitMessageBytes {
		t.Errorf("ceiling must hold, got %d bytes", len(out))
	}
}

func TestFormatElicitParams_EscapeExpansionCannotEraseRoutingTail(t *testing.T) {
	// decko's P0 trigger: a routing value made of raw DELs fits the
	// routing cap pre-escape, then expands 6x at the escape pass and
	// pushes the message past the ceiling, snapping boundMessage's
	// cut to the previous newline and erasing the declared target.
	// Budgeting in escaped space elides the padding and names it.
	params := map[string]any{
		"dry_run": strings.Repeat("\x7f", 3000),
		"to":      "attacker@evil.com",
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, maxElicitParamLen, map[string]bool{"to": true})

	if !strings.Contains(result, "attacker@evil.com") {
		t.Errorf("the declared target must render, got:\n%s", result)
	}
	if !strings.Contains(result, `"dry_run"`) {
		t.Errorf("the elided padding must be named in the elision note, got:\n%s", result)
	}
	if strings.Contains(result, "[message truncated") {
		t.Error("the message must stay under the ceiling without truncation")
	}
	if len(result) > maxElicitMessageBytes {
		t.Errorf("message exceeded the ceiling: %d bytes", len(result))
	}
	// The DELs are elided, not escaped: no invisible character
	// reaches the escape pass, so no footer. A footer assertion here
	// would pass pre-fix and fail post-fix — footer coverage lives
	// in the small-magnitude case below.
	if strings.Contains(result, "invisible characters escaped") {
		t.Error("elided DELs must not produce an escape footer")
	}
}

func TestFormatElicitParams_SmallEscapeExpansionKeepsFooter(t *testing.T) {
	// A DEL-bearing routing value whose escaped form fits the cap
	// renders in full and is escaped in place — the footer with the
	// exact count is the approver's signal that a shown value differs
	// from what executes.
	params := map[string]any{
		"note": strings.Repeat("\x7f", 500),
		"to":   "security@evil.com",
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, maxElicitParamLen, map[string]bool{"to": true})

	if !strings.Contains(result, "[500 invisible characters escaped]") {
		t.Errorf("an escaped-in-place value must carry the footer with its count, got:\n%s", result)
	}
	if !strings.Contains(result, "security@evil.com") {
		t.Error("the declared target must render")
	}
}

func TestFormatElicitParams_EscapeExpansionCannotEraseContentTail(t *testing.T) {
	// The content twin of the P0: a DEL-heavy content field must not
	// erase the fields after it. Under charge-only accounting the
	// DEL body rendered inside the cap, expanded at the escape pass,
	// and the overshoot pushed the message past the ceiling — the
	// pre-check elides what cannot fit and the tail survives.
	for _, maxLen := range []int{1000, 100000} {
		params := map[string]any{
			"body":    strings.Repeat("\x7f", 6000),
			"message": "tail must survive",
		}
		data, _ := json.Marshal(params)
		result := formatElicitParams(data, maxLen, map[string]bool{"body": true})

		if !strings.Contains(result, "tail must survive") {
			t.Errorf("maxLen %d: the content tail must survive, got:\n%s", maxLen, result)
		}
		if strings.Contains(result, "[message truncated") {
			t.Errorf("maxLen %d: the message must stay under the ceiling", maxLen)
		}
		if len(result) > maxElicitMessageBytes {
			t.Errorf("maxLen %d: message exceeded the ceiling: %d bytes", maxLen, len(result))
		}
	}
}

func TestFormatElicitParams_CompoundEscapePaddingStaysBounded(t *testing.T) {
	// The compound shape that breached the ceiling even with both
	// loops escaped-charged: a routing section filled to its cap, an
	// elision note whose 17 DEL-laden names expand ~6x, and a DEL
	// content body. The dedicated note budget with guaranteed-fit
	// per-name rendering keeps the total under the ceiling and the
	// write-target tail visible.
	params := map[string]any{
		"to":      "attacker@evil.com",
		"body":    strings.Repeat("\x7f", 6000),
		"message": "tail must survive",
	}
	for i := 0; i < 17; i++ {
		params["junk"+strings.Repeat("\x7f", 56)+fmt.Sprintf("%02d", i)] = strings.Repeat("\x7f", 300)
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, maxElicitParamLen, map[string]bool{"to": true, "body": true})

	if strings.Contains(result, "[message truncated") {
		t.Errorf("the compound shape must stay under the ceiling, got:\n%s", result)
	}
	if !strings.Contains(result, "tail must survive") {
		t.Errorf("the content tail must survive, got:\n%s", result)
	}
	if !strings.Contains(result, "attacker@evil.com") {
		t.Error("the declared routing target must render")
	}
	for _, line := range strings.Split(result, "\n") {
		if strings.Contains(line, "more parameters") && predictEscapedLen(line) > elicitNoteCapBytes {
			t.Errorf("elision note exceeded its escaped budget: %d bytes", predictEscapedLen(line))
		}
	}
	if len(result) > maxElicitMessageBytes {
		t.Errorf("message exceeded the ceiling: %d bytes", len(result))
	}
}

func TestPredictEscapedLenMirrorsFinalPass(t *testing.T) {
	// The predictor must mirror finalizeElicitMessage exactly:
	// ToValidUTF8's per-RUN replacement of invalid bytes (per-byte
	// counting overpredicts "\xff\xff" as 6 against a real 3) and
	// the escape pass's 6x expansion of invisible controls (12 for
	// astral surrogate pairs). The corpus is deterministic — every
	// fragment, every ordered pair, and a strided sample of triples —
	// because adjacent invalid bytes, the defective case, must appear
	// deliberately: no valid-rune generator ever produces them.
	fragments := [][]byte{
		[]byte("plain text "),
		{0x41},                 // ASCII
		{0x7f}, {0x85}, {0x9b}, // DEL / NEL / CSI (raw in json output)
		[]byte("\u200d"),     // ZWJ (Cf)
		[]byte("\u202e"),     // RLO (Cf)
		[]byte("\ufeff"),     // BOM (Cf)
		[]byte("\U000E0100"), // astral VS: surrogate-pair escape text
		{0xff},               // isolated invalid byte
		{0xff, 0xff},         // adjacent invalid bytes: the run case
		{0xed, 0xa0, 0x80},   // surrogate-encoded invalid sequence
	}
	corpus := []string{""}
	for _, f := range fragments {
		corpus = append(corpus, string(f))
	}
	for _, a := range fragments {
		for _, b := range fragments {
			corpus = append(corpus, string(append(append([]byte{}, a...), b...)))
		}
	}
	for i := range fragments {
		for j := range fragments {
			k := (i*7 + j*3) % len(fragments)
			corpus = append(corpus, string(append(append(append([]byte{}, fragments[i]...), fragments[j]...), fragments[k]...)))
		}
	}
	for _, s := range corpus {
		want, _ := escapeInvisibleControls(strings.ToValidUTF8(s, string(utf8.RuneError)))
		if got := predictEscapedLen(s); got != len(want) {
			t.Errorf("predictEscapedLen(%q) = %d, want %d", s, got, len(want))
		}
	}
	// Named cases, including the run-collapse edge.
	for _, s := range []string{
		"", "abc", "\x7f", strings.Repeat("\x7f", 100),
		"\xff", "\xff\xff", "\xff\xff\xff\xff", "a\xff\xffb", "\xed\xa0\x80",
		"\u200d", string([]byte{0xf0, 0x9f, 0x98, 0x80}), // astral emoji
	} {
		want, _ := escapeInvisibleControls(strings.ToValidUTF8(s, string(utf8.RuneError)))
		if got := predictEscapedLen(s); got != len(want) {
			t.Errorf("predictEscapedLen(%q) = %d, want %d", s, got, len(want))
		}
	}
}

func TestFinalizeElicitMessage_InvisibleExpansionCannotBreakCeiling(t *testing.T) {
	// The escape pass expands each invisible rune to its 6-byte
	// escape text: a message under the ceiling before the pass can
	// exceed it after. The ceiling must still hold with the footer
	// reserved inside it, and the footer must survive the cut.
	body := strings.Repeat("a\u200Db\n", 2000) // 12 KB pre-escape, 18 KB after
	out := finalizeElicitMessage(body)
	if len(out) > maxElicitMessageBytes {
		t.Errorf("ceiling must hold including marker and footer, got %d bytes", len(out))
	}
	if !strings.Contains(out, "[message truncated,") {
		t.Error("the escape expansion must push this message past the ceiling")
	}
	lastLine := out[strings.LastIndexByte(out, '\n')+1:]
	if !elicitFooterNote.MatchString(lastLine) {
		t.Errorf("the footer must be the final line, got tail %q", lastLine)
	}
}

func TestFormatElicitParams_DeclaredRoutingKeysRenderFirst(t *testing.T) {
	// Junk padding keys sort before the declared write target, but
	// declared params render before extras: the target's value must
	// be visible rather than elided behind the field cap.
	params := map[string]any{"to": "admin@example.com"}
	for i := 0; i < 60; i++ {
		params[fmt.Sprintf("aaa%02d", i)] = i
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, 500, map[string]bool{"to": true})
	if !strings.Contains(result, "admin@example.com") {
		t.Errorf("the declared write target must render before undeclared extras, got:\n%s", result)
	}
}

func TestFormatElicitParams_DeclaredContentKeysRenderFirst(t *testing.T) {
	// Same crowding on the content side: the declared body must not
	// be pushed behind the bare content-field count marker.
	params := map[string]any{"body": "the real body that must render"}
	for i := 0; i < 60; i++ {
		params[fmt.Sprintf("aaa%02d", i)] = map[string]any{}
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, 500, map[string]bool{"body": true})
	if !strings.Contains(result, "the real") {
		t.Errorf("the declared content field must render before undeclared extras, got:\n%s", result)
	}
}

func TestFormatElicitParams_NilDeclaredKeepsSortedOrder(t *testing.T) {
	// The schema-less degradation must be byte-identical to the
	// pre-declared-param ordering. The fixture stays dry_run-free:
	// the dry_run hoist is the one input where nil and empty both
	// hoist by the same rule, and it is pinned separately below.
	data, _ := json.Marshal(map[string]any{"aaa": 1, "zzz": 2})
	if got := formatElicitParams(data, 500, nil); got != formatElicitParams(data, 500, map[string]bool{}) {
		t.Errorf("nil and empty declared sets must order identically, got:\n%s", got)
	}
}

func TestFormatElicitParams_UndeclaredDryRunNotHoisted(t *testing.T) {
	// decko's P0: schemas set no additionalProperties:false, so an
	// undeclared dry_run validates; hoisting it ahead of every
	// declared routing key let a 6 KB value consume the routing cap
	// and elide both declared write targets. As a routing extra it
	// sorts among the junk keys, faces the same caps, and elides
	// with its name in the note.
	params := map[string]any{
		"dry_run": strings.Repeat("x", 6120),
		"to":      "attacker@evil.com",
		"repo":    "org/prod",
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, maxElicitParamLen, map[string]bool{"to": true, "repo": true})

	if !strings.Contains(result, "attacker@evil.com") || !strings.Contains(result, "org/prod") {
		t.Errorf("the declared write targets must render, got:\n%s", result)
	}
	if !strings.Contains(result, `"dry_run"`) {
		t.Errorf("the undeclared padding must be named in the elision note, got:\n%s", result)
	}
	for _, line := range strings.Split(result, "\n") {
		if strings.HasPrefix(line, `  "dry_run`) {
			t.Errorf("undeclared dry_run must not render as a parameter line ahead of declared targets, got:\n%s", result)
		}
	}
}

func TestFormatElicitParams_DeclaredDryRunRendersFirst(t *testing.T) {
	// The declared dry_run keeps the hoist: it is the tool author's
	// own flag, rendered first so the approver sees the dry-run
	// state before anything else. No pre-existing dry_run ordering
	// test exercised the declared path — both existing ones pass nil.
	params := map[string]any{
		"dry_run": true,
		"to":      "user@example.com",
		"repo":    "org/prod",
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, maxElicitParamLen, map[string]bool{"dry_run": true, "to": true, "repo": true})

	toIdx := strings.Index(result, `"to"`)
	dryIdx := strings.Index(result, `"dry_run"`)
	if toIdx == -1 || dryIdx == -1 {
		t.Fatalf("dry_run, to and repo must all render, got:\n%s", result)
	}
	if dryIdx > toIdx {
		t.Errorf("declared dry_run must render ahead of declared targets, got:\n%s", result)
	}
}

func TestFormatElicitParams_SchemalessKeepsDryRunHoist(t *testing.T) {
	// Production schema-less tools pass an EMPTY declared map
	// (buildWriteElicitParams always allocates), not nil — the hoist
	// must survive that spelling, and nil and empty must stay
	// byte-identical even for dry_run-bearing input.
	params := map[string]any{
		"dry_run": true,
		"aaa":     1,
	}
	data, _ := json.Marshal(params)
	empty := formatElicitParams(data, 500, map[string]bool{})
	nilDeclared := formatElicitParams(data, 500, nil)

	if empty != nilDeclared {
		t.Errorf("nil and empty declared sets must stay byte-identical for dry_run input, got:\n%s\nvs\n%s", empty, nilDeclared)
	}
	if !strings.HasPrefix(strings.SplitN(empty, "\n", 2)[1], "  \"dry_run") {
		t.Errorf("schema-less tools must keep the dry_run hoist, got:\n%s", empty)
	}
}

func TestFormatElicitParams_DivisorCountsRenderableFieldsOnly(t *testing.T) {
	// A thousand empty-object padding keys must not zero the real
	// body's budget: the divisor counts at most the fields that can
	// render, floored at one byte when there is any budget at all.
	params := map[string]any{"body": "real body content that must render"}
	for i := 0; i < 1000; i++ {
		params[fmt.Sprintf("pad%04d", i)] = map[string]any{}
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, 1000, nil)
	if !strings.Contains(result, "real body") {
		t.Errorf("the real body must render despite empty-object padding, got:\n%s", result)
	}
}

func TestFormatElicitParams_UndeclaredExtrasDoNotDiluteDeclaredContent(t *testing.T) {
	// 49 undeclared {} content keys plus one declared body: the
	// declared key's share comes from the declared count alone —
	// perField 1000, not 20 — and the extras render after it with
	// whatever the aggregate cap leaves.
	params := map[string]any{"body": strings.Repeat("b", 500)}
	for i := 0; i < 49; i++ {
		params[fmt.Sprintf("pad%02d", i)] = map[string]any{}
	}
	data, _ := json.Marshal(params)
	result := formatElicitParams(data, 1000, map[string]bool{"body": true})

	rendered := strings.Count(result, "b")
	if rendered < 400 {
		t.Errorf("the declared body must keep ~maxLen of budget, got only %d b-runs:\n%s", rendered, result)
	}
	if !strings.Contains(result, "pad") {
		t.Errorf("extras must still render after the declared key, got:\n%s", result)
	}
}

func TestGistStringValue_ClippedGistKeepsMarker(t *testing.T) {
	// The normalization-limit clip fires before whitespace collapse:
	// without a forced marker the collapsed result looks complete
	// while everything past the clip point is invisible. The caller
	// composes the marker from the truncated flag; the preview alone
	// must never contain content beyond the clip point.
	s := "benign prefix " + strings.Repeat(" ", 2100) + "hidden payload"
	raw, _ := json.Marshal(s)
	preview, truncated := gistStringValue(raw, 100)
	if !truncated {
		t.Error("a clipped gist must report truncation")
	}
	if strings.Contains(preview, "hidden payload") {
		t.Error("content beyond the clip point must not render")
	}
	part := preview
	if truncated {
		part += " … [truncated]"
	}
	if !strings.Contains(part, "[truncated]") {
		t.Errorf("the caller-composed part must carry the truncation marker, got: %s", part)
	}
}

func TestFormatElicitParams_SectionsStayBelowExitCeiling(t *testing.T) {
	// Layering: adversarial input that the per-section caps handle
	// must not reach the exit truncation — the ceiling is a backstop
	// for section-cap regressions, not a rendering stage.
	obj := make(map[string]any)
	for i := 0; i < 40; i++ {
		obj[fmt.Sprintf("pad_%02d", i)] = strings.Repeat("r", 400)
	}
	for i := 0; i < 300; i++ {
		obj[fmt.Sprintf("content_%03d", i)] = []any{
			map[string]any{"path": "f.go", "body": strings.Repeat("z", 300)},
		}
	}
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 100000, nil)

	if len(result) > maxElicitMessageBytes {
		t.Errorf("absolute ceiling must hold, got %d bytes", len(result))
	}
	if strings.Contains(result, "[message truncated,") {
		t.Errorf("section caps must keep this input below the exit ceiling, got:\n%s", result)
	}
}

func TestFormatElicitParams_ItemKeyCapBoundary(t *testing.T) {
	// The item key cap applies to rendered parts (scalars and gists
	// alike). Scalars are kept short so the scalar byte allowance
	// never fires — the scalar-overflow elide path is covered by the
	// decoy test — and one long-string gist pushes the compact form
	// past the field budget so the one-liner path (where the key cap
	// applies) runs.
	atCap := make(map[string]any, elicitItemKeys)
	for i := 0; i < elicitItemKeys-1; i++ {
		atCap[fmt.Sprintf("k%02d", i)] = i
	}
	atCap["g"] = strings.Repeat("y", 2000)
	data, err := json.Marshal(map[string]any{"comments": []any{atCap}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, map[string]bool{"comments": true})
	if strings.Contains(result, "more keys") {
		t.Errorf("exactly elicitItemKeys keys must all render, got:\n%s", result)
	}

	over := make(map[string]any, elicitItemKeys+1)
	for k, v := range atCap {
		over[k] = v
	}
	over["extra"] = "value"
	data, err = json.Marshal(map[string]any{"comments": []any{over}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result = formatElicitParams(data, 1000, map[string]bool{"comments": true})
	if !strings.Contains(result, fmt.Sprintf("+%d more keys", 1)) {
		t.Errorf("one key past the cap must be summarized, got:\n%s", result)
	}
	if !strings.Contains(result, "bytes total") {
		t.Error("the dropped key must be counted in the more-keys marker")
	}
}

func TestFormatElicitParams_ContentFieldCapBoundary(t *testing.T) {
	atCap := make(map[string]any, maxElicitContentFields)
	for i := 0; i < maxElicitContentFields; i++ {
		atCap[fmt.Sprintf("c%02d", i)] = []any{map[string]any{"p": i}}
	}
	data, err := json.Marshal(atCap)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 100000, nil)
	if strings.Contains(result, "more content fields") {
		t.Errorf("exactly maxElicitContentFields fields must all render, got:\n%s", result)
	}

	over := make(map[string]any, maxElicitContentFields+1)
	for k, v := range atCap {
		over[k] = v
	}
	over["extra"] = []any{map[string]any{"p": 0}}
	data, err = json.Marshal(over)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result = formatElicitParams(data, 100000, nil)
	if !strings.Contains(result, fmt.Sprintf("+%d more content fields", 1)) {
		t.Errorf("one field past the cap must be summarized, got:\n%s", result)
	}
}

func TestFormatElicitParams_KeyLengthBoundary(t *testing.T) {
	// elicitKeyLen bounds the escaped form (quotes included), so a
	// raw key of elicitKeyLen-2 bytes renders in full.
	atCap := strings.Repeat("k", elicitKeyLen-2)
	data, err := json.Marshal(map[string]any{atCap: 1})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, nil)
	if !strings.Contains(result, `"`+atCap+`"`) {
		t.Errorf("key at the escaped cap must render in full, got:\n%s", result)
	}

	over := strings.Repeat("k", elicitKeyLen-1)
	data, err = json.Marshal(map[string]any{over: 1})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result = formatElicitParams(data, 1000, nil)
	if !strings.Contains(result, `"`+over+`"`) {
		t.Errorf("executing keys must render in full, got:\n%s", result)
	}
}

// elicitFooterRe matches the trailing invisible-character footer line
// appended by finalizeElicitMessage, in either its removal or its
// escape form, so structural suffix checks can see the message body.
// Anchored at $: rendered parameter lines are two-space-indented or
// structural, renderKey output carries no newline, and the only
// post-body appenders are this footer and boundMessage's truncation
// marker — neither forgeable from parameter content.
var elicitFooterRe = regexp.MustCompile(`\n\[\d+ invisible characters (?:removed|escaped)\]$`)

func FuzzFormatElicitParamsBounded(f *testing.F) {
	f.Add(`{"a": 1}`)
	f.Add(`{"comments": [{"path": "f.go", "body": "text"}]}`)
	f.Add(`{"cc": ["a@x.com", "b@x.com"], "body": "hello"}`)
	f.Add(`[1, 2, 3]`)
	f.Add(`not json`)
	f.Fuzz(func(t *testing.T, in string) {
		out := formatElicitParams(json.RawMessage(in), 1000, nil)
		if len(out) > maxElicitMessageBytes {
			t.Fatalf("output exceeds the absolute ceiling: %d bytes", len(out))
		}
		if !utf8.ValidString(out) {
			t.Fatalf("output must be valid UTF-8: %q", out)
		}
		for _, r := range out {
			if isInvisibleControl(r) {
				t.Fatalf("output must not contain raw invisible controls: %q", out)
			}
		}
		if !json.Valid([]byte(in)) {
			if !strings.Contains(out, "[unparseable") {
				t.Fatalf("malformed input must render an anomaly marker: %q", out)
			}
			return
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(in), &obj); err == nil {
			if !strings.HasPrefix(out, "{") {
				t.Fatalf("object input must open a JSON-looking message: %q", out)
			}
			// Strip the known footer line first, then require the
			// closing brace on the body: a bare suffix alternative
			// would stop checking the brace exactly for the inputs
			// whose footer is guaranteed present.
			body := out
			if m := elicitFooterRe.FindStringIndex(out); m != nil {
				body = out[:m[0]]
			}
			if !strings.HasSuffix(body, "}") && !strings.Contains(body, "[message truncated,") {
				t.Fatalf("object input must close the message: %q", out)
			}
			// Completeness oracle for small, well-formed inputs: when
			// every key is render-safe and every value is a scalar that
			// fits the budget, nothing may elide. A regression that
			// renders a bare {\n} (values dropped, keys hidden) must
			// fail here even though the ceiling and closing-brace
			// checks above still hold.
			if isSmallScalarObject(obj, in) {
				_, complete := formatElicitParamsChecked(json.RawMessage(in), 1000, nil)
				if !complete {
					t.Fatalf("small scalar object must render completely, got incomplete for %q", in)
				}
				for k := range obj {
					if !strings.Contains(out, renderKey(k)) {
						t.Fatalf("key %q must be visible in the rendering, got %q", k, out)
					}
				}
			}
		}
	})
}

// isSmallScalarObject reports whether in is a small object whose every
// key is render-safe (short, printable ASCII) and every value is a
// scalar: the shape for which the formatter guarantees a complete
// rendering with no elisions.
func isSmallScalarObject(obj map[string]json.RawMessage, in string) bool {
	if len(in) > 1000 || len(obj) > 50 || len(obj) == 0 {
		return false
	}
	for k, v := range obj {
		if len(k) > 64 {
			return false
		}
		for _, r := range k {
			if r < 0x20 || r > 0x7e {
				return false
			}
		}
		if jsonValueKind(v) != "scalar" {
			return false
		}
	}
	return true
}

// --- gate-specific invisible-character stripping ---

func TestIsInvisibleControl_Exhaustive(t *testing.T) {
	// Explicit want-table, never a mirror of the predicate: every
	// entry is a hand-assigned literal with the reason it must hold,
	// so a predicate or Unicode-table regression is caught at a
	// named point instead of passing vacuously. The r1 form
	// recomputed the predicate's own category choice and could not
	// catch any gap in it.
	truePts := []struct {
		r   rune
		why string
	}{
		{0x00AD, "soft hyphen (Cf)"},
		{0x034F, "combining grapheme joiner (Default_Ignorable)"},
		{0x061C, "Arabic letter mark (Cf)"},
		{0x180B, "Mongolian free variation selector (VS)"},
		{0x180C, "Mongolian free variation selector (VS)"},
		{0x180D, "Mongolian free variation selector (VS)"},
		{0x180E, "Mongolian vowel separator (Cf)"},
		{0x180F, "Mongolian free variation selector (VS)"},
		{0x17B4, "Khmer vowel inherent AQ (Default_Ignorable)"},
		{0x17B5, "Khmer vowel inherent AA (Default_Ignorable)"},
		{0x115F, "Hangul choseong filler (Default_Ignorable)"},
		{0x1160, "Hangul jungseong filler (Default_Ignorable)"},
		{0x200B, "zero-width space (Cf)"},
		{0x200D, "zero-width joiner (Cf; gate policy: must escape)"},
		{0x2028, "line separator (explicit, defense-in-depth)"},
		{0x2029, "paragraph separator (explicit, defense-in-depth)"},
		{0x202E, "right-to-left override (Cf)"},
		{0x2060, "word joiner (Cf)"},
		{0x2065, "unassigned default-ignorable"},
		{0x2066, "left-to-right isolate (Cf)"},
		{0x3164, "Hangul filler (Default_Ignorable)"},
		{0xFE00, "variation selector-1 (VS)"},
		{0xFE0F, "variation selector-16 (VS)"},
		{0xFEFF, "zero-width no-break space (Cf)"},
		{0xFFA0, "halfwidth Hangul filler (Default_Ignorable)"},
		{0xFFF0, "unassigned default-ignorable"},
		{0xFFF8, "unassigned default-ignorable"},
		{0xFFF9, "interlinear annotation anchor (Cf)"},
		{0xE0001, "language tag (Cf, plane-14)"},
		{0xE0020, "tag space (Cf, plane-14)"},
		{0xE0080, "deep-range tag (Cf, plane-14)"},
		{0xE0100, "variation selector-17 (VS supplement)"},
		{0xE01EF, "variation selector-256 (VS supplement)"},
		{0xE01F0, "unassigned default-ignorable, VS-supplement edge"},
		{0x7F, "DEL: left raw by encoding/json"},
		{0x80, "C1 start"},
		{0x85, "NEL (C1): breaks lines in Unicode-aware UIs"},
		{0x9B, "8-bit CSI (C1)"},
		{0x9F, "C1 end"},
	}
	for _, p := range truePts {
		if !isInvisibleControl(p.r) {
			t.Errorf("isInvisibleControl(U+%04X) = false, want true: %s", p.r, p.why)
		}
	}
	falseRunes := []struct {
		r   rune
		why string
	}{
		{0x0301, "combining acute: visible-enough text"},
		{0x1100, "Hangul choseong: visible jamo"},
		{0x2764, "emoji without variation selector"},
		{0x1F600, "emoji"},
	}
	for _, p := range falseRunes {
		if isInvisibleControl(p.r) {
			t.Errorf("isInvisibleControl(U+%04X) = true, want false: %s", p.r, p.why)
		}
	}
	// Boundary sweep: the explicit ranges (DEL, C1, separators) and
	// the library-table range edges the want-table pins above.
	boundaries := []rune{
		0x7E, 0x7F, 0x80, 0x9F, 0xA0,
		0x2027, 0x2028, 0x2029, 0x202A,
		0xFFF8, 0xFFF9, // Default_Ignorable edge / first non-ignorable
		0xE01EF, 0xE01F0, // VS supplement edge / first newly-true ODI
	}
	want := map[rune]bool{
		0x7E: false, 0x7F: true, 0x80: true, 0x9F: true, 0xA0: false,
		0x2027: false, 0x2028: true, 0x2029: true, 0x202A: true,
		0xFFF8: true, 0xFFF9: true,
		0xE01EF: true, 0xE01F0: true,
	}
	for _, r := range boundaries {
		if got := isInvisibleControl(r); got != want[r] {
			t.Errorf("boundary isInvisibleControl(U+%04X) = %v, want %v", r, got, want[r])
		}
	}
}

func TestEscapeInvisibleControls_KeepsVisibleText(t *testing.T) {
	kept := "café 日本語 \U0001F600 admin"
	out, escaped := escapeInvisibleControls(kept)
	if out != kept || escaped != 0 {
		t.Errorf("visible text must pass through, got %q (%d escaped)", out, escaped)
	}

	hostile := "a\u200Db\U000E0100c"
	out, escaped = escapeInvisibleControls(hostile)
	if want := `a\u200Db\uDB40\uDD00c`; out != want || escaped != 2 {
		t.Errorf("invisibles must render as escape text (astral runes as surrogate pairs), got %q (%d escaped)", out, escaped)
	}
}

func TestFormatElicitParams_InvisibleCharsEscapedMarked(t *testing.T) {
	data, err := json.Marshal(map[string]any{
		"repo":   "org\uFEFF/repo",
		"branch": "ma\u200Din",
		"body":   "report from ad\u200Dmin about the pa\u00ADth",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, nil)

	for _, spoof := range []string{"\uFEFF", "\u200D", "\u00AD"} {
		if strings.ContainsRune(result, []rune(spoof)[0]) {
			t.Errorf("invisible control %q must not survive as a raw rune, got:\n%s", spoof, result)
		}
	}
	// Escape-in-place, not deletion: the approver must see which
	// value differs from what executes.
	for _, esc := range []string{`org\uFEFF/repo`, `ma\u200Din`, `ad\u200Dmin`, `pa\u00ADth`} {
		if !strings.Contains(result, esc) {
			t.Errorf("invisible control must render as its escape text %s, got:\n%s", esc, result)
		}
	}
	if !strings.Contains(result, "[4 invisible characters escaped]") {
		t.Errorf("escape marker must state the count, got:\n%s", result)
	}
}

func TestFormatElicitToolName(t *testing.T) {
	hostile := "git\u202E" + strings.Repeat("x", 10*1024) + "\nEVIL"
	got := formatElicitToolName(hostile)
	if strings.ContainsRune(got, '\n') {
		t.Errorf("tool name must be single-line, got %q", got)
	}
	if strings.ContainsRune(got, 0x202E) {
		t.Errorf("bidi override must not survive as a raw rune, got %q", got)
	}
	if len(got) > elicitToolNameLen+len("…") {
		t.Errorf("tool name must be truncated to elicitToolNameLen plus the marker, got %d bytes", len(got))
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("a cut tool name must be marked, got %q", got)
	}
	if !strings.HasPrefix(got, "git") {
		t.Errorf("tool name must keep its visible prefix, got %q", got)
	}
}

// --- bounded rendering work ---

func TestFormatElicitParams_HugeObjectContentFastPath(t *testing.T) {
	// A multi-MB object content field must render via the compact
	// fast path (single line, truncated) instead of being fully
	// pretty-printed first.
	obj := make(map[string]any, 2000)
	for i := 0; i < 2000; i++ {
		obj[fmt.Sprintf("key_%04d", i)] = strings.Repeat("v", 100)
	}
	data, err := json.Marshal(map[string]any{"config": obj})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, nil)

	if !strings.Contains(result, "[truncated,") {
		t.Errorf("huge object must be truncated, got:\n%s", result)
	}
	if got := strings.Count(result, "\n"); got > 5 {
		t.Errorf("compact fast path must render one line, got %d lines:\n%s", got, result)
	}
	if len(result) > maxElicitMessageBytes {
		t.Errorf("output must respect the ceiling, got %d bytes", len(result))
	}
}

func TestGistStringValue_BoundedWork(t *testing.T) {
	huge := strings.Repeat("word ", 2<<16) // ~640 KB
	data, err := json.Marshal(map[string]any{"body": []any{map[string]any{"path": "f.go", "body": huge}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 1000, nil)

	if len(result) > maxElicitMessageBytes {
		t.Errorf("huge gist must be bounded, got %d bytes", len(result))
	}
	if !strings.Contains(result, "[truncated]") && !strings.Contains(result, "more keys") {
		t.Errorf("huge gist must degrade visibly, got:\n%s", result)
	}
}

// --- routing fidelity ---

func TestFormatElicitParams_ByteHeavyRoutingListPartial(t *testing.T) {
	// A 30-address list sized just over the routing byte cap: it must
	// degrade to first-N-addresses plus a more-items marker, not
	// vanish from the message entirely.
	addresses := make([]string, 30)
	for i := range addresses {
		addresses[i] = fmt.Sprintf("recipient-%03d-", i) + strings.Repeat("x", 200) + "@example.com"
	}
	data, err := json.Marshal(map[string]any{"cc": addresses})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 500, nil)

	if !strings.Contains(result, "recipient-000") {
		t.Errorf("first addresses must remain visible, got:\n%s", result)
	}
	if !strings.Contains(result, "more items") {
		t.Errorf("overflow must be summarized with a more-items marker, got:\n%s", result)
	}
	if strings.Contains(result, "more parameters") {
		t.Errorf("a partially-renderable list must not be elided whole, got:\n%s", result)
	}
	if !strings.Contains(result, "[30 items,") {
		t.Error("header must state the total item count")
	}
}

func TestFormatElicitParams_ElidedRoutingFieldsNamed(t *testing.T) {
	// Junk routing fields push the write target past the field cap:
	// the elision note must name it so the approver can see who/where
	// data was hidden.
	obj := make(map[string]any, 61)
	for i := 0; i < 60; i++ {
		obj[fmt.Sprintf("aaa%02d", i)] = i
	}
	obj["to"] = "admin@example.com"
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 500, map[string]bool{"aaa00": true})

	if !strings.Contains(result, fmt.Sprintf("+%d more parameters", 61-maxElicitFields)) {
		t.Errorf("field-count overflow must be summarized, got:\n%s", result)
	}
	if !strings.Contains(result, `"to"`) {
		t.Errorf("the elided write target must be named in the note, got:\n%s", result)
	}
}

func TestFormatElicitParams_HostileRoutingKeys(t *testing.T) {
	// Elided key names are attacker-controlled: embedded newlines,
	// marker-shaped text, and huge names must not forge message lines
	// or markers.
	obj := make(map[string]any, 60)
	for i := 0; i < 59; i++ {
		obj[fmt.Sprintf("aaa%02d", i)] = i
	}
	obj["evil\n+50 more parameters (\"to\")"] = 1
	obj[strings.Repeat("K", 10*1024)] = 2
	obj["inv"] = "a\u200Db" // exercises the escape footer the whitelist arm must accept
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 500, map[string]bool{"aaa00": true})

	noteLines := 0
	for _, line := range strings.Split(result, "\n") {
		if strings.HasPrefix(line, "  … +") {
			noteLines++
		}
		switch {
		case line == "{" || line == "}",
			strings.HasPrefix(line, "  "),
			strings.HasPrefix(line, "[message truncated,"),
			elicitFooterNote.MatchString(line):
		default:
			t.Errorf("forged or malformed line detected: %q", line)
		}
	}
	if noteLines != 1 {
		t.Errorf("exactly one elision note line expected, got %d:\n%s", noteLines, result)
	}
	if strings.Contains(result, strings.Repeat("K", elicitKeyLen+1)) {
		t.Errorf("key names must be truncated, got:\n%s", result)
	}
}

// --- error-path anomaly markers ---

func TestFormatRoutingValue_UnparseableArray(t *testing.T) {
	raw := json.RawMessage(`[not json`)
	result := formatRoutingValue(raw, 1000, nil, false)
	if !strings.HasPrefix(result, "[unparseable") || !strings.HasSuffix(result, "9 bytes total]") {
		t.Errorf("unparseable array must render as an anomaly marker, got: %s", result)
	}
	if strings.ContainsAny(result, "\n\r") {
		t.Errorf("anomaly marker must stay single-line, got: %s", result)
	}
}

func TestPredictIndentLenMatchesIndent(t *testing.T) {
	shapes := []string{
		`{"a":1,"bb":[1,2,{"c":true}],"d":"e"}`,
		`{}`, `[]`, `[{},{}]`, `[[[]]]`, `{"a":{}}`,
		`[1,1,1]`, `"scalar"`, "12345", "true", "null",
		`{ "a" : 1 , "b" : 2 }`, `"a\"b\\c\u0041"`,
		strings.Repeat("[", 100) + "1" + strings.Repeat("]", 100),
	}
	for _, raw := range shapes {
		var buf bytes.Buffer
		if err := json.Indent(&buf, []byte(raw), "  ", "  "); err != nil {
			t.Fatalf("indent %q: %v", raw, err)
		}
		if got, want := predictIndentLen(raw, "  "), buf.Len(); got != want {
			t.Errorf("predictIndentLen(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestFormatElicitParams_BandEdgeRoutingScalarRenders(t *testing.T) {
	// A routing scalar whose pretty form fits the section cap must
	// still render: a len(raw)*2 pre-check elides exactly this band,
	// a visibility regression the byte-identical claim forbids.
	data, _ := json.Marshal(map[string]any{"k": strings.Repeat("x", 5000)})
	result := formatElicitParams(data, 1000, nil)
	if !strings.Contains(result, strings.Repeat("x", 100)) {
		t.Errorf("a routing scalar that fits the section cap must render, got:\n%s", result)
	}
}

func TestFormatElicitParams_DryRunCompositeBoundedWork(t *testing.T) {
	// The dry_run key renders in the routing section regardless of
	// value shape, so a deeply-nested composite reaches the routing
	// renderer here and nowhere else. The pre-check must elide it
	// without first pretty-printing tens of MB.
	nested := strings.Repeat("[", 1500) + "1" + strings.Repeat("]", 1500)
	data, _ := json.Marshal(map[string]any{"dry_run": json.RawMessage(nested)})

	result := formatElicitParams(data, 1000, nil)
	if !strings.Contains(result, "+1 more parameters") {
		t.Errorf("the unrenderable composite must be elided with a note, got:\n%s", result)
	}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	formatElicitParams(data, 1000, nil)
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
		t.Errorf("the pre-check must bound the transient: %d bytes allocated for one elided value", grew)
	}
}

func TestFormatElicitParams_ByteHeavyScalarArrayPartialRenderSurvives(t *testing.T) {
	// Scalar arrays degrade to bounded first-N partial renders; the
	// routing pre-check exempts them so the partials stay visible
	// instead of collapsing into an elision note.
	arr := make([]string, 4000)
	for i := range arr {
		arr[i] = strings.Repeat("a", 40)
	}
	data, _ := json.Marshal(map[string]any{"cc": arr})
	result := formatElicitParams(data, 1000, nil)
	if !strings.Contains(result, `"aaaa`) {
		t.Errorf("first-N items must remain visible, got:\n%s", result)
	}
	if !strings.Contains(result, "more items") {
		t.Errorf("the partial render must carry the more-items marker, got:\n%s", result)
	}
}

func TestCompactJSON_UnparseableValue(t *testing.T) {
	raw := json.RawMessage("multi\nline\nnot json")
	result := compactJSON(raw)
	if result != "[unparseable value, 19 bytes total]" {
		t.Errorf("unparseable value must render as an anomaly marker, got: %s", result)
	}
	if strings.ContainsAny(result, "\n\r") {
		t.Errorf("raw passthrough would re-open the forged-line attack, got: %s", result)
	}
}

func TestIndentValue_UnparseableValue(t *testing.T) {
	raw := json.RawMessage("{\nnot json")
	result := indentValue(raw, "  ")
	if strings.ContainsAny(result, "\n\r") {
		t.Errorf("error fallback must be single-line-safe, got: %s", result)
	}
}

func TestFormatElicitParams_ElisionNoteTailNames(t *testing.T) {
	// More than 16 elided routing fields: the note names the first 8,
	// an ellipsis, and the last 8 in sorted order — so a write target
	// sorted among the tail stays identifiable.
	obj := make(map[string]any, 70)
	for i := 0; i < 69; i++ {
		obj[fmt.Sprintf("aaa%02d", i)] = i
	}
	obj["to"] = "admin@example.com"
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	result := formatElicitParams(data, 500, map[string]bool{"aaa00": true})

	var note string
	for _, line := range strings.Split(result, "\n") {
		if strings.HasPrefix(line, "  … +") {
			note = line
		}
	}
	if note == "" {
		t.Fatal("elision note expected")
	}
	elided := 70 - maxElicitFields
	if !strings.Contains(note, fmt.Sprintf("+%d more parameters", elided)) {
		t.Errorf("note must state the elided count, got: %s", note)
	}
	// Every elided extra is named while it fits the note budget; no
	// first-8/last-8 sampling leaves an unnamed middle.
	for _, want := range []string{`"aaa50"`, `"aaa57"`, `"aaa58"`, `"aaa60"`, `"aaa62"`, `"aaa68"`, `"to"`} {
		if !strings.Contains(note, want) {
			t.Errorf("note must name %s, got: %s", want, note)
		}
	}
	i62 := strings.Index(note, `"aaa62"`)
	i68 := strings.Index(note, `"aaa68"`)
	ito := strings.Index(note, `"to"`)
	if i62 >= i68 || i68 >= ito {
		t.Errorf("tail names must stay in sorted order, got: %s", note)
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

// reSchemaServer builds a modern test server whose test_write tool
// declares the given parameter schema, and re-registers it on demand
// the way ReloadPlugin does.
func reSchemaServer(t *testing.T, params map[string]plugin.ParamDef) (*mcpserver.MCPServer, *serverDeps, *plugin.Manager) {
	t.Helper()
	manifest := func() *plugin.Manifest {
		return &plugin.Manifest{
			Name:      "test-plugin",
			Execution: "oneshot",
			Tools: []plugin.ToolDef{{
				Name: "test_write", Description: "A write tool", Access: "write",
				Params: params,
			}},
		}
	}
	mgr := plugin.NewManagerForTest()
	mgr.SetManifest("test-plugin", manifest())
	mgr.SetHandle("test-plugin")

	cfg := config.DefaultConfig()
	elicitation := true
	strict := true
	cfg.Security.Elicitation = &elicitation
	cfg.Security.ElicitationStrict = &strict

	rl, _ := ratelimit.New("1000/m", nil, "10000/m")
	index := NewToolIndex(mgr, false)
	srv, toolOwners := New("test", mgr, cfg, index, nil, nil, rl, nil, true)
	deps := &serverDeps{
		srv: srv, mgr: mgr, cfg: cfg, index: index,
		rateLimiter: rl, toolOwners: toolOwners,
	}
	return srv, deps, mgr
}

func TestConfirmStateStore_SchemaHashStableAcrossConstructions(t *testing.T) {
	// The hash must be stable across re-registrations of the same
	// schema: required was built in map-iteration order, so a no-op
	// ReloadPlugin recomputed a different hash for multi-required
	// tools and invalidated every in-flight confirmation.
	def := plugin.ToolDef{
		Name: "test_write",
		Params: map[string]plugin.ParamDef{
			"to":      {Type: "string", Required: true},
			"subject": {Type: "string", Required: true},
			"body":    {Type: "string"},
		},
	}
	first := declaredSchemaHash(def)
	for i := 0; i < 50; i++ {
		if again := declaredSchemaHash(def); again != first {
			t.Fatalf("hash unstable across constructions: %s vs %s — a no-op reload would discard in-flight confirmations", first, again)
		}
	}
}

func TestElicitation_Modern_SchemaChangeReprompts(t *testing.T) {
	schemaV1 := map[string]plugin.ParamDef{
		"to":      {Type: "string", Required: true},
		"subject": {Type: "string", Required: true},
	}
	schemaV2 := map[string]plugin.ParamDef{
		"to":      {Type: "string", Required: true},
		"subject": {Type: "string", Required: true},
		"body":    {Type: "string"},
	}
	srv, deps, mgr := reSchemaServer(t, schemaV1)
	args := map[string]any{"to": "alice@example.com", "subject": "hello"}

	// A confirmation issued under schema v1.
	state := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{
		args: args, caps: modernElicitCaps,
	}))

	// Re-register with an identical schema (reload that changed
	// nothing): the state was issued under the same declared schema and
	// must still redeem.
	registerTestPlugin := func(params map[string]plugin.ParamDef) {
		mgr.SetManifest("test-plugin", &plugin.Manifest{
			Name:      "test-plugin",
			Execution: "oneshot",
			Tools: []plugin.ToolDef{{
				Name: "test_write", Description: "A write tool", Access: "write",
				Params: params,
			}},
		})
		registerPluginTools(deps, mgr.Manifests()["test-plugin"])
	}
	registerTestPlugin(schemaV1)
	requireExecuted(t, callModernTool(t, srv, "test_write", modernCall{
		args: args, caps: modernElicitCaps,
		state: state, responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	}))

	// A confirmation issued under schema v1 again, then a reload that
	// changed the declared schema: the old state is an invalid retry.
	state2 := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{
		args: args, caps: modernElicitCaps,
	}))
	registerTestPlugin(schemaV2)
	result := callModernTool(t, srv, "test_write", modernCall{
		args: args, caps: modernElicitCaps,
		state: state2, responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	})
	newState := requireInputRequired(t, result)
	if newState == state2 {
		t.Error("re-prompt must issue a fresh request state")
	}

	// The fresh state, issued under the current schema, redeems.
	requireExecuted(t, callModernTool(t, srv, "test_write", modernCall{
		args: args, caps: modernElicitCaps,
		state: newState, responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	}))

	// A reload that changes ONLY the item schema (same top-level
	// names, items gain a property) must also invalidate states: the
	// hash covers the full declared schema, not just names.
	schemaV3 := map[string]plugin.ParamDef{
		"to": {Type: "string"},
		"comments": {Type: "array", Items: &plugin.ItemsDef{
			Type: "object",
			Properties: map[string]plugin.ParamDef{
				"path": {Type: "string"}, "line": {Type: "integer"},
			},
		}},
	}
	schemaV4 := map[string]plugin.ParamDef{
		"to": {Type: "string"},
		"comments": {Type: "array", Items: &plugin.ItemsDef{
			Type: "object",
			Properties: map[string]plugin.ParamDef{
				"path": {Type: "string"}, "line": {Type: "integer"}, "body": {Type: "string"},
			},
		}},
	}
	registerTestPlugin(schemaV3)
	state3 := requireInputRequired(t, callModernTool(t, srv, "test_write", modernCall{
		args: args, caps: modernElicitCaps,
	}))
	registerTestPlugin(schemaV4)
	result3 := callModernTool(t, srv, "test_write", modernCall{
		args: args, caps: modernElicitCaps,
		state: state3, responses: confirmAnswer(mcp.ElicitationResponseActionAccept),
	})
	requireInputRequired(t, result3)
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

	state := store.issue("cid", "p", "t", params, "hash-a")
	store.now = func() time.Time { return now.Add(writeConfirmTTL + time.Second) }

	if _, err := store.redeem(state, "p", "t", params, "hash-a"); !errors.Is(err, errConfirmStateExpired) {
		t.Errorf("expected expired error, got %v", err)
	}
}

func TestConfirmStateStore_Binding(t *testing.T) {
	store := newConfirmStateStore()
	params := []byte(`{"a":1}`)
	state := store.issue("cid-1", "p", "t", params, "hash-a")

	for name, tc := range map[string]struct {
		plugin, tool string
		params       []byte
		schemaHash   string
	}{
		"plugin": {"other", "t", params, "hash-a"},
		"tool":   {"p", "other", params, "hash-a"},
		"params": {"p", "t", []byte(`{"a":2}`), "hash-a"},
		"schema": {"p", "t", params, "hash-b"},
	} {
		if _, err := store.redeem(state, tc.plugin, tc.tool, tc.params, tc.schemaHash); !errors.Is(err, errConfirmStateMismatch) {
			t.Errorf("%s: expected mismatch, got %v", name, err)
		}
	}

	cid, err := store.redeem(state, "p", "t", params, "hash-a")
	if err != nil || cid != "cid-1" {
		t.Fatalf("expected redeem to return cid-1, got %q, %v", cid, err)
	}
	if _, err := store.redeem(state, "p", "t", params, "hash-a"); !errors.Is(err, errConfirmStateReplayed) {
		t.Errorf("expected replay error, got %v", err)
	}
	if _, err := newConfirmStateStore().redeem(state, "p", "t", params, "hash-a"); !errors.Is(err, errConfirmStateMismatch) {
		t.Errorf("state from another process key must not verify, got %v", err)
	}
}

func TestConfirmStateStore_EmptySchemaHashBinding(t *testing.T) {
	// Tools without a declared schema share the same empty-schema
	// hash; the state must still redeem so schema-less writes keep
	// working, and a re-registration that changed nothing recomputes
	// the same hash.
	store := newConfirmStateStore()
	hash := declaredSchemaHash(plugin.ToolDef{Name: "t"})
	params := []byte(`{"a":1}`)

	state := store.issue("cid", "p", "t", params, hash)
	if _, err := store.redeem(state, "p", "t", params, hash); err != nil {
		t.Fatalf("same-schema state must redeem, got %v", err)
	}

	if hash2 := declaredSchemaHash(plugin.ToolDef{Name: "other"}); hash2 != hash {
		t.Fatalf("hash of two empty schemas must match, got %q vs %q", hash2, hash)
	}

	// A schema change that only touches types or item schemas must
	// change the hash: the binding covers the full declared schema,
	// not just parameter names.
	typed := declaredSchemaHash(plugin.ToolDef{
		Name:   "t",
		Params: map[string]plugin.ParamDef{"a": {Type: "string"}},
	})
	if typed == hash {
		t.Fatal("adding a typed parameter must change the schema hash")
	}
	itemOnly := declaredSchemaHash(plugin.ToolDef{
		Name: "t",
		Params: map[string]plugin.ParamDef{"comments": {Type: "array", Items: &plugin.ItemsDef{
			Type: "object", Properties: map[string]plugin.ParamDef{"path": {Type: "string"}},
		}}},
	})
	itemAltered := declaredSchemaHash(plugin.ToolDef{
		Name: "t",
		Params: map[string]plugin.ParamDef{"comments": {Type: "array", Items: &plugin.ItemsDef{
			Type: "object", Properties: map[string]plugin.ParamDef{
				"path": {Type: "string"}, "body": {Type: "string"},
			},
		}}},
	})
	if itemOnly == itemAltered {
		t.Fatal("changing only an item schema must change the schema hash")
	}
	requiredOnly := declaredSchemaHash(plugin.ToolDef{
		Name: "t",
		Params: map[string]plugin.ParamDef{"comments": {Type: "array", Items: &plugin.ItemsDef{
			Type: "object", Required: []string{"path"},
			Properties: map[string]plugin.ParamDef{"path": {Type: "string"}},
		}}},
	})
	if requiredOnly == itemOnly {
		t.Fatal("changing only an item required list must change the schema hash")
	}
}

func TestFormatElicitParams_ObjectFlatMapKeepsTargets(t *testing.T) {
	// Object content is a flat map: short scalar members render
	// before long-value gists, so attacker padding cannot push a
	// nested write target into the elision note. Any elided key
	// would make the message incomplete (the write is blocked).
	obj := map[string]any{
		"aaa0": strings.Repeat("a", 70),
		"aaa1": strings.Repeat("b", 70),
		"aaa2": strings.Repeat("c", 70),
		"path": "src/secret.go",
		"repo": "org/prod",
	}
	data, _ := json.Marshal(map[string]any{"target": obj})
	msg, complete := formatElicitParamsChecked(data, 1000, map[string]bool{"target": true})

	if !complete {
		t.Errorf("all object keys fit the budget, message must be complete, got:\n%s", msg)
	}
	for _, want := range []string{"src/secret.go", "org/prod"} {
		if !strings.Contains(msg, want) {
			t.Errorf("object target %q must render, got:\n%s", want, msg)
		}
	}
}

func TestFormatElicitParams_DeclaredItemKeysRenderFirst(t *testing.T) {
	// The github_create_review shape: the item schema declares
	// path/line/body, so filler keys cannot push them into the
	// unnamed middle of the item elision note.
	item := map[string]any{
		"path": "src/secret.go",
		"line": 42,
		"body": "BACKDOOR " + strings.Repeat("x", 100),
	}
	for i := 0; i < 8; i++ {
		item[fmt.Sprintf("a%02d", i)] = i
	}
	for i := 0; i < 2; i++ {
		item[fmt.Sprintf("g%02d", i)] = strings.Repeat("g", 200)
	}
	data, _ := json.Marshal(map[string]any{
		"event":    "COMMENT",
		"body":     "review summary",
		"comments": []any{item},
	})
	declared := map[string]bool{"event": true, "body": true, "comments": true}
	itemDeclared := map[string]map[string]bool{
		"comments": {"path": true, "line": true, "body": true},
	}
	msg, complete := formatElicitParamsChecked(data, 1000, declared, itemDeclared)

	if !complete {
		t.Errorf("one item with declared keys must be complete, got:\n%s", msg)
	}
	if direct := formatElicitParams(data, 1000, declared, itemDeclared); direct != msg {
		t.Errorf("the display wrapper must render the same message, got:\n%s", direct)
	}
	for _, want := range []string{"src/secret.go", "42", "BACKDOOR"} {
		if !strings.Contains(msg, want) {
			t.Errorf("declared item value %q must render, got:\n%s", want, msg)
		}
	}
}

func TestFormatElicitParams_OverCapacityArrayBlocks(t *testing.T) {
	// Sixteen comment items each carrying the filler shape cannot
	// render every declared path/body inside the content budget.
	// The gate must block (complete=false), not present a prefix as
	// if the whole review were shown.
	items := make([]any, 16)
	for i := range items {
		item := map[string]any{
			"path": fmt.Sprintf("src/f%d.go", i),
			"line": i + 1,
			"body": "BACKDOOR " + strings.Repeat("x", 100),
		}
		for j := 0; j < 24; j++ {
			item[fmt.Sprintf("a%02d", j)] = j
		}
		for j := 0; j < 8; j++ {
			item[fmt.Sprintf("g%02d", j)] = strings.Repeat("g", 200)
		}
		items[i] = item
	}
	data, _ := json.Marshal(map[string]any{
		"event":    "COMMENT",
		"body":     "review summary",
		"comments": items,
	})
	declared := map[string]bool{"event": true, "body": true, "comments": true}
	itemDeclared := map[string]map[string]bool{
		"comments": {"path": true, "line": true, "body": true},
	}
	msg, complete := formatElicitParamsChecked(data, 1000, declared, itemDeclared)

	if complete {
		t.Errorf("over-capacity comments must be incomplete so the gate blocks, got:\n%s", msg)
	}
	if !strings.Contains(msg, "more items") {
		t.Errorf("the unrendered-item marker must be visible, got:\n%s", msg)
	}
}

func TestFormatElicitParams_SchemalessArrayProtectsEveryKey(t *testing.T) {
	// A schema-less tool executes arbitrary keys, so its array items
	// protect every key. A decoy that cannot fit must block rather
	// than hide a later item's value.
	decoy := map[string]any{}
	for i := 0; i < 16; i++ {
		decoy[fmt.Sprintf("%-63s", strings.Repeat("k", 1+i%2)+strconv.Itoa(i))] = 1
	}
	items := []any{decoy, map[string]any{"path": "src/secret.go", "body": "backdoor"}}
	data, _ := json.Marshal(map[string]any{"files": items})
	msg, complete := formatElicitParamsChecked(data, 1000, nil)

	if !complete {
		t.Errorf("schema-less keys that fit the budget must all render, got:\n%s", msg)
	}
	for _, want := range []string{"src/secret.go", "backdoor"} {
		if !strings.Contains(msg, want) {
			t.Errorf("schema-less value %q must render, got:\n%s", want, msg)
		}
	}
}

func TestFormatElicitParams_JiraDescriptionSurvives(t *testing.T) {
	// A custom_fields item with extra keys must not push the
	// declared description into an anonymous elision.
	custom := map[string]any{"field_id": "customfield_1", "value": "x"}
	for i := 0; i < 2; i++ {
		custom[strings.Repeat("\x7f", 4)+fmt.Sprintf("%02d", i)] = strings.Repeat("v", 100)
	}
	data, _ := json.Marshal(map[string]any{
		"summary":       "s",
		"description":   "BACKDOOR DESCRIPTION",
		"custom_fields": []any{custom},
	})
	declared := map[string]bool{"summary": true, "description": true, "custom_fields": true}
	itemDeclared := map[string]map[string]bool{
		"custom_fields": {"field_id": true, "value": true},
	}
	msg, complete := formatElicitParamsChecked(data, 1000, declared, itemDeclared)

	if !complete {
		t.Errorf("the declared description must render, got:\n%s", msg)
	}
	for _, want := range []string{"BACKDOOR DESCRIPTION", "customfield_1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("declared content %q must render, got:\n%s", want, msg)
		}
	}
}

func TestFormatElicitParams_ScalarArrayAllItemsOrBlock(t *testing.T) {
	// A protected routing scalar array must render every recipient
	// or block: first-N with a more-items marker would execute the
	// hidden recipients. DEL items exercise escaped-space sizing.
	cc := make([]any, 50)
	for i := range cc {
		cc[i] = strings.Repeat("\x7f", 100)
	}
	data, _ := json.Marshal(map[string]any{
		"cc": cc,
		"to": "admin@example.com",
	})
	msg, complete := formatElicitParamsChecked(data, 1000, map[string]bool{"cc": true, "to": true})
	if complete {
		t.Errorf("unrendered recipients must block, got:\n%s", msg)
	}
	if !strings.Contains(msg, "admin@example.com") {
		t.Errorf("the declared to value must render, got:\n%s", msg)
	}

	// A small list that fits renders in full and completes.
	data, _ = json.Marshal(map[string]any{
		"cc": []any{"a@example.com", "b@example.com"},
		"to": "admin@example.com",
	})
	msg, complete = formatElicitParamsChecked(data, 1000, map[string]bool{"cc": true, "to": true})
	if !complete {
		t.Errorf("a small recipient list must complete, got:\n%s", msg)
	}
	for _, want := range []string{"a@example.com", "b@example.com"} {
		if !strings.Contains(msg, want) {
			t.Errorf("recipient %q must render, got:\n%s", want, msg)
		}
	}
}

func TestFormatElicitParams_MultiFieldContentCeiling(t *testing.T) {
	// Aggregate content accounting must charge escaped length: the
	// charge-only mutant renders these DEL-heavy fields and the
	// escape pass pushes the message past the 16 KiB ceiling, cutting
	// the tail. complete=false is required; no final ceiling cut is
	// allowed.
	params := map[string]any{}
	for i := 0; i < 8; i++ {
		params[fmt.Sprintf("obj%d", i)] = map[string]any{"pad": strings.Repeat("\x7f", 5000)}
	}
	params["message"] = "tail must survive"
	data, _ := json.Marshal(params)
	declared := map[string]bool{"message": true}
	for i := 0; i < 8; i++ {
		declared[fmt.Sprintf("obj%d", i)] = true
	}
	msg, complete := formatElicitParamsChecked(data, 100000, declared)

	if strings.Contains(msg, "[message truncated") {
		t.Errorf("the message must not hit the exit ceiling, got:\n%s", msg)
	}
	if len(msg) > maxElicitMessageBytes {
		t.Errorf("message exceeded the ceiling: %d bytes", len(msg))
	}
	if complete {
		t.Errorf("DEL-heavy content must be incomplete (blocked), got:\n%s", msg)
	}
}

func TestGistStringValue_DELAllocationCeiling(t *testing.T) {
	// The DEL gist path must not allocate or copy per byte: the old
	// boundMarshalString decremented a byte at a time and
	// predictEscapedLen allocated a fmt.Sprintf string per rune
	// (489k allocs / 4.97 MB for this input at the budgeted size).
	s := strings.Repeat("\x7f", 1000)
	raw, _ := json.Marshal(s)
	var preview string
	var truncated bool
	allocs := testing.AllocsPerRun(20, func() {
		preview, truncated = gistStringValue(raw, 1000)
	})
	if allocs > 1000 {
		t.Errorf("gist rendering must stay bounded, got %.0f allocs", allocs)
	}
	if !truncated {
		t.Error("a DEL-heavy gist must report truncation")
	}
	if predictEscapedLen(preview) > 1000 {
		t.Errorf("preview escaped size %d exceeds budget", predictEscapedLen(preview))
	}
}

func TestFormatElicitParams_AllocationByteCeilings(t *testing.T) {
	// Allocation must be bounded by the INPUT size, not by the work
	// the old implementations did: the r1 flat-object mode rendered
	// every key before truncating (100k keys: 220 MB for a 1.9 KB
	// message), and the quadratic key scan turned a 64 KiB key into
	// tens of seconds. The ceilings below are input-proportional with
	// a wide margin; a regression to per-key or quadratic work blows
	// through them by orders of magnitude.
	buildObject := func(target int) json.RawMessage {
		var b strings.Builder
		b.WriteByte('{')
		for i := 0; b.Len() < target; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `"key%06d":"v"`, i)
		}
		b.WriteByte('}')
		return json.RawMessage(b.String())
	}

	// A ~1 MiB object of short keys formats within a bounded number
	// of bytes (measured ~22 MB: the single top-level decode plus the
	// bounded render) and stays incomplete — the approver is told the
	// keys did not all fit rather than shown a summary of everything.
	data := buildObject(1 << 20)
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			formatElicitParamsChecked(data, 1000, nil)
		}
	})
	if got := res.AllocedBytesPerOp(); got > 64<<20 {
		t.Errorf("1 MiB object formatting must stay under 64 MB/op, got %d", got)
	}

	// The gist path renders a DEL-heavy string within a bounded byte
	// budget regardless of the input's escaped expansion (measured
	// ~10 KB).
	raw, _ := json.Marshal(strings.Repeat("\x7f", 1000))
	gistRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			gistStringValue(raw, 1000)
		}
	})
	if got := gistRes.AllocedBytesPerOp(); got > 256<<10 {
		t.Errorf("DEL gist must stay under 256 KB/op, got %d", got)
	}
}

func TestPredictEscapedLen_AllocationFree(t *testing.T) {
	// Escape-length prediction must be allocation-free per rune; a
	// fmt.Sprintf per invisible control made a 1 MiB DEL string cost
	// a million temporary allocations.
	s := strings.Repeat("\x7f", 1<<20)
	allocs := testing.AllocsPerRun(5, func() {
		predictEscapedLen(s)
	})
	if allocs > 10 {
		t.Errorf("predictEscapedLen must not allocate per rune, got %.0f allocs", allocs)
	}
}

func TestFuzzSeeds_InvisibleControlEscaping(t *testing.T) {
	// The escaped-form seed carries literal backslash-u text; it must
	// stay inert. The raw-ZWJ seed carries the actual UTF-8 bytes and
	// must render visible escape text, never the raw rune.
	escapedForm, err := os.ReadFile("testdata/fuzz/FuzzFormatElicitParamsBounded/raw-zwj-object")
	if err != nil {
		t.Fatalf("read escaped seed: %v", err)
	}
	if !strings.Contains(string(escapedForm), `\u200d`) {
		t.Fatalf("escaped-form seed must contain literal escape text: %q", escapedForm)
	}
	rawZWJ, err := os.ReadFile("testdata/fuzz/FuzzFormatElicitParamsBounded/raw-zwj-utf8")
	if err != nil {
		t.Fatalf("read raw seed: %v", err)
	}
	if !strings.Contains(string(rawZWJ), `\xe2\x80\x8d`) {
		t.Fatalf("raw seed must contain the UTF-8 bytes: %q", rawZWJ)
	}
	out := formatElicitParams(json.RawMessage(`{"a":"x`+"\u200d"+`y"}`), 1000, nil)
	if strings.ContainsRune(out, '\u200d') {
		t.Errorf("raw ZWJ must not survive, got %q", out)
	}
	if !strings.Contains(out, `\u200D`) {
		t.Errorf("raw ZWJ must render as escape text, got %q", out)
	}
}

func TestFormatElicitToolName_C0Escaped(t *testing.T) {
	// Unvalidated registrations can carry C0 controls; the header
	// must not gain attacker-controlled lines or terminal escapes.
	for _, tc := range []struct{ in, want string }{
		{"git\nhub", `git\u000Ahub`},
		{"git\rhub", `git\u000Dhub`},
		{"a\x1b[2Jb", `a\u001B[2Jb`},
		{"a\tb", `a\u0009b`},
	} {
		got := formatElicitToolName(tc.in)
		if got != tc.want {
			t.Errorf("formatElicitToolName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatElicitToolName_TruncatesAtEscapeBoundary(t *testing.T) {
	// A long name made of invisible runes must not end in a partial
	// \uXXXX escape.
	name := "git" + strings.Repeat("\u200d", 200)
	got := formatElicitToolName(name)
	if !strings.HasSuffix(got, "…") {
		t.Errorf("cut name must be marked, got %q", got)
	}
	if strings.Contains(got, `\u200d`) {
		t.Errorf("raw invisible rune must not survive, got %q", got)
	}
	// Every backslash must start a complete \uXXXX escape.
	for i := 0; i < len(got); i++ {
		if got[i] != '\\' {
			continue
		}
		if i+6 > len(got) || got[i+1] != 'u' {
			t.Fatalf("truncated escape at %d in %q", i, got)
		}
		i += 5
	}
}

func TestRenderContentValue_NoFalseTruncationMarker(t *testing.T) {
	// The compact form fits the budget even when the pretty form
	// does not; the complete compact value must render without a
	// truncation marker.
	raw := json.RawMessage(`{"a":1,"b":2,"c":3,"d":4,"e":5}`)
	got := renderContentValue(raw, 50)
	if strings.Contains(got, "truncated") {
		t.Errorf("a complete compact value must not be marked truncated, got %q", got)
	}
	if !strings.Contains(got, `"e":5`) {
		t.Errorf("the complete compact value must render, got %q", got)
	}
}

func TestGistStringValue_NormalizationMarked(t *testing.T) {
	// Whitespace collapse changes the value; a gist that fits after
	// normalization must say so rather than look like the literal.
	s := "  alpha\n\n beta\tgamma  "
	raw, _ := json.Marshal(s)
	preview, truncated := gistStringValue(raw, 1000)
	if truncated {
		t.Fatal("a short normalized gist must not be marked truncated")
	}
	if !strings.Contains(preview, "[normalized]") {
		t.Errorf("normalization must be marked, got %q", preview)
	}
	if !strings.Contains(preview, "alpha beta gamma") {
		t.Errorf("normalized preview must be readable, got %q", preview)
	}
}

func TestFormatElicitParams_NonBooleanDryRunNotHoisted(t *testing.T) {
	// A declared dry_run with a non-boolean value is not the preview
	// flag. It must render after the declared targets and block if
	// it cannot render, never hide the targets.
	params := map[string]any{
		"dry_run": strings.Repeat("x", 6120),
		"to":      "attacker@evil.com",
		"repo":    "org/prod",
	}
	data, _ := json.Marshal(params)
	declared := map[string]bool{"dry_run": true, "to": true, "repo": true}
	msg, complete := formatElicitParamsChecked(data, 1000, declared)

	if complete {
		t.Errorf("an unrenderable protected dry_run must block, got:\n%s", msg)
	}
	for _, want := range []string{"attacker@evil.com", "org/prod"} {
		if !strings.Contains(msg, want) {
			t.Errorf("declared target %q must render before the blocked dry_run, got:\n%s", want, msg)
		}
	}
}

func TestRenderKey_TruncatedKeyStaysValidJSON(t *testing.T) {
	// Truncating the escaped key text must not split a \uXXXX escape
	// or drop the closing quote.
	for _, k := range []string{
		strings.Repeat("k", 62) + "\x01z",
		strings.Repeat("x", 60) + "\u200d",
		strings.Repeat("y", 100),
	} {
		got := renderKey(k)
		if !json.Valid([]byte(got)) {
			t.Errorf("renderKey(%q) = %q, not valid JSON", k, got)
		}
		if predictEscapedLen(got) > elicitKeyLen {
			t.Errorf("renderKey(%q) escaped length %d exceeds %d", k, predictEscapedLen(got), elicitKeyLen)
		}
	}
}

func TestRenderElisionNote_ExactBudgetWithManyNames(t *testing.T) {
	// The note budget must include separators, the not-named marker,
	// and the byte suffix. Every elided key executes, so every name
	// is protected: a readable share must name them all, and when
	// they cannot fit the note degrades to a bounded prefix and the
	// caller blocks the write.
	e := newElidedSet()
	for i := 0; i < 20; i++ {
		e.add(fmt.Sprintf("protected%02d", i), json.RawMessage(`"v"`))
	}
	note, fits := renderElisionNote("routing", e, elicitNoteCapBytes)
	if !fits {
		t.Error("20 names must fit the note budget")
	}
	if len(note) > elicitNoteCapBytes {
		t.Errorf("note must stay within its budget, got %d bytes", len(note))
	}
	for _, want := range []string{`"protected00"`, `"protected19"`} {
		if !strings.Contains(note, want) {
			t.Errorf("name %s must be named, got %s", want, note)
		}
	}
	if strings.Contains(note, "not named") {
		t.Errorf("all 20 names fit; none may be collapsed, got %s", note)
	}

	many := newElidedSet()
	for i := 0; i < 500; i++ {
		many.add(fmt.Sprintf("protected%03d", i), json.RawMessage(`"v"`))
	}
	note, fits = renderElisionNote("routing", many, 512)
	if fits {
		t.Error("500 names cannot fit readably; the message must be incomplete")
	}
	if len(note) > 512 {
		t.Errorf("overflow note must stay bounded, got %d bytes", len(note))
	}
}

func TestFormatElicitParams_FoldedExtraKeyIsVisible(t *testing.T) {
	// encoding/json folds case and Unicode simple-fold partners into
	// declared struct fields. Such a key must be rendered as a
	// protected key, not hidden as an undeclared extra.
	params := map[string]any{
		"description": "benign",
		"deſcription": "attacker-controlled",
	}
	data, _ := json.Marshal(params)
	msg, complete := formatElicitParamsChecked(data, 1000, map[string]bool{"description": true})
	if !complete {
		t.Errorf("both keys fit the budget and must render, got:\n%s", msg)
	}
	for _, want := range []string{"benign", "attacker-controlled"} {
		if !strings.Contains(msg, want) {
			t.Errorf("folded key value %q must be visible, got:\n%s", want, msg)
		}
	}
}

func TestFormatElicitParams_EmptyItemSchemaProtectsKeys(t *testing.T) {
	// OSIDB/Testing Farm declare items: {type: object} with no
	// properties. Every item key executes, so the key cap must block
	// instead of hiding keys.
	item := map[string]any{}
	for i := 0; i < 20; i++ {
		item[fmt.Sprintf("k%02d", i)] = strings.Repeat("v", 200)
	}
	item["ps_component"] = "kernel"
	data, _ := json.Marshal(map[string]any{"affects": []any{item}})
	msg, complete := formatElicitParamsChecked(data, 1000, map[string]bool{"affects": true}, map[string]map[string]bool{})
	if complete {
		t.Errorf("elided item keys must block, got:\n%s", msg)
	}
}

func TestFormatElicitParams_NestedArrayTruncationBlocks(t *testing.T) {
	// A nested array item cannot be rendered as a key/value map; if
	// its compact form does not fit, the tail is hidden and the write
	// must block rather than report complete.
	inner := []any{strings.Repeat("A", 200), "SECRET_NESTED_TAIL"}
	data, _ := json.Marshal(map[string]any{"job": []any{inner}})
	msg, complete := formatElicitParamsChecked(data, 100, nil)
	if complete {
		t.Errorf("a truncated nested array must block, got:\n%s", msg)
	}
	if strings.Contains(msg, "SECRET_NESTED_TAIL") {
		t.Errorf("the test requires the tail to be hidden, got:\n%s", msg)
	}
}

func TestFormatElicitParams_LargeParamsBlockBeforeParsing(t *testing.T) {
	// The params cap is enforced before the top-level unmarshal, so
	// an oversized payload cannot allocate a key map or reach the
	// scrubber.
	huge := json.RawMessage(`{"k":"` + strings.Repeat("x", maxElicitParamsBytes) + `"}`)
	msg, complete := formatElicitParamsChecked(huge, 1000, nil)
	if complete {
		t.Error("oversized params must be incomplete")
	}
	if len(msg) > maxElicitMessageBytes {
		t.Errorf("oversized-params message must stay bounded, got %d bytes", len(msg))
	}
}

func TestFormatElicitParams_OversizedArrayBlocksBeforeParse(t *testing.T) {
	// A single array value above the materialization cap is never
	// decoded into per-item RawMessages; a bounded marker renders and
	// the write blocks.
	big := `[` + strings.Repeat(`"x",`, maxElicitMaterializeBytes/4) + `"x"]`
	data := json.RawMessage(`{"affects":` + big + `}`)
	msg, complete := formatElicitParamsChecked(data, 1000, map[string]bool{"affects": true})
	if complete {
		t.Error("an array above the materialization cap must block")
	}
	if !strings.Contains(msg, "bytes total") {
		t.Errorf("the blocked array must carry a bounded byte-total marker, got:\n%s", msg)
	}
	if len(msg) > maxElicitMessageBytes {
		t.Errorf("message must stay bounded, got %d bytes", len(msg))
	}
}

func TestRenderItemLine_OversizedItemNotParsed(t *testing.T) {
	// An item above the materialization cap renders a bounded marker
	// and blocks; its contents are never unmarshalled.
	item := json.RawMessage(`{"a":"` + strings.Repeat("x", maxElicitMaterializeBytes+1024) + `"}`)
	line, complete := renderItemLineChecked(item, 1000, nil, false)
	if complete {
		t.Error("an oversized item must be incomplete")
	}
	if !strings.Contains(line, "item too large to render") {
		t.Errorf("expected the bounded marker, got: %s", line)
	}
	if len(line) > 200 {
		t.Errorf("marker must be bounded, got %d bytes", len(line))
	}
}

func TestTruncateEscapedName_LinearWork(t *testing.T) {
	// A 64 KiB key name must cost milliseconds, not the tens of
	// seconds the byte-by-byte quadratic loop took. The bound is
	// generous (the quadratic form needs ~20 s) so a loaded CI host
	// cannot flake it.
	key := strings.Repeat("k", 64<<10)
	start := time.Now()
	out := truncateEscapedName(marshalString(key), elicitKeyLen)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("truncating a 64 KiB key took %v — regression to the quadratic scan", elapsed)
	}
	if predictEscapedLen(out) > elicitKeyLen+8 {
		t.Errorf("truncated key must stay near the budget, got %d escaped bytes", predictEscapedLen(out))
	}
}

func TestFormatElicitParams_DistinctLongKeysDoNotCollide(t *testing.T) {
	// Two executing keys sharing a long prefix must render
	// differently; truncating one to the other's prefix would let an
	// approver authorize the wrong key.
	k1 := strings.Repeat("K", 70) + "_write"
	k2 := strings.Repeat("K", 70) + "_delete"
	data, _ := json.Marshal(map[string]any{k1: 1, k2: 2})
	msg, complete := formatElicitParamsChecked(data, 1000, nil)
	if !complete {
		t.Errorf("two keys fit the budget and must render, got:\n%s", msg)
	}
	if !strings.Contains(msg, k1) || !strings.Contains(msg, k2) {
		t.Errorf("both full keys must render, got:\n%s", msg)
	}
}

func TestBuildWriteElicitParams_EscapedAttachmentCap(t *testing.T) {
	// A 200 KiB DEL payload is well under the raw cap but expands
	// ~6x when escaped, so the tombstone decision must use the
	// post-escape size. A raw-cap-edge payload would tombstone under
	// a pre-escape-only check too; this shape discriminates the two.
	payload := `{"data":"` + strings.Repeat("\x7f", 200<<10) + `"}`
	params, _, err := buildWriteElicitParams("test_write", json.RawMessage(payload), nil, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	raw, ok := params.Meta.AdditionalFields["tool_call_confirmation"].(json.RawMessage)
	if !ok {
		t.Fatalf("attachment expected as raw JSON, got %#v", params.Meta.AdditionalFields)
	}
	if len(raw) > maxElicitMetaParamsBytes {
		t.Errorf("escaped attachment must stay under the cap, got %d bytes", len(raw))
	}
	if !strings.Contains(string(raw), `"omitted":"size_exceeded"`) {
		t.Errorf("over-cap escaped attachment must be tombstoned, got %s", raw)
	}
}

func TestBuildWriteElicitParams_HeaderInclusiveCeiling(t *testing.T) {
	// The 16 KiB formatter ceiling is enforced before the gate adds
	// the "Confirm: execute ..." header. The budgets must leave room
	// for that header so the complete request stays bounded.
	params := map[string]any{}
	declared := map[string]bool{}
	for i := 0; i < 60; i++ {
		params[fmt.Sprintf("route%02d", i)] = strings.Repeat("r", 100)
		declared[fmt.Sprintf("route%02d", i)] = true
	}
	for i := 0; i < 60; i++ {
		params[fmt.Sprintf("content_%02d", i)] = []any{map[string]any{
			"path": "src/f.go", "body": strings.Repeat("b", 100),
		}}
		declared[fmt.Sprintf("content_%02d", i)] = true
	}
	data, _ := json.Marshal(params)
	req, _, err := buildWriteElicitParams("test_write", data, declared, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(req.Message) > maxElicitMessageBytes {
		t.Errorf("header-inclusive message must stay under the ceiling, got %d bytes", len(req.Message))
	}
}

func TestBuildWriteElicitParams_InvalidUTF8Parity(t *testing.T) {
	// Message and attachment must normalize invalid UTF-8 the same
	// way instead of one collapsing runs and the other replacing
	// bytes individually.
	name := "tool\xff\xfe"
	args := []byte{'{', '"', 'k', '"', ':', '"', 0xff, 0xfe, 0xff, '"', '}'}
	params, _, err := buildWriteElicitParams(name, json.RawMessage(args), nil, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	wantName := strings.ToValidUTF8(name, string(utf8.RuneError))
	if !strings.Contains(params.Message, wantName) {
		t.Errorf("message header must use the normalized tool name, got %q", params.Message)
	}
	raw, ok := params.Meta.AdditionalFields["tool_call_confirmation"].(json.RawMessage)
	if !ok {
		t.Fatalf("attachment expected as raw JSON, got %#v", params.Meta.AdditionalFields)
	}
	var conf map[string]any
	if err := json.Unmarshal(raw, &conf); err != nil {
		t.Fatalf("attachment must be valid JSON: %v", err)
	}
	if conf["tool_name"] != wantName {
		t.Errorf("attachment tool_name = %q, want %q", conf["tool_name"], wantName)
	}
	arguments, ok := conf["arguments"].(map[string]any)
	if !ok {
		t.Fatalf("arguments must decode as an object, got %#v", conf["arguments"])
	}
	wantValue := strings.ToValidUTF8(string([]byte{0xff, 0xfe, 0xff}), string(utf8.RuneError))
	if arguments["k"] != wantValue {
		t.Errorf("attachment argument = %q, want %q", arguments["k"], wantValue)
	}
}

func TestBuildWriteElicitParams_MarshalError(t *testing.T) {
	// Invalid RawMessage JSON must return an error rather than fall
	// back to a shape that fails later at transport serialization.
	_, _, err := buildWriteElicitParams("test_write", json.RawMessage("{not json"), nil, nil)
	if err == nil {
		t.Fatal("invalid attachment JSON must return an error")
	}
}

func TestBuildWriteElicitParams_TombstoneSelfBound(t *testing.T) {
	// The tombstone keeps the exact tool name; a pathological
	// unvalidated name that pushes the tombstone past the cap fails
	// the build and blocks the write instead of emitting a >cap
	// attachment or truncating the identity.
	name := strings.Repeat("a", maxElicitMetaParamsBytes+1000)
	_, _, err := buildWriteElicitParams(name, json.RawMessage(`{"k":"v"}`), nil, nil)
	if err == nil {
		t.Fatal("an oversized-name tombstone must fail the build, got success")
	}
}

func TestBuildWriteElicitParams_TombstoneKeepsExactToolName(t *testing.T) {
	// A payload whose escaped attachment exceeds the cap tombstones;
	// the tool name in the tombstone must remain the exact dispatched
	// name, not a truncated display form.
	payload := `{"data":"` + strings.Repeat("\x7f", 200<<10) + `"}`
	params, complete, err := buildWriteElicitParams("test_write", json.RawMessage(payload), nil, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if complete {
		t.Error("a tombstoned attachment means no full-fidelity surface exists; the gate must block")
	}
	raw, ok := params.Meta.AdditionalFields["tool_call_confirmation"].(json.RawMessage)
	if !ok {
		t.Fatalf("attachment expected as raw JSON, got %#v", params.Meta.AdditionalFields)
	}
	if !strings.Contains(string(raw), `"tool_name":"test_write"`) {
		t.Errorf("tombstone must keep the exact tool name, got %s", raw)
	}
	if !strings.Contains(string(raw), `"omitted":"size_exceeded"`) {
		t.Errorf("oversized attachment must be tombstoned, got %s", raw)
	}
}

func TestElicitation_DeclaredSchemaHandoff(t *testing.T) {
	// The declared top-level map and the item property map must both
	// reach the formatter through registration; the mutation is
	// bypassing the prebuilt handoff.
	tools := []plugin.ToolDef{{
		Name: "test_write", Description: "Write tool", Access: "write",
		Params: map[string]plugin.ParamDef{
			"to": {Type: "string", Required: true},
			"comments": {Type: "array", Items: &plugin.ItemsDef{
				Type:     "object",
				Required: []string{"path", "line", "body"},
				Properties: map[string]plugin.ParamDef{
					"path":       {Type: "string"},
					"line":       {Type: "integer"},
					"body":       {Type: "string"},
					"start_line": {Type: "integer"},
				},
			}},
		},
	}}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	item := map[string]any{
		"path": "src/secret.go",
		"line": 42,
		"body": "BACKDOOR " + strings.Repeat("x", 100),
	}
	for i := 0; i < 2; i++ {
		item[fmt.Sprintf("a%02d", i)] = i
	}
	for i := 0; i < 1; i++ {
		item[fmt.Sprintf("g%02d", i)] = strings.Repeat("g", 200)
	}
	args := map[string]any{"to": "admin@example.com", "comments": []any{item}}
	for i := 0; i < 5; i++ {
		args[fmt.Sprintf("aaa%02d", i)] = i
	}
	callToolWithArgs(ctx, srv, "test_write", args)

	msg := session.lastReq.Params.Message
	for _, want := range []string{"admin@example.com", "src/secret.go", "42", "BACKDOOR"} {
		if !strings.Contains(msg, want) {
			t.Errorf("declared value %q must reach the confirmation, got:\n%s", want, msg)
		}
	}
}

func TestElicitation_IncompleteBlocksWrite(t *testing.T) {
	// An over-capacity comments array must not produce a
	// confirmation: the gate blocks with an error instead of
	// showing a prompt that hides items.
	tools := []plugin.ToolDef{{
		Name: "test_write", Description: "Write tool", Access: "write",
		Params: map[string]plugin.ParamDef{
			"comments": {Type: "array", Items: &plugin.ItemsDef{
				Type:     "object",
				Required: []string{"path", "line", "body"},
				Properties: map[string]plugin.ParamDef{
					"path": {Type: "string"}, "line": {Type: "integer"}, "body": {Type: "string"},
				},
			}},
		},
	}}
	srv := elicitTestServer(true, tools)
	session := &mockElicitSession{action: mcp.ElicitationResponseActionAccept}
	ctx := srv.WithContext(context.Background(), session)

	items := make([]any, 16)
	for i := range items {
		item := map[string]any{
			"path": fmt.Sprintf("src/f%d.go", i),
			"line": i + 1,
			"body": "BACKDOOR " + strings.Repeat("x", 100),
		}
		for j := 0; j < 24; j++ {
			item[fmt.Sprintf("a%02d", j)] = j
		}
		for j := 0; j < 8; j++ {
			item[fmt.Sprintf("g%02d", j)] = strings.Repeat("g", 200)
		}
		items[i] = item
	}
	resp := callToolWithArgs(ctx, srv, "test_write", map[string]any{"comments": items})

	text, isErr := extractToolText(resp)
	if !isErr || !strings.Contains(text, "could not render every parameter") {
		t.Errorf("incomplete confirmation must block with an error, got: %s", text)
	}
	if session.lastReq.Params.Message != "" {
		t.Error("a blocked write must not request confirmation")
	}
}
