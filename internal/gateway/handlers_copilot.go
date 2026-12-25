package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/copilot"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

const (
	copilotComponentPrefix = "copilot"
	copilotActionReset     = "reset"
	copilotActionClose     = "close"
	copilotActionApprove   = "approve"
	copilotActionCancel    = "cancel"
)

// copilotButtonCustomID encodes a copilot button custom ID in the
// "copilot:<action>:<uuid>" format matched by PrefixCustomID.
func copilotButtonCustomID(action string, targetID uuid.UUID) string {
	return fmt.Sprintf("%s:%s:%s", copilotComponentPrefix, action, targetID.String())
}

// parseCopilotButtonCustomID decodes a "copilot:<action>:<uuid>" button custom ID.
func parseCopilotButtonCustomID(id string) (action string, targetID uuid.UUID, ok bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 || parts[0] != copilotComponentPrefix {
		return "", uuid.Nil, false
	}
	switch parts[1] {
	case copilotActionReset, copilotActionClose, copilotActionApprove, copilotActionCancel:
	default:
		return "", uuid.Nil, false
	}
	parsed, err := uuid.Parse(parts[2])
	if err != nil {
		return "", uuid.Nil, false
	}
	return parts[1], parsed, true
}

func copilotWelcomeEmbed(campName, role, personaName string) discord.Embed {
	title := "🧭 Player Concierge"
	color := colorTeal
	desc := fmt.Sprintf("Connected to **%s** in **Player Concierge** mode.\nAsk about your character, meters, public clocks, available events, shop catalog, or claimable drops — or ask to stage an Action Plan for your approval.", campName)
	if role == db.CopilotRoleDM {
		title = "🛠️ DM Copilot"
		color = colorViolet
		desc = fmt.Sprintf("Connected to **%s** in **DM Copilot** mode.\nAsk about campaign config, clocks, meters, world state, fronts, pending proposals, invites, or events — or ask to stage an Action Plan for your approval.", campName)
	} else if strings.TrimSpace(personaName) != "" {
		title = fmt.Sprintf("🧭 Player Concierge — %s", personaName)
	}
	return discord.Embed{
		Title:       title,
		Color:       color,
		Description: desc,
		Footer: &discord.EmbedFooter{
			Text: "Context auto-resets after 4h idle. Use /copilot reset or /copilot close anytime.",
		},
	}
}

func copilotControlComponents(sessionID uuid.UUID) []discord.LayoutComponent {
	return []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewSecondaryButton("🔄 Reset Context", copilotButtonCustomID(copilotActionReset, sessionID)),
			discord.NewDangerButton("🔒 Close Session", copilotButtonCustomID(copilotActionClose, sessionID)),
		),
	}
}

func (g *Gateway) handleCopilot(ctx context.Context, ic *ictx) error {
	switch ic.subcommand() {
	case "start":
		return g.handleCopilotStart(ctx, ic)
	case "reset":
		return g.handleCopilotReset(ctx, ic)
	case "close":
		return g.handleCopilotClose(ctx, ic)
	default:
		return ic.reply("Usage: `/copilot start`, `/copilot reset`, or `/copilot close`.", true)
	}
}

