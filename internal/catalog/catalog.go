// Package catalog provides RPG-system-agnostic storefront pagination, stock
// and per-player limit checks, crafting recipe ingredient validation, and
// approval-mode resolution for between-session shopping and crafting (#48).
//
// Zero hardcoded items or setting flavor live here; every item and recipe is
// declared in the campaign's campaignpack.Pack.
package catalog

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// Display and policy constants (fixed by Discord UI ergonomics, not deployment knobs).
const (
	// ItemsPerPage bounds how many catalog items or recipes render in one
	// Discord embed and select-menu page so descriptions stay well below
	// Discord's 4096-char embed limit.
	ItemsPerPage = 5

	// ApprovalKindCatalog is the campaignpack.ApprovalPolicies key controlling
	// whether catalog purchases/crafts apply immediately (auto, default for
	// GM-authored catalog entries) or queue for /review-session (dm_review).
	ApprovalKindCatalog = "catalog"
)

// Sentinel errors returned by catalog validation and transactional order checks.
var (
	ErrOutOfStock            = errors.New("catalog: item is out of stock")
	ErrPerPlayerLimit        = errors.New("catalog: per-player purchase limit reached")
	ErrMissingIngredients    = errors.New("catalog: missing required crafting ingredients")
	ErrNoSyncedSheet         = errors.New("catalog: no synced VTT character sheet found")
	ErrUnsellableItem        = errors.New("catalog: item cannot be sold")
	ErrInsufficientInventory = errors.New("catalog: insufficient item quantity in inventory")
)

// OrderKind distinguishes direct storefront purchases, crafting exchanges,
// item sales back to the shop, and consumable item usage.
type OrderKind string

const (
	OrderKindPurchase OrderKind = "purchase"
	OrderKindCraft    OrderKind = "craft"
	OrderKindSell     OrderKind = "sell"
	OrderKindUse      OrderKind = "use"
)

// CatalogEntry is one sorted item or recipe entry returned by pagination helpers.
type CatalogEntry struct {
	Key            string
	Name           string
	Category       string
	Description    string
	CurrencyKey    string
	CurrencyCost   int64
	ClockKey       string
	ClockCost      int64
	StockLimit     int
	PerPlayerLimit int
	OutputItemRef  string
	OutputQuantity int
	Inputs         []campaignpack.RecipeInputSpec
}

// Page holds one bounded slice of catalog entries plus pagination metadata.
type Page struct {
	Entries    []CatalogEntry
	PageIndex  int
	TotalPages int
	TotalItems int
}

// ApprovalMode returns the effective approval policy for catalog orders,
// defaulting to ApprovalModeAuto because catalog entries are GM-authored.
func ApprovalMode(pack *campaignpack.Pack) campaignpack.ApprovalMode {
	return pack.ApprovalModeFor(ApprovalKindCatalog, campaignpack.ApprovalModeAuto)
}

// PageItems returns a deterministic, sorted, category-filtered page of
// storefront items from pack.
func PageItems(pack *campaignpack.Pack, category string, pageIndex int) Page {
	if pack == nil || pack.Catalog == nil || len(pack.Catalog.Items) == 0 {
		return Page{TotalPages: 1}
	}
	wantCat := strings.TrimSpace(strings.ToLower(category))
	entries := make([]CatalogEntry, 0, len(pack.Catalog.Items))
	for k, it := range pack.Catalog.Items {
		if wantCat != "" && strings.ToLower(strings.TrimSpace(it.Category)) != wantCat {
			continue
		}
		entries = append(entries, CatalogEntry{
			Key:            k,
			Name:           it.Name,
			Category:       it.Category,
			Description:    it.Description,
			CurrencyKey:    it.CurrencyKey,
			CurrencyCost:   it.Price,
			ClockKey:       it.ClockKey,
			ClockCost:      it.ClockCost,
			StockLimit:     it.StockLimit,
			PerPlayerLimit: it.PerPlayerLimit,
			OutputItemRef:  it.VTTItemRef,
			OutputQuantity: it.EffectiveQuantity(),
		})
	}
	return paginateEntries(entries, pageIndex)
}

