package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// campaignResolverStore is the narrow slice of *db.Store needed to resolve
// the campaign for a channel, allowing pure-Go unit tests without PostgreSQL.
type campaignResolverStore interface {
	GetChannelCampaign(ctx context.Context, guildID, channelID string) (*db.Campaign, error)
	GetActiveCampaign(ctx context.Context, guildID string) (*db.Campaign, error)
}

// resolveCampaignForChannelStore resolves the campaign targeting a Discord
// channel in precedence order:
//  1. direct channel binding in channel_campaigns for channelID;
//  2. parent channel binding for parentChannelID (so threads inside a bound
//     channel automatically inherit its campaign);
//  3. guild-wide active_campaign fallback.
func resolveCampaignForChannelStore(ctx context.Context, st campaignResolverStore, guildID, channelID, parentChannelID string) (*db.Campaign, error) {
	if channelID != "" {
		c, err := st.GetChannelCampaign(ctx, guildID, channelID)
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, db.ErrNotFound) {
			return nil, err
		}
	}
	if parentChannelID != "" && parentChannelID != channelID {
		c, err := st.GetChannelCampaign(ctx, guildID, parentChannelID)
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, db.ErrNotFound) {
			return nil, err
		}
	}
	return st.GetActiveCampaign(ctx, guildID)
}

// resolveCampaignForChannel resolves the campaign for a Discord channel (or
// thread) in guildID, falling back to the guild's active campaign.
func (g *Gateway) resolveCampaignForChannel(ctx context.Context, guildID, channelID, parentChannelID string) (*db.Campaign, error) {
	return resolveCampaignForChannelStore(ctx, g.store, guildID, channelID, parentChannelID)
}

// activeCampaign resolves the guild's active campaign or returns a user-facing
// error suitable for followup.
func (g *Gateway) activeCampaign(ctx context.Context, guildID string) (*db.Campaign, error) {
	c, err := g.store.GetActiveCampaign(ctx, guildID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, errors.New("no active campaign — create one with `/campaign create` then `/campaign activate`")
	}
	return c, err
}

// activeCampaignForChannel resolves the campaign bound to channelID (or its
// parentChannelID if a thread), falling back to the guild's active campaign,
// and maps db.ErrNotFound to the standard user-facing prompt.
func (g *Gateway) activeCampaignForChannel(ctx context.Context, guildID, channelID, parentChannelID string) (*db.Campaign, error) {
	c, err := g.resolveCampaignForChannel(ctx, guildID, channelID, parentChannelID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, errors.New("no active campaign — create one with `/campaign create` then `/campaign activate`")
	}
	return c, err
}

// activeCampaignForInteraction resolves the campaign for a slash-command
// interaction. Guild invocations check the channel (and thread parent) binding
// before falling back to the guild's active campaign; DM invocations skip
// channel bindings and use the resolved guild's active campaign.
func (g *Gateway) activeCampaignForInteraction(ctx context.Context, guildID string, ic *ictx) (*db.Campaign, error) {
	channelID := ""
	parentID := ""
	if ic != nil && ic.guildID() != "" {
		channelID = ic.channelID()
		parentID = ic.parentChannelID()
	}
	return g.activeCampaignForChannel(ctx, guildID, channelID, parentID)
}

// checkCampaignChannelBindAccess enforces server-only, Manage Server/Admin
// RBAC, and non-thread guards for /campaign bind and /campaign unbind.
func checkCampaignChannelBindAccess(action string, inGuild, canManageGuild, isThread bool, parentChannelID string) string {
	if !inGuild {
		return fmt.Sprintf("Use `/campaign %s` inside a server channel.", action)
	}
	if !canManageGuild {
		return fmt.Sprintf("`/campaign %s` requires **Manage Server** or **Administrator** permissions.", action)
	}
	if isThread {
		if parentChannelID != "" {
			return fmt.Sprintf("Threads automatically inherit their parent channel's campaign binding. Run `/campaign %s` in <#%s> instead.", action, parentChannelID)
		}
		return fmt.Sprintf("Threads automatically inherit their parent channel's campaign binding. Run `/campaign %s` in the parent channel instead.", action)
	}
	return ""
}

