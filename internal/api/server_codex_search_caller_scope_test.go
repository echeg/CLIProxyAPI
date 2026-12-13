package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// TestCodexAlphaSearchBindsSessionsPerClientKey checks that /v1/alpha/search,
// which selects its credential directly, scopes its session binding by the
// client key like the handler execution paths: a second key sending the same
// search id gets its own binding instead of the first key's credential, and
// the first key keeps its binding.
func TestCodexAlphaSearchBindsSessionsPerClientKey(t *testing.T) {
	const keyA, keyB = "search-scope-key-a", "search-scope-key-b"
	cfg := &proxyconfig.Config{SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{keyA, keyB}}}
	server := newTestServerWithConfig(t, cfg)
	manager := server.handlers.AuthManager
	manager.SetConfig(cfg)
	selector := auth.NewSessionAffinitySelector(&auth.RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	manager.RegisterExecutor(executor.NewCodexAutoExecutor(server.getConfig()))
	for _, suffix := range []string{"a", "b"} {
		credential := &auth.Auth{
			ID:       "codex-search-caller-scope-" + suffix,
			Provider: "codex",
			Status:   auth.StatusActive,
			Metadata: map[string]any{"type": "codex", "access_token": "token-" + suffix, "account_id": "account-" + suffix},
		}
		registry.GetGlobalRegistry().RegisterClient(credential.ID, "codex", []*registry.ModelInfo{{ID: "gpt-6.1-sol"}})
		id := credential.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, errRegister := manager.Register(t.Context(), credential); errRegister != nil {
			t.Fatalf("register Codex credential: %v", errRegister)
		}
	}

	var bearers []string
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", codexSearchSIWCTransport(func(req *http.Request) (*http.Response, error) { //nolint:staticcheck // "cliproxy.roundtripper" is the shared round tripper context key contract.
		bearers = append(bearers, req.Header.Get("Authorization"))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"results":[]}`)),
			Request:    req,
		}, nil
	}))
	search := func(key string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/alpha/search", strings.NewReader(`{"id":"shared-search-session","model":"gpt-6.1-sol","commands":{"search_query":[{"q":"OpenAI"}]}}`)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		server.engine.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
		}
		if len(bearers) == 0 {
			t.Fatal("no upstream call")
		}
		return bearers[len(bearers)-1]
	}

	first := search(keyA)
	if second := search(keyB); second == first {
		t.Fatalf("key B was served by key A's bound credential (%s); want its own binding", second)
	}
	if again := search(keyA); again != first {
		t.Fatalf("key A credential = %s on its second search, want its bound %s", again, first)
	}
}
