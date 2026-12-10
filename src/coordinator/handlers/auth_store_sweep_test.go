// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"fmt"
	"testing"
	"time"
)

// GET /api/v4/auth/oauth2/{provider}/redirect is public and stores a state for
// every call. A state was only removed by its callback, so abandoned logins
// (or a client calling the endpoint in a loop) grew the map until restart.
func TestOAuthStateStoreDropsAbandonedStates(t *testing.T) {
	store := NewOAuthStateStore()
	for i := 0; i < 100; i++ {
		store.Put(fmt.Sprintf("abandoned-%d", i), oauthStateEntry{ProviderName: "idp"}, -time.Second)
	}
	// The next write after the sweep interval clears them.
	store.sweeper.last = time.Now().Add(-2 * storeSweepInterval)
	store.Put("live", oauthStateEntry{ProviderName: "idp", PKCEVerifier: "verifier"}, time.Minute)

	if got := len(store.m); got != 1 {
		t.Fatalf("entries after sweep: got %d want 1", got)
	}
	entry, ok := store.Take("live")
	if !ok || entry.ProviderName != "idp" || entry.PKCEVerifier != "verifier" {
		t.Fatalf("live state lost: %+v %v", entry, ok)
	}
}

func TestOAuthStateStoreIsCapped(t *testing.T) {
	store := NewOAuthStateStore()
	const extra = 50
	for i := 0; i < maxPendingEntries+extra; i++ {
		// Later states expire later, so the first ones are the eviction order.
		store.Put(fmt.Sprintf("state-%d", i), oauthStateEntry{ProviderName: "idp"}, time.Hour+time.Duration(i)*time.Millisecond)
	}
	if got := len(store.m); got > maxPendingEntries {
		t.Fatalf("store grew to %d entries, cap is %d", got, maxPendingEntries)
	}
	if _, ok := store.Take(fmt.Sprintf("state-%d", maxPendingEntries+extra-1)); !ok {
		t.Fatal("the newest state was evicted")
	}
	if _, ok := store.Take("state-0"); ok {
		t.Fatal("the state closest to expiry was kept over newer ones")
	}
}

func TestOneTimeAndLinkStoresDropExpiredEntries(t *testing.T) {
	oneTime := NewOneTimeTokenStore()
	oneTime.Put("stale", sharedLogin{Username: "alice"}, -time.Second)
	oneTime.sweeper.last = time.Now().Add(-2 * storeSweepInterval)
	oneTime.Put("fresh", sharedLogin{Username: "bob", Admin: true}, time.Minute)
	if got := len(oneTime.entries); got != 1 {
		t.Fatalf("one-time entries: got %d want 1", got)
	}
	if login, ok := oneTime.Consume("fresh"); !ok || login.Username != "bob" || !login.Admin {
		t.Fatal("fresh one-time token lost")
	}

	link := NewOAuthLinkStore()
	link.Put("stale", oauthLinkPending{Username: "alice"}, -time.Second)
	link.sweeper.last = time.Now().Add(-2 * storeSweepInterval)
	link.Put("fresh", oauthLinkPending{Username: "bob"}, time.Minute)
	if got := len(link.entries); got != 1 {
		t.Fatalf("link entries: got %d want 1", got)
	}
	if entry, ok := link.Consume("fresh"); !ok || entry.Username != "bob" {
		t.Fatal("fresh link token lost")
	}
}

// Revocations are swept when they expire and never evicted before that: a
// dropped revocation would make a logged-out session valid again.
func TestSessionStoreKeepsEveryUnexpiredRevocation(t *testing.T) {
	store := NewSessionStore()
	store.Revoke("expired", time.Now().Add(-time.Second))
	total := maxPendingEntries + 10
	for i := 0; i < total; i++ {
		store.Revoke(fmt.Sprintf("session-%d", i), time.Now().Add(time.Hour))
	}
	store.sweeper.last = time.Now().Add(-2 * storeSweepInterval)
	store.Revoke("last", time.Now().Add(time.Hour))

	if got, want := len(store.entries), total+1; got != want {
		t.Fatalf("revocations: got %d want %d", got, want)
	}
	for _, id := range []string{"session-0", fmt.Sprintf("session-%d", total-1), "last"} {
		if !store.IsRevoked(id) {
			t.Fatalf("revocation of %s was dropped", id)
		}
	}
	if store.IsRevoked("expired") {
		t.Fatal("expired revocation still reported")
	}
}