// formatCampaignList renders /campaign list output, marking the guild's active
// campaign and listing any channels bound to each campaign.
func formatCampaignList(camps []db.Campaign, active *db.Campaign, bindings []db.ChannelCampaignBinding) string {
	boundByCamp := make(map[uuid.UUID][]string)
	for _, b := range bindings {
		boundByCamp[b.CampaignID] = append(boundByCamp[b.CampaignID], fmt.Sprintf("<#%s>", b.ChannelID))
	}
	var b strings.Builder
	for _, c := range camps {
		marker := "•"
		if active != nil && active.ID == c.ID {
			marker = "▶"
		}
		line := fmt.Sprintf("%s **%s**", marker, c.Name)
		if c.System != "" {
			line += " *(" + c.System + ")*"
		}
		if channels := boundByCamp[c.ID]; len(channels) > 0 {
			line += " — bound to " + strings.Join(channels, ", ")
		}
		if c.Archived {
			line += " — archived"
		}
		b.WriteString(listLine(line) + "\n")
	}
	return b.String()
}

// listLineLimit caps a single entry's line in a listing. Listings are indexes:
// one entry must not be able to crowd out the rest (or blow the message limit)
// just because its description is long. Full detail lives on the entry itself.
const listLineLimit = 240

// listLine bounds one listing row, cutting on a word boundary so it reads as
// abbreviated rather than corrupted.
func listLine(s string) string {
	return discordfmt.Truncate(s, listLineLimit)
}

// plural picks the singular or plural suffix for n.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (g *Gateway) handleCampaign(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	if _, err := g.store.EnsureGuild(ctx, guildID); err != nil {
		return err
	}

	switch ic.subcommand() {
	case "create":
		name := ic.optString("name")
		system := ic.optString("system")
		premise := ic.optString("premise")
		c, err := g.store.CreateCampaign(ctx, guildID, name, system, premise)
		if err != nil {
			return err
		}
		// Auto-activate the first campaign for convenience.
		if existing, _ := g.store.ListCampaigns(ctx, guildID, false); len(existing) == 1 {
			_ = g.store.SetActiveCampaign(ctx, guildID, c.ID)
		}
		return ic.reply(fmt.Sprintf("📖 Created campaign **%s**. Activate it with `/campaign activate`.", c.Name), false)

	case "list":
		camps, err := g.store.ListCampaigns(ctx, guildID, true)
		if err != nil {
			return err
		}
		if len(camps) == 0 {
			return ic.reply("No campaigns yet. Create one with `/campaign create`.", true)
		}
		active, _ := g.store.GetActiveCampaign(ctx, guildID)
		bindings, _ := g.store.ListChannelCampaignBindings(ctx, guildID)
		return ic.replyLong(formatCampaignList(camps, active, bindings), true)

	case "activate":
		name := ic.optString("name")
		c, err := g.findCampaignByName(ctx, guildID, name)
		if err != nil {
			return err
		}
		if err := g.store.SetActiveCampaign(ctx, guildID, c.ID); err != nil {
			return err
		}
		return ic.reply(fmt.Sprintf("▶ Active campaign is now **%s**.", c.Name), false)

	case "bind":
		if denied := checkCampaignChannelBindAccess("bind", ic.guildID() != "", ic.canManageGuild(), ic.isThread(), ic.parentChannelID()); denied != "" {
			return ic.reply(denied, true)
		}
		name := ic.optString("name")
		c, err := g.findCampaignByName(ctx, guildID, name)
		if err != nil {
			return ic.reply(err.Error(), true)
		}
		if err := g.store.BindChannelCampaign(ctx, ic.channelID(), guildID, c.ID); err != nil {
			return err
		}
		return ic.reply(fmt.Sprintf("📌 Bound <#%s> to campaign **%s**. Commands and threads in this channel will now target **%s**.", ic.channelID(), c.Name, c.Name), false)

	case "unbind":
		if denied := checkCampaignChannelBindAccess("unbind", ic.guildID() != "", ic.canManageGuild(), ic.isThread(), ic.parentChannelID()); denied != "" {
			return ic.reply(denied, true)
		}
		removed, err := g.store.UnbindChannelCampaign(ctx, ic.channelID(), guildID)
		if err != nil {
			return err
		}
		if !removed {
			return ic.reply("This channel isn't bound to a specific campaign (it already uses the server's active campaign).", true)
		}
		return ic.reply(fmt.Sprintf("🔓 Unbound <#%s>. Commands here will now use the server's active campaign.", ic.channelID()), false)

	case "archive":
		name := ic.optString("name")
		c, err := g.findCampaignByName(ctx, guildID, name)
		if err != nil {
			return err
		}
		if err := g.store.SetCampaignArchived(ctx, c.ID, true); err != nil {
			return err
		}
		return ic.reply(fmt.Sprintf("🗄️ Archived **%s**.", c.Name), false)

	case "delete":
		return g.campaignDelete(ctx, ic, guildID)
	}
	return fmt.Errorf("unknown campaign subcommand")
}

