package gateway

import (
	"bytes"
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"

	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
)

// interactionTimeout bounds an interaction handler up to the point it answers
// Discord. It exists to protect Discord's 3-second initial-response window: a
// handler that can't finish that fast must defer first (see ictx.ack) rather
// than run past it.
const interactionTimeout = 15 * time.Second

// Budgets for work that continues AFTER a handler has deferred. Discord allows
// ~15 minutes to follow up on a deferred interaction, so the 3s window is no
// longer the constraint; each budget is sized to the slow dependency it waits
// on, and all stay well inside that window.
const (
	// deferredSlack is the headroom an AI handler gets on top of the litellm
	// client's per-request timeout, covering the DB reads, embedding lookups,
	// and the final followup edit that bracket the model call.
	deferredSlack = 30 * time.Second

	// deferredVoiceTimeout bounds /session start and /session stop. Joining a
	// channel negotiates DAVE and a UDP socket, and stopping spends up to 5s
	// waiting for the checkpoint loop plus 5s closing the connection before it
	// flushes the tail chunk to object storage — over 10s of fixed waits before
	// any real work, which the 15s bound could not cover.
	deferredVoiceTimeout = 90 * time.Second

	// deferredPurgeTimeout bounds /campaign delete, which lists and deletes the
	// audio chunks of every session in the campaign (batched 1000 keys per S3
	// call) before touching the DB. It gets the widest budget because giving up
	// partway leaves orphaned audio the operator has to clean up by hand.
	deferredPurgeTimeout = 5 * time.Minute

	// deferredImportTimeout bounds /campaign-config import, which downloads a
	// bounded JSON attachment (<= 64 KiB) from Discord's CDN, validates it, and
	// persists it to PostgreSQL. Longer than interactionTimeout so transient
	// CDN latency does not abort a valid import, while staying well inside
	// Discord's ~15-minute followup window.
	deferredImportTimeout = 30 * time.Second

	// deferredPortraitTimeout bounds /portrait set, which downloads a bounded
	// image attachment (<= 5 MiB) from Discord's CDN, validates its MIME type,
	// uploads it to object storage, and upserts metadata in PostgreSQL. Sized
	// above deferredImportTimeout because portraits are up to 80x larger than
	// campaign-pack JSON files and require an S3 PUT after the CDN download.
	deferredPortraitTimeout = 60 * time.Second
)

// deferredTimeout is how long a handler may keep working AFTER it has deferred.
// Discord allows ~15 minutes to follow up on a deferred interaction, so the 3s
// window no longer constrains us and the real bound is the AI call itself.
// Sizing this just above LITELLM_REQUEST_TIMEOUT means a slow model reply is
// cut off by the litellm client's own timeout — which reports a real error and
// retries transient failures — instead of by the handler deadline killing the
// HTTP request mid-flight, which is what made /prep fail at exactly 15s with
// "context deadline exceeded". Falls back to interactionTimeout when the
// LiteLLM timeout is unset (zero-value config in tests); deployments always get
// the envconfig default.
func (g *Gateway) deferredTimeout() time.Duration {
	if g.cfg != nil {
		if d := g.cfg.LiteLLM.RequestTimeout; d > 0 {
			return d + deferredSlack
		}
	}
	return interactionTimeout
}

// ictx adapts a disgo slash-command interaction event to the helper-based API
// the command handlers use. It centralizes replies, deferrals, followups, and
// option reads so handler bodies stay small and disgo-agnostic.
type ictx struct {
	g    *Gateway
	e    *events.ApplicationCommandInteractionCreate
	data discord.SlashCommandInteractionData
}

// guildID returns the interaction's guild ID as a string, or "" in a DM.
func (ic *ictx) guildID() string {
	if gid := ic.e.GuildID(); gid != nil {
		return gid.String()
	}
	return ""
}

// userID returns the invoking user's ID as a string.
func (ic *ictx) userID() string { return ic.e.User().ID.String() }

// displayName returns the best display name for the invoking user: guild nick >
// global name > username, falling back to "someone".
func (ic *ictx) displayName() string {
	if m := ic.e.Member(); m != nil {
		if name := m.EffectiveName(); name != "" {
			return name
		}
	}
	if name := ic.e.User().EffectiveName(); name != "" {
		return name
	}
	return "someone"
}

// channelID returns the interaction's channel ID as a string.
func (ic *ictx) channelID() string { return ic.e.Channel().ID().String() }

