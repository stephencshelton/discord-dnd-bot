package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/catalog"
	"github.com/stephencshelton/discord-dnd-bot/internal/copilot"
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
	shopEmbedColor = colorAmber

	// shopHistoryLimit bounds how many recent orders /shop history renders.
	shopHistoryLimit = 15

	// Discord protocol hard caps for interactive components and embeds
	// (fixed by Discord's API, not deployment tuning knobs).
	maxShopButtonLabelRunes      = 80
	maxShopSelectOptionRunes     = 100
	maxShopEmbedTitleRunes       = maxEmbedTitleRunes
	maxShopCategoryCustomIDRunes = campaignpack.MaxCatalogCategoryLen // 64; keeps "shop:page:recipes:99:<cat>" <= 85 bytes
)

func (g *Gateway) handleShop(ctx context.Context, ic *ictx) error {
	switch ic.subcommand() {
	case "browse":
		return g.handleShopBrowse(ctx, ic)
	case "buy":
		return g.handleShopBuy(ctx, ic)
	case "sell":
		return g.handleShopSell(ctx, ic)
	case "use":
		return g.handleShopUse(ctx, ic)
	case "craft":
		return g.handleShopCraft(ctx, ic)
	case "history":
		return g.handleShopHistory(ctx, ic)
	default:
		return ic.reply("Unknown `/shop` subcommand.", true)
	}
}

func (g *Gateway) handleShopBrowse(ctx context.Context, ic *ictx) error {
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, ic.guildID(), ic.channelID(), ic.parentChannelID())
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
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, ic.guildID(), ic.channelID(), ic.parentChannelID())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	key := strings.TrimSpace(ic.optString("item"))
	embed, auditOrder := g.executePurchase(ctx, camp, pack, ic.userID(), key, "interaction:"+ic.interactionID())
	if err := ic.replyEmbedEphemeral(embed); err != nil {
		return err
	}
	if auditOrder != nil {
		g.postShopAuditNotice(pack, ic.userID(), "purchased", auditOrder)
	}
	return nil
}

func (g *Gateway) handleShopSell(ctx context.Context, ic *ictx) error {
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, ic.guildID(), ic.channelID(), ic.parentChannelID())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	key := strings.TrimSpace(ic.optString("item"))
	qty := ic.optInt("quantity")
	if qty <= 0 {
		qty = 1
	}
	embed, auditOrder := g.executeSell(ctx, camp, pack, ic.userID(), key, qty, "interaction:"+ic.interactionID())
	if err := ic.replyEmbedEphemeral(embed); err != nil {
		return err
	}
	if auditOrder != nil {
		g.postShopAuditNotice(pack, ic.userID(), "sold", auditOrder)
	}
	return nil
}

func (g *Gateway) handleShopUse(ctx context.Context, ic *ictx) error {
	camp, pack, errMsg, err := g.loadShopUseCampaign(ctx, ic.guildID(), ic.channelID(), ic.parentChannelID())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	itemInput := strings.TrimSpace(ic.optString("item"))
	qty := ic.optInt("quantity")
	if qty <= 0 {
		qty = 1
	}
	embed, auditOrder := g.executeUse(ctx, camp, pack, ic.userID(), itemInput, qty, "interaction:"+ic.interactionID())
	if err := ic.replyEmbedEphemeral(embed); err != nil {
		return err
	}
	if auditOrder != nil {
		g.postShopAuditNotice(pack, ic.userID(), "used", auditOrder)
	}
	return nil
}

func (g *Gateway) handleShopCraft(ctx context.Context, ic *ictx) error {
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, ic.guildID(), ic.channelID(), ic.parentChannelID())
	if err != nil {
		return err
	}
	if errMsg != "" {
		return ic.reply(errMsg, true)
	}
	key := strings.TrimSpace(ic.optString("recipe"))
	embed, auditOrder := g.executeCraft(ctx, camp, pack, ic.userID(), key, "interaction:"+ic.interactionID())
	if err := ic.replyEmbedEphemeral(embed); err != nil {
		return err
	}
	if auditOrder != nil {
		g.postShopAuditNotice(pack, ic.userID(), "crafted", auditOrder)
	}
	return nil
}

func (g *Gateway) handleShopHistory(ctx context.Context, ic *ictx) error {
	camp, _, errMsg, err := g.loadShopCampaign(ctx, ic.guildID(), ic.channelID(), ic.parentChannelID())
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
	return ic.replyEmbedEphemeral(buildShopHistoryEmbed(camp.Name, orders))
}

