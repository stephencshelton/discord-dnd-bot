package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// Fixed context and display bounds for between-session async event worker
// turns (not deployment tuning knobs). Output token budget is NOT hardcoded
// here — it uses cfg.LiteLLM.ChatTokens() which includes thinking headroom for
// reasoning models (AGENTS.md §3 rules 5 & 6).
const (
	// maxEventHighlightSessions caps how many recent completed sessions are
	// scanned for ## Highlight Reel excerpts.
	maxEventHighlightSessions = 3

	// maxEventLedgerEntries caps how many recent campaign_ledger entries are
	// passed as context to an async event turn.
	maxEventLedgerEntries = 5

	// maxHighlightExcerptRunes trims each highlight reel block so it cannot
	// crowd out the active thread conversation.
	maxHighlightExcerptRunes = 800

	// maxEventEvidenceRunes caps the persona-reply excerpt stored in proposal
	// or ledger evidence fields so /review-session embeds stay readable.
	maxEventEvidenceRunes = 400
)

// asyncEventStore is the minimal persistence surface needed by
// handleAsyncEventTurn. *db.Store satisfies it directly; abstracting it lets
// retry idempotency, cancellation races, and token budgets be unit-tested in
// pure Go without PostgreSQL.
type asyncEventStore interface {
	asyncevents.OutcomeStore
	GetAsyncEvent(ctx context.Context, id uuid.UUID) (*db.AsyncEvent, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
	ListAsyncEventTurns(ctx context.Context, eventID uuid.UUID) ([]db.AsyncEventTurn, error)
	AppendAsyncEventTurn(ctx context.Context, turn db.AsyncEventTurn) (*db.AsyncEventTurn, bool, error)
	TransitionAsyncEventStatus(ctx context.Context, id uuid.UUID, fromStatus, toStatus string, turnCount int, state map[string]any) (*db.AsyncEvent, bool, error)
	GetCharacterSnapshotByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*vtt.SheetSnapshot, error)
	RecentCompletedNotes(ctx context.Context, campaignID uuid.UUID, limit int) ([]string, error)
	ListLedgerEntries(ctx context.Context, campaignID uuid.UUID, kind string, limit int) ([]db.LedgerEntry, error)
}

// rosterStore is an optional subset of *db.Store used to load canonical PC and
// world-entity name rosters for between-session prompts (async events,
// broadcasts, world ticks). Stores that implement it (including *db.Store) get
// canonical spelling grounding automatically; minimal unit-test fakes that do
// not implement it still receive camp.System and camp.Premise.
type rosterStore interface {
	ListPCs(ctx context.Context, campaignID uuid.UUID) ([]db.PlayerCharacter, error)
	ListAllWorldEntities(ctx context.Context, campaignID uuid.UUID) ([]db.WorldEntity, error)
}

func loadCampaignContext(ctx context.Context, store any, camp *db.Campaign, log *slog.Logger) prompts.CampaignContext {
	if camp == nil {
		return prompts.CampaignContext{}
	}
	cc := prompts.CampaignContext{
		System:  camp.System,
		Premise: camp.Premise,
	}
	rs, ok := store.(rosterStore)
	if !ok {
		return cc
	}
	pcs, err := rs.ListPCs(ctx, camp.ID)
	if err != nil && log != nil {
		log.Warn("load player characters for campaign context", "campaign", camp.ID, "err", err)
	}
	entities, err := rs.ListAllWorldEntities(ctx, camp.ID)
	if err != nil && log != nil {
		log.Warn("load world entities for campaign context", "campaign", camp.ID, "err", err)
	}
	r := buildRoster(pcs, entities, nil)
	cc.Characters = r.characters
	cc.KnownEntities = r.entities
	return cc
}

// campaignPromptTuning extracts optional PromptTuning from camp.Config. A nil
// campaign or invalid stored pack logs a warning and falls back to zero tuning
// so a bad pack never crashes a worker job.
func campaignPromptTuning(camp *db.Campaign, log *slog.Logger) campaignpack.PromptTuning {
	if camp == nil {
		return campaignpack.PromptTuning{}
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		if log != nil {
			log.Warn("parse campaign pack for prompt tuning; using defaults", "campaign", camp.ID, "err", err)
		}
		return campaignpack.PromptTuning{}
	}
	if pack.Prompts == nil {
		return campaignpack.PromptTuning{}
	}
	return *pack.Prompts
}

