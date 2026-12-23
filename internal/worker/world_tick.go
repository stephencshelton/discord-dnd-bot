package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/fronts"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// Fixed context bounds for world_tick worker summarization (not deployment
// knobs). Output token budget is NOT hardcoded here — it uses
// cfg.LiteLLM.ChatTokens() which includes thinking headroom for reasoning
// models (AGENTS.md §3 rules 5 & 6).
const (
	// maxWorldTickLedgerEntries caps how many recent campaign_ledger entries
	// are passed as context when summarizing an off-screen front tick.
	maxWorldTickLedgerEntries = 5
)

// worldTickStore is the minimal persistence surface needed by handleWorldTick.
// *db.Store satisfies it directly; abstracting it allows pure-Go unit tests for
// idempotent replay, atomic hook persistence, approval modes, and token budgets
// without PostgreSQL.
type worldTickStore interface {
	GetWorldFront(ctx context.Context, id uuid.UUID) (*db.WorldFront, error)
	GetWorldFrontTick(ctx context.Context, frontID uuid.UUID, tickEpoch int64) (*db.WorldFrontTick, error)
	RecordWorldFrontTick(ctx context.Context, front db.WorldFront, tick db.WorldFrontTick, proposals []db.StateProposal, ledgers []db.LedgerEntry) (bool, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
	ListLedgerEntries(ctx context.Context, campaignID uuid.UUID, kind string, limit int) ([]db.LedgerEntry, error)
}

func (w *Worker) handleWorldTick(ctx context.Context, raw json.RawMessage) error {
	return w.handleWorldTickWithStore(ctx, w.store, nil, raw)
}

func (w *Worker) handleWorldTickWithStore(
	ctx context.Context,
	store worldTickStore,
	rollFn fronts.Roller,
	raw json.RawMessage,
) error {
	log := logging.FromContext(ctx, w.log)

	var p queue.WorldTickPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return queue.Permanent(fmt.Errorf("decode world_tick payload: %w", err))
	}
	frontID, err := uuid.Parse(strings.TrimSpace(p.FrontID))
	if err != nil {
		return queue.Permanent(fmt.Errorf("invalid world_tick front_id %q: %w", p.FrontID, err))
	}
	campaignID, err := uuid.Parse(strings.TrimSpace(p.CampaignID))
	if err != nil {
		return queue.Permanent(fmt.Errorf("invalid world_tick campaign_id %q: %w", p.CampaignID, err))
	}
	if p.TickEpoch < 1 {
		return queue.Permanent(fmt.Errorf("invalid world_tick tick_epoch %d", p.TickEpoch))
	}

	// Early idempotency guard: if (front_id, tick_epoch) was already committed,
	// skip without invoking the LLM or re-emitting hooks.
	existingTick, err := store.GetWorldFrontTick(ctx, frontID, p.TickEpoch)
	if err == nil && existingTick != nil {
		log.Info("world_tick already recorded; skipping duplicate delivery",
			"front_id", frontID, "tick_epoch", p.TickEpoch)
		return nil
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return fmt.Errorf("check existing world front tick (%s, %d): %w", frontID, p.TickEpoch, err)
	}

	dbFront, err := store.GetWorldFront(ctx, frontID)
	if errors.Is(err, db.ErrNotFound) {
		return queue.Permanent(fmt.Errorf("world front %s not found", frontID))
	}
	if err != nil {
		return fmt.Errorf("load world front %s: %w", frontID, err)
	}
	if dbFront == nil {
		return queue.Permanent(fmt.Errorf("world front %s not found", frontID))
	}
	if dbFront.CampaignID != campaignID {
		return queue.Permanent(fmt.Errorf("world front %s does not belong to campaign %s", frontID, campaignID))
	}
	if fronts.Status(dbFront.Status) == fronts.StatusCompleted {
		log.Info("world front already completed; skipping tick",
			"front_id", frontID, "tick_epoch", p.TickEpoch)
		return nil
	}

	camp, err := store.GetCampaign(ctx, campaignID)
	if errors.Is(err, db.ErrNotFound) {
		return queue.Permanent(fmt.Errorf("campaign %s not found", campaignID))
	}
	if err != nil {
		return fmt.Errorf("load campaign %s: %w", campaignID, err)
	}
	if camp == nil {
		return queue.Permanent(fmt.Errorf("campaign %s not found", campaignID))
	}

	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return queue.Permanent(fmt.Errorf("parse campaign pack: %w", err))
	}

	engineFront, err := toEngineFront(dbFront)
	if err != nil {
		return queue.Permanent(fmt.Errorf("decode world front %s trigger rules: %w", frontID, err))
	}

	// Deterministic simulation runs FIRST before any LLM prose call, supplying
	// front state variables so dynamic difficulty_formula expressions evaluate.
	vars := map[string]int{
		"progress":      engineFront.Progress,
		"max_progress":  engineFront.MaxProgress,
		"stalled_ticks": engineFront.StalledTicks,
		"modifier":      engineFront.Modifier,
		"tick_epoch":    int(p.TickEpoch),
	}
	outcome, err := fronts.ResolveTick(pack, engineFront, vars, rollFn)
	if err != nil {
		return queue.Permanent(fmt.Errorf("resolve world front tick %q: %w", engineFront.Key, err))
	}

	mechSummary := outcome.MechanicalSummary()
	hookLines := make([]string, 0, len(outcome.TriggeredHooks))
	for _, h := range outcome.TriggeredHooks {
		if strings.TrimSpace(h.HookSummary) != "" {
			hookLines = append(hookLines, fmt.Sprintf("%s: %s", h.HookTitle, h.HookSummary))
		} else {
			hookLines = append(hookLines, h.HookTitle)
		}
	}

	ledgerExcerpts := loadWorldTickLedgerExcerpts(ctx, store, campaignID)
	campCtx := loadCampaignContext(ctx, store, camp, log)
	userPrompt := prompts.WorldFrontTickUser(
		camp.Name, engineFront.Name, engineFront.Goal, mechSummary, hookLines, ledgerExcerpts, campCtx,
	)

	chatRes, err := w.ai.Chat(ctx, w.cfg.LiteLLM.ChatModel, []litellm.Message{
		{Role: "system", Content: prompts.ApplyTuning(prompts.WorldFrontTickSystem, packVoiceStyle(pack), "")},
		{Role: "user", Content: userPrompt},
	}, w.cfg.LiteLLM.ChatTokens())
	if err != nil {
		return fmt.Errorf("summarize world_tick for %q: %w", engineFront.Key, err)
	}
	summary := markEventTruncated(strings.TrimSpace(chatRes.Content), chatRes.Truncated)

	triggeredJSON, err := json.Marshal(outcome.TriggeredHooks)
	if err != nil {
		return fmt.Errorf("marshal triggered hooks: %w", err)
	}
	if len(outcome.TriggeredHooks) == 0 {
		triggeredJSON = []byte("[]")
	}

	updatedFront := *dbFront
	updatedFront.Progress = outcome.NewProgress
	updatedFront.Status = string(outcome.NewStatus)
	updatedFront.StalledTicks = outcome.NewStalledTicks

	tickRow := db.WorldFrontTick{
		FrontID:          frontID,
		CampaignID:       campaignID,
		TickEpoch:        p.TickEpoch,
		Roll:             outcome.Roll,
		Modifier:         outcome.Modifier,
		DC:               outcome.DC,
		Delta:            outcome.Delta,
		PreviousProgress: outcome.PreviousProgress,
		NewProgress:      outcome.NewProgress,
		PreviousStatus:   string(outcome.PreviousStatus),
		NewStatus:        string(outcome.NewStatus),
		TriggeredRules:   triggeredJSON,
		Summary:          summary,
	}

	approvalMode, hookProposals, hookLedgers := fronts.BuildHookRecords(
		pack, engineFront, p.TickEpoch, outcome, summary,
	)

	inserted, err := store.RecordWorldFrontTick(ctx, updatedFront, tickRow, hookProposals, hookLedgers)
	if err != nil {
		return fmt.Errorf("record world front tick (%s, %d): %w", frontID, p.TickEpoch, err)
	}
	if !inserted {
		// Another worker delivery committed this exact (front_id, tick_epoch)
		// concurrently; stop here so hooks and Discord messages are never duplicated.
		log.Info("world_tick committed concurrently; skipping duplicate emission",
			"front_id", frontID, "tick_epoch", p.TickEpoch)
		return nil
	}

	targetChannel := resolveWorldTickChannel(p.ChannelID, pack)
	msg := formatWorldTickMessage(engineFront, outcome, summary, approvalMode)
	w.postEventChunks(targetChannel, msg)
	w.postWorldTickAuditNotice(pack, approvalMode, len(hookLedgers), engineFront, mechSummary)
	return nil
}

