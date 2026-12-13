package auth

import (
	"net/http"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// codexClientVersionGateBody is the exact upstream body OpenAI returned on
// 2026-12-13 for a stale Codex client Version header.
const codexClientVersionGateBody = `{"detail":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","error":{"type":"invalid_request_error","code":"model_not_found","message":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","subreason":"model_not_in_accessible_catalog"}}`

func codexClientVersionGateError() error {
	return wrappedResponseBodyError{
		status: http.StatusBadRequest,
		msg:    "upstream request failed",
		body:   []byte(codexClientVersionGateBody),
	}
}

func TestMatchRequestScopedErrorActionCodexClientVersionGate(t *testing.T) {
	gateErr := codexClientVersionGateError()
	oauthAuth := func() *Auth {
		return &Auth{ID: "codex-oauth", Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}}
	}
	apiKeyAuth := func() *Auth {
		return &Auth{ID: "codex-key", Provider: "codex", Attributes: map[string]string{"api_key": "k", AttributeConfigIndex: "0"}}
	}

	tests := []struct {
		name       string
		auth       *Auth
		cfg        *internalconfig.Config
		err        error
		wantAction string
		wantOK     bool
	}{
		{
			name:       "codex oauth without config continues",
			auth:       oauthAuth(),
			err:        gateErr,
			wantAction: RequestScopedActionContinue,
			wantOK:     true,
		},
		{
			name:       "codex api key without codex-key rules continues",
			auth:       apiKeyAuth(),
			cfg:        &internalconfig.Config{CodexKey: []internalconfig.CodexKey{{APIKey: "k"}}},
			err:        gateErr,
			wantAction: RequestScopedActionContinue,
			wantOK:     true,
		},
		{
			name: "codex api key configured stop rule wins",
			auth: apiKeyAuth(),
			cfg: &internalconfig.Config{CodexKey: []internalconfig.CodexKey{{
				APIKey: "k",
				RequestScopedErrors: []internalconfig.RequestScopedErrorRule{{
					Status: http.StatusBadRequest,
					Match:  []string{codexClientVersionGateMatch},
					Action: RequestScopedActionStop,
				}},
			}}},
			err:        gateErr,
			wantAction: RequestScopedActionStop,
			wantOK:     true,
		},
		{
			name: "codex oauth configured stop rule wins",
			auth: oauthAuth(),
			cfg: &internalconfig.Config{OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
				"codex": {{
					Status: http.StatusBadRequest,
					Match:  []string{codexClientVersionGateMatch},
					Action: RequestScopedActionStop,
				}},
			}},
			err:        gateErr,
			wantAction: RequestScopedActionStop,
			wantOK:     true,
		},
		{
			name: "codex per-auth metadata rule wins over built-in",
			auth: &Auth{
				ID:         "codex-oauth",
				Provider:   "codex",
				Attributes: map[string]string{"auth_kind": "oauth"},
				Metadata: map[string]any{"request_scoped_errors": []internalconfig.RequestScopedErrorRule{{
					Status: http.StatusBadRequest,
					Match:  []string{codexClientVersionGateMatch},
					Action: RequestScopedActionContinueAndCooldown,
				}}},
			},
			err:        gateErr,
			wantAction: RequestScopedActionContinueAndCooldown,
			wantOK:     true,
		},
		{
			name: "codex oauth unmatched configured rule falls through to built-in",
			auth: oauthAuth(),
			cfg: &internalconfig.Config{OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
				"codex": {{
					Status: http.StatusNotFound,
					Match:  []string{"endpoint_unsupported"},
					Action: RequestScopedActionStop,
				}},
			}},
			err:        gateErr,
			wantAction: RequestScopedActionContinue,
			wantOK:     true,
		},
		{
			name: "non-codex provider has no built-in rule",
			auth: &Auth{ID: "claude-oauth", Provider: "claude", Attributes: map[string]string{"auth_kind": "oauth"}},
			err:  gateErr,
		},
		{
			name: "status 404 with gate body does not match",
			auth: oauthAuth(),
			err: wrappedResponseBodyError{
				status: http.StatusNotFound,
				msg:    "upstream request failed",
				body:   []byte(codexClientVersionGateBody),
			},
		},
		{
			name: "status 400 with a different body does not match",
			auth: oauthAuth(),
			err: wrappedResponseBodyError{
				status: http.StatusBadRequest,
				msg:    "upstream request failed",
				body:   []byte(`{"error":{"type":"invalid_request_error","code":"model_not_found","message":"The model 'gpt-old' does not exist."}}`),
			},
		},
		{
			name: "nil auth does not match",
			auth: nil,
			err:  gateErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action, ok := MatchRequestScopedErrorAction(tt.auth, tt.err, tt.cfg)
			if ok != tt.wantOK || action != tt.wantAction {
				t.Fatalf("MatchRequestScopedErrorAction() = (%q, %v), want (%q, %v)", action, ok, tt.wantAction, tt.wantOK)
			}
		})
	}
}

func TestResolveRequestScopedErrorRulesAppendsCodexBuiltinLast(t *testing.T) {
	auth := &Auth{ID: "codex-oauth", Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}}
	cfg := &internalconfig.Config{OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
		"codex": {{
			Status: http.StatusNotFound,
			Match:  []string{"endpoint_unsupported"},
			Action: RequestScopedActionStop,
		}},
	}}

	rules := ResolveRequestScopedErrorRules(auth, cfg)
	if len(rules) != 2 {
		t.Fatalf("len(rules) = %d, want 2: %+v", len(rules), rules)
	}
	if rules[0].Status != http.StatusNotFound || rules[0].Match[0] != "endpoint_unsupported" {
		t.Fatalf("configured rule must come first, got %+v", rules[0])
	}
	last := rules[1]
	if last.Status != http.StatusBadRequest || last.Action != RequestScopedActionContinue || len(last.Match) != 1 || last.Match[0] != codexClientVersionGateMatch {
		t.Fatalf("built-in codex rule must come last, got %+v", last)
	}

	// Mutating the resolved slice must not leak into the config or later resolutions.
	rules[0].Match[0] = "mutated"
	rules[1].Match[0] = "mutated"
	rules[1].Action = RequestScopedActionStop
	configured := cfg.OAuthRequestScopedErrors["codex"]
	if len(configured) != 1 || configured[0].Match[0] != "endpoint_unsupported" {
		t.Fatalf("config rules mutated through resolved slice: %+v", configured)
	}
	again := ResolveRequestScopedErrorRules(auth, cfg)
	if len(again) != 2 || again[1].Match[0] != codexClientVersionGateMatch {
		t.Fatalf("built-in rule mutated through resolved slice: %+v", again)
	}
}

func TestResolveRequestScopedErrorRulesBuiltinScope(t *testing.T) {
	if rules := ResolveRequestScopedErrorRules(nil, nil); len(rules) != 0 {
		t.Fatalf("nil auth must resolve no rules, got %+v", rules)
	}
	claude := &Auth{ID: "claude-oauth", Provider: "claude", Attributes: map[string]string{"auth_kind": "oauth"}}
	if rules := ResolveRequestScopedErrorRules(claude, nil); len(rules) != 0 {
		t.Fatalf("non-codex auth must resolve no built-in rules, got %+v", rules)
	}
	codex := &Auth{ID: "codex-oauth", Provider: " Codex ", Attributes: map[string]string{"auth_kind": "oauth"}}
	if rules := ResolveRequestScopedErrorRules(codex, nil); len(rules) != 1 || rules[0].Action != RequestScopedActionContinue {
		t.Fatalf("codex auth without config must resolve the built-in rule, got %+v", rules)
	}
}