// isThreadChannelType reports whether t is a Discord guild thread channel type.
func isThreadChannelType(t discord.ChannelType) bool {
	switch t {
	case discord.ChannelTypeGuildNewsThread,
		discord.ChannelTypeGuildPublicThread,
		discord.ChannelTypeGuildPrivateThread:
		return true
	default:
		return false
	}
}

// threadParentChannelID returns the parent channel ID when ch is a Discord
// guild thread, or "" for non-thread channels (whose ParentID is a category,
// not a bindable text channel).
func threadParentChannelID(ch discord.Channel) string {
	if ch == nil || !isThreadChannelType(ch.Type()) {
		return ""
	}
	if gc, ok := ch.(discord.GuildChannel); ok {
		if pid := gc.ParentID(); pid != nil {
			return pid.String()
		}
	}
	return ""
}

// isThread reports whether the interaction was invoked inside a guild thread.
func (ic *ictx) isThread() bool {
	if ic == nil || ic.e == nil {
		return false
	}
	return ic.e.Channel().MessageChannel != nil && isThreadChannelType(ic.e.Channel().Type())
}

// parentChannelID returns the parent channel ID if the interaction was invoked
// inside a guild thread, or "" otherwise.
func (ic *ictx) parentChannelID() string {
	if ic == nil || ic.e == nil {
		return ""
	}
	return threadParentChannelID(ic.e.Channel().MessageChannel)
}

// interactionChannelPair extracts (channelID, parentChannelID) for a guild
// component/modal/autocomplete interaction, returning empty strings in DMs.
func interactionChannelPair(inGuild bool, ch discord.InteractionChannel) (channelID, parentChannelID string) {
	if !inGuild || ch.MessageChannel == nil {
		return "", ""
	}
	return ch.ID().String(), threadParentChannelID(ch.MessageChannel)
}

// commandName returns the top-level command name.
func (ic *ictx) commandName() string { return ic.data.CommandName() }

// subcommand returns the invoked subcommand name (last path segment), or "".
func (ic *ictx) subcommand() string {
	// CommandPath is like "campaign/create" or "campaign/sub/leaf".
	path := ic.data.CommandPath()
	last := ""
	seg := ""
	for _, r := range path {
		if r == '/' {
			last = seg
			seg = ""
			continue
		}
		seg += string(r)
	}
	if seg != "" && last != "" {
		return seg
	}
	return seg
}

// interactionID returns the unique Discord snowflake ID for this interaction,
// suitable as a deterministic idempotency key for mutating slash commands.
func (ic *ictx) interactionID() string { return ic.e.ID().String() }

// option reads (disgo flattens options across subcommands).
func (ic *ictx) optString(name string) string        { return ic.data.String(name) }
func (ic *ictx) optInt(name string) int              { return ic.data.Int(name) }
func (ic *ictx) optIntOpt(name string) (int, bool)   { return ic.data.OptInt(name) }
func (ic *ictx) optBool(name string) bool            { return ic.data.Bool(name) }
func (ic *ictx) optBoolOpt(name string) (bool, bool) { return ic.data.OptBool(name) }

// optChannel returns a selected channel option's ID as a string, or "".
func (ic *ictx) optChannel(name string) string {
	if ch, ok := ic.data.OptChannel(name); ok {
		return ch.ID.String()
	}
	return ""
}

// optUser returns a selected user option's ID as a string, or "".
func (ic *ictx) optUser(name string) string {
	if u, ok := ic.data.OptUser(name); ok {
		return u.ID.String()
	}
	return ""
}

// userInfo is the disgo-agnostic view of a slash-command user option.
type userInfo struct {
	ID          string
	DisplayName string
	Bot         bool
}

// optUserInfo returns a selected user option's ID, best display name
// (preferring guild nickname when resolved), and bot flag.
func (ic *ictx) optUserInfo(name string) (userInfo, bool) {
	u, ok := ic.data.OptUser(name)
	if !ok {
		return userInfo{}, false
	}
	display := u.EffectiveName()
	if m, mok := ic.data.OptMember(name); mok {
		if mn := m.EffectiveName(); mn != "" {
			display = mn
		}
	}
	if display == "" {
		display = "someone"
	}
	return userInfo{
		ID:          u.ID.String(),
		DisplayName: display,
		Bot:         u.Bot,
	}, true
}

// attachmentInfo is the disgo-agnostic view of a slash-command file attachment.
type attachmentInfo struct {
	URL      string
	Filename string
	Size     int
}

