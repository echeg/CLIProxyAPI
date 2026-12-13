package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func callerScopeTestAuths() []*Auth {
	return []*Auth{
		{ID: "a", Provider: "codex", Index: "idx-a", Status: StatusActive},
		{ID: "b", Provider: "codex", Index: "idx-b", Status: StatusActive},
		{ID: "c", Provider: "codex", Index: "idx-c", Status: StatusActive},
	}
}

// promptCacheKeyOptions builds a Responses request whose only session identity is
// its prompt_cache_key, sent by the caller with the given scope.
func promptCacheKeyOptions(callerScope, promptCacheKey string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: []byte(`{"prompt_cache_key":"` + promptCacheKey + `","input":"hello"}`),
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
	}
}

// Two client keys that send the same prompt_cache_key get separate bindings under
// their caller scopes, and each key's profile selection decides its own binding.
func TestSessionAffinityPromptCacheKeyBindingsArePerCaller(t *testing.T) {
	selector := stickyProfileSelector(t, time.Hour, internalconfig.SelectionConfig{Primary: internalconfig.SelectionRoundRobin})
	auths := callerScopeTestAuths()
	keyA := withRoutingProfile(context.Background(), &routingProfile{keyHash: "key-a", fromKey: true, sticky: true,
		selection: internalconfig.SelectionConfig{Primary: internalconfig.SelectionFillFirst}})
	keyB := withRoutingProfile(context.Background(), &routingProfile{keyHash: "key-b", fromKey: true, sticky: true,
		preferred: map[string]string{"codex": "idx-c"}, selection: internalconfig.SelectionConfig{Primary: internalconfig.SelectionRoundRobin}})
	scopeA := cliproxysession.CallerScope("client-key-a")
	scopeB := cliproxysession.CallerScope("client-key-b")
	pick := func(ctx context.Context, scope, pck string) string {
		t.Helper()
		auth, errPick := selector.Pick(ctx, "codex", stickyProfileModel, promptCacheKeyOptions(scope, pck), auths)
		if errPick != nil {
			t.Fatal(errPick)
		}
		return auth.ID
	}

	firstA := pick(keyA, scopeA, "pck-shared")
	if firstA != "a" {
		t.Fatalf("key A Pick() = %s, want fill-first's a", firstA)
	}
	if got := pick(keyB, scopeB, "pck-shared"); got != "c" {
		t.Fatalf("key B Pick() = %s, want its preferred c, not key A's binding", got)
	}
	for range 3 {
		if got := pick(keyA, scopeA, "pck-shared"); got != "a" {
			t.Fatalf("key A repeat = %s, want its binding a", got)
		}
		if got := pick(keyB, scopeB, "pck-shared"); got != "c" {
			t.Fatalf("key B repeat = %s, want its binding c", got)
		}
	}
	// Fill-first still decides key A's new sessions; round-robin would rotate.
	for _, pck := range []string{"pck-a-1", "pck-a-2", "pck-a-3"} {
		if got := pick(keyA, scopeA, pck); got != "a" {
			t.Fatalf("key A new session %s = %s, want fill-first's a", pck, got)
		}
	}

	payload := promptCacheKeyOptions(scopeA, "pck-shared").OriginalRequest
	sessionID, _ := extractExplicitSessionIDs(nil, payload, nil)
	if sessionID == "" {
		t.Fatal("prompt_cache_key produced no session identity")
	}
	bounded := cliproxysession.BoundSessionIdentity(sessionID)
	modelKey := canonicalModelKey(stickyProfileModel)
	for scope, want := range map[string]string{scopeA: "a", scopeB: "c"} {
		if authID, ok := selector.cache.Get(sessionAffinityCacheKey("codex", bounded, modelKey, scope)); !ok || authID != want {
			t.Fatalf("binding under scope %s = %q, %t; want %s", scope[:8], authID, ok, want)
		}
	}
	if authID, ok := selector.cache.Get(sessionAffinityCacheKey("codex", bounded, modelKey, "")); ok {
		t.Fatalf("an unscoped binding to %s was stored", authID)
	}
	// The observer has no caller, so two callers bound elsewhere are ambiguous.
	if authID, status := selector.LookupAffinity("codex", stickyProfileModel, sessionID); status != "ambiguous" {
		t.Fatalf("LookupAffinity() = %s/%s, want ambiguous across two callers", authID, status)
	}
}

