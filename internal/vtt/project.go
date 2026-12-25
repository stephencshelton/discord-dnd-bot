package vtt

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// PendingItemChange describes an unacknowledged grant_item, remove_item, or
// use_item mutation waiting in the outbox for an actor.
type PendingItemChange struct {
	Name    string `json:"name"`
	Delta   int64  `json:"delta"` // positive for grant_item, negative for remove_item/use_item
	ItemRef string `json:"item_ref,omitempty"`
}

// ProjectedSnapshot is the bot's immediate read-your-writes view of a synced
// character sheet snapshot overlaid with unacknowledged (pending/dispatched)
// outbox mutations.
type ProjectedSnapshot struct {
	// Snapshot is the underlying synced sheet snapshot (never mutated by
	// ProjectSnapshot).
	Snapshot *SheetSnapshot `json:"snapshot,omitempty"`

	// Currencies holds the projected display balances after applying all
	// unacknowledged adjust_currency deltas (both debits and credits).
	Currencies map[string]int64 `json:"currencies,omitempty"`

	// AvailableCurrencies holds the spendable balances after applying only
	// negative unacknowledged adjust_currency deltas, matching AvailableCurrency
	// and the atomic EnqueueCurrencySpend / ExecuteCatalogOrder guard.
	AvailableCurrencies map[string]int64 `json:"available_currencies,omitempty"`

	// Inventory holds the projected inventory after applying pending grant_item
	// and remove_item mutations.
	Inventory []InventoryItem `json:"inventory,omitempty"`

	// Meters holds the projected meters after applying pending adjust_meter
	// deltas.
	Meters map[string]int64 `json:"meters,omitempty"`

	// Statuses holds the projected active status list after applying pending
	// apply_status additions and removals.
	Statuses []string `json:"statuses,omitempty"`

	// PendingItemAdditions lists unacknowledged grant_item mutations.
	PendingItemAdditions []PendingItemChange `json:"pending_item_additions,omitempty"`

	// PendingItemRemovals lists unacknowledged remove_item and use_item
	// mutations (with negative Delta).
	PendingItemRemovals []PendingItemChange `json:"pending_item_removals,omitempty"`

	// PendingSyncCount is the number of unacknowledged (pending or dispatched)
	// outbox mutations reflected in this projection.
	PendingSyncCount int `json:"pending_sync_count"`
}

// EffectiveSnapshot returns a copy of the underlying SheetSnapshot with its
// Currencies, Inventory, Meters, and Statuses replaced by the projected values.
// Returns nil when ProjectedSnapshot or its underlying Snapshot is nil.
func (p *ProjectedSnapshot) EffectiveSnapshot() *SheetSnapshot {
	if p == nil || p.Snapshot == nil {
		return nil
	}
	out := *p.Snapshot
	if p.Snapshot.Stats != nil {
		out.Stats = maps.Clone(p.Snapshot.Stats)
	}
	if p.Currencies != nil {
		out.Currencies = maps.Clone(p.Currencies)
	}
	if p.Inventory != nil {
		out.Inventory = make([]InventoryItem, len(p.Inventory))
		for i, item := range p.Inventory {
			cp := item
			if item.Metadata != nil {
				cp.Metadata = maps.Clone(item.Metadata)
			}
			out.Inventory[i] = cp
		}
	}
	if p.Meters != nil {
		out.Meters = maps.Clone(p.Meters)
	}
	if p.Statuses != nil {
		out.Statuses = slices.Clone(p.Statuses)
	}
	return &out
}

// FormatPendingSyncIndicator returns a compact indicator badge ("⏳ N pending VTT sync")
// when pendingCount > 0, or "" when everything is synced.
func FormatPendingSyncIndicator(pendingCount int) string {
	if pendingCount <= 0 {
		return ""
	}
	return fmt.Sprintf("⏳ %d pending VTT sync", pendingCount)
}

