// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/coordinator/services"
	"github.com/sipcapture/homer-core/src/passwordhash"
)

type LoginResponseV4 struct {
	Data struct {
		Token string `json:"token"`
		Scope string `json:"scope"`
		User  struct {
			Admin              bool `json:"admin"`
			MustChangePassword bool `json:"must_change_password,omitempty"`
		} `json:"user"`
	} `json:"data"`
	Meta Meta `json:"meta"`
}

type ProvidersResponseV4 struct {
	Data struct {
		Internal struct {
			Enable   bool   `json:"enable"`
			Name     string `json:"name"`
			Position int    `json:"position"`
			Type     string `json:"type"`
		} `json:"internal"`
		Ldap struct {
			Enable   bool   `json:"enable"`
			Name     string `json:"name"`
			Position int    `json:"position"`
			Type     string `json:"type"`
		} `json:"ldap"`
		Oauth2 []struct {
			Enable        bool   `json:"enable"`
			Name          string `json:"name"`
			Position      int    `json:"position"`
			Type          string `json:"type"`
			ProviderImage string `json:"provider_image,omitempty"`
			ProviderName  string `json:"provider_name,omitempty"`
			URL           string `json:"url,omitempty"`
			AutoRedirect  bool   `json:"auto_redirect"`
		} `json:"oauth2"`
	} `json:"data"`
	Meta Meta `json:"meta"`
}

type OAuth2TokenExchangeRequest struct {
	Token string `json:"token"`
}

type UserProfileV4 struct {
	MustChangePassword bool   `json:"must_change_password,omitempty"`
	GUID               string `json:"guid,omitempty"`
	Username           string `json:"username,omitempty"`
	DisplayName        string `json:"display_name,omitempty"`
	Email              string `json:"email,omitempty"`
	Avatar             string `json:"avatar,omitempty"`
	Group              string `json:"group,omitempty"`
	Admin              bool   `json:"admin,omitempty"`
	ExternalAuth       bool   `json:"external_auth,omitempty"`
	ExternalProfile    string `json:"external_profile,omitempty"`
	// RawSQL tells the UI whether this account may send SQL of its own
	// (coordinator.raw_sql), so it can leave out what would be refused.
	RawSQL bool `json:"raw_sql"`
}

// MePatchRequest is the body for PATCH /api/v4/me (Profile panel).
type MePatchRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
	// CurrentPassword confirms a new password or a new email address.
	CurrentPassword string `json:"current_password"`
}

type UserProfileResponseV4 struct {
	Data UserProfileV4 `json:"data"`
	Meta Meta          `json:"meta"`
}

// V4CreateSession handles POST /api/v4/auth/sessions
func (h *AuthHandler) V4CreateSession(c echo.Context) error {
	if !h.passwordLoginAllowed() {
		return writeError(c, http.StatusForbidden, "Forbidden", "Password login is disabled")
	}

	var req LoginRequest
	if err := c.Bind(&req); err != nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Invalid request body")
	}

	if req.Username == "" || req.Password == "" {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Username and password are required")
	}

	authType := strings.ToLower(strings.TrimSpace(req.Type))
	if authType == "" {
		authType = "internal"
	}
	if authType != "internal" && authType != "ldap" {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Invalid authentication type")
	}

	if loginThrottled(c, h.logins, req.Username) {
		return writeLoginThrottled(c)
	}
	user, authErr := h.authenticatePasswordWithFallback(c.Request().Context(), req.Username, req.Password, authType)
	if authErr != nil || user == nil {
		h.loginFailed(c, req.Username, authErr)
		return writeError(c, http.StatusUnauthorized, "Unauthorized", "Invalid credentials")
	}
	h.logins.succeeded(req.Username, c.RealIP())

	mustChange := passwordhash.IsDisallowedDefaultHash(user.PasswordHash)
	token, _, err := h.generateSessionToken(c.Request().Context(), user.Username, user.IsAdmin, mustChange, user.AuthSource, user.ExternalID)
	if err != nil {
		return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to generate token")
	}

	scope := "user"
	if user.IsAdmin {
		scope = "admin"
	}

	var resp LoginResponseV4
	resp.Data.Token = token
	resp.Data.Scope = scope
	resp.Data.User.Admin = user.IsAdmin
	resp.Data.User.MustChangePassword = mustChange
	resp.Meta = buildMeta(c, "")

	h.setSessionCookie(c, token, req.Remember)
	return c.JSON(http.StatusCreated, resp)
}

