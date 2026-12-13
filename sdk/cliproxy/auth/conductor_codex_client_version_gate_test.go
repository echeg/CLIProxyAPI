package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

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

// codexGateCalls records the credentials the conductor attempted, in order.
type codexGateCalls struct {
	mu  sync.Mutex
	ids []string
}

func (c *codexGateCalls) add(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ids = append(c.ids, id)
}

func (c *codexGateCalls) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.ids...)
}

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

// assertNoCodexGateCooldown checks that neither the model state nor the auth
// itself was cooled down by the gate 400.
func assertNoCodexGateCooldown(t *testing.T, m *Manager, authID string) {
	t.Helper()
	auth, ok := m.GetByID(authID)
	if !ok || auth == nil {
		t.Fatalf("auth %s not found", authID)
	}
	if auth.Unavailable || !auth.NextRetryAfter.IsZero() {
		t.Fatalf("auth %s cooled: unavailable=%v nextRetry=%v", authID, auth.Unavailable, auth.NextRetryAfter)
	}
	if state := auth.ModelStates[codexGateModel]; state != nil {
		if state.Unavailable || !state.NextRetryAfter.IsZero() {
			t.Fatalf("auth %s model %s cooled: unavailable=%v nextRetry=%v", authID, codexGateModel, state.Unavailable, state.NextRetryAfter)
		}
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

func assertCodexGateCalls(t *testing.T, calls *codexGateCalls, want ...string) {
	t.Helper()
	got := calls.snapshot()
	if len(got) != len(want) {
		t.Fatalf("attempted credentials = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("attempted credentials = %v, want %v", got, want)
		}
	}
}

func codexGateSuccessStream() *cliproxyexecutor.StreamResult {
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(codexGateOKBody)}
	close(ch)
	return &cliproxyexecutor.StreamResult{
		Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
		Chunks:  ch,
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

func codexGateFirstChunkErrorStream() *cliproxyexecutor.StreamResult {
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Err: codexGateUpstreamError()}
	close(ch)
	return &cliproxyexecutor.StreamResult{
		Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
		Chunks:  ch,
	}
}

func drainCodexGateStream(t *testing.T, result *cliproxyexecutor.StreamResult) string {
	t.Helper()
	if result == nil {
		t.Fatal("expected stream result, got nil")
	}
	var payload []byte
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream chunk error: %v", chunk.Err)
		}
		payload = append(payload, chunk.Payload...)
	}
	return string(payload)
}

// firstCodexGateStreamError returns the error carried by the first chunk of
// an error stream.
func firstCodexGateStreamError(t *testing.T, result *cliproxyexecutor.StreamResult) error {
	t.Helper()
	if result == nil || result.Chunks == nil {
		t.Fatal("expected error stream, got no stream")
	}
	chunk, ok := <-result.Chunks
	if !ok {
		t.Fatal("error stream closed without a chunk")
	}
	for range result.Chunks {
	}
	return chunk.Err
}

func codexGateRequest() cliproxyexecutor.Request {
	return cliproxyexecutor.Request{Model: codexGateModel}
}