func (g *Gateway) handleShopButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	guildID := ""
	if e.GuildID() != nil {
		guildID = e.GuildID().String()
	}
	chID, parentID := interactionChannelPair(guildID != "", e.Channel())
	camp, pack, errMsg, err := g.loadShopCampaign(ctx, guildID, chID, parentID)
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
		embed, auditOrder := g.executePurchase(ctx, camp, pack, userID, arg1, "component:"+e.ID().String())
		_ = e.CreateMessage(discord.MessageCreate{Embeds: []discord.Embed{embed}, Flags: discord.MessageFlagEphemeral})
		if auditOrder != nil {
			g.postShopAuditNotice(pack, userID, "purchased", auditOrder)
		}
	case "craft":
		embed, auditOrder := g.executeCraft(ctx, camp, pack, userID, arg1, "component:"+e.ID().String())
		_ = e.CreateMessage(discord.MessageCreate{Embeds: []discord.Embed{embed}, Flags: discord.MessageFlagEphemeral})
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
	chID, parentID := interactionChannelPair(guildID != "", e.Channel())
	_, pack, errMsg, err := g.loadShopCampaign(ctx, guildID, chID, parentID)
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

func (g *Gateway) loadShopCampaign(ctx context.Context, guildID, channelID, parentChannelID string) (*db.Campaign, *campaignpack.Pack, string, error) {
	camp, err := g.activeCampaignForChannel(ctx, guildID, channelID, parentChannelID)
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

// loadShopUseCampaign loads the active campaign and pack for /shop use without
// requiring catalog items to be configured, since players may use looted VTT
// consumables that are not listed in the campaign storefront.
func (g *Gateway) loadShopUseCampaign(ctx context.Context, guildID, channelID, parentChannelID string) (*db.Campaign, *campaignpack.Pack, string, error) {
	camp, err := g.activeCampaignForChannel(ctx, guildID, channelID, parentChannelID)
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
	return camp, pack, "", nil
}

func (g *Gateway) executePurchase(ctx context.Context, camp *db.Campaign, pack *campaignpack.Pack, userID, key, idemKey string) (discord.Embed, *db.CatalogOrder) {
	log := logging.FromContext(ctx, g.logger())
	now := time.Now().UTC()
	spec, ok := pack.Catalog.Items[key]
	if !ok {
		return buildShopOrderEmbed(catalog.OrderKindPurchase, camp.Name, key, nil, false, "", "", fmt.Sprintf("Item `%s` was not found in the catalog.", key), now), nil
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
		return buildShopOrderEmbed(catalog.OrderKindPurchase, camp.Name, spec.Name, nil, false, mode, "", formatCatalogOrderError(spec.Name, err), now), nil
	}
	balance := g.userAvailableBalanceSummary(ctx, camp.ID, userID)
	embed := buildShopOrderEmbed(catalog.OrderKindPurchase, camp.Name, spec.Name, order, created, mode, balance, "", now)
	if !created || mode == campaignpack.ApprovalModeDMReview {
		return embed, nil
	}
	return embed, order
}

// shopSellStore is the narrow persistence interface needed by executeSellCore
// so /shop sell behavior can be unit-tested without PostgreSQL.
type shopSellStore interface {
	ExecuteCatalogSell(ctx context.Context, p db.CatalogSellParams) (*db.CatalogOrder, bool, error)
	GetProjectedCharacterSnapshotByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*vtt.ProjectedSnapshot, error)
}

var _ shopSellStore = (*db.Store)(nil)

func (g *Gateway) executeSell(ctx context.Context, camp *db.Campaign, pack *campaignpack.Pack, userID, key string, qty int, idemKey string) (discord.Embed, *db.CatalogOrder) {
	return executeSellCore(ctx, g.store, camp, pack, userID, key, qty, idemKey, time.Now().UTC())
}

