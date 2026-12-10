package metadata

import "testing"

// The recording metadata comes from whoever can reach the SIPREC port.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		`<?xml version="1.0" encoding="UTF-8"?><recording xmlns="urn:ietf:params:xml:ns:recording:1"><datamode>complete</datamode><session session_id="s1"><sipSessionID>abc</sipSessionID></session><participant participant_id="p1"><nameID aor="sip:alice@example.com"><name>Alice</name></nameID></participant><stream stream_id="st1" session_id="s1"><label>1</label></stream></recording>`,
		`<recording xmlns="urn:other"/>`,
		`<recording><session/><participant><nameID/></participant></recording>`,
		`<!DOCTYPE r [<!ENTITY a "aaaa"><!ENTITY b "&a;&a;&a;&a;">]><recording><datamode>&b;</datamode></recording>`,
		`<recording`,
		``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		rec, err := Parse(data)
		if err != nil {
			return
		}
		_ = rec.PrimarySIPSessionID()
		_ = rec.Summary()
		for _, p := range rec.Participants {
			_ = p.DisplayName()
		}
	})
}
