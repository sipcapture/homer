// Copyright (C) 2025 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/coordinator/services"
	"golang.org/x/oauth2"
)

// oauthOtherBrowserMessage is shown on the login page when the flow cookie is
// missing or belongs to another login.
const oauthOtherBrowserMessage = "This sign-in was not started in this browser. Start it again from the Homer login page."

// V4OAuth2Redirect handles GET /api/v4/auth/oauth2/{provider}/redirect
func (h *AuthHandler) V4OAuth2Redirect(c echo.Context) error {
	name := c.Param("provider")
	provider := h.findProvider(name)
	if provider == nil || !provider.Enable {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Provider not found")
	}
	if provider.OAuth2Config == nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", "OAuth2 authorization code flow is not configured for this provider")
	}

	state, err := randomURLSafeState()
	if err != nil {
		return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to generate OAuth2 state")
	}
	var pkceVerifier string
	opts := []oauth2.AuthCodeOption{}
	if provider.UsePKCE {
		v, ch, err := newPKCEVerifierChallenge()
		if err != nil {
			return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to generate PKCE verifier")
		}
		pkceVerifier = v
		opts = append(opts,
			oauth2.SetAuthURLParam("code_challenge", ch),
			oauth2.SetAuthURLParam("code_challenge_method", "S256"),
		)
	}
	// The cookie ties the rest of the login to this browser, so a callback or
	// token URL handed to someone else is refused.
	binding, err := h.startOAuthFlowBinding(c)
	if err != nil {
		return writeError(c, http.StatusInternalServerError, "Server Error", "Failed to generate OAuth2 state")
	}
	if err := h.putOAuthState(c, state, oauthStateEntry{ProviderName: provider.Name, PKCEVerifier: pkceVerifier, Binding: binding}); err != nil {
		return writeError(c, http.StatusServiceUnavailable, "Service Unavailable", "Failed to store OAuth state")
	}

	authURL := provider.OAuth2Config.AuthCodeURL(state, opts...)
	return c.Redirect(http.StatusFound, authURL)
}

