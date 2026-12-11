// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/services"
	"github.com/sipcapture/homer-core/src/passwordhash"
	"golang.org/x/oauth2"
)

// AuthHandler handles authentication-related API endpoints
type AuthHandler struct {
	// rawSQL is coordinator.raw_sql, reported to the UI in GET /api/v4/me.
	rawSQL rawSQLAccess

	runtimeState   runtimeStateStore
	revocations    revocationCache
	jwtSecret      string
	expireHours    int
	cookieEnable   bool
	cookieName     string
	cookieSameSite string
	cookieSecure   *bool
	// trustedOrigins holds normalized coordinator.jwt.cookie_trusted_origins.
	trustedOrigins map[string]struct{}
	// oauthBrowserBinding is coordinator.jwt.oauth_browser_binding (default true).
	oauthBrowserBinding bool
	userService         *services.UserService
	ldapAuth            ldapDirectory
	sessionStore        *SessionStore
	oneTimeStore        *OneTimeTokenStore
	oauthLink           *OAuthLinkStore
	avatarStore         *AvatarStore
	providers           []OAuthProvider
	oauthState          *OAuthStateStore

	authTokenSvc *services.AuthTokenService
	apiSettings  config.APISettingsConfig
	// fallbackAuthType is coordinator.auth.fallback_auth_type (internal|ldap); empty disables.
	fallbackAuthType string
	// logins limits failed password attempts (coordinator.auth.login_max_failures).
	logins *loginThrottle
	// disablePasswordLogin is coordinator.auth.disable_password_login (OAuth-only UI/API).
	disablePasswordLogin bool
	// internalPosition and ldapPosition order the password methods in
	// GET /api/v4/auth/providers (coordinator.auth.internal_position, coordinator.ldap.position).
	internalPosition int
	ldapPosition     int
}

// OAuthProvider represents a configured OAuth2 provider
type OAuthProvider struct {
	Enable        bool
	Name          string
	Position      int
	Type          string
	ProviderImage string
	ProviderName  string
	URL           string // legacy; empty for authorization code flow
	AutoRedirect  bool
	CallbackURL   string

	// Authorization code flow (non-nil OAuth2Config when enabled).
	OAuth2Config      *oauth2.Config
	ProfileURL        string
	UsePKCE           bool
	SkipAutoProvision bool
	LinkByEmail       bool
	Issuer            string
	AdminGroups       []string
	GroupClaim        string
}

// NewAuthHandlerWithUserService creates auth handler with user service.
// authTokenSvc may be nil; api_settings.enable_token_access controls Auth-Token header lookup.
// ldapAuth may be nil when LDAP is not configured.
func NewAuthHandlerWithUserService(
	secret string,
	expireHours int,
	jwtCookie config.JWTConfig,
	userService *services.UserService,
	providers []OAuthProvider,
	authTokenSvc *services.AuthTokenService,
	apiSettings config.APISettingsConfig,
	ldapAuth *services.LDAPAuthService,
	fallbackAuthType string,
	disablePasswordLogin bool,
) *AuthHandler {
	cookieEnable := true
	if jwtCookie.CookieEnable != nil {
		cookieEnable = *jwtCookie.CookieEnable
	}
	cookieName := jwtCookie.CookieName
	if cookieName == "" {
		cookieName = defaultSessionCookieName
	}
	cookieSameSite := jwtCookie.CookieSameSite
	if cookieSameSite == "" {
		cookieSameSite = "Lax"
	}
	trustedOrigins := make(map[string]struct{}, len(jwtCookie.CookieTrustedOrigins))
	for _, o := range jwtCookie.CookieTrustedOrigins {
		if n, err := config.NormalizeOrigin(o); err == nil {
			trustedOrigins[n] = struct{}{}
		} else {
			slog.Warn("ignoring invalid coordinator.jwt.cookie_trusted_origins entry", "origin", o, "error", err)
		}
	}
	oauthBrowserBinding := true
	if jwtCookie.OAuthBrowserBinding != nil {
		oauthBrowserBinding = *jwtCookie.OAuthBrowserBinding
	}
	return &AuthHandler{
		trustedOrigins:       trustedOrigins,
		oauthBrowserBinding:  oauthBrowserBinding,
		jwtSecret:            secret,
		expireHours:          expireHours,
		cookieEnable:         cookieEnable,
		cookieName:           cookieName,
		cookieSameSite:       cookieSameSite,
		cookieSecure:         jwtCookie.CookieSecure,
		userService:          userService,
		ldapAuth:             ldapDirectoryOrNil(ldapAuth),
		sessionStore:         NewSessionStore(),
		oneTimeStore:         NewOneTimeTokenStore(),
		oauthLink:            NewOAuthLinkStore(),
		avatarStore:          NewAvatarStore(24 * time.Hour),
		oauthState:           NewOAuthStateStore(),
		providers:            providers,
		authTokenSvc:         authTokenSvc,
		apiSettings:          apiSettings,
		fallbackAuthType:     fallbackAuthType,
		disablePasswordLogin: disablePasswordLogin,
		internalPosition:     0,
		ldapPosition:         1,
		logins:               newLoginThrottle(0),
	}
}

