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

// Fixed context bounds for previously_on worker input assembly (not operational
// deployment knobs). Output token budget uses cfg.LiteLLM.RecapTokens() so
// reasoning models retain thinking headroom (AGENTS.md §3 rules 5 & 6).
const (
	// maxPreviouslyOnFrontTicks caps how many off-screen front ticks since the
	// last session are included in the "While You Were Away" input.
	maxPreviouslyOnFrontTicks = 10

	// maxPreviouslyOnAsyncEvents caps how many recent async events are scanned
	// for completed between-session outcomes.
	maxPreviouslyOnAsyncEvents = 15

	// maxPreviouslyOnLedgerEntries caps how many campaign_ledger entries since
	// the last session are included in the between-session rollup.
	maxPreviouslyOnLedgerEntries = 10

	// maxPreviouslyOnHooks caps how many open hooks/quests are passed into the
	// "Open Hooks & Next Steps" prompt section.
	maxPreviouslyOnHooks = 8

	// previouslyOnIdempotencyTTL bounds how long a claimed IdempotencyKey stays
	// reserved in Redis (72h comfortably covers a T-24h pre-session window and
	// any retry backlog while expiring well before next week's session).
	previouslyOnIdempotencyTTL = 72 * time.Hour

	// previouslyOnNoSessionsReply is shown only when a DM explicitly triggers
	// /broadcast previously-on for a campaign with zero completed sessions.
	previouslyOnNoSessionsReply = "No recorded sessions yet for this campaign."
)

// previouslyOnStore is the narrow persistence surface needed by
// handlePreviouslyOn. *db.Store satisfies it directly; abstracting it enables
// pure-Go unit tests without PostgreSQL.
type previouslyOnStore interface {
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
	ListSessionsByStatusForCampaign(ctx context.Context, campaignID uuid.UUID, status string, limit int) ([]db.Session, error)
	GetSession(ctx context.Context, id uuid.UUID) (*db.Session, error)
	ListWorldFronts(ctx context.Context, campaignID uuid.UUID) ([]db.WorldFront, error)
	ListWorldFrontTicksSince(ctx context.Context, campaignID uuid.UUID, since time.Time, limit int) ([]db.WorldFrontTick, error)
	ListAsyncEvents(ctx context.Context, campaignID uuid.UUID, userID string, limit int) ([]db.AsyncEvent, error)
	ListLedgerEntriesSince(ctx context.Context, campaignID uuid.UUID, since time.Time, limit int) ([]db.LedgerEntry, error)
	ListWorldEntities(ctx context.Context, campaignID uuid.UUID, kind db.WorldEntityKind) ([]db.WorldEntity, error)
}

// previouslyOnChatClient is the narrow slice of *litellm.Client needed for
// generating the "Previously On…" digest.
type previouslyOnChatClient interface {
	Chat(ctx context.Context, model string, messages []litellm.Message, maxTokens int) (litellm.ChatResult, error)
}

// previouslyOnQueue is the narrow slice of *queue.Queue needed for idempotency
// deduplication and optional episode title card enqueueing.
type previouslyOnQueue interface {
	Enqueue(ctx context.Context, jobType queue.JobType, payload any) error
	ClaimIdempotencyKey(ctx context.Context, key string, ttl time.Duration) (bool, error)
	ReleaseIdempotencyKey(ctx context.Context, key string) error
}

func previouslyOnQueueOrNil(q *queue.Queue) previouslyOnQueue {
	if q == nil {
		return nil
	}
	return q
}

func previouslyOnChatOrNil(ai *litellm.Client) previouslyOnChatClient {
	if ai == nil {
		return nil
	}
	return ai
}

func (w *Worker) handlePreviouslyOn(ctx context.Context, raw json.RawMessage) error {
	imageEnabled := w.ai != nil && w.cfg != nil && strings.TrimSpace(w.cfg.LiteLLM.ImageModel) != ""
	return w.handlePreviouslyOnWithDeps(
		ctx,
		w.store,
		previouslyOnChatOrNil(w.ai),
		previouslyOnQueueOrNil(w.queue),
		imageEnabled,
		w.postEventChunks,
		raw,
	)
}

