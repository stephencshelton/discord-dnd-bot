package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/catalog"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

const (
	// shopComponentPrefix namespaces all /shop button and select-menu custom IDs.
	shopComponentPrefix = "shop"

	// shopEmbedColor is the warm amber accent used for storefront embeds.
	shopEmbedColor = 0xf59e0b

	// shopHistoryLimit bounds how many recent orders /shop history renders.
	shopHistoryLimit = 15

	// Discord protocol hard caps for interactive components and embeds
	// (fixed by Discord's API, not deployment tuning knobs).
	maxShopButtonLabelRunes      = 80
	maxShopSelectOptionRunes     = 100
	maxShopEmbedTitleRunes       = 256
	maxShopCategoryCustomIDRunes = campaignpack.MaxCatalogCategoryLen // 64; keeps "shop:page:recipes:99:<cat>" <= 85 bytes
)

func (g *Gateway) handleShop(ctx context.Context, ic *ictx) error {
	switch ic.subcommand() {
	case "browse":
		return g.handleShopBrowse(ctx, ic)
	case "buy":
		return g.handleShopBuy(ctx, ic)
	case "craft":
		return g.handleShopCraft(ctx, ic)
	case "history":
		return g.handleShopHistory(ctx, ic)
	default:
		return ic.reply("Unknown `/shop` subcommand.", true)
	}
}

func (g *Gateway) handleShopBrowse(ctx context.Context, ic *ictx) error {
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, ic.guildID())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	tab := normalizeShopTab(ic.optString("tab"))
	category := strings.TrimSpace(ic.optString("category"))
	embed, comps := g.buildShopPageView(ctx, camp, pack, ic.userID(), tab, category, 0)
	return ic.replyEmbedComponents(embed, comps, true)
}

func (g *Gateway) handleShopBuy(ctx context.Context, ic *ictx) error {
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, ic.guildID())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	key := strings.TrimSpace(ic.optString("item"))
	msg, auditOrder := g.executePurchase(ctx, camp, pack, ic.userID(), key, "interaction:"+ic.interactionID())
	if err := ic.reply(msg, true); err != nil {
		return err
	}
	if auditOrder != nil {
		g.postShopAuditNotice(pack, ic.userID(), "purchased", auditOrder)
	}
	return nil
}

func (g *Gateway) handleShopCraft(ctx context.Context, ic *ictx) error {
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, ic.guildID())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	key := strings.TrimSpace(ic.optString("recipe"))
	msg, auditOrder := g.executeCraft(ctx, camp, pack, ic.userID(), key, "interaction:"+ic.interactionID())
	if err := ic.reply(msg, true); err != nil {
		return err
	}
	if auditOrder != nil {
		g.postShopAuditNotice(pack, ic.userID(), "crafted", auditOrder)
	}
	return nil
}

func (g *Gateway) handleShopHistory(ctx context.Context, ic *ictx) error {
	camp, _, errMsg, err := g.loadShopCampaign(ctx, ic.guildID())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	orders, err := g.store.ListCatalogOrders(ctx, camp.ID, ic.userID(), shopHistoryLimit)
	if err != nil {
		return fmt.Errorf("list catalog orders: %w", err)
	}
	return ic.replyLong(formatShopHistory(orders), true)
}

