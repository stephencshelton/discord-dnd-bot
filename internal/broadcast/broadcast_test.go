package broadcast

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
)

// TestApprovalModeDefaultsToDMReview guarantees broadcasts never auto-publish
// unless the campaign pack explicitly sets approval_policies.broadcast = "auto".
func TestApprovalModeDefaultsToDMReview(t *testing.T) {
	if got := ApprovalMode(nil); got != campaignpack.ApprovalModeDMReview {
		t.Fatalf("ApprovalMode(nil) = %q, want %q", got, campaignpack.ApprovalModeDMReview)
	}
	if got := ApprovalMode(campaignpack.Default()); got != campaignpack.ApprovalModeDMReview {
		t.Fatalf("ApprovalMode(default) = %q, want %q", got, campaignpack.ApprovalModeDMReview)
	}
	autoPack := &campaignpack.Pack{
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{
			ApprovalKindBroadcast: campaignpack.ApprovalModeAuto,
		},
	}
	if got := ApprovalMode(autoPack); got != campaignpack.ApprovalModeAuto {
		t.Fatalf("ApprovalMode(auto) = %q, want %q", got, campaignpack.ApprovalModeAuto)
	}
}

// TestAssembleInputsSkipsDisabledFronts verifies modular input assembly skips
// front updates unless both the fronts module is enabled and
// pack.Broadcast.IncludeFronts is true, while keeping highlights/ledger clean.
func TestAssembleInputsSkipsDisabledFronts(t *testing.T) {
	packNoFronts := &campaignpack.Pack{
		Modules: map[string]bool{"fronts": false},
		Broadcast: &campaignpack.BroadcastSpec{
			IncludeFronts:       true,
			BackgroundTemplates: []string{"  Bells ring at dusk.  ", ""},
		},
	}
	b := AssembleInputs(
		packNoFronts,
		[]string{" Highlight 1 ", "   "},
		[]string{"Ledger A"},
		[]string{"Front X advanced"},
	)
	if len(b.HighlightExcerpts) != 1 || b.HighlightExcerpts[0] != "Highlight 1" {
		t.Errorf("unexpected highlights: %v", b.HighlightExcerpts)
	}
	if len(b.LedgerEntries) != 1 || b.LedgerEntries[0] != "Ledger A" {
		t.Errorf("unexpected ledger entries: %v", b.LedgerEntries)
	}
	if len(b.FrontUpdates) != 0 {
		t.Errorf("expected front updates skipped when module disabled, got %v", b.FrontUpdates)
	}
	if len(b.BackgroundTemplates) != 1 || b.BackgroundTemplates[0] != "Bells ring at dusk." {
		t.Errorf("unexpected background templates: %v", b.BackgroundTemplates)
	}

	packWithFronts := &campaignpack.Pack{
		Modules: map[string]bool{"fronts": true},
		Broadcast: &campaignpack.BroadcastSpec{
			IncludeFronts: true,
		},
	}
	b2 := AssembleInputs(packWithFronts, nil, nil, []string{"Front X advanced"})
	if len(b2.FrontUpdates) != 1 || b2.FrontUpdates[0] != "Front X advanced" {
		t.Errorf("expected front updates included when module enabled, got %v", b2.FrontUpdates)
	}
	if b2.IsEmpty() {
		t.Error("bundle with front updates should not be empty")
	}
}

// TestBuildProposalUsesLedgerKind verifies dm_review proposals use the built-in
// ledger proposal kind and broadcast entity kind so /review-session handles them.
func TestBuildProposalUsesLedgerKind(t *testing.T) {
	cid := uuid.New()
	p := BuildProposal(cid, "epoch-3", "crier", "Harbor Dispatch", "Quiet tides tonight.")
	if p.CampaignID != cid {
		t.Errorf("CampaignID mismatch")
	}
	if p.ProposalKind != proposals.KindLedger {
		t.Errorf("ProposalKind = %q, want %q", p.ProposalKind, proposals.KindLedger)
	}
	if p.EntityKind != EntityKindBroadcast {
		t.Errorf("EntityKind = %q, want %q", p.EntityKind, EntityKindBroadcast)
	}
	if p.Patch["description"] != "Quiet tides tonight." || p.Patch["window_key"] != "epoch-3" {
		t.Errorf("unexpected patch: %+v", p.Patch)
	}
}

// TestWebhookClientDeliverSignsAndRetries verifies the outbound webhook client
// emits the versioned JSON schema, attaches Bearer + HMAC-SHA256 headers when
// configured, retries transient 5xx responses, and does not retry 4xx errors.
func TestWebhookClientDeliverSignsAndRetries(t *testing.T) {
	const secret = "test-webhook-secret"
	var attempts atomic.Int32
	var gotAuth, gotSig string
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		body, _ := io.ReadAll(r.Body)
		gotAuth = r.Header.Get("Authorization")
		gotSig = r.Header.Get("X-Broadcast-Signature")
		gotBody = body
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	client := NewWebhookClient(srv.URL, secret, 2*time.Second, WithWebhookRetryDelay(0))
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	payload := WebhookPayload{
		Version:     WebhookVersion,
		CampaignID:  uuid.NewString(),
		BroadcastID: uuid.NewString(),
		Persona:     "Town Crier",
		Title:       "Harbor Dispatch",
		Text:        "Cargo arrived on schedule.",
		PublishedAt: now,
	}
	if err := client.Deliver(context.Background(), payload); err != nil {
		t.Fatalf("Deliver() unexpected error: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (1 retry after 502)", attempts.Load())
	}
	if gotAuth != "Bearer "+secret {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer "+secret)
	}
	if wantSig := SignPayload(gotBody, secret); gotSig != wantSig {
		t.Errorf("X-Broadcast-Signature = %q, want %q", gotSig, wantSig)
	}
	var decoded WebhookPayload
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("unmarshal webhook body: %v", err)
	}
	if decoded.Version != "v1" || decoded.Title != payload.Title || decoded.Text != payload.Text {
		t.Errorf("unexpected decoded payload: %+v", decoded)
	}
}

