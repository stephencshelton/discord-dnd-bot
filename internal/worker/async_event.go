package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// Fixed completeness and context bounds for between-session async event worker
// turns (not deployment tuning knobs).
const (
	// asyncEventMaxTokens sizes a single Discord persona reply or formula scene
	// narration (~1-2 paragraphs, fitting comfortably within Discord's 2000-char
	// message limit without cutting off mid-sentence).
	asyncEventMaxTokens = 700

	// maxEventHighlightSessions caps how many recent completed sessions are
	// scanned for ## Highlight Reel excerpts.
	maxEventHighlightSessions = 3

	// maxEventLedgerEntries caps how many recent campaign_ledger entries are
	// passed as context to an async event turn.
	maxEventLedgerEntries = 5

	// maxHighlightExcerptRunes trims each highlight reel block so it cannot
	// crowd out the active thread conversation.
	maxHighlightExcerptRunes = 800
)

func (w *Worker) handleAsyncEventTurn(ctx context.Context, raw json.RawMessage) error {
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

	ev, err := w.store.GetAsyncEvent(ctx, eventID)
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
		_, _, _ = w.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusExpired), ev.TurnCount, ev.State)
		return nil
	}

	camp, err := w.store.GetCampaign(ctx, ev.CampaignID)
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

	turns, err := w.store.ListAsyncEventTurns(ctx, ev.ID)
	if err != nil {
		return fmt.Errorf("list async event turns: %w", err)
	}
	// Idempotency guard under at-least-once Redis delivery: if the persona reply
	// for this turn was already persisted, do not invoke the LLM or post again.
	for _, t := range turns {
		if t.TurnNumber == p.TurnNumber && t.Role == string(asyncevents.TurnRolePersona) {
			log.Info("async event persona turn already recorded; skipping duplicate job",
				"event_id", ev.ID, "turn_number", p.TurnNumber)
			return nil
		}
	}

	targetChannel := strings.TrimSpace(p.ChannelID)
	if targetChannel == "" {
		targetChannel = ev.ThreadID
	}
	if targetChannel == "" {
		targetChannel = ev.ChannelID
	}

	characterName, externalActorID, sheetVars, statBonus := w.resolveEventCharacterContext(ctx, ev, spec.StatKey)
	highlights := w.loadHighlightReelExcerpts(ctx, camp.ID)
	ledgerExcerpts := w.loadLedgerExcerpts(ctx, camp.ID)

	var persona campaignpack.Persona
	if spec.PersonaKey != "" {
		persona = pack.Personas[spec.PersonaKey]
	}

	switch campaignpack.EventMode(ev.Mode) {
	case campaignpack.EventModeFormulaScene:
		return w.runFormulaScene(ctx, camp, pack, ev, spec, persona, turns, targetChannel, characterName, externalActorID, sheetVars, statBonus, highlights, ledgerExcerpts, p.TurnNumber)
	case campaignpack.EventModePersonaThread:
		return w.runPersonaThreadTurn(ctx, camp, pack, ev, spec, persona, turns, targetChannel, characterName, externalActorID, highlights, ledgerExcerpts, p.TurnNumber, p.Resolve)
	default:
		return queue.Permanent(fmt.Errorf("unsupported async event mode %q", ev.Mode))
	}
}