func packVoiceStyle(pack *campaignpack.Pack) string {
	if pack == nil || pack.Prompts == nil {
		return ""
	}
	return pack.Prompts.VoiceStyle
}

func (w *Worker) handleAsyncEventTurn(ctx context.Context, raw json.RawMessage) error {
	return w.handleAsyncEventTurnWithStore(ctx, w.store, raw)
}

func (w *Worker) handleAsyncEventTurnWithStore(ctx context.Context, store asyncEventStore, raw json.RawMessage) error {
	log := logging.FromContext(ctx, w.log)

	var p queue.AsyncEventTurnPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return queue.Permanent(fmt.Errorf("decode async_event_turn payload: %w", err))
	}
	eventID, err := uuid.Parse(strings.TrimSpace(p.EventID))
	if err != nil {
		return queue.Permanent(fmt.Errorf("invalid async_event_turn event_id %q: %w", p.EventID, err))
	}
	if p.TurnNumber < 1 {
		return queue.Permanent(fmt.Errorf("invalid async_event_turn turn_number %d", p.TurnNumber))
	}

	ev, err := store.GetAsyncEvent(ctx, eventID)
	if err != nil {
		return fmt.Errorf("load async event %s: %w", eventID, err)
	}
	if ev == nil {
		return queue.Permanent(fmt.Errorf("async event %s not found", eventID))
	}

	status := asyncevents.Status(ev.Status)
	if status.IsTerminal() {
		log.Info("async event already terminal; skipping duplicate job",
			"event_id", ev.ID, "status", ev.Status)
		return nil
	}

	now := time.Now().UTC()
	if !ev.ExpiresAt.IsZero() && !now.Before(ev.ExpiresAt) {
		_, _, _ = store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusExpired), ev.TurnCount, ev.State)
		return nil
	}

	camp, err := store.GetCampaign(ctx, ev.CampaignID)
	if err != nil {
		return fmt.Errorf("load campaign %s: %w", ev.CampaignID, err)
	}
	if camp == nil {
		return queue.Permanent(fmt.Errorf("campaign %s not found", ev.CampaignID))
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return queue.Permanent(fmt.Errorf("parse campaign pack: %w", err))
	}
	spec, ok := pack.Events[ev.EventTypeKey]
	if !ok {
		return queue.Permanent(fmt.Errorf("event type %q not defined in campaign pack", ev.EventTypeKey))
	}

	turns, err := store.ListAsyncEventTurns(ctx, ev.ID)
	if err != nil {
		return fmt.Errorf("list async event turns: %w", err)
	}

	var existingPersonaTurn *db.AsyncEventTurn
	for i := range turns {
		if turns[i].TurnNumber == p.TurnNumber && turns[i].Role == string(asyncevents.TurnRolePersona) {
			existingPersonaTurn = &turns[i]
			break
		}
	}

	targetChannel := strings.TrimSpace(p.ChannelID)
	if targetChannel == "" {
		targetChannel = ev.ThreadID
	}
	if targetChannel == "" {
		targetChannel = ev.ChannelID
	}

	characterName, externalActorID, sheetVars, statBonus := resolveEventCharacterContext(ctx, store, ev, spec.StatKey)
	highlights := loadHighlightReelExcerpts(ctx, store, camp.ID)
	ledgerExcerpts := loadLedgerExcerpts(ctx, store, camp.ID)
	campCtx := loadCampaignContext(ctx, store, camp, log)

	var persona campaignpack.Persona
	if spec.PersonaKey != "" {
		persona = pack.Personas[spec.PersonaKey]
	}

	switch campaignpack.EventMode(ev.Mode) {
	case campaignpack.EventModeFormulaScene:
		return w.runFormulaScene(ctx, store, camp, pack, ev, spec, persona, turns, existingPersonaTurn, targetChannel, characterName, externalActorID, sheetVars, statBonus, highlights, ledgerExcerpts, campCtx, p.TurnNumber)
	case campaignpack.EventModePersonaThread:
		return w.runPersonaThreadTurn(ctx, store, camp, pack, ev, spec, persona, turns, existingPersonaTurn, targetChannel, characterName, externalActorID, highlights, ledgerExcerpts, campCtx, p.TurnNumber, p.Resolve)
	default:
		return queue.Permanent(fmt.Errorf("unsupported async event mode %q", ev.Mode))
	}
}

