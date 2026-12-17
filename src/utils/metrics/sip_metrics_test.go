// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package metrics

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestResolveAgentLabel(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		nodeID   string
		nodeName string
		want     string
	}{
		{name: "default uses node_id", mode: "node_id", nodeID: "2002", nodeName: "voice", want: "2002"},
		{name: "empty mode uses node_id", mode: "", nodeID: "2002", nodeName: "voice", want: "2002"},
		{name: "node_name mode", mode: "node_name", nodeID: "2002", nodeName: "voice", want: "voice"},
		{name: "node_name case insensitive", mode: "Node_Name", nodeID: "2002", nodeName: "voice", want: "voice"},
		{name: "node_name falls back to id", mode: "node_name", nodeID: "2002", nodeName: "", want: "2002"},
		{name: "node_name whitespace falls back", mode: "node_name", nodeID: "2002", nodeName: "  ", want: "2002"},
		{name: "empty id uses name", mode: "node_id", nodeID: "", nodeName: "voice", want: "voice"},
		{name: "both empty", mode: "node_name", nodeID: "", nodeName: "", want: labelUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveAgentLabel(tt.mode, tt.nodeID, tt.nodeName)
			if got != tt.want {
				t.Fatalf("ResolveAgentLabel(%q,%q,%q)=%q, want %q", tt.mode, tt.nodeID, tt.nodeName, got, tt.want)
			}
		})
	}
}

func TestNormalizeAgentLabel(t *testing.T) {
	if got := normalizeAgentLabel(""); got != AgentLabelNodeID {
		t.Fatalf("empty -> %q, want %q", got, AgentLabelNodeID)
	}
	if got := normalizeAgentLabel("bogus"); got != AgentLabelNodeID {
		t.Fatalf("bogus -> %q, want %q", got, AgentLabelNodeID)
	}
	if got := normalizeAgentLabel("NODE_NAME"); got != AgentLabelNodeName {
		t.Fatalf("NODE_NAME -> %q, want %q", got, AgentLabelNodeName)
	}
}

func TestNewSIPMetricsProcessorAgentLabel(t *testing.T) {
	p := NewSIPMetricsProcessor("", "", "node_name", 0)
	if got := p.agentLabelFor("2002", "voice"); got != "voice" {
		t.Fatalf("agentLabelFor=%q, want voice", got)
	}

	p = NewSIPMetricsProcessor("", "", "", 0)
	if got := p.agentLabelFor("2002", "voice"); got != "2002" {
		t.Fatalf("default agentLabelFor=%q, want 2002", got)
	}
}

// TestResolveAgentLabelCardinality is the regression test for the Prometheus
// OOM: an attacker sending HEP packets with unique NodeName values would
// create unbounded time series. The cap in ResolveAgentLabel must prevent
// labels from exceeding maxAgentLabelLen regardless of input length.
func TestResolveAgentLabelCardinality(t *testing.T) {
	longName := strings.Repeat("x", maxAgentLabelLen*10)
	longID := strings.Repeat("9", maxAgentLabelLen*10)

	t.Run("node_name mode caps NodeName", func(t *testing.T) {
		got := ResolveAgentLabel("node_name", "2002", longName)
		if len(got) > maxAgentLabelLen {
			t.Fatalf("label len=%d, want <= %d", len(got), maxAgentLabelLen)
		}
		if got != longName[:maxAgentLabelLen] {
			t.Fatalf("label truncation wrong: %q", got)
		}
	})

	t.Run("node_id mode caps NodeID", func(t *testing.T) {
		got := ResolveAgentLabel("node_id", longID, "voice")
		if len(got) > maxAgentLabelLen {
			t.Fatalf("label len=%d, want <= %d", len(got), maxAgentLabelLen)
		}
		if got != longID[:maxAgentLabelLen] {
			t.Fatalf("label truncation wrong: %q", got)
		}
	})

	t.Run("node_name fallback to NodeID caps it", func(t *testing.T) {
		// NodeName empty → falls back to NodeID; cap still applies.
		got := ResolveAgentLabel("node_name", longID, "")
		if len(got) > maxAgentLabelLen {
			t.Fatalf("fallback label len=%d, want <= %d", len(got), maxAgentLabelLen)
		}
	})

	t.Run("normal names are unchanged", func(t *testing.T) {
		name := "sip-proxy-01"
		got := ResolveAgentLabel("node_name", "2002", name)
		if got != name {
			t.Fatalf("short name changed: %q", got)
		}
	})

	t.Run("exactly at cap is unchanged", func(t *testing.T) {
		exact := strings.Repeat("a", maxAgentLabelLen)
		got := ResolveAgentLabel("node_name", "2002", exact)
		if got != exact {
			t.Fatalf("exact-length label changed: %q", got)
		}
	})
}