// LookupAffinity, which the plugin affinity observer reaches through
// Manager.LookupSessionAffinity without a caller, finds a binding stored under a
// caller scope.
func TestLookupAffinityFindsCallerScopedBinding(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	selector := NewSessionAffinitySelector(nil)
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	auth := &Auth{ID: "scoped-auth", Provider: "anthropic"}
	auth.EnsureIndex()
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register: %v", errRegister)
	}
	const model = "claude-3-7-sonnet"
	scope := cliproxysession.CallerScope("client-key-lookup")
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Claude-Code-Session-Id": {"sess-scoped"}},
		Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope},
	}
	if picked, errPick := selector.Pick(context.Background(), "anthropic", model, opts, []*Auth{auth}); errPick != nil || picked.ID != auth.ID {
		t.Fatalf("Pick() = %v, %v", picked, errPick)
	}
	if _, ok := selector.cache.Get("anthropic::claude:sess-scoped::" + model); ok {
		t.Fatal("the binding was stored without its caller scope")
	}

	if authID, status := selector.LookupAffinity("anthropic", model, "sess-scoped"); status != "bound" || authID != auth.ID {
		t.Fatalf("LookupAffinity() = %s/%s, want bound to %s", authID, status, auth.ID)
	}
	if found, status := manager.LookupSessionAffinity("anthropic", model, "sess-scoped"); status != "bound" || found == nil || found.ID != auth.ID {
		t.Fatalf("LookupSessionAffinity() = %v/%s, want bound to %s", found, status, auth.ID)
	}
	if _, status := selector.LookupAffinity("anthropic", model, "sess-other"); status != "unbound" {
		t.Fatalf("LookupAffinity(other session) = %s, want unbound", status)
	}

	// An expired scoped binding is not reported.
	selector.cache.mu.Lock()
	for key, entry := range selector.cache.entries {
		entry.expiresAt = time.Now().Add(-time.Minute)
		selector.cache.entries[key] = entry
	}
	for key, entry := range selector.cache.groups {
		entry.expiresAt = time.Now().Add(-time.Minute)
		selector.cache.groups[key] = entry
	}
	selector.cache.mu.Unlock()
	if authID, status := selector.LookupAffinity("anthropic", model, "sess-scoped"); status != "unbound" {
		t.Fatalf("expired LookupAffinity() = %s/%s, want unbound", authID, status)
	}
}

// A key profile with session-affinity: false neither reads nor writes a caller's
// binding: its request ignores a live binding under the same caller scope and
// leaves that binding unchanged.
func TestSessionAffinityStickyOffIgnoresCallerScopedBinding(t *testing.T) {
	selector := stickyProfileSelector(t, time.Hour, internalconfig.SelectionConfig{Primary: internalconfig.SelectionRoundRobin})
	auths := callerScopeTestAuths()
	scope := cliproxysession.CallerScope("client-key-toggle")
	opts := func() cliproxyexecutor.Options {
		o := stickyProfileOptions("explicit", "sess-toggle")
		o.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = scope
		return o
	}
	sticky := withRoutingProfile(context.Background(), &routingProfile{keyHash: "toggle", fromKey: true, sticky: true,
		preferred: map[string]string{"codex": "idx-b"}})
	stickyOff := withRoutingProfile(context.Background(), &routingProfile{keyHash: "toggle", fromKey: true, sticky: false,
		preferred: map[string]string{"codex": "idx-a"}})

	if got, errPick := selector.Pick(sticky, "codex", stickyProfileModel, opts(), auths); errPick != nil || got.ID != "b" {
		t.Fatalf("sticky Pick() = %v, %v; want b", got, errPick)
	}
	for range 3 {
		if got, errPick := selector.Pick(stickyOff, "codex", stickyProfileModel, opts(), auths); errPick != nil || got.ID != "a" {
			t.Fatalf("sticky-off Pick() = %v, %v; want its preferred a, not the binding", got, errPick)
		}
	}
	id, _ := extractExplicitSessionIDs(opts().Headers, nil, nil)
	key := sessionAffinityCacheKey("codex", cliproxysession.BoundSessionIdentity(id), canonicalModelKey(stickyProfileModel), scope)
	if authID, ok := selector.cache.Get(key); !ok || authID != "b" {
		t.Fatalf("caller binding after sticky-off requests = %q, %t; want unchanged b", authID, ok)
	}
}