func (w *Worker) runFormulaScene(
	ctx context.Context,
	store asyncEventStore,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	ev *db.AsyncEvent,
	spec campaignpack.EventTypeSpec,
	persona campaignpack.Persona,
	turns []db.AsyncEventTurn,
	existingTurn *db.AsyncEventTurn,
	targetChannel string,
	characterName string,
	externalActorID string,
	sheetVars map[string]int,
	statBonus int,
	highlights []string,
	ledgerExcerpts []string,
	campCtx prompts.CampaignContext,
	turnNumber int,
) error {
	var (
		res         *asyncevents.FormulaResult
		outcomeSpec *campaignpack.EventOutcomeSpec
		narration   string
		err         error
	)

	if existingTurn != nil {
		// Retry after turn persistence succeeded: reuse saved roll + narration
		// so we never re-roll or invoke the LLM a second time.
		narration = existingTurn.Content
		res = formulaResultFromMetadata(existingTurn.Metadata)
		if res != nil {
			if res.Succeeded {
				outcomeSpec = spec.SuccessOutcome
			} else {
				outcomeSpec = spec.FailureOutcome
			}
		}
	}
	if res == nil {
		res, outcomeSpec, err = asyncevents.ResolveFormulaScene(pack, spec, sheetVars, statBonus, nil)
		if err != nil {
			return queue.Permanent(fmt.Errorf("resolve formula scene %q: %w", ev.EventTypeKey, err))
		}
	}

	mechSummary := formatFormulaMechanicalSummary(res)
	outcomeSummary := ""
	if outcomeSpec != nil {
		outcomeSummary = outcomeSpec.LedgerSummary
	}

	if existingTurn == nil {
		var playerNote string
		for _, t := range turns {
			if t.Role == string(asyncevents.TurnRolePlayer) {
				playerNote = t.Content
			}
		}
		sysPrompt := prompts.ApplyTuning(
			prompts.AsyncEventFormulaNarrationSystem(persona.Name, persona.Instructions, persona.Style),
			packVoiceStyle(pack), "",
		)
		userPrompt := prompts.AsyncEventFormulaNarrationUser(
			camp.Name, spec.Label, characterName, mechSummary, outcomeSummary, playerNote, highlights, ledgerExcerpts, campCtx,
		)
		chatRes, err := w.ai.Chat(ctx, w.cfg.LiteLLM.ChatModel, []litellm.Message{
			{Role: "system", Content: sysPrompt},
			{Role: "user", Content: userPrompt},
		}, w.cfg.LiteLLM.ChatTokens())
		if err != nil {
			return fmt.Errorf("narrate formula scene: %w", err)
		}
		narration = markEventTruncated(strings.TrimSpace(chatRes.Content), chatRes.Truncated)

		_, _, err = store.AppendAsyncEventTurn(ctx, db.AsyncEventTurn{
			EventID:    ev.ID,
			TurnNumber: turnNumber,
			Role:       string(asyncevents.TurnRolePersona),
			Content:    narration,
			Metadata: map[string]any{
				"formula_result": res,
			},
		})
		if err != nil {
			return fmt.Errorf("append formula scene narration turn: %w", err)
		}
	}

	// Re-check live event state before routing outcomes so a concurrent cancel
	// during the LLM call never emits phantom proposals, ledger rows, or VTT mutations.
	liveEv, ok, err := claimEventForCompletion(ctx, store, ev)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	receipt, nextState, err := routeOutcomeOnce(ctx, store, liveEv, asyncevents.OutcomeRequest{
		Event:           toEngineEvent(liveEv),
		Spec:            spec,
		Pack:            pack,
		Outcome:         outcomeSpec,
		FormulaResult:   res,
		Summary:         outcomeSummary,
		Evidence:        mechSummary,
		ExternalActorID: externalActorID,
	})
	if err != nil {
		return fmt.Errorf("route formula scene outcome: %w", err)
	}
	nextState["formula_result"] = res

	completedTurnCount := liveEv.TurnCount
	if completedTurnCount < 1 {
		completedTurnCount = 1
	}
	_, updated, err := store.TransitionAsyncEventStatus(ctx, liveEv.ID, liveEv.Status, string(asyncevents.StatusCompleted), completedTurnCount, nextState)
	if err != nil {
		return fmt.Errorf("complete formula scene %s: %w", liveEv.ID, err)
	}
	if !updated {
		return nil
	}

	header := fmt.Sprintf("**%s** — %s\n\n%s\n\n_%s_", spec.Label, mechSummary, narration, formatReceiptFooter(receipt))
	w.postEventChunks(targetChannel, header)
	w.scheduleEventThreadAutoArchive(ctx, liveEv.ThreadID)
	w.postAuditNotice(pack, receipt, spec.Label, liveEv.UserID, mechSummary)
	return nil
}