func (w *Worker) handlePreviouslyOnWithDeps(
	ctx context.Context,
	store previouslyOnStore,
	chatAI previouslyOnChatClient,
	q previouslyOnQueue,
	imageEnabled bool,
	postFn func(channelID, content string),
	raw json.RawMessage,
) error {
	log := logging.FromContext(ctx, w.log)

	var p queue.PreviouslyOnPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return queue.Permanent(fmt.Errorf("decode previously_on payload: %w", err))
	}
	p.GuildID = strings.TrimSpace(p.GuildID)
	p.ChannelID = strings.TrimSpace(p.ChannelID)
	p.RequestedBy = strings.TrimSpace(p.RequestedBy)
	p.IdempotencyKey = strings.TrimSpace(p.IdempotencyKey)

	if p.GuildID == "" || p.ChannelID == "" {
		return queue.Permanent(errors.New("invalid previously_on payload: guild_id and channel_id are required"))
	}
	campaignID, err := uuid.Parse(strings.TrimSpace(p.CampaignID))
	if err != nil {
		return queue.Permanent(fmt.Errorf("invalid previously_on campaign_id %q: %w", p.CampaignID, err))
	}

	camp, err := store.GetCampaign(ctx, campaignID)
	if errors.Is(err, db.ErrNotFound) || camp == nil {
		return queue.Permanent(fmt.Errorf("campaign %s not found", campaignID))
	}
	if err != nil {
		return fmt.Errorf("load campaign %s: %w", campaignID, err)
	}
	if camp.GuildID != p.GuildID {
		return queue.Permanent(fmt.Errorf("campaign %s belongs to guild %q, not %q", campaignID, camp.GuildID, p.GuildID))
	}

	// Idempotency guard: prevent duplicate posts under at-least-once Redis
	// delivery or repeated scheduled triggers for the same session window.
	claimedIdem := false
	if p.IdempotencyKey != "" && q != nil {
		claimed, cerr := q.ClaimIdempotencyKey(ctx, p.IdempotencyKey, previouslyOnIdempotencyTTL)
		if cerr != nil {
			return fmt.Errorf("claim previously_on idempotency key %q: %w", p.IdempotencyKey, cerr)
		}
		if !claimed {
			log.Info("previously_on already processed; skipping duplicate delivery",
				"campaign", campaignID, "idempotency_key", p.IdempotencyKey)
			return nil
		}
		claimedIdem = true
	}
	releaseOnRetryable := func(retErr error) error {
		if claimedIdem && retErr != nil && !queue.IsPermanent(retErr) && q != nil {
			if rerr := q.ReleaseIdempotencyKey(ctx, p.IdempotencyKey); rerr != nil {
				log.Warn("release previously_on idempotency key after retryable error failed",
					"idempotency_key", p.IdempotencyKey, "err", rerr)
			}
		}
		return retErr
	}

	sessions, err := store.ListSessionsByStatusForCampaign(ctx, campaignID, "complete", 1)
	if err != nil {
		return releaseOnRetryable(fmt.Errorf("list completed sessions for campaign %s: %w", campaignID, err))
	}
	if len(sessions) == 0 {
		if p.RequestedBy != "" && postFn != nil {
			postFn(p.ChannelID, previouslyOnNoSessionsReply)
		} else {
			log.Info("previously_on skipped: campaign has no completed sessions yet", "campaign", campaignID)
		}
		return nil
	}

	latestSess, err := store.GetSession(ctx, sessions[0].ID)
	if err != nil {
		return releaseOnRetryable(fmt.Errorf("load latest session %s: %w", sessions[0].ID, err))
	}
	if latestSess == nil || strings.TrimSpace(latestSess.Notes) == "" {
		if p.RequestedBy != "" && postFn != nil {
			postFn(p.ChannelID, previouslyOnNoSessionsReply)
		} else {
			log.Info("previously_on skipped: latest session has no notes", "campaign", campaignID, "session", sessions[0].ID)
		}
		return nil
	}

	since := latestSess.StartedAt
	if latestSess.EndedAt != nil && !latestSess.EndedAt.IsZero() {
		since = *latestSess.EndedAt
	}

	// Best-effort campaign pack parsing for optional broadcast/prompt flavor.
	var pack *campaignpack.Pack
	var broadcastTitle, personaName, personaStyle string
	if parsed, perr := campaignpack.Parse(camp.Config); perr != nil {
		log.Warn("previously_on: parse campaign pack failed; using defaults", "campaign", campaignID, "err", perr)
	} else if parsed != nil {
		pack = parsed
		if pack.Broadcast != nil {
			broadcastTitle = broadcast.ResolveTitle(pack)
			_, persona := broadcast.ResolvePersona(pack)
			if persona != nil {
				personaName = persona.Name
				personaStyle = persona.Style
			}
		}
	}

	// Gather between-session activity since the last session ended.
	activeFronts, frontTicks, completedEvents, ledgerHighlights, openHooks := loadPreviouslyOnContext(ctx, store, campaignID, since, log)

	wantTitleCard := p.IncludeArt && imageEnabled && q != nil
	sysPrompt := prompts.ApplyTuning(
		prompts.PreviouslyOnSystem(broadcastTitle, personaName, personaStyle, wantTitleCard),
		packVoiceStyle(pack), "",
	)
	userPrompt := prompts.PreviouslyOnUser(prompts.PreviouslyOnInput{
		CampaignName:           camp.Name,
		System:                 camp.System,
		LastSessionDate:        latestSess.StartedAt.UTC().Format("2006-01-02"),
		LastSessionNotes:       latestSess.Notes,
		ActiveFronts:           activeFronts,
		FrontTicks:             frontTicks,
		CompletedEvents:        completedEvents,
		LedgerHighlights:       ledgerHighlights,
		OpenHooks:              openHooks,
		CampaignContext:        loadCampaignContext(ctx, store, camp, log),
		IncludeTitleCardPrompt: wantTitleCard,
	})

	if chatAI == nil {
		return releaseOnRetryable(errors.New("previously_on: chat AI client is not configured"))
	}
	res, err := chatAI.Chat(ctx, w.cfg.LiteLLM.Recap(), []litellm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userPrompt},
	}, w.cfg.LiteLLM.RecapTokens())
	if err != nil {
		return releaseOnRetryable(fmt.Errorf("generate previously_on digest for campaign %s: %w", campaignID, err))
	}

	digest, titleCardPrompt := prompts.ParsePreviouslyOnOutput(res.Content)
	digest = markEventTruncated(digest, res.Truncated)
	if digest == "" {
		return releaseOnRetryable(fmt.Errorf("previously_on model returned empty digest for campaign %s", campaignID))
	}

	if postFn != nil {
		postFn(p.ChannelID, formatPreviouslyOnMessage(camp.Name, digest))
	}

	// Optionally enqueue one multimodal episode title card using the campaign's
	// style and stored /portrait references (applied automatically when
	// CampaignID is set on GenerateArtPayload).
	if wantTitleCard && titleCardPrompt != "" {
		artPayload := queue.GenerateArtPayload{
			GuildID:    p.GuildID,
			ChannelID:  p.ChannelID,
			UserID:     p.RequestedBy,
			CampaignID: camp.ID.String(),
			Prompt:     titleCardPrompt,
		}
		if aerr := q.Enqueue(ctx, queue.JobGenerateArt, artPayload); aerr != nil {
			// Digest is already posted; log rather than retrying the whole digest.
			log.Warn("previously_on: enqueue episode title card art failed",
				"campaign", campaignID, "channel", p.ChannelID, "err", aerr)
		} else {
			log.Info("previously_on: enqueued episode title card art",
				"campaign", campaignID, "channel", p.ChannelID)
		}
	}

	log.Info("previously_on digest posted",
		"campaign", campaignID, "guild", p.GuildID, "channel", p.ChannelID,
		"include_art", p.IncludeArt, "title_card_queued", wantTitleCard && titleCardPrompt != "")
	return nil
}

