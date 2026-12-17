// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package metrics

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeLabelUTF8AndCap(t *testing.T) {
	// Multi-byte runes: "界" is 3 bytes. Cap must not split a rune.
	long := strings.Repeat("界", 30) // 90 bytes
	got := sanitizeLabel(long, maxAgentLabelLen)
	if !utf8.ValidString(got) {
		t.Fatalf("sanitizeLabel produced invalid UTF-8: %q", got)
	}
	if len(got) > maxAgentLabelLen {
		t.Fatalf("len=%d, want <= %d", len(got), maxAgentLabelLen)
	}
	if got == "" || got == labelUnknown {
		t.Fatalf("unexpected empty/unknown for multi-byte input: %q", got)
	}

	invalid := string([]byte{'a', 0xff, 0xfe, 'b'})
	got = sanitizeLabel(invalid, maxAgentLabelLen)
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8 not repaired: %q", got)
	}

	if got := sanitizeLabel("   ", 64); got != labelUnknown {
		t.Fatalf("blank -> %q, want %q", got, labelUnknown)
	}
}

func TestSanitizeSIPMethodAllowlist(t *testing.T) {
	if got := sanitizeSIPMethod("invite"); got != "INVITE" {
		t.Fatalf("invite -> %q, want INVITE", got)
	}
	if got := sanitizeSIPMethod("NOTAMETHOD"); got != labelOther {
		t.Fatalf("unknown method -> %q, want %q", got, labelOther)
	}
	if got := sanitizeSIPMethod(string([]byte{0xff, 0xfe})); got != labelOther {
		t.Fatalf("invalid UTF-8 method -> %q, want %q", got, labelOther)
	}
}

func TestSanitizeSIPResponse(t *testing.T) {
	if got := sanitizeSIPResponse("200"); got != "200" {
		t.Fatalf("200 -> %q", got)
	}
	if got := sanitizeSIPResponse("INVITE"); got != "INVITE" {
		t.Fatalf("INVITE -> %q, want INVITE (request method kept)", got)
	}
	if got := sanitizeSIPResponse("invite"); got != "INVITE" {
		t.Fatalf("invite -> %q, want INVITE", got)
	}
	if got := sanitizeSIPResponse("not-a-code"); got != labelOther {
		t.Fatalf("not-a-code -> %q, want %q", got, labelOther)
	}
	if got := sanitizeSIPResponse("99"); got != labelOther {
		t.Fatalf("99 -> %q, want %q", got, labelOther)
	}
	if got := sanitizeSIPResponse("700"); got != labelOther {
		t.Fatalf("700 -> %q, want %q", got, labelOther)
	}
	if got := sanitizeSIPResponse(string([]byte{'2', 0xff, '0'})); got != labelOther {
		t.Fatalf("invalid UTF-8 response -> %q, want %q", got, labelOther)
	}
}

func TestNewLabelLimiterClampsCapacityHint(t *testing.T) {
	lim := newLabelLimiter(maxAgentLabelsHardCap * 2)
	if lim.max != maxAgentLabelsHardCap {
		t.Fatalf("max=%d, want hard cap %d", lim.max, maxAgentLabelsHardCap)
	}
}

func TestSanitizeCause(t *testing.T) {
	if got := sanitizeCause("16"); got != "16" {
		t.Fatalf("16 -> %q", got)
	}
	if got := sanitizeCause("1234"); got != labelOther {
		t.Fatalf("1234 -> %q, want %q", got, labelOther)
	}
	if got := sanitizeCause("unknown"); got != labelOther {
		t.Fatalf("unknown -> %q, want %q", got, labelOther)
	}
}

func TestLabelLimiterCapsCardinality(t *testing.T) {
	lim := newLabelLimiter(3)
	a := lim.Get("a")
	b := lim.Get("b")
	c := lim.Get("c")
	d := lim.Get("d")
	if a != "a" || b != "b" || c != "c" {
		t.Fatalf("first values changed: %q %q %q", a, b, c)
	}
	if d != labelOther {
		t.Fatalf("over-limit -> %q, want %q", d, labelOther)
	}
	if lim.Get("a") != "a" {
		t.Fatalf("known value remapped")
	}
	if lim.Get("e") != labelOther {
		t.Fatalf("second over-limit value not other")
	}
}

func TestTruncateUTF8Bytes(t *testing.T) {
	s := "ab" + strings.Repeat("界", 10)
	got := truncateUTF8Bytes(s, 5)
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8: %q", got)
	}
	if len(got) > 5 {
		t.Fatalf("len=%d > 5", len(got))
	}
}