func (g *Gateway) handleShopButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	guildID := ""
	if e.GuildID() != nil {
		guildID = e.GuildID().String()
	}
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, guildID)
	if err != nil || errMsg != "" {
		if errMsg == "" {
			errMsg = "Could not load campaign storefront."
		}
		_ = e.CreateMessage(discord.MessageCreate{Content: errMsg, Flags: discord.MessageFlagEphemeral})
		return
	}

	action, arg1, arg2, arg3, ok := parseShopCustomID(data.CustomID())
	if !ok {
		return
	}
	userID := e.User().ID.String()

	switch action {
	case "page":
		pageIdx, _ := strconv.Atoi(arg2)
		embed, comps := g.buildShopPageView(ctx, camp, pack, userID, normalizeShopTab(arg1), arg3, pageIdx)
		_ = e.UpdateMessage(discord.MessageUpdate{
			Embeds:     &[]discord.Embed{embed},
			Components: &comps,
		})
	case "buy":
		msg, auditOrder := g.executePurchase(ctx, camp, pack, userID, arg1, "component:"+e.ID().String())
		_ = e.CreateMessage(discord.MessageCreate{Content: msg, Flags: discord.MessageFlagEphemeral})
		if auditOrder != nil {
			g.postShopAuditNotice(pack, userID, "purchased", auditOrder)
		}
	case "craft":
		msg, auditOrder := g.executeCraft(ctx, camp, pack, userID, arg1, "component:"+e.ID().String())
		_ = e.CreateMessage(discord.MessageCreate{Content: msg, Flags: discord.MessageFlagEphemeral})
		if auditOrder != nil {
			g.postShopAuditNotice(pack, userID, "crafted", auditOrder)
		}
	}
}

func (g *Gateway) handleShopSelectMenu(ctx context.Context, e *events.ComponentInteractionCreate, data discord.SelectMenuInteractionData) {
	strData, ok := data.(discord.StringSelectMenuInteractionData)
	if !ok || len(strData.Values) == 0 {
		return
	}
	action, tab, _, _, ok := parseShopCustomID(data.CustomID())
	if !ok || action != "select" {
		return
	}
	guildID := ""
	if e.GuildID() != nil {
		guildID = e.GuildID().String()
	}
	_, pack, errMsg, err := g.loadShopCampaign(ctx, guildID)
	if err != nil || errMsg != "" {
		if errMsg == "" {
			errMsg = "Could not load campaign storefront."
		}
		_ = e.CreateMessage(discord.MessageCreate{Content: errMsg, Flags: discord.MessageFlagEphemeral})
		return
	}

	selectedKey := strData.Values[0]
	tab = normalizeShopTab(tab)
	if tab == "recipes" {
		spec, exists := pack.Catalog.Recipes[selectedKey]
		if !exists {
			_ = e.CreateMessage(discord.MessageCreate{Content: "Recipe not found.", Flags: discord.MessageFlagEphemeral})
			return
		}
		embed := buildRecipeDetailEmbed(selectedKey, spec)
		comps := []discord.LayoutComponent{
			discord.NewActionRow(
				discord.NewSuccessButton(
					discordfmt.Truncate("Craft "+spec.Name, maxShopButtonLabelRunes),
					fmt.Sprintf("%s:craft:%s", shopComponentPrefix, selectedKey),
				),
			),
		}
		_ = e.CreateMessage(discord.MessageCreate{
			Embeds:     []discord.Embed{embed},
			Components: comps,
			Flags:      discord.MessageFlagEphemeral,
		})
		return
	}

	spec, exists := pack.Catalog.Items[selectedKey]
	if !exists {
		_ = e.CreateMessage(discord.MessageCreate{Content: "Item not found.", Flags: discord.MessageFlagEphemeral})
		return
	}
	embed := buildItemDetailEmbed(selectedKey, spec)
	comps := []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewSuccessButton(
				discordfmt.Truncate("Buy "+spec.Name, maxShopButtonLabelRunes),
				fmt.Sprintf("%s:buy:%s", shopComponentPrefix, selectedKey),
			),
		),
	}
	_ = e.CreateMessage(discord.MessageCreate{
		Embeds:     []discord.Embed{embed},
		Components: comps,
		Flags:      discord.MessageFlagEphemeral,
	})
}

func (g *Gateway) loadShopCampaign(ctx context.Context, guildID string) (*db.Campaign, *campaignpack.Pack, string, error) {
	camp, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return nil, nil, "", err
	}
	if camp == nil {
		return nil, nil, "No active campaign in this server. Create or activate one with `/campaign`.", nil
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return nil, nil, "", fmt.Errorf("parse campaign pack: %w", err)
	}
	if !pack.ModuleEnabled("catalog") {
		return nil, nil, "The catalog storefront module is disabled for this campaign. Enable it with `/campaign-config toggle-module module:catalog enabled:true`.", nil
	}
	if pack.Catalog == nil || (len(pack.Catalog.Items) == 0 && len(pack.Catalog.Recipes) == 0) {
		return nil, nil, "No catalog items or recipes are configured in this campaign pack yet.", nil
	}
	return camp, pack, "", nil
}

