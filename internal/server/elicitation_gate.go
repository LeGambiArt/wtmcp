package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/LeGambiArt/wtmcp/internal/audit"
)

const (
	writeElicitID = "confirm"

	// writeConfirmTTL bounds how long a multi round-trip write
	// confirmation stays redeemable after it was requested.
	writeConfirmTTL = 10 * time.Minute

	confirmStateVersion = 1
)

// nullParams is the literal scrubbed output of a call with no
// arguments; a package-level value so the attachment gate compares
// without copying the payload.
var nullParams = []byte("null")

var (
	errConfirmResponseMissing = errors.New("no confirmation response")
	errConfirmStateMissing    = errors.New("no request state")
	errConfirmStateMismatch   = errors.New("request state does not match this call")
	errConfirmStateExpired    = errors.New("request state expired")
	errConfirmStateReplayed   = errors.New("request state already used")
)

// confirmStates binds multi round-trip write confirmations to the call
// they were issued for. Unlike the legacy synchronous elicitation, the
// confirmation answer arrives in a separate request, so the server must
// prove that the retry is the same call the user approved.
var confirmStates = newConfirmStateStore()

// confirmStateStore issues and redeems the opaque requestState of write
// confirmations. A state is an HMAC-signed token, keyed with a random
// per-process secret, over the plugin, tool and raw parameters of the
// call, so it cannot be forged by the client, reused for a different
// tool, or replayed with different arguments. Each state can be redeemed
// once.
type confirmStateStore struct {
	key []byte
	now func() time.Time

	mu       sync.Mutex
	redeemed map[string]time.Time // nonce -> expiry
}

type confirmStatePayload struct {
	Version       int    `json:"v"`
	CorrelationID string `json:"cid"`
	Nonce         string `json:"n"`
	Expires       int64  `json:"exp"`
}

func newConfirmStateStore() *confirmStateStore {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(fmt.Sprintf("elicitation: generate confirm state key: %v", err))
	}
	return &confirmStateStore{
		key:      key,
		now:      time.Now,
		redeemed: make(map[string]time.Time),
	}
}

// issue returns a request state bound to this exact tool call. The
// correlation ID is carried so both rounds share it in the audit log.
func (s *confirmStateStore) issue(correlationID, plugName, toolName string, params []byte) string {
	payload, _ := json.Marshal(confirmStatePayload{
		Version:       confirmStateVersion,
		CorrelationID: correlationID,
		Nonce:         rand.Text(),
		Expires:       s.now().Add(writeConfirmTTL).Unix(),
	})
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	sig := s.sign(encoded, plugName, toolName, params)
	return encoded + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// redeem verifies that state was issued by this process for exactly this
// tool call, is unexpired and unused, then marks it used. It returns the
// correlation ID of the round that requested the confirmation.
func (s *confirmStateStore) redeem(state, plugName, toolName string, params []byte) (string, error) {
	if state == "" {
		return "", errConfirmStateMissing
	}
	encoded, encodedSig, ok := strings.Cut(state, ".")
	if !ok {
		return "", errConfirmStateMismatch
	}
	sig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	if err != nil || !hmac.Equal(sig, s.sign(encoded, plugName, toolName, params)) {
		return "", errConfirmStateMismatch
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", errConfirmStateMismatch
	}
	var payload confirmStatePayload
	if err := json.Unmarshal(raw, &payload); err != nil ||
		payload.Version != confirmStateVersion || payload.Nonce == "" {
		return "", errConfirmStateMismatch
	}

	now := s.now()
	expires := time.Unix(payload.Expires, 0)
	if !now.Before(expires) {
		return "", errConfirmStateExpired
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for nonce, exp := range s.redeemed {
		if !now.Before(exp) {
			delete(s.redeemed, nonce)
		}
	}
	if _, used := s.redeemed[payload.Nonce]; used {
		return "", errConfirmStateReplayed
	}
	s.redeemed[payload.Nonce] = expires
	return payload.CorrelationID, nil
}

func (s *confirmStateStore) sign(encodedPayload, plugName, toolName string, params []byte) []byte {
	mac := hmac.New(sha256.New, s.key)
	for _, field := range [][]byte{[]byte(encodedPayload), []byte(plugName), []byte(toolName), params} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(field)))
		mac.Write(n[:])
		mac.Write(field)
	}
	return mac.Sum(nil)
}

func sessionSupportsElicitation(ctx context.Context) bool {
	session := mcpserver.ClientSessionFromContext(ctx)
	if session == nil {
		return false
	}
	_, ok := session.(mcpserver.SessionWithElicitation)
	return ok
}

