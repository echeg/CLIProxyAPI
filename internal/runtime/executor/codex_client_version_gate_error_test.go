package executor

import (
	"net/http"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// codexClientVersionGateTestBody is the exact upstream body OpenAI returned on
// 2026-12-13 for a stale Codex client Version header.
const codexClientVersionGateTestBody = `{"detail":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","error":{"type":"invalid_request_error","code":"model_not_found","message":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","subreason":"model_not_in_accessible_catalog"}}`

// TestCodexClientVersionGateErrorsMatchBuiltinRule pins the errors the Codex
// executor builds for the client-version gate 400 to the built-in request-scoped
// continue rule, so a change to status classification or body rewriting cannot
// silently bring back the credential cooldown.
func TestCodexClientVersionGateErrorsMatchBuiltinRule(t *testing.T) {
	body := []byte(codexClientVersionGateTestBody)
	websocketEvent := []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"model_not_found","message":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account."}}`)
	websocketErr, ok := parseCodexWebsocketError(websocketEvent)
	if !ok {
		t.Fatal("parseCodexWebsocketError() did not recognize the gate error event")
	}

	auth := &cliproxyauth.Auth{ID: "codex-oauth", Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}}
	for _, tc := range []struct {
		name string
		err  error
	}{
		// HTTP execute/stream responses and the websocket handshake response.
		{name: "http status error", err: newCodexStatusErrWithHeadersAndCooling(http.StatusBadRequest, http.Header{}, body, false)},
		{name: "http status error with model-level cooling", err: newCodexStatusErrWithHeadersAndCooling(http.StatusBadRequest, http.Header{}, body, true)},
		{name: "websocket error event", err: websocketErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action, matched := cliproxyauth.MatchRequestScopedErrorAction(auth, tc.err, nil)
			if !matched || action != cliproxyauth.RequestScopedActionContinue {
				t.Fatalf("MatchRequestScopedErrorAction(%v) = (%q, %v), want (%q, true)", tc.err, action, matched, cliproxyauth.RequestScopedActionContinue)
			}
		})
	}
}
