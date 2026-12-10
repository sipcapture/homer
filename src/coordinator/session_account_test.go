// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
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

const accountTestSecret = "test-secret-at-least-32-bytes-long!!"

// accountTest drives the full router of a coordinator that has one local
// administrator and accepts Auth-Token API tokens.
type accountTest struct {
	t     *testing.T
	c     *Coordinator
	admin string
}

func newAccountTest(t *testing.T) *accountTest {
	t.Helper()
	c, err := New(&config.CoordinatorConfig{
		Enable:         true,
		SettingsDBPath: filepath.Join(t.TempDir(), "settings.duckdb"),
		JWT:            config.JWTConfig{Secret: accountTestSecret, ExpireHours: 1},
		APISettings:    config.APISettingsConfig{EnableTokenAccess: true},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if c.settingsDB != nil {
			_ = c.settingsDB.Close()
		}
	})
	a := &accountTest{t: t, c: c}
	a.admin = newTestAdminSession(t, c, accountTestSecret)
	return a
}

// in returns the same coordinator reporting to a subtest.
func (a *accountTest) in(t *testing.T) *accountTest {
	return &accountTest{t: t, c: a.c, admin: a.admin}
}

type credential struct {
	bearer   string
	apiToken string
}

func (a *accountTest) do(method, path, body string, cred credential) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cred.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+cred.bearer)
	}
	if cred.apiToken != "" {
		req.Header.Set("Auth-Token", cred.apiToken)
	}
	rec := httptest.NewRecorder()
	a.c.echo.ServeHTTP(rec, req)
	return rec
}

func (a *accountTest) want(rec *httptest.ResponseRecorder, status int, what string) {
	a.t.Helper()
	if rec.Code != status {
		a.t.Fatalf("%s: got %d want %d body=%s", what, rec.Code, status, rec.Body.String())
	}
}

// me is the status of GET /api/v4/me, the cheapest authenticated request.
func (a *accountTest) me(cred credential) int {
	return a.do(http.MethodGet, "/api/v4/me", "", cred).Code
}

func (a *accountTest) createUser(name, password, group string) string {
	a.t.Helper()
	body := fmt.Sprintf(`{"username":%q,"password":%q,"email":%q,"user_group":%q}`, name, password, name+"@example.com", group)
	rec := a.do(http.MethodPost, "/api/v4/users", body, credential{bearer: a.admin})
	a.want(rec, http.StatusCreated, "create user "+name)
	var resp struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Data == "" {
		a.t.Fatalf("create user %s: id missing in %s", name, rec.Body.String())
	}
	return resp.Data
}

// login returns the status of a password login and the session token.
func (a *accountTest) login(name, password string) (int, string) {
	a.t.Helper()
	rec := a.do(http.MethodPost, "/api/v4/auth/sessions", fmt.Sprintf(`{"username":%q,"password":%q}`, name, password), credential{})
	var resp struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp.Data.Token
}

func (a *accountTest) mustLogin(name, password string) string {
	a.t.Helper()
	status, token := a.login(name, password)
	if status != http.StatusCreated || token == "" {
		a.t.Fatalf("login %s: status %d", name, status)
	}
	return token
}

func (a *accountTest) patchUser(id, body string) {
	a.t.Helper()
	a.want(a.do(http.MethodPatch, "/api/v4/users/"+id, body, credential{bearer: a.admin}), http.StatusOK, "admin PATCH "+body)
}

func (a *accountTest) deleteUser(id string) {
	a.t.Helper()
	a.want(a.do(http.MethodDelete, "/api/v4/users/"+id, "", credential{bearer: a.admin}), http.StatusNoContent, "admin DELETE user")
}

// createAPIToken creates an Auth-Token API token as the holder of session.
func (a *accountTest) createAPIToken(session string) string {
	a.t.Helper()
	rec := a.do(http.MethodPost, "/api/v4/auth-tokens", `{"name":"automation"}`, credential{bearer: session})
	a.want(rec, http.StatusCreated, "create API token")
	var resp struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Data.Token == "" {
		a.t.Fatalf("create API token: token missing in %s", rec.Body.String())
	}
	return resp.Data.Token
}

