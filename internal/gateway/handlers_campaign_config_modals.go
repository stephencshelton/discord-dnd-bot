package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
)

const (
	// configEditModalPrefix namespaces modal custom IDs for /campaign-config
	// in-Discord DM editors (#95). Distinct from "cfg:" (show browser buttons
	// and select menus) and all other gateway prefixes.
	configEditModalPrefix = "cfgedit"

	configEditModalPersonaPrefix       = configEditModalPrefix + ":persona:"
	configEditModalPersonaNewID        = configEditModalPersonaPrefix + "new"
	configEditModalPromptsID           = configEditModalPrefix + ":prompts"
	configEditModalBroadcastID         = configEditModalPrefix + ":broadcast"
	configEditModalEventBasicPrefix    = configEditModalPrefix + ":event:basic:"
	configEditModalEventOutcomesPrefix = configEditModalPrefix + ":event:outcomes:"

	// Discord modal protocol hard limits (fixed by Discord's API, not
	// operational deployment knobs).
	maxModalTitleRunes       = 45
	maxModalLabelRunes       = 45
	maxModalPlaceholderRunes = 100
	maxModalCustomIDBytes    = 100
	maxModalComponents       = 5

	// Input field max-length bounds for compact structured modal fields that
	// do not map 1:1 to a single campaignpack rune constant.
	configModalBoolMaxLen            = 5    // "false" is 5 ASCII characters
	configModalIntervalMaxLen        = 4    // up to 9999 hours (~13 months)
	configModalBroadcastPromptMaxLen = 1500 // line 1 title + ambient prompt templates
	configModalCompactMetaMaxLen     = 120  // pipe- or comma-separated compact spec line
	configModalEffectsMaxLen         = 300  // comma-separated outcome effect clauses

	// configModuleBroadcast is the campaignpack.Modules key toggled by the
	// broadcast editor modal.
	configModuleBroadcast = "broadcast"
)

type configEditKind int

const (
	configEditUnknown configEditKind = iota
	configEditPersona
	configEditPrompts
	configEditBroadcast
	configEditEventBasic
	configEditEventOutcomes
)

type configEditTarget struct {
	kind configEditKind
	key  string // persona key ("new" for add) or event key; empty for prompts/broadcast
}

// parseConfigEditModalCustomID decodes a "cfgedit:*" modal custom ID into its
// target kind and optional slug key. Rejects unknown shapes and invalid keys
// before any database or pack work runs.
func parseConfigEditModalCustomID(id string) (configEditTarget, bool) {
	switch {
	case id == configEditModalPromptsID:
		return configEditTarget{kind: configEditPrompts}, true
	case id == configEditModalBroadcastID:
		return configEditTarget{kind: configEditBroadcast}, true
	case strings.HasPrefix(id, configEditModalPersonaPrefix):
		key := strings.TrimPrefix(id, configEditModalPersonaPrefix)
		if key == "" || validateConfigSlugKey("persona", key) != nil {
			return configEditTarget{}, false
		}
		return configEditTarget{kind: configEditPersona, key: key}, true
	case strings.HasPrefix(id, configEditModalEventBasicPrefix):
		key := strings.TrimPrefix(id, configEditModalEventBasicPrefix)
		if key == "" || validateConfigSlugKey("event", key) != nil {
			return configEditTarget{}, false
		}
		return configEditTarget{kind: configEditEventBasic, key: key}, true
	case strings.HasPrefix(id, configEditModalEventOutcomesPrefix):
		key := strings.TrimPrefix(id, configEditModalEventOutcomesPrefix)
		if key == "" || validateConfigSlugKey("event", key) != nil {
			return configEditTarget{}, false
		}
		return configEditTarget{kind: configEditEventOutcomes, key: key}, true
	default:
		return configEditTarget{}, false
	}
}

// validateConfigSlugKey mirrors campaignpack's key grammar (non-empty,
// <= MaxKeyLen ASCII bytes, [a-zA-Z0-9_.-]) so slash commands can reject
// malformed slugs before opening a modal whose custom ID embeds the key.
func validateConfigSlugKey(kind, key string) error {
	if key == "" {
		return fmt.Errorf("%s key must not be empty", kind)
	}
	if len(key) > campaignpack.MaxKeyLen {
		return fmt.Errorf("%s key %q exceeds max length (%d > %d)", kind, key, len(key), campaignpack.MaxKeyLen)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isPunct := c == '_' || c == '-' || c == '.'
		if !isAlpha && !isDigit && !isPunct {
			return fmt.Errorf("%s key %q contains invalid character %q (allowed: a-z, A-Z, 0-9, _, -, .)", kind, key, c)
		}
	}
	return nil
}

// --- Slash command entrypoints (Manage Server gated) ---

func (g *Gateway) campaignConfigEditPersona(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errManageGuildRequired, true)
	}
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Error("campaign-config edit-persona: parse stored config", "campaign", c.ID, "err", err)
		return ic.reply("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.", true)
	}

	key := strings.TrimSpace(ic.optString("key"))
	if key != "" {
		if err := validateConfigSlugKey("persona", key); err != nil {
			return ic.reply(fmt.Sprintf("⚠️ Invalid persona key: %v.", err), true)
		}
	}

	var existing *campaignpack.Persona
	if key != "" {
		if p, ok := pack.Personas[key]; ok {
			cp := p
			existing = &cp
		}
	}
	return ic.modal(buildConfigPersonaModal(key, existing))
}

