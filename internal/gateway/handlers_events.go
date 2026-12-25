package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

const (
	// eventButtonPrefix namespaces component custom IDs for async event controls.
	eventButtonPrefix = "ev"

	// eventInviteButtonPrefix namespaces component custom IDs for DM review
	// controls (Dispatch / Reject) on rolled post-session event invites (#89).
	eventInviteButtonPrefix = "evinv"

	// eventListComponentPrefix namespaces component custom IDs for the /event
	// list inspect select menu and Back to List button (#93).
	eventListComponentPrefix = "evlist"
	eventListInspectCustomID = eventListComponentPrefix + ":inspect"
	eventListBackCustomID    = eventListComponentPrefix + ":back"

	// eventOfferButtonPrefix namespaces component custom IDs for player-facing
	// Accept / Decline buttons on DM-dispatched dm_only offer cards (#93).
	eventOfferButtonPrefix = "evoffer"

	// eventListLimit caps how many recent events /event list renders per reply.
	eventListLimit = 10

	// eventListOfferedInvitesLimit caps how many pending offered invitations
	// /event list fetches per player so the Pending Invitations field stays compact.
	eventListOfferedInvitesLimit = 5

	// maxEventListOfferButtons caps how many offered invitations receive inline
	// Accept / Decline buttons on Action Row 2 of /event list (2 offers x 2
	// buttons = 4 buttons, staying strictly inside Discord's 5-button-per-row cap).
	maxEventListOfferButtons = 2

	// maxEventListOfferHookRunes bounds each offered invitation's hook note preview
	// inside /event list so each bullet stays scannable.
	maxEventListOfferHookRunes = 100

	// maxInviteReviewDescRunes bounds each event's 1-line premise preview in
	// /event roll-invites so 4 pending invites stay well within Discord's 6000-char
	// aggregate embed budget alongside session hook notes.
	maxInviteReviewDescRunes = 160

	// eventInviteListLimit caps how many pending event invites are fetched per
	// review card refresh so the total pending count stays bounded.
	eventInviteListLimit = 20

	// maxPendingInvitesDisplayed caps how many pending invites render with
	// individual Dispatch / Reject action rows on one Discord message (4 rows
	// x 2 buttons = 8 buttons, staying strictly inside Discord's 5-row / 25-button limit).
	maxPendingInvitesDisplayed = 4

	// maxInviteButtonLabelRunes is Discord's button label character limit (80).
	maxInviteButtonLabelRunes = 80

	// maxThreadNameRunes is Discord's thread channel name limit (100 chars).
	maxThreadNameRunes = 100
)

func (g *Gateway) handleEvent(ctx context.Context, ic *ictx) error {
	switch ic.subcommand() {
	case "start":
		return g.handleEventStart(ctx, ic)
	case "invite":
		return g.handleEventInvite(ctx, ic)
	case "roll-invites":
		return g.handleEventRollInvites(ctx, ic)
	case "list":
		return g.handleEventList(ctx, ic)
	case "info":
		return g.handleEventInfo(ctx, ic)
	case "cancel":
		return g.handleEventCancel(ctx, ic)
	default:
		return ic.reply("Unknown `/event` subcommand.", true)
	}
}

// eventStartTarget identifies the player who will own a newly started async
// event. When invitedByID is non-empty, the event was initiated on their behalf
// by a DM via /event invite.
type eventStartTarget struct {
	userID      string
	displayName string
	invitedByID string
}

// checkEventStartAccess enforces campaignpack.EventAccessDMOnly on /event start.
// Returns an actionable ephemeral rejection message when denied, or "" when allowed.
func checkEventStartAccess(spec campaignpack.EventTypeSpec, canManageGuild bool) string {
	if spec.IsDMOnly() && !canManageGuild {
		return fmt.Sprintf("Event **%s** is invite-only and must be started by a DM with `/event invite`.", spec.Label)
	}
	return ""
}

// validateEventInviteTarget verifies that the /event invite player option
// resolved to a non-empty, non-bot user. Returns an ephemeral error message
// when invalid, or "" when valid.
func validateEventInviteTarget(target userInfo, ok bool) string {
	if !ok || strings.TrimSpace(target.ID) == "" {
		return "Please select a valid player to invite."
	}
	if target.Bot {
		return "Bots cannot be invited to between-session events."
	}
	return ""
}

func (g *Gateway) handleEventStart(ctx context.Context, ic *ictx) error {
	camp, pack, typeKey, spec, note, errMsg, err := g.resolveEventStartInputs(ctx, ic)
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	if denied := checkEventStartAccess(spec, ic.canManageGuild()); denied != "" {
		return ic.reply(denied, true)
	}
	return g.launchAsyncEvent(ctx, ic, camp, pack, typeKey, spec, note, eventStartTarget{
		userID:      ic.userID(),
		displayName: ic.displayName(),
	})
}

func (g *Gateway) handleEventInvite(ctx context.Context, ic *ictx) error {
	if !ic.canManageGuild() {
		return ic.reply("Only a server manager / DM can invite players to events.", true)
	}
	targetUser, ok := ic.optUserInfo("player")
	if invalid := validateEventInviteTarget(targetUser, ok); invalid != "" {
		return ic.reply(invalid, true)
	}
	camp, pack, typeKey, spec, note, errMsg, err := g.resolveEventStartInputs(ctx, ic)
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	if spec.IsDMOnly() {
		return g.sendDMOnlyEventOffer(ctx, ic, camp, pack, typeKey, spec, note, targetUser)
	}
	return g.launchAsyncEvent(ctx, ic, camp, pack, typeKey, spec, note, eventStartTarget{
		userID:      targetUser.ID,
		displayName: targetUser.DisplayName,
		invitedByID: ic.userID(),
	})
}

// sendDMOnlyEventOffer persists a single-use "offered" event_invites row and
// posts a player-facing Show Offer Card with Accept / Decline buttons so the
// player consents before costs are charged or turn 1 opens (#93).
func (g *Gateway) sendDMOnlyEventOffer(
	ctx context.Context,
	ic *ictx,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	typeKey string,
	spec campaignpack.EventTypeSpec,
	note string,
	targetUser userInfo,
) error {
	log := logging.FromContext(ctx, g.logger())
	if err := ic.ack(true); err != nil {
		return err
	}

	var charID *uuid.UUID
	charName := strings.TrimSpace(targetUser.DisplayName)
	if pcs, listErr := g.store.ListPCs(ctx, camp.ID); listErr == nil {
		for _, ch := range pcs {
			if ch.DiscordUserID == targetUser.ID {
				id := ch.ID
				charID = &id
				if n := strings.TrimSpace(ch.Name); n != "" {
					charName = n
				}
				break
			}
		}
	}

	now := time.Now().UTC()
	inv, _, err := g.store.CreateEventInvite(ctx, db.EventInvite{
		CampaignID:     camp.ID,
		EventTypeKey:   typeKey,
		TargetUserID:   targetUser.ID,
		CharacterID:    charID,
		CharacterName:  charName,
		HookNote:       note,
		Status:         db.EventInviteStatusOffered,
		IdempotencyKey: "invite_cmd:" + ic.interactionID(),
		DecidedBy:      ic.userID(),
		DecidedAt:      &now,
	})
	if err != nil {
		return fmt.Errorf("create offered event invite: %w", err)
	}

	postChannel := strings.TrimSpace(pack.Channels.DowntimeChannelID)
	if postChannel == "" {
		postChannel = ic.channelID()
	}

	if err := g.postEventOfferCard(postChannel, pack, *inv, spec, ic.displayName()); err != nil {
		// Clean up the undelivered offer so it does not linger in offered state.
		if _, _, rerr := g.store.TransitionEventInviteStatus(
			ctx, inv.ID, db.EventInviteStatusOffered, db.EventInviteStatusRejected, ic.userID(), nil,
		); rerr != nil {
			log.Warn("mark undelivered event offer rejected", "invite_id", inv.ID, "err", rerr)
		}
		log.Error("post event offer card failed", "invite_id", inv.ID, "channel_id", postChannel, "err", err)
		return ic.followup("⚠️ Could not post the invitation card to the channel. Please check bot permissions and try again.")
	}

	return ic.followup(fmt.Sprintf("🎬 Sent invitation for **%s** to <@%s> in <#%s>.", spec.Label, targetUser.ID, postChannel))
}

func (g *Gateway) resolveEventStartInputs(ctx context.Context, ic *ictx) (*db.Campaign, *campaignpack.Pack, string, campaignpack.EventTypeSpec, string, string, error) {
	camp, err := g.activeCampaignForInteraction(ctx, ic.guildID(), ic)
	if err != nil {
		return nil, nil, "", campaignpack.EventTypeSpec{}, "", "", err
	}
	if camp == nil {
		return nil, nil, "", campaignpack.EventTypeSpec{}, "", "No active campaign in this server. Create or activate one with `/campaign`.", nil
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return nil, nil, "", campaignpack.EventTypeSpec{}, "", "", fmt.Errorf("parse campaign pack: %w", err)
	}
	if !pack.ModuleEnabled("events") {
		return nil, nil, "", campaignpack.EventTypeSpec{}, "", "Between-session async events are disabled for this campaign. Enable them with `/campaign-config toggle-module module:events enabled:true`.", nil
	}

	typeKey := strings.TrimSpace(ic.optString("type"))
	spec, ok := pack.Events[typeKey]
	if !ok {
		return nil, nil, "", campaignpack.EventTypeSpec{}, "", formatUnknownEventType(typeKey, pack.Events), nil
	}

	note := strings.TrimSpace(ic.optString("note"))
	if len([]rune(note)) > asyncevents.MaxPlayerTurnLen {
		return nil, nil, "", campaignpack.EventTypeSpec{}, "", fmt.Sprintf("Opening note is too long (max %d characters).", asyncevents.MaxPlayerTurnLen), nil
	}
	return camp, pack, typeKey, spec, note, "", nil
}

func (g *Gateway) launchAsyncEvent(
	ctx context.Context,
	ic *ictx,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	typeKey string,
	spec campaignpack.EventTypeSpec,
	note string,
	target eventStartTarget,
) error {
	if err := ic.ack(false); err != nil {
		return err
	}

	ev, postChannel, created, userErrMsg, err := g.launchAsyncEventCore(
		ctx, ic.guildID(), ic.channelID(), "interaction:"+ic.interactionID(),
		camp, pack, typeKey, spec, note, target,
	)
	if err != nil {
		return err
	}
	if userErrMsg != "" {
		return ic.followup(userErrMsg)
	}
	if !created {
		return ic.followup(fmt.Sprintf("Event `%s` is already running (`%s`).", spec.Label, ev.ID))
	}

	msg := formatEventStartConfirmation(spec, ev, postChannel, target)
	if spec.Mode == campaignpack.EventModePersonaThread {
		return ic.followupWithComponents(msg, eventActionRow(ev.ID))
	}
	return ic.followup(msg)
}

