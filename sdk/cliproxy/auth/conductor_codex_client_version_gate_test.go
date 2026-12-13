package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	codexGateModel  = "gpt-6.3-astra"
	codexGateAuth1  = "codex-gate-oauth-1"
	codexGateAuth2  = "codex-gate-oauth-2"
	codexGateOKBody = `{"ok":true}`
)

var codexGateRequest = cliproxyexecutor.Request{Model: codexGateModel}

// newCodexGateManager registers two codex OAuth credentials for the gated
// model; credential 1 has the higher priority so it is attempted first.
func newCodexGateManager(t *testing.T, cfg *internalconfig.Config) *Manager {
	t.Helper()
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	m := NewManager(nil, nil, nil)
	if cfg != nil {
		m.SetConfig(cfg)
	}

	auths := []*Auth{
		{ID: codexGateAuth1, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"auth_kind": "oauth", "priority": "10"}},
		{ID: codexGateAuth2, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"auth_kind": "oauth", "priority": "5"}},
	}
	reg := registry.GetGlobalRegistry()
	for _, auth := range auths {
		reg.RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: codexGateModel}})
	}
	t.Cleanup(func() {
		for _, auth := range auths {
			reg.UnregisterClient(auth.ID)
		}
	})
	for _, auth := range auths {
		if _, err := m.Register(context.Background(), auth); err != nil {
			t.Fatalf("register %s: %v", auth.ID, err)
		}
	}
	return m
}

// codexGateModelCooled reports whether the gated model, or the auth itself,
// was cooled down for authID.
func codexGateModelCooled(t *testing.T, m *Manager, authID string) bool {
	t.Helper()
	auth, ok := m.GetByID(authID)
	if !ok || auth == nil {
		t.Fatalf("auth %s not found", authID)
	}
	if auth.Unavailable || !auth.NextRetryAfter.IsZero() {
		return true
	}
	state := auth.ModelStates[codexGateModel]
	return state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero())
}

// assertNoCodexGateCooldown checks that neither the model state nor the auth
// itself was cooled down by the gate 400.
func assertNoCodexGateCooldown(t *testing.T, m *Manager, authID string) {
	t.Helper()
	if codexGateModelCooled(t, m, authID) {
		auth, _ := m.GetByID(authID)
		t.Fatalf("auth %s cooled: auth=%v/%v model=%+v", authID, auth.Unavailable, auth.NextRetryAfter, auth.ModelStates[codexGateModel])
	}
}

// assertCodexGateError checks that the caller receives the original upstream
// 400 and body.
func assertCodexGateError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected gate error, got nil")
	}
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error %T/%v does not carry status 400", err, err)
	}
	var bodyErr interface{ ResponseBody() []byte }
	if !errors.As(err, &bodyErr) || string(bodyErr.ResponseBody()) != codexClientVersionGateBody {
		t.Fatalf("error %T/%v does not carry the original upstream body", err, err)
	}
}

func assertCodexGateCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("attempted credentials = %v, want %v", got, want)
	}
}

// codexGateUpstreamError mirrors the codex executor's statusErr: Error()
// returns the upstream body, so without the built-in rule the conductor
// classifies it as model_not_found and arms the ~12h model cooldown.
func codexGateUpstreamError() error {
	return wrappedResponseBodyError{
		status: http.StatusBadRequest,
		msg:    codexClientVersionGateBody,
		body:   []byte(codexClientVersionGateBody),
	}
}

func registerCodexGateExecutor(m *Manager, calls *[]string, failing map[string]bool) {
	m.RegisterExecutor(&mockCustomErrorExecutor{
		identifier: "codex",
		executeFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			*calls = append(*calls, auth.ID)
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
			if failing[auth.ID] {
				return cliproxyexecutor.Response{}, codexGateUpstreamError()
			}
			return cliproxyexecutor.Response{Payload: []byte(codexGateOKBody)}, nil
		},
	})
}

func TestCodexClientVersionGate_ExecuteFailsOverWithoutCooldown(t *testing.T) {
	m := newCodexGateManager(t, nil)
	var calls []string
	registerCodexGateExecutor(m, &calls, map[string]bool{codexGateAuth1: true})

	resp, err := m.Execute(context.Background(), []string{"codex"}, codexGateRequest, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("Execute() error = %v, want success on credential 2", err)
	}
	if string(resp.Payload) != codexGateOKBody {
		t.Fatalf("Execute() payload = %q, want %q", resp.Payload, codexGateOKBody)
	}
	assertCodexGateCalls(t, calls, codexGateAuth1, codexGateAuth2)
	assertNoCodexGateCooldown(t, m, codexGateAuth1)
	assertNoCodexGateCooldown(t, m, codexGateAuth2)
}