func (g *Gateway) executePurchase(ctx context.Context, camp *db.Campaign, pack *campaignpack.Pack, userID, key, idemKey string) (string, *db.CatalogOrder) {
	log := logging.FromContext(ctx, g.logger())
	spec, ok := pack.Catalog.Items[key]
	if !ok {
		return fmt.Sprintf("Item `%s` was not found in the catalog.", key), nil
	}
	mode := catalog.ApprovalMode(pack)
	order, created, err := g.store.ExecuteCatalogOrder(ctx, db.CatalogOrderParams{
		CampaignID:     camp.ID,
		UserID:         userID,
		OrderKind:      catalog.OrderKindPurchase,
		ItemKey:        key,
		ItemName:       spec.Name,
		CurrencyKey:    spec.CurrencyKey,
		CurrencyCost:   spec.Price,
		ClockKey:       spec.ClockKey,
		ClockCost:      spec.ClockCost,
		StockLimit:     spec.StockLimit,
		PerPlayerLimit: spec.PerPlayerLimit,
		OutputItemRef:  spec.VTTItemRef,
		OutputQuantity: spec.EffectiveQuantity(),
		ApprovalMode:   mode,
		IdempotencyKey: idemKey,
		CorrelationID:  logging.CorrelationIDFromContext(ctx),
	})
	if err != nil {
		log.Warn("catalog purchase failed", "item_key", key, "user_id", userID, "err", err)
		return formatCatalogOrderError(spec.Name, err), nil
	}
	if !created {
		return fmt.Sprintf("Order for **%s** was already processed (`%s`).", order.ItemName, order.ID), nil
	}
	if mode == campaignpack.ApprovalModeDMReview {
		return fmt.Sprintf("📝 Requested **%s** (x%d). Queued for DM approval in `/review-session`.", order.ItemName, order.Quantity), nil
	}
	return fmt.Sprintf("🛒 Purchased **%s** (x%d)! Queued for VTT sheet sync.", order.ItemName, order.Quantity), order
}

func (g *Gateway) executeCraft(ctx context.Context, camp *db.Campaign, pack *campaignpack.Pack, userID, key, idemKey string) (string, *db.CatalogOrder) {
	log := logging.FromContext(ctx, g.logger())
	spec, ok := pack.Catalog.Recipes[key]
	if !ok {
		return fmt.Sprintf("Recipe `%s` was not found in the catalog.", key), nil
	}
	mode := catalog.ApprovalMode(pack)
	order, created, err := g.store.ExecuteCatalogOrder(ctx, db.CatalogOrderParams{
		CampaignID:     camp.ID,
		UserID:         userID,
		OrderKind:      catalog.OrderKindCraft,
		ItemKey:        key,
		ItemName:       spec.Name,
		CurrencyKey:    spec.CurrencyKey,
		CurrencyCost:   spec.CurrencyCost,
		ClockKey:       spec.ClockKey,
		ClockCost:      spec.ClockCost,
		StockLimit:     spec.StockLimit,
		PerPlayerLimit: spec.PerPlayerLimit,
		Inputs:         spec.Inputs,
		OutputItemRef:  spec.OutputItemRef,
		OutputQuantity: spec.EffectiveOutputQuantity(),
		ApprovalMode:   mode,
		IdempotencyKey: idemKey,
		CorrelationID:  logging.CorrelationIDFromContext(ctx),
	})
	if err != nil {
		log.Warn("catalog craft failed", "recipe_key", key, "user_id", userID, "err", err)
		return formatCatalogOrderError(spec.Name, err), nil
	}
	if !created {
		return fmt.Sprintf("Craft order for **%s** was already processed (`%s`).", order.ItemName, order.ID), nil
	}
	if mode == campaignpack.ApprovalModeDMReview {
		return fmt.Sprintf("📝 Requested craft of **%s** (x%d). Queued for DM approval in `/review-session`.", order.ItemName, order.Quantity), nil
	}
	return fmt.Sprintf("⚒️ Crafted **%s** (x%d)! Ingredients removed and item queued for VTT sheet sync.", order.ItemName, order.Quantity), order
}

