package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func doRequest(t *testing.T, s *Server, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestHealthz(t *testing.T) {
	s := New(":0", nil, nil)
	code, body := doRequest(t, s, "/healthz")
	if code != http.StatusOK || body != "ok" {
		t.Errorf("healthz = %d %q, want 200 ok", code, body)
	}
}

func TestReadyzNilAlwaysReady(t *testing.T) {
	s := New(":0", nil, nil)
	code, body := doRequest(t, s, "/readyz")
	if code != http.StatusOK || body != "ready" {
		t.Errorf("readyz = %d %q, want 200 ready", code, body)
	}
}

func TestReadyzReady(t *testing.T) {
	s := New(":0", nil, func(ctx context.Context) error { return nil })
	code, _ := doRequest(t, s, "/readyz")
	if code != http.StatusOK {
		t.Errorf("readyz = %d, want 200", code)
	}
}

func TestReadyzNotReady(t *testing.T) {
	s := New(":0", nil, func(ctx context.Context) error { return errors.New("db unreachable") })
	code, body := doRequest(t, s, "/readyz")
	if code != http.StatusServiceUnavailable {
		t.Errorf("readyz = %d, want 503", code)
	}
	if body != "db unreachable" {
		t.Errorf("readyz body = %q, want error message", body)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	s := New(":0", nil, nil)
	code, _ := doRequest(t, s, "/metrics")
	if code != http.StatusOK {
		t.Errorf("metrics = %d, want 200", code)
	}
}

func TestPanicRecovery(t *testing.T) {
	// A readiness func that panics must be caught by the recovery middleware
	// and surfaced as a 500 rather than crashing the process.
	s := New(":0", nil, func(context.Context) error { panic("boom") })
	code, _ := doRequest(t, s, "/readyz")
	if code != http.StatusInternalServerError {
		t.Errorf("panicking handler = %d, want 500", code)
	}
}

func TestHandleMount(t *testing.T) {
	// Additional routes mounted via Server.Handle must coexist with
	// /healthz, /readyz, /metrics and inherit panic recovery.
	s := New(":0", nil, nil)
	s.Handle("/api/vtt/v1/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/vtt/v1/panic" {
			panic("mounted boom")
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("vtt-ok"))
	}))

	code, body := doRequest(t, s, "/api/vtt/v1/outbox/pending")
	if code != http.StatusAccepted || body != "vtt-ok" {
		t.Errorf("mounted route = %d %q, want 202 vtt-ok", code, body)
	}
	if hCode, _ := doRequest(t, s, "/healthz"); hCode != http.StatusOK {
		t.Errorf("healthz after mount = %d, want 200", hCode)
	}
	if pCode, _ := doRequest(t, s, "/api/vtt/v1/panic"); pCode != http.StatusInternalServerError {
		t.Errorf("panicking mounted route = %d, want 500", pCode)
	}
}

func TestMetricsRouteCardinalityBounded(t *testing.T) {
	// Prometheus HTTPRequests metrics must use bounded route patterns (r.Pattern,
	// or "unmatched" for 404s) rather than raw URL paths so parameterized routes
	// like /api/vtt/v1/outbox/{id}/ack and 404 scans cannot cause unbounded
	// CounterVec memory growth.
	s := New(":0", nil, nil)
	subMux := http.NewServeMux()
	subMux.HandleFunc("POST /api/vtt/v1/outbox/{id}/ack", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	s.Handle("/api/vtt/v1/", subMux)

	uuids := []string{
		"11111111-1111-1111-1111-111111111111",
		"22222222-2222-2222-2222-222222222222",
		"33333333-3333-3333-3333-333333333333",
	}
	for _, id := range uuids {
		req := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/outbox/"+id+"/ack", nil)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("ack %s status = %d, want 200", id, rec.Code)
		}
	}

	// Also exercise an unmatched 404 path containing a distinct UUID.
	unmatchedID := "44444444-4444-4444-4444-444444444444"
	if code, _ := doRequest(t, s, "/nope/"+unmatchedID); code != http.StatusNotFound {
		t.Fatalf("unmatched route status = %d, want 404", code)
	}

	code, body := doRequest(t, s, "/metrics")
	if code != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200", code)
	}
	for _, id := range append(uuids, unmatchedID) {
		if strings.Contains(body, id) {
			t.Errorf("/metrics leaked raw UUID %q in label", id)
		}
	}
	if !strings.Contains(body, `path="POST /api/vtt/v1/outbox/{id}/ack"`) {
		t.Errorf("/metrics missing bounded route pattern label for ack endpoint")
	}
	if !strings.Contains(body, `path="unmatched"`) {
		t.Errorf("/metrics missing bounded \"unmatched\" label for 404 path")
	}
}
