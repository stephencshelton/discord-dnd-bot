// Package broadcast implements the RPG-system-agnostic scheduled in-world
// broadcast generator core (#51): modular input assembly, approval-policy
// routing, proposal construction, and a bounded, versioned outbound webhook
// client. Zero setting-specific flavor lives here; campaigns configure their
// own persona, title, schedule, and background templates in the campaign pack.
package broadcast

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
)

// Broadcast routing, payload, and webhook retry constants (protocol/safety
// bounds, not operational deployment knobs — timeouts come from BroadcastConfig).
const (
	// ApprovalKindBroadcast is the campaignpack.ApprovalPolicies key controlling
	// whether generated broadcasts require DM approval (default: dm_review) or
	// publish directly to Discord and any configured outbound webhook.
	ApprovalKindBroadcast = "broadcast"

	// ProposalKindBroadcast uses the built-in ledger proposal kind so
	// /review-session can approve or reject queued broadcasts directly.
	ProposalKindBroadcast = proposals.KindLedger

	// EntityKindBroadcast identifies broadcast draft proposals in state_proposals.
	EntityKindBroadcast = db.WorldEntityKind("broadcast")

	// StatusPending is the initial broadcast status before generation completes.
	StatusPending = "pending"
	// StatusPendingReview indicates a generated broadcast awaiting DM approval.
	StatusPendingReview = "pending_review"
	// StatusPublished indicates a broadcast posted to Discord (and dispatched to
	// any configured outbound webhook).
	StatusPublished = "published"
	// StatusFailed indicates a terminal generation failure.
	StatusFailed = "failed"
	// StatusRejected indicates a DM rejected the broadcast proposal.
	StatusRejected = "rejected"

	// WebhookStatusSkipped indicates no outbound webhook URL was configured or
	// the broadcast has not been published yet.
	WebhookStatusSkipped = "skipped"
	// WebhookStatusDelivered indicates the outbound webhook returned HTTP 2xx.
	WebhookStatusDelivered = "delivered"
	// WebhookStatusFailed indicates all bounded outbound webhook attempts failed.
	WebhookStatusFailed = "failed"

	// WebhookVersion is the wire schema version sent in WebhookPayload.Version.
	WebhookVersion = "v1"

	// MaxWebhookErrorRunes caps stored webhook_error strings so a noisy receiver
	// cannot bloat PostgreSQL rows.
	MaxWebhookErrorRunes = 500

	// defaultWebhookMaxAttempts bounds outbound webhook retries on transient
	// transport or HTTP 5xx/429 responses.
	defaultWebhookMaxAttempts = 3

	// defaultWebhookRetryDelay is the base linear backoff between retryable
	// webhook attempts.
	defaultWebhookRetryDelay = 250 * time.Millisecond

	// defaultWebhookTimeoutFallback is used when a caller constructs a client
	// with a non-positive timeout (matches config.BroadcastConfig default).
	defaultWebhookTimeoutFallback = 10 * time.Second

	// maxWebhookResponseBodyBytes caps how much of a webhook response body is
	// drained so connections can be reused without risking unbounded reads.
	maxWebhookResponseBodyBytes = 4096

	// broadcastProposalConfidence marks generated broadcast drafts as full
	// confidence (1.0) in state_proposals.
	broadcastProposalConfidence = 1.0
)

// ApprovalMode resolves the campaign's approval policy for broadcasts,
// defaulting to dm_review so nothing publishes automatically unless opted in.
func ApprovalMode(pack *campaignpack.Pack) campaignpack.ApprovalMode {
	return pack.ApprovalModeFor(ApprovalKindBroadcast, campaignpack.ApprovalModeDMReview)
}

// WindowKey returns the canonical idempotency key for a monotonically
// allocated broadcast window epoch.
func WindowKey(epoch int64) string {
	return fmt.Sprintf("epoch-%d", epoch)
}

// InputBundle holds the modular grounded inputs assembled for one broadcast
// generation run. Disabled or empty subsystems are omitted cleanly.
type InputBundle struct {
	HighlightExcerpts   []string
	LedgerEntries       []string
	FrontUpdates        []string
	BackgroundTemplates []string
}