func registerCodexGateExecutor(m *Manager, calls *codexGateCalls, failing map[string]bool) {
	m.RegisterExecutor(&mockCustomErrorExecutor{
		identifier: "codex",
		executeFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			calls.add(auth.ID)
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
	calls := &codexGateCalls{}
	registerCodexGateExecutor(m, calls, map[string]bool{codexGateAuth1: true})

	resp, err := m.Execute(context.Background(), []string{"codex"}, codexGateRequest(), cliproxyexecutor.Options{})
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
	m := newCodexGateManager(t, nil)
	calls := &codexGateCalls{}
	registerCodexGateExecutor(m, calls, map[string]bool{codexGateAuth1: true, codexGateAuth2: true})

	_, err := m.Execute(context.Background(), []string{"codex"}, codexGateRequest(), cliproxyexecutor.Options{})
	assertCodexGateError(t, err)
	if !IsRequestScopedContinueError(err) {
		t.Fatalf("IsRequestScopedContinueError(%T/%v) = false, want true", err, err)
	}
	assertCodexGateCalls(t, calls, codexGateAuth1, codexGateAuth2)
	assertNoCodexGateCooldown(t, m, codexGateAuth1)
	assertNoCodexGateCooldown(t, m, codexGateAuth2)
}

func TestCodexClientVersionGate_ConfiguredStopRuleWins(t *testing.T) {
	cfg := &internalconfig.Config{
		OAuthRequestScopedErrors: map[string][]internalconfig.RequestScopedErrorRule{
			"codex": {{
				Status: http.StatusBadRequest,
				Match:  []string{codexClientVersionGateMatch},
				Action: RequestScopedActionStop,
			}},
		},
	}
	m := newCodexGateManager(t, cfg)
	calls := &codexGateCalls{}
	registerCodexGateExecutor(m, calls, map[string]bool{codexGateAuth1: true, codexGateAuth2: true})

	_, err := m.Execute(context.Background(), []string{"codex"}, codexGateRequest(), cliproxyexecutor.Options{})
	assertCodexGateError(t, err)
	if IsRequestScopedContinueError(err) {
		t.Fatalf("IsRequestScopedContinueError(%T/%v) = true, want false for a configured stop rule", err, err)
	}
	assertCodexGateCalls(t, calls, codexGateAuth1)
	assertNoCodexGateCooldown(t, m, codexGateAuth1)
}

func TestCodexClientVersionGate_StreamDirectError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failing map[string]bool
	}{
		{name: "failover", failing: map[string]bool{codexGateAuth1: true}},
		{name: "all fail", failing: map[string]bool{codexGateAuth1: true, codexGateAuth2: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newCodexGateManager(t, nil)
			calls := &codexGateCalls{}
			m.RegisterExecutor(&customStreamMockExecutor{
				identifier: "codex",
				streamFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					calls.add(auth.ID)
					cliproxyexecutor.MarkUpstreamAttempt(ctx)
					if tc.failing[auth.ID] {
						return nil, codexGateUpstreamError()
					}
					return codexGateSuccessStream(), nil
				},
			})

			result, err := m.ExecuteStream(context.Background(), []string{"codex"}, codexGateRequest(), cliproxyexecutor.Options{})
			assertCodexGateCalls(t, calls, codexGateAuth1, codexGateAuth2)
			if tc.failing[codexGateAuth2] {
				assertCodexGateError(t, err)
			} else {
				if err != nil {
					t.Fatalf("ExecuteStream() error = %v, want success on credential 2", err)
				}
				if got := drainCodexGateStream(t, result); got != codexGateOKBody {
					t.Fatalf("stream payload = %q, want %q", got, codexGateOKBody)
				}
			}
			assertNoCodexGateCooldown(t, m, codexGateAuth1)
			assertNoCodexGateCooldown(t, m, codexGateAuth2)
		})
	}
}

func TestCodexClientVersionGate_StreamFirstChunkError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failing map[string]bool
	}{
		{name: "failover", failing: map[string]bool{codexGateAuth1: true}},
		{name: "all fail", failing: map[string]bool{codexGateAuth1: true, codexGateAuth2: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newCodexGateManager(t, nil)
			calls := &codexGateCalls{}
			m.RegisterExecutor(&customStreamMockExecutor{
				identifier: "codex",
				streamFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					calls.add(auth.ID)
					cliproxyexecutor.MarkUpstreamAttempt(ctx)
					if tc.failing[auth.ID] {
						return codexGateFirstChunkErrorStream(), nil
					}
					return codexGateSuccessStream(), nil
				},
			})

			result, err := m.ExecuteStream(context.Background(), []string{"codex"}, codexGateRequest(), cliproxyexecutor.Options{})
			assertCodexGateCalls(t, calls, codexGateAuth1, codexGateAuth2)
			if tc.failing[codexGateAuth2] {
				// A bootstrap failure reaches the caller as an error stream
				// (provider_fallback.go ExecuteStream) so upstream headers survive.
				if err != nil {
					t.Fatalf("ExecuteStream() error = %v, want error stream", err)
				}
				assertCodexGateError(t, firstCodexGateStreamError(t, result))
			} else {
				if err != nil {
					t.Fatalf("ExecuteStream() error = %v, want success on credential 2", err)
				}
				if got := drainCodexGateStream(t, result); got != codexGateOKBody {
					t.Fatalf("stream payload = %q, want %q", got, codexGateOKBody)
				}
			}
			assertNoCodexGateCooldown(t, m, codexGateAuth1)
			assertNoCodexGateCooldown(t, m, codexGateAuth2)
		})
	}
}
