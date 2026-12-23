package asyncevents

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// TestRollInviteSuggestionsFiltersToDMOnlyWeightedPool verifies that only
// dm_only events with invite_weight > 0 enter the draw pool, keys are sorted
// deterministically, and player-access or zero-weight events are never drawn.
func TestRollInviteSuggestionsFiltersToDMOnlyWeightedPool(t *testing.T) {
	pack := &campaignpack.Pack{
		Version:    campaignpack.SupportedVersion,
		InviteRoll: &campaignpack.InviteRollSpec{ChancePercent: 100},
		Events: map[string]campaignpack.EventTypeSpec{
			"z_patron": {
				Label:        "Patron Summons",
				Mode:         campaignpack.EventModePersonaThread,
				Access:       campaignpack.EventAccessDMOnly,
				InviteWeight: 1,
			},
			"a_omen": {
				Label:        "Strange Omen",
				Mode:         campaignpack.EventModeFormulaScene,
				Access:       campaignpack.EventAccessDMOnly,
				InviteWeight: 3,
			},
			"player_craft": {
				Label:        "Workshop",
				Mode:         campaignpack.EventModeFormulaScene,
				Access:       campaignpack.EventAccessPlayer,
				InviteWeight: 10, // must be ignored because not dm_only
			},
			"dm_zero_weight": {
				Label:        "Unweighted DM Event",
				Mode:         campaignpack.EventModePersonaThread,
				Access:       campaignpack.EventAccessDMOnly,
				InviteWeight: 0, // must be ignored because weight == 0
			},
		},
	}

	pc1 := db.PlayerCharacter{ID: uuid.New(), Name: "Aria", DiscordUserID: "1001"}
	pc2 := db.PlayerCharacter{ID: uuid.New(), Name: "Borin", DiscordUserID: "1002"}
	pcNoUser := db.PlayerCharacter{ID: uuid.New(), Name: "Unlinked", DiscordUserID: "   "}

	// Sorted eligible pool: a_omen (weight 3 -> picks 0,1,2), z_patron (weight 1 -> pick 3).
	// Total weight = 4.
	// PC1: chance roll 0 (<100), weight pick 2 -> a_omen.
	// PC2: chance roll 50 (<100), weight pick 3 -> z_patron.
	draws := []int{0, 2, 50, 3}
	idx := 0
	mockRand := func(n int) (int, error) {
		v := draws[idx]
		idx++
		if v >= n {
			t.Fatalf("mock draw %d >= upper bound %d", v, n)
		}
		return v, nil
	}

	got, err := RollInviteSuggestions(pack, []db.PlayerCharacter{pc1, pcNoUser, pc2}, "  Negotiated with the dockmaster.  ", mockRand)
	if err != nil {
		t.Fatalf("RollInviteSuggestions error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(suggestions) = %d, want 2 (unlinked PC skipped)", len(got))
	}
	if got[0].EventTypeKey != "a_omen" || got[0].TargetUserID != "1001" || got[0].CharacterID != pc1.ID {
		t.Errorf("got[0] = %+v, want a_omen for Aria (1001)", got[0])
	}
	if got[1].EventTypeKey != "z_patron" || got[1].TargetUserID != "1002" || got[1].CharacterID != pc2.ID {
		t.Errorf("got[1] = %+v, want z_patron for Borin (1002)", got[1])
	}
	if got[0].HookNote != "Negotiated with the dockmaster." {
		t.Errorf("HookNote = %q, want trimmed note", got[0].HookNote)
	}
}

