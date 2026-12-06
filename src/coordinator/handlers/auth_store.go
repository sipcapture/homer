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

type sessionEntry struct {
	expiresAt time.Time
}

// SessionStore keeps revoked session IDs in memory
type SessionStore struct {
	mu      sync.Mutex
	entries map[string]sessionEntry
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
	username  string
	isAdmin   bool
	expiresAt time.Time
}

// OneTimeTokenStore keeps OAuth2 one-time tokens in memory
type OneTimeTokenStore struct {
	mu      sync.Mutex
	entries map[string]oneTimeEntry
}

func NewOneTimeTokenStore() *OneTimeTokenStore {
	return &OneTimeTokenStore{
		entries: make(map[string]oneTimeEntry),
	}
}

func (s *OneTimeTokenStore) Put(token, username string, isAdmin bool, ttl time.Duration) {
	if token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[token] = oneTimeEntry{
		username:  username,
		isAdmin:   isAdmin,
		expiresAt: time.Now().Add(ttl),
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
	Attempts       int
	ExpiresAt      time.Time
}

// OAuthLinkStore keeps password-proof link tokens in memory.
// A link token must never be accepted by the one-time login exchange.
type OAuthLinkStore struct {
	mu      sync.Mutex
	entries map[string]oauthLinkPending
}

func NewOAuthLinkStore() *OAuthLinkStore {
	return &OAuthLinkStore{entries: make(map[string]oauthLinkPending)}
}

func (s *OAuthLinkStore) Put(token string, entry oauthLinkPending, ttl time.Duration) {
	if s == nil || token == "" {
		return
	}
	entry.ExpiresAt = time.Now().Add(ttl)
	entry.Attempts = 0
	s.mu.Lock()
	defer s.mu.Unlock()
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

func (s *OneTimeTokenStore) Consume(token string) (string, bool, bool) {
	if token == "" {
		return "", false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[token]
	if !ok {
		return "", false, false
	}
	delete(s.entries, token)
	if time.Now().After(entry.expiresAt) {
		return "", false, false
	}
	return entry.username, entry.isAdmin, true
}
