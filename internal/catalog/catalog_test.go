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