// optAttachment returns a selected attachment option, if present.
func (ic *ictx) optAttachment(name string) (attachmentInfo, bool) {
	att, ok := ic.data.OptAttachment(name)
	if !ok {
		return attachmentInfo{}, false
	}
	return attachmentInfo{
		URL:      att.URL,
		Filename: att.Filename,
		Size:     att.Size,
	}, true
}

// memberCanManageGuild reports whether a resolved guild member holds Manage
// Server or Administrator permissions. Returns false in DMs or when member
// metadata is absent. Shared between slash commands, component interactions,
// and modal submissions so permission checks cannot drift.
func memberCanManageGuild(m *discord.ResolvedMember) bool {
	if m == nil {
		return false
	}
	return m.Permissions.Has(discord.PermissionManageGuild) ||
		m.Permissions.Has(discord.PermissionAdministrator)
}

// canManageGuild reports whether the invoking guild member holds Manage Server
// or Administrator permissions. Returns false in DMs or when member metadata
// is absent.
func (ic *ictx) canManageGuild() bool {
	return memberCanManageGuild(ic.e.Member())
}

// --- reply helpers ---

func ephemeralFlags(ephemeral bool) discord.MessageFlags {
	if ephemeral {
		return discord.MessageFlagEphemeral
	}
	return 0
}

// reply sends an immediate text response.
func (ic *ictx) reply(content string, ephemeral bool) error {
	return ic.e.CreateMessage(discord.MessageCreate{Content: content, Flags: ephemeralFlags(ephemeral)})
}

// replyFile sends an immediate response with a single file attachment.
func (ic *ictx) replyFile(content, filename string, data []byte, ephemeral bool) error {
	return ic.e.CreateMessage(discord.MessageCreate{
		Content: content,
		Files:   []*discord.File{discord.NewFile(filename, "", bytes.NewReader(data))},
		Flags:   ephemeralFlags(ephemeral),
	})
}

// replyLong sends an immediate text response that may exceed Discord's 2000-char
// message limit, continuing into follow-up messages rather than failing.
//
// Use this for ANY reply whose length is driven by data (listings, search
// results): passing an over-length body to reply makes Discord reject the whole
// interaction with `50035 ... BASE_TYPE_MAX_LENGTH`, so the user sees "the
// application did not respond" and gets nothing at all. That's how `/world list`
// broke once enough entities accumulated — and because approving a proposal
// APPENDS to an entity's description, these listings grow on their own over time.
//
// Output is bounded: at most maxFollowupMessages messages, with the last marked
// as trimmed.
func (ic *ictx) replyLong(content string, ephemeral bool) error {
	return ic.replyLongComponents(content, nil, ephemeral)
}

// replyLongComponents sends an immediate text response that may exceed
// Discord's 2000-char message limit, continuing into follow-up messages and
// attaching interactive components (e.g. a quick-inspect select menu) to the
// final message of the reply.
func (ic *ictx) replyLongComponents(content string, components []discord.LayoutComponent, ephemeral bool) error {
	chunks := discordfmt.ChunkMarkdown(content, discordfmt.ChunkLimit)
	switch len(chunks) {
	case 0:
		return ic.e.CreateMessage(discord.MessageCreate{
			Content:    "_(no content)_",
			Components: components,
			Flags:      ephemeralFlags(ephemeral),
		})
	case 1:
		return ic.e.CreateMessage(discord.MessageCreate{
			Content:    chunks[0],
			Components: components,
			Flags:      ephemeralFlags(ephemeral),
		})
	}
	chunks = boundChunks(chunks)
	if err := ic.reply(chunks[0], ephemeral); err != nil {
		return err
	}
	return ic.sendFollowupsWithComponents(chunks[1:], components, ephemeral)
}

// sendFollowups posts additional messages for a reply that didn't fit in one.
// The ephemeral flag must be repeated on each follow-up, otherwise the overflow
// of an ephemeral reply would be posted publicly in the channel.
func (ic *ictx) sendFollowups(chunks []string, ephemeral bool) error {
	return ic.sendFollowupsWithComponents(chunks, nil, ephemeral)
}

func (ic *ictx) sendFollowupsWithComponents(chunks []string, components []discord.LayoutComponent, ephemeral bool) error {
	for i, chunk := range chunks {
		msg := discord.MessageCreate{Content: chunk, Flags: ephemeralFlags(ephemeral)}
		if i == len(chunks)-1 && len(components) > 0 {
			msg.Components = components
		}
		if _, err := ic.e.Client().Rest.CreateFollowupMessage(
			ic.e.ApplicationID(), ic.e.Token(),
			msg,
		); err != nil {
			return err
		}
	}
	return nil
}

