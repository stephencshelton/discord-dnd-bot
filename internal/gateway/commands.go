package gateway

import (
	"fmt"
	"log/slog"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/stephencshelton/discord-dnd-bot/internal/copilot"
)

// commandSpec pairs a command definition with whether it can be used in DMs.
// DM-capable commands are registered GLOBALLY (with DM interaction contexts) so
// they work in both servers and DMs without appearing twice; guild-only commands
// are registered per guild.
type commandSpec struct {
	def discord.SlashCommandCreate
	dm  bool
}

// guildContexts restricts a command to guilds only.
var guildContexts = []discord.InteractionContextType{discord.InteractionContextTypeGuild}

// dmContexts allows a command in guilds, bot DMs, and group DMs (DM-capable).
var dmContexts = []discord.InteractionContextType{
	discord.InteractionContextTypeGuild,
	discord.InteractionContextTypeBotDM,
	discord.InteractionContextTypePrivateChannel,
}

// commandDefs returns the guild-scoped command definitions (guild-only commands),
// with guild-only interaction contexts.
func commandDefs() []discord.ApplicationCommandCreate {
	var out []discord.ApplicationCommandCreate
	for _, sp := range allCommandSpecs() {
		if !sp.dm {
			def := sp.def
			def.Contexts = guildContexts
			out = append(out, def)
		}
	}
	return out
}

// globalCommandDefs returns the globally-registered commands (DM-capable). A
// global command with DM interaction contexts is available in both servers and
// DMs, which is why the DM-capable set lives here rather than being duplicated
// per guild. Global commands can take up to ~1h to propagate after a change.
func globalCommandDefs() []discord.ApplicationCommandCreate {
	var out []discord.ApplicationCommandCreate
	for _, sp := range allCommandSpecs() {
		if sp.dm {
			def := sp.def
			def.Contexts = dmContexts
			out = append(out, def)
		}
	}
	return out
}

// dmCapableCommands returns the set of command names usable in DMs.
func dmCapableCommands() map[string]struct{} {
	m := make(map[string]struct{})
	for _, sp := range allCommandSpecs() {
		if sp.dm {
			m[sp.def.Name] = struct{}{}
		}
	}
	return m
}

// allCommandDefs returns every command definition (guild-only and DM-capable),
// for surfaces that must list them all, like /help.
func allCommandDefs() []discord.SlashCommandCreate {
	specs := allCommandSpecs()
	out := make([]discord.SlashCommandCreate, 0, len(specs))
	for _, sp := range specs {
		out = append(out, sp.def)
	}
	return out
}

