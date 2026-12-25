package gateway

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/broadcast"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/catalog"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
	"github.com/stephencshelton/discord-dnd-bot/internal/fronts"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// handleRemind manages the per-campaign weekly reminder.
func (g *Gateway) handleRemind(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("Use `/remind` inside a server.", true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	switch ic.subcommand() {
	case "set":
		weekday := time.Weekday(ic.optInt("weekday"))
		clock := ic.optString("time")
		next, err := nextWeekly(time.Now().UTC(), weekday, clock)
		if err != nil {
			return ic.reply("Invalid time — use 24h UTC like `18:30`.", true)
		}
		// Store the canonical zero-padded HH:MM so the scheduler parses it back
		// identically regardless of how the user typed it (e.g. "9:30").
		clock = next.Format("15:04")
		if _, err := g.store.CreateReminder(ctx, db.Reminder{
			CampaignID: camp.ID,
			GuildID:    guildID,
			ChannelID:  ic.channelID(),
			Schedule:   fmt.Sprintf("weekly:%d:%s", int(weekday), clock),
			NextRun:    next,
		}); err != nil {
			return err
		}
		return ic.reply(fmt.Sprintf("⏰ Reminder set for every **%s at %s UTC**. Next: <t:%d:F>", weekday, clock, next.Unix()), false)

	case "clear":
		if err := g.store.DeleteReminder(ctx, camp.ID); err != nil {
			return err
		}
		return ic.reply("Reminder cleared.", false)

	case "show":
		r, err := g.store.GetReminder(ctx, camp.ID)
		if err != nil {
			return ic.reply("No reminder set. Use `/remind set`.", true)
		}
		return ic.reply(fmt.Sprintf("⏰ Next reminder: <t:%d:F> (schedule `%s`)", r.NextRun.Unix(), r.Schedule), true)
	}
	return fmt.Errorf("unknown remind subcommand")
}

// nextWeekly computes the next occurrence of weekday at HH:MM (UTC) after `from`.
func nextWeekly(from time.Time, weekday time.Weekday, clock string) (time.Time, error) {
	t, err := time.Parse("15:04", clock)
	if err != nil {
		return time.Time{}, err
	}
	daysAhead := (int(weekday) - int(from.Weekday()) + 7) % 7
	candidate := time.Date(from.Year(), from.Month(), from.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC).
		AddDate(0, 0, daysAhead)
	if !candidate.After(from) {
		candidate = candidate.AddDate(0, 0, 7)
	}
	return candidate, nil
}

// handleNotesChannel sets the channel where session notes are posted (admin).
// When a campaign is resolved for the invoking channel (bound or active), it
// sets that campaign's per-campaign notes_channel_id (and populates the guild
// default if unset). If no campaign exists yet, it sets the guild default.
func (g *Gateway) handleNotesChannel(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("Use this inside a server.", true)
	}
	guild, err := g.store.EnsureGuild(ctx, guildID)
	if err != nil {
		return err
	}
	channelID := ic.optChannel("channel")
	camp, cerr := g.resolveCampaignForChannel(ctx, guildID, ic.channelID(), ic.parentChannelID())
	if cerr != nil && !errors.Is(cerr, db.ErrNotFound) {
		return cerr
	}
	if camp != nil {
		if err := g.store.SetCampaignNotesChannel(ctx, guildID, camp.ID, channelID); err != nil {
			return err
		}
		if guild != nil && guild.NotesChannelID == "" {
			// Populate the guild fallback if none is set yet so campaigns without
			// an explicit notes_channel_id still have a sensible default.
			if err := g.store.SetNotesChannel(ctx, guildID, channelID); err != nil {
				return err
			}
		}
		return ic.reply(fmt.Sprintf("📌 Session notes for **%s** will be posted in <#%s>.", camp.Name, channelID), false)
	}
	if err := g.store.SetNotesChannel(ctx, guildID, channelID); err != nil {
		return err
	}
	return ic.reply(fmt.Sprintf("📌 Session notes will be posted in <#%s>.", channelID), false)
}

