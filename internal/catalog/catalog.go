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
	ErrOutOfStock         = errors.New("catalog: item is out of stock")
	ErrPerPlayerLimit     = errors.New("catalog: per-player purchase limit reached")
	ErrMissingIngredients = errors.New("catalog: missing required crafting ingredients")
	ErrNoSyncedSheet      = errors.New("catalog: no synced VTT character sheet found")
)

// OrderKind distinguishes direct storefront purchases from crafting exchanges.
type OrderKind string

const (
	OrderKindPurchase OrderKind = "purchase"
	OrderKindCraft    OrderKind = "craft"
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

// ValidateRecipeInputs checks that snap.Inventory contains at least the
// required quantity of every recipe input (matching item names case-insensitively
// and summing quantities across split inventory stacks).
func ValidateRecipeInputs(snap *vtt.SheetSnapshot, inputs []campaignpack.RecipeInputSpec) error {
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
	var missing []string
	for _, req := range inputs {
		key := strings.ToLower(strings.TrimSpace(req.Name))
		if have[key] < req.Quantity {
			missing = append(missing, fmt.Sprintf("%s (need %d, have %d)", req.Name, req.Quantity, have[key]))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrMissingIngredients, strings.Join(missing, ", "))
	}
	return nil
}