// LookupAffinity probes every caller scope on the Antigravity latest-selection
// path too: for "antigravity" and "mixed" it reports the caller's latest
// credential over a stale exact binding, and "ambiguous" once another caller's
// latest selection for the session is on a different credential.
func TestLookupAffinityFindsCallerScopedAntigravityLatestBinding(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	const modelA, modelB = "gemini-3-flash", "claude-sonnet-4-6"
	headers := http.Header{"X-Session-Id": {"ag-caller-scoped"}}
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn"}]}]}}`)
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, payload, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	if id == "" {
		t.Fatal("test request did not provide an explicit session")
	}
	bind := func(scope, model, authID string) string {
		key := sessionAffinityCacheKey("antigravity", id, model, scope)
		selector.cache.setSessionAliasesPreserveForeignOwners(authID, "antigravity", id, key, false, []string{key}, nil, scope)
		return key
	}
	scopeA := cliproxysession.CallerScope("ag-client-key-a")
	exactKey := bind(scopeA, modelA, "account-a")
	bind(scopeA, modelB, "account-b")
	// A stale exact binding that takes no part in selection ordering.
	selector.cache.CompareAndDelete(exactKey, "account-b")
	selector.cache.Set(exactKey, "account-a")

	for _, provider := range []string{"antigravity", "mixed"} {
		if got, status := selector.LookupAffinity(provider, modelA, id); got != "account-b" || status != "bound" {
			t.Fatalf("LookupAffinity(%s) = (%q, %q), want the caller's latest account-b", provider, got, status)
		}
	}

	bind(cliproxysession.CallerScope("ag-client-key-b"), modelA, "account-c")
	if got, status := selector.LookupAffinity("antigravity", modelA, id); status != "ambiguous" {
		t.Fatalf("LookupAffinity() = (%q, %q), want ambiguous across two callers", got, status)
	}
}

// An Antigravity latest selection replaces the exact-model lookup only within its
// own caller scope: another caller's exact binding of the same session and model
// on a different credential still counts, so a mixed lookup reports "ambiguous".
func TestLookupAffinityMixedKeepsOtherCallersExactBinding(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	const model = "claude-sonnet-4-6"
	headers := http.Header{"X-Session-Id": {"mixed-caller-scoped"}}
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	if id == "" {
		t.Fatal("test request did not provide an explicit session")
	}
	scopeA := cliproxysession.CallerScope("mixed-client-key-a")
	agKey := sessionAffinityCacheKey("antigravity", id, model, scopeA)
	selector.cache.setSessionAliasesPreserveForeignOwners("ag-account", "antigravity", id, agKey, false, []string{agKey}, nil, scopeA)
	if got, status := selector.LookupAffinity("mixed", model, id); got != "ag-account" || status != "bound" {
		t.Fatalf("LookupAffinity() = (%q, %q), want bound to ag-account", got, status)
	}

	claude := &Auth{ID: "claude-account", Provider: "claude", Status: StatusActive}
	opts := cliproxyexecutor.Options{
		Headers:  headers,
		Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: cliproxysession.CallerScope("mixed-client-key-b")},
	}
	if picked, errPick := selector.Pick(context.Background(), "mixed", model, opts, []*Auth{claude}); errPick != nil || picked.ID != claude.ID {
		t.Fatalf("Pick() = %v, %v", picked, errPick)
	}
	if got, status := selector.LookupAffinity("mixed", model, id); status != "ambiguous" {
		t.Fatalf("LookupAffinity() = (%q, %q), want ambiguous across the two callers", got, status)
	}
}