// handleFeedback stores user feedback.
func (g *Gateway) handleFeedback(ctx context.Context, ic *ictx) error {
	msg := ic.optString("message")
	if strings.TrimSpace(msg) == "" {
		return ic.reply("Please include a message.", true)
	}
	if err := g.store.AddFeedback(ctx, ic.guildID(), ic.userID(), msg); err != nil {
		return err
	}
	// Best-effort real-time notification to the maintainer's DM. Storage above is
	// the source of truth, so a delivery failure here must not fail the command.
	g.notifyFeedback(ctx, ic.guildID(), ic.userID(), ic.displayName(), msg)
	return ic.reply("🙏 Thank you! Your feedback was recorded.", true)
}

// notifyFeedback DMs the configured maintainer with a feedback submission. It
// logs and swallows any error: feedback is already persisted, so the user's
// command should still succeed even if the DM can't be delivered.
func (g *Gateway) notifyFeedback(ctx context.Context, guildID, userID, displayName, msg string) {
	targetID := g.cfg.Discord.FeedbackDMUserID
	if strings.TrimSpace(targetID) == "" {
		return
	}
	uid, err := snowflake.Parse(targetID)
	if err != nil {
		g.log.Error("parse feedback DM user id", "user", targetID, "err", err)
		return
	}
	dm, err := g.client.Rest.CreateDMChannel(uid)
	if err != nil {
		g.log.Error("open feedback DM channel", "err", err)
		return
	}
	from := displayName
	if from == "" {
		from = userID
	}
	guild := guildID
	if guild == "" {
		guild = "DM"
	}
	content := fmt.Sprintf("📝 **New feedback** from **%s** (`%s`) in guild `%s`:\n> %s",
		from, userID, guild, msg)
	if _, err := g.client.Rest.CreateMessage(dm.ID(), discord.MessageCreate{Content: content}); err != nil {
		g.log.Error("send feedback DM", "err", err)
	}
}

// handleDMServer lets a user who shares multiple servers with the bot choose
// which server's campaign their DM chat/recaps use, and switch between them.
// With no argument it reports the current selection and lists the options.
func (g *Gateway) handleDMServer(ctx context.Context, ic *ictx) error {
	userID := ic.userID()
	if userID == "" {
		return ic.reply("Couldn't identify you.", true)
	}

	shared := g.sharedGuildIDs(userID)
	if len(shared) == 0 {
		return ic.reply("You're not in any server I'm configured for, so there's nothing to select.", true)
	}

	selected := ic.optString("server")

	// No argument: show current selection + available servers.
	if selected == "" {
		current, _ := g.store.GetDMGuildID(ctx, userID)
		var b strings.Builder
		if current != "" && g.isMemberOfAllowlisted(current, userID) {
			fmt.Fprintf(&b, "Your DMs currently use **%s**.\n\n", g.guildName(current))
		} else if len(shared) == 1 {
			fmt.Fprintf(&b, "Your DMs use **%s** (the only server we share).\n\n", g.guildName(shared[0]))
		} else {
			b.WriteString("You haven't picked a server for DMs yet.\n\n")
		}
		b.WriteString("Available servers:\n")
		for _, gid := range shared {
			fmt.Fprintf(&b, "• %s\n", g.guildName(gid))
		}
		b.WriteString("\nRun `/dm-server server:<name>` to choose or switch.")
		return ic.replyLong(b.String(), true)
	}

	// Setting a selection: validate it's a server the user actually shares.
	if !g.isMemberOfAllowlisted(selected, userID) {
		return ic.reply("That isn't a server we share (or I'm not configured for it). Pick one from the suggestions.", true)
	}
	if err := g.store.SetDMGuildID(ctx, userID, selected); err != nil {
		return err
	}
	return ic.reply(fmt.Sprintf("✅ Your DMs will now use **%s**. Run `/dm-server` again anytime to switch.", g.guildName(selected)), true)
}

// isMemberOfAllowlisted reports whether guildID is allowlisted AND the user is a
// member of it.
func (g *Gateway) isMemberOfAllowlisted(guildID, userID string) bool {
	if _, ok := g.allowedGuilds[guildID]; !ok {
		return false
	}
	return g.isGuildMember != nil && g.isGuildMember(guildID, userID)
}

// guildName resolves a guild's display name from the cache, falling back to the
// ID when it isn't cached.
func (g *Gateway) guildName(guildID string) string {
	if gid, err := snowflake.Parse(guildID); err == nil {
		if gd, ok := g.client.Caches.Guild(gid); ok && gd.Name != "" {
			return gd.Name
		}
	}
	return guildID
}

