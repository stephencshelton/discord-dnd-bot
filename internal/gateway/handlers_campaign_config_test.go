package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// TestCampaignConfigCommandRegistered guards that /campaign-config is
// registered as guild-only with all four subcommands and surfaced by /help
// including the required attachment option on import.
func TestCampaignConfigCommandRegistered(t *testing.T) {
	var spec *commandSpec
	for _, sp := range allCommandSpecs() {
		if sp.def.Name == "campaign-config" {
			cp := sp
			spec = &cp
			break
		}
	}
	if spec == nil {
		t.Fatal("campaign-config command not registered in allCommandSpecs")
	}
	if spec.dm {
		t.Error("campaign-config must be guild-only (dm=false)")
	}

	subs := map[string]discord.ApplicationCommandOptionSubCommand{}
	for _, opt := range spec.def.Options {
		if sub, ok := opt.(discord.ApplicationCommandOptionSubCommand); ok {
			subs[sub.Name] = sub
		}
	}
	for _, want := range []string{
		"show", "export", "import", "toggle-module", "set-approval",
		"edit-persona", "edit-prompts", "edit-broadcast", "edit-event", "edit-event-outcomes",
	} {
		if _, ok := subs[want]; !ok {
			t.Errorf("campaign-config missing subcommand %q", want)
		}
	}

	// Verify /help renders the attachment option accurately as (file, **required**).
	detail := commandDetailEmbed("campaign-config")
	var importField string
	for _, f := range detail.Fields {
		if f.Name == "/campaign-config import" {
			importField = f.Value
			break
		}
	}
	if !strings.Contains(importField, "(file, **required**)") {
		t.Errorf("/help detail for /campaign-config import missing '(file, **required**)'; got:\n%s", importField)
	}
}

// TestApplyToggleModuleAndSetApproval verifies incremental JSONB mutations
// preserve existing pack fields and reject invalid keys/modes without mutating.
func TestApplyToggleModuleAndSetApproval(t *testing.T) {
	initial := json.RawMessage(`{"version":1,"formulas":{"base_dc":"10 + tier"}}`)

	afterToggle, err := applyToggleModule(initial, "downtime", true)
	if err != nil {
		t.Fatalf("applyToggleModule failed: %v", err)
	}
	afterApproval, err := applySetApproval(afterToggle, "create_entity", campaignpack.ApprovalModeAuto)
	if err != nil {
		t.Fatalf("applySetApproval failed: %v", err)
	}

	pack, err := campaignpack.Parse(afterApproval)
	if err != nil {
		t.Fatalf("Parse updated pack failed: %v", err)
	}
	if !pack.ModuleEnabled("downtime") {
		t.Error("expected downtime module enabled")
	}
	if got := pack.ApprovalModeFor("create_entity", campaignpack.ApprovalModeDMReview); got != campaignpack.ApprovalModeAuto {
		t.Errorf("ApprovalModeFor(create_entity) = %q, want auto", got)
	}
	if pack.Formulas["base_dc"] != "10 + tier" {
		t.Errorf("existing formula lost: got %q", pack.Formulas["base_dc"])
	}

	if _, err := applyToggleModule(initial, "bad key!", true); err == nil {
		t.Error("expected error for invalid module key")
	}
	if _, err := applySetApproval(initial, "create_entity", "invalid_mode"); err == nil {
		t.Error("expected error for invalid approval mode")
	}
}