// launchAsyncEventCore executes the shared async event startup flow used by
// /event start, /event invite, and the DM Dispatch button on rolled invites:
// idempotent event creation, atomic cost charging, optional persona thread
// creation + player mention, opening turn reservation, and worker enqueueing.
//
// Returns userErrMsg (non-empty) when startup was rejected for an actionable
// player/campaign reason (e.g. insufficient meter/clock/currency), or err for
// unexpected infrastructure failures.
func (g *Gateway) launchAsyncEventCore(
	ctx context.Context,
	guildID, fallbackChannelID, idempotencyKey string,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	typeKey string,
	spec campaignpack.EventTypeSpec,
	note string,
	target eventStartTarget,
) (ev *db.AsyncEvent, postChannel string, created bool, userErrMsg string, err error) {
	log := logging.FromContext(ctx, g.logger())

	var charID *uuid.UUID
	chars, listErr := g.store.ListPCs(ctx, camp.ID)
	if listErr == nil {
		for _, ch := range chars {
			if ch.DiscordUserID == target.userID {
				id := ch.ID
				charID = &id
				break
			}
		}
	}

	var externalActorID string
	if snap, serr := g.store.GetCharacterSnapshotByUser(ctx, camp.ID, target.userID); serr == nil && snap != nil {
		externalActorID = snap.ExternalActorID
	}

	targetChannel := strings.TrimSpace(pack.Channels.DowntimeChannelID)
	if targetChannel == "" {
		targetChannel = fallbackChannelID
	}

	now := time.Now().UTC()
	ev, created, err = g.store.CreateAsyncEvent(ctx, db.AsyncEvent{
		CampaignID:     camp.ID,
		CharacterID:    charID,
		UserID:         target.userID,
		EventTypeKey:   typeKey,
		Mode:           string(spec.Mode),
		Status:         string(asyncevents.StatusPending),
		ChannelID:      targetChannel,
		TurnCount:      0,
		MaxTurns:       spec.EffectiveMaxTurns(),
		State:          map[string]any{},
		IdempotencyKey: idempotencyKey,
		ExpiresAt:      now.Add(asyncevents.DefaultExpiration),
	})
	if err != nil {
		return nil, "", false, "", fmt.Errorf("create async event: %w", err)
	}
	if !created {
		return ev, targetChannel, false, "", nil
	}

	if err := asyncevents.ChargeCosts(ctx, g.store, camp.ID, ev.ID, charID, target.userID, externalActorID, typeKey, spec); err != nil {
		_, _, _ = g.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusCancelled), ev.TurnCount, ev.State)
		log.Warn("async event cost check failed", "event_id", ev.ID, "event_type", typeKey, "err", err)
		return nil, "", false, formatCostError(spec, err), nil
	}

	postChannel = targetChannel
	if spec.Mode == campaignpack.EventModePersonaThread && g.client != nil {
		if tid, terr := g.createEventThread(targetChannel, spec.Label, target.displayName); terr == nil && tid != "" {
			if serr := g.store.SetAsyncEventThread(ctx, ev.ID, tid); serr == nil {
				ev.ThreadID = tid
				postChannel = tid
			}
			// Mention the invited player inside the new thread so Discord adds
			// them to the thread and notifies them immediately.
			if target.invitedByID != "" {
				g.postEventThreadNotice(tid, fmt.Sprintf("<@%s> — <@%s> invited you to **%s**.", target.userID, target.invitedByID, spec.Label))
			}
		}
	}

	incrementTurn := spec.Mode == campaignpack.EventModePersonaThread
	forceResolve := spec.Mode == campaignpack.EventModeFormulaScene
	reserved, ok, err := g.store.ReserveAsyncEventTurn(ctx, ev.ID, note, incrementTurn, forceResolve, now)
	if err != nil || !ok {
		if rerr := asyncevents.RefundCosts(ctx, g.store, camp.ID, ev.ID, charID, target.userID, externalActorID, typeKey, spec); rerr != nil {
			log.Error("failed to refund async event costs after reserve failure", "event_id", ev.ID, "err", rerr)
		}
		_, _, _ = g.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusCancelled), ev.TurnCount, ev.State)
		if err != nil {
			return nil, "", false, "", fmt.Errorf("reserve opening turn: %w", err)
		}
		return nil, "", false, "Could not start the event right now. Please try again.", nil
	}

	if err := g.dispatchAsyncEventTurn(ctx, queue.AsyncEventTurnPayload{
		EventID:    ev.ID.String(),
		GuildID:    guildID,
		ChannelID:  postChannel,
		TurnNumber: reserved.WorkerSeq,
		Resolve:    reserved.ShouldClose,
	}); err != nil {
		if rerr := asyncevents.RefundCosts(ctx, g.store, camp.ID, ev.ID, charID, target.userID, externalActorID, typeKey, spec); rerr != nil {
			log.Error("failed to refund async event costs after enqueue failure", "event_id", ev.ID, "err", rerr)
		}
		_, _, _ = g.store.TransitionAsyncEventStatus(ctx, ev.ID, reserved.Event.Status, string(asyncevents.StatusCancelled), reserved.Event.TurnCount, reserved.Event.State)
		return nil, "", false, "", fmt.Errorf("enqueue async_event_turn: %w", err)
	}

	return ev, postChannel, true, "", nil
}

func (g *Gateway) handleEventRollInvites(ctx context.Context, ic *ictx) error {
	if !ic.canManageGuild() {
		return ic.reply("Only a server manager / DM can roll or review event invites.", true)
	}
	if err := ic.ack(true); err != nil {
		return err
	}

	camp, err := g.activeCampaignForInteraction(ctx, ic.guildID(), ic)
	if err != nil {
		return err
	}
	if camp == nil {
		return ic.followup("No active campaign in this server. Create or activate one with `/campaign`.")
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return fmt.Errorf("parse campaign pack: %w", err)
	}
	if !pack.ModuleEnabled("events") {
		return ic.followup("Between-session async events are disabled for this campaign. Enable them with `/campaign-config toggle-module module:events enabled:true`.")
	}

	reroll := ic.optBool("reroll")
	pending, err := g.store.ListPendingEventInvites(ctx, camp.ID, eventInviteListLimit)
	if err != nil {
		return fmt.Errorf("list pending event invites: %w", err)
	}

	var notice string
	if len(pending) == 0 || reroll {
		if pack.InviteRoll == nil {
			if len(pending) == 0 {
				return ic.followup("No pending event invites, and `invite_roll` is not configured in this campaign pack yet.")
			}
			notice = "Cannot reroll: `invite_roll` is not configured in this campaign pack."
		} else {
			pcs, perr := g.store.ListPCs(ctx, camp.ID)
			if perr != nil {
				return fmt.Errorf("list PCs for invite roll: %w", perr)
			}
			suggestions, rerr := asyncevents.RollInviteSuggestions(pack, pcs, "", nil)
			if rerr != nil {
				return fmt.Errorf("roll invite suggestions: %w", rerr)
			}
			createdCount := 0
			for _, sug := range suggestions {
				charID := sug.CharacterID
				idemKey := fmt.Sprintf("manual:%s:%s", ic.interactionID(), sug.CharacterID)
				_, created, cerr := g.store.CreateEventInvite(ctx, db.EventInvite{
					CampaignID:     camp.ID,
					EventTypeKey:   sug.EventTypeKey,
					TargetUserID:   sug.TargetUserID,
					CharacterID:    &charID,
					CharacterName:  sug.CharacterName,
					HookNote:       sug.HookNote,
					Status:         db.EventInviteStatusPending,
					IdempotencyKey: idemKey,
				})
				if cerr != nil {
					return fmt.Errorf("persist rolled invite: %w", cerr)
				}
				if created {
					createdCount++
				}
			}
			pending, err = g.store.ListPendingEventInvites(ctx, camp.ID, eventInviteListLimit)
			if err != nil {
				return fmt.Errorf("reload pending event invites: %w", err)
			}
			if createdCount == 0 {
				notice = "🎲 Rolled against active PCs — no new invites triggered this time."
			} else {
				notice = fmt.Sprintf("🎲 Rolled **%d** new invite suggestion(s).", createdCount)
			}
		}
	}

	embed, components := buildEventInviteReviewView(camp.Name, pack, pending, notice)
	return ic.followupEmbedComponents(embed, components)
}

func formatEventStartConfirmation(spec campaignpack.EventTypeSpec, ev *db.AsyncEvent, postChannel string, target eventStartTarget) string {
	if target.invitedByID != "" {
		if spec.Mode == campaignpack.EventModePersonaThread {
			return fmt.Sprintf("🎭 Invited <@%s> to **%s** (`%s`) in <#%s> (%d max turns). Opening turn is queued now.",
				target.userID, spec.Label, ev.ID, postChannel, ev.MaxTurns)
		}
		return fmt.Sprintf("🎲 Started **%s** (`%s`) for <@%s>. Resolving and narrating now — I'll post the result shortly.",
			spec.Label, ev.ID, target.userID)
	}
	if spec.Mode == campaignpack.EventModePersonaThread {
		return fmt.Sprintf("🎭 Started **%s** (`%s`) in <#%s> (%d max turns). Opening turn is queued now.",
			spec.Label, ev.ID, postChannel, ev.MaxTurns)
	}
	return fmt.Sprintf("🎲 Started **%s** (`%s`). Resolving and narrating now — I'll post the result shortly.", spec.Label, ev.ID)
}

func (g *Gateway) handleEventList(ctx context.Context, ic *ictx) error {
	embed, components, errMsg, err := g.loadEventListView(ctx, ic.guildID(), ic.channelID(), ic.parentChannelID(), ic.userID(), ic.canManageGuild())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	return ic.replyEmbedComponents(embed, components, true)
}

