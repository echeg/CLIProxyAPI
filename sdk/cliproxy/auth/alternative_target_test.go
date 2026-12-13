package auth

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// coolAlternativeTarget puts authID into a model cooldown until recoverAt.
func coolAlternativeTarget(t *testing.T, m *Manager, authID string, recoverAt time.Time) {
	t.Helper()
	auth, ok := m.GetByID(authID)
	if !ok {
		t.Fatalf("auth %s not found", authID)
	}
	if auth.ModelStates == nil {
		auth.ModelStates = map[string]*ModelState{}
	}
	auth.ModelStates[apiFallbackModel] = &ModelState{Status: StatusError, Unavailable: true, NextRetryAfter: recoverAt}
	if _, errUpdate := m.Update(WithSkipPersist(context.Background()), auth); errUpdate != nil {
		t.Fatal(errUpdate)
	}
}

// disableAlternativeTarget disables authID.
func disableAlternativeTarget(t *testing.T, m *Manager, authID string) {
	t.Helper()
	auth, ok := m.GetByID(authID)
	if !ok {
		t.Fatalf("auth %s not found", authID)
	}
	auth.Disabled = true
	auth.Status = StatusDisabled
	if _, errUpdate := m.Update(WithSkipPersist(context.Background()), auth); errUpdate != nil {
		t.Fatal(errUpdate)
	}
}

func hasAlternativeTarget(m *Manager, provider, excluded string) bool {
	return m.HasAlternativeTargetForModel(context.Background(), []string{provider}, apiFallbackModel, cliproxyexecutor.Options{}, excluded)
}

// Baseline: without a fallback leg only primary-policy credentials count.
func TestHasAlternativeTargetForModelPrimaryOnly(t *testing.T) {
	noFallback := func() *internalconfig.Config { return &internalconfig.Config{} }

	t.Run("other subscription available", func(t *testing.T) {
		f := newAPIFallbackFixture(t, "codex", 2, noFallback())
		if !hasAlternativeTarget(f.m, "codex", f.oauthIDs[0]) {
			t.Fatal("expected the other subscription to count")
		}
	})
	t.Run("only the excluded credential", func(t *testing.T) {
		f := newAPIFallbackFixture(t, "codex", 1, noFallback())
		if hasAlternativeTarget(f.m, "codex", f.oauthIDs[0]) {
			t.Fatal("expected no alternative")
		}
	})
	t.Run("other subscription cooling down", func(t *testing.T) {
		f := newAPIFallbackFixture(t, "codex", 2, noFallback())
		coolAlternativeTarget(t, f.m, f.oauthIDs[1], time.Now().Add(time.Hour))
		if hasAlternativeTarget(f.m, "codex", f.oauthIDs[0]) {
			t.Fatal("expected a cooling subscription not to count")
		}
	})
	t.Run("other subscription recovered", func(t *testing.T) {
		f := newAPIFallbackFixture(t, "codex", 2, noFallback())
		coolAlternativeTarget(t, f.m, f.oauthIDs[1], time.Now().Add(-time.Minute))
		if !hasAlternativeTarget(f.m, "codex", f.oauthIDs[0]) {
			t.Fatal("expected a recovered subscription to count")
		}
	})
}

func TestHasAlternativeTargetForModelCountsAPIFallbackLeg(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider+"/api key available", func(t *testing.T) {
			f := newAPIFallbackFixture(t, provider, 1, nil)
			if !hasAlternativeTarget(f.m, provider, f.oauthIDs[0]) {
				t.Fatal("expected the API fallback leg to count")
			}
		})
		t.Run(provider+"/api key cooling down", func(t *testing.T) {
			f := newAPIFallbackFixture(t, provider, 1, nil)
			coolAlternativeTarget(t, f.m, f.keyID, time.Now().Add(time.Hour))
			if hasAlternativeTarget(f.m, provider, f.oauthIDs[0]) {
				t.Fatal("expected a cooling API key not to count")
			}
		})
		t.Run(provider+"/api key disabled", func(t *testing.T) {
			f := newAPIFallbackFixture(t, provider, 1, nil)
			disableAlternativeTarget(t, f.m, f.keyID)
			if hasAlternativeTarget(f.m, provider, f.oauthIDs[0]) {
				t.Fatal("expected a disabled API key not to count")
			}
		})
		t.Run(provider+"/api key excluded", func(t *testing.T) {
			f := newAPIFallbackFixture(t, provider, 1, nil)
			coolAlternativeTarget(t, f.m, f.oauthIDs[0], time.Now().Add(time.Hour))
			if hasAlternativeTarget(f.m, provider, f.keyID) {
				t.Fatal("expected the excluded API key not to count")
			}
		})
		t.Run(provider+"/no fallback configured", func(t *testing.T) {
			cfg := &internalconfig.Config{}
			policy := internalconfig.ProviderRoutingConfig{APICredential: provider + "-key-idx"}
			if provider == "claude" {
				cfg.Routing.Providers.Claude = policy
			} else {
				cfg.Routing.Providers.Codex = policy
			}
			f := newAPIFallbackFixture(t, provider, 1, cfg)
			if hasAlternativeTarget(f.m, provider, f.oauthIDs[0]) {
				t.Fatal("expected no alternative without a fallback")
			}
		})
		t.Run(provider+"/primary alternative wins", func(t *testing.T) {
			f := newAPIFallbackFixture(t, provider, 2, nil)
			// The API key is unusable, so only the primary check can return true.
			disableAlternativeTarget(t, f.m, f.keyID)
			if !hasAlternativeTarget(f.m, provider, f.oauthIDs[0]) {
				t.Fatal("expected the other subscription to count")
			}
		})
	}
}