// TestFormatCampaignConfigSummary checks that both empty and populated packs
// render cleanly and include every configured section.
func TestFormatCampaignConfigSummary(t *testing.T) {
	empty := formatCampaignConfigSummary("Test Campaign", campaignpack.Default())
	if !strings.Contains(empty, "Test Campaign") || !strings.Contains(empty, "*(default: `dm_review`)*") {
		t.Errorf("empty summary missing expected content:\n%s", empty)
	}

	full := formatCampaignConfigSummary("Test Campaign", &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"downtime": true},
		Personas: map[string]campaignpack.Persona{
			"guide": {Name: "Guide", Instructions: "Be concise.", Style: "neutral"},
		},
		Channels:         campaignpack.ChannelBindings{BroadcastChannelID: "1234567890"},
		Formulas:         map[string]string{"dc": "10 + tier"},
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{"downtime_roll": campaignpack.ApprovalModeAuto},
	})
	for _, want := range []string{"`downtime`: **on**", "**Guide**", "<#1234567890>", "`dc` = `10 + tier`", "`downtime_roll`: `auto`"} {
		if !strings.Contains(full, want) {
			t.Errorf("full summary missing %q:\n%s", want, full)
		}
	}
	if strings.Contains(full, "**Prompt Tuning**") {
		t.Errorf("summary without PromptTuning should omit Prompt Tuning section:\n%s", full)
	}

	longFocus := strings.Repeat("é", maxPromptPreviewRunes+10)
	tuned := formatCampaignConfigSummary("Tuned Campaign", &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Prompts: &campaignpack.PromptTuning{
			VoiceStyle: "Dry noir\nnarration.",
			ArtStyle:   "ink wash",
			NotesFocus: longFocus,
			RecapTone:  "   ",
		},
	})
	for _, want := range []string{
		"**Prompt Tuning**",
		"`voice_style` (19 runes): Dry noir narration.",
		"`art_style` (8 runes): ink wash",
		fmt.Sprintf("`notes_focus` (%d runes): %s…", maxPromptPreviewRunes+10, strings.Repeat("é", maxPromptPreviewRunes)),
	} {
		if !strings.Contains(tuned, want) {
			t.Errorf("tuned summary missing %q:\n%s", want, tuned)
		}
	}
	for _, omitted := range []string{"`recap_tone`", "`prep_focus`", "`extract_focus`", "`critic_focus`"} {
		if strings.Contains(tuned, omitted) {
			t.Errorf("tuned summary should omit empty field %s:\n%s", omitted, tuned)
		}
	}
}

// TestCampaignPromptTuningFallback ensures invalid or missing campaign packs
// degrade cleanly to zero PromptTuning without crashing slash commands.
func TestCampaignPromptTuningFallback(t *testing.T) {
	if got := campaignPromptTuning(nil, nil); got != (campaignpack.PromptTuning{}) {
		t.Errorf("nil campaign tuning = %+v, want zero", got)
	}
	bad := &db.Campaign{Config: json.RawMessage(`{"unknown":true}`)}
	if got := campaignPromptTuning(bad, nil); got != (campaignpack.PromptTuning{}) {
		t.Errorf("invalid pack tuning = %+v, want zero", got)
	}
	good := &db.Campaign{Config: json.RawMessage(`{"version":1,"prompts":{"voice_style":"Crisp.","prep_focus":"Watch clocks."}}`)}
	got := campaignPromptTuning(good, nil)
	if got.VoiceStyle != "Crisp." || got.PrepFocus != "Watch clocks." {
		t.Errorf("valid pack tuning = %+v, want VoiceStyle/PrepFocus populated", got)
	}
}

// TestValidateDiscordAttachmentURL ensures only HTTPS Discord CDN URLs are
// accepted before the gateway initiates an outbound download.
func TestValidateDiscordAttachmentURL(t *testing.T) {
	valid := []string{
		"https://cdn.discordapp.com/attachments/1/2/pack.json",
		"https://cdn.discordapp.com:443/attachments/1/2/pack.json",
		"https://media.discordapp.net/attachments/1/2/pack.json",
	}
	for _, u := range valid {
		if err := validateDiscordAttachmentURL(u); err != nil {
			t.Errorf("validateDiscordAttachmentURL(%q) unexpected error: %v", u, err)
		}
	}

	invalid := []string{
		"http://cdn.discordapp.com/attachments/1/2/pack.json",
		"https://user:pass@cdn.discordapp.com/attachments/1/2/pack.json",
		"https://cdn.discordapp.com:8443/attachments/1/2/pack.json",
		"https://example.com/pack.json",
		"http://169.254.169.254/latest/meta-data/",
		"file:///etc/passwd",
	}
	for _, u := range invalid {
		if err := validateDiscordAttachmentURL(u); err == nil {
			t.Errorf("validateDiscordAttachmentURL(%q) succeeded, want error", u)
		}
	}
}

