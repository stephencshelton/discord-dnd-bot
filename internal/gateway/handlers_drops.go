package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
)

const (
	// dropComponentPrefix namespaces all sealed-drop component custom IDs
	// ("drop:select", "drop:back", "drop:history", "drop:<open|accept|decline>:<uuid>").
	dropComponentPrefix = "drop"
	dropSendModalPrefix = dropComponentPrefix + ":sendmodal"
	dropSelectCustomID  = dropComponentPrefix + ":select"
	dropBackCustomID    = dropComponentPrefix + ":back"
	dropHistoryCustomID = dropComponentPrefix + ":history"

	// dropDraftTTL bounds how long /drop send composer metadata lives in memory
	// waiting for the DM to submit the modal. Matches Discord's 15-minute
	// interaction window so abandoned modals never leak unbounded memory.
	dropDraftTTL = 15 * time.Minute

	// defaultDropEmbedColor is the indigo accent used when a drop has no
	// campaign-pack persona color configured.
	defaultDropEmbedColor = colorIndigo

	// dropListLimit caps how many pending drops /drops list fetches at once,
	// matching Discord's 25-option String Select Menu limit.
	dropListLimit = maxDiscordSelectOptions

	// Discord protocol hard caps for interactive components and embeds
	// (fixed by Discord's API, not deployment tuning knobs).
	maxDropButtonLabelRunes = 80
	maxDropEmbedTitleRunes  = maxEmbedTitleRunes
	maxDropEmbedDescRunes   = 4096

	// dropHistoryTruncatedNotice is appended when rendered /drops history
	// entries exceed Discord's 4096-rune embed description limit so players know
	// older entries were cut off and can pass a smaller limit.
	dropHistoryTruncatedNotice = "\n\n*(History truncated to fit Discord's embed limit. Pass a smaller `limit` to read fewer drops in full.)*"
)

// dropDraft stashes validated slash-option metadata between `/drop send`
// (which opens the 3-field prose modal) and the modal submission callback.
type dropDraft struct {
	guildID      string
	campaignID   uuid.UUID
	authorUserID string
	recipientID  string
	kind         drops.Kind
	personaKey   string
	optInTag     string
	payload      drops.RevealPayload
	createdAt    time.Time
}

// dropDraftStore is a mutex-protected, TTL-bounded one-shot cache for in-flight
// `/drop send` modal compositions. Expired entries are pruned on every write
// and read so abandoned modals cannot cause unbounded memory growth.
type dropDraftStore struct {
	mu     sync.Mutex
	ttl    time.Duration
	now    func() time.Time
	drafts map[string]dropDraft
}

func newDropDraftStore(ttl time.Duration) *dropDraftStore {
	if ttl <= 0 {
		ttl = dropDraftTTL
	}
	return &dropDraftStore{
		ttl:    ttl,
		now:    time.Now,
		drafts: make(map[string]dropDraft),
	}
}

func (s *dropDraftStore) purgeExpiredLocked(now time.Time) {
	for k, d := range s.drafts {
		if now.Sub(d.createdAt) >= s.ttl {
			delete(s.drafts, k)
		}
	}
}

func (s *dropDraftStore) put(d dropDraft) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.purgeExpiredLocked(now)
	token := uuid.New().String()
	d.createdAt = now
	s.drafts[token] = d
	return token
}

// consumeFor atomically verifies that token exists, is unexpired, and belongs
// to (guildID, userID) BEFORE deleting it, so a mismatched caller cannot burn
// the author's in-flight draft.
func (s *dropDraftStore) consumeFor(token, guildID, userID string) (dropDraft, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.purgeExpiredLocked(now)
	d, ok := s.drafts[token]
	if !ok {
		return dropDraft{}, false
	}
	if d.guildID != guildID || d.authorUserID != userID {
		return dropDraft{}, false
	}
	delete(s.drafts, token)
	return d, true
}

func (g *Gateway) getDropDrafts() *dropDraftStore {
	if g.dropDrafts == nil {
		g.dropDrafts = newDropDraftStore(dropDraftTTL)
	}
	return g.dropDrafts
}

func formatDropSendModalID(token string) string {
	return dropSendModalPrefix + ":" + token
}

func parseDropSendModalID(id string) (token string, ok bool) {
	prefix := dropSendModalPrefix + ":"
	if !strings.HasPrefix(id, prefix) || len(id) > maxDiscordCustomIDBytes {
		return "", false
	}
	token = strings.TrimPrefix(id, prefix)
	if token == "" || strings.Contains(token, ":") {
		return "", false
	}
	return token, true
}

