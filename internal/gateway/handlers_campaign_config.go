package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
)

const (
	errManageGuildRequired = "You need **Manage Server** permission to modify campaign configuration."

	// maxAttachmentRedirects caps HTTP redirect hops when fetching a Discord
	// CDN attachment. Every hop is re-validated against Discord CDN hosts.
	maxAttachmentRedirects = 3

	// maxPromptPreviewRunes bounds each prompt-tuning field preview rendered by
	// /campaign-config show so the summary stays scannable in Discord.
	maxPromptPreviewRunes = 80
)

var (
	errAttachmentTooLarge = errors.New("attachment exceeds max size")
	errAttachmentEmpty    = errors.New("attachment is empty")
)

type attachmentHTTPStatusError struct {
	code int
}

func (e attachmentHTTPStatusError) Error() string {
	return fmt.Sprintf("HTTP %d", e.code)
}

// handleCampaignConfig routes /campaign-config subcommands (show, import,
// toggle-module, set-approval). Guild-only; mutating subcommands require
// Manage Server or Administrator permission.
func (g *Gateway) handleCampaignConfig(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("`/campaign-config` can only be used in a server.", true)
	}
	if _, err := g.store.EnsureGuild(ctx, guildID); err != nil {
		return err
	}

	switch ic.subcommand() {
	case "show":
		return g.campaignConfigShow(ctx, ic, guildID)
	case "import":
		return g.campaignConfigImport(ctx, ic, guildID)
	case "toggle-module":
		return g.campaignConfigToggleModule(ctx, ic, guildID)
	case "set-approval":
		return g.campaignConfigSetApproval(ctx, ic, guildID)
	}
	return fmt.Errorf("unknown campaign-config subcommand %q", ic.subcommand())
}

func (g *Gateway) campaignConfigShow(ctx context.Context, ic *ictx, guildID string) error {
	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.log).Error("campaign-config show: parse stored config", "campaign", c.ID, "err", err)
		return ic.reply("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.", true)
	}
	return ic.replyEmbedEphemeral(buildCampaignConfigEmbed(c.Name, pack))
}

func (g *Gateway) campaignConfigImport(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errManageGuildRequired, true)
	}
	att, ok := ic.optAttachment("file")
	if !ok {
		return ic.reply("Please attach a JSON campaign pack file.", true)
	}
	if att.Size > campaignpack.MaxPackBytes {
		return ic.reply(fmt.Sprintf(
			"That file is too large (%d bytes; max %d bytes).",
			att.Size, campaignpack.MaxPackBytes), true)
	}
	if err := validateDiscordAttachmentURL(att.URL); err != nil {
		logging.FromContext(ctx, g.log).Warn("campaign-config import: rejected attachment URL", "err", err)
		return ic.reply("Attachment URL is not a valid Discord CDN HTTPS link.", true)
	}

	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	// Downloading an attachment over HTTP can exceed Discord's 3-second initial
	// response window; defer ephemerally under deferredImportTimeout.
	ctx, cancel, err := ic.ackLong(ctx, true, deferredImportTimeout)
	if err != nil {
		return err
	}
	defer cancel()

	client := newAttachmentHTTPClient(deferredImportTimeout)
	raw, err := fetchAttachment(ctx, client, att.URL, campaignpack.MaxPackBytes)
	if err != nil {
		logging.FromContext(ctx, g.log).Warn("campaign-config import: download failed",
			"campaign", c.ID, "filename", att.Filename, "err", sanitizeURLError(err))
		return ic.followup(attachmentFetchUserMessage(att.Filename, err))
	}

	pack, err := campaignpack.Parse(raw)
	if err != nil {
		return ic.followup(fmt.Sprintf("Invalid campaign pack (`%s`): %v\nNothing was changed.", att.Filename, err))
	}
	canonical, err := pack.Marshal()
	if err != nil {
		return ic.followup(fmt.Sprintf("Invalid campaign pack (`%s`): %v\nNothing was changed.", att.Filename, err))
	}
	if err := g.store.UpdateCampaignConfig(ctx, c.ID, canonical); err != nil {
		return err
	}
	if len(pack.Fronts) > 0 {
		if _, serr := g.store.SyncPackFronts(ctx, c.ID, pack, time.Now().UTC()); serr != nil {
			logging.FromContext(ctx, g.log).Warn("campaign config import: sync pack fronts failed",
				"campaign", c.ID, "err", serr)
		}
	}
	if serr := g.store.SyncBroadcastSchedule(ctx, c.ID, pack, time.Now().UTC()); serr != nil {
		logging.FromContext(ctx, g.log).Warn("campaign config import: sync broadcast schedule failed",
			"campaign", c.ID, "err", serr)
	}

	logging.FromContext(ctx, g.log).Info("campaign config imported",
		"campaign", c.ID, "filename", att.Filename, "bytes", len(canonical), "user", ic.userID())
	return ic.followupLongEphemeral("✅ Imported campaign configuration.\n\n" + formatCampaignConfigSummary(c.Name, pack))
}

