package gateway

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/catalog"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// TestParseShopCustomID verifies strict parsing of shop:<action>:... component
// IDs across pagination, select menus, buy, and craft buttons.
func TestParseShopCustomID(t *testing.T) {
	action, a1, a2, a3, ok := parseShopCustomID("shop:page:items:2:Gear")
	if !ok || action != "page" || a1 != "items" || a2 != "2" || a3 != "Gear" {
		t.Fatalf("parse page = (%q,%q,%q,%q,%v)", action, a1, a2, a3, ok)
	}
	action, a1, _, _, ok = parseShopCustomID("shop:buy:potion")
	if !ok || action != "buy" || a1 != "potion" {
		t.Fatalf("parse buy = (%q,%q,%v)", action, a1, ok)
	}
	for _, bad := range []string{"", "ev:resolve:123", "shop:unknown:foo", "shop:buy"} {
		if _, _, _, _, ok := parseShopCustomID(bad); ok {
			t.Errorf("parseShopCustomID(%q) = true, want false", bad)
		}
	}
}

// TestFormatAvailableBalancesAccountsForPendingDebits verifies the storefront
// balance header subtracts pending negative VTT debits to match anti-double-spend
// enforcement.
func TestFormatAvailableBalancesAccountsForPendingDebits(t *testing.T) {
	snap := &vtt.SheetSnapshot{
		Name:       "Grog",
		Currencies: map[string]int64{"gold": 100, "silver": 25},
	}
	debits := map[string]int64{"gold": -40}
	out := formatAvailableBalances(snap, debits)
	if !strings.Contains(out, "60 gold") || !strings.Contains(out, "25 silver") {
		t.Fatalf("formatAvailableBalances = %q, want 60 gold and 25 silver", out)
	}
	// Nil snapshot must never panic.
	if nilOut := formatAvailableBalances(nil, nil); !strings.Contains(nilOut, "No synced VTT") {
		t.Fatalf("formatAvailableBalances(nil) = %q", nilOut)
	}
}

// TestFormatProjectedAvailableBalancesShowsSpendableBalanceAndPendingBadge
// verifies that /shop uses the unified ProjectedSnapshot for display, excludes
// unconfirmed credits from spendable balance, and only shows the pending sync
// badge when PendingSyncCount > 0.
func TestFormatProjectedAvailableBalancesShowsSpendableBalanceAndPendingBadge(t *testing.T) {
	snap := &vtt.SheetSnapshot{
		Name:       "Grog",
		Currencies: map[string]int64{"gold": 100, "silver": 25},
	}

	synced := formatProjectedAvailableBalances(vtt.ProjectSnapshot(snap, nil))
	if !strings.Contains(synced, "100 gold") || strings.Contains(synced, "pending VTT sync") {
		t.Errorf("synced balance = %q, want 100 gold without pending badge", synced)
	}

	proj := vtt.ProjectSnapshot(snap, []vtt.Mutation{
		{Kind: vtt.MutationAdjustCurrency, CurrencyKey: "gold", CurrencyDelta: -40, Status: vtt.StatusPending},
		{Kind: vtt.MutationAdjustCurrency, CurrencyKey: "gold", CurrencyDelta: 20, Status: vtt.StatusPending},
	})
	out := formatProjectedAvailableBalances(proj)
	// Spendable balance excludes the unconfirmed +20 credit (100 - 40 = 60).
	if !strings.Contains(out, "60 gold") || !strings.Contains(out, "25 silver") {
		t.Errorf("projected shop balance = %q, want 60 gold and 25 silver", out)
	}
	if !strings.Contains(out, "⏳ 2 pending VTT sync") {
		t.Errorf("projected shop balance missing pending badge: %q", out)
	}
	if nilOut := formatProjectedAvailableBalances(nil); !strings.Contains(nilOut, "No synced VTT") {
		t.Errorf("formatProjectedAvailableBalances(nil) = %q", nilOut)
	}
}