func executeSellCore(
	ctx context.Context,
	store shopSellStore,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	userID, key string,
	qty int,
	idemKey string,
	now time.Time,
) (discord.Embed, *db.CatalogOrder) {
	log := logging.FromContext(ctx, nil)
	if qty <= 0 {
		qty = 1
	}
	if qty > copilot.MaxShopBuyQuantity {
		return buildShopOrderEmbed(catalog.OrderKindSell, camp.Name, "", nil, false, "", "",
			fmt.Sprintf("Quantity %d exceeds the maximum of %d per sale.", qty, copilot.MaxShopBuyQuantity), now), nil
	}
	spec, ok := pack.Catalog.Items[key]
	if !ok {
		return buildShopOrderEmbed(catalog.OrderKindSell, camp.Name, "", nil, false, "", "",
			"That item was not found in the campaign catalog.", now), nil
	}
	unitSell := spec.EffectiveSellPrice(pack.Catalog.EffectiveSellRatio())
	if unitSell <= 0 || strings.TrimSpace(spec.CurrencyKey) == "" {
		return buildShopOrderEmbed(catalog.OrderKindSell, camp.Name, spec.Name, nil, false, "", "",
			fmt.Sprintf("**%s** cannot be sold to the shop.", spec.Name), now), nil
	}
	mode := catalog.ApprovalMode(pack)
	order, created, err := store.ExecuteCatalogSell(ctx, db.CatalogSellParams{
		CampaignID:     camp.ID,
		UserID:         userID,
		ItemKey:        key,
		ItemName:       spec.Name,
		ItemRef:        spec.VTTItemRef,
		Quantity:       qty,
		CurrencyKey:    spec.CurrencyKey,
		UnitSellPrice:  int64(unitSell),
		ApprovalMode:   mode,
		IdempotencyKey: idemKey,
		CorrelationID:  logging.CorrelationIDFromContext(ctx),
	})
	if err != nil {
		log.Warn("catalog sell failed", "item_key", key, "user_id", userID, "err", err)
		return buildShopOrderEmbed(catalog.OrderKindSell, camp.Name, spec.Name, nil, false, mode, "", formatCatalogOrderError(spec.Name, err), now), nil
	}
	balance := ""
	if proj, perr := store.GetProjectedCharacterSnapshotByUser(ctx, camp.ID, userID); perr == nil && proj != nil {
		balance = strings.TrimSpace(formatProjectedDisplayBalances(proj))
	}
	embed := buildShopOrderEmbed(catalog.OrderKindSell, camp.Name, spec.Name, order, created, mode, balance, "", now)
	if !created || mode == campaignpack.ApprovalModeDMReview {
		return embed, nil
	}
	return embed, order
}

// shopUseStore is the narrow persistence interface needed by executeUseCore
// so /shop use behavior can be unit-tested without PostgreSQL.
type shopUseStore interface {
	ExecuteCatalogUse(ctx context.Context, p db.CatalogUseParams) (*db.CatalogOrder, bool, error)
	GetProjectedCharacterSnapshotByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*vtt.ProjectedSnapshot, error)
}

var _ shopUseStore = (*db.Store)(nil)

func (g *Gateway) executeUse(ctx context.Context, camp *db.Campaign, pack *campaignpack.Pack, userID, itemInput string, qty int, idemKey string) (discord.Embed, *db.CatalogOrder) {
	return executeUseCore(ctx, g.store, camp, pack, userID, itemInput, qty, idemKey, time.Now().UTC())
}

func executeUseCore(
	ctx context.Context,
	store shopUseStore,
	camp *db.Campaign,
	pack *campaignpack.Pack,
	userID, itemInput string,
	qty int,
	idemKey string,
	now time.Time,
) (discord.Embed, *db.CatalogOrder) {
	log := logging.FromContext(ctx, nil)
	if qty <= 0 {
		qty = 1
	}
	if qty > copilot.MaxShopBuyQuantity {
		return buildShopOrderEmbed(catalog.OrderKindUse, camp.Name, "", nil, false, "", "",
			fmt.Sprintf("Quantity %d exceeds the maximum of %d per use.", qty, copilot.MaxShopBuyQuantity), now), nil
	}
	raw := strings.TrimSpace(itemInput)
	if raw == "" {
		return buildShopOrderEmbed(catalog.OrderKindUse, camp.Name, "", nil, false, "", "",
			"Please specify an item from your inventory to use.", now), nil
	}
	var snap *vtt.SheetSnapshot
	if proj, perr := store.GetProjectedCharacterSnapshotByUser(ctx, camp.ID, userID); perr == nil && proj != nil {
		snap = proj.Snapshot
	}
	itemKey, itemName, itemRef := catalog.ResolveOwnedItem(pack, snap, raw)
	mode := catalog.ApprovalMode(pack)
	order, created, err := store.ExecuteCatalogUse(ctx, db.CatalogUseParams{
		CampaignID:     camp.ID,
		UserID:         userID,
		ItemKey:        itemKey,
		ItemName:       itemName,
		ItemRef:        itemRef,
		Quantity:       qty,
		ApprovalMode:   mode,
		IdempotencyKey: idemKey,
		CorrelationID:  logging.CorrelationIDFromContext(ctx),
	})
	if err != nil {
		log.Warn("catalog use failed", "item_key", itemKey, "user_id", userID, "err", err)
		return buildShopOrderEmbed(catalog.OrderKindUse, camp.Name, itemName, nil, false, mode, "", formatCatalogOrderError(itemName, err), now), nil
	}
	invSummary := ""
	if proj, perr := store.GetProjectedCharacterSnapshotByUser(ctx, camp.ID, userID); perr == nil && proj != nil {
		invSummary = formatProjectedItemRemainingSummary(proj, itemName)
	}
	embed := buildShopOrderEmbed(catalog.OrderKindUse, camp.Name, itemName, order, created, mode, invSummary, "", now)
	if !created || mode == campaignpack.ApprovalModeDMReview {
		return embed, nil
	}
	return embed, order
}

