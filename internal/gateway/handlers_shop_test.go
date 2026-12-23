package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
