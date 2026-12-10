// Copyright (C) 2026 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
	"github.com/sipcapture/homer-core/src/config"
	"github.com/sipcapture/homer-core/src/coordinator/services"
	mcppkg "github.com/sipcapture/homer-core/src/mcp"
)

// chatCompletionsBody is the minimum subset of the OpenAI chat-completions
// response shape we need to fabricate in tests; mirrored locally so tests
// don't depend on unexported types in src/mcp.
type chatCompletionsBody struct {
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

// writeChatCompletion replies with a single-choice chat-completions response
// whose assistant message carries the given content.
func writeChatCompletion(w http.ResponseWriter, content string) {
	resp := chatCompletionsBody{}
	resp.Choices = append(resp.Choices, struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}{})
	resp.Choices[0].Message.Role = "assistant"
	resp.Choices[0].Message.Content = content
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// newLLMTestHandler builds a SearchHandler whose LLM client is wired to a
// caller-supplied http handler. The flight service is constructed with no
// nodes which is fine for tests that don't run real queries (we only need
// `LakeName()` to keep the SQL prompt template valid).
func newLLMTestHandler(t *testing.T, llmHandler http.HandlerFunc, apiKey string) (*SearchHandler, func()) {
	t.Helper()
	ts := httptest.NewServer(llmHandler)

	cfg := &config.MCPConfig{}
	cfg.LLM = config.MCPLLMConfig{
		Enable:     true,
		Provider:   "ollama",
		BaseURL:    ts.URL,
		APIKey:     apiKey,
		Model:      "llama3.1",
		TimeoutSec: 5,
	}

	fs := services.NewFlightService(nil, 0, false)
	h := NewSearchHandler(fs, nil, cfg, nil, nil, 0, nil, "", 0)
	return h, ts.Close
}

func TestNormalizeParserHint(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", "auto"},
		{"  ", "auto"},
		{"AUTO", "auto"},
		{"llm", "llm"},
		{"LLM", "llm"},
		{"regex", "regex"},
		{"rule", "regex"},
		{"rules", "regex"},
		{"sql", "auto"}, // unknown → auto
	}
	for _, tc := range cases {
		if got := normalizeParserHint(tc.in); got != tc.want {
			t.Errorf("normalizeParserHint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTryLLMStructured_Success(t *testing.T) {
	var gotAuth string
	h, stop := newLLMTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		writeChatCompletion(w, `{"filter":{"method":"INVITE","src_ip":"10.0.0.1"},"timestamp":{"from":1000,"to":2000},"limit":250}`)
	}, "")
	defer stop()

	req, res := h.tryLLMStructured(context.Background(), "find INVITE from 10.0.0.1", 100, 200, 100)
	if !res.Used {
		t.Fatalf("expected Used=true, got %#v", res)
	}
	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	if req == nil {
		t.Fatal("expected non-nil SearchObjectV4")
	}
	if req.Filter.Method != "INVITE" || req.Filter.SrcIP != "10.0.0.1" {
		t.Fatalf("unexpected filter: %+v", req.Filter)
	}
	if req.Timestamp.From != 1000 || req.Timestamp.To != 2000 {
		t.Fatalf("unexpected timestamp: %+v", req.Timestamp)
	}
	// limit=250 is below the 1000-cap so it should be preserved as-is.
	if req.Param.Limit != 250 {
		t.Fatalf("unexpected limit: %d", req.Param.Limit)
	}
	if res.Model != "llama3.1" {
		t.Fatalf("expected model echo 'llama3.1', got %q", res.Model)
	}
	// Ollama scenario: empty API key → no Authorization header should be sent.
	if gotAuth != "" {
		t.Fatalf("expected no Authorization header for empty api_key, got %q", gotAuth)
	}
}

func TestTryLLMStructured_ResponseCode(t *testing.T) {
	h, stop := newLLMTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		writeChatCompletion(w, `{"filter":{"method":"INVITE","response_code":"608,486"}}`)
	}, "key")
	defer stop()

	req, res := h.tryLLMStructured(context.Background(), "find INVITE rejected with 608 or 486", 100, 200, 100)
	if !res.Used {
		t.Fatalf("expected Used=true, got %#v", res)
	}
	if req == nil {
		t.Fatal("expected non-nil SearchObjectV4")
	}
	if req.Filter.ResponseCode != "608,486" {
		t.Fatalf("expected response_code=608,486, got %q", req.Filter.ResponseCode)
	}
}

func TestTryLLMStructured_CIDIsSeparateFromCallID(t *testing.T) {
	h, stop := newLLMTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		writeChatCompletion(w, `{"filter":{"cid":"abc-123-xyz"}}`)
	}, "key")
	defer stop()

	req, res := h.tryLLMStructured(context.Background(), "find cid abc-123-xyz", 100, 200, 100)
	if !res.Used {
		t.Fatalf("expected Used=true, got %#v", res)
	}
	if req == nil {
		t.Fatal("expected non-nil SearchObjectV4")
	}
	if req.Filter.CID != "abc-123-xyz" {
		t.Fatalf("expected cid='abc-123-xyz', got %q", req.Filter.CID)
	}
	if req.Filter.CallID != "" {
		t.Fatalf("expected empty call_id (cid must not alias into call_id), got %q", req.Filter.CallID)
	}
}

