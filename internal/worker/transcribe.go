package worker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/audio"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
)

// handleTranscribeSession downloads the recorded audio, transcribes it, writes
// session notes with the chat model, persists both, and posts the notes to the
// guild's configured notes channel.
//
// lastAttempt is true when the worker will NOT retry this job again if it fails
// (retries exhausted). Transient failures only surface a user-visible "failed"
// message on the last attempt, so an intermittent LiteLLM/storage blip that
// succeeds on retry stays invisible to players. Failures that can never succeed
// on retry are wrapped with queue.Permanent so the worker drops them at once.
func (w *Worker) handleTranscribeSession(ctx context.Context, raw json.RawMessage, lastAttempt bool) error {
	p, err := unmarshal[queue.TranscribeSessionPayload](raw)
	if err != nil {
		return queue.Permanent(fmt.Errorf("decode payload: %w", err))
	}
	sessionID, err := uuid.Parse(p.SessionID)
	if err != nil {
		return queue.Permanent(fmt.Errorf("parse session id: %w", err))
	}

	sess, err := w.store.GetSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("load session: %w", err)
	}

	// Build a userID -> display name map so per-user tracks can be labeled with
	// the speaker's name in the transcript.
	names := map[string]string{}
	if parts, perr := w.store.ListParticipants(ctx, sessionID); perr == nil {
		for _, part := range parts {
			if part.DisplayName != "" {
				names[part.UserID] = part.DisplayName
			}
		}
	}

	// Load the campaign and its canonical names BEFORE transcribing, so the same
	// roster steers Whisper's spelling and then corrects the notes.
	camp, cerr := w.store.GetCampaign(ctx, sess.CampaignID)
	campName, campSystem, campPremise := "", "", ""
	var tuning campaignpack.PromptTuning
	if cerr == nil {
		campName, campSystem, campPremise = camp.Name, camp.System, camp.Premise
		tuning = campaignPromptTuning(camp, logging.FromContext(ctx, w.log))
	}
	roster := w.loadRoster(ctx, sess.CampaignID, names)

	// Reassemble + transcribe the recording from the per-user PCM checkpoint
	// chunks the gateway wrote (sessions/<guild>/<session>/chunks/<userID>/
	// chunk-NNNNNN.pcm). To keep worker memory bounded regardless of session
	// length or speaker count, this STREAMS each speaker's chunks through a
	// bounded segment buffer — it never holds a whole track (let alone all
	// tracks) in RAM, which is what OOM-killed the worker.
	transcript, hadAudio, err := w.transcribeSession(ctx, sess, names, roster.vocabulary)
	if err != nil {
		metrics.AIRequests.WithLabelValues("transcribe", "error").Inc()
		// Transcription/storage failures are usually transient — only tell the
		// players it failed once we've stopped retrying.
		if lastAttempt {
			w.markFailed(ctx, sessionID, p.GuildID, sess.CampaignID, "Transcription failed. Please try again later.")
		}
		return fmt.Errorf("transcribe: %w", err)
	}
	if !hadAudio {
		// No audio ever made it to storage — retrying can't conjure it.
		w.markFailed(ctx, sessionID, p.GuildID, sess.CampaignID, "No audio was captured for that session.")
		return queue.Permanent(fmt.Errorf("session %s has no audio", sessionID))
	}
	if strings.TrimSpace(transcript) == "" {
		// The recording had no speech — a retry produces the same empty result.
		w.markFailed(ctx, sessionID, p.GuildID, sess.CampaignID, "The recording had no discernible speech to transcribe.")
		return queue.Permanent(fmt.Errorf("session %s produced an empty transcript", sessionID))
	}
	metrics.AIRequests.WithLabelValues("transcribe", "ok").Inc()

	// 3) Summarize the transcript into structured session notes.
	// Gather concrete session metadata so the notes know *when* the session
	// happened and *who* was in the call, rather than inferring it.
	sessionDate := sess.StartedAt.UTC().Format("Monday, 2 January 2006 15:04 MST")
	var participantNames []string
	for _, n := range names {
		participantNames = append(participantNames, n)
	}
	sort.Strings(participantNames)

	notes, err := w.chatComplete(ctx, "notes", w.cfg.LiteLLM.Notes(), []litellm.Message{
		{Role: "system", Content: prompts.ApplyTuning(prompts.SessionNotesSystem, tuning.VoiceStyle, tuning.NotesFocus)},
		{Role: "user", Content: prompts.SessionNotesUser(campName, campSystem, campPremise, sessionDate, participantNames, roster.characters, roster.entities, transcript)},
	}, w.cfg.LiteLLM.NotesTokens())
	if err != nil {
		metrics.AIRequests.WithLabelValues("chat", "error").Inc()
		// A chat failure is usually transient. Keep the transcript either way so
		// nothing is lost, but only mark the session failed / notify players once
		// retries are exhausted — a retry may well produce the notes. Saving the
		// transcript with status "processing" lets a retry re-run summarization.
		if lastAttempt {
			_ = w.store.SetSessionResult(ctx, sessionID, transcript, "", "failed")
			w.notify(p.GuildID, sess.VoiceChannelID, "I transcribed the session but couldn't write the notes. Your transcript is saved.")
		} else {
			_ = w.store.SetSessionResult(ctx, sessionID, transcript, "", "processing")
		}
		return fmt.Errorf("summarize: %w", err)
	}
	metrics.AIRequests.WithLabelValues("chat", "ok").Inc()

	// 4) Persist results (status "complete" so recaps can find these notes).
	// Snapshot whether this session already had completed notes prior to this
	// attempt so an at-least-once retry never double-posts the Keepsake Card.
	alreadyCompleted := sess.Status == "complete" || strings.TrimSpace(sess.Notes) != ""
	if err := w.store.SetSessionResult(ctx, sessionID, transcript, notes, "complete"); err != nil {
		return fmt.Errorf("save result: %w", err)
	}

	// 4a) Best-effort, idempotent post-session downtime budget refill and
	// weighted event invite roll for all campaign PCs when configured in the
	// campaign pack. Keyed by session ID so retries never double-refill or
	// duplicate invites, and strictly non-fatal so an error here never fails
	// an already-completed session.
	var loadedCamp *db.Campaign
	downtimeRefilled := false
	if cerr == nil && camp != nil {
		loadedCamp = camp
		log := logging.FromContext(ctx, w.log)
		downtimeRefilled = refillDowntimeBudgets(ctx, w.store, camp, sessionID, log) > 0
		rollPostSessionInvites(ctx, w.store, camp, sessionID, notes, nil, log)
	}

	// 4b) Embed the full transcript for grounded /ask retrieval. The transcript
	// (not the summarized notes) is indexed so /ask can surface details that the
	// lossy summary may have dropped. Best-effort: a failure here must not fail
	// the session (the notes are already saved and posted).
	if err := w.embedSessionNotes(ctx, sessionID, sess.CampaignID, transcript); err != nil {
		metrics.AIRequests.WithLabelValues("embed", "error").Inc()
		w.log.Warn("embed session transcript", "session", sessionID, "err", err)
	} else {
		metrics.AIRequests.WithLabelValues("embed", "ok").Inc()
	}

	// 5) Post the visual Highlights Keepsake Card (best-effort, failure-isolated)
	// followed by the full session notes to the campaign's notes channel (falling
	// back to the guild's notes channel, then the voice channel the session was
	// recorded in).
	channelID := w.notesChannel(ctx, p.GuildID, sess.CampaignID, sess.VoiceChannelID)
	if !alreadyCompleted {
		w.postSessionHighlightsKeepsake(ctx, sessionID, channelID, loadedCamp, tuning, roster, notes, transcript, downtimeRefilled)
	}
	w.postNotes(channelID, campName, notes)

	// 6) Kick off campaign-state extraction as a SEPARATE job so it never
	// blocks or fails this (already successful) transcription: the transcript
	// and notes are saved and posted regardless. A failure to enqueue is logged
	// but not fatal for the same reason. The extract job proposes world-state
	// changes for the DM to review via /review-session.
	if err := w.queue.Enqueue(ctx, queue.JobExtractState, queue.ExtractStatePayload{
		SessionID: sessionID.String(),
		GuildID:   p.GuildID,
		Notify:    true,
	}); err != nil {
		w.log.Warn("enqueue state extraction", "session", sessionID, "err", err)
	}
	return nil
}