// SetLoginMaxFailures sets coordinator.auth.login_max_failures: the failed
// password attempts one client may make against one username in five minutes.
// Zero keeps DefaultLoginMaxFailures and a negative value removes the limit.
func (h *AuthHandler) SetLoginMaxFailures(max int) {
	h.logins = newLoginThrottle(max)
}

// SetPasswordLoginPositions sets the discovery order of the internal and LDAP
// password methods (defaults 0 and 1). The login UI preselects the lowest.
func (h *AuthHandler) SetPasswordLoginPositions(internal, ldap int) {
	h.internalPosition = internal
	h.ldapPosition = ldap
}

func (h *AuthHandler) passwordLoginAllowed() bool {
	return h != nil && !h.disablePasswordLogin
}

// tryPasswordBackend authenticates with a single backend ("internal" or "ldap").
func (h *AuthHandler) tryPasswordBackend(ctx context.Context, username, password, authType string) (*services.User, error) {
	switch strings.ToLower(strings.TrimSpace(authType)) {
	case "ldap":
		if h.ldapAuth == nil || !h.ldapAuth.Enabled() {
			return nil, fmt.Errorf("ldap not available")
		}
		return h.ldapAuth.Authenticate(ctx, username, password)
	case "internal":
		if h.userService == nil {
			return nil, fmt.Errorf("internal authentication not configured")
		}
		return h.userService.Authenticate(ctx, username, password)
	default:
		return nil, fmt.Errorf("invalid authentication type")
	}
}

// authenticatePasswordWithFallback tries the client-selected backend, then coordinator.auth.fallback_auth_type if set and different.
func (h *AuthHandler) authenticatePasswordWithFallback(ctx context.Context, username, password, primaryType string) (*services.User, error) {
	pt := strings.ToLower(strings.TrimSpace(primaryType))
	if pt == "" {
		pt = "internal"
	}
	chain := []string{pt}
	fb := strings.TrimSpace(strings.ToLower(h.fallbackAuthType))
	if fb != "" && fb != pt {
		chain = append(chain, fb)
	}
	var lastErr error
	unavailable := false
	for _, t := range chain {
		u, err := h.tryPasswordBackend(ctx, username, password, t)
		if err == nil && u != nil {
			return u, nil
		}
		if errors.Is(err, services.ErrAuthBackendUnavailable) {
			unavailable = true
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("invalid credentials")
	}
	// One backend that did not answer leaves open whether the password was
	// right, whatever the other one said.
	if unavailable && !errors.Is(lastErr, services.ErrAuthBackendUnavailable) {
		lastErr = fmt.Errorf("%w: %v", services.ErrAuthBackendUnavailable, lastErr)
	}
	return nil, lastErr
}

// loginFailed counts a refused password login, unless the password could not
// be checked at all: a directory that is down must not lock the accounts of
// the people who keep trying.
func (h *AuthHandler) loginFailed(c echo.Context, username string, authErr error) {
	if errors.Is(authErr, services.ErrAuthBackendUnavailable) {
		return
	}
	h.logins.failed(username, c.RealIP())
}

// LoginRequest represents the login request body
type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	// Type selects the password backend: "internal" (default) or "ldap" when LDAP is enabled.
	// If login fails, coordinator.auth.fallback_auth_type may be tried server-side.
	Type string `json:"type"`
	// Remember, when true, sets a persistent HttpOnly session cookie (Max-Age =
	// jwt.expire_hours). When false the cookie is session-scoped. The JWT is
	// never stored in browser script-visible storage (GHSA-rqwc-fmx3-95j8).
	Remember bool `json:"remember"`
}