func buildDropSendModal(token string, kind drops.Kind) discord.ModalCreate {
	modalTitle := "Compose Sealed Drop"
	switch kind {
	case drops.KindOffer:
		modalTitle = "Compose Sealed Offer"
	case drops.KindMessage:
		modalTitle = "Compose Sealed Message"
	case drops.KindContainer:
		modalTitle = "Compose Sealed Container"
	}
	titleInput := discord.NewShortTextInput("title").
		WithRequired(true).
		WithMaxLength(drops.MaxTitleRunes).
		WithPlaceholder("Short sealed drop title")
	summaryInput := discord.NewParagraphTextInput("summary").
		WithRequired(true).
		WithMaxLength(drops.MaxSummaryRunes).
		WithPlaceholder("Teaser shown before opening or accepting")
	revealInput := discord.NewParagraphTextInput("reveal").
		WithRequired(true).
		WithMaxLength(drops.MaxRevealTextRunes).
		WithPlaceholder("Private reveal text shown after claiming")

	return discord.NewModalCreate(formatDropSendModalID(token), modalTitle).
		AddLabel("Title", titleInput).
		AddLabel("Teaser Summary", summaryInput).
		AddLabel("Private Reveal", revealInput)
}

func (g *Gateway) handleDrop(ctx context.Context, ic *ictx) error {
	switch ic.subcommand() {
	case "send":
		return g.handleDropSend(ctx, ic)
	default:
		return ic.reply("Unknown `/drop` subcommand.", true)
	}
}

func (g *Gateway) handleDrops(ctx context.Context, ic *ictx) error {
	switch ic.subcommand() {
	case "list":
		return g.handleDropsList(ctx, ic)
	case "history":
		return g.handleDropsHistory(ctx, ic)
	case "opt-in":
		return g.handleDropsOptIn(ctx, ic)
	default:
		return ic.reply("Unknown `/drops` subcommand.", true)
	}
}

func (g *Gateway) handleDropSend(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("Use `/drop send` inside a server.", true)
	}
	if !ic.canManageGuild() {
		return ic.reply("Only a server manager / DM can send sealed drops.", true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return fmt.Errorf("parse campaign pack: %w", err)
	}

	recipientID := ic.optUser("recipient")
	kind := drops.Kind(strings.TrimSpace(strings.ToLower(ic.optString("kind"))))
	personaKey := strings.TrimSpace(ic.optString("persona"))
	optInTag := strings.TrimSpace(ic.optString("opt_in_tag"))

	payload := drops.RevealPayload{
		GrantItemName: strings.TrimSpace(ic.optString("item_name")),
		GrantItemRef:  strings.TrimSpace(ic.optString("item_ref")),
		CurrencyKey:   strings.TrimSpace(ic.optString("currency_key")),
		CurrencyDelta: int64(ic.optInt("currency_delta")),
	}
	if payload.GrantItemName != "" || payload.GrantItemRef != "" {
		payload.GrantItemQty = 1
	}

	// Validate slash-option metadata before opening the modal so invalid
	// options fail fast rather than after the DM composes long reveal prose.
	if err := drops.ValidateDrop(recipientID, kind, "placeholder", "", optInTag, payload); err != nil {
		return ic.reply(fmt.Sprintf("Invalid sealed drop: %s", strings.TrimPrefix(err.Error(), drops.ErrInvalidInput.Error()+": ")), true)
	}

	if personaKey != "" {
		if pack.Personas == nil {
			return ic.reply(fmt.Sprintf("Persona `%s` is not configured in this campaign pack.", personaKey), true)
		}
		if _, ok := pack.Personas[personaKey]; !ok {
			return ic.reply(fmt.Sprintf("Persona `%s` is not configured in this campaign pack.", personaKey), true)
		}
	}

	// Enforce double opt-in consent BEFORE opening the composer modal.
	if optInTag != "" {
		playerOptedIn, err := g.store.IsPlayerOptedIn(ctx, camp.ID, recipientID, optInTag)
		if err != nil {
			return fmt.Errorf("check recipient opt-in: %w", err)
		}
		if !drops.CanDeliverWithConsent(pack, optInTag, playerOptedIn) {
			return ic.reply(fmt.Sprintf(
				"Cannot send opt-in drop with tag `%s` to <@%s>: both the campaign module (`opt_in_%s` or `%s`) and the recipient's `/drops opt-in tag:%s enabled:true` preference must be enabled.",
				optInTag, recipientID, optInTag, drops.ModuleDropsOptIn, optInTag,
			), true)
		}
	}

	token := g.getDropDrafts().put(dropDraft{
		guildID:      guildID,
		campaignID:   camp.ID,
		authorUserID: ic.userID(),
		recipientID:  recipientID,
		kind:         kind,
		personaKey:   personaKey,
		optInTag:     optInTag,
		payload:      payload,
	})
	return ic.modal(buildDropSendModal(token, kind))
}

