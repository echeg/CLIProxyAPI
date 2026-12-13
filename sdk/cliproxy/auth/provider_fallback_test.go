package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const apiFallbackModel = "api-fallback-model-5"

// apiFallbackFixture runs one provider with two subscriptions and one API key.
// Subscriptions return primaryErr; the API key returns apiErr. calls records the
// credential kind of every executor call.
type apiFallbackFixture struct {
	m          *Manager
	calls      []string
	ids        []string
	primaryErr error
	apiErr     error
	keyIndex   string
	keyID      string
	oauthIDs   []string
	executors  map[string]*claudeFallbackExecutor
}

func apiFallbackPolicy(index string) internalconfig.ProviderRoutingConfig {
	return internalconfig.ProviderRoutingConfig{APICredential: index, Fallback: internalconfig.ProviderFallbackConfig{Target: internalconfig.ProviderFallbackAPI}}
}

func apiFallbackConfig(provider, index string) *internalconfig.Config {
	cfg := &internalconfig.Config{}
	if provider == "claude" {
		cfg.Routing.Providers.Claude = apiFallbackPolicy(index)
	} else {
		cfg.Routing.Providers.Codex = apiFallbackPolicy(index)
	}
	return cfg
}

// newAPIFallbackFixture registers oauthCount subscriptions and one API key of
// provider; cfg nil means target api with the fixture key.
func newAPIFallbackFixture(t *testing.T, provider string, oauthCount int, cfg *internalconfig.Config) *apiFallbackFixture {
	t.Helper()
	f := &apiFallbackFixture{keyIndex: provider + "-key-idx", keyID: t.Name() + "-" + provider + "-key", executors: map[string]*claudeFallbackExecutor{}}
	f.m = NewManager(nil, nil, nil)
	f.m.SetSelector(NewPipelineSelector(f.m.SharedSelection))
	f.m.SetRetryConfig(0, 0, 0)
	if cfg == nil {
		cfg = apiFallbackConfig(provider, f.keyIndex)
	}
	f.m.SetConfig(cfg)
	for _, name := range []string{"claude", "codex"} {
		executor := &claudeFallbackExecutor{provider: name, run: func(a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			f.calls = append(f.calls, a.AuthKind())
			f.ids = append(f.ids, a.ID)
			if a.AuthKind() == AuthKindAPIKey {
				return cliproxyexecutor.Response{Payload: []byte("api")}, f.apiErr
			}
			return cliproxyexecutor.Response{Payload: []byte("primary")}, f.primaryErr
		}}
		f.executors[name] = executor
		f.m.RegisterExecutor(executor)
	}
	specs := []providerPolicyTestAuth{{f.keyID, provider, AuthKindAPIKey, f.keyIndex}}
	for i := 0; i < oauthCount; i++ {
		id := t.Name() + "-" + provider + "-oauth-" + string(rune('a'+i))
		f.oauthIDs = append(f.oauthIDs, id)
		specs = append(specs, providerPolicyTestAuth{id, provider, AuthKindOAuth, ""})
	}
	for _, spec := range specs {
		registry.GetGlobalRegistry().RegisterClient(spec.id, spec.provider, []*registry.ModelInfo{{ID: apiFallbackModel}})
		id := spec.id
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), providerPolicyAuth(spec)); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	return f
}

// runFallbackPath executes the request on one public path and drains a stream.
func runFallbackPath(ctx context.Context, m *Manager, path string, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
	switch path {
	case "execute":
		resp, err := m.Execute(ctx, providers, req, opts)
		return string(resp.Payload), err
	case "count":
		resp, err := m.ExecuteCount(ctx, providers, req, opts)
		return string(resp.Payload), err
	}
	opts.Stream = true
	result, err := m.ExecuteStream(ctx, providers, req, opts)
	if err != nil || result == nil {
		return "", err
	}
	var body string
	for chunk := range result.Chunks {
		body += string(chunk.Payload)
		if chunk.Err != nil {
			err = chunk.Err
		}
	}
	return body, err
}

func countKind(calls []string, kind string) int {
	n := 0
	for _, call := range calls {
		if call == kind {
			n++
		}
	}
	return n
}

func TestAPIFallbackTriggers(t *testing.T) {
	withQuotaCooldownEnabled(t)
	invalid := &Error{HTTPStatus: http.StatusBadRequest, Message: `{"error":{"type":"invalid_request_error","message":"invalid request"}}`}
	for _, provider := range []string{"claude", "codex"} {
		for _, path := range []string{"execute", "count", "stream"} {
			for _, tc := range []struct {
				name     string
				err      error
				fallback bool
			}{
				{"healthy", nil, false},
				{"401", &Error{HTTPStatus: http.StatusUnauthorized}, true},
				{"403", &Error{HTTPStatus: http.StatusForbidden}, true},
				{"408", &Error{HTTPStatus: http.StatusRequestTimeout}, true},
				{"429", &Error{HTTPStatus: http.StatusTooManyRequests}, true},
				{"500", &Error{HTTPStatus: http.StatusInternalServerError}, true},
				{"529", &Error{HTTPStatus: 529}, true},
				{"transport", io.ErrUnexpectedEOF, true},
				{"invalid request", invalid, false},
				{"canceled", context.Canceled, false},
			} {
				t.Run(provider+"/"+path+"/"+tc.name, func(t *testing.T) {
					f := newAPIFallbackFixture(t, provider, 2, nil)
					f.primaryErr = tc.err
					body, err := runFallbackPath(context.Background(), f.m, path, []string{provider}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
					if got := countKind(f.calls, AuthKindAPIKey); got != map[bool]int{false: 0, true: 1}[tc.fallback] {
						t.Fatalf("api key calls = %d in %v; err=%v", got, f.calls, err)
					}
					if tc.fallback {
						if err != nil || body != "api" || countKind(f.calls, AuthKindOAuth) != 2 || f.calls[len(f.calls)-1] != AuthKindAPIKey {
							t.Fatalf("calls=%v body=%q err=%v, want both subscriptions then the API key", f.calls, body, err)
						}
						return
					}
					if (err == nil) != (tc.err == nil) {
						t.Fatalf("err = %v, want primary outcome %v", err, tc.err)
					}
				})
			}
		}
	}
}

// With no subscription at all the primary leg fails with auth_not_found, which
// triggers the API leg.
func TestAPIFallbackWithoutSubscriptions(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, path := range []string{"execute", "count", "stream"} {
			t.Run(provider+"/"+path, func(t *testing.T) {
				f := newAPIFallbackFixture(t, provider, 0, nil)
				body, err := runFallbackPath(context.Background(), f.m, path, []string{provider}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
				if err != nil || body != "api" || !reflect.DeepEqual(f.calls, []string{AuthKindAPIKey}) {
					t.Fatalf("calls=%v body=%q err=%v", f.calls, body, err)
				}
			})
		}
	}
}

// A completed round with cooling subscriptions goes to the API key instead of
// waiting for the cooldown.
func TestAPIFallbackPrefersFallbackToCooldownWait(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, provider := range []string{"claude", "codex"} {
		for _, path := range []string{"execute", "count", "stream"} {
			t.Run(provider+"/"+path, func(t *testing.T) {
				f := newAPIFallbackFixture(t, provider, 2, nil)
				f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable}
				f.m.SetRetryConfig(3, time.Minute, 0)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				body, err := runFallbackPath(ctx, f.m, path, []string{provider}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
				if err != nil || body != "api" || !reflect.DeepEqual(f.calls, []string{AuthKindOAuth, AuthKindOAuth, AuthKindAPIKey}) {
					t.Fatalf("calls=%v body=%q err=%v", f.calls, body, err)
				}
			})
		}
	}
}

// Subscriptions that are already cooling down when the request arrives send it
// to the API key without an attempt on them.
func TestAPIFallbackServesWhileSubscriptionsCool(t *testing.T) {
	withQuotaCooldownEnabled(t)
	retry := time.Hour
	for _, provider := range []string{"claude", "codex"} {
		for _, path := range []string{"execute", "count", "stream"} {
			t.Run(provider+"/"+path, func(t *testing.T) {
				f := newAPIFallbackFixture(t, provider, 2, nil)
				for _, id := range f.oauthIDs {
					f.m.MarkResult(context.Background(), Result{AuthID: id, Provider: provider, Model: apiFallbackModel, Error: &Error{HTTPStatus: http.StatusTooManyRequests}, RetryAfter: &retry})
				}
				body, err := runFallbackPath(context.Background(), f.m, path, []string{provider}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
				if err != nil || body != "api" || !reflect.DeepEqual(f.calls, []string{AuthKindAPIKey}) {
					t.Fatalf("calls=%v body=%q err=%v", f.calls, body, err)
				}
			})
		}
	}
}

func TestAPIFallbackHonorsRequestScopedStop(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, provider := range []string{"claude", "codex"} {
		for _, path := range []string{"execute", "count", "stream"} {
			t.Run(provider+"/"+path, func(t *testing.T) {
				cfg := apiFallbackConfig(provider, provider+"-key-idx")
				cfg.OAuthRequestScopedErrors = map[string][]internalconfig.RequestScopedErrorRule{
					provider: {{Status: http.StatusTooManyRequests, Match: []string{"account_suspended"}, Action: RequestScopedActionStop}},
				}
				f := newAPIFallbackFixture(t, provider, 2, cfg)
				primaryErr := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "account_suspended"}
				f.primaryErr = primaryErr
				_, err := runFallbackPath(context.Background(), f.m, path, []string{provider}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
				if !reflect.DeepEqual(f.calls, []string{AuthKindOAuth}) {
					t.Fatalf("calls=%v, want only the stopped attempt; err=%v", f.calls, err)
				}
				if err != primaryErr {
					t.Fatalf("err = %T/%v, want the original error", err, err)
				}
			})
		}
	}
}

// The API leg runs without session affinity: it neither binds the session to the
// API key nor reads a binding, and the next request of the session selects a
// subscription again.
func TestAPIFallbackLeavesSessionBindingsAlone(t *testing.T) {
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour})
	t.Cleanup(selector.Stop)
	f.m.SetSelector(selector)
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{"api-fallback-session"}}}
	req := cliproxyexecutor.Request{Model: apiFallbackModel}

	f.primaryErr = io.ErrUnexpectedEOF
	if body, err := runFallbackPath(context.Background(), f.m, "execute", []string{"claude"}, req, opts); err != nil || body != "api" {
		t.Fatalf("fallback request: body=%q err=%v calls=%v", body, err, f.calls)
	}
	if authID, status := selector.LookupAffinity("claude", apiFallbackModel, "api-fallback-session"); authID == f.keyID {
		t.Fatalf("session bound to the API key (status %s)", status)
	}

	f.primaryErr = nil
	f.calls, f.ids = nil, nil
	if body, err := runFallbackPath(context.Background(), f.m, "execute", []string{"claude"}, req, opts); err != nil || body != "primary" {
		t.Fatalf("next request: body=%q err=%v calls=%v", body, err, f.calls)
	}
	if !reflect.DeepEqual(f.ids, []string{f.oauthIDs[0]}) {
		t.Fatalf("next request ran on %v, want the subscription", f.ids)
	}
	if authID, _ := selector.LookupAffinity("claude", apiFallbackModel, "api-fallback-session"); authID != f.oauthIDs[0] {
		t.Fatalf("session bound to %q, want the subscription", authID)
	}

	// The derived profile of the API leg has session affinity off.
	ctx := withRoutingProfile(context.Background(), f.m.resolveRoutingProfile(context.Background()).apiFallbackProfile("claude"))
	if profile := routingProfileFromContext(ctx); profile.sticky || profile.providers.Claude.Mode != internalconfig.ProviderModeAPI || profile.providers.Claude.Fallback.Target != internalconfig.ProviderFallbackOff {
		t.Fatalf("derived profile = %+v", profile)
	}
}