func loadPreviouslyOnContext(
	ctx context.Context,
	store previouslyOnStore,
	campaignID uuid.UUID,
	since time.Time,
	log interface{ Warn(msg string, args ...any) },
) (activeFronts, frontTicks, completedEvents, ledgerHighlights, openHooks []string) {
	if fronts, err := store.ListWorldFronts(ctx, campaignID); err != nil {
		log.Warn("previously_on: list world fronts failed", "campaign", campaignID, "err", err)
	} else {
		for _, f := range fronts {
			if strings.EqualFold(f.Status, "completed") {
				continue
			}
			line := fmt.Sprintf("%s [%d/%d] (%s)", f.Name, f.Progress, f.MaxProgress, f.Status)
			if g := strings.TrimSpace(f.Goal); g != "" {
				line += " — " + g
			}
			activeFronts = append(activeFronts, line)
		}
	}

	if ticks, err := store.ListWorldFrontTicksSince(ctx, campaignID, since, maxPreviouslyOnFrontTicks); err != nil {
		log.Warn("previously_on: list world front ticks failed", "campaign", campaignID, "err", err)
	} else {
		for _, t := range ticks {
			if s := strings.TrimSpace(t.Summary); s != "" {
				frontTicks = append(frontTicks, s)
			}
		}
	}

	if events, err := store.ListAsyncEvents(ctx, campaignID, "", maxPreviouslyOnAsyncEvents); err != nil {
		log.Warn("previously_on: list async events failed", "campaign", campaignID, "err", err)
	} else {
		for _, ev := range events {
			if ev.Status != "completed" {
				continue
			}
			ts := ev.UpdatedAt
			if ev.CompletedAt != nil && !ev.CompletedAt.IsZero() {
				ts = *ev.CompletedAt
			}
			if !since.IsZero() && !ts.After(since) {
				continue
			}
			completedEvents = append(completedEvents, formatCompletedAsyncEvent(ev))
		}
	}

	if entries, err := store.ListLedgerEntriesSince(ctx, campaignID, since, maxPreviouslyOnLedgerEntries); err != nil {
		log.Warn("previously_on: list ledger entries failed", "campaign", campaignID, "err", err)
	} else {
		for _, e := range entries {
			title := strings.TrimSpace(e.Title)
			summary := strings.TrimSpace(e.Summary)
			switch {
			case title != "" && summary != "":
				ledgerHighlights = append(ledgerHighlights, fmt.Sprintf("[%s] %s: %s", e.Kind, title, summary))
			case title != "":
				ledgerHighlights = append(ledgerHighlights, fmt.Sprintf("[%s] %s", e.Kind, title))
			case summary != "":
				ledgerHighlights = append(ledgerHighlights, fmt.Sprintf("[%s] %s", e.Kind, summary))
			}
		}
	}

	for _, kind := range []db.WorldEntityKind{db.KindHook, db.KindQuest} {
		ents, err := store.ListWorldEntities(ctx, campaignID, kind)
		if err != nil {
			log.Warn("previously_on: list world entities failed", "campaign", campaignID, "kind", kind, "err", err)
			continue
		}
		for _, ent := range ents {
			if len(openHooks) >= maxPreviouslyOnHooks {
				break
			}
			name := strings.TrimSpace(ent.Name)
			desc := strings.TrimSpace(ent.Description)
			if name == "" {
				continue
			}
			if desc != "" {
				openHooks = append(openHooks, fmt.Sprintf("[%s] %s — %s", kind, name, desc))
			} else {
				openHooks = append(openHooks, fmt.Sprintf("[%s] %s", kind, name))
			}
		}
	}

	return activeFronts, frontTicks, completedEvents, ledgerHighlights, openHooks
}

func formatCompletedAsyncEvent(ev db.AsyncEvent) string {
	label := strings.TrimSpace(ev.EventTypeKey)
	if label == "" {
		label = "async_event"
	}
	if outcome, ok := ev.State["outcome_summary"].(string); ok && strings.TrimSpace(outcome) != "" {
		return fmt.Sprintf("%s: %s", label, strings.TrimSpace(outcome))
	}
	if summary, ok := ev.State["summary"].(string); ok && strings.TrimSpace(summary) != "" {
		return fmt.Sprintf("%s: %s", label, strings.TrimSpace(summary))
	}
	return fmt.Sprintf("%s (completed by <@%s>)", label, ev.UserID)
}

func formatPreviouslyOnMessage(campaignName, digest string) string {
	return fmt.Sprintf("🎬 **Previously On… — %s**\n\n%s", strings.TrimSpace(campaignName), strings.TrimSpace(digest))
}