// TestWebhookClientDoesNotRetry4xxAndSanitizesURL verifies non-retryable 4xx
// responses stop on the first attempt and transport errors strip secret query
// parameters from the returned error string.
func TestWebhookClientDoesNotRetry4xxAndSanitizesURL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client := NewWebhookClient(srv.URL, "", 2*time.Second, WithWebhookRetryDelay(0))
	if err := client.Deliver(context.Background(), WebhookPayload{Title: "T", Text: "B"}); err == nil {
		t.Fatal("expected error on 401")
	}
	if hits.Load() != 1 {
		t.Errorf("401 should not retry; hits = %d, want 1", hits.Load())
	}

	// Transport error against a closed server with a secret query parameter.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	closedURL := closedSrv.URL + "/hook?token=super-secret-token"
	closedSrv.Close()

	c2 := NewWebhookClient(closedURL, "secret-header", time.Second, WithWebhookMaxAttempts(1))
	err := c2.Deliver(context.Background(), WebhookPayload{Title: "T", Text: "B"})
	if err == nil {
		t.Fatal("expected transport error against closed server")
	}
	sanitized := SanitizeError(err)
	if strings.Contains(sanitized, "super-secret-token") || strings.Contains(sanitized, "secret-header") {
		t.Errorf("SanitizeError leaked secret: %q", sanitized)
	}
}

// TestTruncateRunesPreservesUTF8 verifies rune-safe truncation never splits
// multi-byte UTF-8 characters.
func TestTruncateRunesPreservesUTF8(t *testing.T) {
	s := "héllo🌍world"
	if got := TruncateRunes(s, 6); got != "héllo🌍" {
		t.Errorf("TruncateRunes(%q, 6) = %q, want %q", s, got, "héllo🌍")
	}
}

// TestWebhookMalformedURLRedactsSecrets verifies malformed webhook URLs
// containing userinfo or query secrets never leak secrets via Deliver or
// SanitizeError (fallback "<invalid-url>" instead of raw URL).
func TestWebhookMalformedURLRedactsSecrets(t *testing.T) {
	malformed := "http://user:topsecret@bad host/hook?api_key=leakme"

	c := NewWebhookClient(malformed, "header-secret", time.Second, WithWebhookRetryDelay(0))
	err := c.Deliver(context.Background(), WebhookPayload{Title: "T", Text: "B"})
	if err == nil {
		t.Fatal("expected error for malformed webhook URL")
	}
	sanitized := SanitizeError(err)
	if strings.Contains(sanitized, "topsecret") || strings.Contains(sanitized, "leakme") || strings.Contains(sanitized, "header-secret") {
		t.Errorf("Deliver error leaked secret: %q", sanitized)
	}

	// Directly verify sanitizeURLError's fallback when url.Parse fails on uerr.URL.
	uerr := &url.Error{Op: "Post", URL: malformed, Err: errors.New("parse failure")}
	sanitizedURLErr := SanitizeError(uerr)
	if strings.Contains(sanitizedURLErr, "topsecret") || strings.Contains(sanitizedURLErr, "leakme") {
		t.Errorf("sanitizeURLError leaked secret from unparseable URL: %q", sanitizedURLErr)
	}
	if !strings.Contains(sanitizedURLErr, "<invalid-url>") {
		t.Errorf("expected <invalid-url> placeholder in %q", sanitizedURLErr)
	}
}

// TestWebhookUnsupportedSchemeFailsImmediately verifies non-http(s) URLs such
// as ftp:// fail on attempt 1 without retrying.
func TestWebhookUnsupportedSchemeFailsImmediately(t *testing.T) {
	c := NewWebhookClient("ftp://example.com/hook", "", time.Second, WithWebhookMaxAttempts(3), WithWebhookRetryDelay(time.Second))
	start := time.Now()
	err := c.Deliver(context.Background(), WebhookPayload{Title: "T", Text: "B"})
	if err == nil {
		t.Fatal("expected error for ftp:// webhook URL")
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Errorf("unsupported scheme retried instead of failing immediately (elapsed %v)", elapsed)
	}
}

// TestWebhookRejectsRedirectWithoutFollowing verifies 3xx redirects are never
// followed to a second target and fail immediately without retrying.
func TestWebhookRejectsRedirectWithoutFollowing(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	var redirectHits atomic.Int32
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		http.Redirect(w, r, targetSrv.URL+"/internal", http.StatusTemporaryRedirect)
	}))
	defer redirectSrv.Close()

	c := NewWebhookClient(redirectSrv.URL, "secret-token", 2*time.Second, WithWebhookMaxAttempts(3), WithWebhookRetryDelay(0))
	err := c.Deliver(context.Background(), WebhookPayload{Title: "T", Text: "B"})
	if err == nil {
		t.Fatal("expected error on 307 redirect")
	}
	if targetHits.Load() != 0 {
		t.Errorf("redirect target received %d requests, want 0", targetHits.Load())
	}
	if redirectHits.Load() != 1 {
		t.Errorf("redirect should not retry; primary server hits = %d, want 1", redirectHits.Load())
	}
}