// campaignDelete permanently removes a campaign and everything under it. The DB
// cascade (ON DELETE CASCADE on campaign_id) handles sessions, notes,
// embeddings, participants, characters, world entities, reminders, and the
// active-campaign pointer. Raw session audio in object storage is NOT part of
// that cascade, so we purge each session's chunk prefix from S3 first. Requires
// the caller to retype the campaign name in `confirm` as a guard against
// accidental, irreversible deletion.
func (g *Gateway) campaignDelete(ctx context.Context, ic *ictx, guildID string) error {
	name := ic.optString("name")
	confirm := ic.optString("confirm")
	c, err := g.findCampaignByName(ctx, guildID, name)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	if !strings.EqualFold(strings.TrimSpace(confirm), c.Name) {
		return ic.reply(fmt.Sprintf(
			"⚠️ This permanently deletes **%s** and ALL its sessions, transcripts, notes, characters, world entries, and recorded audio — this can't be undone.\n"+
				"Re-run with `confirm` set to the exact campaign name (`%s`) to proceed.", c.Name, c.Name), true)
	}

	// Purging audio from S3 can take a while — every session's chunks — so ack
	// first (ephemeral) and work under the purge budget, not interactionTimeout:
	// stopping partway leaves orphaned objects behind.
	ctx, cancel, err := ic.ackLong(ctx, true, deferredPurgeTimeout)
	if err != nil {
		return err
	}
	defer cancel()

	// 1) Purge raw audio chunks from object storage (not covered by DB cascade).
	prefixes, perr := g.store.ListSessionChunkPrefixes(ctx, c.ID)
	if perr != nil {
		return ic.followup("I couldn't read the session list to clean up audio. Nothing was deleted; please try again.")
	}
	audioDeleted := 0
	for _, prefix := range prefixes {
		if g.storage == nil || prefix == "" {
			continue
		}
		n, derr := g.storage.DeletePrefix(ctx, prefix)
		audioDeleted += n
		if derr != nil {
			// Don't leave the campaign half-deleted: stop before the DB delete so
			// the operator can retry rather than orphan audio silently.
			logging.FromContext(ctx, g.log).Error("campaign delete: purge audio", "campaign", c.ID, "prefix", prefix, "err", derr)
			return ic.followup("I couldn't fully delete the recorded audio, so I stopped before removing the campaign. Please try again.")
		}
	}

	// 2) Best-effort purge of reference portraits under portraits/<campaignID>/.
	// Portrait cleanup is logged on error rather than blocking campaign deletion
	// so a transient S3 issue on optional art does not trap a confirmed delete.
	portraitsDeleted := 0
	if g.storage != nil {
		portraitPrefix := fmt.Sprintf("portraits/%s/", c.ID)
		n, derr := g.storage.DeletePrefix(ctx, portraitPrefix)
		portraitsDeleted = n
		if derr != nil {
			logging.FromContext(ctx, g.log).Warn("campaign delete: purge portraits",
				"campaign", c.ID, "prefix", portraitPrefix, "err", derr)
		}
	}

	// 3) Delete the campaign row; the DB cascade removes all dependent data.
	if err := g.store.DeleteCampaign(ctx, c.ID); err != nil {
		return ic.followup("I purged the audio but couldn't delete the campaign record. Please try again.")
	}
	logging.FromContext(ctx, g.log).Info("campaign deleted",
		"campaign", c.ID, "name", c.Name, "guild", guildID,
		"audio_objects_deleted", audioDeleted, "portrait_objects_deleted", portraitsDeleted, "user", ic.userID())
	return ic.followup(fmt.Sprintf("🗑️ Deleted **%s** and all its data (%d audio file(s) purged).", c.Name, audioDeleted))
}