func (w *Worker) runPersonaThreadTurn(
	ctx context.Context,
	store asyncEventStore,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	ev *db.AsyncEvent,
	spec campaignpack.EventTypeSpec,
	persona campaignpack.Persona,
	turns []db.AsyncEventTurn,
	existingTurn *db.AsyncEventTurn,
	targetChannel string,
	characterName string,
	externalActorID string,
	highlights []string,
	ledgerExcerpts []string,
	campCtx prompts.CampaignContext,
	turnNumber int,
	forceResolve bool,
) error {
	isFinal := forceResolve || ev.TurnCount >= ev.MaxTurns || ev.Status == string(asyncevents.StatusResolving)
	displayTurn := ev.TurnCount
	if displayTurn < 1 {
		displayTurn = 1
	}

	// Non-final duplicate delivery: turn was already persisted & posted.
	if existingTurn != nil && !isFinal {
		return nil
	}

	var reply string
	if existingTurn != nil {
		reply = existingTurn.Content
	} else {
		promptTurns := make([]prompts.AsyncEventTurnLine, 0, len(turns))
		for _, t := range turns {
			promptTurns = append(promptTurns, prompts.AsyncEventTurnLine{
				Role:    t.Role,
				Content: t.Content,
			})
		}
		sysPrompt := prompts.ApplyTuning(
			prompts.AsyncEventPersonaTurnSystem(
				persona.Name, persona.Instructions, persona.Style, spec.OutcomePrompt,
				displayTurn, ev.MaxTurns, isFinal,
			),
			packVoiceStyle(pack), "",
		)
		userPrompt := prompts.AsyncEventPersonaTurnUser(
			camp.Name, spec.Label, characterName, highlights, ledgerExcerpts, promptTurns, campCtx,
		)
		chatRes, err := w.ai.Chat(ctx, w.cfg.LiteLLM.ChatModel, []litellm.Message{
			{Role: "system", Content: sysPrompt},
			{Role: "user", Content: userPrompt},
		}, w.cfg.LiteLLM.ChatTokens())
		if err != nil {
			return fmt.Errorf("persona thread reply: %w", err)
		}
		reply = markEventTruncated(strings.TrimSpace(chatRes.Content), chatRes.Truncated)

		_, _, err = store.AppendAsyncEventTurn(ctx, db.AsyncEventTurn{
			EventID:    ev.ID,
			TurnNumber: turnNumber,
			Role:       string(asyncevents.TurnRolePersona),
			Content:    reply,
		})
		if err != nil {
			return fmt.Errorf("append persona turn: %w", err)
		}
	}

	speaker := strings.TrimSpace(persona.Name)
	if speaker == "" {
		speaker = spec.Label
	}

	if !isFinal {
		if ev.Status == string(asyncevents.StatusPending) {
			_, _, _ = store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusActive), ev.TurnCount, ev.State)
		}
		msg := fmt.Sprintf("**%s:** %s\n\n_Turn %d/%d — reply in this thread to continue._", speaker, reply, displayTurn, ev.MaxTurns)
		w.postEventChunks(targetChannel, msg)
		return nil
	}

	liveEv, ok, err := claimEventForCompletion(ctx, store, ev)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	receipt, nextState, err := routeOutcomeOnce(ctx, store, liveEv, asyncevents.OutcomeRequest{
		Event:           toEngineEvent(liveEv),
		Spec:            spec,
		Pack:            pack,
		Outcome:         spec.SuccessOutcome,
		Summary:         personaThreadOutcomeSummary(spec, displayTurn, liveEv.MaxTurns),
		Evidence:        truncateRunes(reply, maxEventEvidenceRunes),
		ExternalActorID: externalActorID,
	})
	if err != nil {
		return fmt.Errorf("route persona thread outcome: %w", err)
	}

	_, updated, err := store.TransitionAsyncEventStatus(ctx, liveEv.ID, liveEv.Status, string(asyncevents.StatusCompleted), liveEv.TurnCount, nextState)
	if err != nil {
		return fmt.Errorf("complete persona thread %s: %w", liveEv.ID, err)
	}
	if !updated {
		return nil
	}

	msg := fmt.Sprintf("**%s:** %s\n\n_%s_", speaker, reply, formatReceiptFooter(receipt))
	w.postEventChunks(targetChannel, msg)
	w.scheduleEventThreadAutoArchive(ctx, liveEv.ThreadID)
	w.postAuditNotice(pack, receipt, spec.Label, liveEv.UserID, fmt.Sprintf("Completed after %d/%d turns.", displayTurn, liveEv.MaxTurns))
	return nil
}