// V4DeleteSession handles DELETE /api/v4/auth/sessions/{sessionId}
func (h *AuthHandler) V4DeleteSession(c echo.Context) error {
	sessionID := c.Param("sessionId")
	_, claims, err := h.parseBearerToken(c)
	if err != nil {
		httpErr, ok := err.(*echo.HTTPError)
		if ok {
			return writeError(c, httpErr.Code, "Unauthorized", httpErr.Message.(string))
		}
		return writeError(c, http.StatusUnauthorized, "Unauthorized", "Invalid token")
	}

	if claims.ID == "" || sessionID == "" || claims.ID != sessionID {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Invalid session id")
	}

	if h.sessionStore != nil {
		exp := time.Now().Add(time.Duration(h.expireHours) * time.Hour)
		if claims.ExpiresAt != nil {
			exp = claims.ExpiresAt.Time
		}
		if err := h.revokeSession(c, sessionID, exp); err != nil {
			return writeError(c, http.StatusServiceUnavailable, "Service Unavailable", "Failed to revoke session")
		}
	}

	h.clearSessionCookie(c)
	return c.NoContent(http.StatusNoContent)
}

// V4LogoutCurrentSession handles DELETE /api/v4/auth/sessions/current — revoke the
// caller's JWT (from Bearer or cookie) and clear the HttpOnly session cookie.
func (h *AuthHandler) V4LogoutCurrentSession(c echo.Context) error {
	claims, err := h.jwtClaimsFromContext(c)
	if err != nil {
		return v4ContextError(c, err)
	}
	if claims.ID != "" && h.sessionStore != nil {
		exp := time.Now().Add(time.Duration(h.expireHours) * time.Hour)
		if claims.ExpiresAt != nil {
			exp = claims.ExpiresAt.Time
		}
		if err := h.revokeSession(c, claims.ID, exp); err != nil {
			return writeError(c, http.StatusServiceUnavailable, "Service Unavailable", "Failed to revoke session")
		}
	}
	h.clearSessionCookie(c)
	return c.NoContent(http.StatusNoContent)
}

// V4ListProviders handles GET /api/v4/auth/providers
func (h *AuthHandler) V4ListProviders(c echo.Context) error {
	var resp ProvidersResponseV4
	passwordLogin := h.passwordLoginAllowed()
	resp.Data.Internal.Enable = passwordLogin
	resp.Data.Internal.Name = "internal"
	resp.Data.Internal.Position = h.internalPosition
	resp.Data.Internal.Type = "internal"

	resp.Data.Ldap.Name = "LDAP"
	resp.Data.Ldap.Type = "ldap"
	resp.Data.Ldap.Position = h.ldapPosition
	resp.Data.Ldap.Enable = passwordLogin && h.ldapAuth != nil && h.ldapAuth.Enabled()

	resp.Data.Oauth2 = make([]struct {
		Enable        bool   `json:"enable"`
		Name          string `json:"name"`
		Position      int    `json:"position"`
		Type          string `json:"type"`
		ProviderImage string `json:"provider_image,omitempty"`
		ProviderName  string `json:"provider_name,omitempty"`
		URL           string `json:"url,omitempty"`
		AutoRedirect  bool   `json:"auto_redirect"`
	}, 0, len(h.providers))

	for _, provider := range h.providers {
		if !provider.Enable {
			continue
		}
		item := struct {
			Enable        bool   `json:"enable"`
			Name          string `json:"name"`
			Position      int    `json:"position"`
			Type          string `json:"type"`
			ProviderImage string `json:"provider_image,omitempty"`
			ProviderName  string `json:"provider_name,omitempty"`
			URL           string `json:"url,omitempty"`
			AutoRedirect  bool   `json:"auto_redirect"`
		}{
			Enable:        provider.Enable,
			Name:          provider.Name,
			Position:      provider.Position,
			Type:          provider.Type,
			ProviderImage: provider.ProviderImage,
			ProviderName:  provider.ProviderName,
			URL:           provider.URL,
			AutoRedirect:  provider.AutoRedirect,
		}
		resp.Data.Oauth2 = append(resp.Data.Oauth2, item)
	}

	resp.Meta = buildMeta(c, "")
	return c.JSON(http.StatusOK, resp)
}

