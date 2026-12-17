// Copyright (C) 2025 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package decoder

import (
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf8"
)

// buildHEP3NodeNamePacket constructs a minimal valid HEPv3 wire packet
// containing only a NodeName chunk.
func buildHEP3NodeNamePacket(nodeName string) []byte {
	chunkBody := []byte(nodeName)
	chunkLen := 6 + len(chunkBody)
	totalLen := 6 + chunkLen

	pkt := make([]byte, totalLen)
	copy(pkt[0:4], "HEP3")
	binary.BigEndian.PutUint16(pkt[4:6], uint16(totalLen))
	binary.BigEndian.PutUint16(pkt[6:8], 0x0000)
	binary.BigEndian.PutUint16(pkt[8:10], 0x0013)
	binary.BigEndian.PutUint16(pkt[10:12], uint16(chunkLen))
	copy(pkt[12:], chunkBody)
	return pkt
}

func TestNodeNameTruncatedAtMaxLen(t *testing.T) {
	long := strings.Repeat("x", maxNodeNameLen*4)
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

func TestNodeNameTruncationIsRuneSafe(t *testing.T) {
	// "界" is 3 bytes; force a cut that would split a rune if done by raw bytes.
	long := strings.Repeat("界", (maxNodeNameLen/3)+8)
	pkt := buildHEP3NodeNamePacket(long)

	hep, err := allFormats.Decode(pkt)
	if err != nil {
		t.Fatalf("multi-byte NodeName packet rejected: %v", err)
	}
	defer ReleaseHEP(hep)

	if !utf8.ValidString(hep.NodeName) {
		t.Fatalf("NodeName is invalid UTF-8 after truncation: %q", hep.NodeName)
	}
	if len(hep.NodeName) > maxNodeNameLen {
		t.Fatalf("NodeName len=%d, want <= %d", len(hep.NodeName), maxNodeNameLen)
	}
}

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