// TestShopDiscordLengthAndUTF8Bounds verifies button labels, select option
// descriptions, embed titles, and UTF-8 category custom_ids stay strictly
// within Discord API limits.
func TestShopDiscordLengthAndUTF8Bounds(t *testing.T) {
	longName := strings.Repeat("A", 100)
	if n := utf8.RuneCountInString(discordfmt.Truncate("Craft "+longName, maxShopButtonLabelRunes)); n > maxShopButtonLabelRunes {
		t.Errorf("button label runes = %d, want <= %d", n, maxShopButtonLabelRunes)
	}
	longCosts := strings.Repeat("x", 64) + " + " + strings.Repeat("y", 64)
	if n := utf8.RuneCountInString(discordfmt.Truncate(longCosts, maxShopSelectOptionRunes)); n > maxShopSelectOptionRunes {
		t.Errorf("select option description runes = %d, want <= %d", n, maxShopSelectOptionRunes)
	}
	multiByteCat := strings.Repeat("é", 70)
	slug := truncateRunesUTF8(multiByteCat, maxShopCategoryCustomIDRunes)
	if !utf8.ValidString(slug) {
		t.Errorf("truncateRunesUTF8 produced invalid UTF-8")
	}
	if n := utf8.RuneCountInString(slug); n != maxShopCategoryCustomIDRunes {
		t.Errorf("slug runes = %d, want %d", n, maxShopCategoryCustomIDRunes)
	}
}

// TestFormatCatalogOrderErrorMapsSentinels verifies sentinel errors produce
// clear, non-technical user messages.
func TestFormatCatalogOrderErrorMapsSentinels(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{catalog.ErrNoSyncedSheet, "no synced VTT character sheet"},
		{catalog.ErrOutOfStock, "out of stock"},
		{catalog.ErrPerPlayerLimit, "per-player limit"},
		{fmt.Errorf("%w: Iron Ingot (need 2, have 0)", catalog.ErrMissingIngredients), "Iron Ingot"},
		{vtt.ErrInsufficientFunds, "insufficient available currency"},
		{trackers.ErrInsufficientClock, "insufficient campaign clock"},
	}
	for _, tc := range cases {
		got := formatCatalogOrderError("Torch", tc.err)
		if !strings.Contains(got, tc.want) {
			t.Errorf("formatCatalogOrderError(%v) = %q, want substring %q", tc.err, got, tc.want)
		}
	}
}

// TestBuildShopOrderAndHistoryEmbeds verifies /shop buy, /shop craft, and
// /shop history render amber embeds with <t:UNIX:R> timestamps, status badges,
// remaining balance, and stay within Discord embed limits.
func TestBuildShopOrderAndHistoryEmbeds(t *testing.T) {
	ts := time.Date(2026, 4, 2, 19, 30, 0, 0, time.UTC)
	order := &db.CatalogOrder{
		OrderKind:    catalog.OrderKindPurchase,
		ItemKey:      "healing_potion",
		ItemName:     "Healing Potion",
		Quantity:     1,
		CurrencyKey:  "gp",
		CurrencyCost: 50,
		Status:       "completed",
		CreatedAt:    ts,
	}

	buyEmbed := buildShopOrderEmbed(catalog.OrderKindPurchase, "Kyonin", "Healing Potion", order, true, campaignpack.ApprovalModeAuto, "**Throck's Available Balance:** 150 gp", "", ts)
	if buyEmbed.Color != colorAmber {
		t.Errorf("buy embed color = 0x%x, want 0x%x", buyEmbed.Color, colorAmber)
	}
	assertEmbedWithinDiscordLimits(t, buyEmbed)
	var buyJoined strings.Builder
	for _, f := range buyEmbed.Fields {
		buyJoined.WriteString(f.Name + ":" + f.Value + "\n")
	}
	wantTS := fmt.Sprintf("<t:%d:R>", ts.Unix())
	for _, want := range []string{"✅", wantTS, "150 gp"} {
		if !strings.Contains(buyJoined.String(), want) {
			t.Errorf("buy embed missing %q:\n%s", want, buyJoined.String())
		}
	}

	// History embed with many orders stays inside Discord's 25-field/6000-char limits.
	orders := make([]db.CatalogOrder, 0, 30)
	for i := 0; i < 30; i++ {
		orders = append(orders, db.CatalogOrder{
			OrderKind:    catalog.OrderKindCraft,
			ItemKey:      fmt.Sprintf("item_%02d", i),
			ItemName:     fmt.Sprintf("Crafted Blade %02d", i),
			Quantity:     1,
			CurrencyKey:  "gp",
			CurrencyCost: 25,
			Status:       "pending_approval",
			CreatedAt:    ts,
		})
	}
	histEmbed := buildShopHistoryEmbed("Kyonin", orders)
	if histEmbed.Color != colorAmber {
		t.Errorf("history embed color = 0x%x, want 0x%x", histEmbed.Color, colorAmber)
	}
	assertEmbedWithinDiscordLimits(t, histEmbed)
	if len(histEmbed.Fields) == 0 || !strings.Contains(histEmbed.Fields[0].Value, wantTS) || !strings.Contains(histEmbed.Fields[0].Value, "⏳") {
		t.Errorf("history embed first field missing timestamp or status badge: %+v", histEmbed.Fields[0])
	}
}