func formatProjectedItemRemainingSummary(proj *vtt.ProjectedSnapshot, itemName string) string {
	if proj == nil || proj.Snapshot == nil {
		return ""
	}
	want := strings.ToLower(strings.TrimSpace(itemName))
	var remaining int64
	for _, it := range proj.Inventory {
		if strings.ToLower(strings.TrimSpace(it.Name)) == want && it.Quantity > 0 {
			remaining += it.Quantity
		}
	}
	base := fmt.Sprintf("**%s:** %d remaining in inventory", itemName, remaining)
	if ind := vtt.FormatPendingSyncIndicator(proj.PendingSyncCount); ind != "" {
		return base + " · " + ind
	}
	return base
}

func (g *Gateway) executeCraft(ctx context.Context, camp *db.Campaign, pack *campaignpack.Pack, userID, key, idemKey string) (discord.Embed, *db.CatalogOrder) {
	log := logging.FromContext(ctx, g.logger())
	now := time.Now().UTC()
	spec, ok := pack.Catalog.Recipes[key]
	if !ok {
		return buildShopOrderEmbed(catalog.OrderKindCraft, camp.Name, key, nil, false, "", "", fmt.Sprintf("Recipe `%s` was not found in the catalog.", key), now), nil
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
		return buildShopOrderEmbed(catalog.OrderKindCraft, camp.Name, spec.Name, nil, false, mode, "", formatCatalogOrderError(spec.Name, err), now), nil
	}
	balance := g.userAvailableBalanceSummary(ctx, camp.ID, userID)
	embed := buildShopOrderEmbed(catalog.OrderKindCraft, camp.Name, spec.Name, order, created, mode, balance, "", now)
	if !created || mode == campaignpack.ApprovalModeDMReview {
		return embed, nil
	}
	return embed, order
}

