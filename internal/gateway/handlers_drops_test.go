package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
// /drops list renders delivery_failed drops cleanly, builds a String Select
// Menu capped at Discord's 25-option and 100-rune limits with a View History
// button row, and stays within embed limits.
func TestBuildDropsListViewRespectsDiscordCapsAndDMFallback(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Personas: map[string]campaignpack.Persona{
			"courier": {Name: "Guild Courier", Instructions: "Brief delivery notes.", Color: 0x10b981},
		},
	}

	// Empty state returns the single View History button row (no empty select menu).
	emptyEmbed, emptyComps := buildDropsListView(nil, pack)
	if emptyEmbed.Description == "" {
		t.Fatalf("unexpected empty embed description: %+v", emptyEmbed)
	}
	if len(emptyComps) != 1 {
		t.Fatalf("empty drops list should return 1 action row (View History), got %d", len(emptyComps))
	}
	emptyRow, ok := emptyComps[0].(discord.ActionRowComponent)
	if !ok || len(emptyRow.Components) != 1 {
		t.Fatalf("expected single history button in empty state row, got %+v", emptyComps[0])
	}
	if btn, ok := emptyRow.Components[0].(discord.ButtonComponent); !ok || btn.CustomID != dropHistoryCustomID {
		t.Fatalf("expected drop:history button in empty state, got %+v", emptyRow.Components[0])
	}

	// 30 pending drops -> capped at 25 select options, all labels/descriptions <= 100 runes.
	longTitle := strings.Repeat("Sealed Package Title ", 8)
	longSummary := strings.Repeat("A mysterious sealed parcel awaits your hand. ", 6)
	pending := make([]db.SealedDrop, 30)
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
			Title:         fmt.Sprintf("%s #%d", longTitle, i+1),
			PersonaKey:    "courier",
			SealedSummary: longSummary,
			Status:        status,
		}
	}

	embed, comps := buildDropsListView(pending, pack)
	if len(comps) != 2 {
		t.Fatalf("got %d action rows, want 2 (select menu + View History)", len(comps))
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

	// Row 1: String Select Menu (drop:select) with <= 25 options.
	selectRow, ok := comps[0].(discord.ActionRowComponent)
	if !ok || len(selectRow.Components) != 1 {
		t.Fatalf("row 0 should contain a single select menu, got %+v", comps[0])
	}
	menu, ok := selectRow.Components[0].(discord.StringSelectMenuComponent)
	if !ok {
		t.Fatalf("row 0 component is %T, want StringSelectMenuComponent", selectRow.Components[0])
	}
	if menu.CustomID != dropSelectCustomID {
		t.Errorf("select custom ID = %q, want %q", menu.CustomID, dropSelectCustomID)
	}
	if len(menu.Options) != maxDiscordSelectOptions {
		t.Fatalf("select options = %d, want %d (capped at Discord max)", len(menu.Options), maxDiscordSelectOptions)
	}
	for i, opt := range menu.Options {
		if n := utf8.RuneCountInString(opt.Label); n == 0 || n > maxDiscordSelectOptionRunes {
			t.Errorf("option %d label = %d runes, want 1..%d", i, n, maxDiscordSelectOptionRunes)
		}
		if n := utf8.RuneCountInString(opt.Description); n > maxDiscordSelectOptionRunes {
			t.Errorf("option %d description = %d runes, want <= %d", i, n, maxDiscordSelectOptionRunes)
		}
		if _, err := uuid.Parse(opt.Value); err != nil {
			t.Errorf("option %d value %q is not a valid UUID: %v", i, opt.Value, err)
		}
	}

	// Row 2: View History button (drop:history).
	histRow, ok := comps[1].(discord.ActionRowComponent)
	if !ok || len(histRow.Components) != 1 {
		t.Fatalf("row 1 should contain a single history button, got %+v", comps[1])
	}
	histBtn, ok := histRow.Components[0].(discord.ButtonComponent)
	if !ok || histBtn.CustomID != dropHistoryCustomID {
		t.Fatalf("row 1 button = %+v, want custom ID %q", histRow.Components[0], dropHistoryCustomID)
	}
}