func TestResolveAgentLabelCapsAndUTF8(t *testing.T) {
	longName := strings.Repeat("x", maxAgentLabelLen*10)
	got := ResolveAgentLabel("node_name", "2002", longName)
	if len(got) > maxAgentLabelLen {
		t.Fatalf("label len=%d, want <= %d", len(got), maxAgentLabelLen)
	}
	if got != longName[:maxAgentLabelLen] {
		t.Fatalf("label truncation wrong: %q", got)
	}

	multi := strings.Repeat("界", 40)
	got = ResolveAgentLabel("node_name", "2002", multi)
	if !utf8.ValidString(got) {
		t.Fatalf("multi-byte label invalid UTF-8: %q", got)
	}
	if len(got) > maxAgentLabelLen {
		t.Fatalf("multi-byte label len=%d, want <= %d", len(got), maxAgentLabelLen)
	}

	invalid := string([]byte{0xff, 0xfe, 0xfd})
	got = ResolveAgentLabel("node_name", "2002", invalid)
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8 not sanitized: %q", got)
	}
}

func TestProcessSIPPacketSanitizesInvalidLabels(t *testing.T) {
	p := NewSIPMetricsProcessor("", "", "node_name", 100)
	proto := "sip-sanitize-utf8"
	pkt := &SIPPacketInfo{
		NodeName:    string([]byte{0xff, 0xfe, 0xfd}),
		NodeID:      "1",
		ProtoType:   1,
		ProtoString: proto,
		Method:      "INVITE",
		Response:    string([]byte{0xff, 0xfe}),
		CseqMethod:  string([]byte{0xfe, 0xff}),
		CallID:      "call-sanitize-utf8",
		ReasonVal:   "Q.850;cause=bad;",
	}
	p.ProcessSIPPacket(pkt)

	// Invalid agent bytes become replacement runes after ToValidUTF8; empty
	// after trim of only-replacement would be unknown, but replacement runes remain.
	agent := p.agentLabelFor(pkt.NodeID, pkt.NodeName)
	if !utf8.ValidString(agent) {
		t.Fatalf("agent label not valid UTF-8: %q", agent)
	}
	if got := testutil.ToFloat64(SIPPacketsByType.WithLabelValues(agent, proto)); got < 1 {
		t.Fatalf("packets_by_type{%q,%q}=%v, want >= 1", agent, proto, got)
	}
	if got := testutil.ToFloat64(SIPMethodResponses.WithLabelValues(agent, "", agent, labelOther, labelOther)); got < 1 {
		t.Fatalf("method_response sanitized labels missing: got %v", got)
	}
	if got := testutil.ToFloat64(SIPReasonCause.WithLabelValues("unknown", labelOther, labelOther)); got < 1 {
		t.Fatalf("reason_cause sanitized labels missing: got %v", got)
	}
}

func TestProcessSIPPacketAgentCardinalityBound(t *testing.T) {
	const limit = 10
	p := NewSIPMetricsProcessor("", "", "node_name", limit)

	before := testutil.CollectAndCount(SIPPacketsByType)
	for i := 0; i < 5000; i++ {
		p.ProcessSIPPacket(&SIPPacketInfo{
			NodeName:    fmt.Sprintf("agent-%d", i),
			NodeID:      fmt.Sprintf("%d", i),
			ProtoType:   1,
			ProtoString: "sip-card-test",
			Method:      "INVITE",
			Response:    "200",
			CseqMethod:  "INVITE",
			CallID:      fmt.Sprintf("call-%d", i),
		})
	}
	after := testutil.CollectAndCount(SIPPacketsByType)
	grew := after - before
	if grew > limit+1 {
		t.Fatalf("SIPPacketsByType grew by %d series, want <= %d", grew, limit+1)
	}
}