func (g *Gateway) handleDropSendModalSubmit(ctx context.Context, e *events.ModalSubmitInteractionCreate) {
	token, ok := parseDropSendModalID(e.Data.CustomID)
	if !ok {
		return
	}
	if e.GuildID() == nil || !memberCanManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "Only a server manager / DM can send sealed drops.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	guildID := e.GuildID().String()
	userID := e.User().ID.String()

	draft, found := g.getDropDrafts().consumeFor(token, guildID, userID)
	if !found {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: "This drop composer session has expired or was already submitted. Please run `/drop send` again.",
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	title := strings.TrimSpace(e.Data.Text("title"))
	summary := strings.TrimSpace(e.Data.Text("summary"))
	reveal := strings.TrimSpace(e.Data.Text("reveal"))
	payload := draft.payload
	payload.RevealText = reveal

	if err := drops.ValidateDrop(draft.recipientID, draft.kind, title, summary, draft.optInTag, payload); err != nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("Invalid sealed drop: %s", strings.TrimPrefix(err.Error(), drops.ErrInvalidInput.Error()+": ")),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	// Defer ephemerally before DB persistence and outbound DM REST calls
	// (CreateDMChannel + CreateMessage) so Discord REST jitter cannot breach
	// the 3-second initial-response window (10062 Unknown Interaction).
	if err := e.DeferCreateMessage(true); err != nil {
		return
	}

	log := logging.FromContext(ctx, g.logger())
	replyFollowup := func(msg string) {
		_, _ = e.Client().Rest.UpdateInteractionResponse(
			e.ApplicationID(), e.Token(),
			discord.MessageUpdate{Content: &msg},
		)
	}

	camp, err := g.store.GetCampaign(ctx, draft.campaignID)
	if err != nil || camp == nil {
		log.Error("load campaign for drop modal submit", "campaign_id", draft.campaignID, "err", err)
		replyFollowup("Could not load the active campaign. Please try again.")
		return
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		log.Error("parse campaign pack for drop modal submit", "campaign_id", camp.ID, "err", err)
		replyFollowup("Could not parse the campaign pack. Please try again.")
		return
	}

	// Re-check double opt-in consent in case preferences changed while the modal was open.
	if draft.optInTag != "" {
		playerOptedIn, oerr := g.store.IsPlayerOptedIn(ctx, camp.ID, draft.recipientID, draft.optInTag)
		if oerr != nil {
			log.Error("re-check recipient opt-in for drop modal submit", "recipient", draft.recipientID, "err", oerr)
			replyFollowup("Could not verify recipient opt-in preference. Please try again.")
			return
		}
		if !drops.CanDeliverWithConsent(pack, draft.optInTag, playerOptedIn) {
			replyFollowup(fmt.Sprintf(
				"Cannot send opt-in drop with tag `%s` to <@%s>: both the campaign module (`opt_in_%s` or `%s`) and the recipient's `/drops opt-in tag:%s enabled:true` preference must be enabled.",
				draft.optInTag, draft.recipientID, draft.optInTag, drops.ModuleDropsOptIn, draft.optInTag,
			))
			return
		}
	}

	charID, err := g.store.FindPlayerCharacterByUser(ctx, camp.ID, draft.recipientID)
	if err != nil {
		log.Warn("lookup recipient character failed", "recipient", draft.recipientID, "err", err)
	}

	createdDrop, created, err := g.store.CreateSealedDrop(ctx, db.SealedDrop{
		CampaignID:      camp.ID,
		RecipientUserID: draft.recipientID,
		CharacterID:     charID,
		Kind:            draft.kind,
		Title:           title,
		PersonaKey:      draft.personaKey,
		SealedSummary:   summary,
		RevealPayload:   payload,
		OptInTag:        draft.optInTag,
		IdempotencyKey:  "modal:" + e.ID().String(),
	})
	if err != nil {
		log.Error("create sealed drop from modal", "err", err)
		replyFollowup("Could not save the sealed drop. Please try again.")
		return
	}
	if !created {
		replyFollowup(fmt.Sprintf("Sealed drop **%s** was already created (`%s`).", createdDrop.Title, createdDrop.ID))
		return
	}

	if err := g.deliverDropDM(createdDrop, pack); err != nil {
		log.Warn("sealed drop DM delivery failed; leaving claimable via /drops list",
			"drop_id", createdDrop.ID, "recipient", draft.recipientID, "err", err)
		if merr := g.store.MarkDropDeliveryFailed(ctx, createdDrop.ID, err.Error()); merr != nil {
			log.Warn("mark drop delivery failed error", "drop_id", createdDrop.ID, "err", merr)
		}
		replyFollowup(fmt.Sprintf(
			"Sealed drop **%s** was saved (`%s`), but I could not DM <@%s> (they likely have DMs disabled). They can still claim it inside the server with `/drops list`.",
			createdDrop.Title, createdDrop.ID, draft.recipientID,
		))
		return
	}

	if merr := g.store.MarkDropDelivered(ctx, createdDrop.ID); merr != nil {
		log.Warn("mark drop delivered error", "drop_id", createdDrop.ID, "err", merr)
	}
	replyFollowup(fmt.Sprintf(
		"Sealed %s **%s** delivered via DM to <@%s> (`%s`).",
		createdDrop.Kind, createdDrop.Title, draft.recipientID, createdDrop.ID,
	))
}

func (g *Gateway) handleDropsList(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return fmt.Errorf("parse campaign pack: %w", err)
	}

	pending, err := g.store.ListClaimableDropsForUser(ctx, camp.ID, ic.userID(), dropListLimit)
	if err != nil {
		return fmt.Errorf("list claimable drops: %w", err)
	}
	embed, comps := buildDropsListView(pending, pack)
	return ic.replyEmbedComponents(embed, comps, true)
}