func (g *Gateway) campaignConfigEditPrompts(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errManageGuildRequired, true)
	}
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Error("campaign-config edit-prompts: parse stored config", "campaign", c.ID, "err", err)
		return ic.reply("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.", true)
	}
	return ic.modal(buildConfigPromptsModal(pack.Prompts))
}

func (g *Gateway) campaignConfigEditBroadcast(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errManageGuildRequired, true)
	}
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Error("campaign-config edit-broadcast: parse stored config", "campaign", c.ID, "err", err)
		return ic.reply("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.", true)
	}
	return ic.modal(buildConfigBroadcastModal(pack))
}

func (g *Gateway) campaignConfigEditEvent(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errManageGuildRequired, true)
	}
	key := strings.TrimSpace(ic.optString("key"))
	if err := validateConfigSlugKey("event", key); err != nil {
		return ic.reply(fmt.Sprintf("⚠️ Invalid event key: %v.", err), true)
	}

	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Error("campaign-config edit-event: parse stored config", "campaign", c.ID, "err", err)
		return ic.reply("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.", true)
	}

	var existing *campaignpack.EventTypeSpec
	if ev, ok := pack.Events[key]; ok {
		cp := ev
		existing = &cp
	}
	return ic.modal(buildConfigEventBasicModal(key, existing))
}

func (g *Gateway) campaignConfigEditEventOutcomes(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errManageGuildRequired, true)
	}
	key := strings.TrimSpace(ic.optString("key"))
	if err := validateConfigSlugKey("event", key); err != nil {
		return ic.reply(fmt.Sprintf("⚠️ Invalid event key: %v.", err), true)
	}

	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Error("campaign-config edit-event-outcomes: parse stored config", "campaign", c.ID, "err", err)
		return ic.reply("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.", true)
	}

	existing, ok := pack.Events[key]
	if !ok {
		return ic.reply(fmt.Sprintf("⚠️ Event `%s` was not found. Create it first with `/campaign-config edit-event key:%s`.", key, key), true)
	}
	return ic.modal(buildConfigEventOutcomesModal(key, existing))
}

// --- Modal builders (each strictly <= 5 inputs, <= 45-rune titles/labels) ---

// prefillInputValue trims a prefilled modal value to maxRunes so Discord never
// rejects a modal open with HTTP 400 when a JSON-imported pack contains a value
// longer than the text input's MaxLength.
func prefillInputValue(val string, maxRunes int) string {
	if utf8.RuneCountInString(val) <= maxRunes {
		return val
	}
	return truncateRunesUTF8(val, maxRunes)
}

func buildConfigPersonaModal(key string, existing *campaignpack.Persona) discord.ModalCreate {
	customID := configEditModalPersonaNewID
	title := "Add Persona"
	if existing != nil && key != "" {
		customID = configEditModalPersonaPrefix + key
		title = discordfmt.Truncate("Edit Persona: "+key, maxModalTitleRunes)
	}

	keyInput := discord.NewShortTextInput("key").
		WithRequired(true).
		WithMaxLength(campaignpack.MaxKeyLen).
		WithPlaceholder("e.g. tavern_keeper (a-z, 0-9, _, -, .)")
	nameInput := discord.NewShortTextInput("name").
		WithRequired(true).
		WithMaxLength(campaignpack.MaxPersonaNameLen).
		WithPlaceholder("e.g. Barnaby the Barkeep")
	styleInput := discord.NewShortTextInput("style").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxPersonaStyleLen).
		WithPlaceholder("e.g. gruff, warm, tavern host")
	instrInput := discord.NewParagraphTextInput("instructions").
		WithRequired(true).
		WithMaxLength(campaignpack.MaxPersonaInstructionsLen).
		WithPlaceholder("How this persona speaks, acts, and frames responses")
	appInput := discord.NewParagraphTextInput("appearance").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxPersonaAppearanceLen).
		WithPlaceholder("Visual traits injected into /art prompts when mentioned")

	if key != "" {
		keyInput = keyInput.WithValue(prefillInputValue(key, campaignpack.MaxKeyLen))
	}
	if existing != nil {
		nameInput = nameInput.WithValue(prefillInputValue(existing.Name, campaignpack.MaxPersonaNameLen))
		styleInput = styleInput.WithValue(prefillInputValue(existing.Style, campaignpack.MaxPersonaStyleLen))
		instrInput = instrInput.WithValue(prefillInputValue(existing.Instructions, campaignpack.MaxPersonaInstructionsLen))
		appInput = appInput.WithValue(prefillInputValue(existing.Appearance, campaignpack.MaxPersonaAppearanceLen))
	}

	return discord.NewModalCreate(customID, title).
		AddLabel("Persona Key (slug)", keyInput).
		AddLabel("Display Name", nameInput).
		AddLabel("Short Style / Role Tag", styleInput).
		AddLabel("Voice Guide / Instructions", instrInput).
		AddLabel("Visual Appearance for /art (optional)", appInput)
}

