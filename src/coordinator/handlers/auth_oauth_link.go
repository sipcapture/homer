// Copyright (C) 2025 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/coordinator/services"
	"golang.org/x/oauth2"
)

// OAuth2LinkRequest proves ownership of an unbound local account, or asks
// Homer to create a separate user for this identity.
type OAuth2LinkRequest struct {
	Token    string `json:"token"`
	Password string `json:"password"`
	Create   bool   `json:"create"`
}

// V4OAuth2Link handles POST /api/v4/auth/oauth2/link.
// The token comes from the OAuth callback when the IdP username matches an
// existing unbound user. It is not a session and cannot be exchanged at
// /auth/oauth2/token.
func (h *AuthHandler) V4OAuth2Link(c echo.Context) error {
	if h.oauthLink == nil || h.userService == nil {
		return writeError(c, http.StatusServiceUnavailable, "Server Error", "OAuth link is not available")
	}
	var req OAuth2LinkRequest
	if err := c.Bind(&req); err != nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Invalid request body")
	}
	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Token is required")
	}

	entry, ok := h.oauthLink.Peek(req.Token)
	if !ok {
		return writeError(c, http.StatusUnauthorized, "Unauthorized", "Invalid or expired token")
	}
	// The password typed here binds the IdP identity in the token to the local
	// account. Accept it only from the browser that signed in at the IdP, not
	// from one that was sent the ?oauth_link= URL.
	if !h.oauthFlowMatches(c, entry.Binding) {
		return writeError(c, http.StatusUnauthorized, "Unauthorized", oauthOtherBrowserMessage)
	}

	ctx := c.Request().Context()
	// A password, when present, links the named account. create is only the
	// path that starts a separate user.
	if req.Create && req.Password == "" {
		if !entry.AllowProvision {
			return writeError(c, http.StatusForbidden, "Forbidden", "oauth identity is not linked to a Homer user")
		}
		username, err := h.availableOAuthUsername(ctx, entry.Subject)
		if err != nil {
			return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to create user")
		}
		user, err := h.provisionOAuthUser(ctx, username, entry.Email, entry.Display, entry.Issuer, entry.Subject, entry.StaffAdmin)
		if err != nil {
			return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to create user")
		}
		if _, ok := h.oauthLink.Consume(req.Token); !ok {
			_, _ = h.userService.DeleteUser(ctx, user.ID)
			return writeError(c, http.StatusUnauthorized, "Unauthorized", "Invalid or expired token")
		}
		return h.writeOAuthLogin(c, user.Username, user.IsAdmin)
	}

	if req.Password == "" {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Password is required")
	}
	// The account is the one stored in the token, never a name from the client.
	user, err := h.userService.Authenticate(ctx, entry.Username, req.Password)
	if err != nil {
		if strings.Contains(err.Error(), "disabled") {
			return writeError(c, http.StatusForbidden, "Forbidden", "user is disabled")
		}
		remaining, ok := h.oauthLink.RecordFailure(req.Token)
		if !ok || remaining == 0 {
			return writeError(c, http.StatusUnauthorized, "Unauthorized", "Invalid or expired token")
		}
		return writeError(c, http.StatusUnauthorized, "Unauthorized", "Invalid credentials")
	}
	if err := h.userService.BindOAuthIdentity(ctx, user.ID, entry.Issuer, entry.Subject); err != nil {
		if errors.Is(err, services.ErrOAuthIdentityTaken) || errors.Is(err, services.ErrOAuthIdentityAlreadySet) {
			return writeError(c, http.StatusConflict, "Conflict", "user is already linked to another identity")
		}
		return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to link identity")
	}
	if _, ok := h.oauthLink.Consume(req.Token); !ok {
		return writeError(c, http.StatusUnauthorized, "Unauthorized", "Invalid or expired token")
	}
	return h.writeOAuthLogin(c, user.Username, user.IsAdmin || entry.StaffAdmin)
}

func (h *AuthHandler) redirectOAuthLink(c echo.Context, provider *OAuthProvider, link *oauthLinkRequiredError, binding string) error {
	if link == nil {
		return h.oauthRedirectWithError(c, provider, "oauth identity is not linked")
	}
	if h.oauthLink == nil {
		return h.oauthRedirectWithError(c, provider, "oauth link store unavailable")
	}
	token := newSessionID()
	pending := link.pending()
	pending.Binding = binding
	h.oauthLink.Put(token, pending, 10*time.Minute)
	target, err := resolveOAuthClientRedirect(c, provider)
	if err != nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", err.Error())
	}
	q := target.Query()
	q.Set("oauth_link", token)
	q.Set("oauth_account", link.Username)
	if link.AllowProvision {
		q.Set("oauth_link_create", "1")
	}
	target.RawQuery = q.Encode()
	slog.Info("oauth identity is not linked to a local account",
		"username", link.Username,
		"issuer", link.Issuer,
	)
	return c.Redirect(http.StatusFound, target.String())
}

// oauthIDTokenClaims reads iss, sub, and email_verified from an ID token.
// The signature is not checked: the coordinator received this token from the
// configured token endpoint, not from the browser.
func oauthIDTokenClaims(tok *oauth2.Token) (iss, sub string, emailVerified bool) {
	if tok == nil {
		return "", "", false
	}
	raw, _ := tok.Extra("id_token").(string)
	claims := oauthJWTPayload(raw)
	if claims == nil {
		return "", "", false
	}
	return oauthStringClaim(claims, "iss"), oauthStringClaim(claims, "sub"), oauthEmailVerified(claims)
}

func oauthJWTPayload(raw string) map[string]interface{} {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return nil
		}
	}
	var claims map[string]interface{}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil
	}
	return claims
}

func oauthEmailVerified(claims map[string]interface{}) bool {
	if claims == nil {
		return false
	}
	v, ok := claims["email_verified"]
	if !ok || v == nil {
		return false
	}
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.EqualFold(strings.TrimSpace(t), "true")
	case float64:
		return t != 0
	default:
		return false
	}
}

// oauthResolveIssuer picks a stable issuer. userinfo iss and ID-token iss must
// agree when both are present. Configured issuer is next. The token URL is
// only a last resort so repeated logins still map to the same binding.
func oauthResolveIssuer(profileIss, idTokenIss, configured, tokenURL string) (string, error) {
	profileIss = services.NormalizeOAuthIssuer(profileIss)
	idTokenIss = services.NormalizeOAuthIssuer(idTokenIss)
	configured = services.NormalizeOAuthIssuer(configured)
	if profileIss != "" && idTokenIss != "" && profileIss != idTokenIss {
		return "", fmt.Errorf("OAuth issuer mismatch between userinfo and id_token")
	}
	if profileIss != "" {
		return profileIss, nil
	}
	if idTokenIss != "" {
		return idTokenIss, nil
	}
	if configured != "" {
		return configured, nil
	}
	derived := oauthIssuerFromTokenURL(tokenURL)
	if derived == "" {
		return "", fmt.Errorf("OAuth issuer is unknown; set oauth2_provider.issuer")
	}
	return derived, nil
}

func oauthIssuerFromTokenURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	path := strings.TrimRight(u.Path, "/")
	lower := strings.ToLower(path)
	if i := strings.Index(lower, "/protocol/openid-connect"); i >= 0 {
		path = path[:i]
	} else if strings.HasSuffix(lower, "/token") {
		path = path[:len(path)-len("/token")]
	}
	u.Path = path
	u.RawQuery = ""
	u.Fragment = ""
	return services.NormalizeOAuthIssuer(u.String())
}