const (
	// Discord autocomplete protocol hard caps (fixed by Discord's API, not
	// operational tuning knobs): at most 25 choices, each name and string value
	// <= 100 runes, and the interaction must respond within 3 seconds.
	maxAutocompleteChoices    = 25
	maxAutocompleteNameRunes  = 100
	maxAutocompleteValueRunes = 100
	autocompleteTimeout       = 3 * time.Second

	// autocompleteSessionStatusLimit bounds per-status session fetches when
	// merging recent sessions for /session requeue autocomplete.
	autocompleteSessionStatusLimit = 10
)

// autocompleteCandidate is a pre-filter suggestion pair before Discord's
// 25-choice and 100-rune limits are enforced.
type autocompleteCandidate struct {
	Name  string
	Value string
}

// filterAutocompleteChoices filters candidates against partial (case-insensitive,
// matching Name or Value), placing prefix matches ahead of substring matches,
// truncating names and values to Discord's 100-rune hard cap, and capping the
// result at 25 choices.
func filterAutocompleteChoices(candidates []autocompleteCandidate, partial string) []discord.AutocompleteChoice {
	query := strings.ToLower(strings.TrimSpace(partial))
	var prefixMatches, subMatches []autocompleteCandidate
	for _, c := range candidates {
		name := strings.TrimSpace(c.Name)
		val := strings.TrimSpace(c.Value)
		if name == "" || val == "" {
			continue
		}
		if query == "" {
			prefixMatches = append(prefixMatches, autocompleteCandidate{Name: name, Value: val})
			continue
		}
		ln := strings.ToLower(name)
		lv := strings.ToLower(val)
		if strings.HasPrefix(ln, query) || strings.HasPrefix(lv, query) {
			prefixMatches = append(prefixMatches, autocompleteCandidate{Name: name, Value: val})
		} else if strings.Contains(ln, query) || strings.Contains(lv, query) {
			subMatches = append(subMatches, autocompleteCandidate{Name: name, Value: val})
		}
	}

	ordered := append(prefixMatches, subMatches...)
	limit := min(len(ordered), maxAutocompleteChoices)
	choices := make([]discord.AutocompleteChoice, 0, limit)
	for _, c := range ordered[:limit] {
		name := strings.TrimSpace(discordfmt.Truncate(c.Name, maxAutocompleteNameRunes))
		val := strings.TrimSpace(truncateRunesUTF8(c.Value, maxAutocompleteValueRunes))
		if name == "" || val == "" {
			continue
		}
		choices = append(choices, discord.AutocompleteChoiceString{Name: name, Value: val})
	}
	return choices
}

// onAutocomplete provides suggestions for slash-command options that declare
// Autocomplete: true. disgo invokes this for every autocomplete interaction.
//
// Runs on its own goroutine so it never blocks disgo's synchronous, mutex-held
// event dispatch (which would stall other gateway events, including voice).
func (g *Gateway) onAutocomplete(e *events.AutocompleteInteractionCreate) {
	go g.handleAutocomplete(e)
}

