package vtt

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestProjectSnapshotAppliesPendingMutationsWithoutMutatingInput verifies that
// ProjectSnapshot overlays pending/dispatched currency, item, meter, and status
// mutations, ignores terminal mutations, separates display vs spendable
// currencies, and never mutates the source SheetSnapshot.
func TestProjectSnapshotAppliesPendingMutationsWithoutMutatingInput(t *testing.T) {
	if ProjectSnapshot(nil, nil) != nil {
		t.Fatal("ProjectSnapshot(nil, nil) != nil")
	}

	snap := &SheetSnapshot{
		ExternalActorID: "actor-1",
		Name:            "Valeros",
		ActorType:       "character",
		Currencies:      map[string]int64{"gp": 100, "sp": 20},
		Inventory: []InventoryItem{
			{ID: "i1", Name: "Torch", Quantity: 3},
			{ID: "i2", Name: "Healing Potion", Quantity: 1},
		},
		Meters:   map[string]int64{"hp": 30, "hp_max": 35},
		Statuses: []string{"fatigued"},
	}

	pending := []Mutation{
		{Kind: MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: -25, Status: StatusPending},
		{Kind: MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: 10, Status: StatusDispatched},
		{Kind: MutationGrantItem, Payload: map[string]any{"name": "Torch", "quantity": 2}, Status: StatusPending},
		{Kind: MutationGrantItem, Payload: map[string]any{"name": "Rope", "quantity": 1, "item_ref": "Compendium.pf2e.equipment-srd.Item.rope"}, Status: StatusPending},
		{Kind: MutationRemoveItem, Payload: map[string]any{"name": "Healing Potion", "quantity": 1}, Status: StatusDispatched},
		{Kind: MutationAdjustMeter, Payload: map[string]any{"meter": "hp", "delta": -5}, Status: StatusPending},
		{Kind: MutationApplyStatus, Payload: map[string]any{"status": "blessed"}, Status: StatusPending},
		{Kind: MutationApplyStatus, Payload: map[string]any{"status": "fatigued", "remove": true}, Status: StatusPending},
		// Terminal mutations must be ignored defensively.
		{Kind: MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: -50, Status: StatusApplied},
		{Kind: MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: -50, Status: StatusFailed},
	}

	proj := ProjectSnapshot(snap, pending)
	if proj == nil {
		t.Fatal("ProjectSnapshot returned nil")
	}
	if proj.PendingSyncCount != 8 {
		t.Errorf("PendingSyncCount = %d, want 8", proj.PendingSyncCount)
	}
	// Display currencies include both debits (-25) and credits (+10) -> 85 gp.
	if proj.Currencies["gp"] != 85 || proj.Currencies["sp"] != 20 {
		t.Errorf("proj.Currencies = %+v, want gp=85 sp=20", proj.Currencies)
	}
	// Spendable AvailableCurrencies include only debits (-25) -> 75 gp.
	if proj.AvailableCurrencies["gp"] != 75 || proj.AvailableCurrencies["sp"] != 20 {
		t.Errorf("proj.AvailableCurrencies = %+v, want gp=75 sp=20", proj.AvailableCurrencies)
	}
	if proj.Meters["hp"] != 25 || proj.Meters["hp_max"] != 35 {
		t.Errorf("proj.Meters = %+v, want hp=25 hp_max=35", proj.Meters)
	}
	if len(proj.Statuses) != 1 || proj.Statuses[0] != "blessed" {
		t.Errorf("proj.Statuses = %+v, want [blessed]", proj.Statuses)
	}
	if len(proj.PendingItemAdditions) != 2 {
		t.Errorf("PendingItemAdditions = %+v, want 2 entries", proj.PendingItemAdditions)
	}
	if len(proj.PendingItemRemovals) != 1 || proj.PendingItemRemovals[0].Delta != -1 {
		t.Errorf("PendingItemRemovals = %+v, want 1 removal with delta -1", proj.PendingItemRemovals)
	}
	// Inventory should have Torch x5, Rope x1, and Healing Potion removed.
	invByName := make(map[string]int64, len(proj.Inventory))
	for _, it := range proj.Inventory {
		invByName[it.Name] = it.Quantity
	}
	if invByName["Torch"] != 5 || invByName["Rope"] != 1 || invByName["Healing Potion"] != 0 {
		t.Errorf("proj.Inventory = %+v, want Torch=5 Rope=1 and Healing Potion removed", proj.Inventory)
	}

	// Verify source snapshot was never mutated.
	if snap.Currencies["gp"] != 100 || snap.Meters["hp"] != 30 || len(snap.Inventory) != 2 || snap.Inventory[0].Quantity != 3 {
		t.Errorf("source snapshot was mutated: %+v", snap)
	}

	// Verify EffectiveSnapshot copies projected state cleanly.
	eff := proj.EffectiveSnapshot()
	if eff.Currencies["gp"] != 85 || eff.Meters["hp"] != 25 || eff.ActorType != "character" {
		t.Errorf("EffectiveSnapshot = %+v", eff)
	}
}