func (g *Gateway) loadEventListView(ctx context.Context, guildID, channelID, parentChannelID, userID string, isDM bool) (discord.Embed, []discord.LayoutComponent, string, error) {
	camp, err := g.activeCampaignForChannel(ctx, guildID, channelID, parentChannelID)
	if err != nil {
		return discord.Embed{}, nil, "", err
	}
	if camp == nil {
		return discord.Embed{}, nil, "No active campaign in this server.", nil
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return discord.Embed{}, nil, "", fmt.Errorf("parse campaign pack: %w", err)
	}
	recent, err := g.store.ListAsyncEvents(ctx, camp.ID, userID, eventListLimit)
	if err != nil {
		return discord.Embed{}, nil, "", fmt.Errorf("list async events: %w", err)
	}
	var proj *vtt.ProjectedSnapshot
	if p, serr := g.store.GetProjectedCharacterSnapshotByUser(ctx, camp.ID, userID); serr == nil {
		proj = p
	}
	var downtimeMeter *trackers.CharacterTracker
	if pack.DowntimeBudget != nil && strings.TrimSpace(pack.DowntimeBudget.MeterKey) != "" {
		if pc, perr := g.userCharacter(ctx, camp.ID, userID); perr == nil && pc != nil {
			if m, merr := g.store.GetCharacterTracker(ctx, camp.ID, pc.ID, pack.DowntimeBudget.MeterKey); merr == nil {
				downtimeMeter = m
			}
		}
	}
	var offeredInvites []db.EventInvite
	if invites, ierr := g.store.ListOfferedEventInvitesForUser(ctx, camp.ID, userID, eventListOfferedInvitesLimit); ierr == nil {
		offeredInvites = invites
	}
	sheetStatus := formatProjectedSheetStatus(proj, downtimeMeter, pack.DowntimeBudget)
	embed, components := buildEventListView(camp.Name, pack, recent, offeredInvites, sheetStatus, isDM)
	return embed, components, "", nil
}

func (g *Gateway) handleEventInfo(ctx context.Context, ic *ictx) error {
	camp, err := g.activeCampaignForInteraction(ctx, ic.guildID(), ic)
	if err != nil {
		return err
	}
	if camp == nil {
		return ic.reply("No active campaign in this server.", true)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return fmt.Errorf("parse campaign pack: %w", err)
	}

	typeKey := strings.TrimSpace(ic.optString("type"))
	spec, ok := pack.Events[typeKey]
	if !ok {
		return ic.reply(formatUnknownEventType(typeKey, visibleEventsForUser(pack, ic.canManageGuild())), true)
	}
	if spec.IsDMOnly() && !ic.canManageGuild() {
		return ic.reply(fmt.Sprintf("Event `%s` is invite-only.", typeKey), true)
	}
	return ic.replyEmbedEphemeral(buildEventDetailEmbed(camp.Name, pack, typeKey, spec))
}

func (g *Gateway) handleEventListSelectMenu(ctx context.Context, e *events.ComponentInteractionCreate, data discord.SelectMenuInteractionData) {
	strData, ok := data.(discord.StringSelectMenuInteractionData)
	if !ok || data.CustomID() != eventListInspectCustomID || len(strData.Values) == 0 {
		return
	}
	chID, parentID := interactionChannelPair(componentGuildID(e) != "", e.Channel())
	camp, err := g.activeCampaignForChannel(ctx, componentGuildID(e), chID, parentID)
	if err != nil || camp == nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "No active campaign in this server.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Could not load the campaign pack.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	selectedKey := strData.Values[0]
	spec, exists := pack.Events[selectedKey]
	if !exists {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("Event `%s` was not found.", selectedKey),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	if spec.IsDMOnly() && !memberCanManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("Event `%s` is invite-only.", selectedKey),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	embed := buildEventDetailEmbed(camp.Name, pack, selectedKey, spec)
	comps := eventListBackActionRow()
	_ = e.UpdateMessage(discord.MessageUpdate{
		Embeds:     &[]discord.Embed{embed},
		Components: &comps,
	})
}

func (g *Gateway) handleEventListButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	if data.CustomID() != eventListBackCustomID {
		return
	}
	chID, parentID := interactionChannelPair(componentGuildID(e) != "", e.Channel())
	embed, comps, errMsg, err := g.loadEventListView(ctx, componentGuildID(e), chID, parentID, e.User().ID.String(), memberCanManageGuild(e.Member()))
	if err != nil || errMsg != "" {
		if errMsg == "" {
			errMsg = "Could not reload the event list."
		}
		_ = e.CreateMessage(discord.MessageCreate{
			Content: errMsg,
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	_ = e.UpdateMessage(discord.MessageUpdate{
		Embeds:     &[]discord.Embed{embed},
		Components: &comps,
	})
}

func (g *Gateway) handleEventCancel(ctx context.Context, ic *ictx) error {
	rawID := strings.TrimSpace(ic.optString("event_id"))
	eventID, err := uuid.Parse(rawID)
	if err != nil {
		return ic.reply("Invalid `event_id` — provide a full UUID from `/event list`.", true)
	}
	ev, err := g.store.GetAsyncEvent(ctx, eventID)
	if err != nil {
		return fmt.Errorf("get async event: %w", err)
	}
	if ev == nil {
		return ic.reply("Event not found.", true)
	}
	if ev.UserID != ic.userID() {
		return ic.reply("Only the player who started this event can cancel it.", true)
	}
	if asyncevents.Status(ev.Status).IsTerminal() {
		return ic.reply(fmt.Sprintf("Event `%s` is already `%s`.", ev.ID, ev.Status), true)
	}
	_, updated, err := g.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusCancelled), ev.TurnCount, ev.State)
	if err != nil {
		return fmt.Errorf("cancel async event: %w", err)
	}
	if !updated {
		return ic.reply("Event state changed before cancellation completed.", true)
	}
	if strings.TrimSpace(ev.ThreadID) != "" {
		g.postEventThreadNotice(ev.ThreadID, fmt.Sprintf("🚫 Event **%s** was cancelled.", ev.EventTypeKey))
		g.scheduleEventThreadAutoArchive(ctx, ev.ThreadID)
	}
	return ic.reply(fmt.Sprintf("Cancelled event `%s` (`%s`).", ev.EventTypeKey, ev.ID), true)
}

// handleEventThreadMessage intercepts guild messages sent inside an active
// persona_thread event, atomically reserves the player+worker turn sequence
// numbers under a row lock, and immediately enqueues a worker job without
// blocking the gateway.
func (g *Gateway) handleEventThreadMessage(ctx context.Context, guildID string, e *events.MessageCreate) bool {
	if g.store == nil || g.queue == nil || e == nil {
		return false
	}
	log := logging.FromContext(ctx, g.logger())
	threadID := e.ChannelID.String()
	ev, err := g.store.GetActiveAsyncEventByThread(ctx, threadID)
	if err != nil || ev == nil {
		return false
	}
	if ev.Mode != string(campaignpack.EventModePersonaThread) {
		return false
	}

	engEv := asyncevents.Event{
		ID:        ev.ID,
		UserID:    ev.UserID,
		Status:    asyncevents.Status(ev.Status),
		TurnCount: ev.TurnCount,
		MaxTurns:  ev.MaxTurns,
		ExpiresAt: ev.ExpiresAt,
	}
	now := time.Now().UTC()
	if err := asyncevents.ValidatePlayerTurn(&engEv, e.Message.Author.ID.String(), now); err != nil {
		if errors.Is(err, asyncevents.ErrEventExpired) {
			_, _, _ = g.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusExpired), ev.TurnCount, ev.State)
		}
		// Only swallow messages from the owning player when the event is active.
		return !errors.Is(err, asyncevents.ErrUnauthorizedUser)
	}

	content := strings.TrimSpace(e.Message.Content)
	if content == "" {
		return true
	}
	if len([]rune(content)) > asyncevents.MaxPlayerTurnLen {
		content = string([]rune(content)[:asyncevents.MaxPlayerTurnLen])
	}

	reserved, ok, err := g.store.ReserveAsyncEventTurn(ctx, ev.ID, content, true, false, now)
	if err != nil {
		log.Error("reserve async event turn failed", "event_id", ev.ID, "err", err)
		return true
	}
	if !ok {
		return true
	}

	if err := g.dispatchAsyncEventTurn(ctx, queue.AsyncEventTurnPayload{
		EventID:    ev.ID.String(),
		GuildID:    guildID,
		ChannelID:  threadID,
		TurnNumber: reserved.WorkerSeq,
		Resolve:    reserved.ShouldClose,
	}); err != nil {
		log.Error("enqueue async_event_turn failed for thread message", "event_id", ev.ID, "worker_seq", reserved.WorkerSeq, "err", err)
	}
	return true
}

func (g *Gateway) handleEventButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	log := logging.FromContext(ctx, g.logger())
	verb, eventID, ok := parseEventButtonCustomID(data.CustomID())
	if !ok {
		return
	}
	ev, err := g.store.GetAsyncEvent(ctx, eventID)
	if err != nil || ev == nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Event not found.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	if ev.UserID != e.User().ID.String() {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Only the player who started this event can use these controls.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	if asyncevents.Status(ev.Status).IsTerminal() {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("Event is already `%s`.", ev.Status),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	switch verb {
	case "cancel":
		_, updated, err := g.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusCancelled), ev.TurnCount, ev.State)
		if err != nil {
			log.Error("cancel async event button failed", "event_id", ev.ID, "err", err)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Failed to cancel event.", Flags: discord.MessageFlagEphemeral})
			return
		}
		if updated && strings.TrimSpace(ev.ThreadID) != "" {
			g.postEventThreadNotice(ev.ThreadID, fmt.Sprintf("🚫 Event **%s** was cancelled.", ev.EventTypeKey))
			g.scheduleEventThreadAutoArchive(ctx, ev.ThreadID)
		}
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("Cancelled event `%s`.", ev.EventTypeKey),
			Flags:   discord.MessageFlagEphemeral,
		})
	case "resolve":
		reserved, ok, err := g.store.ReserveAsyncEventTurn(ctx, ev.ID, "", false, true, time.Now().UTC())
		if err != nil {
			log.Error("reserve resolve turn failed", "event_id", ev.ID, "err", err)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Failed to wrap up event.", Flags: discord.MessageFlagEphemeral})
			return
		}
		if !ok {
			_ = e.CreateMessage(discord.MessageCreate{Content: "Event is already resolving or completed.", Flags: discord.MessageFlagEphemeral})
			return
		}
		targetCh := ev.ThreadID
		if targetCh == "" {
			targetCh = ev.ChannelID
		}
		guildID := ""
		if e.GuildID() != nil {
			guildID = e.GuildID().String()
		}
		if err := g.dispatchAsyncEventTurn(ctx, queue.AsyncEventTurnPayload{
			EventID:    ev.ID.String(),
			GuildID:    guildID,
			ChannelID:  targetCh,
			TurnNumber: reserved.WorkerSeq,
			Resolve:    true,
		}); err != nil {
			log.Error("enqueue resolve async_event_turn failed", "event_id", ev.ID, "err", err)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Could not queue the wrap-up job. Please try again.", Flags: discord.MessageFlagEphemeral})
			return
		}
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Wrapping up this event now — the final response will post shortly.",
			Flags:   discord.MessageFlagEphemeral,
		})
	}
}

