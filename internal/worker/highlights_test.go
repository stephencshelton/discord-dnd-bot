package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
)

type fakeHighlightsChatAI struct {
	content   string
	err       error
	calls     int
	lastModel string
	lastMax   int
	lastMsgs  []litellm.Message
}

func (f *fakeHighlightsChatAI) Chat(_ context.Context, model string, messages []litellm.Message, maxTokens int) (litellm.ChatResult, error) {
	f.calls++
	f.lastModel = model
	f.lastMax = maxTokens
	f.lastMsgs = messages
	if f.err != nil {
		return litellm.ChatResult{}, f.err
	}
	return litellm.ChatResult{Content: f.content}, nil
}

type fakeHighlightsImageAI struct {
	refBytes   []byte
	refErr     error
	textURL    string
	textB64    string
	textErr    error
	refCalls   int
	textCalls  int
	lastModel  string
	lastPrompt string
	lastRefs   []litellm.ReferenceImage
}

func (f *fakeHighlightsImageAI) GenerateImage(_ context.Context, model, prompt, _ string) (string, string, error) {
	f.textCalls++
	f.lastModel = model
	f.lastPrompt = prompt
	if f.textErr != nil {
		return "", "", f.textErr
	}
	return f.textURL, f.textB64, nil
}

func (f *fakeHighlightsImageAI) GenerateImageWithReferences(_ context.Context, model, prompt, _ string, refs []litellm.ReferenceImage) ([]byte, error) {
	f.refCalls++
	f.lastModel = model
	f.lastPrompt = prompt
	f.lastRefs = refs
	if f.refErr != nil {
		return nil, f.refErr
	}
	return f.refBytes, nil
}

type fakeHighlightsRosterStore struct {
	pcs      []db.PlayerCharacter
	entities []db.WorldEntity
}

func (f *fakeHighlightsRosterStore) ListPCs(_ context.Context, _ uuid.UUID) ([]db.PlayerCharacter, error) {
	return f.pcs, nil
}

func (f *fakeHighlightsRosterStore) ListAllWorldEntities(_ context.Context, _ uuid.UUID) ([]db.WorldEntity, error) {
	return f.entities, nil
}

type fakeHighlightsPortraitStore struct {
	portraits []db.ReferencePortrait
}

func (f *fakeHighlightsPortraitStore) ListReferencePortraits(_ context.Context, _ uuid.UUID) ([]db.ReferencePortrait, error) {
	return f.portraits, nil
}

type fakeHighlightsBlobReader struct {
	blobs map[string][]byte
}

func (f *fakeHighlightsBlobReader) Get(_ context.Context, key string) ([]byte, error) {
	b, ok := f.blobs[key]
	if !ok {
		return nil, errors.New("blob not found")
	}
	return b, nil
}

type fakeHighlightsClaimer struct {
	seen map[string]bool
}

func (f *fakeHighlightsClaimer) ClaimIdempotencyKey(_ context.Context, key string, _ time.Duration) (bool, error) {
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if f.seen[key] {
		return false, nil
	}
	f.seen[key] = true
	return true, nil
}

// TestBuildHighlightsEmbed verifies Keepsake Card rendering with and without an
// image attachment, with and without the downtime-refill footer, and safe
// clamping when descriptions or titles exceed Discord's hard embed limits.
func TestBuildHighlightsEmbed(t *testing.T) {
	res := &prompts.SessionHighlightsResult{
		EpisodeTitle: "The Siege of Glassbridge",
		TLDR:         "The party held the crystal bridge long enough for the refugees to escape.",
		Quotes: []prompts.HighlightQuote{
			{Speaker: "Borin", Quote: "None shall pass this span!", Context: "Bracing his tower shield"},
		},
		MVPs: []string{"Borin — held the choke point against three frost giants"},
	}

	withImg := buildHighlightsEmbed(res, true, true)
	if withImg.Title != "🎬 The Siege of Glassbridge" {
		t.Errorf("Title = %q, want %q", withImg.Title, "🎬 The Siege of Glassbridge")
	}
	if withImg.Image == nil || withImg.Image.URL != "attachment://climax.png" {
		t.Errorf("Image = %+v, want attachment://climax.png", withImg.Image)
	}
	if withImg.Footer == nil || withImg.Footer.Text != highlightsFooterDowntime {
		t.Errorf("Footer = %+v, want %q", withImg.Footer, highlightsFooterDowntime)
	}
	for _, want := range []string{"Quotes of the Night", "None shall pass this span!", "Borin", "MVPs & Moments"} {
		if !strings.Contains(withImg.Description, want) {
			t.Errorf("Description missing %q:\n%s", want, withImg.Description)
		}
	}

	noImg := buildHighlightsEmbed(res, false, false)
	if noImg.Image != nil {
		t.Errorf("expected nil Image when hasImage=false, got %+v", noImg.Image)
	}
	if noImg.Footer == nil || noImg.Footer.Text != highlightsFooterBase {
		t.Errorf("Footer = %+v, want %q", noImg.Footer, highlightsFooterBase)
	}

	// Oversized title and description must be safely clamped to Discord limits.
	huge := &prompts.SessionHighlightsResult{
		EpisodeTitle: strings.Repeat("LongTitle ", 50),
		TLDR:         strings.Repeat("Epic battle prose. ", 400),
	}
	clamped := buildHighlightsEmbed(huge, false, false)
	if n := utf8.RuneCountInString(clamped.Title); n > highlightsEmbedTitleLimit {
		t.Errorf("clamped Title len = %d runes, want <= %d", n, highlightsEmbedTitleLimit)
	}
	if n := utf8.RuneCountInString(clamped.Description); n > discordfmt.EmbedDescriptionLimit {
		t.Errorf("clamped Description len = %d runes, want <= %d", n, discordfmt.EmbedDescriptionLimit)
	}
}

