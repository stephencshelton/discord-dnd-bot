package catalog

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// TestPageItemsAndCategoryFilter verifies deterministic sorting, pagination
// boundaries, clamping of out-of-range page indices, and case-insensitive
// category filtering.
func TestPageItemsAndCategoryFilter(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"rope":    {Name: "Hemp Rope", Category: "Gear", Price: 1, CurrencyKey: "gold", VTTItemRef: "item.rope"},
				"torch":   {Name: "Torch", Category: "Gear", Price: 1, CurrencyKey: "copper", VTTItemRef: "item.torch"},
				"ration":  {Name: "Rations", Category: "Gear", Price: 5, CurrencyKey: "silver", VTTItemRef: "item.ration"},
				"lantern": {Name: "Lantern", Category: "Gear", Price: 5, CurrencyKey: "gold", VTTItemRef: "item.lantern"},
				"piton":   {Name: "Piton", Category: "Gear", Price: 5, CurrencyKey: "copper", VTTItemRef: "item.piton"},
				"potion":  {Name: "Healing Draught", Category: "Alchemy", Price: 50, CurrencyKey: "gold", VTTItemRef: "item.potion"},
			},
		},
	}

	p0 := PageItems(pack, "", 0)
	if p0.TotalItems != 6 || p0.TotalPages != 2 || len(p0.Entries) != ItemsPerPage {
		t.Fatalf("page 0 unexpected: total=%d pages=%d len=%d", p0.TotalItems, p0.TotalPages, len(p0.Entries))
	}
	// Alchemy sorts before Gear.
	if p0.Entries[0].Key != "potion" {
		t.Fatalf("first entry = %q, want potion", p0.Entries[0].Key)
	}

	// Clamping high page index returns last page.
	pLast := PageItems(pack, "", 99)
	if pLast.PageIndex != 1 || len(pLast.Entries) != 1 {
		t.Fatalf("clamped last page = idx %d len %d, want 1 / 1", pLast.PageIndex, len(pLast.Entries))
	}

	// Category filter (case-insensitive).
	alch := PageItems(pack, "alchemy", 0)
	if alch.TotalItems != 1 || len(alch.Entries) != 1 || alch.Entries[0].Key != "potion" {
		t.Fatalf("category filter unexpected: %+v", alch)
	}
}

// TestCheckStockLimits verifies global stock limits, per-player purchase
// limits, and 0 (unlimited) semantics.
func TestCheckStockLimits(t *testing.T) {
	if err := CheckStockLimits(0, 0, 100, 50); err != nil {
		t.Fatalf("unlimited limits rejected: %v", err)
	}
	if err := CheckStockLimits(5, 2, 4, 1); err != nil {
		t.Fatalf("within limits rejected: %v", err)
	}
	if err := CheckStockLimits(5, 0, 5, 0); !errors.Is(err, ErrOutOfStock) {
		t.Fatalf("global stock exhausted err = %v, want ErrOutOfStock", err)
	}
	if err := CheckStockLimits(10, 2, 3, 2); !errors.Is(err, ErrPerPlayerLimit) {
		t.Fatalf("per-player limit exhausted err = %v, want ErrPerPlayerLimit", err)
	}
}