// LoginResponse represents the login response
type LoginResponse struct {
	Token string `json:"token"`
	Scope string `json:"scope"`
	User  struct {
		Admin              bool   `json:"admin"`
		Username           string `json:"username"`
		MustChangePassword bool   `json:"must_change_password,omitempty"`
	} `json:"user"`
}

// JWTClaims represents the JWT claims
type JWTClaims struct {
	Username           string `json:"username"`
	Admin              bool   `json:"admin"`
	MustChangePassword bool   `json:"must_change_password,omitempty"`
	// AuthSource is the backend that issued the session: "ldap", "oauth", or
	// empty for a local account. An LDAP session is never the local user of
	// the same name (GHSA-r54q-j824-m947).
	AuthSource string `json:"auth_source,omitempty"`
	// ExternalID is an immutable directory identifier. For LDAP it is the user DN.
	ExternalID string `json:"external_id,omitempty"`
	// SessionEpoch is users.session_epoch at the time the token was issued.
	// The session ends when the account moves to another epoch.
	SessionEpoch int64 `json:"sep,omitempty"`
	jwt.RegisteredClaims
}

// ldapDirectory is the LDAP login backend. A nil value means LDAP is off.
type ldapDirectory interface {
	Enabled() bool
	Authenticate(ctx context.Context, username, password string) (*services.User, error)
}

// Login handles POST /api/v3/auth and /api/v3/auth/login
func (h *AuthHandler) Login(c echo.Context) error {
	if !h.passwordLoginAllowed() {
		return c.JSON(http.StatusForbidden, map[string]interface{}{
			"error": "Password login is disabled",
		})
	}

	var req LoginRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error": "Invalid request body",
		})
	}

	// Authenticate user (optional second backend from coordinator.auth.fallback_auth_type).
	authType := strings.ToLower(strings.TrimSpace(req.Type))
	if authType == "" {
		authType = "internal"
	}
	if authType != "internal" && authType != "ldap" {
		return c.JSON(http.StatusBadRequest, map[string]interface{}{
			"error": "Invalid authentication type",
		})
	}

	if loginThrottled(c, h.logins, req.Username) {
		return c.JSON(http.StatusTooManyRequests, map[string]interface{}{
			"error": tooManyLoginAttempts,
		})
	}
	user, authErr := h.authenticatePasswordWithFallback(c.Request().Context(), req.Username, req.Password, authType)
	if authErr != nil || user == nil {
		h.loginFailed(c, req.Username, authErr)
		return c.JSON(http.StatusUnauthorized, map[string]interface{}{
			"error": "Invalid credentials",
		})
	}
	h.logins.succeeded(req.Username, c.RealIP())

	// Generate JWT token. The source is the backend that succeeded, including
	// fallback, not the type the client asked for.
	token, _, err := h.generateSessionToken(c.Request().Context(), user.Username, user.IsAdmin, passwordhash.IsDisallowedDefaultHash(user.PasswordHash), user.AuthSource, user.ExternalID)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]interface{}{
			"error": "Failed to generate token",
		})
	}

	scope := "user"
	if user.IsAdmin {
		scope = "admin"
	}

	// Wrap in data field for UI compatibility
	return c.JSON(http.StatusOK, map[string]interface{}{
		"success": true,
		"data": LoginResponse{
			Token: token,
			Scope: scope,
			User: struct {
				Admin              bool   `json:"admin"`
				Username           string `json:"username"`
				MustChangePassword bool   `json:"must_change_password,omitempty"`
			}{
				Admin:              user.IsAdmin,
				Username:           user.Username,
				MustChangePassword: passwordhash.IsDisallowedDefaultHash(user.PasswordHash),
			},
		},
	})
}