func (g *Gateway) handleAutocomplete(e *events.AutocompleteInteractionCreate) {
	defer func() {
		if r := recover(); r != nil {
			metrics.PanicsRecovered.WithLabelValues("autocomplete").Inc()
			g.log.Error("autocomplete handler panicked; recovered",
				"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), autocompleteTimeout)
	defer cancel()
	data := e.Data
	focused := data.Focused()
	partial := focused.String()

	guildID := ""
	if gid := e.GuildID(); gid != nil {
		guildID = gid.String()
	}
	channelID := ""
	parentChannelID := ""
	if guildID != "" {
		channelID = e.Channel().ID().String()
		parentChannelID = threadParentChannelID(e.Channel().MessageChannel)
	}
	userID := e.User().ID.String()
	canManage := false
	if m := e.Member(); m != nil {
		canManage = m.Permissions.Has(discord.PermissionManageGuild) ||
			m.Permissions.Has(discord.PermissionAdministrator)
	}

	var candidates []autocompleteCandidate

	switch data.CommandName {
	case "campaign":
		gid, _ := g.resolveGuild(ctx, guildID, userID) // "" -> no suggestions
		camps, _ := g.store.ListCampaigns(ctx, gid, true)
		for _, c := range camps {
			candidates = append(candidates, autocompleteCandidate{Name: c.Name, Value: c.Name})
		}

	case "character":
		if camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID); camp != nil {
			sub := ""
			if data.SubCommandName != nil {
				sub = *data.SubCommandName
			}
			if sub == "active" && focused.Name == "character" {
				if actors, err := g.store.ListVTTActorsWithLinks(ctx, camp.ID); err == nil {
					candidates = characterActiveAutocompleteCandidates(actors, userID)
				}
			} else {
				// Character names, for /character delete and /character show.
				pcs, _ := g.store.ListPCs(ctx, camp.ID)
				for _, pc := range pcs {
					candidates = append(candidates, autocompleteCandidate{Name: pc.Name, Value: pc.Name})
				}
			}
		}

	case "help":
		for _, name := range helpCommandNames() {
			candidates = append(candidates, autocompleteCandidate{Name: name, Value: name})
		}

	case "dm-server":
		// Suggest servers the invoking user shares with the bot. The choice
		// value is the guild ID; the label is the guild's name.
		for _, gid := range g.sharedGuildIDs(userID) {
			candidates = append(candidates, autocompleteCandidate{Name: g.guildName(gid), Value: gid})
		}

	case "review-session":
		switch focused.Name {
		case "kind":
			candidates = proposalKindAutocompleteCandidates(g.proposalRegistry())
		default:
			g.reviewSessionAutocomplete(ctx, guildID, channelID, parentChannelID, userID, func(name, value string) bool {
				candidates = append(candidates, autocompleteCandidate{Name: name, Value: value})
				return true
			})
		}

	case "world":
		// Suggest existing entry names (used by /world edit, /world delete and
		// /world show). kind is REQUIRED by edit/delete but OPTIONAL for show, and an
		// empty kind matches no rows — so fall back to every kind rather than
		// returning an empty list, and label those suggestions with their kind so a
		// name reused across kinds is still distinguishable.
		if camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID); camp != nil {
			kind := db.WorldEntityKind(data.String("kind"))
			var entries []db.WorldEntity
			labelKind := false
			if db.ValidWorldKind(kind) {
				entries, _ = g.store.ListWorldEntities(ctx, camp.ID, kind)
			} else {
				entries, _ = g.store.ListAllWorldEntities(ctx, camp.ID)
				labelKind = true
			}
			for _, ent := range entries {
				label := ent.Name
				if labelKind {
					label = fmt.Sprintf("%s — %s", ent.Name, entityKindLabel(ent.Kind))
				}
				// The VALUE stays the bare name: it's what the handlers look up.
				candidates = append(candidates, autocompleteCandidate{Name: label, Value: ent.Name})
			}
		}

	case "clock":
		if camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID); camp != nil {
			if clocks, err := g.store.ListClocks(ctx, camp.ID, canManage); err == nil {
				candidates = clockAutocompleteCandidates(clocks)
			}
		}

	case "meter":
		if camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID); camp != nil {
			switch focused.Name {
			case "character":
				if pcs, err := g.store.ListPCs(ctx, camp.ID); err == nil {
					for _, pc := range pcs {
						candidates = append(candidates, autocompleteCandidate{Name: pc.Name, Value: pc.Name})
					}
				}
			case "key":
				var charID *uuid.UUID
				if charName := strings.TrimSpace(data.String("character")); charName != "" {
					if pc, err := g.store.GetPCByName(ctx, camp.ID, charName); err == nil && pc != nil {
						id := pc.ID
						charID = &id
					}
				}
				if items, err := g.store.ListCharacterTrackers(ctx, camp.ID, charID); err == nil {
					candidates = meterKeyAutocompleteCandidates(items)
				}
			}
		}

	case "shop":
		if camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID); camp != nil {
			if pack, err := campaignpack.Parse(camp.Config); err == nil {
				sub := ""
				if data.SubCommandName != nil {
					sub = *data.SubCommandName
				}
				if sub == "sell" && focused.Name == "item" {
					proj, _ := g.store.GetProjectedCharacterSnapshotByUser(ctx, camp.ID, userID)
					candidates = shopSellAutocompleteCandidates(pack, proj)
				} else if sub == "use" && focused.Name == "item" {
					proj, _ := g.store.GetProjectedCharacterSnapshotByUser(ctx, camp.ID, userID)
					candidates = shopUseAutocompleteCandidates(pack, proj)
				} else {
					candidates = shopAutocompleteCandidates(pack, focused.Name, data.String("tab"))
				}
			}
		}

	case "event":
		if camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID); camp != nil {
			switch focused.Name {
			case "type":
				if pack, err := campaignpack.Parse(camp.Config); err == nil {
					candidates = eventTypeAutocompleteCandidates(pack, canManage)
				}
			case "event_id":
				if evs, err := g.store.ListAsyncEvents(ctx, camp.ID, userID, maxAutocompleteChoices); err == nil {
					candidates = activeEventAutocompleteCandidates(evs)
				}
			}
		}

	case "drop":
		if focused.Name == "persona" {
			if pack := g.autocompleteActivePack(ctx, guildID, channelID, parentChannelID, userID); pack != nil {
				candidates = personaAutocompleteCandidates(pack)
			}
		}

	case "copilot":
		if focused.Name == "persona" {
			if pack := g.autocompleteActivePack(ctx, guildID, channelID, parentChannelID, userID); pack != nil {
				candidates = personaAutocompleteCandidates(pack)
			}
		}

	case "session":
		if focused.Name == "session_id" {
			if camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID); camp != nil {
				var recent []db.Session
				for _, status := range []string{"failed", "processing", "complete"} {
					if ss, err := g.store.ListSessionsByStatusForCampaign(ctx, camp.ID, status, autocompleteSessionStatusLimit); err == nil {
						recent = append(recent, ss...)
					}
				}
				candidates = sessionAutocompleteCandidates(recent)
			}
		}

	case "campaign-config":
		if pack := g.autocompleteActivePack(ctx, guildID, channelID, parentChannelID, userID); pack != nil {
			sub := ""
			if data.SubCommandName != nil {
				sub = *data.SubCommandName
			}
			candidates = campaignConfigAutocompleteCandidates(pack, g.proposalRegistry(), sub, focused.Name)
		}

	case "portrait":
		if focused.Name == "subject" {
			if camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID); camp != nil {
				kind := strings.TrimSpace(data.String("kind"))
				var pcs []db.PlayerCharacter
				var pack *campaignpack.Pack
				var entities []db.WorldEntity
				switch kind {
				case db.PortraitKindCharacter:
					pcs, _ = g.store.ListPCs(ctx, camp.ID)
				case db.PortraitKindPersona:
					pack, _ = campaignpack.Parse(camp.Config)
				case db.PortraitKindWorldEntity:
					entities, _ = g.store.ListAllWorldEntities(ctx, camp.ID)
				}
				candidates = portraitSubjectAutocompleteCandidates(kind, pcs, pack, entities, userID, canManage)
			}
		}
	}

	choices := filterAutocompleteChoices(candidates, partial)
	if err := e.AutocompleteResult(choices); err != nil {
		g.log.Debug("autocomplete result failed", "err", err, "command", data.CommandName)
	}
}