// IsEmpty reports whether no grounded inputs or background templates are
// available for generation.
func (b InputBundle) IsEmpty() bool {
	return len(b.HighlightExcerpts) == 0 &&
		len(b.LedgerEntries) == 0 &&
		len(b.FrontUpdates) == 0 &&
		len(b.BackgroundTemplates) == 0
}

// AssembleInputs normalizes modular broadcast inputs and cleanly drops disabled
// or empty subsystems. Front updates are included only when both the campaign
// pack's fronts module is enabled and pack.Broadcast.IncludeFronts is true.
func AssembleInputs(
	pack *campaignpack.Pack,
	highlights []string,
	ledgerEntries []string,
	frontUpdates []string,
) InputBundle {
	bundle := InputBundle{
		HighlightExcerpts: cleanLines(highlights),
		LedgerEntries:     cleanLines(ledgerEntries),
	}
	if pack != nil && pack.Broadcast != nil {
		if pack.Broadcast.IncludeFronts && pack.ModuleEnabled("fronts") {
			bundle.FrontUpdates = cleanLines(frontUpdates)
		}
		bundle.BackgroundTemplates = cleanLines(pack.Broadcast.BackgroundTemplates)
	}
	return bundle
}

// ResolveTitle returns the configured broadcast title from pack, falling back
// to a generic default when unset.
func ResolveTitle(pack *campaignpack.Pack) string {
	if pack != nil && pack.Broadcast != nil {
		if t := strings.TrimSpace(pack.Broadcast.Title); t != "" {
			return t
		}
	}
	return "Campaign Broadcast"
}

// ResolvePersona looks up the optional broadcast persona declared in pack.
func ResolvePersona(pack *campaignpack.Pack) (key string, persona *campaignpack.Persona) {
	if pack == nil || pack.Broadcast == nil {
		return "", nil
	}
	k := strings.TrimSpace(pack.Broadcast.PersonaKey)
	if k == "" {
		return "", nil
	}
	if p, ok := pack.Personas[k]; ok {
		cp := p
		return k, &cp
	}
	return k, nil
}

// BuildProposal builds the state_proposals row queued for DM review when a
// campaign's broadcast approval mode is dm_review.
func BuildProposal(campaignID uuid.UUID, windowKey, personaKey, title, content string) db.StateProposal {
	name := strings.TrimSpace(title)
	if name == "" {
		name = "Campaign Broadcast"
	}
	return db.StateProposal{
		CampaignID:   campaignID,
		ProposalKind: ProposalKindBroadcast,
		Action:       db.ActionCreateEntity,
		EntityKind:   EntityKindBroadcast,
		EntityName:   name,
		Patch: map[string]any{
			"description": content,
			"window_key":  windowKey,
			"persona_key": personaKey,
		},
		Explanation: fmt.Sprintf("Scheduled in-world broadcast draft (%s) awaiting DM review.", windowKey),
		Evidence:    fmt.Sprintf("window_key=%s", windowKey),
		Confidence:  broadcastProposalConfidence,
		Status:      db.ProposalPending,
	}
}

// WebhookPayload is the versioned JSON payload sent to an optional external
// receiver (e.g. a TTS/voice/stream bridge) when a broadcast is published.
type WebhookPayload struct {
	Version     string    `json:"version"`
	CampaignID  string    `json:"campaign_id"`
	BroadcastID string    `json:"broadcast_id"`
	Persona     string    `json:"persona,omitempty"`
	Title       string    `json:"title"`
	Text        string    `json:"text"`
	PublishedAt time.Time `json:"published_at"`
}

// WebhookOption configures optional test/runtime overrides on WebhookClient.
type WebhookOption func(*WebhookClient)

// WithWebhookRetryDelay overrides the backoff delay between retryable webhook
// attempts (primarily so unit tests run immediately).
func WithWebhookRetryDelay(d time.Duration) WebhookOption {
	return func(c *WebhookClient) {
		if d >= 0 {
			c.retryDelay = d
		}
	}
}

// WithWebhookMaxAttempts overrides the maximum number of delivery attempts.
func WithWebhookMaxAttempts(n int) WebhookOption {
	return func(c *WebhookClient) {
		if n > 0 {
			c.maxAttempts = n
		}
	}
}