func (g *Gateway) handleDropsHistory(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return fmt.Errorf("parse campaign pack: %w", err)
	}

	limit := 0
	if v, hasLimit := ic.optIntOpt("limit"); hasLimit {
		limit = v
	}
	limit = db.ClampDropHistoryLimit(limit)

	items, err := g.store.ListDropHistoryForUser(ctx, camp.ID, ic.userID(), limit)
	if err != nil {
		return fmt.Errorf("list drop history: %w", err)
	}
	if len(items) == 0 {
		return ic.reply(fmt.Sprintf("You have no past sealed drops in **%s** yet.", camp.Name), true)
	}
	embed := formatDropHistoryEmbed(camp.Name, items, pack)
	return ic.replyEmbedEphemeral(embed)
}

func (g *Gateway) handleDropsOptIn(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return fmt.Errorf("parse campaign pack: %w", err)
	}

	tag := strings.TrimSpace(ic.optString("tag"))
	enabled := ic.optBool("enabled")
	if err := drops.ValidateOptInTag(tag); err != nil {
		return ic.reply(fmt.Sprintf("Invalid opt-in tag: %s", strings.TrimPrefix(err.Error(), drops.ErrInvalidInput.Error()+": ")), true)
	}

	if _, err := g.store.SetPlayerDropOptIn(ctx, camp.ID, ic.userID(), tag, enabled); err != nil {
		return fmt.Errorf("set player drop opt-in: %w", err)
	}

	state := "disabled"
	if enabled {
		state = "enabled"
	}
	note := ""
	if enabled && !drops.CanDeliverWithConsent(pack, tag, true) {
		note = fmt.Sprintf(" (Note: your DM also needs campaign module `opt_in_%s` or `%s` enabled before tagged drops will deliver.)", tag, drops.ModuleDropsOptIn)
	}
	return ic.reply(fmt.Sprintf("Opt-in tag `%s` is now **%s** for your account in **%s**.%s", tag, state, camp.Name, note), true)
}

func (g *Gateway) handleDropSelectMenu(ctx context.Context, e *events.ComponentInteractionCreate, data discord.SelectMenuInteractionData) {
	if data.CustomID() != dropSelectCustomID {
		return
	}
	strData, ok := data.(discord.StringSelectMenuInteractionData)
	if !ok || len(strData.Values) == 0 {
		return
	}
	dropID, err := uuid.Parse(strData.Values[0])
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{Content: "Invalid drop selection.", Flags: discord.MessageFlagEphemeral})
		return
	}
	userID := e.User().ID.String()
	log := logging.FromContext(ctx, g.logger())

	d, err := g.store.GetSealedDrop(ctx, dropID)
	if errors.Is(err, drops.ErrNotFound) {
		_ = e.CreateMessage(discord.MessageCreate{Content: "This sealed drop could not be found.", Flags: discord.MessageFlagEphemeral})
		return
	}
	if err != nil {
		log.Error("fetch sealed drop for select menu", "drop_id", dropID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{Content: "Could not load this sealed drop. Please try again.", Flags: discord.MessageFlagEphemeral})
		return
	}
	if d.RecipientUserID != userID {
		_ = e.CreateMessage(discord.MessageCreate{Content: formatDropClaimError(drops.ErrNotRecipient), Flags: discord.MessageFlagEphemeral})
		return
	}
	if !drops.IsClaimableStatus(d.Status) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("This drop (**%s**) was already %s.", d.Title, d.Status),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	var pack *campaignpack.Pack
	if camp, cerr := g.store.GetCampaign(ctx, d.CampaignID); cerr == nil && camp != nil {
		pack, _ = campaignpack.Parse(camp.Config)
	}

	embed, comps := buildDropPreviewView(d, pack)
	_ = e.UpdateMessage(discord.MessageUpdate{
		Embeds:     &[]discord.Embed{embed},
		Components: &comps,
	})
}

