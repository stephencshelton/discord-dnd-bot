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
	for _, want := range []string{"show", "import", "toggle-module", "set-approval"} {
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

// TestBuildCampaignConfigEmbedStructuredFieldsAndLimits verifies
// /campaign-config show renders an indigo embed with all 7 expected structured
// fields and stays strictly inside Discord's 1024-char field and 6000-char
// total caps even on large packs.
func TestBuildCampaignConfigEmbedStructuredFieldsAndLimits(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"catalog": true, "events": false},
		Channels: campaignpack.ChannelBindings{
			BroadcastChannelID: "111",
			DowntimeChannelID:  "222",
			AuditLogChannelID:  "333",
		},
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{"catalog_order": campaignpack.ApprovalModeDMReview},
		Personas:         map[string]campaignpack.Persona{"herald": {Name: "Town Crier", Style: "booming"}},
		Formulas:         map[string]string{"craft_dc": "10 + level"},
		Prompts:          &campaignpack.PromptTuning{VoiceStyle: "Noir tone."},
		Broadcast:        &campaignpack.BroadcastSpec{ScheduleIntervalHours: 24, Title: "Gazette"},
	}

	embed := buildCampaignConfigEmbed("Kyonin", pack)
	if embed.Color != colorIndigo {
		t.Errorf("campaign config embed color = 0x%x, want 0x%x", embed.Color, colorIndigo)
	}
	assertEmbedWithinDiscordLimits(t, embed)

	gotFields := map[string]string{}
	for _, f := range embed.Fields {
		gotFields[f.Name] = f.Value
	}
	for _, wantName := range []string{"Modules", "Channel Bindings", "Approval Policies", "Personas", "Formulas", "Prompts", "Broadcast"} {
		if _, ok := gotFields[wantName]; !ok {
			t.Errorf("campaign config embed missing field %q", wantName)
		}
	}

	// Stress test with oversized formulas and personas.
	big := &campaignpack.Pack{
		Version:  campaignpack.SupportedVersion,
		Formulas: make(map[string]string, 40),
		Personas: make(map[string]campaignpack.Persona, 40),
	}
	for i := 0; i < 40; i++ {
		big.Formulas[strings.Repeat("f", 20)+string(rune('a'+i%26))+string(rune('0'+i/26))] = strings.Repeat("1d20 + ", 10) + "5"
		big.Personas[strings.Repeat("p", 20)+string(rune('a'+i%26))+string(rune('0'+i/26))] = campaignpack.Persona{
			Name:  "Persona " + strings.Repeat("X", 40),
			Style: strings.Repeat("dramatic ", 15),
		}
	}
	assertEmbedWithinDiscordLimits(t, buildCampaignConfigEmbed("Kyonin", big))
}
