package gateway

import (
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
)

// TestReviewCustomIDRoundTrip verifies review button/modal custom IDs encode and
// decode losslessly, and that foreign IDs are rejected.
func TestReviewCustomIDRoundTrip(t *testing.T) {
	id := uuid.New()
	for _, verb := range []string{reviewApprove, reviewReject, reviewEdit, reviewSkip, reviewModal} {
		cid := reviewCustomID(verb, id)
		gotVerb, gotID, ok := parseReviewCustomID(cid)
		if !ok {
			t.Fatalf("parseReviewCustomID(%q) not ok", cid)
		}
		if gotVerb != verb {
			t.Errorf("verb = %q, want %q", gotVerb, verb)
		}
		if gotID != id {
			t.Errorf("id = %v, want %v", gotID, id)
		}
	}

	for _, bad := range []string{
		"other:approve:" + id.String(),                      // wrong prefix
		reviewIDPrefix + ":approve:not-a-uuid",              // bad uuid
		reviewIDPrefix + ":approve",                         // missing id
		reviewIDPrefix + ":approve:" + id.String() + ":",    // empty 4th segment
		reviewIDPrefix + ":approve:" + id.String() + ":a:b", // extra colon in kind
		"campaign_autocomplete",                             // unrelated component id
	} {
		if _, _, _, ok := parseReviewCustomIDWithKind(bad); ok {
			t.Errorf("parseReviewCustomIDWithKind(%q) should be rejected", bad)
		}
		if _, _, ok := parseReviewCustomID(bad); ok {
			t.Errorf("parseReviewCustomID(%q) should be rejected", bad)
		}
	}
}

// TestReviewCustomIDWithKindRoundTrip verifies 3-part (unfiltered) and 4-part
// (kind-filtered) custom IDs encode and decode losslessly so /review-session
// preserves the active kind filter across Approve/Reject/Edit/Skip/Modal submits.
func TestReviewCustomIDWithKindRoundTrip(t *testing.T) {
	id := uuid.New()
	for _, verb := range []string{reviewApprove, reviewReject, reviewEdit, reviewSkip, reviewModal} {
		// Unfiltered -> 3 segments, empty kind.
		unfiltered := reviewCustomIDForKind(verb, id, "")
		if strings.Count(unfiltered, ":") != 2 {
			t.Errorf("unfiltered customID %q should have 3 segments (2 colons)", unfiltered)
		}
		gotVerb, gotID, gotKind, ok := parseReviewCustomIDWithKind(unfiltered)
		if !ok || gotVerb != verb || gotID != id || gotKind != "" {
			t.Errorf("parseReviewCustomIDWithKind(%q) = (%q,%v,%q,%v), want (%q,%v,\"\",true)",
				unfiltered, gotVerb, gotID, gotKind, ok, verb, id)
		}

		// Filtered -> 4 segments, preserves kind.
		filtered := reviewCustomIDForKind(verb, id, proposals.KindLedger)
		if strings.Count(filtered, ":") != 3 {
			t.Errorf("filtered customID %q should have 4 segments (3 colons)", filtered)
		}
		gotVerb, gotID, gotKind, ok = parseReviewCustomIDWithKind(filtered)
		if !ok || gotVerb != verb || gotID != id || gotKind != proposals.KindLedger {
			t.Errorf("parseReviewCustomIDWithKind(%q) = (%q,%v,%q,%v), want (%q,%v,%q,true)",
				filtered, gotVerb, gotID, gotKind, ok, verb, id, proposals.KindLedger)
		}
		// Backward-compatible 3-return parser also accepts 4-segment IDs (used by router.go).
		v3, id3, ok3 := parseReviewCustomID(filtered)
		if !ok3 || v3 != verb || id3 != id {
			t.Errorf("parseReviewCustomID(%q) = (%q,%v,%v), want (%q,%v,true)", filtered, v3, id3, ok3, verb, id)
		}
	}
}