func buildConfigPromptsModal(prompts *campaignpack.PromptTuning) discord.ModalCreate {
	voiceInput := discord.NewParagraphTextInput("voice_style").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxPromptVoiceStyleRunes).
		WithPlaceholder("Campaign-wide voice & tone preference (blank = default)")
	artInput := discord.NewShortTextInput("art_style").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxPromptArtStyleRunes).
		WithPlaceholder("Style hint for /art prompts (blank = default)")
	notesInput := discord.NewParagraphTextInput("notes_focus").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxPromptFocusRunes).
		WithPlaceholder("Focus guidance for session notes (blank = default)")
	prepInput := discord.NewParagraphTextInput("prep_focus").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxPromptFocusRunes).
		WithPlaceholder("Focus guidance for /prep (blank = default)")
	extractInput := discord.NewParagraphTextInput("extract_focus").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxPromptFocusRunes).
		WithPlaceholder("Focus guidance for state extraction (blank = default)")

	if prompts != nil {
		voiceInput = voiceInput.WithValue(prefillInputValue(prompts.VoiceStyle, campaignpack.MaxPromptVoiceStyleRunes))
		artInput = artInput.WithValue(prefillInputValue(prompts.ArtStyle, campaignpack.MaxPromptArtStyleRunes))
		notesInput = notesInput.WithValue(prefillInputValue(prompts.NotesFocus, campaignpack.MaxPromptFocusRunes))
		prepInput = prepInput.WithValue(prefillInputValue(prompts.PrepFocus, campaignpack.MaxPromptFocusRunes))
		extractInput = extractInput.WithValue(prefillInputValue(prompts.ExtractFocus, campaignpack.MaxPromptFocusRunes))
	}

	return discord.NewModalCreate(configEditModalPromptsID, "Edit Prompt Tuning").
		AddLabel("Voice & Tone Style", voiceInput).
		AddLabel("Art Generation Style", artInput).
		AddLabel("Session Notes Focus", notesInput).
		AddLabel("Session Prep Focus", prepInput).
		AddLabel("State Extraction Focus", extractInput)
}

func buildConfigBroadcastModal(pack *campaignpack.Pack) discord.ModalCreate {
	if pack == nil {
		pack = campaignpack.Default()
	}

	enabledVal := "false"
	if pack.ModuleEnabled(configModuleBroadcast) {
		enabledVal = "true"
	}
	channelVal := pack.Channels.BroadcastChannelID
	personaVal := ""
	intervalVal := "0"
	promptVal := ""
	if pack.Broadcast != nil {
		personaVal = pack.Broadcast.PersonaKey
		intervalVal = strconv.Itoa(pack.Broadcast.ScheduleIntervalHours)
		promptVal = formatBroadcastPromptField(pack.Broadcast.Title, pack.Broadcast.BackgroundTemplates)
	}

	enabledInput := discord.NewShortTextInput("enabled").
		WithRequired(true).
		WithMaxLength(configModalBoolMaxLen).
		WithPlaceholder("true or false").
		WithValue(enabledVal)
	channelInput := discord.NewShortTextInput("channel_id").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxChannelIDLen).
		WithPlaceholder("Numeric ID or <#1234567890> (blank = unbound)").
		WithValue(prefillInputValue(channelVal, campaignpack.MaxChannelIDLen))
	personaInput := discord.NewShortTextInput("persona_key").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxKeyLen).
		WithPlaceholder("Persona slug from pack.personas (optional)").
		WithValue(prefillInputValue(personaVal, campaignpack.MaxKeyLen))
	intervalInput := discord.NewShortTextInput("interval_hours").
		WithRequired(false).
		WithMaxLength(configModalIntervalMaxLen).
		WithPlaceholder("e.g. 24 (0 = manual /broadcast only)").
		WithValue(prefillInputValue(intervalVal, configModalIntervalMaxLen))
	promptInput := discord.NewParagraphTextInput("prompt").
		WithRequired(false).
		WithMaxLength(configModalBroadcastPromptMaxLen).
		WithPlaceholder("Line 1: Broadcast title\nLines 2+: Ambient prompts (1 per line)").
		WithValue(prefillInputValue(promptVal, configModalBroadcastPromptMaxLen))

	return discord.NewModalCreate(configEditModalBroadcastID, "Edit Broadcast Settings").
		AddLabel("Enabled (true / false)", enabledInput).
		AddLabel("Broadcast Channel ID", channelInput).
		AddLabel("Host Persona Key", personaInput).
		AddLabel("Interval Hours (0 = manual only)", intervalInput).
		AddLabel("Title & Ambient Prompts (1/line)", promptInput)
}

func buildConfigEventBasicModal(key string, existing *campaignpack.EventTypeSpec) discord.ModalCreate {
	customID := configEditModalEventBasicPrefix + key
	title := discordfmt.Truncate("Add Event: "+key, maxModalTitleRunes)
	if existing != nil {
		title = discordfmt.Truncate("Edit Event: "+key, maxModalTitleRunes)
	}

	labelInput := discord.NewShortTextInput("label").
		WithRequired(true).
		WithMaxLength(campaignpack.MaxPersonaNameLen).
		WithPlaceholder("e.g. Tavern Rumors")
	descInput := discord.NewParagraphTextInput("description").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxEventDescriptionLen).
		WithPlaceholder("Short description shown in /event list and /event info")
	accessModeInput := discord.NewShortTextInput("access_and_mode").
		WithRequired(true).
		WithMaxLength(configModalCompactMetaMaxLen).
		WithPlaceholder("player | persona_thread | turns=5 | persona=guide")
	costsInput := discord.NewShortTextInput("costs").
		WithRequired(false).
		WithMaxLength(configModalCompactMetaMaxLen).
		WithPlaceholder("meter:downtime=1, currency:gold=25, clock:heat=2")
	outcomePromptInput := discord.NewParagraphTextInput("outcome_prompt").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxEventOutcomePromptLen).
		WithPlaceholder("Optional guidance for resolving the event")

	if existing != nil {
		labelInput = labelInput.WithValue(prefillInputValue(existing.Label, campaignpack.MaxPersonaNameLen))
		descInput = descInput.WithValue(prefillInputValue(existing.Description, campaignpack.MaxEventDescriptionLen))
		accessModeInput = accessModeInput.WithValue(prefillInputValue(formatEventAccessAndMode(*existing), configModalCompactMetaMaxLen))
		costsInput = costsInput.WithValue(prefillInputValue(formatEventCosts(*existing), configModalCompactMetaMaxLen))
		outcomePromptInput = outcomePromptInput.WithValue(prefillInputValue(existing.OutcomePrompt, campaignpack.MaxEventOutcomePromptLen))
	}

	return discord.NewModalCreate(customID, title).
		AddLabel("Event Title / Label", labelInput).
		AddLabel("Description", descInput).
		AddLabel("Access, Mode, Turns & Persona", accessModeInput).
		AddLabel("Costs (optional, comma-separated)", costsInput).
		AddLabel("Outcome / Rubric Guidance", outcomePromptInput)
}