// TestDropDraftStoreTTLAndOneShotConsume guards the bounded-memory TTL and
// one-shot consumption invariants for /drop send modal drafts.
func TestDropDraftStoreTTLAndOneShotConsume(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	store := newDropDraftStore(10 * time.Minute)
	store.now = func() time.Time { return now }

	token1 := store.put(dropDraft{
		guildID:      "g1",
		authorUserID: "u1",
		recipientID:  "r1",
		kind:         drops.KindOffer,
	})
	if len(formatDropSendModalID(token1)) > maxDiscordCustomIDBytes {
		t.Fatalf("modal custom ID exceeds %d bytes: %q", maxDiscordCustomIDBytes, formatDropSendModalID(token1))
	}

	// Mismatched guild or user must fail WITHOUT burning the author's draft.
	if _, ok := store.consumeFor(token1, "g2", "u1"); ok {
		t.Fatal("consumeFor with wrong guild must fail")
	}
	if _, ok := store.consumeFor(token1, "g1", "u2"); ok {
		t.Fatal("consumeFor with wrong user must fail")
	}

	// First consume by the real author succeeds; second consume of the same token must fail (one-shot).
	got, ok := store.consumeFor(token1, "g1", "u1")
	if !ok || got.recipientID != "r1" || got.kind != drops.KindOffer {
		t.Fatalf("first consumeFor = (%+v, %v), want recipient r1", got, ok)
	}
	if _, ok := store.consumeFor(token1, "g1", "u1"); ok {
		t.Fatal("second consumeFor of same token must fail (one-shot)")
	}

	// Expired drafts must fail consumeFor and be pruned from memory.
	token2 := store.put(dropDraft{guildID: "g1", authorUserID: "u1", recipientID: "r2", kind: drops.KindMessage})
	now = now.Add(11 * time.Minute)
	if _, ok := store.consumeFor(token2, "g1", "u1"); ok {
		t.Fatal("expired draft must not be consumable")
	}
	if len(store.drafts) != 0 {
		t.Errorf("expired drafts must be purged, map still has %d entries", len(store.drafts))
	}
}

// TestBuildDropSendModalAndCustomID verifies modal custom-ID parsing, byte-cap
// enforcement, and the 3-field composer layout (title, summary, reveal).
func TestBuildDropSendModalAndCustomID(t *testing.T) {
	token := uuid.New().String()
	modal := buildDropSendModal(token, drops.KindOffer)
	if len(modal.CustomID) > maxDiscordCustomIDBytes {
		t.Fatalf("modal custom ID len = %d, want <= %d", len(modal.CustomID), maxDiscordCustomIDBytes)
	}
	parsed, ok := parseDropSendModalID(modal.CustomID)
	if !ok || parsed != token {
		t.Fatalf("parseDropSendModalID(%q) = (%q, %v), want (%q, true)", modal.CustomID, parsed, ok, token)
	}
	if len(modal.Components) != 3 {
		t.Fatalf("drop send modal has %d components, want 3 (title, summary, reveal)", len(modal.Components))
	}

	for _, bad := range []string{
		"",
		"drop:sendmodal:",
		"drop:sendmodal:a:b",
		"drop:open:" + token,
		"drop:sendmodal:" + strings.Repeat("x", maxDiscordCustomIDBytes),
	} {
		if _, ok := parseDropSendModalID(bad); ok {
			t.Errorf("parseDropSendModalID(%q) = true, want false", bad)
		}
	}
}