// Under rebind-on: never the API leg still ignores the session's binding to the
// subscription that failed in the primary leg: a failed API key returns its own
// error, not the bound-session retry error.
func TestAPIFallbackIgnoresSessionBindingUnderRebindNever(t *testing.T) {
	prevTransient := transientErrorCooldownSeconds.Load()
	transientErrorCooldownSeconds.Store(-1)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			f := newAPIFallbackFixture(t, "claude", 1, nil)
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnNever})
			t.Cleanup(selector.Stop)
			f.m.SetSelector(selector)
			opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{"api-fallback-never-session"}}}
			req := cliproxyexecutor.Request{Model: apiFallbackModel}

			if body, err := runFallbackPath(context.Background(), f.m, path, []string{"claude"}, req, opts); err != nil || body != "primary" {
				t.Fatalf("binding request: body=%q err=%v", body, err)
			}
			f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "subscription down"}
			f.apiErr = &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "api key down"}
			f.calls, f.ids = nil, nil
			_, err := runFallbackPath(context.Background(), f.m, path, []string{"claude"}, req, opts)
			var authErr *Error
			if !errors.As(err, &authErr) || authErr.Code == "session_auth_retry" || authErr.Message != "api key down" {
				t.Fatalf("err = %#v, want the API key's own error", err)
			}
			if countKind(f.calls, AuthKindAPIKey) != 1 {
				t.Fatalf("calls = %v, want one API key attempt", f.calls)
			}
		})
	}
}

// Under rebind-on: never a retry round of a bound session stays on the bound
// credential. The API leg reads no session binding (its profile has session
// affinity off), so a transient API key failure is retried on the key itself
// instead of being pinned to the subscription the session is bound to.
func TestAPIFallbackRetriesAPIKeyUnderRebindNever(t *testing.T) {
	prevTransient := transientErrorCooldownSeconds.Load()
	transientErrorCooldownSeconds.Store(-1)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			f := newAPIFallbackFixture(t, "claude", 1, nil)
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnNever})
			t.Cleanup(selector.Stop)
			f.m.SetSelector(selector)
			opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{"api-fallback-never-retry-session"}}}
			req := cliproxyexecutor.Request{Model: apiFallbackModel}

			if body, err := runFallbackPath(context.Background(), f.m, path, []string{"claude"}, req, opts); err != nil || body != "primary" {
				t.Fatalf("binding request: body=%q err=%v", body, err)
			}
			f.m.SetRetryConfig(2, 0, 0)
			f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "subscription down"}
			keyBlip := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "api key blip"}
			f.apiErr = keyBlip
			run := f.executors["claude"].run
			f.executors["claude"].run = func(a *Auth, r cliproxyexecutor.Request, o cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				resp, err := run(a, r, o)
				if a.AuthKind() == AuthKindAPIKey {
					// Only the first API key attempt fails.
					f.apiErr = nil
				}
				return resp, err
			}
			f.calls, f.ids = nil, nil
			body, err := runFallbackPath(context.Background(), f.m, path, []string{"claude"}, req, opts)
			if err != nil || body != "api" {
				t.Fatalf("body=%q err=%v, want the retried API key's response", body, err)
			}
			if countKind(f.calls, AuthKindAPIKey) != 2 {
				t.Fatalf("calls = %v, want two API key attempts", f.calls)
			}
		})
	}
}

// When the API key cannot be selected the client gets the primary error with
// its status and Retry-After.
func TestAPIFallbackKeepsPrimaryErrorWhenKeyUnavailable(t *testing.T) {
	withQuotaCooldownEnabled(t)
	retry := time.Hour
	for _, provider := range []string{"claude", "codex"} {
		for _, unavailable := range []string{"cooling", "disabled", "unknown"} {
			for _, primary := range []string{"upstream", "cooldown"} {
				for _, path := range []string{"execute", "count", "stream"} {
					t.Run(provider+"/"+unavailable+"/"+primary+"/"+path, func(t *testing.T) {
						var cfg *internalconfig.Config
						if unavailable == "unknown" {
							cfg = apiFallbackConfig(provider, "missing-idx")
						}
						f := newAPIFallbackFixture(t, provider, 2, cfg)
						switch unavailable {
						case "cooling":
							f.m.MarkResult(context.Background(), Result{AuthID: f.keyID, Provider: provider, Model: apiFallbackModel, Error: &Error{HTTPStatus: http.StatusTooManyRequests}, RetryAfter: &retry})
						case "disabled":
							key, _ := f.m.GetByID(f.keyID)
							key.Disabled = true
							key.Status = StatusDisabled
							if _, errUpdate := f.m.Update(WithSkipPersist(context.Background()), key); errUpdate != nil {
								t.Fatal(errUpdate)
							}
						}
						wantStatus := http.StatusServiceUnavailable
						if primary == "cooldown" {
							wantStatus = http.StatusTooManyRequests
							for _, id := range f.oauthIDs {
								f.m.MarkResult(context.Background(), Result{AuthID: id, Provider: provider, Model: apiFallbackModel, Error: &Error{HTTPStatus: http.StatusTooManyRequests}, RetryAfter: &retry})
							}
						} else {
							f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "primary down"}
						}
						_, err := runFallbackPath(context.Background(), f.m, path, []string{provider}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
						if countKind(f.calls, AuthKindAPIKey) != 0 {
							t.Fatalf("API key ran: %v", f.calls)
						}
						if statusCodeFromError(err) != wantStatus {
							t.Fatalf("err = %v (status %d), want the primary %d", err, statusCodeFromError(err), wantStatus)
						}
						if primary == "cooldown" && cooldownRetryAfterHeader(err) == "" {
							t.Fatalf("err = %v, want the primary Retry-After", err)
						}
					})
				}
			}
		}
	}
}

// A failed API leg returns its own error and runs nothing else; the Codex leg of
// a Claude -> Codex fallback never chains into the Codex API fallback.
func TestAPIFallbackDoesNotChain(t *testing.T) {
	withQuotaCooldownEnabled(t)
	t.Run("api leg fails", func(t *testing.T) {
		f := newAPIFallbackFixture(t, "claude", 2, nil)
		f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable}
		f.apiErr = &Error{HTTPStatus: http.StatusBadGateway, Message: "api down"}
		_, err := runFallbackPath(context.Background(), f.m, "execute", []string{"claude"}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
		if statusCodeFromError(err) != http.StatusBadGateway || !reflect.DeepEqual(f.calls, []string{AuthKindOAuth, AuthKindOAuth, AuthKindAPIKey}) {
			t.Fatalf("calls=%v err=%v", f.calls, err)
		}
	})
	t.Run("codex leg does not use the codex api fallback", func(t *testing.T) {
		cfg := &internalconfig.Config{}
		cfg.Routing.Providers.Claude.Fallback = internalconfig.ProviderFallbackConfig{Target: internalconfig.ProviderFallbackCodex, Mappings: []internalconfig.ClaudeFallbackMapping{{From: apiFallbackModel, To: apiFallbackModel}}}
		cfg.Routing.Providers.Codex = apiFallbackPolicy("codex-key-idx")
		f := newAPIFallbackFixture(t, "codex", 1, cfg)
		claudeID := t.Name() + "-claude-oauth"
		registry.GetGlobalRegistry().RegisterClient(claudeID, "claude", []*registry.ModelInfo{{ID: apiFallbackModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(claudeID) })
		if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), providerPolicyAuth(providerPolicyTestAuth{claudeID, "claude", AuthKindOAuth, ""})); errRegister != nil {
			t.Fatal(errRegister)
		}
		f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable}
		_, err := runFallbackPath(context.Background(), f.m, "execute", []string{"claude"}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
		if statusCodeFromError(err) != http.StatusServiceUnavailable || !reflect.DeepEqual(f.ids, []string{claudeID, f.oauthIDs[0]}) {
			t.Fatalf("ids=%v err=%v, want the Claude and Codex subscriptions only", f.ids, err)
		}
	})
}

// The API leg runs only before the response starts.
func TestAPIFallbackStreamingBoundary(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "bootstrap", true: "started"}[started], func(t *testing.T) {
			f := newAPIFallbackFixture(t, "codex", 1, nil)
			f.executors["codex"].stream = func(a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				f.calls = append(f.calls, a.AuthKind())
				if a.AuthKind() == AuthKindAPIKey {
					return fallbackTestStream(cliproxyexecutor.StreamChunk{Payload: []byte("api")}), nil
				}
				chunks := []cliproxyexecutor.StreamChunk{}
				if started {
					chunks = append(chunks, cliproxyexecutor.StreamChunk{Payload: []byte("data: partial\n\n")})
				}
				chunks = append(chunks, cliproxyexecutor.StreamChunk{Err: &Error{HTTPStatus: http.StatusServiceUnavailable}})
				return fallbackTestStream(chunks...), nil
			}
			body, err := runFallbackPath(context.Background(), f.m, "stream", []string{"codex"}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
			if started {
				if body != "data: partial\n\n" || err == nil || !reflect.DeepEqual(f.calls, []string{AuthKindOAuth}) {
					t.Fatalf("started stream: body=%q err=%v calls=%v", body, err, f.calls)
				}
				return
			}
			if body != "api" || err != nil || f.calls[len(f.calls)-1] != AuthKindAPIKey {
				t.Fatalf("bootstrap fallback: body=%q err=%v calls=%v", body, err, f.calls)
			}
		})
	}
}

// The API leg runs only on the provider that owns the fallback: another provider
// of the request that serves the same model stays out of the leg even when its
// subscription is still selectable.
func TestAPIFallbackLegRunsOnlyOnFallbackProvider(t *testing.T) {
	prevTransient := transientErrorCooldownSeconds.Load()
	transientErrorCooldownSeconds.Store(-1)
	t.Cleanup(func() { transientErrorCooldownSeconds.Store(prevTransient) })
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			f := newAPIFallbackFixture(t, "claude", 1, nil)
			codexID := t.Name() + "-codex-oauth"
			registry.GetGlobalRegistry().RegisterClient(codexID, "codex", []*registry.ModelInfo{{ID: apiFallbackModel}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(codexID) })
			if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), providerPolicyAuth(providerPolicyTestAuth{codexID, "codex", AuthKindOAuth, ""})); errRegister != nil {
				t.Fatal(errRegister)
			}
			// Both legs fail and nothing cools down, so a leg that still had the
			// Codex subscription in its pool would run it again.
			f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable}
			f.apiErr = &Error{HTTPStatus: http.StatusServiceUnavailable}
			_, err := runFallbackPath(context.Background(), f.m, path, []string{"claude", "codex"}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
			if statusCodeFromError(err) != http.StatusServiceUnavailable {
				t.Fatalf("err = %v, want the API leg's 503", err)
			}
			if countKind(f.calls, AuthKindOAuth) != 2 || countKind(f.calls, AuthKindAPIKey) != 1 || f.calls[len(f.calls)-1] != AuthKindAPIKey {
				t.Fatalf("calls = %v (ids %v), want both subscriptions once, then only the API key", f.calls, f.ids)
			}
		})
	}
}