// allCommandSpecs is the single source of truth for every slash command and
// whether it is DM-capable.
func allCommandSpecs() []commandSpec {
	return []commandSpec{
		{dm: true, def: discord.SlashCommandCreate{
			Name:        "campaign",
			Description: "Manage campaigns (stories)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "create",
					Description: "Create a new campaign",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "name", Description: "Campaign name", Required: true},
						discord.ApplicationCommandOptionString{Name: "system", Description: "Game system (e.g. D&D 5e)"},
						discord.ApplicationCommandOptionString{Name: "premise", Description: "One-line premise"},
					},
				},
				discord.ApplicationCommandOptionSubCommand{Name: "list", Description: "List campaigns"},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "activate",
					Description: "Set the active campaign",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "name", Description: "Campaign name", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "bind",
					Description: "Bind this channel to a campaign (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "name", Description: "Campaign name", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "unbind",
					Description: "Unbind this channel so it uses the server's active campaign (requires Manage Server)",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "archive",
					Description: "Archive a campaign",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "name", Description: "Campaign name", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "delete",
					Description: "Permanently delete a campaign and all its sessions, notes, and audio",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "name", Description: "Campaign name", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionString{Name: "confirm", Description: "Type the campaign name again to confirm deletion", Required: true},
					},
				},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "campaign-config",
			Description: "Inspect or update the active campaign's configuration pack",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "show",
					Description: "Browse the active campaign's configuration pack interactively",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "export",
					Description: "Download the active campaign's configuration pack as a JSON file",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "import",
					Description: "Import a JSON campaign configuration pack (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionAttachment{
							Name:        "file",
							Description: "JSON campaign pack file (max 64 KiB)",
							Required:    true,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "toggle-module",
					Description: "Enable or disable an optional campaign module (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:         "module",
							Description:  "Module key (e.g. downtime, audit_log)",
							Required:     true,
							Autocomplete: true,
						},
						discord.ApplicationCommandOptionBool{
							Name:        "enabled",
							Description: "Whether the module should be enabled",
							Required:    true,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "set-approval",
					Description: "Set the approval mode for a proposal or action kind (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:         "kind",
							Description:  "Proposal or action kind (e.g. create_entity, update_entity)",
							Required:     true,
							Autocomplete: true,
						},
						discord.ApplicationCommandOptionString{
							Name:        "mode",
							Description: "Approval mode",
							Required:    true,
							Choices:     approvalModeChoices(),
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "edit-persona",
					Description: "Create or edit a campaign persona via a form (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:         "key",
							Description:  "Existing persona key to edit (leave blank to add a new persona)",
							Required:     false,
							Autocomplete: true,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "edit-prompts",
					Description: "Edit campaign prompt tuning fields via a form (requires Manage Server)",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "edit-broadcast",
					Description: "Edit in-world broadcast settings via a form (requires Manage Server)",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "edit-event",
					Description: "Create or edit an event's basic settings via a form (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:         "key",
							Description:  "Event key slug (existing to edit, or a new slug to create)",
							Required:     true,
							Autocomplete: true,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "edit-event-outcomes",
					Description: "Edit an existing event's outcomes and check settings (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:         "key",
							Description:  "Existing event key to edit outcomes for",
							Required:     true,
							Autocomplete: true,
						},
					},
				},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "character",
			Description: "Manage player characters",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{Name: "add", Description: "Add or update your character (opens a form)"},
				discord.ApplicationCommandOptionSubCommand{Name: "edit", Description: "Edit your character (opens a pre-filled form)"},
				discord.ApplicationCommandOptionSubCommand{Name: "list", Description: "List characters in the active campaign"},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "show",
					Description: "Show a character sheet in full, including recorded deeds (read-only)",
					Options: []discord.ApplicationCommandOption{
						// Optional: defaults to the caller's own character.
						discord.ApplicationCommandOptionString{Name: "name", Description: "Whose character (default: yours)", Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "active",
					Description: "Switch your active VTT character for this campaign",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "character", Description: "Your linked VTT character", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "delete",
					Description: "Delete a character",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "name", Description: "Character name", Required: true, Autocomplete: true},
					},
				},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "world",
			Description: "Manage worldbuilding entries (NPCs, locations, factions, quests, story hooks)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "add",
					Description: "Add to a world entry (opens a form; adds detail, never overwrites)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "kind", Description: "Type of entry", Required: true, Choices: worldKindChoices()},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "edit",
					Description: "Edit a world entry (opens a pre-filled form; replaces its fields)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "kind", Description: "Type of entry", Required: true, Choices: worldKindChoices()},
						discord.ApplicationCommandOptionString{Name: "name", Description: "Which entry to edit", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "List world entries",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "kind", Description: "Filter by type", Choices: worldKindChoices()},
					},
				},
				// show is the READ-ONLY counterpart to list: list is an index (rows are
				// abbreviated), so there has to be a way to read one entry in full.
				// Without it the only way to see everything was /world edit, i.e. opening
				// a write form just to look — which risks overwriting the entry.
				discord.ApplicationCommandOptionSubCommand{
					Name:        "show",
					Description: "Show a world entry in full (read-only)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "name", Description: "Which entry to show", Required: true, Autocomplete: true},
						// kind is OPTIONAL here (unlike edit/delete): you usually recall the
						// name, not the category. It only disambiguates a name reused across
						// kinds.
						discord.ApplicationCommandOptionString{Name: "kind", Description: "Only needed if the same name exists as more than one type", Choices: worldKindChoices()},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "delete",
					Description: "Delete a world entry",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "kind", Description: "Type of entry", Required: true, Choices: worldKindChoices()},
						discord.ApplicationCommandOptionString{Name: "name", Description: "Which entry to delete", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "tick",
					Description: "Advance off-screen campaign fronts (DM / Manage Server only)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "front",
							Description: "Specific front key to tick (omit to tick all active fronts)",
						},
					},
				},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "session",
			Description: "Record a game session and generate AI notes",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{Name: "start", Description: "Join your voice channel and start recording"},
				discord.ApplicationCommandOptionSubCommand{Name: "stop", Description: "Stop recording and generate session notes"},
				discord.ApplicationCommandOptionSubCommand{Name: "status", Description: "Show the current/last session status"},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "List recent sessions and their status",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "status",
							Description: "Filter by status (default: failed)",
							Choices: []discord.ApplicationCommandOptionChoiceString{
								{Name: "failed", Value: "failed"},
								{Name: "processing", Value: "processing"},
								{Name: "recording", Value: "recording"},
								{Name: "complete", Value: "complete"},
							},
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "requeue",
					Description: "Re-run transcription/notes for a session",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "session_id", Description: "Session ID from /session list", Required: true, Autocomplete: true},
						// Re-running only the extraction step is cheap (the transcript and
						// notes already exist), whereas a full requeue re-transcribes hours
						// of audio. Worth its own switch so recovering missing
						// /review-session proposals doesn't cost a whole transcription.
						discord.ApplicationCommandOptionBool{
							Name:        "proposals_only",
							Description: "Only re-derive /review-session proposals (keeps the existing transcript and notes)",
						},
					},
				},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "roll",
			Description: "Roll dice, e.g. 2d6+3, d20, or 4d6kh3",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "dice", Description: "Dice notation (default 1d20)"},
				discord.ApplicationCommandOptionString{Name: "reason", Description: "What's this roll for? (optional)"},
				discord.ApplicationCommandOptionBool{Name: "secret", Description: "Hide the roll result from other players (ephemeral)"},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "lore",
			Description: "Ask the AI for worldbuilding help",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "prompt", Description: "What do you want?", Required: true},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "recap",
			Description: "Generate a 'previously on' recap from recent sessions",
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "prep",
			Description: "Get a 'where we left off & what's next' briefing to start the next session",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionBool{Name: "private", Description: "Only show the prep briefing to you (ephemeral)"},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "search",
			Description: "Search completed session notes and transcripts",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "query", Description: "What do you remember?", Required: true},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "ask",
			Description: "Ask a question answered from your campaign's session notes",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "question", Description: "What do you want to know?", Required: true},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "art",
			Description: "Generate scene art with AI",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "scene", Description: "Describe the scene", Required: true},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "portrait",
			Description: "Manage reference portraits used by /art",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "set",
					Description: "Upload a reference portrait for a character, persona, or world entity",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "kind",
							Description: "Subject type",
							Required:    true,
							Choices:     portraitKindChoices(),
						},
						discord.ApplicationCommandOptionString{
							Name:         "subject",
							Description:  "Character, persona, or world entity",
							Required:     true,
							Autocomplete: true,
						},
						discord.ApplicationCommandOptionAttachment{
							Name:        "image",
							Description: "Reference portrait image (PNG, JPEG, or WebP, max 5 MiB)",
							Required:    true,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "List stored reference portraits for this campaign",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "clear",
					Description: "Remove a stored reference portrait",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "kind",
							Description: "Subject type",
							Required:    true,
							Choices:     portraitKindChoices(),
						},
						discord.ApplicationCommandOptionString{
							Name:         "subject",
							Description:  "Character, persona, or world entity",
							Required:     true,
							Autocomplete: true,
						},
					},
				},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "remind",
			Description: "Manage the recurring session reminder for the active campaign",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "set",
					Description: "Set a weekly reminder",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionInt{Name: "weekday", Description: "Day of week", Required: true, Choices: weekdayChoices()},
						discord.ApplicationCommandOptionString{Name: "time", Description: "24h time UTC, e.g. 18:30", Required: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{Name: "clear", Description: "Clear the reminder"},
				discord.ApplicationCommandOptionSubCommand{Name: "show", Description: "Show the current reminder"},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "notes-channel",
			Description: "Set the channel where session notes are posted",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionChannel{Name: "channel", Description: "Target channel", Required: true, ChannelTypes: []discord.ChannelType{discord.ChannelTypeGuildText}},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "reindex",
			Description: "Rebuild /ask search memory from all completed sessions",
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "clock",
			Description: "Track campaign clocks and countdowns",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "status",
					Description: "Show active campaign clocks",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "set",
					Description: "Create or update a campaign clock (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "key", Description: "Short slug key (e.g. siege_timer)", Required: true},
						discord.ApplicationCommandOptionString{Name: "label", Description: "Display label (e.g. Siege Countdown)", Required: true},
						discord.ApplicationCommandOptionInt{Name: "max", Description: "Maximum value (0 for open-ended)", Required: true},
						discord.ApplicationCommandOptionInt{Name: "current", Description: "Starting/current value (defaults to max for count_down, 0 for count_up)"},
						discord.ApplicationCommandOptionString{Name: "direction", Description: "Clock direction (default: count_down)", Choices: clockDirectionChoices()},
						discord.ApplicationCommandOptionString{Name: "unit", Description: "Unit label (default: segments)"},
						discord.ApplicationCommandOptionString{Name: "visibility", Description: "Who can see this clock (default: public)", Choices: clockVisibilityChoices()},
						discord.ApplicationCommandOptionBool{Name: "hard_capped", Description: "Reject deltas outside [0, max] (default: true)"},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "tick",
					Description: "Apply a positive or negative delta to a clock (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "key", Description: "Clock key", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionInt{Name: "delta", Description: "Amount to add (negative to spend/decrement)", Required: true},
						discord.ApplicationCommandOptionString{Name: "reason", Description: "Optional reason recorded in the ledger"},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "reset",
					Description: "Reset a clock to its starting value (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "key", Description: "Clock key", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionString{Name: "reason", Description: "Optional reason recorded in the ledger"},
					},
				},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "meter",
			Description: "View and adjust per-character numeric meters",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "show",
					Description: "Show tracked character meters",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "character", Description: "Optional character name filter", Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "adjust",
					Description: "Adjust a character meter, creating it on first use (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "character", Description: "Character name", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionString{Name: "key", Description: "Meter key (e.g. stress, luck, ammo)", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionInt{Name: "delta", Description: "Amount to add (negative to subtract)", Required: true},
						discord.ApplicationCommandOptionString{Name: "label", Description: "Display label (defaults to key on creation)"},
						discord.ApplicationCommandOptionInt{Name: "min", Description: "Optional lower bound (applied on creation or update)"},
						discord.ApplicationCommandOptionInt{Name: "max", Description: "Optional upper bound (applied on creation or update)"},
						discord.ApplicationCommandOptionString{Name: "vtt_meter_key", Description: "Optional external VTT meter key for outbox sync"},
						discord.ApplicationCommandOptionString{Name: "reason", Description: "Optional reason recorded in the ledger"},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "refill",
					Description: "Refill the campaign's downtime budget meter for all PCs or one character (requires Manage Server)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionInt{Name: "amount", Description: "Optional override refill amount (defaults to pack downtime_budget.refill_amount)"},
						discord.ApplicationCommandOptionString{Name: "character", Description: "Optional single character name (omit to refill all PCs)", Autocomplete: true},
					},
				},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "review-session",
			Description: "Review AI-proposed campaign-world changes and approve/reject them",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "session_id", Description: "Review a specific session's proposals (leave empty for all pending)", Autocomplete: true},
				discord.ApplicationCommandOptionString{Name: "kind", Description: "Filter by proposal kind (e.g. world_state, ledger; leave empty for all pending)", Autocomplete: true},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "event",
			Description: "Run between-session downtime activities and persona threads",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "start",
					Description: "Start a configured campaign event (formula scene or persona thread)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "type", Description: "Event type key from your campaign pack", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionString{Name: "note", Description: "Optional opening note or approach for your character"},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "invite",
					Description: "Start a configured event for a player (DM / Manage Server only)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "type", Description: "Event type key from your campaign pack", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionUser{Name: "player", Description: "Player to invite into the event", Required: true},
						discord.ApplicationCommandOptionString{Name: "note", Description: "Optional opening context or hook for the scene"},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "roll-invites",
					Description: "Roll or review pending post-session event invites (DM / Manage Server only)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionBool{Name: "reroll", Description: "Roll a fresh batch of invite suggestions even if pending invites exist"},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "List configured event types and your recent between-session events",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "info",
					Description: "Inspect details, costs, and stakes for a configured event type",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "type", Description: "Event type key from your campaign pack", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "cancel",
					Description: "Cancel an active between-session event",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "event_id", Description: "Event UUID to cancel", Required: true, Autocomplete: true},
					},
				},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "shop",
			Description: "Browse the campaign catalog storefront and crafting exchange",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "browse",
					Description: "Browse available storefront items or crafting recipes",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "tab",
							Description: "Items or recipes (default: items)",
							Choices: []discord.ApplicationCommandOptionChoiceString{
								{Name: "Items", Value: "items"},
								{Name: "Recipes", Value: "recipes"},
							},
						},
						discord.ApplicationCommandOptionString{Name: "category", Description: "Optional category filter", Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "buy",
					Description: "Purchase an item from the campaign catalog",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "item", Description: "Catalog item key", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "sell",
					Description: "Sell an item from your inventory back to the campaign shop",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "item", Description: "Catalog item to sell", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionInt{
							Name:        "quantity",
							Description: fmt.Sprintf("Number of items to sell (1-%d, default 1)", copilot.MaxShopBuyQuantity),
							MinValue:    intPtr(1),
							MaxValue:    intPtr(copilot.MaxShopBuyQuantity),
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "use",
					Description: "Use a consumable item from your inventory",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "item", Description: "Inventory item to use", Required: true, Autocomplete: true},
						discord.ApplicationCommandOptionInt{
							Name:        "quantity",
							Description: fmt.Sprintf("Number of items to use (1-%d, default 1)", copilot.MaxShopBuyQuantity),
							MinValue:    intPtr(1),
							MaxValue:    intPtr(copilot.MaxShopBuyQuantity),
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "craft",
					Description: "Craft an item using a campaign recipe",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "recipe", Description: "Catalog recipe key", Required: true, Autocomplete: true},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "history",
					Description: "Show your recent purchases and crafts",
				},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "drops",
			Description: "View your sealed drops and manage opt-in reveal preferences",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "list",
					Description: "List your unclaimed sealed drops with claim buttons (works even if DMs are closed)",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "history",
					Description: "View your recently opened, accepted, declined, or expired sealed drops",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionInt{
							Name:        "limit",
							Description: "Number of recent drops to show (1-25, default 10)",
							MinValue:    intPtr(minDropHistoryLimitOption),
							MaxValue:    intPtr(maxDropHistoryLimitOption),
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "opt-in",
					Description: "Enable or disable an opt-in drop tag for your account",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{Name: "tag", Description: "Opt-in tag name (e.g. whispers)", Required: true},
						discord.ApplicationCommandOptionBool{Name: "enabled", Description: "True to opt in, false to opt out", Required: true},
					},
				},
			},
		}},

		{dm: false, def: discord.SlashCommandCreate{
			Name:        "drop",
			Description: "Send a sealed container, offer, or private reveal to a player (DM)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "send",
					Description: "Compose and DM a sealed drop to a recipient (opens a form)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionUser{Name: "recipient", Description: "Player receiving the sealed drop", Required: true},
						discord.ApplicationCommandOptionString{Name: "kind", Description: "Drop lifecycle kind", Required: true, Choices: dropKindChoices()},
						discord.ApplicationCommandOptionString{Name: "persona", Description: "Optional campaign pack persona key for embed styling", Autocomplete: true},
						discord.ApplicationCommandOptionString{Name: "item_name", Description: "Optional item name to grant on claim"},
						discord.ApplicationCommandOptionString{Name: "item_ref", Description: "Optional VTT item reference to grant on claim"},
						discord.ApplicationCommandOptionString{Name: "currency_key", Description: "Optional currency key to adjust on claim"},
						discord.ApplicationCommandOptionInt{Name: "currency_delta", Description: "Optional currency delta (positive or negative) on claim"},
						discord.ApplicationCommandOptionString{Name: "opt_in_tag", Description: "Optional consent tag (requires both campaign module and player opt-in)"},
					},
				},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "feedback",
			Description: "Send feedback to the bot team",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "message", Description: "Your feedback", Required: true},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "help",
			Description: "How to use the bot",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "command", Description: "Show detailed options for one command", Autocomplete: true},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "dm-server",
			Description: "Choose which server's campaign your DMs with me use (and switch between them)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "server", Description: "The server to use for DM chat/recaps (leave empty to see your current choice)", Autocomplete: true},
			},
		}},
		{dm: false, def: discord.SlashCommandCreate{
			Name:        "broadcast",
			Description: "Generate an in-world campaign broadcast or pre-session digest (DM / Manage Server)",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "run",
					Description: "Queue an in-world broadcast now from recent highlights, ledger, and fronts",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionBool{
							Name:        "force",
							Description: "Generate even if no new highlights, ledger entries, or front updates exist",
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "previously-on",
					Description: "Generate a 'Previously On…' pre-session cold-open digest from the last session and gap activity",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionBool{
							Name:        "include_art",
							Description: "Also generate an episode title card using campaign art & portraits (default: true)",
						},
					},
				},
			},
		}},

		{dm: true, def: discord.SlashCommandCreate{
			Name:        "copilot",
			Description: "Start or manage a conversational DM Copilot or Player Concierge session",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionSubCommand{
					Name:        "start",
					Description: "Start a private copilot thread (or DM concierge session)",
					Options: []discord.ApplicationCommandOption{
						discord.ApplicationCommandOptionString{
							Name:        "mode",
							Description: "Session mode (default: player; dm requires Manage Server in a guild)",
							Choices: []discord.ApplicationCommandOptionChoiceString{
								{Name: "Player Concierge", Value: "player"},
								{Name: "DM Copilot", Value: "dm"},
							},
						},
						discord.ApplicationCommandOptionString{
							Name:         "persona",
							Description:  "Optional campaign pack persona key for player mode",
							Autocomplete: true,
						},
					},
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "reset",
					Description: "Clear conversation history for the active copilot session in this channel",
				},
				discord.ApplicationCommandOptionSubCommand{
					Name:        "close",
					Description: "Close the active copilot session in this channel",
				},
			},
		}},
	}
}

