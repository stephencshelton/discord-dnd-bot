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

	// eventListLimit caps how many recent events /event list renders per reply.
	eventListLimit = 10

	// maxThreadNameRunes is Discord's thread channel name limit (100 chars).
	maxThreadNameRunes = 100
)

func (g *Gateway) handleEvent(ctx context.Context, ic *ictx) error {
	switch ic.subcommand() {
	case "start":
		return g.handleEventStart(ctx, ic)
	case "invite":
		return g.handleEventInvite(ctx, ic)
	case "list":
		return g.handleEventList(ctx, ic)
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
	return g.launchAsyncEvent(ctx, ic, camp, pack, typeKey, spec, note, eventStartTarget{
		userID:      targetUser.ID,
		displayName: targetUser.DisplayName,
		invitedByID: ic.userID(),
	})
}

func (g *Gateway) resolveEventStartInputs(ctx context.Context, ic *ictx) (*db.Campaign, *campaignpack.Pack, string, campaignpack.EventTypeSpec, string, string, error) {
	camp, err := g.activeCampaign(ctx, ic.guildID())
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
	log := logging.FromContext(ctx, g.logger())
	if err := ic.ack(false); err != nil {
		return err
	}

	var charID *uuid.UUID
	chars, err := g.store.ListPCs(ctx, camp.ID)
	if err == nil {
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
		targetChannel = ic.channelID()
	}

	now := time.Now().UTC()
	ev, created, err := g.store.CreateAsyncEvent(ctx, db.AsyncEvent{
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
		IdempotencyKey: "interaction:" + ic.interactionID(),
		ExpiresAt:      now.Add(asyncevents.DefaultExpiration),
	})
	if err != nil {
		return fmt.Errorf("create async event: %w", err)
	}
	if !created {
		return ic.followup(fmt.Sprintf("Event `%s` is already running (`%s`).", spec.Label, ev.ID))
	}

	if err := asyncevents.ChargeCosts(ctx, g.store, camp.ID, ev.ID, charID, target.userID, externalActorID, typeKey, spec); err != nil {
		_, _, _ = g.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusCancelled), ev.TurnCount, ev.State)
		log.Warn("async event cost check failed", "event_id", ev.ID, "event_type", typeKey, "err", err)
		return ic.followup(formatCostError(spec, err))
	}

	postChannel := targetChannel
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
			return fmt.Errorf("reserve opening turn: %w", err)
		}
		return ic.followup("Could not start the event right now. Please try again.")
	}

	if err := g.queue.Enqueue(ctx, queue.JobAsyncEventTurn, queue.AsyncEventTurnPayload{
		EventID:    ev.ID.String(),
		GuildID:    ic.guildID(),
		ChannelID:  postChannel,
		TurnNumber: reserved.WorkerSeq,
		Resolve:    reserved.ShouldClose,
	}); err != nil {
		if rerr := asyncevents.RefundCosts(ctx, g.store, camp.ID, ev.ID, charID, target.userID, externalActorID, typeKey, spec); rerr != nil {
			log.Error("failed to refund async event costs after enqueue failure", "event_id", ev.ID, "err", rerr)
		}
		_, _, _ = g.store.TransitionAsyncEventStatus(ctx, ev.ID, reserved.Event.Status, string(asyncevents.StatusCancelled), reserved.Event.TurnCount, reserved.Event.State)
		return fmt.Errorf("enqueue async_event_turn: %w", err)
	}

	msg := formatEventStartConfirmation(spec, ev, postChannel, target)
	if spec.Mode == campaignpack.EventModePersonaThread {
		return ic.followupWithComponents(msg, eventActionRow(ev.ID))
	}
	return ic.followup(msg)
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
	camp, err := g.activeCampaign(ctx, ic.guildID())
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
	recent, err := g.store.ListAsyncEvents(ctx, camp.ID, ic.userID(), eventListLimit)
	if err != nil {
		return fmt.Errorf("list async events: %w", err)
	}
	var snap *vtt.SheetSnapshot
	if s, serr := g.store.GetCharacterSnapshotByUser(ctx, camp.ID, ic.userID()); serr == nil {
		snap = s
	}
	var downtimeMeter *trackers.CharacterTracker
	if pack.DowntimeBudget != nil && strings.TrimSpace(pack.DowntimeBudget.MeterKey) != "" {
		if pc, perr := g.userCharacter(ctx, camp.ID, ic.userID()); perr == nil && pc != nil {
			if m, merr := g.store.GetCharacterTracker(ctx, camp.ID, pc.ID, pack.DowntimeBudget.MeterKey); merr == nil {
				downtimeMeter = m
			}
		}
	}
	sheetStatus := formatCompactSheetStatus(snap, downtimeMeter, pack.DowntimeBudget)
	return ic.replyEmbedEphemeral(buildEventListEmbed(camp.Name, pack, recent, sheetStatus))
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

	if err := g.queue.Enqueue(ctx, queue.JobAsyncEventTurn, queue.AsyncEventTurnPayload{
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
		_, _, err = g.store.TransitionAsyncEventStatus(ctx, ev.ID, ev.Status, string(asyncevents.StatusCancelled), ev.TurnCount, ev.State)
		if err != nil {
			log.Error("cancel async event button failed", "event_id", ev.ID, "err", err)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Failed to cancel event.", Flags: discord.MessageFlagEphemeral})
			return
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
		if err := g.queue.Enqueue(ctx, queue.JobAsyncEventTurn, queue.AsyncEventTurnPayload{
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

// buildEventListEmbed renders configured between-session event types and the
// player's recent events as an indigo embed with relative <t:UNIX:R> timestamps
// and clickable <#thread_id> links where present. When sheetStatus is non-empty,
// it is shown at the top so players see their HP, debuffs, currencies, and
// remaining downtime budget before running /event start.
func buildEventListEmbed(campaignName string, pack *campaignpack.Pack, recent []db.AsyncEvent, sheetStatus string) discord.Embed {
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

	if pack == nil || len(pack.Events) == 0 {
		fields = append(fields, discord.EmbedField{
			Name:   "Configured Event Types",
			Value:  "*(none configured in campaign pack)*",
			Inline: boolPtr(false),
		})
	} else {
		keys := make([]string, 0, len(pack.Events))
		for k := range pack.Events {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var lines []string
		for _, k := range keys {
			spec := pack.Events[k]
			var b strings.Builder
			fmt.Fprintf(&b, "• `%s` — **%s** (`%s`", k, spec.Label, spec.Mode)
			if spec.IsDMOnly() {
				b.WriteString(", invite-only")
			}
			if spec.ClockCost > 0 {
				fmt.Fprintf(&b, ", cost %d %s", spec.ClockCost, spec.ClockKey)
			}
			if spec.MeterCost > 0 {
				fmt.Fprintf(&b, ", cost %d %s", spec.MeterCost, spec.MeterCostKey)
			}
			if spec.CurrencyCost > 0 {
				fmt.Fprintf(&b, ", cost %d %s", spec.CurrencyCost, spec.CurrencyKey)
			}
			b.WriteString(")")
			if spec.Description != "" {
				fmt.Fprintf(&b, ": %s", spec.Description)
			}
			lines = append(lines, b.String())
		}
		fields = append(fields, chunkLinesIntoFields("Configured Event Types", lines)...)
	}

	if len(recent) == 0 {
		fields = append(fields, discord.EmbedField{
			Name:   "Your Recent Events",
			Value:  "*(none yet)*",
			Inline: boolPtr(false),
		})
	} else {
		lines := make([]string, 0, len(recent))
		for _, ev := range recent {
			var parts []string
			parts = append(parts, fmt.Sprintf("%s `%s`", eventStatusBadge(ev.Status), ev.EventTypeKey))
			parts = append(parts, fmt.Sprintf("turns %d/%d", ev.TurnCount, ev.MaxTurns))
			if !ev.CreatedAt.IsZero() {
				parts = append(parts, fmt.Sprintf("<t:%d:R>", ev.CreatedAt.Unix()))
			}
			if strings.TrimSpace(ev.ThreadID) != "" {
				parts = append(parts, fmt.Sprintf("<#%s>", strings.TrimSpace(ev.ThreadID)))
			}
			parts = append(parts, fmt.Sprintf("`%s`", ev.ID))
			lines = append(lines, "• "+strings.Join(parts, " · "))
		}
		fields = append(fields, chunkLinesIntoFields("Your Recent Events", lines)...)
	}

	return discord.Embed{
		Title:  title,
		Color:  colorIndigo,
		Fields: fitEmbedFields(len([]rune(title))+footerLen, fields),
		Footer: footer,
	}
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