func TestHasAlternativeTargetForModelIgnoresCodexFallbackTarget(t *testing.T) {
	const codexModel = "alt-target-codex-model"
	cfg := &internalconfig.Config{}
	cfg.Routing.Providers.Claude = internalconfig.ProviderRoutingConfig{Fallback: internalconfig.ProviderFallbackConfig{
		Target:   internalconfig.ProviderFallbackCodex,
		Mappings: []internalconfig.ClaudeFallbackMapping{{From: apiFallbackModel, To: codexModel}},
	}}
	f := newAPIFallbackFixture(t, "claude", 1, cfg)
	codexID := t.Name() + "-codex-oauth"
	registry.GetGlobalRegistry().RegisterClient(codexID, "codex", []*registry.ModelInfo{{ID: codexModel}, {ID: apiFallbackModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(codexID) })
	if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), providerPolicyAuth(providerPolicyTestAuth{codexID, "codex", AuthKindOAuth, ""})); errRegister != nil {
		t.Fatal(errRegister)
	}
	if hasAlternativeTarget(f.m, "claude", f.oauthIDs[0]) {
		t.Fatal("expected a codex fallback target not to count")
	}
}

// The fallback leg follows the client key's routing profile, not only the
// shared one.
func TestHasAlternativeTargetForModelUsesKeyProfileFallback(t *testing.T) {
	const keyIndex = "codex-key-idx"
	keyOnlyFallback := &internalconfig.Config{}
	keyOnlyFallback.Routing.Providers.Codex = internalconfig.ProviderRoutingConfig{APICredential: keyIndex}
	keyOnlyFallback.Routing.KeyProfiles = map[string]*internalconfig.RoutingProfile{
		routingTestKeyA: {Providers: internalconfig.ProvidersRoutingConfig{Codex: apiFallbackPolicy(keyIndex)}},
	}
	sharedOnlyFallback := apiFallbackConfig("codex", keyIndex)
	sharedOnlyFallback.Routing.KeyProfiles = map[string]*internalconfig.RoutingProfile{
		routingTestKeyA: {Providers: internalconfig.ProvidersRoutingConfig{Codex: internalconfig.ProviderRoutingConfig{APICredential: keyIndex}}},
	}

	for _, tc := range []struct {
		name string
		cfg  *internalconfig.Config
		key  string
		want bool
	}{
		{"key profile fallback counts for its key", keyOnlyFallback, routingTestKeyA, true},
		{"key profile fallback ignored without the key", keyOnlyFallback, "", false},
		{"key profile without fallback overrides shared", sharedOnlyFallback, routingTestKeyA, false},
		{"shared fallback counts without a key", sharedOnlyFallback, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAPIFallbackFixture(t, "codex", 1, tc.cfg)
			got := f.m.HasAlternativeTargetForModel(ginContextWithKey(tc.key), []string{"codex"}, apiFallbackModel, cliproxyexecutor.Options{}, f.oauthIDs[0])
			if got != tc.want {
				t.Fatalf("HasAlternativeTargetForModel = %t, want %t", got, tc.want)
			}
		})
	}
}

// A disabled provider has no fallback leg: with Claude disabled the API leg of
// Codex counts, as a fresh request would reach it, not the API leg of Claude.
func TestHasAlternativeTargetForModelSkipsDisabledProviderFallback(t *testing.T) {
	codexOAuth := providerPolicyTestAuth{"alt-disabled-codex-oauth", "codex", AuthKindOAuth, ""}
	codexKey := providerPolicyTestAuth{"alt-disabled-codex-key", "codex", AuthKindAPIKey, "codex-key-idx"}
	claudeKey := providerPolicyTestAuth{"alt-disabled-claude-key", "claude", AuthKindAPIKey, "claude-key-idx"}
	for _, tc := range []struct {
		name          string
		codexFallback bool
		want          bool
	}{
		{"codex api leg counts", true, true},
		{"no codex fallback", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &internalconfig.Config{}
			cfg.Routing.Providers.Claude = apiFallbackPolicy(claudeKey.index)
			cfg.Routing.Providers.Claude.Disabled = true
			cfg.Routing.Providers.Codex = internalconfig.ProviderRoutingConfig{APICredential: codexKey.index}
			if tc.codexFallback {
				cfg.Routing.Providers.Codex = apiFallbackPolicy(codexKey.index)
			}
			m, _ := providerPolicyTestManager(t, cfg, codexOAuth, codexKey, claudeKey)
			got := m.HasAlternativeTargetForModel(context.Background(), []string{"claude", "codex"}, providerPolicyTestModel, cliproxyexecutor.Options{}, codexOAuth.id)
			if got != tc.want {
				t.Fatalf("HasAlternativeTargetForModel = %t, want %t", got, tc.want)
			}
		})
	}
}