// TestReviewViewEncodesKindFilterInButtons verifies that reviewViewWithRegistry
// encodes the active kind filter into every button custom ID when filtered and
// omits the 4th segment when unfiltered (and likewise for editModal).
func TestReviewViewEncodesKindFilterInButtons(t *testing.T) {
	p := db.StateProposal{
		ID:           uuid.New(),
		ProposalKind: proposals.KindWorldState,
		Action:       db.ActionCreateEntity,
		EntityKind:   db.KindNPC,
		EntityName:   "Captain Varek",
		Patch:        map[string]any{"description": "Harbor watch captain."},
		Explanation:  "Introduced at the docks.",
	}

	// Filtered: every button carries ":world_state".
	_, filteredComps := reviewViewWithRegistry(defaultFormatRegistry, p, 0, 2, proposals.KindWorldState)
	fRow := filteredComps[0].(discord.ActionRowComponent)
	for _, c := range fRow.Components {
		btn, ok := c.(discord.ButtonComponent)
		if !ok {
			continue
		}
		_, gotID, gotKind, parsed := parseReviewCustomIDWithKind(btn.CustomID)
		if !parsed || gotID != p.ID || gotKind != proposals.KindWorldState {
			t.Errorf("filtered button %q customID = %q -> (%v,%q,%v), want kind %q",
				btn.Label, btn.CustomID, gotID, gotKind, parsed, proposals.KindWorldState)
		}
	}
	fModal := editModal(p, proposals.KindWorldState)
	if _, _, gotKind, ok := parseReviewCustomIDWithKind(fModal.CustomID); !ok || gotKind != proposals.KindWorldState {
		t.Errorf("filtered editModal customID = %q, want kind %q", fModal.CustomID, proposals.KindWorldState)
	}

	// Unfiltered: buttons have 3 segments (no 4th segment).
	_, unfilteredComps := reviewViewWithRegistry(defaultFormatRegistry, p, 0, 2, "")
	uRow := unfilteredComps[0].(discord.ActionRowComponent)
	for _, c := range uRow.Components {
		btn, ok := c.(discord.ButtonComponent)
		if !ok {
			continue
		}
		if strings.Count(btn.CustomID, ":") != 2 {
			t.Errorf("unfiltered button %q customID = %q should omit 4th segment", btn.Label, btn.CustomID)
		}
	}
	uModal := editModal(p, "")
	if strings.Count(uModal.CustomID, ":") != 2 {
		t.Errorf("unfiltered editModal customID = %q should omit 4th segment", uModal.CustomID)
	}
}

// TestReviewViewRendersActions confirms a proposal renders an embed with the
// expected fields and the four action buttons.
func TestReviewViewRendersActions(t *testing.T) {
	p := db.StateProposal{
		ID:          uuid.New(),
		Action:      db.ActionCreateEntity,
		EntityKind:  db.KindNPC,
		EntityName:  "Captain Varek",
		Patch:       map[string]any{"description": "Commander of the Eastwatch guard.", "role": "commander"},
		Explanation: "New NPC introduced.",
		Evidence:    "Dana introduced him as the commander.",
		Confidence:  0.9,
	}
	embed, components := reviewView(p, 1, 3)
	if embed.Title == "" || len(embed.Fields) == 0 {
		t.Fatalf("embed not populated: %+v", embed)
	}
	if embed.Footer == nil || !strings.Contains(embed.Footer.Text, "2 of 3") {
		t.Errorf("footer should show the queue position, got %+v", embed.Footer)
	}
	if len(components) != 1 {
		t.Fatalf("expected 1 action row, got %d", len(components))
	}
	row, ok := components[0].(discord.ActionRowComponent)
	if !ok {
		t.Fatalf("component is not an action row: %T", components[0])
	}
	if len(row.Components) != 4 {
		t.Errorf("expected 4 buttons (approve/reject/edit/skip), got %d", len(row.Components))
	}
	// The extra structured patch field should be surfaced in a Details field.
	var hasDetails bool
	for _, f := range embed.Fields {
		if f.Name == "Details" {
			hasDetails = true
		}
	}
	if !hasDetails {
		t.Error("expected a Details field surfacing the non-description patch data")
	}
}

// TestNextPendingIndex covers the Skip navigation: skipping must move to the
// proposal AFTER the current one (a skipped proposal stays pending, so "show the
// first pending" would redisplay the same card and look like a no-op), wrapping
// to the top past the end.
func TestNextPendingIndex(t *testing.T) {
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	ps := []db.StateProposal{{ID: ids[0]}, {ID: ids[1]}, {ID: ids[2]}}

	if idx, wrapped := nextPendingIndex(ps, ids[0]); idx != 1 || wrapped {
		t.Errorf("skip first: got (%d,%v), want (1,false)", idx, wrapped)
	}
	if idx, wrapped := nextPendingIndex(ps, ids[1]); idx != 2 || wrapped {
		t.Errorf("skip middle: got (%d,%v), want (2,false)", idx, wrapped)
	}
	if idx, wrapped := nextPendingIndex(ps, ids[2]); idx != 0 || !wrapped {
		t.Errorf("skip last: got (%d,%v), want (0,true)", idx, wrapped)
	}
	// Unknown / already-decided proposal: fall back to the head, no wrap note.
	if idx, wrapped := nextPendingIndex(ps, uuid.New()); idx != 0 || wrapped {
		t.Errorf("unknown id: got (%d,%v), want (0,false)", idx, wrapped)
	}
	// A single pending proposal has nowhere to go; it must not claim a wrap.
	if idx, wrapped := nextPendingIndex(ps[:1], ids[0]); idx != 0 || wrapped {
		t.Errorf("single proposal: got (%d,%v), want (0,false)", idx, wrapped)
	}
	if idx, wrapped := nextPendingIndex(nil, ids[0]); idx != 0 || wrapped {
		t.Errorf("empty list: got (%d,%v), want (0,false)", idx, wrapped)
	}
}

