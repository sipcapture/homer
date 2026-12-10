package config

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// coordinator.auth.login_max_failures is 0 by default (the coordinator then
// uses its built-in limit) and can be set from the file or the environment.
func TestLoadLoginMaxFailures(t *testing.T) {
	load := func(t *testing.T, body string) AuthConfig {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("HOMER_COORDINATOR_SETTINGS_DB_PATH", filepath.Join(dir, "settings.duckdb"))
		t.Setenv("HOMER_NODE_DUCKLAKE_CATALOG_PATH", filepath.Join(dir, "homer_catalog.sqlite"))
		cfg, err := Load(writeTmpConfig(t, body))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return cfg.Coordinator.Auth
	}

	t.Run("unset", func(t *testing.T) {
		if got := load(t, `{}`).LoginMaxFailures; got != 0 {
			t.Fatalf("LoginMaxFailures = %d, want 0", got)
		}
	})
	t.Run("file", func(t *testing.T) {
		auth := load(t, `{"coordinator":{"auth":{"type":"internal","login_max_failures":25}}}`)
		if auth.LoginMaxFailures != 25 {
			t.Fatalf("LoginMaxFailures = %d, want 25", auth.LoginMaxFailures)
		}
		// The value survives being written back, in both shapes of the section.
		for _, a := range []AuthConfig{auth, {Type: "ldap", LoginMaxFailures: -1}} {
			b, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			var back struct {
				LoginMaxFailures int `json:"login_max_failures"`
			}
			if err := json.Unmarshal(b, &back); err != nil || back.LoginMaxFailures != a.LoginMaxFailures {
				t.Fatalf("marshal %+v: got %s (%v)", a, b, err)
			}
		}
	})
	t.Run("env", func(t *testing.T) {
		t.Setenv("HOMER_COORDINATOR_AUTH_LOGIN_MAX_FAILURES", "-1")
		if got := load(t, `{}`).LoginMaxFailures; got != -1 {
			t.Fatalf("LoginMaxFailures = %d, want -1", got)
		}
	})
}