// TestValidateRecipeInputs verifies case-insensitive ingredient matching,
// summing across split inventory stacks, duplicate recipe input aggregation,
// pending remove_item subtraction, and clear missing-ingredient errors.
func TestValidateRecipeInputs(t *testing.T) {
	inputs := []campaignpack.RecipeInputSpec{
		{Name: "Iron Ingot", Quantity: 2},
		{Name: "iron ingot", Quantity: 1}, // duplicate entry -> total 3 needed
		{Name: "Leather Strip", Quantity: 2},
	}

	if err := ValidateRecipeInputs(nil, inputs, nil); !errors.Is(err, ErrNoSyncedSheet) {
		t.Fatalf("nil snapshot err = %v, want ErrNoSyncedSheet", err)
	}

	// Split stacks of "iron ingot" (2 + 1 = 3) satisfy combined requirement of 3.
	okSnap := &vtt.SheetSnapshot{
		Name: "Grog",
		Inventory: []vtt.InventoryItem{
			{Name: "iron ingot", Quantity: 2},
			{Name: "Iron Ingot", Quantity: 1},
			{Name: "Leather Strip", Quantity: 2},
		},
	}
	if err := ValidateRecipeInputs(okSnap, inputs, nil); err != nil {
		t.Fatalf("valid split-stack inventory rejected: %v", err)
	}

	// Pending remove_item reservation of 1 Iron Ingot leaves only 2 available -> rejected.
	if err := ValidateRecipeInputs(okSnap, inputs, map[string]int64{"iron ingot": 1}); !errors.Is(err, ErrMissingIngredients) {
		t.Fatalf("pending-removed shortage err = %v, want ErrMissingIngredients", err)
	}

	shortSnap := &vtt.SheetSnapshot{
		Name: "Grog",
		Inventory: []vtt.InventoryItem{
			{Name: "Iron Ingot", Quantity: 1},
		},
	}
	err := ValidateRecipeInputs(shortSnap, inputs, nil)
	if !errors.Is(err, ErrMissingIngredients) {
		t.Fatalf("short inventory err = %v, want ErrMissingIngredients", err)
	}
	if !strings.Contains(err.Error(), "Iron Ingot") || !strings.Contains(err.Error(), "Leather Strip") {
		t.Fatalf("missing ingredients error should name both short items: %v", err)
	}
}

// TestBuildOrderMutationsPassesVTTValidation verifies every mutation emitted
// for a catalog purchase/craft (adjust_currency, remove_item, grant_item)
// satisfies vtt.ValidateMutation including required payload.name fields.
func TestBuildOrderMutationsPassesVTTValidation(t *testing.T) {
	orderID := uuid.New()
	muts, err := BuildOrderMutations(OrderMutationSpec{
		OrderID:         orderID,
		CampaignID:      uuid.New(),
		ExternalActorID: "actor-1",
		UserID:          "user-1",
		OrderKind:       OrderKindCraft,
		ItemKey:         "iron_dagger",
		ItemName:        "Iron Dagger",
		CurrencyKey:     "gold",
		CurrencyCost:    10,
		Inputs: []campaignpack.RecipeInputSpec{
			{Name: "Iron Ingot", Quantity: 2},
		},
		OutputItemRef:  "item.iron_dagger",
		OutputQuantity: 1,
	})
	if err != nil {
		t.Fatalf("BuildOrderMutations unexpected error: %v", err)
	}
	if len(muts) != 3 {
		t.Fatalf("len(muts) = %d, want 3 (currency + remove + grant)", len(muts))
	}
	for i, m := range muts {
		if err := vtt.ValidateMutation(m); err != nil {
			t.Errorf("muts[%d] (%s) failed vtt.ValidateMutation: %v", i, m.Kind, err)
		}
	}
	if got := muts[1].Payload["name"]; got != "Iron Ingot" {
		t.Errorf("remove_item payload.name = %v, want Iron Ingot", got)
	}
	if got := muts[2].Payload["name"]; got != "Iron Dagger" {
		t.Errorf("grant_item payload.name = %v, want Iron Dagger", got)
	}
}

// TestApprovalModeDefaultsToAuto verifies GM-authored catalog entries default
// to auto approval while honoring an explicit dm_review override.
func TestApprovalModeDefaultsToAuto(t *testing.T) {
	if got := ApprovalMode(campaignpack.Default()); got != campaignpack.ApprovalModeAuto {
		t.Fatalf("default catalog approval mode = %q, want auto", got)
	}
	override := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{
			ApprovalKindCatalog: campaignpack.ApprovalModeDMReview,
		},
	}
	if got := ApprovalMode(override); got != campaignpack.ApprovalModeDMReview {
		t.Fatalf("overridden catalog approval mode = %q, want dm_review", got)
	}
}