func toEngineFront(f *db.WorldFront) (fronts.Front, error) {
	var rules []fronts.TriggerRule
	if len(f.TriggerRules) > 0 {
		if err := json.Unmarshal(f.TriggerRules, &rules); err != nil {
			return fronts.Front{}, err
		}
	}
	return fronts.Front{
		ID:                    f.ID,
		CampaignID:            f.CampaignID,
		Key:                   f.Key,
		Name:                  f.Name,
		Goal:                  f.Goal,
		Progress:              f.Progress,
		MaxProgress:           f.MaxProgress,
		Status:                fronts.Status(f.Status),
		DifficultyFormula:     f.DifficultyFormula,
		Modifier:              f.Modifier,
		StalledTicks:          f.StalledTicks,
		TriggerRules:          rules,
		ScheduleIntervalHours: f.ScheduleIntervalHours,
		NextTickAt:            f.NextTickAt,
		LastTickEpoch:         f.LastTickEpoch,
		CreatedAt:             f.CreatedAt,
		UpdatedAt:             f.UpdatedAt,
	}, nil
}

func loadWorldTickLedgerExcerpts(ctx context.Context, store worldTickStore, campaignID uuid.UUID) []string {
	entries, err := store.ListLedgerEntries(ctx, campaignID, "", maxWorldTickLedgerEntries)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, fmt.Sprintf("%s: %s", e.Title, e.Summary))
	}
	return out
}