func TestCodexClientVersionGate_ExecuteAllFailReturnsOriginal400(t *testing.T) {
	for _, tc := range []struct {
		name         string
		requestRetry int
	}{
		{name: "no retry rounds", requestRetry: 0},
		// A request-invalid 400 must not start another credential round, so a
		// stale client costs one upstream call per credential.
		{name: "request retry configured", requestRetry: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newCodexGateManager(t, nil)
			m.SetRetryConfig(tc.requestRetry, 5*time.Second, 5)
			var calls []string
			registerCodexGateExecutor(m, &calls, map[string]bool{codexGateAuth1: true, codexGateAuth2: true})

			_, err := m.Execute(context.Background(), []string{"codex"}, codexGateRequest, cliproxyexecutor.Options{})
			assertCodexGateError(t, err)
			if !IsRequestScopedContinueError(err) {
				t.Fatalf("IsRequestScopedContinueError(%T/%v) = false, want true", err, err)
			}
			assertCodexGateCalls(t, calls, codexGateAuth1, codexGateAuth2)
			assertNoCodexGateCooldown(t, m, codexGateAuth1)
			assertNoCodexGateCooldown(t, m, codexGateAuth2)
		})
	}
}

func codexGateOAuthRuleConfig(action string) *internalconfig.Config {
	return &internalconfig.Config{
		OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
			"codex": {{
				Status: http.StatusBadRequest,
				Match:  []string{codexClientVersionGateMatch},
				Action: action,
			}},
		},
	}
}

func TestCodexClientVersionGate_ConfiguredStopRuleWins(t *testing.T) {
	m := newCodexGateManager(t, codexGateOAuthRuleConfig(RequestScopedActionStop))
	var calls []string
	registerCodexGateExecutor(m, &calls, map[string]bool{codexGateAuth1: true, codexGateAuth2: true})

	_, err := m.Execute(context.Background(), []string{"codex"}, codexGateRequest, cliproxyexecutor.Options{})
	assertCodexGateError(t, err)
	if IsRequestScopedContinueError(err) {
		t.Fatalf("IsRequestScopedContinueError(%T/%v) = true, want false for a configured stop rule", err, err)
	}
	assertCodexGateCalls(t, calls, codexGateAuth1)
	assertNoCodexGateCooldown(t, m, codexGateAuth1)
}

// The documented opt-out for plan-entitlement gating: a configured
// continue-and-cooldown rule with the same match cools the rejecting
// credential and still fails over.
func TestCodexClientVersionGate_ConfiguredContinueAndCooldownRuleCools(t *testing.T) {
	m := newCodexGateManager(t, codexGateOAuthRuleConfig(RequestScopedActionContinueAndCooldown))
	var calls []string
	registerCodexGateExecutor(m, &calls, map[string]bool{codexGateAuth1: true})

	if _, err := m.Execute(context.Background(), []string{"codex"}, codexGateRequest, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("Execute() error = %v, want success on credential 2", err)
	}
	assertCodexGateCalls(t, calls, codexGateAuth1, codexGateAuth2)
	if !codexGateModelCooled(t, m, codexGateAuth1) {
		t.Fatalf("auth %s not cooled under a configured continue-and-cooldown rule", codexGateAuth1)
	}
	assertNoCodexGateCooldown(t, m, codexGateAuth2)
}

func TestCodexClientVersionGate_Stream(t *testing.T) {
	failures := []struct {
		name string
		fail func() (*cliproxyexecutor.StreamResult, error)
	}{
		// ExecuteStream returns the error directly.
		{name: "direct error", fail: func() (*cliproxyexecutor.StreamResult, error) {
			return nil, codexGateUpstreamError()
		}},
		// The stream's first chunk carries the error (bootstrap path).
		{name: "first chunk error", fail: func() (*cliproxyexecutor.StreamResult, error) {
			return &cliproxyexecutor.StreamResult{Chunks: streamChunksChannel(cliproxyexecutor.StreamChunk{Err: codexGateUpstreamError()})}, nil
		}},
	}
	for _, failure := range failures {
		for _, tc := range []struct {
			name    string
			failing map[string]bool
		}{
			{name: "failover", failing: map[string]bool{codexGateAuth1: true}},
			{name: "all fail", failing: map[string]bool{codexGateAuth1: true, codexGateAuth2: true}},
		} {
			t.Run(failure.name+"/"+tc.name, func(t *testing.T) {
				m := newCodexGateManager(t, nil)
				var calls []string
				m.RegisterExecutor(&customStreamMockExecutor{
					identifier: "codex",
					streamFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
						calls = append(calls, auth.ID)
						cliproxyexecutor.MarkUpstreamAttempt(ctx)
						if tc.failing[auth.ID] {
							return failure.fail()
						}
						return &cliproxyexecutor.StreamResult{Chunks: streamChunksChannel(cliproxyexecutor.StreamChunk{Payload: []byte(codexGateOKBody)})}, nil
					},
				})

				payload, err := collectStreamResult(m.ExecuteStream(context.Background(), []string{"codex"}, codexGateRequest, cliproxyexecutor.Options{}))
				assertCodexGateCalls(t, calls, codexGateAuth1, codexGateAuth2)
				if tc.failing[codexGateAuth2] {
					assertCodexGateError(t, err)
				} else {
					if err != nil {
						t.Fatalf("ExecuteStream() error = %v, want success on credential 2", err)
					}
					if string(payload) != codexGateOKBody {
						t.Fatalf("stream payload = %q, want %q", payload, codexGateOKBody)
					}
				}
				assertNoCodexGateCooldown(t, m, codexGateAuth1)
				assertNoCodexGateCooldown(t, m, codexGateAuth2)
			})
		}
	}
}
