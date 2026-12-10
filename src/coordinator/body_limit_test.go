package coordinator

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testBodyLimit = 8 << 20

// countingBody reports how much of a request body the server pulled.
type countingBody struct {
	r    io.Reader
	read int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += int64(n)
	return n, err
}

// oversizedLogin is a login document whose password never seems to end.
func oversizedLogin(size int64) io.Reader {
	return io.MultiReader(
		strings.NewReader(`{"username":"admin","password":"`),
		io.LimitReader(repeatByte('a'), size),
		strings.NewReader(`"}`),
	)
}

type repeatByte byte

func (b repeatByte) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

// The login routes take a body from anyone, and the JSON binder buffers all of
// it. A body with no declared length must stop being read at the limit.
func TestRequestBodyIsNotReadPastTheLimit(t *testing.T) {
	c, _ := newAuthTestCoordinator(t)

	for _, path := range []string{
		"/api/v4/auth/sessions",
		"/api/v4/auth/oauth2/token",
		"/api/v4/auth/oauth2/link",
		"/api/v3/auth",
		"/api/v1/auth",
	} {
		t.Run(path, func(t *testing.T) {
			body := &countingBody{r: oversizedLogin(4 * testBodyLimit)}
			req := httptest.NewRequest(http.MethodPost, path, body)
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = -1
			rec := httptest.NewRecorder()
			c.echo.ServeHTTP(rec, req)

			if rec.Code < 400 || rec.Code >= 500 {
				t.Errorf("status = %d, want a 4xx", rec.Code)
			}
			if slack := int64(1 << 20); body.read > testBodyLimit+slack {
				t.Errorf("server read %d bytes of the body, limit is %d", body.read, testBodyLimit)
			}
		})
	}
}

// A client that declares an oversized body is refused before any of it is read.
func TestDeclaredOversizedBodyIsRejected(t *testing.T) {
	c, _ := newAuthTestCoordinator(t)

	body := &countingBody{r: oversizedLogin(2 * testBodyLimit)}
	req := httptest.NewRequest(http.MethodPost, "/api/v4/auth/sessions", body)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = 2*testBodyLimit + 34
	rec := httptest.NewRecorder()
	c.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}
	if body.read != 0 {
		t.Errorf("server read %d bytes of a body it should have refused", body.read)
	}
}

// A body under the limit still reaches the handler.
func TestOrdinaryBodyPassesTheLimit(t *testing.T) {
	c, _ := newAuthTestCoordinator(t)

	req := httptest.NewRequest(http.MethodPost, "/api/v4/auth/sessions",
		strings.NewReader(`{"username":"nobody","password":"wrong"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c.echo.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 from the login handler: %s", rec.Code, rec.Body.String())
	}
}

// PCAP uploads are larger than the general limit and keep their own.
func TestPcapImportIsExemptFromTheGeneralLimit(t *testing.T) {
	c, token := newAuthTestCoordinator(t)

	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, err := form.CreateFormFile("file", "capture.pcap")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(part, repeatByte(0), testBodyLimit+(1<<20)); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, pcapImportRoute, &buf)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	c.echo.ServeHTTP(rec, req)

	if rec.Code == http.StatusRequestEntityTooLarge || rec.Code == http.StatusNotFound {
		t.Errorf("status = %d, the upload must reach the import handler: %s", rec.Code, rec.Body.String())
	}
}