// TestProjectSnapshotAppliesPendingUseItem verifies that pending/dispatched
// use_item mutations subtract from projected inventory and append to
// PendingItemRemovals with a negative delta, matching remove_item.
func TestProjectSnapshotAppliesPendingUseItem(t *testing.T) {
	snap := &SheetSnapshot{
		ExternalActorID: "actor-1",
		Name:            "Valeros",
		Inventory: []InventoryItem{
			{ID: "i1", Name: "Greater Healing Potion", Quantity: 3},
			{ID: "i2", Name: "Elixir of Life", Quantity: 1},
		},
	}
	pending := []Mutation{
		{Kind: MutationUseItem, Payload: map[string]any{"name": "Greater Healing Potion", "item_ref": "item.greater_healing", "quantity": 2}, Status: StatusPending},
		{Kind: MutationUseItem, Payload: map[string]any{"name": "Elixir of Life", "quantity": 1}, Status: StatusDispatched},
	}
	proj := ProjectSnapshot(snap, pending)
	if proj.PendingSyncCount != 2 {
		t.Fatalf("PendingSyncCount = %d, want 2", proj.PendingSyncCount)
	}
	if len(proj.PendingItemRemovals) != 2 {
		t.Fatalf("PendingItemRemovals len = %d, want 2: %+v", len(proj.PendingItemRemovals), proj.PendingItemRemovals)
	}
	if proj.PendingItemRemovals[0].Name != "Greater Healing Potion" || proj.PendingItemRemovals[0].Delta != -2 || proj.PendingItemRemovals[0].ItemRef != "item.greater_healing" {
		t.Errorf("PendingItemRemovals[0] = %+v", proj.PendingItemRemovals[0])
	}
	if len(proj.Inventory) != 1 || proj.Inventory[0].Name != "Greater Healing Potion" || proj.Inventory[0].Quantity != 1 {
		t.Errorf("projected Inventory = %+v, want only Greater Healing Potion x1", proj.Inventory)
	}
}

// TestFormatPendingSyncIndicator verifies zero pending syncs produce an empty
// string and positive counts render the exact user-facing badge.
func TestFormatPendingSyncIndicator(t *testing.T) {
	if got := FormatPendingSyncIndicator(0); got != "" {
		t.Errorf("FormatPendingSyncIndicator(0) = %q, want empty", got)
	}
	if got := FormatPendingSyncIndicator(-1); got != "" {
		t.Errorf("FormatPendingSyncIndicator(-1) = %q, want empty", got)
	}
	if got := FormatPendingSyncIndicator(3); got != "⏳ 3 pending VTT sync" {
		t.Errorf("FormatPendingSyncIndicator(3) = %q, want %q", got, "⏳ 3 pending VTT sync")
	}
}