// A replay of a continuation runs on the credential that owns it (withContinuationAuth),
// so when that credential failed, neither another subscription nor the API fallback
// leg is an alternative. Without an owned reference both still count, and when
// another credential failed, the replay reaches the owner.
func TestHasAlternativeTargetForModelHonorsContinuationOwner(t *testing.T) {
	for _, reference := range []bool{true, false} {
		t.Run(fmt.Sprintf("reference=%t", reference), func(t *testing.T) {
			f := newAPIFallbackFixture(t, "claude", 2, nil)
			ownerID := t.Name() + "-owner"
			f.m.RegisterExecutor(&continuationOwnerExecutor{owner: ownerID, claudeFallbackExecutor: &claudeFallbackExecutor{provider: continuationOwnerProvider}})
			registry.GetGlobalRegistry().RegisterClient(ownerID, continuationOwnerProvider, []*registry.ModelInfo{{ID: apiFallbackModel}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(ownerID) })
			if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: ownerID, Provider: continuationOwnerProvider, Status: StatusActive}); errRegister != nil {
				t.Fatal(errRegister)
			}
			payload := `{"input":[{"role":"user","content":"next"}]}`
			if reference {
				payload = `{"input":[{"type":"item_reference","id":"item-1"},{"role":"user","content":"next"}]}`
			}
			opts := cliproxyexecutor.Options{OriginalRequest: []byte(payload)}
			providers := []string{continuationOwnerProvider, "claude"}
			probe := func(excluded string) bool {
				return f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, opts, excluded)
			}
			if got := probe(ownerID); got == reference {
				t.Fatalf("owner failed with subscriptions available: alternative = %t, want %t", got, !reference)
			}
			for _, id := range f.oauthIDs {
				coolAlternativeTarget(t, f.m, id, time.Now().Add(time.Hour))
			}
			if got := probe(ownerID); got == reference {
				t.Fatalf("owner failed with only the API leg available: alternative = %t, want %t", got, !reference)
			}
			if !probe(f.oauthIDs[0]) {
				t.Fatal("a subscription failed: want the owner to count")
			}
			// The owner is the replay's only target: once it cools down, the API leg
			// counts only for a request without the reference.
			coolAlternativeTarget(t, f.m, ownerID, time.Now().Add(time.Hour))
			if got := probe(f.oauthIDs[0]); got == reference {
				t.Fatalf("a subscription failed with the owner cooling: alternative = %t, want %t", got, !reference)
			}
		})
	}
}

// A pinned execution keeps the owner of a continuation only while it is one of the
// route's candidates, so the owner stops counting once a catalog refresh drops the
// model from it, although another credential still publishes the model.
func TestHasAlternativeTargetForModelOwnerNeedsModelRoute(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	ownerID := t.Name() + "-owner"
	f.m.RegisterExecutor(&continuationOwnerExecutor{owner: ownerID, claudeFallbackExecutor: &claudeFallbackExecutor{provider: continuationOwnerProvider}})
	registry.GetGlobalRegistry().RegisterClient(ownerID, continuationOwnerProvider, []*registry.ModelInfo{{ID: apiFallbackModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(ownerID) })
	if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: ownerID, Provider: continuationOwnerProvider, Status: StatusActive}); errRegister != nil {
		t.Fatal(errRegister)
	}
	payload := []byte(`{"input":[{"type":"item_reference","id":"item-1"},{"role":"user","content":"next"}]}`)
	providers := []string{continuationOwnerProvider, "claude"}
	probe := func() bool {
		return f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, cliproxyexecutor.Options{OriginalRequest: payload}, f.oauthIDs[0])
	}
	if !probe() {
		t.Fatal("the owner publishes the model: want it to count")
	}
	registry.GetGlobalRegistry().RegisterClient(ownerID, continuationOwnerProvider, []*registry.ModelInfo{{ID: "another-model"}})
	if probe() {
		t.Fatal("the owner no longer publishes the model: want no alternative")
	}
	// Execution agrees: the pinned owner is no candidate of the route.
	req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: payload}
	if _, errExec := f.m.Execute(context.Background(), providers, req, cliproxyexecutor.Options{}); errExec == nil {
		t.Fatal("Execute() succeeded on an owner without the model")
	}
}

// Execution pins an Antigravity continuationToken to its issuing credential, so a
// replay counts only that credential: none once it failed, although a Claude
// subscription is available, and none for a token without a remembered issuer,
// which execution refuses.
func TestHasAlternativeTargetForModelAntigravityContinuationOwner(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	agID := t.Name() + "-antigravity"
	f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity"})
	registry.GetGlobalRegistry().RegisterClient(agID, "antigravity", []*registry.ModelInfo{{ID: apiFallbackModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(agID) })
	if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: agID, Provider: "antigravity", Status: StatusActive}); errRegister != nil {
		t.Fatal(errRegister)
	}
	const caller = "alternative-target-continuation-caller"
	metadata := map[string]any{cliproxyexecutor.CallerScopeMetadataKey: caller}
	token := "alternative-target-token-" + t.Name()
	cliproxysession.RememberAntigravityContinuationAuth(cliproxysession.AntigravityContinuationCallerScope("", metadata), token, agID)
	probe := func(token, excluded string) bool {
		opts := cliproxyexecutor.Options{OriginalRequest: []byte(fmt.Sprintf(`{"continuationToken":%q}`, token)), Metadata: maps.Clone(metadata)}
		return f.m.HasAlternativeTargetForModel(context.Background(), []string{"antigravity", "claude"}, apiFallbackModel, opts, excluded)
	}
	if probe(token, agID) {
		t.Fatal("the issuer failed: want no alternative")
	}
	if !probe(token, f.oauthIDs[0]) {
		t.Fatal("the subscription failed: want the issuer to count")
	}
	if probe("alternative-target-unknown-token", f.oauthIDs[0]) {
		t.Fatal("a token without an issuer is refused: want no alternative")
	}
}