// A request that Antigravity owns never falls back to the API leg, which would
// replay it on a credential that cannot serve it:
//   - a continuationToken, pinned to its issuing credential inside the primary leg;
//   - a keepalive, which selection refuses without a binding instead of running
//     it elsewhere;
//   - material that upstream's credential tracker, shared by both legs, binds to
//     the Antigravity credential the primary leg tried (an aicode
//     continuationToken, a thought signature).
//
// A token count pins no continuation and is no keepalive, so a keepalive count
// that no Antigravity credential served falls back like a plain request; once a
// count tried an Antigravity credential, the tracker holds it too. A plain
// request still falls back on every path.
func TestAPIFallbackSkipsAntigravityBoundRequests(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, tc := range []struct {
		name         string
		payload      string
		keepalive    bool
		wantFallback bool
	}{
		{name: "plain", payload: `{"contents":[]}`, wantFallback: true},
		{name: "continuation", payload: `{"continuationToken":"%s"}`},
		{name: "aicode continuation", payload: `{"request":{"aicode":{"continuationToken":"cont-private"}}}`},
		{name: "thought signature", payload: `{"contents":[{"role":"model","parts":[{"thoughtSignature":"private"}]}]}`},
		{name: "keepalive", payload: `{"labels":{"prompt_cache_keep_alive":"true"},"contents":[]}`, keepalive: true},
	} {
		for _, path := range []string{"execute", "count", "stream"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				f := newAPIFallbackFixture(t, "claude", 0, nil)
				agID := t.Name() + "-antigravity"
				agCalls := 0
				f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity", run: func(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					agCalls++
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "issuer down"}
				}})
				registry.GetGlobalRegistry().RegisterClient(agID, "antigravity", []*registry.ModelInfo{{ID: apiFallbackModel}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(agID) })
				if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: agID, Provider: "antigravity", Status: StatusActive}); errRegister != nil {
					t.Fatal(errRegister)
				}
				const caller = "antigravity-continuation-fallback-caller"
				opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: caller}}
				payload := tc.payload
				if strings.Contains(payload, "%s") {
					token := "cont-token-" + uuid.NewString()
					scope := cliproxysession.AntigravityContinuationCallerScope("", opts.Metadata)
					cliproxysession.RememberAntigravityContinuationAuth(scope, token, agID)
					payload = fmt.Sprintf(payload, token)
				}
				req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: []byte(payload)}
				_, err := runFallbackPath(context.Background(), f.m, path, []string{"antigravity", "claude"}, req, opts)
				// Selection refuses an unbound keepalive before any credential is tried.
				if (agCalls > 0) == tc.keepalive {
					t.Fatalf("Antigravity calls = %d, want tried %t (err %v)", agCalls, !tc.keepalive, err)
				}
				apiCalls := countKind(f.calls, AuthKindAPIKey)
				if tc.wantFallback || (tc.keepalive && path == "count") {
					if apiCalls != 1 || err != nil {
						t.Fatalf("API key calls = %d, err = %v; want the API fallback", apiCalls, err)
					}
					return
				}
				// The client gets the primary leg's own error: the issuer's 503, or the
				// selection error of a refused keepalive.
				if apiCalls != 0 || err == nil || (!tc.keepalive && statusCodeFromError(err) != http.StatusServiceUnavailable) {
					t.Fatalf("API key calls = %d, err = %v; want no fallback and the primary error", apiCalls, err)
				}
			})
		}
	}
}

// continuationOwnerExecutor resolves an opaque item reference to the credential
// that issued it, as the Copilot executor does for a Fusion continuation.
// It runs under a neutral provider name: withContinuationAuth asks every listed
// executor, and the Copilot provider adds selection rules of its own.
const continuationOwnerProvider = "continuation-owner"

type continuationOwnerExecutor struct {
	*claudeFallbackExecutor
	owner string
}

func (e *continuationOwnerExecutor) ContinuationAuth(_ context.Context, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (string, error) {
	if strings.Contains(string(req.Payload), "item_reference") {
		return e.owner, nil
	}
	return "", nil
}

// A continuation that execution pins to the credential owning its item
// references never falls back, although the pin is set inside the primary leg,
// after the fallback was resolved: the API leg cannot resolve those references.
// The same request without a reference still falls back.
func TestAPIFallbackSkipsContinuationPinnedInPrimaryLeg(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, path := range []string{"execute", "count", "stream"} {
		for _, reference := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/reference=%t", path, reference), func(t *testing.T) {
				f := newAPIFallbackFixture(t, "claude", 0, nil)
				ownerID := t.Name() + "-owner"
				ownerCalls := 0
				f.m.RegisterExecutor(&continuationOwnerExecutor{owner: ownerID, claudeFallbackExecutor: &claudeFallbackExecutor{provider: continuationOwnerProvider, run: func(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					ownerCalls++
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "owner down"}
				}}})
				registry.GetGlobalRegistry().RegisterClient(ownerID, continuationOwnerProvider, []*registry.ModelInfo{{ID: apiFallbackModel}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(ownerID) })
				if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: ownerID, Provider: continuationOwnerProvider, Status: StatusActive}); errRegister != nil {
					t.Fatal(errRegister)
				}
				payload := `{"input":[{"role":"user","content":"next"}]}`
				if reference {
					payload = `{"input":[{"type":"item_reference","id":"item-1"},{"role":"user","content":"next"}]}`
				}
				req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: []byte(payload)}
				_, err := runFallbackPath(context.Background(), f.m, path, []string{continuationOwnerProvider, "claude"}, req, cliproxyexecutor.Options{})
				if ownerCalls == 0 {
					t.Fatalf("the owning credential was never tried (err %v)", err)
				}
				apiCalls := countKind(f.calls, AuthKindAPIKey)
				if reference && (apiCalls != 0 || statusCodeFromError(err) != http.StatusServiceUnavailable) {
					t.Fatalf("pinned continuation: API key calls = %d, err = %v; want no fallback and the owner's 503", apiCalls, err)
				}
				if !reference && (apiCalls != 1 || err != nil) {
					t.Fatalf("no reference: API key calls = %d, err = %v; want the API fallback", apiCalls, err)
				}
			})
		}
	}
}

// A Claude -> Codex fallback in mode always skips the primary leg, so it first asks
// the listed providers who owns the request's continuation: a continuation with an
// owner runs on it, without the Codex leg, which cannot resolve its references. The
// same request without a reference still goes straight to Codex.
func TestAlwaysFallbackKeepsContinuationOnOwner(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, path := range []string{"execute", "count", "stream"} {
		for _, reference := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/reference=%t", path, reference), func(t *testing.T) {
				m, calls, _, _ := fallbackTestManager(t, "always", nil)
				ownerID := t.Name() + "-owner"
				m.RegisterExecutor(&continuationOwnerExecutor{owner: ownerID, claudeFallbackExecutor: &claudeFallbackExecutor{provider: continuationOwnerProvider, run: func(a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					*calls = append(*calls, a.Provider)
					return cliproxyexecutor.Response{Payload: []byte("owner")}, nil
				}}})
				registry.GetGlobalRegistry().RegisterClient(ownerID, continuationOwnerProvider, []*registry.ModelInfo{{ID: "claude-opus-5"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(ownerID) })
				if _, errRegister := m.Register(WithSkipPersist(context.Background()), &Auth{ID: ownerID, Provider: continuationOwnerProvider, Status: StatusActive}); errRegister != nil {
					t.Fatal(errRegister)
				}
				payload := `{"input":[{"role":"user","content":"next"}]}`
				if reference {
					payload = `{"input":[{"type":"item_reference","id":"item-1"},{"role":"user","content":"next"}]}`
				}
				req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload)}
				body, err := runFallbackPath(fallbackProfileContext("always", "gpt-6-astra"), m, path, []string{continuationOwnerProvider, "claude"}, req, cliproxyexecutor.Options{})
				want, wantBody := []string{"codex"}, "fallback"
				if reference {
					want, wantBody = []string{continuationOwnerProvider}, "owner"
				}
				if err != nil || body != wantBody || !reflect.DeepEqual(*calls, want) {
					t.Fatalf("body = %q, err = %v, calls = %v; want %q from %v", body, err, *calls, wantBody, want)
				}
			})
		}
	}
}

// onceOwnerExecutor resolves the continuation's owner on the first lookup only, as a
// reference that turns ambiguous right after does.
type onceOwnerExecutor struct {
	*claudeFallbackExecutor
	owner   string
	lookups int
}

func (e *onceOwnerExecutor) ContinuationAuth(context.Context, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error) {
	e.lookups++
	if e.lookups == 1 {
		return e.owner, nil
	}
	return "", nil
}

// Mode always decides on one owner lookup: a continuation it finds an owner for runs
// on that owner, also when a later lookup would no longer find one, instead of an
// ordinary Claude subscription, which neither routing decision allows.
func TestAlwaysFallbackPinsOwnerItResolved(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			m, calls, _, _ := fallbackTestManager(t, "always", nil)
			ownerID := t.Name() + "-owner"
			owner := &onceOwnerExecutor{owner: ownerID, claudeFallbackExecutor: &claudeFallbackExecutor{provider: continuationOwnerProvider, run: func(a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				*calls = append(*calls, a.Provider)
				return cliproxyexecutor.Response{Payload: []byte("owner")}, nil
			}}}
			m.RegisterExecutor(owner)
			registry.GetGlobalRegistry().RegisterClient(ownerID, continuationOwnerProvider, []*registry.ModelInfo{{ID: "claude-opus-5"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(ownerID) })
			if _, errRegister := m.Register(WithSkipPersist(context.Background()), &Auth{ID: ownerID, Provider: continuationOwnerProvider, Status: StatusActive}); errRegister != nil {
				t.Fatal(errRegister)
			}
			req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(`{"input":[{"type":"item_reference","id":"item-1"},{"role":"user","content":"next"}]}`)}
			body, err := runFallbackPath(fallbackProfileContext("always", "gpt-6-astra"), m, path, []string{continuationOwnerProvider, "claude"}, req, cliproxyexecutor.Options{})
			if err != nil || body != "owner" || !reflect.DeepEqual(*calls, []string{continuationOwnerProvider}) || owner.lookups != 1 {
				t.Fatalf("body = %q, err = %v, calls = %v, lookups = %d; want the owner after one lookup", body, err, *calls, owner.lookups)
			}
		})
	}
}

// A session with cross-account history on Antigravity stays on its credential:
// when that credential is unavailable, Pick refuses the mixed route before any
// credential is tried, and crossAccountPinned, which the provider fallback reads,
// reports the session held, so the fallback does not move it to another credential
// either. A rebind-on never refusal holds nothing, since the profile's fallback still
// serves that session.
func TestCrossAccountRefusalHoldsSession(t *testing.T) {
	for _, rebindOn := range []string{SessionAffinityRebindOnQuota, SessionAffinityRebindOnNever} {
		for _, mode := range []string{"explicit", "fallback-identifier"} {
			t.Run(rebindOn+"/"+mode, func(t *testing.T) {
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &FillFirstSelector{}, TTL: time.Hour, RebindOn: rebindOn})
				t.Cleanup(selector.Stop)
				first := &Auth{ID: "ag-a", Provider: "antigravity", Status: StatusActive}
				second := &Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive}
				claude := &Auth{ID: "claude-z", Provider: "claude", Status: StatusActive}
				turn := 0
				pick := func(ctx context.Context, auths ...*Auth) (*Auth, error) {
					t.Helper()
					turn++
					opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"cross-account-pin"}}, Metadata: map[string]any{}}
					if mode == "fallback-identifier" {
						opts = cliproxyexecutor.Options{OriginalRequest: []byte(fmt.Sprintf(`{"conversation":{"id":"conv-pin"},"prompt_cache_key":"bucket-%d"}`, turn)), Metadata: map[string]any{}}
					}
					picked, errPick := selector.Pick(ctx, "mixed", "model", opts, auths)
					if errPick == nil && picked != nil {
						selector.OnResult(Result{AuthID: picked.ID, Provider: picked.Provider, Model: "model", Success: true, Options: opts})
					}
					return picked, errPick
				}
				if picked, errPick := pick(context.Background(), first, second, claude); errPick != nil || picked.ID != first.ID {
					t.Fatalf("first Pick() = %v, %v; want %s", picked, errPick, first.ID)
				}
				// The bound credential drops out of the candidates; the other Antigravity
				// account stays, so the route is an Antigravity one.
				others := []*Auth{second, claude}
				if rebindOn == SessionAffinityRebindOnQuota {
					// The session moves to the second account, which gives it cross-account history.
					if picked, errPick := pick(context.Background(), second, claude); errPick != nil || picked.ID != second.ID {
						t.Fatalf("cross-account Pick() = %v, %v; want %s", picked, errPick, second.ID)
					}
					others = []*Auth{first, claude}
				}
				wantPinned := rebindOn == SessionAffinityRebindOnQuota
				held := func(auths ...*Auth) bool {
					t.Helper()
					opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"cross-account-pin"}}, Metadata: map[string]any{}}
					if mode == "fallback-identifier" {
						opts = cliproxyexecutor.Options{OriginalRequest: []byte(fmt.Sprintf(`{"conversation":{"id":"conv-pin"},"prompt_cache_key":"bucket-%d"}`, turn+1)), Metadata: map[string]any{}}
					}
					boundID, pinned := selector.crossAccountPinned(context.Background(), "mixed", "model", opts, auths)
					if pinned && boundID != second.ID {
						t.Fatalf("session held on %q, want the binding's %s", boundID, second.ID)
					}
					return pinned
				}
				if pinned := held(others...); pinned != wantPinned {
					t.Fatalf("session held before the refusal = %t, want %t", pinned, wantPinned)
				}
				if picked, errPick := pick(context.Background(), others...); errPick == nil {
					t.Fatalf("Pick() = %s, want the bound credential refused", picked.ID)
				}
				// A refusal leaves the binding as it was, so the session stays held, also
				// on a pool with nothing available, which fails before that refusal.
				var cooling []*Auth
				for _, auth := range []*Auth{first, second, claude} {
					clone := auth.Clone()
					coolReserveAuth(clone, time.Now().Add(time.Hour))
					cooling = append(cooling, clone)
				}
				if pinned := held(cooling...); pinned != wantPinned {
					t.Fatalf("session held on a cooling pool = %t, want %t", pinned, wantPinned)
				}
				if picked, errPick := pick(context.Background(), cooling...); errPick == nil {
					t.Fatalf("Pick() = %s on a cooling pool, want an error", picked.ID)
				}
			})
		}
	}
}