type fakeShopSellStore struct {
	calls []db.CatalogSellParams
	err   error
	proj  *vtt.ProjectedSnapshot
}

func (f *fakeShopSellStore) ExecuteCatalogSell(_ context.Context, p db.CatalogSellParams) (*db.CatalogOrder, bool, error) {
	f.calls = append(f.calls, p)
	if f.err != nil {
		return nil, false, f.err
	}
	return &db.CatalogOrder{
		ID:           uuid.New(),
		CampaignID:   p.CampaignID,
		UserID:       p.UserID,
		OrderKind:    catalog.OrderKindSell,
		ItemKey:      p.ItemKey,
		ItemName:     p.ItemName,
		Quantity:     p.Quantity,
		CurrencyKey:  p.CurrencyKey,
		CurrencyCost: p.UnitSellPrice * int64(p.Quantity),
		Status:       "completed",
		CreatedAt:    time.Date(2026, 4, 2, 19, 30, 0, 0, time.UTC),
	}, true, nil
}

func (f *fakeShopSellStore) GetProjectedCharacterSnapshotByUser(_ context.Context, _ uuid.UUID, _ string) (*vtt.ProjectedSnapshot, error) {
	return f.proj, nil
}

// TestExecuteSellCoreHappyPathAndRejections verifies /shop sell executes atomic
// sales with a clean human-readable receipt (no raw item slugs, showing credited
// proceeds and updated projected balance), and rejects unsellable items and
// insufficient inventory cleanly.
func TestExecuteSellCoreHappyPathAndRejections(t *testing.T) {
	zero := 0
	camp := &db.Campaign{ID: uuid.New(), Name: "Kyonin"}
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"catalog": true},
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"healing_potion": {Name: "Healing Potion", Price: 50, CurrencyKey: "gold", VTTItemRef: "item.healing_potion"},
				"cursed_relic":   {Name: "Cursed Relic", Price: 100, SellPrice: &zero, CurrencyKey: "gold", VTTItemRef: "item.cursed_relic"},
			},
		},
	}
	ts := time.Date(2026, 4, 2, 19, 30, 0, 0, time.UTC)

	// Happy path: sell 2 Healing Potions -> +50 gold, projected balance 150 gold.
	snap := &vtt.SheetSnapshot{
		Name:       "Throck",
		Currencies: map[string]int64{"gold": 100},
		Inventory:  []vtt.InventoryItem{{Name: "Healing Potion", Quantity: 3}},
	}
	proj := vtt.ProjectSnapshot(snap, []vtt.Mutation{
		{Kind: vtt.MutationRemoveItem, Status: vtt.StatusPending, Payload: map[string]any{"name": "Healing Potion", "quantity": 2}},
		{Kind: vtt.MutationAdjustCurrency, Status: vtt.StatusPending, CurrencyKey: "gold", CurrencyDelta: 50},
	})
	st := &fakeShopSellStore{proj: proj}
	embed, audit := executeSellCore(context.Background(), st, camp, pack, "u-1", "healing_potion", 2, "idem-1", ts)
	if audit == nil || embed.Color != colorAmber {
		t.Fatalf("happy path failed: audit=%v embed=%+v", audit, embed)
	}
	assertEmbedWithinDiscordLimits(t, embed)
	var joined strings.Builder
	joined.WriteString(embed.Title + "\n")
	for _, f := range embed.Fields {
		joined.WriteString(f.Name + ":" + f.Value + "\n")
	}
	for _, want := range []string{"Healing Potion (x2)", "+50 gold", "150 gold"} {
		if !strings.Contains(joined.String(), want) {
			t.Errorf("sell receipt missing %q:\n%s", want, joined.String())
		}
	}
	if strings.Contains(joined.String(), "healing_potion") {
		t.Errorf("sell receipt must not expose raw slug:\n%s", joined.String())
	}

	// Unsellable item (sell_price: 0) rejected before touching store.
	st2 := &fakeShopSellStore{}
	unsellEmbed, unsellAudit := executeSellCore(context.Background(), st2, camp, pack, "u-1", "cursed_relic", 1, "idem-2", ts)
	if unsellAudit != nil || unsellEmbed.Color != colorCrimson || len(st2.calls) != 0 {
		t.Fatalf("unsellable item should be rejected before store call: audit=%v calls=%d embed=%+v", unsellAudit, len(st2.calls), unsellEmbed)
	}
	if !strings.Contains(unsellEmbed.Description, "cannot be sold") {
		t.Errorf("unsellable error description = %q", unsellEmbed.Description)
	}

	// Insufficient inventory rejected with clear error.
	st3 := &fakeShopSellStore{err: fmt.Errorf("%w: Healing Potion (need 5, have 1)", catalog.ErrInsufficientInventory)}
	shortEmbed, shortAudit := executeSellCore(context.Background(), st3, camp, pack, "u-1", "healing_potion", 5, "idem-3", ts)
	if shortAudit != nil || shortEmbed.Color != colorCrimson {
		t.Fatalf("insufficient inventory should return crimson error embed: %+v", shortEmbed)
	}
	if !strings.Contains(shortEmbed.Description, "need 5, have 1") {
		t.Errorf("insufficient inventory error description = %q", shortEmbed.Description)
	}
}