func buildConfigEventOutcomesModal(key string, existing campaignpack.EventTypeSpec) discord.ModalCreate {
	customID := configEditModalEventOutcomesPrefix + key
	title := discordfmt.Truncate("Edit Outcomes: "+key, maxModalTitleRunes)

	var sucSummary, sucEffects, failSummary, failEffects string
	if existing.SuccessOutcome != nil {
		sucSummary = existing.SuccessOutcome.LedgerSummary
		sucEffects = formatEventOutcomeEffects(existing.SuccessOutcome)
	}
	if existing.FailureOutcome != nil {
		failSummary = existing.FailureOutcome.LedgerSummary
		failEffects = formatEventOutcomeEffects(existing.FailureOutcome)
	}

	sucSummaryInput := discord.NewShortTextInput("success_summary").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxEventSummaryLen).
		WithPlaceholder("Ledger note written on success (optional)").
		WithValue(prefillInputValue(sucSummary, campaignpack.MaxEventSummaryLen))
	sucEffectsInput := discord.NewShortTextInput("success_effects").
		WithRequired(false).
		WithMaxLength(configModalEffectsMaxLen).
		WithPlaceholder("meter:rep=+1, currency:gold=+50, item:gem, +status:blessed").
		WithValue(prefillInputValue(sucEffects, configModalEffectsMaxLen))
	failSummaryInput := discord.NewShortTextInput("failure_summary").
		WithRequired(false).
		WithMaxLength(campaignpack.MaxEventSummaryLen).
		WithPlaceholder("Ledger note written on failure (optional)").
		WithValue(prefillInputValue(failSummary, campaignpack.MaxEventSummaryLen))
	failEffectsInput := discord.NewShortTextInput("failure_effects").
		WithRequired(false).
		WithMaxLength(configModalEffectsMaxLen).
		WithPlaceholder("meter:hp=-2, currency:gold=-10, +status:injured, -status:blessed").
		WithValue(prefillInputValue(failEffects, configModalEffectsMaxLen))
	checkWeightInput := discord.NewShortTextInput("check_and_weight").
		WithRequired(false).
		WithMaxLength(configModalCompactMetaMaxLen).
		WithPlaceholder("formula=dc_medium | stat=persuasion | weight=2").
		WithValue(prefillInputValue(formatEventCheckAndWeight(existing), configModalCompactMetaMaxLen))

	return discord.NewModalCreate(customID, title).
		AddLabel("Success Ledger Summary", sucSummaryInput).
		AddLabel("Success Effects (comma-separated)", sucEffectsInput).
		AddLabel("Failure Ledger Summary", failSummaryInput).
		AddLabel("Failure Effects (comma-separated)", failEffectsInput).
		AddLabel("Formula, Stat & Invite Weight", checkWeightInput)
}

// --- Modal submit handler ---