// A pool with nothing available fails before Pick reaches its refusal of a session
// with Antigravity cross-account history, so selection records the credential pin
// itself: the API fallback does not serve that session either, and the client gets
// the pool's cooldown. A session without that history still falls back, and so does
// a token count, which Pick serves without the session.
func TestAPIFallbackSkipsCrossAccountSessionOnCoolingPool(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, crossAccount := range []bool{true, false} {
		for _, path := range []string{"execute", "count", "stream"} {
			t.Run(fmt.Sprintf("%s/cross-account=%t", path, crossAccount), func(t *testing.T) {
				f := newAPIFallbackFixture(t, "claude", 1, nil)
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnQuota})
				t.Cleanup(selector.Stop)
				f.m.SetSelector(selector)
				f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity", run: func(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					t.Error("a cooling Antigravity credential was tried")
					return cliproxyexecutor.Response{}, nil
				}})
				agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
				for _, id := range agIDs {
					registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: apiFallbackModel}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
					if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errRegister != nil {
						t.Fatal(errRegister)
					}
				}
				// Every primary credential cools down; the API key stays available.
				f.m.mu.Lock()
				for _, id := range append(slices.Clone(agIDs), f.oauthIDs...) {
					coolReserveAuth(f.m.auths[id], time.Now().Add(time.Hour))
				}
				f.m.mu.Unlock()
				headers := http.Header{"X-Session-Id": {"cooling-cross-account"}}
				id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
				id = cliproxysession.BoundSessionIdentity(id)
				if id == "" {
					t.Fatal("test request did not provide an explicit session")
				}
				key := sessionAffinityCacheKey("mixed", id, apiFallbackModel, "")
				selector.cache.setSessionAliasesPreserveForeignOwners(agIDs[0], "antigravity", id, key, crossAccount, []string{key}, nil, "")

				req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: []byte(`{"contents":[]}`)}
				_, err := runFallbackPath(context.Background(), f.m, path, []string{"antigravity", "claude"}, req, cliproxyexecutor.Options{Headers: headers})
				apiCalls := countKind(f.calls, AuthKindAPIKey)
				if crossAccount && path != "count" {
					if apiCalls != 0 || statusCodeFromError(err) != http.StatusTooManyRequests {
						t.Fatalf("API key calls = %d, err = %v; want no fallback and the pool's cooldown", apiCalls, err)
					}
					return
				}
				if apiCalls != 1 || err != nil {
					t.Fatalf("API key calls = %d, err = %v; want the API fallback", apiCalls, err)
				}
			})
		}
	}
}

// A session already moved across Antigravity accounts is served on its binding while
// that credential is available. When the credential then fails and the round ends
// without another selection (max-retry-credentials 1), the binding still holds the
// session, so the API fallback does not serve it and the client gets the credential's
// own error. Without that history the failure releases the binding and the request
// falls back.
func TestAPIFallbackSkipsCrossAccountSessionAfterBoundFailure(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, crossAccount := range []bool{true, false} {
		for _, path := range []string{"execute", "stream"} {
			t.Run(fmt.Sprintf("%s/cross-account=%t", path, crossAccount), func(t *testing.T) {
				f := newAPIFallbackFixture(t, "claude", 1, nil)
				f.m.SetRetryConfig(0, 0, 1)
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnQuota})
				t.Cleanup(selector.Stop)
				f.m.SetSelector(selector)
				agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
				var agCalls []string
				f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity", run: func(a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					agCalls = append(agCalls, a.ID)
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "bound account down"}
				}})
				for _, id := range agIDs {
					registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: apiFallbackModel}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
					if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errRegister != nil {
						t.Fatal(errRegister)
					}
				}
				headers := http.Header{"X-Session-Id": {"bound-failure-cross-account"}}
				id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
				id = cliproxysession.BoundSessionIdentity(id)
				if id == "" {
					t.Fatal("test request did not provide an explicit session")
				}
				// The session is bound to the second account, available.
				key := sessionAffinityCacheKey("mixed", id, apiFallbackModel, "")
				selector.cache.setSessionAliasesPreserveForeignOwners(agIDs[1], "antigravity", id, key, crossAccount, []string{key}, nil, "")

				req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: []byte(`{"contents":[]}`)}
				_, err := runFallbackPath(context.Background(), f.m, path, []string{"antigravity", "claude"}, req, cliproxyexecutor.Options{Headers: headers})
				if !reflect.DeepEqual(agCalls, []string{agIDs[1]}) {
					t.Fatalf("Antigravity calls = %v, want only the bound %s", agCalls, agIDs[1])
				}
				apiCalls := countKind(f.calls, AuthKindAPIKey)
				if crossAccount {
					if apiCalls != 0 || statusCodeFromError(err) != http.StatusServiceUnavailable {
						t.Fatalf("API key calls = %d, err = %v; want no fallback and the bound credential's 503", apiCalls, err)
					}
					return
				}
				if apiCalls != 1 || err != nil {
					t.Fatalf("API key calls = %d, err = %v; want the API fallback", apiCalls, err)
				}
			})
		}
	}
}

// Pick reads a session's Antigravity binding only while an Antigravity credential is
// among its candidates. With every Antigravity account cooling, it serves the session on
// a Claude subscription, so when that attempt fails and the round ends
// (max-retry-credentials 1), the session's cross-account Antigravity history, made for
// another model, does not hold it: the API fallback serves it, as without that history.
// Once an Antigravity account is available again, the history holds the session.
func TestAPIFallbackServesCrossAccountSessionWhileAntigravityCools(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, path := range []string{"execute", "stream"} {
		t.Run(path, func(t *testing.T) {
			f := newAPIFallbackFixture(t, "claude", 2, nil)
			f.m.SetRetryConfig(0, 0, 1)
			f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "subscription down"}
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(f.m.SharedSelection), TTL: time.Hour, RebindOn: SessionAffinityRebindOnQuota})
			t.Cleanup(selector.Stop)
			f.m.SetSelector(selector)
			f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity", run: func(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				t.Error("a cooling Antigravity credential was tried")
				return cliproxyexecutor.Response{}, nil
			}})
			agIDs := []string{t.Name() + "-ag-a", t.Name() + "-ag-b"}
			for _, id := range agIDs {
				registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: apiFallbackModel}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, errRegister := f.m.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "antigravity", Status: StatusActive}); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			f.m.mu.Lock()
			for _, id := range agIDs {
				coolReserveAuth(f.m.auths[id], time.Now().Add(time.Hour))
			}
			f.m.mu.Unlock()
			headers := http.Header{"X-Session-Id": {"cooling-antigravity-cross-account"}}
			id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
			id = cliproxysession.BoundSessionIdentity(id)
			if id == "" {
				t.Fatal("test request did not provide an explicit session")
			}
			key := sessionAffinityCacheKey("antigravity", id, "cooling-antigravity-other-model", "")
			selector.cache.setSessionAliasesPreserveForeignOwners(agIDs[0], "antigravity", id, key, true, []string{key}, nil, "")

			req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: []byte(`{"contents":[]}`)}
			_, err := runFallbackPath(context.Background(), f.m, path, []string{"antigravity", "claude"}, req, cliproxyexecutor.Options{Headers: headers})
			if oauthCalls, apiCalls := countKind(f.calls, AuthKindOAuth), countKind(f.calls, AuthKindAPIKey); oauthCalls != 1 || apiCalls != 1 || err != nil {
				t.Fatalf("subscription calls = %d, API key calls = %d, err = %v; want one failed subscription, then the API fallback", oauthCalls, apiCalls, err)
			}
			f.m.mu.Lock()
			f.m.auths[agIDs[1]].Quota = QuotaState{}
			f.m.mu.Unlock()
			if !f.m.sessionCrossAccountPinned(context.Background(), []string{"antigravity", "claude"}, req, cliproxyexecutor.Options{Headers: headers}) {
				t.Fatal("an Antigravity account is available: want the session held")
			}
		})
	}
}

// The Codex leg of a Claude -> Codex fallback serves the request on another provider,
// which is no account switch of the session, although both legs share one credential
// tracker: its attempt carries no cross-account flag, and its success leaves the
// session's other bindings, such as an Antigravity binding of another model, without
// cross-account history.
func TestClaudeCodexFallbackLegIsNoCrossAccountFailover(t *testing.T) {
	for _, path := range []string{"execute", "stream"} {
		t.Run(path, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			m.SetRetryConfig(0, 0, 0)
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: NewPipelineSelector(m.SharedSelection), TTL: time.Hour})
			t.Cleanup(selector.Stop)
			m.SetSelector(selector)
			cfg := &internalconfig.Config{}
			cfg.Routing.Providers.Claude.Fallback = internalconfig.ProviderFallbackConfig{Target: internalconfig.ProviderFallbackCodex, Mappings: []internalconfig.ClaudeFallbackMapping{{From: apiFallbackModel, To: apiFallbackModel}}}
			m.SetConfig(cfg)
			var codexCrossAccount []bool
			m.RegisterExecutor(&claudeFallbackExecutor{provider: "claude", run: func(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "subscription down"}
			}})
			m.RegisterExecutor(&claudeFallbackExecutor{provider: "codex", run: func(_ *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				flag, _ := opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool)
				codexCrossAccount = append(codexCrossAccount, flag)
				return cliproxyexecutor.Response{Payload: []byte("codex")}, nil
			}})
			for _, spec := range []providerPolicyTestAuth{{t.Name() + "-claude", "claude", AuthKindOAuth, ""}, {t.Name() + "-codex", "codex", AuthKindOAuth, ""}} {
				registry.GetGlobalRegistry().RegisterClient(spec.id, spec.provider, []*registry.ModelInfo{{ID: apiFallbackModel}})
				id := spec.id
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, errRegister := m.Register(WithSkipPersist(context.Background()), providerPolicyAuth(spec)); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			headers := http.Header{"X-Session-Id": {"codex-fallback-leg-session"}}
			id, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
			id = cliproxysession.BoundSessionIdentity(id)
			if id == "" {
				t.Fatal("test request did not provide an explicit session")
			}
			agKey := sessionAffinityCacheKey("antigravity", id, "codex-fallback-leg-other-model", "")
			selector.cache.setSessionAliasesPreserveForeignOwners("ag-a", "antigravity", id, agKey, false, []string{agKey}, nil, "")

			body, err := runFallbackPath(context.Background(), m, path, []string{"claude"}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{Headers: headers})
			if err != nil || body != "codex" {
				t.Fatalf("request = %q, %v; want the Codex fallback", body, err)
			}
			if !reflect.DeepEqual(codexCrossAccount, []bool{false}) {
				t.Fatalf("Codex attempts cross-account = %v, want one attempt without the flag", codexCrossAccount)
			}
			if _, _, authID, crossAccount, ok := selector.cache.PeekWithBinding(agKey); !ok || authID != "ag-a" || crossAccount {
				t.Fatalf("Antigravity binding = (%q, cross-account %t, ok %t), want ag-a without cross-account history", authID, crossAccount, ok)
			}
		})
	}
}

