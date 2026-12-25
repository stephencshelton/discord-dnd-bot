package worker

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

const (
	// highlightsTranscriptHeadRunes bounds the opening transcript window passed
	// to the highlights LLM so early banter and cold-open quotes stay visible
	// without blowing the prompt window on a multi-hour recording.
	highlightsTranscriptHeadRunes = 6000

	// highlightsTranscriptTailRunes bounds the closing transcript window passed
	// to the highlights LLM. Sized larger than the head because climaxes and
	// decisive table quotes most often land in the final act.
	highlightsTranscriptTailRunes = 10000

	// highlightsIdempotencyTTL bounds how long the per-session Keepsake Card
	// deduplication key stays reserved in Redis so at-least-once job retries
	// never double-post the card into #notes.
	highlightsIdempotencyTTL = 72 * time.Hour

	// highlightsEmbedTitleLimit is Discord's hard 256-character cap on embed
	// titles; clamping prevents HTTP 50035 rejections on verbose titles.
	highlightsEmbedTitleLimit = 256

	// highlightsEmbedColor is the warm gold accent for post-session Keepsake
	// Cards so they visually anchor the top of #notes.
	highlightsEmbedColor = 0xD4AF37

	// highlightsClimaxFilename is the Discord attachment filename referenced by
	// attachment://climax.png inside the Keepsake Card embed.
	highlightsClimaxFilename = "climax.png"

	// highlightsFooterBase is the default footer on the Keepsake Card.
	highlightsFooterBase = "Session Highlights"

	// highlightsFooterDowntime appends the between-session downtime reminder
	// when the campaign's configured downtime_budget refilled after this session.
	highlightsFooterDowntime = "Session Highlights · ⏳ Downtime actions refilled — open /copilot between sessions."
)

// highlightsChatClient is the narrow slice of *litellm.Client needed to
// generate the post-session highlights JSON payload.
type highlightsChatClient interface {
	Chat(ctx context.Context, model string, messages []litellm.Message, maxTokens int) (litellm.ChatResult, error)
}

