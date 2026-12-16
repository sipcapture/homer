// Copyright (C) 2025 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package decoder

import (
	"encoding/binary"
	"strings"
	"testing"
)

// buildHEP3NodeNamePacket constructs a minimal valid HEPv3 wire packet
// containing only a NodeName chunk. Used to test length-capping behaviour.
func buildHEP3NodeNamePacket(nodeName string) []byte {
	// HEPv3 layout:
	//   4 bytes magic "HEP3"
	//   2 bytes total length  (big-endian)
	//   per-chunk: 2 vendor | 2 type | 2 chunkLen | body
	chunkBody := []byte(nodeName)
	chunkLen := 6 + len(chunkBody) // 6-byte chunk header + body
	totalLen := 6 + chunkLen       // 6-byte packet header + one chunk

	pkt := make([]byte, totalLen)
	copy(pkt[0:4], "HEP3")
	binary.BigEndian.PutUint16(pkt[4:6], uint16(totalLen))
	// vendor = 0x0000, chunkType = NodeName (19 = 0x0013)
	binary.BigEndian.PutUint16(pkt[6:8], 0x0000)
	binary.BigEndian.PutUint16(pkt[8:10], 0x0013)
	binary.BigEndian.PutUint16(pkt[10:12], uint16(chunkLen))
	copy(pkt[12:], chunkBody)
	return pkt
}

// TestNodeNameTruncatedAtMaxLen verifies that a HEPv3 packet with a NodeName
// longer than maxNodeNameLen is accepted but the field is capped.
// This is the regression test for the Prometheus cardinality OOM:
// an attacker sending unique NodeNames would otherwise create unbounded
// Prometheus time series, draining memory until the process crashes.
func TestNodeNameTruncatedAtMaxLen(t *testing.T) {
	long := strings.Repeat("x", maxNodeNameLen*4) // 4× the cap
	pkt := buildHEP3NodeNamePacket(long)

	hep, err := allFormats.Decode(pkt)
	if err != nil {
		t.Fatalf("oversized NodeName packet rejected: %v", err)
	}
	defer ReleaseHEP(hep)

	if len(hep.NodeName) > maxNodeNameLen {
		t.Fatalf("NodeName len=%d, want <= %d", len(hep.NodeName), maxNodeNameLen)
	}
	if hep.NodeName != long[:maxNodeNameLen] {
		t.Fatalf("NodeName=%q, want first %d chars of input", hep.NodeName, maxNodeNameLen)
	}
}

// TestNodeNameExactlyAtCapIsUnchanged verifies a name right at the limit passes through intact.
func TestNodeNameExactlyAtCapIsUnchanged(t *testing.T) {
	exact := strings.Repeat("a", maxNodeNameLen)
	pkt := buildHEP3NodeNamePacket(exact)

	hep, err := allFormats.Decode(pkt)
	if err != nil {
		t.Fatalf("exact-length NodeName packet rejected: %v", err)
	}
	defer ReleaseHEP(hep)

	if hep.NodeName != exact {
		t.Fatalf("NodeName changed: got %q, want %q", hep.NodeName, exact)
	}
}

// TestNodeNameShortPassesThrough verifies a normal short name is unaffected.
func TestNodeNameShortPassesThrough(t *testing.T) {
	name := "sip-proxy-01"
	pkt := buildHEP3NodeNamePacket(name)

	hep, err := allFormats.Decode(pkt)
	if err != nil {
		t.Fatalf("short NodeName packet rejected: %v", err)
	}
	defer ReleaseHEP(hep)

	if hep.NodeName != name {
		t.Fatalf("NodeName=%q, want %q", hep.NodeName, name)
	}
}

// TestNodeNameEmptyIsAccepted verifies an empty NodeName chunk is harmless.
func TestNodeNameEmptyIsAccepted(t *testing.T) {
	pkt := buildHEP3NodeNamePacket("")
	hep, err := allFormats.Decode(pkt)
	if err != nil {
		t.Fatalf("empty NodeName packet rejected: %v", err)
	}
	defer ReleaseHEP(hep)

	if hep.NodeName != "" {
		t.Fatalf("empty NodeName became %q", hep.NodeName)
	}
}