// TestValidateSellInventoryAntiDoubleSell verifies that selling accounts for
// split stacks, case-insensitive names, and subtracts pending/dispatched
// remove_item reservations so a player can never double-sell before VTT sync.
func TestValidateSellInventoryAntiDoubleSell(t *testing.T) {
	if err := ValidateSellInventory(nil, "Healing Potion", 1, nil); !errors.Is(err, ErrNoSyncedSheet) {
		t.Fatalf("nil snapshot err = %v, want ErrNoSyncedSheet", err)
	}

	snap := &vtt.SheetSnapshot{
		Name: "Grog",
		Inventory: []vtt.InventoryItem{
			{Name: "healing potion", Quantity: 2},
			{Name: "Healing Potion", Quantity: 1},
		},
	}
	// Total synced = 3; selling 3 with no pending removals succeeds.
	if err := ValidateSellInventory(snap, "Healing Potion", 3, nil); err != nil {
		t.Fatalf("selling 3 of 3 rejected: %v", err)
	}
	// With 2 already pending remove_item, only 1 remains -> selling 2 MUST fail.
	pending := map[string]int64{"healing potion": 2}
	if err := ValidateSellInventory(snap, "Healing Potion", 2, pending); !errors.Is(err, ErrInsufficientInventory) {
		t.Fatalf("anti-double-sell err = %v, want ErrInsufficientInventory", err)
	}
	// Selling the remaining 1 succeeds.
	if err := ValidateSellInventory(snap, "Healing Potion", 1, pending); err != nil {
		t.Fatalf("selling remaining 1 rejected: %v", err)
	}
}

// TestBuildSellMutationsPassesVTTValidation verifies BuildSellMutations emits
// both a remove_item mutation (with name, item_ref, quantity) and a positive
// adjust_currency mutation with deterministic idempotency keys, and rejects
// unsellable/non-positive specs.
func TestBuildSellMutationsPassesVTTValidation(t *testing.T) {
	orderID := uuid.New()
	muts, err := BuildSellMutations(SellMutationSpec{
		OrderID:         orderID,
		CampaignID:      uuid.New(),
		ExternalActorID: "actor-1",
		UserID:          "user-1",
		ItemKey:         "healing_potion",
		ItemName:        "Healing Potion",
		ItemRef:         "item.healing_potion",
		Quantity:        2,
		CurrencyKey:     "gold",
		TotalProceeds:   50,
		CorrelationID:   "corr-1",
	})
	if err != nil {
		t.Fatalf("BuildSellMutations unexpected error: %v", err)
	}
	if len(muts) != 2 {
		t.Fatalf("len(muts) = %d, want 2 (remove_item + adjust_currency)", len(muts))
	}
	if muts[0].Kind != vtt.MutationRemoveItem || muts[0].Payload["name"] != "Healing Potion" || muts[0].Payload["item_ref"] != "item.healing_potion" || muts[0].Payload["quantity"] != 2 {
		t.Errorf("remove_item mutation mismatch: %+v", muts[0])
	}
	if muts[1].Kind != vtt.MutationAdjustCurrency || muts[1].CurrencyKey != "gold" || muts[1].CurrencyDelta != 50 {
		t.Errorf("adjust_currency mutation mismatch: %+v", muts[1])
	}
	if muts[0].IdempotencyKey == muts[1].IdempotencyKey {
		t.Errorf("sell mutation idempotency keys collided: %q", muts[0].IdempotencyKey)
	}
	for i, m := range muts {
		if err := vtt.ValidateMutation(m); err != nil {
			t.Errorf("muts[%d] failed vtt.ValidateMutation: %v", i, err)
		}
	}

	// Non-positive proceeds rejected as ErrUnsellableItem.
	if _, err := BuildSellMutations(SellMutationSpec{
		OrderID:         orderID,
		ExternalActorID: "actor-1",
		ItemName:        "Cursed Relic",
		Quantity:        1,
		CurrencyKey:     "gold",
		TotalProceeds:   0,
	}); !errors.Is(err, ErrUnsellableItem) {
		t.Fatalf("zero proceeds err = %v, want ErrUnsellableItem", err)
	}
}