// Direct selections (Codex search, live and realtime, Muse Code) carry no handler
// metadata, so they take the caller scope from the client key in ctx: a second key
// sending the same session gets its own binding instead of the first key's, and
// the first key keeps its binding, also when the caller reuses its options.
func TestDirectSelectionBindsSessionsPerClientKey(t *testing.T) {
	const model = "direct-selection-caller-model"
	for _, entry := range []string{"by-kind", "excluding"} {
		t.Run(entry, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			selector := NewSessionAffinitySelector(&RoundRobinSelector{})
			t.Cleanup(selector.Stop)
			manager.SetSelector(selector)
			// Selection resolves the provider's executor; it is never called.
			manager.RegisterExecutor(&claudeFallbackExecutor{provider: "codex"})
			for _, suffix := range []string{"a", "b"} {
				id := t.Name() + "-" + suffix
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, errRegister := manager.Register(WithSkipPersist(context.Background()), providerPolicyAuth(providerPolicyTestAuth{id, "codex", AuthKindOAuth, ""})); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			// One options value serves every key, as an SDK caller may reuse it: the scope
			// inferred for one key must not stick to it.
			opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"direct-shared-session"}}, Metadata: map[string]any{}}
			selectFor := func(key string) string {
				t.Helper()
				ctx := ginContextWithKey(key)
				defer func() {
					if scope, ok := opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey]; ok {
						t.Fatalf("selection for %s left caller scope %v in the caller's metadata", key, scope)
					}
				}()
				var selected *Auth
				var errSelect error
				if entry == "by-kind" {
					selected, errSelect = manager.SelectAuthByKind(ctx, "codex", model, AuthKindOAuth, opts)
				} else {
					selected, errSelect = manager.SelectAuthExcluding(ctx, "codex", model, opts, nil)
				}
				if errSelect != nil || selected == nil {
					t.Fatalf("select for %s = %v, %v", key, selected, errSelect)
				}
				return selected.ID
			}
			first := selectFor("direct-key-a")
			if second := selectFor("direct-key-b"); second == first {
				t.Fatalf("key B was served by key A's bound credential %s; want its own binding", second)
			}
			if again := selectFor("direct-key-a"); again != first {
				t.Fatalf("key A credential = %s on its second selection, want its bound %s", again, first)
			}
		})
	}
}

// With rebind-on-models configured, selection reads a caller's exact-model binding
// before its Antigravity latest selection (explicitAffinityBinding), so the
// observer reports that binding too, not the latest selection made for another
// model. Without the setting the latest selection still wins.
func TestLookupAffinityRebindOnModelsPrefersExactBinding(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	const modelA, modelB = "gemini-3-flash", "claude-sonnet-4-6"
	headers := http.Header{"X-Session-Id": {"ag-rebind-exact"}}
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	if id == "" {
		t.Fatal("test request did not provide an explicit session")
	}
	scope := cliproxysession.CallerScope("ag-rebind-client-key")
	bind := func(model, authID string) string {
		key := sessionAffinityCacheKey("antigravity", id, model, scope)
		selector.cache.setSessionAliasesPreserveForeignOwners(authID, "antigravity", id, key, false, []string{key}, nil, scope)
		return key
	}
	exactKey := bind(modelA, "account-a")
	bind(modelB, "account-b")
	// Keep modelA's exact binding on account-a after the later selection of modelB.
	selector.cache.CompareAndDelete(exactKey, "account-b")
	selector.cache.Set(exactKey, "account-a")

	if got, status := selector.LookupAffinity("antigravity", modelA, id); got != "account-b" || status != "bound" {
		t.Fatalf("without rebind-on-models LookupAffinity() = (%q, %q), want the latest account-b", got, status)
	}
	selector.SetRebindOnModels([]string{modelA})
	if got, status := selector.LookupAffinity("antigravity", modelA, id); got != "account-a" || status != "bound" {
		t.Fatalf("rebind-on-models LookupAffinity() = (%q, %q), want the exact account-a", got, status)
	}
	auths := []*Auth{
		{ID: "account-a", Provider: "antigravity", Status: StatusActive},
		{ID: "account-b", Provider: "antigravity", Status: StatusActive},
	}
	opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope}}
	if picked, errPick := selector.Pick(context.Background(), "antigravity", modelA, opts, auths); errPick != nil || picked.ID != "account-a" {
		t.Fatalf("Pick() = %v, %v; want the account-a the observer reports", picked, errPick)
	}
}