// V4OAuth2Callback handles GET /api/v4/auth/oauth2/{provider}/callback
func (h *AuthHandler) V4OAuth2Callback(c echo.Context) error {
	name := c.Param("provider")
	provider := h.findProvider(name)
	if provider == nil || !provider.Enable || provider.OAuth2Config == nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Provider not found")
	}

	if errParam := c.QueryParam("error"); errParam != "" {
		desc := c.QueryParam("error_description")
		msg := errParam
		if desc != "" {
			msg = msg + ": " + desc
		}
		return h.oauthRedirectWithError(c, provider, msg)
	}

	code := c.QueryParam("code")
	state := c.QueryParam("state")
	if code == "" || state == "" {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Authorization code and state are required")
	}

	entry, ok := h.takeOAuthState(c, state)
	if !ok || entry.ProviderName != provider.Name {
		return writeError(c, http.StatusBadRequest, "Bad Request", "Invalid or expired OAuth2 state")
	}
	// Checked before the code is spent: this callback URL may have been built
	// in another browser and sent here.
	if !h.oauthFlowMatches(c, entry.Binding) {
		slog.Warn("oauth2 callback refused: login was started in another browser", "provider", provider.Name)
		return h.oauthRedirectWithError(c, provider, oauthOtherBrowserMessage)
	}
	h.renewOAuthFlowCookie(c)

	ctx, cancel := context.WithTimeout(c.Request().Context(), 45*time.Second)
	defer cancel()

	exchangeOpts := []oauth2.AuthCodeOption{}
	if entry.PKCEVerifier != "" {
		exchangeOpts = append(exchangeOpts, oauth2.SetAuthURLParam("code_verifier", entry.PKCEVerifier))
	}

	tok, err := provider.OAuth2Config.Exchange(ctx, code, exchangeOpts...)
	if err != nil {
		return h.oauthRedirectWithError(c, provider, "token exchange failed: "+err.Error())
	}

	client := provider.OAuth2Config.Client(ctx, tok)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, provider.ProfileURL, nil)
	if err != nil {
		return h.oauthRedirectWithError(c, provider, "failed to build profile request")
	}
	resp, err := client.Do(req)
	if err != nil {
		return h.oauthRedirectWithError(c, provider, "profile request failed: "+err.Error())
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return h.oauthRedirectWithError(c, provider, "failed to read profile response")
	}
	if resp.StatusCode != http.StatusOK {
		return h.oauthRedirectWithError(c, provider, fmt.Sprintf("profile HTTP %d", resp.StatusCode))
	}

	var profile map[string]interface{}
	if err := json.Unmarshal(body, &profile); err != nil {
		return h.oauthRedirectWithError(c, provider, "invalid profile JSON")
	}

	email := oauthStringClaim(profile, "email")
	preferred := oauthStringClaim(profile, "preferred_username")
	sub := oauthStringClaim(profile, "sub")
	display := oauthStringClaim(profile, "name")
	if display == "" {
		display = preferred
	}
	if display == "" {
		display = email
	}

	idIss, idSub, idVerified := oauthIDTokenClaims(tok)
	if sub != "" && idSub != "" && sub != idSub {
		return h.oauthRedirectWithError(c, provider, "OAuth subject mismatch between userinfo and id_token")
	}
	if sub == "" {
		sub = idSub
	}
	if sub == "" {
		return h.oauthRedirectWithError(c, provider, "OAuth profile did not contain sub")
	}
	tokenURL := ""
	if provider.OAuth2Config != nil {
		tokenURL = provider.OAuth2Config.Endpoint.TokenURL
	}
	issuer, err := oauthResolveIssuer(oauthStringClaim(profile, "iss"), idIss, provider.Issuer, tokenURL)
	if err != nil {
		return h.oauthRedirectWithError(c, provider, err.Error())
	}

	username := oauthPickUsername(preferred, email, sub)
	if username == "" {
		return h.oauthRedirectWithError(c, provider, "OAuth profile did not contain a usable username (preferred_username, email, or sub)")
	}

	groups := oauthCollectGroups(profile, provider.GroupClaim)
	staffAdmin := oauthMatchAdminGroup(groups, provider.AdminGroups)
	if len(provider.AdminGroups) > 0 {
		claimKey := strings.TrimSpace(provider.GroupClaim)
		if claimKey == "" {
			claimKey = "groups"
		}
		_, claimPresent := profile[claimKey]
		slog.Debug("oauth2 admin group check",
			"provider", provider.Name,
			"group_claim", claimKey,
			"claim_present", claimPresent,
			"parsed_groups", groups,
			"admin_groups", provider.AdminGroups,
			"admin_match", staffAdmin,
		)
	}

	u, err := h.resolveOrProvisionOAuthUser(ctx, provider, oauthLoginIdentity{
		Issuer:        issuer,
		Subject:       sub,
		Username:      username,
		Email:         email,
		EmailVerified: oauthEmailVerified(profile) || idVerified,
		Display:       display,
		StaffAdmin:    staffAdmin,
	})
	var linkErr *oauthLinkRequiredError
	if errors.As(err, &linkErr) {
		return h.redirectOAuthLink(c, provider, linkErr, entry.Binding)
	}
	if err != nil {
		return h.oauthRedirectWithError(c, provider, err.Error())
	}

	cacheOAuthAvatar(h, u.Username, profile, client, provider)

	isAdmin := u.IsAdmin || staffAdmin

	one := newSessionID()
	if h.oneTimeStore != nil {
		if err := h.putOneTimeToken(c, one, sharedLogin{Username: u.Username, Admin: isAdmin, Binding: entry.Binding}); err != nil {
			return writeError(c, http.StatusServiceUnavailable, "Service Unavailable", "Failed to store OAuth login")
		}
	}

	target, err := resolveOAuthClientRedirect(c, provider)
	if err != nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", err.Error())
	}
	q := target.Query()
	q.Set("token", one)
	target.RawQuery = q.Encode()
	return c.Redirect(http.StatusFound, target.String())
}

