package ducklake

import (
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/sipcapture/homer-core/src/decoder"
	"github.com/sipcapture/homer-core/src/stream/hepstream"
)

func hep3Chunk(buf []byte, chunkType uint16, body []byte) []byte {
	var hdr [6]byte
	binary.BigEndian.PutUint16(hdr[2:4], chunkType)
	binary.BigEndian.PutUint16(hdr[4:6], uint16(6+len(body)))
	return append(append(buf, hdr[:]...), body...)
}

// hep3Packet builds a HEPv3 packet around a payload, so the fuzzer spends its
// time in the payload parsers and not on the framing.
func hep3Packet(protoType byte, nodeID uint32, cid, nodeName, payload []byte) []byte {
	if len(payload) > 60000 {
		payload = payload[:60000]
	}
	if len(cid) > 1000 {
		cid = cid[:1000]
	}
	if len(nodeName) > 1000 {
		nodeName = nodeName[:1000]
	}
	var node [4]byte
	binary.BigEndian.PutUint32(node[:], nodeID)

	chunks := hep3Chunk(nil, 0x0001, []byte{2})
	chunks = hep3Chunk(chunks, 0x0002, []byte{17})
	chunks = hep3Chunk(chunks, 0x0003, []byte{10, 0, 0, 1})
	chunks = hep3Chunk(chunks, 0x0004, []byte{10, 0, 0, 2})
	chunks = hep3Chunk(chunks, 0x0007, []byte{0x13, 0xc4})
	chunks = hep3Chunk(chunks, 0x0008, []byte{0x13, 0xc4})
	chunks = hep3Chunk(chunks, 0x000b, []byte{protoType})
	chunks = hep3Chunk(chunks, 0x000c, node[:])
	chunks = hep3Chunk(chunks, 0x000f, payload)
	if len(cid) > 0 {
		chunks = hep3Chunk(chunks, 0x0011, cid)
	}
	if len(nodeName) > 0 {
		chunks = hep3Chunk(chunks, 0x0013, nodeName)
	}
	packet := append([]byte("HEP3\x00\x00"), chunks...)
	binary.BigEndian.PutUint16(packet[4:6], uint16(len(packet)))
	return packet
}

// checkRow fails when a data_extra cell is not JSON. The cell is put together
// by hand from fields of the packet and must stay JSON whatever they hold.
func checkRow(t *testing.T, row []interface{}) {
	t.Helper()
	for i, cell := range row {
		if v, ok := cellToDriverValue(cell).(json.RawMessage); ok && !json.Valid(v) {
			t.Errorf("column %d is not JSON: %q", i, v)
		}
	}
}

// What the ingest worker does with a packet after it decoded it, short of
// the write itself. Nothing in the worker recovers from a panic.
func packetToRow(t *testing.T, packet []byte) {
	t.Helper()
	hep, err := decoder.DecodeHEP(packet)
	if err != nil || hep == nil {
		return
	}
	defer decoder.ReleaseHEP(hep)
	if hep.ProtoType == 0 {
		return
	}
	evt := hepstream.FromHEP(hep)
	for _, withPayload := range []bool{false, true} {
		frame, err := evt.MarshalFor(withPayload)
		if err != nil {
			t.Errorf("live stream frame: %v", err)
		} else if !json.Valid(frame) {
			t.Errorf("live stream frame is not JSON: %q", frame)
		}
	}
	adapter := &MultiTableAdapter{}
	_, row := adapter.convertHEPToValues(hep)
	checkRow(t, row)
	putRowSlice(row)
}

func FuzzPacketToRow(f *testing.F) {
	invite := "INVITE sip:bob@example.com SIP/2.0\r\nVia: SIP/2.0/UDP 10.0.0.1:5060;branch=z9hG4bK1\r\n" +
		"From: \"Alice\" <sip:alice@example.com>;tag=1\r\nTo: <sip:bob@example.com>\r\nCall-ID: abc@10.0.0.1\r\n" +
		"CSeq: 1 INVITE\r\nContact: <sip:alice@10.0.0.1>\r\nUser-Agent: test\r\nX-RTP-Stat: CS=0;PS=1\r\n" +
		"Content-Type: application/sdp\r\nContent-Length: 0\r\n\r\n"
	register := "REGISTER sip:example.com SIP/2.0\r\nVia: SIP/2.0/UDP 10.0.0.1:5060\r\nFrom: <sip:a@example.com>;tag=1\r\n" +
		"To: <sip:a@example.com>\r\nCall-ID: r1\r\nCSeq: 2 REGISTER\r\nContact: <sip:a@10.0.0.1>;expires=60\r\nExpires: 60\r\n\r\n"
	f.Add(byte(1), uint32(2001), []byte("abc@10.0.0.1"), []byte("agent-1"), []byte(invite))
	f.Add(byte(1), uint32(1), []byte(""), []byte(""), []byte(register))
	f.Add(byte(1), uint32(1), []byte(""), []byte("\xff\"\\\n"), []byte("SIP/2.0 200 OK\r\nCall-ID: \xff\xfe\r\nCSeq: 1 INVITE\r\nFrom: <sip:\xc3@x>\r\nTo: <sip:b@x>\r\n\r\n"))
	f.Add(byte(5), uint32(7), []byte("cid"), []byte("n"), []byte(`{"sender_information":{"packets":1},"report_blocks":[{"fraction_lost":0}]}`))
	f.Add(byte(100), uint32(7), []byte("cid\x00\xff"), []byte("node\x80"), []byte("log line \xff\xfe"))
	f.Add(byte(53), uint32(7), []byte(""), []byte(""), []byte("\x00\x01"))
	f.Add(byte(34), uint32(7), []byte("x"), []byte(""), []byte(`{"MOS":4.1}`))
	f.Fuzz(func(t *testing.T, protoType byte, nodeID uint32, cid, nodeName, payload []byte) {
		packetToRow(t, hep3Packet(protoType, nodeID, cid, nodeName, payload))
	})
}

// The same for whole packets, which also reach the HEPv1/v2 and protobuf
// decoders.
func FuzzRawPacketToRow(f *testing.F) {
	f.Add(hep3Packet(1, 1, []byte("c"), nil, []byte("OPTIONS sip:a@b SIP/2.0\r\nCall-ID: 1\r\nCSeq: 1 OPTIONS\r\n\r\n")))
	f.Add([]byte{2, 0, 2, 17, 0, 1, 0, 2, 10, 0, 0, 1, 10, 0, 0, 2, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 'x'})
	pb, _ := (&decoder.HEP{Version: 3, ProtoType: 100, Payload: "x\xff", CID: "c\xff", SrcIP: "\xff", NodePW: "p"}).Marshal()
	f.Add(pb)
	f.Fuzz(func(t *testing.T, packet []byte) {
		packetToRow(t, packet)
	})
}