// modernClientSupportsFormElicitation reports whether a 2026-07-28+
// client declared form-mode elicitation in this request's capabilities.
// An empty elicitation capability means form mode.
func modernClientSupportsFormElicitation(ctx context.Context) bool {
	info := mcpserver.RequestProtocolInfoFromContext(ctx)
	if info == nil || info.ClientCapabilities == nil || info.ClientCapabilities.Elicitation == nil {
		return false
	}
	elicit := info.ClientCapabilities.Elicitation
	return elicit.Form != nil || elicit.URL == nil
}

func buildWriteElicitParams(toolName string, scrubbedParams json.RawMessage, declaredKeys []string) mcp.ElicitationParams {
	declared := make(map[string]bool, len(declaredKeys))
	for _, k := range declaredKeys {
		declared[k] = true
	}
	elicitToolName := formatElicitToolName(toolName)
	elicitParams := mcp.ElicitationParams{
		Mode: mcp.ElicitationModeForm,
		Message: fmt.Sprintf(
			"Confirm: execute %s?\n\nParameters:\n%s",
			elicitToolName, formatElicitParams(scrubbedParams, maxElicitParamLen, declared)),
		RequestedSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}
	// Structured attachment for clients that render confirmations
	// themselves: the full scrubbed parameters, so such a client can
	// collapse and expand them instead of relying on the bounded
	// message summary above. The message remains the fallback for
	// flat clients. Beyond a size cap a tombstone is attached so a
	// capable client knows to fall back to the message markers; the
	// summary and its markers apply either way. Versioned so the
	// shape can evolve without a key rename. tool_name is the exact
	// dispatched name — dispatch, audit, and the confirm-state HMAC
	// all bind it, so the attachment must not truncate or strip it.
	confirmation := map[string]any{
		"version":   1,
		"tool_name": toolName,
	}
	switch {
	case bytes.Equal(scrubbedParams, nullParams):
		// No arguments: nothing to render beyond the message.
		confirmation["omitted"] = "no_arguments"
	case len(scrubbedParams) <= maxElicitMetaParamsBytes:
		confirmation["arguments"] = scrubbedParams
	default:
		confirmation["omitted"] = "size_exceeded"
	}
	// The escape pass covers the WHOLE attachment — arguments and
	// tool_name alike: after the exact-name change the
	// unvalidated-registration path can carry raw invisibles in the
	// name, and escaping only the parameters would leave the
	// attachment renderable-unsafe in the field whose point is
	// exactness. Invisible runes can only occur inside string
	// literals of the marshaled JSON (the structure and our own keys
	// are ASCII), so replacing them with their escape text preserves
	// the parsed value exactly — faithfulness here is in the decoded
	// value, which is also how the scrubber's [REDACTED] already
	// qualifies it. Astral runes must escape as surrogate pairs;
	// escapeInvisibleControls shares that helper with the message
	// path.
	confirmationField := any(confirmation)
	if attachment, err := json.Marshal(confirmation); err == nil {
		escaped, _ := escapeInvisibleControls(string(attachment))
		confirmationField = json.RawMessage(escaped)
	}
	elicitParams.Meta = &mcp.Meta{
		AdditionalFields: map[string]any{
			"tool_call_confirmation": confirmationField,
		},
	}
	return elicitParams
}

func writeElicitBlockResult(toolName, elicitAction string) *mcp.CallToolResult {
	var outputText string
	switch elicitAction {
	case "error":
		outputText = fmt.Sprintf("%s: confirmation failed, please try again", toolName)
	case "unsupported":
		outputText = fmt.Sprintf("%s: write tools require elicitation support", toolName)
	default:
		outputText = fmt.Sprintf("%s: operation declined by user", toolName)
	}
	return frameErrorResult(outputText)
}

// handleWriteElicitation confirms write tools before execution.
//
// The returned context must replace the caller's: on a confirmed multi
// round-trip retry it carries the correlation ID of the round that
// requested the confirmation. When the boolean is false, the result is
// the MCP result to return instead of executing the tool.
func handleWriteElicitation(
	ctx context.Context,
	srv *mcpserver.MCPServer,
	req mcp.CallToolRequest,
	toolName, plugName string,
	params []byte,
	declaredKeys []string,
	elicitationStrict bool,
	auditor *audit.Logger,
) (context.Context, *mcp.CallToolResult, bool) {
	if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
		return handleModernWriteElicitation(ctx, req, toolName, plugName, params, declaredKeys, elicitationStrict, auditor)
	}

	if !sessionSupportsElicitation(ctx) {
		result, proceed := elicitationUnsupported(ctx, toolName, plugName, elicitationStrict, auditor)
		return ctx, result, proceed
	}

	elicitResult, elicitErr := srv.RequestElicitation(ctx,
		mcp.ElicitationRequest{
			Params: buildWriteElicitParams(toolName, elicitScrubber.ScrubJSON(params), declaredKeys),
		})
	if errors.Is(elicitErr, mcpserver.ErrElicitationNotSupported) {
		result, proceed := elicitationUnsupported(ctx, toolName, plugName, elicitationStrict, auditor)
		return ctx, result, proceed
	}

	action, block := classifyLegacyElicit(elicitErr, elicitResult, plugName, toolName)
	auditor.Elicitation(ctx, plugName, toolName, action)
	if block {
		return ctx, writeElicitBlockResult(toolName, action), false
	}
	return ctx, nil, true
}