// chunkTrimNotice is appended to the final chunk when boundChunks caps a reply
// at maxFollowupMessages. Generic across every command that uses replyLong /
// followupLong (not tied to /world's `kind` option).
const chunkTrimNotice = "\n\n*…output truncated — narrow your query or filter to see more.*"

// boundChunks caps how many messages one reply may occupy and marks the last one
// so a truncated listing is obviously incomplete rather than silently short.
func boundChunks(chunks []string) []string {
	if len(chunks) <= maxFollowupMessages {
		return chunks
	}
	chunks = chunks[:maxFollowupMessages]
	last := len(chunks) - 1
	budget := discordfmt.ChunkLimit - utf8.RuneCountInString(chunkTrimNotice)
	chunks[last] = discordfmt.Truncate(chunks[last], budget) + chunkTrimNotice
	return chunks
}

// modal opens an interactive modal form in response to the slash command.
func (ic *ictx) modal(m discord.ModalCreate) error {
	return ic.e.Modal(m)
}

// replyEmbed sends an immediate embed response.
func (ic *ictx) replyEmbed(embed discord.Embed) error {
	return ic.e.CreateMessage(discord.MessageCreate{Embeds: []discord.Embed{embed}})
}

// replyEmbedEphemeral sends an immediate ephemeral embed response.
func (ic *ictx) replyEmbedEphemeral(embed discord.Embed) error {
	return ic.e.CreateMessage(discord.MessageCreate{
		Embeds: []discord.Embed{embed},
		Flags:  discord.MessageFlagEphemeral,
	})
}

// replyEmbedComponents sends an immediate embed response with interactive
// action-row components (buttons / select menus).
func (ic *ictx) replyEmbedComponents(embed discord.Embed, components []discord.LayoutComponent, ephemeral bool) error {
	return ic.e.CreateMessage(discord.MessageCreate{
		Embeds:     []discord.Embed{embed},
		Components: components,
		Flags:      ephemeralFlags(ephemeral),
	})
}

// replyEmbedLongComponents sends an embed with optional interactive components
// (e.g. "Share to Channel") plus any overflow content continued as follow-up
// messages with the same visibility.
//
// Used by the detail views (/world show, /character show): a record's description
// grows every time a /review-session proposal is approved (approval APPENDS), so
// it can outgrow an embed. Discarding the tail would defeat the purpose of a
// "show the whole entry" command, so the remainder is posted rather than cut.
func (ic *ictx) replyEmbedLongComponents(embed discord.Embed, overflow string, components []discord.LayoutComponent, ephemeral bool) error {
	if err := ic.e.CreateMessage(discord.MessageCreate{
		Embeds:     []discord.Embed{embed},
		Components: components,
		Flags:      ephemeralFlags(ephemeral),
	}); err != nil {
		return err
	}
	if strings.TrimSpace(overflow) == "" {
		return nil
	}
	chunks := boundChunks(discordfmt.ChunkMarkdown(overflow, discordfmt.ChunkLimit))
	return ic.sendFollowups(chunks, ephemeral)
}

// ack sends a deferred ("thinking...") response so we have up to 15 minutes to
// follow up. Used for anything that touches the DB or AI.
func (ic *ictx) ack(ephemeral bool) error {
	return ic.e.DeferCreateMessage(ephemeral)
}

// ackLong defers like ack and additionally returns a context whose deadline is
// extended to budget, for handlers whose real work (a model call, a voice
// handshake, an object-storage purge) can outlast interactionTimeout. The
// caller must defer the returned cancel. The extended context carries the
// request's logger and correlation ID forward but drops the short deadline,
// which only guarded the initial-response window the ack has now satisfied.
func (ic *ictx) ackLong(ctx context.Context, ephemeral bool, budget time.Duration) (context.Context, context.CancelFunc, error) {
	if err := ic.ack(ephemeral); err != nil {
		return ctx, func() {}, err
	}
	ext, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	return ext, cancel, nil
}

// followup edits the deferred response with final text content.
func (ic *ictx) followup(content string) error {
	_, err := ic.e.Client().Rest.UpdateInteractionResponse(
		ic.e.ApplicationID(), ic.e.Token(),
		discord.MessageUpdate{Content: &content},
	)
	return err
}

// followupWithComponents edits the deferred response with text and action-row
// components (buttons/select menus).
func (ic *ictx) followupWithComponents(content string, components []discord.LayoutComponent) error {
	_, err := ic.e.Client().Rest.UpdateInteractionResponse(
		ic.e.ApplicationID(), ic.e.Token(),
		discord.MessageUpdate{
			Content:    &content,
			Components: &components,
		},
	)
	return err
}

