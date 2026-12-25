package gateway

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
)

// onMessageCreate powers conversational chat: @mentions in a guild, and DMs to
// the bot. Both route through the chat model with the active campaign as context.
//
// Runs on its own goroutine: disgo dispatches events synchronously while
// holding its event-listener mutex, and this handler can block for seconds on
// the AI call. Blocking the dispatch loop would stall all other gateway events
// (including voice), so we hand off immediately. handleMessageCreate has its own
// panic recovery.
func (g *Gateway) onMessageCreate(e *events.MessageCreate) {
	go g.handleMessageCreate(e)
}

func (g *Gateway) handleMessageCreate(e *events.MessageCreate) {
	msg := e.Message
	if msg.Author.Bot {
		return
	}
	authorID := msg.Author.ID.String()
	channelID := msg.ChannelID

	// Recover so a panic while handling one message can't crash the gateway.
	defer func() {
		if r := recover(); r != nil {
			metrics.PanicsRecovered.WithLabelValues("message").Inc()
			g.logger().Error("message handler panicked; recovered",
				"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()),
				"user", authorID, "channel", channelID.String())
		}
	}()

	// A plain message (@mention or DM) has no interaction-response window to
	// protect, and this path ends in a chat completion, so it gets the same
	// budget as a deferred command rather than interactionTimeout.
	ctx, cancel := context.WithTimeout(context.Background(), g.deferredTimeout())
	defer cancel()
	corrID := logging.NewCorrelationID()
	baseLog := g.logger()
	msgLog := baseLog.With(logging.CorrelationIDField, corrID, "user", authorID, "channel", channelID.String())
	ctx = logging.WithLogger(logging.WithCorrelationID(ctx, baseLog, corrID), msgLog)

	isDM := e.GuildID == nil
	var guildID string
	if isDM {
		// Active DM /copilot sessions take precedence over stateless DM chat.
		if g.handleCopilotDMMessage(ctx, e) {
			return
		}
		var allowed bool
		guildID, allowed = g.directMessageGuildID(ctx, authorID)
		if !allowed {
			reason := g.dmRejectReason(authorID)
			g.log.Debug("ignoring DM", "user", authorID, "reason", reason)
			if len(g.sharedGuildIDs(authorID)) > 1 {
				g.sendReply(e, "You're in more than one of my servers, so I don't know which campaign to use here. Run `/dm-server` in this DM to pick one (and to switch later).")
			}
			return
		}
	} else if !g.allowsGuild(e.GuildID.String()) {
		return
	} else {
		guildID = e.GuildID.String()
	}

	// Give registered thread-message handlers (e.g. active async persona
	// threads and guild /copilot threads) first crack at guild thread messages
	// before requiring an @mention. Checking disgo's channel cache first skips
	// both Postgres lookups on every non-bot message in normal guild channels
	// (#general, etc.), while failing open on a cache miss so no thread message
	// is ever dropped.
	if !isDM && g.router != nil && mayHostGuildThreadWorkflow(e) && g.router.dispatchThreadMessage(ctx, guildID, e) {
		return
	}

	// Self ID is populated after Ready; guard against an early message.
	self, ok := e.Client().Caches.SelfUser()
	if !ok {
		return
	}
	selfID := self.ID

	mentioned := false
	for _, u := range msg.Mentions {
		if u.ID == selfID {
			mentioned = true
			break
		}
	}
	if !isDM && !mentioned {
		return
	}

	content := stripMention(msg.Content, selfID)
	if strings.TrimSpace(content) == "" {
		content = "Say hello and briefly explain what you can do."
	}

	_ = e.Client().Rest.SendTyping(channelID)

	sys := prompts.LoreSystem
	userMsg := content
	if guildID != "" {
		msgChannelID := ""
		parentChannelID := ""
		if !isDM {
			msgChannelID = channelID.String()
			if ch, ok := e.Client().Caches.Channel(channelID); ok {
				parentChannelID = threadParentChannelID(ch)
			}
		}
		if camp, err := g.resolveCampaignForChannel(ctx, guildID, msgChannelID, parentChannelID); err == nil {
			characters, knownEntities := g.nameRoster(ctx, camp.ID)
			userMsg = prompts.LoreUser(camp.Name, camp.System, camp.Premise, content, characters, knownEntities)
		}
	}

	start := time.Now()
	answer, truncated, err := g.chat(ctx, "mention", g.cfg.LiteLLM.ChatModel, []litellm.Message{
		{Role: "system", Content: sys},
		{Role: "user", Content: userMsg},
	}, g.cfg.LiteLLM.ChatTokens())
	metrics.CommandDuration.WithLabelValues("chat").Observe(time.Since(start).Seconds())
	if err != nil {
		g.log.Error("chat failed", "err", err, "user", authorID, "channel", channelID.String())
		g.sendReply(e, "Sorry, I couldn't answer that right now.")
		return
	}
	g.sendReply(e, truncateForDiscord(markTruncated(answer, truncated)))
}

// mayHostGuildThreadWorkflow reports whether a guild message's channel could
// host a thread-bound workflow (async persona thread or guild /copilot thread).
//
// When disgo's channel cache knows the channel and it is NOT a thread (e.g.
// #general or #memes), we return false so handleMessageCreate skips both
// GetActiveAsyncEventByThread and GetActiveCopilotSessionByChannel (0 Postgres
// queries on ordinary guild chatter). On a cache miss (or nil client in tests),
// it fails open so an active thread message is never silently missed.
func mayHostGuildThreadWorkflow(e *events.MessageCreate) bool {
	if e == nil || e.GenericEvent == nil {
		return true
	}
	client := e.Client()
	if client == nil || client.Caches == nil {
		return true
	}
	ch, ok := client.Caches.Channel(e.ChannelID)
	if !ok || ch == nil {
		return true
	}
	return isThreadChannelType(ch.Type())
}

// sendReply posts a reply referencing the triggering message, falling back to a
// plain message if the referenced-reply send fails (e.g. in DMs).
func (g *Gateway) sendReply(e *events.MessageCreate, content string) {
	msgID := e.MessageID
	ref := &discord.MessageReference{MessageID: &msgID}
	if _, err := e.Client().Rest.CreateMessage(e.ChannelID, discord.MessageCreate{
		Content:          content,
		MessageReference: ref,
	}); err != nil {
		_, _ = e.Client().Rest.CreateMessage(e.ChannelID, discord.MessageCreate{Content: content})
	}
}

// stripMention removes a leading <@id> / <@!id> mention from message content.
func stripMention(content string, botID snowflake.ID) string {
	id := botID.String()
	content = strings.ReplaceAll(content, "<@"+id+">", "")
	content = strings.ReplaceAll(content, "<@!"+id+">", "")
	return strings.TrimSpace(content)
}