func (g *Gateway) handleCopilotStart(ctx context.Context, ic *ictx) error {
	log := logging.FromContext(ctx, g.logger())
	mode := strings.ToLower(strings.TrimSpace(ic.optString("mode")))
	if mode == "" {
		mode = string(copilot.RolePlayer)
	}
	role := copilot.Role(mode)
	if !copilot.ValidRole(role) {
		return ic.reply("Mode must be `player` or `dm`.", true)
	}

	personaKey := strings.TrimSpace(ic.optString("persona"))
	inGuild := ic.guildID() != ""
	userID := ic.userID()

	var guildID string
	if role == copilot.RoleDM {
		if !inGuild {
			return ic.reply("DM Copilot (`mode:dm`) can only be started inside a server channel, not in DMs.", true)
		}
		if !ic.canManageGuild() {
			return ic.reply("DM Copilot (`mode:dm`) requires **Manage Server** or **Administrator** permissions.", true)
		}
		guildID = ic.guildID()
		personaKey = ""
	} else {
		if inGuild {
			guildID = ic.guildID()
		} else {
			gid, allowed := g.directMessageGuildID(ctx, userID)
			if !allowed {
				if len(g.sharedGuildIDs(userID)) > 1 {
					return ic.reply("You're in more than one of my servers, so I don't know which campaign to use here. Run `/dm-server` first to pick one.", true)
				}
				return ic.reply("I couldn't find a configured server you share with me.", true)
			}
			guildID = gid
		}
	}

	channelID := ""
	parentChannelID := ""
	if inGuild {
		channelID = ic.channelID()
		parentChannelID = ic.parentChannelID()
	}
	camp, err := g.resolveCampaignForChannel(ctx, guildID, channelID, parentChannelID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ic.reply("No active campaign is set for this server. Run `/campaign create` first.", true)
		}
		return fmt.Errorf("load active campaign for copilot start: %w", err)
	}

	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		log.Warn("parse campaign pack for copilot start; using empty pack", "campaign", camp.ID, "err", err)
		pack = &campaignpack.Pack{}
	}

	personaName := ""
	if personaKey != "" {
		resolvedKey, p, ok := resolveCopilotPersona(personaKey, pack.Personas)
		if !ok {
			return ic.reply(formatUnknownCopilotPersona(personaKey, pack.Personas), true)
		}
		personaKey = resolvedKey
		personaName = strings.TrimSpace(p.Name)
		if personaName == "" {
			personaName = personaKey
		}
	}

	if inGuild {
		// Defer ephemerally before Discord thread creation so we stay well
		// inside Discord's 3-second initial response window.
		if err := ic.ack(true); err != nil {
			return err
		}
		threadName := copilotThreadName(role, ic.displayName())
		threadID, err := g.createCopilotPrivateThread(ic.channelID(), threadName)
		if err != nil {
			log.Error("create copilot private thread failed", "channel_id", ic.channelID(), "err", err)
			return ic.followup("Couldn't create a private thread in this channel. Make sure I have **Create Private Threads** and **Send Messages in Threads** permissions (and run `/copilot start` from a regular text channel).")
		}

		sess, err := g.store.CreateCopilotSession(ctx, db.CopilotSession{
			CampaignID: camp.ID,
			GuildID:    guildID,
			ChannelID:  threadID,
			UserID:     userID,
			Role:       string(role),
			PersonaKey: personaKey,
			Status:     db.CopilotSessionActive,
		})
		if err != nil {
			log.Error("persist copilot session failed", "thread_id", threadID, "err", err)
			return ic.followup("Couldn't save the copilot session. Please try again.")
		}

		embed := copilotWelcomeEmbed(camp.Name, sess.Role, personaName)
		components := copilotControlComponents(sess.ID)
		if err := g.postCopilotWelcome(ctx, threadID, userID, embed, components); err != nil {
			log.Warn("post copilot thread welcome failed", "thread_id", threadID, "err", err)
		}
		return ic.followup(fmt.Sprintf("Started your private copilot session in <#%s>.", threadID))
	}

	// Discord DM player mode: close any prior active session bound to this DM
	// channel before opening the new one (partial unique index allows at most
	// one active session per channel_id).
	dmChannelID := ic.channelID()
	if existing, err := g.store.GetActiveCopilotSessionByChannel(ctx, dmChannelID); err == nil && existing != nil {
		if cerr := g.store.CloseCopilotSession(ctx, existing.ID); cerr != nil {
			log.Warn("close prior DM copilot session failed", "session_id", existing.ID, "err", cerr)
		}
	}

	sess, err := g.store.CreateCopilotSession(ctx, db.CopilotSession{
		CampaignID: camp.ID,
		GuildID:    guildID,
		ChannelID:  dmChannelID,
		UserID:     userID,
		Role:       db.CopilotRolePlayer,
		PersonaKey: personaKey,
		Status:     db.CopilotSessionActive,
	})
	if err != nil {
		return fmt.Errorf("create DM copilot session: %w", err)
	}

	embed := copilotWelcomeEmbed(camp.Name, sess.Role, personaName)
	components := copilotControlComponents(sess.ID)
	return ic.replyEmbedComponents(embed, components, false)
}

// resolveCopilotPersona resolves a /copilot start persona option against
// campaign pack personas. It checks exact key first, then case-insensitive key,
// then autocomplete display label ("<Name> (<key>)") or display name so a user
// who edits or re-submits an autocomplete pill never hits a false unknown error.
func resolveCopilotPersona(raw string, personas map[string]campaignpack.Persona) (string, campaignpack.Persona, bool) {
	input := strings.TrimSpace(raw)
	if input == "" || len(personas) == 0 {
		return "", campaignpack.Persona{}, false
	}
	if p, ok := personas[input]; ok {
		return input, p, true
	}
	keys := make([]string, 0, len(personas))
	for k := range personas {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if strings.EqualFold(k, input) {
			return k, personas[k], true
		}
	}
	for _, k := range keys {
		p := personas[k]
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		if strings.EqualFold(name, input) || strings.EqualFold(fmt.Sprintf("%s (%s)", name, k), input) {
			return k, p, true
		}
	}
	return "", campaignpack.Persona{}, false
}