// TestBoundHighlightsTranscript verifies that short transcripts pass through
// untouched and long multi-byte transcripts keep head + tail windows cleanly.
func TestBoundHighlightsTranscript(t *testing.T) {
	short := "Aria: Let's go!"
	if got := boundHighlightsTranscript(short, 100, 100); got != short {
		t.Errorf("short transcript altered: %q", got)
	}

	long := strings.Repeat("“Opening” — ", 30) + "MIDDLE_SECRET_TEXT" + strings.Repeat(" “Ending” — ", 30)
	got := boundHighlightsTranscript(long, 40, 50)
	if !utf8.ValidString(got) {
		t.Fatal("bounded transcript contains invalid UTF-8")
	}
	if strings.Contains(got, "MIDDLE_SECRET_TEXT") {
		t.Error("expected middle of long transcript to be omitted")
	}
	if !strings.Contains(got, "omitted for brevity") {
		t.Errorf("expected omission marker in bounded transcript: %q", got)
	}
}

// TestPostSessionHighlightsKeepsakeHappyPathWithPortraits exercises the full
// Keepsake Card pipeline: LLM JSON parsing, campaign ArtStyle + stored S3
// portrait matching, multimodal image generation, and posting the embed with
// the climax.png attachment and downtime footer.
func TestPostSessionHighlightsKeepsakeHappyPathWithPortraits(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	campCfg := json.RawMessage(`{"version":1,"prompts":{"art_style":"gritty oil painting"}}`)
	camp := &db.Campaign{
		ID:     campID,
		Name:   "Shattered Isles",
		System: "D&D 5e",
		Config: campCfg,
	}

	chatAI := &fakeHighlightsChatAI{
		content: "```json\n" + `{
			"episode_title": "Crown of Ash",
			"tldr": "Aria and Borin shattered the cinder altar.",
			"quotes": [
				{"speaker": "Aria", "quote": "Catch!", "context": "Tossing the ember core"}
			],
			"mvps": ["Aria — crit-sniped the altar crystal"],
			"climax_characters": ["Aria", "Borin"],
			"climax_art_prompt": "Aria leaps over molten cracks while Borin shields her from falling ash."
		}` + "\n```",
	}

	wantPNG := []byte("\x89PNG\r\n\x1a\nfake-climax-image")
	imageAI := &fakeHighlightsImageAI{refBytes: wantPNG}

	rosterSt := &fakeHighlightsRosterStore{
		pcs: []db.PlayerCharacter{
			{ID: uuid.New(), CampaignID: campID, Name: "Aria", Race: "Elf", Class: "Rogue", Notes: "silver cloak"},
			{ID: uuid.New(), CampaignID: campID, Name: "Borin", Race: "Dwarf", Class: "Cleric", Notes: "braided beard"},
		},
	}
	portraitSt := &fakeHighlightsPortraitStore{
		portraits: []db.ReferencePortrait{
			{CampaignID: campID, SubjectKind: db.PortraitKindCharacter, SubjectKey: "aria", SubjectName: "Aria", StorageKey: "portraits/aria.png", ContentType: "image/png"},
			{CampaignID: campID, SubjectKind: db.PortraitKindCharacter, SubjectKey: "borin", SubjectName: "Borin", StorageKey: "portraits/borin.png", ContentType: "image/png"},
		},
	}
	blobs := &fakeHighlightsBlobReader{
		blobs: map[string][]byte{
			"portraits/aria.png":  []byte("aria-bytes"),
			"portraits/borin.png": []byte("borin-bytes"),
		},
	}

	var sent []discord.MessageCreate
	var sentChannel string
	w := &Worker{log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	w.postSessionHighlightsKeepsakeWithDeps(context.Background(), highlightsDeps{
		chatAI:        chatAI,
		imageAI:       imageAI,
		rosterStore:   rosterSt,
		portraitStore: portraitSt,
		blobs:         blobs,
		claimer:       &fakeHighlightsClaimer{},
		sendFn: func(channelID string, m discord.MessageCreate) error {
			sentChannel = channelID
			sent = append(sent, m)
			return nil
		},
		notesModel:  "notes-model",
		notesTokens: 6000,
		imageModel:  "dnd-image",
	}, highlightsRequest{
		sessionID:        sessID,
		channelID:        "123456",
		camp:             camp,
		notes:            "## Recap\nAria and Borin shattered the cinder altar.",
		transcript:       "=== Aria ===\nCatch!",
		downtimeRefilled: true,
	})

	if chatAI.calls != 1 || chatAI.lastModel != "notes-model" || chatAI.lastMax != 6000 {
		t.Fatalf("unexpected chatAI call: calls=%d model=%q max=%d", chatAI.calls, chatAI.lastModel, chatAI.lastMax)
	}
	if imageAI.refCalls != 1 {
		t.Fatalf("expected 1 multimodal GenerateImageWithReferences call, got %d (textCalls=%d)", imageAI.refCalls, imageAI.textCalls)
	}
	if len(imageAI.lastRefs) != 2 {
		t.Fatalf("expected 2 reference portraits attached, got %d", len(imageAI.lastRefs))
	}
	if !strings.Contains(imageAI.lastPrompt, "gritty oil painting") {
		t.Errorf("expected campaign ArtStyle in image prompt:\n%s", imageAI.lastPrompt)
	}
	if !strings.Contains(imageAI.lastPrompt, "Reference portraits attached in order for: Aria, Borin.") {
		t.Errorf("expected ordered portrait reference note in image prompt:\n%s", imageAI.lastPrompt)
	}

	if sentChannel != "123456" || len(sent) != 1 {
		t.Fatalf("expected 1 message sent to channel 123456, got channel=%q count=%d", sentChannel, len(sent))
	}
	msg := sent[0]
	if len(msg.Embeds) != 1 {
		t.Fatalf("expected 1 embed, got %d", len(msg.Embeds))
	}
	if msg.Embeds[0].Title != "🎬 Crown of Ash" {
		t.Errorf("embed Title = %q, want %q", msg.Embeds[0].Title, "🎬 Crown of Ash")
	}
	if msg.Embeds[0].Image == nil || msg.Embeds[0].Image.URL != "attachment://climax.png" {
		t.Errorf("embed Image = %+v, want attachment://climax.png", msg.Embeds[0].Image)
	}
	if msg.Embeds[0].Footer == nil || msg.Embeds[0].Footer.Text != highlightsFooterDowntime {
		t.Errorf("embed Footer = %+v, want downtime refill footer", msg.Embeds[0].Footer)
	}
	if len(msg.Files) != 1 || msg.Files[0].Name != "climax.png" {
		t.Fatalf("expected 1 climax.png attachment, got %+v", msg.Files)
	}
	gotBytes, err := io.ReadAll(msg.Files[0].Reader)
	if err != nil {
		t.Fatalf("read attached file: %v", err)
	}
	if !bytes.Equal(gotBytes, wantPNG) {
		t.Errorf("attached PNG bytes mismatch: got %q, want %q", gotBytes, wantPNG)
	}
}

// TestPostSessionHighlightsKeepsakeImageFailurePostsTextOnly verifies that an
// image generation failure logs a warning and still posts the text Keepsake
// Card cleanly without an image attachment.
func TestPostSessionHighlightsKeepsakeImageFailurePostsTextOnly(t *testing.T) {
	var logBuf bytes.Buffer
	w := &Worker{log: slog.New(slog.NewTextHandler(&logBuf, nil))}

	chatAI := &fakeHighlightsChatAI{
		content: `{
			"episode_title": "Quiet Harbor",
			"tldr": "The crew negotiated safe passage.",
			"quotes": [{"speaker": "Lyra", "quote": "Double the coin.", "context": "Bargaining at midnight"}],
			"mvps": ["Lyra — talked down the harbor master"],
			"climax_characters": ["Lyra"],
			"climax_art_prompt": "Lyra stands on a foggy pier under lantern light."
		}`,
	}
	imageAI := &fakeHighlightsImageAI{
		refErr:  errors.New("multimodal unsupported"),
		textErr: errors.New("image backend 503"),
	}

	var sent []discord.MessageCreate
	w.postSessionHighlightsKeepsakeWithDeps(context.Background(), highlightsDeps{
		chatAI:      chatAI,
		imageAI:     imageAI,
		sendFn:      func(_ string, m discord.MessageCreate) error { sent = append(sent, m); return nil },
		notesModel:  "notes-model",
		notesTokens: 6000,
		imageModel:  "dnd-image",
	}, highlightsRequest{
		sessionID: uuid.New(),
		channelID: "999",
		notes:     "## Recap\nHarbor deal.",
	})

	if len(sent) != 1 {
		t.Fatalf("expected text-only Keepsake Card to still post, got %d messages", len(sent))
	}
	if sent[0].Embeds[0].Image != nil {
		t.Errorf("expected nil embed Image after image failure, got %+v", sent[0].Embeds[0].Image)
	}
	if len(sent[0].Files) != 0 {
		t.Errorf("expected no file attachments after image failure, got %d", len(sent[0].Files))
	}
	if !strings.Contains(logBuf.String(), "climax illustration failed") {
		t.Errorf("expected warning log for image failure, got:\n%s", logBuf.String())
	}
}

// TestPostSessionHighlightsKeepsakeChatFailureIsIsolated verifies that a
// highlights LLM error or malformed JSON logs a warning and returns cleanly
// without calling image generation or posting a broken embed, keeping full
// Session Notes 100% unaffected.
func TestPostSessionHighlightsKeepsakeChatFailureIsIsolated(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chatAI *fakeHighlightsChatAI
	}{
		{"llm_error", &fakeHighlightsChatAI{err: errors.New("litellm timeout")}},
		{"invalid_json", &fakeHighlightsChatAI{content: "not valid json at all"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			w := &Worker{log: slog.New(slog.NewTextHandler(&logBuf, nil))}
			imageAI := &fakeHighlightsImageAI{refBytes: []byte("unused")}
			posted := false

			w.postSessionHighlightsKeepsakeWithDeps(context.Background(), highlightsDeps{
				chatAI:      tc.chatAI,
				imageAI:     imageAI,
				sendFn:      func(_ string, _ discord.MessageCreate) error { posted = true; return nil },
				notesModel:  "notes-model",
				notesTokens: 6000,
				imageModel:  "dnd-image",
			}, highlightsRequest{
				sessionID: uuid.New(),
				channelID: "999",
				notes:     "## Recap\nSome notes.",
			})

			if posted {
				t.Error("expected no Discord message to be posted on highlights failure")
			}
			if imageAI.refCalls != 0 || imageAI.textCalls != 0 {
				t.Errorf("expected imageAI not to be called on highlights failure (ref=%d text=%d)", imageAI.refCalls, imageAI.textCalls)
			}
			if logBuf.Len() == 0 {
				t.Error("expected a structured warning log on highlights failure")
			}
		})
	}
}