// dropKindChoices are the valid sealed-drop kinds for /drop send.
func dropKindChoices() []discord.ApplicationCommandOptionChoiceString {
	return []discord.ApplicationCommandOptionChoiceString{
		{Name: "Container (single Open action)", Value: "container"},
		{Name: "Offer (Accept or Decline)", Value: "offer"},
		{Name: "Message (private Open note)", Value: "message"},
	}
}

const (
	// minDropHistoryLimitOption and maxDropHistoryLimitOption bound the
	// optional /drops history limit parameter to match db.ClampDropHistoryLimit.
	minDropHistoryLimitOption = 1
	maxDropHistoryLimitOption = 25
)

func intPtr(v int) *int { return &v }

// clockDirectionChoices are the valid directions for /clock set.
func clockDirectionChoices() []discord.ApplicationCommandOptionChoiceString {
	return []discord.ApplicationCommandOptionChoiceString{
		{Name: "Count down (from max to 0)", Value: "count_down"},
		{Name: "Count up (from 0 to max)", Value: "count_up"},
	}
}

// clockVisibilityChoices are the valid visibility modes for /clock set.
func clockVisibilityChoices() []discord.ApplicationCommandOptionChoiceString {
	return []discord.ApplicationCommandOptionChoiceString{
		{Name: "Public (visible to players)", Value: "public"},
		{Name: "DM only (hidden from players)", Value: "dm_only"},
	}
}