func (g *Gateway) campaignConfigToggleModule(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errManageGuildRequired, true)
	}
	module := strings.TrimSpace(ic.optString("module"))
	enabled := ic.optBool("enabled")

	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	canonical, err := applyToggleModule(c.Config, module, enabled)
	if err != nil {
		return ic.reply(fmt.Sprintf("Could not update module `%s`: %v", module, err), true)
	}
	if err := g.store.UpdateCampaignConfig(ctx, c.ID, canonical); err != nil {
		return err
	}

	state := "disabled"
	if enabled {
		state = "enabled"
	}
	logging.FromContext(ctx, g.log).Info("campaign module toggled",
		"campaign", c.ID, "module", module, "enabled", enabled, "user", ic.userID())
	return ic.reply(fmt.Sprintf("✅ Module `%s` is now **%s** for **%s**.", module, state, c.Name), true)
}

func (g *Gateway) campaignConfigSetApproval(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errManageGuildRequired, true)
	}
	kind := strings.TrimSpace(ic.optString("kind"))
	mode := campaignpack.ApprovalMode(strings.TrimSpace(ic.optString("mode")))

	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	canonical, err := applySetApproval(c.Config, kind, mode)
	if err != nil {
		return ic.reply(fmt.Sprintf("Could not update approval policy for `%s`: %v", kind, err), true)
	}
	if err := g.store.UpdateCampaignConfig(ctx, c.ID, canonical); err != nil {
		return err
	}

	logging.FromContext(ctx, g.log).Info("campaign approval policy updated",
		"campaign", c.ID, "kind", kind, "mode", mode, "user", ic.userID())
	return ic.reply(fmt.Sprintf("✅ Approval policy for `%s` set to **`%s`** for **%s**.", kind, mode, c.Name), true)
}

// applyToggleModule parses currentJSON, sets module=enabled, validates, and
// returns canonical JSON ready for persistence.
func applyToggleModule(currentJSON json.RawMessage, module string, enabled bool) (json.RawMessage, error) {
	pack, err := campaignpack.Parse(currentJSON)
	if err != nil {
		return nil, err
	}
	if pack.Modules == nil {
		pack.Modules = make(map[string]bool)
	}
	pack.Modules[module] = enabled
	return pack.Marshal()
}

// applySetApproval parses currentJSON, sets approval_policies[kind]=mode,
// validates, and returns canonical JSON ready for persistence.
func applySetApproval(currentJSON json.RawMessage, kind string, mode campaignpack.ApprovalMode) (json.RawMessage, error) {
	pack, err := campaignpack.Parse(currentJSON)
	if err != nil {
		return nil, err
	}
	if pack.ApprovalPolicies == nil {
		pack.ApprovalPolicies = make(map[string]campaignpack.ApprovalMode)
	}
	pack.ApprovalPolicies[kind] = mode
	return pack.Marshal()
}

// newAttachmentHTTPClient builds a bounded HTTP client for Discord attachment
// downloads. Every redirect hop is re-validated against Discord's CDN over
// HTTPS so a 3xx response cannot pivot the gateway to an internal or non-CDN
// host (SSRF).
func newAttachmentHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxAttachmentRedirects {
				return fmt.Errorf("too many redirects (%d)", len(via))
			}
			if err := validateDiscordAttachmentURL(req.URL.String()); err != nil {
				return fmt.Errorf("redirect blocked: %w", err)
			}
			return nil
		},
	}
}

// validateDiscordAttachmentURL ensures an uploaded attachment URL points to
// Discord's CDN over HTTPS (default port or 443, no userinfo) before the
// gateway makes an outbound request.
func validateDiscordAttachmentURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse URL: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("scheme %q must be https", u.Scheme)
	}
	if u.User != nil {
		return errors.New("URL must not contain userinfo")
	}
	if port := u.Port(); port != "" && port != "443" {
		return fmt.Errorf("port %q is not allowed", port)
	}
	host := strings.ToLower(u.Hostname())
	if host != "cdn.discordapp.com" && host != "media.discordapp.net" {
		return fmt.Errorf("host %q is not an allowed Discord CDN host", host)
	}
	return nil
}