// claimEventForCompletion re-reads ev from store and ensures it is in
// StatusResolving before any outcome side effects run. If the event was
// cancelled, expired, or already completed while the LLM call ran, it returns
// ok=false so no phantom outcomes are emitted.
func claimEventForCompletion(ctx context.Context, store asyncEventStore, ev *db.AsyncEvent) (*db.AsyncEvent, bool, error) {
	fresh, err := store.GetAsyncEvent(ctx, ev.ID)
	if err != nil {
		return nil, false, fmt.Errorf("reload async event %s before completion: %w", ev.ID, err)
	}
	if fresh == nil || asyncevents.Status(fresh.Status).IsTerminal() {
		return nil, false, nil
	}
	if fresh.Status == string(asyncevents.StatusResolving) {
		return fresh, true, nil
	}
	claimed, updated, err := store.TransitionAsyncEventStatus(
		ctx, fresh.ID, fresh.Status, string(asyncevents.StatusResolving), fresh.TurnCount, fresh.State,
	)
	if err != nil {
		return nil, false, fmt.Errorf("claim async event %s for completion: %w", fresh.ID, err)
	}
	if !updated {
		return nil, false, nil
	}
	return claimed, true, nil
}

// routeOutcomeOnce calls asyncevents.RouteOutcome only if this event has not
// already recorded an outcome receipt in ev.State, preventing duplicate
// proposals or ledger entries when a worker crashes between RouteOutcome and
// TransitionAsyncEventStatus(..., "completed").
func routeOutcomeOnce(ctx context.Context, store asyncEventStore, ev *db.AsyncEvent, req asyncevents.OutcomeRequest) (*asyncevents.OutcomeReceipt, map[string]any, error) {
	nextState := cloneStateMap(ev.State)
	if routed, _ := nextState["outcome_routed"].(bool); routed {
		receipt := &asyncevents.OutcomeReceipt{
			ApprovalMode: campaignpack.ApprovalMode(fmt.Sprint(nextState["approval_mode"])),
		}
		if rawID, ok := nextState["proposal_id"].(string); ok {
			if id, err := uuid.Parse(rawID); err == nil {
				receipt.ProposalID = &id
			}
		}
		if rawID, ok := nextState["ledger_id"].(string); ok {
			if id, err := uuid.Parse(rawID); err == nil {
				receipt.LedgerID = &id
			}
		}
		return receipt, nextState, nil
	}

	receipt, err := asyncevents.RouteOutcome(ctx, store, req)
	if err != nil {
		return nil, nil, err
	}
	nextState["outcome_routed"] = true
	nextState["approval_mode"] = string(receipt.ApprovalMode)
	if receipt.ProposalID != nil {
		nextState["proposal_id"] = receipt.ProposalID.String()
	}
	if receipt.LedgerID != nil {
		nextState["ledger_id"] = receipt.LedgerID.String()
	}
	// Persist the receipt marker onto the resolving row immediately so a crash
	// before the final completed transition still deduplicates on retry.
	_, _, _ = store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, ev.Status, ev.TurnCount, nextState)
	return receipt, nextState, nil
}