func formatUnknownCopilotPersona(key string, personas map[string]campaignpack.Persona) string {
	if len(personas) == 0 {
		return fmt.Sprintf("Unknown persona `%s` — this campaign pack has no personas configured.", key)
	}
	keys := make([]string, 0, len(personas))
	for k := range personas {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return fmt.Sprintf("Unknown persona `%s`. Available personas: `%s`.", key, strings.Join(keys, "`, `"))
}

func copilotThreadName(role copilot.Role, displayName string) string {
	prefix := "Concierge"
	if role == copilot.RoleDM {
		prefix = "DM Copilot"
	}
	name := fmt.Sprintf("%s — %s", prefix, strings.TrimSpace(displayName))
	if r := []rune(name); len(r) > maxThreadNameRunes {
		name = string(r[:maxThreadNameRunes])
	}
	return name
}

func (g *Gateway) createCopilotPrivateThread(parentChannelID, name string) (string, error) {
	cid, err := snowflake.Parse(parentChannelID)
	if err != nil {
		return "", err
	}
	invitable := false
	th, err := g.client.Rest.CreateThread(cid, discord.GuildPrivateThreadCreate{
		Name:                name,
		AutoArchiveDuration: discord.AutoArchiveDuration24h,
		Invitable:           &invitable,
	})
	if err != nil {
		return "", err
	}
	return th.ID().String(), nil
}

func (g *Gateway) postCopilotWelcome(ctx context.Context, threadID, userID string, embed discord.Embed, components []discord.LayoutComponent) error {
	tid, err := snowflake.Parse(threadID)
	if err != nil {
		return err
	}
	msg := discord.MessageCreate{
		Content:    fmt.Sprintf("<@%s>", userID),
		Embeds:     []discord.Embed{embed},
		Components: components,
	}
	if uid, perr := snowflake.Parse(userID); perr == nil {
		msg.AllowedMentions = &discord.AllowedMentions{Users: []snowflake.ID{uid}}
	}
	sent, err := g.client.Rest.CreateMessage(tid, msg)
	if err != nil {
		return err
	}
	// Best-effort pin so Reset Context / Close Session controls remain one
	// click away in long copilot threads without ever failing /copilot start.
	if sent != nil {
		if perr := g.client.Rest.PinMessage(tid, sent.ID); perr != nil {
			logging.FromContext(ctx, g.logger()).Debug("pin copilot welcome message failed", "thread_id", threadID, "message_id", sent.ID, "err", perr)
		}
	}
	return nil
}

func (g *Gateway) handleCopilotReset(ctx context.Context, ic *ictx) error {
	msg, err := resetCopilotSessionByChannel(ctx, g.store, ic.channelID(), ic.userID())
	if err != nil {
		return err
	}
	return ic.reply(msg, true)
}

func (g *Gateway) handleCopilotClose(ctx context.Context, ic *ictx) error {
	msg, closedThreadID, err := closeCopilotSessionByChannel(ctx, g.store, ic.channelID(), ic.userID(), ic.guildID() != "")
	if err != nil {
		return err
	}
	// Reply to Discord BEFORE best-effort thread auto-archive so a slow REST
	// PATCH /channels/{id} cannot eat into Discord's 3-second response window.
	if err := ic.reply(msg, true); err != nil {
		return err
	}
	if closedThreadID != "" {
		g.scheduleEventThreadAutoArchive(ctx, closedThreadID)
	}
	return nil
}

func (g *Gateway) handleCopilotButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	log := logging.FromContext(ctx, g.logger())
	action, targetID, ok := parseCopilotButtonCustomID(data.CustomID())
	if !ok {
		return
	}
	switch action {
	case copilotActionApprove:
		g.handleCopilotPlanApprove(ctx, e, targetID)
		return
	case copilotActionCancel:
		g.handleCopilotPlanCancel(ctx, e, targetID)
		return
	}

	replyEphemeral := func(content string) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: content,
			Flags:   discord.MessageFlagEphemeral,
		})
	}

	guildID := componentGuildID(e)
	channelID := e.Channel().ID().String()
	msg, closedThreadID, err := executeCopilotButtonAction(
		ctx, g.store, g.allowsGuild, action, targetID,
		e.User().ID.String(), channelID, guildID,
	)
	if err != nil {
		log.Error("copilot button action failed", "action", action, "session_id", targetID, "err", err)
		replyEphemeral("Something went wrong. Please try again.")
		return
	}
	// Reply before best-effort thread auto-archive so the interaction ack stays
	// inside Discord's 3-second initial response window.
	replyEphemeral(msg)
	if closedThreadID != "" {
		g.scheduleEventThreadAutoArchive(ctx, closedThreadID)
	}
}