func (g *Gateway) handleConfigEditModalSubmit(ctx context.Context, e *events.ModalSubmitInteractionCreate) {
	// Re-verify Manage Server on modal submit so a demoted member or forged
	// interaction cannot mutate campaign configuration.
	if !memberCanManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: errManageGuildRequired,
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	guildID := guildIDString(e)
	if guildID == "" {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "`/campaign-config` can only be used in a server.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	target, ok := parseConfigEditModalCustomID(e.Data.CustomID)
	if !ok {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "⚠️ Unknown configuration form. Nothing was changed.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	chID, parentID := interactionChannelPair(guildID != "", e.Channel())
	c, err := g.activeCampaignForChannel(ctx, guildID, chID, parentID)
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: err.Error(),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	vals := collectConfigEditModalValues(e.Data, target.kind)
	raw, updatedPack, summary, syncBroadcast, err := applyConfigEditModalSubmit(c.Config, target, vals)
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("⚠️ Validation error: %v. Nothing was changed.", err),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	if err := g.store.UpdateCampaignConfig(ctx, c.ID, raw); err != nil {
		logging.FromContext(ctx, g.logger()).Error("campaign-config modal: update config",
			"campaign", c.ID, "modal", e.Data.CustomID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Could not save campaign configuration. Please try again.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	if syncBroadcast {
		if serr := g.store.SyncBroadcastSchedule(ctx, c.ID, updatedPack, time.Now().UTC()); serr != nil {
			logging.FromContext(ctx, g.logger()).Warn("campaign-config modal: sync broadcast schedule failed",
				"campaign", c.ID, "err", serr)
		}
	}

	logging.FromContext(ctx, g.logger()).Info("campaign config updated via modal",
		"campaign", c.ID, "modal", e.Data.CustomID, "bytes", len(raw), "user", e.User().ID.String())
	_ = e.CreateMessage(discord.MessageCreate{
		Content: fmt.Sprintf("✅ Saved %s for **%s**.\nBack up your full config anytime with `/campaign-config export`.", summary, c.Name),
		Flags:   discord.MessageFlagEphemeral,
	})
}

func collectConfigEditModalValues(data discord.ModalSubmitInteractionData, kind configEditKind) map[string]string {
	var ids []string
	switch kind {
	case configEditPersona:
		ids = []string{"key", "name", "style", "instructions", "appearance"}
	case configEditPrompts:
		ids = []string{"voice_style", "art_style", "notes_focus", "prep_focus", "extract_focus"}
	case configEditBroadcast:
		ids = []string{"enabled", "channel_id", "persona_key", "interval_hours", "prompt"}
	case configEditEventBasic:
		ids = []string{"label", "description", "access_and_mode", "costs", "outcome_prompt"}
	case configEditEventOutcomes:
		ids = []string{"success_summary", "success_effects", "failure_summary", "failure_effects", "check_and_weight"}
	}
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		out[id] = data.Text(id)
	}
	return out
}

// applyConfigEditModalSubmit applies one modal submission to a freshly parsed
// copy of currentJSON, marshals the result, and re-validates through
// campaignpack.Parse so invalid mutations never reach PostgreSQL.
func applyConfigEditModalSubmit(
	currentJSON json.RawMessage,
	target configEditTarget,
	vals map[string]string,
) (raw json.RawMessage, updated *campaignpack.Pack, summary string, syncBroadcast bool, err error) {
	pack, err := campaignpack.Parse(currentJSON)
	if err != nil {
		return nil, nil, "", false, fmt.Errorf("parse existing campaign config: %w", err)
	}

	switch target.kind {
	case configEditPersona:
		summary, err = applyPersonaModalEdit(pack, target.key, vals)
	case configEditPrompts:
		summary, err = applyPromptsModalEdit(pack, vals)
	case configEditBroadcast:
		summary, err = applyBroadcastModalEdit(pack, vals)
		syncBroadcast = true
	case configEditEventBasic:
		summary, err = applyEventBasicModalEdit(pack, target.key, vals)
	case configEditEventOutcomes:
		summary, err = applyEventOutcomesModalEdit(pack, target.key, vals)
	default:
		return nil, nil, "", false, errors.New("unknown configuration modal target")
	}
	if err != nil {
		return nil, nil, "", false, err
	}

	raw, err = pack.Marshal()
	if err != nil {
		return nil, nil, "", false, err
	}
	parsed, err := campaignpack.Parse(raw)
	if err != nil {
		return nil, nil, "", false, err
	}
	return raw, parsed, summary, syncBroadcast, nil
}

func applyPersonaModalEdit(pack *campaignpack.Pack, origKey string, vals map[string]string) (string, error) {
	newKey := strings.TrimSpace(vals["key"])
	if err := validateConfigSlugKey("persona", newKey); err != nil {
		return "", err
	}
	if pack.Personas == nil {
		pack.Personas = make(map[string]campaignpack.Persona)
	}

	// Preserve existing Color untouched when editing an existing persona (or
	// updating a persona whose key already exists).
	var preservedColor int
	if origKey != "new" {
		if prev, ok := pack.Personas[origKey]; ok {
			preservedColor = prev.Color
		}
		if origKey != newKey {
			delete(pack.Personas, origKey)
		}
	} else if prev, ok := pack.Personas[newKey]; ok {
		preservedColor = prev.Color
	}

	name := strings.TrimSpace(vals["name"])
	pack.Personas[newKey] = campaignpack.Persona{
		Name:         name,
		Style:        strings.TrimSpace(vals["style"]),
		Instructions: strings.TrimSpace(vals["instructions"]),
		Appearance:   strings.TrimSpace(vals["appearance"]),
		Color:        preservedColor,
	}
	return fmt.Sprintf("persona `%s` (**%s**)", newKey, name), nil
}

func applyPromptsModalEdit(pack *campaignpack.Pack, vals map[string]string) (string, error) {
	pt := &campaignpack.PromptTuning{}
	if pack.Prompts != nil {
		// Preserve RecapTone and CriticFocus untouched.
		*pt = *pack.Prompts
	}
	pt.VoiceStyle = strings.TrimSpace(vals["voice_style"])
	pt.ArtStyle = strings.TrimSpace(vals["art_style"])
	pt.NotesFocus = strings.TrimSpace(vals["notes_focus"])
	pt.PrepFocus = strings.TrimSpace(vals["prep_focus"])
	pt.ExtractFocus = strings.TrimSpace(vals["extract_focus"])

	if pt.IsEmpty() {
		pack.Prompts = nil
	} else {
		pack.Prompts = pt
	}
	return "prompt tuning settings", nil
}

func applyBroadcastModalEdit(pack *campaignpack.Pack, vals map[string]string) (string, error) {
	enabled, err := parseStrictBool(vals["enabled"])
	if err != nil {
		return "", fmt.Errorf("enabled: %w", err)
	}
	channelID := normalizeDiscordChannelID(vals["channel_id"])
	personaKey := strings.TrimSpace(vals["persona_key"])

	intervalHours := 0
	if rawInt := strings.TrimSpace(vals["interval_hours"]); rawInt != "" {
		n, perr := strconv.Atoi(rawInt)
		if perr != nil || n < 0 {
			return "", fmt.Errorf("interval_hours must be a non-negative integer (got %q)", rawInt)
		}
		intervalHours = n
	}

	title, templates := parseBroadcastPromptField(vals["prompt"])

	// Preserve IncludeFronts untouched.
	var includeFronts bool
	if pack.Broadcast != nil {
		includeFronts = pack.Broadcast.IncludeFronts
	}

	if pack.Modules == nil {
		pack.Modules = make(map[string]bool)
	}
	pack.Modules[configModuleBroadcast] = enabled
	pack.Channels.BroadcastChannelID = channelID
	pack.Broadcast = &campaignpack.BroadcastSpec{
		PersonaKey:            personaKey,
		Title:                 title,
		ScheduleIntervalHours: intervalHours,
		BackgroundTemplates:   templates,
		IncludeFronts:         includeFronts,
	}
	return "broadcast settings", nil
}

func applyEventBasicModalEdit(pack *campaignpack.Pack, key string, vals map[string]string) (string, error) {
	if err := validateConfigSlugKey("event", key); err != nil {
		return "", err
	}
	access, mode, maxTurns, personaKey, err := parseEventAccessAndMode(vals["access_and_mode"])
	if err != nil {
		return "", err
	}
	costs, err := parseEventCosts(vals["costs"])
	if err != nil {
		return "", err
	}

	if pack.Events == nil {
		pack.Events = make(map[string]campaignpack.EventTypeSpec)
	}

	// Start from existing event spec so FormulaKey, StatKey, InviteWeight,
	// ApprovalKind, SuccessOutcome, and FailureOutcome stay untouched.
	spec := pack.Events[key]
	spec.Label = strings.TrimSpace(vals["label"])
	spec.Description = strings.TrimSpace(vals["description"])
	spec.Access = access
	spec.Mode = mode
	spec.MaxTurns = maxTurns
	spec.PersonaKey = personaKey
	spec.MeterCostKey = costs.meterKey
	spec.MeterCost = costs.meterCost
	spec.CurrencyKey = costs.currencyKey
	spec.CurrencyCost = costs.currencyCost
	spec.ClockKey = costs.clockKey
	spec.ClockCost = costs.clockCost
	spec.OutcomePrompt = strings.TrimSpace(vals["outcome_prompt"])

	pack.Events[key] = spec
	return fmt.Sprintf("event `%s` (**%s**)", key, spec.Label), nil
}

func applyEventOutcomesModalEdit(pack *campaignpack.Pack, key string, vals map[string]string) (string, error) {
	if err := validateConfigSlugKey("event", key); err != nil {
		return "", err
	}
	spec, ok := pack.Events[key]
	if !ok {
		return "", fmt.Errorf("event %q does not exist", key)
	}

	suc, err := parseEventOutcome(vals["success_summary"], vals["success_effects"])
	if err != nil {
		return "", fmt.Errorf("success outcome: %w", err)
	}
	fail, err := parseEventOutcome(vals["failure_summary"], vals["failure_effects"])
	if err != nil {
		return "", fmt.Errorf("failure outcome: %w", err)
	}
	formulaKey, statKey, inviteWeight, err := parseEventCheckAndWeight(vals["check_and_weight"])
	if err != nil {
		return "", err
	}

	// Preserve all Basic fields untouched; overwrite only outcomes & check/weight.
	spec.SuccessOutcome = suc
	spec.FailureOutcome = fail
	spec.FormulaKey = formulaKey
	spec.StatKey = statKey
	spec.InviteWeight = inviteWeight
	pack.Events[key] = spec

	return fmt.Sprintf("outcomes for event `%s`", key), nil
}

// --- Structured modal field formatters & parsers (round-trip) ---

func parseStrictBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("must be \"true\" or \"false\" (got %q)", strings.TrimSpace(raw))
	}
}

// normalizeDiscordChannelID strips surrounding Discord channel mention syntax
// (<#1234567890>) when a DM pastes a channel mention instead of a bare snowflake.
func normalizeDiscordChannelID(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "<#") && strings.HasSuffix(s, ">") {
		s = strings.TrimSpace(s[2 : len(s)-1])
	}
	return s
}