func (g *Gateway) buildShopPageView(
	ctx context.Context,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	userID, tab, category string,
	pageIndex int,
) (discord.Embed, []discord.LayoutComponent) {
	var page catalog.Page
	title := "🛒 Campaign Storefront"
	if tab == "recipes" {
		page = catalog.PageRecipes(pack, category, pageIndex)
		title = "⚒️ Crafting Exchange"
	} else {
		page = catalog.PageItems(pack, category, pageIndex)
	}
	if category != "" {
		title += " · " + category
	}

	var b strings.Builder
	if snap, err := g.store.GetCharacterSnapshotByUser(ctx, camp.ID, userID); err == nil && snap != nil {
		debits, _ := g.store.PendingCurrencyDebitsByActor(ctx, camp.ID, snap.ExternalActorID)
		b.WriteString(formatAvailableBalances(snap, debits))
	} else {
		b.WriteString("*No synced VTT character sheet linked to your Discord account yet.*\n")
	}

	if clocks, err := g.store.ListClocks(ctx, camp.ID, false); err == nil && len(clocks) > 0 {
		parts := make([]string, 0, len(clocks))
		for _, c := range clocks {
			parts = append(parts, fmt.Sprintf("%s: %d/%d %s", c.Label, c.CurrentValue, c.MaxValue, c.Unit))
		}
		b.WriteString("**Clocks:** " + strings.Join(parts, " · ") + "\n")
	}
	b.WriteString("\n")

	if len(page.Entries) == 0 {
		b.WriteString("*(No entries match this filter.)*")
	} else {
		for _, entry := range page.Entries {
			fmt.Fprintf(&b, "**%s** (`%s`)", entry.Name, entry.Key)
			if entry.Category != "" {
				// Use '*' rather than '_' for italics so underscored category
				// keys (e.g. magic_items) don't break Discord's Markdown parser.
				fmt.Fprintf(&b, " *[%s]*", entry.Category)
			}
			costs := formatEntryCosts(entry)
			if costs != "" {
				fmt.Fprintf(&b, " — %s", costs)
			}
			b.WriteString("\n")
			if entry.Description != "" {
				b.WriteString(entry.Description + "\n")
			}
			b.WriteString("\n")
		}
	}

	embed := discord.Embed{
		Title:       discordfmt.Truncate(title, maxShopEmbedTitleRunes),
		Description: discordfmt.Truncate(strings.TrimSpace(b.String()), discordfmt.EmbedDescriptionLimit),
		Color:       shopEmbedColor,
		Footer: &discord.EmbedFooter{
			Text: fmt.Sprintf("Page %d/%d · %d total", page.PageIndex+1, page.TotalPages, page.TotalItems),
		},
	}

	var comps []discord.LayoutComponent
	if len(page.Entries) > 0 {
		opts := make([]discord.StringSelectMenuOption, 0, len(page.Entries))
		for _, entry := range page.Entries {
			opt := discord.NewStringSelectMenuOption(
				discordfmt.Truncate(entry.Name, maxShopSelectOptionRunes),
				entry.Key,
			)
			if costs := formatEntryCosts(entry); costs != "" {
				opt = opt.WithDescription(discordfmt.Truncate(costs, maxShopSelectOptionRunes))
			}
			opts = append(opts, opt)
		}
		placeholder := "Select an item to buy..."
		if tab == "recipes" {
			placeholder = "Select a recipe to craft..."
		}
		comps = append(comps, discord.NewActionRow(
			discord.NewStringSelectMenu(fmt.Sprintf("%s:select:%s", shopComponentPrefix, tab), placeholder, opts...),
		))
	}

	catSlug := truncateRunesUTF8(category, maxShopCategoryCustomIDRunes)
	prevBtn := discord.NewSecondaryButton("◀ Prev", fmt.Sprintf("%s:page:%s:%d:%s", shopComponentPrefix, tab, page.PageIndex-1, catSlug)).
		WithDisabled(page.PageIndex <= 0)
	nextBtn := discord.NewSecondaryButton("Next ▶", fmt.Sprintf("%s:page:%s:%d:%s", shopComponentPrefix, tab, page.PageIndex+1, catSlug)).
		WithDisabled(page.PageIndex+1 >= page.TotalPages)
	otherTab := "recipes"
	switchLabel := "⚒️ Switch to Recipes"
	if tab == "recipes" {
		otherTab = "items"
		switchLabel = "🛒 Switch to Items"
	}
	tabBtn := discord.NewPrimaryButton(switchLabel, fmt.Sprintf("%s:page:%s:0:%s", shopComponentPrefix, otherTab, catSlug))
	comps = append(comps, discord.NewActionRow(prevBtn, nextBtn, tabBtn))

	return embed, comps
}

