package gateway

import (
	"context"
	"fmt"
	"strings"

	"github.com/disgoorg/disgo/discord"
)

// handleHelp renders usage help generated directly from the registered command
// definitions, so it always reflects the real command surface (no drift). With
// no argument it lists every command; with `command:<name>` it details one.
func (g *Gateway) handleHelp(_ context.Context, ic *ictx) error {
	want := strings.TrimSpace(strings.ToLower(ic.optString("command")))
	var e discord.Embed
	if want != "" {
		e = commandDetailEmbed(want)
	} else {
		e = commandListEmbed()
	}
	return ic.replyEmbedEphemeral(e)
}

const helpColor = colorViolet

// isSubcommand reports whether an option is a subcommand (or subcommand group).
func isSubcommand(o discord.ApplicationCommandOption) bool {
	return o.Type() == discord.ApplicationCommandOptionTypeSubCommand ||
		o.Type() == discord.ApplicationCommandOptionTypeSubCommandGroup
}

// subOptions returns the child options of a subcommand option, or nil.
func subOptions(o discord.ApplicationCommandOption) []discord.ApplicationCommandOption {
	switch s := o.(type) {
	case discord.ApplicationCommandOptionSubCommand:
		return s.Options
	case discord.ApplicationCommandOptionSubCommandGroup:
		out := make([]discord.ApplicationCommandOption, 0, len(s.Options))
		for _, sub := range s.Options {
			out = append(out, sub)
		}
		return out
	}
	return nil
}

// optionRequired reports whether a (non-subcommand) option is required.
func optionRequired(o discord.ApplicationCommandOption) bool {
	switch v := o.(type) {
	case discord.ApplicationCommandOptionString:
		return v.Required
	case discord.ApplicationCommandOptionInt:
		return v.Required
	case discord.ApplicationCommandOptionBool:
		return v.Required
	case discord.ApplicationCommandOptionChannel:
		return v.Required
	case discord.ApplicationCommandOptionUser:
		return v.Required
	case discord.ApplicationCommandOptionRole:
		return v.Required
	case discord.ApplicationCommandOptionAttachment:
		return v.Required
	}
	return false
}

// optionChoiceNames returns the fixed choice labels for an option, if any.
func optionChoiceNames(o discord.ApplicationCommandOption) []string {
	switch v := o.(type) {
	case discord.ApplicationCommandOptionString:
		names := make([]string, 0, len(v.Choices))
		for _, c := range v.Choices {
			names = append(names, c.Name)
		}
		return names
	case discord.ApplicationCommandOptionInt:
		names := make([]string, 0, len(v.Choices))
		for _, c := range v.Choices {
			names = append(names, c.Name)
		}
		return names
	}
	return nil
}

// helpCategory groups slash commands into compact overview sections so /help
// stays well below Discord's 25-field embed limit even as commands grow.
type helpCategory struct {
	name     string
	commands []string
}

var helpCategories = []helpCategory{
	{
		name:     "Campaign & Setup",
		commands: []string{"campaign", "campaign-config", "notes-channel", "remind", "dm-server"},
	},
	{
		name:     "Session & Recording",
		commands: []string{"session", "review-session", "reindex"},
	},
	{
		name:     "Characters & World",
		commands: []string{"character", "world", "clock", "meter"},
	},
	{
		name:     "Lore, Recap & AI",
		commands: []string{"copilot", "recap", "prep", "ask", "search", "lore", "art", "portrait"},
	},
	{
		name:     "Between-Session Async",
		commands: []string{"event", "shop", "drops", "drop", "broadcast"},
	},
	{
		name:     "Utilities",
		commands: []string{"roll", "feedback", "help"},
	},
}

// commandListEmbed builds the categorized overview: one field per category,
// listing every registered command with a compact one-line summary so /help
// never exceeds Discord's 25-field embed limit or silently drops commands.
func commandListEmbed() discord.Embed {
	e := discord.Embed{
		Title:       "📖 DnD Bot — Commands",
		Color:       helpColor,
		Description: "Type `/help command:<name>` for a command's full options. Discord's slash-command picker also shows each option as you type.\n**Chat:** **@mention** me in a channel or **DM** me to chat about your campaign (use `/dm-server` if you share multiple servers).",
	}

	defs := allCommandDefs()
	byName := make(map[string]discord.SlashCommandCreate, len(defs))
	for _, c := range defs {
		byName[c.Name] = c
	}

	seen := make(map[string]bool, len(defs))
	for _, cat := range helpCategories {
		var lines []string
		for _, name := range cat.commands {
			c, ok := byName[name]
			if !ok {
				continue
			}
			seen[name] = true
			lines = append(lines, commandOverviewLine(c))
		}
		if len(lines) > 0 {
			e.Fields = append(e.Fields, discord.EmbedField{
				Name:   cat.name,
				Value:  clampField(strings.Join(lines, "\n")),
				Inline: boolPtr(false),
			})
		}
	}

	// Fallback bucket so a newly-added command is never silently omitted from /help.
	var uncategorized []string
	for _, c := range defs {
		if !seen[c.Name] {
			uncategorized = append(uncategorized, commandOverviewLine(c))
		}
	}
	if len(uncategorized) > 0 {
		e.Fields = append(e.Fields, discord.EmbedField{
			Name:   "Other",
			Value:  clampField(strings.Join(uncategorized, "\n")),
			Inline: boolPtr(false),
		})
	}

	// Budget fields against the embed's 6000-char total so adding commands
	// cannot silently break /help.
	e.Fields = fitEmbedFields(len([]rune(e.Title))+len([]rune(e.Description)), e.Fields)
	return e
}