// The API fallback leg does not serve a session that an Antigravity cross-account
// binding holds, so it counts for a replay only without that history.
func TestHasAlternativeTargetForModelCrossAccountSessionSkipsAPILeg(t *testing.T) {
	for _, crossAccount := range []bool{true, false} {
		t.Run(fmt.Sprintf("cross-account=%t", crossAccount), func(t *testing.T) {
			f := newAPIFallbackFixture(t, "claude", 1, nil)
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnQuota})
			t.Cleanup(selector.Stop)
			f.m.SetSelector(selector)
			f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity"})
			agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
			for _, id := range agIDs {
				registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: apiFallbackModel}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			for _, id := range append(slices.Clone(agIDs), f.oauthIDs...) {
				coolAlternativeTarget(t, f.m, id, time.Now().Add(time.Hour))
			}
			headers := http.Header{"X-Session-Id": {"alternative-target-cross-account"}}
			id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
			id = cliproxysession.BoundSessionIdentity(id)
			key := sessionAffinityCacheKey("mixed", id, apiFallbackModel, "")
			selector.cache.setSessionAliasesPreserveForeignOwners(agIDs[0], "antigravity", id, key, crossAccount, []string{key}, nil, "")
			got := f.m.HasAlternativeTargetForModel(context.Background(), []string{"antigravity", "claude"}, apiFallbackModel, cliproxyexecutor.Options{Headers: headers}, agIDs[0])
			if got == crossAccount {
				t.Fatalf("alternative = %t, want %t", got, !crossAccount)
			}
		})
	}
}

// registerAlternativeTargetAntigravity registers Antigravity credentials serving the
// fixture model, with an executor that serves every request.
func registerAlternativeTargetAntigravity(t *testing.T, f *apiFallbackFixture, ids ...string) {
	t.Helper()
	f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity"})
	for _, id := range ids {
		registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: apiFallbackModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
}

// A session that an Antigravity cross-account binding holds runs only on its bound
// credential: when that credential failed, Pick refuses to move the session, so neither
// the other Antigravity account nor the Claude subscription is a replay target, while
// the bound credential counts when another one failed. Once every Antigravity account
// cools down, Pick no longer reads the binding and serves the session on Claude, so the
// subscription counts again. Without the history the other credentials count all along.
func TestHasAlternativeTargetForModelCrossAccountSessionKeepsBoundCredential(t *testing.T) {
	for _, crossAccount := range []bool{true, false} {
		t.Run(fmt.Sprintf("cross-account=%t", crossAccount), func(t *testing.T) {
			f := newAPIFallbackFixture(t, "claude", 1, nil)
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnQuota})
			t.Cleanup(selector.Stop)
			f.m.SetSelector(selector)
			agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
			registerAlternativeTargetAntigravity(t, f, agIDs...)
			headers := http.Header{"X-Session-Id": {"alternative-target-held-session"}}
			id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
			id = cliproxysession.BoundSessionIdentity(id)
			key := sessionAffinityCacheKey("mixed", id, apiFallbackModel, "")
			selector.cache.setSessionAliasesPreserveForeignOwners(agIDs[0], "antigravity", id, key, crossAccount, []string{key}, nil, "")
			probe := func(excluded string) bool {
				return f.m.HasAlternativeTargetForModel(context.Background(), []string{"antigravity", "claude"}, apiFallbackModel, cliproxyexecutor.Options{Headers: headers}, excluded)
			}
			if !probe(f.oauthIDs[0]) {
				t.Fatal("the subscription failed: want the bound credential to count")
			}
			coolAlternativeTarget(t, f.m, agIDs[0], time.Now().Add(time.Hour))
			if got := probe(agIDs[0]); got == crossAccount {
				t.Fatalf("the bound credential failed: alternative = %t, want %t", got, !crossAccount)
			}
			coolAlternativeTarget(t, f.m, agIDs[1], time.Now().Add(time.Hour))
			if !probe(agIDs[0]) {
				t.Fatal("every Antigravity account cools down: want the subscription to count")
			}
		})
	}
}

