package vtt

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func setupCORSHandlerTest(t *testing.T, opts ...HandlerOption) (http.Handler, string) {
	t.Helper()
	store := newMemStore()
	campaignID := uuid.New()
	rawToken, tokenHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if _, err := store.CreateBridgeToken(context.Background(), campaignID, "test-browser", tokenHash); err != nil {
		t.Fatalf("CreateBridgeToken: %v", err)
	}
	return NewHandler(store, slog.Default(), opts...), rawToken
}

// TestCORSDisabledByDefault guards that omitting WithAllowedOrigins emits zero
// CORS headers and passes requests through unchanged.
func TestCORSDisabledByDefault(t *testing.T) {
	h, token := setupCORSHandlerTest(t)

	req := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", "http://127.0.0.1:30000")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	for _, hdr := range []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
		"Access-Control-Max-Age",
		"Vary",
	} {
		if got := rec.Header().Get(hdr); got != "" {
			t.Errorf("header %s = %q, want empty when CORS is disabled", hdr, got)
		}
	}
}

// TestCORSPreflightAllowedAndDisallowed guards that browser OPTIONS preflight
// requests return 204 without requiring Authorization for allowlisted origins,
// and 403 JSON error for non-allowlisted or missing origins.
func TestCORSPreflightAllowedAndDisallowed(t *testing.T) {
	h, _ := setupCORSHandlerTest(t, WithAllowedOrigins([]string{
		"http://127.0.0.1:30000",
		"http://localhost:30000",
	}))

	t.Run("allowed origin returns 204 with CORS headers and no auth required", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/vtt/v1/snapshots", nil)
		req.Header.Set("Origin", "http://127.0.0.1:30000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("OPTIONS status = %d, want 204", rec.Code)
		}
		if got := rec.Header().Get("Vary"); got != "Origin" {
			t.Errorf("Vary = %q, want Origin", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://127.0.0.1:30000" {
			t.Errorf("Access-Control-Allow-Origin = %q, want exact origin", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "GET, POST, OPTIONS" {
			t.Errorf("Access-Control-Allow-Methods = %q, want GET, POST, OPTIONS", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "Authorization, Content-Type, X-Correlation-ID" {
			t.Errorf("Access-Control-Allow-Headers = %q, want Authorization, Content-Type, X-Correlation-ID", got)
		}
		if got := rec.Header().Get("Access-Control-Max-Age"); got != "600" {
			t.Errorf("Access-Control-Max-Age = %q, want 600", got)
		}
	})

	t.Run("disallowed origin returns 403 JSON error without ACAO", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/vtt/v1/snapshots", nil)
		req.Header.Set("Origin", "https://evil.example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("OPTIONS status = %d, want 403", rec.Code)
		}
		if got := rec.Header().Get("Vary"); got != "Origin" {
			t.Errorf("Vary = %q, want Origin", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("Access-Control-Allow-Origin = %q, want empty", got)
		}
		var body map[string]string
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
			t.Fatalf("decode 403 JSON body: %v", err)
		}
		if body["error"] == "" {
			t.Errorf("expected non-empty JSON error message, got %v", body)
		}
	})

	t.Run("missing origin on OPTIONS returns 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/vtt/v1/outbox/pending", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("OPTIONS status = %d, want 403", rec.Code)
		}
	})
}

// TestCORSAuthenticatedRequests guards that GET and POST requests from an
// allowlisted origin include exact-origin CORS headers, while requests from a
// non-allowlisted origin omit Access-Control-Allow-Origin.
func TestCORSAuthenticatedRequests(t *testing.T) {
	h, token := setupCORSHandlerTest(t, WithAllowedOrigins([]string{"http://localhost:30000"}))

	t.Run("allowed origin GET returns 200 with CORS headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", "http://localhost:30000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:30000" {
			t.Errorf("Access-Control-Allow-Origin = %q, want http://localhost:30000", got)
		}
		if got := rec.Header().Get("Vary"); got != "Origin" {
			t.Errorf("Vary = %q, want Origin", got)
		}
	})

	t.Run("allowed origin POST snapshots returns 200 with CORS headers", func(t *testing.T) {
		payload := `{"snapshots":[{"external_actor_id":"Actor.1","name":"Rowan"}]}`
		req := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/snapshots", bytes.NewBufferString(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://localhost:30000")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("POST status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:30000" {
			t.Errorf("Access-Control-Allow-Origin = %q, want http://localhost:30000", got)
		}
	})

	t.Run("disallowed origin GET omits Access-Control-Allow-Origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", "https://untrusted.example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("Access-Control-Allow-Origin = %q, want empty for disallowed origin", got)
		}
		if got := rec.Header().Get("Vary"); got != "Origin" {
			t.Errorf("Vary = %q, want Origin", got)
		}
	})

	t.Run("unauthenticated GET and POST from allowed origin still return 401", func(t *testing.T) {
		getReq := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending", nil)
		getReq.Header.Set("Origin", "http://localhost:30000")
		getRec := httptest.NewRecorder()
		h.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET status = %d, want 401", getRec.Code)
		}

		postReq := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/snapshots", bytes.NewBufferString(`{"snapshots":[]}`))
		postReq.Header.Set("Content-Type", "application/json")
		postReq.Header.Set("Origin", "http://localhost:30000")
		postRec := httptest.NewRecorder()
		h.ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated POST status = %d, want 401", postRec.Code)
		}
	})

	t.Run("prefix-spoofed origin is rejected on OPTIONS and gets no ACAO on GET", func(t *testing.T) {
		spoofed := "http://localhost:30000.evil.example.com"

		optReq := httptest.NewRequest(http.MethodOptions, "/api/vtt/v1/snapshots", nil)
		optReq.Header.Set("Origin", spoofed)
		optRec := httptest.NewRecorder()
		h.ServeHTTP(optRec, optReq)
		if optRec.Code != http.StatusForbidden {
			t.Fatalf("spoofed OPTIONS status = %d, want 403", optRec.Code)
		}
		if got := optRec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("spoofed OPTIONS Access-Control-Allow-Origin = %q, want empty", got)
		}

		getReq := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending", nil)
		getReq.Header.Set("Authorization", "Bearer "+token)
		getReq.Header.Set("Origin", spoofed)
		getRec := httptest.NewRecorder()
		h.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK {
			t.Fatalf("spoofed GET status = %d, want 200", getRec.Code)
		}
		if got := getRec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("spoofed GET Access-Control-Allow-Origin = %q, want empty", got)
		}
	})
}

// TestCORSWildcardIgnored guards that passing "*" to WithAllowedOrigins never
// enables wildcard CORS on Bearer-authenticated endpoints.
func TestCORSWildcardIgnored(t *testing.T) {
	h, token := setupCORSHandlerTest(t, WithAllowedOrigins([]string{"*"}))

	req := httptest.NewRequest(http.MethodGet, "/api/vtt/v1/outbox/pending", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", "*")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q, want empty when only wildcard was supplied", got)
	}
}
