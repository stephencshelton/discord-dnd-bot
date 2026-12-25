package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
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

	// configComponentPrefix namespaces interactive component custom IDs for the
	// /campaign-config show section browser and export button (#94).
	configComponentPrefix = "cfg"
	configSectionCustomID = configComponentPrefix + ":section"
	configExportCustomID  = configComponentPrefix + ":export"

	// Section keys for /campaign-config show.
	configSectionOverview   = "overview"
	configSectionModules    = "modules"
	configSectionPersonas   = "personas"
	configSectionEvents     = "events"
	configSectionCatalog    = "catalog"
	configSectionBroadcasts = "broadcasts"
	configSectionDowntime   = "downtime"

	// Pagination sizes for the interactive /campaign-config show browser, sized
	// so every page fits comfortably inside Discord's 1024-char field and
	// 6000-char aggregate embed limits. Personas use 3 per page so full
	// instructions and appearance fit without aggressive truncation.
	configPersonasPerPage = 3
	configEventsPerPage   = 6
	configCatalogPerPage  = 10

	// maxConfigItemPreviewRunes caps long event descriptions and front goals
	// inside config browser pages.
	maxConfigItemPreviewRunes = 140

	// maxConfigPersonaInstructionsRunes and maxConfigPersonaAppearanceRunes cap
	// persona instructions and appearance inside /campaign-config show so 3
	// personas per page render in full without hitting Discord's 1024-char field
	// or 6000-char aggregate embed limits (meta ~100 + 650 + 240 <= 1024).
	maxConfigPersonaInstructionsRunes = 650
	maxConfigPersonaAppearanceRunes   = 240

	// maxConfigSlugRunes bounds the sanitized campaign slug used in exported
	// JSON filenames so attachment names stay short and filesystem-safe.
	maxConfigSlugRunes = 48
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

// handleCampaignConfig routes /campaign-config subcommands (show, export,
// import, toggle-module, set-approval, edit-persona, edit-prompts,
// edit-broadcast, edit-event, edit-event-outcomes). Guild-only; mutating
// subcommands require Manage Server or Administrator permission.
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
	case "export":
		return g.campaignConfigExport(ctx, ic, guildID)
	case "import":
		return g.campaignConfigImport(ctx, ic, guildID)
	case "toggle-module":
		return g.campaignConfigToggleModule(ctx, ic, guildID)
	case "set-approval":
		return g.campaignConfigSetApproval(ctx, ic, guildID)
	case "edit-persona":
		return g.campaignConfigEditPersona(ctx, ic, guildID)
	case "edit-prompts":
		return g.campaignConfigEditPrompts(ctx, ic, guildID)
	case "edit-broadcast":
		return g.campaignConfigEditBroadcast(ctx, ic, guildID)
	case "edit-event":
		return g.campaignConfigEditEvent(ctx, ic, guildID)
	case "edit-event-outcomes":
		return g.campaignConfigEditEventOutcomes(ctx, ic, guildID)
	}
	return fmt.Errorf("unknown campaign-config subcommand %q", ic.subcommand())
}

func (g *Gateway) campaignConfigShow(ctx context.Context, ic *ictx, guildID string) error {
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.log).Error("campaign-config show: parse stored config", "campaign", c.ID, "err", err)
		return ic.reply("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.", true)
	}
	embed, comps := buildCampaignConfigSectionView(c.Name, pack, configSectionOverview, 0)
	return ic.replyEmbedComponents(embed, comps, true)
}

func (g *Gateway) campaignConfigExport(ctx context.Context, ic *ictx, guildID string) error {
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.log).Error("campaign-config export: parse stored config", "campaign", c.ID, "err", err)
		return ic.reply("The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`.", true)
	}
	filename, content, data, err := formatConfigExportPayload(c.Name, pack)
	if err != nil {
		logging.FromContext(ctx, g.log).Error("campaign-config export: marshal pack", "campaign", c.ID, "err", err)
		return ic.reply("Could not serialize the campaign configuration pack.", true)
	}
	return ic.replyFile(content, filename, data, true)
}