func (g *Gateway) handleDropButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	userID := e.User().ID.String()
	log := logging.FromContext(ctx, g.logger())

	switch data.CustomID() {
	case dropBackCustomID:
		guildID, ok := g.resolveGuild(ctx, componentGuildID(e), userID)
		if !ok {
			_ = e.CreateMessage(discord.MessageCreate{Content: dmGuildHelp, Flags: discord.MessageFlagEphemeral})
			return
		}
		chID, parentID := interactionChannelPair(componentGuildID(e) != "", e.Channel())
		camp, err := g.activeCampaignForChannel(ctx, guildID, chID, parentID)
		if err != nil {
			_ = e.CreateMessage(discord.MessageCreate{Content: err.Error(), Flags: discord.MessageFlagEphemeral})
			return
		}
		pack, err := campaignpack.Parse(camp.Config)
		if err != nil {
			log.Error("parse campaign pack for drop back button", "err", err)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Could not load your sealed drops. Please try again.", Flags: discord.MessageFlagEphemeral})
			return
		}
		pending, err := g.store.ListClaimableDropsForUser(ctx, camp.ID, userID, dropListLimit)
		if err != nil {
			log.Error("list claimable drops for back button", "err", err)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Could not load your sealed drops. Please try again.", Flags: discord.MessageFlagEphemeral})
			return
		}
		embed, comps := buildDropsListView(pending, pack)
		_ = e.UpdateMessage(discord.MessageUpdate{
			Embeds:     &[]discord.Embed{embed},
			Components: &comps,
		})
		return

	case dropHistoryCustomID:
		guildID, ok := g.resolveGuild(ctx, componentGuildID(e), userID)
		if !ok {
			_ = e.CreateMessage(discord.MessageCreate{Content: dmGuildHelp, Flags: discord.MessageFlagEphemeral})
			return
		}
		chID, parentID := interactionChannelPair(componentGuildID(e) != "", e.Channel())
		camp, err := g.activeCampaignForChannel(ctx, guildID, chID, parentID)
		if err != nil {
			_ = e.CreateMessage(discord.MessageCreate{Content: err.Error(), Flags: discord.MessageFlagEphemeral})
			return
		}
		pack, err := campaignpack.Parse(camp.Config)
		if err != nil {
			log.Error("parse campaign pack for drop history button", "err", err)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Could not load drop history. Please try again.", Flags: discord.MessageFlagEphemeral})
			return
		}
		items, err := g.store.ListDropHistoryForUser(ctx, camp.ID, userID, db.ClampDropHistoryLimit(0))
		if err != nil {
			log.Error("list drop history for button", "err", err)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Could not load drop history. Please try again.", Flags: discord.MessageFlagEphemeral})
			return
		}
		embed := formatDropHistoryEmbed(camp.Name, items, pack)
		_ = e.CreateMessage(discord.MessageCreate{
			Embeds: []discord.Embed{embed},
			Flags:  discord.MessageFlagEphemeral,
		})
		return
	}

	action, dropID, ok := parseDropCustomID(data.CustomID())
	if !ok {
		return
	}
	targetStatus, ok := dropActionToStatus(action)
	if !ok {
		return
	}

	existing, err := g.store.GetSealedDrop(ctx, dropID)
	if errors.Is(err, drops.ErrNotFound) {
		_ = e.CreateMessage(discord.MessageCreate{Content: "This sealed drop could not be found.", Flags: discord.MessageFlagEphemeral})
		return
	}
	if err != nil {
		log.Error("fetch sealed drop for button click", "drop_id", dropID, "err", err)
		_ = e.CreateMessage(discord.MessageCreate{Content: "Could not load this sealed drop. Please try again.", Flags: discord.MessageFlagEphemeral})
		return
	}

	externalActorID := ""
	if targetStatus == drops.StatusOpened || targetStatus == drops.StatusAccepted {
		if snap, serr := g.store.GetCharacterSnapshotByUser(ctx, existing.CampaignID, userID); serr == nil && snap != nil {
			externalActorID = snap.ExternalActorID
		}
	}

	claimedDrop, claimed, err := g.store.ClaimSealedDrop(
		ctx, dropID, userID, targetStatus, externalActorID, logging.CorrelationIDFromContext(ctx),
	)
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: formatDropClaimError(err),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	// Load campaign pack for persona styling and optional audit log channel.
	var pack *campaignpack.Pack
	if camp, cerr := g.store.GetCampaign(ctx, claimedDrop.CampaignID); cerr == nil && camp != nil {
		pack, _ = campaignpack.Parse(camp.Config)
	}

	if !claimed {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: fmt.Sprintf("This drop (**%s**) was already %s.", claimedDrop.Title, claimedDrop.Status),
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}

	embed := buildDropRevealEmbed(claimedDrop, pack)
	// Update the message in-place with the reveal embed and clear claim buttons
	// so stale clickable buttons are never left behind.
	emptyComps := []discord.LayoutComponent{}
	_ = e.UpdateMessage(discord.MessageUpdate{
		Embeds:     &[]discord.Embed{embed},
		Components: &emptyComps,
	})

	// Post audit notice and optional DM receipt AFTER replying to the
	// interaction so outbound REST latency never threatens Discord's 3-second
	// initial-response window.
	if e.GuildID() != nil && (claimedDrop.Status == drops.StatusOpened || claimedDrop.Status == drops.StatusAccepted) {
		g.sendDropReceiptDM(ctx, userID, claimedDrop, embed)
	}
	g.postDropAuditNotice(pack, userID, claimedDrop)
}

