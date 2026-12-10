// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package coordinator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/services"
)

const oauthFlowCookie = "homer_oauth_flow"

// fakeIdP answers the token and userinfo calls of the authorization code flow.
// Every login is the same IdP account; preferredUsername is what it calls itself.
type fakeIdP struct {
	srv               *httptest.Server
	preferredUsername string
	tokenCalls        atomic.Int32
}

func newFakeIdP(t *testing.T, preferredUsername string) *fakeIdP {
	t.Helper()
	idp := &fakeIdP{preferredUsername: preferredUsername}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		idp.tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"sub":                "idp-account-sub",
			"preferred_username": idp.preferredUsername,
			"email":              "idp-account@example.com",
		})
	})
	idp.srv = httptest.NewServer(mux)
	t.Cleanup(idp.srv.Close)
	return idp
}

func newOAuthTestCoordinator(t *testing.T, idp *fakeIdP, binding *bool) *Coordinator {
	t.Helper()
	cfg := &config.CoordinatorConfig{
		Enable:         true,
		SettingsDBPath: filepath.Join(t.TempDir(), "settings.duckdb"),
		JWT: config.JWTConfig{
			Secret:              "test-secret-at-least-32-bytes-long!!",
			OAuthBrowserBinding: binding,
		},
		OAuth2Provider: &config.OAuthProviderConfig{
			Enable:      true,
			Name:        "idp",
			ClientID:    "homer",
			AuthURL:     idp.srv.URL + "/auth",
			TokenURL:    idp.srv.URL + "/token",
			ProfileURL:  idp.srv.URL + "/userinfo",
			RedirectURL: "http://homer.example/api/v4/auth/oauth2/idp/callback",
			Issuer:      idp.srv.URL,
			UsePKCE:     true,
		},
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
	return c
}

// testBrowser keeps cookies between requests, like one browser profile.
type testBrowser struct {
	c       *Coordinator
	cookies map[string]string
}

func newTestBrowser(c *Coordinator) *testBrowser {
	return &testBrowser{c: c, cookies: map[string]string{}}
}

func (b *testBrowser) do(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://homer.example"+target, strings.NewReader(body))
	req.Host = "homer.example"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://homer.example")
	}
	for name, value := range b.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	rec := httptest.NewRecorder()
	b.c.echo.ServeHTTP(rec, req)
	for _, ck := range rec.Result().Cookies() {
		if ck.MaxAge < 0 {
			delete(b.cookies, ck.Name)
			continue
		}
		b.cookies[ck.Name] = ck.Value
	}
	return rec
}

// startLogin follows the login button and returns the state sent to the IdP.
func (b *testBrowser) startLogin(t *testing.T) string {
	t.Helper()
	rec := b.do(http.MethodGet, "/api/v4/auth/oauth2/idp/redirect", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("redirect: %d %s", rec.Code, rec.Body.String())
	}
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := u.Query().Get("state")
	if state == "" {
		t.Fatalf("no state in %s", u)
	}
	return state
}

// callback is the IdP sending the browser back. It returns the query of the
// page the coordinator redirects to (empty when it answered without a redirect).
func (b *testBrowser) callback(t *testing.T, state string) (*httptest.ResponseRecorder, url.Values) {
	t.Helper()
	rec := b.do(http.MethodGet, "/api/v4/auth/oauth2/idp/callback?code=idp-code&state="+url.QueryEscape(state), "")
	if rec.Code != http.StatusFound {
		return rec, url.Values{}
	}
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return rec, u.Query()
}

func (b *testBrowser) exchange(token string) *httptest.ResponseRecorder {
	return b.do(http.MethodPost, "/api/v4/auth/oauth2/token", `{"token":"`+token+`"}`)
}