// approvalModeChoices are the valid approval policy modes for /campaign-config set-approval.
func approvalModeChoices() []discord.ApplicationCommandOptionChoiceString {
	return []discord.ApplicationCommandOptionChoiceString{
		{Name: "DM review (dm_review)", Value: "dm_review"},
		{Name: "Automatic (auto)", Value: "auto"},
	}
}

// worldKindChoices are the world-entity kinds shared by /world add and list.
func worldKindChoices() []discord.ApplicationCommandOptionChoiceString {
	return []discord.ApplicationCommandOptionChoiceString{
		{Name: "NPC", Value: "npc"},
		{Name: "Location", Value: "location"},
		{Name: "Faction", Value: "faction"},
		{Name: "Quest", Value: "quest"},
		{Name: "Story hook", Value: "hook"},
	}
}

func weekdayChoices() []discord.ApplicationCommandOptionChoiceInt {
	days := []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	out := make([]discord.ApplicationCommandOptionChoiceInt, 0, len(days))
	for i, d := range days {
		out = append(out, discord.ApplicationCommandOptionChoiceInt{Name: d, Value: i})
	}
	return out
}

// commandRegistrar is the slice of the Discord REST client that registerCommands
// needs. Abstracting it lets the registration logic be unit-tested without a
// live client.
type commandRegistrar interface {
	SetGlobalCommands(appID snowflake.ID, commands []discord.ApplicationCommandCreate, opts ...rest.RequestOpt) ([]discord.ApplicationCommand, error)
	SetGuildCommands(appID snowflake.ID, guildID snowflake.ID, commands []discord.ApplicationCommandCreate, opts ...rest.RequestOpt) ([]discord.ApplicationCommand, error)
}