// TestRollInviteSuggestionsChanceBoundaryAndMaxPerSession verifies that
// chance_percent threshold is strictly (roll < chance_percent) and that
// MaxPerSession caps the output after shuffling.
func TestRollInviteSuggestionsChanceBoundaryAndMaxPerSession(t *testing.T) {
	pack := &campaignpack.Pack{
		Version:    campaignpack.SupportedVersion,
		InviteRoll: &campaignpack.InviteRollSpec{ChancePercent: 40, MaxPerSession: 2},
		Events: map[string]campaignpack.EventTypeSpec{
			"summons": {
				Label:        "Summons",
				Mode:         campaignpack.EventModePersonaThread,
				Access:       campaignpack.EventAccessDMOnly,
				InviteWeight: 1,
			},
		},
	}

	pcs := []db.PlayerCharacter{
		{ID: uuid.New(), Name: "PC1", DiscordUserID: "u1"},
		{ID: uuid.New(), Name: "PC2", DiscordUserID: "u2"},
		{ID: uuid.New(), Name: "PC3", DiscordUserID: "u3"},
		{ID: uuid.New(), Name: "PC4", DiscordUserID: "u4"},
	}

	// PC1 roll=39 (<40 -> hit), weight=0
	// PC2 roll=40 (==40 -> miss!)
	// PC3 roll=0  (<40 -> hit), weight=0
	// PC4 roll=10 (<40 -> hit), weight=0
	// 3 hits > MaxPerSession(2) -> Fisher-Yates shuffle on len 3:
	//   i=2: j=0 (swap [2] and [0] -> [PC4, PC3, PC1])
	//   i=1: j=1 (no-op -> [PC4, PC3, PC1])
	// Truncate to 2 -> [PC4, PC3].
	draws := []int{39, 0, 40, 0, 0, 10, 0, 0, 1}
	idx := 0
	mockRand := func(n int) (int, error) {
		v := draws[idx]
		idx++
		return v % n, nil
	}

	got, err := RollInviteSuggestions(pack, pcs, "", mockRand)
	if err != nil {
		t.Fatalf("RollInviteSuggestions error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(suggestions) = %d, want 2 (capped by MaxPerSession)", len(got))
	}
	if got[0].TargetUserID != "u4" || got[1].TargetUserID != "u3" {
		t.Errorf("capped suggestions = [%s, %s], want [u4, u3] (u2 missed at roll==40, u1 shuffled out)",
			got[0].TargetUserID, got[1].TargetUserID)
	}
}

// TestRollInviteSuggestionsNoOpAndErrorPropagation verifies nil/empty packs
// return nil cleanly, default crypto/rand works, and randInt errors propagate.
func TestRollInviteSuggestionsNoOpAndErrorPropagation(t *testing.T) {
	pcs := []db.PlayerCharacter{{ID: uuid.New(), Name: "PC1", DiscordUserID: "u1"}}

	if got, err := RollInviteSuggestions(nil, pcs, "", nil); err != nil || len(got) != 0 {
		t.Fatalf("nil pack = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := RollInviteSuggestions(&campaignpack.Pack{}, pcs, "", nil); err != nil || len(got) != 0 {
		t.Fatalf("nil InviteRoll = (%v, %v), want (nil, nil)", got, err)
	}

	// Valid pack with default crypto/rand (nil randInt) and 100% chance.
	pack := &campaignpack.Pack{
		Version:    campaignpack.SupportedVersion,
		InviteRoll: &campaignpack.InviteRollSpec{ChancePercent: 100},
		Events: map[string]campaignpack.EventTypeSpec{
			"summons": {
				Label:        "Summons",
				Mode:         campaignpack.EventModePersonaThread,
				Access:       campaignpack.EventAccessDMOnly,
				InviteWeight: 2,
			},
		},
	}
	got, err := RollInviteSuggestions(pack, pcs, "", nil)
	if err != nil || len(got) != 1 || got[0].EventTypeKey != "summons" {
		t.Fatalf("crypto/rand 100%% roll = (%+v, %v), want 1 summons", got, err)
	}

	wantErr := errors.New("rng boom")
	if _, err := RollInviteSuggestions(pack, pcs, "", func(int) (int, error) { return 0, wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("expected randInt error to propagate, got %v", err)
	}
}

// TestExtractInviteHookNoteStripsBulletAndBoundsLength verifies highlight reel
// extraction takes the first non-empty bullet and bounds it to MaxInviteHookNoteRunes.
func TestExtractInviteHookNoteStripsBulletAndBoundsLength(t *testing.T) {
	reel := "\n  - The party bargained with the harbor guildmaster.\n- A lantern went out.\n"
	if got := ExtractInviteHookNote(reel); got != "The party bargained with the harbor guildmaster." {
		t.Errorf("ExtractInviteHookNote = %q, want stripped first bullet", got)
	}
	if got := ExtractInviteHookNote("   \n\n  "); got != "" {
		t.Errorf("ExtractInviteHookNote(blank) = %q, want empty", got)
	}
	longLine := "- " + strings.Repeat("a", MaxInviteHookNoteRunes+50)
	got := ExtractInviteHookNote(longLine)
	if n := utf8.RuneCountInString(got); n > MaxInviteHookNoteRunes {
		t.Errorf("truncated hook note rune len = %d, want <= %d", n, MaxInviteHookNoteRunes)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("truncated hook note should end with ellipsis, got %q", got)
	}
}