// handleModernWriteElicitation implements the confirmation gate for
// 2026-07-28+ clients with a multi round-trip input request (SEP-2322).
// The first round returns input_required with a request state bound to
// the call; the answer is honoured only on a retry that echoes a state
// matching the current call.
func handleModernWriteElicitation(
	ctx context.Context,
	req mcp.CallToolRequest,
	toolName, plugName string,
	params []byte,
	declaredKeys []string,
	elicitationStrict bool,
	auditor *audit.Logger,
) (context.Context, *mcp.CallToolResult, bool) {
	if !modernClientSupportsFormElicitation(ctx) {
		result, proceed := elicitationUnsupported(ctx, toolName, plugName, elicitationStrict, auditor)
		return ctx, result, proceed
	}

	roundTrip := req.Params.MultiRoundTripParams
	if roundTrip.RequestState != "" || len(roundTrip.InputResponses) > 0 {
		answer := mcpserver.ElicitationResponse(roundTrip.InputResponses, writeElicitID)
		err := errConfirmResponseMissing
		var correlationID string
		if answer != nil {
			correlationID, err = confirmStates.redeem(roundTrip.RequestState, plugName, toolName, params)
		}
		if err == nil {
			if correlationID != "" {
				ctx = audit.WithExistingCorrelationID(ctx, correlationID)
			}
			action, block := classifyElicitAnswer(answer)
			auditor.Elicitation(ctx, plugName, toolName, action)
			if block {
				return ctx, writeElicitBlockResult(toolName, action), false
			}
			return ctx, nil, true
		}
		// Not a retry of a confirmation issued for this exact call:
		// drop the responses and ask again.
		log.Printf("[%s] discarding confirmation for %s: %v", plugName, toolName, err)
		auditor.Elicitation(ctx, plugName, toolName, "invalid_retry")
	}

	state := confirmStates.issue(audit.CorrelationID(ctx), plugName, toolName, params)
	auditor.Elicitation(ctx, plugName, toolName, "requested")
	return ctx, mcpserver.NewInputRequestBuilder(state).
		Elicit(writeElicitID, buildWriteElicitParams(toolName, elicitScrubber.ScrubJSON(params), declaredKeys)).
		ToolResult(), false
}

// elicitationUnsupported handles clients that cannot confirm writes:
// strict mode blocks the write, otherwise it proceeds unconfirmed.
// Both outcomes are audited.
func elicitationUnsupported(
	ctx context.Context,
	toolName, plugName string,
	elicitationStrict bool,
	auditor *audit.Logger,
) (*mcp.CallToolResult, bool) {
	const action = "unsupported"
	if elicitationStrict {
		log.Printf("[%s] elicitation not supported by client (strict mode: blocking write)", plugName)
	} else {
		log.Printf("[%s] elicitation not supported by client", plugName)
	}
	auditor.Elicitation(ctx, plugName, toolName, action)
	if elicitationStrict {
		return writeElicitBlockResult(toolName, action), false
	}
	return nil, true
}

func classifyElicitAnswer(answer *mcp.ElicitationResult) (action string, block bool) {
	if answer.Action != mcp.ElicitationResponseActionAccept {
		return string(answer.Action), true
	}
	return "accept", false
}

func classifyLegacyElicit(
	elicitErr error,
	elicitResult *mcp.ElicitationResult,
	plugName, toolName string,
) (action string, block bool) {
	switch {
	case elicitErr != nil:
		log.Printf("[%s] elicitation error for %s: %v", plugName, toolName, elicitErr)
		return "error", true
	case elicitResult == nil:
		log.Printf("[%s] elicitation returned nil for %s", plugName, toolName)
		return "error", true
	case elicitResult.Action != mcp.ElicitationResponseActionAccept:
		return string(elicitResult.Action), true
	default:
		return "accept", false
	}
}
