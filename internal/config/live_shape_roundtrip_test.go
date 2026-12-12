package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// testdata/live-shaped-v8.yaml mirrors the layout of a production v8 config
// that uses the fork routing keys: four-space indentation, explicit nulls, a
// shared profile plus a key profile with a disabled provider, an API-key
// fallback, and an archived comment line. All values are fake.
const liveShapedConfigFixture = "testdata/live-shaped-v8.yaml"

func writeLiveShapedConfig(t *testing.T) (string, []byte) {
	t.Helper()
	raw, err := os.ReadFile(liveShapedConfigFixture)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path, raw
}

func readConfigFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	return data
}

// decodeConfigTree decodes a config document into plain values, so two
// documents can be compared regardless of indentation and key order.
func decodeConfigTree(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var tree map[string]any
	if err := yaml.Unmarshal(data, &tree); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	return tree
}

// assertNoRollbackBlockingRoots fails when a write added a section the
// pre-merge binary does not know. Its strict decoder would reject the file
// on rollback.
func assertNoRollbackBlockingRoots(t *testing.T, data []byte) {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse saved config: %v", err)
	}
	for _, path := range []string{"google-ultra", "meta", "oauth.providers.google-ultra", "oauth.providers.meta"} {
		if yamlPath(doc.Content[0], path) != nil {
			t.Fatalf("written config gained %s:\n%s", path, data)
		}
	}
}

func TestLiveShapedConfigKeepsForkRoutingKeys(t *testing.T) {
	path, _ := writeLiveShapedConfig(t)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	shared := cfg.Routing.Providers
	if shared.Codex.Speed != "fast" || shared.Codex.Mode != "subscription" {
		t.Fatalf("shared codex routing = %+v", shared.Codex)
	}
	if shared.Claude.APICredential != "mini-claude" || shared.Claude.Fallback.Target != "api" || len(shared.Claude.Fallback.Mappings) != 3 {
		t.Fatalf("shared claude routing = %+v", shared.Claude)
	}
	if cfg.Routing.Selection.Primary != "reserves" || cfg.Routing.Selection.Tiebreak != "round-robin" {
		t.Fatalf("shared selection = %+v", cfg.Routing.Selection)
	}
	profile, ok := cfg.Routing.KeyProfiles["sk-profile-client-key"]
	if !ok {
		t.Fatalf("key profile missing: %+v", cfg.Routing.KeyProfiles)
	}
	if !profile.Providers.Claude.Disabled || profile.Providers.Codex.Speed != "fast" {
		t.Fatalf("key profile providers = %+v", profile.Providers)
	}
	if profile.Selection.Tiebreak != "earliest-reset" || !profile.SessionAffinity {
		t.Fatalf("key profile = %+v", profile)
	}
}

// The first load persists upstream's stable server.server-id. That write must
// change nothing else, and later loads must leave the file alone.
func TestLiveShapedConfigStartupOnlyPersistsServerID(t *testing.T) {
	path, raw := writeLiveShapedConfig(t)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	started := readConfigFile(t, path)
	assertNoRollbackBlockingRoots(t, started)

	tree := decodeConfigTree(t, started)
	server, _ := tree["server"].(map[string]any)
	if server["server-id"] != cfg.ServerID || cfg.ServerID == "" {
		t.Fatalf("persisted server-id = %v, runtime = %q", server["server-id"], cfg.ServerID)
	}
	delete(server, "server-id")
	if want := decodeConfigTree(t, raw); !reflect.DeepEqual(tree, want) {
		t.Fatalf("startup rewrite changed more than server-id:\n%s", started)
	}
	if !strings.Contains(string(started), "# oauth.providers.codex.fast-mode: true") {
		t.Fatalf("startup rewrite dropped the archived comment:\n%s", started)
	}

	again, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("second LoadConfig: %v", err)
	}
	if string(readConfigFile(t, path)) != string(started) || again.ServerID != cfg.ServerID {
		t.Fatal("second load rewrote the config or changed the server-id")
	}
}

// pruneNulls drops null values and the mappings they leave empty: the
// config treats an explicit null like an absent key.
func pruneNulls(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if pruned := pruneNulls(child); pruned == nil {
				delete(typed, key)
			} else {
				typed[key] = pruned
			}
		}
		if len(typed) == 0 {
			return nil
		}
	case []any:
		for i, child := range typed {
			typed[i] = pruneNulls(child)
		}
	}
	return value
}

// An unchanged save (any management endpoint that edits one field) must keep
// every value of the started config and reach a fixed point.
func TestLiveShapedConfigUnchangedSaveKeepsConfig(t *testing.T) {
	path, _ := writeLiveShapedConfig(t)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	started := readConfigFile(t, path)
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatalf("SaveConfigPreserveComments: %v", err)
	}
	saved := readConfigFile(t, path)
	assertNoRollbackBlockingRoots(t, saved)
	want := decodeConfigTree(t, started)
	// Key-profile provider fields are omitempty, so the save drops this
	// explicit default; the shared providers block keeps it.
	profile := want["routing"].(map[string]any)["key-profiles"].(map[string]any)["sk-profile-client-key"].(map[string]any)
	delete(profile["providers"].(map[string]any)["codex"].(map[string]any), "ignore-client-tier")
	if got := pruneNulls(decodeConfigTree(t, saved)); !reflect.DeepEqual(got, pruneNulls(want)) {
		t.Fatalf("unchanged save changed config values:\n%s", saved)
	}
	if !strings.Contains(string(saved), "# oauth.providers.codex.fast-mode: true") {
		t.Fatalf("save dropped the archived comment:\n%s", saved)
	}

	reloaded, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("reload saved config: %v", err)
	}
	if err = SaveConfigPreserveComments(path, reloaded); err != nil {
		t.Fatalf("second SaveConfigPreserveComments: %v", err)
	}
	if string(readConfigFile(t, path)) != string(saved) {
		t.Fatalf("second unchanged save rewrote the config:\n%s", readConfigFile(t, path))
	}
}

func TestLiveShapedConfigEditSaveAddsNoUpstreamRoots(t *testing.T) {
	path, _ := writeLiveShapedConfig(t)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	// A panel edit of a key profile goes through the same save path.
	profile := cfg.Routing.KeyProfiles["sk-profile-client-key"]
	profile.Providers.Claude.Disabled = false
	cfg.Routing.KeyProfiles["sk-profile-client-key"] = profile
	cfg.Port = 8318
	if err = SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatalf("SaveConfigPreserveComments: %v", err)
	}
	saved := readConfigFile(t, path)
	assertNoRollbackBlockingRoots(t, saved)
	if !strings.Contains(string(saved), "# oauth.providers.codex.fast-mode: true") {
		t.Fatalf("save dropped the archived comment:\n%s", saved)
	}
	reloaded, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("reload saved config: %v", err)
	}
	if reloaded.Port != 8318 || reloaded.Routing.KeyProfiles["sk-profile-client-key"].Providers.Claude.Disabled {
		t.Fatalf("edit not persisted: port=%d profile=%+v", reloaded.Port, reloaded.Routing.KeyProfiles["sk-profile-client-key"].Providers.Claude)
	}
	if reloaded.Routing.Providers.Claude.Fallback.Target != "api" || reloaded.Routing.Providers.Codex.Speed != "fast" {
		t.Fatalf("save lost shared provider routing: %+v", reloaded.Routing.Providers)
	}
}