func (g *Gateway) userAvailableBalanceSummary(ctx context.Context, campaignID uuid.UUID, userID string) string {
	proj, err := g.store.GetProjectedCharacterSnapshotByUser(ctx, campaignID, userID)
	if err != nil || proj == nil {
		return ""
	}
	return strings.TrimSpace(formatProjectedAvailableBalances(proj))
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
	if proj, err := g.store.GetProjectedCharacterSnapshotByUser(ctx, camp.ID, userID); err == nil && proj != nil {
		b.WriteString(formatProjectedAvailableBalances(proj))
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

// formatProjectedAvailableBalances renders the storefront balance header from a
// unified ProjectedSnapshot, using AvailableCurrencies (matching atomic
// anti-double-spend checks) and appending a subtle pending-sync indicator when
// unacknowledged outbox mutations exist.
func formatProjectedAvailableBalances(proj *vtt.ProjectedSnapshot) string {
	if proj == nil || proj.Snapshot == nil {
		return "*No synced VTT character sheet linked to your Discord account yet.*\n"
	}
	snap := proj.Snapshot
	indicator := vtt.FormatPendingSyncIndicator(proj.PendingSyncCount)
	suffix := ""
	if indicator != "" {
		suffix = " · " + indicator
	}
	if len(proj.AvailableCurrencies) == 0 {
		return fmt.Sprintf("**Character:** %s (no currencies on synced sheet)%s\n", snap.Name, suffix)
	}
	keys := make([]string, 0, len(proj.AvailableCurrencies))
	for k := range proj.AvailableCurrencies {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d %s", proj.AvailableCurrencies[k], k))
	}
	return fmt.Sprintf("**%s's Available Balance:** %s%s\n", snap.Name, strings.Join(parts, " · "), suffix)
}

// formatProjectedDisplayBalances renders the character's projected display
// balances from proj.Currencies (which includes positive pending credits such
// as freshly queued /shop sell proceeds) along with any pending-sync badge.
func formatProjectedDisplayBalances(proj *vtt.ProjectedSnapshot) string {
	if proj == nil || proj.Snapshot == nil {
		return "*No synced VTT character sheet linked to your Discord account yet.*\n"
	}
	snap := proj.Snapshot
	indicator := vtt.FormatPendingSyncIndicator(proj.PendingSyncCount)
	suffix := ""
	if indicator != "" {
		suffix = " · " + indicator
	}
	if len(proj.Currencies) == 0 {
		return fmt.Sprintf("**Character:** %s (no currencies on synced sheet)%s\n", snap.Name, suffix)
	}
	keys := make([]string, 0, len(proj.Currencies))
	for k := range proj.Currencies {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d %s", proj.Currencies[k], k))
	}
	return fmt.Sprintf("**%s's Projected Balance:** %s%s\n", snap.Name, strings.Join(parts, " · "), suffix)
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

// buildShopOrderEmbed renders a /shop buy or /shop craft outcome as an amber
// embed (or crimson on failure) with status badge, relative timestamp, cost
// breakdown, and remaining balance.
func buildShopOrderEmbed(
	kind catalog.OrderKind,
	campaignName, itemName string,
	order *db.CatalogOrder,
	created bool,
	mode campaignpack.ApprovalMode,
	balanceSummary, errMsg string,
	now time.Time,
) discord.Embed {
	icon := "🛒"
	verb := "Purchase"
	switch kind {
	case catalog.OrderKindCraft:
		icon = "⚒️"
		verb = "Craft"
	case catalog.OrderKindSell:
		icon = "💰"
		verb = "Sale"
	case catalog.OrderKindUse:
		icon = "🧪"
		verb = "Use"
	}
	var footer *discord.EmbedFooter
	var footerLen int
	if name := strings.TrimSpace(campaignName); name != "" {
		footer = &discord.EmbedFooter{Text: name}
		footerLen = len([]rune(name))
	}

	if errMsg != "" {
		title := discordfmt.Truncate(fmt.Sprintf("%s %s Failed", icon, verb), maxShopEmbedTitleRunes)
		return discord.Embed{
			Title:       title,
			Description: discordfmt.Truncate(errMsg, discordfmt.EmbedDescriptionLimit),
			Color:       colorCrimson,
			Footer:      footer,
		}
	}

	statusBadge := "✅ Queued for VTT sheet sync"
	if !created {
		statusBadge = "ℹ️ Already processed"
	} else if mode == campaignpack.ApprovalModeDMReview {
		statusBadge = "⏳ Pending DM approval (`/review-session`)"
	} else if kind == catalog.OrderKindCraft {
		statusBadge = "✅ Crafted — ingredients removed & queued for VTT sync"
	} else if kind == catalog.OrderKindSell {
		statusBadge = "✅ Sold — item removal & currency credit queued for VTT sync"
	} else if kind == catalog.OrderKindUse {
		statusBadge = "✅ Used — queued for VTT sync"
	}

	displayName := itemName
	qty := 1
	itemKey := ""
	when := now
	var costParts []string
	if order != nil {
		if order.ItemName != "" {
			displayName = order.ItemName
		}
		if order.Quantity > 0 {
			qty = order.Quantity
		}
		itemKey = order.ItemKey
		if !order.CreatedAt.IsZero() {
			when = order.CreatedAt
		}
		if order.CurrencyCost > 0 {
			if kind == catalog.OrderKindSell {
				costParts = append(costParts, fmt.Sprintf("+%d %s", order.CurrencyCost, order.CurrencyKey))
			} else {
				costParts = append(costParts, fmt.Sprintf("%d `%s`", order.CurrencyCost, order.CurrencyKey))
			}
		}
		if order.ClockCost > 0 {
			costParts = append(costParts, fmt.Sprintf("%d `%s`", order.ClockCost, order.ClockKey))
		}
	}

	title := discordfmt.Truncate(fmt.Sprintf("%s %s (x%d)", icon, displayName, qty), maxShopEmbedTitleRunes)
	fields := []discord.EmbedField{
		{Name: "Status", Value: statusBadge, Inline: boolPtr(true)},
	}
	if !when.IsZero() {
		fields = append(fields, discord.EmbedField{
			Name:   "Time",
			Value:  fmt.Sprintf("<t:%d:R>", when.Unix()),
			Inline: boolPtr(true),
		})
	}
	if itemKey != "" && kind != catalog.OrderKindSell && kind != catalog.OrderKindUse {
		fields = append(fields, discord.EmbedField{
			Name:   "Key",
			Value:  fmt.Sprintf("`%s`", itemKey),
			Inline: boolPtr(true),
		})
	}
	if len(costParts) > 0 {
		costFieldName := "Cost"
		if kind == catalog.OrderKindSell {
			costFieldName = "Credited"
		}
		fields = append(fields, discord.EmbedField{
			Name:   costFieldName,
			Value:  strings.Join(costParts, " + "),
			Inline: boolPtr(true),
		})
	}
	if strings.TrimSpace(balanceSummary) != "" {
		balFieldName := "Remaining Balance"
		switch kind {
		case catalog.OrderKindSell:
			balFieldName = "Projected Balance"
		case catalog.OrderKindUse:
			balFieldName = "Inventory"
		}
		fields = append(fields, discord.EmbedField{
			Name:   balFieldName,
			Value:  strings.TrimSpace(balanceSummary),
			Inline: boolPtr(false),
		})
	}

	return discord.Embed{
		Title:  title,
		Color:  shopEmbedColor,
		Fields: fitEmbedFields(len([]rune(title))+footerLen, fields),
		Footer: footer,
	}
}

// buildShopHistoryEmbed renders a player's recent catalog orders as an amber
// embed with status badges, cost details, and relative <t:UNIX:R> timestamps.
func buildShopHistoryEmbed(campaignName string, orders []db.CatalogOrder) discord.Embed {
	const title = "🧾 Recent Catalog Orders"
	var footer *discord.EmbedFooter
	var footerLen int
	if name := strings.TrimSpace(campaignName); name != "" {
		footer = &discord.EmbedFooter{Text: name}
		footerLen = len([]rune(name))
	}
	if len(orders) == 0 {
		return discord.Embed{
			Title:       title,
			Description: "You have no catalog purchases or crafts in this campaign yet.",
			Color:       shopEmbedColor,
			Footer:      footer,
		}
	}

	fields := make([]discord.EmbedField, 0, len(orders))
	for _, o := range orders {
		icon := "🛒"
		switch o.OrderKind {
		case catalog.OrderKindCraft:
			icon = "⚒️"
		case catalog.OrderKindSell:
			icon = "💰"
		case catalog.OrderKindUse:
			icon = "🧪"
		}
		name := fmt.Sprintf("%s %s (x%d)", icon, o.ItemName, o.Quantity)
		parts := []string{shopOrderStatusBadge(o.Status), fmt.Sprintf("`%s`", o.ItemKey)}
		if o.CurrencyCost > 0 {
			if o.OrderKind == catalog.OrderKindSell {
				parts = append(parts, fmt.Sprintf("+%d %s", o.CurrencyCost, o.CurrencyKey))
			} else {
				parts = append(parts, fmt.Sprintf("%d %s", o.CurrencyCost, o.CurrencyKey))
			}
		}
		if o.ClockCost > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", o.ClockCost, o.ClockKey))
		}
		if !o.CreatedAt.IsZero() {
			parts = append(parts, fmt.Sprintf("<t:%d:R>", o.CreatedAt.Unix()))
		}
		fields = append(fields, discord.EmbedField{
			Name:   discordfmt.Truncate(name, discordfmt.EmbedFieldNameLimit),
			Value:  strings.Join(parts, " · "),
			Inline: boolPtr(false),
		})
	}

	return discord.Embed{
		Title:  title,
		Color:  shopEmbedColor,
		Fields: fitEmbedFields(len([]rune(title))+footerLen, fields),
		Footer: footer,
	}
}

func shopOrderStatusBadge(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "fulfilled", "approved":
		return "✅ `" + status + "`"
	case "pending", "pending_approval", "queued":
		return "⏳ `" + status + "`"
	case "rejected", "failed", "cancelled", "canceled":
		return "❌ `" + status + "`"
	default:
		return "`" + status + "`"
	}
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
	case errors.Is(err, catalog.ErrUnsellableItem):
		return fmt.Sprintf("Could not sell **%s**: this item cannot be sold to the shop.", itemName)
	case errors.Is(err, catalog.ErrInsufficientInventory):
		return fmt.Sprintf("Could not process **%s**: %s", itemName, strings.TrimPrefix(err.Error(), catalog.ErrInsufficientInventory.Error()+": "))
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
