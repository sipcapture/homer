// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package coordinator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/handlers"
	"github.com/sipcapture/homer-core/src/coordinator/services"
)

// GHSA-gvmg-56c5-x54w: GET /api/v4/mappings/reset ran with the admin session
// cookie and skipped the CSRF check, so a cross-site navigation wiped
// mapping_schema. The route must be POST, a cookie GET must not reset, and a
// cross-site cookie POST must be rejected.
func TestMappingsResetRejectsCookieCSRF(t *testing.T) {
	const secret = "test-secret-at-least-32-bytes-long!!"
	dir := t.TempDir()
	cfg := &config.CoordinatorConfig{
		Enable:         true,
		SettingsDBPath: filepath.Join(dir, "settings.duckdb"),
		JWT:            config.JWTConfig{Secret: secret},
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if c.settingsDB != nil {
			_ = c.settingsDB.Close()
		}
	})

	var post, get bool
	for _, r := range c.echo.Routes() {
		if r.Path != "/api/v4/mappings/reset" {
			continue
		}
		switch r.Method {
		case http.MethodPost:
			post = true
		case http.MethodGet:
			get = true
		}
	}
	if !post || get {
		t.Fatalf("mappings reset route: post=%v get=%v", post, get)
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, &handlers.JWTClaims{
		Username: "admin",
		Admin:    true,
	})
	signed, err := token.SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}

	const guid = "custom-mapping-guid-csrf"
	svc := services.NewMappingService(c.settingsDB)
	ctx := context.Background()
	if _, err := svc.CreateMapping(ctx, services.MappingSchema{
		GUID:           guid,
		Profile:        "custom",
		HepID:          99,
		HepAlias:       "TEST",
		CreateIndex:    []byte(`{}`),
		CorrelationMap: []byte(`[]`),
		FieldsMapping:  []byte(`[]`),
		FieldsSettings: []byte(`{}`),
		SchemaMapping:  []byte(`{}`),
		SchemaSettings: []byte(`{}`),
	}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}

	rec := doMappingsReset(c, http.MethodGet, signed, "", "https://evil.example/wipe")
	if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `"message":"reset"`) {
		t.Fatalf("cookie GET reset mappings: %d %s", rec.Code, rec.Body.String())
	}
	if !mappingExists(t, svc, guid) {
		t.Fatal("cookie GET removed the custom mapping")
	}

	rec = doMappingsReset(c, http.MethodPost, signed, "https://evil.example", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site cookie POST: got %d want 403 body=%s", rec.Code, rec.Body.String())
	}
	if !mappingExists(t, svc, guid) {
		t.Fatal("cross-site cookie POST removed the custom mapping")
	}

	rec = doMappingsReset(c, http.MethodPost, signed, "http://homer.example", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("same-origin cookie POST: got %d want 200 body=%s", rec.Code, rec.Body.String())
	}
	if mappingExists(t, svc, guid) {
		t.Fatal("same-origin cookie POST left the custom mapping in place")
	}

	// Bearer clients are not browsers. They must keep working without Origin.
	const bearerGUID = "custom-mapping-guid-bearer"
	if _, err := svc.CreateMapping(ctx, services.MappingSchema{
		GUID:           bearerGUID,
		Profile:        "custom-bearer",
		HepID:          98,
		HepAlias:       "TEST",
		CreateIndex:    []byte(`{}`),
		CorrelationMap: []byte(`[]`),
		FieldsMapping:  []byte(`[]`),
		FieldsSettings: []byte(`{}`),
		SchemaMapping:  []byte(`{}`),
		SchemaSettings: []byte(`{}`),
	}); err != nil {
		t.Fatalf("CreateMapping bearer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://homer.example/api/v4/mappings/reset", strings.NewReader(`{}`))
	req.Host = "homer.example"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+signed)
	rec = httptest.NewRecorder()
	c.echo.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer POST: got %d want 200 body=%s", rec.Code, rec.Body.String())
	}
	if mappingExists(t, svc, bearerGUID) {
		t.Fatal("bearer POST left the custom mapping in place")
	}
}

func doMappingsReset(c *Coordinator, method, token, origin, referer string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if method == http.MethodPost {
		body = strings.NewReader(`{}`)
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, "http://homer.example/api/v4/mappings/reset", body)
	req.Host = "homer.example"
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "homer_session", Value: token})
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	rec := httptest.NewRecorder()
	c.echo.ServeHTTP(rec, req)
	return rec
}

func mappingExists(t *testing.T, svc *services.MappingService, guid string) bool {
	t.Helper()
	got, err := svc.GetMappingByGUID(context.Background(), guid)
	if err != nil {
		t.Fatalf("GetMappingByGUID: %v", err)
	}
	return got != nil
}