func (h *AuthHandler) oauthRedirectWithError(c echo.Context, provider *OAuthProvider, detail string) error {
	u, err := oauthErrorClientRedirect(provider)
	if err != nil {
		return writeError(c, http.StatusBadRequest, "Bad Request", err.Error())
	}
	q := u.Query()
	q.Set("oauth_error", detail)
	u.RawQuery = q.Encode()
	return c.Redirect(http.StatusFound, u.String())
}

// oauthErrorClientRedirect returns a safe redirect base for OAuth errors (never uses redirect_uri).
func oauthErrorClientRedirect(provider *OAuthProvider) (*url.URL, error) {
	configured := strings.TrimSpace(provider.CallbackURL)
	if configured == "" {
		return &url.URL{Path: "/"}, nil
	}
	configured = strings.ReplaceAll(configured, "\\", "/")
	if strings.HasPrefix(configured, "//") || strings.ContainsAny(configured, "\r\n\t") {
		return nil, fmt.Errorf("invalid provider callback_url")
	}
	u, err := url.Parse(configured)
	if err != nil {
		return nil, fmt.Errorf("invalid provider callback_url")
	}
	if u.Hostname() != "" {
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("invalid provider callback_url")
		}
		return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawQuery: u.RawQuery}, nil
	}
	if u.Scheme != "" || u.User != nil || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return nil, fmt.Errorf("invalid provider callback_url")
	}
	return &url.URL{Path: u.Path, RawQuery: u.RawQuery}, nil
}

// resolveOAuthClientRedirect picks a safe post-login redirect URL.
// A configured callback_url is used as-is. Otherwise redirect_uri may only be a local path.
func resolveOAuthClientRedirect(c echo.Context, provider *OAuthProvider) (*url.URL, error) {
	if provider != nil && strings.TrimSpace(provider.CallbackURL) != "" {
		return oauthErrorClientRedirect(provider)
	}
	requested := ""
	if c != nil {
		requested = strings.TrimSpace(c.QueryParam("redirect_uri"))
	}
	// Browsers treat backslash as a slash, so /\evil.com is a protocol-relative URL.
	requested = strings.ReplaceAll(requested, "\\", "/")
	if requested == "" {
		return &url.URL{Path: "/"}, nil
	}
	if !isLocalURL(requested) {
		return nil, fmt.Errorf("invalid redirect URL")
	}
	u, err := url.Parse(requested)
	if err != nil {
		return nil, fmt.Errorf("invalid redirect URL")
	}
	if u.Hostname() != "" {
		return nil, fmt.Errorf("invalid redirect URL")
	}
	if u.Scheme != "" || u.User != nil || u.Opaque != "" {
		return nil, fmt.Errorf("invalid redirect URL")
	}
	if u.Path == "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return nil, fmt.Errorf("invalid redirect URL")
	}
	return &url.URL{Path: u.Path, RawQuery: u.RawQuery}, nil
}

// isLocalURL reports whether raw is a same-origin path.
// A scheme, a host, userinfo, or a protocol-relative form is rejected.
func isLocalURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "\\\t\r\n ") {
		return false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if strings.HasPrefix(raw, "//") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return false
	}
	if u.Hostname() != "" || u.Scheme != "" || u.User != nil || u.Opaque != "" {
		return false
	}
	return u.Path == "/" || (strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//"))
}

// oauthLoginIdentity is the OIDC identity taken from userinfo and the ID token.
// Username is only a display key for a new row. It is not an authentication key.
type oauthLoginIdentity struct {
	Issuer        string
	Subject       string
	Username      string
	Email         string
	EmailVerified bool
	Display       string
	StaffAdmin    bool
}

// oauthLinkRequiredError means an existing unbound local account has this
// username. The caller must not start a session until the local password is
// proved, or the user explicitly asks for a separate new account.
type oauthLinkRequiredError struct {
	Username       string
	Issuer         string
	Subject        string
	Email          string
	Display        string
	StaffAdmin     bool
	AllowProvision bool
}

func (e *oauthLinkRequiredError) Error() string {
	return "oauth identity is not linked; local password required"
}