// A token count pins no Antigravity continuation, so a count that carries a
// continuationToken still falls back when no Antigravity credential was tried.
func TestAPIFallbackCountKeepsFallbackWithAntigravityToken(t *testing.T) {
	withQuotaCooldownEnabled(t)
	f := newAPIFallbackFixture(t, "claude", 1, nil)
	f.primaryErr = &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "subscription down"}
	f.m.RegisterExecutor(&claudeFallbackExecutor{provider: "antigravity", run: func(*Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		t.Error("no Antigravity credential is registered")
		return cliproxyexecutor.Response{}, nil
	}})
	req := cliproxyexecutor.Request{Model: apiFallbackModel, Payload: []byte(`{"continuationToken":"cont-token-count"}`)}
	body, err := runFallbackPath(context.Background(), f.m, "count", []string{"antigravity", "claude"}, req, cliproxyexecutor.Options{})
	if err != nil || body != "api" || countKind(f.calls, AuthKindAPIKey) != 1 || countKind(f.calls, AuthKindOAuth) != 1 {
		t.Fatalf("count = %q, %v, calls %v; want the subscription, then the API fallback", body, err, f.calls)
	}
}

// Fallback mode always applies only to target codex: target api always runs
// the primary leg first.
func TestAPIFallbackIgnoresAlwaysMode(t *testing.T) {
	cfg := &internalconfig.Config{}
	cfg.Routing.Providers.Claude = apiFallbackPolicy("claude-key-idx")
	cfg.Routing.Providers.Claude.Fallback.Mode = "always"
	f := newAPIFallbackFixture(t, "claude", 1, cfg)
	body, err := runFallbackPath(context.Background(), f.m, "execute", []string{"claude"}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{})
	if err != nil || body != "primary" || !reflect.DeepEqual(f.calls, []string{AuthKindOAuth}) {
		t.Fatalf("calls=%v body=%q err=%v", f.calls, body, err)
	}
}

func TestProviderFallbackForResolution(t *testing.T) {
	codexTarget := internalconfig.ProviderFallbackConfig{Target: internalconfig.ProviderFallbackCodex, Mappings: []internalconfig.ClaudeFallbackMapping{{From: "claude-opus-*", To: "gpt-6-sol"}}}
	profileCtx := func(claude, codex internalconfig.ProviderRoutingConfig) context.Context {
		return withRoutingProfile(context.Background(), &routingProfile{providerPolicy: true, providers: internalconfig.RoutingProfile{Providers: internalconfig.ProvidersRoutingConfig{Claude: claude, Codex: codex}}.EffectiveProviders()})
	}
	apiClaude := apiFallbackPolicy("claude-idx")
	apiCodex := apiFallbackPolicy("codex-idx")
	m := NewManager(nil, nil, nil)
	req := cliproxyexecutor.Request{Model: "claude-opus-5"}
	for _, tc := range []struct {
		name                   string
		ctx                    context.Context
		providers              []string
		opts                   cliproxyexecutor.Options
		wantProvider, wantType string
	}{
		{name: "claude api", ctx: profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), providers: []string{"claude"}, wantProvider: "claude", wantType: "api"},
		{name: "codex api", ctx: profileCtx(internalconfig.ProviderRoutingConfig{}, apiCodex), providers: []string{"codex"}, wantProvider: "codex", wantType: "api"},
		{name: "claude first", ctx: profileCtx(apiClaude, apiCodex), providers: []string{"codex", "claude"}, wantProvider: "claude", wantType: "api"},
		{name: "codex when claude has none", ctx: profileCtx(internalconfig.ProviderRoutingConfig{}, apiCodex), providers: []string{"claude", "codex"}, wantProvider: "codex", wantType: "api"},
		{name: "claude codex target", ctx: profileCtx(internalconfig.ProviderRoutingConfig{Fallback: codexTarget}, apiCodex), providers: []string{"claude", "codex"}, wantProvider: "claude", wantType: "codex"},
		{name: "provider not requested", ctx: profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), providers: []string{"codex"}},
		{name: "other provider", ctx: profileCtx(apiClaude, apiCodex), providers: []string{"gemini"}},
		{name: "api mode", ctx: profileCtx(internalconfig.ProviderRoutingConfig{Mode: internalconfig.ProviderModeAPI, APICredential: "claude-idx", Fallback: internalconfig.ProviderFallbackConfig{Target: internalconfig.ProviderFallbackAPI}}, internalconfig.ProviderRoutingConfig{}), providers: []string{"claude"}},
		{name: "required kind", ctx: withRequiredAuthKind(profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), AuthKindOAuth), providers: []string{"claude"}},
		{name: "credential policy", ctx: withCredentialPolicy(profileCtx(internalconfig.ProviderRoutingConfig{}, apiCodex), "api-key"), providers: []string{"codex"}},
		{name: "pinned", ctx: profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), providers: []string{"claude"}, opts: cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "pinned"}}},
		{name: "antigravity continuation", ctx: profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), providers: []string{"antigravity", "claude"}, opts: cliproxyexecutor.Options{OriginalRequest: []byte(`{"continuationToken":"tok"}`)}},
		{name: "continuation token without antigravity", ctx: profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), providers: []string{"claude"}, opts: cliproxyexecutor.Options{OriginalRequest: []byte(`{"continuationToken":"tok"}`)}, wantProvider: "claude", wantType: "api"},
		{name: "count with continuation token", ctx: context.WithValue(profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), countRequestContextKey{}, true), providers: []string{"antigravity", "claude"}, opts: cliproxyexecutor.Options{OriginalRequest: []byte(`{"continuationToken":"tok"}`)}, wantProvider: "claude", wantType: "api"},
		{name: "antigravity keepalive", ctx: profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), providers: []string{"antigravity", "claude"}, opts: cliproxyexecutor.Options{OriginalRequest: []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"}}}`)}},
		{name: "count with keepalive", ctx: context.WithValue(profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), countRequestContextKey{}, true), providers: []string{"antigravity", "claude"}, opts: cliproxyexecutor.Options{OriginalRequest: []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"}}}`)}, wantProvider: "claude", wantType: "api"},
		{name: "continuation pinned in primary leg", ctx: func() context.Context {
			ctx := withCredentialPinRecord(profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}))
			recordCredentialPin(ctx)
			return ctx
		}(), providers: []string{"claude"}},
		{name: "fallback leg", ctx: withRoutingFallbackLeg(profileCtx(apiClaude, internalconfig.ProviderRoutingConfig{}), "api"), providers: []string{"claude"}},
		{name: "no profile", ctx: context.Background(), providers: []string{"claude"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := m.providerFallbackFor(tc.ctx, tc.providers, req, tc.opts)
			if got.provider != tc.wantProvider || got.target != tc.wantType {
				t.Fatalf("fallback = %+v, want %s/%s", got, tc.wantProvider, tc.wantType)
			}
			if got.target == internalconfig.ProviderFallbackAPI && (got.model != req.Model || got.mode != "auto") {
				t.Fatalf("api fallback = %+v, want the same model in auto mode", got)
			}
		})
	}
}

// The API leg logs its selection under the fallback stage with the api stage and
// target, and the fallback message names the target without the raw key.
func TestAPIFallbackLogging(t *testing.T) {
	hook := newStandardLogHook(t)
	const key = "sk-api-fallback-logging"
	cfg := &internalconfig.Config{SDKConfig: internalconfig.SDKConfig{APIKeys: []string{key}}}
	cfg.Routing.KeyProfiles = map[string]*internalconfig.RoutingProfile{key: {Providers: internalconfig.ProvidersRoutingConfig{Claude: apiFallbackPolicy("claude-key-idx")}}}
	f := newAPIFallbackFixture(t, "claude", 1, cfg)
	f.primaryErr = &Error{HTTPStatus: http.StatusTooManyRequests}
	if body, err := runFallbackPath(ginContextWithKey(key), f.m, "execute", []string{"claude"}, cliproxyexecutor.Request{Model: apiFallbackModel}, cliproxyexecutor.Options{}); err != nil || body != "api" {
		t.Fatalf("body=%q err=%v calls=%v", body, err, f.calls)
	}
	var apiSelection, message bool
	for _, entry := range hook.AllEntries() {
		if line, _ := entry.String(); strings.Contains(line, key) || strings.Contains(line, "secret-") {
			t.Fatalf("log line leaked a secret: %s", line)
		}
		switch {
		case entry.Message == "Routing profile selection" && entry.Data["auth_index"] == f.keyIndex:
			apiSelection = entry.Data["routing_stage"] == routingStageFallback && entry.Data["fallback_stage"] == routingStageAPI && entry.Data["fallback_target"] == "api"
		case strings.Contains(entry.Message, "API key fallback"):
			message = entry.Data["fallback_target"] == "api" && entry.Data["provider"] == "claude" && entry.Data["primary_status"] == http.StatusTooManyRequests
		}
	}
	if !apiSelection || !message {
		t.Fatalf("api selection logged=%t, fallback message logged=%t; entries=%v", apiSelection, message, hook.AllEntries())
	}
}

const (
	disabledKeyMessage    = "claude is disabled by the routing profile of this API key"
	disabledSharedMessage = "claude is disabled by the routing profile"
	disabledRefusalLog    = "Refusing request: provider disabled by routing profile"
)

var (
	disabledClaudeOAuth = providerPolicyTestAuth{"pd-claude-oauth", "claude", AuthKindOAuth, "claude-oauth"}
	disabledCodexOAuth  = providerPolicyTestAuth{"pd-codex-oauth", "codex", AuthKindOAuth, "codex-oauth"}
	disabledGeminiKey   = providerPolicyTestAuth{"pd-gemini-key", "gemini", AuthKindAPIKey, "gemini-key"}
)

// disabledProviderConfig builds a config whose shared profile and key A profile
// (when keyProfile is non-nil) carry the given providers blocks.
func disabledProviderConfig(shared internalconfig.ProvidersRoutingConfig, keyProfile *internalconfig.ProvidersRoutingConfig) *internalconfig.Config {
	cfg := &internalconfig.Config{SDKConfig: internalconfig.SDKConfig{APIKeys: []string{routingTestKeyA, routingTestKeyB}}}
	cfg.Routing.Providers = shared
	if keyProfile != nil {
		cfg.Routing.KeyProfiles = map[string]*internalconfig.RoutingProfile{routingTestKeyA: {Providers: *keyProfile}}
	}
	return cfg
}

func disabledProviders(claude, codex bool) internalconfig.ProvidersRoutingConfig {
	return internalconfig.ProvidersRoutingConfig{Claude: internalconfig.ProviderRoutingConfig{Disabled: claude}, Codex: internalconfig.ProviderRoutingConfig{Disabled: codex}}
}

