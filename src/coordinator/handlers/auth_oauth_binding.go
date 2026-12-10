// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
)

// An OAuth login passes through the browser three times: the redirect to the
// IdP, the callback, and the POST that turns the one-time token (or the link
// token plus the local password) into a session. The state, the one-time token
// and the link token used to be valid for whoever presented them. Someone who
// started a login could finish it at the IdP as themselves, stop before the
// callback, and send the callback URL or the resulting ?token= / ?oauth_link=
// URL to another person. That person's browser then completed the sender's
// login. The link step is the serious case: the genuine Homer login page asks
// for the local password of the named account, and a correct password binds
// the sender's IdP identity to it.
//
// The redirect now sets a random value in an HttpOnly cookie, and every later
// step requires it. The stores keep only its SHA-256.
const (
	oauthFlowCookieName = "homer_oauth_flow"
	// Covers redirect, callback, token and link. Nothing else receives it.
	oauthFlowCookiePath = "/api/v4/auth/oauth2"
	// The state lives 15 minutes; the callback renews the cookie for the
	// 10-minute one-time and link tokens.
	oauthFlowCookieTTL = 15 * time.Minute
	oauthFlowNonceLen  = 64
)

func (h *AuthHandler) oauthBrowserBindingEnabled() bool {
	return h != nil && h.oauthBrowserBinding
}

func oauthFlowBinding(nonce string) string {
	sum := sha256.Sum256([]byte(nonce))
	return hex.EncodeToString(sum[:])
}

// oauthFlowNonce returns the browser's flow cookie when it has the shape this
// coordinator issues.
func oauthFlowNonce(c echo.Context) string {
	nonce := readSessionCookie(c, oauthFlowCookieName)
	if len(nonce) != oauthFlowNonceLen {
		return ""
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return ""
	}
	return nonce
}

// setOAuthFlowCookie is always SameSite=Lax. Strict would drop the cookie on
// the IdP's redirect back to the callback, and None would need Secure.
func (h *AuthHandler) setOAuthFlowCookie(c echo.Context, nonce string) {
	c.SetCookie(&http.Cookie{
		Name:     oauthFlowCookieName,
		Value:    nonce,
		Path:     oauthFlowCookiePath,
		HttpOnly: true,
		Secure:   h.resolveCookieSecure(c),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oauthFlowCookieTTL / time.Second),
	})
}

// startOAuthFlowBinding marks the browser that starts a login and returns the
// binding to store with the state. A browser that already holds a flow cookie
// keeps its value, so logins started in several tabs all finish.
func (h *AuthHandler) startOAuthFlowBinding(c echo.Context) (string, error) {
	if !h.oauthBrowserBindingEnabled() {
		return "", nil
	}
	nonce := oauthFlowNonce(c)
	if nonce == "" {
		var err error
		if nonce, err = randomHex(oauthFlowNonceLen / 2); err != nil {
			return "", err
		}
	}
	h.setOAuthFlowCookie(c, nonce)
	return oauthFlowBinding(nonce), nil
}

// oauthFlowMatches reports whether the request comes from the browser that
// started the login the binding belongs to. An empty binding was stored while
// the check was off (or by a replica that predates it) and is accepted.
func (h *AuthHandler) oauthFlowMatches(c echo.Context, binding string) bool {
	if !h.oauthBrowserBindingEnabled() || binding == "" {
		return true
	}
	nonce := oauthFlowNonce(c)
	if nonce == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(oauthFlowBinding(nonce)), []byte(binding)) == 1
}

// renewOAuthFlowCookie extends the cookie after the callback, so it outlives
// the one-time or link token issued there.
func (h *AuthHandler) renewOAuthFlowCookie(c echo.Context) {
	if !h.oauthBrowserBindingEnabled() {
		return
	}
	if nonce := oauthFlowNonce(c); nonce != "" {
		h.setOAuthFlowCookie(c, nonce)
	}
}