// sendDropReceiptDM sends a best-effort persistent DM copy of a revealed drop
// claimed via an ephemeral guild button so the player can re-read it after the
// ephemeral response dismisses. Failures (e.g. closed DMs) are logged at Warn
// and never fail the claim.
func (g *Gateway) sendDropReceiptDM(ctx context.Context, userID string, d *db.SealedDrop, embed discord.Embed) {
	if g.client == nil || d == nil {
		return
	}
	uid, err := snowflake.Parse(userID)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Warn("parse recipient snowflake for drop receipt DM failed",
			"drop_id", d.ID, "recipient", userID, "err", err)
		return
	}
	dm, err := g.client.Rest.CreateDMChannel(uid)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Warn("create DM channel for drop receipt failed",
			"drop_id", d.ID, "recipient", userID, "err", err)
		return
	}
	if _, err := g.client.Rest.CreateMessage(dm.ID(), discord.MessageCreate{
		Embeds: []discord.Embed{embed},
	}); err != nil {
		logging.FromContext(ctx, g.logger()).Warn("send drop claim DM receipt failed",
			"drop_id", d.ID, "recipient", userID, "err", err)
	}
}

func (g *Gateway) deliverDropDM(d *db.SealedDrop, pack *campaignpack.Pack) error {
	if g.client == nil {
		return errors.New("discord client unavailable")
	}
	uid, err := snowflake.Parse(d.RecipientUserID)
	if err != nil {
		return fmt.Errorf("parse recipient snowflake: %w", err)
	}
	dm, err := g.client.Rest.CreateDMChannel(uid)
	if err != nil {
		return fmt.Errorf("create dm channel: %w", err)
	}
	embed := buildSealedDropEmbed(d, pack)
	row := buildDropActionRow(d, false)
	_, err = g.client.Rest.CreateMessage(dm.ID(), discord.MessageCreate{
		Embeds:     []discord.Embed{embed},
		Components: []discord.LayoutComponent{row},
	})
	if err != nil {
		return fmt.Errorf("send dm message: %w", err)
	}
	return nil
}

func (g *Gateway) postDropAuditNotice(pack *campaignpack.Pack, userID string, d *db.SealedDrop) {
	if pack == nil || d == nil || g.client == nil {
		return
	}
	auditCh := strings.TrimSpace(pack.Channels.AuditLogChannelID)
	if auditCh == "" {
		return
	}
	cid, err := snowflake.Parse(auditCh)
	if err != nil {
		return
	}
	msg := fmt.Sprintf("🔒 **Sealed Drop (%s):** <@%s> %s **%s** (`%s`).",
		d.Kind, userID, d.Status, d.Title, d.ID)
	_, _ = g.client.Rest.CreateMessage(cid, discord.NewMessageCreate().WithContent(msg))
}

func formatDropCustomID(action string, dropID uuid.UUID) string {
	return fmt.Sprintf("%s:%s:%s", dropComponentPrefix, action, dropID.String())
}

func parseDropCustomID(id string) (action string, dropID uuid.UUID, ok bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 3 || parts[0] != dropComponentPrefix {
		return "", uuid.Nil, false
	}
	switch parts[1] {
	case "open", "accept", "decline":
		action = parts[1]
	default:
		return "", uuid.Nil, false
	}
	parsed, err := uuid.Parse(parts[2])
	if err != nil {
		return "", uuid.Nil, false
	}
	return action, parsed, true
}

func dropActionToStatus(action string) (drops.Status, bool) {
	switch action {
	case "open":
		return drops.StatusOpened, true
	case "accept":
		return drops.StatusAccepted, true
	case "decline":
		return drops.StatusDeclined, true
	default:
		return "", false
	}
}

func formatDropClaimError(err error) string {
	switch {
	case errors.Is(err, drops.ErrNotRecipient):
		return "Only the intended recipient can claim this sealed drop."
	case errors.Is(err, drops.ErrExpired):
		return "This sealed drop has expired and can no longer be claimed."
	case errors.Is(err, drops.ErrAlreadyClaimed):
		return "This sealed drop has already been claimed."
	case errors.Is(err, drops.ErrInvalidInput):
		return "That action is not valid for this sealed drop."
	default:
		return "Could not process this sealed drop. Please try again."
	}
}

func resolveDropPersona(pack *campaignpack.Pack, personaKey string) (name string, color int) {
	color = defaultDropEmbedColor
	if pack != nil && personaKey != "" && pack.Personas != nil {
		if p, ok := pack.Personas[personaKey]; ok {
			name = strings.TrimSpace(p.Name)
			if p.Color > 0 {
				color = p.Color
			}
		}
	}
	return name, color
}

func buildSealedDropEmbed(d *db.SealedDrop, pack *campaignpack.Pack) discord.Embed {
	personaName, color := resolveDropPersona(pack, d.PersonaKey)
	prefix := "📦 "
	switch d.Kind {
	case drops.KindOffer:
		prefix = "✉️ "
	case drops.KindMessage:
		prefix = "📜 "
	}
	var b strings.Builder
	if personaName != "" {
		fmt.Fprintf(&b, "*From %s*\n\n", personaName)
	}
	if strings.TrimSpace(d.SealedSummary) != "" {
		b.WriteString(d.SealedSummary)
	} else {
		b.WriteString("A sealed drop awaits your decision.")
	}
	if d.OptInTag != "" {
		fmt.Fprintf(&b, "\n\n*Opt-in tag:* `%s`", d.OptInTag)
	}
	return discord.Embed{
		Title:       discordfmt.Truncate(prefix+d.Title, maxDropEmbedTitleRunes),
		Description: discordfmt.Truncate(strings.TrimSpace(b.String()), maxDropEmbedDescRunes),
		Color:       color,
	}
}