func (g *Gateway) createEventThread(parentChannelID, eventLabel, userName string) (string, error) {
	cid, err := snowflake.Parse(parentChannelID)
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s — %s", eventLabel, userName)
	if r := []rune(name); len(r) > maxThreadNameRunes {
		name = string(r[:maxThreadNameRunes])
	}
	th, err := g.client.Rest.CreateThread(cid, discord.GuildPublicThreadCreate{
		Name:                name,
		AutoArchiveDuration: discord.AutoArchiveDuration24h,
	})
	if err != nil {
		return "", err
	}
	return th.ID().String(), nil
}

func (g *Gateway) postEventThreadNotice(threadID, content string) {
	if g.client == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(content) == "" {
		return
	}
	tid, err := snowflake.Parse(threadID)
	if err != nil {
		return
	}
	if _, err := g.client.Rest.CreateMessage(tid, discord.MessageCreate{Content: content}); err != nil {
		g.logger().Warn("post event invite notice failed", "thread_id", threadID, "err", err)
	}
}

// scheduleEventThreadAutoArchive lowers a cancelled event thread's Discord
// auto-archive duration to 1 hour (best-effort) so players can see the closing
// notice before Discord auto-tucks the thread out of the active sidebar. Never
// fails the interaction.
func (g *Gateway) scheduleEventThreadAutoArchive(ctx context.Context, threadID string) {
	threadID = strings.TrimSpace(threadID)
	if g.client == nil || threadID == "" {
		return
	}
	tid, err := snowflake.Parse(threadID)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Warn("invalid event thread id for auto-archive", "thread_id", threadID, "err", err)
		return
	}
	oneHour := discord.AutoArchiveDuration1h
	if _, err := g.client.Rest.UpdateChannel(tid, discord.GuildThreadUpdate{
		AutoArchiveDuration: &oneHour,
	}); err != nil {
		logging.FromContext(ctx, g.logger()).Warn("set event thread auto-archive duration failed", "thread_id", threadID, "err", err)
	}
}

func formatCostError(spec campaignpack.EventTypeSpec, err error) string {
	switch {
	case errors.Is(err, trackers.ErrInsufficientClock):
		return fmt.Sprintf("Could not start **%s**: not enough `%s` clock remaining (requires %d).", spec.Label, spec.ClockKey, spec.ClockCost)
	case errors.Is(err, trackers.ErrInsufficientMeter):
		return fmt.Sprintf("Could not start **%s**: not enough `%s` remaining (requires %d).", spec.Label, spec.MeterCostKey, spec.MeterCost)
	case errors.Is(err, asyncevents.ErrNoCharacter):
		return fmt.Sprintf("Could not start **%s**: requires %d `%s`, but no character is linked to your Discord account. Add one with `/character add`.", spec.Label, spec.MeterCost, spec.MeterCostKey)
	case errors.Is(err, trackers.ErrNotFound):
		return fmt.Sprintf("Could not start **%s**: required campaign clock `%s` has not been set up yet.", spec.Label, spec.ClockKey)
	case errors.Is(err, vtt.ErrInsufficientFunds):
		return fmt.Sprintf("Could not start **%s**: insufficient `%s` (requires %d).", spec.Label, spec.CurrencyKey, spec.CurrencyCost)
	case strings.Contains(err.Error(), "no synced VTT character sheet"):
		return fmt.Sprintf("Could not start **%s**: requires %d `%s`, but no synced VTT character sheet was found for your Discord account.", spec.Label, spec.CurrencyCost, spec.CurrencyKey)
	default:
		return fmt.Sprintf("Could not start **%s**: failed to deduct startup costs. Please try again.", spec.Label)
	}
}

func eventActionRow(eventID uuid.UUID) []discord.LayoutComponent {
	return []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewPrimaryButton("Wrap Up & Resolve", fmt.Sprintf("%s:resolve:%s", eventButtonPrefix, eventID)),
			discord.NewDangerButton("Cancel Event", fmt.Sprintf("%s:cancel:%s", eventButtonPrefix, eventID)),
		),
	}
}

func parseEventButtonCustomID(id string) (verb string, eventID uuid.UUID, ok bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 || parts[0] != eventButtonPrefix {
		return "", uuid.Nil, false
	}
	if parts[1] != "resolve" && parts[1] != "cancel" {
		return "", uuid.Nil, false
	}
	parsed, err := uuid.Parse(parts[2])
	if err != nil {
		return "", uuid.Nil, false
	}
	return parts[1], parsed, true
}

func formatUnknownEventType(got string, defs map[string]campaignpack.EventTypeSpec) string {
	if len(defs) == 0 {
		return fmt.Sprintf("Event type `%s` not found — no event types are configured in this campaign pack yet.", got)
	}
	keys := make([]string, 0, len(defs))
	for k := range defs {
		keys = append(keys, "`"+k+"`")
	}
	slices.Sort(keys)
	return fmt.Sprintf("Unknown event type `%s`. Available event types: %s.", got, strings.Join(keys, ", "))
}

// buildEventListView renders the player's Character Status, Pending Invitations
// (when offered dm_only invites await their response), Active & Recent Events,
// and Available Downtime catalog as an indigo embed paired with an Inspect
// select menu (omitted when 0 activities are visible) and optional Accept /
// Decline buttons for up to maxEventListOfferButtons pending offers (#93, #102).
// Available Downtime lists only player-startable activities; DMs see dm_only
// events in a separate "🔒 Invite-Only Events (DM)" field.
func buildEventListView(
	campaignName string,
	pack *campaignpack.Pack,
	recent []db.AsyncEvent,
	offeredInvites []db.EventInvite,
	sheetStatus string,
	isDM bool,
) (discord.Embed, []discord.LayoutComponent) {
	const title = "🎭 Between-Session Events"
	var footer *discord.EmbedFooter
	var footerLen int
	if name := strings.TrimSpace(campaignName); name != "" {
		footer = &discord.EmbedFooter{Text: name}
		footerLen = len([]rune(name))
	}

	var fields []discord.EmbedField
	if status := strings.TrimSpace(sheetStatus); status != "" {
		fields = append(fields, discord.EmbedField{
			Name:   "Character Status",
			Value:  status,
			Inline: boolPtr(false),
		})
	}

	if len(offeredInvites) > 0 {
		inviteLines := make([]string, 0, len(offeredInvites))
		for _, inv := range offeredInvites {
			label := eventTypeLabel(pack, inv.EventTypeKey)
			parts := []string{fmt.Sprintf("✨ **%s**", label)}
			if note := strings.TrimSpace(inv.HookNote); note != "" {
				collapsed := strings.Join(strings.Fields(note), " ")
				parts = append(parts, "*"+discordfmt.Truncate(collapsed, maxEventListOfferHookRunes)+"*")
			}
			if !inv.CreatedAt.IsZero() {
				parts = append(parts, fmt.Sprintf("<t:%d:R>", inv.CreatedAt.Unix()))
			}
			inviteLines = append(inviteLines, "• "+strings.Join(parts, " · "))
		}
		fields = append(fields, chunkLinesIntoFields("📬 Pending Invitations", inviteLines)...)
	}

	if len(recent) == 0 {
		fields = append(fields, discord.EmbedField{
			Name:   "Active & Recent Events",
			Value:  "*(none yet)*",
			Inline: boolPtr(false),
		})
	} else {
		ordered := slices.Clone(recent)
		// Surface active/pending/resolving events above terminal history while
		// preserving the store's newest-first ordering within each group.
		slices.SortStableFunc(ordered, func(a, b db.AsyncEvent) int {
			aTerm := asyncevents.Status(a.Status).IsTerminal()
			bTerm := asyncevents.Status(b.Status).IsTerminal()
			if aTerm == bTerm {
				return 0
			}
			if !aTerm {
				return -1
			}
			return 1
		})
		lines := make([]string, 0, len(ordered))
		for _, ev := range ordered {
			label := eventTypeLabel(pack, ev.EventTypeKey)
			var parts []string
			parts = append(parts, fmt.Sprintf("%s **%s** (`%s`)", eventStatusBadge(ev.Status), label, ev.EventTypeKey))
			parts = append(parts, fmt.Sprintf("turns %d/%d", ev.TurnCount, ev.MaxTurns))
			if tid := strings.TrimSpace(ev.ThreadID); tid != "" {
				parts = append(parts, fmt.Sprintf("<#%s>", tid))
			}
			if !ev.CreatedAt.IsZero() {
				parts = append(parts, fmt.Sprintf("<t:%d:R>", ev.CreatedAt.Unix()))
			}
			lines = append(lines, "• "+strings.Join(parts, " · "))
		}
		fields = append(fields, chunkLinesIntoFields("Active & Recent Events", lines)...)
	}

	playerKeys, dmOnlyKeys := partitionVisibleEventKeys(pack, isDM)
	var components []discord.LayoutComponent
	opts := make([]discord.StringSelectMenuOption, 0, min(len(playerKeys)+len(dmOnlyKeys), maxDiscordSelectOptions))

	if len(playerKeys) == 0 {
		emptyMsg := "*(none available)*"
		if pack == nil || len(pack.Events) == 0 {
			emptyMsg = "*(none configured in campaign pack)*"
		}
		fields = append(fields, discord.EmbedField{
			Name:   "Available Downtime",
			Value:  emptyMsg,
			Inline: boolPtr(false),
		})
	} else {
		lines := make([]string, 0, len(playerKeys))
		for _, k := range playerKeys {
			spec := pack.Events[k]
			label := strings.TrimSpace(spec.Label)
			if label == "" {
				label = k
			}
			costText := formatEventListCosts(spec)
			lines = append(lines, fmt.Sprintf("• `%s` — **%s** · %s · %s",
				k, label, formatEventModeCompact(spec), costText))

			if len(opts) < maxDiscordSelectOptions {
				optDesc := fmt.Sprintf("%s · %s", formatEventModeCompact(spec), costText)
				opt := discord.NewStringSelectMenuOption(
					discordfmt.Truncate(label, maxDiscordSelectOptionRunes),
					truncateRunesUTF8(k, maxDiscordSelectOptionRunes),
				).WithDescription(discordfmt.Truncate(optDesc, maxDiscordSelectOptionRunes))
				opts = append(opts, opt)
			}
		}
		fields = append(fields, chunkLinesIntoFields("Available Downtime", lines)...)
	}

	if isDM && len(dmOnlyKeys) > 0 {
		dmLines := make([]string, 0, len(dmOnlyKeys))
		for _, k := range dmOnlyKeys {
			spec := pack.Events[k]
			label := strings.TrimSpace(spec.Label)
			if label == "" {
				label = k
			}
			costText := formatEventListCosts(spec)
			dmLines = append(dmLines, fmt.Sprintf("• `%s` — **%s** · %s · %s",
				k, label, formatEventModeCompact(spec), costText))

			if len(opts) < maxDiscordSelectOptions {
				optDesc := fmt.Sprintf("%s · %s", formatEventModeCompact(spec), costText)
				opt := discord.NewStringSelectMenuOption(
					discordfmt.Truncate(label+" 🔒", maxDiscordSelectOptionRunes),
					truncateRunesUTF8(k, maxDiscordSelectOptionRunes),
				).WithDescription(discordfmt.Truncate(optDesc, maxDiscordSelectOptionRunes))
				opts = append(opts, opt)
			}
		}
		fields = append(fields, chunkLinesIntoFields("🔒 Invite-Only Events (DM)", dmLines)...)
	}

	if len(opts) > 0 {
		components = append(components, discord.NewActionRow(
			discord.NewStringSelectMenu(eventListInspectCustomID, "Inspect an activity...", opts...),
		))
	}

	if len(offeredInvites) > 0 {
		offerCount := min(len(offeredInvites), maxEventListOfferButtons)
		offerBtns := make([]discord.InteractiveComponent, 0, offerCount*2)
		for _, inv := range offeredInvites[:offerCount] {
			label := eventTypeLabel(pack, inv.EventTypeKey)
			offerBtns = append(offerBtns,
				discord.NewSuccessButton(
					inviteButtonLabel("✅ Accept "+label),
					fmt.Sprintf("%s:accept:%s", eventOfferButtonPrefix, inv.ID),
				),
				discord.NewDangerButton(
					inviteButtonLabel("❌ Decline "+label),
					fmt.Sprintf("%s:decline:%s", eventOfferButtonPrefix, inv.ID),
				),
			)
		}
		components = append(components, discord.NewActionRow(offerBtns...))
	}

	embed := discord.Embed{
		Title:  title,
		Color:  colorIndigo,
		Fields: fitEmbedFields(len([]rune(title))+footerLen, fields),
		Footer: footer,
	}
	return embed, components
}

