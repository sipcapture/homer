// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package handlers

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/coordinator/services"
)

type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// pcapUpload streams a multipart body with a "file" part of size bytes, so the
// test never holds the upload in memory.
func pcapUpload(size int64) (io.ReadCloser, string) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("file", "capture.pcap")
		if err == nil {
			_, err = io.CopyN(part, zeroReader{}, size)
		}
		if err == nil {
			err = mw.Close()
		}
		_ = pw.CloseWithError(err)
	}()
	return pr, mw.FormDataContentType()
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func importContext(body io.Reader, contentType string, contentLength int64) (echo.Context, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(http.MethodPost, "/api/v4/imports/pcap", body)
	req.Header.Set(echo.HeaderContentType, contentType)
	req.ContentLength = contentLength
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	c.Set("user", &jwt.Token{Claims: &JWTClaims{Username: "alice"}})
	return c, rec
}

// The 64 MiB pcap limit was applied after the upload had been spooled to the
// temp directory and read into memory, so any logged-in user could exhaust
// both with one request.
func TestPcapImportStopsReadingAtTheLimit(t *testing.T) {
	h := NewImportsHandler(&services.FlightService{})

	t.Run("declared length over the limit is refused unread", func(t *testing.T) {
		body := &countingReader{r: strings.NewReader("ignored")}
		c, rec := importContext(body, "multipart/form-data; boundary=x", maxPcapImportRequestBytes+1)
		if err := h.V4ImportsPcap(c); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
		}
		if got := body.n.Load(); got != 0 {
			t.Fatalf("read %d bytes of a request that declared its size", got)
		}
	})

	t.Run("chunked upload is cut at the limit", func(t *testing.T) {
		const sent = 4 * maxPcapImportBytes
		stream, contentType := pcapUpload(sent)
		// Unblocks the writer once the handler stops reading.
		defer stream.Close()
		body := &countingReader{r: stream}
		c, rec := importContext(body, contentType, -1)
		if err := h.V4ImportsPcap(c); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
		}
		// MaxBytesReader reads one byte past the limit to detect the overflow;
		// allow a buffer of slack on top.
		if got := body.n.Load(); got > maxPcapImportRequestBytes+(1<<20) {
			t.Fatalf("read %d bytes of a %d byte upload, limit is %d", got, int64(sent), int64(maxPcapImportRequestBytes))
		}
	})

	t.Run("upload under the limit reaches the importer", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, err := mw.CreateFormFile("file", "capture.pcap")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("not a pcap, but small enough to be parsed")); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		c, rec := importContext(&buf, mw.FormDataContentType(), int64(buf.Len()))
		if err := h.V4ImportsPcap(c); err != nil {
			t.Fatal(err)
		}
		// The pcap reader rejects the content. The size checks did not.
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "pcap") {
			t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
		}
	})
}

func createLocalExport(t *testing.T, h *ExportsHandler, user, body string) *httptest.ResponseRecorder {
	t.Helper()
	c, rec := exportContext(http.MethodPost, body, user)
	if err := h.V4ExportsCreate(c); err != nil {
		t.Fatal(err)
	}
	return rec
}

// Without a shared store the handler wrote every request body to
// /tmp/homer-exports, world-readable, with no size limit, no per-user limit
// and no expiry.
func TestLocalExportIsPrivateAndBounded(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	h := NewExportsHandler(NewExportStore())

	rec := createLocalExport(t, h, "alice", `{"type":"text","query":"`+strings.Repeat("x", maxExportRequestBytes)+`"}`)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized local export: %d %s", rec.Code, rec.Body.String())
	}

	for i := 0; i < maxLocalExportsPerOwner; i++ {
		rec = createLocalExport(t, h, "alice", `{"type":"text","query":{"callid":"private"}}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("export %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}

	dir, err := h.store.exportDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir == filepath.Join(os.TempDir(), "homer-exports") {
		t.Fatalf("export directory has a predictable name: %s", dir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("export directory mode %o is open to other accounts", perm)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != maxLocalExportsPerOwner {
		t.Fatalf("files on disk: got %d want %d", len(files), maxLocalExportsPerOwner)
	}
	for _, f := range files {
		fi, err := f.Info()
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("export file %s mode %o is open to other accounts", f.Name(), perm)
		}
	}

	rec = createLocalExport(t, h, "alice", `{"type":"text"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("export over the per-user limit: %d %s", rec.Code, rec.Body.String())
	}
	if files, _ = os.ReadDir(dir); len(files) != maxLocalExportsPerOwner {
		t.Fatalf("refused export left a file behind: %d files", len(files))
	}
	// The limit is per user.
	if rec = createLocalExport(t, h, "bob", `{"type":"text"}`); rec.Code != http.StatusCreated {
		t.Fatalf("other user blocked by alice's exports: %d %s", rec.Code, rec.Body.String())
	}

	// Expired exports free their slot and their file.
	h.store.mu.Lock()
	for id, job := range h.store.jobs {
		if job.Owner == "alice" {
			job.CreatedAt = time.Now().Add(-localExportTTL - time.Minute)
			h.store.jobs[id] = job
		}
	}
	h.store.mu.Unlock()
	if rec = createLocalExport(t, h, "alice", `{"type":"text"}`); rec.Code != http.StatusCreated {
		t.Fatalf("export after expiry: %d %s", rec.Code, rec.Body.String())
	}
	if files, _ = os.ReadDir(dir); len(files) != 2 {
		t.Fatalf("expired export files were not removed: %d files", len(files))
	}
}

func TestLocalExportExpires(t *testing.T) {
	store := NewExportStore()
	store.Update(exportJob{ID: "old", Owner: "alice", CreatedAt: time.Now().Add(-localExportTTL - time.Minute)})
	store.Update(exportJob{ID: "fresh", Owner: "alice", CreatedAt: time.Now()})
	if _, ok := store.Get("old"); ok {
		t.Fatal("expired export is still served")
	}
	if _, ok := store.Get("fresh"); !ok {
		t.Fatal("fresh export was dropped")
	}
}
