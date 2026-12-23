package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/broadcast"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// Fixed context bounds for generate_broadcast worker input assembly (not
// operational deployment knobs). Output token budget is NOT hardcoded here —
// it uses cfg.LiteLLM.RecapTokens(), which includes thinking headroom for
// reasoning models (AGENTS.md §3 rules 5 & 6).
const (
	// maxBroadcastHighlightSessions caps how many recent completed session notes
	// are scanned for Highlight Reel excerpts per broadcast window.
	maxBroadcastHighlightSessions = 3

	// maxBroadcastLedgerEntries caps how many campaign_ledger entries are passed
	// into a single broadcast prompt.
	maxBroadcastLedgerEntries = 10

	// maxBroadcastFrontTicks caps how many recent world_front_ticks are included
	// when both the fronts module and broadcast.include_fronts are enabled.
	maxBroadcastFrontTicks = 10
)

// broadcastStore is the minimal persistence surface needed by
// handleGenerateBroadcast. *db.Store satisfies it directly; abstracting it
// enables pure-Go unit tests for modular assembly, approval routing,
// idempotent replay, and webhook delivery without PostgreSQL.
type broadcastStore interface {
	GetBroadcastByWindow(ctx context.Context, campaignID uuid.UUID, windowKey string) (*db.Broadcast, error)
	LatestPublishedBroadcastTime(ctx context.Context, campaignID uuid.UUID) (*time.Time, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
	RecentCompletedNotesSince(ctx context.Context, campaignID uuid.UUID, since time.Time, limit int) ([]string, error)
	ListLedgerEntries(ctx context.Context, campaignID uuid.UUID, kind string, limit int) ([]db.LedgerEntry, error)
	ListLedgerEntriesSince(ctx context.Context, campaignID uuid.UUID, since time.Time, limit int) ([]db.LedgerEntry, error)
	ListWorldFrontTicksSince(ctx context.Context, campaignID uuid.UUID, since time.Time, limit int) ([]db.WorldFrontTick, error)
	RecordBroadcastResult(ctx context.Context, b db.Broadcast, proposal *db.StateProposal) (*db.Broadcast, bool, error)
	UpdateBroadcastWebhookStatus(ctx context.Context, id uuid.UUID, status, errMsg string) error
}

// broadcastWebhookDeliverer abstracts broadcast.WebhookClient.Deliver for unit tests.
type broadcastWebhookDeliverer interface {
	Deliver(ctx context.Context, payload broadcast.WebhookPayload) error
}

func (w *Worker) handleGenerateBroadcast(ctx context.Context, raw json.RawMessage) error {
	var webhook broadcastWebhookDeliverer
	if w.cfg != nil && strings.TrimSpace(w.cfg.Broadcast.WebhookURL) != "" {
		webhook = broadcast.NewWebhookClient(
			w.cfg.Broadcast.WebhookURL,
			w.cfg.Broadcast.WebhookSecret,
			w.cfg.Broadcast.WebhookTimeout(),
		)
	}
	return w.handleGenerateBroadcastWithDeps(ctx, w.store, webhook, w.postEventChunks, raw)
}

func (w *Worker) handleGenerateBroadcastWithDeps(
	ctx context.Context,
	store broadcastStore,
	webhook broadcastWebhookDeliverer,
	postFn func(channelID, content string),
	raw json.RawMessage,
) error {
	log := logging.FromContext(ctx, w.log)

	var p queue.GenerateBroadcastPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return queue.Permanent(fmt.Errorf("decode generate_broadcast payload: %w", err))
	}
	campaignID, err := uuid.Parse(strings.TrimSpace(p.CampaignID))
	if err != nil {
		return queue.Permanent(fmt.Errorf("invalid generate_broadcast campaign_id %q: %w", p.CampaignID, err))
	}
	windowKey := strings.TrimSpace(p.WindowKey)
	if windowKey == "" {
		return queue.Permanent(errors.New("invalid generate_broadcast payload: window_key is required"))
	}

	// Early idempotency guard: if any row for (campaign_id, window_key) is
	// already recorded (published, pending_review, rejected, failed, etc.),
	// skip without calling the LLM, posting to Discord, or firing the webhook.
	existing, err := store.GetBroadcastByWindow(ctx, campaignID, windowKey)
	if err == nil && existing != nil {
		log.Info("generate_broadcast already recorded; skipping duplicate delivery",
			"campaign", campaignID, "window_key", windowKey, "status", existing.Status)
		return nil
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf("check existing broadcast (%s, %s): %w", campaignID, windowKey, err)
	}

	camp, err := store.GetCampaign(ctx, campaignID)
	if errors.Is(err, db.ErrNotFound) || camp == nil {
		return queue.Permanent(fmt.Errorf("campaign %s not found", campaignID))
	}
	if err != nil {
		return fmt.Errorf("load campaign %s: %w", campaignID, err)
	}

	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return queue.Permanent(fmt.Errorf("parse campaign pack: %w", err))
	}

	windowSince, err := store.LatestPublishedBroadcastTime(ctx, campaignID)
	if err != nil {
		return fmt.Errorf("load latest published broadcast time: %w", err)
	}
	var since time.Time
	if windowSince != nil {
		since = *windowSince
	}

	highlights, err := loadBroadcastHighlights(ctx, store, campaignID, since)
	if err != nil {
		return fmt.Errorf("load broadcast highlights for campaign %s: %w", campaignID, err)
	}
	ledgerLines, err := loadBroadcastLedger(ctx, store, campaignID, since)
	if err != nil {
		return fmt.Errorf("load broadcast ledger for campaign %s: %w", campaignID, err)
	}
	var frontLines []string
	if pack.Broadcast != nil && pack.Broadcast.IncludeFronts && pack.ModuleEnabled("fronts") {
		frontLines, err = loadBroadcastFrontUpdates(ctx, store, campaignID, since)
		if err != nil {
			return fmt.Errorf("load broadcast front updates for campaign %s: %w", campaignID, err)
		}
	}

	bundle := broadcast.AssembleInputs(pack, highlights, ledgerLines, frontLines)
	if !p.Force && bundle.IsEmpty() {
		log.Info("generate_broadcast has no grounded inputs or templates; skipping",
			"campaign", campaignID, "window_key", windowKey)
		return nil
	}

	title := broadcast.ResolveTitle(pack)
	personaKey, persona := broadcast.ResolvePersona(pack)
	var personaName, personaInstructions, personaStyle string
	if persona != nil {
		personaName = persona.Name
		personaInstructions = persona.Instructions
		personaStyle = persona.Style
	}

	campCtx := loadCampaignContext(ctx, store, camp, log)
	sysPrompt := prompts.ApplyTuning(
		prompts.BroadcastSystem(personaName, personaInstructions, personaStyle, title),
		packVoiceStyle(pack), "",
	)
	userPrompt := prompts.BroadcastUser(
		camp.Name, title,
		bundle.HighlightExcerpts,
		bundle.LedgerEntries,
		bundle.FrontUpdates,
		bundle.BackgroundTemplates,
		campCtx,
	)

	chatRes, err := w.ai.Chat(ctx, w.cfg.LiteLLM.Recap(), []litellm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userPrompt},
	}, w.cfg.LiteLLM.RecapTokens())
	if err != nil {
		return fmt.Errorf("generate broadcast for campaign %s (%s): %w", campaignID, windowKey, err)
	}
	content := markEventTruncated(strings.TrimSpace(chatRes.Content), chatRes.Truncated)

	approvalMode := broadcast.ApprovalMode(pack)
	if approvalMode == campaignpack.ApprovalModeDMReview {
		prop := broadcast.BuildProposal(campaignID, windowKey, personaKey, title, content)
		row := db.Broadcast{
			CampaignID:    campaignID,
			WindowKey:     windowKey,
			PersonaKey:    personaKey,
			Title:         title,
			Content:       content,
			Status:        broadcast.StatusPendingReview,
			WebhookStatus: broadcast.WebhookStatusSkipped,
			WindowSince:   windowSince,
		}
		recorded, inserted, err := store.RecordBroadcastResult(ctx, row, &prop)
		if err != nil {
			return fmt.Errorf("record pending_review broadcast (%s, %s): %w", campaignID, windowKey, err)
		}
		if !inserted {
			log.Info("generate_broadcast committed concurrently; skipping duplicate",
				"campaign", campaignID, "window_key", windowKey)
			return nil
		}
		log.Info("broadcast queued for DM review",
			"campaign", campaignID, "broadcast_id", recorded.ID, "window_key", windowKey)
		return nil
	}

	// Auto-publish mode: commit broadcast atomically first so concurrent
	// duplicate deliveries never double-post to Discord or double-fire webhooks.
	publishedAt := time.Now().UTC()
	targetChannel := resolveBroadcastChannel(p.ChannelID, pack)
	row := db.Broadcast{
		CampaignID:       campaignID,
		WindowKey:        windowKey,
		PersonaKey:       personaKey,
		Title:            title,
		Content:          content,
		Status:           broadcast.StatusPublished,
		DiscordChannelID: targetChannel,
		WebhookStatus:    broadcast.WebhookStatusSkipped,
		WindowSince:      windowSince,
		PublishedAt:      &publishedAt,
	}
	recorded, inserted, err := store.RecordBroadcastResult(ctx, row, nil)
	if err != nil {
		return fmt.Errorf("record published broadcast (%s, %s): %w", campaignID, windowKey, err)
	}
	if !inserted {
		log.Info("generate_broadcast committed concurrently; skipping duplicate publish",
			"campaign", campaignID, "window_key", windowKey)
		return nil
	}

	if postFn != nil && targetChannel != "" {
		postFn(targetChannel, formatBroadcastDiscordMessage(title, personaName, content))
	}

	if webhook != nil {
		payload := broadcast.WebhookPayload{
			Version:     broadcast.WebhookVersion,
			CampaignID:  campaignID.String(),
			BroadcastID: recorded.ID.String(),
			Persona:     personaName,
			Title:       title,
			Text:        content,
			PublishedAt: publishedAt,
		}
		if derr := webhook.Deliver(ctx, payload); derr != nil {
			safeErr := broadcast.SanitizeError(derr)
			log.Warn("broadcast outbound webhook delivery failed",
				"campaign", campaignID, "broadcast_id", recorded.ID, "window_key", windowKey, "err", safeErr)
			if uerr := store.UpdateBroadcastWebhookStatus(ctx, recorded.ID, broadcast.WebhookStatusFailed, safeErr); uerr != nil {
				log.Error("update broadcast webhook failed status", "broadcast_id", recorded.ID, "err", uerr)
			}
		} else {
			if uerr := store.UpdateBroadcastWebhookStatus(ctx, recorded.ID, broadcast.WebhookStatusDelivered, ""); uerr != nil {
				log.Error("update broadcast webhook delivered status", "broadcast_id", recorded.ID, "err", uerr)
			}
		}
	}

	log.Info("broadcast published",
		"campaign", campaignID, "broadcast_id", recorded.ID, "window_key", windowKey, "channel_id", targetChannel)
	return nil
}

