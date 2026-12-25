package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/broadcast"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/catalog"
	"github.com/stephencshelton/discord-dnd-bot/internal/copilot"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

const (
	// deferredCopilotPlanTimeout bounds execution of an approved multi-step
	// Action Plan after DeferUpdateMessage (well inside Discord's ~15-minute
	// deferred followup window while preventing hung DB or REST calls from
	// leaking goroutines).
	deferredCopilotPlanTimeout = 60 * time.Second

	// maxCopilotReceiptRunes bounds the compact system_receipt turn persisted
	// into copilot_turns after plan approval or cancellation so subsequent
	// copilot turns know what happened without bloating prompt history.
	maxCopilotReceiptRunes = 300

	// maxCopilotDropRevealPreviewRunes bounds the revealed drop snippet shown
	// in an Action Plan execution receipt line.
	maxCopilotDropRevealPreviewRunes = 240

	trackerSourceCopilot = "copilot"
)

// copilotPlanStore is the narrow DB interface needed by Action Plan cancel and
// approve handlers. *db.Store satisfies it directly; unit tests inject an
// in-memory fake with zero external dependencies.
type copilotPlanStore interface {
	GetCopilotPlan(ctx context.Context, id uuid.UUID) (*db.CopilotPlan, error)
	GetCopilotSession(ctx context.Context, id uuid.UUID) (*db.CopilotSession, error)
	CancelCopilotPlan(ctx context.Context, planID uuid.UUID, decidedBy string) (bool, error)
	ClaimCopilotPlanForExecution(ctx context.Context, planID uuid.UUID, decidedBy string) (*db.CopilotPlan, bool, error)
	CompleteCopilotPlan(ctx context.Context, planID uuid.UUID, status string, result json.RawMessage) error
	ReserveCopilotTurn(ctx context.Context, sessionID uuid.UUID, idleTTL time.Duration) (*db.CopilotSession, int, bool, error)
	RecordCopilotTurn(ctx context.Context, turn db.CopilotTurn) error

	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
	UpdateCampaignConfig(ctx context.Context, id uuid.UUID, raw json.RawMessage) error
	SyncPackFronts(ctx context.Context, campaignID uuid.UUID, pack *campaignpack.Pack, now time.Time) (int, error)
	SyncBroadcastSchedule(ctx context.Context, campaignID uuid.UUID, pack *campaignpack.Pack, now time.Time) error

	UpsertClock(ctx context.Context, c trackers.Clock) (*trackers.Clock, error)
	TickClock(ctx context.Context, campaignID uuid.UUID, key string, delta int64, actorUserID, source, reason, idempotencyKey string) (*trackers.Clock, *trackers.LedgerEntry, error)
	ResetClock(ctx context.Context, campaignID uuid.UUID, key string, actorUserID, source, reason, idempotencyKey string) (*trackers.Clock, *trackers.LedgerEntry, error)
	UpsertAndAdjustCharacterTracker(ctx context.Context, p db.TrackerUpsertAdjustParams) (*trackers.CharacterTracker, *trackers.LedgerEntry, error)

	ListPCs(ctx context.Context, campaignID uuid.UUID) ([]db.PlayerCharacter, error)
	GetPCByName(ctx context.Context, campaignID uuid.UUID, name string) (*db.PlayerCharacter, error)
	GetCharacterSnapshotByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*vtt.SheetSnapshot, error)
	ListVTTActorsWithLinks(ctx context.Context, campaignID uuid.UUID) ([]vtt.ActorWithLink, error)
	UpsertVTTActorLink(ctx context.Context, link vtt.ActorLink) (*vtt.ActorLink, error)
	DeleteVTTActorLink(ctx context.Context, campaignID uuid.UUID, externalActorID string) error
	CreateBridgeToken(ctx context.Context, campaignID uuid.UUID, label, tokenHash string) (*vtt.BridgeToken, error)
	RevokeBridgeToken(ctx context.Context, campaignID, tokenID uuid.UUID) error

	CreateSealedDrop(ctx context.Context, d db.SealedDrop) (*db.SealedDrop, bool, error)
	MarkDropDelivered(ctx context.Context, dropID uuid.UUID) error
	MarkDropDeliveryFailed(ctx context.Context, dropID uuid.UUID, deliveryErr string) error
	IsPlayerOptedIn(ctx context.Context, campaignID uuid.UUID, userID, optInTag string) (bool, error)
	FindPlayerCharacterByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*uuid.UUID, error)
	GetSealedDrop(ctx context.Context, dropID uuid.UUID) (*db.SealedDrop, error)
	ClaimSealedDrop(ctx context.Context, dropID uuid.UUID, userID string, targetStatus drops.Status, externalActorID, correlationID string) (*db.SealedDrop, bool, error)
	SetPlayerDropOptIn(ctx context.Context, campaignID uuid.UUID, userID, optInTag string, enabled bool) (*db.PlayerDropOptIn, error)

	CreateEventInvite(ctx context.Context, inv db.EventInvite) (*db.EventInvite, bool, error)
	TransitionEventInviteStatus(ctx context.Context, id uuid.UUID, fromStatus, toStatus, decidedBy string, dispatchedEventID *uuid.UUID) (*db.EventInvite, bool, error)

	AllocateManualWorldTick(ctx context.Context, campaignID uuid.UUID, frontKey string) ([]db.WorldFront, error)
	AllocateManualBroadcastWindow(ctx context.Context, campaignID uuid.UUID) (*db.BroadcastSchedule, error)
	ExecuteCatalogOrder(ctx context.Context, p db.CatalogOrderParams) (*db.CatalogOrder, bool, error)
	ExecuteCatalogSell(ctx context.Context, p db.CatalogSellParams) (*db.CatalogOrder, bool, error)
	ExecuteCatalogUse(ctx context.Context, p db.CatalogUseParams) (*db.CatalogOrder, bool, error)
}

var _ copilotPlanStore = (*db.Store)(nil)

type copilotPlanDeps struct {
	store             copilotPlanStore
	queue             copilotJobEnqueuer
	allowsGuild       func(string) bool
	now               func() time.Time
	deliverDropDM     func(d *db.SealedDrop, pack *campaignpack.Pack) error
	postDropAudit     func(pack *campaignpack.Pack, userID string, d *db.SealedDrop)
	sendDropReceiptDM func(ctx context.Context, userID string, d *db.SealedDrop, embed discord.Embed)
	postShopAudit     func(pack *campaignpack.Pack, userID, verb string, order *db.CatalogOrder)
	postEventOffer    func(channelID string, pack *campaignpack.Pack, inv db.EventInvite, spec campaignpack.EventTypeSpec, invitedBy string) error
	launchAsyncEvent  func(ctx context.Context, guildID, fallbackChannelID, idempotencyKey string, camp *db.Campaign, pack *campaignpack.Pack, typeKey string, spec campaignpack.EventTypeSpec, note string, target eventStartTarget) (*db.AsyncEvent, string, bool, string, error)
}

func (g *Gateway) copilotPlanDeps() copilotPlanDeps {
	return copilotPlanDeps{
		store:             g.store,
		queue:             g.queue,
		allowsGuild:       g.allowsGuild,
		now:               func() time.Time { return time.Now().UTC() },
		deliverDropDM:     g.deliverDropDM,
		postDropAudit:     g.postDropAuditNotice,
		sendDropReceiptDM: g.sendDropReceiptDM,
		postShopAudit:     g.postShopAuditNotice,
		postEventOffer:    g.postEventOfferCard,
		launchAsyncEvent:  g.launchAsyncEventCore,
	}
}

type copilotPlanClickReq struct {
	PlanID           uuid.UUID
	ActorUserID      string
	ActorDisplayName string
	ChannelID        string
	GuildID          string
	CanManageGuild   bool
}

type copilotPlanClickResult struct {
	ephemeralErr       string
	cardEmbed          *discord.Embed
	ephemeralFollowups []string
}