// highlightsIdempotencyClaimer is the narrow slice of *queue.Queue needed to
// guard against double-posting the Keepsake Card on at-least-once retries.
type highlightsIdempotencyClaimer interface {
	ClaimIdempotencyKey(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

func highlightsChatOrNil(ai *litellm.Client) highlightsChatClient {
	if ai == nil {
		return nil
	}
	return ai
}

func highlightsImageOrNil(ai *litellm.Client) artImageGenerator {
	if ai == nil {
		return nil
	}
	return ai
}

func highlightsRosterStoreOrNil(s *db.Store) rosterStore {
	if s == nil {
		return nil
	}
	return s
}

func highlightsClaimerOrNil(q *queue.Queue) highlightsIdempotencyClaimer {
	if q == nil {
		return nil
	}
	return q
}

// highlightsDeps bundles the narrow dependencies for building and posting a
// post-session Highlights Keepsake Card so pure-Go unit tests can exercise the
// full pipeline without live Postgres, Redis, S3, LiteLLM, or Discord.
type highlightsDeps struct {
	chatAI        highlightsChatClient
	imageAI       artImageGenerator
	rosterStore   rosterStore
	portraitStore artPortraitStore
	blobs         artBlobReader
	claimer       highlightsIdempotencyClaimer
	sendFn        func(channelID string, m discord.MessageCreate) error
	notesModel    string
	notesTokens   int
	imageModel    string
}

// highlightsRequest carries the session data needed to generate and post the
// post-session Keepsake Card.
type highlightsRequest struct {
	sessionID        uuid.UUID
	channelID        string
	camp             *db.Campaign
	tuning           campaignpack.PromptTuning
	roster           campaignRoster
	notes            string
	transcript       string
	downtimeRefilled bool
}

// postSessionHighlightsKeepsake generates and posts the visual post-session
// Highlights Keepsake Card (with optional multimodal Climax Illustration) into
// channelID right before the full session notes are posted.
//
// It is 100% failure-isolated: any error in LLM generation, JSON parsing,
// portrait loading, image generation, or Discord posting logs a structured
// warning and returns cleanly so the full session notes always post and
// transcribe_session never fails or retries because of highlights or art.
func (w *Worker) postSessionHighlightsKeepsake(
	ctx context.Context,
	sessionID uuid.UUID,
	channelID string,
	camp *db.Campaign,
	tuning campaignpack.PromptTuning,
	roster campaignRoster,
	notes, transcript string,
	downtimeRefilled bool,
) {
	notesModel := ""
	notesTokens := 0
	imageModel := ""
	if w.cfg != nil {
		notesModel = w.cfg.LiteLLM.Notes()
		notesTokens = w.cfg.LiteLLM.NotesTokens()
		imageModel = strings.TrimSpace(w.cfg.LiteLLM.ImageModel)
	}
	w.postSessionHighlightsKeepsakeWithDeps(ctx, highlightsDeps{
		chatAI:        highlightsChatOrNil(w.ai),
		imageAI:       highlightsImageOrNil(w.ai),
		rosterStore:   highlightsRosterStoreOrNil(w.store),
		portraitStore: artPortraitStoreOrNil(w.store),
		blobs:         artBlobReaderOrNil(w.storage),
		claimer:       highlightsClaimerOrNil(w.queue),
		sendFn:        w.sendMessage,
		notesModel:    notesModel,
		notesTokens:   notesTokens,
		imageModel:    imageModel,
	}, highlightsRequest{
		sessionID:        sessionID,
		channelID:        channelID,
		camp:             camp,
		tuning:           tuning,
		roster:           roster,
		notes:            notes,
		transcript:       transcript,
		downtimeRefilled: downtimeRefilled,
	})
}

func (w *Worker) postSessionHighlightsKeepsakeWithDeps(ctx context.Context, deps highlightsDeps, req highlightsRequest) {
	log := logging.FromContext(ctx, w.log)
	if strings.TrimSpace(req.channelID) == "" {
		log.Warn("skip post-session highlights keepsake: empty notes channel", "session", req.sessionID)
		return
	}
	if deps.chatAI == nil || deps.sendFn == nil {
		log.Warn("skip post-session highlights keepsake: chat or discord client unavailable", "session", req.sessionID)
		return
	}

	// Best-effort idempotency guard so an at-least-once retry of a completed
	// transcribe_session job never double-posts the Keepsake Card.
	if deps.claimer != nil && req.sessionID != uuid.Nil {
		idemKey := fmt.Sprintf("session:%s:highlights_keepsake", req.sessionID)
		claimed, err := deps.claimer.ClaimIdempotencyKey(ctx, idemKey, highlightsIdempotencyTTL)
		if err != nil {
			log.Warn("claim post-session highlights idempotency key failed; proceeding best-effort",
				"session", req.sessionID, "err", err)
		} else if !claimed {
			log.Info("post-session highlights keepsake already posted; skipping duplicate delivery",
				"session", req.sessionID)
			return
		}
	}

	res, climaxImg, ok := w.buildSessionHighlightsKeepsake(ctx, deps, req)
	if !ok {
		return
	}

	embed := buildHighlightsEmbed(res, len(climaxImg) > 0, req.downtimeRefilled)
	msg := discord.MessageCreate{
		Embeds: []discord.Embed{embed},
	}
	if len(climaxImg) > 0 {
		msg.Files = []*discord.File{
			discord.NewFile(highlightsClimaxFilename, "", bytes.NewReader(climaxImg)),
		}
	}
	if err := deps.sendFn(req.channelID, msg); err != nil {
		log.Warn("post session highlights keepsake card failed; continuing with full notes",
			"session", req.sessionID, "channel", req.channelID, "err", err)
	}
}

// buildSessionHighlightsKeepsake runs the structured highlights LLM pass and,
// when an image model is available and the model produced a climax prompt,
// generates the best-effort multimodal Climax Illustration. Any failure is
// logged as a structured warning; returns ok=false only when the text Keepsake
// Card itself could not be produced.
func (w *Worker) buildSessionHighlightsKeepsake(
	ctx context.Context,
	deps highlightsDeps,
	req highlightsRequest,
) (*prompts.SessionHighlightsResult, []byte, bool) {
	log := logging.FromContext(ctx, w.log)
	if deps.chatAI == nil {
		return nil, nil, false
	}

	campName, campSystem := "", ""
	var campCtx prompts.CampaignContext
	if req.camp != nil {
		campName = req.camp.Name
		campSystem = req.camp.System
		campCtx = loadCampaignContext(ctx, deps.rosterStore, req.camp, log)
	}

	boundedTx := boundHighlightsTranscript(req.transcript, highlightsTranscriptHeadRunes, highlightsTranscriptTailRunes)
	sysPrompt := prompts.ApplyTuning(prompts.SessionHighlightsSystem, req.tuning.VoiceStyle, req.tuning.NotesFocus)
	userPrompt := prompts.SessionHighlightsUser(prompts.SessionHighlightsInput{
		CampaignName:    campName,
		System:          campSystem,
		SessionNotes:    req.notes,
		Transcript:      boundedTx,
		Characters:      req.roster.characters,
		KnownEntities:   req.roster.entities,
		CampaignContext: campCtx,
	})

	chatRes, err := deps.chatAI.Chat(ctx, deps.notesModel, []litellm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userPrompt},
	}, deps.notesTokens)
	if err != nil {
		metrics.AIRequests.WithLabelValues("chat", "error").Inc()
		log.Warn("generate post-session highlights failed; skipping keepsake card",
			"session", req.sessionID, "err", err)
		return nil, nil, false
	}
	metrics.AIRequests.WithLabelValues("chat", "ok").Inc()

	parsed, err := prompts.ParseSessionHighlights(chatRes.Content)
	if err != nil {
		log.Warn("parse post-session highlights JSON failed; skipping keepsake card",
			"session", req.sessionID, "err", err)
		return nil, nil, false
	}

	var climaxImg []byte
	if deps.imageAI != nil && strings.TrimSpace(deps.imageModel) != "" && strings.TrimSpace(parsed.ClimaxArtPrompt) != "" {
		matchPrompt := buildHighlightsPortraitMatchPrompt(parsed.ClimaxCharacters, parsed.ClimaxArtPrompt)
		artStyle := ""
		var subjects []prompts.ArtSubjectReference
		var refs []litellm.ReferenceImage
		var refNames []string
		if req.camp != nil {
			artStyle, subjects = loadArtCampaignContext(ctx, deps.rosterStore, req.camp, matchPrompt, log)
			refs, refNames = loadArtReferenceImages(ctx, deps.portraitStore, deps.blobs, req.camp.ID, matchPrompt, subjects, log)
		}

		imgBytes, imgErr := w.generateArtImage(
			ctx,
			deps.imageAI,
			deps.imageModel,
			campSystem,
			parsed.ClimaxArtPrompt,
			artStyle,
			subjects,
			refs,
			refNames,
			log,
		)
		if imgErr != nil {
			metrics.AIRequests.WithLabelValues("image", "error").Inc()
			log.Warn("generate post-session climax illustration failed; posting text keepsake card without image",
				"session", req.sessionID, "refs", len(refs), "err", imgErr)
		} else if len(imgBytes) > 0 {
			metrics.AIRequests.WithLabelValues("image", "ok").Inc()
			climaxImg = imgBytes
		}
	}

	return parsed, climaxImg, true
}