func (g *Gateway) postShopAuditNotice(pack *campaignpack.Pack, userID, verb string, order *db.CatalogOrder) {
	if pack == nil || order == nil || g.client == nil {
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
	msg := fmt.Sprintf("📋 **Catalog (%s):** <@%s> %s **%s** (x%d, `%s`).",
		order.OrderKind, userID, verb, order.ItemName, order.Quantity, order.ItemKey)
	_, _ = g.client.Rest.CreateMessage(cid, discord.NewMessageCreate().WithContent(msg))
}

func buildItemDetailEmbed(key string, spec campaignpack.CatalogItemSpec) discord.Embed {
	var b strings.Builder
	if spec.Description != "" {
		b.WriteString(spec.Description + "\n\n")
	}
	fmt.Fprintf(&b, "**Key:** `%s`\n", key)
	if spec.Price > 0 {
		fmt.Fprintf(&b, "**Price:** %d `%s`\n", spec.Price, spec.CurrencyKey)
	}
	if spec.ClockCost > 0 {
		fmt.Fprintf(&b, "**Clock cost:** %d `%s`\n", spec.ClockCost, spec.ClockKey)
	}
	if spec.StockLimit > 0 {
		fmt.Fprintf(&b, "**Stock limit:** %d\n", spec.StockLimit)
	}
	if spec.PerPlayerLimit > 0 {
		fmt.Fprintf(&b, "**Per-player limit:** %d\n", spec.PerPlayerLimit)
	}
	return discord.Embed{
		Title:       "🛒 " + spec.Name,
		Description: strings.TrimSpace(b.String()),
		Color:       shopEmbedColor,
	}
}

func buildRecipeDetailEmbed(key string, spec campaignpack.CatalogRecipeSpec) discord.Embed {
	var b strings.Builder
	if spec.Description != "" {
		b.WriteString(spec.Description + "\n\n")
	}
	fmt.Fprintf(&b, "**Key:** `%s`\n", key)
	if len(spec.Inputs) > 0 {
		parts := make([]string, 0, len(spec.Inputs))
		for _, in := range spec.Inputs {
			parts = append(parts, fmt.Sprintf("%dx %s", in.Quantity, in.Name))
		}
		b.WriteString("**Ingredients:** " + strings.Join(parts, ", ") + "\n")
	}
	if spec.CurrencyCost > 0 {
		fmt.Fprintf(&b, "**Currency cost:** %d `%s`\n", spec.CurrencyCost, spec.CurrencyKey)
	}
	if spec.ClockCost > 0 {
		fmt.Fprintf(&b, "**Clock cost:** %d `%s`\n", spec.ClockCost, spec.ClockKey)
	}
	return discord.Embed{
		Title:       "⚒️ " + spec.Name,
		Description: strings.TrimSpace(b.String()),
		Color:       shopEmbedColor,
	}
}

func formatAvailableBalances(snap *vtt.SheetSnapshot, debits map[string]int64) string {
	if snap == nil {
		return "*No synced VTT character sheet linked to your Discord account yet.*\n"
	}
	if len(snap.Currencies) == 0 {
		return fmt.Sprintf("**Character:** %s (no currencies on synced sheet)\n", snap.Name)
	}
	keys := make([]string, 0, len(snap.Currencies))
	for k := range snap.Currencies {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		avail := vtt.AvailableCurrency(snap.Currencies[k], debits[k])
		parts = append(parts, fmt.Sprintf("%d %s", avail, k))
	}
	return fmt.Sprintf("**%s's Available Balance:** %s\n", snap.Name, strings.Join(parts, " · "))
}

func formatEntryCosts(entry catalog.CatalogEntry) string {
	var parts []string
	if entry.CurrencyCost > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", entry.CurrencyCost, entry.CurrencyKey))
	}
	if entry.ClockCost > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", entry.ClockCost, entry.ClockKey))
	}
	if len(entry.Inputs) > 0 {
		parts = append(parts, fmt.Sprintf("%d ingredient(s)", len(entry.Inputs)))
	}
	return strings.Join(parts, " + ")
}