// ProjectSnapshot computes a pure, non-mutating projected view of snap by
// overlaying unacknowledged (pending or dispatched) outbox mutations. Terminal
// mutations (applied/failed) are ignored defensively. Returns nil when snap is nil.
func ProjectSnapshot(snap *SheetSnapshot, pendingMutations []Mutation) *ProjectedSnapshot {
	if snap == nil {
		return nil
	}

	currencies := make(map[string]int64, len(snap.Currencies))
	available := make(map[string]int64, len(snap.Currencies))
	for k, v := range snap.Currencies {
		currencies[k] = v
		available[k] = v
	}

	meters := make(map[string]int64, len(snap.Meters))
	for k, v := range snap.Meters {
		meters[k] = v
	}

	inventory := make([]InventoryItem, len(snap.Inventory))
	for i, item := range snap.Inventory {
		cp := item
		if item.Metadata != nil {
			cp.Metadata = maps.Clone(item.Metadata)
		}
		inventory[i] = cp
	}

	statuses := slices.Clone(snap.Statuses)
	pendingDebits := make(map[string]int64)

	var (
		additions    []PendingItemChange
		removals     []PendingItemChange
		pendingCount int
	)

	for _, m := range pendingMutations {
		if m.Status != StatusPending && m.Status != StatusDispatched {
			continue
		}
		pendingCount++

		switch m.Kind {
		case MutationAdjustCurrency:
			key := strings.TrimSpace(m.CurrencyKey)
			if key == "" || m.CurrencyDelta == 0 {
				continue
			}
			currencies[key] += m.CurrencyDelta
			if m.CurrencyDelta < 0 {
				pendingDebits[key] += m.CurrencyDelta
			}

		case MutationGrantItem:
			ref := payloadString(m.Payload, "item_ref")
			name := payloadString(m.Payload, "name")
			if name == "" {
				name = ref
			}
			if name == "" {
				continue
			}
			qty := payloadPositiveInt64(m.Payload, "quantity", 1)
			additions = append(additions, PendingItemChange{
				Name:    name,
				Delta:   qty,
				ItemRef: ref,
			})
			inventory = applyProjectedItemGrant(inventory, name, qty)

		case MutationRemoveItem, MutationUseItem:
			ref := payloadString(m.Payload, "item_ref")
			name := payloadString(m.Payload, "name")
			if name == "" {
				name = ref
			}
			if name == "" {
				continue
			}
			qty := payloadPositiveInt64(m.Payload, "quantity", 1)
			removals = append(removals, PendingItemChange{
				Name:    name,
				Delta:   -qty,
				ItemRef: ref,
			})
			inventory = applyProjectedItemRemoval(inventory, name, qty)

		case MutationAdjustMeter:
			meterKey := payloadString(m.Payload, "meter")
			if meterKey == "" {
				continue
			}
			if delta, ok := payloadInt64(m.Payload, "delta"); ok {
				meters[meterKey] += delta
			}

		case MutationApplyStatus:
			status := payloadString(m.Payload, "status")
			if status == "" {
				continue
			}
			remove := payloadBool(m.Payload, "remove") || payloadIsFalse(m.Payload, "active")
			statuses = applyProjectedStatus(statuses, status, remove)
		}
	}

	for key, debitSum := range pendingDebits {
		available[key] = AvailableCurrency(snap.Currencies[key], debitSum)
	}

	return &ProjectedSnapshot{
		Snapshot:             snap,
		Currencies:           currencies,
		AvailableCurrencies:  available,
		Inventory:            inventory,
		Meters:               meters,
		Statuses:             statuses,
		PendingItemAdditions: additions,
		PendingItemRemovals:  removals,
		PendingSyncCount:     pendingCount,
	}
}

func applyProjectedItemGrant(inv []InventoryItem, name string, qty int64) []InventoryItem {
	for i := range inv {
		if strings.EqualFold(strings.TrimSpace(inv[i].Name), name) {
			inv[i].Quantity += qty
			return inv
		}
	}
	return append(inv, InventoryItem{
		Name:     name,
		Quantity: qty,
	})
}

func applyProjectedItemRemoval(inv []InventoryItem, name string, qty int64) []InventoryItem {
	for i := range inv {
		if strings.EqualFold(strings.TrimSpace(inv[i].Name), name) {
			remaining := inv[i].Quantity - qty
			if remaining <= 0 {
				return append(inv[:i], inv[i+1:]...)
			}
			inv[i].Quantity = remaining
			return inv
		}
	}
	return inv
}

func applyProjectedStatus(statuses []string, status string, remove bool) []string {
	if remove {
		out := make([]string, 0, len(statuses))
		for _, s := range statuses {
			if !strings.EqualFold(strings.TrimSpace(s), status) {
				out = append(out, s)
			}
		}
		return out
	}
	for _, s := range statuses {
		if strings.EqualFold(strings.TrimSpace(s), status) {
			return statuses
		}
	}
	return append(statuses, status)
}

func payloadString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, ok := m[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func payloadInt64(m map[string]any, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

func payloadPositiveInt64(m map[string]any, key string, defaultVal int64) int64 {
	if n, ok := payloadInt64(m, key); ok && n > 0 {
		return n
	}
	return defaultVal
}

func payloadBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, ok := m[key].(bool)
	return ok && b
}

func payloadIsFalse(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, ok := m[key].(bool)
	return ok && !b
}