// buildHighlightsPortraitMatchPrompt combines the selected climax character
// names with the climax art prompt so loadArtCampaignContext and
// loadArtReferenceImages deterministically match every featured character's
// stored reference portrait even if the art prompt uses a short alias.
func buildHighlightsPortraitMatchPrompt(climaxChars []string, artPrompt string) string {
	artPrompt = strings.TrimSpace(artPrompt)
	if len(climaxChars) == 0 {
		return artPrompt
	}
	return strings.Join(climaxChars, ", ") + ": " + artPrompt
}

// boundHighlightsTranscript returns transcript unchanged when it fits within
// headRunes+tailRunes; otherwise it keeps the opening and closing rune windows
// with an explicit omission marker in the middle so long recordings stay within
// the chat prompt budget without splitting multi-byte UTF-8 runes.
func boundHighlightsTranscript(transcript string, headRunes, tailRunes int) string {
	trimmed := strings.TrimSpace(transcript)
	if trimmed == "" || headRunes <= 0 || tailRunes <= 0 {
		return trimmed
	}
	r := []rune(trimmed)
	if len(r) <= headRunes+tailRunes {
		return trimmed
	}
	head := strings.TrimSpace(string(r[:headRunes]))
	tail := strings.TrimSpace(string(r[len(r)-tailRunes:]))
	return head + "\n\n[... middle of transcript omitted for brevity ...]\n\n" + tail
}