// commandOverviewLine renders one compact bullet line for a command inside a
// category field on the /help overview.
func commandOverviewLine(c discord.SlashCommandCreate) string {
	var subs []string
	for _, o := range c.Options {
		if isSubcommand(o) {
			subs = append(subs, "`"+o.OptionName()+"`")
		}
	}
	if len(subs) > 0 {
		return fmt.Sprintf("• **/%s** (%s) — %s", c.Name, strings.Join(subs, ", "), c.Description)
	}
	return fmt.Sprintf("• **/%s** — %s", c.Name, c.Description)
}

// commandDetailEmbed builds the full breakdown for a single command.
func commandDetailEmbed(name string) discord.Embed {
	var cmd *discord.SlashCommandCreate
	for _, c := range allCommandDefs() {
		if c.Name == name {
			cc := c
			cmd = &cc
			break
		}
	}
	if cmd == nil {
		return discord.Embed{
			Title:       "Unknown command",
			Color:       helpColor,
			Description: fmt.Sprintf("No command named `%s`. Run `/help` to see them all.", name),
		}
	}

	e := discord.Embed{
		Title:       "/" + cmd.Name,
		Color:       helpColor,
		Description: cmd.Description,
	}

	// Subcommands each get their own field listing their options; flat commands
	// get a single Options field.
	hasSub := false
	for _, o := range cmd.Options {
		if isSubcommand(o) {
			hasSub = true
			e.Fields = append(e.Fields, discord.EmbedField{
				Name:  fmt.Sprintf("/%s %s", cmd.Name, o.OptionName()),
				Value: clampField(subcommandDetail(o)),
			})
		}
	}
	if !hasSub {
		if body := optionsDetail(cmd.Options); body != "" {
			e.Fields = append(e.Fields, discord.EmbedField{Name: "Options", Value: clampField(body)})
		} else {
			e.Description += "\n\n_No options._"
		}
	}
	return e
}

// subcommandDetail renders a subcommand's description and its options.
func subcommandDetail(sub discord.ApplicationCommandOption) string {
	var b strings.Builder
	if sub.OptionDescription() != "" {
		b.WriteString(sub.OptionDescription())
		b.WriteString("\n")
	}
	if body := optionsDetail(subOptions(sub)); body != "" {
		b.WriteString(body)
	} else {
		b.WriteString("_No options._")
	}
	return b.String()
}

// optionsDetail renders one bullet per (non-subcommand) option with its type,
// required marker, description, and any fixed choices.
func optionsDetail(opts []discord.ApplicationCommandOption) string {
	var lines []string
	for _, o := range opts {
		if isSubcommand(o) {
			continue
		}
		req := "optional"
		if optionRequired(o) {
			req = "**required**"
		}
		line := fmt.Sprintf("• `%s` (%s, %s) — %s", o.OptionName(), optionTypeName(o.Type()), req, o.OptionDescription())
		if names := optionChoiceNames(o); len(names) > 0 {
			line += " [" + strings.Join(names, ", ") + "]"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// optionTypeName maps a Discord option type to a friendly label.
func optionTypeName(t discord.ApplicationCommandOptionType) string {
	switch t {
	case discord.ApplicationCommandOptionTypeString:
		return "text"
	case discord.ApplicationCommandOptionTypeInt:
		return "number"
	case discord.ApplicationCommandOptionTypeBool:
		return "yes/no"
	case discord.ApplicationCommandOptionTypeChannel:
		return "channel"
	case discord.ApplicationCommandOptionTypeUser:
		return "user"
	case discord.ApplicationCommandOptionTypeRole:
		return "role"
	case discord.ApplicationCommandOptionTypeAttachment:
		return "file"
	default:
		return "value"
	}
}

// clampField keeps a field value within Discord's 1024-char field limit,
// breaking on a word boundary. An empty value is replaced with a placeholder
// because Discord rejects empty field values.
func clampField(s string) string {
	return truncateForField(s)
}

// boolPtr returns a pointer to b (for discord.EmbedField.Inline).
func boolPtr(b bool) *bool { return &b }

// helpCommandNames returns the top-level command names, for /help autocomplete.
func helpCommandNames() []string {
	defs := allCommandDefs()
	names := make([]string, 0, len(defs))
	for _, c := range defs {
		names = append(names, c.Name)
	}
	return names
}