// TestPostSessionHighlightsKeepsakeIdempotencyDeduplicates verifies that a
// retry for the same session ID does not double-post the Keepsake Card.
func TestPostSessionHighlightsKeepsakeIdempotencyDeduplicates(t *testing.T) {
	w := &Worker{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	chatAI := &fakeHighlightsChatAI{
		content: `{"episode_title":"Once Only","tldr":"Short recap."}`,
	}
	claimer := &fakeHighlightsClaimer{}
	posts := 0
	deps := highlightsDeps{
		chatAI:      chatAI,
		claimer:     claimer,
		sendFn:      func(_ string, _ discord.MessageCreate) error { posts++; return nil },
		notesModel:  "notes-model",
		notesTokens: 6000,
	}
	req := highlightsRequest{
		sessionID: uuid.New(),
		channelID: "777",
		notes:     "## Recap\nShort.",
	}

	w.postSessionHighlightsKeepsakeWithDeps(context.Background(), deps, req)
	w.postSessionHighlightsKeepsakeWithDeps(context.Background(), deps, req)

	if posts != 1 {
		t.Fatalf("expected exactly 1 Keepsake Card post across retries, got %d", posts)
	}
	if chatAI.calls != 1 {
		t.Fatalf("expected exactly 1 highlights LLM call across retries, got %d", chatAI.calls)
	}
}