func (g *Gateway) handleConfigSelectMenu(ctx context.Context, e *events.ComponentInteractionCreate, data discord.SelectMenuInteractionData) {
	strData, ok := data.(discord.StringSelectMenuInteractionData)
	if !ok || data.CustomID() != configSectionCustomID || len(strData.Values) == 0 {
		return
	}
	chID, parentID := interactionChannelPair(componentGuildID(e) != "", e.Channel())
	c, pack, errMsg := g.loadCampaignConfigForComponent(ctx, componentGuildID(e), chID, parentID)
	if errMsg != "" {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: errMsg,
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	section := normalizeConfigSection(strData.Values[0])
	embed, comps := buildCampaignConfigSectionView(c.Name, pack, section, 0)
	_ = e.UpdateMessage(discord.MessageUpdate{
		Embeds:     &[]discord.Embed{embed},
		Components: &comps,
	})
}

func (g *Gateway) handleConfigButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	action, section, page, ok := parseConfigButtonCustomID(data.CustomID())
	if !ok {
		return
	}
	chID, parentID := interactionChannelPair(componentGuildID(e) != "", e.Channel())
	c, pack, errMsg := g.loadCampaignConfigForComponent(ctx, componentGuildID(e), chID, parentID)
	if errMsg != "" {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: errMsg,
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	switch action {
	case "page":
		embed, comps := buildCampaignConfigSectionView(c.Name, pack, section, page)
		_ = e.UpdateMessage(discord.MessageUpdate{
			Embeds:     &[]discord.Embed{embed},
			Components: &comps,
		})
	case "export":
		filename, content, payload, err := formatConfigExportPayload(c.Name, pack)
		if err != nil {
			logging.FromContext(ctx, g.logger()).Error("campaign-config export button: marshal pack", "campaign", c.ID, "err", err)
			_ = e.CreateMessage(discord.MessageCreate{
				Content: "Could not serialize the campaign configuration pack.",
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}
		_ = e.CreateMessage(discord.MessageCreate{
			Content: content,
			Files:   []*discord.File{discord.NewFile(filename, "", bytes.NewReader(payload))},
			Flags:   discord.MessageFlagEphemeral,
		})
	}
}

func (g *Gateway) loadCampaignConfigForComponent(ctx context.Context, guildID, channelID, parentChannelID string) (*db.Campaign, *campaignpack.Pack, string) {
	if guildID == "" {
		return nil, nil, "`/campaign-config` can only be used in a server."
	}
	c, err := g.activeCampaignForChannel(ctx, guildID, channelID, parentChannelID)
	if err != nil {
		return nil, nil, err.Error()
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Error("campaign-config component: parse stored config", "campaign", c.ID, "err", err)
		return nil, nil, "The stored campaign config could not be parsed. Re-import a valid JSON pack with `/campaign-config import`."
	}
	return c, pack, ""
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

	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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

	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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

	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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

type configSectionSpec struct {
	key         string
	label       string
	description string
}

var configSectionSpecs = []configSectionSpec{
	{key: configSectionOverview, label: "Overview", description: "Summary counts, channels & schema version"},
	{key: configSectionModules, label: "Modules & Policies", description: "Enabled modules, approval policies & formulas"},
	{key: configSectionPersonas, label: "Personas", description: "Configured NPC/host personas & voice styles"},
	{key: configSectionEvents, label: "Events", description: "Downtime & invite-only event types"},
	{key: configSectionCatalog, label: "Catalog", description: "Storefront items & crafting recipes"},
	{key: configSectionBroadcasts, label: "Broadcasts & Prompts", description: "Broadcast schedule & all 7 PromptTuning fields"},
	{key: configSectionDowntime, label: "Downtime & Invites", description: "Downtime budget meter, invite rolls & fronts"},
}

func normalizeConfigSection(raw string) string {
	for _, s := range configSectionSpecs {
		if s.key == raw {
			return s.key
		}
	}
	return configSectionOverview
}

func configSectionLabel(section string) string {
	for _, s := range configSectionSpecs {
		if s.key == section {
			return s.label
		}
	}
	return "Overview"
}

// parseConfigButtonCustomID parses button custom IDs under the "cfg:" prefix:
//   - "cfg:export" -> ("export", "", 0, true)
//   - "cfg:page:<section>:<page>" -> ("page", section, page, true)
func parseConfigButtonCustomID(id string) (action, section string, page int, ok bool) {
	if id == configExportCustomID {
		return "export", "", 0, true
	}
	parts := strings.Split(id, ":")
	if len(parts) != 4 || parts[0] != configComponentPrefix || parts[1] != "page" {
		return "", "", 0, false
	}
	sec := normalizeConfigSection(parts[2])
	if sec != parts[2] {
		return "", "", 0, false
	}
	p, err := strconv.Atoi(parts[3])
	if err != nil || p < 0 {
		return "", "", 0, false
	}
	return "page", sec, p, true
}

// sanitizeConfigSlug turns a campaign name into a safe lowercase ASCII filename
// slug, falling back to "campaign" when no ASCII alphanumerics exist.
func sanitizeConfigSlug(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			if b.Len() >= maxConfigSlugRunes {
				break
			}
			b.WriteRune(r)
			prevDash = false
		default:
			if b.Len() > 0 && !prevDash && b.Len() < maxConfigSlugRunes {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "campaign"
	}
	return slug
}

// formatConfigExportPayload serializes pack as pretty-printed JSON and builds
// the filename and short ephemeral message shared by /campaign-config export
// and the cfg:export button.
func formatConfigExportPayload(campaignName string, pack *campaignpack.Pack) (filename, content string, data []byte, err error) {
	if pack == nil {
		pack = campaignpack.Default()
	}
	raw, err := pack.Marshal()
	if err != nil {
		return "", "", nil, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return "", "", nil, fmt.Errorf("indent campaign pack JSON: %w", err)
	}
	pretty.WriteByte('\n')

	filename = fmt.Sprintf("campaign-config-%s.json", sanitizeConfigSlug(campaignName))
	content = fmt.Sprintf(
		"📥 Exported configuration for **%s** (Schema v%d). Re-import edits with `/campaign-config import`.",
		campaignName, pack.Version,
	)
	return filename, content, pretty.Bytes(), nil
}

// buildCampaignConfigSectionView renders one section (and page, when paginated)
// of the interactive /campaign-config show browser along with its section
// selector and pagination/export controls (#94). Components is always non-nil
// so Discord UpdateMessage edits cleanly in-place.
func buildCampaignConfigSectionView(
	campaignName string,
	pack *campaignpack.Pack,
	section string,
	page int,
) (discord.Embed, []discord.LayoutComponent) {
	if pack == nil {
		pack = campaignpack.Default()
	}
	section = normalizeConfigSection(section)

	var (
		fields     []discord.EmbedField
		totalPages = 1
	)
	switch section {
	case configSectionOverview:
		fields = buildConfigOverviewFields(pack)
	case configSectionModules:
		fields = buildConfigModulesFields(pack)
	case configSectionPersonas:
		fields, page, totalPages = buildConfigPersonasFields(pack, page)
	case configSectionEvents:
		fields, page, totalPages = buildConfigEventsFields(pack, page)
	case configSectionCatalog:
		fields, page, totalPages = buildConfigCatalogFields(pack, page)
	case configSectionBroadcasts:
		fields = buildConfigBroadcastsFields(pack)
	case configSectionDowntime:
		fields = buildConfigDowntimeFields(pack)
	}

	title := discordfmt.Truncate(
		fmt.Sprintf("⚙️ Campaign Config — %s · %s", campaignName, configSectionLabel(section)),
		maxEmbedTitleRunes,
	)
	footerText := fmt.Sprintf("Schema v%d", pack.Version)
	if totalPages > 1 {
		footerText = fmt.Sprintf("Schema v%d · Page %d/%d", pack.Version, page+1, totalPages)
	}
	footerText = discordfmt.Truncate(footerText, maxEmbedFooterRunes)

	embed := discord.Embed{
		Title:  title,
		Color:  colorIndigo,
		Fields: fitEmbedFields(len([]rune(title))+len([]rune(footerText)), fields),
		Footer: &discord.EmbedFooter{Text: footerText},
	}
	return embed, buildConfigBrowserComponents(section, page, totalPages)
}

func buildConfigBrowserComponents(section string, page, totalPages int) []discord.LayoutComponent {
	opts := make([]discord.StringSelectMenuOption, 0, len(configSectionSpecs))
	for _, s := range configSectionSpecs {
		opt := discord.NewStringSelectMenuOption(s.label, s.key).
			WithDescription(s.description)
		if s.key == section {
			opt = opt.WithDefault(true)
		}
		opts = append(opts, opt)
	}

	row1 := discord.NewActionRow(
		discord.NewStringSelectMenu(configSectionCustomID, "Select a configuration section...", opts...),
	)

	controls := make([]discord.InteractiveComponent, 0, 3)
	if totalPages > 1 {
		prevPage := max(page-1, 0)
		nextPage := min(page+1, totalPages-1)
		prevBtn := discord.NewSecondaryButton("◀ Prev", fmt.Sprintf("%s:page:%s:%d", configComponentPrefix, section, prevPage))
		if page <= 0 {
			prevBtn = prevBtn.AsDisabled()
		}
		nextBtn := discord.NewSecondaryButton("Next ▶", fmt.Sprintf("%s:page:%s:%d", configComponentPrefix, section, nextPage))
		if page >= totalPages-1 {
			nextBtn = nextBtn.AsDisabled()
		}
		controls = append(controls, prevBtn, nextBtn)
	}
	controls = append(controls, discord.NewSecondaryButton("📥 Export JSON", configExportCustomID))
	row2 := discord.NewActionRow(controls...)

	return []discord.LayoutComponent{row1, row2}
}

func clampPage(page, totalItems, pageSize int) (clampedPage, totalPages, start, end int) {
	if totalItems <= 0 || pageSize <= 0 {
		return 0, 1, 0, 0
	}
	totalPages = (totalItems + pageSize - 1) / pageSize
	if page < 0 {
		page = 0
	}
	if page >= totalPages {
		page = totalPages - 1
	}
	start = page * pageSize
	end = min(start+pageSize, totalItems)
	return page, totalPages, start, end
}

func buildConfigOverviewFields(pack *campaignpack.Pack) []discord.EmbedField {
	enabledModules := 0
	for _, on := range pack.Modules {
		if on {
			enabledModules++
		}
	}
	dmOnlyEvents := 0
	for _, ev := range pack.Events {
		if ev.IsDMOnly() {
			dmOnlyEvents++
		}
	}
	eventSummary := fmt.Sprintf("**%d**", len(pack.Events))
	if dmOnlyEvents > 0 {
		eventSummary = fmt.Sprintf("**%d** (%d 🔒 invite-only)", len(pack.Events), dmOnlyEvents)
	}

	itemCount, recipeCount := 0, 0
	if pack.Catalog != nil {
		itemCount = len(pack.Catalog.Items)
		recipeCount = len(pack.Catalog.Recipes)
	}

	promptCount := 0
	for _, f := range allPromptTuningFields(pack.Prompts) {
		if strings.TrimSpace(f.val) != "" {
			promptCount++
		}
	}

	broadcastSummary := "not configured"
	if pack.Broadcast != nil {
		if pack.Broadcast.ScheduleIntervalHours > 0 {
			broadcastSummary = fmt.Sprintf("every **%dh**", pack.Broadcast.ScheduleIntervalHours)
		} else {
			broadcastSummary = "manual only"
		}
	}

	downtimeSummary := "not configured"
	if pack.DowntimeBudget != nil {
		downtimeSummary = fmt.Sprintf("`%s` (+%d/session)", pack.DowntimeBudget.MeterKey, pack.DowntimeBudget.RefillAmount)
	}
	inviteSummary := "not configured"
	if pack.InviteRoll != nil {
		inviteSummary = fmt.Sprintf("**%d%%** chance", pack.InviteRoll.ChancePercent)
	}

	summaryLines := []string{
		fmt.Sprintf("• Modules: **%d/%d** enabled · Policies: **%d** · Formulas: **%d**",
			enabledModules, len(pack.Modules), len(pack.ApprovalPolicies), len(pack.Formulas)),
		fmt.Sprintf("• Personas: **%d** · Events: %s", len(pack.Personas), eventSummary),
		fmt.Sprintf("• Catalog: **%d** items, **%d** recipes · World Fronts: **%d**", itemCount, recipeCount, len(pack.Fronts)),
		fmt.Sprintf("• Broadcast: %s · Prompt Tuning: **%d/7** set", broadcastSummary, promptCount),
		fmt.Sprintf("• Downtime Budget: %s · Invite Rolls: %s", downtimeSummary, inviteSummary),
	}

	chLines := configChannelBindingLines(pack.Channels)

	return []discord.EmbedField{
		{Name: "Configuration Summary", Value: strings.Join(summaryLines, "\n"), Inline: boolPtr(false)},
		{Name: "Channel Bindings", Value: strings.Join(chLines, "\n"), Inline: boolPtr(false)},
	}
}

func configChannelBindingLines(ch campaignpack.ChannelBindings) []string {
	var chLines []string
	if ch.BroadcastChannelID != "" {
		chLines = append(chLines, fmt.Sprintf("• Broadcast: <#%s>", ch.BroadcastChannelID))
	}
	if ch.DowntimeChannelID != "" {
		chLines = append(chLines, fmt.Sprintf("• Downtime: <#%s>", ch.DowntimeChannelID))
	}
	if ch.AuditLogChannelID != "" {
		chLines = append(chLines, fmt.Sprintf("• Audit log: <#%s>", ch.AuditLogChannelID))
	}
	if len(chLines) == 0 {
		chLines = append(chLines, "*(none bound)*")
	}
	return chLines
}

func buildConfigModulesFields(pack *campaignpack.Pack) []discord.EmbedField {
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

	var approvalLines []string
	if len(pack.ApprovalPolicies) == 0 {
		approvalLines = append(approvalLines, "*(default: `dm_review`)*")
	} else {
		for _, k := range sortedMapKeys(pack.ApprovalPolicies) {
			approvalLines = append(approvalLines, fmt.Sprintf("• `%s`: `%s`", k, pack.ApprovalPolicies[k]))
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

	fields := []discord.EmbedField{
		{Name: "Modules", Value: strings.Join(modLines, "\n"), Inline: boolPtr(true)},
		{Name: "Approval Policies", Value: strings.Join(approvalLines, "\n"), Inline: boolPtr(true)},
	}
	fields = append(fields, chunkLinesIntoFields("Formulas", formulaLines)...)
	return fields
}

func buildConfigPersonasFields(pack *campaignpack.Pack, page int) ([]discord.EmbedField, int, int) {
	keys := sortedMapKeys(pack.Personas)
	if len(keys) == 0 {
		return []discord.EmbedField{
			{Name: "Personas", Value: "*(none configured)*", Inline: boolPtr(false)},
		}, 0, 1
	}
	page, totalPages, start, end := clampPage(page, len(keys), configPersonasPerPage)
	fields := make([]discord.EmbedField, 0, end-start)
	for _, k := range keys[start:end] {
		p := pack.Personas[k]
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = k
		}
		var details []string
		var meta []string
		if s := strings.TrimSpace(p.Style); s != "" {
			meta = append(meta, "Style: *"+discordfmt.Truncate(s, maxPromptPreviewRunes)+"*")
		}
		if p.Color > 0 {
			meta = append(meta, fmt.Sprintf("Color: `#%06X`", p.Color))
		}
		if len(meta) > 0 {
			details = append(details, strings.Join(meta, " · "))
		}
		if instr := strings.TrimSpace(p.Instructions); instr != "" {
			collapsed := strings.Join(strings.Fields(instr), " ")
			details = append(details, discordfmt.Truncate(collapsed, maxConfigPersonaInstructionsRunes))
		}
		if app := strings.TrimSpace(p.Appearance); app != "" {
			collapsed := strings.Join(strings.Fields(app), " ")
			details = append(details, "Appearance: "+discordfmt.Truncate(collapsed, maxConfigPersonaAppearanceRunes))
		}
		if len(details) == 0 {
			details = append(details, "*(no style, instructions, or appearance)*")
		}
		fields = append(fields, discord.EmbedField{
			Name:   fmt.Sprintf("`%s` — %s", k, name),
			Value:  strings.Join(details, "\n"),
			Inline: boolPtr(false),
		})
	}
	return fields, page, totalPages
}

func buildConfigEventsFields(pack *campaignpack.Pack, page int) ([]discord.EmbedField, int, int) {
	keys := sortedMapKeys(pack.Events)
	if len(keys) == 0 {
		return []discord.EmbedField{
			{Name: "Events", Value: "*(none configured)*", Inline: boolPtr(false)},
		}, 0, 1
	}
	page, totalPages, start, end := clampPage(page, len(keys), configEventsPerPage)
	fields := make([]discord.EmbedField, 0, end-start)
	for _, k := range keys[start:end] {
		spec := pack.Events[k]
		label := strings.TrimSpace(spec.Label)
		if label == "" {
			label = k
		}
		fieldName := fmt.Sprintf("`%s` — %s", k, label)
		if spec.IsDMOnly() {
			fieldName += " 🔒"
		}
		meta := []string{
			formatEventModeCompact(spec),
			"Cost: " + formatEventCompactCosts(spec),
		}
		if pk := strings.TrimSpace(spec.PersonaKey); pk != "" {
			meta = append(meta, "Persona: `"+pk+"`")
		}
		if fk := strings.TrimSpace(spec.FormulaKey); fk != "" {
			meta = append(meta, "Formula: `"+fk+"`")
		}
		if spec.IsDMOnly() && spec.InviteWeight > 0 {
			meta = append(meta, fmt.Sprintf("Weight: %d", spec.InviteWeight))
		}
		lines := []string{strings.Join(meta, " · ")}
		if desc := strings.TrimSpace(spec.Description); desc != "" {
			collapsed := strings.Join(strings.Fields(desc), " ")
			lines = append(lines, discordfmt.Truncate(collapsed, maxConfigItemPreviewRunes))
		}
		fields = append(fields, discord.EmbedField{
			Name:   fieldName,
			Value:  strings.Join(lines, "\n"),
			Inline: boolPtr(false),
		})
	}
	return fields, page, totalPages
}

type configCatalogEntry struct {
	isRecipe bool
	key      string
}

func buildConfigCatalogFields(pack *campaignpack.Pack, page int) ([]discord.EmbedField, int, int) {
	if pack.Catalog == nil || (len(pack.Catalog.Items) == 0 && len(pack.Catalog.Recipes) == 0) {
		return []discord.EmbedField{
			{Name: "Catalog", Value: "*(no storefront items or crafting recipes configured)*", Inline: boolPtr(false)},
		}, 0, 1
	}

	itemKeys := sortedMapKeys(pack.Catalog.Items)
	recipeKeys := sortedMapKeys(pack.Catalog.Recipes)
	entries := make([]configCatalogEntry, 0, len(itemKeys)+len(recipeKeys))
	for _, k := range itemKeys {
		entries = append(entries, configCatalogEntry{isRecipe: false, key: k})
	}
	for _, k := range recipeKeys {
		entries = append(entries, configCatalogEntry{isRecipe: true, key: k})
	}

	page, totalPages, start, end := clampPage(page, len(entries), configCatalogPerPage)
	var itemLines, recipeLines []string
	for _, e := range entries[start:end] {
		if !e.isRecipe {
			it := pack.Catalog.Items[e.key]
			var parts []string
			if cat := strings.TrimSpace(it.Category); cat != "" {
				parts = append(parts, cat)
			}
			if it.Price > 0 && it.CurrencyKey != "" {
				parts = append(parts, fmt.Sprintf("%d %s", it.Price, it.CurrencyKey))
			}
			if it.ClockCost > 0 && it.ClockKey != "" {
				parts = append(parts, fmt.Sprintf("%d %s", it.ClockCost, it.ClockKey))
			}
			if qty := it.EffectiveQuantity(); qty > 1 {
				parts = append(parts, fmt.Sprintf("x%d", qty))
			}
			if it.StockLimit > 0 {
				parts = append(parts, fmt.Sprintf("stock %d", it.StockLimit))
			}
			line := fmt.Sprintf("• `%s` — **%s**", e.key, it.Name)
			if len(parts) > 0 {
				line += " · " + strings.Join(parts, " · ")
			}
			itemLines = append(itemLines, line)
		} else {
			rec := pack.Catalog.Recipes[e.key]
			var parts []string
			if cat := strings.TrimSpace(rec.Category); cat != "" {
				parts = append(parts, cat)
			}
			if len(rec.Inputs) > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", len(rec.Inputs), plural(len(rec.Inputs), "input", "inputs")))
			}
			if rec.CurrencyCost > 0 && rec.CurrencyKey != "" {
				parts = append(parts, fmt.Sprintf("%d %s", rec.CurrencyCost, rec.CurrencyKey))
			}
			if rec.ClockCost > 0 && rec.ClockKey != "" {
				parts = append(parts, fmt.Sprintf("%d %s", rec.ClockCost, rec.ClockKey))
			}
			if fk := strings.TrimSpace(rec.FormulaKey); fk != "" {
				parts = append(parts, "DC `"+fk+"`")
			}
			if qty := rec.EffectiveOutputQuantity(); qty > 1 {
				parts = append(parts, fmt.Sprintf("-> x%d", qty))
			}
			line := fmt.Sprintf("• `%s` — **%s**", e.key, rec.Name)
			if len(parts) > 0 {
				line += " · " + strings.Join(parts, " · ")
			}
			recipeLines = append(recipeLines, line)
		}
	}

	var fields []discord.EmbedField
	if len(itemLines) > 0 {
		fields = append(fields, chunkLinesIntoFields("🛒 Storefront Items", itemLines)...)
	}
	if len(recipeLines) > 0 {
		fields = append(fields, chunkLinesIntoFields("⚒️ Crafting Recipes", recipeLines)...)
	}
	return fields, page, totalPages
}

type promptTuningField struct {
	name string
	val  string
}

func allPromptTuningFields(p *campaignpack.PromptTuning) []promptTuningField {
	if p == nil {
		p = &campaignpack.PromptTuning{}
	}
	return []promptTuningField{
		{"voice_style", p.VoiceStyle},
		{"art_style", p.ArtStyle},
		{"notes_focus", p.NotesFocus},
		{"prep_focus", p.PrepFocus},
		{"recap_tone", p.RecapTone},
		{"extract_focus", p.ExtractFocus},
		{"critic_focus", p.CriticFocus},
	}
}

func buildConfigBroadcastsFields(pack *campaignpack.Pack) []discord.EmbedField {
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
		if len(pack.Broadcast.BackgroundTemplates) > 0 {
			broadcastLines = append(broadcastLines, fmt.Sprintf("• Background templates: **%d**", len(pack.Broadcast.BackgroundTemplates)))
		}
	}

	promptLines := make([]string, 0, 7)
	for _, f := range allPromptTuningFields(pack.Prompts) {
		trimmed := strings.TrimSpace(f.val)
		if trimmed == "" {
			promptLines = append(promptLines, fmt.Sprintf("• `%s`: *(default)*", f.name))
			continue
		}
		n := utf8.RuneCountInString(trimmed)
		promptLines = append(promptLines, fmt.Sprintf("• `%s` (%d runes): %s", f.name, n, formatPromptTuningPreview(trimmed)))
	}

	fields := []discord.EmbedField{
		{Name: "Broadcast Schedule", Value: strings.Join(broadcastLines, "\n"), Inline: boolPtr(false)},
	}
	fields = append(fields, chunkLinesIntoFields("Prompt Tuning (7 fields)", promptLines)...)
	return fields
}

func buildConfigDowntimeFields(pack *campaignpack.Pack) []discord.EmbedField {
	var budgetLines []string
	if pack.DowntimeBudget == nil {
		budgetLines = append(budgetLines, "*(not configured)*")
	} else {
		b := pack.DowntimeBudget
		budgetLines = append(budgetLines, fmt.Sprintf("• Meter: `%s` (**%s**)", b.MeterKey, b.EffectiveLabel()))
		line := fmt.Sprintf("• Refill: **+%d** per session", b.RefillAmount)
		if b.MaxAmount > 0 {
			line += fmt.Sprintf(" (cap **%d**)", b.MaxAmount)
		}
		budgetLines = append(budgetLines, line)
	}

	var inviteLines []string
	if pack.InviteRoll == nil {
		inviteLines = append(inviteLines, "*(not configured)*")
	} else {
		ir := pack.InviteRoll
		inviteLines = append(inviteLines, fmt.Sprintf("• Trigger chance: **%d%%** per active PC", ir.ChancePercent))
		if ir.MaxPerSession > 0 {
			inviteLines = append(inviteLines, fmt.Sprintf("• Max per session: **%d**", ir.MaxPerSession))
		} else {
			inviteLines = append(inviteLines, "• Max per session: *(party size)*")
		}
	}

	fields := []discord.EmbedField{
		{Name: "Downtime Budget", Value: strings.Join(budgetLines, "\n"), Inline: boolPtr(true)},
		{Name: "Invite Rolls", Value: strings.Join(inviteLines, "\n"), Inline: boolPtr(true)},
	}

	if len(pack.Fronts) == 0 {
		fields = append(fields, discord.EmbedField{
			Name:   "World Fronts",
			Value:  "*(none configured)*",
			Inline: boolPtr(false),
		})
	} else {
		frontLines := make([]string, 0, len(pack.Fronts))
		for _, k := range sortedMapKeys(pack.Fronts) {
			f := pack.Fronts[k]
			var meta []string
			meta = append(meta, fmt.Sprintf("max %d", f.EffectiveMaxProgress()))
			if f.ScheduleIntervalHours > 0 {
				meta = append(meta, fmt.Sprintf("every %dh", f.ScheduleIntervalHours))
			} else {
				meta = append(meta, "manual")
			}
			if df := strings.TrimSpace(f.DifficultyFormula); df != "" {
				meta = append(meta, "DC `"+df+"`")
			}
			if f.Modifier != 0 {
				meta = append(meta, fmt.Sprintf("%+d", f.Modifier))
			}
			if len(f.TriggerRules) > 0 {
				meta = append(meta, fmt.Sprintf("%d %s", len(f.TriggerRules), plural(len(f.TriggerRules), "trigger", "triggers")))
			}
			line := fmt.Sprintf("• `%s` — **%s** (%s)", k, f.Name, strings.Join(meta, " · "))
			if g := strings.TrimSpace(f.Goal); g != "" {
				line += " — " + discordfmt.Truncate(strings.Join(strings.Fields(g), " "), maxPromptPreviewRunes)
			}
			frontLines = append(frontLines, line)
		}
		fields = append(fields, chunkLinesIntoFields("World Fronts", frontLines)...)
	}
	return fields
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
