package lineprotoreceiver

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sipcapture/homer-core/src/config"
)

func gzipOf(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The body limit covers what the body expands to. A gzip body far under the
// limit on the wire must not be inflated past it in memory.
func TestReadBodyLimitsDecompressedSize(t *testing.T) {
	const limit = 64 << 10
	h := &httpServer{cfg: &config.LineProtoConfig{MaxBodyBytes: limit}}

	read := func(plain []byte) (int, int, string, bool) {
		packed := gzipOf(t, plain)
		req := httptest.NewRequest(http.MethodPost, "/write", bytes.NewReader(packed))
		req.Header.Set("Content-Encoding", "gzip")
		rec := httptest.NewRecorder()
		body, reason, ok := h.readBody(rec, req)
		return len(packed), len(body), reason, ok && rec.Code == http.StatusOK
	}

	wire, got, reason, ok := read([]byte(strings.Repeat("cpu value=1\n", 4<<20/12)))
	if wire >= limit {
		t.Fatalf("test body is %d bytes on the wire, it must be under the %d limit", wire, limit)
	}
	if ok || reason != "body_too_large" || got != 0 {
		t.Errorf("a %d-byte gzip body expanding to 4 MiB: ok=%v reason=%q, %d bytes returned; want body_too_large", wire, ok, reason, got)
	}

	if _, got, reason, ok := read([]byte("cpu value=1\n")); !ok || got != 12 {
		t.Errorf("a small gzip body: ok=%v reason=%q, %d bytes returned; want 12", ok, reason, got)
	}
}
