// Copyright (C) 2025 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestResolveOAuthClientRedirect_relativeOnlyWithoutCallback(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/cb?redirect_uri=/login", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	u, err := resolveOAuthClientRedirect(c, &OAuthProvider{})
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/login" {
		t.Fatalf("path: got %q", u.Path)
	}
}

func TestResolveOAuthClientRedirect_rejectsExternalWithoutCallback(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/cb?redirect_uri=https://evil.example/steal", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	_, err := resolveOAuthClientRedirect(c, &OAuthProvider{})
	if err == nil {
		t.Fatal("expected error for external redirect")
	}
}

func TestResolveOAuthClientRedirect_allowsConfiguredOrigin(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/cb", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	provider := &OAuthProvider{CallbackURL: "https://homer.example/app/oauth"}
	u, err := resolveOAuthClientRedirect(c, provider)
	if err != nil {
		t.Fatal(err)
	}
	if u.String() != provider.CallbackURL {
		t.Fatalf("got %q", u.String())
	}
}

func TestOAuthErrorClientRedirect_ignoresRedirectURI(t *testing.T) {
	provider := &OAuthProvider{CallbackURL: "https://homer.example/app/oauth"}
	u, err := oauthErrorClientRedirect(provider)
	if err != nil {
		t.Fatal(err)
	}
	if u.String() != provider.CallbackURL {
		t.Fatalf("got %q", u.String())
	}
}

func TestOAuthErrorClientRedirect_defaultPathWithoutCallback(t *testing.T) {
	u, err := oauthErrorClientRedirect(&OAuthProvider{})
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/" {
		t.Fatalf("path: got %q", u.Path)
	}
}

func TestResolveOAuthClientRedirect_rejectsBackslashHost(t *testing.T) {
	_, err := resolveOAuthClientRedirect(redirectContext(`/\evil.example`), &OAuthProvider{})
	if err == nil {
		t.Fatal("expected error for backslash redirect")
	}
}

func TestResolveOAuthClientRedirect_rejectsSchemeAndProtocolRelative(t *testing.T) {
	for _, raw := range []string{"//evil.example", "javascript:alert(1)", `\\evil.example`} {
		if _, err := resolveOAuthClientRedirect(redirectContext(raw), &OAuthProvider{}); err == nil {
			t.Fatalf("expected error for %q", raw)
		}
	}
}

func TestResolveOAuthClientRedirect_callbackIgnoresRedirectURI(t *testing.T) {
	provider := &OAuthProvider{CallbackURL: "https://homer.example/app/oauth"}
	u, err := resolveOAuthClientRedirect(redirectContext("https://evil.example/steal"), provider)
	if err != nil {
		t.Fatal(err)
	}
	if u.String() != provider.CallbackURL {
		t.Fatalf("got %q", u.String())
	}
}

func redirectContext(redirectURI string) echo.Context {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/cb", nil)
	q := req.URL.Query()
	q.Set("redirect_uri", redirectURI)
	req.URL.RawQuery = q.Encode()
	return e.NewContext(req, httptest.NewRecorder())
}

func TestIsLocalURL(t *testing.T) {
	if !isLocalURL("/login") || !isLocalURL("/") {
		t.Fatal("expected local paths")
	}
	for _, raw := range []string{"", "//evil.example", `/\evil.example`, "https://evil.example", "javascript:alert(1)"} {
		if isLocalURL(raw) {
			t.Fatalf("expected reject %q", raw)
		}
	}
}