// TestFetchAttachmentBounds verifies fetchAttachment succeeds on valid bodies
// and rejects oversized responses, empty bodies, and non-200 HTTP statuses.
func TestFetchAttachmentBounds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"version":1}`))
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("a", 65)))
		case "/empty":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	client := srv.Client()
	ctx := context.Background()

	got, err := fetchAttachment(ctx, client, srv.URL+"/ok", 64)
	if err != nil {
		t.Fatalf("fetchAttachment(/ok) error: %v", err)
	}
	if string(got) != `{"version":1}` {
		t.Errorf("fetchAttachment(/ok) = %q", string(got))
	}

	if _, err := fetchAttachment(ctx, client, srv.URL+"/big", 64); err == nil {
		t.Error("expected error for oversized attachment")
	}
	if _, err := fetchAttachment(ctx, client, srv.URL+"/empty", 64); err == nil {
		t.Error("expected error for empty attachment")
	}
	if _, err := fetchAttachment(ctx, client, srv.URL+"/forbidden", 64); err == nil {
		t.Error("expected error for HTTP 403")
	}
}

// TestFetchAttachmentBlocksDisallowedRedirect guards against SSRF via HTTP 3xx
// redirects: newAttachmentHTTPClient must reject any redirect to a non-CDN or
// non-HTTPS target before the target server is contacted.
func TestFetchAttachmentBlocksDisallowedRedirect(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte(`{"version":1}`))
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/secret", http.StatusFound)
	}))
	defer redirector.Close()

	client := newAttachmentHTTPClient(5 * time.Second)
	_, err := fetchAttachment(context.Background(), client, redirector.URL+"/pack.json", 64)
	if err == nil {
		t.Fatal("expected redirect to disallowed target to fail")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("disallowed redirect target was contacted %d time(s), want 0", targetHits.Load())
	}
}

// TestSanitizeURLErrorAndUserMessage ensures signed Discord CDN query
// parameters are stripped from logged *url.Error values and never echoed in
// user-facing Discord replies.
func TestSanitizeURLErrorAndUserMessage(t *testing.T) {
	rawErr := fmt.Errorf("fetch attachment: %w", &url.Error{
		Op:  "Get",
		URL: "https://cdn.discordapp.com/attachments/1/2/pack.json?ex=abc&is=def&hm=secret-hmac",
		Err: errors.New("connection reset"),
	})

	sanitized := sanitizeURLError(rawErr).Error()
	if strings.Contains(sanitized, "secret-hmac") || strings.Contains(sanitized, "ex=abc") {
		t.Errorf("sanitizeURLError leaked query params: %s", sanitized)
	}
	if !strings.Contains(sanitized, "https://cdn.discordapp.com/attachments/1/2/pack.json") {
		t.Errorf("sanitizeURLError dropped base URL: %s", sanitized)
	}

	userMsg := attachmentFetchUserMessage("pack.json", rawErr)
	if strings.Contains(userMsg, "secret-hmac") || strings.Contains(userMsg, "https://") {
		t.Errorf("attachmentFetchUserMessage leaked URL/token: %s", userMsg)
	}
	if got := attachmentFetchUserMessage("pack.json", errAttachmentTooLarge); !strings.Contains(got, "maximum size") {
		t.Errorf("expected size message, got: %s", got)
	}
	if got := attachmentFetchUserMessage("pack.json", errAttachmentEmpty); !strings.Contains(got, "empty") {
		t.Errorf("expected empty message, got: %s", got)
	}
	if got := attachmentFetchUserMessage("pack.json", attachmentHTTPStatusError{code: 404}); !strings.Contains(got, "HTTP 404") {
		t.Errorf("expected HTTP status message, got: %s", got)
	}
}

// TestBuildCampaignConfigSectionViewAllSectionsAndLimits verifies every section
// of the interactive /campaign-config show browser renders an indigo embed with
// the expected title, footer, active select option, export button, and stays
// strictly within Discord's field/total limits on both empty and oversized packs.
func TestBuildCampaignConfigSectionViewAllSectionsAndLimits(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"catalog": true, "events": true, "world_sim": false},
		Channels: campaignpack.ChannelBindings{
			BroadcastChannelID: "111",
			DowntimeChannelID:  "222",
			AuditLogChannelID:  "333",
		},
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{"catalog_order": campaignpack.ApprovalModeDMReview},
		Personas: map[string]campaignpack.Persona{
			"herald": {Name: "Town Crier", Style: "booming", Instructions: "Speak loudly.", Color: 0x336699},
		},
		Formulas: map[string]string{"craft_dc": "10 + level"},
		Events: map[string]campaignpack.EventTypeSpec{
			"tavern": {Label: "Tavern Rumors", Mode: campaignpack.EventModePersonaThread, PersonaKey: "herald", MaxTurns: 4},
			"summon": {Label: "Secret Summons", Mode: campaignpack.EventModeFormulaScene, Access: campaignpack.EventAccessDMOnly, FormulaKey: "craft_dc", InviteWeight: 3},
		},
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"potion": {Name: "Healing Potion", Category: "Alchemy", CurrencyKey: "gp", Price: 50, VTTItemRef: "ref-1"},
			},
			Recipes: map[string]campaignpack.CatalogRecipeSpec{
				"salve": {Name: "Herbal Salve", Category: "Alchemy", Inputs: []campaignpack.RecipeInputSpec{{Name: "Herb", Quantity: 2}}, OutputItemRef: "ref-2"},
			},
		},
		Broadcast: &campaignpack.BroadcastSpec{ScheduleIntervalHours: 24, Title: "Gazette", PersonaKey: "herald", IncludeFronts: true, BackgroundTemplates: []string{"Rainy dusk"}},
		Prompts: &campaignpack.PromptTuning{
			VoiceStyle: "Noir tone.",
			NotesFocus: "Track faction debts.",
		},
		DowntimeBudget: &campaignpack.DowntimeBudgetSpec{MeterKey: "dt", Label: "Downtime Actions", RefillAmount: 2, MaxAmount: 4},
		InviteRoll:     &campaignpack.InviteRollSpec{ChancePercent: 35, MaxPerSession: 2},
		Fronts: map[string]campaignpack.FrontSpec{
			"cult": {Name: "Ash Cult", Goal: "Unseal the gate", MaxProgress: 6, ScheduleIntervalHours: 48, DifficultyFormula: "craft_dc"},
		},
	}

	for _, sec := range configSectionSpecs {
		embed, comps := buildCampaignConfigSectionView("Kyonin", pack, sec.key, 0)
		if embed.Color != colorIndigo {
			t.Errorf("section %q color = 0x%x, want 0x%x", sec.key, embed.Color, colorIndigo)
		}
		wantTitle := fmt.Sprintf("⚙️ Campaign Config — Kyonin · %s", sec.label)
		if embed.Title != wantTitle {
			t.Errorf("section %q title = %q, want %q", sec.key, embed.Title, wantTitle)
		}
		if embed.Footer == nil || embed.Footer.Text != "Schema v1" {
			t.Errorf("section %q footer = %+v, want Schema v1", sec.key, embed.Footer)
		}
		assertEmbedWithinDiscordLimits(t, embed)
		assertConfigBrowserComponents(t, comps, sec.key, false)

		// Empty pack must also render cleanly for every section.
		emptyEmbed, emptyComps := buildCampaignConfigSectionView("Empty", campaignpack.Default(), sec.key, 0)
		assertEmbedWithinDiscordLimits(t, emptyEmbed)
		assertConfigBrowserComponents(t, emptyComps, sec.key, false)
	}

	// Events section must tag dm_only events with 🔒 and omit it on player events.
	eventsEmbed, _ := buildCampaignConfigSectionView("Kyonin", pack, configSectionEvents, 0)
	var sawPlayer, sawDMOnly bool
	for _, f := range eventsEmbed.Fields {
		if strings.Contains(f.Name, "tavern") {
			sawPlayer = true
			if strings.Contains(f.Name, "🔒") {
				t.Errorf("player event field should not have lock icon: %q", f.Name)
			}
		}
		if strings.Contains(f.Name, "summon") {
			sawDMOnly = true
			if !strings.Contains(f.Name, "🔒") {
				t.Errorf("dm_only event field missing lock icon: %q", f.Name)
			}
		}
	}
	if !sawPlayer || !sawDMOnly {
		t.Fatalf("events section missing expected events (player=%v, dmOnly=%v)", sawPlayer, sawDMOnly)
	}

	// Broadcasts & Prompts section must list all 7 PromptTuning fields.
	bcastEmbed, _ := buildCampaignConfigSectionView("Kyonin", pack, configSectionBroadcasts, 0)
	var promptJoined strings.Builder
	for _, f := range bcastEmbed.Fields {
		promptJoined.WriteString(f.Value)
		promptJoined.WriteByte('\n')
	}
	for _, fieldName := range []string{"voice_style", "art_style", "notes_focus", "prep_focus", "recap_tone", "extract_focus", "critic_focus"} {
		if !strings.Contains(promptJoined.String(), "`"+fieldName+"`") {
			t.Errorf("broadcasts section missing PromptTuning field %q", fieldName)
		}
	}

	// Stress test Discord limits on an oversized pack across all 7 sections.
	big := &campaignpack.Pack{
		Version:  campaignpack.SupportedVersion,
		Formulas: make(map[string]string, 40),
		Personas: make(map[string]campaignpack.Persona, 16),
		Events:   make(map[string]campaignpack.EventTypeSpec, 20),
		Fronts:   make(map[string]campaignpack.FrontSpec, 20),
		Catalog: &campaignpack.CatalogSpec{
			Items:   make(map[string]campaignpack.CatalogItemSpec, 25),
			Recipes: make(map[string]campaignpack.CatalogRecipeSpec, 15),
		},
	}
	for i := 0; i < 40; i++ {
		big.Formulas[fmt.Sprintf("formula_%02d", i)] = strings.Repeat("1 + ", 10) + "5"
	}
	for i := 0; i < 16; i++ {
		big.Personas[fmt.Sprintf("persona_%02d", i)] = campaignpack.Persona{
			Name:         "Persona " + strings.Repeat("X", 40),
			Style:        strings.Repeat("dramatic ", 15),
			Instructions: strings.Repeat("Speak in riddles. ", 40),
		}
	}
	for i := 0; i < 20; i++ {
		big.Events[fmt.Sprintf("event_%02d", i)] = campaignpack.EventTypeSpec{
			Label:       "Event " + strings.Repeat("Y", 30),
			Mode:        campaignpack.EventModePersonaThread,
			Description: strings.Repeat("A very long description. ", 20),
		}
		big.Fronts[fmt.Sprintf("front_%02d", i)] = campaignpack.FrontSpec{
			Name: "Front " + strings.Repeat("Z", 30),
			Goal: strings.Repeat("Conquer the realm. ", 15),
		}
	}
	for i := 0; i < 25; i++ {
		big.Catalog.Items[fmt.Sprintf("item_%02d", i)] = campaignpack.CatalogItemSpec{
			Name: "Item " + strings.Repeat("I", 30), Category: "Gear", CurrencyKey: "gp", Price: 10, VTTItemRef: "ref",
		}
	}
	for i := 0; i < 15; i++ {
		big.Catalog.Recipes[fmt.Sprintf("recipe_%02d", i)] = campaignpack.CatalogRecipeSpec{
			Name: "Recipe " + strings.Repeat("R", 30), Category: "Craft", OutputItemRef: "ref",
		}
	}
	for _, sec := range configSectionSpecs {
		embed, _ := buildCampaignConfigSectionView("Kyonin", big, sec.key, 0)
		assertEmbedWithinDiscordLimits(t, embed)
	}
}

// TestBuildCampaignConfigPagination verifies page sizing (3 personas, 6 events,
// 10 catalog), Prev/Next button disable states, footer page numbering, and
// out-of-bounds page clamping.
func TestBuildCampaignConfigPagination(t *testing.T) {
	pack := &campaignpack.Pack{
		Version:  campaignpack.SupportedVersion,
		Personas: make(map[string]campaignpack.Persona, 8),        // 3 pages (3+3+2)
		Events:   make(map[string]campaignpack.EventTypeSpec, 13), // 3 pages (6+6+1)
		Catalog: &campaignpack.CatalogSpec{
			Items:   make(map[string]campaignpack.CatalogItemSpec, 12),
			Recipes: make(map[string]campaignpack.CatalogRecipeSpec, 9), // 21 total -> 3 pages (10+10+1)
		},
	}
	for i := 0; i < 8; i++ {
		pack.Personas[fmt.Sprintf("p%02d", i)] = campaignpack.Persona{Name: fmt.Sprintf("Persona %02d", i)}
	}
	for i := 0; i < 12; i++ {
		pack.Catalog.Items[fmt.Sprintf("i%02d", i)] = campaignpack.CatalogItemSpec{Name: fmt.Sprintf("Item %02d", i), VTTItemRef: "ref"}
	}
	for i := 0; i < 13; i++ {
		pack.Events[fmt.Sprintf("e%02d", i)] = campaignpack.EventTypeSpec{Label: fmt.Sprintf("Event %02d", i), Mode: campaignpack.EventModeFormulaScene}
	}
	for i := 0; i < 9; i++ {
		pack.Catalog.Recipes[fmt.Sprintf("r%02d", i)] = campaignpack.CatalogRecipeSpec{Name: fmt.Sprintf("Recipe %02d", i), OutputItemRef: "ref"}
	}

	for _, sec := range []string{configSectionPersonas, configSectionEvents, configSectionCatalog} {
		// Page 0: Prev disabled, Next enabled.
		e0, c0 := buildCampaignConfigSectionView("Test", pack, sec, 0)
		if e0.Footer == nil || e0.Footer.Text != "Schema v1 · Page 1/3" {
			t.Errorf("%s page 0 footer = %+v, want Schema v1 · Page 1/3", sec, e0.Footer)
		}
		assertConfigBrowserComponents(t, c0, sec, true)
		row2 := c0[1].(discord.ActionRowComponent)
		if !row2.Components[0].(discord.ButtonComponent).Disabled {
			t.Errorf("%s page 0 Prev button must be disabled", sec)
		}
		if row2.Components[1].(discord.ButtonComponent).Disabled {
			t.Errorf("%s page 0 Next button must be enabled", sec)
		}

		// Middle page (page 1): both enabled.
		e1, c1 := buildCampaignConfigSectionView("Test", pack, sec, 1)
		if e1.Footer == nil || e1.Footer.Text != "Schema v1 · Page 2/3" {
			t.Errorf("%s page 1 footer = %+v, want Schema v1 · Page 2/3", sec, e1.Footer)
		}
		assertConfigBrowserComponents(t, c1, sec, true)
		row2 = c1[1].(discord.ActionRowComponent)
		if row2.Components[0].(discord.ButtonComponent).Disabled || row2.Components[1].(discord.ButtonComponent).Disabled {
			t.Errorf("%s page 1 Prev and Next buttons must both be enabled", sec)
		}

		// Out-of-bounds high page clamps to last page (page 2): Prev enabled, Next disabled.
		eLast, cLast := buildCampaignConfigSectionView("Test", pack, sec, 99)
		if eLast.Footer == nil || eLast.Footer.Text != "Schema v1 · Page 3/3" {
			t.Errorf("%s clamped last page footer = %+v, want Schema v1 · Page 3/3", sec, eLast.Footer)
		}
		assertConfigBrowserComponents(t, cLast, sec, true)
		row2 = cLast[1].(discord.ActionRowComponent)
		if row2.Components[0].(discord.ButtonComponent).Disabled {
			t.Errorf("%s last page Prev button must be enabled", sec)
		}
		if !row2.Components[1].(discord.ButtonComponent).Disabled {
			t.Errorf("%s last page Next button must be disabled", sec)
		}
	}
}

func assertConfigBrowserComponents(t *testing.T, comps []discord.LayoutComponent, activeSection string, expectPagination bool) {
	t.Helper()
	if comps == nil {
		t.Fatal("components slice must never be nil")
	}
	if len(comps) != 2 {
		t.Fatalf("expected 2 action rows, got %d", len(comps))
	}
	seenIDs := map[string]bool{}

	row1, ok := comps[0].(discord.ActionRowComponent)
	if !ok || len(row1.Components) != 1 {
		t.Fatalf("row 1 must be an action row with 1 select menu, got %#v", comps[0])
	}
	sel, ok := row1.Components[0].(discord.StringSelectMenuComponent)
	if !ok {
		t.Fatalf("row 1 component must be StringSelectMenuComponent, got %T", row1.Components[0])
	}
	if sel.CustomID != configSectionCustomID {
		t.Errorf("select custom ID = %q, want %q", sel.CustomID, configSectionCustomID)
	}
	seenIDs[sel.CustomID] = true
	if len(sel.Options) != len(configSectionSpecs) {
		t.Fatalf("select menu options = %d, want %d", len(sel.Options), len(configSectionSpecs))
	}
	defaultCount := 0
	for _, opt := range sel.Options {
		if opt.Default {
			defaultCount++
			if opt.Value != activeSection {
				t.Errorf("default select option = %q, want %q", opt.Value, activeSection)
			}
		}
	}
	if defaultCount != 1 {
		t.Errorf("expected exactly 1 default select option, got %d", defaultCount)
	}

	row2, ok := comps[1].(discord.ActionRowComponent)
	if !ok {
		t.Fatalf("row 2 must be ActionRowComponent, got %T", comps[1])
	}
	wantBtns := 1
	if expectPagination {
		wantBtns = 3
	}
	if len(row2.Components) != wantBtns {
		t.Fatalf("row 2 button count = %d, want %d", len(row2.Components), wantBtns)
	}
	var sawExport bool
	for _, c := range row2.Components {
		btn, ok := c.(discord.ButtonComponent)
		if !ok {
			t.Fatalf("row 2 component must be ButtonComponent, got %T", c)
		}
		if len(btn.CustomID) > maxDiscordCustomIDBytes {
			t.Errorf("button custom ID %q exceeds Discord limit (%d bytes)", btn.CustomID, maxDiscordCustomIDBytes)
		}
		if seenIDs[btn.CustomID] {
			t.Errorf("duplicate component custom ID %q", btn.CustomID)
		}
		seenIDs[btn.CustomID] = true
		if btn.CustomID == configExportCustomID {
			sawExport = true
		}
	}
	if !sawExport {
		t.Error("row 2 missing cfg:export button")
	}
}

// TestParseConfigButtonCustomID verifies button custom ID parsing accepts valid
// export and page IDs and rejects unknown sections or negative pages.
func TestParseConfigButtonCustomID(t *testing.T) {
	if act, _, _, ok := parseConfigButtonCustomID("cfg:export"); !ok || act != "export" {
		t.Errorf("parseConfigButtonCustomID(cfg:export) = (%q, %v), want export/true", act, ok)
	}
	if act, sec, page, ok := parseConfigButtonCustomID("cfg:page:personas:2"); !ok || act != "page" || sec != "personas" || page != 2 {
		t.Errorf("parseConfigButtonCustomID(cfg:page:personas:2) = (%q, %q, %d, %v)", act, sec, page, ok)
	}
	for _, bad := range []string{"cfg:unknown", "cfg:page:bogus:0", "cfg:page:personas:-1", "cfg:page:personas:abc", "other:export"} {
		if _, _, _, ok := parseConfigButtonCustomID(bad); ok {
			t.Errorf("parseConfigButtonCustomID(%q) succeeded, want false", bad)
		}
	}
}

// TestFormatConfigExportPayloadAndSlug verifies campaign names sanitize into
// safe filenames and exported JSON is pretty-printed and round-trips cleanly.
func TestFormatConfigExportPayloadAndSlug(t *testing.T) {
	if got := sanitizeConfigSlug("Kyonin: Rise of the Fallen!"); got != "kyonin-rise-of-the-fallen" {
		t.Errorf("sanitizeConfigSlug = %q", got)
	}
	if got := sanitizeConfigSlug("   !!!   "); got != "campaign" {
		t.Errorf("sanitizeConfigSlug(punctuation only) = %q, want campaign", got)
	}

	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"events": true},
	}
	filename, content, data, err := formatConfigExportPayload("My Campaign!", pack)
	if err != nil {
		t.Fatalf("formatConfigExportPayload failed: %v", err)
	}
	if filename != "campaign-config-my-campaign.json" {
		t.Errorf("filename = %q, want campaign-config-my-campaign.json", filename)
	}
	if !strings.Contains(content, "**My Campaign!**") || !strings.Contains(content, "Schema v1") || !strings.Contains(content, "/campaign-config import") {
		t.Errorf("unexpected export content: %q", content)
	}
	if !strings.Contains(string(data), "\n  \"version\"") {
		t.Errorf("exported JSON should be pretty-printed:\n%s", string(data))
	}
	roundTrip, err := campaignpack.Parse(data)
	if err != nil {
		t.Fatalf("campaignpack.Parse(exported) failed: %v", err)
	}
	if !roundTrip.ModuleEnabled("events") {
		t.Error("round-tripped pack lost events module")
	}
}

// TestConfigRoutesRegistered guards that registerDefaultRoutes wires both the
// cfg: select menu and cfg: buttons into the gateway event router.
func TestConfigRoutesRegistered(t *testing.T) {
	g := &Gateway{router: newEventRouter()}
	g.registerDefaultRoutes()
	if g.router.matchSelectMenu(configSectionCustomID) == nil {
		t.Error("cfg:section select menu route not registered")
	}
	if g.router.matchButton(configExportCustomID) == nil {
		t.Error("cfg:export button route not registered")
	}
	if g.router.matchButton("cfg:page:personas:1") == nil {
		t.Error("cfg:page button route not registered")
	}
}

// TestBuildConfigPersonasFullInstructionsAndAppearance verifies /campaign-config
// show renders 3 personas per page with full non-truncated instructions (up to
// maxConfigPersonaInstructionsRunes) and Appearance when configured (#102).
func TestBuildConfigPersonasFullInstructionsAndAppearance(t *testing.T) {
	longInstr := "Speak with razor-sharp wit and theatrical flair as the prime-time host of the Crawl's most-watched talk show. " +
		"Press guests about their darkest tactical choices, tease upcoming floor hazards, and never let a sponsor plug slip past without a wink to the cameras. " +
		"Keep every exchange punchy, memorable, and grounded in canon deeds."
	if len([]rune(longInstr)) <= maxConfigItemPreviewRunes {
		t.Fatalf("test fixture instructions (%d runes) must exceed old preview cap (%d)", len([]rune(longInstr)), maxConfigItemPreviewRunes)
	}
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Personas: map[string]campaignpack.Persona{
			"p1": {
				Name:         "Odette",
				Style:        "glamorous talk-show host",
				Instructions: longInstr,
				Appearance:   "Armored evening gown with gleaming crab-shell pauldrons.",
				Color:        0xec4899,
			},
			"p2": {
				Name:         "Mordecai",
				Style:        "weary game guide",
				Instructions: "Give blunt, survival-focused advice.",
			},
			"p3": {Name: "Third Host", Instructions: "Third persona on page 1."},
			"p4": {Name: "Fourth Host", Instructions: "First persona on page 2."},
		},
	}

	embed, _ := buildCampaignConfigSectionView("Dungeon Crawl", pack, configSectionPersonas, 0)
	assertEmbedWithinDiscordLimits(t, embed)
	if len(embed.Fields) != configPersonasPerPage {
		t.Fatalf("personas page 0 fields = %d, want %d", len(embed.Fields), configPersonasPerPage)
	}
	if embed.Footer == nil || embed.Footer.Text != "Schema v1 · Page 1/2" {
		t.Errorf("personas page 0 footer = %+v, want Page 1/2", embed.Footer)
	}
	p1Val := embed.Fields[0].Value
	if !strings.Contains(p1Val, longInstr) {
		t.Errorf("persona p1 instructions were truncated prematurely:\n%s", p1Val)
	}
	if !strings.Contains(p1Val, "Appearance: Armored evening gown with gleaming crab-shell pauldrons.") {
		t.Errorf("persona p1 missing Appearance line:\n%s", p1Val)
	}
	if strings.Contains(embed.Fields[1].Value, "Appearance:") {
		t.Errorf("persona p2 without Appearance should omit Appearance line:\n%s", embed.Fields[1].Value)
	}
}