// TestBuildDropPreviewViewHasClaimAndBackButtons verifies that selecting a drop
// renders its claim actions alongside a Back to List button ("drop:back").
func TestBuildDropPreviewViewHasClaimAndBackButtons(t *testing.T) {
	offer := &db.SealedDrop{
		ID:            uuid.New(),
		Kind:          drops.KindOffer,
		Title:         "Bargain",
		SealedSummary: "A sealed offer.",
	}
	_, offerComps := buildDropPreviewView(offer, nil)
	if len(offerComps) != 1 {
		t.Fatalf("offer preview rows = %d, want 1", len(offerComps))
	}
	ar := offerComps[0].(discord.ActionRowComponent)
	if len(ar.Components) != 3 {
		t.Fatalf("offer preview buttons = %d, want 3 (Accept, Decline, Back)", len(ar.Components))
	}
	if btn := ar.Components[2].(discord.ButtonComponent); btn.CustomID != dropBackCustomID {
		t.Errorf("third offer button custom ID = %q, want %q", btn.CustomID, dropBackCustomID)
	}

	container := &db.SealedDrop{
		ID:            uuid.New(),
		Kind:          drops.KindContainer,
		Title:         "Parcel",
		SealedSummary: "A sealed parcel.",
	}
	_, contComps := buildDropPreviewView(container, nil)
	contRow := contComps[0].(discord.ActionRowComponent)
	if len(contRow.Components) != 2 {
		t.Fatalf("container preview buttons = %d, want 2 (Open, Back)", len(contRow.Components))
	}
	if btn := contRow.Components[1].(discord.ButtonComponent); btn.CustomID != dropBackCustomID {
		t.Errorf("second container button custom ID = %q, want %q", btn.CustomID, dropBackCustomID)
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

// TestDropsCommandsAreRegisteredAndDMCapable verifies /drops is DM-capable,
// includes the history subcommand with bounded limit option, and /drop is
// guild-only in allCommandSpecs.
func TestDropsCommandsAreRegisteredAndDMCapable(t *testing.T) {
	dmSet := dmCapableCommands()
	if _, ok := dmSet["drops"]; !ok {
		t.Error("/drops must be registered as DM-capable")
	}
	if _, ok := dmSet["drop"]; ok {
		t.Error("/drop must be guild-only (dm: false)")
	}

	var foundHistory bool
	for _, spec := range allCommandSpecs() {
		if spec.def.Name != "drops" {
			continue
		}
		for _, opt := range spec.def.Options {
			sub, ok := opt.(discord.ApplicationCommandOptionSubCommand)
			if !ok || sub.Name != "history" {
				continue
			}
			foundHistory = true
			if strings.TrimSpace(sub.Description) == "" {
				t.Error("/drops history must have a non-empty description for /help")
			}
			var foundLimit bool
			for _, subOpt := range sub.Options {
				intOpt, ok := subOpt.(discord.ApplicationCommandOptionInt)
				if !ok || intOpt.Name != "limit" {
					continue
				}
				foundLimit = true
				if intOpt.Required {
					t.Error("/drops history limit option must be optional")
				}
				if intOpt.MinValue == nil || *intOpt.MinValue != minDropHistoryLimitOption {
					t.Errorf("/drops history limit MinValue = %v, want %d", intOpt.MinValue, minDropHistoryLimitOption)
				}
				if intOpt.MaxValue == nil || *intOpt.MaxValue != maxDropHistoryLimitOption {
					t.Errorf("/drops history limit MaxValue = %v, want %d", intOpt.MaxValue, maxDropHistoryLimitOption)
				}
			}
			if !foundLimit {
				t.Error("/drops history must register an optional integer limit option")
			}
		}
	}
	if !foundHistory {
		t.Error("/drops must register a history subcommand")
	}

	// Verify /drop send uses modal composition (no title/summary/reveal slash options).
	var foundSend bool
	for _, spec := range allCommandSpecs() {
		if spec.def.Name != "drop" {
			continue
		}
		for _, opt := range spec.def.Options {
			sub, ok := opt.(discord.ApplicationCommandOptionSubCommand)
			if !ok || sub.Name != "send" {
				continue
			}
			foundSend = true
			seen := map[string]bool{}
			for _, subOpt := range sub.Options {
				seen[subOpt.OptionName()] = true
			}
			for _, want := range []string{"recipient", "kind", "persona", "item_name", "item_ref", "currency_key", "currency_delta", "opt_in_tag"} {
				if !seen[want] {
					t.Errorf("/drop send missing expected option %q", want)
				}
			}
			for _, removed := range []string{"title", "summary", "reveal"} {
				if seen[removed] {
					t.Errorf("/drop send option %q should be collected via modal, not slash options", removed)
				}
			}
		}
	}
	if !foundSend {
		t.Error("/drop must register a send subcommand")
	}
}

// TestFormatDropHistoryEmbedOpenedAndAccepted verifies that opened and accepted
// drops render title, kind, status, claimed timestamp, persona, reveal text,
// and applied rewards so players can re-read ephemeral guild claims.
func TestFormatDropHistoryEmbedOpenedAndAccepted(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Personas: map[string]campaignpack.Persona{
			"quartermaster": {Name: "Quartermaster Hale", Instructions: "Dry humor.", Color: 0x10b981},
		},
	}
	claimedAt1 := time.Date(2026, 4, 10, 19, 30, 0, 0, time.UTC)
	claimedAt2 := time.Date(2026, 4, 9, 18, 0, 0, 0, time.UTC)

	items := []db.SealedDrop{
		{
			ID:         uuid.New(),
			Kind:       drops.KindContainer,
			Title:      "Wax-Sealed Satchel",
			PersonaKey: "quartermaster",
			Status:     drops.StatusOpened,
			ClaimedAt:  &claimedAt1,
			UpdatedAt:  claimedAt1,
			RevealPayload: drops.RevealPayload{
				RevealText:    "Inside lies a brass astrolabe.\nIts needles point north-by-nowhere.",
				GrantItemName: "Brass Astrolabe",
				GrantItemQty:  1,
				CurrencyKey:   "gold",
				CurrencyDelta: 50,
				MeterKey:      "heat",
				MeterDelta:    2,
				ApplyStatus:   "marked",
			},
		},
		{
			ID:        uuid.New(),
			Kind:      drops.KindOffer,
			Title:     "Smuggler's Bargain",
			Status:    drops.StatusAccepted,
			ClaimedAt: &claimedAt2,
			UpdatedAt: claimedAt2,
			RevealPayload: drops.RevealPayload{
				RevealText:    "Dock 9 at midnight. Mention the crimson lantern.",
				CurrencyKey:   "credits",
				CurrencyDelta: -25,
			},
		},
	}

	embed := formatDropHistoryEmbed("Starlight Runners", items, pack)
	if !strings.Contains(embed.Title, "Starlight Runners") {
		t.Errorf("embed title %q should include campaign name", embed.Title)
	}
	for _, want := range []string{
		"Wax-Sealed Satchel",
		"container",
		"opened",
		"Quartermaster Hale",
		fmt.Sprintf("<t:%d:R>", claimedAt1.Unix()),
		"Inside lies a brass astrolabe.",
		"Its needles point north-by-nowhere.",
		"Brass Astrolabe",
		"+50 `gold`",
		"Meter `heat`: +2",
		"Status applied: `marked`",
		"Smuggler's Bargain",
		"offer",
		"accepted",
		fmt.Sprintf("<t:%d:R>", claimedAt2.Unix()),
		"Dock 9 at midnight.",
		"-25 `credits`",
	} {
		if !strings.Contains(embed.Description, want) {
			t.Errorf("expected history embed description to contain %q, got:\n%s", want, embed.Description)
		}
	}
}

// TestFormatDropHistoryEmbedHidesDeclinedAndExpiredPayloads protects the
// privacy/spoiler invariant: declined and expired drops must display metadata
// (title, kind, status, timestamp) while NEVER leaking RevealText or hidden
// mechanical rewards.
func TestFormatDropHistoryEmbedHidesDeclinedAndExpiredPayloads(t *testing.T) {
	declinedAt := time.Date(2026, 4, 8, 21, 0, 0, 0, time.UTC)
	expiredAt := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)

	items := []db.SealedDrop{
		{
			ID:        uuid.New(),
			Kind:      drops.KindOffer,
			Title:     "Dark Pact",
			Status:    drops.StatusDeclined,
			ClaimedAt: &declinedAt,
			UpdatedAt: declinedAt,
			RevealPayload: drops.RevealPayload{
				RevealText:    "SECRET_DECLINED_SPOILER",
				GrantItemName: "Cursed Blade",
				GrantItemQty:  1,
				CurrencyKey:   "blood_coins",
				CurrencyDelta: 666,
				MeterKey:      "corruption",
				MeterDelta:    5,
				ApplyStatus:   "doomed",
			},
		},
		{
			ID:        uuid.New(),
			Kind:      drops.KindMessage,
			Title:     "Fading Whisper",
			Status:    drops.StatusExpired,
			ClaimedAt: nil,
			UpdatedAt: expiredAt,
			RevealPayload: drops.RevealPayload{
				RevealText:    "SECRET_EXPIRED_SPOILER",
				GrantItemName: "Vanished Key",
				GrantItemQty:  1,
				CurrencyKey:   "silver",
				CurrencyDelta: 100,
				MeterKey:      "insight",
				MeterDelta:    1,
			},
		},
	}

	embed := formatDropHistoryEmbed("Shadowkeep", items, nil)

	// Metadata must still be shown.
	for _, want := range []string{
		"Dark Pact", "offer", "declined", fmt.Sprintf("<t:%d:R>", declinedAt.Unix()),
		"Fading Whisper", "message", "expired", fmt.Sprintf("<t:%d:R>", expiredAt.Unix()),
	} {
		if !strings.Contains(embed.Description, want) {
			t.Errorf("expected declined/expired metadata %q in description, got:\n%s", want, embed.Description)
		}
	}

	// Secret payloads and rewards must NEVER appear.
	for _, forbidden := range []string{
		"SECRET_DECLINED_SPOILER",
		"Cursed Blade",
		"blood_coins",
		"666",
		"corruption",
		"doomed",
		"SECRET_EXPIRED_SPOILER",
		"Vanished Key",
		"silver",
		"insight",
		"Rewards:",
	} {
		if strings.Contains(embed.Description, forbidden) {
			t.Errorf("declined/expired drop leaked forbidden text %q in description:\n%s", forbidden, embed.Description)
		}
	}
}

