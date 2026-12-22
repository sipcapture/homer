package remotelog

import (
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/sipcapture/homer-core/src/decoder"
)

func TestLokiRTCPLine(t *testing.T) {
	const body = `{"cid":"old","src_port":1,"reports":[{"counter":18446744073709551615}]}`
	pkt := &decoder.HEP{ProtoType: 5, Payload: body, CID: "call\"a\\b@host", SrcIP: "2001:db8::1", DstIP: "2001:db8::2", SrcPort: 10001, DstPort: 10003, NodeID: 4000000000}
	if got := lokiLine(pkt, false); got != body {
		t.Fatalf("disabled: %s", got)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(lokiLine(pkt, true)), &fields); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"cid": `"call\"a\\b@host"`, "src_ip": `"2001:db8::1"`, "dst_ip": `"2001:db8::2"`,
		"src_port": "10001", "dst_port": "10003", "capture_id": "4000000000",
		"reports": `[{"counter":18446744073709551615}]`,
	}
	if len(fields) != len(want) {
		t.Fatalf("unexpected fields: %v", fields)
	}
	for k, v := range want {
		if string(fields[k]) != v {
			t.Errorf("%s: got %s, want %s", k, fields[k], v)
		}
	}
	if pkt.Payload != body {
		t.Fatal("original payload was modified")
	}
	pkt.CID = ""
	if err := json.Unmarshal([]byte(lokiLine(pkt, true)), &fields); err != nil || string(fields["cid"]) != `"old"` {
		t.Fatal("body CID lost")
	}
	pkt.Payload = "{}"
	fields = nil
	if err := json.Unmarshal([]byte(lokiLine(pkt, true)), &fields); err != nil || fields["cid"] != nil || string(fields["src_port"]) != "10001" {
		t.Fatal("missing CID should not prevent exporting the tuple")
	}
}

func TestLokiRTCPPassthrough(t *testing.T) {
	for _, body := range []string{"", "null", "[]", "42", `"abc"`, `{"broken"`, "{} {}", "\x80\xc8\x00"} {
		if got := lokiLine(&decoder.HEP{ProtoType: 5, Payload: body, CID: "abc"}, true); got != body {
			t.Errorf("changed %q into %q", body, got)
		}
	}
	const body = `{ "keep" : 42 }`
	for _, kind := range []uint32{1, 34, 35, 100} {
		if got := lokiLine(&decoder.HEP{ProtoType: kind, ProtoString: "rtcp", Payload: body, CID: "abc"}, true); got != body {
			t.Errorf("changed type %d: %s", kind, got)
		}
	}
}

func TestLokiRTCPPush(t *testing.T) {
	received := make(chan LokiPush, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		defer zr.Close()
		var push LokiPush
		if err := json.NewDecoder(zr).Decode(&push); err != nil {
			t.Error(err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		received <- push
	}))
	defer server.Close()
	client, err := NewLoki(&LokiConfig{Enable: true, URL: server.URL, Timer: 1, Buffer: 10, EnrichRTCP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	pkt := &decoder.HEP{ProtoType: 5, ProtoString: "rtcp", NodeName: "example", NodeID: 42, CID: "test@example.org", SrcIP: "192.0.2.1", DstIP: "192.0.2.2", SrcPort: 5001, DstPort: 5003, Payload: `{"ssrc":7}`, Timestamp: time.Unix(1, 2)}
	if err := client.Send(pkt); err != nil {
		t.Fatal(err)
	}
	pkt.CID = "reused"
	select {
	case push := <-received:
		if len(push.Streams) != 1 {
			t.Fatalf("got %d streams", len(push.Streams))
		}
		stream := push.Streams[0]
		labels := map[string]string{"job": "homer", "hostname": client.hostname, "node": "example", "type": "rtcp"}
		if !reflect.DeepEqual(stream.Stream, labels) {
			t.Fatalf("unexpected labels: %v", stream.Stream)
		}
		if len(stream.Values) != 1 || len(stream.Values[0]) != 2 || stream.Values[0][0] != "1000000002" {
			t.Fatalf("unexpected batch: %v", stream.Values)
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(stream.Values[0][1]), &fields); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"cid": "test@example.org", "src_ip": "192.0.2.1", "dst_ip": "192.0.2.2", "src_port": 5001.0, "dst_port": 5003.0, "capture_id": 42.0, "ssrc": 7.0}
		if !reflect.DeepEqual(fields, want) {
			t.Fatalf("unexpected line: %v", fields)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no Loki push")
	}
}