// The state, the one-time token and the link token were valid for whoever
// presented them. A login started and authenticated by one person could be
// finished in another person's browser by sending them the callback URL or the
// page URL the callback redirects to.
func TestOAuthLoginIsBoundToTheBrowserThatStartedIt(t *testing.T) {
	idp := newFakeIdP(t, "mallory")
	c := newOAuthTestCoordinator(t, idp, nil)

	t.Run("flow cookie is HttpOnly, Lax and scoped to the OAuth endpoints", func(t *testing.T) {
		rec := newTestBrowser(c).do(http.MethodGet, "/api/v4/auth/oauth2/idp/redirect", "")
		var flow *http.Cookie
		for _, ck := range rec.Result().Cookies() {
			if ck.Name == oauthFlowCookie {
				flow = ck
			}
		}
		if flow == nil {
			t.Fatalf("redirect set no %s cookie: %v", oauthFlowCookie, rec.Header())
		}
		if !flow.HttpOnly || flow.SameSite != http.SameSiteLaxMode || flow.Path != "/api/v4/auth/oauth2" || flow.MaxAge <= 0 || len(flow.Value) != 64 {
			t.Fatalf("flow cookie attributes: %+v", flow)
		}
	})

	t.Run("the same browser logs in", func(t *testing.T) {
		user := newTestBrowser(c)
		_, page := user.callback(t, user.startLogin(t))
		token := page.Get("token")
		if token == "" {
			t.Fatalf("callback gave no one-time token: %v", page)
		}
		rec := user.exchange(token)
		if rec.Code != http.StatusCreated {
			t.Fatalf("exchange: %d %s", rec.Code, rec.Body.String())
		}
		if user.cookies["homer_session"] == "" {
			t.Fatal("no session cookie after exchange")
		}
	})

	t.Run("a callback URL sent to another browser is refused", func(t *testing.T) {
		sender, victim := newTestBrowser(c), newTestBrowser(c)
		state := sender.startLogin(t)
		before := idp.tokenCalls.Load()

		rec, page := victim.callback(t, state)
		if page.Get("token") != "" || page.Get("oauth_link") != "" {
			t.Fatalf("victim browser completed the sender's login: %d %v", rec.Code, page)
		}
		if page.Get("oauth_error") == "" {
			t.Fatalf("victim got no explanation: %d %s", rec.Code, rec.Body.String())
		}
		if got := idp.tokenCalls.Load(); got != before {
			t.Fatal("authorization code was exchanged for a browser that did not start the login")
		}
		if victim.cookies["homer_session"] != "" {
			t.Fatal("victim received a session")
		}
		// The state is spent, so the URL is useless afterwards as well.
		if rec, page = sender.callback(t, state); page.Get("token") != "" {
			t.Fatalf("state was reusable after a refused callback: %d", rec.Code)
		}
	})

	t.Run("a browser with its own pending login cannot finish another one", func(t *testing.T) {
		sender, victim := newTestBrowser(c), newTestBrowser(c)
		state := sender.startLogin(t)
		victim.startLogin(t)
		if _, page := victim.callback(t, state); page.Get("token") != "" {
			t.Fatal("flow cookie of one login accepted for another browser's state")
		}
	})

	t.Run("a one-time token sent to another browser is refused and spent", func(t *testing.T) {
		sender, victim := newTestBrowser(c), newTestBrowser(c)
		_, page := sender.callback(t, sender.startLogin(t))
		token := page.Get("token")
		if token == "" {
			t.Fatalf("no token: %v", page)
		}
		if rec := victim.exchange(token); rec.Code != http.StatusUnauthorized {
			t.Fatalf("victim exchanged the sender's token: %d %s", rec.Code, rec.Body.String())
		}
		if victim.cookies["homer_session"] != "" {
			t.Fatal("victim received a session")
		}
		if rec := sender.exchange(token); rec.Code != http.StatusUnauthorized {
			t.Fatalf("token survived a refused exchange: %d", rec.Code)
		}
	})

	t.Run("logins started in two tabs both finish", func(t *testing.T) {
		user := newTestBrowser(c)
		first := user.startLogin(t)
		flow := user.cookies[oauthFlowCookie]
		second := user.startLogin(t)
		if user.cookies[oauthFlowCookie] != flow {
			t.Fatal("second tab replaced the flow cookie of the first")
		}
		for _, state := range []string{first, second} {
			_, page := user.callback(t, state)
			if rec := user.exchange(page.Get("token")); rec.Code != http.StatusCreated {
				t.Fatalf("tab login failed: %d %s", rec.Code, rec.Body.String())
			}
		}
	})
}

// The link step is the dangerous handoff. The IdP account is named like an
// existing local user, so the callback asks for that user's password. Sent to
// the real owner of the account, the genuine Homer login page collected the
// password and bound the sender's IdP identity to the local administrator.
func TestOAuthLinkTokenIsBoundToTheBrowserThatSignedIn(t *testing.T) {
	idp := newFakeIdP(t, "admin")
	c := newOAuthTestCoordinator(t, idp, nil)
	users := services.NewUserService(c.settingsDB)
	ctx := context.Background()
	const password = "local-admin-password"
	if _, err := users.CreateUser(ctx, "admin", password, "admin@example.com", "Admin", true, true); err != nil {
		t.Fatal(err)
	}

	sender, victim := newTestBrowser(c), newTestBrowser(c)
	_, page := sender.callback(t, sender.startLogin(t))
	link := page.Get("oauth_link")
	if link == "" || page.Get("oauth_account") != "admin" {
		t.Fatalf("callback did not ask to link admin: %v", page)
	}
	body := `{"token":"` + link + `","password":"` + password + `"}`

	rec := victim.do(http.MethodPost, "/api/v4/auth/oauth2/link", body)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("link accepted from a browser that did not sign in at the IdP: %d %s", rec.Code, rec.Body.String())
	}
	admin, err := users.GetUserByUsername(ctx, "admin")
	if err != nil || admin == nil {
		t.Fatalf("admin lookup: %v", err)
	}
	if admin.OAuthSubject != "" || admin.OAuthIssuer != "" {
		t.Fatalf("IdP identity was bound to the local admin: %q %q", admin.OAuthIssuer, admin.OAuthSubject)
	}
	if victim.cookies["homer_session"] != "" {
		t.Fatal("victim received a session")
	}

	// The owner of the account who signs in at the IdP in their own browser
	// still links it.
	rec = sender.do(http.MethodPost, "/api/v4/auth/oauth2/link", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("link from the browser that signed in: %d %s", rec.Code, rec.Body.String())
	}
	if admin, err = users.GetUserByUsername(ctx, "admin"); err != nil || admin == nil || admin.OAuthSubject != "idp-account-sub" {
		t.Fatalf("identity not bound after a valid link: %+v %v", admin, err)
	}
}

// Deployments that serve the redirect and the IdP redirect_url under different
// hostnames cannot carry a cookie through the login and turn the check off.
func TestOAuthBrowserBindingCanBeDisabled(t *testing.T) {
	idp := newFakeIdP(t, "mallory")
	off := false
	c := newOAuthTestCoordinator(t, idp, &off)

	starter, finisher := newTestBrowser(c), newTestBrowser(c)
	state := starter.startLogin(t)
	if starter.cookies[oauthFlowCookie] != "" {
		t.Fatal("flow cookie set although the binding is disabled")
	}
	_, page := finisher.callback(t, state)
	if rec := finisher.exchange(page.Get("token")); rec.Code != http.StatusCreated {
		t.Fatalf("login with the binding disabled: %d %s", rec.Code, rec.Body.String())
	}
}