func (e *oauthLinkRequiredError) pending() oauthLinkPending {
	return oauthLinkPending{
		Username:       e.Username,
		Issuer:         e.Issuer,
		Subject:        e.Subject,
		Email:          e.Email,
		Display:        e.Display,
		StaffAdmin:     e.StaffAdmin,
		AllowProvision: e.AllowProvision,
	}
}

func (h *AuthHandler) resolveOrProvisionOAuthUser(ctx context.Context, p *OAuthProvider, ident oauthLoginIdentity) (*services.User, error) {
	if h.userService == nil {
		return nil, fmt.Errorf("user database not configured")
	}
	issuer := services.NormalizeOAuthIssuer(ident.Issuer)
	subject := strings.TrimSpace(ident.Subject)
	username := strings.TrimSpace(ident.Username)
	if issuer == "" || subject == "" {
		return nil, fmt.Errorf("OAuth profile did not contain a stable issuer and subject")
	}
	if username == "" {
		return nil, fmt.Errorf("empty username")
	}

	if u, err := h.userService.GetUserByOAuth(ctx, issuer, subject); err == nil && u != nil {
		return oauthSessionUser(u, ident.StaffAdmin)
	} else if err != nil && !isMissingUser(err) {
		return nil, err
	}

	if p != nil && p.LinkByEmail && ident.EmailVerified && strings.TrimSpace(ident.Email) != "" {
		if u, err := h.userService.GetUserByEmail(ctx, ident.Email); err == nil && u != nil {
			if !u.IsActive {
				return nil, fmt.Errorf("user is disabled")
			}
			// Verified email may attach only to a non-admin account that has
			// no binding yet. Admin and already-linked accounts stay put.
			if !u.IsAdmin && strings.TrimSpace(u.OAuthSubject) == "" {
				if err := h.userService.BindOAuthIdentity(ctx, u.ID, issuer, subject); err != nil {
					return nil, err
				}
				u.OAuthIssuer = issuer
				u.OAuthSubject = subject
				return oauthSessionUser(u, ident.StaffAdmin)
			}
		} else if err != nil && !isMissingUser(err) {
			return nil, err
		}
	}

	existing, err := h.userService.GetUserByUsername(ctx, username)
	if err != nil && !isMissingUser(err) {
		return nil, err
	}
	if existing != nil {
		if !existing.IsActive {
			return nil, fmt.Errorf("user is disabled")
		}
		boundSubject := strings.TrimSpace(existing.OAuthSubject)
		sameBinding := boundSubject != "" && boundSubject == subject && services.NormalizeOAuthIssuer(existing.OAuthIssuer) == issuer
		if sameBinding {
			return oauthSessionUser(existing, ident.StaffAdmin)
		}
		if boundSubject == "" {
			// Do not sign this identity into the local account, and do not
			// copy its admin flag. Password proof or an explicit admin link
			// is required. A separate new user is offered only when provisioning
			// is enabled.
			return nil, &oauthLinkRequiredError{
				Username:       existing.Username,
				Issuer:         issuer,
				Subject:        subject,
				Email:          strings.TrimSpace(ident.Email),
				Display:        ident.Display,
				StaffAdmin:     ident.StaffAdmin,
				AllowProvision: p == nil || !p.SkipAutoProvision,
			}
		}
		if p != nil && p.SkipAutoProvision {
			return nil, fmt.Errorf("oauth identity is not linked to a Homer user")
		}
		alt, err := h.availableOAuthUsername(ctx, subject)
		if err != nil {
			return nil, err
		}
		return h.provisionOAuthUser(ctx, alt, ident.Email, ident.Display, issuer, subject, ident.StaffAdmin)
	}

	if p != nil && p.SkipAutoProvision {
		return nil, fmt.Errorf("oauth identity is not linked to a Homer user")
	}
	return h.provisionOAuthUser(ctx, username, ident.Email, ident.Display, issuer, subject, ident.StaffAdmin)
}

