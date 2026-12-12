package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Upstream Decisions requests (DecisionsProvidersForModel lists providers
// without a routing profile) run through the public Execute*, so the
// disabled-provider gate refuses them before selection like any other request,
// although a Decisions-capable credential of the disabled provider could serve
// them, and drops a disabled provider from a mixed list, whose request then
// runs on the enabled provider's Decisions route.
func TestDisabledProviderRefusesDecisionsRequest(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIDecisions}
	req := cliproxyexecutor.Request{Model: providerPolicyTestModel}
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledCodexOAuth)
			for _, spec := range []providerPolicyTestAuth{disabledClaudeOAuth, disabledCodexOAuth} {
				registry.GetGlobalRegistry().RegisterClient(spec.id, spec.provider, []*registry.ModelInfo{{ID: providerPolicyTestModel, SupportsDecisions: true}})
			}
			_, err := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, []string{"claude"}, req, opts)
			assertProviderDisabledError(t, err, disabledKeyMessage)
			if len(*calls) != 0 {
				t.Fatalf("executor calls = %v, want none", *calls)
			}
			assertNoAuthFailures(t, m)

			body, errMixed := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, []string{"claude", "codex"}, req, opts)
			if errMixed != nil || body != "ok" {
				t.Fatalf("decisions request with an enabled provider: body=%q err=%v", body, errMixed)
			}
			if want := []string{disabledCodexOAuth.id}; !slices.Equal(*calls, want) {
				t.Fatalf("executor calls = %v, want %v", *calls, want)
			}
		})
	}
}

// AnnotateMidStreamOverloadRetryAfter is called by the Responses websocket with
// a context that may not carry a routing profile yet. The pool it inspects must
// still follow the provider policy: an API key the subscription mode excludes is
// no healthy alternative, so the failed credential's Retry-After stays.
func TestAnnotateMidStreamOverloadRetryAfterFollowsProviderPolicy(t *testing.T) {
	upstreamErr := newIssue8789Upstream502(361 * time.Second)
	annotate := func(f *apiFallbackFixture) error {
		return f.m.AnnotateMidStreamOverloadRetryAfter(context.Background(), []string{"codex"}, apiFallbackModel, cliproxyexecutor.Options{}, f.oauthIDs[0], upstreamErr)
	}

	t.Run("excluded API key is no alternative", func(t *testing.T) {
		f := newAPIFallbackFixture(t, "codex", 1, &internalconfig.Config{})
		got := annotate(f)
		var pooled *poolRetryAfterError
		if errors.As(got, &pooled) {
			t.Fatalf("Retry-After was reconciled against a policy-excluded API key: %v", got)
		}
		if got != upstreamErr {
			t.Fatalf("error = %v, want the failed credential's error unchanged", got)
		}
	})

	// The policy is the client key's: a key profile in mode api admits the API
	// key, which then is the healthy alternative, while the shared profile of a
	// request without that key still excludes it.
	t.Run("key profile admits the API key", func(t *testing.T) {
		f := newAPIFallbackFixture(t, "codex", 1, &internalconfig.Config{})
		cfg := &internalconfig.Config{SDKConfig: internalconfig.SDKConfig{APIKeys: []string{routingTestKeyA}}}
		cfg.Routing.KeyProfiles = map[string]*internalconfig.RoutingProfile{routingTestKeyA: {Providers: internalconfig.ProvidersRoutingConfig{
			Codex: internalconfig.ProviderRoutingConfig{Mode: internalconfig.ProviderModeAPI, APICredential: f.keyIndex},
		}}}
		f.m.SetConfig(cfg)
		got := f.m.AnnotateMidStreamOverloadRetryAfter(ginContextWithKey(routingTestKeyA), []string{"codex"}, apiFallbackModel, cliproxyexecutor.Options{}, f.oauthIDs[0], upstreamErr)
		if !HasTrustedRetryDeadline(got) {
			t.Fatalf("expected the key profile's API key to suppress Retry-After: %v", got)
		}
		if got := annotate(f); got != upstreamErr {
			t.Fatalf("shared profile error = %v, want the failed credential's error unchanged", got)
		}
	})

	t.Run("other subscription is an alternative", func(t *testing.T) {
		f := newAPIFallbackFixture(t, "codex", 2, &internalconfig.Config{})
		got := annotate(f)
		if !HasTrustedRetryDeadline(got) {
			t.Fatalf("expected the healthy subscription to suppress Retry-After: %v", got)
		}
		if retryAfter := SafeResponseHeaders(got).Get("Retry-After"); retryAfter != "" {
			t.Fatalf("Retry-After = %q, want empty while another subscription is healthy", retryAfter)
		}
	})
}