// eventListBackActionRow returns the single Back to List secondary button shown
// beneath the in-place Event Detail View opened from /event list.
func eventListBackActionRow() []discord.LayoutComponent {
	return []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewSecondaryButton("⬅️ Back to List", eventListBackCustomID),
		),
	}
}

// buildEventDetailEmbed renders the full Event Detail View used by both the
// /event list Inspect select menu and /event info type:<key> (#93).
func buildEventDetailEmbed(campaignName string, pack *campaignpack.Pack, typeKey string, spec campaignpack.EventTypeSpec) discord.Embed {
	label := strings.TrimSpace(spec.Label)
	if label == "" {
		label = typeKey
	}
	title := "🎭 " + label
	if spec.IsDMOnly() {
		title += " 🔒"
	}
	title = discordfmt.Truncate(title, maxEmbedTitleRunes)

	color := colorIndigo
	var hostName string
	if pack != nil && strings.TrimSpace(spec.PersonaKey) != "" {
		if p, ok := pack.Personas[spec.PersonaKey]; ok {
			if p.Color > 0 {
				color = p.Color
			}
			hostName = strings.TrimSpace(p.Name)
		}
		if hostName == "" {
			hostName = strings.TrimSpace(spec.PersonaKey)
		}
	}

	desc := discordfmt.Truncate(strings.TrimSpace(spec.Description), discordfmt.EmbedDescriptionLimit)

	var fields []discord.EmbedField
	fields = append(fields, discord.EmbedField{
		Name:   "Mode",
		Value:  formatEventModeDetailed(spec),
		Inline: boolPtr(true),
	})
	if hostName != "" {
		fields = append(fields, discord.EmbedField{
			Name:   "Host",
			Value:  hostName,
			Inline: boolPtr(true),
		})
	}
	fields = append(fields, discord.EmbedField{
		Name:   "Costs",
		Value:  formatEventCompactCosts(spec),
		Inline: boolPtr(true),
	})
	if formula := formatEventFormulaField(pack, spec); formula != "" {
		fields = append(fields, discord.EmbedField{
			Name:   "Formula",
			Value:  formula,
			Inline: boolPtr(true),
		})
	}
	if s := formatEventOutcomeSummary(spec.SuccessOutcome); s != "" {
		fields = append(fields, discord.EmbedField{
			Name:   "✅ On Success",
			Value:  s,
			Inline: boolPtr(false),
		})
	}
	if f := formatEventOutcomeSummary(spec.FailureOutcome); f != "" {
		fields = append(fields, discord.EmbedField{
			Name:   "❌ On Failure",
			Value:  f,
			Inline: boolPtr(false),
		})
	}

	footerText := fmt.Sprintf("Key: %s", typeKey)
	if name := strings.TrimSpace(campaignName); name != "" {
		footerText = fmt.Sprintf("Key: %s · %s", typeKey, name)
	}
	footerText = discordfmt.Truncate(footerText, maxEmbedFooterRunes)
	footer := &discord.EmbedFooter{Text: footerText}

	baseLen := len([]rune(title)) + len([]rune(desc)) + len([]rune(footerText))
	return discord.Embed{
		Title:       title,
		Description: desc,
		Color:       color,
		Fields:      fitEmbedFields(baseLen, fields),
		Footer:      footer,
	}
}

func visibleEventsForUser(pack *campaignpack.Pack, isDM bool) map[string]campaignpack.EventTypeSpec {
	if pack == nil || len(pack.Events) == 0 {
		return nil
	}
	out := make(map[string]campaignpack.EventTypeSpec, len(pack.Events))
	for k, spec := range pack.Events {
		if spec.IsDMOnly() && !isDM {
			continue
		}
		out[k] = spec
	}
	return out
}

func partitionVisibleEventKeys(pack *campaignpack.Pack, isDM bool) (playerKeys, dmOnlyKeys []string) {
	if pack == nil || len(pack.Events) == 0 {
		return nil, nil
	}
	for k, spec := range pack.Events {
		if spec.IsDMOnly() {
			if isDM {
				dmOnlyKeys = append(dmOnlyKeys, k)
			}
			continue
		}
		playerKeys = append(playerKeys, k)
	}
	slices.Sort(playerKeys)
	slices.Sort(dmOnlyKeys)
	return playerKeys, dmOnlyKeys
}

func eventTypeLabel(pack *campaignpack.Pack, typeKey string) string {
	if pack != nil {
		if spec, ok := pack.Events[typeKey]; ok && strings.TrimSpace(spec.Label) != "" {
			return strings.TrimSpace(spec.Label)
		}
	}
	return typeKey
}

func formatEventModeCompact(spec campaignpack.EventTypeSpec) string {
	if spec.Mode == campaignpack.EventModePersonaThread {
		turns := spec.EffectiveMaxTurns()
		return fmt.Sprintf("🧵 %d %s", turns, plural(turns, "turn", "turns"))
	}
	return "🎲 roll"
}

func formatEventModeDetailed(spec campaignpack.EventTypeSpec) string {
	if spec.Mode == campaignpack.EventModePersonaThread {
		turns := spec.EffectiveMaxTurns()
		return fmt.Sprintf("🧵 Persona Thread (%d %s)", turns, plural(turns, "turn", "turns"))
	}
	return "🎲 Formula Scene (1 roll)"
}

func formatEventCompactCosts(spec campaignpack.EventTypeSpec) string {
	var parts []string
	if spec.ClockCost > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", spec.ClockCost, spec.ClockKey))
	}
	if spec.MeterCost > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", spec.MeterCost, spec.MeterCostKey))
	}
	if spec.CurrencyCost > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", spec.CurrencyCost, spec.CurrencyKey))
	}
	if len(parts) == 0 {
		return "free"
	}
	return strings.Join(parts, ", ")
}

// formatEventListCosts formats event costs concisely for the /event list
// catalog (stripping noisy suffixes like "_actions") so lines stay scannable
// without wrapping onto two lines.
func formatEventListCosts(spec campaignpack.EventTypeSpec) string {
	var parts []string
	if spec.ClockCost > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", spec.ClockCost, shortenCostKey(spec.ClockKey)))
	}
	if spec.MeterCost > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", spec.MeterCost, shortenCostKey(spec.MeterCostKey)))
	}
	if spec.CurrencyCost > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", spec.CurrencyCost, shortenCostKey(spec.CurrencyKey)))
	}
	if len(parts) == 0 {
		return "free"
	}
	return strings.Join(parts, ", ")
}

func shortenCostKey(key string) string {
	key = strings.TrimSpace(key)
	for _, suf := range []string{"_actions", "_action"} {
		if trimmed := strings.TrimSuffix(key, suf); trimmed != "" && trimmed != key {
			return trimmed
		}
	}
	return key
}

func formatEventFormulaField(pack *campaignpack.Pack, spec campaignpack.EventTypeSpec) string {
	fk := strings.TrimSpace(spec.FormulaKey)
	sk := strings.TrimSpace(spec.StatKey)
	if fk == "" && sk == "" {
		return ""
	}
	var parts []string
	if fk != "" {
		if pack != nil {
			if expr, ok := pack.Formulas[fk]; ok && strings.TrimSpace(expr) != "" {
				parts = append(parts, fmt.Sprintf("`%s` (`%s`)", fk, strings.TrimSpace(expr)))
			} else {
				parts = append(parts, fmt.Sprintf("`%s`", fk))
			}
		} else {
			parts = append(parts, fmt.Sprintf("`%s`", fk))
		}
	}
	if sk != "" {
		parts = append(parts, fmt.Sprintf("stat `%s`", sk))
	}
	return strings.Join(parts, " · ")
}