func buildDropRevealEmbed(d *db.SealedDrop, pack *campaignpack.Pack) discord.Embed {
	personaName, color := resolveDropPersona(pack, d.PersonaKey)
	var b strings.Builder
	if personaName != "" {
		fmt.Fprintf(&b, "*%s*\n\n", personaName)
	}
	if d.Status == drops.StatusDeclined {
		b.WriteString("You declined this offer. No items, currency, or status effects were applied.")
	} else {
		if strings.TrimSpace(d.RevealPayload.RevealText) != "" {
			b.WriteString(d.RevealPayload.RevealText)
		} else {
			b.WriteString("Sealed drop claimed.")
		}
		if effects := formatDropEffects(d.RevealPayload); len(effects) > 0 {
			b.WriteString("\n\n**Effects Applied**\n")
			for _, eff := range effects {
				b.WriteString("• " + eff + "\n")
			}
		}
	}
	titlePrefix := "🔓 "
	if d.Status == drops.StatusDeclined {
		titlePrefix = "✖️ "
	}
	return discord.Embed{
		Title:       discordfmt.Truncate(titlePrefix+d.Title, maxDropEmbedTitleRunes),
		Description: discordfmt.Truncate(strings.TrimSpace(b.String()), maxDropEmbedDescRunes),
		Color:       color,
	}
}

func formatDropEffects(p drops.RevealPayload) []string {
	var out []string
	itemName := strings.TrimSpace(p.GrantItemName)
	if itemName == "" {
		itemName = strings.TrimSpace(p.GrantItemRef)
	}
	if itemName != "" {
		qty := p.GrantItemQty
		if qty <= 0 {
			qty = 1
		}
		out = append(out, fmt.Sprintf("Item granted: **%s** (x%d)", itemName, qty))
	}
	if curr := strings.TrimSpace(p.CurrencyKey); curr != "" && p.CurrencyDelta != 0 {
		out = append(out, fmt.Sprintf("Currency: %+d `%s`", p.CurrencyDelta, curr))
	}
	if meter := strings.TrimSpace(p.MeterKey); meter != "" && p.MeterDelta != 0 {
		out = append(out, fmt.Sprintf("Meter `%s`: %+d", meter, p.MeterDelta))
	}
	if status := strings.TrimSpace(p.ApplyStatus); status != "" {
		out = append(out, fmt.Sprintf("Status applied: `%s`", status))
	}
	return out
}

func buildDropActionRow(d *db.SealedDrop, includeTitle bool) discord.LayoutComponent {
	if d.Kind == drops.KindOffer {
		acceptLabel := "Accept"
		declineLabel := "Decline"
		if includeTitle {
			acceptLabel = discordfmt.Truncate("Accept: "+d.Title, maxDropButtonLabelRunes)
			declineLabel = discordfmt.Truncate("Decline: "+d.Title, maxDropButtonLabelRunes)
		}
		return discord.NewActionRow(
			discord.NewSuccessButton(acceptLabel, formatDropCustomID("accept", d.ID)),
			discord.NewDangerButton(declineLabel, formatDropCustomID("decline", d.ID)),
		)
	}
	openLabel := "Open"
	if includeTitle {
		openLabel = discordfmt.Truncate("Open: "+d.Title, maxDropButtonLabelRunes)
	}
	return discord.NewActionRow(
		discord.NewPrimaryButton(openLabel, formatDropCustomID("open", d.ID)),
	)
}

func buildDropPreviewView(d *db.SealedDrop, pack *campaignpack.Pack) (discord.Embed, []discord.LayoutComponent) {
	embed := buildSealedDropEmbed(d, pack)
	backBtn := discord.NewSecondaryButton("⬅️ Back to List", dropBackCustomID)
	var row discord.LayoutComponent
	if d.Kind == drops.KindOffer {
		row = discord.NewActionRow(
			discord.NewSuccessButton("Accept", formatDropCustomID("accept", d.ID)),
			discord.NewDangerButton("Decline", formatDropCustomID("decline", d.ID)),
			backBtn,
		)
	} else {
		row = discord.NewActionRow(
			discord.NewPrimaryButton("Open", formatDropCustomID("open", d.ID)),
			backBtn,
		)
	}
	return embed, []discord.LayoutComponent{row}
}