// findCampaignByName does a case-insensitive lookup within a guild.
func (g *Gateway) findCampaignByName(ctx context.Context, guildID, name string) (*db.Campaign, error) {
	camps, err := g.store.ListCampaigns(ctx, guildID, true)
	if err != nil {
		return nil, err
	}
	for i := range camps {
		if strings.EqualFold(camps[i].Name, name) {
			return &camps[i], nil
		}
	}
	return nil, fmt.Errorf("campaign %q not found", name)
}

func (g *Gateway) handleCharacter(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	userID := ic.userID()

	switch ic.subcommand() {
	case "add":
		// Open a structured form (modal). Prefill it with the user's existing
		// character so /character add doubles as an edit. The modal's submit
		// (handleCharacterAddModalSubmit) persists the result.
		existing, _ := g.userCharacter(ctx, camp.ID, userID)
		return ic.modal(characterAddModal(existing))

	case "edit":
		// Explicit edit: open the pre-filled form for the user's character. If
		// they have none yet, guide them to add first.
		existing, cerr := g.userCharacter(ctx, camp.ID, userID)
		if cerr != nil || existing == nil {
			return ic.reply("You don't have a character in this campaign yet — add one with `/character add`.", true)
		}
		return ic.modal(characterAddModal(existing))

	case "list":
		pcs, err := g.store.ListPCs(ctx, camp.ID)
		if err != nil {
			return err
		}
		if len(pcs) == 0 {
			return ic.reply("No characters yet. Add one with `/character add`.", true)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "**Characters in %s:**\n", camp.Name)
		for _, pc := range pcs {
			fmt.Fprintf(&b, "%s\n", listLine(fmt.Sprintf("• **%s** — Lv %d %s %s (<@%s>)",
				pc.Name, pc.Level, pc.Race, pc.Class, pc.DiscordUserID)))
		}
		b.WriteString("\n_Pick a character below or run `/character show` to inspect a full sheet._")
		return ic.replyLongComponents(b.String(), buildCharacterListSelectComponents(pcs), true)

	case "show":
		return g.handleCharacterShow(ctx, ic, camp)

	case "active":
		query := strings.TrimSpace(ic.optString("character"))
		actors, err := g.store.ListVTTActorsWithLinks(ctx, camp.ID)
		if err != nil {
			return err
		}
		target, errMsg := resolveOwnedVTTActor(actors, userID, query)
		if target == nil {
			return ic.reply(errMsg, true)
		}
		var pcID *uuid.UUID
		if target.Link != nil {
			pcID = target.Link.PlayerCharacterID
		}
		if _, err := g.store.UpsertVTTActorLink(ctx, vtt.ActorLink{
			CampaignID:        camp.ID,
			ExternalActorID:   target.Snapshot.ExternalActorID,
			DiscordUserID:     userID,
			PlayerCharacterID: pcID,
			IsPrimary:         true,
		}); err != nil {
			return err
		}
		return ic.reply(fmt.Sprintf("✅ Active character set to **%s**.", target.Snapshot.Name), true)

	case "delete":
		name := ic.optString("name")
		pc, err := g.store.GetPCByName(ctx, camp.ID, name)
		if errors.Is(err, db.ErrNotFound) {
			return ic.reply(fmt.Sprintf("No character named %q.", name), true)
		}
		if err != nil {
			return err
		}
		if err := g.store.DeletePC(ctx, pc.ID); err != nil {
			return err
		}
		// Drop it from /ask retrieval too (best-effort).
		_ = g.store.DeleteCanonEmbedding(ctx, db.CanonSourceCharacter, pc.ID)
		return ic.reply(fmt.Sprintf("🗑️ Deleted **%s**.", pc.Name), false)
	}
	return fmt.Errorf("unknown character subcommand")
}