// registerCommands installs global (DM-capable) commands and per-guild commands.
func (g *Gateway) registerCommands() error {
	return registerGuildCommands(g.client.Rest, g.log, g.appID, g.cfg.Discord.AllowedGuildIDs(), commandDefs(), globalCommandDefs())
}

// registerGuildCommands installs globalDefs as GLOBAL commands (so DM-only
// commands work) and guildDefs into each allowlisted guild. It is resilient:
// one bad guild does not abort the rest. An error is returned only if the global
// set fails or EVERY guild fails.
func registerGuildCommands(r commandRegistrar, log *slog.Logger, appID snowflake.ID, guildIDs []string, guildDefs, globalDefs []discord.ApplicationCommandCreate) error {
	if _, err := r.SetGlobalCommands(appID, globalDefs); err != nil {
		return fmt.Errorf("register global commands: %w", err)
	}

	if len(guildIDs) == 0 {
		log.Warn("no Discord guilds configured; guild commands disabled")
		return nil
	}

	var (
		succeeded int
		lastErr   error
	)
	for _, guildID := range guildIDs {
		gid, perr := snowflake.Parse(guildID)
		if perr != nil {
			lastErr = perr
			log.Error("invalid guild ID; skipping", "guild", guildID, "err", perr)
			continue
		}
		created, err := r.SetGuildCommands(appID, gid, guildDefs)
		if err != nil {
			lastErr = err
			log.Error("failed to register guild commands; skipping guild", "guild", guildID, "err", err)
			continue
		}
		succeeded++
		log.Info("registered guild commands", "count", len(created), "guild", guildID)
	}

	if succeeded == 0 {
		return fmt.Errorf("register commands: all %d guild(s) failed; last error: %w", len(guildIDs), lastErr)
	}
	return nil
}