func formatShopHistory(orders []db.CatalogOrder) string {
	if len(orders) == 0 {
		return "You have no catalog purchases or crafts in this campaign yet."
	}
	var b strings.Builder
	b.WriteString("**Your Recent Catalog Orders**\n")
	for _, o := range orders {
		fmt.Fprintf(&b, "• `%s` **%s** (x%d, `%s`) — `%s`\n", o.OrderKind, o.ItemName, o.Quantity, o.ItemKey, o.Status)
	}
	return strings.TrimSpace(b.String())
}

func formatCatalogOrderError(itemName string, err error) string {
	switch {
	case errors.Is(err, catalog.ErrNoSyncedSheet):
		return fmt.Sprintf("Could not process **%s**: no synced VTT character sheet was found for your Discord account.", itemName)
	case errors.Is(err, catalog.ErrOutOfStock):
		return fmt.Sprintf("Could not process **%s**: out of stock.", itemName)
	case errors.Is(err, catalog.ErrPerPlayerLimit):
		return fmt.Sprintf("Could not process **%s**: you have reached the per-player limit.", itemName)
	case errors.Is(err, catalog.ErrMissingIngredients):
		return fmt.Sprintf("Could not craft **%s**: %s", itemName, strings.TrimPrefix(err.Error(), catalog.ErrMissingIngredients.Error()+": "))
	case errors.Is(err, vtt.ErrInsufficientFunds):
		return fmt.Sprintf("Could not process **%s**: insufficient available currency.", itemName)
	case errors.Is(err, trackers.ErrInsufficientClock):
		return fmt.Sprintf("Could not process **%s**: insufficient campaign clock remaining.", itemName)
	case errors.Is(err, trackers.ErrNotFound):
		return fmt.Sprintf("Could not process **%s**: required campaign clock has not been configured yet.", itemName)
	default:
		return fmt.Sprintf("Could not process **%s**: unexpected error. Please try again.", itemName)
	}
}

func normalizeShopTab(tab string) string {
	if strings.TrimSpace(strings.ToLower(tab)) == "recipes" {
		return "recipes"
	}
	return "items"
}

func truncateRunesUTF8(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

func parseShopCustomID(id string) (action, arg1, arg2, arg3 string, ok bool) {
	parts := strings.SplitN(id, ":", 5)
	if len(parts) < 3 || parts[0] != shopComponentPrefix {
		return "", "", "", "", false
	}
	action = parts[1]
	arg1 = parts[2]
	if len(parts) >= 4 {
		arg2 = parts[3]
	}
	if len(parts) >= 5 {
		arg3 = parts[4]
	}
	switch action {
	case "page", "select", "buy", "craft":
		return action, arg1, arg2, arg3, true
	default:
		return "", "", "", "", false
	}
}
