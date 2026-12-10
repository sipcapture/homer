package vqrtcpreceiver

import "testing"

// The report is the body of a SIP PUBLISH that anyone can send to the
// receiver; it is parsed in the SIP stack's handler.
func FuzzParseBody(f *testing.F) {
	f.Add([]byte("VQSessionReport: CallTerm\r\nCallID: abc@10.0.0.1\r\nLocalAddr: IP=10.0.0.1 PORT=5000 SSRC=0x1\r\nRemoteAddr: IP=10.0.0.2 PORT=6000 SSRC=0x2\r\nQualityEst: MOSLQ=4.1 MOSCQ=4.0\r\n"))
	f.Add([]byte("VQIntervalReport\r\nLocalMetrics:\r\nPacketLoss: NLR=0.0 JDR=0.0\r\nRemoteMetrics:\r\nDelay: RTD=10\r\n"))
	f.Add([]byte("LocalAddr: IP=[::1 PORT=99999999999999999999\r\n=\r\n:\r\n"))
	f.Fuzz(func(t *testing.T, body []byte) {
		ParseBody(body)
		SplitHostPort(string(body))
	})
}
