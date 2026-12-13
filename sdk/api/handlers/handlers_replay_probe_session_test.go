package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// executionSessionOwnerExecutor owns a continuation only under one session, as the
// Copilot executor scopes its owner lookup by the request's session, which is
// execution:<id> on a websocket whose client sends no session ID.
type executionSessionOwnerExecutor struct {
	provider, owner, session string
}

func (e *executionSessionOwnerExecutor) Identifier() string { return e.provider }

func (e *executionSessionOwnerExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *executionSessionOwnerExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e *executionSessionOwnerExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *executionSessionOwnerExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *executionSessionOwnerExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (e *executionSessionOwnerExecutor) ContinuationAuth(_ context.Context, req coreexecutor.Request, opts coreexecutor.Options) (string, error) {
	session := coreauth.ExplicitRequestSessionID(opts.Headers, req.Payload, opts.Metadata)
	if strings.HasPrefix(session, "execution:") && strings.Contains(session, e.session) {
		return e.owner, nil
	}
	return "", nil
}

// A replay on the same websocket runs under the socket's execution session, under
// which execution finds the continuation's owner. The replay check gets that session
// back although the pool options leave it out, so when the owner failed no other
// credential counts. Under another session the continuation has no owner, and the
// other credential counts.
func TestHasAlternativeExecutionTargetResolvesOwnerUnderExecutionSession(t *testing.T) {
	const (
		provider = "replay-probe-owner-provider"
		model    = "replay-probe-owner-model"
		socketID = "replay-probe-socket"
		ownerID  = "replay-probe-owner-auth"
		otherID  = "replay-probe-other-auth"
	)
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&executionSessionOwnerExecutor{provider: provider, owner: ownerID, session: socketID})
	reg := registry.GetGlobalRegistry()
	for _, id := range []string{ownerID, otherID} {
		reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, errRegister := manager.Register(coreauth.WithSkipPersist(context.Background()), &coreauth.Auth{ID: id, Provider: provider, Status: coreauth.StatusActive}); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	h := NewBaseAPIHandlers(&config.SDKConfig{}, manager)
	payload := []byte(`{"model":"` + model + `","input":[{"type":"item_reference","id":"item-1"},{"role":"user","content":"next"}]}`)
	socketCtx := WithExecutionSessionID(context.Background(), socketID)

	if h.HasAlternativeExecutionTarget(socketCtx, "openai-response", model, payload, ownerID) {
		t.Fatal("the owner failed on this socket: want no alternative")
	}
	if !h.HasAlternativeExecutionTarget(socketCtx, "openai-response", model, payload, otherID) {
		t.Fatal("another credential failed: want the owner to count")
	}
	target, ok := h.ResolveExecutionPoolTarget(socketCtx, "openai-response", model, payload)
	if !ok {
		t.Fatal("ResolveExecutionPoolTarget() failed")
	}
	if h.HasAlternativeTargetForPool(target, ownerID) {
		t.Fatal("pool target of this socket with the owner failed: want no alternative")
	}
	if !h.HasAlternativeExecutionTarget(WithExecutionSessionID(context.Background(), "another-socket"), "openai-response", model, payload, ownerID) {
		t.Fatal("another socket's continuation has no owner: want the other credential to count")
	}
}