// copilotSessionStore is the narrow DB interface needed by copilot reset/close
// and incoming-message handlers so pure-Go unit tests can cover every branch
// without PostgreSQL.
type copilotSessionStore interface {
	GetCopilotSession(ctx context.Context, id uuid.UUID) (*db.CopilotSession, error)
	GetActiveCopilotSessionByChannel(ctx context.Context, channelID string) (*db.CopilotSession, error)
	ResetCopilotContext(ctx context.Context, sessionID uuid.UUID) (*db.CopilotSession, error)
	CloseCopilotSession(ctx context.Context, id uuid.UUID) error
	ReserveCopilotTurn(ctx context.Context, sessionID uuid.UUID, idleTTL time.Duration) (*db.CopilotSession, int, bool, error)
	RecordCopilotTurn(ctx context.Context, turn db.CopilotTurn) error
}

var _ copilotSessionStore = (*db.Store)(nil)

type copilotJobEnqueuer interface {
	Enqueue(ctx context.Context, jobType queue.JobType, payload any) error
}

var _ copilotJobEnqueuer = (*queue.Queue)(nil)

func resetCopilotSessionByChannel(ctx context.Context, store copilotSessionStore, channelID, userID string) (string, error) {
	sess, err := store.GetActiveCopilotSessionByChannel(ctx, channelID)
	if errors.Is(err, db.ErrNotFound) || sess == nil {
		return "No active copilot session in this channel.", nil
	}
	if err != nil {
		return "", fmt.Errorf("load active copilot session: %w", err)
	}
	if sess.UserID != userID {
		return "Only the user who started this copilot session can reset it.", nil
	}
	if _, err := store.ResetCopilotContext(ctx, sess.ID); err != nil {
		return "", fmt.Errorf("reset copilot context: %w", err)
	}
	return "✅ Context cleared — next message starts fresh.", nil
}

func closeCopilotSessionByChannel(ctx context.Context, store copilotSessionStore, channelID, userID string, inGuild bool) (msg string, autoArchiveThreadID string, err error) {
	sess, err := store.GetActiveCopilotSessionByChannel(ctx, channelID)
	if errors.Is(err, db.ErrNotFound) || sess == nil {
		return "No active copilot session in this channel.", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("load active copilot session: %w", err)
	}
	if sess.UserID != userID {
		return "Only the user who started this copilot session can close it.", "", nil
	}
	if err := store.CloseCopilotSession(ctx, sess.ID); err != nil {
		return "", "", fmt.Errorf("close copilot session: %w", err)
	}
	if inGuild {
		autoArchiveThreadID = sess.ChannelID
	}
	return "🔒 Copilot session closed.", autoArchiveThreadID, nil
}

func executeCopilotButtonAction(
	ctx context.Context,
	store copilotSessionStore,
	allowsGuild func(string) bool,
	action string,
	sessionID uuid.UUID,
	userID, channelID, guildID string,
) (msg string, autoArchiveThreadID string, err error) {
	sess, err := store.GetCopilotSession(ctx, sessionID)
	if errors.Is(err, db.ErrNotFound) || sess == nil {
		return "Copilot session not found.", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("load copilot session: %w", err)
	}
	if allowsGuild != nil && sess.GuildID != "" && !allowsGuild(sess.GuildID) {
		return "This bot is not configured for this server.", "", nil
	}
	if sess.ChannelID != channelID || (guildID != "" && sess.GuildID != guildID) {
		return "These controls only work inside their copilot session channel.", "", nil
	}
	if sess.UserID != userID {
		return "Only the user who started this copilot session can use these controls.", "", nil
	}
	if sess.Status != db.CopilotSessionActive {
		return "This copilot session is already closed.", "", nil
	}
	switch action {
	case copilotActionReset:
		if _, err := store.ResetCopilotContext(ctx, sess.ID); err != nil {
			return "", "", fmt.Errorf("reset copilot context: %w", err)
		}
		return "✅ Context cleared — next message starts fresh.", "", nil
	case copilotActionClose:
		if err := store.CloseCopilotSession(ctx, sess.ID); err != nil {
			return "", "", fmt.Errorf("close copilot session: %w", err)
		}
		if guildID != "" {
			autoArchiveThreadID = sess.ChannelID
		}
		return "🔒 Copilot session closed.", autoArchiveThreadID, nil
	default:
		return "Unknown copilot action.", "", nil
	}
}