// WebhookClient delivers versioned WebhookPayload JSON documents over HTTP
// with bounded timeouts, optional Bearer + HMAC-SHA256 authentication, and
// bounded retries on 5xx/429/transport errors.
type WebhookClient struct {
	endpoint    string
	secret      string
	httpClient  *http.Client
	maxAttempts int
	retryDelay  time.Duration
}

// NewWebhookClient constructs a bounded outbound webhook client.
func NewWebhookClient(rawURL, secret string, timeout time.Duration, opts ...WebhookOption) *WebhookClient {
	if timeout <= 0 {
		timeout = defaultWebhookTimeoutFallback
	}
	c := &WebhookClient{
		endpoint: strings.TrimSpace(rawURL),
		secret:   strings.TrimSpace(secret),
		httpClient: &http.Client{
			Timeout: timeout,
			// Never follow HTTP redirects: prevents a compromised or misconfigured
			// receiver from redirecting the worker (and its Authorization header)
			// to an internal or unintended host.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		maxAttempts: defaultWebhookMaxAttempts,
		retryDelay:  defaultWebhookRetryDelay,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// SignPayload returns the hex-encoded HMAC-SHA256 signature header value
// ("sha256=<hex>") for body using secret.
func SignPayload(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Deliver posts payload to the configured webhook endpoint. Returns nil on HTTP
// 2xx. Rejects invalid URLs (non-http/https scheme or empty host) and 3xx/4xx
// responses immediately without retrying. Retries up to maxAttempts on
// transport errors, HTTP 429, or HTTP 5xx. Returned errors never expose the
// webhook secret or secret-bearing query/userinfo URL components.
func (c *WebhookClient) Deliver(ctx context.Context, payload WebhookPayload) error {
	if c == nil || c.endpoint == "" {
		return nil
	}
	if err := validateWebhookURL(c.endpoint); err != nil {
		return err
	}
	if payload.Version == "" {
		payload.Version = WebhookVersion
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal broadcast webhook payload: %w", err)
	}

	var lastErr error
	for attempt := 1; attempt <= c.maxAttempts; attempt++ {
		if attempt > 1 && c.retryDelay > 0 {
			timer := time.NewTimer(c.retryDelay * time.Duration(attempt-1))
			select {
			case <-ctx.Done():
				timer.Stop()
				return fmt.Errorf("broadcast webhook cancelled before retry: %w", ctx.Err())
			case <-timer.C:
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("build broadcast webhook request: %w", sanitizeURLError(err))
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "discord-dnd-bot-broadcast/1")
		if c.secret != "" {
			req.Header.Set("Authorization", "Bearer "+c.secret)
			req.Header.Set("X-Broadcast-Signature", SignPayload(body, c.secret))
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("broadcast webhook request failed: %w", sanitizeURLError(err))
			if ctx.Err() != nil {
				return lastErr
			}
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxWebhookResponseBodyBytes))
		_ = resp.Body.Close()

		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			return nil
		}
		lastErr = fmt.Errorf("broadcast webhook returned HTTP %d", resp.StatusCode)
		if resp.StatusCode < http.StatusInternalServerError && resp.StatusCode != http.StatusTooManyRequests {
			return lastErr
		}
	}
	return lastErr
}

// SanitizeError returns a safe, bounded error string suitable for storing in
// broadcasts.webhook_error or structured logs, stripping any secret-bearing
// URL query parameters, fragments, or userinfo.
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return TruncateRunes(sanitizeURLError(err).Error(), MaxWebhookErrorRunes)
}

// TruncateRunes trims s to at most maxRunes Unicode runes without splitting a
// multi-byte UTF-8 sequence.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func validateWebhookURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("invalid broadcast webhook URL: malformed URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("invalid broadcast webhook URL: unsupported scheme %q (want http or https)", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("invalid broadcast webhook URL: host is required")
	}
	return nil
}

func sanitizeURLError(err error) error {
	var uerr *url.Error
	if !errors.As(err, &uerr) {
		return err
	}
	clean := "<invalid-url>"
	if parsed, perr := url.Parse(uerr.URL); perr == nil {
		parsed.RawQuery = ""
		parsed.Fragment = ""
		parsed.User = nil
		clean = parsed.String()
	}
	return fmt.Errorf("%s %s: %w", uerr.Op, clean, uerr.Err)
}

func cleanLines(in []string) []string {
	var out []string
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