// followupLongEphemeral edits the deferred response with text that may exceed
// Discord's 2000-char message limit, continuing into ephemeral follow-up
// messages instead of throwing the remainder away or leaking publicly.
func (ic *ictx) followupLongEphemeral(content string) error {
	return ic.followupLongWithVisibility(content, true)
}

func (ic *ictx) followupLongWithVisibility(content string, ephemeral bool) error {
	chunks := discordfmt.ChunkMarkdown(content, discordfmt.ChunkLimit)
	switch len(chunks) {
	case 0:
		return ic.followup("_(no content)_")
	case 1:
		return ic.followup(chunks[0])
	}
	chunks = boundChunks(chunks)
	if err := ic.followup(chunks[0]); err != nil {
		return err
	}
	return ic.sendFollowups(chunks[1:], ephemeral)
}

// maxFollowupMessages bounds how many messages one command reply may occupy, so
// a runaway generation can't flood a channel.
const maxFollowupMessages = 4

// followupEmbedComponents edits the deferred response with an embed and
// optional interactive components.
func (ic *ictx) followupEmbedComponents(embed discord.Embed, components []discord.LayoutComponent) error {
	embeds := []discord.Embed{embed}
	upd := discord.MessageUpdate{Embeds: &embeds}
	if components != nil {
		upd.Components = &components
	}
	_, err := ic.e.Client().Rest.UpdateInteractionResponse(
		ic.e.ApplicationID(), ic.e.Token(),
		upd,
	)
	return err
}

// followupEmbedLong edits the deferred response with an embed and posts any
// overflow as public follow-up messages: the deferred-response counterpart of
// replyEmbedLong. AI replies rendered as embeds (/prep, /recap, /ask, /lore)
// used to be cut at the 4096-character description limit, which threw away the
// end of the reply AND the "cut off" marker appended there.
func (ic *ictx) followupEmbedLong(embed discord.Embed, overflow string) error {
	return ic.followupEmbedLongWithOptions(embed, overflow, nil, false)
}

// followupEmbedLongWithOptions edits the deferred response with an embed and
// optional components, and posts any overflow follow-ups with the requested
// ephemeral visibility so private deferred replies (e.g. `/prep private:true`)
// never leak overflow chunks publicly.
func (ic *ictx) followupEmbedLongWithOptions(embed discord.Embed, overflow string, components []discord.LayoutComponent, ephemeral bool) error {
	if err := ic.followupEmbedComponents(embed, components); err != nil {
		return err
	}
	if strings.TrimSpace(overflow) == "" {
		return nil
	}
	return ic.sendFollowups(boundChunks(discordfmt.ChunkMarkdown(overflow, discordfmt.ChunkLimit)), ephemeral)
}

// componentGuildID returns a component interaction's guild ID as a string, or
// "" when invoked in a DM.
func componentGuildID(e *events.ComponentInteractionCreate) string {
	if gid := e.GuildID(); gid != nil {
		return gid.String()
	}
	return ""
}

// componentDisplayName returns the best display name for the user who clicked
// a button or select menu: guild nick > global name > username, falling back to
// "someone".
func componentDisplayName(e *events.ComponentInteractionCreate) string {
	if m := e.Member(); m != nil {
		if name := m.EffectiveName(); name != "" {
			return name
		}
	}
	if name := e.User().EffectiveName(); name != "" {
		return name
	}
	return "someone"
}

// replyError reports a generic error to the user; details are logged by the
// caller. It tries to edit an existing deferred response, else sends fresh.
func (ic *ictx) replyError() {
	msg := "Something went wrong. Please try again."
	if _, err := ic.e.Client().Rest.UpdateInteractionResponse(
		ic.e.ApplicationID(), ic.e.Token(),
		discord.MessageUpdate{Content: &msg},
	); err != nil {
		_ = ic.reply(msg, true)
	}
}