func resolveWorldTickChannel(payloadChannel string, pack *campaignpack.Pack) string {
	if ch := strings.TrimSpace(payloadChannel); ch != "" {
		return ch
	}
	if pack != nil {
		if ch := strings.TrimSpace(pack.Channels.BroadcastChannelID); ch != "" {
			return ch
		}
		if ch := strings.TrimSpace(pack.Channels.DowntimeChannelID); ch != "" {
			return ch
		}
	}
	return ""
}

func formatWorldTickMessage(front fronts.Front, outcome *fronts.TickOutcome, summary string, approvalMode campaignpack.ApprovalMode) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🌍 **World Front Update — %s** (`%d/%d`, `%s`)\n",
		front.Name, outcome.NewProgress, front.MaxProgress, outcome.NewStatus)
	fmt.Fprintf(&b, "_%s_\n\n%s", outcome.MechanicalSummary(), summary)
	if len(outcome.TriggeredHooks) > 0 {
		if approvalMode == campaignpack.ApprovalModeAuto {
			fmt.Fprintf(&b, "\n\n_%d triggered hook(s) recorded to the campaign ledger (auto-approved)._", len(outcome.TriggeredHooks))
		} else {
			fmt.Fprintf(&b, "\n\n_%d triggered hook(s) queued for DM review in `/review-session`._", len(outcome.TriggeredHooks))
		}
	}
	return b.String()
}

func (w *Worker) postWorldTickAuditNotice(pack *campaignpack.Pack, approvalMode campaignpack.ApprovalMode, ledgerCount int, front fronts.Front, mechSummary string) {
	if pack == nil || approvalMode != campaignpack.ApprovalModeAuto || ledgerCount == 0 {
		return
	}
	auditCh := strings.TrimSpace(pack.Channels.AuditLogChannelID)
	if auditCh == "" {
		return
	}
	msg := fmt.Sprintf("📋 **Auto-applied world_tick** `%s` (%s): %s (%d ledger entry/entries)",
		front.Key, front.Name, mechSummary, ledgerCount)
	w.postEventChunks(auditCh, msg)
}
