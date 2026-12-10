package sdpx

import (
	"strings"
	"testing"
)

// The SDP offer comes from whoever can reach the SIPREC port. Parse and the
// answer built from its result must take any bytes.
func FuzzParseAndAnswer(f *testing.F) {
	for _, seed := range []string{
		"v=0\r\no=- 1 1 IN IP4 10.0.0.1\r\ns=-\r\nc=IN IP4 10.0.0.1\r\nt=0 0\r\nm=audio 4000 RTP/AVP 0 8\r\na=rtpmap:0 PCMU/8000\r\na=label:1\r\na=sendonly\r\n",
		"m=audio 0 RTP/AVP\r\n",
		"m=audio x RTP/AVP 0\n",
		"m=\n",
		"a=rtpmap:\na=rtpmap:0\na=rtpmap:999 X/1\na=rtpmap:0 /\na=label:\n",
		"c=\nc=IN\nc=IN IP4\n",
		"=\n==\n\r\n\r\n",
		"m=audio 1 RTP/AVP 0 256 -1 a\na=rtpmap:0 PCMU/notanumber/2\n",
		"",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		offer, err := Parse(data)
		if err != nil {
			return
		}
		answers := make([]AnswerMedia, len(offer.Media))
		for i := range offer.Media {
			m := &offer.Media[i]
			answers[i] = AnswerMedia{Accepted: i%2 == 0, Port: 9, Codec: SelectCodec(m), Label: m.Label}
		}
		answer := BuildAnswer(offer, "192.0.2.1", answers, 1)
		// A value taken from the offer must not add a line to the answer.
		for _, line := range strings.Split(strings.TrimSuffix(answer, "\r\n"), "\r\n") {
			if strings.ContainsAny(line, "\r\n") {
				t.Fatalf("answer line with a line break inside: %q", line)
			}
			if len(line) < 2 || line[1] != '=' {
				t.Fatalf("answer line that is not <type>=<value>: %q", line)
			}
		}
	})
}