func (w *Worker) runFormulaScene(
	ctx context.Context,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	ev *db.AsyncEvent,
	spec campaignpack.EventTypeSpec,
	persona campaignpack.Persona,
	turns []db.AsyncEventTurn,
	targetChannel string,
	characterName string,
	externalActorID string,
	sheetVars map[string]int,
	statBonus int,
	highlights []string,
	ledgerExcerpts []string,
	turnNumber int,
) error {
	res, outcomeSpec, err := asyncevents.ResolveFormulaScene(pack, spec, sheetVars, statBonus, nil)
	if err != nil {
		return queue.Permanent(fmt.Errorf("resolve formula scene %q: %w", ev.EventTypeKey, err))
	}

	var playerNote string
	for _, t := range turns {
		if t.Role == string(asyncevents.TurnRolePlayer) {
			playerNote = t.Content
		}
	}

	mechSummary := formatFormulaMechanicalSummary(res)
	outcomeSummary := ""
	if outcomeSpec != nil {
		outcomeSummary = outcomeSpec.LedgerSummary
	}

	sysPrompt := prompts.AsyncEventFormulaNarrationSystem(persona.Name, persona.Instructions, persona.Style)
	userPrompt := prompts.AsyncEventFormulaNarrationUser(
		camp.Name, spec.Label, characterName, mechSummary, outcomeSummary, playerNote, highlights, ledgerExcerpts,
	)

	chatRes, err := w.ai.Chat(ctx, w.cfg.LiteLLM.ChatModel, []litellm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userPrompt},
	}, asyncEventMaxTokens)
	if err != nil {
		return fmt.Errorf("narrate formula scene: %w", err)
	}
	narration := strings.TrimSpace(chatRes.Content)

	_, _, err = w.store.AppendAsyncEventTurn(ctx, db.AsyncEventTurn{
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

	receipt, err := asyncevents.RouteOutcome(ctx, w.store, asyncevents.OutcomeRequest{
		Event:           toEngineEvent(ev),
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

	nextState := cloneStateMap(ev.State)
	nextState["formula_result"] = res
	nextState["approval_mode"] = string(receipt.ApprovalMode)
	if receipt.ProposalID != nil {
		nextState["proposal_id"] = receipt.ProposalID.String()
	}
	if receipt.LedgerID != nil {
		nextState["ledger_id"] = receipt.LedgerID.String()
	}

	if _, _, err := w.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusCompleted), ev.TurnCount+1, nextState); err != nil {
		return fmt.Errorf("complete formula scene %s: %w", ev.ID, err)
	}

	header := fmt.Sprintf("**%s** — %s\n\n%s\n\n_%s_", spec.Label, mechSummary, narration, formatReceiptFooter(receipt))
	w.postEventChunks(targetChannel, header)
	w.postAuditNotice(pack, receipt, spec.Label, ev.UserID, mechSummary)
	return nil
}

func (w *Worker) runPersonaThreadTurn(
	ctx context.Context,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	ev *db.AsyncEvent,
	spec campaignpack.EventTypeSpec,
	persona campaignpack.Persona,
	turns []db.AsyncEventTurn,
	targetChannel string,
	characterName string,
	externalActorID string,
	highlights []string,
	ledgerExcerpts []string,
	turnNumber int,
	forceResolve bool,
) error {
	isFinal := forceResolve || ev.TurnCount >= ev.MaxTurns
	promptTurns := make([]prompts.AsyncEventTurnLine, 0, len(turns))
	for _, t := range turns {
		promptTurns = append(promptTurns, prompts.AsyncEventTurnLine{
			Role:    t.Role,
			Content: t.Content,
		})
	}

	displayTurn := ev.TurnCount
	if displayTurn < 1 {
		displayTurn = 1
	}
	sysPrompt := prompts.AsyncEventPersonaTurnSystem(
		persona.Name, persona.Instructions, persona.Style, spec.OutcomePrompt,
		displayTurn, ev.MaxTurns, isFinal,
	)
	userPrompt := prompts.AsyncEventPersonaTurnUser(
		camp.Name, spec.Label, characterName, highlights, ledgerExcerpts, promptTurns,
	)

	chatRes, err := w.ai.Chat(ctx, w.cfg.LiteLLM.ChatModel, []litellm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userPrompt},
	}, asyncEventMaxTokens)
	if err != nil {
		return fmt.Errorf("persona thread reply: %w", err)
	}
	reply := strings.TrimSpace(chatRes.Content)

	_, _, err = w.store.AppendAsyncEventTurn(ctx, db.AsyncEventTurn{
		EventID:    ev.ID,
		TurnNumber: turnNumber,
		Role:       string(asyncevents.TurnRolePersona),
		Content:    reply,
	})
	if err != nil {
		return fmt.Errorf("append persona turn: %w", err)
	}

	speaker := strings.TrimSpace(persona.Name)
	if speaker == "" {
		speaker = spec.Label
	}

	if !isFinal {
		if ev.Status == string(asyncevents.StatusPending) {
			_, _, _ = w.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusActive), ev.TurnCount, ev.State)
		}
		msg := fmt.Sprintf("**%s:** %s\n\n_Turn %d/%d — reply in this thread to continue._", speaker, reply, displayTurn, ev.MaxTurns)
		w.postEventChunks(targetChannel, msg)
		return nil
	}

	receipt, err := asyncevents.RouteOutcome(ctx, w.store, asyncevents.OutcomeRequest{
		Event:           toEngineEvent(ev),
		Spec:            spec,
		Pack:            pack,
		Outcome:         spec.SuccessOutcome,
		Summary:         fmt.Sprintf("Completed %s (%d/%d turns).", spec.Label, displayTurn, ev.MaxTurns),
		Evidence:        truncateRunes(reply, 400),
		ExternalActorID: externalActorID,
	})
	if err != nil {
		return fmt.Errorf("route persona thread outcome: %w", err)
	}

	nextState := cloneStateMap(ev.State)
	nextState["approval_mode"] = string(receipt.ApprovalMode)
	if receipt.ProposalID != nil {
		nextState["proposal_id"] = receipt.ProposalID.String()
	}
	if receipt.LedgerID != nil {
		nextState["ledger_id"] = receipt.LedgerID.String()
	}
	if _, _, err := w.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusCompleted), ev.TurnCount, nextState); err != nil {
		return fmt.Errorf("complete persona thread %s: %w", ev.ID, err)
	}

	msg := fmt.Sprintf("**%s:** %s\n\n_%s_", speaker, reply, formatReceiptFooter(receipt))
	w.postEventChunks(targetChannel, msg)
	w.postAuditNotice(pack, receipt, spec.Label, ev.UserID, fmt.Sprintf("Completed after %d/%d turns.", displayTurn, ev.MaxTurns))
	return nil
}

func (w *Worker) resolveEventCharacterContext(ctx context.Context, ev *db.AsyncEvent, statKey string) (name, externalActorID string, vars map[string]int, statBonus int) {
	vars = map[string]int{}
	snap, err := w.store.GetCharacterSnapshotByUser(ctx, ev.CampaignID, ev.UserID)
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

func (w *Worker) loadHighlightReelExcerpts(ctx context.Context, campaignID uuid.UUID) []string {
	notes, err := w.store.RecentCompletedNotes(ctx, campaignID, maxEventHighlightSessions)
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

func (w *Worker) loadLedgerExcerpts(ctx context.Context, campaignID uuid.UUID) []string {
	entries, err := w.store.ListLedgerEntries(ctx, campaignID, "", maxEventLedgerEntries)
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