// TestValidateUseInventoryAndBuildUseMutations verifies anti-double-use
// inventory validation, catalog + non-catalog item resolution, and validated
// use_item mutation emission.
func TestValidateUseInventoryAndBuildUseMutations(t *testing.T) {
	snap := &vtt.SheetSnapshot{
		Name: "Valeros",
		Inventory: []vtt.InventoryItem{
			{Name: "Greater Healing Potion", Quantity: 2},
			{Name: "Looted Antidote", Quantity: 1},
		},
	}
	pack := &campaignpack.Pack{
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"greater_healing": {Name: "Greater Healing Potion", VTTItemRef: "Compendium.pf2e.equipment-srd.Item.healing"},
			},
		},
	}

	// Catalog key resolves to display name + vtt_item_ref.
	key, name, ref := ResolveOwnedItem(pack, snap, "greater_healing")
	if key != "greater_healing" || name != "Greater Healing Potion" || ref != "Compendium.pf2e.equipment-srd.Item.healing" {
		t.Errorf("ResolveOwnedItem(catalog key) = (%q, %q, %q)", key, name, ref)
	}
	// Non-catalog looted Foundry item resolves by inventory name.
	key2, name2, ref2 := ResolveOwnedItem(pack, snap, "looted antidote")
	if key2 != "Looted Antidote" || name2 != "Looted Antidote" || ref2 != "" {
		t.Errorf("ResolveOwnedItem(looted) = (%q, %q, %q)", key2, name2, ref2)
	}

	// Pending removal of 1 leaves only 1 available -> using 2 fails, using 1 succeeds.
	pending := map[string]int64{"greater healing potion": 1}
	if err := ValidateUseInventory(snap, "Greater Healing Potion", 2, pending); !errors.Is(err, ErrInsufficientInventory) {
		t.Fatalf("anti-double-use err = %v, want ErrInsufficientInventory", err)
	}
	if err := ValidateUseInventory(snap, "Greater Healing Potion", 1, pending); err != nil {
		t.Fatalf("using remaining 1 failed: %v", err)
	}

	orderID := uuid.New()
	muts, err := BuildUseMutations(UseMutationSpec{
		OrderID:         orderID,
		CampaignID:      uuid.New(),
		ExternalActorID: "actor-1",
		UserID:          "user-1",
		ItemKey:         "greater_healing",
		ItemName:        "Greater Healing Potion",
		ItemRef:         ref,
		Quantity:        1,
		CorrelationID:   "corr-use-1",
	})
	if err != nil {
		t.Fatalf("BuildUseMutations unexpected error: %v", err)
	}
	if len(muts) != 1 || muts[0].Kind != vtt.MutationUseItem {
		t.Fatalf("BuildUseMutations = %+v, want 1 use_item mutation", muts)
	}
	if muts[0].Payload["name"] != "Greater Healing Potion" || muts[0].Payload["item_ref"] != ref || muts[0].Payload["quantity"] != 1 {
		t.Errorf("use_item payload mismatch: %+v", muts[0].Payload)
	}
	if muts[0].IdempotencyKey != "order:"+orderID.String()+":use" {
		t.Errorf("idempotency key = %q", muts[0].IdempotencyKey)
	}
	if err := vtt.ValidateMutation(muts[0]); err != nil {
		t.Errorf("vtt.ValidateMutation failed: %v", err)
	}
	if _, err := BuildUseMutations(UseMutationSpec{OrderID: orderID, ExternalActorID: "a1", ItemName: "Potion", Quantity: 0}); !errors.Is(err, ErrInsufficientInventory) {
		t.Errorf("quantity 0 err = %v, want ErrInsufficientInventory", err)
	}
}