// ownedVTTActors filters a campaign's synced VTT actors to those owned by
// userID, matching GetCharacterSnapshotByUser precedence: an explicit
// vtt_actor_links row governs ownership when present, otherwise the snapshot's
// discord_user_id applies. Players can never claim another user's actor.
func ownedVTTActors(actors []vtt.ActorWithLink, userID string) []vtt.ActorWithLink {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil
	}
	var owned []vtt.ActorWithLink
	for _, a := range actors {
		if a.Link != nil {
			if a.Link.DiscordUserID == uid {
				owned = append(owned, a)
			}
			continue
		}
		if a.Snapshot.DiscordUserID == uid {
			owned = append(owned, a)
		}
	}
	return owned
}

// characterActiveAutocompleteCandidates builds autocomplete choices for
// /character active listing only the caller's linked VTT actors.
func characterActiveAutocompleteCandidates(actors []vtt.ActorWithLink, userID string) []autocompleteCandidate {
	owned := ownedVTTActors(actors, userID)
	candidates := make([]autocompleteCandidate, 0, len(owned))
	for _, a := range owned {
		label := a.Snapshot.Name
		if a.Link != nil && a.Link.IsPrimary {
			label += " (active)"
		}
		candidates = append(candidates, autocompleteCandidate{
			Name:  label,
			Value: a.Snapshot.ExternalActorID,
		})
	}
	return candidates
}

// resolveOwnedVTTActor resolves a /character active selection strictly within
// the caller's own linked VTT actors (matching by external actor ID first, then
// case-insensitive name). Returns a user-facing error message when the caller
// has no owned actors, the query is ambiguous, or the target belongs to someone
// else.
func resolveOwnedVTTActor(actors []vtt.ActorWithLink, userID, query string) (*vtt.ActorWithLink, string) {
	owned := ownedVTTActors(actors, userID)
	if len(owned) == 0 {
		return nil, "You don't have any linked VTT characters in this campaign yet. Ask your DM to link one via `/vtt-bridge link`."
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, "Pick one of your linked VTT characters from the autocomplete list."
	}
	for i := range owned {
		if owned[i].Snapshot.ExternalActorID == q {
			return &owned[i], ""
		}
	}
	var matches []*vtt.ActorWithLink
	for i := range owned {
		if strings.EqualFold(owned[i].Snapshot.Name, q) {
			matches = append(matches, &owned[i])
		}
	}
	if len(matches) == 1 {
		return matches[0], ""
	}
	if len(matches) > 1 {
		return nil, fmt.Sprintf("Multiple linked characters match %q — pick the specific one from the autocomplete list.", q)
	}
	return nil, fmt.Sprintf("No linked VTT character matching %q was found for your account. Pick one of your own characters from the autocomplete list.", q)
}