// GetProfile handles GET /api/v3/auth/me
func (h *AuthHandler) GetProfile(c echo.Context) error {
	// Get user from context (set by JWT middleware)
	user := c.Get("user")
	if user == nil {
		return c.JSON(http.StatusUnauthorized, map[string]interface{}{
			"error": "Not authenticated",
		})
	}

	token, ok := user.(*jwt.Token)
	if !ok {
		return c.JSON(http.StatusUnauthorized, map[string]interface{}{
			"error": "Invalid token",
		})
	}

	claims, ok := token.Claims.(*JWTClaims)
	if !ok {
		return c.JSON(http.StatusUnauthorized, map[string]interface{}{
			"error": "Invalid claims",
		})
	}

	role := "user"
	if claims.Admin {
		role = "admin"
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"success": true,
		"data": map[string]interface{}{
			"username": claims.Username,
			"admin":    claims.Admin,
			"role":     role,
		},
	})
}

// JWTMiddleware returns the JWT middleware function
func (h *AuthHandler) JWTMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if h.jwtSecret == "" {
				return c.JSON(http.StatusInternalServerError, map[string]interface{}{
					"error": "JWT authentication is not configured",
				})
			}

			if h.authenticateWithAuthTokenHeader(c) {
				return next(c)
			}

			token, claims, src, err := h.parseAuthToken(c)
			if err != nil {
				httpErr, ok := err.(*echo.HTTPError)
				if ok {
					return c.JSON(httpErr.Code, map[string]interface{}{
						"error": httpErr.Message,
					})
				}
				return c.JSON(http.StatusUnauthorized, map[string]interface{}{
					"error": "Invalid token",
				})
			}
			if src == authSourceCookie && cookieAuthNeedsOriginCheck(c.Request()) && !h.validateCSRFForCookieAuth(c) {
				return c.JSON(http.StatusForbidden, map[string]interface{}{
					"error": "CSRF validation failed",
				})
			}

			if claims.ID != "" && h.sessionStore != nil {
				revoked, err := h.sessionIsRevoked(c, claims.ID)
				if err != nil {
					return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{"error": "Session lookup unavailable"})
				}
				if revoked {
					return c.JSON(http.StatusUnauthorized, map[string]interface{}{"error": "Token revoked"})
				}
			}
			ended, err := h.sessionAccountEnded(c, claims)
			if err != nil {
				return c.JSON(http.StatusServiceUnavailable, map[string]interface{}{"error": "Account lookup unavailable"})
			}
			if ended {
				return c.JSON(http.StatusUnauthorized, map[string]interface{}{"error": "Session ended"})
			}

			c.Set("user", token)
			if passwordChangeRequiredBlocks(c, claims) {
				return c.JSON(http.StatusForbidden, map[string]interface{}{
					"error": "Password change required",
				})
			}
			return next(c)
		}
	}
}

// ldapDirectoryOrNil keeps a nil *LDAPAuthService as a nil interface.
// A typed nil would make Enabled() panic and would not compare equal to nil.
func ldapDirectoryOrNil(svc *services.LDAPAuthService) ldapDirectory {
	if svc == nil {
		return nil
	}
	return svc
}

// generateToken generates a local-account JWT and returns token + sessionId.
func (h *AuthHandler) generateToken(username string, admin bool, mustChangePassword bool) (string, string, error) {
	return h.generateSessionToken(context.Background(), username, admin, mustChangePassword, "", "")
}