// An Antigravity latest selection hides only the LCP binding of its own caller
// scope. When a caller uses another caller's bare LCP hash as its explicit session,
// a mixed lookup sees both bindings and reports "ambiguous".
func TestLookupAffinityAntigravityLatestHidesOnlyOwnCallersLCP(t *testing.T) {
	const model = "gpt-4o"
	for _, sameCaller := range []bool{true, false} {
		t.Run(fmt.Sprintf("same caller=%t", sameCaller), func(t *testing.T) {
			selector := NewSessionAffinitySelector(nil)
			t.Cleanup(selector.Stop)
			lcpScope := cliproxysession.CallerScope("lcp-owner-client-key")
			lcpOwner := &Auth{ID: "lcp-account", Provider: "openai"}
			lcpOwner.EnsureIndex()
			opts := cliproxyexecutor.Options{
				OriginalRequest: []byte(`{"messages":[{"role":"system","content":"lcp-scope-sys"},{"role":"user","content":"lcp-scope-user"}]}`),
				Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: lcpScope},
			}
			if picked, errPick := selector.Pick(context.Background(), "openai", model, opts, []*Auth{lcpOwner}); errPick != nil || picked.ID != lcpOwner.ID {
				t.Fatalf("LCP Pick() = %v, %v", picked, errPick)
			}
			lcpSessionID, _ := opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
			bareHash := strings.TrimPrefix(lcpSessionID, "lcp:v1:")
			if bareHash == "" {
				t.Fatal("the pick published no LCP session")
			}

			agScope := cliproxysession.CallerScope("ag-explicit-client-key")
			if sameCaller {
				agScope = lcpScope
			}
			id := cliproxysession.BoundSessionIdentity(bareHash)
			key := sessionAffinityCacheKey("antigravity", id, model, agScope)
			selector.cache.setSessionAliasesPreserveForeignOwners("ag-account", "antigravity", id, key, false, []string{key}, nil, agScope)

			got, status := selector.LookupAffinity("mixed", model, bareHash)
			if sameCaller && (got != "ag-account" || status != "bound") {
				t.Fatalf("LookupAffinity() = (%q, %q), want the caller's latest ag-account over its own LCP binding", got, status)
			}
			if !sameCaller && status != "ambiguous" {
				t.Fatalf("LookupAffinity() = (%q, %q), want ambiguous across the two callers", got, status)
			}
		})
	}
}

// With rebind-on-models configured, an exact binding the lookup's filter drops (a
// Claude credential's binding on a mixed route, for an Antigravity lookup) does not
// resolve its caller scope, so the caller's Antigravity latest selection, which Pick
// on Antigravity resolves to, is still reported.
func TestLookupAffinityRebindOnModelsSkipsFilteredExactBinding(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(selector.Stop)
	const model, otherModel = "claude-sonnet-4-6", "gemini-3-flash"
	headers := http.Header{"X-Session-Id": {"ag-filtered-exact"}}
	id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
	id = cliproxysession.BoundSessionIdentity(id)
	if id == "" {
		t.Fatal("test request did not provide an explicit session")
	}
	scope := cliproxysession.CallerScope("ag-filtered-exact-client-key")
	agKey := sessionAffinityCacheKey("antigravity", id, otherModel, scope)
	selector.cache.setSessionAliasesPreserveForeignOwners("ag-account", "antigravity", id, agKey, false, []string{agKey}, nil, scope)
	mixedKey := sessionAffinityCacheKey("mixed", id, model, scope)
	selector.cache.setSessionAliasesPreserveForeignOwners("claude-account", "claude", id, mixedKey, false, []string{mixedKey}, nil, scope)
	// Keep each binding on its own credential after the later selection.
	selector.cache.Set(agKey, "ag-account")
	selector.cache.Set(mixedKey, "claude-account")

	agOnly := func(authID string) bool { return authID == "ag-account" }
	for _, rebindOnModels := range []bool{false, true} {
		if rebindOnModels {
			selector.SetRebindOnModels([]string{model})
		}
		if got, status := selector.LookupAffinity("antigravity", model, id, agOnly); got != "ag-account" || status != "bound" {
			t.Fatalf("rebind-on-models=%t: LookupAffinity() = (%q, %q), want the latest ag-account", rebindOnModels, got, status)
		}
	}
	opts := cliproxyexecutor.Options{Headers: headers, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope}}
	ag := &Auth{ID: "ag-account", Provider: "antigravity", Status: StatusActive}
	if picked, errPick := selector.Pick(context.Background(), "antigravity", model, opts, []*Auth{ag}); errPick != nil || picked.ID != ag.ID {
		t.Fatalf("Pick() = %v, %v; want the ag-account the observer reports", picked, errPick)
	}
}

