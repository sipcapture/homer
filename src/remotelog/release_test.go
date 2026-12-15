package remotelog

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/sipcapture/homer-core/src/decoder"
)

// The writer hands each packet to the remote-log clients and then releases it
// to the decoder pool, where the next packet reuses it. Every client must
// still send the packet it was given.
func TestClientsSendPacketsReleasedAfterSend(t *testing.T) {
	const n = 500 // the Elasticsearch bulk size, so it flushes without its 5 s timer
	callID := regexp.MustCompile(`call-\d{4}`)

	for _, tc := range []struct {
		name  string
		start func(url string) (send func(*decoder.HEP) error, err error)
	}{
		{"loki", func(url string) (func(*decoder.HEP) error, error) {
			c, err := NewLoki(&LokiConfig{Enable: true, URL: url + "/loki/api/v1/push", Timer: 1})
			return c.Send, err
		}},
		{"elasticsearch", func(url string) (func(*decoder.HEP) error, error) {
			c, err := NewElasticsearch(&ElasticsearchConfig{Enable: true, Addr: url, IndexName: "hep"})
			return c.Send, err
		}},
		{"lineproto", func(url string) (func(*decoder.HEP) error, error) {
			c, err := NewLineProto(&LineProtoConfig{Enable: true, URL: url + "/write?db=hep", Timer: 1})
			return c.Send, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			seen := map[string]bool{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body io.Reader = r.Body
				if r.Header.Get("Content-Encoding") == "gzip" {
					zr, err := gzip.NewReader(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					body = zr
				}
				b, _ := io.ReadAll(body)
				mu.Lock()
				for _, id := range callID.FindAll(b, -1) {
					seen[string(id)] = true
				}
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			send, err := tc.start(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			dec := decoder.NewDecoder(&decoder.DecoderConfig{HepV3Enable: true, ProtobufEnable: true})
			for i := 0; i < n; i++ {
				hep, err := dec.Decode(sipPacket(t, fmt.Sprintf("call-%04d", i)))
				if err != nil {
					t.Fatal(err)
				}
				if err := send(hep); err != nil {
					t.Fatal(err)
				}
				decoder.ReleaseHEP(hep)
			}

			deadline := time.Now().Add(5 * time.Second)
			for {
				mu.Lock()
				got := len(seen)
				mu.Unlock()
				if got == n {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s sent %d of the %d calls", tc.name, got, n)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

func sipPacket(t *testing.T, callID string) []byte {
	t.Helper()
	var payload bytes.Buffer
	fmt.Fprintf(&payload, "OPTIONS sip:b@example.com SIP/2.0\r\nCall-ID: %s\r\nCSeq: 1 OPTIONS\r\n"+
		"From: <sip:a@example.com>;tag=1\r\nTo: <sip:b@example.com>\r\n\r\n", callID)
	packet, err := (&decoder.HEP{Version: 3, ProtoType: 1, Protocol: 17, Tsec: uint32(time.Now().Unix()),
		SrcIP: "10.0.0.1", DstIP: "10.0.0.2", SrcPort: 5060, DstPort: 5060, Payload: payload.String()}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return packet
}