// A session is a signed token that lives for coordinator.jwt.expire_hours.
// Nothing looked at the account again, so a user who was disabled, deleted or
// demoted, or whose password an administrator had reset after a compromise,
// kept working (and kept admin rights) until the token expired.
func TestSessionEndsWhenTheAccountChanges(t *testing.T) {
	const password = "bob's first password"
	for _, tc := range []struct {
		name   string
		group  string
		change func(a *accountTest, id string)
		want   int
	}{
		{name: "disabled", group: "user", want: http.StatusUnauthorized, change: func(a *accountTest, id string) {
			a.patchUser(id, `{"enabled":false}`)
		}},
		{name: "deleted", group: "user", want: http.StatusUnauthorized, change: func(a *accountTest, id string) {
			a.deleteUser(id)
		}},
		{name: "deleted and created again under the same name", group: "admin", want: http.StatusUnauthorized, change: func(a *accountTest, id string) {
			a.deleteUser(id)
			a.createUser("bob", "somebody else's password", "user")
		}},
		{name: "demoted", group: "admin", want: http.StatusUnauthorized, change: func(a *accountTest, id string) {
			a.patchUser(id, `{"user_group":"user"}`)
		}},
		{name: "promoted", group: "user", want: http.StatusUnauthorized, change: func(a *accountTest, id string) {
			a.patchUser(id, `{"user_group":"admin"}`)
		}},
		{name: "password reset by an administrator", group: "user", want: http.StatusUnauthorized, change: func(a *accountTest, id string) {
			a.patchUser(id, `{"password":"reset after the incident"}`)
		}},
		// Changes that say nothing about who holds the session leave it alone.
		{name: "renamed", group: "user", want: http.StatusOK, change: func(a *accountTest, id string) {
			a.patchUser(id, `{"name":"Robert"}`)
		}},
		{name: "same role and state written again", group: "admin", want: http.StatusOK, change: func(a *accountTest, id string) {
			a.patchUser(id, `{"user_group":"admin","enabled":true}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccountTest(t)
			id := a.createUser("bob", password, tc.group)
			session := credential{bearer: a.mustLogin("bob", password)}
			if got := a.me(session); got != http.StatusOK {
				t.Fatalf("fresh session: got %d want 200", got)
			}

			tc.change(a, id)

			if got := a.me(session); got != tc.want {
				t.Fatalf("session after the account was %s: got %d want %d", tc.name, got, tc.want)
			}
			if got := a.me(credential{bearer: a.admin}); got != http.StatusOK {
				t.Fatalf("the administrator's own session: got %d want 200", got)
			}
		})
	}
}

// An Auth-Token API token carries the name and the admin flag of the account
// that created it, and never expires on its own terms when the account does.
func TestAPITokenEndsWithTheAccountThatCreatedIt(t *testing.T) {
	const password = "bob's first password"
	setup := func(t *testing.T) (*accountTest, string, credential) {
		a := newAccountTest(t)
		id := a.createUser("bob", password, "admin")
		token := credential{apiToken: a.createAPIToken(a.mustLogin("bob", password))}
		a.want(a.do(http.MethodGet, "/api/v4/users", "", token), http.StatusOK, "admin API token")
		return a, id, token
	}

	t.Run("disabled, then enabled again", func(t *testing.T) {
		a, id, token := setup(t)
		a.patchUser(id, `{"enabled":false}`)
		if got := a.me(token); got != http.StatusUnauthorized {
			t.Fatalf("API token of a disabled account: got %d want 401", got)
		}
		a.patchUser(id, `{"enabled":true}`)
		if got := a.me(token); got != http.StatusOK {
			t.Fatalf("API token after the account was enabled again: got %d want 200", got)
		}
	})

	t.Run("demoted", func(t *testing.T) {
		a, id, token := setup(t)
		a.patchUser(id, `{"user_group":"user"}`)
		if got := a.do(http.MethodGet, "/api/v4/users", "", token).Code; got != http.StatusUnauthorized {
			t.Fatalf("admin API token of a demoted account: got %d want 401", got)
		}
		// The token is switched off, not removed: it stays in the list.
		rec := a.do(http.MethodGet, "/api/v4/auth-tokens", "", credential{bearer: a.admin})
		a.want(rec, http.StatusOK, "list API tokens")
		if !strings.Contains(rec.Body.String(), `"automation"`) {
			t.Fatalf("the token left the list: %s", rec.Body.String())
		}
	})

	t.Run("deleted", func(t *testing.T) {
		a, id, token := setup(t)
		a.deleteUser(id)
		if got := a.me(token); got != http.StatusUnauthorized {
			t.Fatalf("API token of a deleted account: got %d want 401", got)
		}
		// A new account under the old name does not inherit the token.
		a.createUser("bob", "somebody else's password", "user")
		if got := a.me(token); got != http.StatusUnauthorized {
			t.Fatalf("API token after the name was reused: got %d want 401", got)
		}
	})

	t.Run("another account's tokens are untouched", func(t *testing.T) {
		a, id, _ := setup(t)
		adminToken := credential{apiToken: a.createAPIToken(a.admin)}
		a.deleteUser(id)
		if got := a.me(adminToken); got != http.StatusOK {
			t.Fatalf("the administrator's API token: got %d want 200", got)
		}
	})
}

// Whoever held a session (a cookie taken from a browser, a bearer token from
// a script, an API token) could set a password of their own with one PATCH and
// keep the account. Only the session that made the change was ended.
func TestOwnPasswordChangeNeedsTheCurrentPassword(t *testing.T) {
	const (
		oldPassword = "bob's first password"
		newPassword = "bob's second password"
	)
	a := newAccountTest(t)
	id := a.createUser("bob", oldPassword, "user")
	first := credential{bearer: a.mustLogin("bob", oldPassword)}
	second := credential{bearer: a.mustLogin("bob", oldPassword)}

	for _, tc := range []struct {
		name string
		path string
		body string
		want int
	}{
		{"profile, no current password", "/api/v4/me", fmt.Sprintf(`{"password":%q}`, newPassword), http.StatusBadRequest},
		{"profile, wrong current password", "/api/v4/me", fmt.Sprintf(`{"password":%q,"current_password":"guess"}`, newPassword), http.StatusForbidden},
		{"users API, no current password", "/api/v4/users/" + id, fmt.Sprintf(`{"password":%q}`, newPassword), http.StatusBadRequest},
		{"users API, wrong current password", "/api/v4/users/" + id, fmt.Sprintf(`{"password":%q,"current_password":"guess"}`, newPassword), http.StatusForbidden},
		{"users API, empty password", "/api/v4/users/" + id, `{"password":""}`, http.StatusBadRequest},
		{"users API, blank password with the current one", "/api/v4/users/" + id, fmt.Sprintf(`{"password":"  ","current_password":%q}`, oldPassword), http.StatusBadRequest},
		{"profile, new email without the password", "/api/v4/me", `{"email":"mallory@example.com"}`, http.StatusBadRequest},
		{"users API, new email without the password", "/api/v4/users/" + id, `{"email":"mallory@example.com"}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := a.in(t)
			a.want(a.do(http.MethodPatch, tc.path, tc.body, first), tc.want, tc.name)
			if status, _ := a.login("bob", oldPassword); status != http.StatusCreated {
				t.Fatalf("old password after a refused change: login status %d", status)
			}
			if status, _ := a.login("bob", newPassword); status == http.StatusCreated {
				t.Fatal("the refused password was set")
			}
			if status, _ := a.login("bob", ""); status == http.StatusCreated {
				t.Fatal("login with an empty password")
			}
			if got := a.me(second); got != http.StatusOK {
				t.Fatalf("the other session after a refused change: got %d want 200", got)
			}
		})
	}

	t.Run("an API token cannot set the password of its creator", func(t *testing.T) {
		a := a.in(t)
		token := credential{apiToken: a.createAPIToken(a.admin)}
		a.want(a.do(http.MethodPatch, "/api/v4/me", `{"password":"set through a token"}`, token), http.StatusBadRequest, "PATCH /me with an API token")
		if status, _ := a.login("admin", testAdminPassword); status != http.StatusCreated {
			t.Fatalf("administrator password after the attempt: login status %d", status)
		}
	})

	t.Run("the same email and the display name need no password", func(t *testing.T) {
		a := a.in(t)
		a.want(a.do(http.MethodPatch, "/api/v4/me", `{"email":"BOB@example.com","name":"Bob"}`, first), http.StatusOK, "PATCH /me name")
	})

	t.Run("with the current password", func(t *testing.T) {
		a := a.in(t)
		rec := a.do(http.MethodPatch, "/api/v4/me", fmt.Sprintf(`{"password":%q,"current_password":%q}`, newPassword, oldPassword), first)
		a.want(rec, http.StatusOK, "PATCH /me with the current password")

		// Every session opened with the old password ends, including the one
		// somebody else may be holding.
		if got := a.me(second); got != http.StatusUnauthorized {
			t.Fatalf("the other session after the password change: got %d want 401", got)
		}
		if got := a.me(first); got != http.StatusUnauthorized {
			t.Fatalf("the old token of the session that made the change: got %d want 401", got)
		}
		// The caller is handed a fresh session and stays signed in.
		var fresh string
		for _, ck := range rec.Result().Cookies() {
			if ck.Name == "homer_session" {
				fresh = ck.Value
			}
		}
		if fresh == "" {
			t.Fatal("no fresh session cookie after the password change")
		}
		if got := a.me(credential{bearer: fresh}); got != http.StatusOK {
			t.Fatalf("the fresh session: got %d want 200", got)
		}
		if status, _ := a.login("bob", oldPassword); status == http.StatusCreated {
			t.Fatal("old password still works")
		}
		if status, _ := a.login("bob", newPassword); status != http.StatusCreated {
			t.Fatalf("new password: login status %d", status)
		}
	})
}

func signSession(t *testing.T, claims *handlers.JWTClaims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(accountTestSecret))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// Sessions that the account check must not touch.
func TestSessionAccountCheckLeavesOtherSessionsAlone(t *testing.T) {
	t.Run("a token issued before the upgrade", func(t *testing.T) {
		a := newAccountTest(t)
		// Rows written by earlier releases have no session epoch, and their
		// tokens carry none.
		if _, err := a.c.settingsDB.ExecContext(context.Background(), `UPDATE users SET session_epoch = NULL WHERE username = 'admin'`); err != nil {
			t.Fatal(err)
		}
		old := signSession(t, &handlers.JWTClaims{Username: "admin", Admin: true})
		if got := a.me(credential{bearer: old}); got != http.StatusOK {
			t.Fatalf("pre-upgrade token: got %d want 200", got)
		}
	})

	t.Run("a directory session", func(t *testing.T) {
		a := newAccountTest(t)
		id := a.createUser("carol", "carol's local password", "user")
		a.patchUser(id, `{"enabled":false}`)
		for _, name := range []string{"dave", "carol"} {
			// LDAP accounts have no local row. One that shares its name with
			// a local account is still not that account.
			ldap := signSession(t, &handlers.JWTClaims{
				Username:   name,
				AuthSource: services.AuthSourceLDAP,
				ExternalID: "uid=" + name + ",ou=people,dc=example,dc=com",
			})
			if got := a.me(credential{bearer: ldap}); got != http.StatusOK {
				t.Fatalf("LDAP session of %s: got %d want 200", name, got)
			}
		}
	})

	t.Run("a session for an account that does not exist", func(t *testing.T) {
		a := newAccountTest(t)
		ghost := signSession(t, &handlers.JWTClaims{Username: "ghost", Admin: true})
		if got := a.me(credential{bearer: ghost}); got != http.StatusUnauthorized {
			t.Fatalf("session without an account: got %d want 401", got)
		}
	})
}
