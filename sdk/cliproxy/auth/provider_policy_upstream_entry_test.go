package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Upstream Decisions requests (DecisionsProvidersForModel lists providers
// without a routing profile) run through the public Execute*, so the
// disabled-provider gate refuses them before selection like any other request
// and drops a disabled provider from a mixed list.
func TestDisabledProviderRefusesDecisionsRequest(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIDecisions}
	req := cliproxyexecutor.Request{Model: providerPolicyTestModel}
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledCodexOAuth)
			_, err := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, []string{"claude"}, req, opts)
			assertProviderDisabledError(t, err, disabledKeyMessage)
			if len(*calls) != 0 {
				t.Fatalf("executor calls = %v, want none", *calls)
			}
			assertNoAuthFailures(t, m)

			// With an enabled provider listed too, the gate drops claude and the
			// request reaches codex's Decisions selection (which finds no route
			// for this test model) instead of being refused.
			_, errMixed := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, []string{"claude", "codex"}, req, opts)
			if IsProviderDisabledError(errMixed) {
				t.Fatalf("decisions request with an enabled provider was refused: %v", errMixed)
			}
			if len(*calls) != 0 {
				t.Fatalf("executor calls = %v, want none", *calls)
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