// A latest selection hides the LCP binding of its own caller scope also when
// rebind-on-models makes the scope resolve through its exact binding: with the
// exact binding and the latest selection on one credential, the setting does not
// turn "bound" into "ambiguous" over that scope's LCP binding.
func TestLookupAffinityRebindOnModelsKeepsLatestLCPHiding(t *testing.T) {
	const model = "gpt-4o"
	for _, rebindOnModels := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebind-on-models=%t", rebindOnModels), func(t *testing.T) {
			selector := NewSessionAffinitySelector(nil)
			t.Cleanup(selector.Stop)
			if rebindOnModels {
				selector.SetRebindOnModels([]string{model})
			}
			scope := cliproxysession.CallerScope("lcp-exact-client-key")
			lcpOwner := &Auth{ID: "lcp-account", Provider: "openai"}
			lcpOwner.EnsureIndex()
			opts := cliproxyexecutor.Options{
				OriginalRequest: []byte(`{"messages":[{"role":"system","content":"lcp-exact-sys"},{"role":"user","content":"lcp-exact-user"}]}`),
				Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: scope},
			}
			if picked, errPick := selector.Pick(context.Background(), "openai", model, opts, []*Auth{lcpOwner}); errPick != nil || picked.ID != lcpOwner.ID {
				t.Fatalf("LCP Pick() = %v, %v", picked, errPick)
			}
			lcpSessionID, _ := opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
			bareHash := strings.TrimPrefix(lcpSessionID, "lcp:v1:")
			if bareHash == "" {
				t.Fatal("the pick published no LCP session")
			}
			// The same caller's Antigravity selection on the mixed route is both its
			// exact binding and its latest selection.
			id := cliproxysession.BoundSessionIdentity(bareHash)
			key := sessionAffinityCacheKey("mixed", id, model, scope)
			selector.cache.setSessionAliasesPreserveForeignOwners("ag-account", "antigravity", id, key, false, []string{key}, nil, scope)

			if got, status := selector.LookupAffinity("mixed", model, bareHash); got != "ag-account" || status != "bound" {
				t.Fatalf("LookupAffinity() = (%q, %q), want ag-account over the caller's own LCP binding", got, status)
			}
		})
	}
}

// A bare session ID stands for every prefixed session it may name. Within one caller
// scope, the binding one of them resolves through hides only that session's other
// binding: an exact binding of one session and an Antigravity latest selection of
// another, on different credentials, keep a mixed bare lookup "ambiguous", as their
// fully qualified lookups resolve to different credentials.
func TestLookupAffinityBareSessionKeepsEachSessionsBinding(t *testing.T) {
	const model, otherModel = "claude-sonnet-4-6", "gemini-3-flash"
	const bare = "bare-two-sessions"
	headerID, pckID := "header:"+bare, "pck:"+bare
	for _, rebindOnModels := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebind-on-models=%t", rebindOnModels), func(t *testing.T) {
			selector := NewSessionAffinitySelector(&RoundRobinSelector{})
			t.Cleanup(selector.Stop)
			if rebindOnModels {
				selector.SetRebindOnModels([]string{model})
			}
			scope := cliproxysession.CallerScope("bare-two-sessions-client-key")
			exactKey := sessionAffinityCacheKey("mixed", headerID, model, scope)
			selector.cache.setSessionAliasesPreserveForeignOwners("claude-account", "claude", headerID, exactKey, false, []string{exactKey}, nil, scope)
			agKey := sessionAffinityCacheKey("antigravity", pckID, otherModel, scope)
			selector.cache.setSessionAliasesPreserveForeignOwners("ag-account", "antigravity", pckID, agKey, false, []string{agKey}, nil, scope)

			if got, status := selector.LookupAffinity("mixed", model, headerID); got != "claude-account" || status != "bound" {
				t.Fatalf("LookupAffinity(%s) = (%q, %q), want bound to claude-account", headerID, got, status)
			}
			if got, status := selector.LookupAffinity("mixed", model, pckID); got != "ag-account" || status != "bound" {
				t.Fatalf("LookupAffinity(%s) = (%q, %q), want bound to ag-account", pckID, got, status)
			}
			if got, status := selector.LookupAffinity("mixed", model, bare); status != "ambiguous" {
				t.Fatalf("LookupAffinity(%s) = (%q, %q), want ambiguous across the two sessions", bare, got, status)
			}
		})
	}
}