func TestTryLLMStructured_UserAgent(t *testing.T) {
	h, stop := newLLMTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		writeChatCompletion(w, `{"filter":{"user_agent":"Linphone"}}`)
	}, "key")
	defer stop()

	req, res := h.tryLLMStructured(context.Background(), "show all calls involving 'Linphone'", 100, 200, 100)
	if !res.Used {
		t.Fatalf("expected Used=true, got %#v", res)
	}
	if req == nil {
		t.Fatal("expected non-nil SearchObjectV4")
	}
	if req.Filter.UserAgent != "Linphone" {
		t.Fatalf("expected user_agent='Linphone', got %q", req.Filter.UserAgent)
	}
}

func TestTryLLMStructured_FallbackToFallbackTime(t *testing.T) {
	h, stop := newLLMTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		// Model omits time range — handler must use fallbackFrom/fallbackTo.
		writeChatCompletion(w, `{"filter":{"method":"BYE"}}`)
	}, "key")
	defer stop()

	req, res := h.tryLLMStructured(context.Background(), "find BYE", 555, 999, 50)
	if !res.Used || req == nil {
		t.Fatalf("expected used=true, got %#v / %v", res, req)
	}
	if req.Timestamp.From != 555 || req.Timestamp.To != 999 {
		t.Fatalf("expected fallback timestamps, got %+v", req.Timestamp)
	}
	if req.Param.Limit != 50 {
		t.Fatalf("expected fallback limit 50, got %d", req.Param.Limit)
	}
}

func TestTryLLMStructured_DisabledReturnsZeroResult(t *testing.T) {
	cfg := &config.MCPConfig{}
	cfg.LLM = config.MCPLLMConfig{Enable: false}
	fs := services.NewFlightService(nil, 0, false)
	h := NewSearchHandler(fs, nil, cfg, nil, nil, 0, nil, "", 0)

	req, res := h.tryLLMStructured(context.Background(), "anything", 0, 0, 0)
	if req != nil {
		t.Fatalf("expected nil request when LLM disabled, got %+v", req)
	}
	if res.Used || res.Err != nil || res.Model != "" {
		t.Fatalf("expected zero llmRunResult, got %#v", res)
	}
}

func TestTryLLMStructured_HTTPErrorReturnsErrInResult(t *testing.T) {
	h, stop := newLLMTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "model is angry")
	}, "")
	defer stop()

	req, res := h.tryLLMStructured(context.Background(), "anything", 1, 2, 10)
	if req != nil {
		t.Fatalf("expected nil request on http error, got %+v", req)
	}
	if res.Err == nil {
		t.Fatal("expected non-nil error in llmRunResult")
	}
	if res.Used {
		t.Fatalf("expected Used=false, got %#v", res)
	}
}

func TestTryLLMSQL_Success(t *testing.T) {
	h, stop := newLLMTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		writeChatCompletion(w, `{"sql":"SELECT * FROM homer_lake.main.hep_proto_1_call WHERE method = 'INVITE' ORDER BY timestamp DESC LIMIT 100"}`)
	}, "key")
	defer stop()

	sql, res := h.tryLLMSQL(context.Background(), "find INVITE", 100)
	if !res.Used || res.Err != nil {
		t.Fatalf("expected Used=true err=nil, got %#v", res)
	}
	if !strings.Contains(sql, "SELECT") || !strings.Contains(sql, "INVITE") {
		t.Fatalf("unexpected sql: %s", sql)
	}
}

func TestTryLLMSQL_EmptySQLReturnsErr(t *testing.T) {
	h, stop := newLLMTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		writeChatCompletion(w, `{"sql":""}`)
	}, "key")
	defer stop()

	sql, res := h.tryLLMSQL(context.Background(), "find anything", 50)
	if sql != "" {
		t.Fatalf("expected empty sql, got %q", sql)
	}
	if res.Used {
		t.Fatalf("expected Used=false, got %#v", res)
	}
	if res.Err == nil {
		t.Fatal("expected error 'llm returned empty sql'")
	}
}

