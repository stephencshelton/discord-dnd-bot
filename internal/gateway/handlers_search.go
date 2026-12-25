package gateway

import (
	"context"
	"fmt"
	"strings"

	"github.com/disgoorg/disgo/discord"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// handleSearch searches the active campaign's completed session memory without
// consuming an AI quota. Results are snippets so the command stays useful in a
// live session and does not dump private transcripts into a channel.
func (g *Gateway) handleSearch(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	query := strings.TrimSpace(ic.optString("query"))
	if query == "" {
		return ic.reply("Give me a word or phrase to search for.", true)
	}
	campaign, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	results, err := g.store.SearchSessions(ctx, campaign.ID, query, 8)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		return ic.reply(fmt.Sprintf("I couldn't find `%s` in this campaign's completed sessions.", query), true)
	}

	return ic.replyEmbed(searchResultsEmbed(results))
}

// searchResultsEmbed builds the /search embed. Discord does not reliably render
// <t:...> timestamp markup inside EmbedField.Name, so the field name uses a
// plain UTC date while the localized timestamp leads the field value.
func searchResultsEmbed(results []db.SessionSearchResult) discord.Embed {
	fields := make([]discord.EmbedField, 0, len(results))
	for _, result := range results {
		unix := result.StartedAt.Unix()
		fields = append(fields, discord.EmbedField{
			Name: fmt.Sprintf("Session · %s", result.StartedAt.UTC().Format("2006-01-02")),
			// Field values cap at 1024 (not the 4096 an embed DESCRIPTION allows),
			// and the whole embed caps at 6000 — so the snippets are budgeted
			// together by fitEmbedFields rather than trimmed independently.
			Value:  fmt.Sprintf("<t:%d:d> (<t:%d:R>)\n%s", unix, unix, result.Snippet),
			Inline: boolPtr(false),
		})
	}
	const title = "Campaign memory"
	return discord.Embed{
		Title:  title,
		Color:  colorSky,
		Fields: fitEmbedFields(len(title), fields),
	}
}