// TestEntityKindLabel spot-checks the human labels.
func TestEntityKindLabel(t *testing.T) {
	cases := map[db.WorldEntityKind]string{
		db.KindNPC:      "NPC",
		db.KindLocation: "Location",
		db.KindFaction:  "Faction",
		db.KindQuest:    "Quest",
	}
	for k, want := range cases {
		if got := entityKindLabel(k); got != want {
			t.Errorf("entityKindLabel(%s) = %q, want %q", k, got, want)
		}
	}
}

// TestReviewSessionCommandRegistered ensures the command exists, is guild-only,
// and is NOT permission-gated (open to everyone in the server).
func TestReviewSessionCommandRegistered(t *testing.T) {
	var found bool
	for _, sp := range allCommandSpecs() {
		if sp.def.Name != "review-session" {
			continue
		}
		found = true
		if sp.dm {
			t.Error("review-session should be guild-only (dm=false)")
		}
		if sp.def.DefaultMemberPermissions.OK {
			t.Errorf("review-session should NOT be permission-gated, got %+v", sp.def.DefaultMemberPermissions)
		}
	}
	if !found {
		t.Fatal("review-session command not registered")
	}
}

// TestReviewViewLedgerOmitsEditButton verifies that non-editable ledger
// proposals display their kind label, summary, and evidence quote while
// omitting the Edit button cleanly (leaving Approve, Reject, Skip).
func TestReviewViewLedgerOmitsEditButton(t *testing.T) {
	p := db.StateProposal{
		ID:           uuid.New(),
		ProposalKind: proposals.KindLedger,
		EntityName:   "Debt to the Harbor Guild",
		Explanation:  "Party promised 200gp in exchange for safe passage.",
		Evidence:     "\"Two hundred gold when we dock, you have our word.\"",
		Confidence:   0.85,
	}
	embed, components := reviewView(p, 0, 2)
	if !strings.Contains(embed.Description, "Ledger") {
		t.Errorf("embed description should include kind label Ledger, got %q", embed.Description)
	}
	if !strings.Contains(embed.Title, "Debt to the Harbor Guild") {
		t.Errorf("embed title should include proposal title, got %q", embed.Title)
	}
	var hasSummary, hasEvidence bool
	for _, f := range embed.Fields {
		if f.Name == "Summary" && strings.Contains(f.Value, "200gp") {
			hasSummary = true
		}
		if f.Name == "Evidence" && strings.Contains(f.Value, "Two hundred gold") {
			hasEvidence = true
		}
	}
	if !hasSummary {
		t.Errorf("expected Summary field in ledger card, got fields: %+v", embed.Fields)
	}
	if !hasEvidence {
		t.Errorf("expected Evidence field in ledger card, got fields: %+v", embed.Fields)
	}
	if len(components) != 1 {
		t.Fatalf("expected 1 action row, got %d", len(components))
	}
	row, ok := components[0].(discord.ActionRowComponent)
	if !ok {
		t.Fatalf("component is not an action row: %T", components[0])
	}
	if len(row.Components) != 3 {
		t.Fatalf("expected 3 buttons (approve/reject/skip) for non-editable ledger kind, got %d", len(row.Components))
	}
	for _, c := range row.Components {
		if btn, ok := c.(discord.ButtonComponent); ok && strings.EqualFold(btn.Label, "Edit") {
			t.Error("non-editable ledger proposal must not render an Edit button")
		}
	}
}