// handleCopilotThreadMessage intercepts guild thread messages belonging to an
// active /copilot session and enqueues a worker job without blocking the
// gateway.
func (g *Gateway) handleCopilotThreadMessage(ctx context.Context, _ string, e *events.MessageCreate) bool {
	return g.handleCopilotIncoming(ctx, e)
}

// handleCopilotDMMessage intercepts Discord DM messages when the user has an
// active DM /copilot session in that DM channel, before stateless DM chat runs.
func (g *Gateway) handleCopilotDMMessage(ctx context.Context, e *events.MessageCreate) bool {
	return g.handleCopilotIncoming(ctx, e)
}

func (g *Gateway) handleCopilotIncoming(ctx context.Context, e *events.MessageCreate) bool {
	if g.store == nil || (!g.canRunInteractive() && g.queue == nil) || e == nil {
		return false
	}
	var sendTyping func()
	// When running in-process, dispatchCopilotTurn starts the 8s typing
	// heartbeat immediately, so we skip the one-shot SendTyping here to avoid
	// duplicate t=0 typing requests. Keep the one-shot indicator when falling
	// back directly to the Redis queue.
	if !g.canRunInteractive() {
		sendTyping = func() {
			if e.Client() != nil {
				_ = e.Client().Rest.SendTyping(e.ChannelID)
			}
		}
	}
	return handleCopilotMessageCore(
		ctx,
		g.store,
		copilotTurnDispatcher{g: g},
		g.allowsGuild,
		sendTyping,
		e.ChannelID.String(),
		e.Message.Author.ID.String(),
		e.Message.Author.Bot,
		e.Message.Content,
		logging.FromContext(ctx, g.logger()),
	)
}

type copilotTurnDispatcher struct {
	g *Gateway
}

func (d copilotTurnDispatcher) Enqueue(ctx context.Context, _ queue.JobType, payload any) error {
	p, ok := payload.(queue.CopilotTurnPayload)
	if !ok {
		return fmt.Errorf("unexpected copilot turn payload type %T", payload)
	}
	return d.g.dispatchCopilotTurn(ctx, p)
}

type copilotLogger interface {
	Error(msg string, args ...any)
}

func handleCopilotMessageCore(
	ctx context.Context,
	store copilotSessionStore,
	enq copilotJobEnqueuer,
	allowsGuild func(string) bool,
	sendTyping func(),
	channelID, authorID string,
	authorBot bool,
	rawContent string,
	log copilotLogger,
) bool {
	sess, err := store.GetActiveCopilotSessionByChannel(ctx, channelID)
	if err != nil || sess == nil {
		return false
	}
	if allowsGuild != nil && sess.GuildID != "" && !allowsGuild(sess.GuildID) {
		return false
	}
	// Once we know this channel hosts an active copilot session, claim the
	// message so bots, non-owners, and empty messages never fall through to
	// stateless @mention / DM chat.
	if authorBot || authorID != sess.UserID {
		return true
	}

	content := strings.TrimSpace(rawContent)
	if content == "" {
		return true
	}
	if utf8.RuneCountInString(content) > copilot.MaxUserInputRunes {
		content = string([]rune(content)[:copilot.MaxUserInputRunes])
	}

	_, nextSeq, autoReset, err := store.ReserveCopilotTurn(ctx, sess.ID, copilot.IdleResetTTL)
	if err != nil {
		if log != nil {
			log.Error("reserve copilot turn failed", "session_id", sess.ID, "err", err)
		}
		return true
	}
	if err := store.RecordCopilotTurn(ctx, db.CopilotTurn{
		SessionID: sess.ID,
		TurnSeq:   nextSeq,
		Role:      db.CopilotTurnRoleUser,
		Content:   content,
	}); err != nil {
		if log != nil {
			log.Error("record copilot user turn failed", "session_id", sess.ID, "turn_seq", nextSeq, "err", err)
		}
		return true
	}

	if sendTyping != nil {
		sendTyping()
	}

	if err := enq.Enqueue(ctx, queue.JobCopilotTurn, queue.CopilotTurnPayload{
		SessionID: sess.ID,
		GuildID:   sess.GuildID,
		ChannelID: sess.ChannelID,
		UserID:    sess.UserID,
		TurnSeq:   nextSeq,
		AutoReset: autoReset,
	}); err != nil && log != nil {
		log.Error("enqueue copilot_turn failed", "session_id", sess.ID, "turn_seq", nextSeq, "err", err)
	}
	return true
}