func formatBroadcastPromptField(title string, templates []string) string {
	title = strings.TrimSpace(title)
	if title == "" && len(templates) == 0 {
		return ""
	}
	if len(templates) == 0 {
		return title
	}
	lines := make([]string, 0, 1+len(templates))
	lines = append(lines, title)
	lines = append(lines, templates...)
	return strings.Join(lines, "\n")
}

func parseBroadcastPromptField(raw string) (title string, templates []string) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.TrimSpace(normalized) == "" {
		return "", nil
	}
	lines := strings.Split(normalized, "\n")
	title = strings.TrimSpace(lines[0])
	for _, line := range lines[1:] {
		if t := strings.TrimSpace(line); t != "" {
			templates = append(templates, t)
		}
	}
	return title, templates
}

func formatEventAccessAndMode(spec campaignpack.EventTypeSpec) string {
	parts := []string{
		string(spec.EffectiveAccess()),
		string(spec.Mode),
	}
	if spec.MaxTurns > 0 {
		parts = append(parts, fmt.Sprintf("turns=%d", spec.MaxTurns))
	}
	if pk := strings.TrimSpace(spec.PersonaKey); pk != "" {
		parts = append(parts, "persona="+pk)
	}
	return strings.Join(parts, " | ")
}

func parseEventAccessAndMode(raw string) (access campaignpack.EventAccess, mode campaignpack.EventMode, maxTurns int, personaKey string, err error) {
	parts := strings.Split(raw, "|")
	if len(parts) < 2 {
		return "", "", 0, "", errors.New("access_and_mode must be \"<player|dm_only> | <persona_thread|formula_scene> [| turns=N] [| persona=<key>]\"")
	}

	rawAccess := strings.ToLower(strings.TrimSpace(parts[0]))
	switch campaignpack.EventAccess(rawAccess) {
	case campaignpack.EventAccessPlayer:
		access = campaignpack.EventAccessPlayer
	case campaignpack.EventAccessDMOnly:
		access = campaignpack.EventAccessDMOnly
	default:
		return "", "", 0, "", fmt.Errorf("invalid access %q (want %q or %q)", rawAccess, campaignpack.EventAccessPlayer, campaignpack.EventAccessDMOnly)
	}

	rawMode := strings.ToLower(strings.TrimSpace(parts[1]))
	mode = campaignpack.EventMode(rawMode)
	if !campaignpack.ValidEventMode(mode) {
		return "", "", 0, "", fmt.Errorf("invalid mode %q (want %q or %q)", rawMode, campaignpack.EventModePersonaThread, campaignpack.EventModeFormulaScene)
	}

	var seenTurns, seenPersona bool
	for _, seg := range parts[2:] {
		s := strings.TrimSpace(seg)
		if s == "" {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			return "", "", 0, "", fmt.Errorf("invalid access_and_mode segment %q (expected turns=<n> or persona=<key>)", s)
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "turns":
			if seenTurns {
				return "", "", 0, "", errors.New("duplicate turns option in access_and_mode")
			}
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 0 {
				return "", "", 0, "", fmt.Errorf("invalid turns value %q (must be a non-negative integer)", v)
			}
			maxTurns = n
			seenTurns = true
		case "persona":
			if seenPersona {
				return "", "", 0, "", errors.New("duplicate persona option in access_and_mode")
			}
			if v == "" {
				return "", "", 0, "", errors.New("persona option in access_and_mode must not be empty")
			}
			personaKey = v
			seenPersona = true
		default:
			return "", "", 0, "", fmt.Errorf("unknown access_and_mode option %q (expected turns or persona)", k)
		}
	}
	return access, mode, maxTurns, personaKey, nil
}