func loadBroadcastHighlights(ctx context.Context, store broadcastStore, campaignID uuid.UUID, since time.Time) ([]string, error) {
	notes, err := store.RecentCompletedNotesSince(ctx, campaignID, since, maxBroadcastHighlightSessions)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range notes {
		if reel := extractHighlightReel(n); reel != "" {
			out = append(out, broadcast.TruncateRunes(reel, maxHighlightExcerptRunes))
		}
	}
	return out, nil
}

func loadBroadcastLedger(ctx context.Context, store broadcastStore, campaignID uuid.UUID, since time.Time) ([]string, error) {
	var (
		entries []db.LedgerEntry
		err     error
	)
	if since.IsZero() {
		entries, err = store.ListLedgerEntries(ctx, campaignID, "", maxBroadcastLedgerEntries)
	} else {
		entries, err = store.ListLedgerEntriesSince(ctx, campaignID, since, maxBroadcastLedgerEntries)
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, fmt.Sprintf("%s: %s", e.Title, e.Summary))
	}
	return out, nil
}

func loadBroadcastFrontUpdates(ctx context.Context, store broadcastStore, campaignID uuid.UUID, since time.Time) ([]string, error) {
	ticks, err := store.ListWorldFrontTicksSince(ctx, campaignID, since, maxBroadcastFrontTicks)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ticks))
	for _, t := range ticks {
		if s := strings.TrimSpace(t.Summary); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func resolveBroadcastChannel(payloadChannel string, pack *campaignpack.Pack) string {
	if pack != nil {
		if ch := strings.TrimSpace(pack.Channels.BroadcastChannelID); ch != "" {
			return ch
		}
	}
	return strings.TrimSpace(payloadChannel)
}

func formatBroadcastDiscordMessage(title, personaName, content string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "📡 **%s**", title)
	if strings.TrimSpace(personaName) != "" {
		fmt.Fprintf(&b, " — _%s_", personaName)
	}
	b.WriteString("\n\n")
	b.WriteString(content)
	return b.String()
}