// PageRecipes returns a deterministic, sorted, category-filtered page of
// crafting recipes from pack.
func PageRecipes(pack *campaignpack.Pack, category string, pageIndex int) Page {
	if pack == nil || pack.Catalog == nil || len(pack.Catalog.Recipes) == 0 {
		return Page{TotalPages: 1}
	}
	wantCat := strings.TrimSpace(strings.ToLower(category))
	entries := make([]CatalogEntry, 0, len(pack.Catalog.Recipes))
	for k, r := range pack.Catalog.Recipes {
		if wantCat != "" && strings.ToLower(strings.TrimSpace(r.Category)) != wantCat {
			continue
		}
		entries = append(entries, CatalogEntry{
			Key:            k,
			Name:           r.Name,
			Category:       r.Category,
			Description:    r.Description,
			CurrencyKey:    r.CurrencyKey,
			CurrencyCost:   r.CurrencyCost,
			ClockKey:       r.ClockKey,
			ClockCost:      r.ClockCost,
			StockLimit:     r.StockLimit,
			PerPlayerLimit: r.PerPlayerLimit,
			OutputItemRef:  r.OutputItemRef,
			OutputQuantity: r.EffectiveOutputQuantity(),
			Inputs:         r.Inputs,
		})
	}
	return paginateEntries(entries, pageIndex)
}