func (g *Gateway) autocompleteActiveCampaign(ctx context.Context, guildID, channelID, parentChannelID, userID string) *db.Campaign {
	gid, ok := g.resolveGuild(ctx, guildID, userID)
	if !ok {
		return nil
	}
	camp, err := g.resolveCampaignForChannel(ctx, gid, channelID, parentChannelID)
	if err != nil {
		return nil
	}
	return camp
}

func (g *Gateway) autocompleteActivePack(ctx context.Context, guildID, channelID, parentChannelID, userID string) *campaignpack.Pack {
	camp := g.autocompleteActiveCampaign(ctx, guildID, channelID, parentChannelID, userID)
	if camp == nil {
		return nil
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return nil
	}
	return pack
}

func clockAutocompleteCandidates(clocks []trackers.Clock) []autocompleteCandidate {
	out := make([]autocompleteCandidate, 0, len(clocks))
	for _, c := range clocks {
		name := c.Key
		if c.Label != "" && c.Label != c.Key {
			name = fmt.Sprintf("%s (%s)", c.Label, c.Key)
		}
		out = append(out, autocompleteCandidate{Name: name, Value: c.Key})
	}
	return out
}

func meterKeyAutocompleteCandidates(items []trackers.CharacterTracker) []autocompleteCandidate {
	byKey := make(map[string]string, len(items))
	for _, it := range items {
		if _, seen := byKey[it.Key]; !seen {
			byKey[it.Key] = it.Label
		}
	}
	keys := sortedMapKeys(byKey)
	out := make([]autocompleteCandidate, 0, len(keys))
	for _, k := range keys {
		label := byKey[k]
		name := k
		if label != "" && label != k {
			name = fmt.Sprintf("%s (%s)", label, k)
		}
		out = append(out, autocompleteCandidate{Name: name, Value: k})
	}
	return out
}