// sanitizeURLError strips query parameters, fragments, and userinfo from any
// wrapped *url.Error so signed Discord CDN tokens are never logged.
func sanitizeURLError(err error) error {
	var uerr *url.Error
	if !errors.As(err, &uerr) {
		return err
	}
	clean := uerr.URL
	if parsed, perr := url.Parse(uerr.URL); perr == nil {
		parsed.RawQuery = ""
		parsed.Fragment = ""
		parsed.User = nil
		clean = parsed.String()
	}
	return fmt.Errorf("%s %s: %w", uerr.Op, clean, uerr.Err)
}

// attachmentFetchUserMessage maps an attachment download error to a short,
// actionable Discord reply without leaking internal URLs or signed query
// parameters.
func attachmentFetchUserMessage(filename string, err error) string {
	switch {
	case errors.Is(err, errAttachmentTooLarge):
		return fmt.Sprintf("File `%s` exceeds the maximum size (%d bytes).", filename, campaignpack.MaxPackBytes)
	case errors.Is(err, errAttachmentEmpty):
		return fmt.Sprintf("File `%s` is empty.", filename)
	default:
		var statusErr attachmentHTTPStatusError
		if errors.As(err, &statusErr) {
			return fmt.Sprintf("Could not download `%s` (HTTP %d). Please try again.", filename, statusErr.code)
		}
		return fmt.Sprintf("Could not download `%s`. Please verify the attachment and try again.", filename)
	}
}

// fetchAttachment downloads rawURL with a hard byte ceiling (maxBytes) so a
// misreported attachment size cannot exhaust gateway memory.
func fetchAttachment(ctx context.Context, client *http.Client, rawURL string, maxBytes int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch attachment: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, attachmentHTTPStatusError{code: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("read attachment: %w", err)
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%w (%d bytes)", errAttachmentTooLarge, maxBytes)
	}
	if len(data) == 0 {
		return nil, errAttachmentEmpty
	}
	return data, nil
}