// V4OAuth2TokenExchange handles POST /api/v4/auth/oauth2/token
func (h *AuthHandler) V4OAuth2TokenExchange(c echo.Context) error {
	var req OAuth2TokenExchangeRequest
	if err := c.Bind(&req); err != nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Invalid request body")
	}
	if req.Token == "" {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Token is required")
	}

	// The token is spent either way. One presented by a browser other than the
	// one that signed in at the IdP was handed over, so it must not stay valid.
	login, ok := h.consumeOneTimeToken(c, req.Token)
	if !ok {
		return writeError(c, http.StatusUnauthorized, "Unauthorized", "Invalid or expired token")
	}
	if !h.oauthFlowMatches(c, login.Binding) {
		return writeError(c, http.StatusUnauthorized, "Unauthorized", oauthOtherBrowserMessage)
	}
	return h.writeOAuthLogin(c, login.Username, login.Admin)
}

func (h *AuthHandler) writeOAuthLogin(c echo.Context, username string, isAdmin bool) error {
	jwtToken, _, err := h.generateSessionToken(c.Request().Context(), username, isAdmin, false, services.AuthSourceOAuth, "")
	if err != nil {
		return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to generate token")
	}

	scope := "user"
	if isAdmin {
		scope = "admin"
	}

	var resp LoginResponseV4
	resp.Data.Token = jwtToken
	resp.Data.Scope = scope
	resp.Data.User.Admin = isAdmin
	resp.Meta = buildMeta(c, "")

	h.setSessionCookie(c, jwtToken, true)
	return c.JSON(http.StatusCreated, resp)
}

// V4GetMe handles GET /api/v4/me
func (h *AuthHandler) V4GetMe(c echo.Context) error {
	claims, err := h.jwtClaimsFromContext(c)
	if err != nil {
		return v4ContextError(c, err)
	}
	profile := h.buildUserProfileV4(c, claims)
	resp := UserProfileResponseV4{
		Data: profile,
		Meta: buildMeta(c, ""),
	}
	return c.JSON(http.StatusOK, resp)
}

// V4PatchMe handles PATCH /api/v4/me (update email/password for internal users).
func (h *AuthHandler) V4PatchMe(c echo.Context) error {
	if h.userService == nil {
		return writeError(c, http.StatusServiceUnavailable, "Server Error", "User service not available")
	}

	claims, err := h.jwtClaimsFromContext(c)
	if err != nil {
		return v4ContextError(c, err)
	}
	// An LDAP session is the directory account, not the local row of the same
	// name. Reject before the lookup so a colliding username cannot reset that
	// password (GHSA-r54q-j824-m947). Case and surrounding spaces still collide
	// in GetUserByUsername, which is why this check cannot wait for the query.
	if claims.AuthSource == services.AuthSourceLDAP {
		return writeError(c, http.StatusForbidden, "Forbidden", "Profile updates are not available for external authentication accounts")
	}

	var req MePatchRequest
	if err := c.Bind(&req); err != nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Invalid request body")
	}

	var email, password, name *string
	if trimmed := strings.TrimSpace(req.Email); trimmed != "" {
		email = &trimmed
	}
	if req.Password != "" {
		password = &req.Password
	}
	if trimmed := strings.TrimSpace(req.Name); trimmed != "" {
		name = &trimmed
	}
	if email == nil && password == nil && name == nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", "No fields to update")
	}
	if claims.MustChangePassword && password == nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Password change is required")
	}
	if password != nil && passwordhash.IsDefaultSipcapturePassword(*password) {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Choose a password other than the historical default")
	}

	dbUser, err := h.userService.GetUserByUsername(c.Request().Context(), claims.Username)
	if err != nil {
		return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to load user")
	}
	if dbUser == nil {
		return writeError(c, http.StatusForbidden, "Forbidden", "Profile updates are not available for external authentication accounts")
	}
	// The forced change of the historical default password is exempt: that
	// password is public, and the session was opened with it a moment ago.
	if !claims.MustChangePassword {
		if status, detail := confirmCurrentPassword(c, h.logins, h.userService, dbUser, email, password, req.CurrentPassword); status != 0 {
			return writeError(c, status, http.StatusText(status), detail)
		}
	}

	updated, err := h.userService.UpdateUser(c.Request().Context(), dbUser.ID, email, password, name, nil, nil)
	if err != nil {
		if err.Error() == "no fields to update" {
			return writeError(c, http.StatusBadRequest, "Bad Request", "No fields to update")
		}
		if err == passwordhash.ErrDefaultSipcapturePassword {
			return writeError(c, http.StatusBadRequest, "Bad Request", "Choose a password other than the historical default")
		}
		if errors.Is(err, services.ErrEmptyPassword) {
			return writeError(c, http.StatusBadRequest, "Bad Request", "Password must not be empty")
		}
		return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to update profile")
	}
	if !updated {
		return writeError(c, http.StatusNotFound, "Not Found", "User not found")
	}

	if password != nil {
		if claims.ID != "" && h.sessionStore != nil {
			exp := time.Now().Add(time.Duration(h.expireHours) * time.Hour)
			if claims.ExpiresAt != nil {
				exp = claims.ExpiresAt.Time
			}
			if err := h.revokeSession(c, claims.ID, exp); err != nil {
				return writeError(c, http.StatusServiceUnavailable, "Service Unavailable", "Failed to revoke session")
			}
		}
		newToken, _, err := h.generateSessionToken(c.Request().Context(), claims.Username, claims.Admin, false, claims.AuthSource, claims.ExternalID)
		if err != nil {
			return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to generate token")
		}
		h.setSessionCookie(c, newToken, true)
		claims.MustChangePassword = false
	}

	profile := h.buildUserProfileV4(c, claims)
	resp := UserProfileResponseV4{
		Data: profile,
		Meta: buildMeta(c, ""),
	}
	return c.JSON(http.StatusOK, resp)
}