// buildHighlightsEmbed renders a parsed SessionHighlightsResult into a rich
// Discord Keepsake Card embed, safely clamping title and description within
// Discord's hard limits so posting never fails with HTTP 50035.
func buildHighlightsEmbed(res *prompts.SessionHighlightsResult, hasImage, downtimeRefilled bool) discord.Embed {
	titleText := "Session Highlights"
	if res != nil && strings.TrimSpace(res.EpisodeTitle) != "" {
		titleText = strings.TrimSpace(res.EpisodeTitle)
	}
	title := discordfmt.Truncate("🎬 "+titleText, highlightsEmbedTitleLimit)

	var sections []string
	if res != nil {
		if tldr := strings.TrimSpace(res.TLDR); tldr != "" {
			sections = append(sections, tldr)
		}
		if len(res.Quotes) > 0 {
			var qb strings.Builder
			qb.WriteString("💬 **Quotes of the Night**")
			for _, q := range res.Quotes {
				quote := strings.TrimSpace(q.Quote)
				if quote == "" {
					continue
				}
				speaker := strings.TrimSpace(q.Speaker)
				ctxNote := strings.TrimSpace(q.Context)
				qb.WriteString("\n> \"")
				qb.WriteString(quote)
				qb.WriteByte('"')
				switch {
				case speaker != "" && ctxNote != "":
					qb.WriteString("\n> — **")
					qb.WriteString(speaker)
					qb.WriteString("** *(")
					qb.WriteString(ctxNote)
					qb.WriteString(")*")
				case speaker != "":
					qb.WriteString("\n> — **")
					qb.WriteString(speaker)
					qb.WriteString("**")
				case ctxNote != "":
					qb.WriteString(" *(")
					qb.WriteString(ctxNote)
					qb.WriteString(")*")
				}
			}
			sections = append(sections, qb.String())
		}
		if len(res.MVPs) > 0 {
			var mb strings.Builder
			mb.WriteString("🏆 **MVPs & Moments**")
			for _, mvp := range res.MVPs {
				mvp = strings.TrimSpace(mvp)
				if mvp == "" {
					continue
				}
				mb.WriteString("\n- ")
				mb.WriteString(mvp)
			}
			sections = append(sections, mb.String())
		}
	}

	desc := discordfmt.Truncate(strings.Join(sections, "\n\n"), discordfmt.EmbedDescriptionLimit)

	footerText := highlightsFooterBase
	if downtimeRefilled {
		footerText = highlightsFooterDowntime
	}

	embed := discord.Embed{
		Title:       title,
		Description: desc,
		Color:       highlightsEmbedColor,
		Footer:      &discord.EmbedFooter{Text: footerText},
	}
	if hasImage {
		embed.Image = &discord.EmbedResource{
			URL: "attachment://" + highlightsClimaxFilename,
		}
	}
	return embed
}