// buildCampaignConfigEmbed renders a campaign's configuration pack as a
// structured indigo embed with bounded fields (Modules, Channel Bindings,
// Approval Policies, Personas, Formulas, Prompts, Broadcast).
func buildCampaignConfigEmbed(campaignName string, pack *campaignpack.Pack) discord.Embed {
	if pack == nil {
		pack = campaignpack.Default()
	}

	title := discordfmt.Truncate("⚙️ Campaign Config — "+campaignName, maxEmbedTitleRunes)
	footerText := fmt.Sprintf("Schema v%d", pack.Version)

	var modLines []string
	if len(pack.Modules) == 0 {
		modLines = append(modLines, "*(all optional modules off)*")
	} else {
		for _, k := range sortedMapKeys(pack.Modules) {
			state := "off"
			if pack.Modules[k] {
				state = "on"
			}
			modLines = append(modLines, fmt.Sprintf("• `%s`: **%s**", k, state))
		}
	}

	var chLines []string
	if pack.Channels.BroadcastChannelID != "" {
		chLines = append(chLines, fmt.Sprintf("• Broadcast: <#%s>", pack.Channels.BroadcastChannelID))
	}
	if pack.Channels.DowntimeChannelID != "" {
		chLines = append(chLines, fmt.Sprintf("• Downtime: <#%s>", pack.Channels.DowntimeChannelID))
	}
	if pack.Channels.AuditLogChannelID != "" {
		chLines = append(chLines, fmt.Sprintf("• Audit log: <#%s>", pack.Channels.AuditLogChannelID))
	}
	if len(chLines) == 0 {
		chLines = append(chLines, "*(none bound)*")
	}

	var approvalLines []string
	if len(pack.ApprovalPolicies) == 0 {
		approvalLines = append(approvalLines, "*(default: `dm_review`)*")
	} else {
		for _, k := range sortedMapKeys(pack.ApprovalPolicies) {
			approvalLines = append(approvalLines, fmt.Sprintf("• `%s`: `%s`", k, pack.ApprovalPolicies[k]))
		}
	}

	var personaLines []string
	if len(pack.Personas) == 0 {
		personaLines = append(personaLines, "*(none configured)*")
	} else {
		for _, k := range sortedMapKeys(pack.Personas) {
			p := pack.Personas[k]
			line := fmt.Sprintf("• `%s` — **%s**", k, p.Name)
			if p.Style != "" {
				line += " *(" + p.Style + ")*"
			}
			personaLines = append(personaLines, listLine(line))
		}
	}

	var formulaLines []string
	if len(pack.Formulas) == 0 {
		formulaLines = append(formulaLines, "*(none configured)*")
	} else {
		for _, k := range sortedMapKeys(pack.Formulas) {
			formulaLines = append(formulaLines, fmt.Sprintf("• `%s` = `%s`", k, pack.Formulas[k]))
		}
	}

	var promptLines []string
	if pack.Prompts != nil && !pack.Prompts.IsEmpty() {
		promptFields := []struct {
			name string
			val  string
		}{
			{"voice_style", pack.Prompts.VoiceStyle},
			{"art_style", pack.Prompts.ArtStyle},
			{"notes_focus", pack.Prompts.NotesFocus},
			{"prep_focus", pack.Prompts.PrepFocus},
			{"recap_tone", pack.Prompts.RecapTone},
			{"extract_focus", pack.Prompts.ExtractFocus},
			{"critic_focus", pack.Prompts.CriticFocus},
		}
		for _, f := range promptFields {
			trimmed := strings.TrimSpace(f.val)
			if trimmed == "" {
				continue
			}
			n := utf8.RuneCountInString(trimmed)
			promptLines = append(promptLines, fmt.Sprintf("• `%s` (%d runes): %s", f.name, n, formatPromptTuningPreview(trimmed)))
		}
	}
	if len(promptLines) == 0 {
		promptLines = append(promptLines, "*(default prompts)*")
	}

	var broadcastLines []string
	if pack.Broadcast == nil {
		broadcastLines = append(broadcastLines, "*(not configured)*")
	} else {
		cadence := "manual only"
		if pack.Broadcast.ScheduleIntervalHours > 0 {
			cadence = fmt.Sprintf("every %dh", pack.Broadcast.ScheduleIntervalHours)
		}
		broadcastLines = append(broadcastLines, fmt.Sprintf("• Schedule: **%s**", cadence))
		if pack.Broadcast.Title != "" {
			broadcastLines = append(broadcastLines, fmt.Sprintf("• Title: **%s**", pack.Broadcast.Title))
		}
		if pack.Broadcast.PersonaKey != "" {
			broadcastLines = append(broadcastLines, fmt.Sprintf("• Persona: `%s`", pack.Broadcast.PersonaKey))
		}
		if pack.Broadcast.IncludeFronts {
			broadcastLines = append(broadcastLines, "• Includes fronts: **yes**")
		}
	}

	fields := []discord.EmbedField{
		{Name: "Modules", Value: strings.Join(modLines, "\n"), Inline: boolPtr(true)},
		{Name: "Channel Bindings", Value: strings.Join(chLines, "\n"), Inline: boolPtr(true)},
		{Name: "Approval Policies", Value: strings.Join(approvalLines, "\n"), Inline: boolPtr(true)},
		{Name: "Personas", Value: strings.Join(personaLines, "\n"), Inline: boolPtr(false)},
		{Name: "Formulas", Value: strings.Join(formulaLines, "\n"), Inline: boolPtr(false)},
		{Name: "Prompts", Value: strings.Join(promptLines, "\n"), Inline: boolPtr(false)},
		{Name: "Broadcast", Value: strings.Join(broadcastLines, "\n"), Inline: boolPtr(false)},
	}

	return discord.Embed{
		Title:  title,
		Color:  colorIndigo,
		Fields: fitEmbedFields(len([]rune(title))+len([]rune(footerText)), fields),
		Footer: &discord.EmbedFooter{Text: footerText},
	}
}