// Selection serves an Antigravity keepalive only on its existing binding and refuses
// it unbound, so the keepalive has no replay target, although other credentials are
// available. Without antigravity listed, the same payload is a plain request.
func TestHasAlternativeTargetForModelKeepaliveHasNoReplayTarget(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour})
	t.Cleanup(selector.Stop)
	f.m.SetSelector(selector)
	agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
	registerAlternativeTargetAntigravity(t, f, agIDs...)
	opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"request":{"sessionId":"alternative-target-keepalive","labels":{"prompt_cache_keep_alive":"true","request_id":"traj-1-keepalive-1"},"contents":[]}}`)}
	if f.m.HasAlternativeTargetForModel(context.Background(), []string{"antigravity", "claude"}, apiFallbackModel, opts, agIDs[0]) {
		t.Fatal("keepalive: want no replay target")
	}
	if !f.m.HasAlternativeTargetForModel(context.Background(), []string{"claude"}, apiFallbackModel, opts, agIDs[0]) {
		t.Fatal("plain request: want the subscription to count")
	}
}

// While weighted round-robin is active, selection never serves a zero-weight
// credential the profile does not prefer, also when it pins a continuation to it, so a
// zero-weight owner is no replay target and a zero-weight subscription no alternative.
func TestHasAlternativeTargetForModelSkipsZeroWeightTargets(t *testing.T) {
	for _, weight := range []string{"0", "1"} {
		t.Run("weight="+weight, func(t *testing.T) {
			// No fallback leg, so only the primary pool can count.
			cfg := &internalconfig.Config{}
			cfg.Routing.Selection = internalconfig.SelectionConfig{Primary: internalconfig.SelectionWeightedRoundRobin}
			f := newAPIFallbackFixture(t, "claude", 2, cfg)
			ownerID := t.Name() + "-owner"
			f.m.RegisterExecutor(&continuationOwnerExecutor{owner: ownerID, claudeFallbackExecutor: &claudeFallbackExecutor{provider: continuationOwnerProvider, run: func(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{Payload: []byte("owner")}, nil
			}}})
			registry.GetGlobalRegistry().RegisterClient(ownerID, continuationOwnerProvider, []*registry.ModelInfo{{ID: apiFallbackModel}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(ownerID) })
			owner := &Auth{ID: ownerID, Provider: continuationOwnerProvider, Status: StatusActive, Attributes: map[string]string{AttributeWeight: weight}}
			if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), owner); errRegister != nil {
				t.Fatal(errRegister)
			}
			auth, _ := f.m.GetByID(f.oauthIDs[1])
			auth.Attributes[AttributeWeight] = weight
			if _, errUpdate := f.m.Update(WithSkipPersist(context.Background()), auth); errUpdate != nil {
				t.Fatal(errUpdate)
			}
			want := weight != "0"
			payload := []byte(`{"input":[{"type":"item_reference","id":"item-1"},{"role":"user","content":"next"}]}`)
			providers := []string{continuationOwnerProvider, "claude"}
			if got := f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, cliproxyexecutor.Options{OriginalRequest: payload}, f.oauthIDs[0]); got != want {
				t.Fatalf("owner probe = %t, want %t", got, want)
			}
			// Execution agrees: the pinned owner runs the continuation only with a weight.
			req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: payload}
			if _, errExec := f.m.Execute(context.Background(), providers, req, cliproxyexecutor.Options{}); (errExec == nil) != want {
				t.Fatalf("Execute() error = %v, want success %t", errExec, want)
			}
			// The other subscription is the only target left once the first fails.
			if got := f.m.HasAlternativeTargetForModel(context.Background(), []string{"claude"}, apiFallbackModel, cliproxyexecutor.Options{}, f.oauthIDs[0]); got != want {
				t.Fatalf("subscription probe = %t, want %t", got, want)
			}
		})
	}
}

// Selection serves an Antigravity keepalive only on the credential its binding names,
// so the keepalive has a target exactly while that credential is available and is not
// the excluded one. The excluded credential need not be the keepalive's: the turn-start
// policy check excludes the socket's pin.
func TestHasAlternativeTargetForModelKeepaliveFollowsItsBinding(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour})
	t.Cleanup(selector.Stop)
	f.m.SetSelector(selector)
	agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
	registerAlternativeTargetAntigravity(t, f, agIDs...)
	payload := []byte(`{"request":{"sessionId":"alternative-target-bound-keepalive","labels":{"prompt_cache_keep_alive":"true","request_id":"traj-1-keepalive-1"},"contents":[]}}`)
	id, _, _ := extractExplicitSessionIDsWithAliases(nil, payload, map[string]any{})
	id = cliproxysession.BoundSessionIdentity(id)
	if id == "" {
		t.Fatal("keepalive has no session ID")
	}
	key := sessionAffinityCacheKey("mixed", id, apiFallbackModel, "")
	selector.cache.setSessionAliasesPreserveForeignOwners(agIDs[1], "antigravity", id, key, false, []string{key}, nil, "")
	probe := func(excluded string) bool {
		return f.m.HasAlternativeTargetForModel(context.Background(), []string{"antigravity", "claude"}, apiFallbackModel, cliproxyexecutor.Options{OriginalRequest: payload}, excluded)
	}
	for _, excluded := range []string{agIDs[0], f.oauthIDs[0]} {
		if !probe(excluded) {
			t.Fatalf("%s excluded: want the keepalive's credential %s to count", excluded, agIDs[1])
		}
	}
	if probe(agIDs[1]) {
		t.Fatal("the keepalive's credential excluded: want no target")
	}
	coolAlternativeTarget(t, f.m, agIDs[1], time.Now().Add(time.Hour))
	if probe(agIDs[0]) {
		t.Fatal("the keepalive's credential cools down: want no target")
	}
}

// A session that an Antigravity cross-account binding holds runs only on its bound
// credential while an Antigravity credential is among Pick's candidates. The replay
// leaves the failed credential out of them, so when that was the only Antigravity
// account, Pick no longer reads the binding and serves the session on Claude, also
// while the failed account itself is still available.
func TestHasAlternativeTargetForModelCrossAccountHoldIgnoresExcludedCredential(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnQuota})
	t.Cleanup(selector.Stop)
	f.m.SetSelector(selector)
	agID := t.Name() + "-ag"
	registerAlternativeTargetAntigravity(t, f, agID)
	headers := http.Header{"X-Session-Id": {"alternative-target-excluded-hold"}}
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	key := sessionAffinityCacheKey("mixed", id, apiFallbackModel, "")
	selector.cache.setSessionAliasesPreserveForeignOwners(agID, "antigravity", id, key, true, []string{key}, nil, "")
	opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{}}
	if !f.m.HasAlternativeTargetForModel(context.Background(), []string{"antigravity", "claude"}, apiFallbackModel, opts, agID) {
		t.Fatal("the only Antigravity account failed: want the Claude subscription to count")
	}
	// Pick agrees: without an Antigravity candidate it serves the session on Claude.
	subscription, _ := f.m.GetByID(f.oauthIDs[0])
	if picked, errPick := selector.Pick(context.Background(), "mixed", apiFallbackModel, opts, []*Auth{subscription}); errPick != nil || picked.ID != subscription.ID {
		t.Fatalf("Pick(subscription) = %v, %v; want %s", picked, errPick, subscription.ID)
	}
}

// Pick drops the zero-weight credentials weighted round-robin never serves before any
// priority narrowing, so a lower tier with a weight serves a new selection while the
// highest tier holds only a zero-weight credential, and counts as an alternative.
func TestHasAlternativeTargetForModelCountsWeightedLowerTier(t *testing.T) {
	cfg := &internalconfig.Config{}
	cfg.Routing.Selection = internalconfig.SelectionConfig{Primary: internalconfig.SelectionWeightedRoundRobin}
	f := newAPIFallbackFixture(t, "claude", 3, cfg)
	for i, attrs := range []map[string]string{
		{"priority": "10"},
		{"priority": "10", AttributeWeight: "0"},
		{AttributeWeight: "1"},
	} {
		auth, _ := f.m.GetByID(f.oauthIDs[i])
		maps.Copy(auth.Attributes, attrs)
		if _, errUpdate := f.m.Update(WithSkipPersist(context.Background()), auth); errUpdate != nil {
			t.Fatal(errUpdate)
		}
	}
	coolAlternativeTarget(t, f.m, f.oauthIDs[0], time.Now().Add(time.Hour))
	if !f.m.HasAlternativeTargetForModel(context.Background(), []string{"claude"}, apiFallbackModel, cliproxyexecutor.Options{}, f.oauthIDs[0]) {
		t.Fatal("want the weighted lower tier to count")
	}
	// Execution agrees: the lower tier serves the request.
	if _, errExec := f.m.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{}); errExec != nil || len(f.ids) == 0 || f.ids[len(f.ids)-1] != f.oauthIDs[2] {
		t.Fatalf("Execute() served %v, error %v; want %s", f.ids, errExec, f.oauthIDs[2])
	}
}

// Execution refuses a keepalive that Pick serves on a credential of another provider,
// so a healthy Claude subscription that the keepalive session's exact binding names is
// no replay target. Execution pins a keepalive that carries a known continuationToken
// to the token's issuer, where Pick still serves it only through a live binding, so
// the issuer counts only once the session is bound to it.
func TestHasAlternativeTargetForModelKeepaliveNeedsAntigravityBinding(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour})
	t.Cleanup(selector.Stop)
	f.m.SetSelector(selector)
	agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
	registerAlternativeTargetAntigravity(t, f, agIDs...)
	f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity", run: func(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		return cliproxyexecutor.Response{Payload: []byte("antigravity")}, nil
	}})
	providers := []string{"antigravity", "claude"}
	keepalive := func(sessionID, token string) []byte {
		continuation := ""
		if token != "" {
			continuation = fmt.Sprintf(`"continuationToken":%q,`, token)
		}
		return []byte(fmt.Sprintf(`{"request":{"sessionId":%q,%s"labels":{"prompt_cache_keep_alive":"true","request_id":"traj-1-keepalive-1"},"contents":[]}}`, sessionID, continuation))
	}
	bind := func(payload []byte, authID, provider string) {
		t.Helper()
		id, _, _ := extractExplicitSessionIDsWithAliases(nil, payload, map[string]any{})
		id = cliproxysession.BoundSessionIdentity(id)
		if id == "" {
			t.Fatal("keepalive has no session ID")
		}
		key := sessionAffinityCacheKey("mixed", id, apiFallbackModel, "")
		selector.cache.setSessionAliasesPreserveForeignOwners(authID, provider, id, key, false, []string{key}, nil, "")
	}
	probe := func(payload []byte) bool {
		return f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, cliproxyexecutor.Options{OriginalRequest: payload}, agIDs[0])
	}
	execute := func(payload []byte) error {
		req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: payload}
		_, errExec := f.m.Execute(context.Background(), providers, req, cliproxyexecutor.Options{OriginalRequest: payload})
		return errExec
	}

	claudeBound := keepalive("alternative-target-keepalive-claude-binding", "")
	bind(claudeBound, f.oauthIDs[0], "claude")
	if probe(claudeBound) {
		t.Fatal("the binding names a Claude credential: want no replay target")
	}
	if errExec := execute(claudeBound); errExec == nil {
		t.Fatal("Execute() served a keepalive bound to Claude")
	}

	token := "alternative-target-keepalive-token-" + t.Name()
	cliproxysession.RememberAntigravityContinuationAuth(cliproxysession.AntigravityContinuationCallerScope("", nil), token, agIDs[1])
	withToken := keepalive("alternative-target-keepalive-token-session", token)
	if probe(withToken) {
		t.Fatal("unbound keepalive with a known token: want no replay target")
	}
	if errExec := execute(withToken); errExec == nil {
		t.Fatal("Execute() served an unbound keepalive")
	}
	bind(withToken, agIDs[1], "antigravity")
	if !probe(withToken) {
		t.Fatal("keepalive bound to the token's issuer: want the issuer to count")
	}
	if errExec := execute(withToken); errExec != nil {
		t.Fatalf("Execute() on the bound issuer: %v", errExec)
	}
}

// Pick prefers a routing profile's preferred credential among the credentials available
// now, so on a mixed route under weighted round-robin, a zero-weight preferred Claude
// subscription that is cooling down does not take the preference exception from a
// zero-weight preferred Codex subscription that is available: the Codex one counts, in
// whatever order the credentials are scanned.
func TestHasAlternativeTargetForModelPrefersAvailablePreferredCredential(t *testing.T) {
	cfg := &internalconfig.Config{}
	cfg.Routing.Selection = internalconfig.SelectionConfig{Primary: internalconfig.SelectionWeightedRoundRobin}
	f := newAPIFallbackFixture(t, "claude", 1, cfg)
	codexID := t.Name() + "-codex-oauth"
	registry.GetGlobalRegistry().RegisterClient(codexID, "codex", []*registry.ModelInfo{{ID: apiFallbackModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(codexID) })
	if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), providerPolicyAuth(providerPolicyTestAuth{codexID, "codex", AuthKindOAuth, "codex-preferred-idx"})); errRegister != nil {
		t.Fatal(errRegister)
	}
	claude, _ := f.m.GetByID(f.oauthIDs[0])
	claude.Index = "claude-preferred-idx"
	for _, auth := range []*Auth{claude, func() *Auth { codex, _ := f.m.GetByID(codexID); return codex }()} {
		auth.Attributes[AttributeWeight] = "0"
		if _, errUpdate := f.m.Update(WithSkipPersist(context.Background()), auth); errUpdate != nil {
			t.Fatal(errUpdate)
		}
	}
	cfg.Routing.PreferredAccounts = map[string]string{"claude": "claude-preferred-idx", "codex": "codex-preferred-idx"}
	f.m.SetConfig(cfg)
	coolAlternativeTarget(t, f.m, f.oauthIDs[0], time.Now().Add(time.Hour))
	providers := []string{"claude", "codex"}
	for i := 0; i < 32; i++ {
		if !f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, cliproxyexecutor.Options{}, f.keyID) {
			t.Fatalf("probe %d: want the available preferred Codex subscription to count", i)
		}
	}
	// Execution agrees: the preferred Codex subscription serves the request.
	if _, errExec := f.m.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{}); errExec != nil || len(f.ids) == 0 || f.ids[len(f.ids)-1] != codexID {
		t.Fatalf("Execute() served %v, error %v; want %s", f.ids, errExec, codexID)
	}
}

// An active plugin scheduler receives the available candidates before the session
// affinity selector and may serve any of them, so a session that an Antigravity
// cross-account binding holds on a failed account may run on another account it
// picks: that account counts as a replay target, and execution serves the session
// there. Without the plugin the hold keeps the session on the failed account.
func TestHasAlternativeTargetForModelCrossAccountHoldLeavesPluginSelection(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnQuota})
	t.Cleanup(selector.Stop)
	f.m.SetSelector(selector)
	agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
	registerAlternativeTargetAntigravity(t, f, agIDs...)
	var served []string
	f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity", run: func(a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		served = append(served, a.ID)
		return cliproxyexecutor.Response{Payload: []byte("antigravity")}, nil
	}})
	headers := http.Header{"X-Session-Id": {"alternative-target-plugin-hold"}}
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	key := sessionAffinityCacheKey("mixed", id, apiFallbackModel, "")
	selector.cache.setSessionAliasesPreserveForeignOwners(agIDs[0], "antigravity", id, key, true, []string{key}, nil, "")
	coolAlternativeTarget(t, f.m, agIDs[0], time.Now().Add(time.Hour))
	providers := []string{"antigravity", "claude"}
	probe := func() bool {
		return f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, cliproxyexecutor.Options{Headers: headers}, agIDs[0])
	}
	if probe() {
		t.Fatal("without a plugin: want the hold to keep the session on the failed account")
	}
	f.m.SetPluginScheduler(&fakePluginScheduler{pick: func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: agIDs[1]}, true, nil
	}})
	if !probe() {
		t.Fatal("with a plugin: want the account it picks to count")
	}
	req := cliproxyexecutor.Request{Model: apiFallbackModel}
	if _, errExec := f.m.Execute(context.Background(), providers, req, cliproxyexecutor.Options{Headers: headers}); errExec != nil || len(served) == 0 || served[len(served)-1] != agIDs[1] {
		t.Fatalf("Execute() served %v, error %v; want %s", served, errExec, agIDs[1])
	}
}

// A bare pipeline removes hard-reserved credentials before its Pick takes a preferred
// one or drops zero weights, so on a mixed route under weighted round-robin, a
// zero-weight preferred Codex subscription that is hard-reserved does not take the
// preference exception from a zero-weight preferred Claude subscription that is not,
// though it sorts first: the Claude one counts, and execution serves the request there.
func TestHasAlternativeTargetForModelSkipsHardReservedPreferredCredential(t *testing.T) {
	cfg := &internalconfig.Config{}
	cfg.Routing.Selection = internalconfig.SelectionConfig{Primary: internalconfig.SelectionWeightedRoundRobin}
	f := newAPIFallbackFixture(t, "claude", 1, cfg)
	codexID := t.Name() + "-a-codex-oauth"
	registry.GetGlobalRegistry().RegisterClient(codexID, "codex", []*registry.ModelInfo{{ID: apiFallbackModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(codexID) })
	if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), providerPolicyAuth(providerPolicyTestAuth{codexID, "codex", AuthKindOAuth, "codex-preferred-idx"})); errRegister != nil {
		t.Fatal(errRegister)
	}
	claude, _ := f.m.GetByID(f.oauthIDs[0])
	claude.Index = "claude-preferred-idx"
	codex, _ := f.m.GetByID(codexID)
	codex.Attributes[AttributeQuotaReservePercent] = "30"
	codex.Attributes[AttributeQuotaReserveMode] = QuotaReserveModeHard
	codex.Quota = reserveQuota(time.Now().Add(-time.Minute), 90, time.Hour)
	for _, auth := range []*Auth{claude, codex} {
		auth.Attributes[AttributeWeight] = "0"
		if _, errUpdate := f.m.Update(WithSkipPersist(context.Background()), auth); errUpdate != nil {
			t.Fatal(errUpdate)
		}
	}
	if stored, _ := f.m.GetByID(codexID); stored == nil {
		t.Fatal("codex subscription not found")
	} else if _, held := hardQuotaReserveUntil(stored, time.Now()); !held {
		t.Fatal("codex subscription is not hard-reserved")
	}
	cfg.Routing.PreferredAccounts = map[string]string{"claude": "claude-preferred-idx", "codex": "codex-preferred-idx"}
	f.m.SetConfig(cfg)
	providers := []string{"claude", "codex"}
	if !f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, cliproxyexecutor.Options{}, f.keyID) {
		t.Fatal("want the unreserved preferred Claude subscription to count")
	}
	if _, errExec := f.m.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{}); errExec != nil || len(f.ids) == 0 || f.ids[len(f.ids)-1] != f.oauthIDs[0] {
		t.Fatalf("Execute() served %v, error %v; want %s", f.ids, errExec, f.oauthIDs[0])
	}
}

// lockProbingScheduler is an inactive plugin scheduler whose HasScheduler, the
// embedder's callback, records whether it ran while the manager's lock was held.
type lockProbingScheduler struct {
	fakePluginScheduler
	m         *Manager
	underLock atomic.Bool
}

func (s *lockProbingScheduler) HasScheduler() bool {
	if s.m.mu.TryLock() {
		s.m.mu.Unlock()
	} else {
		s.underLock.Store(true)
	}
	return false
}

// The replay check asks the plugin scheduler whether it is active, an embedder
// callback that may read manager state, without holding the manager's lock: a read
// lock held across it could deadlock against a waiting writer.
func TestHasAlternativeTargetForModelAsksPluginWithoutLock(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 2, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour})
	t.Cleanup(selector.Stop)
	f.m.SetSelector(selector)
	scheduler := &lockProbingScheduler{m: f.m}
	f.m.SetPluginScheduler(scheduler)
	if !f.m.HasAlternativeTargetForModel(context.Background(), []string{"claude"}, apiFallbackModel, cliproxyexecutor.Options{}, f.oauthIDs[0]) {
		t.Fatal("want the other subscription to count")
	}
	if scheduler.underLock.Load() {
		t.Fatal("HasScheduler ran under the manager lock")
	}
}

// Pick validates a session's binding without the quota reserve, so a session bound to
// a hard-reserved subscription runs there, while a new selection would not take it. A
// socket pinned to a credential the profile rejects (here the API key) therefore has
// that subscription as its alternative; an unbound session has none.
func TestHasAlternativeTargetForModelCountsHardReservedBinding(t *testing.T) {
	f := newAPIFallbackFixture(t, "codex", 1, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour})
	t.Cleanup(selector.Stop)
	f.m.SetSelector(selector)
	providers := []string{"codex"}
	req := cliproxyexecutor.Request{Model: apiFallbackModel}
	sessionOpts := func(session string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: session}}
	}
	const session = "reserved-binding-alternative-session"
	if _, errExec := f.m.Execute(context.Background(), providers, req, sessionOpts(session)); errExec != nil || len(f.ids) != 1 || f.ids[0] != f.oauthIDs[0] {
		t.Fatalf("binding Execute() served %v, error %v; want %s", f.ids, errExec, f.oauthIDs[0])
	}
	subscription, _ := f.m.GetByID(f.oauthIDs[0])
	subscription.Attributes[AttributeQuotaReservePercent] = "30"
	subscription.Attributes[AttributeQuotaReserveMode] = QuotaReserveModeHard
	subscription.Quota = reserveQuota(time.Now().Add(-time.Minute), 90, time.Hour)
	if _, errUpdate := f.m.Update(WithSkipPersist(context.Background()), subscription); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if stored, _ := f.m.GetByID(f.oauthIDs[0]); stored == nil {
		t.Fatal("subscription not found")
	} else if _, held := hardQuotaReserveUntil(stored, time.Now()); !held {
		t.Fatal("subscription is not hard-reserved")
	}
	if !f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, sessionOpts(session), f.keyID) {
		t.Fatal("want the bound subscription to count for its session")
	}
	if f.m.HasAlternativeTargetForModel(context.Background(), providers, apiFallbackModel, sessionOpts("reserved-binding-unbound-session"), f.keyID) {
		t.Fatal("an unbound session counts the hard-reserved subscription")
	}
	// Execution agrees: the bound session runs on the reserved subscription.
	if _, errExec := f.m.Execute(context.Background(), providers, req, sessionOpts(session)); errExec != nil || f.ids[len(f.ids)-1] != f.oauthIDs[0] {
		t.Fatalf("Execute() served %v, error %v; want %s", f.ids, errExec, f.oauthIDs[0])
	}
}