func paginateEntries(entries []CatalogEntry, pageIndex int) Page {
	slices.SortFunc(entries, func(a, b CatalogEntry) int {
		if c := strings.Compare(strings.ToLower(a.Category), strings.ToLower(b.Category)); c != 0 {
			return c
		}
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	total := len(entries)
	if total == 0 {
		return Page{TotalPages: 1}
	}
	totalPages := (total + ItemsPerPage - 1) / ItemsPerPage
	if pageIndex < 0 {
		pageIndex = 0
	}
	if pageIndex >= totalPages {
		pageIndex = totalPages - 1
	}
	start := pageIndex * ItemsPerPage
	end := start + ItemsPerPage
	if end > total {
		end = total
	}
	return Page{
		Entries:    entries[start:end],
		PageIndex:  pageIndex,
		TotalPages: totalPages,
		TotalItems: total,
	}
}

// CheckStockLimits verifies both global stock and per-player limits for an
// order of quantity 1. A limit of 0 means unlimited.
func CheckStockLimits(stockLimit, perPlayerLimit, globalUsed, playerUsed int) error {
	if stockLimit > 0 && globalUsed+1 > stockLimit {
		return fmt.Errorf("%w (%d/%d claimed)", ErrOutOfStock, globalUsed, stockLimit)
	}
	if perPlayerLimit > 0 && playerUsed+1 > perPlayerLimit {
		return fmt.Errorf("%w (%d/%d claimed by you)", ErrPerPlayerLimit, playerUsed, perPlayerLimit)
	}
	return nil
}

// ValidateRecipeInputs checks that snap.Inventory (minus any already-reserved
// pendingRemoved quantities from in-flight remove_item outbox mutations)
// contains at least the required quantity of every recipe input. Item names are
// matched case-insensitively and duplicate input entries are summed.
func ValidateRecipeInputs(snap *vtt.SheetSnapshot, inputs []campaignpack.RecipeInputSpec, pendingRemoved map[string]int64) error {
	if len(inputs) == 0 {
		return nil
	}
	if snap == nil {
		return ErrNoSyncedSheet
	}
	have := make(map[string]int64, len(snap.Inventory))
	for _, it := range snap.Inventory {
		key := strings.ToLower(strings.TrimSpace(it.Name))
		if key != "" && it.Quantity > 0 {
			have[key] += it.Quantity
		}
	}
	for k, rem := range pendingRemoved {
		key := strings.ToLower(strings.TrimSpace(k))
		if key != "" && rem > 0 {
			have[key] -= rem
			if have[key] < 0 {
				have[key] = 0
			}
		}
	}

	need := make(map[string]int64, len(inputs))
	displayName := make(map[string]string, len(inputs))
	order := make([]string, 0, len(inputs))
	for _, req := range inputs {
		key := strings.ToLower(strings.TrimSpace(req.Name))
		if _, seen := need[key]; !seen {
			order = append(order, key)
			displayName[key] = req.Name
		}
		need[key] += req.Quantity
	}

	var missing []string
	for _, key := range order {
		if have[key] < need[key] {
			missing = append(missing, fmt.Sprintf("%s (need %d, have %d)", displayName[key], need[key], have[key]))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrMissingIngredients, strings.Join(missing, ", "))
	}
	return nil
}

// AvailableItemQuantity computes how many units of itemName are available to
// sell or consume from snap.Inventory after subtracting any pending/dispatched
// remove_item outbox reservations (clamped to >= 0). Item names are matched
// case-insensitively and split stacks are summed.
func AvailableItemQuantity(snap *vtt.SheetSnapshot, itemName string, pendingRemoved map[string]int64) int64 {
	if snap == nil {
		return 0
	}
	want := strings.ToLower(strings.TrimSpace(itemName))
	if want == "" {
		return 0
	}
	var owned int64
	for _, it := range snap.Inventory {
		if strings.ToLower(strings.TrimSpace(it.Name)) == want && it.Quantity > 0 {
			owned += it.Quantity
		}
	}
	for k, rem := range pendingRemoved {
		if strings.ToLower(strings.TrimSpace(k)) == want && rem > 0 {
			owned -= rem
		}
	}
	if owned < 0 {
		return 0
	}
	return owned
}

// ValidateSellInventory verifies that snap.Inventory (minus pending/dispatched
// remove_item and use_item reservations) contains at least quantity units of
// itemName so a player can never double-sell or sell-after-use before the VTT
// re-syncs.
func ValidateSellInventory(snap *vtt.SheetSnapshot, itemName string, quantity int, pendingRemoved map[string]int64) error {
	return validateInventoryQuantity(snap, itemName, quantity, pendingRemoved)
}

// ValidateUseInventory verifies that snap.Inventory (minus pending/dispatched
// remove_item and use_item reservations) contains at least quantity units of
// itemName so a player can never double-use or use-after-sell before the VTT
// re-syncs.
func ValidateUseInventory(snap *vtt.SheetSnapshot, itemName string, quantity int, pendingRemoved map[string]int64) error {
	return validateInventoryQuantity(snap, itemName, quantity, pendingRemoved)
}

func validateInventoryQuantity(snap *vtt.SheetSnapshot, itemName string, quantity int, pendingRemoved map[string]int64) error {
	if snap == nil {
		return ErrNoSyncedSheet
	}
	if quantity < 1 {
		return fmt.Errorf("%w: quantity must be >= 1", ErrInsufficientInventory)
	}
	avail := AvailableItemQuantity(snap, itemName, pendingRemoved)
	if avail < int64(quantity) {
		return fmt.Errorf("%w: %s (need %d, have %d)", ErrInsufficientInventory, itemName, quantity, avail)
	}
	return nil
}

// ResolveOwnedItem resolves a user-supplied item key or name against the
// campaign catalog (preserving canonical display name and vtt_item_ref when
// configured) and falls back to the player's synced VTT inventory so looted
// non-catalog consumables can still be used seamlessly.
func ResolveOwnedItem(pack *campaignpack.Pack, snap *vtt.SheetSnapshot, input string) (itemKey, itemName, itemRef string) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return "", "", ""
	}
	if pack != nil && pack.Catalog != nil && len(pack.Catalog.Items) > 0 {
		if spec, ok := pack.Catalog.Items[raw]; ok {
			name := strings.TrimSpace(spec.Name)
			if name == "" {
				name = raw
			}
			return raw, name, strings.TrimSpace(spec.VTTItemRef)
		}
		keys := make([]string, 0, len(pack.Catalog.Items))
		for k := range pack.Catalog.Items {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			spec := pack.Catalog.Items[k]
			if strings.EqualFold(strings.TrimSpace(spec.Name), raw) {
				return k, strings.TrimSpace(spec.Name), strings.TrimSpace(spec.VTTItemRef)
			}
		}
	}
	if snap != nil {
		for _, it := range snap.Inventory {
			name := strings.TrimSpace(it.Name)
			if name != "" && strings.EqualFold(name, raw) {
				ref := ""
				if it.Metadata != nil {
					if r, ok := it.Metadata["item_ref"].(string); ok {
						ref = strings.TrimSpace(r)
					}
				}
				return name, name, ref
			}
		}
	}
	return raw, raw, ""
}