// formatCampaignConfigSummary renders a deterministic, human-readable Markdown
// summary of a campaign's configuration pack.
func formatCampaignConfigSummary(campaignName string, pack *campaignpack.Pack) string {
	if pack == nil {
		pack = campaignpack.Default()
	}

	var b strings.Builder
	fmt.Fprintf(&b, "⚙️ **Campaign Config — %s** (schema v%d)\n", campaignName, pack.Version)

	b.WriteString("\n**Modules**\n")
	if len(pack.Modules) == 0 {
		b.WriteString("• _(none enabled — all optional modules off)_\n")
	} else {
		for _, k := range sortedMapKeys(pack.Modules) {
			state := "off"
			if pack.Modules[k] {
				state = "on"
			}
			fmt.Fprintf(&b, "• `%s`: **%s**\n", k, state)
		}
	}

	b.WriteString("\n**Personas**\n")
	if len(pack.Personas) == 0 {
		b.WriteString("• _(none configured)_\n")
	} else {
		for _, k := range sortedMapKeys(pack.Personas) {
			p := pack.Personas[k]
			line := fmt.Sprintf("• `%s` — **%s**", k, p.Name)
			if p.Style != "" {
				line += " *(" + p.Style + ")*"
			}
			b.WriteString(listLine(line) + "\n")
		}
	}

	b.WriteString("\n**Channel Bindings**\n")
	var channels []string
	if pack.Channels.BroadcastChannelID != "" {
		channels = append(channels, fmt.Sprintf("• Broadcast: <#%s>", pack.Channels.BroadcastChannelID))
	}
	if pack.Channels.DowntimeChannelID != "" {
		channels = append(channels, fmt.Sprintf("• Downtime: <#%s>", pack.Channels.DowntimeChannelID))
	}
	if pack.Channels.AuditLogChannelID != "" {
		channels = append(channels, fmt.Sprintf("• Audit log: <#%s>", pack.Channels.AuditLogChannelID))
	}
	if len(channels) == 0 {
		b.WriteString("• _(none bound)_\n")
	} else {
		b.WriteString(strings.Join(channels, "\n") + "\n")
	}

	b.WriteString("\n**Formulas**\n")
	if len(pack.Formulas) == 0 {
		b.WriteString("• _(none configured)_\n")
	} else {
		for _, k := range sortedMapKeys(pack.Formulas) {
			fmt.Fprintf(&b, "• `%s` = `%s`\n", k, pack.Formulas[k])
		}
	}

	b.WriteString("\n**Approval Policies**\n")
	if len(pack.ApprovalPolicies) == 0 {
		// Use '*' rather than '_' for italics so the underscore in `dm_review`
		// never interferes with Discord's Markdown parser.
		b.WriteString("• *(default: `dm_review`)*\n")
	} else {
		for _, k := range sortedMapKeys(pack.ApprovalPolicies) {
			fmt.Fprintf(&b, "• `%s`: `%s`\n", k, pack.ApprovalPolicies[k])
		}
	}

	if pack.Broadcast != nil {
		b.WriteString("\n**Broadcast**\n")
		cadence := "manual only"
		if pack.Broadcast.ScheduleIntervalHours > 0 {
			cadence = fmt.Sprintf("every %dh", pack.Broadcast.ScheduleIntervalHours)
		}
		fmt.Fprintf(&b, "• Schedule: **%s**\n", cadence)
		if pack.Broadcast.Title != "" {
			fmt.Fprintf(&b, "• Title: **%s**\n", pack.Broadcast.Title)
		}
		if pack.Broadcast.PersonaKey != "" {
			fmt.Fprintf(&b, "• Persona: `%s`\n", pack.Broadcast.PersonaKey)
		}
		if pack.Broadcast.IncludeFronts {
			b.WriteString("• Includes fronts: **yes**\n")
		}
	}

	if pack.Prompts != nil && !pack.Prompts.IsEmpty() {
		b.WriteString("\n**Prompt Tuning**\n")
		fields := []struct {
			name string
			val  string
		}{
			{"voice_style", pack.Prompts.VoiceStyle},
			{"art_style", pack.Prompts.ArtStyle},
			{"notes_focus", pack.Prompts.NotesFocus},
			{"prep_focus", pack.Prompts.PrepFocus},
			{"recap_tone", pack.Prompts.RecapTone},
			{"extract_focus", pack.Prompts.ExtractFocus},
			{"critic_focus", pack.Prompts.CriticFocus},
		}
		for _, f := range fields {
			trimmed := strings.TrimSpace(f.val)
			if trimmed == "" {
				continue
			}
			n := utf8.RuneCountInString(trimmed)
			fmt.Fprintf(&b, "• `%s` (%d runes): %s\n", f.name, n, formatPromptTuningPreview(trimmed))
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

// formatPromptTuningPreview collapses whitespace to a single line and truncates
// s to maxPromptPreviewRunes on a rune boundary for /campaign-config show.
func formatPromptTuningPreview(s string) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	r := []rune(collapsed)
	if len(r) <= maxPromptPreviewRunes {
		return collapsed
	}
	return string(r[:maxPromptPreviewRunes]) + "…"
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
