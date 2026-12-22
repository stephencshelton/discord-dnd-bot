package gateway

import (
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
)

// TestParseDropCustomID guards the custom-ID contract ("drop:<action>:<uuid>")
// shared between DM delivery, /drops list fallback buttons, and router dispatch.
func TestParseDropCustomID(t *testing.T) {
	id := uuid.MustParse("22222222-3333-4444-5555-666666666666")
	for _, action := range []string{"open", "accept", "decline"} {
		cid := formatDropCustomID(action, id)
		gotAction, gotID, ok := parseDropCustomID(cid)
		if !ok || gotAction != action || gotID != id {
			t.Fatalf("parseDropCustomID(%q) = (%q, %s, %v), want (%q, %s, true)", cid, gotAction, gotID, ok, action, id)
		}
	}

	invalid := []string{
		"",
		"shop:buy:item",
		"drop:unknown:" + id.String(),
		"drop:open:not-a-uuid",
		"drop:open:" + id.String() + ":extra",
	}
	for _, raw := range invalid {
		if _, _, ok := parseDropCustomID(raw); ok {
			t.Errorf("parseDropCustomID(%q) unexpectedly succeeded", raw)
		}
	}
}

// TestBuildDropsListViewRespectsDiscordCapsAndDMFallback verifies that
// /drops list renders delivery_failed drops cleanly with claim buttons, caps
// action rows at Discord's 5-row maximum, and stays within embed/button limits.
func TestBuildDropsListViewRespectsDiscordCapsAndDMFallback(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Personas: map[string]campaignpack.Persona{
			"courier": {Name: "Guild Courier", Instructions: "Brief delivery notes.", Color: 0x10b981},
		},
	}

	// Empty state returns no components.
	emptyEmbed, emptyComps := buildDropsListView(nil, pack)
	if len(emptyComps) != 0 || emptyEmbed.Description == "" {
		t.Fatalf("unexpected empty view: embed=%+v comps=%d", emptyEmbed, len(emptyComps))
	}

	// 7 pending drops -> at most 5 action rows, with long titles truncated <= 80 runes.
	longTitle := strings.Repeat("Sealed Package Title ", 8)
	pending := make([]db.SealedDrop, 7)
	for i := range pending {
		kind := drops.KindContainer
		status := drops.StatusDelivered
		if i%2 == 1 {
			kind = drops.KindOffer
			status = drops.StatusDeliveryFailed
		}
		pending[i] = db.SealedDrop{
			ID:            uuid.New(),
			Kind:          kind,
			Title:         longTitle,
			PersonaKey:    "courier",
			SealedSummary: "A sealed parcel awaits.",
			Status:        status,
		}
	}

	embed, comps := buildDropsListView(pending, pack)
	if len(comps) > maxDropActionRows {
		t.Fatalf("got %d action rows, Discord allows max %d", len(comps), maxDropActionRows)
	}
	if !strings.Contains(embed.Description, "DM closed") {
		t.Errorf("expected DM-closed fallback hint in description, got:\n%s", embed.Description)
	}
	if n := len([]rune(embed.Title)); n > maxDropEmbedTitleRunes {
		t.Errorf("embed title = %d runes, want <= %d", n, maxDropEmbedTitleRunes)
	}
	if n := len([]rune(embed.Description)); n > maxDropEmbedDescRunes {
		t.Errorf("embed description = %d runes, want <= %d", n, maxDropEmbedDescRunes)
	}

	for rowIdx, row := range comps {
		ar, ok := row.(discord.ActionRowComponent)
		if !ok {
			t.Fatalf("row %d is not ActionRowComponent", rowIdx)
		}
		for _, comp := range ar.Components {
			btn, ok := comp.(discord.ButtonComponent)
			if !ok {
				continue
			}
			if n := len([]rune(btn.Label)); n > maxDropButtonLabelRunes {
				t.Errorf("row %d button label = %d runes, want <= %d", rowIdx, n, maxDropButtonLabelRunes)
			}
			if _, _, ok := parseDropCustomID(btn.CustomID); !ok {
				t.Errorf("row %d button has invalid custom ID %q", rowIdx, btn.CustomID)
			}
		}
	}
}

// TestBuildDropRevealEmbedHandlesOpenedAndDeclined ensures reveal embeds
// truncate safely inside Discord's 256/4096 caps and suppress mechanical
// effects when an offer is declined.
func TestBuildDropRevealEmbedHandlesOpenedAndDeclined(t *testing.T) {
	opened := &db.SealedDrop{
		ID:     uuid.New(),
		Kind:   drops.KindContainer,
		Title:  strings.Repeat("T", 300),
		Status: drops.StatusOpened,
		RevealPayload: drops.RevealPayload{
			RevealText:    strings.Repeat("R", 5000),
			GrantItemName: "Compass",
			GrantItemQty:  1,
			CurrencyKey:   "credits",
			CurrencyDelta: 25,
		},
	}
	e := buildDropRevealEmbed(opened, nil)
	if n := len([]rune(e.Title)); n > maxDropEmbedTitleRunes {
		t.Errorf("opened title = %d runes, want <= %d", n, maxDropEmbedTitleRunes)
	}
	if n := len([]rune(e.Description)); n > maxDropEmbedDescRunes {
		t.Errorf("opened description = %d runes, want <= %d", n, maxDropEmbedDescRunes)
	}

	declined := &db.SealedDrop{
		ID:     uuid.New(),
		Kind:   drops.KindOffer,
		Title:  "Private Bargain",
		Status: drops.StatusDeclined,
		RevealPayload: drops.RevealPayload{
			RevealText:    "Secret reward that must not be shown on decline",
			GrantItemName: "Forbidden Relic",
		},
	}
	de := buildDropRevealEmbed(declined, nil)
	if strings.Contains(de.Description, "Secret reward") || strings.Contains(de.Description, "Forbidden Relic") {
		t.Errorf("declined offer must not reveal hidden payload or effects, got:\n%s", de.Description)
	}
}

// TestDropsCommandsAreRegisteredAndDMCapable verifies /drops is DM-capable and
// /drop is guild-only in allCommandSpecs.
func TestDropsCommandsAreRegisteredAndDMCapable(t *testing.T) {
	dmSet := dmCapableCommands()
	if _, ok := dmSet["drops"]; !ok {
		t.Error("/drops must be registered as DM-capable")
	}
	if _, ok := dmSet["drop"]; ok {
		t.Error("/drop must be guild-only (dm: false)")
	}
}