func oauthSessionUser(u *services.User, staffAdmin bool) (*services.User, error) {
	if u == nil {
		return nil, fmt.Errorf("user not found")
	}
	if !u.IsActive {
		return nil, fmt.Errorf("user is disabled")
	}
	if staffAdmin && !u.IsAdmin {
		cp := *u
		cp.IsAdmin = true
		return &cp, nil
	}
	return u, nil
}

func (h *AuthHandler) provisionOAuthUser(ctx context.Context, username, email, display, issuer, subject string, staffAdmin bool) (*services.User, error) {
	email = h.oauthEmailForNewUser(ctx, email)
	randPass, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("internal error")
	}
	id, err := h.userService.CreateUser(ctx, username, randPass, email, display, staffAdmin, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create user: %w", err)
	}
	if err := h.userService.BindOAuthIdentity(ctx, id, issuer, subject); err != nil {
		_, _ = h.userService.DeleteUser(ctx, id)
		return nil, err
	}
	return h.userService.GetUserByID(ctx, id)
}

func (h *AuthHandler) oauthEmailForNewUser(ctx context.Context, email string) string {
	email = strings.TrimSpace(email)
	if email == "" || h.userService == nil {
		return ""
	}
	if u, err := h.userService.GetUserByEmail(ctx, email); err == nil && u != nil {
		return ""
	}
	return email
}

func (h *AuthHandler) availableOAuthUsername(ctx context.Context, subject string) (string, error) {
	base := oauthSubjectUsername(subject)
	for i := 0; i < 20; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%d", base, i+1)
		}
		_, err := h.userService.GetUserByUsername(ctx, name)
		if isMissingUser(err) {
			return name, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("could not allocate a username for this oauth identity")
}

func oauthSubjectUsername(subject string) string {
	var b strings.Builder
	for _, r := range subject {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "user"
	}
	if len(s) > 80 {
		s = s[:80]
		s = strings.TrimRight(s, "-")
	}
	return "oidc-" + s
}

func isMissingUser(err error) bool {
	return err != nil && err.Error() == "user not found"
}

func oauthStringClaim(m map[string]interface{}, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

func oauthPickUsername(preferred, email, sub string) string {
	if strings.TrimSpace(preferred) != "" {
		return strings.TrimSpace(preferred)
	}
	email = strings.TrimSpace(strings.ToLower(email))
	if email != "" {
		return strings.ReplaceAll(email, "@", "_")
	}
	sub = strings.TrimSpace(sub)
	if sub != "" {
		return "oidc-" + strings.ReplaceAll(strings.ReplaceAll(sub, "|", "-"), " ", "")
	}
	return ""
}

func oauthCollectGroups(profile map[string]interface{}, claim string) []string {
	claim = strings.TrimSpace(claim)
	if claim == "" {
		claim = "groups"
	}
	v, ok := profile[claim]
	if !ok || v == nil {
		return nil
	}
	switch t := v.(type) {
	case string:
		if strings.TrimSpace(t) == "" {
			return nil
		}
		return []string{t}
	case []interface{}:
		out := make([]string, 0, len(t))
		for _, x := range t {
			switch e := x.(type) {
			case string:
				if strings.TrimSpace(e) != "" {
					out = append(out, strings.TrimSpace(e))
				}
			case map[string]interface{}:
				// Some IdPs (including Authentik-style payloads) return group objects
				// with a display name under "name" or "group_name".
				if n := oauthStringClaim(e, "name"); n != "" {
					out = append(out, n)
				} else if n := oauthStringClaim(e, "group_name"); n != "" {
					out = append(out, n)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func oauthMatchAdminGroup(groups, adminGroups []string) bool {
	if len(adminGroups) == 0 || len(groups) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(groups))
	for _, g := range groups {
		set[strings.TrimSpace(g)] = struct{}{}
	}
	for _, a := range adminGroups {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if _, ok := set[a]; ok {
			return true
		}
	}
	return false
}

func randomURLSafeState() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func newPKCEVerifierChallenge() (verifier string, challenge string, err error) {
	v := make([]byte, 32)
	if _, err = rand.Read(v); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(v)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
