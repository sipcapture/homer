package input

import (
	"bytes"
	"testing"

	"github.com/valyala/fasthttp"
)

func postToIngest(h *HEPInput, body []byte) int {
	var ctx fasthttp.RequestCtx
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetBody(body)
	handleIngestPOST(h, &ctx, "http", nil)
	return ctx.Response.StatusCode()
}

// One HTTP request is one packet. A body over the packet limit of the other
// transports is refused instead of being copied and queued.
func TestHTTPIngestRefusesOversizedPacket(t *testing.T) {
	h := NewHEPInput()

	if got := postToIngest(h, bytes.Repeat([]byte{'x'}, maxPktLen+1)); got != fasthttp.StatusRequestEntityTooLarge {
		t.Errorf("status for an oversized body = %d, want 413", got)
	}
	if n := len(h.inputCh); n != 0 {
		t.Errorf("%d oversized packets were queued", n)
	}

	if got := postToIngest(h, bytes.Repeat([]byte{'x'}, maxPktLen)); got != fasthttp.StatusOK {
		t.Errorf("status for a body at the limit = %d, want 200", got)
	}
	if n := len(h.inputCh); n != 1 {
		t.Errorf("queued %d packets, want 1", n)
	}
}