// assertProviderDisabledError checks the 403 request-scoped refusal and its exact
// client-facing message.
func assertProviderDisabledError(t *testing.T, err error, message string) {
	t.Helper()
	var disabledErr *providerDisabledError
	if !errors.As(err, &disabledErr) {
		t.Fatalf("err = %v (%T), want a provider disabled refusal", err, err)
	}
	if got := err.Error(); got != message {
		t.Fatalf("err.Error() = %q, want %q", got, message)
	}
	if status := statusCodeFromError(err); status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", status)
	}
	if !isRequestScopedError(err) {
		t.Fatal("refusal is not request-scoped")
	}
	if !IsProviderDisabledError(fmt.Errorf("wrapped: %w", err)) {
		t.Fatal("IsProviderDisabledError misses the wrapped refusal")
	}
}

func TestIsProviderDisabledErrorRejectsOtherErrors(t *testing.T) {
	for _, err := range []error{nil, errors.New("forbidden"), &Error{HTTPStatus: http.StatusForbidden}, NewRequestScopedError("refused", http.StatusForbidden)} {
		if IsProviderDisabledError(err) {
			t.Fatalf("IsProviderDisabledError(%v) = true", err)
		}
	}
}

// assertNoAuthFailures checks that no registered auth recorded a failure.
func assertNoAuthFailures(t *testing.T, m *Manager) {
	t.Helper()
	for _, auth := range m.List() {
		if auth.Unavailable || auth.LastError != nil || !auth.NextRetryAfter.IsZero() || len(auth.ModelStates) != 0 {
			t.Fatalf("auth %s recorded a failure: unavailable=%t lastError=%v states=%d", auth.ID, auth.Unavailable, auth.LastError, len(auth.ModelStates))
		}
	}
}

func disabledRefusalEntries(hook interface{ AllEntries() []*log.Entry }) []*log.Entry {
	var entries []*log.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Message == disabledRefusalLog {
			entries = append(entries, entry)
		}
	}
	return entries
}

func TestDisabledProviderRefusesEveryExecutePath(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledCodexOAuth)
			hook := newStandardLogHook(t)
			_, err := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, []string{"claude"}, cliproxyexecutor.Request{Model: providerPolicyTestModel}, cliproxyexecutor.Options{})
			assertProviderDisabledError(t, err, disabledKeyMessage)
			if len(*calls) != 0 {
				t.Fatalf("executor calls = %v, want none", *calls)
			}
			assertNoAuthFailures(t, m)
			entries := disabledRefusalEntries(hook)
			if len(entries) != 1 {
				t.Fatalf("refusal log entries = %d, want 1", len(entries))
			}
			entry := entries[0]
			if entry.Level != log.InfoLevel || entry.Data["provider"] != "claude" || entry.Data["profile"] != internalconfig.KeyHashPrefix(routingTestKeyA) {
				t.Fatalf("refusal log = level %s fields %v", entry.Level, entry.Data)
			}
			line, errLine := entry.String()
			if errLine != nil {
				t.Fatal(errLine)
			}
			if strings.Contains(line, routingTestKeyA) {
				t.Fatalf("refusal log leaked the raw key: %s", line)
			}

			// The enabled provider of the same key still runs.
			if _, errCodex := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, []string{"codex"}, cliproxyexecutor.Request{Model: providerPolicyTestModel}, cliproxyexecutor.Options{}); errCodex != nil {
				t.Fatalf("codex request: %v", errCodex)
			}
			if !reflect.DeepEqual(*calls, []string{disabledCodexOAuth.id}) {
				t.Fatalf("calls = %v, want only codex", *calls)
			}
		})
	}
}

func TestDisabledProviderSharedProfile(t *testing.T) {
	keyProfile := internalconfig.ProvidersRoutingConfig{}
	cfg := disabledProviderConfig(disabledProviders(true, false), &keyProfile)
	m, calls := providerPolicyTestManager(t, cfg, disabledClaudeOAuth, disabledCodexOAuth)
	hook := newStandardLogHook(t)
	req := cliproxyexecutor.Request{Model: providerPolicyTestModel}

	// Key B has no own profile, so the shared disable applies.
	for _, ctx := range []context.Context{ginContextWithKey(routingTestKeyB), ginContextWithKey(""), context.Background()} {
		_, err := m.Execute(ctx, []string{"claude"}, req, cliproxyexecutor.Options{})
		assertProviderDisabledError(t, err, disabledSharedMessage)
	}
	entries := disabledRefusalEntries(hook)
	if len(entries) != 3 {
		t.Fatalf("refusal log entries = %d, want 3", len(entries))
	}
	for _, entry := range entries {
		if entry.Data["provider"] != "claude" || entry.Data["profile"] != "shared" {
			t.Fatalf("refusal log fields = %v, want profile=shared", entry.Data)
		}
		line, errLine := entry.String()
		if errLine != nil {
			t.Fatal(errLine)
		}
		if strings.Contains(line, routingTestKeyB) || strings.Contains(line, internalconfig.KeyHashPrefix(routingTestKeyB)) {
			t.Fatalf("shared refusal log names the key: %s", line)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("executor calls = %v, want none", *calls)
	}

	// Key A has its own profile without a disable; it replaces the shared one.
	if _, err := m.Execute(ginContextWithKey(routingTestKeyA), []string{"claude"}, req, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("key A claude request: %v", err)
	}
	if !reflect.DeepEqual(*calls, []string{disabledClaudeOAuth.id}) {
		t.Fatalf("calls = %v, want claude", *calls)
	}
}

func TestDisabledProviderFiltersRequestProviders(t *testing.T) {
	req := cliproxyexecutor.Request{Model: providerPolicyTestModel}
	for _, tc := range []struct {
		name      string
		claude    bool
		codex     bool
		providers []string
		want      string
		message   string
	}{
		{"claude disabled runs codex", true, false, []string{"claude", "codex"}, disabledCodexOAuth.id, ""},
		{"codex disabled runs claude", false, true, []string{"codex", "claude"}, disabledClaudeOAuth.id, ""},
		{"claude disabled after codex runs codex", true, false, []string{"codex", "claude"}, disabledCodexOAuth.id, ""},
		{"codex disabled after claude runs claude", false, true, []string{"claude", "codex"}, disabledClaudeOAuth.id, ""},
		{"mixed case names are compared normalized", true, false, []string{" Claude ", "codex"}, disabledCodexOAuth.id, ""},
		{"both disabled names the first", true, true, []string{"claude", "codex"}, "", disabledKeyMessage},
		{"both disabled names codex first", true, true, []string{"codex", "claude"}, "", "codex is disabled by the routing profile of this API key"},
		{"other provider untouched", true, true, []string{"gemini"}, disabledGeminiKey.id, ""},
		{"other provider kept beside a disabled one", true, false, []string{"claude", "gemini"}, disabledGeminiKey.id, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyProfile := disabledProviders(tc.claude, tc.codex)
			m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledCodexOAuth, disabledGeminiKey)
			for i := 0; i < 3; i++ {
				_, err := m.Execute(ginContextWithKey(routingTestKeyA), tc.providers, req, cliproxyexecutor.Options{})
				if tc.message != "" {
					assertProviderDisabledError(t, err, tc.message)
					continue
				}
				if err != nil {
					t.Fatalf("Execute #%d: %v", i, err)
				}
			}
			if tc.message != "" {
				if len(*calls) != 0 {
					t.Fatalf("executor calls = %v, want none", *calls)
				}
				return
			}
			if len(*calls) != 3 {
				t.Fatalf("calls = %v, want three", *calls)
			}
			for _, id := range *calls {
				if id != tc.want {
					t.Fatalf("calls = %v, want only %s", *calls, tc.want)
				}
			}
		})
	}
}

// The selection filter also rejects auths of a disabled provider, so the request
// tests above cannot tell what the entry gate passes on; check it directly.
func TestFilterDisabledProvidersKeepsOrderAndInput(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	m := NewManager(nil, nil, nil)
	m.SetConfig(disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile))
	ctx := m.ensureRoutingProfile(ginContextWithKey(routingTestKeyA))
	for _, tc := range []struct {
		in, want []string
	}{
		{nil, nil},
		{[]string{"codex", "gemini"}, []string{"codex", "gemini"}},
		{[]string{"codex", "claude"}, []string{"codex"}},
		{[]string{"gemini", "claude", "codex"}, []string{"gemini", "codex"}},
		{[]string{"claude", "gemini", " Claude ", "codex"}, []string{"gemini", "codex"}},
	} {
		in := slices.Clone(tc.in)
		got, err := m.filterDisabledProviders(ctx, in, cliproxyexecutor.Request{}, cliproxyexecutor.Options{})
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("filterDisabledProviders(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
		if !reflect.DeepEqual(in, tc.in) {
			t.Fatalf("filterDisabledProviders modified the caller slice: %q, want %q", in, tc.in)
		}
	}
}

func TestDisabledProviderRefusesPinnedRequest(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	pin := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: disabledClaudeOAuth.id}}
	for _, providers := range [][]string{{"claude"}, {"claude", "codex"}, {"codex"}} {
		for _, path := range []string{"execute", "count", "stream"} {
			t.Run(strings.Join(providers, ",")+"/"+path, func(t *testing.T) {
				m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledCodexOAuth)
				_, err := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, providers, cliproxyexecutor.Request{Model: providerPolicyTestModel}, pin)
				assertProviderDisabledError(t, err, disabledKeyMessage)
				if len(*calls) != 0 {
					t.Fatalf("executor calls = %v, want none", *calls)
				}
				assertNoAuthFailures(t, m)
			})
		}
	}

	// A pin to an auth of the enabled provider is served.
	m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledCodexOAuth)
	codexPin := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: disabledCodexOAuth.id}}
	if _, err := m.Execute(ginContextWithKey(routingTestKeyA), []string{"claude", "codex"}, cliproxyexecutor.Request{Model: providerPolicyTestModel}, codexPin); err != nil {
		t.Fatalf("pinned codex request: %v", err)
	}
	if !reflect.DeepEqual(*calls, []string{disabledCodexOAuth.id}) {
		t.Fatalf("calls = %v, want the pinned codex auth", *calls)
	}
}

func TestDisabledProviderNotEnforcedWithoutProviderPolicy(t *testing.T) {
	keyProfile := disabledProviders(true, true)
	cfg := disabledProviderConfig(disabledProviders(true, true), &keyProfile)

	t.Run("plugin scheduler", func(t *testing.T) {
		m, calls := providerPolicyTestManager(t, cfg, disabledClaudeOAuth, disabledCodexOAuth)
		m.SetPluginScheduler(&fakePluginScheduler{})
		for _, ctx := range []context.Context{ginContextWithKey(routingTestKeyA), ginContextWithKey(routingTestKeyB)} {
			if _, err := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: providerPolicyTestModel}, cliproxyexecutor.Options{}); err != nil {
				t.Fatalf("Execute under a plugin scheduler: %v", err)
			}
		}
		if len(*calls) != 2 {
			t.Fatalf("calls = %v, want two claude calls", *calls)
		}
	})

	t.Run("home", func(t *testing.T) {
		homeCfg := *cfg
		homeCfg.Home.Enabled = true
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.SetConfig(&homeCfg)
		ctx := m.ensureRoutingProfile(ginContextWithKey(routingTestKeyA))
		providers, err := m.filterDisabledProviders(ctx, []string{"claude", "codex"}, cliproxyexecutor.Request{}, cliproxyexecutor.Options{})
		if err != nil || !reflect.DeepEqual(providers, []string{"claude", "codex"}) {
			t.Fatalf("Home filter = %v, %v; want both providers kept", providers, err)
		}
		for _, provider := range []string{"claude", "codex"} {
			if _, errSelect := m.refuseDisabledSelection(ginContextWithKey(routingTestKeyA), provider, cliproxyexecutor.Options{}); errSelect != nil {
				t.Fatalf("Home direct selection of %s refused: %v", provider, errSelect)
			}
		}
	})
}

