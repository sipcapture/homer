package decoder

import (
	"bytes"
	"testing"
)

// allFormats accepts HEPv1/v2, HEPv3 and protobuf, as the default ingest
// configuration does.
var allFormats = NewDecoder(&DecoderConfig{HepV2Enable: true, HepV3Enable: true, ProtobufEnable: true})

// parseUnguarded runs the parser without the panic guard in Decode, so the
// fuzzer and the table below see a parser bug as a failure.
func parseUnguarded(packet []byte) error {
	hep := acquireHEP(allFormats)
	defer ReleaseHEP(hep)
	return hep.parse(packet)
}

// Anything can arrive on the HEP listeners. A packet the parser cannot read
// must come back as an error; a panic in a worker ends the whole process.
func TestMalformedPacketsAreRejected(t *testing.T) {
	hep2v6 := make([]byte, 17)
	hep2v6[0], hep2v6[2], hep2v6[5] = 2, 10, 17

	cases := map[string][]byte{
		"HEPv3 magic only":                    []byte("HEP3"),
		"HEPv3 magic and one byte":            []byte("HEP3\x00"),
		"HEPv1 header cut before the ports":   {1, 0, 2, 17},
		"HEPv1 header cut inside IPv4":        {1, 0, 2, 17, 0, 1, 0, 2, 10, 0},
		"HEPv2 one byte":                      {2},
		"HEPv2 IPv6 cut inside the addresses": hep2v6,
		"HEPv2 IPv4 cut before the timestamp": {2, 0, 2, 17, 0, 1, 0, 2, 10, 0, 0, 1, 10, 0, 0, 2},
		"HEPv2 IPv4 cut inside the timestamp": {2, 0, 2, 17, 0, 1, 0, 2, 10, 0, 0, 1, 10, 0, 0, 2, 0, 0, 0, 1, 0},
	}
	// Protobuf framing: a string field whose length overflows the index, and
	// start-group tags nested as deep as the packet is long.
	cases["protobuf string length overflows"] = []byte("Z\xff\xff\xff\xff\xff\xff\xff\xff\x7f")
	cases["protobuf skipped field length overflows"] = []byte("\xfa\x01\xff\xff\xff\xff\xff\xff\xff\xff\x7f")
	cases["protobuf groups nested 1 MiB deep"] = bytes.Repeat([]byte{0x0b}, 1<<20)

	for name, packet := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("parser panicked: %v", r)
				}
			}()
			if err := parseUnguarded(packet); err == nil {
				t.Error("truncated packet was accepted")
			}
		})
	}
}

// Decode is the last line of defence for the ingest workers, which have no
// recover of their own: a panic inside the parser comes back as an error.
func TestDecodeTurnsAParserPanicIntoAnError(t *testing.T) {
	hep, err := allFormats.decodeWith([]byte("HEP3"), func(*HEP, []byte) error {
		var short []byte
		_ = short[4]
		return nil
	})
	if err == nil || hep != nil {
		t.Fatalf("decode = %v, %v; want an error and no message", hep, err)
	}
}

// A complete HEPv2 IPv4 packet still parses.
func TestHEP2PacketIsParsed(t *testing.T) {
	packet := []byte{2, 0, 2, 17, 0x13, 0xc4, 0x13, 0xc5, 10, 0, 0, 1, 10, 0, 0, 2, 0, 0, 0, 1, 0, 0, 0, 2, 0, 7}
	packet = append(packet, "OPTIONS"...)
	hep, err := allFormats.Decode(packet)
	if err != nil {
		t.Fatal(err)
	}
	defer ReleaseHEP(hep)
	if hep.SrcIP != "10.0.0.1" || hep.DstIP != "10.0.0.2" || hep.SrcPort != 5060 || hep.DstPort != 5061 || hep.Payload != "OPTIONS" {
		t.Errorf("parsed %s:%d -> %s:%d payload %q", hep.SrcIP, hep.SrcPort, hep.DstIP, hep.DstPort, hep.Payload)
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte("HEP3"))
	f.Add([]byte{2, 0, 10, 17, 0, 17, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Add([]byte{1, 0, 2, 17, 0, 1, 0, 2, 10, 0, 0, 1, 10, 0, 0, 2})
	f.Add([]byte("HEP3\x00\x0d\x00\x00\x00\x0f\x00\x07x"))
	f.Add([]byte("HEP3\x00\x4a\x00\x00\x00\x0b\x00\x07\x01\x00\x00\x00\x0f\x00\x3dINVITE sip:a@b SIP/2.0\r\nCall-ID: 1\r\nCSeq: 1 INVITE\r\n\r\n"))
	f.Fuzz(func(t *testing.T, packet []byte) {
		_ = parseUnguarded(packet)
	})
}

// The protocol type selects the storage table (hep_proto_<type>_default),
// which is created on the first packet. HEPv3 has one byte for it; the
// protobuf encoding has 32 bits and must not widen the range.
func TestProtocolTypeStaysInTheHEPRange(t *testing.T) {
	for _, tc := range []struct {
		protoType uint32
		accepted  bool
	}{
		{100, true},
		{255, true},
		{256, false},
		{70000, false},
		{1<<32 - 1, false},
	} {
		packet, err := (&HEP{Version: 3, ProtoType: tc.protoType, Payload: "x", CID: "c"}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		hep, err := allFormats.Decode(packet)
		if tc.accepted {
			if err != nil {
				t.Errorf("protocol type %d: %v", tc.protoType, err)
				continue
			}
			if hep.ProtoType != tc.protoType {
				t.Errorf("protocol type %d decoded as %d", tc.protoType, hep.ProtoType)
			}
			ReleaseHEP(hep)
			continue
		}
		if err == nil {
			t.Errorf("protocol type %d was accepted", tc.protoType)
			ReleaseHEP(hep)
		}
	}
}
