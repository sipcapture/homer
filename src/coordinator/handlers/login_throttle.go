// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"crypto/sha256"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
)

const (
	// loginFailureWindow is how long a failed password attempt counts.
	loginFailureWindow = 5 * time.Minute
	// DefaultLoginMaxFailures is the number of failed attempts one client may
	// make against one username inside the window.
	DefaultLoginMaxFailures = 10
	// A username is limited across all clients, and a client across all
	// usernames, at these multiples of the per-pair limit. They stop a guesser
	// who rotates source addresses or sprays one password over many names.
	loginUsernameFactor = 3
	loginClientFactor   = 10
	// loginThrottleEntries bounds the memory of the counters.
	loginThrottleEntries = 100000
	// loginKnownClient is how long a client that logged in to an account is
	// remembered for it. The limit of a username across all clients does not
	// hold such a client back: without that, anyone who can reach the login
	// could keep an account locked by failing for its name from a few
	// addresses, and the owner would be refused with the right password.
	loginKnownClient = 30 * 24 * time.Hour
)

// loginThrottle counts failed password attempts and refuses further ones for
// a while. Password login had no limit at all: anyone who could reach the
// coordinator could try passwords for a known username as fast as the server
// answered. The counters live in the memory of one coordinator process, so
// each replica keeps its own.
type loginThrottle struct {
	mu      sync.Mutex
	max     int
	now     func() time.Time
	entries map[[16]byte]loginFailures
}

type loginFailures struct {
	count int
	until time.Time
}

// newLoginThrottle returns a throttle that allows max failures per username
// and client inside the window. Zero selects DefaultLoginMaxFailures and a
// negative value switches the throttle off.
func newLoginThrottle(max int) *loginThrottle {
	if max == 0 {
		max = DefaultLoginMaxFailures
	}
	return &loginThrottle{max: max, now: time.Now, entries: make(map[[16]byte]loginFailures)}
}

type loginCounter struct {
	key   [16]byte
	limit int
}

// The key is a digest, so a long username in a request costs no memory.
func loginKey(kind byte, parts ...string) [16]byte {
	h := sha256.New()
	h.Write([]byte{kind})
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	var key [16]byte
	copy(key[:], h.Sum(nil))
	return key
}

// loginClient names the network a request came from: the address for IPv4,
// the /64 for IPv6, where one host has a whole prefix to pick addresses from.
func loginClient(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is6() {
		if prefix, err := addr.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}

func (t *loginThrottle) counters(username, ip string) []loginCounter {
	username = strings.ToLower(strings.TrimSpace(username))
	client := loginClient(ip)
	return []loginCounter{
		{loginKey('p', username, client), t.max},
		{loginKey('u', username), t.max * loginUsernameFactor},
		{loginKey('c', client), t.max * loginClientFactor},
	}
}

// retryAfter returns how long the caller has to wait before another password
// attempt for username, or 0 when it may try now.
func (t *loginThrottle) retryAfter(username, ip string) time.Duration {
	if t == nil || t.max < 0 {
		return 0
	}
	now := t.now()
	var wait time.Duration
	t.mu.Lock()
	defer t.mu.Unlock()
	counters := t.counters(username, ip)
	known := t.knownLocked(username, ip, now)
	for i, c := range counters {
		if i == usernameCounter && known {
			continue
		}
		f, ok := t.entries[c.key]
		if !ok {
			continue
		}
		if !now.Before(f.until) {
			delete(t.entries, c.key)
			continue
		}
		if f.count >= c.limit && f.until.Sub(now) > wait {
			wait = f.until.Sub(now)
		}
	}
	return wait
}

// usernameCounter is the place of the username counter in counters.
const usernameCounter = 1

func knownClientKey(username, ip string) [16]byte {
	return loginKey('k', strings.ToLower(strings.TrimSpace(username)), loginClient(ip))
}

// knownLocked reports whether this client logged in to username within
// loginKnownClient. Called with the lock held.
func (t *loginThrottle) knownLocked(username, ip string, now time.Time) bool {
	key := knownClientKey(username, ip)
	f, ok := t.entries[key]
	if !ok {
		return false
	}
	if !now.Before(f.until) {
		delete(t.entries, key)
		return false
	}
	return true
}

// failed records one failed password attempt.
func (t *loginThrottle) failed(username, ip string) {
	if t == nil || t.max < 0 {
		return
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.counters(username, ip) {
		f, ok := t.entries[c.key]
		if !ok || !now.Before(f.until) {
			if !ok && len(t.entries) >= loginThrottleEntries {
				t.makeRoom(now)
			}
			f = loginFailures{until: now.Add(loginFailureWindow)}
		}
		f.count++
		t.entries[c.key] = f
	}
}

// succeeded forgets the failures of this client against this username and
// remembers the client for the account. The counters for the username and for
// the client alone are kept: a guesser who owns an account must not reset them
// by logging in to it between guesses.
func (t *loginThrottle) succeeded(username, ip string) {
	if t == nil || t.max < 0 {
		return
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, t.counters(username, ip)[0].key)
	key := knownClientKey(username, ip)
	if _, ok := t.entries[key]; !ok && len(t.entries) >= loginThrottleEntries {
		t.makeRoom(now)
	}
	t.entries[key] = loginFailures{until: now.Add(loginKnownClient)}
}

// makeRoom drops expired counters and, if the map is still full, a tenth of
// the rest. Called with the lock held.
func (t *loginThrottle) makeRoom(now time.Time) {
	for key, f := range t.entries {
		if !now.Before(f.until) {
			delete(t.entries, key)
		}
	}
	drop := len(t.entries) - loginThrottleEntries*9/10
	for key := range t.entries {
		if drop <= 0 {
			break
		}
		delete(t.entries, key)
		drop--
	}
}

// loginThrottled answers 429 with Retry-After when the caller has used up its
// password attempts for username, and reports whether it did.
func loginThrottled(c echo.Context, t *loginThrottle, username string) bool {
	wait := t.retryAfter(username, c.RealIP())
	if wait <= 0 {
		return false
	}
	c.Response().Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	return true
}

const tooManyLoginAttempts = "Too many failed attempts. Try again later."

func writeLoginThrottled(c echo.Context) error {
	return writeError(c, http.StatusTooManyRequests, "Too Many Requests", tooManyLoginAttempts)
}