func resolveEventCharacterContext(ctx context.Context, store asyncEventStore, ev *db.AsyncEvent, statKey string) (name, externalActorID string, vars map[string]int, statBonus int) {
	vars = map[string]int{}
	snap, err := store.GetCharacterSnapshotByUser(ctx, ev.CampaignID, ev.UserID)
	if err == nil && snap != nil {
		name = snap.Name
		externalActorID = snap.ExternalActorID
		for k, v := range snap.Stats {
			vars[k] = v
		}
		if statKey != "" {
			statBonus = snap.Stats[statKey]
		}
	}
	return name, externalActorID, vars, statBonus
}

func loadHighlightReelExcerpts(ctx context.Context, store asyncEventStore, campaignID uuid.UUID) []string {
	notes, err := store.RecentCompletedNotes(ctx, campaignID, maxEventHighlightSessions)
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range notes {
		if reel := extractHighlightReel(n); reel != "" {
			out = append(out, truncateRunes(reel, maxHighlightExcerptRunes))
		}
	}
	return out
}

func loadLedgerExcerpts(ctx context.Context, store asyncEventStore, campaignID uuid.UUID) []string {
	entries, err := store.ListLedgerEntries(ctx, campaignID, "", maxEventLedgerEntries)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, fmt.Sprintf("%s: %s", e.Title, e.Summary))
	}
	return out
}

func (w *Worker) postEventChunks(channelID, content string) {
	if strings.TrimSpace(channelID) == "" || strings.TrimSpace(content) == "" || w.discord == nil {
		return
	}
	for _, chunk := range discordfmt.ChunkMarkdown(content, discordfmt.ChunkLimit) {
		if err := w.sendMessage(channelID, discord.NewMessageCreate().WithContent(chunk)); err != nil {
			w.log.Warn("post async event message failed", "channel_id", channelID, "err", err)
			return
		}
	}
}

// scheduleEventThreadAutoArchive lowers a completed event thread's Discord
// auto-archive duration to 1 hour (best-effort) so players have time to read
// the closing narration before Discord tucks the thread out of the active
// sidebar. Never fails the job.
func (w *Worker) scheduleEventThreadAutoArchive(ctx context.Context, threadID string) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	log := logging.FromContext(ctx, w.log)
	if w.threadAutoArchiver != nil {
		if err := w.threadAutoArchiver(ctx, threadID); err != nil {
			log.Warn("set event thread auto-archive duration failed", "thread_id", threadID, "err", err)
		}
		return
	}
	if w.discord == nil {
		return
	}
	tid, err := snowflake.Parse(threadID)
	if err != nil {
		log.Warn("invalid event thread id for auto-archive", "thread_id", threadID, "err", err)
		return
	}
	oneHour := discord.AutoArchiveDuration1h
	if _, err := w.discord.UpdateChannel(tid, discord.GuildThreadUpdate{
		AutoArchiveDuration: &oneHour,
	}); err != nil {
		log.Warn("set event thread auto-archive duration failed", "thread_id", threadID, "err", err)
	}
}