// TestSyncSnapshotsPreservesActorTypeAndExistingDiscordLink verifies that the
// HTTP /api/vtt/v1/snapshots endpoint accepts actor_type and that a subsequent
// sync with an empty discord_user_id never wipes an existing link.
func TestSyncSnapshotsPreservesActorTypeAndExistingDiscordLink(t *testing.T) {
	st := newMemStore()
	campID := uuid.New()
	rawTok, hash, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if _, err := st.CreateBridgeToken(context.Background(), campID, "foundry", hash); err != nil {
		t.Fatalf("CreateBridgeToken: %v", err)
	}

	h := NewHandler(st, nil)

	// 1. Initial sync with actor_type and discord_user_id.
	body1, _ := json.Marshal(map[string]any{
		"snapshots": []map[string]any{
			{
				"external_actor_id": "actor-pf2e-1",
				"discord_user_id":   "user-42",
				"name":              "Kyra",
				"actor_type":        "character",
				"currencies":        map[string]int64{"gp": 50},
			},
		},
	})
	req1 := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/snapshots", bytes.NewReader(body1))
	req1.Header.Set("Authorization", "Bearer "+rawTok)
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first sync status = %d, body = %s", rec1.Code, rec1.Body.String())
	}

	// 2. Subsequent sync omits discord_user_id; existing link & actor_type must survive.
	body2, _ := json.Marshal(map[string]any{
		"snapshots": []map[string]any{
			{
				"external_actor_id": "actor-pf2e-1",
				"name":              "Kyra",
				"actor_type":        "character",
				"currencies":        map[string]int64{"gp": 75},
			},
		},
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/vtt/v1/snapshots", bytes.NewReader(body2))
	req2.Header.Set("Authorization", "Bearer "+rawTok)
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second sync status = %d, body = %s", rec2.Code, rec2.Body.String())
	}

	saved, err := st.GetCharacterSnapshotByActor(context.Background(), campID, "actor-pf2e-1")
	if err != nil {
		t.Fatalf("GetCharacterSnapshotByActor: %v", err)
	}
	if saved.DiscordUserID != "user-42" {
		t.Errorf("DiscordUserID = %q, want preserved %q", saved.DiscordUserID, "user-42")
	}
	if saved.ActorType != "character" {
		t.Errorf("ActorType = %q, want %q", saved.ActorType, "character")
	}
	if saved.Currencies["gp"] != 75 {
		t.Errorf("Currencies[gp] = %d, want 75", saved.Currencies["gp"])
	}
}

// TestActorLinkPrimaryResolutionAndDemotion verifies deterministic resolution
// via vtt_actor_links (primary wins over non-primary) and atomic demotion of
// prior primary links for the same user.
func TestActorLinkPrimaryResolutionAndDemotion(t *testing.T) {
	ctx := context.Background()
	st := newMemStore()
	campID := uuid.New()

	_, _ = st.UpsertCharacterSnapshot(ctx, SheetSnapshot{
		CampaignID: campID, ExternalActorID: "actor-char", Name: "Ezren", ActorType: "character",
	})
	_, _ = st.UpsertCharacterSnapshot(ctx, SheetSnapshot{
		CampaignID: campID, ExternalActorID: "actor-fam", Name: "Owl", ActorType: "familiar",
	})

	if _, err := st.UpsertVTTActorLink(ctx, ActorLink{
		CampaignID: campID, ExternalActorID: "actor-char", DiscordUserID: "user-1", IsPrimary: true,
	}); err != nil {
		t.Fatalf("UpsertVTTActorLink char: %v", err)
	}
	time.Sleep(time.Millisecond)
	if _, err := st.UpsertVTTActorLink(ctx, ActorLink{
		CampaignID: campID, ExternalActorID: "actor-fam", DiscordUserID: "user-1", IsPrimary: false,
	}); err != nil {
		t.Fatalf("UpsertVTTActorLink fam: %v", err)
	}

	resolved, err := st.GetCharacterSnapshotByUser(ctx, campID, "user-1")
	if err != nil {
		t.Fatalf("GetCharacterSnapshotByUser: %v", err)
	}
	if resolved.ExternalActorID != "actor-char" {
		t.Errorf("resolved actor = %q, want primary actor-char", resolved.ExternalActorID)
	}

	// Promoting actor-fam to primary must demote actor-char.
	if _, err := st.UpsertVTTActorLink(ctx, ActorLink{
		CampaignID: campID, ExternalActorID: "actor-fam", DiscordUserID: "user-1", IsPrimary: true,
	}); err != nil {
		t.Fatalf("promote actor-fam: %v", err)
	}
	resolved, err = st.GetCharacterSnapshotByUser(ctx, campID, "user-1")
	if err != nil {
		t.Fatalf("GetCharacterSnapshotByUser after promote: %v", err)
	}
	if resolved.ExternalActorID != "actor-fam" {
		t.Errorf("resolved actor after promote = %q, want actor-fam", resolved.ExternalActorID)
	}
	links, err := st.ListVTTActorLinks(ctx, campID)
	if err != nil {
		t.Fatalf("ListVTTActorLinks: %v", err)
	}
	primaries := 0
	for _, l := range links {
		if l.IsPrimary {
			primaries++
		}
	}
	if primaries != 1 {
		t.Errorf("primary link count = %d, want 1", primaries)
	}
}

