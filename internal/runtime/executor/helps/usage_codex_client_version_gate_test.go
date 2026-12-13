package helps

import (
	"context"
	"net/http"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// TestUsageReporterTagsCodexClientVersionGateAsRequestScoped verifies that the
// built-in codex rule reaches usage failure classification without any
// configured request-scoped rule.
func TestUsageReporterTagsCodexClientVersionGateAsRequestScoped(t *testing.T) {
	body := `{"detail":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","error":{"type":"invalid_request_error","code":"model_not_found","message":"The 'gpt-6.3-astra' model is not supported when using Codex with a ChatGPT account.","subreason":"model_not_in_accessible_catalog"}}`
	gateErr := usageResponseBodyError{status: http.StatusBadRequest, message: "upstream request failed", body: []byte(body)}

	codexAuth := &cliproxyauth.Auth{
		ID:         "codex-oauth",
		Provider:   "codex",
		Attributes: map[string]string{"auth_kind": "oauth"},
	}
	reporter := NewUsageReporter(context.Background(), "codex", "gpt-6.3-astra", codexAuth)
	fail := reporter.failFromErrors(context.Background(), gateErr)
	if fail.Code != usage.FailureRequestScopedCode || fail.StatusCode != http.StatusBadRequest {
		t.Fatalf("codex client-version gate fail = %+v, want code %q and status 400", fail, usage.FailureRequestScopedCode)
	}

	claudeAuth := &cliproxyauth.Auth{
		ID:         "claude-oauth",
		Provider:   "claude",
		Attributes: map[string]string{"auth_kind": "oauth"},
	}
	claudeReporter := NewUsageReporter(context.Background(), "claude", "gpt-6.3-astra", claudeAuth)
	if got := claudeReporter.failFromErrors(context.Background(), gateErr); got.Code != "" {
		t.Fatalf("non-codex auth must not get the built-in classification, got %+v", got)
	}
}