// directSelections runs every public direct-selection method for provider, as
// Codex search (credential policy) and live/realtime (by kind) use them.
func directSelections(m *Manager, provider string) map[string]func(context.Context) (*Auth, error) {
	return map[string]func(context.Context) (*Auth, error){
		"SelectAuthExcluding": func(ctx context.Context) (*Auth, error) {
			return m.SelectAuthExcluding(ctx, provider, providerPolicyTestModel, cliproxyexecutor.Options{}, nil)
		},
		"SelectAuthByKind": func(ctx context.Context) (*Auth, error) {
			return m.SelectAuthByKind(ctx, provider, providerPolicyTestModel, AuthKindOAuth, cliproxyexecutor.Options{})
		},
		"SelectAuthWithCredentialPolicy": func(ctx context.Context) (*Auth, error) {
			return m.SelectAuthWithCredentialPolicy(ctx, provider, providerPolicyTestModel, CredentialPolicyCodexAlphaSearchV1, cliproxyexecutor.Options{})
		},
	}
}

func TestDisabledProviderRefusesDirectSelection(t *testing.T) {
	const codexKeyMessage = "codex is disabled by the routing profile of this API key"
	const codexSharedMessage = "codex is disabled by the routing profile"
	for _, tc := range []struct {
		name    string
		shared  internalconfig.ProvidersRoutingConfig
		key     internalconfig.ProvidersRoutingConfig
		ctx     context.Context
		message string
		profile string
	}{
		{"key profile", internalconfig.ProvidersRoutingConfig{}, disabledProviders(false, true), ginContextWithKey(routingTestKeyA), codexKeyMessage, internalconfig.KeyHashPrefix(routingTestKeyA)},
		{"shared profile", disabledProviders(false, true), internalconfig.ProvidersRoutingConfig{}, ginContextWithKey(routingTestKeyB), codexSharedMessage, "shared"},
		{"shared profile without a key", disabledProviders(false, true), internalconfig.ProvidersRoutingConfig{}, context.Background(), codexSharedMessage, "shared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			m, _ := providerPolicyTestManager(t, disabledProviderConfig(tc.shared, &key), disabledClaudeOAuth, disabledCodexOAuth)
			for name, selectAuth := range directSelections(m, "codex") {
				hook := newStandardLogHook(t)
				selected, err := selectAuth(tc.ctx)
				if selected != nil {
					t.Fatalf("%s selected %s, want a refusal", name, selected.ID)
				}
				assertProviderDisabledError(t, err, tc.message)
				entries := disabledRefusalEntries(hook)
				if len(entries) != 1 || entries[0].Data["provider"] != "codex" || entries[0].Data["profile"] != tc.profile {
					t.Fatalf("%s refusal log entries = %d %v, want one with profile=%s", name, len(entries), hook.AllEntries(), tc.profile)
				}
			}
			assertNoAuthFailures(t, m)
		})
	}
}

func TestDirectSelectionWithCodexEnabled(t *testing.T) {
	// Claude disabled does not affect a Codex selection; a key profile that keeps
	// Codex enabled replaces a shared Codex disable.
	for _, tc := range []struct {
		name   string
		shared internalconfig.ProvidersRoutingConfig
		key    internalconfig.ProvidersRoutingConfig
	}{
		{"claude disabled", internalconfig.ProvidersRoutingConfig{}, disabledProviders(true, false)},
		{"key profile replaces shared disable", disabledProviders(false, true), internalconfig.ProvidersRoutingConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			m, _ := providerPolicyTestManager(t, disabledProviderConfig(tc.shared, &key), disabledClaudeOAuth, disabledCodexOAuth)
			for name, selectAuth := range directSelections(m, "codex") {
				selected, err := selectAuth(ginContextWithKey(routingTestKeyA))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if selected == nil || selected.ID != disabledCodexOAuth.id {
					t.Fatalf("%s selected %v, want %s", name, selected, disabledCodexOAuth.id)
				}
			}
		})
	}

	t.Run("plugin scheduler", func(t *testing.T) {
		key := disabledProviders(true, true)
		m, _ := providerPolicyTestManager(t, disabledProviderConfig(disabledProviders(true, true), &key), disabledClaudeOAuth, disabledCodexOAuth)
		m.SetPluginScheduler(&fakePluginScheduler{})
		selected, err := m.SelectAuthByKind(ginContextWithKey(routingTestKeyA), "codex", providerPolicyTestModel, AuthKindOAuth, cliproxyexecutor.Options{})
		if err != nil {
			t.Fatalf("plugin scheduler selection: %v", err)
		}
		if selected == nil || selected.ID != disabledCodexOAuth.id {
			t.Fatalf("plugin scheduler selected %v, want %s", selected, disabledCodexOAuth.id)
		}
	})
}

// codexFallbackIntoDisabledConfig configures a Claude -> Codex fallback in mode
// with Codex disabled or enabled.
func codexFallbackIntoDisabledConfig(mode string, codexDisabled bool) *internalconfig.Config {
	cfg := &internalconfig.Config{}
	cfg.Routing.Providers.Claude.Fallback = internalconfig.ProviderFallbackConfig{
		Target: internalconfig.ProviderFallbackCodex, Mode: mode,
		Mappings: []internalconfig.ClaudeFallbackMapping{{From: "claude-opus-*", To: "gpt-6-astra"}},
	}
	cfg.Routing.Providers.Codex.Disabled = codexDisabled
	return cfg
}

func TestClaudeFallbackSkipsDisabledCodex(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path+"/auto", func(t *testing.T) {
			m, calls, _, _ := fallbackTestManager(t, "off", &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota"})
			m.SetConfig(codexFallbackIntoDisabledConfig("auto", true))
			_, err := runFallbackPath(context.Background(), m, path, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5"}, cliproxyexecutor.Options{})
			if status := statusCodeFromError(err); status != http.StatusTooManyRequests {
				t.Fatalf("err = %v (status %d), want the primary 429", err, status)
			}
			if len(*calls) == 0 || countKind(*calls, "codex") != 0 {
				t.Fatalf("calls = %v, want claude only", *calls)
			}
		})
		t.Run(path+"/always", func(t *testing.T) {
			m, calls, _, _ := fallbackTestManager(t, "off", nil)
			m.SetConfig(codexFallbackIntoDisabledConfig("always", true))
			body, err := runFallbackPath(context.Background(), m, path, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5"}, cliproxyexecutor.Options{})
			if err != nil || body != "primary" {
				t.Fatalf("body = %q, err = %v, want the Claude primary", body, err)
			}
			if !reflect.DeepEqual(*calls, []string{"claude"}) {
				t.Fatalf("calls = %v, want [claude]", *calls)
			}
		})
	}
}

// A disabled Claude refuses Claude requests even with a Claude -> Codex
// fallback: the user chose that disabled means refused, never translated.
func TestDisabledClaudeNeverFallsBackToCodex(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, profile := range []struct {
		name    string
		ctx     context.Context
		message string
	}{
		{"shared", context.Background(), disabledSharedMessage},
		{"key", ginContextWithKey(routingTestKeyA), disabledKeyMessage},
	} {
		for _, mode := range []string{"auto", "always"} {
			for _, path := range []string{"execute", "count", "stream"} {
				t.Run(profile.name+"/"+mode+"/"+path, func(t *testing.T) {
					m, calls, _, _ := fallbackTestManager(t, "off", &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota"})
					cfg := codexFallbackIntoDisabledConfig(mode, false)
					cfg.Routing.Providers.Claude.Disabled = true
					if profile.name == "key" {
						cfg.APIKeys = []string{routingTestKeyA}
						cfg.Routing.KeyProfiles = map[string]*internalconfig.RoutingProfile{routingTestKeyA: {Providers: cfg.Routing.Providers}}
						cfg.Routing.Providers = internalconfig.ProvidersRoutingConfig{}
					}
					m.SetConfig(cfg)
					_, err := runFallbackPath(profile.ctx, m, path, []string{"claude"}, cliproxyexecutor.Request{Model: "claude-opus-5"}, cliproxyexecutor.Options{})
					assertProviderDisabledError(t, err, profile.message)
					if len(*calls) != 0 {
						t.Fatalf("calls = %v, want none", *calls)
					}
				})
			}
		}
	}
}

func TestHasProviderFallbackAfterErrorWithDisabledCodex(t *testing.T) {
	req := cliproxyexecutor.Request{Model: "claude-opus-5"}
	for _, codexDisabled := range []bool{true, false} {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			m, _, _, _ := fallbackTestManager(t, "off", nil)
			m.SetConfig(codexFallbackIntoDisabledConfig("auto", codexDisabled))
			ctx := m.ensureRoutingProfile(context.Background())
			got := m.hasProviderFallbackAfterError(ctx, []string{"claude"}, req, cliproxyexecutor.Options{}, &Error{HTTPStatus: status})
			if got == codexDisabled {
				t.Fatalf("codex disabled=%t status %d: hasProviderFallbackAfterError = %t", codexDisabled, status, got)
			}
		}
	}
}

// A Claude Thread continuation belongs to its Claude owner credential, so a
// dropped Claude refuses it instead of sending it to another provider without the
// conversation history; fresh requests and unbound continuations still run on
// the enabled provider.
func TestDisabledClaudeRefusesOwnedThreadContinuation(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	providers := []string{"claude", "gemini"}
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledGeminiKey)
			caller := t.Name() + "-" + uuid.NewString()
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: caller},
			}
			ownedID := "msg_owned_" + uuid.NewString()
			cliproxysession.RememberClaudeThreadAuth(cliproxysession.ClaudeThreadCallerScope("", opts.Metadata), ownedID, disabledClaudeOAuth.id)
			request := func(previousID string) cliproxyexecutor.Request {
				payload := `{"model":"` + providerPolicyTestModel + `","messages":[{"role":"user","content":"next"}]}`
				if previousID != "" {
					payload = `{"model":"` + providerPolicyTestModel + `","thread":{"type":"continue","previous_message_id":"` + previousID + `"},"messages":[{"role":"user","content":"next"}]}`
				}
				return cliproxyexecutor.Request{Model: providerPolicyTestModel, Payload: []byte(payload)}
			}

			_, err := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, providers, request(ownedID), opts)
			assertProviderDisabledError(t, err, disabledKeyMessage)
			if len(*calls) != 0 {
				t.Fatalf("executor calls = %v, want none", *calls)
			}

			for _, previousID := range []string{"", "msg_unbound_" + uuid.NewString()} {
				if _, errRun := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, providers, request(previousID), opts); errRun != nil {
					t.Fatalf("request with previous_message_id %q: %v", previousID, errRun)
				}
			}
			if !reflect.DeepEqual(*calls, []string{disabledGeminiKey.id, disabledGeminiKey.id}) {
				t.Fatalf("calls = %v, want two gemini calls", *calls)
			}
		})
	}
}

// The gate's Thread lookup keeps its own errors: a continuation pinned to a
// credential that does not own the disabled Claude's Thread gets the 409
// conflict the lookup reports, and no provider runs it.
func TestDisabledClaudeThreadLookupErrorStopsRequest(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	providers := []string{"claude", "gemini"}
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledGeminiKey)
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: t.Name() + "-" + uuid.NewString(),
					cliproxyexecutor.PinnedAuthMetadataKey:  disabledGeminiKey.id,
				},
			}
			ownedID := "msg_owned_" + uuid.NewString()
			cliproxysession.RememberClaudeThreadAuth(cliproxysession.ClaudeThreadCallerScope("", opts.Metadata), ownedID, disabledClaudeOAuth.id)
			payload := `{"model":"` + providerPolicyTestModel + `","thread":{"type":"continue","previous_message_id":"` + ownedID + `"},"messages":[{"role":"user","content":"next"}]}`

			_, err := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, providers, cliproxyexecutor.Request{Model: providerPolicyTestModel, Payload: []byte(payload)}, opts)
			var authErr *Error
			if !errors.As(err, &authErr) || authErr.Code != "thread_auth_conflict" || authErr.HTTPStatus != http.StatusConflict {
				t.Fatalf("err = %v, want the 409 thread_auth_conflict", err)
			}
			if len(*calls) != 0 {
				t.Fatalf("executor calls = %v, want none", *calls)
			}
		})
	}
}