func (g *Gateway) handleWorld(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	switch ic.subcommand() {
	case "add":
		// Open the kind-specific structured form (modal). The submit handler
		// (handleWorldEntityModalSubmit) persists the entity + metadata.
		kind := db.WorldEntityKind(ic.optString("kind"))
		if !db.ValidWorldKind(kind) {
			return ic.reply("Pick a valid kind (NPC, Location, Faction, Quest, or Story hook).", true)
		}
		return ic.modal(worldAddModal(kind))

	case "edit":
		// Open a PRE-FILLED form for an existing entry; submit REPLACES its
		// fields (deliberate correction, distinct from add's append).
		kind := db.WorldEntityKind(ic.optString("kind"))
		if !db.ValidWorldKind(kind) {
			return ic.reply("Pick a valid kind (NPC, Location, Faction, Quest, or Story hook).", true)
		}
		name := ic.optString("name")
		entity, gerr := g.store.GetWorldEntityByName(ctx, camp.ID, kind, name)
		if errors.Is(gerr, db.ErrNotFound) {
			return ic.reply(fmt.Sprintf("No %s named %q. Add it with `/world add` first.", entityKindLabel(kind), name), true)
		}
		if gerr != nil {
			return gerr
		}
		return ic.modal(worldEntityModal(kind, entity, true))

	case "list":
		kind := db.WorldEntityKind(ic.optString("kind"))
		entries, err := g.store.ListWorldEntities(ctx, camp.ID, kind)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return ic.reply("No world entries yet. Add one with `/world add`.", true)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "**World of %s** — %d entr%s:\n", camp.Name, len(entries), plural(len(entries), "y", "ies"))
		for _, e := range entries {
			line := fmt.Sprintf("• *[%s]* **%s**", e.Kind, e.Name)
			if e.Description != "" {
				line += " — " + e.Description
			}
			if summary := worldMetaSummary(e); summary != "" {
				line += " *(" + summary + ")*"
			}
			// A listing is an INDEX, so each entry gets a bounded one-liner. Entity
			// descriptions grow every time a /review-session proposal is approved
			// (approval appends), so without this cap one long-lived NPC can crowd
			// out every other entry — or push the whole message past Discord's limit.
			b.WriteString(listLine(line) + "\n")
		}
		b.WriteString("\n_Pick an entry below or run `/world show name:<name>` to read one in full._")
		return ic.replyLongComponents(b.String(), buildWorldListSelectComponents(entries), true)

	case "show":
		return g.handleWorldShow(ctx, ic, camp)

	case "delete":
		kind := db.WorldEntityKind(ic.optString("kind"))
		if !db.ValidWorldKind(kind) {
			return ic.reply("Pick a valid kind (NPC, Location, Faction, Quest, or Story hook).", true)
		}
		name := ic.optString("name")
		entity, gerr := g.store.GetWorldEntityByName(ctx, camp.ID, kind, name)
		if errors.Is(gerr, db.ErrNotFound) {
			return ic.reply(fmt.Sprintf("No %s named %q.", entityKindLabel(kind), name), true)
		}
		if gerr != nil {
			return gerr
		}
		if err := g.store.DeleteWorldEntity(ctx, entity.ID); err != nil {
			return err
		}
		// Drop it from /ask retrieval too (best-effort).
		_ = g.store.DeleteCanonEmbedding(ctx, db.CanonSourceEntity, entity.ID)
		logging.FromContext(ctx, g.log).Info("world entity deleted",
			"campaign", camp.ID, "kind", kind, "name", entity.Name, "user", ic.userID())
		return ic.reply(fmt.Sprintf("🗑️ Deleted %s **%s**.", entityKindLabel(kind), entity.Name), false)

	case "tick":
		return g.handleWorldTick(ctx, ic, guildID, camp)
	}
	return fmt.Errorf("unknown world subcommand")
}

