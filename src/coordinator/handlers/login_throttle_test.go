// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func newTestThrottle(max int) (*loginThrottle, *time.Time) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	t := newLoginThrottle(max)
	t.now = func() time.Time { return now }
	return t, &now
}

func TestLoginThrottleLimitsOneClientAgainstOneUsername(t *testing.T) {
	th, now := newTestThrottle(3)
	const ip = "198.51.100.7"

	for i := 0; i < 3; i++ {
		if wait := th.retryAfter("admin", ip); wait != 0 {
			t.Fatalf("attempt %d refused after %d failures", i+1, i)
		}
		th.failed("admin", ip)
	}
	if wait := th.retryAfter("admin", ip); wait != loginFailureWindow {
		t.Fatalf("after 3 failures: wait %v want %v", wait, loginFailureWindow)
	}
	// Spelling the name differently is the same account.
	if th.retryAfter(" Admin ", ip) == 0 {
		t.Fatal("another spelling of the username is not limited")
	}
	// Other accounts and other clients are not held back by it.
	if th.retryAfter("alice", ip) != 0 {
		t.Fatal("another username from the same client is refused")
	}
	if th.retryAfter("admin", "198.51.100.8") != 0 {
		t.Fatal("the same username from another client is refused")
	}

	*now = now.Add(loginFailureWindow - time.Second)
	if wait := th.retryAfter("admin", ip); wait != time.Second {
		t.Fatalf("one second before the window ends: wait %v", wait)
	}
	*now = now.Add(time.Second)
	if th.retryAfter("admin", ip) != 0 {
		t.Fatal("still refused after the window")
	}
}

func TestLoginThrottleSuccessForgetsOnlyThePair(t *testing.T) {
	th, _ := newTestThrottle(3)
	const ip = "198.51.100.7"

	th.failed("admin", ip)
	th.failed("admin", ip)
	th.succeeded("admin", ip)
	th.failed("admin", ip)
	th.failed("admin", ip)
	if th.retryAfter("admin", ip) != 0 {
		t.Fatal("failures before a successful login still count against the pair")
	}

	// A guesser who owns the account "mallory" logs in to it between guesses
	// at other names. That must not reset what the client has used up.
	th, _ = newTestThrottle(1)
	for i := 0; i < loginClientFactor; i++ {
		th.failed(fmt.Sprintf("user%d", i), ip)
		th.succeeded("mallory", ip)
	}
	if th.retryAfter("yet-another-user", ip) == 0 {
		t.Fatal("a client that sprays usernames is not limited")
	}
	if th.retryAfter("yet-another-user", "198.51.100.8") != 0 {
		t.Fatal("another client is refused")
	}
}

func TestLoginThrottleLimitsAUsernameAcrossClients(t *testing.T) {
	th, _ := newTestThrottle(2)
	// Rotating the source address buys 3 times the per-client budget, not an
	// unlimited one.
	for i := 0; i < 2*loginUsernameFactor; i++ {
		ip := fmt.Sprintf("198.51.100.%d", i+1)
		if th.retryAfter("admin", ip) != 0 {
			t.Fatalf("refused after %d failures", i)
		}
		th.failed("admin", ip)
	}
	if th.retryAfter("admin", "203.0.113.200") == 0 {
		t.Fatal("a username guessed from many addresses is not limited")
	}
	if th.retryAfter("alice", "203.0.113.200") != 0 {
		t.Fatal("another username is refused")
	}
}

func TestLoginThrottleTreatsAnIPv6PrefixAsOneClient(t *testing.T) {
	th, _ := newTestThrottle(2)
	th.failed("admin", "2001:db8:1:2::1")
	th.failed("admin", "2001:db8:1:2:ffff::2")
	if th.retryAfter("admin", "2001:db8:1:2:abcd::3") == 0 {
		t.Fatal("addresses of one /64 are counted as separate clients")
	}
	if th.retryAfter("admin", "2001:db8:1:3::1") != 0 {
		t.Fatal("another /64 is refused")
	}
	if loginClient("::ffff:198.51.100.7") != "198.51.100.7" {
		t.Fatal("an IPv4-mapped address is not the IPv4 client")
	}
}

func TestLoginThrottleCanBeSwitchedOff(t *testing.T) {
	th, _ := newTestThrottle(-1)
	for i := 0; i < 1000; i++ {
		th.failed("admin", "198.51.100.7")
	}
	if th.retryAfter("admin", "198.51.100.7") != 0 {
		t.Fatal("a negative limit still limits")
	}
	if len(th.entries) != 0 {
		t.Fatal("a switched-off throttle keeps counters")
	}

	var none *loginThrottle
	none.failed("admin", "198.51.100.7")
	none.succeeded("admin", "198.51.100.7")
	if none.retryAfter("admin", "198.51.100.7") != 0 {
		t.Fatal("a handler without a throttle limits")
	}
	if newLoginThrottle(0).max != DefaultLoginMaxFailures {
		t.Fatal("0 does not select the default")
	}
}

// The login routes are public, so the counters must not grow with what a
// caller sends: neither with the number of names nor with their length.
func TestLoginThrottleMemoryIsBounded(t *testing.T) {
	th, now := newTestThrottle(3)
	long := strings.Repeat("a", 1<<20)
	for i := 0; i < loginThrottleEntries; i++ {
		th.failed(fmt.Sprintf("%s%d", long[:64], i), fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255))
	}
	th.failed(long, "198.51.100.7")
	if n := len(th.entries); n > loginThrottleEntries {
		t.Fatalf("%d counters, limit %d", n, loginThrottleEntries)
	}

	// Expired counters go first: after the window, one more failure leaves
	// only its own three.
	*now = now.Add(loginFailureWindow)
	for len(th.entries) < loginThrottleEntries {
		th.entries[loginKey('x', fmt.Sprint(len(th.entries)))] = loginFailures{count: 1, until: now.Add(-time.Second)}
	}
	th.failed("admin", "198.51.100.7")
	if n := len(th.entries); n != 3 {
		t.Fatalf("%d counters after the window, want 3", n)
	}
}
