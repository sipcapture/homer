package config

import (
	"path/filepath"
	"testing"
)

// coordinator.jwt.oauth_browser_binding is unset by default (the coordinator
// treats that as on) and can be turned off from the file or the environment.
func TestLoadOAuthBrowserBinding(t *testing.T) {
	load := func(t *testing.T, body string) *bool {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("HOMER_COORDINATOR_SETTINGS_DB_PATH", filepath.Join(dir, "settings.duckdb"))
		t.Setenv("HOMER_NODE_DUCKLAKE_CATALOG_PATH", filepath.Join(dir, "homer_catalog.sqlite"))
		cfg, err := Load(writeTmpConfig(t, body))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return cfg.Coordinator.JWT.OAuthBrowserBinding
	}

	t.Run("unset", func(t *testing.T) {
		if got := load(t, `{}`); got != nil {
			t.Fatalf("OAuthBrowserBinding = %v, want unset", *got)
		}
	})
	t.Run("file", func(t *testing.T) {
		got := load(t, `{"coordinator":{"jwt":{"oauth_browser_binding":false}}}`)
		if got == nil || *got {
			t.Fatalf("OAuthBrowserBinding = %v, want false", got)
		}
	})
	t.Run("env", func(t *testing.T) {
		t.Setenv("HOMER_COORDINATOR_JWT_OAUTH_BROWSER_BINDING", "false")
		got := load(t, `{}`)
		if got == nil || *got {
			t.Fatalf("OAuthBrowserBinding = %v, want false", got)
		}
	})
}