// The handler resolves "auto" to a model of an enabled provider, so a Thread
// continuation of the disabled Claude arrives without claude in the list. The
// gate still refuses it when Claude owns the Thread; an explicit model choice and
// an unowned continuation still run.
func TestDisabledClaudeRefusesOwnedThreadContinuationResolvedFromAuto(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	providers := []string{"gemini"}
	for _, path := range []string{"execute", "count", "stream"} {
		t.Run(path, func(t *testing.T) {
			m, calls := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledGeminiKey)
			caller := t.Name() + "-" + uuid.NewString()
			options := func(requestedModel string) cliproxyexecutor.Options {
				return cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatClaude,
					Metadata: map[string]any{
						cliproxyexecutor.CallerScopeMetadataKey:    caller,
						cliproxyexecutor.RequestedModelMetadataKey: requestedModel,
					},
				}
			}
			ownedID := "msg_owned_" + uuid.NewString()
			cliproxysession.RememberClaudeThreadAuth(cliproxysession.ClaudeThreadCallerScope("", options("auto").Metadata), ownedID, disabledClaudeOAuth.id)
			request := func(previousID string) cliproxyexecutor.Request {
				payload := `{"model":"` + providerPolicyTestModel + `","thread":{"type":"continue","previous_message_id":"` + previousID + `"},"messages":[{"role":"user","content":"next"}]}`
				return cliproxyexecutor.Request{Model: providerPolicyTestModel, Payload: []byte(payload)}
			}

			for _, requested := range []string{"auto", "auto(high)"} {
				_, err := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, providers, request(ownedID), options(requested))
				assertProviderDisabledError(t, err, disabledKeyMessage)
			}
			if len(*calls) != 0 {
				t.Fatalf("executor calls = %v, want none", *calls)
			}

			if _, errRun := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, providers, request("msg_unbound_"+uuid.NewString()), options("auto")); errRun != nil {
				t.Fatalf("unowned auto continuation: %v", errRun)
			}
			if _, errRun := runFallbackPath(ginContextWithKey(routingTestKeyA), m, path, providers, request(ownedID), options(providerPolicyTestModel)); errRun != nil {
				t.Fatalf("explicit model continuation: %v", errRun)
			}
			if !reflect.DeepEqual(*calls, []string{disabledGeminiKey.id, disabledGeminiKey.id}) {
				t.Fatalf("calls = %v, want two gemini calls", *calls)
			}
		})
	}
}

// WithOpenSessionPin skips only the providers.<p>.disabled switch for a pinned
// direct selection: the pin still has to name an enabled OAuth auth of the
// requested provider, and nothing is logged as a refusal.
func TestOpenSessionPinSkipsOnlyTheDisabledSwitch(t *testing.T) {
	codexKey := providerPolicyTestAuth{"pd-codex-key", "codex", AuthKindAPIKey, "codex-key"}
	keyProfile := disabledProviders(false, true)
	m, _ := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &keyProfile), disabledClaudeOAuth, disabledCodexOAuth, codexKey)
	pin := func(id string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: id}}
	}
	selectCodex := func(ctx context.Context, opts cliproxyexecutor.Options) (*Auth, error) {
		return m.SelectAuthByKind(ctx, "codex", "", AuthKindOAuth, opts)
	}
	const codexKeyMessage = "codex is disabled by the routing profile of this API key"

	hook := newStandardLogHook(t)
	selected, err := selectCodex(WithOpenSessionPin(ginContextWithKey(routingTestKeyA)), pin(disabledCodexOAuth.id))
	if err != nil || selected == nil || selected.ID != disabledCodexOAuth.id {
		t.Fatalf("open-session pin selected %v, %v; want %s", selected, err, disabledCodexOAuth.id)
	}
	if entries := disabledRefusalEntries(hook); len(entries) != 0 {
		t.Fatalf("open-session pin logged %d refusals, want none", len(entries))
	}

	// Without the marker, or without a pin, the disable still refuses.
	_, err = selectCodex(ginContextWithKey(routingTestKeyA), pin(disabledCodexOAuth.id))
	assertProviderDisabledError(t, err, codexKeyMessage)
	_, err = selectCodex(WithOpenSessionPin(ginContextWithKey(routingTestKeyA)), cliproxyexecutor.Options{})
	assertProviderDisabledError(t, err, codexKeyMessage)

	// The other selection checks still apply to the pinned auth.
	for _, id := range []string{disabledClaudeOAuth.id, codexKey.id, "pd-missing"} {
		selected, err = selectCodex(WithOpenSessionPin(ginContextWithKey(routingTestKeyA)), pin(id))
		if err == nil || selected != nil || IsProviderDisabledError(err) {
			t.Fatalf("open-session pin to %s = %v, %v; want a selection error", id, selected, err)
		}
	}
	disabledAuth, _ := m.GetByID(disabledCodexOAuth.id)
	disabledAuth.Disabled = true
	if _, errUpdate := m.Update(WithSkipPersist(context.Background()), disabledAuth); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	selected, err = selectCodex(WithOpenSessionPin(ginContextWithKey(routingTestKeyA)), pin(disabledCodexOAuth.id))
	if err == nil || selected != nil {
		t.Fatalf("open-session pin to a disabled auth = %v, %v; want a selection error", selected, err)
	}
}

// ProviderEnabledForRequest reads the switch the execute gate enforces, for the
// key profile or the shared one, without logging a refusal; Home and a plugin
// scheduler enable every provider.
func TestProviderEnabledForRequest(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	cfg := disabledProviderConfig(disabledProviders(false, true), &keyProfile)
	m, _ := providerPolicyTestManager(t, cfg, disabledClaudeOAuth, disabledCodexOAuth)
	hook := newStandardLogHook(t)
	for _, tc := range []struct {
		name          string
		key           string
		claude, codex bool
	}{
		{"key profile disables claude", routingTestKeyA, false, true},
		{"shared profile disables codex", routingTestKeyB, true, false},
	} {
		enabled := m.ProviderEnabledForRequest(ginContextWithKey(tc.key))
		if enabled(" Claude ") != tc.claude || enabled("codex") != tc.codex || !enabled("gemini") {
			t.Fatalf("%s: claude = %t, codex = %t, gemini = %t; want %t, %t, true", tc.name, enabled(" Claude "), enabled("codex"), enabled("gemini"), tc.claude, tc.codex)
		}
		if !m.DisablesProviderForRequest(ginContextWithKey(tc.key)) {
			t.Fatalf("%s: DisablesProviderForRequest = false, want true", tc.name)
		}
	}
	if entries := disabledRefusalEntries(hook); len(entries) != 0 {
		t.Fatalf("ProviderEnabledForRequest logged %d refusals, want none", len(entries))
	}
	plain, _ := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, nil), disabledClaudeOAuth, disabledCodexOAuth)
	if plain.DisablesProviderForRequest(ginContextWithKey(routingTestKeyA)) {
		t.Fatal("DisablesProviderForRequest = true for a profile that disables nothing, want false")
	}

	homeCfg := *cfg
	homeCfg.Home.Enabled = true
	home := NewManager(nil, &RoundRobinSelector{}, nil)
	home.SetConfig(&homeCfg)
	m.SetPluginScheduler(&fakePluginScheduler{})
	for name, manager := range map[string]*Manager{"home": home, "plugin scheduler": m} {
		enabled := manager.ProviderEnabledForRequest(ginContextWithKey(routingTestKeyA))
		if !enabled("claude") || !enabled("codex") {
			t.Fatalf("%s: claude = %t, codex = %t; want both enabled", name, enabled("claude"), enabled("codex"))
		}
		if manager.DisablesProviderForRequest(ginContextWithKey(routingTestKeyA)) {
			t.Fatalf("%s: DisablesProviderForRequest = true, want false", name)
		}
	}
}

// A context from WithRequestRoutingProfile keeps the profile read when it was
// made, so the provider checks a handler makes before execution agree even when a
// config reload lands between them.
func TestWithRequestRoutingProfileKeepsOneSnapshot(t *testing.T) {
	codexOnly := disabledProviders(true, false)
	m, _ := providerPolicyTestManager(t, disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &codexOnly), disabledClaudeOAuth, disabledCodexOAuth)
	pinned := m.WithRequestRoutingProfile(ginContextWithKey(routingTestKeyA))

	claudeOnly := disabledProviders(false, true)
	m.SetConfig(disabledProviderConfig(internalconfig.ProvidersRoutingConfig{}, &claudeOnly))
	if enabled := m.ProviderEnabledForRequest(pinned); enabled("claude") || !enabled("codex") {
		t.Fatalf("pinned profile after reload: claude = %t, codex = %t; want false, true", enabled("claude"), enabled("codex"))
	}
	if err := m.RefuseDisabledProviders(pinned, []string{"codex"}); err != nil {
		t.Fatalf("pinned profile after reload refused codex: %v", err)
	}
	if enabled := m.ProviderEnabledForRequest(ginContextWithKey(routingTestKeyA)); !enabled("claude") || enabled("codex") {
		t.Fatalf("fresh profile after reload: claude = %t, codex = %t; want true, false", enabled("claude"), enabled("codex"))
	}
}

// RefuseDisabledProviders gives the gate's refusal, logged once, only when every
// listed provider is disabled, and never under Home or a plugin scheduler.
func TestRefuseDisabledProviders(t *testing.T) {
	keyProfile := disabledProviders(true, false)
	cfg := disabledProviderConfig(disabledProviders(false, true), &keyProfile)
	m, _ := providerPolicyTestManager(t, cfg, disabledClaudeOAuth, disabledCodexOAuth)
	hook := newStandardLogHook(t)
	ctx := ginContextWithKey(routingTestKeyA)
	for _, providers := range [][]string{nil, {"codex"}, {"claude", "gemini"}, {"gemini", "claude"}} {
		if err := m.RefuseDisabledProviders(ctx, providers); err != nil {
			t.Fatalf("providers %v: %v, want no refusal", providers, err)
		}
	}
	if entries := disabledRefusalEntries(hook); len(entries) != 0 {
		t.Fatalf("logged %d refusals while a provider was enabled, want none", len(entries))
	}
	// A probe gets the same refusal without a log line.
	for _, providers := range [][]string{nil, {"codex"}, {"claude", "gemini"}} {
		if err := m.DisabledProvidersError(ctx, providers); err != nil {
			t.Fatalf("probe of providers %v: %v, want no refusal", providers, err)
		}
	}
	errProbe := m.DisabledProvidersError(ctx, []string{"claude"})
	if !IsProviderDisabledError(errProbe) || errProbe.Error() != "claude is disabled by the routing profile of this API key" {
		t.Fatalf("probe of claude only: %v, want the Claude refusal", errProbe)
	}
	if entries := disabledRefusalEntries(hook); len(entries) != 0 {
		t.Fatalf("probe logged %d refusals, want none", len(entries))
	}
	err := m.RefuseDisabledProviders(ctx, []string{"claude"})
	if !IsProviderDisabledError(err) || err.Error() != "claude is disabled by the routing profile of this API key" {
		t.Fatalf("claude only: %v, want the Claude refusal", err)
	}
	if entries := disabledRefusalEntries(hook); len(entries) != 1 {
		t.Fatalf("logged %d refusals, want 1", len(entries))
	}

	homeCfg := *cfg
	homeCfg.Home.Enabled = true
	home := NewManager(nil, &RoundRobinSelector{}, nil)
	home.SetConfig(&homeCfg)
	m.SetPluginScheduler(&fakePluginScheduler{})
	for name, manager := range map[string]*Manager{"home": home, "plugin scheduler": m} {
		if err := manager.RefuseDisabledProviders(ginContextWithKey(routingTestKeyA), []string{"claude"}); err != nil {
			t.Fatalf("%s: %v, want no refusal", name, err)
		}
	}
}