func (w *Worker) postAuditNotice(pack *campaignpack.Pack, receipt *asyncevents.OutcomeReceipt, eventLabel, userID, detail string) {
	if pack == nil || receipt == nil || receipt.ApprovalMode != campaignpack.ApprovalModeAuto {
		return
	}
	auditCh := strings.TrimSpace(pack.Channels.AuditLogChannelID)
	if auditCh == "" {
		return
	}
	msg := fmt.Sprintf("📋 **Auto-applied async event** `%s` (<@%s>): %s", eventLabel, userID, detail)
	w.postEventChunks(auditCh, msg)
}

func markEventTruncated(s string, truncated bool) string {
	if !truncated {
		return s
	}
	return strings.TrimRight(s, " \t\n") + "\n\n_…(cut off — the reply hit its length limit)_"
}

func formulaResultFromMetadata(meta map[string]any) *asyncevents.FormulaResult {
	if len(meta) == 0 {
		return nil
	}
	raw, ok := meta["formula_result"]
	if !ok || raw == nil {
		return nil
	}
	if fr, ok := raw.(*asyncevents.FormulaResult); ok {
		return fr
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out asyncevents.FormulaResult
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return &out
}

// extractHighlightReel pulls the ## Highlight Reel section from generated
// session notes (matching prompts.highlightReelSection). Returns "" if absent.
func extractHighlightReel(notes string) string {
	const heading = "## Highlight Reel"
	idx := strings.Index(notes, heading)
	if idx < 0 {
		return ""
	}
	rest := notes[idx+len(heading):]
	if next := strings.Index(rest, "\n## "); next >= 0 {
		rest = rest[:next]
	}
	return strings.TrimSpace(rest)
}

func formatFormulaMechanicalSummary(res *asyncevents.FormulaResult) string {
	if res == nil || res.FormulaKey == "" {
		return "Resolved"
	}
	verdict := "Failure"
	if res.Succeeded {
		verdict = "Success"
	}
	if res.StatKey != "" {
		return fmt.Sprintf("%s (d20=%d + %s %+d = %d vs DC %d)", verdict, res.Roll, res.StatKey, res.StatBonus, res.Total, res.DC)
	}
	return fmt.Sprintf("%s (d20=%d + %+d = %d vs DC %d)", verdict, res.Roll, res.StatBonus, res.Total, res.DC)
}

func personaThreadOutcomeSummary(spec campaignpack.EventTypeSpec, turns, maxTurns int) string {
	if spec.SuccessOutcome != nil {
		if s := strings.TrimSpace(spec.SuccessOutcome.LedgerSummary); s != "" {
			return fmt.Sprintf("%s (%d/%d turns)", s, turns, maxTurns)
		}
	}
	return fmt.Sprintf("Completed %s (%d/%d turns).", spec.Label, turns, maxTurns)
}

func formatReceiptFooter(r *asyncevents.OutcomeReceipt) string {
	if r == nil {
		return "Event completed."
	}
	if r.ApprovalMode == campaignpack.ApprovalModeDMReview {
		return "Event completed. Outcome queued for DM review in /review-session."
	}
	return "Event completed and recorded to the campaign ledger (auto-approved)."
}

func toEngineEvent(ev *db.AsyncEvent) asyncevents.Event {
	return asyncevents.Event{
		ID:             ev.ID,
		CampaignID:     ev.CampaignID,
		CharacterID:    ev.CharacterID,
		UserID:         ev.UserID,
		EventTypeKey:   ev.EventTypeKey,
		Mode:           campaignpack.EventMode(ev.Mode),
		Status:         asyncevents.Status(ev.Status),
		ThreadID:       ev.ThreadID,
		ChannelID:      ev.ChannelID,
		TurnCount:      ev.TurnCount,
		MaxTurns:       ev.MaxTurns,
		State:          ev.State,
		IdempotencyKey: ev.IdempotencyKey,
		ExpiresAt:      ev.ExpiresAt,
		CreatedAt:      ev.CreatedAt,
		UpdatedAt:      ev.UpdatedAt,
		CompletedAt:    ev.CompletedAt,
	}
}

func cloneStateMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+4)
	for k, v := range in {
		out[k] = v
	}
	return out
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}