type parsedEventCosts struct {
	meterKey     string
	meterCost    int64
	currencyKey  string
	currencyCost int64
	clockKey     string
	clockCost    int64
}

func formatEventCosts(spec campaignpack.EventTypeSpec) string {
	var clauses []string
	if spec.MeterCostKey != "" && spec.MeterCost > 0 {
		clauses = append(clauses, fmt.Sprintf("meter:%s=%d", spec.MeterCostKey, spec.MeterCost))
	}
	if spec.CurrencyKey != "" && spec.CurrencyCost > 0 {
		clauses = append(clauses, fmt.Sprintf("currency:%s=%d", spec.CurrencyKey, spec.CurrencyCost))
	}
	if spec.ClockKey != "" && spec.ClockCost > 0 {
		clauses = append(clauses, fmt.Sprintf("clock:%s=%d", spec.ClockKey, spec.ClockCost))
	}
	return strings.Join(clauses, ", ")
}

func parseEventCosts(raw string) (parsedEventCosts, error) {
	var out parsedEventCosts
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	for _, seg := range strings.Split(raw, ",") {
		clause := strings.TrimSpace(seg)
		if clause == "" {
			continue
		}
		kind, rest, ok := strings.Cut(clause, ":")
		if !ok {
			return out, fmt.Errorf("invalid cost %q (expected meter:<k>=<n>, currency:<k>=<n>, or clock:<k>=<n>)", clause)
		}
		key, valStr, ok := strings.Cut(rest, "=")
		if !ok {
			return out, fmt.Errorf("invalid cost %q (expected <kind>:<key>=<amount>)", clause)
		}
		kind = strings.ToLower(strings.TrimSpace(kind))
		key = strings.TrimSpace(key)
		valStr = strings.TrimSpace(valStr)
		if key == "" {
			return out, fmt.Errorf("invalid cost %q (key must not be empty)", clause)
		}
		amount, err := strconv.ParseInt(valStr, 10, 64)
		if err != nil || amount <= 0 {
			return out, fmt.Errorf("invalid cost %q (amount must be a positive integer)", clause)
		}
		switch kind {
		case "meter":
			if out.meterKey != "" {
				return out, errors.New("duplicate meter cost clause")
			}
			out.meterKey = key
			out.meterCost = amount
		case "currency":
			if out.currencyKey != "" {
				return out, errors.New("duplicate currency cost clause")
			}
			out.currencyKey = key
			out.currencyCost = amount
		case "clock":
			if out.clockKey != "" {
				return out, errors.New("duplicate clock cost clause")
			}
			out.clockKey = key
			out.clockCost = amount
		default:
			return out, fmt.Errorf("unknown cost kind %q (expected meter, currency, or clock)", kind)
		}
	}
	return out, nil
}

func formatEventOutcomeEffects(o *campaignpack.EventOutcomeSpec) string {
	if o == nil {
		return ""
	}
	var clauses []string
	if o.MeterKey != "" && o.MeterDelta != 0 {
		clauses = append(clauses, fmt.Sprintf("meter:%s=%+d", o.MeterKey, o.MeterDelta))
	}
	if o.CurrencyKey != "" && o.CurrencyDelta != 0 {
		clauses = append(clauses, fmt.Sprintf("currency:%s=%+d", o.CurrencyKey, o.CurrencyDelta))
	}
	if o.GrantItemRef != "" {
		clauses = append(clauses, "item:"+o.GrantItemRef)
	}
	if o.ApplyStatus != "" {
		clauses = append(clauses, "+status:"+o.ApplyStatus)
	}
	if o.RemoveStatus != "" {
		clauses = append(clauses, "-status:"+o.RemoveStatus)
	}
	return strings.Join(clauses, ", ")
}

