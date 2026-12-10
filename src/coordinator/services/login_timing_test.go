// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package services

import (
	"context"
	"testing"
	"time"
)

// A login for a username that does not exist returned before any password
// hashing, in a fraction of the time a wrong password for a real account
// takes. Timing the login route told a caller which usernames exist.
func TestLoginTimeDoesNotRevealWhetherTheUsernameExists(t *testing.T) {
	ctx := context.Background()
	users := NewUserService(openDuckDBSettingsForTest(t))
	if _, err := users.CreateUser(ctx, "bob", "bob's first password", "bob@example.test", "", false, true); err != nil {
		t.Fatal(err)
	}

	// The fastest of a few runs, so a scheduling hiccup does not decide it.
	fastest := func(username string) time.Duration {
		best := time.Hour
		for i := 0; i < 5; i++ {
			start := time.Now()
			if _, err := users.Authenticate(ctx, username, "a wrong password"); err == nil {
				t.Fatalf("login as %q with a wrong password", username)
			}
			if d := time.Since(start); d < best {
				best = d
			}
		}
		return best
	}
	fastest("warm-up")
	known, unknown := fastest("bob"), fastest("nobody")
	// bcrypt takes tens of milliseconds and the lookup alone well under one,
	// so the two differed by two orders of magnitude.
	if unknown < known/3 {
		t.Fatalf("unknown username answered in %v, a known one in %v", unknown, known)
	}
}
