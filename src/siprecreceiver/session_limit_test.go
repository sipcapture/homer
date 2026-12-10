// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package siprecreceiver

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/siprecreceiver/metadata"
)

func newSessionTestServer(max int) *Server {
	return &Server{
		cfg:      &config.SiprecConfig{RequireSiprec: true, MaxSessions: max},
		dialogs:  make(map[string]*dialogState),
		sessions: make(map[string]*sessionState),
	}
}

// The receiver answers anyone who can send it SIP. It kept a session, with a
// copy of the recording metadata, for every Call-ID until a BYE arrived, so
// INVITEs that are never followed by one grew the process without bound.
func TestSessionTableIsBounded(t *testing.T) {
	s := newSessionTestServer(100)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rec := &metadata.Recording{}
	xml := make([]byte, 16<<10)

	for i := 0; i < 5000; i++ {
		_, status := s.admit(fmt.Sprintf("call-%d", i), "tag", true, rec, xml, now)
		if want := map[bool]int{true: 0, false: 503}[i < 100]; status != want {
			t.Fatalf("INVITE %d: status %d want %d", i, status, want)
		}
	}
	if n := len(s.sessions); n != 100 {
		t.Fatalf("%d sessions kept, limit 100", n)
	}

	// A session that is already open is not turned away by a full table.
	if _, status := s.admit("call-7", "tag", true, rec, xml, now); status != 0 {
		t.Fatalf("re-INVITE on a full table: status %d", status)
	}
	if n := len(s.sessions); n != 100 {
		t.Fatalf("a re-INVITE added a session: %d", n)
	}

	// BYE frees a place.
	s.mu.Lock()
	delete(s.sessions, "call-0")
	s.mu.Unlock()
	if _, status := s.admit("after-bye", "tag", true, rec, xml, now); status != 0 {
		t.Fatalf("INVITE after a BYE freed a place: status %d", status)
	}
}

// Sessions whose BYE never came are dropped once the table is full and they
// have been idle for a day. Live ones, which keep sending requests, stay.
func TestIdleSessionsMakeRoom(t *testing.T) {
	s := newSessionTestServer(10)
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("call-%d", i)
		s.admit(id, "tag", true, nil, nil, start)
		s.touchAt(id, start, true) // the ACK came: a recording in progress
	}

	almost := start.Add(sessionIdleTimeout - time.Minute)
	if _, status := s.admit("early", "tag", true, nil, nil, almost); status != 503 {
		t.Fatalf("INVITE while every session is younger than the idle timeout: status %d want 503", status)
	}
	// call-3 is still alive: it was re-INVITEd.
	s.admit("call-3", "tag", true, nil, nil, almost)

	later := start.Add(sessionIdleTimeout + time.Minute)
	if _, status := s.admit("late", "tag", true, nil, nil, later); status != 0 {
		t.Fatalf("INVITE after the others went idle: status %d", status)
	}
	if _, ok := s.sessions["call-3"]; !ok || len(s.sessions) != 2 {
		t.Fatalf("after the sweep: %d sessions, live one kept: %t", len(s.sessions), ok)
	}
	if len(s.dialogs) != 0 {
		t.Fatalf("%d dialogs left for dropped sessions", len(s.dialogs))
	}

	// A full table is searched once per sessionSweepInterval, not for every INVITE.
	for i := 0; i < 8; i++ {
		s.admit(fmt.Sprintf("fill-%d", i), "tag", true, nil, nil, later)
	}
	swept := s.lastSweep
	for i := 0; i < 1000; i++ {
		if _, status := s.admit(fmt.Sprintf("flood-%d", i), "tag", true, nil, nil, later.Add(time.Second)); status != 503 {
			t.Fatalf("flood INVITE %d: status %d want 503", i, status)
		}
	}
	if !s.lastSweep.Equal(swept) {
		t.Fatal("every refused INVITE searched the table")
	}
}