func TestV4MCPLLMStatus_OllamaPingNoAPIKey(t *testing.T) {
	var pingHits int32
	var sawAuth string

	// Spin a fake Ollama-like server: GET /models replies 200 OK and we
	// remember whether an Authorization header was sent.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" && r.Method == http.MethodGet {
			atomic.AddInt32(&pingHits, 1)
			sawAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := &config.MCPConfig{}
	cfg.LLM = config.MCPLLMConfig{
		Enable:     true,
		Provider:   "ollama",
		BaseURL:    srv.URL,
		APIKey:     "",
		Model:      "llama3.1",
		TimeoutSec: 2,
	}
	fs := services.NewFlightService(nil, 0, false)
	h := NewSearchHandler(fs, nil, cfg, nil, nil, 0, nil, "", 0)

	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v4/mcp/llm/status", nil)
	c := e.NewContext(req, rec)
	c.Set("user", &jwt.Token{Valid: true, Claims: &JWTClaims{Username: "admin", Admin: true}})

	if err := h.V4MCPLLMStatus(c); err != nil {
		t.Fatalf("V4MCPLLMStatus: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}
	if atomic.LoadInt32(&pingHits) != 1 {
		t.Fatalf("expected 1 ping hit, got %d", pingHits)
	}
	if sawAuth != "" {
		t.Fatalf("expected no Authorization header for empty api_key, got %q", sawAuth)
	}

	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v (raw=%s)", err, rec.Body.String())
	}
	if got, _ := body.Data["enabled"].(bool); !got {
		t.Errorf("expected enabled=true, got %v", body.Data["enabled"])
	}
	if got, _ := body.Data["reachable"].(bool); !got {
		t.Errorf("expected reachable=true, got %v", body.Data["reachable"])
	}
	if got, _ := body.Data["key_configured"].(bool); got {
		t.Errorf("expected key_configured=false, got %v", body.Data["key_configured"])
	}
	if got, _ := body.Data["provider_supported"].(bool); !got {
		t.Errorf("expected provider_supported=true (any OpenAI-compatible), got %v", body.Data["provider_supported"])
	}
}

func TestNewSearchHandler_LLMDisabledMeansNilClient(t *testing.T) {
	cfg := &config.MCPConfig{}
	cfg.LLM = config.MCPLLMConfig{Enable: false}
	fs := services.NewFlightService(nil, 0, false)
	h := NewSearchHandler(fs, nil, cfg, nil, nil, 0, nil, "", 0)
	if h.llm != nil {
		t.Fatalf("expected nil LLM client when Enable=false, got %#v", h.llm)
	}
	// Sanity: nil-receiver Enabled() is safe.
	var nilClient *mcppkg.LLMClient
	if nilClient.Enabled() {
		t.Fatal("nil-receiver Enabled() must return false")
	}
}

// The status of the AI search helper is read by every user of the search
// panel. It used to carry the provider address and, after a failed check, the
// error text with that address and the provider's answer, and every call made
// the coordinator contact the provider and read its whole answer into memory.
func TestV4MCPLLMStatus_ProviderDetailsAreForAdministrators(t *testing.T) {
	var pingHits int32
	const secretNote = "internal-billing-note-4711"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&pingHits, 1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(secretNote))
		// A provider, or whatever answers at that address, can send any amount.
		_, _ = w.Write(bytes.Repeat([]byte("x"), 4<<20))
	}))
	defer srv.Close()

	cfg := &config.MCPConfig{}
	cfg.LLM = config.MCPLLMConfig{Enable: true, Provider: "ollama", BaseURL: srv.URL, Model: "llama3.1", TimeoutSec: 5}
	h := NewSearchHandler(services.NewFlightService(nil, 0, false), nil, cfg, nil, nil, 0, nil, "", 0)

	status := func(t *testing.T, admin bool) (map[string]any, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/api/v4/mcp/llm/status", nil), rec)
		c.Set("user", &jwt.Token{Valid: true, Claims: &JWTClaims{Username: "someone", Admin: admin}})
		if err := h.V4MCPLLMStatus(c); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d body=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Data, rec.Body.String()
	}

	t.Run("user", func(t *testing.T) {
		data, raw := status(t, false)
		if n := atomic.LoadInt32(&pingHits); n != 0 {
			t.Fatalf("a non-admin request made the coordinator call the provider %d times", n)
		}
		host := strings.TrimPrefix(srv.URL, "http://")
		if strings.Contains(raw, host) || strings.Contains(raw, secretNote) {
			t.Fatalf("provider address or answer in a non-admin response: %s", raw)
		}
		if _, ok := data["base_url"]; ok {
			t.Fatalf("base_url in a non-admin response: %s", raw)
		}
		// What the search panel needs is still there.
		if data["enabled"] != true || data["model"] != "llama3.1" || data["provider"] != "ollama" {
			t.Fatalf("status for the search panel: %s", raw)
		}
	})

	t.Run("administrator", func(t *testing.T) {
		data, raw := status(t, true)
		if n := atomic.LoadInt32(&pingHits); n != 1 {
			t.Fatalf("provider called %d times, want 1", n)
		}
		if data["base_url"] != srv.URL || data["checked"] != true || data["reachable"] != false {
			t.Fatalf("administrator status: %s", raw)
		}
		detail, _ := data["detail"].(string)
		if !strings.Contains(detail, "403") || !strings.Contains(detail, secretNote) {
			t.Fatalf("detail does not describe the failure: %q", detail)
		}
		if len(detail) > 4096 {
			t.Fatalf("detail carries %d bytes of the provider's answer", len(detail))
		}
	})
}
