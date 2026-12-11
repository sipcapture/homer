// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/services"
)

// APITokenRole is what the FlightSQL proxy asks about a token it was sent.
func TestAPITokenRole(t *testing.T) {
	db, err := services.OpenSettingsDB(filepath.Join(t.TempDir(), "settings.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := services.EnsureSettingsSchema(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	users := services.NewUserService(db)
	adminID, err := users.CreateUser(ctx, "root", "a-long-password-1", "root@example.com", "Root", true, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := users.CreateUser(ctx, "viewer", "a-long-password-2", "viewer@example.com", "Viewer", false, true); err != nil {
		t.Fatal(err)
	}

	tokens := services.NewAuthTokenService(db)
	create := func(username, group, expire string) string {
		t.Helper()
		object, _ := json.Marshal(map[string]string{"username": username, "user_group": group})
		item, err := tokens.Create(ctx, services.AuthTokenItem{
			CreatorGUID: username, Name: username + " token", UserObject: object, Active: true, ExpireDate: expire,
		})
		if err != nil {
			t.Fatal(err)
		}
		return item.Token
	}
	adminToken := create("root", "admin", "2099-01-01T00:00:00Z")
	userToken := create("viewer", "user", "2099-01-01T00:00:00Z")
	expiredToken := create("root", "admin", "2020-01-01T00:00:00Z")

	h := &AuthHandler{
		userService:  users,
		authTokenSvc: tokens,
		apiSettings:  config.APISettingsConfig{EnableTokenAccess: true},
	}

	check := func(name, raw string, wantAdmin, wantOK bool) {
		t.Helper()
		admin, ok := h.APITokenRole(ctx, raw)
		if admin != wantAdmin || ok != wantOK {
			t.Errorf("%s: admin=%v ok=%v, want admin=%v ok=%v", name, admin, ok, wantAdmin, wantOK)
		}
	}
	check("token of an administrator", adminToken, true, true)
	check("token of a user", userToken, false, true)
	check("expired token", expiredToken, false, false)
	check("unknown token", "no-such-token", false, false)
	check("empty token", "", false, false)
	check("quote in a token", "x' OR '1'='1", false, false)

	// A disabled account takes its tokens with it.
	inactive := false
	if _, err := users.UpdateUser(ctx, adminID, nil, nil, nil, nil, &inactive); err != nil {
		t.Fatal(err)
	}
	check("token of a disabled administrator", adminToken, false, false)

	// Without api_settings.enable_token_access no API token is accepted, as
	// for the Auth-Token header.
	h.apiSettings.EnableTokenAccess = false
	check("token access disabled", userToken, false, false)
}

func TestProfileTellsTheUIWhoMaySendRawSQL(t *testing.T) {
	h, _ := newTestAuthHandlerWithUsers(t)
	rawSQL := func(admin bool) bool {
		t.Helper()
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/api/v4/me", nil), rec)
		setJWTOnContext(t, c, h, "admin", admin)
		if err := h.V4GetMe(c); err != nil {
			t.Fatal(err)
		}
		var body struct {
			Data map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		value, present := body.Data["raw_sql"].(bool)
		if !present {
			t.Fatalf("raw_sql is missing from the profile: %s", rec.Body.String())
		}
		return value
	}

	if rawSQL(false) {
		t.Error("a user is told it may send raw SQL")
	}
	if !rawSQL(true) {
		t.Error("an administrator is told it may not send raw SQL")
	}
	h.SetRawSQLAccess("all")
	if !rawSQL(false) {
		t.Error("raw_sql=all: a user is told it may not send raw SQL")
	}
}