func shopAutocompleteCandidates(pack *campaignpack.Pack, focusedName, tab string) []autocompleteCandidate {
	if pack == nil || pack.Catalog == nil {
		return nil
	}
	switch focusedName {
	case "item":
		keys := sortedMapKeys(pack.Catalog.Items)
		out := make([]autocompleteCandidate, 0, len(keys))
		for _, k := range keys {
			spec := pack.Catalog.Items[k]
			name := k
			if spec.Name != "" && spec.Name != k {
				name = fmt.Sprintf("%s (%s)", spec.Name, k)
			}
			out = append(out, autocompleteCandidate{Name: name, Value: k})
		}
		return out
	case "recipe":
		keys := sortedMapKeys(pack.Catalog.Recipes)
		out := make([]autocompleteCandidate, 0, len(keys))
		for _, k := range keys {
			spec := pack.Catalog.Recipes[k]
			name := k
			if spec.Name != "" && spec.Name != k {
				name = fmt.Sprintf("%s (%s)", spec.Name, k)
			}
			out = append(out, autocompleteCandidate{Name: name, Value: k})
		}
		return out
	case "category":
		cats := make(map[string]struct{})
		t := strings.ToLower(strings.TrimSpace(tab))
		if t == "" || t == "items" {
			for _, spec := range pack.Catalog.Items {
				if cat := strings.TrimSpace(spec.Category); cat != "" {
					cats[cat] = struct{}{}
				}
			}
		}
		if t == "" || t == "recipes" {
			for _, spec := range pack.Catalog.Recipes {
				if cat := strings.TrimSpace(spec.Category); cat != "" {
					cats[cat] = struct{}{}
				}
			}
		}
		keys := sortedMapKeys(cats)
		out := make([]autocompleteCandidate, 0, len(keys))
		for _, c := range keys {
			out = append(out, autocompleteCandidate{Name: c, Value: c})
		}
		return out
	default:
		return nil
	}
}

// shopSellAutocompleteCandidates builds human-readable autocomplete options for
// /shop sell item: sellable catalog items currently in the player's projected
// inventory come first, followed by all other sellable catalog items. Names
// omit raw item slugs while Value carries the canonical catalog key.
func shopSellAutocompleteCandidates(pack *campaignpack.Pack, proj *vtt.ProjectedSnapshot) []autocompleteCandidate {
	if pack == nil || pack.Catalog == nil || len(pack.Catalog.Items) == 0 {
		return nil
	}
	sellRatio := pack.Catalog.EffectiveSellRatio()

	ownedQty := make(map[string]int64)
	if proj != nil {
		for _, it := range proj.Inventory {
			key := strings.ToLower(strings.TrimSpace(it.Name))
			if key != "" && it.Quantity > 0 {
				ownedQty[key] += it.Quantity
			}
		}
	}

	type sellOption struct {
		key      string
		itemName string
		label    string
		owned    bool
	}
	opts := make([]sellOption, 0, len(pack.Catalog.Items))
	for k, spec := range pack.Catalog.Items {
		unitSell := spec.EffectiveSellPrice(sellRatio)
		if unitSell <= 0 || strings.TrimSpace(spec.CurrencyKey) == "" {
			continue
		}
		displayName := strings.TrimSpace(spec.Name)
		if displayName == "" {
			displayName = k
		}
		qty := ownedQty[strings.ToLower(displayName)]
		label := fmt.Sprintf("%s — %d %s", displayName, unitSell, spec.CurrencyKey)
		if qty > 0 {
			label = fmt.Sprintf("%s — %d %s (own %d)", displayName, unitSell, spec.CurrencyKey, qty)
		}
		opts = append(opts, sellOption{
			key:      k,
			itemName: displayName,
			label:    label,
			owned:    qty > 0,
		})
	}
	slices.SortFunc(opts, func(a, b sellOption) int {
		if a.owned != b.owned {
			if a.owned {
				return -1
			}
			return 1
		}
		if c := strings.Compare(strings.ToLower(a.itemName), strings.ToLower(b.itemName)); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})
	out := make([]autocompleteCandidate, 0, len(opts))
	for _, opt := range opts {
		out = append(out, autocompleteCandidate{Name: opt.label, Value: opt.key})
	}
	return out
}