// TestShopSellAutocompletePrioritizesOwnedItems verifies /shop sell item
// autocomplete lists owned sellable items first, falls back to unowned sellable
// items, excludes unsellable items, omits raw slugs from labels, and emits
// canonical catalog keys in Value.
func TestShopSellAutocompletePrioritizesOwnedItems(t *testing.T) {
	zero := 0
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"rope":           {Name: "Hemp Rope", Price: 10, CurrencyKey: "gold", VTTItemRef: "item.rope"},
				"healing_potion": {Name: "Healing Potion", Price: 50, CurrencyKey: "gold", VTTItemRef: "item.potion"},
				"cursed_relic":   {Name: "Cursed Relic", Price: 100, SellPrice: &zero, CurrencyKey: "gold", VTTItemRef: "item.relic"},
			},
		},
	}
	proj := vtt.ProjectSnapshot(&vtt.SheetSnapshot{
		Name:      "Throck",
		Inventory: []vtt.InventoryItem{{Name: "Hemp Rope", Quantity: 2}},
	}, nil)

	got := shopSellAutocompleteCandidates(pack, proj)
	if len(got) != 2 {
		t.Fatalf("shopSellAutocompleteCandidates len = %d, want 2 (unsellable excluded): %+v", len(got), got)
	}
	// Owned item ("Hemp Rope") comes before unowned ("Healing Potion") despite alphabetical order.
	if got[0].Value != "rope" || !strings.Contains(got[0].Name, "own 2") || strings.Contains(got[0].Name, "(rope)") {
		t.Errorf("first candidate = %+v, want owned Hemp Rope without raw slug", got[0])
	}
	if got[1].Value != "healing_potion" || strings.Contains(got[1].Name, "healing_potion") {
		t.Errorf("second candidate = %+v, want unowned Healing Potion without raw slug", got[1])
	}
}

type fakeShopUseStore struct {
	calls []db.CatalogUseParams
	err   error
	proj  *vtt.ProjectedSnapshot
}

func (f *fakeShopUseStore) ExecuteCatalogUse(_ context.Context, p db.CatalogUseParams) (*db.CatalogOrder, bool, error) {
	f.calls = append(f.calls, p)
	if f.err != nil {
		return nil, false, f.err
	}
	return &db.CatalogOrder{
		ID:         uuid.New(),
		CampaignID: p.CampaignID,
		UserID:     p.UserID,
		OrderKind:  catalog.OrderKindUse,
		ItemKey:    p.ItemKey,
		ItemName:   p.ItemName,
		Quantity:   p.Quantity,
		Status:     "completed",
		CreatedAt:  time.Date(2026, 4, 2, 19, 30, 0, 0, time.UTC),
	}, true, nil
}

func (f *fakeShopUseStore) GetProjectedCharacterSnapshotByUser(_ context.Context, _ uuid.UUID, _ string) (*vtt.ProjectedSnapshot, error) {
	return f.proj, nil
}