// generateSessionToken generates a JWT for the backend that authenticated the user.
// authSource "internal" is stored as empty so older local tokens and new ones match.
// externalID is recorded only for LDAP (the directory DN).
func (h *AuthHandler) generateSessionToken(ctx context.Context, username string, admin bool, mustChangePassword bool, authSource, externalID string) (string, string, error) {
	sessionID := newSessionID()
	if authSource == services.AuthSourceInternal {
		authSource = ""
	}
	if authSource != services.AuthSourceLDAP {
		externalID = ""
	}
	epoch, err := h.sessionEpochFor(ctx, username, authSource)
	if err != nil {
		return "", "", err
	}
	claims := &JWTClaims{
		Username:           username,
		Admin:              admin,
		MustChangePassword: mustChangePassword,
		AuthSource:         authSource,
		ExternalID:         externalID,
		SessionEpoch:       epoch,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        sessionID,
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Duration(h.expireHours) * time.Hour)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    "homer-core",
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(h.jwtSecret))
	if err != nil {
		return "", "", err
	}
	return signed, sessionID, nil
}

func newSessionID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))
	}
	return hex.EncodeToString(buf)
}

// authenticateWithAuthTokenHeader validates Auth-Token (or api_settings.auth_token_header)
// against the coordinator settings DuckDB auth_token table and sets context "user" to a synthetic JWT (homer-app parity).
func (h *AuthHandler) authenticateWithAuthTokenHeader(c echo.Context) bool {
	if !h.apiSettings.EnableTokenAccess || h.authTokenSvc == nil {
		return false
	}
	hdr := strings.TrimSpace(h.apiSettings.AuthTokenHeader)
	if hdr == "" {
		hdr = "Auth-Token"
	}
	raw := strings.TrimSpace(c.Request().Header.Get(hdr))
	if raw == "" {
		return false
	}
	item, err := h.authTokenSvc.LookupValidAPIAccessToken(c.Request().Context(), raw)
	if err != nil || item == nil {
		return false
	}
	token := h.jwtTokenFromAuthTokenItem(item)
	// A disabled account cannot keep working through the tokens it issued.
	if disabled, err := h.apiTokenAccountDisabled(c, apiTokenCreator(item)); err != nil || disabled {
		return false
	}
	c.Set("user", token)
	return true
}

type authTokenUserObject struct {
	Username  string `json:"username"`
	UserGroup string `json:"user_group"`
}

// apiTokenCreator is the username recorded when the token was created, or
// empty when the token does not name one.
func apiTokenCreator(item *services.AuthTokenItem) string {
	var uo authTokenUserObject
	if len(item.UserObject) > 0 && json.Unmarshal(item.UserObject, &uo) == nil && strings.TrimSpace(uo.Username) != "" {
		return strings.TrimSpace(uo.Username)
	}
	return strings.TrimSpace(item.CreatorGUID)
}

func (h *AuthHandler) jwtTokenFromAuthTokenItem(item *services.AuthTokenItem) *jwt.Token {
	userName := "guest"
	isAdmin := false
	if len(item.UserObject) > 0 {
		var uo authTokenUserObject
		if err := json.Unmarshal(item.UserObject, &uo); err == nil {
			if uo.Username != "" {
				userName = uo.Username
			}
			if strings.EqualFold(uo.UserGroup, "admin") {
				isAdmin = true
			}
		}
	}
	claims := &JWTClaims{
		Username: userName,
		Admin:    isAdmin,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: "auth-token:" + item.GUID,
		},
	}
	return &jwt.Token{
		Valid:  true,
		Claims: claims,
	}
}

func (h *AuthHandler) findProvider(name string) *OAuthProvider {
	for i := range h.providers {
		if strings.EqualFold(h.providers[i].Name, name) {
			return &h.providers[i]
		}
	}
	return nil
}