// UseMutationSpec carries the validated fields needed to build a VTT outbox
// use_item mutation for an auto-approved consumable usage.
type UseMutationSpec struct {
	OrderID         uuid.UUID
	CampaignID      uuid.UUID
	ExternalActorID string
	UserID          string
	ItemKey         string
	ItemName        string
	ItemRef         string
	Quantity        int
	CorrelationID   string
}

// BuildUseMutations constructs and validates (via vtt.ValidateMutation) the
// idempotent VTT use_item outbox mutation for consuming an owned item.
func BuildUseMutations(spec UseMutationSpec) ([]vtt.Mutation, error) {
	if spec.Quantity < 1 {
		return nil, fmt.Errorf("%w: use quantity must be >= 1", ErrInsufficientInventory)
	}
	name := strings.TrimSpace(spec.ItemName)
	ref := strings.TrimSpace(spec.ItemRef)
	if name == "" && ref == "" {
		return nil, fmt.Errorf("%w: item name or item_ref is required", vtt.ErrInvalidInput)
	}
	label := strings.TrimSpace(spec.ItemKey)
	if label == "" {
		label = name
	}
	payload := map[string]any{
		"quantity": spec.Quantity,
		"reason":   fmt.Sprintf("catalog use %s", label),
	}
	if name != "" {
		payload["name"] = name
	}
	if ref != "" {
		payload["item_ref"] = ref
	}
	m := vtt.Mutation{
		CampaignID:      spec.CampaignID,
		ExternalActorID: spec.ExternalActorID,
		DiscordUserID:   spec.UserID,
		Kind:            vtt.MutationUseItem,
		Payload:         payload,
		IdempotencyKey:  fmt.Sprintf("order:%s:use", spec.OrderID),
		CorrelationID:   spec.CorrelationID,
	}
	if err := vtt.ValidateMutation(m); err != nil {
		return nil, fmt.Errorf("validate catalog use mutation (%s): %w", m.Kind, err)
	}
	return []vtt.Mutation{m}, nil
}

// SellMutationSpec carries the validated fields needed to build VTT outbox
// mutations for an auto-approved catalog item sale.
type SellMutationSpec struct {
	OrderID         uuid.UUID
	CampaignID      uuid.UUID
	ExternalActorID string
	UserID          string
	ItemKey         string
	ItemName        string
	ItemRef         string
	Quantity        int
	CurrencyKey     string
	TotalProceeds   int64
	CorrelationID   string
}

// BuildSellMutations constructs and validates (via vtt.ValidateMutation) both
// idempotent VTT outbox mutations for an item sale: a remove_item mutation and
// a positive adjust_currency mutation.
func BuildSellMutations(spec SellMutationSpec) ([]vtt.Mutation, error) {
	if spec.Quantity < 1 {
		return nil, fmt.Errorf("%w: sell quantity must be >= 1", ErrInsufficientInventory)
	}
	if spec.TotalProceeds <= 0 || strings.TrimSpace(spec.CurrencyKey) == "" {
		return nil, ErrUnsellableItem
	}
	reason := fmt.Sprintf("catalog sell %s", spec.ItemKey)
	removePayload := map[string]any{
		"name":     spec.ItemName,
		"quantity": spec.Quantity,
		"reason":   reason,
	}
	if ref := strings.TrimSpace(spec.ItemRef); ref != "" {
		removePayload["item_ref"] = ref
	}
	muts := []vtt.Mutation{
		{
			CampaignID:      spec.CampaignID,
			ExternalActorID: spec.ExternalActorID,
			DiscordUserID:   spec.UserID,
			Kind:            vtt.MutationRemoveItem,
			Payload:         removePayload,
			IdempotencyKey:  fmt.Sprintf("order:%s:remove", spec.OrderID),
			CorrelationID:   spec.CorrelationID,
		},
		{
			CampaignID:      spec.CampaignID,
			ExternalActorID: spec.ExternalActorID,
			DiscordUserID:   spec.UserID,
			Kind:            vtt.MutationAdjustCurrency,
			CurrencyKey:     spec.CurrencyKey,
			CurrencyDelta:   spec.TotalProceeds,
			Payload: map[string]any{
				"currency": spec.CurrencyKey,
				"delta":    spec.TotalProceeds,
				"reason":   reason,
			},
			IdempotencyKey: fmt.Sprintf("order:%s:currency", spec.OrderID),
			CorrelationID:  spec.CorrelationID,
		},
	}
	for i, m := range muts {
		if err := vtt.ValidateMutation(m); err != nil {
			return nil, fmt.Errorf("validate catalog sell mutation[%d] (%s): %w", i, m.Kind, err)
		}
	}
	return muts, nil
}