func parseEventOutcome(summaryRaw, effectsRaw string) (*campaignpack.EventOutcomeSpec, error) {
	summary := strings.TrimSpace(summaryRaw)
	effects := strings.TrimSpace(effectsRaw)
	if summary == "" && effects == "" {
		return nil, nil
	}

	out := &campaignpack.EventOutcomeSpec{LedgerSummary: summary}
	if effects == "" {
		return out, nil
	}

	for _, seg := range strings.Split(effects, ",") {
		clause := strings.TrimSpace(seg)
		if clause == "" {
			continue
		}
		lower := strings.ToLower(clause)
		switch {
		case strings.HasPrefix(lower, "+status:"):
			if out.ApplyStatus != "" {
				return nil, errors.New("duplicate +status effect")
			}
			val := strings.TrimSpace(clause[len("+status:"):])
			if val == "" {
				return nil, fmt.Errorf("invalid effect %q (+status ID must not be empty)", clause)
			}
			out.ApplyStatus = val
		case strings.HasPrefix(lower, "-status:"):
			if out.RemoveStatus != "" {
				return nil, errors.New("duplicate -status effect")
			}
			val := strings.TrimSpace(clause[len("-status:"):])
			if val == "" {
				return nil, fmt.Errorf("invalid effect %q (-status ID must not be empty)", clause)
			}
			out.RemoveStatus = val
		default:
			kind, rest, ok := strings.Cut(clause, ":")
			if !ok {
				return nil, fmt.Errorf("invalid effect %q (expected meter:<k>=<±n>, currency:<k>=<±n>, item:<ref>, +status:<id>, or -status:<id>)", clause)
			}
			kind = strings.ToLower(strings.TrimSpace(kind))
			switch kind {
			case "meter":
				if out.MeterKey != "" {
					return nil, errors.New("duplicate meter effect")
				}
				k, v, ok := strings.Cut(rest, "=")
				if !ok {
					return nil, fmt.Errorf("invalid meter effect %q (expected meter:<k>=<±n>)", clause)
				}
				k = strings.TrimSpace(k)
				delta, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				if k == "" || err != nil || delta == 0 {
					return nil, fmt.Errorf("invalid meter effect %q (expected non-empty key and non-zero integer delta)", clause)
				}
				out.MeterKey = k
				out.MeterDelta = delta
			case "currency":
				if out.CurrencyKey != "" {
					return nil, errors.New("duplicate currency effect")
				}
				k, v, ok := strings.Cut(rest, "=")
				if !ok {
					return nil, fmt.Errorf("invalid currency effect %q (expected currency:<k>=<±n>)", clause)
				}
				k = strings.TrimSpace(k)
				delta, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				if k == "" || err != nil || delta == 0 {
					return nil, fmt.Errorf("invalid currency effect %q (expected non-empty key and non-zero integer delta)", clause)
				}
				out.CurrencyKey = k
				out.CurrencyDelta = delta
			case "item":
				if out.GrantItemRef != "" {
					return nil, errors.New("duplicate item effect")
				}
				ref := strings.TrimSpace(rest)
				if ref == "" {
					return nil, fmt.Errorf("invalid item effect %q (item ref must not be empty)", clause)
				}
				out.GrantItemRef = ref
			default:
				return nil, fmt.Errorf("unknown effect kind %q (expected meter, currency, item, +status, or -status)", kind)
			}
		}
	}
	return out, nil
}

func formatEventCheckAndWeight(spec campaignpack.EventTypeSpec) string {
	var parts []string
	if fk := strings.TrimSpace(spec.FormulaKey); fk != "" {
		parts = append(parts, "formula="+fk)
	}
	if sk := strings.TrimSpace(spec.StatKey); sk != "" {
		parts = append(parts, "stat="+sk)
	}
	if spec.InviteWeight > 0 {
		parts = append(parts, fmt.Sprintf("weight=%d", spec.InviteWeight))
	}
	return strings.Join(parts, " | ")
}

func parseEventCheckAndWeight(raw string) (formulaKey, statKey string, inviteWeight int, err error) {
	if strings.TrimSpace(raw) == "" {
		return "", "", 0, nil
	}
	var seenFormula, seenStat, seenWeight bool
	for _, seg := range strings.Split(raw, "|") {
		s := strings.TrimSpace(seg)
		if s == "" {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			return "", "", 0, fmt.Errorf("invalid check_and_weight segment %q (expected formula=<k>, stat=<k>, or weight=<int>)", s)
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "formula":
			if seenFormula {
				return "", "", 0, errors.New("duplicate formula option in check_and_weight")
			}
			if v == "" {
				return "", "", 0, errors.New("formula option in check_and_weight must not be empty")
			}
			formulaKey = v
			seenFormula = true
		case "stat":
			if seenStat {
				return "", "", 0, errors.New("duplicate stat option in check_and_weight")
			}
			if v == "" {
				return "", "", 0, errors.New("stat option in check_and_weight must not be empty")
			}
			statKey = v
			seenStat = true
		case "weight":
			if seenWeight {
				return "", "", 0, errors.New("duplicate weight option in check_and_weight")
			}
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 0 {
				return "", "", 0, fmt.Errorf("invalid weight value %q (must be a non-negative integer)", v)
			}
			inviteWeight = n
			seenWeight = true
		default:
			return "", "", 0, fmt.Errorf("unknown check_and_weight option %q (expected formula, stat, or weight)", k)
		}
	}
	return formulaKey, statKey, inviteWeight, nil
}