// onInteraction is the disgo listener for slash-command interactions.
//
// disgo dispatches events SYNCHRONOUSLY while holding its event-listener mutex
// (asyncEventsEnabled is off). Some commands (notably /session start) block for
// many seconds inside conn.Open waiting for VOICE_STATE_UPDATE/
// VOICE_SERVER_UPDATE — but disgo delivers those very events through the same
// mutex-guarded dispatch path, so running the handler inline deadlocks the
// gateway: the voice events can't arrive until the handler returns, and the
// handler can't return until the voice events arrive (they only flush after our
// timeout). Running the command on its own goroutine frees the dispatch loop so
// the events flow while the handler waits. routeCommand has its own panic
// recovery and acks the interaction first, so the token stays valid.
func (g *Gateway) onInteraction(e *events.ApplicationCommandInteractionCreate) {
	data, ok := e.Data.(discord.SlashCommandInteractionData)
	if !ok {
		return // not a slash command (e.g. user/message command); unused here
	}
	ic := &ictx{g: g, e: e, data: data}
	go g.routeCommand(ic)
}

func (g *Gateway) routeCommand(ic *ictx) {
	name := ic.commandName()
	guildID := ic.guildID()

	// DM-capable global commands (e.g. /dm-server) arrive with an empty guild
	// and must bypass the guild allowlist check. Everything else must come from
	// a configured guild.
	if guildID != "" || !isDMCommand(name) {
		if !g.allowsGuild(guildID) {
			g.log.Warn("ignored command from unconfigured guild", "guild", guildID, "command", name)
			_ = ic.reply("This bot is not configured for this server.", true)
			return
		}
	}

	start := time.Now()

	corrID := logging.NewCorrelationID()
	userID := ic.userID()
	log := g.log.With(
		logging.CorrelationIDField, corrID,
		"command", name,
		"guild", guildID,
		"user", userID,
	)
	ctx, cancel := context.WithTimeout(context.Background(), interactionTimeout)
	defer cancel()
	ctx = logging.WithLogger(logging.WithCorrelationID(ctx, g.log, corrID), log)

	log.Info("command received")

	status := "ok"
	defer func() {
		if r := recover(); r != nil {
			status = "panic"
			metrics.PanicsRecovered.WithLabelValues("interaction").Inc()
			log.Error("command panicked; recovered",
				"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()))
			ic.replyError()
		}
		metrics.CommandsTotal.WithLabelValues(name, status).Inc()
		dur := time.Since(start)
		metrics.CommandDuration.WithLabelValues(name).Observe(dur.Seconds())
		log.Info("command handled", "status", status, "duration_ms", dur.Milliseconds())
	}()

	var err error
	switch name {
	case "campaign":
		err = g.handleCampaign(ctx, ic)
	case "campaign-config":
		err = g.handleCampaignConfig(ctx, ic)
	case "clock":
		err = g.handleClock(ctx, ic)
	case "meter":
		err = g.handleMeter(ctx, ic)
	case "event":
		err = g.handleEvent(ctx, ic)
	case "shop":
		err = g.handleShop(ctx, ic)
	case "drops":
		err = g.handleDrops(ctx, ic)
	case "drop":
		err = g.handleDrop(ctx, ic)
	case "broadcast":
		err = g.handleBroadcast(ctx, ic)
	case "copilot":
		err = g.handleCopilot(ctx, ic)
	case "character":
		err = g.handleCharacter(ctx, ic)
	case "world":
		err = g.handleWorld(ctx, ic)
	case "session":
		err = g.handleSession(ctx, ic)
	case "roll":
		err = g.handleRoll(ctx, ic)
	case "lore":
		err = g.handleLore(ctx, ic)
	case "recap":
		err = g.handleRecap(ctx, ic)
	case "prep":
		err = g.handlePrep(ctx, ic)
	case "search":
		err = g.handleSearch(ctx, ic)
	case "ask":
		err = g.handleAsk(ctx, ic)
	case "art":
		err = g.handleArt(ctx, ic)
	case "portrait":
		err = g.handlePortrait(ctx, ic)
	case "remind":
		err = g.handleRemind(ctx, ic)
	case "notes-channel":
		err = g.handleNotesChannel(ctx, ic)
	case "reindex":
		err = g.handleReindex(ctx, ic)
	case "review-session":
		err = g.handleReviewSession(ctx, ic)
	case "feedback":
		err = g.handleFeedback(ctx, ic)
	case "help":
		err = g.handleHelp(ctx, ic)
	case "dm-server":
		err = g.handleDMServer(ctx, ic)
	default:
		err = fmt.Errorf("unknown command %q", name)
	}

	if err != nil {
		status = "error"
		log.Error("command failed", "err", err)
		ic.replyError()
	}
}

// isDMCommand reports whether a command is a global, DM-capable command that
// must be allowed to run outside a configured guild.
func isDMCommand(name string) bool {
	_, ok := dmCapableCommands()[name]
	return ok
}