// handleWorldTick manually triggers one off-screen simulation tick for either a
// specific front key or all active non-completed fronts in the active campaign.
// Requires Manage Server / Administrator permission, syncs any pack-declared
// fronts, atomically allocates tick epochs, and enqueues JobWorldTick jobs to
// Redis so the gateway never blocks on slow LLM summarization.
func (g *Gateway) handleWorldTick(ctx context.Context, ic *ictx, guildID string, camp *db.Campaign) error {
	if ic.guildID() == "" {
		return ic.reply("`/world tick` can only be used in a server.", true)
	}
	if !ic.canManageGuild() {
		return ic.reply("You need **Manage Server** permission to run `/world tick`.", true)
	}
	if g.queue == nil {
		return ic.reply("The background job queue is not configured on this gateway.", true)
	}

	// Defer before DB sync, epoch allocation, and Redis enqueues so we never
	// risk missing Discord's 3-second initial response window.
	if err := ic.ack(true); err != nil {
		return err
	}

	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		logging.FromContext(ctx, g.log).Error("world tick: parse campaign pack", "campaign", camp.ID, "err", err)
		return ic.followup("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.")
	}

	if _, err := g.store.SyncPackFronts(ctx, camp.ID, pack, time.Now().UTC()); err != nil {
		logging.FromContext(ctx, g.log).Error("world tick: sync pack fronts", "campaign", camp.ID, "err", err)
		return ic.followup("I couldn't sync fronts from the campaign pack. Please try again.")
	}

	frontKey := strings.TrimSpace(ic.optString("front"))
	allocated, err := g.store.AllocateManualWorldTick(ctx, camp.ID, frontKey)
	if err != nil {
		logging.FromContext(ctx, g.log).Error("world tick: allocate tick epochs", "campaign", camp.ID, "front", frontKey, "err", err)
		return ic.followup("I couldn't schedule the front tick. Please try again.")
	}
	if len(allocated) == 0 {
		if frontKey != "" {
			return ic.followup(fmt.Sprintf("No active (non-completed) front found with key `%s`.", frontKey))
		}
		return ic.followup("No active (non-completed) fronts to tick. Define fronts in your campaign pack and import via `/campaign-config import`.")
	}

	queued := 0
	var names []string
	for _, f := range allocated {
		payload := queue.WorldTickPayload{
			CampaignID: camp.ID.String(),
			GuildID:    guildID,
			ChannelID:  ic.channelID(),
			FrontID:    f.ID.String(),
			TickEpoch:  f.LastTickEpoch,
		}
		if err := g.queue.Enqueue(ctx, queue.JobWorldTick, payload); err != nil {
			logging.FromContext(ctx, g.log).Error("world tick: enqueue job",
				"campaign", camp.ID, "front_id", f.ID, "tick_epoch", f.LastTickEpoch, "err", err)
			continue
		}
		queued++
		names = append(names, fmt.Sprintf("`%s` (epoch %d)", f.Key, f.LastTickEpoch))
	}
	if queued == 0 {
		return ic.followup("I couldn't enqueue any world tick jobs. Please try again.")
	}

	logging.FromContext(ctx, g.log).Info("world tick queued",
		"campaign", camp.ID, "guild", guildID, "count", queued, "user", ic.userID())
	return ic.followup(fmt.Sprintf("🌍 Queued **%d** world front tick%s: %s. Results will post shortly.",
		queued, plural(queued, "", "s"), strings.Join(names, ", ")))
}

// worldMetaSummary renders a short "key: value" summary of an entity's
// structured metadata for the /world list view (e.g. a quest's status). It's
// intentionally compact — the full detail lives in the entity record.
func worldMetaSummary(e db.WorldEntity) string {
	if len(e.Metadata) == 0 {
		return ""
	}
	// Show the most useful field per kind first, then any status.
	order := map[db.WorldEntityKind][]string{
		db.KindNPC:      {"role", "status"},
		db.KindLocation: {"region"},
		db.KindFaction:  {"status", "goals"},
		db.KindQuest:    {"status", "objective"},
		db.KindHook:     {"status", "related"},
	}
	var parts []string
	for _, k := range order[e.Kind] {
		if v, ok := e.Metadata[k].(string); ok && strings.TrimSpace(v) != "" {
			parts = append(parts, k+": "+v)
		}
	}
	return strings.Join(parts, "; ")
}