func (h *AuthHandler) jwtClaimsFromContext(c echo.Context) (*JWTClaims, error) {
	user := c.Get("user")
	if user == nil {
		return nil, echo.NewHTTPError(http.StatusUnauthorized, "Not authenticated")
	}
	token, ok := user.(*jwt.Token)
	if !ok {
		return nil, echo.NewHTTPError(http.StatusUnauthorized, "Invalid token")
	}
	claims, ok := token.Claims.(*JWTClaims)
	if !ok {
		return nil, echo.NewHTTPError(http.StatusUnauthorized, "Invalid claims")
	}
	return claims, nil
}

func v4ContextError(c echo.Context, err error) error {
	if httpErr, ok := err.(*echo.HTTPError); ok {
		title := "Error"
		switch httpErr.Code {
		case http.StatusUnauthorized:
			title = "Unauthorized"
		case http.StatusForbidden:
			title = "Forbidden"
		case http.StatusBadRequest:
			title = "Bad Request"
		case http.StatusNotFound:
			title = "Not Found"
		case http.StatusServiceUnavailable:
			title = "Server Error"
		}
		return writeError(c, httpErr.Code, title, fmt.Sprint(httpErr.Message))
	}
	return writeError(c, http.StatusInternalServerError, "Server Error", err.Error())
}

func (h *AuthHandler) buildUserProfileV4(c echo.Context, claims *JWTClaims) UserProfileV4 {
	profile := UserProfileV4{
		Username:           claims.Username,
		DisplayName:        claims.Username,
		Admin:              claims.Admin,
		MustChangePassword: claims.MustChangePassword,
		Group:              "user",
		RawSQL:             h.rawSQL.everyone || claims.Admin,
	}
	if claims.Admin {
		profile.Group = "admin"
	}
	if claims.AuthSource == services.AuthSourceLDAP {
		profile.ExternalAuth = true
		return profile
	}

	if h.userService != nil {
		dbUser, err := h.userService.GetUserByUsername(c.Request().Context(), claims.Username)
		if err == nil && dbUser != nil {
			profile.GUID = strconv.FormatInt(dbUser.ID, 10)
			if dbUser.Name != "" {
				profile.DisplayName = dbUser.Name
			}
			if dbUser.Email != "" {
				profile.Email = dbUser.Email
				profile.ExternalProfile = dbUser.Email
			}
		}
	}

	if h.avatarStore != nil && h.avatarStore.Has(claims.Username) {
		profile.Avatar = "/me/avatar"
		profile.ExternalAuth = true
	}

	return profile
}
