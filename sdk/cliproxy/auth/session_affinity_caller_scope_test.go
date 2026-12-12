package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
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
