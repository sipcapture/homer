// Copyright (C) 2025 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
)

func attackIdent() oauthLoginIdentity {
	return oauthLoginIdentity{
		Issuer:   "https://idp.example/realms/corp",
		Subject:  "attacker-sub",
		Username: "admin",
		Email:    "attacker@evil.test",
		Display:  "Attacker",
	}
}

func callOAuthLink(t *testing.T, h *AuthHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/v4/auth/oauth2/link", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	if err := h.V4OAuth2Link(c); err != nil {
		t.Fatal(err)
	}
	return rec
}

func loginScope(t *testing.T, rec *httptest.ResponseRecorder) (scope string, admin bool) {
	t.Helper()
	var resp struct {
		Data struct {
			Scope string `json:"scope"`
			User  struct {
				Admin bool `json:"admin"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json: %v body=%s", err, rec.Body.String())
	}
	return resp.Data.Scope, resp.Data.User.Admin
}

func TestOAuthUsernameCollisionDoesNotEnterAdmin(t *testing.T) {
	auth, svc := newTestAuthHandlerWithUsers(t)
	auth.oauthLink = NewOAuthLinkStore()
	ctx := context.Background()

	u, err := auth.resolveOrProvisionOAuthUser(ctx, &OAuthProvider{}, attackIdent())
	if u != nil {
		t.Fatalf("signed into %+v", u)
	}
	var link *oauthLinkRequiredError
	if !errors.As(err, &link) {
		t.Fatalf("err=%v", err)
	}
	if link.Username != "admin" || !link.AllowProvision {
		t.Fatalf("link=%+v", link)
	}
	auth.oauthLink.Put("link-token", link.pending(), time.Minute)

	rec := callOAuthLink(t, auth, `{"token":"link-token","password":"wrong"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := svc.GetUserByOAuth(ctx, link.Issuer, link.Subject); err == nil || !isMissingUser(err) {
		t.Fatalf("binding after bad password: %v", err)
	}

	rec = callOAuthLink(t, auth, `{"token":"link-token","password":"testpass"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("link: %d %s", rec.Code, rec.Body.String())
	}
	scope, admin := loginScope(t, rec)
	if scope != "admin" || !admin {
		t.Fatalf("scope=%s admin=%v", scope, admin)
	}
	linked, err := svc.GetUserByOAuth(ctx, "https://idp.example/realms/corp/", "attacker-sub")
	if err != nil || linked == nil || linked.Username != "admin" || !linked.IsAdmin {
		t.Fatalf("linked=%+v err=%v", linked, err)
	}

	// The same subject is the admin. A different subject that also claims the name admin is not.
	other, err := auth.resolveOrProvisionOAuthUser(ctx, &OAuthProvider{}, oauthLoginIdentity{
		Issuer:   link.Issuer,
		Subject:  "someone-else",
		Username: "admin",
		Email:    "other@evil.test",
		Display:  "Other",
	})
	if err != nil {
		t.Fatal(err)
	}
	if other.Username == "admin" || other.IsAdmin || other.ID == linked.ID {
		t.Fatalf("second identity took admin: %+v", other)
	}
}

func TestOAuthCreateOnCollisionDoesNotGrantAdmin(t *testing.T) {
	auth, svc := newTestAuthHandlerWithUsers(t)
	auth.oauthLink = NewOAuthLinkStore()
	ctx := context.Background()

	_, err := auth.resolveOrProvisionOAuthUser(ctx, &OAuthProvider{}, attackIdent())
	var link *oauthLinkRequiredError
	if !errors.As(err, &link) {
		t.Fatal(err)
	}
	auth.oauthLink.Put("link-token", link.pending(), time.Minute)

	rec := callOAuthLink(t, auth, `{"token":"link-token","create":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	scope, isAdmin := loginScope(t, rec)
	if scope != "user" || isAdmin {
		t.Fatalf("scope=%s admin=%v", scope, isAdmin)
	}
	created, err := svc.GetUserByOAuth(ctx, link.Issuer, link.Subject)
	if err != nil || created == nil {
		t.Fatal(err)
	}
	if created.Username == "admin" || created.IsAdmin {
		t.Fatalf("created=%+v", created)
	}
	admin, err := svc.GetUserByUsername(ctx, "admin")
	if err != nil || admin.OAuthSubject != "" || !admin.IsAdmin {
		t.Fatalf("admin row changed: %+v err=%v", admin, err)
	}
}

func TestOAuthSkipAutoProvisionRejectsCreate(t *testing.T) {
	auth, svc := newTestAuthHandlerWithUsers(t)
	auth.oauthLink = NewOAuthLinkStore()
	ctx := context.Background()
	p := &OAuthProvider{SkipAutoProvision: true}

	_, err := auth.resolveOrProvisionOAuthUser(ctx, p, attackIdent())
	var link *oauthLinkRequiredError
	if !errors.As(err, &link) || link.AllowProvision {
		t.Fatalf("err=%v link=%+v", err, link)
	}
	auth.oauthLink.Put("link-token", link.pending(), time.Minute)
	rec := callOAuthLink(t, auth, `{"token":"link-token","create":true}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := svc.GetUserByOAuth(ctx, link.Issuer, link.Subject); !isMissingUser(err) {
		t.Fatalf("unexpected bind: %v", err)
	}

	_, err = auth.resolveOrProvisionOAuthUser(ctx, p, oauthLoginIdentity{
		Issuer:   "https://idp.example/realms/corp",
		Subject:  "carol-sub",
		Username: "carol",
		Email:    "carol@example.com",
	})
	if err == nil || !strings.Contains(err.Error(), "not linked") {
		t.Fatalf("err=%v", err)
	}
}

func TestOAuthEmailLinkSkipsAdminAndUnverified(t *testing.T) {
	auth, svc := newTestAuthHandlerWithUsers(t)
	ctx := context.Background()
	if _, err := svc.CreateUser(ctx, "bob", "bob-password", "bob@example.com", "Bob", false, true); err != nil {
		t.Fatal(err)
	}
	p := &OAuthProvider{LinkByEmail: true}

	u, err := auth.resolveOrProvisionOAuthUser(ctx, p, oauthLoginIdentity{
		Issuer:        "https://idp.example/realms/corp",
		Subject:       "mail-admin",
		Username:      "admin",
		Email:         "admin@example.com",
		EmailVerified: true,
	})
	var link *oauthLinkRequiredError
	if u != nil || !errors.As(err, &link) {
		t.Fatalf("admin email link: user=%+v err=%v", u, err)
	}

	u, err = auth.resolveOrProvisionOAuthUser(ctx, p, oauthLoginIdentity{
		Issuer:        "https://idp.example/realms/corp",
		Subject:       "bob-sub",
		Username:      "not-bob",
		Email:         "bob@example.com",
		EmailVerified: true,
	})
	if err != nil || u == nil || u.Username != "bob" || u.IsAdmin || u.OAuthSubject != "bob-sub" {
		t.Fatalf("bob=%+v err=%v", u, err)
	}

	u, err = auth.resolveOrProvisionOAuthUser(ctx, p, oauthLoginIdentity{
		Issuer:        "https://idp.example/realms/corp",
		Subject:       "unverified",
		Username:      "carol",
		Email:         "bob@example.com",
		EmailVerified: false,
	})
	if err != nil || u == nil || u.Username != "carol" || u.Email != "" {
		t.Fatalf("unverified=%+v err=%v", u, err)
	}
	bob, err := svc.GetUserByUsername(ctx, "bob")
	if err != nil || bob.OAuthSubject != "bob-sub" {
		t.Fatalf("bob rebound: %+v err=%v", bob, err)
	}
}

func TestOAuthNewUserIsNotAdmin(t *testing.T) {
	auth, _ := newTestAuthHandlerWithUsers(t)
	u, err := auth.resolveOrProvisionOAuthUser(context.Background(), &OAuthProvider{}, oauthLoginIdentity{
		Issuer:   "https://idp.example/realms/corp",
		Subject:  "carol-sub",
		Username: "carol",
		Email:    "carol@example.com",
		Display:  "Carol",
	})
	if err != nil || u == nil || u.Username != "carol" || u.IsAdmin || u.OAuthSubject != "carol-sub" {
		t.Fatalf("user=%+v err=%v", u, err)
	}
}

func TestOAuthLinkTokenIsNotASession(t *testing.T) {
	auth, _ := newTestAuthHandlerWithUsers(t)
	auth.oauthLink = NewOAuthLinkStore()
	auth.oneTimeStore = NewOneTimeTokenStore()
	auth.oauthLink.Put("link-token", oauthLinkPending{
		Username: "admin",
		Issuer:   "https://idp.example/realms/corp",
		Subject:  "attacker-sub",
	}, time.Minute)

	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/v4/auth/oauth2/token", strings.NewReader(`{"token":"link-token"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	if err := auth.V4OAuth2TokenExchange(c); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}