type copilotStepReceipt struct {
	Index   int    `json:"index"`
	Kind    string `json:"kind"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

type copilotPlanExecResult struct {
	Aborted bool                 `json:"aborted,omitempty"`
	Reason  string               `json:"reason,omitempty"`
	Steps   []copilotStepReceipt `json:"steps,omitempty"`
}

func (g *Gateway) handleCopilotPlanCancel(ctx context.Context, e *events.ComponentInteractionCreate, planID uuid.UUID) {
	req := copilotPlanClickReq{
		PlanID:           planID,
		ActorUserID:      e.User().ID.String(),
		ActorDisplayName: componentActorDisplayName(e),
		ChannelID:        e.Channel().ID().String(),
		GuildID:          componentGuildID(e),
		CanManageGuild:   memberCanManageGuild(e.Member()),
	}
	res := cancelCopilotPlanCore(ctx, g.copilotPlanDeps(), req)
	if res.ephemeralErr != "" {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: res.ephemeralErr,
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	if res.cardEmbed != nil {
		emptyComps := []discord.LayoutComponent{}
		_ = e.UpdateMessage(discord.MessageUpdate{
			Embeds:     &[]discord.Embed{*res.cardEmbed},
			Components: &emptyComps,
		})
	}
}

func (g *Gateway) handleCopilotPlanApprove(ctx context.Context, e *events.ComponentInteractionCreate, planID uuid.UUID) {
	log := logging.FromContext(ctx, g.logger())
	// Defer the component update immediately before any DB or REST calls so we
	// never breach Discord's 3-second initial acknowledgment window.
	if err := e.DeferUpdateMessage(); err != nil {
		log.Warn("defer copilot plan approve update failed", "plan_id", planID, "err", err)
		return
	}

	execCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deferredCopilotPlanTimeout)
	defer cancel()

	req := copilotPlanClickReq{
		PlanID:           planID,
		ActorUserID:      e.User().ID.String(),
		ActorDisplayName: componentActorDisplayName(e),
		ChannelID:        e.Channel().ID().String(),
		GuildID:          componentGuildID(e),
		CanManageGuild:   memberCanManageGuild(e.Member()),
	}
	res := approveCopilotPlanCore(execCtx, g.copilotPlanDeps(), req)
	if res.ephemeralErr != "" {
		if _, ferr := e.Client().Rest.CreateFollowupMessage(
			e.ApplicationID(), e.Token(),
			discord.MessageCreate{
				Content: res.ephemeralErr,
				Flags:   discord.MessageFlagEphemeral,
			},
		); ferr != nil {
			log.Warn("send copilot plan ephemeral followup failed", "plan_id", planID, "err", ferr)
		}
		return
	}
	if res.cardEmbed != nil {
		emptyComps := []discord.LayoutComponent{}
		if _, uerr := e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(), e.Token(),
			discord.MessageUpdate{
				Embeds:     &[]discord.Embed{*res.cardEmbed},
				Components: &emptyComps,
			},
		); uerr != nil {
			log.Warn("update copilot plan card failed", "plan_id", planID, "err", uerr)
		}
	}
	// Deliver sensitive one-time outputs (such as newly minted VTT bridge
	// tokens) exclusively via ephemeral followups visible only to the clicking
	// DM — never in the thread embed, database, or logs.
	for _, msg := range res.ephemeralFollowups {
		if _, ferr := e.Client().Rest.CreateFollowupMessage(
			e.ApplicationID(), e.Token(),
			discord.MessageCreate{
				Content: msg,
				Flags:   discord.MessageFlagEphemeral,
			},
		); ferr != nil {
			log.Warn("send copilot plan secret ephemeral followup failed", "plan_id", planID, "err", ferr)
		}
	}
}

// authorizeCopilotPlanClick loads plan + session and enforces actor ownership,
// channel/guild scoping, guild allowlist, and live Manage Server permission for
// DM Copilot plans before any mutation or state transition occurs.
func authorizeCopilotPlanClick(
	ctx context.Context,
	deps copilotPlanDeps,
	req copilotPlanClickReq,
) (*db.CopilotPlan, *db.CopilotSession, string) {
	plan, err := deps.store.GetCopilotPlan(ctx, req.PlanID)
	if errors.Is(err, db.ErrNotFound) || plan == nil {
		return nil, nil, "This action plan could not be found."
	}
	if err != nil {
		logging.FromContext(ctx, nil).Error("load copilot plan failed", "plan_id", req.PlanID, "err", err)
		return nil, nil, "Could not load this action plan. Please try again."
	}

	sess, err := deps.store.GetCopilotSession(ctx, plan.SessionID)
	if errors.Is(err, db.ErrNotFound) || sess == nil {
		return nil, nil, "The copilot session for this plan could not be found."
	}
	if err != nil {
		logging.FromContext(ctx, nil).Error("load copilot session for plan failed", "session_id", plan.SessionID, "err", err)
		return nil, nil, "Could not load the copilot session. Please try again."
	}

	if req.ActorUserID != plan.ActorUserID {
		return nil, nil, "Only the user who requested this plan can approve or cancel it."
	}
	if deps.allowsGuild != nil && plan.GuildID != "" && !deps.allowsGuild(plan.GuildID) {
		return nil, nil, "This bot is not configured for this server."
	}
	if req.ChannelID != sess.ChannelID || (req.GuildID != "" && req.GuildID != plan.GuildID) {
		return nil, nil, "This action plan can only be used inside its copilot session channel."
	}
	if plan.Role == string(copilot.RoleDM) && !req.CanManageGuild {
		return nil, nil, "Approving or cancelling a DM Copilot plan requires **Manage Server** or **Administrator** permissions."
	}
	return plan, sess, ""
}

func cancelCopilotPlanCore(ctx context.Context, deps copilotPlanDeps, req copilotPlanClickReq) copilotPlanClickResult {
	plan, _, errMsg := authorizeCopilotPlanClick(ctx, deps, req)
	if errMsg != "" {
		return copilotPlanClickResult{ephemeralErr: errMsg}
	}

	cancelled, err := deps.store.CancelCopilotPlan(ctx, plan.ID, req.ActorUserID)
	if err != nil {
		logging.FromContext(ctx, nil).Error("cancel copilot plan failed", "plan_id", plan.ID, "err", err)
		return copilotPlanClickResult{ephemeralErr: "Could not cancel this plan. Please try again."}
	}
	if !cancelled {
		return copilotPlanClickResult{ephemeralErr: "This plan has already been handled or expired."}
	}

	recordCopilotSystemReceipt(ctx, deps.store, plan.SessionID, fmt.Sprintf("[Plan cancelled: %s]", plan.Summary))

	embed := discord.Embed{
		Title:       "❌ Plan Cancelled",
		Color:       colorSlate,
		Description: discordfmt.Truncate(strings.TrimSpace(plan.Summary), discordfmt.EmbedDescriptionLimit),
		Footer: &discord.EmbedFooter{
			Text: "Cancelled by requester.",
		},
	}
	return copilotPlanClickResult{cardEmbed: &embed}
}

func approveCopilotPlanCore(ctx context.Context, deps copilotPlanDeps, req copilotPlanClickReq) copilotPlanClickResult {
	log := logging.FromContext(ctx, nil)
	plan, sess, errMsg := authorizeCopilotPlanClick(ctx, deps, req)
	if errMsg != "" {
		return copilotPlanClickResult{ephemeralErr: errMsg}
	}

	claimedPlan, claimed, err := deps.store.ClaimCopilotPlanForExecution(ctx, plan.ID, req.ActorUserID)
	if err != nil {
		log.Error("claim copilot plan failed", "plan_id", plan.ID, "err", err)
		return copilotPlanClickResult{ephemeralErr: "Could not claim this plan for execution. Please try again."}
	}
	if !claimed || claimedPlan == nil {
		return copilotPlanClickResult{ephemeralErr: "This plan has already been handled or expired."}
	}
	plan = claimedPlan

	var actions []copilot.PlanAction
	if err := json.Unmarshal(plan.Actions, &actions); err != nil || len(actions) == 0 {
		reason := "Stored plan actions could not be decoded."
		completeCopilotPlanResult(ctx, deps.store, plan.ID, db.CopilotPlanStatusFailed, copilotPlanExecResult{
			Aborted: true,
			Reason:  reason,
		})
		recordCopilotSystemReceipt(ctx, deps.store, plan.SessionID, fmt.Sprintf("[Plan failed: %s — %s]", plan.Summary, reason))
		embed := buildCopilotPlanOutcomeEmbed("⚠️ Plan Aborted", colorCrimson, plan.Summary, reason, nil)
		return copilotPlanClickResult{cardEmbed: &embed}
	}

	camp, err := deps.store.GetCampaign(ctx, plan.CampaignID)
	if err != nil || camp == nil {
		reason := "Campaign could not be loaded."
		completeCopilotPlanResult(ctx, deps.store, plan.ID, db.CopilotPlanStatusFailed, copilotPlanExecResult{
			Aborted: true,
			Reason:  reason,
		})
		recordCopilotSystemReceipt(ctx, deps.store, plan.SessionID, fmt.Sprintf("[Plan failed: %s — %s]", plan.Summary, reason))
		embed := buildCopilotPlanOutcomeEmbed("⚠️ Plan Aborted", colorCrimson, plan.Summary, reason, nil)
		return copilotPlanClickResult{cardEmbed: &embed}
	}

	// Optimistic concurrency guard: if the plan includes any campaign-config
	// mutation, verify the live campaign pack hash still matches the snapshot
	// captured when propose_plan ran so concurrent edits are never clobbered.
	if copilot.PlanHasConfigAction(actions) && plan.ConfigHash != "" {
		if copilot.ConfigHash(camp.Config) != plan.ConfigHash {
			reason := "Campaign config changed since this plan was proposed; ask Copilot to re-propose."
			completeCopilotPlanResult(ctx, deps.store, plan.ID, db.CopilotPlanStatusFailed, copilotPlanExecResult{
				Aborted: true,
				Reason:  reason,
			})
			recordCopilotSystemReceipt(ctx, deps.store, plan.SessionID, fmt.Sprintf("[Plan aborted: %s — campaign config changed concurrently]", plan.Summary))
			embed := buildCopilotPlanOutcomeEmbed("⚠️ Plan Aborted", colorCrimson, plan.Summary, reason, nil)
			return copilotPlanClickResult{cardEmbed: &embed}
		}
	}

	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		reason := "Stored campaign config could not be parsed."
		completeCopilotPlanResult(ctx, deps.store, plan.ID, db.CopilotPlanStatusFailed, copilotPlanExecResult{
			Aborted: true,
			Reason:  reason,
		})
		recordCopilotSystemReceipt(ctx, deps.store, plan.SessionID, fmt.Sprintf("[Plan failed: %s — %s]", plan.Summary, reason))
		embed := buildCopilotPlanOutcomeEmbed("⚠️ Plan Aborted", colorCrimson, plan.Summary, reason, nil)
		return copilotPlanClickResult{cardEmbed: &embed}
	}

	planRole := copilot.Role(plan.Role)
	receipts := make([]copilotStepReceipt, 0, len(actions))
	var ephemeralFollowups []string
	failed := false

	for idx := 0; idx < len(actions); {
		act := actions[idx]
		if !copilot.AllowedActionForRole(planRole, act.Kind) {
			receipts = append(receipts, copilotStepReceipt{
				Index:   idx + 1,
				Kind:    act.Kind,
				OK:      false,
				Message: fmt.Sprintf("action %q is not permitted for role %q", act.Kind, planRole),
			})
			failed = true
			break
		}

		// Execute contiguous campaign-config actions as one atomic pack batch
		// so cross-referencing mutations (e.g. upsert_persona + upsert_event)
		// validate together via pack.Marshal() just like propose_plan's dry-run.
		if copilot.IsConfigAction(act.Kind) {
			batchEnd := idx + 1
			for batchEnd < len(actions) && copilot.IsConfigAction(actions[batchEnd].Kind) && copilot.AllowedActionForRole(planRole, actions[batchEnd].Kind) {
				batchEnd++
			}
			batch := actions[idx:batchEnd]
			updatedPack, batchReceipts, batchErr := executeCopilotConfigBatch(ctx, deps, camp, pack, idx, batch)
			receipts = append(receipts, batchReceipts...)
			if batchErr != nil {
				failed = true
				break
			}
			pack = updatedPack
			idx = batchEnd
			continue
		}

		idemKey := fmt.Sprintf("copilot:%s:%d", plan.ID.String(), idx)
		msg, secretMsg, stepErr := executeCopilotDomainAction(ctx, deps, plan, sess, camp, pack, act, idemKey, req.ActorDisplayName, req.GuildID != "")
		if stepErr != nil {
			receipts = append(receipts, copilotStepReceipt{
				Index:   idx + 1,
				Kind:    act.Kind,
				OK:      false,
				Message: stepErr.Error(),
			})
			failed = true
			break
		}
		if secretMsg != "" {
			ephemeralFollowups = append(ephemeralFollowups, secretMsg)
		}
		receipts = append(receipts, copilotStepReceipt{
			Index:   idx + 1,
			Kind:    act.Kind,
			OK:      true,
			Message: msg,
		})
		idx++
	}

	status := db.CopilotPlanStatusExecuted
	title := "✅ Plan Executed"
	color := colorGreen
	if failed {
		status = db.CopilotPlanStatusFailed
		title = "⚠️ Plan Partially Failed"
		color = colorCrimson
	}

	completeCopilotPlanResult(ctx, deps.store, plan.ID, status, copilotPlanExecResult{Steps: receipts})
	recordCopilotSystemReceipt(ctx, deps.store, plan.SessionID, formatCopilotExecSystemReceipt(plan.Summary, failed, receipts))

	embed := buildCopilotPlanOutcomeEmbed(title, color, plan.Summary, "", receipts)
	return copilotPlanClickResult{
		cardEmbed:          &embed,
		ephemeralFollowups: ephemeralFollowups,
	}
}

func executeCopilotConfigBatch(
	ctx context.Context,
	deps copilotPlanDeps,
	camp *db.Campaign,
	basePack *campaignpack.Pack,
	startIdx int,
	batch []copilot.PlanAction,
) (*campaignpack.Pack, []copilotStepReceipt, error) {
	// Work on a deep clone parsed from basePack so a failed batch never
	// leaves basePack partially mutated in memory.
	baseRaw, err := basePack.Marshal()
	if err != nil {
		return nil, []copilotStepReceipt{{
			Index:   startIdx + 1,
			Kind:    batch[0].Kind,
			OK:      false,
			Message: fmt.Sprintf("serialize base campaign pack: %v", err),
		}}, err
	}
	draft, err := campaignpack.Parse(baseRaw)
	if err != nil {
		return nil, []copilotStepReceipt{{
			Index:   startIdx + 1,
			Kind:    batch[0].Kind,
			OK:      false,
			Message: fmt.Sprintf("parse base campaign pack: %v", err),
		}}, err
	}

	receipts := make([]copilotStepReceipt, 0, len(batch))
	for i, act := range batch {
		msg, aerr := copilot.ApplyConfigAction(draft, act)
		if aerr != nil {
			receipts = append(receipts, copilotStepReceipt{
				Index:   startIdx + i + 1,
				Kind:    act.Kind,
				OK:      false,
				Message: aerr.Error(),
			})
			return nil, receipts, aerr
		}
		receipts = append(receipts, copilotStepReceipt{
			Index:   startIdx + i + 1,
			Kind:    act.Kind,
			OK:      true,
			Message: msg,
		})
	}

	raw, err := draft.Marshal()
	if err != nil {
		receipts[len(receipts)-1].OK = false
		receipts[len(receipts)-1].Message = fmt.Sprintf("campaign pack validation failed: %v", err)
		return nil, receipts, err
	}
	validated, err := campaignpack.Parse(raw)
	if err != nil {
		receipts[len(receipts)-1].OK = false
		receipts[len(receipts)-1].Message = fmt.Sprintf("re-parse campaign pack: %v", err)
		return nil, receipts, err
	}
	if err := deps.store.UpdateCampaignConfig(ctx, camp.ID, raw); err != nil {
		receipts[len(receipts)-1].OK = false
		receipts[len(receipts)-1].Message = fmt.Sprintf("save campaign config: %v", err)
		return nil, receipts, err
	}
	camp.Config = raw

	now := time.Now().UTC()
	if deps.now != nil {
		now = deps.now()
	}
	log := logging.FromContext(ctx, nil)
	if len(validated.Fronts) > 0 {
		if _, serr := deps.store.SyncPackFronts(ctx, camp.ID, validated, now); serr != nil {
			log.Warn("copilot plan: sync pack fronts failed", "campaign_id", camp.ID, "err", serr)
		}
	}
	if copilot.PlanNeedsBroadcastSync(batch) {
		if serr := deps.store.SyncBroadcastSchedule(ctx, camp.ID, validated, now); serr != nil {
			log.Warn("copilot plan: sync broadcast schedule failed", "campaign_id", camp.ID, "err", serr)
		}
	}
	return validated, receipts, nil
}

func executeCopilotDomainAction(
	ctx context.Context,
	deps copilotPlanDeps,
	plan *db.CopilotPlan,
	sess *db.CopilotSession,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	act copilot.PlanAction,
	idemKey, actorDisplayName string,
	inGuild bool,
) (receipt string, ephemeralSecret string, err error) {
	if act.Kind == copilot.ActionLinkVTTActor {
		msg, lerr := executeCopilotLinkVTTActor(ctx, deps, plan, camp, act)
		return msg, "", lerr
	}
	if act.Kind == copilot.ActionManageVTTToken {
		return executeCopilotManageVTTToken(ctx, deps, plan, camp, act)
	}
	msg, derr := executeCopilotStandardDomainAction(ctx, deps, plan, sess, camp, pack, act, idemKey, actorDisplayName, inGuild)
	return msg, "", derr
}

func executeCopilotLinkVTTActor(
	ctx context.Context,
	deps copilotPlanDeps,
	plan *db.CopilotPlan,
	camp *db.Campaign,
	act copilot.PlanAction,
) (string, error) {
	var p struct {
		ExternalActorID   string `json:"external_actor_id"`
		DiscordUserID     string `json:"discord_user_id,omitempty"`
		PlayerCharacterID string `json:"player_character_id,omitempty"`
		IsPrimary         *bool  `json:"is_primary,omitempty"`
		Unlink            bool   `json:"unlink,omitempty"`
	}
	if err := json.Unmarshal(act.Params, &p); err != nil {
		return "", fmt.Errorf("invalid link_vtt_actor params: %w", err)
	}
	actorID := strings.TrimSpace(p.ExternalActorID)
	if actorID == "" {
		return "", fmt.Errorf("external_actor_id is required")
	}

	actors, err := deps.store.ListVTTActorsWithLinks(ctx, camp.ID)
	if err != nil {
		return "", fmt.Errorf("list vtt actors: %w", err)
	}
	var (
		matchedActor *vtt.ActorWithLink
		actorName    string
	)
	for i := range actors {
		if actors[i].Snapshot.ExternalActorID == actorID {
			a := actors[i]
			matchedActor = &a
			actorName = strings.TrimSpace(a.Snapshot.Name)
			break
		}
	}
	displayActor := fmt.Sprintf("`%s`", actorID)
	if actorName != "" {
		displayActor = fmt.Sprintf("**%s**", actorName)
	}

	planRole := copilot.Role(plan.Role)
	targetUserID := strings.TrimSpace(p.DiscordUserID)

	var pcID *uuid.UUID
	if pcIDStr := strings.TrimSpace(p.PlayerCharacterID); pcIDStr != "" {
		parsed, perr := uuid.Parse(pcIDStr)
		if perr != nil {
			return "", fmt.Errorf("player_character_id must be a valid UUID")
		}
		pcID = &parsed
	}

	if planRole == copilot.RolePlayer {
		if p.Unlink {
			return "", fmt.Errorf("players cannot unlink VTT actors")
		}
		if targetUserID == "" {
			targetUserID = plan.ActorUserID
		}
		if targetUserID != plan.ActorUserID {
			return "", fmt.Errorf("players can only link VTT actors to themselves")
		}
		if matchedActor == nil {
			return "", fmt.Errorf("VTT actor `%s` was not found in this campaign", actorID)
		}
		// Execution-time anti-hijack guard: re-verify current owner in case
		// another player or DM linked this actor between plan proposal and approval.
		ownerID, _ := copilot.EffectiveActorOwner(*matchedActor)
		if ownerID != "" && ownerID != plan.ActorUserID {
			return "", fmt.Errorf("VTT actor %s is already linked to another player", displayActor)
		}
		if pcID != nil {
			pcs, lerr := deps.store.ListPCs(ctx, camp.ID)
			if lerr != nil {
				return "", fmt.Errorf("list player characters: %w", lerr)
			}
			ownsPC := false
			for _, pc := range pcs {
				if pc.ID == *pcID && pc.DiscordUserID == plan.ActorUserID {
					ownsPC = true
					break
				}
			}
			if !ownsPC {
				return "", fmt.Errorf("you can only link your own player character record")
			}
		}
	} else {
		if p.Unlink {
			if err := deps.store.DeleteVTTActorLink(ctx, camp.ID, actorID); err != nil {
				if errors.Is(err, vtt.ErrNotFound) {
					return "", fmt.Errorf("no explicit link found for VTT actor %s", displayActor)
				}
				return "", fmt.Errorf("delete vtt actor link: %w", err)
			}
			return fmt.Sprintf("Unlinked VTT actor %s", displayActor), nil
		}
		if targetUserID == "" {
			return "", fmt.Errorf("discord_user_id is required when linking a VTT actor as DM")
		}
		if matchedActor == nil {
			return "", fmt.Errorf("VTT actor `%s` was not found in this campaign", actorID)
		}
	}

	isPrimary := true
	if p.IsPrimary != nil {
		isPrimary = *p.IsPrimary
	}
	if _, err := deps.store.UpsertVTTActorLink(ctx, vtt.ActorLink{
		CampaignID:        camp.ID,
		ExternalActorID:   actorID,
		DiscordUserID:     targetUserID,
		PlayerCharacterID: pcID,
		IsPrimary:         isPrimary,
	}); err != nil {
		return "", fmt.Errorf("save vtt actor link: %w", err)
	}
	if isPrimary {
		return fmt.Sprintf("Linked %s to <@%s> (primary)", displayActor, targetUserID), nil
	}
	return fmt.Sprintf("Linked %s to <@%s>", displayActor, targetUserID), nil
}

func executeCopilotManageVTTToken(
	ctx context.Context,
	deps copilotPlanDeps,
	plan *db.CopilotPlan,
	camp *db.Campaign,
	act copilot.PlanAction,
) (receipt string, ephemeralSecret string, err error) {
	if copilot.Role(plan.Role) != copilot.RoleDM {
		return "", "", fmt.Errorf("manage_vtt_token is restricted to DM Copilot")
	}
	var p struct {
		Operation string `json:"operation"`
		Label     string `json:"label,omitempty"`
		TokenID   string `json:"token_id,omitempty"`
	}
	if err := json.Unmarshal(act.Params, &p); err != nil {
		return "", "", fmt.Errorf("invalid manage_vtt_token params: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(p.Operation)) {
	case "create":
		label := strings.TrimSpace(p.Label)
		if label == "" {
			return "", "", fmt.Errorf("label is required when operation is create")
		}
		rawToken, tokenHash, err := vtt.GenerateToken()
		if err != nil {
			return "", "", fmt.Errorf("generate vtt bridge token: %w", err)
		}
		tok, err := deps.store.CreateBridgeToken(ctx, camp.ID, label, tokenHash)
		if err != nil {
			return "", "", fmt.Errorf("create vtt bridge token: %w", err)
		}
		// Never embed rawToken in the public receipt, DB, or logs; return it
		// strictly through the ephemeral followup channel.
		ephemeralMsg := fmt.Sprintf(
			"🔐 **VTT Bridge Token** (`%s`, id `%s`)\nShown once — copy into Foundry `discord-dnd-bridge` settings:\n```\n%s\n```",
			tok.Label, tok.ID, rawToken,
		)
		return fmt.Sprintf("Minted VTT bridge token **%s** (sent privately in an ephemeral message)", tok.Label), ephemeralMsg, nil

	case "revoke":
		tokenID, err := uuid.Parse(strings.TrimSpace(p.TokenID))
		if err != nil {
			return "", "", fmt.Errorf("token_id must be a valid UUID")
		}
		if err := deps.store.RevokeBridgeToken(ctx, camp.ID, tokenID); err != nil {
			if errors.Is(err, vtt.ErrNotFound) {
				return "", "", fmt.Errorf("VTT bridge token `%s` was not found or is already revoked", tokenID)
			}
			return "", "", fmt.Errorf("revoke vtt bridge token: %w", err)
		}
		return fmt.Sprintf("Revoked VTT bridge token `%s`", tokenID), "", nil

	default:
		return "", "", fmt.Errorf("operation must be \"create\" or \"revoke\"")
	}
}

func executeCopilotStandardDomainAction(
	ctx context.Context,
	deps copilotPlanDeps,
	plan *db.CopilotPlan,
	sess *db.CopilotSession,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	act copilot.PlanAction,
	idemKey, actorDisplayName string,
	inGuild bool,
) (string, error) {
	now := time.Now().UTC()
	if deps.now != nil {
		now = deps.now()
	}
	corrID := logging.CorrelationIDFromContext(ctx)

	switch act.Kind {
	// --- DM operational actions ---
	case copilot.ActionSetClock:
		var p struct {
			Key          string              `json:"key"`
			Label        string              `json:"label"`
			Unit         string              `json:"unit,omitempty"`
			MaxValue     int64               `json:"max_value"`
			CurrentValue *int64              `json:"current_value,omitempty"`
			Direction    trackers.Direction  `json:"direction,omitempty"`
			HardCapped   bool                `json:"hard_capped,omitempty"`
			Visibility   trackers.Visibility `json:"visibility,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid set_clock params: %w", err)
		}
		dir := p.Direction
		if dir == "" {
			dir = trackers.DirectionCountUp
		}
		vis := p.Visibility
		if vis == "" {
			vis = trackers.VisibilityPublic
		}
		cur := int64(0)
		if p.CurrentValue != nil {
			cur = *p.CurrentValue
		} else if dir == trackers.DirectionCountDown {
			cur = p.MaxValue
		}
		saved, err := deps.store.UpsertClock(ctx, trackers.Clock{
			CampaignID:   camp.ID,
			Key:          strings.TrimSpace(p.Key),
			Label:        strings.TrimSpace(p.Label),
			Unit:         strings.TrimSpace(p.Unit),
			CurrentValue: cur,
			MaxValue:     p.MaxValue,
			Direction:    dir,
			HardCapped:   p.HardCapped,
			Visibility:   vis,
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Saved clock **%s** (`%s`): %s", saved.Label, saved.Key, formatClockValue(saved)), nil

	case copilot.ActionTickClock:
		var p struct {
			Key    string `json:"key"`
			Delta  int64  `json:"delta"`
			Reason string `json:"reason,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid tick_clock params: %w", err)
		}
		updated, _, err := deps.store.TickClock(
			ctx, camp.ID, strings.TrimSpace(p.Key), p.Delta,
			plan.ActorUserID, trackerSourceCopilot, strings.TrimSpace(p.Reason), idemKey,
		)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Ticked **%s** (`%s`) by `%+d` → %s", updated.Label, updated.Key, p.Delta, formatClockValue(updated)), nil

	case copilot.ActionResetClock:
		var p struct {
			Key    string `json:"key"`
			Reason string `json:"reason,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid reset_clock params: %w", err)
		}
		updated, _, err := deps.store.ResetClock(
			ctx, camp.ID, strings.TrimSpace(p.Key),
			plan.ActorUserID, trackerSourceCopilot, strings.TrimSpace(p.Reason), idemKey,
		)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Reset **%s** (`%s`) to %s", updated.Label, updated.Key, formatClockValue(updated)), nil

	case copilot.ActionAdjustMeter:
		var p struct {
			CharacterID   string `json:"character_id,omitempty"`
			CharacterName string `json:"character_name,omitempty"`
			Key           string `json:"key"`
			Label         string `json:"label,omitempty"`
			Delta         int64  `json:"delta"`
			Reason        string `json:"reason,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid adjust_meter params: %w", err)
		}
		charID, charName, err := resolveCopilotMeterCharacter(ctx, deps.store, camp.ID, p.CharacterID, p.CharacterName)
		if err != nil {
			return "", err
		}
		updated, _, err := deps.store.UpsertAndAdjustCharacterTracker(ctx, db.TrackerUpsertAdjustParams{
			CampaignID:     camp.ID,
			CharacterID:    charID,
			Key:            strings.TrimSpace(p.Key),
			Label:          strings.TrimSpace(p.Label),
			Delta:          p.Delta,
			ActorUserID:    plan.ActorUserID,
			Source:         trackerSourceCopilot,
			Reason:         strings.TrimSpace(p.Reason),
			IdempotencyKey: idemKey,
			CorrelationID:  corrID,
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Adjusted **%s**'s %s (`%s`) by `%+d` → **%d**", charName, updated.Label, updated.Key, p.Delta, updated.Value), nil

	case copilot.ActionSendDrop:
		var p struct {
			RecipientUserID string              `json:"recipient_user_id"`
			Kind            drops.Kind          `json:"kind"`
			Title           string              `json:"title"`
			SealedSummary   string              `json:"sealed_summary"`
			RevealPayload   drops.RevealPayload `json:"reveal_payload"`
			PersonaKey      string              `json:"persona_key,omitempty"`
			OptInTag        string              `json:"opt_in_tag,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid send_drop params: %w", err)
		}
		recipient := strings.TrimSpace(p.RecipientUserID)
		optInTag := strings.TrimSpace(p.OptInTag)
		if optInTag != "" {
			optedIn, oerr := deps.store.IsPlayerOptedIn(ctx, camp.ID, recipient, optInTag)
			if oerr != nil {
				return "", fmt.Errorf("check recipient opt-in: %w", oerr)
			}
			if !drops.CanDeliverWithConsent(pack, optInTag, optedIn) {
				return "", fmt.Errorf("recipient <@%s> has not opted in to `%s` (or campaign module is disabled)", recipient, optInTag)
			}
		}
		charID, _ := deps.store.FindPlayerCharacterByUser(ctx, camp.ID, recipient)
		createdDrop, created, err := deps.store.CreateSealedDrop(ctx, db.SealedDrop{
			CampaignID:      camp.ID,
			RecipientUserID: recipient,
			CharacterID:     charID,
			Kind:            p.Kind,
			Title:           strings.TrimSpace(p.Title),
			PersonaKey:      strings.TrimSpace(p.PersonaKey),
			SealedSummary:   strings.TrimSpace(p.SealedSummary),
			RevealPayload:   p.RevealPayload,
			OptInTag:        optInTag,
			IdempotencyKey:  idemKey,
		})
		if err != nil {
			return "", err
		}
		if !created {
			return fmt.Sprintf("Sealed drop **%s** already created (`%s`)", createdDrop.Title, createdDrop.ID), nil
		}
		if deps.deliverDropDM != nil {
			if derr := deps.deliverDropDM(createdDrop, pack); derr != nil {
				_ = deps.store.MarkDropDeliveryFailed(ctx, createdDrop.ID, derr.Error())
				return fmt.Sprintf("Saved sealed %s **%s** for <@%s> (DM closed; claimable via `/drops list`)", createdDrop.Kind, createdDrop.Title, recipient), nil
			}
			_ = deps.store.MarkDropDelivered(ctx, createdDrop.ID)
		}
		return fmt.Sprintf("Sent sealed %s **%s** to <@%s>", createdDrop.Kind, createdDrop.Title, recipient), nil

	case copilot.ActionInviteEvent:
		var p struct {
			EventKey     string `json:"event_key"`
			TargetUserID string `json:"target_user_id"`
			HookNote     string `json:"hook_note,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid invite_event params: %w", err)
		}
		if !pack.ModuleEnabled("events") {
			return "", fmt.Errorf("between-session events module is disabled")
		}
		key := strings.TrimSpace(p.EventKey)
		spec, ok := pack.Events[key]
		if !ok {
			return "", fmt.Errorf("event `%s` is not configured in the campaign pack", key)
		}
		targetUserID := strings.TrimSpace(p.TargetUserID)
		note := strings.TrimSpace(p.HookNote)

		var charID *uuid.UUID
		charName := targetUserID
		if pcs, listErr := deps.store.ListPCs(ctx, camp.ID); listErr == nil {
			for _, pc := range pcs {
				if pc.DiscordUserID == targetUserID {
					id := pc.ID
					charID = &id
					if n := strings.TrimSpace(pc.Name); n != "" {
						charName = n
					}
					break
				}
			}
		}

		if spec.IsDMOnly() {
			inv, _, err := deps.store.CreateEventInvite(ctx, db.EventInvite{
				CampaignID:     camp.ID,
				EventTypeKey:   key,
				TargetUserID:   targetUserID,
				CharacterID:    charID,
				CharacterName:  charName,
				HookNote:       note,
				Status:         db.EventInviteStatusOffered,
				IdempotencyKey: idemKey,
				DecidedBy:      plan.ActorUserID,
				DecidedAt:      &now,
			})
			if err != nil {
				return "", fmt.Errorf("create offered event invite: %w", err)
			}
			postChannel := strings.TrimSpace(pack.Channels.DowntimeChannelID)
			if postChannel == "" {
				postChannel = sess.ChannelID
			}
			if deps.postEventOffer != nil {
				if perr := deps.postEventOffer(postChannel, pack, *inv, spec, actorDisplayName); perr != nil {
					_, _, _ = deps.store.TransitionEventInviteStatus(ctx, inv.ID, db.EventInviteStatusOffered, db.EventInviteStatusRejected, plan.ActorUserID, nil)
					return "", fmt.Errorf("post event offer card: %w", perr)
				}
			}
			return fmt.Sprintf("Sent invitation for **%s** to <@%s> in <#%s>", spec.Label, targetUserID, postChannel), nil
		}

		if deps.launchAsyncEvent == nil {
			return "", fmt.Errorf("event launcher is not configured")
		}
		_, postChannel, _, userErrMsg, err := deps.launchAsyncEvent(
			ctx, plan.GuildID, sess.ChannelID, idemKey, camp, pack, key, spec, note,
			eventStartTarget{
				userID:      targetUserID,
				displayName: charName,
				invitedByID: plan.ActorUserID,
			},
		)
		if err != nil {
			return "", err
		}
		if userErrMsg != "" {
			return "", errors.New(userErrMsg)
		}
		return fmt.Sprintf("Started event **%s** for <@%s> in <#%s>", spec.Label, targetUserID, postChannel), nil

	case copilot.ActionTriggerWorldTick:
		var p struct {
			FrontKey string `json:"front_key,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid trigger_world_tick params: %w", err)
		}
		if deps.queue == nil {
			return "", fmt.Errorf("background job queue is not configured")
		}
		if _, err := deps.store.SyncPackFronts(ctx, camp.ID, pack, now); err != nil {
			return "", fmt.Errorf("sync pack fronts: %w", err)
		}
		frontKey := strings.TrimSpace(p.FrontKey)
		allocated, err := deps.store.AllocateManualWorldTick(ctx, camp.ID, frontKey)
		if err != nil {
			return "", fmt.Errorf("allocate world tick: %w", err)
		}
		if len(allocated) == 0 {
			if frontKey != "" {
				return "", fmt.Errorf("no active front found with key `%s`", frontKey)
			}
			return "", fmt.Errorf("no active fronts to tick")
		}
		var names []string
		for _, f := range allocated {
			payload := queue.WorldTickPayload{
				CampaignID: camp.ID.String(),
				GuildID:    plan.GuildID,
				ChannelID:  sess.ChannelID,
				FrontID:    f.ID.String(),
				TickEpoch:  f.LastTickEpoch,
			}
			if err := deps.queue.Enqueue(ctx, queue.JobWorldTick, payload); err != nil {
				return "", fmt.Errorf("enqueue world tick for `%s`: %w", f.Key, err)
			}
			names = append(names, fmt.Sprintf("`%s` (epoch %d)", f.Key, f.LastTickEpoch))
		}
		return fmt.Sprintf("Queued %d world front tick%s: %s", len(names), plural(len(names), "", "s"), strings.Join(names, ", ")), nil

	case copilot.ActionTriggerBroadcast:
		var p struct {
			Note string `json:"note,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid trigger_broadcast params: %w", err)
		}
		if deps.queue == nil {
			return "", fmt.Errorf("background job queue is not configured")
		}
		_ = deps.store.SyncBroadcastSchedule(ctx, camp.ID, pack, now)
		sched, err := deps.store.AllocateManualBroadcastWindow(ctx, camp.ID)
		if err != nil {
			return "", fmt.Errorf("allocate broadcast window: %w", err)
		}
		windowKey := broadcast.WindowKey(sched.LastWindowEpoch)
		targetChannel := strings.TrimSpace(pack.Channels.BroadcastChannelID)
		if targetChannel == "" {
			targetChannel = sess.ChannelID
		}
		payload := queue.GenerateBroadcastPayload{
			CampaignID: camp.ID.String(),
			GuildID:    plan.GuildID,
			ChannelID:  targetChannel,
			WindowKey:  windowKey,
			Force:      false,
		}
		if err := deps.queue.Enqueue(ctx, queue.JobGenerateBroadcast, payload); err != nil {
			return "", fmt.Errorf("enqueue broadcast job: %w", err)
		}
		return fmt.Sprintf("Queued in-world broadcast (`%s`) for **%s**", windowKey, camp.Name), nil

	// --- Player domain actions ---
	case copilot.ActionShopBuy:
		var p struct {
			ItemKey  string `json:"item_key"`
			Quantity int    `json:"quantity,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid shop_buy params: %w", err)
		}
		if !pack.ModuleEnabled("catalog") || pack.Catalog == nil {
			return "", fmt.Errorf("the catalog storefront module is disabled")
		}
		key := strings.TrimSpace(p.ItemKey)
		spec, ok := pack.Catalog.Items[key]
		if !ok {
			return "", fmt.Errorf("item `%s` was not found in the catalog", key)
		}
		qty := p.Quantity
		if qty <= 0 {
			qty = 1
		}
		if qty > copilot.MaxShopBuyQuantity {
			return "", fmt.Errorf("quantity %d exceeds max %d", qty, copilot.MaxShopBuyQuantity)
		}
		mode := catalog.ApprovalMode(pack)
		for q := 0; q < qty; q++ {
			unitKey := idemKey
			if q > 0 {
				unitKey = fmt.Sprintf("%s:%d", idemKey, q)
			}
			order, created, err := deps.store.ExecuteCatalogOrder(ctx, db.CatalogOrderParams{
				CampaignID:     camp.ID,
				UserID:         plan.ActorUserID,
				OrderKind:      catalog.OrderKindPurchase,
				ItemKey:        key,
				ItemName:       spec.Name,
				CurrencyKey:    spec.CurrencyKey,
				CurrencyCost:   spec.Price,
				ClockKey:       spec.ClockKey,
				ClockCost:      spec.ClockCost,
				StockLimit:     spec.StockLimit,
				PerPlayerLimit: spec.PerPlayerLimit,
				OutputItemRef:  spec.VTTItemRef,
				OutputQuantity: spec.EffectiveQuantity(),
				ApprovalMode:   mode,
				IdempotencyKey: unitKey,
				CorrelationID:  corrID,
			})
			if err != nil {
				return "", errors.New(formatCatalogOrderError(spec.Name, err))
			}
			if created && mode != campaignpack.ApprovalModeDMReview && deps.postShopAudit != nil {
				deps.postShopAudit(pack, plan.ActorUserID, "purchased", order)
			}
		}
		suffix := ""
		if mode == campaignpack.ApprovalModeDMReview {
			suffix = " (queued for DM review)"
		}
		if qty > 1 {
			return fmt.Sprintf("Purchased %dx **%s**%s", qty, spec.Name, suffix), nil
		}
		return fmt.Sprintf("Purchased **%s**%s", spec.Name, suffix), nil

	case copilot.ActionShopSell:
		var p struct {
			ItemKey  string `json:"item_key"`
			Quantity int    `json:"quantity,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid shop_sell params: %w", err)
		}
		if !pack.ModuleEnabled("catalog") || pack.Catalog == nil {
			return "", fmt.Errorf("the catalog storefront module is disabled")
		}
		key := strings.TrimSpace(p.ItemKey)
		spec, ok := pack.Catalog.Items[key]
		if !ok {
			return "", fmt.Errorf("item was not found in the catalog")
		}
		qty := p.Quantity
		if qty <= 0 {
			qty = 1
		}
		if qty > copilot.MaxShopBuyQuantity {
			return "", fmt.Errorf("quantity %d exceeds max %d", qty, copilot.MaxShopBuyQuantity)
		}
		unitSell := spec.EffectiveSellPrice(pack.Catalog.EffectiveSellRatio())
		if unitSell <= 0 || strings.TrimSpace(spec.CurrencyKey) == "" {
			return "", fmt.Errorf("**%s** cannot be sold to the shop", spec.Name)
		}
		mode := catalog.ApprovalMode(pack)
		order, created, err := deps.store.ExecuteCatalogSell(ctx, db.CatalogSellParams{
			CampaignID:     camp.ID,
			UserID:         plan.ActorUserID,
			ItemKey:        key,
			ItemName:       spec.Name,
			ItemRef:        spec.VTTItemRef,
			Quantity:       qty,
			CurrencyKey:    spec.CurrencyKey,
			UnitSellPrice:  int64(unitSell),
			ApprovalMode:   mode,
			IdempotencyKey: idemKey,
			CorrelationID:  corrID,
		})
		if err != nil {
			return "", errors.New(formatCatalogOrderError(spec.Name, err))
		}
		if created && mode != campaignpack.ApprovalModeDMReview && deps.postShopAudit != nil {
			deps.postShopAudit(pack, plan.ActorUserID, "sold", order)
		}
		totalProceeds := int64(unitSell) * int64(qty)
		suffix := ""
		if mode == campaignpack.ApprovalModeDMReview {
			suffix = " (queued for DM review)"
		}
		if qty > 1 {
			return fmt.Sprintf("Sold %d× **%s** for **%d %s**%s", qty, spec.Name, totalProceeds, spec.CurrencyKey, suffix), nil
		}
		return fmt.Sprintf("Sold **%s** for **%d %s**%s", spec.Name, totalProceeds, spec.CurrencyKey, suffix), nil

	case copilot.ActionShopUse:
		var p struct {
			ItemKey  string `json:"item_key,omitempty"`
			Item     string `json:"item,omitempty"`
			Quantity int    `json:"quantity,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid shop_use params: %w", err)
		}
		if !pack.ModuleEnabled("catalog") {
			return "", fmt.Errorf("the catalog storefront module is disabled")
		}
		rawItem := strings.TrimSpace(p.ItemKey)
		if rawItem == "" {
			rawItem = strings.TrimSpace(p.Item)
		}
		if rawItem == "" {
			return "", fmt.Errorf("item_key (or item) is required")
		}
		qty := p.Quantity
		if qty <= 0 {
			qty = 1
		}
		if qty > copilot.MaxShopBuyQuantity {
			return "", fmt.Errorf("quantity %d exceeds max %d", qty, copilot.MaxShopBuyQuantity)
		}
		snap, _ := deps.store.GetCharacterSnapshotByUser(ctx, camp.ID, plan.ActorUserID)
		itemKey, itemName, itemRef := catalog.ResolveOwnedItem(pack, snap, rawItem)
		mode := catalog.ApprovalMode(pack)
		order, created, err := deps.store.ExecuteCatalogUse(ctx, db.CatalogUseParams{
			CampaignID:     camp.ID,
			UserID:         plan.ActorUserID,
			ItemKey:        itemKey,
			ItemName:       itemName,
			ItemRef:        itemRef,
			Quantity:       qty,
			ApprovalMode:   mode,
			IdempotencyKey: idemKey,
			CorrelationID:  corrID,
		})
		if err != nil {
			return "", errors.New(formatCatalogOrderError(itemName, err))
		}
		if created && mode != campaignpack.ApprovalModeDMReview && deps.postShopAudit != nil {
			deps.postShopAudit(pack, plan.ActorUserID, "used", order)
		}
		suffix := ""
		if mode == campaignpack.ApprovalModeDMReview {
			suffix = " (queued for DM review)"
		}
		return fmt.Sprintf("Used %d× **%s**%s", qty, itemName, suffix), nil

	case copilot.ActionShopCraft:
		var p struct {
			RecipeKey string `json:"recipe_key"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid shop_craft params: %w", err)
		}
		if !pack.ModuleEnabled("catalog") || pack.Catalog == nil {
			return "", fmt.Errorf("the catalog storefront module is disabled")
		}
		key := strings.TrimSpace(p.RecipeKey)
		spec, ok := pack.Catalog.Recipes[key]
		if !ok {
			return "", fmt.Errorf("recipe `%s` was not found in the catalog", key)
		}
		mode := catalog.ApprovalMode(pack)
		order, created, err := deps.store.ExecuteCatalogOrder(ctx, db.CatalogOrderParams{
			CampaignID:     camp.ID,
			UserID:         plan.ActorUserID,
			OrderKind:      catalog.OrderKindCraft,
			ItemKey:        key,
			ItemName:       spec.Name,
			CurrencyKey:    spec.CurrencyKey,
			CurrencyCost:   spec.CurrencyCost,
			ClockKey:       spec.ClockKey,
			ClockCost:      spec.ClockCost,
			StockLimit:     spec.StockLimit,
			PerPlayerLimit: spec.PerPlayerLimit,
			Inputs:         spec.Inputs,
			OutputItemRef:  spec.OutputItemRef,
			OutputQuantity: spec.EffectiveOutputQuantity(),
			ApprovalMode:   mode,
			IdempotencyKey: idemKey,
			CorrelationID:  corrID,
		})
		if err != nil {
			return "", errors.New(formatCatalogOrderError(spec.Name, err))
		}
		if created && mode != campaignpack.ApprovalModeDMReview && deps.postShopAudit != nil {
			deps.postShopAudit(pack, plan.ActorUserID, "crafted", order)
		}
		if mode == campaignpack.ApprovalModeDMReview {
			return fmt.Sprintf("Crafted **%s** (queued for DM review)", spec.Name), nil
		}
		return fmt.Sprintf("Crafted **%s**", spec.Name), nil

	case copilot.ActionStartEvent:
		var p struct {
			EventKey string `json:"event_key"`
			Note     string `json:"note,omitempty"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid start_event params: %w", err)
		}
		if !pack.ModuleEnabled("events") {
			return "", fmt.Errorf("between-session events module is disabled")
		}
		key := strings.TrimSpace(p.EventKey)
		spec, ok := pack.Events[key]
		if !ok {
			return "", fmt.Errorf("event `%s` is not configured in the campaign pack", key)
		}
		if spec.IsDMOnly() {
			return "", fmt.Errorf("event `%s` is DM-only and cannot be started by a player", key)
		}
		if deps.launchAsyncEvent == nil {
			return "", fmt.Errorf("event launcher is not configured")
		}
		_, postChannel, _, userErrMsg, err := deps.launchAsyncEvent(
			ctx, plan.GuildID, sess.ChannelID, idemKey, camp, pack, key, spec, strings.TrimSpace(p.Note),
			eventStartTarget{
				userID:      plan.ActorUserID,
				displayName: actorDisplayName,
			},
		)
		if err != nil {
			return "", err
		}
		if userErrMsg != "" {
			return "", errors.New(userErrMsg)
		}
		return fmt.Sprintf("Started event **%s** in <#%s>", spec.Label, postChannel), nil

	case copilot.ActionClaimDrop:
		var p struct {
			DropID   string `json:"drop_id"`
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid claim_drop params: %w", err)
		}
		dropUUID, err := uuid.Parse(strings.TrimSpace(p.DropID))
		if err != nil {
			return "", fmt.Errorf("invalid drop_id")
		}
		targetStatus, ok := dropActionToStatus(strings.ToLower(strings.TrimSpace(p.Decision)))
		if !ok {
			return "", fmt.Errorf("unsupported drop decision %q", p.Decision)
		}
		existing, err := deps.store.GetSealedDrop(ctx, dropUUID)
		if errors.Is(err, drops.ErrNotFound) || existing == nil {
			return "", fmt.Errorf("sealed drop could not be found")
		}
		if err != nil {
			return "", fmt.Errorf("load sealed drop: %w", err)
		}
		// Defense-in-depth scope check: ensure the drop belongs to this
		// campaign and this exact player before attempting ClaimSealedDrop.
		if existing.CampaignID != camp.ID || existing.RecipientUserID != plan.ActorUserID {
			return "", fmt.Errorf("you can only claim your own sealed drops in this campaign")
		}
		externalActorID := ""
		if targetStatus == drops.StatusOpened || targetStatus == drops.StatusAccepted {
			if snap, serr := deps.store.GetCharacterSnapshotByUser(ctx, camp.ID, plan.ActorUserID); serr == nil && snap != nil {
				externalActorID = snap.ExternalActorID
			}
		}
		claimedDrop, claimed, err := deps.store.ClaimSealedDrop(ctx, dropUUID, plan.ActorUserID, targetStatus, externalActorID, corrID)
		if err != nil {
			return "", errors.New(formatDropClaimError(err))
		}
		if !claimed {
			return "", fmt.Errorf("drop **%s** was already %s", claimedDrop.Title, claimedDrop.Status)
		}
		if deps.postDropAudit != nil {
			deps.postDropAudit(pack, plan.ActorUserID, claimedDrop)
		}
		if inGuild && deps.sendDropReceiptDM != nil && (claimedDrop.Status == drops.StatusOpened || claimedDrop.Status == drops.StatusAccepted) {
			deps.sendDropReceiptDM(ctx, plan.ActorUserID, claimedDrop, buildDropRevealEmbed(claimedDrop, pack))
		}
		if claimedDrop.Status == drops.StatusDeclined {
			return fmt.Sprintf("Declined sealed drop **%s**", claimedDrop.Title), nil
		}
		reveal := strings.TrimSpace(claimedDrop.RevealPayload.RevealText)
		if reveal != "" {
			return fmt.Sprintf("Claimed **%s** (%s) — %s", claimedDrop.Title, claimedDrop.Status, truncateRunesUTF8(reveal, maxCopilotDropRevealPreviewRunes)), nil
		}
		return fmt.Sprintf("Claimed **%s** (%s)", claimedDrop.Title, claimedDrop.Status), nil

	case copilot.ActionSetDropOptIn:
		var p struct {
			OptInTag string `json:"opt_in_tag"`
			Enabled  *bool  `json:"enabled"`
		}
		if err := json.Unmarshal(act.Params, &p); err != nil {
			return "", fmt.Errorf("invalid set_drop_opt_in params: %w", err)
		}
		tag := strings.TrimSpace(p.OptInTag)
		if err := drops.ValidateOptInTag(tag); err != nil {
			return "", err
		}
		if p.Enabled == nil {
			return "", fmt.Errorf("enabled boolean is required")
		}
		if _, err := deps.store.SetPlayerDropOptIn(ctx, camp.ID, plan.ActorUserID, tag, *p.Enabled); err != nil {
			return "", err
		}
		state := "disabled"
		if *p.Enabled {
			state = "enabled"
		}
		return fmt.Sprintf("Set drop opt-in `%s` to %s", tag, state), nil

	default:
		return "", fmt.Errorf("unsupported action kind %q", act.Kind)
	}
}

