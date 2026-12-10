// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package coordinator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/handlers"
	"github.com/sipcapture/homer-core/src/coordinator/services"
)

// newAuthTestCoordinator returns a coordinator on a temporary settings DB and
// a signed session JWT for user "admin".
const testAdminPassword = "correct horse battery staple"

func newAuthTestCoordinator(t *testing.T) (*Coordinator, string) {
	t.Helper()
	const secret = "test-secret-at-least-32-bytes-long!!"
	cfg := &config.CoordinatorConfig{
		Enable:         true,
		SettingsDBPath: filepath.Join(t.TempDir(), "settings.duckdb"),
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
	return c, newTestAdminSession(t, c, secret)
}

// newTestAdminSession creates the local account "admin" and returns a signed
// session JWT for it. A session is accepted only while its account exists, so
// the token belongs to a real row and carries that row's session epoch.
func newTestAdminSession(t *testing.T, c *Coordinator, secret string) string {
	t.Helper()
	users := services.NewUserService(c.settingsDB)
	if _, err := users.CreateUser(context.Background(), "admin", testAdminPassword, "", "", true, true); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	admin, err := users.GetUserByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, &handlers.JWTClaims{
		Username:     "admin",
		Admin:        true,
		SessionEpoch: admin.SessionEpoch,
	})
	signed, err := token.SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// The WebSocket routes are GETs, so the cookie CSRF check that guards writes
// skipped them, and the upgrader accepted every Origin. A page served from
// another origin of the same site (another port or a sibling subdomain) could
// open the socket with the victim's session cookie. These are real handshakes
// against the full router.
func TestWebSocketHandshakeRejectsForeignOriginWithSessionCookie(t *testing.T) {
	c, signed := newAuthTestCoordinator(t)
	srv := httptest.NewServer(c.echo)
	t.Cleanup(srv.Close)
	host := srv.Listener.Addr().String()
	own := "http://" + host

	type auth int
	const (
		cookie auth = iota
		bearer
		query
	)
	for _, tc := range []struct {
		name   string
		path   string
		auth   auth
		origin string
		want   int
	}{
		{name: "netris: cookie from a foreign site", path: "/api/v4/games/netris?mode=quick", auth: cookie, origin: "https://evil.example", want: http.StatusForbidden},
		{name: "netris: cookie from another port of the same host", path: "/api/v4/games/netris?mode=quick", auth: cookie, origin: "http://127.0.0.1:1", want: http.StatusForbidden},
		{name: "netris: cookie from the coordinator origin", path: "/api/v4/games/netris?mode=quick", auth: cookie, origin: own, want: http.StatusSwitchingProtocols},
		{name: "netris: cookie without Origin", path: "/api/v4/games/netris?mode=quick", auth: cookie, want: http.StatusSwitchingProtocols},
		{name: "netris: bearer from a foreign site", path: "/api/v4/games/netris?mode=quick", auth: bearer, origin: "https://evil.example", want: http.StatusSwitchingProtocols},
		{name: "netris: access_token from a foreign site", path: "/api/v4/games/netris?mode=quick", auth: query, origin: "https://evil.example", want: http.StatusSwitchingProtocols},
		{name: "netchess: cookie from a foreign site", path: "/api/v4/games/netchess?mode=quick", auth: cookie, origin: "https://evil.example", want: http.StatusForbidden},
		{name: "hep stream: cookie from a foreign site", path: "/api/v4/stream/hep", auth: cookie, origin: "https://evil.example", want: http.StatusForbidden},
		// hep_stream is off in this config. 503 shows the handshake passed the
		// middleware and reached the handler.
		{name: "hep stream: cookie from the coordinator origin", path: "/api/v4/stream/hep", auth: cookie, origin: own, want: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := "ws://" + host + tc.path
			header := http.Header{}
			switch tc.auth {
			case cookie:
				header.Set("Cookie", "homer_session="+signed)
			case bearer:
				header.Set("Authorization", "Bearer "+signed)
			case query:
				target += "&access_token=" + signed
			}
			if tc.origin != "" {
				header.Set("Origin", tc.origin)
			}
			dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
			conn, resp, err := dialer.Dial(target, header)
			if conn != nil {
				_ = conn.Close()
			}
			if resp == nil {
				t.Fatalf("no handshake response: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("handshake status: got %d want %d (err=%v)", resp.StatusCode, tc.want, err)
			}
		})
	}
}
