// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package handlers

import (
	"sync"
	"time"
)

// An entry in these stores is removed when it is used. One that is never used
// (an abandoned OAuth login, the logout of a session nobody presents again)
// used to stay in memory until restart, and GET /auth/oauth2/{provider}/redirect
// adds one without authentication. Writes now sweep expired entries at most
// once per storeSweepInterval. Stores of pending logins are also capped at
// maxPendingEntries; when full, the entry closest to expiry makes room.
const (
	storeSweepInterval = time.Minute
	maxPendingEntries  = 10000
)

type storeSweeper struct {
	last time.Time
}

// due reports whether a write should sweep now: the interval passed, or the
// store reached its cap.
func (s *storeSweeper) due(now time.Time, size int) bool {
	if size < maxPendingEntries && now.Sub(s.last) < storeSweepInterval {
		return false
	}
	s.last = now
	return true
}

func sweepExpired[V any](m map[string]V, now time.Time, expires func(V) time.Time) {
	for key, value := range m {
		if at := expires(value); !at.IsZero() && now.After(at) {
			delete(m, key)
		}
	}
}

// makeRoom keeps a capped store below maxPendingEntries before an insert.
func makeRoom[V any](m map[string]V, expires func(V) time.Time) {
	for len(m) >= maxPendingEntries {
		var oldest string
		var oldestAt time.Time
		found := false
		for key, value := range m {
			if at := expires(value); !found || at.Before(oldestAt) {
				oldest, oldestAt, found = key, at, true
			}
		}
		if !found {
			return
		}
		delete(m, oldest)
	}
}

type sessionEntry struct {
	expiresAt time.Time
}

// SessionStore keeps revoked session IDs in memory. It is never capped: a
// revocation dropped early would make a logged-out session valid again.
type SessionStore struct {
	mu      sync.Mutex
	entries map[string]sessionEntry
	sweeper storeSweeper
}

func NewSessionStore() *SessionStore {
	return &SessionStore{
		entries: make(map[string]sessionEntry),
	}
}

func (s *SessionStore) Revoke(sessionID string, expiresAt time.Time) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now := time.Now(); s.sweeper.due(now, 0) {
		sweepExpired(s.entries, now, func(e sessionEntry) time.Time { return e.expiresAt })
	}
	s.entries[sessionID] = sessionEntry{expiresAt: expiresAt}
}

func (s *SessionStore) IsRevoked(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[sessionID]
	if !ok {
		return false
	}
	if !entry.expiresAt.IsZero() && time.Now().After(entry.expiresAt) {
		delete(s.entries, sessionID)
		return false
	}
	return true
}

type oneTimeEntry struct {
	login     sharedLogin
	expiresAt time.Time
}

// OneTimeTokenStore keeps OAuth2 one-time tokens in memory
type OneTimeTokenStore struct {
	mu      sync.Mutex
	entries map[string]oneTimeEntry
	sweeper storeSweeper
}

func NewOneTimeTokenStore() *OneTimeTokenStore {
	return &OneTimeTokenStore{
		entries: make(map[string]oneTimeEntry),
	}
}

func (s *OneTimeTokenStore) Put(token string, login sharedLogin, ttl time.Duration) {
	if token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	expires := func(e oneTimeEntry) time.Time { return e.expiresAt }
	if s.sweeper.due(now, len(s.entries)) {
		sweepExpired(s.entries, now, expires)
		makeRoom(s.entries, expires)
	}
	s.entries[token] = oneTimeEntry{
		login:     login,
		expiresAt: now.Add(ttl),
	}
}

const maxOAuthLinkAttempts = 5

// oauthLinkPending is a short-lived proof that an OAuth callback matched an
// existing unbound local account. It is not a session.
type oauthLinkPending struct {
	Username       string
	Issuer         string
	Subject        string
	Email          string
	Display        string
	StaffAdmin     bool
	AllowProvision bool
	// Binding is the SHA-256 of the flow cookie of the browser that completed
	// the OAuth callback. Only that browser may present the link token.
	Binding   string
	Attempts  int
	ExpiresAt time.Time
}

// OAuthLinkStore keeps password-proof link tokens in memory.
// A link token must never be accepted by the one-time login exchange.
type OAuthLinkStore struct {
	mu      sync.Mutex
	entries map[string]oauthLinkPending
	sweeper storeSweeper
}

func NewOAuthLinkStore() *OAuthLinkStore {
	return &OAuthLinkStore{entries: make(map[string]oauthLinkPending)}
}

func (s *OAuthLinkStore) Put(token string, entry oauthLinkPending, ttl time.Duration) {
	if s == nil || token == "" {
		return
	}
	now := time.Now()
	entry.ExpiresAt = now.Add(ttl)
	entry.Attempts = 0
	s.mu.Lock()
	defer s.mu.Unlock()
	expires := func(e oauthLinkPending) time.Time { return e.ExpiresAt }
	if s.sweeper.due(now, len(s.entries)) {
		sweepExpired(s.entries, now, expires)
		makeRoom(s.entries, expires)
	}
	s.entries[token] = entry
}

func (s *OAuthLinkStore) peek(token string) (oauthLinkPending, bool) {
	entry, ok := s.entries[token]
	if !ok {
		return oauthLinkPending{}, false
	}
	if time.Now().After(entry.ExpiresAt) {
		delete(s.entries, token)
		return oauthLinkPending{}, false
	}
	return entry, true
}

// Peek returns a still-valid link token without consuming it.
func (s *OAuthLinkStore) Peek(token string) (oauthLinkPending, bool) {
	if s == nil || token == "" {
		return oauthLinkPending{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peek(token)
}

// Consume removes a still-valid link token.
func (s *OAuthLinkStore) Consume(token string) (oauthLinkPending, bool) {
	if s == nil || token == "" {
		return oauthLinkPending{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.peek(token)
	if !ok {
		return oauthLinkPending{}, false
	}
	delete(s.entries, token)
	return entry, true
}

// RecordFailure counts a wrong password. After maxOAuthLinkAttempts the token
// is deleted and remaining is 0. ok is false when the token is missing.
func (s *OAuthLinkStore) RecordFailure(token string) (remaining int, ok bool) {
	if s == nil || token == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, found := s.peek(token)
	if !found {
		return 0, false
	}
	entry.Attempts++
	if entry.Attempts >= maxOAuthLinkAttempts {
		delete(s.entries, token)
		return 0, true
	}
	s.entries[token] = entry
	return maxOAuthLinkAttempts - entry.Attempts, true
}

func (s *OneTimeTokenStore) Consume(token string) (sharedLogin, bool) {
	if token == "" {
		return sharedLogin{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[token]
	if !ok {
		return sharedLogin{}, false
	}
	delete(s.entries, token)
	if time.Now().After(entry.expiresAt) {
		return sharedLogin{}, false
	}
	return entry.login, true
}
