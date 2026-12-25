package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/stephencshelton/discord-dnd-bot/internal/broadcast"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// handleBroadcast routes /broadcast subcommands (`run`, `previously-on`).
// Guild-only and restricted to Manage Server / Administrator because generating
// broadcasts and pre-session digests triggers LLM generation, optional art
// generation, and optional outbound webhooks. Enqueues jobs onto Redis so the
// gateway never blocks on slow AI calls.
func (g *Gateway) handleBroadcast(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("`/broadcast` can only be used in a server.", true)
	}
	if !ic.canManageGuild() {
		return ic.reply("You need **Manage Server** permission to run `/broadcast`.", true)
	}
	if g.queue == nil {
		return ic.reply("The background job queue is not configured on this gateway.", true)
	}

	switch ic.subcommand() {
	case "run":
		return g.handleBroadcastRun(ctx, ic, guildID)
	case "previously-on":
		return g.handleBroadcastPreviouslyOn(ctx, ic, guildID)
	}
	return fmt.Errorf("unknown broadcast subcommand %q", ic.subcommand())
}

func (g *Gateway) handleBroadcastRun(ctx context.Context, ic *ictx, guildID string) error {
	if _, err := g.store.EnsureGuild(ctx, guildID); err != nil {
		return err
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	// Defer before DB schedule sync, window allocation, and Redis enqueue so we
	// never risk missing Discord's 3-second initial response window.
	if err := ic.ack(true); err != nil {
		return err
	}

	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		logging.FromContext(ctx, g.log).Error("broadcast run: parse campaign pack", "campaign", camp.ID, "err", err)
		return ic.followup("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.")
	}

	if err := g.store.SyncBroadcastSchedule(ctx, camp.ID, pack, time.Now().UTC()); err != nil {
		logging.FromContext(ctx, g.log).Warn("broadcast run: sync broadcast schedule failed", "campaign", camp.ID, "err", err)
	}

	sched, err := g.store.AllocateManualBroadcastWindow(ctx, camp.ID)
	if err != nil {
		logging.FromContext(ctx, g.log).Error("broadcast run: allocate window", "campaign", camp.ID, "err", err)
		return ic.followup("I couldn't schedule the broadcast window. Please try again.")
	}

	windowKey := broadcast.WindowKey(sched.LastWindowEpoch)
	targetChannel := ic.channelID()
	if ch := strings.TrimSpace(pack.Channels.BroadcastChannelID); ch != "" {
		targetChannel = ch
	}

	payload := queue.GenerateBroadcastPayload{
		CampaignID: camp.ID.String(),
		GuildID:    guildID,
		ChannelID:  targetChannel,
		WindowKey:  windowKey,
		Force:      ic.optBool("force"),
	}
	if err := g.queue.Enqueue(ctx, queue.JobGenerateBroadcast, payload); err != nil {
		logging.FromContext(ctx, g.log).Error("broadcast run: enqueue job",
			"campaign", camp.ID, "window_key", windowKey, "err", err)
		return ic.followup("I couldn't enqueue the broadcast job. Please try again.")
	}

	mode := broadcast.ApprovalMode(pack)
	note := "It will be queued for DM review in `/review-session`."
	if mode == campaignpack.ApprovalModeAuto {
		note = "It will publish automatically once ready."
	}
	logging.FromContext(ctx, g.log).Info("broadcast run queued",
		"campaign", camp.ID, "guild", guildID, "window_key", windowKey, "mode", mode, "user", ic.userID())
	return ic.followup(fmt.Sprintf("📡 Queued in-world broadcast (`%s`) for **%s**. %s", windowKey, camp.Name, note))
}

func (g *Gateway) handleBroadcastPreviouslyOn(ctx context.Context, ic *ictx, guildID string) error {
	if _, err := g.store.EnsureGuild(ctx, guildID); err != nil {
		return err
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	targetChannel := ic.channelID()
	if ch, rerr := g.store.ResolveNotesChannel(ctx, guildID, camp.ID); rerr == nil && strings.TrimSpace(ch) != "" {
		targetChannel = strings.TrimSpace(ch)
	}

	includeArt := true
	if v, ok := ic.optBoolOpt("include_art"); ok {
		includeArt = v
	}

	payload := queue.PreviouslyOnPayload{
		GuildID:        guildID,
		CampaignID:     camp.ID.String(),
		ChannelID:      targetChannel,
		RequestedBy:    ic.userID(),
		IncludeArt:     includeArt,
		IdempotencyKey: fmt.Sprintf("previously-on:manual:%s", ic.interactionID()),
	}
	if err := g.queue.Enqueue(ctx, queue.JobPreviouslyOn, payload); err != nil {
		logging.FromContext(ctx, g.log).Error("broadcast previously-on: enqueue job",
			"campaign", camp.ID, "channel", targetChannel, "err", err)
		return ic.reply("I couldn't enqueue the 'Previously On…' digest job. Please try again.", true)
	}

	logging.FromContext(ctx, g.log).Info("broadcast previously-on queued",
		"campaign", camp.ID, "guild", guildID, "channel", targetChannel, "include_art", includeArt, "user", ic.userID())
	return ic.reply(fmt.Sprintf("🎬 Generating your 'Previously On…' digest — I'll post it in <#%s> shortly.", targetChannel), true)
}
