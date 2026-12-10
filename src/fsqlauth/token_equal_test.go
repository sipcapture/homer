// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package fsqlauth

import "testing"

func TestTokenEqual(t *testing.T) {
	const token = "3f9c1e0d7a6b5c4d3e2f1a0b9c8d7e6f"
	for _, tc := range []struct {
		expected, got string
		want          bool
	}{
		{token, token, true},
		{token, token[:len(token)-1], false},
		{token, token + "0", false},
		{token, "3f9c1e0d7a6b5c4d3e2f1a0b9c8d7e60", false},
		{token, " " + token, false},
		{token, "", false},
		// No configured token must never mean "any token".
		{"", "", false},
		{"", token, false},
	} {
		if got := TokenEqual(tc.expected, tc.got); got != tc.want {
			t.Errorf("TokenEqual(%q, %q) = %t, want %t", tc.expected, tc.got, got, tc.want)
		}
	}
}
