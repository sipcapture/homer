// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/coordinator/services"
)

// accountLookupTimeout bounds the account check a request waits for.
const accountLookupTimeout = time.Second

// sessionEpochFor returns the session epoch a new token for username must
// carry. LDAP accounts have no local row and stay on epoch 0, and so does a
// handler without a user service.
func (h *AuthHandler) sessionEpochFor(ctx context.Context, username, authSource string) (int64, error) {
	if h.userService == nil || authSource == services.AuthSourceLDAP {
		return 0, nil
	}
	// Read the row itself, not the cached state: a token issued right after a
	// change must carry the new epoch.
	user, err := h.userService.GetUserByUsername(ctx, username)
	if err != nil {
		if err.Error() == "user not found" {
			return 0, nil
		}
		return 0, err
	}
	return user.SessionEpoch, nil
}

// sessionAccountEnded reports whether the local account behind a session no
// longer backs it: the account was deleted or disabled, or its password,
// admin flag or identity-provider link changed after the token was issued.
//
// A signed token alone cannot show any of that, and a session lives for
// coordinator.jwt.expire_hours. LDAP sessions are not checked here, because
// the directory account has no local row.
func (h *AuthHandler) sessionAccountEnded(c echo.Context, claims *JWTClaims) (bool, error) {
	if h.userService == nil || claims == nil || claims.AuthSource == services.AuthSourceLDAP {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), accountLookupTimeout)
	defer cancel()
	state, err := h.userService.AccountState(ctx, claims.Username)
	if err != nil {
		slog.Error("account lookup failed", "error", err)
		return false, err
	}
	return !state.Exists || !state.Active || state.SessionEpoch != claims.SessionEpoch, nil
}

// apiTokenAccountDisabled reports whether the local account that created an
// API token is disabled. A creator without a local row is a directory account
// or a token imported from homer-app, and is not judged here. Tokens of a
// deleted or demoted account are switched off when that change is made.
func (h *AuthHandler) apiTokenAccountDisabled(c echo.Context, username string) (bool, error) {
	if h.userService == nil || username == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), accountLookupTimeout)
	defer cancel()
	state, err := h.userService.AccountState(ctx, username)
	if err != nil {
		slog.Error("account lookup failed", "error", err)
		return false, err
	}
	return state.Exists && !state.Active, nil
}

// confirmCurrentPassword decides whether the owner of an account may make the
// change they ask for. It returns 0 when they may, or an HTTP status and a
// message when they may not.
//
// A session is a cookie or a bearer token, and both can be taken from a
// browser or a script. Without this check, whoever holds one could set a
// password of their own and keep the account after the session ends. A new
// email address needs the same proof on an account that is not linked to an
// identity provider, because oauth2 link_by_email attaches the next verified
// login with that address to the account.
//
// A wrong current password counts as a failed login for the account, so a
// held session is not a way to try passwords without the login limit.
func confirmCurrentPassword(c echo.Context, logins *loginThrottle, users *services.UserService, user *services.User, email, password *string, current string) (int, string) {
	changesPassword := password != nil
	changesEmail := email != nil &&
		!strings.EqualFold(strings.TrimSpace(*email), strings.TrimSpace(user.Email)) &&
		strings.TrimSpace(user.OAuthSubject) == ""
	if !changesPassword && !changesEmail {
		return 0, ""
	}
	if current == "" {
		if changesPassword && strings.TrimSpace(user.OAuthSubject) != "" {
			// The account was made by a login through the identity
			// provider, and nobody knows the password it was given.
			return http.StatusBadRequest, "current_password is required. This account signs in through an identity provider; an administrator can set a password for it"
		}
		return http.StatusBadRequest, "current_password is required to change the password or the email address"
	}
	if loginThrottled(c, logins, user.Username) {
		return http.StatusTooManyRequests, tooManyLoginAttempts
	}
	if !users.CheckPassword(user, current) {
		logins.failed(user.Username, c.RealIP())
		return http.StatusForbidden, "Current password is incorrect"
	}
	return 0, ""
}

// APITokenRole reports whether raw is an API token that may be used now, and
// whether it belongs to an administrator. It applies what the Auth-Token
// header applies to an HTTP request: token access is enabled, the token is
// active, not expired and within its call limit, and the account that made it
// is not disabled. The FlightSQL proxy uses it to accept API tokens.
func (h *AuthHandler) APITokenRole(ctx context.Context, raw string) (admin, ok bool) {
	if !h.apiSettings.EnableTokenAccess || h.authTokenSvc == nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, accountLookupTimeout)
	defer cancel()
	item, err := h.authTokenSvc.LookupValidAPIAccessToken(ctx, raw)
	if err != nil || item == nil {
		return false, false
	}
	if creator := apiTokenCreator(item); h.userService != nil && creator != "" {
		state, err := h.userService.AccountState(ctx, creator)
		if err != nil || (state.Exists && !state.Active) {
			return false, false
		}
	}
	claims, _ := h.jwtTokenFromAuthTokenItem(item).Claims.(*JWTClaims)
	return claims != nil && claims.Admin, true
}
