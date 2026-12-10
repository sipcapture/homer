package isup

import "testing"

// The ISUP body comes out of a SIP message that anyone can send to the HEP
// listeners. It is detached in the ingest worker and decoded when a user
// opens the message.
func FuzzISUP(f *testing.F) {
	f.Add("INVITE sip:a@b SIP/2.0\r\nContent-Type: application/ISUP;version=itu-t92+\r\nContent-Length: 4\r\n\r\n\x01\x00\x20\x01")
	f.Add("INVITE sip:a@b SIP/2.0\r\nContent-Type: multipart/mixed;boundary=x\r\n\r\n--x\r\nContent-Type: application/isup\r\n\r\n\x0c\x02\x00\x02\x83\x90\r\n--x--\r\n")
	f.Add("\x01\x00\x60\x00\x0a\x03\x02\x0a\x08\x83\x90\x21\x43\x65\x87\x09\x0f\x0a\x07\x03\x13\x21\x43\x65\x87\x09\x00")
	f.Fuzz(func(t *testing.T, payload string) {
		Decode([]byte(payload))
		DecodeSIP(payload)
		stored, body := DetachISUPBody(payload)
		DecodeSIP(AttachISUPBody(stored, body))
		MessageBytes(stored, body)
		RestoreBinarySIPPayload(PreserveBinarySIPPayload(payload))
		RestoreBinarySIPPayload(payload)
	})
}