// TestExecuteUseCoreHappyPathAndRejections verifies /shop use executes
// consumable usage for both catalog and non-catalog Foundry items, renders a
// slug-free receipt with remaining inventory and pending sync indicator, and
// rejects invalid quantities and insufficient inventory.
func TestExecuteUseCoreHappyPathAndRejections(t *testing.T) {
	camp := &db.Campaign{ID: uuid.New(), Name: "Kyonin"}
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"catalog": true},
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"greater_healing": {Name: "Greater Healing Potion", Price: 100, CurrencyKey: "gold", VTTItemRef: "item.greater_healing"},
			},
		},
	}
	ts := time.Date(2026, 4, 2, 19, 30, 0, 0, time.UTC)

	snap := &vtt.SheetSnapshot{
		Name: "Valeros",
		Inventory: []vtt.InventoryItem{
			{Name: "Greater Healing Potion", Quantity: 3},
			{Name: "Looted Antidote", Quantity: 2},
		},
	}
	proj := vtt.ProjectSnapshot(snap, []vtt.Mutation{
		{Kind: vtt.MutationUseItem, Status: vtt.StatusPending, Payload: map[string]any{"name": "Greater Healing Potion", "quantity": 1}},
	})
	st := &fakeShopUseStore{proj: proj}
	embed, audit := executeUseCore(context.Background(), st, camp, pack, "u-1", "greater_healing", 1, "idem-use-1", ts)
	if audit == nil || embed.Color != colorAmber {
		t.Fatalf("happy path failed: audit=%v embed=%+v", audit, embed)
	}
	assertEmbedWithinDiscordLimits(t, embed)
	var joined strings.Builder
	joined.WriteString(embed.Title + "\n")
	for _, f := range embed.Fields {
		joined.WriteString(f.Name + ":" + f.Value + "\n")
	}
	for _, want := range []string{"Greater Healing Potion (x1)", "2 remaining in inventory", "⏳ 1 pending VTT sync"} {
		if !strings.Contains(joined.String(), want) {
			t.Errorf("use receipt missing %q:\n%s", want, joined.String())
		}
	}
	if strings.Contains(joined.String(), "greater_healing") {
		t.Errorf("use receipt must not expose raw slug:\n%s", joined.String())
	}

	// Non-catalog looted Foundry item also succeeds with its inventory display name.
	embed2, audit2 := executeUseCore(context.Background(), st, camp, pack, "u-1", "Looted Antidote", 1, "idem-use-2", ts)
	if audit2 == nil || embed2.Color != colorAmber || len(st.calls) != 2 || st.calls[1].ItemName != "Looted Antidote" {
		t.Fatalf("non-catalog item use failed: audit=%v calls=%+v embed=%+v", audit2, st.calls, embed2)
	}

	// Insufficient inventory surfaces cleanly.
	stErr := &fakeShopUseStore{proj: proj, err: fmt.Errorf("%w: Greater Healing Potion (need 5, have 2)", catalog.ErrInsufficientInventory)}
	errEmbed, errAudit := executeUseCore(context.Background(), stErr, camp, pack, "u-1", "greater_healing", 5, "idem-use-3", ts)
	if errAudit != nil || errEmbed.Color != colorCrimson || !strings.Contains(errEmbed.Description, "need 5, have 2") {
		t.Fatalf("insufficient inventory embed = %+v", errEmbed)
	}
}

// TestShopUseAutocompleteOwnedItemsOnly verifies /shop use item autocomplete
// lists only currently owned items (with remaining quantity after pending
// remove_item and use_item mutations), omits raw slugs from labels, and emits
// catalog keys when matched or display names for looted items.
func TestShopUseAutocompleteOwnedItemsOnly(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"greater_healing": {Name: "Greater Healing Potion", Price: 100, CurrencyKey: "gold"},
				"unowned_item":    {Name: "Unowned Scroll", Price: 50, CurrencyKey: "gold"},
			},
		},
	}
	snap := &vtt.SheetSnapshot{
		Name: "Valeros",
		Inventory: []vtt.InventoryItem{
			{Name: "Greater Healing Potion", Quantity: 3},
			{Name: "Looted Antidote", Quantity: 1},
			{Name: "Depleted Elixir", Quantity: 1},
		},
	}
	proj := vtt.ProjectSnapshot(snap, []vtt.Mutation{
		{Kind: vtt.MutationUseItem, Status: vtt.StatusPending, Payload: map[string]any{"name": "Greater Healing Potion", "quantity": 1}},
		{Kind: vtt.MutationRemoveItem, Status: vtt.StatusPending, Payload: map[string]any{"name": "Depleted Elixir", "quantity": 1}},
	})

	got := shopUseAutocompleteCandidates(pack, proj)
	if len(got) != 2 {
		t.Fatalf("shopUseAutocompleteCandidates len = %d, want 2: %+v", len(got), got)
	}
	if got[0].Value != "greater_healing" || got[0].Name != "Greater Healing Potion (own 2)" {
		t.Errorf("got[0] = %+v, want Greater Healing Potion (own 2) -> greater_healing", got[0])
	}
	if got[1].Value != "Looted Antidote" || got[1].Name != "Looted Antidote (own 1)" {
		t.Errorf("got[1] = %+v, want Looted Antidote (own 1) -> Looted Antidote", got[1])
	}
}