func formatEventOutcomeSummary(o *campaignpack.EventOutcomeSpec) string {
	if o == nil {
		return ""
	}
	var parts []string
	if s := strings.TrimSpace(o.LedgerSummary); s != "" {
		parts = append(parts, s)
	}
	if strings.TrimSpace(o.MeterKey) != "" && o.MeterDelta != 0 {
		parts = append(parts, fmt.Sprintf("%+d `%s`", o.MeterDelta, strings.TrimSpace(o.MeterKey)))
	}
	if strings.TrimSpace(o.CurrencyKey) != "" && o.CurrencyDelta != 0 {
		parts = append(parts, fmt.Sprintf("%+d %s", o.CurrencyDelta, strings.TrimSpace(o.CurrencyKey)))
	}
	if ref := strings.TrimSpace(o.GrantItemRef); ref != "" {
		parts = append(parts, fmt.Sprintf("Item: `%s`", ref))
	}
	if st := strings.TrimSpace(o.ApplyStatus); st != "" {
		parts = append(parts, fmt.Sprintf("Applies: `%s`", st))
	}
	if st := strings.TrimSpace(o.RemoveStatus); st != "" {
		parts = append(parts, fmt.Sprintf("Removes: `%s`", st))
	}
	return strings.Join(parts, " · ")
}

func eventStatusBadge(status string) string {
	switch asyncevents.Status(strings.ToLower(strings.TrimSpace(status))) {
	case asyncevents.StatusCompleted:
		return "✅"
	case asyncevents.StatusActive, asyncevents.StatusPending, asyncevents.StatusResolving:
		return "⏳"
	case asyncevents.StatusCancelled, asyncevents.StatusExpired:
		return "❌"
	default:
		return "•"
	}
}

// chunkLinesIntoFields splits lines across one or more non-inline embed fields
// so each field stays within Discord's 1024-char field value limit before
// fitEmbedFields enforces the 25-field and 6000-char aggregate caps.
func chunkLinesIntoFields(name string, lines []string) []discord.EmbedField {
	var fields []discord.EmbedField
	var cur []string
	curLen := 0
	flush := func() {
		if len(cur) == 0 {
			return
		}
		fieldName := name
		if len(fields) > 0 {
			fieldName = name + " (cont.)"
		}
		fields = append(fields, discord.EmbedField{
			Name:   discordfmt.Truncate(fieldName, discordfmt.EmbedFieldNameLimit),
			Value:  strings.Join(cur, "\n"),
			Inline: boolPtr(false),
		})
		cur = nil
		curLen = 0
	}

	for _, line := range lines {
		line = discordfmt.Truncate(line, discordfmt.EmbedFieldValueLimit)
		lineLen := len([]rune(line))
		sep := 0
		if len(cur) > 0 {
			sep = 1
		}
		if len(cur) > 0 && curLen+sep+lineLen > discordfmt.EmbedFieldValueLimit {
			flush()
			sep = 0
		}
		cur = append(cur, line)
		curLen += sep + lineLen
	}
	flush()
	return fields
}