// TestFormatDropHistoryEmbedEmpty verifies empty history produces a clean
// non-empty message referencing the campaign name.
func TestFormatDropHistoryEmbedEmpty(t *testing.T) {
	embed := formatDropHistoryEmbed("Ironhollow", nil, nil)
	if !strings.Contains(embed.Description, "Ironhollow") {
		t.Errorf("empty history description %q should mention campaign name", embed.Description)
	}
	if !strings.Contains(embed.Description, "no past sealed drops") {
		t.Errorf("empty history description %q should state there are no past drops", embed.Description)
	}
}

// TestFormatDropHistoryEmbedTruncationAndUTF8 verifies that long reveal texts
// and multibyte runes stay within Discord's 256/4096 rune caps, remain valid
// UTF-8, and clearly mark truncation when the list overflows.
func TestFormatDropHistoryEmbedTruncationAndUTF8(t *testing.T) {
	now := time.Date(2026, 4, 11, 20, 0, 0, 0, time.UTC)
	items := make([]db.SealedDrop, 6)
	for i := range items {
		items[i] = db.SealedDrop{
			ID:        uuid.New(),
			Kind:      drops.KindMessage,
			Title:     fmt.Sprintf("Chronicle Entry %d — ✨", i+1),
			Status:    drops.StatusOpened,
			ClaimedAt: &now,
			UpdatedAt: now,
			RevealPayload: drops.RevealPayload{
				RevealText: strings.Repeat("Ancient runes glow softly — “beware the tide”. ", 35),
			},
		}
	}

	longCampaign := strings.Repeat("Aethelgard✨", 40)
	embed := formatDropHistoryEmbed(longCampaign, items, nil)

	if !utf8.ValidString(embed.Title) {
		t.Error("embed title is not valid UTF-8")
	}
	if !utf8.ValidString(embed.Description) {
		t.Error("embed description is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(embed.Title); n > maxDropEmbedTitleRunes {
		t.Errorf("embed title = %d runes, want <= %d", n, maxDropEmbedTitleRunes)
	}
	if n := utf8.RuneCountInString(embed.Description); n > maxDropEmbedDescRunes {
		t.Errorf("embed description = %d runes, want <= %d", n, maxDropEmbedDescRunes)
	}
	if !strings.Contains(embed.Description, "History truncated") {
		t.Errorf("expected truncation notice when history overflows %d runes, got len=%d", maxDropEmbedDescRunes, utf8.RuneCountInString(embed.Description))
	}
}

// TestClampDropHistoryLimit protects the default (10) and upper bound (25)
// clamping invariants for /drops history queries.
func TestClampDropHistoryLimit(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{in: -5, want: 10},
		{in: 0, want: 10},
		{in: 1, want: 1},
		{in: 10, want: 10},
		{in: 25, want: 25},
		{in: 26, want: 25},
		{in: 1000, want: 25},
	}
	for _, tc := range cases {
		if got := db.ClampDropHistoryLimit(tc.in); got != tc.want {
			t.Errorf("ClampDropHistoryLimit(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