func TestInviteThatIsNotSiprecOpensNoSession(t *testing.T) {
	s := newSessionTestServer(10)
	now := time.Now()
	if _, status := s.admit("plain", "tag", false, nil, nil, now); status != 488 {
		t.Fatalf("plain INVITE: status %d want 488", status)
	}
	if len(s.sessions) != 0 {
		t.Fatal("a refused INVITE left a session")
	}
	s.cfg.RequireSiprec = false
	if _, status := s.admit("plain", "tag", false, nil, nil, now); status != 0 {
		t.Fatalf("plain INVITE with require_siprec off: status %d", status)
	}
}

// A re-INVITE used to rewrite the stored session while the handlers of other
// requests in the same dialog were reading it without the lock.
func TestReInviteDoesNotChangeTheSessionOthersHold(t *testing.T) {
	s := newSessionTestServer(10)
	first := &metadata.Recording{Sessions: []metadata.Session{{ID: "first"}}}
	held, _ := s.admit("call", "tag-a", true, first, []byte("<first/>"), time.Now())

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			rec := &metadata.Recording{Sessions: []metadata.Session{{ID: fmt.Sprintf("update-%d", i)}}}
			s.admit("call", "tag-b", true, rec, []byte("<update/>"), time.Now())
		}(i)
		go func() {
			defer wg.Done()
			// What persistRequest reads from a session it was handed.
			_ = held.recordingID + string(held.metadataXML) + held.metadata.Sessions[0].ID
			s.touch("call")
		}()
	}
	wg.Wait()

	if held.recordingID != "first" || string(held.metadataXML) != "<first/>" {
		t.Fatalf("the held session was rewritten: %q %q", held.recordingID, held.metadataXML)
	}
	current := s.touch("call")
	if current.fromTag != "tag-a" || current.metadata == first {
		t.Fatalf("the stored session: fromTag %q, metadata replaced: %t", current.fromTag, current.metadata != first)
	}
}

// A request without Call-ID made the handlers call a method on a nil header.
func TestRequestWithoutCallID(t *testing.T) {
	req := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "srs.example.test"})
	if got := requestCallID(req); got != "" {
		t.Fatalf("Call-ID of a request without one: %q", got)
	}
	id := sip.CallIDHeader("abc@host")
	req.AppendHeader(&id)
	if got := requestCallID(req); got != "abc@host" {
		t.Fatalf("Call-ID: %q", got)
	}
}

// TestUnconfirmedSessionsGiveWayOnAFullTable: a session whose INVITE was never
// acknowledged is a stray INVITE or a dead peer. Kept for a day, as many of
// them as the table has places turned every recording away for that day.
func TestUnconfirmedSessionsGiveWayOnAFullTable(t *testing.T) {
	s := newSessionTestServer(10)
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// Two recordings in progress, then INVITEs that are never acknowledged.
	for _, id := range []string{"live-1", "live-2"} {
		if _, status := s.admit(id, "tag", true, nil, nil, start); status != 0 {
			t.Fatalf("%s: status %d", id, status)
		}
		s.touchAt(id, start, true)
	}
	for i := 0; i < 8; i++ {
		if _, status := s.admit(fmt.Sprintf("stray-%d", i), "tag", true, nil, nil, start); status != 0 {
			t.Fatalf("stray-%d: status %d", i, status)
		}
	}

	// Inside the time an ACK may take, the table is simply full.
	if _, status := s.admit("early", "tag", true, nil, nil, start.Add(30*time.Second)); status != 503 {
		t.Fatalf("INVITE on a full table: status %d want 503", status)
	}

	// After it, the unacknowledged ones go and the recordings stay.
	later := start.Add(sessionUnconfirmedTimeout + sessionSweepInterval)
	if _, status := s.admit("new-recording", "tag", true, nil, nil, later); status != 0 {
		t.Fatalf("INVITE after the stray ones timed out: status %d", status)
	}
	for _, id := range []string{"live-1", "live-2"} {
		if s.sessions[id] == nil {
			t.Errorf("%s was dropped although it was acknowledged", id)
		}
	}
	if n := len(s.sessions); n != 3 {
		t.Errorf("%d sessions kept, want the two recordings and the new one", n)
	}

	// A re-INVITE does not make an acknowledged session unconfirmed again.
	if sess, _ := s.admit("live-1", "tag", true, nil, nil, later); sess == nil || !sess.confirmed {
		t.Error("re-INVITE lost the acknowledgement of the session")
	}
}