// shopUseAutocompleteCandidates lists items currently owned in the player's
// projected VTT inventory (with remaining quantity after pending remove_item
// and use_item mutations). Labels are human-readable without raw slugs; Value
// carries the canonical catalog key when the item matches a catalog entry, or
// the display name for non-catalog Foundry items.
func shopUseAutocompleteCandidates(pack *campaignpack.Pack, proj *vtt.ProjectedSnapshot) []autocompleteCandidate {
	if proj == nil || len(proj.Inventory) == 0 {
		return nil
	}
	catalogKeyByName := make(map[string]string)
	if pack != nil && pack.Catalog != nil {
		keys := sortedMapKeys(pack.Catalog.Items)
		for _, k := range keys {
			name := strings.ToLower(strings.TrimSpace(pack.Catalog.Items[k].Name))
			if name != "" {
				if _, exists := catalogKeyByName[name]; !exists {
					catalogKeyByName[name] = k
				}
			}
		}
	}

	type ownedItem struct {
		displayName string
		qty         int64
	}
	byLower := make(map[string]*ownedItem)
	for _, it := range proj.Inventory {
		name := strings.TrimSpace(it.Name)
		if name == "" || it.Quantity <= 0 {
			continue
		}
		lower := strings.ToLower(name)
		if cur, ok := byLower[lower]; ok {
			cur.qty += it.Quantity
		} else {
			byLower[lower] = &ownedItem{displayName: name, qty: it.Quantity}
		}
	}
	items := make([]ownedItem, 0, len(byLower))
	for _, it := range byLower {
		if it.qty > 0 {
			items = append(items, *it)
		}
	}
	slices.SortFunc(items, func(a, b ownedItem) int {
		return strings.Compare(strings.ToLower(a.displayName), strings.ToLower(b.displayName))
	})

	out := make([]autocompleteCandidate, 0, len(items))
	for _, it := range items {
		val := it.displayName
		if key, ok := catalogKeyByName[strings.ToLower(it.displayName)]; ok {
			val = key
		}
		out = append(out, autocompleteCandidate{
			Name:  fmt.Sprintf("%s (own %d)", it.displayName, it.qty),
			Value: val,
		})
	}
	return out
}

func eventTypeAutocompleteCandidates(pack *campaignpack.Pack, includeDMOnly bool) []autocompleteCandidate {
	if pack == nil || len(pack.Events) == 0 {
		return nil
	}
	keys := sortedMapKeys(pack.Events)
	out := make([]autocompleteCandidate, 0, len(keys))
	for _, k := range keys {
		spec := pack.Events[k]
		if spec.IsDMOnly() && !includeDMOnly {
			continue
		}
		name := k
		if spec.Label != "" && spec.Label != k {
			name = fmt.Sprintf("%s (%s)", spec.Label, k)
		}
		out = append(out, autocompleteCandidate{Name: name, Value: k})
	}
	return out
}

func activeEventAutocompleteCandidates(events []db.AsyncEvent) []autocompleteCandidate {
	out := make([]autocompleteCandidate, 0, len(events))
	for _, ev := range events {
		if asyncevents.Status(ev.Status).IsTerminal() {
			continue
		}
		label := fmt.Sprintf("%s — %s (%s)", ev.EventTypeKey, shortID(ev.ID), ev.Status)
		out = append(out, autocompleteCandidate{Name: label, Value: ev.ID.String()})
	}
	return out
}

