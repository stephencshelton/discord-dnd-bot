package gateway

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"

	"github.com/stephencshelton/discord-dnd-bot/internal/dice"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
)

const (
	// rollComponentPrefix namespaces /roll button custom IDs ("roll:reroll:...").
	rollComponentPrefix = "roll"

	// rollRerollPrefix is the full prefix for Re-roll buttons.
	rollRerollPrefix = rollComponentPrefix + ":reroll:"

	// maxRollCustomIDBytes is Discord's hard 100-byte limit on component
	// custom_id values. When an expression + reason exceeds this budget, the
	// Re-roll button is omitted cleanly rather than failing the interaction.
	maxRollCustomIDBytes = 100
)

// handleRoll evaluates standard dice notation (e.g. "2d6+3", "d20", "4d6kh3")
// and posts the result. It is free (no AI, no quota) so it stays instant and
// unlimited — the most-used action at a live table.
func (g *Gateway) handleRoll(_ context.Context, ic *ictx) error {
	expr := strings.TrimSpace(ic.optString("dice"))
	if expr == "" {
		expr = "1d20"
	}
	res, err := dice.Roll(expr)
	if err != nil {
		return ic.reply(fmt.Sprintf("🎲 I couldn't read `%s`: %s\nTry `2d6+3`, `d20`, or `4d6kh3`.", expr, err.Error()), true)
	}

	reason := strings.TrimSpace(ic.optString("reason"))
	secret := ic.optBool("secret")
	embed := buildRollEmbed(res, reason, ic.displayName())
	comps := rollRerollComponents(expr, reason)
	return ic.replyEmbedComponents(embed, comps, secret)
}

// handleRollButton re-evaluates the dice expression encoded in a Re-roll
// button's custom ID and replies with the same visibility (ephemeral if clicked
// from an ephemeral secret roll, public otherwise).
func (g *Gateway) handleRollButton(_ context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	expr, reason, ok := parseRollRerollCustomID(data.CustomID())
	if !ok {
		return
	}
	ephemeral := e.Message.Flags.Has(discord.MessageFlagEphemeral)
	res, err := dice.Roll(expr)
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("🎲 I couldn't re-roll `%s`: %s", expr, err.Error()),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	embed := buildRollEmbed(res, reason, componentDisplayName(e))
	comps := rollRerollComponents(expr, reason)
	_ = e.CreateMessage(discord.MessageCreate{
		Embeds:     []discord.Embed{embed},
		Components: comps,
		Flags:      ephemeralFlags(ephemeral),
	})
}

// buildRollEmbed formats a dice.Result into a Discord embed, highlighting a
// natural 20 in amber gold and a natural 1 in crimson when rolling a single d20.
func buildRollEmbed(res *dice.Result, reason, rollerName string) discord.Embed {
	title := "🎲 Roll"
	if reason != "" {
		title = discordfmt.Truncate("🎲 "+reason, maxEmbedTitleRunes)
	}
	color := colorGreen
	badge := ""
	if nat, ok := singleD20Natural(res); ok {
		switch nat {
		case 20:
			color = colorAmber
			badge = "🌟 Critical!"
		case 1:
			color = colorCrimson
			badge = "💀 Fumble!"
		}
	}
	header := fmt.Sprintf("**%d**\n", res.Total)
	if badge != "" {
		header = fmt.Sprintf("**%d** — %s\n", res.Total, badge)
	}
	// Reserve room for the header line and the enclosing backticks so a large
	// roll (e.g. 10x 100d1000) never breaches Discord's 4096-char description
	// cap or drops its closing backtick.
	detailBudget := discordfmt.EmbedDescriptionLimit - utf8.RuneCountInString(header) - 2
	if detailBudget < 0 {
		detailBudget = 0
	}
	detail := discordfmt.Truncate(res.Detail, detailBudget)
	return discord.Embed{
		Title:       title,
		Description: header + "`" + detail + "`",
		Color:       color,
		Footer:      &discord.EmbedFooter{Text: fmt.Sprintf("rolled by %s", rollerName)},
	}
}

// singleD20Natural returns the natural die face and true when res contains
// exactly one dice term representing a single positive d20 (e.g. "d20", "1d20",
// "1d20+5", "d20-2"). Flat modifiers are ignored; multi-die or non-d20 rolls
// return (0, false).
func singleD20Natural(res *dice.Result) (int, bool) {
	if res == nil {
		return 0, false
	}
	var d20Term *dice.Term
	for i := range res.Terms {
		t := &res.Terms[i]
		if len(t.Rolls) == 0 {
			continue
		}
		if d20Term != nil {
			// More than one dice term (e.g. 1d20+1d4) is not a single d20 roll.
			return 0, false
		}
		d20Term = t
	}
	if d20Term == nil || len(d20Term.Rolls) != 1 || d20Term.Value <= 0 {
		return 0, false
	}
	if d20Term.Text != "d20" && d20Term.Text != "1d20" {
		return 0, false
	}
	return d20Term.Rolls[0], true
}

// encodeRollRerollCustomID encodes expr and optional reason into a component
// custom ID ("roll:reroll:<expr>" or "roll:reroll:<expr>:<reason>"). Because
// valid dice expressions never contain ':', splitting on the first ':' after
// the prefix is unambiguous even when reason contains colons. Returns ("", false)
// if expr is empty or the resulting ID exceeds Discord's 100-byte cap.
func encodeRollRerollCustomID(expr, reason string) (string, bool) {
	expr = strings.TrimSpace(expr)
	reason = strings.TrimSpace(reason)
	if expr == "" || strings.Contains(expr, ":") {
		return "", false
	}
	id := rollRerollPrefix + expr
	if reason != "" {
		id += ":" + reason
	}
	if len(id) > maxRollCustomIDBytes {
		return "", false
	}
	return id, true
}

// parseRollRerollCustomID decodes a custom ID created by encodeRollRerollCustomID.
func parseRollRerollCustomID(id string) (expr, reason string, ok bool) {
	if len(id) > maxRollCustomIDBytes || !strings.HasPrefix(id, rollRerollPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(id, rollRerollPrefix)
	rawExpr, rawReason, _ := strings.Cut(rest, ":")
	expr = strings.TrimSpace(rawExpr)
	if expr == "" {
		return "", "", false
	}
	return expr, strings.TrimSpace(rawReason), true
}

func rollRerollComponents(expr, reason string) []discord.LayoutComponent {
	id, ok := encodeRollRerollCustomID(expr, reason)
	if !ok {
		return nil
	}
	return []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewSecondaryButton("🎲 Re-roll", id),
		),
	}
}