func TestProcessSIPPacketMethodAndResponseSanitized(t *testing.T) {
	p := NewSIPMetricsProcessor("", "", "node_id", 100)
	proto := "sip-sanitize-method-resp"
	p.ProcessSIPPacket(&SIPPacketInfo{
		NodeID:      "42",
		ProtoType:   1,
		ProtoString: proto,
		Method:      "INVITE",
		Response:    "not-a-code",
		CseqMethod:  "FAKEMETHOD",
		CallID:      "sanitize-method-resp",
	})

	if got := testutil.ToFloat64(SIPPacketsByType.WithLabelValues("42", proto)); got < 1 {
		t.Fatalf("packets_by_type missing: %v", got)
	}
	if got := testutil.ToFloat64(SIPMethodResponses.WithLabelValues("42", "", "42", labelOther, labelOther)); got < 1 {
		t.Fatalf("want response=other method=other, got %v", got)
	}

	// Request method stored in response field remains an allowlisted method.
	p.ProcessSIPPacket(&SIPPacketInfo{
		NodeID:      "42",
		ProtoType:   1,
		ProtoString: proto,
		Method:      "INVITE",
		Response:    "INVITE",
		CseqMethod:  "INVITE",
		CallID:      "sanitize-method-invite",
	})
	if got := testutil.ToFloat64(SIPMethodResponses.WithLabelValues("42", "", "42", "INVITE", "INVITE")); got < 1 {
		t.Fatalf("want response=INVITE method=INVITE for requests, got %v", got)
	}
}

func TestProcessRTCPPacketSanitizesAndLimitsAgent(t *testing.T) {
	const limit = 2
	p := NewSIPMetricsProcessor("", "", "node_name", limit)
	payload := []byte(`{"report_blocks":[{"fraction_lost":0.1,"packets_lost":1,"ia_jitter":2,"dlsr":3}]}`)

	p.ProcessRTCPPacket("1", "rtcp-agent-a", "10.0.0.1", "10.0.0.2", payload)
	p.ProcessRTCPPacket("2", "rtcp-agent-b", "10.0.0.1", "10.0.0.2", payload)
	p.ProcessRTCPPacket("3", "rtcp-agent-c", "10.0.0.1", "10.0.0.2", payload)

	if got := testutil.ToFloat64(RTCPFractionLost.WithLabelValues("unknown", "", "rtcp-agent-a")); got != 0.1 {
		t.Fatalf("agent-a fraction_lost=%v, want 0.1", got)
	}
	if got := testutil.ToFloat64(RTCPFractionLost.WithLabelValues("unknown", "", "rtcp-agent-b")); got != 0.1 {
		t.Fatalf("agent-b fraction_lost=%v, want 0.1", got)
	}
	if got := testutil.ToFloat64(RTCPFractionLost.WithLabelValues("unknown", "", labelOther)); got != 0.1 {
		t.Fatalf("over-limit agent should map to other, got %v", got)
	}

	invalid := string([]byte{0xff, 0xfe, 0xfd})
	p2 := NewSIPMetricsProcessor("", "", "node_name", 100)
	p2.ProcessRTCPPacket("9", invalid, "10.0.0.1", "10.0.0.2", payload)
	agent := p2.agentLabelFor("9", invalid)
	if !utf8.ValidString(agent) {
		t.Fatalf("RTCP agent not valid UTF-8: %q", agent)
	}
	if got := testutil.ToFloat64(RTCPJitter.WithLabelValues("unknown", "", agent)); got != 2 {
		t.Fatalf("sanitized RTCP agent metric missing: %v (agent=%q)", got, agent)
	}
}

func TestProcessRTPAgentPacketSanitizesAndLimitsAgent(t *testing.T) {
	const limit = 2
	p := NewSIPMetricsProcessor("", "", "node_name", limit)
	payload := []byte(`{"DELTA":1.5,"JITTER":2.5,"MOS":4.1,"PACKET_LOSS":3}`)

	p.ProcessRTPAgentPacket("1", "rtp-agent-a", payload)
	p.ProcessRTPAgentPacket("2", "rtp-agent-b", payload)
	p.ProcessRTPAgentPacket("3", "rtp-agent-c", payload)

	if got := testutil.ToFloat64(RTPAgentDelta.WithLabelValues("rtp-agent-a")); got != 1.5 {
		t.Fatalf("agent-a delta=%v, want 1.5", got)
	}
	if got := testutil.ToFloat64(RTPAgentDelta.WithLabelValues(labelOther)); got != 1.5 {
		t.Fatalf("over-limit RTPAgent should map to other, got %v", got)
	}

	long := strings.Repeat("z", maxAgentLabelLen*3)
	p2 := NewSIPMetricsProcessor("", "", "node_name", 100)
	p2.ProcessRTPAgentPacket("9", long, payload)
	want := long[:maxAgentLabelLen]
	if got := testutil.ToFloat64(RTPAgentMOS.WithLabelValues(want)); got != 4.1 {
		t.Fatalf("truncated RTPAgent node_id missing: got %v want label %q", got, want)
	}
}