// OrderMutationSpec carries the validated fields needed to build VTT outbox
// mutations for an auto-approved catalog purchase or craft.
type OrderMutationSpec struct {
	OrderID         uuid.UUID
	CampaignID      uuid.UUID
	ExternalActorID string
	UserID          string
	OrderKind       OrderKind
	ItemKey         string
	ItemName        string
	CurrencyKey     string
	CurrencyCost    int64
	Inputs          []campaignpack.RecipeInputSpec
	OutputItemRef   string
	OutputQuantity  int
	CorrelationID   string
}

// BuildOrderMutations constructs and validates (via vtt.ValidateMutation) all
// idempotent VTT outbox mutations for an auto-approved catalog order. Every
// grant_item and remove_item mutation includes the required payload.name field.
func BuildOrderMutations(spec OrderMutationSpec) ([]vtt.Mutation, error) {
	if spec.OutputQuantity < 1 {
		spec.OutputQuantity = 1
	}
	muts := make([]vtt.Mutation, 0, 2+len(spec.Inputs))
	if spec.CurrencyCost > 0 {
		muts = append(muts, vtt.Mutation{
			CampaignID:      spec.CampaignID,
			ExternalActorID: spec.ExternalActorID,
			DiscordUserID:   spec.UserID,
			Kind:            vtt.MutationAdjustCurrency,
			CurrencyKey:     spec.CurrencyKey,
			CurrencyDelta:   -spec.CurrencyCost,
			Payload: map[string]any{
				"currency": spec.CurrencyKey,
				"delta":    -spec.CurrencyCost,
				"reason":   fmt.Sprintf("catalog %s %s", spec.OrderKind, spec.ItemKey),
			},
			IdempotencyKey: fmt.Sprintf("order:%s:currency", spec.OrderID),
			CorrelationID:  spec.CorrelationID,
		})
	}
	for idx, in := range spec.Inputs {
		muts = append(muts, vtt.Mutation{
			CampaignID:      spec.CampaignID,
			ExternalActorID: spec.ExternalActorID,
			DiscordUserID:   spec.UserID,
			Kind:            vtt.MutationRemoveItem,
			Payload: map[string]any{
				"name":     in.Name,
				"quantity": in.Quantity,
				"reason":   fmt.Sprintf("catalog craft %s", spec.ItemKey),
			},
			IdempotencyKey: fmt.Sprintf("order:%s:remove:%d", spec.OrderID, idx),
			CorrelationID:  spec.CorrelationID,
		})
	}
	muts = append(muts, vtt.Mutation{
		CampaignID:      spec.CampaignID,
		ExternalActorID: spec.ExternalActorID,
		DiscordUserID:   spec.UserID,
		Kind:            vtt.MutationGrantItem,
		Payload: map[string]any{
			"name":     spec.ItemName,
			"item_ref": spec.OutputItemRef,
			"quantity": spec.OutputQuantity,
			"reason":   fmt.Sprintf("catalog %s %s", spec.OrderKind, spec.ItemKey),
		},
		IdempotencyKey: fmt.Sprintf("order:%s:grant", spec.OrderID),
		CorrelationID:  spec.CorrelationID,
	})
	for i, m := range muts {
		if err := vtt.ValidateMutation(m); err != nil {
			return nil, fmt.Errorf("validate catalog mutation[%d] (%s): %w", i, m.Kind, err)
		}
	}
	return muts, nil
}