// handleEventInviteButton handles DM Dispatch / Reject button clicks on the
// ephemeral /event roll-invites review card (#89).
func (g *Gateway) handleEventInviteButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	log := logging.FromContext(ctx, g.logger())
	verb, inviteID, ok := parseEventInviteButtonCustomID(data.CustomID())
	if !ok {
		return
	}
	if !memberCanManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Only a server manager / DM can dispatch or reject event invites.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	inv, err := g.store.GetEventInvite(ctx, inviteID)
	if err != nil {
		log.Error("load event invite for button", "invite_id", inviteID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Could not load that invite. Please try again.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	if inv == nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Invite not found.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	camp, err := g.store.GetCampaign(ctx, inv.CampaignID)
	if err != nil || camp == nil {
		log.Error("load campaign for event invite", "invite_id", inviteID, "campaign_id", inv.CampaignID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Could not load the campaign for that invite.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	guildID := componentGuildID(e)
	if !inviteBelongsToGuild(camp, guildID) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Invite not found.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		log.Error("parse campaign pack for event invite", "invite_id", inviteID, "campaign_id", camp.ID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Could not parse the campaign pack for that invite.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	actorID := e.User().ID.String()

	switch verb {
	case "reject":
		_, transitioned, terr := g.store.TransitionEventInviteStatus(
			ctx, inv.ID, db.EventInviteStatusPending, db.EventInviteStatusRejected, actorID, nil,
		)
		if terr != nil {
			log.Error("reject event invite failed", "invite_id", inv.ID, "err", terr)
			_ = e.CreateMessage(discord.MessageCreate{
				Content: "Failed to reject invite. Please try again.",
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}
		notice := "ℹ️ That invite was already decided."
		if transitioned {
			notice = fmt.Sprintf("❌ Rejected `%s` invite for <@%s>.", inv.EventTypeKey, inv.TargetUserID)
		}
		pending, _ := g.store.ListPendingEventInvites(ctx, camp.ID, eventInviteListLimit)
		embed, components := buildEventInviteReviewView(camp.Name, pack, pending, notice)
		_ = e.UpdateMessage(discord.MessageUpdate{
			Embeds:     &[]discord.Embed{embed},
			Components: &components,
		})

	case "dispatch":
		if !pack.ModuleEnabled("events") {
			_ = e.CreateMessage(discord.MessageCreate{
				Content: "Between-session async events are currently disabled for this campaign.",
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}
		spec, exists := pack.Events[inv.EventTypeKey]
		if !exists {
			_ = e.CreateMessage(discord.MessageCreate{
				Content: fmt.Sprintf("Event type `%s` is no longer configured in the campaign pack.", inv.EventTypeKey),
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}

		// Defer the component update before launching (thread creation + DB + queue)
		// so we never race Discord's 3-second component acknowledgment window.
		if err := e.DeferUpdateMessage(); err != nil {
			log.Warn("defer event invite dispatch update failed", "invite_id", inv.ID, "err", err)
			return
		}

		updateCard := func(notice string) {
			pending, _ := g.store.ListPendingEventInvites(ctx, camp.ID, eventInviteListLimit)
			embed, components := buildEventInviteReviewView(camp.Name, pack, pending, notice)
			if _, uerr := e.Client().Rest.UpdateInteractionResponse(
				e.ApplicationID(), e.Token(),
				discord.MessageUpdate{
					Embeds:     &[]discord.Embed{embed},
					Components: &components,
				},
			); uerr != nil {
				log.Warn("update event invite card failed", "invite_id", inv.ID, "err", uerr)
			}
		}

		// For dm_only events, transition pending -> offered and post a
		// player-facing Show Offer Card with Accept / Decline buttons so the
		// player consents before costs are charged or turn 1 opens (#93).
		if spec.IsDMOnly() {
			offeredInv, claimed, terr := g.store.TransitionEventInviteStatus(
				ctx, inv.ID, db.EventInviteStatusPending, db.EventInviteStatusOffered, actorID, nil,
			)
			if terr != nil {
				log.Error("claim event invite for offer failed", "invite_id", inv.ID, "err", terr)
				updateCard("⚠️ Failed to claim invite. Please try again.")
				return
			}
			if !claimed {
				updateCard("ℹ️ That invite was already offered, dispatched, or rejected.")
				return
			}

			postChannel := strings.TrimSpace(pack.Channels.DowntimeChannelID)
			if postChannel == "" {
				postChannel = e.Channel().ID().String()
			}
			if perr := g.postEventOfferCard(postChannel, pack, *offeredInv, spec, componentActorDisplayName(e)); perr != nil {
				if _, _, rerr := g.store.TransitionEventInviteStatus(
					ctx, inv.ID, db.EventInviteStatusOffered, db.EventInviteStatusPending, "", nil,
				); rerr != nil {
					log.Error("revert event invite offer after post failure", "invite_id", inv.ID, "err", rerr)
				}
				log.Error("post event offer card from roll-invites failed", "invite_id", inv.ID, "channel_id", postChannel, "err", perr)
				updateCard("⚠️ Could not post the invitation card to the channel. Please try again.")
				return
			}
			updateCard(fmt.Sprintf("🎬 Sent invitation for **%s** to <@%s> in <#%s>.", spec.Label, inv.TargetUserID, postChannel))
			return
		}

		// Atomically claim pending -> dispatched before launching so double-clicks
		// can never double-dispatch the same invite.
		_, claimed, terr := g.store.TransitionEventInviteStatus(
			ctx, inv.ID, db.EventInviteStatusPending, db.EventInviteStatusDispatched, actorID, nil,
		)
		if terr != nil {
			log.Error("claim event invite failed", "invite_id", inv.ID, "err", terr)
			updateCard("⚠️ Failed to claim invite. Please try again.")
			return
		}
		if !claimed {
			updateCard("ℹ️ That invite was already dispatched or rejected.")
			return
		}

		displayName := strings.TrimSpace(inv.CharacterName)
		if displayName == "" {
			displayName = "player"
		}
		target := eventStartTarget{
			userID:      inv.TargetUserID,
			displayName: displayName,
			invitedByID: actorID,
		}
		ev, postChannel, created, userErrMsg, lerr := g.launchAsyncEventCore(
			ctx,
			guildID,
			e.Channel().ID().String(),
			inviteDispatchIdempotencyKey(inv.ID, e.ID().String()),
			camp, pack, inv.EventTypeKey, spec, inv.HookNote, target,
		)
		if lerr != nil || userErrMsg != "" {
			// Revert claim back to pending so the DM can retry after resolving the issue.
			if _, _, rerr := g.store.TransitionEventInviteStatus(
				ctx, inv.ID, db.EventInviteStatusDispatched, db.EventInviteStatusPending, "", nil,
			); rerr != nil {
				log.Error("revert event invite claim after launch failure", "invite_id", inv.ID, "err", rerr)
			}
			if userErrMsg != "" {
				updateCard("⚠️ " + userErrMsg)
				return
			}
			log.Error("dispatch event invite launch failed", "invite_id", inv.ID, "err", lerr)
			updateCard("⚠️ Could not dispatch invite right now. Please try again.")
			return
		}

		if ev != nil {
			if serr := g.store.SetEventInviteDispatchedEvent(ctx, inv.ID, ev.ID); serr != nil {
				log.Warn("record dispatched_event_id on event invite", "invite_id", inv.ID, "event_id", ev.ID, "err", serr)
			}
		}
		if !created && ev != nil {
			updateCard(fmt.Sprintf("Event `%s` is already running (`%s`).", spec.Label, ev.ID))
			return
		}
		updateCard(formatEventStartConfirmation(spec, ev, postChannel, target))
	}
}

// inviteBelongsToGuild verifies that an event invite's campaign belongs to the
// Discord guild where the component interaction occurred, preventing cross-guild
// state mutation or leakage of another guild's pending invites.
func inviteBelongsToGuild(camp *db.Campaign, guildID string) bool {
	return camp != nil && strings.TrimSpace(guildID) != "" && camp.GuildID == guildID
}

// inviteDispatchIdempotencyKey scopes async_events creation to one specific DM
// button interaction so retrying Dispatch after a reverted launch failure
// creates a fresh async_events row rather than colliding on an earlier
// cancelled attempt. Concurrent double-clicks are already serialized by the
// atomic pending -> dispatched transition on event_invites.
func inviteDispatchIdempotencyKey(inviteID uuid.UUID, interactionID string) string {
	return fmt.Sprintf("invite:%s:%s", inviteID, interactionID)
}

func parseEventInviteButtonCustomID(id string) (verb string, inviteID uuid.UUID, ok bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 || parts[0] != eventInviteButtonPrefix {
		return "", uuid.Nil, false
	}
	if parts[1] != "dispatch" && parts[1] != "reject" {
		return "", uuid.Nil, false
	}
	parsed, err := uuid.Parse(parts[2])
	if err != nil {
		return "", uuid.Nil, false
	}
	return parts[1], parsed, true
}

// buildEventInviteReviewView builds the DM-only ephemeral embed and Dispatch /
// Reject button rows for pending post-session event invites, bounded to
// maxPendingInvitesDisplayed action rows (4 rows x 2 buttons = 8 buttons) so
// every message stays within Discord's 5-row / 25-button and embed limits.
func buildEventInviteReviewView(
	campaignName string,
	pack *campaignpack.Pack,
	pending []db.EventInvite,
	notice string,
) (discord.Embed, []discord.LayoutComponent) {
	const title = "🎲 Pending Event Invites"
	var footer *discord.EmbedFooter
	var footerLen int
	if name := strings.TrimSpace(campaignName); name != "" {
		footer = &discord.EmbedFooter{Text: name}
		footerLen = len([]rune(name))
	}

	var descLines []string
	if n := strings.TrimSpace(notice); n != "" {
		descLines = append(descLines, n)
	}
	if len(pending) == 0 {
		descLines = append(descLines, "All caught up — no pending event invites awaiting review.")
		return discord.Embed{
			Title:       title,
			Description: discordfmt.Truncate(strings.Join(descLines, "\n\n"), discordfmt.EmbedDescriptionLimit),
			Color:       colorIndigo,
			Footer:      footer,
		}, []discord.LayoutComponent{}
	}

	shown := pending
	if len(shown) > maxPendingInvitesDisplayed {
		shown = shown[:maxPendingInvitesDisplayed]
		descLines = append(descLines, fmt.Sprintf("Showing **%d** of **%d** pending invites. Dispatch or reject below to review more.", len(shown), len(pending)))
	}

	fields := make([]discord.EmbedField, 0, len(shown))
	components := make([]discord.LayoutComponent, 0, len(shown))
	for i, inv := range shown {
		label := inv.EventTypeKey
		var specDesc string
		if pack != nil {
			if spec, ok := pack.Events[inv.EventTypeKey]; ok {
				if l := strings.TrimSpace(spec.Label); l != "" {
					label = l
				}
				specDesc = strings.TrimSpace(spec.Description)
			}
		}
		targetText := fmt.Sprintf("<@%s>", inv.TargetUserID)
		if cn := strings.TrimSpace(inv.CharacterName); cn != "" {
			targetText = fmt.Sprintf("**%s** (<@%s>)", cn, inv.TargetUserID)
		}
		var val strings.Builder
		fmt.Fprintf(&val, "Player: %s", targetText)
		if !inv.CreatedAt.IsZero() {
			fmt.Fprintf(&val, " · <t:%d:R>", inv.CreatedAt.Unix())
		}
		if specDesc != "" {
			collapsed := strings.Join(strings.Fields(specDesc), " ")
			fmt.Fprintf(&val, "\n*%s*", discordfmt.Truncate(collapsed, maxInviteReviewDescRunes))
		}
		if note := strings.TrimSpace(inv.HookNote); note != "" {
			fmt.Fprintf(&val, "\n> %s", note)
		}
		fieldName := fmt.Sprintf("#%d — %s", i+1, label)
		fields = append(fields, discord.EmbedField{
			Name:   discordfmt.Truncate(fieldName, discordfmt.EmbedFieldNameLimit),
			Value:  discordfmt.Truncate(val.String(), discordfmt.EmbedFieldValueLimit),
			Inline: boolPtr(false),
		})

		who := strings.TrimSpace(inv.CharacterName)
		if who == "" {
			who = label
		}
		components = append(components, discord.NewActionRow(
			discord.NewSuccessButton(
				inviteButtonLabel(fmt.Sprintf("🎬 Dispatch #%d (%s)", i+1, who)),
				fmt.Sprintf("%s:dispatch:%s", eventInviteButtonPrefix, inv.ID),
			),
			discord.NewDangerButton(
				inviteButtonLabel(fmt.Sprintf("❌ Reject #%d", i+1)),
				fmt.Sprintf("%s:reject:%s", eventInviteButtonPrefix, inv.ID),
			),
		))
	}

	desc := discordfmt.Truncate(strings.Join(descLines, "\n\n"), discordfmt.EmbedDescriptionLimit)
	return discord.Embed{
		Title:       title,
		Description: desc,
		Color:       colorIndigo,
		Fields:      fitEmbedFields(len([]rune(title))+len([]rune(desc))+footerLen, fields),
		Footer:      footer,
	}, components
}

func inviteButtonLabel(s string) string {
	return discordfmt.Truncate(s, maxInviteButtonLabelRunes)
}

// componentActorDisplayName returns the guild-scoped display name for a
// component interaction's invoking user, falling back to their global username.
func componentActorDisplayName(e *events.ComponentInteractionCreate) string {
	if m := e.Member(); m != nil {
		if n := strings.TrimSpace(m.EffectiveName()); n != "" {
			return n
		}
	}
	if n := strings.TrimSpace(e.User().EffectiveName()); n != "" {
		return n
	}
	return "DM"
}

// inviteBelongsToPlayer verifies that the component clicker is the target
// player of the event offer, preventing bystanders from accepting or declining
// another player's invitation.
func inviteBelongsToPlayer(inv *db.EventInvite, userID string) bool {
	return inv != nil && strings.TrimSpace(userID) != "" && inv.TargetUserID == userID
}

// parseEventOfferButtonCustomID parses evoffer:<accept|decline>:<uuid> custom
// IDs strictly so malformed or unrelated component IDs are ignored safely.
func parseEventOfferButtonCustomID(id string) (verb string, inviteID uuid.UUID, ok bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 || parts[0] != eventOfferButtonPrefix {
		return "", uuid.Nil, false
	}
	if parts[1] != "accept" && parts[1] != "decline" {
		return "", uuid.Nil, false
	}
	parsed, err := uuid.Parse(parts[2])
	if err != nil {
		return "", uuid.Nil, false
	}
	return parts[1], parsed, true
}

func (g *Gateway) postEventOfferCard(
	channelID string,
	pack *campaignpack.Pack,
	inv db.EventInvite,
	spec campaignpack.EventTypeSpec,
	invitedByLabel string,
) error {
	if g.client == nil {
		return fmt.Errorf("discord client is not initialized")
	}
	cid, err := snowflake.Parse(strings.TrimSpace(channelID))
	if err != nil {
		return fmt.Errorf("parse offer channel id %q: %w", channelID, err)
	}
	content, embed, components := buildEventOfferMessage(pack, inv, spec, invitedByLabel)
	_, err = g.client.Rest.CreateMessage(cid, discord.MessageCreate{
		Content:    content,
		Embeds:     []discord.Embed{embed},
		Components: components,
	})
	return err
}

// buildEventOfferMessage constructs the player-facing Show Offer Card posted
// when a DM invites/dispatches a dm_only event (#93). The mention lives in
// message Content outside the embed so Discord triggers a real notification.
func buildEventOfferMessage(
	pack *campaignpack.Pack,
	inv db.EventInvite,
	spec campaignpack.EventTypeSpec,
	invitedByLabel string,
) (content string, embed discord.Embed, components []discord.LayoutComponent) {
	label := strings.TrimSpace(spec.Label)
	if label == "" {
		label = inv.EventTypeKey
	}
	content = fmt.Sprintf("🎬 <@%s> — You've been invited to **%s**!", inv.TargetUserID, label)

	color := colorAmber
	var author *discord.EmbedAuthor
	var authorLen int
	if pack != nil && strings.TrimSpace(spec.PersonaKey) != "" {
		if p, ok := pack.Personas[spec.PersonaKey]; ok {
			if p.Color > 0 {
				color = p.Color
			}
			if name := strings.TrimSpace(p.Name); name != "" {
				authorName := "🎭 Hosted by " + name
				author = &discord.EmbedAuthor{Name: authorName}
				authorLen = len([]rune(authorName))
			}
		}
	}

	title := discordfmt.Truncate("✨ Invitation: "+label, maxEmbedTitleRunes)
	desc := formatOfferDescription(inv.HookNote, spec.Description)

	stakes := formatOfferStakesField(spec)
	fields := []discord.EmbedField{
		{Name: "Format", Value: formatEventModeDetailed(spec), Inline: boolPtr(true)},
		{Name: "Entry Cost", Value: formatEventCompactCosts(spec), Inline: boolPtr(true)},
		{Name: "Stakes", Value: stakes, Inline: boolPtr(true)},
	}

	inviter := strings.TrimSpace(invitedByLabel)
	if inviter == "" {
		inviter = "DM"
	}
	footerText := discordfmt.Truncate(fmt.Sprintf("Invited by %s · Single-use offer", inviter), maxEmbedFooterRunes)
	footer := &discord.EmbedFooter{Text: footerText}

	baseLen := authorLen + len([]rune(title)) + len([]rune(desc)) + len([]rune(footerText))
	embed = discord.Embed{
		Author:      author,
		Title:       title,
		Description: desc,
		Color:       color,
		Fields:      fitEmbedFields(baseLen, fields),
		Footer:      footer,
	}

	components = []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewSuccessButton("✅ Accept", fmt.Sprintf("%s:accept:%s", eventOfferButtonPrefix, inv.ID)),
			discord.NewDangerButton("❌ Decline", fmt.Sprintf("%s:decline:%s", eventOfferButtonPrefix, inv.ID)),
		),
	}
	return content, embed, components
}

// buildEventOfferAcceptedEmbed renders the updated Show Offer Card after the
// target player clicks Accept and the async event starts.
func buildEventOfferAcceptedEmbed(
	pack *campaignpack.Pack,
	inv db.EventInvite,
	spec campaignpack.EventTypeSpec,
	ev *db.AsyncEvent,
	postChannel string,
) discord.Embed {
	label := strings.TrimSpace(spec.Label)
	if label == "" {
		label = inv.EventTypeKey
	}
	var author *discord.EmbedAuthor
	if pack != nil && strings.TrimSpace(spec.PersonaKey) != "" {
		if p, ok := pack.Personas[spec.PersonaKey]; ok {
			if name := strings.TrimSpace(p.Name); name != "" {
				author = &discord.EmbedAuthor{Name: "🎭 Hosted by " + name}
			}
		}
	}

	var statusLine string
	if spec.Mode == campaignpack.EventModePersonaThread {
		ch := postChannel
		if ev != nil && strings.TrimSpace(ev.ThreadID) != "" {
			ch = strings.TrimSpace(ev.ThreadID)
		}
		if ch != "" {
			statusLine = fmt.Sprintf("🧵 Thread opened: <#%s>", ch)
		} else {
			statusLine = "🧵 Thread opened."
		}
	} else {
		statusLine = "🎲 Resolving now..."
	}

	desc := formatOfferDescription(inv.HookNote, spec.Description)
	if desc != "" {
		desc = desc + "\n\n" + statusLine
	} else {
		desc = statusLine
	}

	return discord.Embed{
		Author:      author,
		Title:       discordfmt.Truncate("✅ Accepted: "+label, maxEmbedTitleRunes),
		Description: discordfmt.Truncate(desc, discordfmt.EmbedDescriptionLimit),
		Color:       colorGreen,
		Footer:      &discord.EmbedFooter{Text: "Single-use offer · Accepted"},
	}
}

// buildEventOfferDeclinedEmbed renders the updated Show Offer Card in slate
// after the target player clicks Decline.
func buildEventOfferDeclinedEmbed(
	pack *campaignpack.Pack,
	inv db.EventInvite,
	spec campaignpack.EventTypeSpec,
) discord.Embed {
	label := strings.TrimSpace(spec.Label)
	if label == "" {
		label = inv.EventTypeKey
	}
	var author *discord.EmbedAuthor
	if pack != nil && strings.TrimSpace(spec.PersonaKey) != "" {
		if p, ok := pack.Personas[spec.PersonaKey]; ok {
			if name := strings.TrimSpace(p.Name); name != "" {
				author = &discord.EmbedAuthor{Name: "🎭 Hosted by " + name}
			}
		}
	}
	return discord.Embed{
		Author:      author,
		Title:       discordfmt.Truncate("❌ Declined: "+label, maxEmbedTitleRunes),
		Description: formatOfferDescription(inv.HookNote, spec.Description),
		Color:       colorSlate,
		Footer:      &discord.EmbedFooter{Text: "Single-use offer · Declined"},
	}
}

func formatOfferDescription(hookNote, specDesc string) string {
	var parts []string
	if h := strings.TrimSpace(hookNote); h != "" {
		parts = append(parts, "> "+strings.ReplaceAll(h, "\n", "\n> "))
	}
	if d := strings.TrimSpace(specDesc); d != "" {
		parts = append(parts, d)
	}
	return discordfmt.Truncate(strings.Join(parts, "\n\n"), discordfmt.EmbedDescriptionLimit)
}

func formatOfferStakesField(spec campaignpack.EventTypeSpec) string {
	var parts []string
	if s := formatEventOutcomeSummary(spec.SuccessOutcome); s != "" {
		parts = append(parts, "✅ "+s)
	}
	if f := formatEventOutcomeSummary(spec.FailureOutcome); f != "" {
		parts = append(parts, "❌ "+f)
	}
	if len(parts) == 0 {
		return "Narrative outcome"
	}
	return strings.Join(parts, "\n")
}

// handleEventOfferButton handles player Accept / Decline button clicks on a
// DM-dispatched dm_only Show Offer Card (#93).
func (g *Gateway) handleEventOfferButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	log := logging.FromContext(ctx, g.logger())
	verb, inviteID, ok := parseEventOfferButtonCustomID(data.CustomID())
	if !ok {
		return
	}

	inv, err := g.store.GetEventInvite(ctx, inviteID)
	if err != nil {
		log.Error("load event invite for offer button", "invite_id", inviteID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Could not load that invitation. Please try again.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	if inv == nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Invitation not found.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	camp, err := g.store.GetCampaign(ctx, inv.CampaignID)
	if err != nil || camp == nil {
		log.Error("load campaign for event offer", "invite_id", inviteID, "campaign_id", inv.CampaignID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Could not load the campaign for that invitation.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	guildID := componentGuildID(e)
	if !inviteBelongsToGuild(camp, guildID) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Invitation not found.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	actorID := e.User().ID.String()
	if !inviteBelongsToPlayer(inv, actorID) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("Only <@%s> can respond to this invitation.", inv.TargetUserID),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		log.Error("parse campaign pack for event offer", "invite_id", inviteID, "campaign_id", camp.ID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Could not load the campaign pack for that invitation.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	spec, exists := pack.Events[inv.EventTypeKey]

	switch verb {
	case "decline":
		_, transitioned, terr := g.store.TransitionEventInviteStatus(
			ctx, inv.ID, db.EventInviteStatusOffered, db.EventInviteStatusDeclined, actorID, nil,
		)
		if terr != nil {
			log.Error("decline event offer failed", "invite_id", inv.ID, "err", terr)
			_ = e.CreateMessage(discord.MessageCreate{
				Content: "Failed to decline invitation. Please try again.",
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}
		if !transitioned {
			_ = e.CreateMessage(discord.MessageCreate{
				Content: "This invitation has already been responded to.",
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}
		embed := buildEventOfferDeclinedEmbed(pack, *inv, spec)
		emptyComps := []discord.LayoutComponent{}
		_ = e.UpdateMessage(discord.MessageUpdate{
			Embeds:     &[]discord.Embed{embed},
			Components: &emptyComps,
		})

	case "accept":
		if !pack.ModuleEnabled("events") {
			_ = e.CreateMessage(discord.MessageCreate{
				Content: "Between-session async events are currently disabled for this campaign.",
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}
		if !exists {
			_ = e.CreateMessage(discord.MessageCreate{
				Content: fmt.Sprintf("Event type `%s` is no longer configured in the campaign pack.", inv.EventTypeKey),
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}

		// Defer the component update immediately before DB/thread/queue work so
		// we never race Discord's 3-second component acknowledgment window.
		if err := e.DeferUpdateMessage(); err != nil {
			log.Warn("defer event offer accept update failed", "invite_id", inv.ID, "err", err)
			return
		}

		sendEphemeralFollowup := func(msg string) {
			if _, ferr := e.Client().Rest.CreateFollowupMessage(
				e.ApplicationID(), e.Token(),
				discord.MessageCreate{
					Content: msg,
					Flags:   discord.MessageFlagEphemeral,
				},
			); ferr != nil {
				log.Warn("send event offer ephemeral followup failed", "invite_id", inv.ID, "err", ferr)
			}
		}

		// Preserve the DM who offered the invite so we can restore decided_by if
		// startup fails and also credit them in the opened thread notice.
		offeredByID := inv.DecidedBy

		// Atomically claim offered -> accepted so concurrent double-clicks can
		// never charge costs or launch the event twice.
		_, claimed, terr := g.store.TransitionEventInviteStatus(
			ctx, inv.ID, db.EventInviteStatusOffered, db.EventInviteStatusAccepted, actorID, nil,
		)
		if terr != nil {
			log.Error("claim event offer failed", "invite_id", inv.ID, "err", terr)
			sendEphemeralFollowup("⚠️ Failed to accept invitation. Please try again.")
			return
		}
		if !claimed {
			sendEphemeralFollowup("ℹ️ This invitation has already been accepted or declined.")
			return
		}

		displayName := strings.TrimSpace(inv.CharacterName)
		if displayName == "" {
			displayName = componentActorDisplayName(e)
		}
		target := eventStartTarget{
			userID:      inv.TargetUserID,
			displayName: displayName,
			invitedByID: offeredByID,
		}
		ev, postChannel, _, userErrMsg, lerr := g.launchAsyncEventCore(
			ctx,
			guildID,
			e.Channel().ID().String(),
			inviteDispatchIdempotencyKey(inv.ID, e.ID().String()),
			camp, pack, inv.EventTypeKey, spec, inv.HookNote, target,
		)
		if lerr != nil || userErrMsg != "" {
			// Revert accepted -> offered so the player can retry after resolving
			// insufficient resources, leaving the Offer Card buttons intact.
			if _, _, rerr := g.store.TransitionEventInviteStatus(
				ctx, inv.ID, db.EventInviteStatusAccepted, db.EventInviteStatusOffered, offeredByID, nil,
			); rerr != nil {
				log.Error("revert event offer claim after launch failure", "invite_id", inv.ID, "err", rerr)
			}
			if userErrMsg != "" {
				sendEphemeralFollowup(userErrMsg)
				return
			}
			log.Error("accept event offer launch failed", "invite_id", inv.ID, "err", lerr)
			sendEphemeralFollowup("⚠️ Could not start the event right now. Please try again.")
			return
		}

		if ev != nil {
			if serr := g.store.SetEventInviteDispatchedEvent(ctx, inv.ID, ev.ID); serr != nil {
				log.Warn("record dispatched_event_id on accepted offer", "invite_id", inv.ID, "event_id", ev.ID, "err", serr)
			}
		}

		embed := buildEventOfferAcceptedEmbed(pack, *inv, spec, ev, postChannel)
		emptyComps := []discord.LayoutComponent{}
		if _, uerr := e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(), e.Token(),
			discord.MessageUpdate{
				Embeds:     &[]discord.Embed{embed},
				Components: &emptyComps,
			},
		); uerr != nil {
			log.Warn("update accepted event offer card failed", "invite_id", inv.ID, "err", uerr)
		}
	}
}