func buildDropsListView(pending []db.SealedDrop, pack *campaignpack.Pack) (discord.Embed, []discord.LayoutComponent) {
	historyRow := discord.NewActionRow(
		discord.NewSecondaryButton("📜 View History", dropHistoryCustomID),
	)
	if len(pending) == 0 {
		return discord.Embed{
			Title:       "📬 Your Sealed Drops",
			Description: "You have no unclaimed sealed drops right now.",
			Color:       defaultDropEmbedColor,
		}, []discord.LayoutComponent{historyRow}
	}

	limit := len(pending)
	if limit > maxDiscordSelectOptions {
		limit = maxDiscordSelectOptions
	}

	var b strings.Builder
	opts := make([]discord.StringSelectMenuOption, 0, limit)
	for i := 0; i < limit; i++ {
		d := &pending[i]
		statusNote := ""
		if d.Status == drops.StatusDeliveryFailed {
			statusNote = " *(DM closed — claim here)*"
		}
		personaName, _ := resolveDropPersona(pack, d.PersonaKey)
		personaPrefix := ""
		if personaName != "" {
			personaPrefix = fmt.Sprintf(" from *%s*", personaName)
		}
		fmt.Fprintf(&b, "**%d. %s** (`%s`)%s%s\n", i+1, d.Title, d.Kind, personaPrefix, statusNote)
		if strings.TrimSpace(d.SealedSummary) != "" {
			fmt.Fprintf(&b, "> %s\n", d.SealedSummary)
		}
		b.WriteString("\n")

		label := strings.TrimSpace(d.Title)
		if label == "" {
			label = "Sealed Drop"
		}
		opt := discord.NewStringSelectMenuOption(
			discordfmt.Truncate(label, maxDiscordSelectOptionRunes),
			d.ID.String(),
		)
		desc := string(d.Kind)
		if personaName != "" {
			desc += " · " + personaName
		}
		if summary := strings.TrimSpace(d.SealedSummary); summary != "" {
			desc += " — " + summary
		}
		opt = opt.WithDescription(discordfmt.Truncate(desc, maxDiscordSelectOptionRunes))
		opts = append(opts, opt)
	}
	if len(pending) > maxDiscordSelectOptions {
		fmt.Fprintf(&b, "_Showing the first %d drops. Claim one and run `/drops list` again for the rest._", maxDiscordSelectOptions)
	}

	embed := discord.Embed{
		Title:       discordfmt.Truncate("📬 Your Sealed Drops", maxDropEmbedTitleRunes),
		Description: discordfmt.Truncate(strings.TrimSpace(b.String()), maxDropEmbedDescRunes),
		Color:       defaultDropEmbedColor,
	}
	comps := []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewStringSelectMenu(dropSelectCustomID, "Select a sealed drop to preview or claim...", opts...),
		),
		historyRow,
	}
	return embed, comps
}

func formatDropHistoryEmbed(campaignName string, items []db.SealedDrop, pack *campaignpack.Pack) discord.Embed {
	title := "📜 Sealed Drop History"
	if name := strings.TrimSpace(campaignName); name != "" {
		title = "📜 Sealed Drop History — " + name
	}
	if len(items) == 0 {
		emptyMsg := "You have no past sealed drops yet."
		if name := strings.TrimSpace(campaignName); name != "" {
			emptyMsg = fmt.Sprintf("You have no past sealed drops in **%s** yet.", name)
		}
		return discord.Embed{
			Title:       discordfmt.Truncate(title, maxDropEmbedTitleRunes),
			Description: emptyMsg,
			Color:       defaultDropEmbedColor,
		}
	}

	var b strings.Builder
	for i := range items {
		d := &items[i]
		ts := d.UpdatedAt
		if d.ClaimedAt != nil {
			ts = *d.ClaimedAt
		}
		timePart := ""
		if !ts.IsZero() {
			timePart = fmt.Sprintf(" — <t:%d:R>", ts.Unix())
		}
		personaPrefix := ""
		if name, _ := resolveDropPersona(pack, d.PersonaKey); name != "" {
			personaPrefix = fmt.Sprintf(" from *%s*", name)
		}
		fmt.Fprintf(&b, "**%d. %s** (`%s` · **%s**)%s%s\n", i+1, d.Title, d.Kind, d.Status, personaPrefix, timePart)

		// Privacy/spoiler invariant: only opened or accepted drops may display
		// RevealText or mechanical rewards. Declined and expired drops must
		// never leak unrevealed payloads.
		if d.Status == drops.StatusOpened || d.Status == drops.StatusAccepted {
			if reveal := strings.TrimSpace(d.RevealPayload.RevealText); reveal != "" {
				for _, line := range strings.Split(reveal, "\n") {
					fmt.Fprintf(&b, "> %s\n", line)
				}
			}
			if effects := formatDropEffects(d.RevealPayload); len(effects) > 0 {
				fmt.Fprintf(&b, "*Rewards:* %s\n", strings.Join(effects, "; "))
			}
		}
		b.WriteString("\n")
	}

	desc := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(desc) > maxDropEmbedDescRunes {
		budget := maxDropEmbedDescRunes - utf8.RuneCountInString(dropHistoryTruncatedNotice)
		desc = discordfmt.Truncate(desc, budget) + dropHistoryTruncatedNotice
	}

	return discord.Embed{
		Title:       discordfmt.Truncate(title, maxDropEmbedTitleRunes),
		Description: desc,
		Color:       defaultDropEmbedColor,
	}
}