func resolveCopilotMeterCharacter(ctx context.Context, store copilotPlanStore, campaignID uuid.UUID, charIDStr, charName string) (uuid.UUID, string, error) {
	if idStr := strings.TrimSpace(charIDStr); idStr != "" {
		id, err := uuid.Parse(idStr)
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("invalid character_id %q", idStr)
		}
		name := strings.TrimSpace(charName)
		if name == "" {
			if pcs, listErr := store.ListPCs(ctx, campaignID); listErr == nil {
				for _, pc := range pcs {
					if pc.ID == id {
						name = pc.Name
						break
					}
				}
			}
		}
		if name == "" {
			name = id.String()
		}
		return id, name, nil
	}
	name := strings.TrimSpace(charName)
	if name == "" {
		return uuid.Nil, "", fmt.Errorf("character_id or character_name is required")
	}
	pc, err := store.GetPCByName(ctx, campaignID, name)
	if errors.Is(err, db.ErrNotFound) || pc == nil {
		return uuid.Nil, "", fmt.Errorf("no character named %q found in this campaign", name)
	}
	if err != nil {
		return uuid.Nil, "", err
	}
	return pc.ID, pc.Name, nil
}

func completeCopilotPlanResult(ctx context.Context, store copilotPlanStore, planID uuid.UUID, status string, res copilotPlanExecResult) {
	raw, err := json.Marshal(res)
	if err != nil {
		raw = json.RawMessage(`{}`)
	}
	if err := store.CompleteCopilotPlan(ctx, planID, status, raw); err != nil {
		logging.FromContext(ctx, nil).Warn("complete copilot plan failed", "plan_id", planID, "status", status, "err", err)
	}
}