// TestProjectSnapshotFallsBackToItemRefWhenNameOmitted verifies that
// grant_item and remove_item mutations carrying item_ref without a name
// (e.g. from async event rewards) are still reflected in projected inventory
// and pending item change lists.
func TestProjectSnapshotFallsBackToItemRefWhenNameOmitted(t *testing.T) {
	snap := &SheetSnapshot{
		ExternalActorID: "actor-1",
		Name:            "Seoni",
		Inventory: []InventoryItem{
			{Name: "Compendium.pf2e.equipment-srd.Item.scroll", Quantity: 2},
		},
	}
	proj := ProjectSnapshot(snap, []Mutation{
		{
			Kind:    MutationGrantItem,
			Payload: map[string]any{"item_ref": "Compendium.pf2e.equipment-srd.Item.wand", "quantity": 1},
			Status:  StatusPending,
		},
		{
			Kind:    MutationRemoveItem,
			Payload: map[string]any{"item_ref": "Compendium.pf2e.equipment-srd.Item.scroll", "quantity": 1},
			Status:  StatusDispatched,
		},
	})
	if proj.PendingSyncCount != 2 {
		t.Fatalf("PendingSyncCount = %d, want 2", proj.PendingSyncCount)
	}
	if len(proj.PendingItemAdditions) != 1 || proj.PendingItemAdditions[0].Name != "Compendium.pf2e.equipment-srd.Item.wand" {
		t.Errorf("PendingItemAdditions = %+v, want item_ref fallback name", proj.PendingItemAdditions)
	}
	if len(proj.PendingItemRemovals) != 1 || proj.PendingItemRemovals[0].Name != "Compendium.pf2e.equipment-srd.Item.scroll" {
		t.Errorf("PendingItemRemovals = %+v, want item_ref fallback name", proj.PendingItemRemovals)
	}
	invByName := make(map[string]int64, len(proj.Inventory))
	for _, it := range proj.Inventory {
		invByName[it.Name] = it.Quantity
	}
	if invByName["Compendium.pf2e.equipment-srd.Item.wand"] != 1 || invByName["Compendium.pf2e.equipment-srd.Item.scroll"] != 1 {
		t.Errorf("proj.Inventory = %+v, want wand=1 and scroll=1", proj.Inventory)
	}
}

// TestExplicitActorLinkExcludesLegacyFallback verifies that once an actor is
// explicitly linked to a Discord user in vtt_actor_links, the previously linked
// legacy discord_user_id on vtt_character_snapshots can no longer resolve it.
func TestExplicitActorLinkExcludesLegacyFallback(t *testing.T) {
	ctx := context.Background()
	st := newMemStore()
	campID := uuid.New()

	_, err := st.UpsertCharacterSnapshot(ctx, SheetSnapshot{
		CampaignID:      campID,
		ExternalActorID: "actor-1",
		DiscordUserID:   "legacy-user",
		Name:            "Amiri",
	})
	if err != nil {
		t.Fatalf("UpsertCharacterSnapshot: %v", err)
	}

	// Reassign actor-1 to new-user via explicit vtt_actor_links.
	if _, err := st.UpsertVTTActorLink(ctx, ActorLink{
		CampaignID:      campID,
		ExternalActorID: "actor-1",
		DiscordUserID:   "new-user",
		IsPrimary:       true,
	}); err != nil {
		t.Fatalf("UpsertVTTActorLink: %v", err)
	}

	// new-user resolves actor-1.
	gotNew, err := st.GetCharacterSnapshotByUser(ctx, campID, "new-user")
	if err != nil || gotNew.ExternalActorID != "actor-1" {
		t.Fatalf("GetCharacterSnapshotByUser(new-user) = (%v, %v), want actor-1", gotNew, err)
	}

	// legacy-user must NOT resolve actor-1 via legacy fallback.
	if gotLegacy, err := st.GetCharacterSnapshotByUser(ctx, campID, "legacy-user"); err != ErrNotFound {
		t.Fatalf("GetCharacterSnapshotByUser(legacy-user) = (%v, %v), want ErrNotFound", gotLegacy, err)
	}
}
