// Copyright (C) 2025 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"sync"
	"time"
)

// oauthStateEntry holds CSRF state for the authorization code flow (and optional PKCE verifier).
type oauthStateEntry struct {
	ProviderName string
	PKCEVerifier string
	// Binding is the SHA-256 of the flow cookie given to the browser that
	// started this login (see auth_oauth_binding.go). Empty when the check is off.
	Binding   string
	ExpiresAt time.Time
}

// OAuthStateStore maps OAuth2 "state" query values to pending login metadata (in-memory).
type OAuthStateStore struct {
	mu      sync.Mutex
	m       map[string]oauthStateEntry
	sweeper storeSweeper
}

func NewOAuthStateStore() *OAuthStateStore {
	return &OAuthStateStore{m: make(map[string]oauthStateEntry)}
}

// Put stores entry under state. ExpiresAt is set from ttl.
func (s *OAuthStateStore) Put(state string, entry oauthStateEntry, ttl time.Duration) {
	if state == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The redirect endpoint is public, so this is the one store a client can
	// fill without logging in.
	now := time.Now()
	expires := func(e oauthStateEntry) time.Time { return e.ExpiresAt }
	if s.sweeper.due(now, len(s.m)) {
		sweepExpired(s.m, now, expires)
		makeRoom(s.m, expires)
	}
	entry.ExpiresAt = now.Add(ttl)
	s.m[state] = entry
}

// Take consumes a state entry if present and valid.
func (s *OAuthStateStore) Take(state string) (oauthStateEntry, bool) {
	if state == "" {
		return oauthStateEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[state]
	if !ok {
		return oauthStateEntry{}, false
	}
	delete(s.m, state)
	if time.Now().After(e.ExpiresAt) {
		return oauthStateEntry{}, false
	}
	return e, true
}