// recordCopilotSystemReceipt allocates a fresh monotonic turn_seq (with
// idleTTL=0 so it never triggers an idle context reset) and persists a compact
// system_receipt turn so subsequent copilot turns see what was executed or
// cancelled without ever colliding on UNIQUE(session_id, turn_seq, role).
func recordCopilotSystemReceipt(ctx context.Context, store copilotPlanStore, sessionID uuid.UUID, content string) {
	compact := truncateRunesUTF8(strings.TrimSpace(content), maxCopilotReceiptRunes)
	if compact == "" {
		return
	}
	_, nextSeq, _, err := store.ReserveCopilotTurn(ctx, sessionID, 0)
	if err != nil {
		logging.FromContext(ctx, nil).Warn("reserve turn seq for copilot receipt failed", "session_id", sessionID, "err", err)
		return
	}
	if err := store.RecordCopilotTurn(ctx, db.CopilotTurn{
		SessionID: sessionID,
		TurnSeq:   nextSeq,
		Role:      db.CopilotTurnRoleSystemReceipt,
		Content:   compact,
	}); err != nil {
		logging.FromContext(ctx, nil).Warn("record copilot system receipt failed", "session_id", sessionID, "turn_seq", nextSeq, "err", err)
	}
}

func formatCopilotExecSystemReceipt(summary string, failed bool, receipts []copilotStepReceipt) string {
	status := "Plan executed"
	if failed {
		status = "Plan partially failed"
	}
	parts := make([]string, 0, len(receipts))
	for _, r := range receipts {
		mark := "ok"
		if !r.OK {
			mark = "failed"
		}
		parts = append(parts, fmt.Sprintf("%d.%s(%s)", r.Index, r.Kind, mark))
	}
	return truncateRunesUTF8(
		fmt.Sprintf("[%s: %s | %s]", status, strings.TrimSpace(summary), strings.Join(parts, ", ")),
		maxCopilotReceiptRunes,
	)
}

func buildCopilotPlanOutcomeEmbed(title string, color int, summary, abortReason string, receipts []copilotStepReceipt) discord.Embed {
	var b strings.Builder
	if s := strings.TrimSpace(summary); s != "" {
		b.WriteString(s)
	}
	if r := strings.TrimSpace(abortReason); r != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(r)
	}
	if len(receipts) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		for _, step := range receipts {
			icon := "✅"
			if !step.OK {
				icon = "❌"
			}
			fmt.Fprintf(&b, "%s Step %d: %s\n", icon, step.Index, step.Message)
		}
	}
	return discord.Embed{
		Title:       title,
		Color:       color,
		Description: discordfmt.Truncate(strings.TrimSpace(b.String()), discordfmt.EmbedDescriptionLimit),
	}
}