func personaAutocompleteCandidates(pack *campaignpack.Pack) []autocompleteCandidate {
	if pack == nil || len(pack.Personas) == 0 {
		return nil
	}
	keys := sortedMapKeys(pack.Personas)
	out := make([]autocompleteCandidate, 0, len(keys))
	for _, k := range keys {
		p := pack.Personas[k]
		name := k
		if p.Name != "" && p.Name != k {
			name = fmt.Sprintf("%s (%s)", p.Name, k)
		}
		out = append(out, autocompleteCandidate{Name: name, Value: k})
	}
	return out
}

func sessionAutocompleteCandidates(sessions []db.Session) []autocompleteCandidate {
	sorted := slices.Clone(sessions)
	slices.SortFunc(sorted, func(a, b db.Session) int {
		if a.StartedAt.After(b.StartedAt) {
			return -1
		}
		if a.StartedAt.Before(b.StartedAt) {
			return 1
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	seen := make(map[uuid.UUID]struct{}, len(sorted))
	out := make([]autocompleteCandidate, 0, len(sorted))
	for _, s := range sorted {
		if _, dup := seen[s.ID]; dup {
			continue
		}
		seen[s.ID] = struct{}{}
		label := fmt.Sprintf("%s — %s (%s)", s.StartedAt.UTC().Format("2006-01-02 15:04"), shortID(s.ID), s.Status)
		out = append(out, autocompleteCandidate{Name: label, Value: s.ID.String()})
	}
	return out
}

func campaignConfigAutocompleteCandidates(pack *campaignpack.Pack, reg *proposals.Registry, subcommand, focusedName string) []autocompleteCandidate {
	switch focusedName {
	case "module":
		return moduleAutocompleteCandidates(pack)
	case "kind":
		return approvalKindAutocompleteCandidates(pack, reg)
	case "key":
		switch subcommand {
		case "edit-persona":
			return personaAutocompleteCandidates(pack)
		case "edit-event", "edit-event-outcomes":
			return eventTypeAutocompleteCandidates(pack, true)
		}
	}
	return nil
}

func moduleAutocompleteCandidates(pack *campaignpack.Pack) []autocompleteCandidate {
	keys := map[string]struct{}{
		"catalog":              {},
		drops.ModuleDropsOptIn: {},
		"events":               {},
		"fronts":               {},
	}
	if pack != nil {
		for k := range pack.Modules {
			keys[k] = struct{}{}
		}
	}
	sorted := sortedMapKeys(keys)
	out := make([]autocompleteCandidate, 0, len(sorted))
	for _, k := range sorted {
		state := "off"
		if pack != nil && pack.ModuleEnabled(k) {
			state = "on"
		}
		out = append(out, autocompleteCandidate{
			Name:  fmt.Sprintf("%s (%s)", k, state),
			Value: k,
		})
	}
	return out
}

func approvalKindAutocompleteCandidates(pack *campaignpack.Pack, reg *proposals.Registry) []autocompleteCandidate {
	keys := map[string]struct{}{
		proposals.KindWorldState:        {},
		proposals.KindLedger:            {},
		catalog.ApprovalKindCatalog:     {},
		"async_event":                   {},
		fronts.ApprovalKindWorldTick:    {},
		broadcast.ApprovalKindBroadcast: {},
	}
	if reg != nil {
		for _, spec := range reg.List() {
			if spec.Kind != "" {
				keys[spec.Kind] = struct{}{}
			}
		}
	}
	if pack != nil {
		for k := range pack.ApprovalPolicies {
			keys[k] = struct{}{}
		}
		for _, ev := range pack.Events {
			keys[ev.EffectiveApprovalKind()] = struct{}{}
		}
	}
	sorted := sortedMapKeys(keys)
	out := make([]autocompleteCandidate, 0, len(sorted))
	for _, k := range sorted {
		name := k
		if pack != nil {
			if mode, ok := pack.ApprovalPolicies[k]; ok {
				name = fmt.Sprintf("%s (%s)", k, mode)
			}
		}
		out = append(out, autocompleteCandidate{Name: name, Value: k})
	}
	return out
}

func proposalKindAutocompleteCandidates(reg *proposals.Registry) []autocompleteCandidate {
	if reg == nil {
		return nil
	}
	specs := reg.List()
	out := make([]autocompleteCandidate, 0, len(specs))
	for _, s := range specs {
		if s.Kind == "" {
			continue
		}
		out = append(out, autocompleteCandidate{Name: s.Kind, Value: s.Kind})
	}
	return out
}