// TestReviewSessionHasOptionalKindOption guards the /review-session kind filter
// option and verifies it surfaces in /help command detail rendering.
func TestReviewSessionHasOptionalKindOption(t *testing.T) {
	var found bool
	for _, sp := range allCommandSpecs() {
		if sp.def.Name != "review-session" {
			continue
		}
		for _, opt := range sp.def.Options {
			s, ok := opt.(discord.ApplicationCommandOptionString)
			if !ok || s.Name != "kind" {
				continue
			}
			found = true
			if s.Required {
				t.Error("review-session kind option must be optional so empty shows all pending kinds")
			}
		}
	}
	if !found {
		t.Fatal("/review-session is missing the optional kind option")
	}

	helpEmbed := commandDetailEmbed("review-session")
	joined := helpEmbed.Description
	for _, f := range helpEmbed.Fields {
		joined += "\n" + f.Name + "\n" + f.Value
	}
	if !strings.Contains(joined, "kind") {
		t.Errorf("/help command:review-session detail missing option %q; got:\n%s", "kind", joined)
	}
}

// TestSessionRequeueHasProposalsOnlyOption guards the cheap recovery path for a
// session whose transcript/notes are fine but whose world-state extraction
// produced nothing: re-deriving proposals must not require re-transcribing hours
// of audio.
func TestSessionRequeueHasProposalsOnlyOption(t *testing.T) {
	var found bool
	for _, sp := range allCommandSpecs() {
		if sp.def.Name != "session" {
			continue
		}
		for _, opt := range sp.def.Options {
			sub, ok := opt.(discord.ApplicationCommandOptionSubCommand)
			if !ok || sub.Name != "requeue" {
				continue
			}
			for _, o := range sub.Options {
				if b, ok := o.(discord.ApplicationCommandOptionBool); ok && b.Name == "proposals_only" {
					found = true
					if b.Required {
						t.Error("proposals_only must stay optional so a plain requeue still works")
					}
				}
			}
		}
	}
	if !found {
		t.Error("/session requeue is missing the proposals_only option")
	}
}

// TestPatchExtrasFormatsNestedMapsAndSlicesCleanly guards against raw Go
// map[...] strings in /review-session Details fields for Ledger proposals
// containing nested outcome and formula_result objects.
func TestPatchExtrasFormatsNestedMapsAndSlicesCleanly(t *testing.T) {
	p := db.StateProposal{
		ID:           uuid.New(),
		ProposalKind: proposals.KindLedger,
		EntityName:   "Patron Interview",
		Explanation:  "Won the patron's backing. (5/5 turns)",
		Patch: map[string]any{
			"event_type_key": "interview",
			"mode":           "persona_thread",
			"outcome": map[string]any{
				"ledger_summary": "Won the patron's backing.",
				"meter_key":      "popularity",
				"meter_delta":    float64(1),
				"currency_key":   "gold",
				"currency_delta": float64(25),
			},
			"formula_result": map[string]any{
				"formula_key": "charm_dc",
				"stat_key":    "diplomacy",
				"roll":        float64(16),
				"stat_bonus":  float64(4),
				"total":       float64(20),
				"dc":          float64(15),
				"succeeded":   true,
			},
			"tags": []any{"patron", "social"},
		},
	}

	details := patchExtras(p)
	if strings.Contains(details, "map[") {
		t.Fatalf("patchExtras leaked raw Go map syntax:\n%s", details)
	}
	for _, want := range []string{
		"• event_type_key: interview",
		"• formula_result: dc: 15; formula_key: charm_dc; roll: 16; stat_bonus: 4; stat_key: diplomacy; succeeded: true; total: 20",
		"• mode: persona_thread",
		"• outcome: currency_delta: 25; currency_key: gold; ledger_summary: Won the patron's backing.; meter_delta: 1; meter_key: popularity",
		"• tags: patron, social",
	} {
		if !strings.Contains(details, want) {
			t.Errorf("patchExtras missing %q; got:\n%s", want, details)
		}
	}

	// Verify deterministic ordering: event_type_key < formula_result < mode < outcome < tags.
	if strings.Index(details, "event_type_key:") >= strings.Index(details, "formula_result:") ||
		strings.Index(details, "formula_result:") >= strings.Index(details, "outcome:") {
		t.Errorf("patchExtras keys are not deterministically sorted:\n%s", details)
	}

	// Also verify reviewView surfaces the formatted Details field cleanly.
	embed, _ := reviewView(p, 0, 1)
	var detailsField string
	for _, f := range embed.Fields {
		if f.Name == "Details" {
			detailsField = f.Value
			break
		}
	}
	if detailsField == "" {
		t.Fatal("reviewView missing Details field for ledger proposal with patch")
	}
	if strings.Contains(detailsField, "map[") {
		t.Fatalf("reviewView Details field leaked raw map syntax:\n%s", detailsField)
	}
}
