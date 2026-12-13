package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"gopkg.in/yaml.v3"
)

const liveShapedProfileKey = "sk-profile-client-key"

// newLiveShapedConfigV8Router serves the v8 config endpoints over a copy of
// the live-shaped fixture shared with the config package tests.
func newLiveShapedConfigV8Router(t *testing.T) (*Handler, string, *gin.Engine) {
	t.Helper()
	raw, errRead := os.ReadFile(filepath.Join("..", "..", "..", "config", "testdata", "live-shaped-v8.yaml"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	h, path := newRoutingProfilesTestHandler(t, string(raw))
	router := gin.New()
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch} {
		router.Handle(method, "/v8/management/config", h.ConfigV8)
		router.Handle(method, "/v8/management/config.yaml", h.ConfigV8)
		router.Handle(method, "/v8/management/config/*path", h.ConfigV8)
	}
	return h, path, router
}

func serveLiveShaped(t *testing.T, router *gin.Engine, method, url, body, ifMatch string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("%s %s status=%d body=%s", method, url, recorder.Code, recorder.Body.String())
	}
	return recorder
}

func liveShapedFileETag(t *testing.T, path string) (string, []byte) {
	t.Helper()
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	return `"` + config.ComputeSourceHash(data) + `"`, data
}

// assertNoUpstreamOnlyRoots fails when a write added a section the pre-merge
// binary's strict decoder rejects, which would block a rollback.
func assertNoUpstreamOnlyRoots(t *testing.T, data []byte) {
	t.Helper()
	var root map[string]any
	if errDecode := yaml.Unmarshal(data, &root); errDecode != nil {
		t.Fatal(errDecode)
	}
	providers, _ := root["oauth"].(map[string]any)["providers"].(map[string]any)
	for _, key := range []string{"google-ultra", "meta"} {
		if _, ok := root[key]; ok {
			t.Fatalf("write added root %s:\n%s", key, data)
		}
		if _, ok := providers[key]; ok {
			t.Fatalf("write added oauth.providers.%s:\n%s", key, data)
		}
	}
}

// The panel reads config.yaml and writes it back with its ETag. That round
// trip must leave the live-shaped file byte-identical and return the ETag of
// the written bytes.
func TestConfigV8LiveShapedWholeDocumentRoundTrip(t *testing.T) {
	_, path, router := newLiveShapedConfigV8Router(t)
	etag, before := liveShapedFileETag(t, path)

	get := serveLiveShaped(t, router, http.MethodGet, "/v8/management/config.yaml", "", "")
	if got := get.Header().Get("ETag"); got != etag {
		t.Fatalf("GET ETag=%q want %q", got, etag)
	}
	put := serveLiveShaped(t, router, http.MethodPut, "/v8/management/config.yaml", get.Body.String(), etag)
	afterETag, after := liveShapedFileETag(t, path)
	if string(after) != string(before) {
		t.Fatalf("round trip rewrote the config:\n--- before\n%s\n--- after\n%s", before, after)
	}
	if got := put.Header().Get("ETag"); got != afterETag {
		t.Fatalf("PUT ETag=%q want hash of written bytes %q", got, afterETag)
	}
	assertNoUpstreamOnlyRoots(t, after)
}

func TestConfigV8LiveShapedRoutingProvidersReadAndPatch(t *testing.T) {
	h, path, router := newLiveShapedConfigV8Router(t)

	var shared map[string]map[string]any
	get := serveLiveShaped(t, router, http.MethodGet, "/v8/management/config/routing/providers", "", "")
	if errDecode := json.Unmarshal(get.Body.Bytes(), &shared); errDecode != nil {
		t.Fatal(errDecode)
	}
	if shared["codex"]["speed"] != "fast" || shared["claude"]["api-credential"] != "mini-claude" {
		t.Fatalf("shared providers = %v", shared)
	}
	if fallback, _ := shared["claude"]["fallback"].(map[string]any); fallback["target"] != "api" {
		t.Fatalf("shared claude fallback = %v", shared["claude"]["fallback"])
	}
	disabled := serveLiveShaped(t, router, http.MethodGet, "/v8/management/config/routing/key-profiles/"+liveShapedProfileKey+"/providers/claude/disabled", "", "")
	if strings.TrimSpace(disabled.Body.String()) != "true" {
		t.Fatalf("key profile claude disabled = %s", disabled.Body.String())
	}

	// The panel's provider toggle: PATCH one key-profile provider with the ETag.
	etag, _ := liveShapedFileETag(t, path)
	patch := serveLiveShaped(t, router, http.MethodPatch, "/v8/management/config/routing/key-profiles/"+liveShapedProfileKey+"/providers/claude", `{"disabled":false}`, etag)
	afterETag, after := liveShapedFileETag(t, path)
	if got := patch.Header().Get("ETag"); got != afterETag {
		t.Fatalf("PATCH ETag=%q want hash of written bytes %q", got, afterETag)
	}
	assertNoUpstreamOnlyRoots(t, after)

	loaded, errLoad := config.LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	profile := loaded.Routing.KeyProfiles[liveShapedProfileKey]
	if profile == nil || profile.Providers.Claude.Disabled || profile.Providers.Claude.Fallback.Mode != "auto" || profile.Providers.Codex.Speed != "fast" {
		t.Fatalf("patched key profile = %+v", profile)
	}
	if loaded.Routing.Providers.Claude.Fallback.Target != "api" || loaded.Routing.Providers.Codex.Speed != "fast" {
		t.Fatalf("PATCH changed shared providers: %+v", loaded.Routing.Providers)
	}

	// The routing profiles view the panel renders follows the saved config.
	out, _ := getRoutingProfiles(t, h)
	if len(out.Keys) != 1 || out.Keys[0].Key != liveShapedProfileKey {
		t.Fatalf("profile keys = %+v", out.Keys)
	}
	view := out.Keys[0].Profile
	if view.Providers.Claude.Disabled || view.Providers.Codex.Speed != "fast" || view.Selection.Tiebreak != "earliest-reset" {
		t.Fatalf("profile view = %+v", view)
	}
	if out.Shared.Providers.Claude.Fallback.Target != "api" || out.Shared.Selection.Tiebreak != "round-robin" {
		t.Fatalf("shared view = %+v", out.Shared)
	}
}