// transcribeSession streams the session's per-user PCM checkpoint chunks
// through a bounded segment buffer and returns the merged, speaker-labeled
// transcript. Chunks live under sessions/<guild>/<session>/chunks/<userID>/
// chunk-NNNNNN.pcm (a pre-per-user-track session used a flat set of chunks
// directly under .../chunks/, surfaced as one unlabeled track, userID "").
//
// Memory: this is the OOM-safe path. It NEVER reassembles a whole track (let
// alone every speaker's track) in RAM. It processes one user at a time, and for
// each user streams chunks into an accumulator that flushes (encode WAV ->
// transcribe -> discard) whenever it fills a <= cfg.Audio.TranscribeSegmentMinutes
// window, keeping only a few seconds of overlap between flushes. Peak memory is
// therefore ~one segment (~11.5 MB/min of PCM) regardless of session length or
// speaker count. hadAudio is false only when no chunks exist at all. vocabulary
// is the STT spelling hint sent with every segment (see
// prompts.TranscriptionVocabulary); "" sends none.
func (w *Worker) transcribeSession(ctx context.Context, sess *db.Session, names map[string]string, vocabulary string) (transcript string, hadAudio bool, err error) {
	prefix := sess.ChunkPrefix
	if prefix == "" {
		prefix = fmt.Sprintf("sessions/%s/%s/chunks", sess.GuildID, sess.ID)
	}
	keys, err := w.storage.List(ctx, prefix)
	if err != nil {
		return "", false, fmt.Errorf("list chunks: %w", err)
	}
	if len(keys) == 0 {
		return "", false, nil
	}

	// Group keys by user (strings only — cheap). A key looks like
	// <prefix>/<userID>/chunk-NNN.pcm for per-user tracks, or
	// <prefix>/chunk-NNN.pcm for the legacy flat layout (userID "").
	byUser := map[string][]string{}
	for _, key := range keys {
		rest := strings.TrimPrefix(strings.TrimPrefix(key, prefix), "/")
		userID := ""
		if i := strings.Index(rest, "/"); i >= 0 {
			userID = rest[:i]
		}
		byUser[userID] = append(byUser[userID], key)
	}
	userIDs := make([]string, 0, len(byUser))
	for uid := range byUser {
		userIDs = append(userIDs, uid)
	}
	sort.Strings(userIDs)

	// Segment window sizing (interleaved sample count across all channels).
	segSamples := 0
	if m := w.cfg.Audio.TranscribeSegmentMinutes; m > 0 {
		segSamples = m * 60 * audio.SampleRate * audio.Channels
	}
	overlapSamples := 3 * audio.SampleRate * audio.Channels // ~3s so boundary words aren't lost

	legacySingle := len(userIDs) == 1 && userIDs[0] == ""

	var b strings.Builder
	for _, uid := range userIDs {
		text, terr := w.transcribeUserTrack(ctx, sess, byUser[uid], segSamples, overlapSamples, vocabulary)
		if terr != nil {
			return "", true, fmt.Errorf("transcribe track %s: %w", uid, terr)
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if legacySingle {
			return text, true, nil
		}
		label := names[uid]
		if label == "" {
			if uid == "" {
				label = "Unknown speaker"
			} else {
				label = uid
			}
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "=== %s ===\n%s", label, text)
	}
	return b.String(), true, nil
}

// transcribeUserTrack streams one speaker's chunk keys (in chronological order)
// through a bounded accumulator, transcribing each ~segSamples-long WAV segment
// and joining the results. It downloads one chunk at a time and flushes a
// segment as soon as the buffer fills, so at most ~one segment plus one chunk of
// PCM is resident at any moment. segSamples <= 0 disables segmenting (buffer the
// whole track — only safe for short sessions).
func (w *Worker) transcribeUserTrack(ctx context.Context, sess *db.Session, keys []string, segSamples, overlapSamples int, vocabulary string) (string, error) {
	// Keys are zero-padded, so lexical order == chronological order.
	sort.Strings(keys)

	var (
		out strings.Builder
		buf []int16 // current segment being accumulated
	)

	// transcribeBuf downmixes the buffered stereo PCM to mono, encodes it as one
	// mono WAV, transcribes it, and appends the text. Mono halves the bytes the
	// STT backend must decode/hold (transcription doesn't need stereo). Callers
	// manage what stays in buf afterward.
	transcribeBuf := func(seg []int16) error {
		if len(seg) == 0 {
			return nil
		}
		mono := audio.DownmixToMono(seg, audio.Channels)
		var wav bytes.Buffer
		if err := audio.WriteWAV(&wav, mono, audio.SampleRate, 1); err != nil {
			return fmt.Errorf("encode wav segment: %w", err)
		}
		text, err := w.transcribeAI.Transcribe(ctx, w.cfg.LiteLLM.TranscribeModel, "session.wav", vocabulary, &wav)
		wav.Reset() // release the WAV bytes promptly
		if err != nil {
			return err
		}
		if text = strings.TrimSpace(text); text != "" {
			if out.Len() > 0 {
				out.WriteByte(' ')
			}
			out.WriteString(text)
		}
		return nil
	}

	for _, key := range keys {
		raw, gerr := w.storage.Get(ctx, key)
		if gerr != nil {
			// A missing/corrupt chunk shouldn't sink the whole recording.
			w.log.Warn("skip unreadable chunk", "session", sess.ID, "key", key, "err", gerr)
			continue
		}
		samples := make([]int16, len(raw)/2)
		if err := binary.Read(bytes.NewReader(raw), binary.LittleEndian, &samples); err != nil {
			w.log.Warn("skip undecodable chunk", "session", sess.ID, "key", key, "err", err)
			continue
		}
		// Optionally drop near-silent frames to cut billed transcription minutes.
		// TrimSilence is frame-aligned and chunks are whole 20ms frames, so
		// applying it per chunk matches trimming the concatenated track.
		if w.cfg.Audio.SilenceTrim {
			samples = audio.TrimSilence(samples, audio.FrameSize*audio.Channels, w.cfg.Audio.SilenceRMSThreshold)
		}
		if len(samples) == 0 {
			continue
		}
		buf = append(buf, samples...)

		// Flush whole segments as the buffer fills (a single fat chunk could
		// fill more than one segment, so loop). Retain overlapSamples of context
		// after each flush so a word spanning the boundary is transcribed in the
		// next segment too.
		for segSamples > 0 && len(buf) >= segSamples {
			if err := transcribeBuf(buf[:segSamples]); err != nil {
				return "", err
			}
			advance := segSamples - overlapSamples
			if advance < 1 {
				advance = segSamples
			}
			// Copy the retained tail into a freshly sized slice so the large
			// backing array is released rather than pinned by a sub-slice.
			rest := buf[advance:]
			kept := make([]int16, len(rest))
			copy(kept, rest)
			buf = kept
		}
	}

	// Transcribe whatever remains (the final partial segment, or the whole
	// track when segmenting is disabled).
	if err := transcribeBuf(buf); err != nil {
		return "", err
	}
	return out.String(), nil
}

// notesChannel resolves where to post: the campaign's configured notes channel
// if set, else the guild's configured notes channel, otherwise the provided
// fallback channel.
func (w *Worker) notesChannel(ctx context.Context, guildID string, campaignID uuid.UUID, fallback string) string {
	if ch, err := w.store.ResolveNotesChannel(ctx, guildID, campaignID); err == nil && ch != "" {
		return ch
	}
	return fallback
}

// postNotes posts the session notes to a channel.
//
// The notes are sent as normal chat messages (split on Markdown boundaries to
// respect Discord's 2000-char limit) AND attached as a .md file. Inline messages
// are the readable copy: Discord soft-wraps message text to the client's width,
// whereas its inline preview of an attached text file does NOT wrap — long
// paragraphs ran off the side and had to be scrolled. The attachment is kept for
// copying into a campaign wiki, where unwrapped Markdown is what you want.
func (w *Worker) postNotes(channelID, campaign, notes string) {
	if channelID == "" {
		w.log.Warn("no channel to post session notes")
		return
	}
	header := "📜 **Session notes are ready!**"
	if campaign != "" {
		header = fmt.Sprintf("📜 **%s — session notes are ready!**", campaign)
	}
	if err := w.sendMessage(channelID, discord.MessageCreate{Content: header}); err != nil {
		w.log.Error("post notes header", "err", err)
	}
	for _, chunk := range chunkMarkdown(notes, discordfmt.ChunkLimit) {
		if err := w.sendMessage(channelID, discord.MessageCreate{Content: chunk}); err != nil {
			w.log.Error("post notes chunk", "err", err)
		}
	}
	// Attach the full notes as a file too (nicer to archive/copy elsewhere).
	if err := w.sendMessage(channelID, discord.MessageCreate{
		Files: []*discord.File{discord.NewFile("session-notes.md", "", bytes.NewReader([]byte(notes)))},
	}); err != nil {
		w.log.Error("attach notes file", "err", err)
	}
}

// markFailed records a failed session and notifies the channel.
func (w *Worker) markFailed(ctx context.Context, sessionID uuid.UUID, guildID string, campaignID uuid.UUID, msg string) {
	_ = w.store.SetSessionResult(ctx, sessionID, "", "", "failed")
	// Best-effort notify in the campaign/guild notes channel.
	if ch := w.notesChannel(ctx, guildID, campaignID, ""); ch != "" {
		w.notify(guildID, ch, "⚠️ "+msg)
	}
}

// notify posts a short message to a channel (best effort).
func (w *Worker) notify(_ string, channelID, msg string) {
	if channelID == "" {
		return
	}
	if err := w.sendMessage(channelID, discord.MessageCreate{Content: msg}); err != nil {
		w.log.Error("notify", "err", err)
	}
}

// chunkMarkdown and chunkString delegate to the shared discordfmt helpers, which
// own Discord's surface limits and the "never split mid-line/mid-word" rules for
// both the gateway and the worker.
func chunkMarkdown(s string, size int) []string { return discordfmt.ChunkMarkdown(s, size) }

func chunkString(s string, size int) []string { return discordfmt.HardSplit(s, size) }

// downtimeRefillStore is the minimal persistence surface needed to refill
// per-character downtime budgets after a session completes. Abstracting it
// allows pure-Go unit tests of idempotency and best-effort error handling.
type downtimeRefillStore interface {
	ListPCs(ctx context.Context, campaignID uuid.UUID) ([]db.PlayerCharacter, error)
	RefillCharacterTracker(ctx context.Context, p db.TrackerRefillParams) (*trackers.CharacterTracker, *trackers.LedgerEntry, error)
}

// refillDowntimeBudgets automatically refills each campaign PC's configured
// downtime_budget meter once per completed session. Every refill uses a
// deterministic idempotency key derived from sessionID and characterID so
// at-least-once job retries never double-refill. Failures are logged as
// warnings and never fail the completed session.
func refillDowntimeBudgets(ctx context.Context, store downtimeRefillStore, camp *db.Campaign, sessionID uuid.UUID, log *slog.Logger) int {
	if store == nil || camp == nil {
		return 0
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		if log != nil {
			log.Warn("parse campaign pack for post-session downtime refill", "session", sessionID, "campaign", camp.ID, "err", err)
		}
		return 0
	}
	if pack.DowntimeBudget == nil || pack.DowntimeBudget.RefillAmount <= 0 || strings.TrimSpace(pack.DowntimeBudget.MeterKey) == "" {
		return 0
	}
	pcs, err := store.ListPCs(ctx, camp.ID)
	if err != nil {
		if log != nil {
			log.Warn("list PCs for post-session downtime refill", "session", sessionID, "campaign", camp.ID, "err", err)
		}
		return 0
	}
	budget := pack.DowntimeBudget
	corrID := logging.CorrelationIDFromContext(ctx)
	refilled := 0
	for _, pc := range pcs {
		idemKey := fmt.Sprintf("session:%s:downtime_refill:%s", sessionID, pc.ID)
		if _, _, err := store.RefillCharacterTracker(ctx, db.TrackerRefillParams{
			CampaignID:     camp.ID,
			CharacterID:    pc.ID,
			Key:            budget.MeterKey,
			Label:          budget.EffectiveLabel(),
			Amount:         budget.RefillAmount,
			MaxAmount:      budget.MaxAmount,
			ActorUserID:    "system",
			Source:         "session_complete",
			Reason:         fmt.Sprintf("post-session %s downtime refill", sessionID),
			IdempotencyKey: idemKey,
			CorrelationID:  corrID,
		}); err != nil {
			if log != nil {
				log.Warn("post-session downtime refill failed for character",
					"session", sessionID, "campaign", camp.ID, "character", pc.ID, "meter", budget.MeterKey, "err", err)
			}
			continue
		}
		refilled++
	}
	return refilled
}

// postSessionInviteStore is the minimal persistence surface needed to roll and
// persist post-session dm_only event invite candidates. Abstracting it allows
// pure-Go unit tests of idempotency and best-effort error handling.
type postSessionInviteStore interface {
	ListPCs(ctx context.Context, campaignID uuid.UUID) ([]db.PlayerCharacter, error)
	CreateEventInvite(ctx context.Context, inv db.EventInvite) (*db.EventInvite, bool, error)
}

// rollPostSessionInvites evaluates the campaign pack's invite_roll spec once
// per completed session and persists pending invite candidates for DM review.
// Every candidate uses a deterministic idempotency key derived from sessionID
// and characterID so at-least-once job retries never duplicate rolled invites.
// Failures are logged as warnings and never fail the completed session.
func rollPostSessionInvites(
	ctx context.Context,
	store postSessionInviteStore,
	camp *db.Campaign,
	sessionID uuid.UUID,
	notes string,
	randInt func(int) (int, error),
	log *slog.Logger,
) int {
	if store == nil || camp == nil {
		return 0
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		if log != nil {
			log.Warn("parse campaign pack for post-session invite roll", "session", sessionID, "campaign", camp.ID, "err", err)
		}
		return 0
	}
	if !pack.ModuleEnabled("events") || pack.InviteRoll == nil {
		return 0
	}
	pcs, err := store.ListPCs(ctx, camp.ID)
	if err != nil {
		if log != nil {
			log.Warn("list PCs for post-session invite roll", "session", sessionID, "campaign", camp.ID, "err", err)
		}
		return 0
	}
	hookNote := asyncevents.ExtractInviteHookNote(extractHighlightReel(notes))
	suggestions, err := asyncevents.RollInviteSuggestions(pack, pcs, hookNote, randInt)
	if err != nil {
		if log != nil {
			log.Warn("roll post-session event invites failed", "session", sessionID, "campaign", camp.ID, "err", err)
		}
		return 0
	}
	createdCount := 0
	for _, sug := range suggestions {
		charID := sug.CharacterID
		sid := sessionID
		idemKey := fmt.Sprintf("session:%s:invite_roll:%s", sessionID, sug.CharacterID)
		_, created, err := store.CreateEventInvite(ctx, db.EventInvite{
			CampaignID:     camp.ID,
			SessionID:      &sid,
			EventTypeKey:   sug.EventTypeKey,
			TargetUserID:   sug.TargetUserID,
			CharacterID:    &charID,
			CharacterName:  sug.CharacterName,
			HookNote:       sug.HookNote,
			Status:         db.EventInviteStatusPending,
			IdempotencyKey: idemKey,
		})
		if err != nil {
			if log != nil {
				log.Warn("persist post-session event invite failed",
					"session", sessionID, "campaign", camp.ID, "character", sug.CharacterID, "event", sug.EventTypeKey, "err", err)
			}
			continue
		}
		if created {
			createdCount++
		}
	}
	return createdCount
}
