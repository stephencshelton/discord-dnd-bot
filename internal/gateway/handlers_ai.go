package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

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

// Fixed prompt-context bounds for /prep and /recap (not deployment knobs —
// sized so Discord-facing briefings stay focused on active threads instead of
// dumping an entire 150-entity campaign or unbounded ledger history).
const (
	// prepLedgerLimit caps how many recent campaign_ledger entries /prep
	// includes so between-session downtime, shop/crafting, and off-screen
	// outcomes are visible without crowding out the last session's notes.
	prepLedgerLimit = 10

	// maxPrepWorldFronts caps how many active world_fronts /prep includes so
	// off-screen faction clocks stay scannable at the start of a session.
	maxPrepWorldFronts = 10

	// maxPrepKeyEntities caps non-quest/non-hook world entities passed to /prep
	// so large campaigns prioritize recently updated active entities instead of
	// flooding the context window.
	maxPrepKeyEntities = 30

	// recapLedgerLimit caps how many recent between-session ledger entries
	// /recap includes so it can note downtime developments within its 120-word
	// recall budget.
	recapLedgerLimit = 5
)

// handleLore answers a free-form worldbuilding question with the chat model.
func (g *Gateway) handleLore(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	prompt := ic.optString("prompt")

	// ackLong, not ack: the model call can outlast interactionTimeout.
	ctx, cancel, err := ic.ackLong(ctx, false, g.deferredTimeout())
	if err != nil {
		return err
	}
	defer cancel()
	characters, knownEntities := g.nameRoster(ctx, camp.ID)
	tuning := campaignPromptTuning(camp, logging.FromContext(ctx, g.log))
	msgs := []litellm.Message{
		{Role: "system", Content: prompts.ApplyTuning(prompts.LoreSystem, tuning.VoiceStyle, "")},
		{Role: "user", Content: prompts.LoreUser(camp.Name, camp.System, camp.Premise, prompt, characters, knownEntities)},
	}
	answer, truncated, err := g.chat(ctx, "lore", g.cfg.LiteLLM.Lore(), msgs, g.cfg.LiteLLM.LoreTokens())
	if err != nil {
		return err
	}
	e, overflow := buildLoreEmbed(camp.Name, prompt, answer, truncated)
	return ic.followupEmbedLong(e, overflow)
}

// handleRecap generates a "previously on" from recent session notes.
func (g *Gateway) handleRecap(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	notes, err := g.store.RecentCompletedNotes(ctx, camp.ID, 3)
	if err != nil {
		return err
	}
	if len(notes) == 0 {
		return ic.reply("No completed sessions yet — record one with `/session start`.", true)
	}
	// ackLong, not ack: the model call can outlast interactionTimeout.
	ctx, cancel, err := ic.ackLong(ctx, false, g.deferredTimeout())
	if err != nil {
		return err
	}
	defer cancel()
	characters, knownEntities := g.nameRoster(ctx, camp.ID)
	var recentLedger []string
	if entries, lerr := g.store.ListLedgerEntries(ctx, camp.ID, "", recapLedgerLimit); lerr != nil {
		logging.FromContext(ctx, g.log).Warn("load campaign ledger for recap", "campaign", camp.ID, "err", lerr)
	} else {
		recentLedger = formatLedgerForPrompt(entries)
	}
	tuning := campaignPromptTuning(camp, logging.FromContext(ctx, g.log))
	msgs := []litellm.Message{
		{Role: "system", Content: prompts.ApplyTuning(prompts.RecapSystem, "", tuning.RecapTone)},
		{Role: "user", Content: prompts.RecapUser(camp.Name, notes, characters, knownEntities, recentLedger)},
	}
	recap, truncated, err := g.chat(ctx, "recap", g.cfg.LiteLLM.Recap(), msgs, g.cfg.LiteLLM.RecapTokens())
	if err != nil {
		return err
	}
	desc, overflow := embedReply(recap, truncated)
	e := discord.Embed{
		Title:       "Previously, on " + camp.Name + "...",
		Description: desc,
		Color:       colorViolet,
	}
	return ic.followupEmbedLong(e, overflow)
}

// handleAsk answers a question grounded in the campaign's session notes using
// retrieval-augmented generation: embed the question, fetch the most similar
// note passages (pgvector), and constrain the chat model to those excerpts.
func (g *Gateway) handleAsk(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	question := strings.TrimSpace(ic.optString("question"))
	if question == "" {
		return ic.reply("Ask me something about your campaign's history.", true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	// Nothing indexed yet? Guide the user rather than returning an empty answer.
	if has, herr := g.store.HasEmbeddings(ctx, camp.ID); herr == nil && !has {
		return ic.reply("I don't have anything indexed for this campaign yet. Record a session with `/session start`, or add NPCs/locations/characters with `/world add` and `/character add`, then try `/ask` again.", true)
	}

	// ackLong, not ack: the model call can outlast interactionTimeout.
	ctx, cancel, err := ic.ackLong(ctx, false, g.deferredTimeout())
	if err != nil {
		return err
	}
	defer cancel()

	// 1) Embed the question with the same route used to embed notes.
	qvecs, err := g.ai.Embed(ctx, g.cfg.LiteLLM.EmbedModel, []string{question})
	if err != nil || len(qvecs) == 0 {
		metrics.AIRequests.WithLabelValues("embed", "error").Inc()
		return ic.followup("I couldn't process that question right now. Please try again later.")
	}
	metrics.AIRequests.WithLabelValues("embed", "ok").Inc()

	// 2) Retrieve the most relevant passages for this campaign from BOTH the
	// session transcripts AND curated canon (world entities + player characters),
	// then merge by similarity. This lets /ask answer from what was said at the
	// table (transcripts) and from DM-authored / AI-approved facts (canon) — e.g.
	// an NPC added via /world add, or a character deed via /character edit — in one answer.
	transcriptChunks, err := g.store.SearchSimilarNotes(ctx, camp.ID, qvecs[0], 12)
	if err != nil {
		return err
	}
	canonChunks, err := g.store.SearchSimilarCanon(ctx, camp.ID, qvecs[0], 6)
	if err != nil {
		return err
	}
	passages := mergeAskPassages(transcriptChunks, canonChunks)
	if len(passages) == 0 {
		return ic.followup("I couldn't find anything about that in this campaign's records.")
	}

	// 3) Ask the chat model, constrained to the retrieved excerpts.
	characters, knownEntities := g.nameRoster(ctx, camp.ID)
	msgs := []litellm.Message{
		{Role: "system", Content: prompts.AskSystem},
		{Role: "user", Content: prompts.AskUser(camp.Name, question, passages, characters, knownEntities)},
	}
	answer, truncated, err := g.chat(ctx, "ask", g.cfg.LiteLLM.Ask(), msgs, g.cfg.LiteLLM.AskTokens())
	if err != nil {
		return err
	}
	e, overflow := buildAskEmbed(camp.Name, question, answer, truncated, len(passages))
	return ic.followupEmbedLong(e, overflow)
}

// handlePrep assembles a concrete, actionable pre-session briefing for the
// table from the CURRENT campaign state — distinct from /recap's dramatic
// "previously on" narrative. It gathers the most recent completed session's
// notes, the campaign's active quests, key world entities, and player
// characters, then asks the (recap) model to turn that state into a "where we
// left off and what's next" prep sheet. It never invents — it works only from
// recorded state.
func (g *Gateway) handlePrep(ctx context.Context, ic *ictx) error {
	guildID, ok := g.resolveGuild(ctx, ic.guildID(), ic.userID())
	if !ok {
		return ic.reply(dmGuildHelp, true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	private := ic.optBool("private")

	// ackLong, not ack: the model call can outlast interactionTimeout.
	ctx, cancel, err := ic.ackLong(ctx, private, g.deferredTimeout())
	if err != nil {
		return err
	}
	defer cancel()

	// Most recent completed session (for "where we left off").
	lastNotes, lastDate := "", ""
	if sessions, serr := g.store.ListSessionsByStatusForCampaign(ctx, camp.ID, "complete", 1); serr == nil && len(sessions) > 0 {
		lastDate = sessions[0].StartedAt.UTC().Format("Monday, 2 January 2006")
		if full, gerr := g.store.GetSession(ctx, sessions[0].ID); gerr == nil {
			lastNotes = full.Notes
		}
	}

	// Current world state: active quests, open story hooks, capped/prioritized
	// key NPCs/locations/factions, PCs, active world fronts, and recent ledger.
	log := logging.FromContext(ctx, g.log)
	var activeQuests, openHooks, keyEntities []string
	if entities, eerr := g.store.ListAllWorldEntities(ctx, camp.ID); eerr != nil {
		log.Warn("load world entities for prep", "campaign", camp.ID, "err", eerr)
	} else {
		for _, ent := range entities {
			switch ent.Kind {
			case db.KindQuest:
				if isActiveQuest(ent) {
					activeQuests = append(activeQuests, entityPrepLine(ent))
				}
			case db.KindHook:
				if isOpenHook(ent) {
					openHooks = append(openHooks, entityPrepLine(ent))
				}
			}
		}
		keyEntities = selectPrepKeyEntities(entities, maxPrepKeyEntities)
	}
	var characters []string
	if pcs, perr := g.store.ListPCs(ctx, camp.ID); perr == nil {
		for _, pc := range pcs {
			line := pc.Name
			descr := strings.TrimSpace(strings.TrimSpace(pc.Race) + " " + strings.TrimSpace(pc.Class))
			if descr != "" {
				line += " — " + descr
			}
			if strings.TrimSpace(pc.Notes) != "" {
				line += " — " + pc.Notes
			}
			characters = append(characters, line)
		}
	}
	var activeFronts []string
	if fronts, ferr := g.store.ListWorldFronts(ctx, camp.ID); ferr != nil {
		log.Warn("load world fronts for prep", "campaign", camp.ID, "err", ferr)
	} else {
		activeFronts = formatActiveFrontsForPrep(fronts, maxPrepWorldFronts)
	}
	var recentLedger []string
	if entries, lerr := g.store.ListLedgerEntries(ctx, camp.ID, "", prepLedgerLimit); lerr != nil {
		log.Warn("load campaign ledger for prep", "campaign", camp.ID, "err", lerr)
	} else {
		recentLedger = formatLedgerForPrompt(entries)
	}

	// If there's genuinely nothing to work from, say so instead of an empty sheet.
	if lastNotes == "" && len(activeQuests) == 0 && len(openHooks) == 0 && len(keyEntities) == 0 && len(characters) == 0 && len(activeFronts) == 0 && len(recentLedger) == 0 {
		return ic.followup("There's nothing to prep from yet — record a session with `/session start`, or add quests/NPCs/characters with `/world add` and `/character add`.")
	}

	tuning := campaignPromptTuning(camp, log)
	msgs := []litellm.Message{
		{Role: "system", Content: prompts.ApplyTuning(prompts.PrepSystem, "", tuning.PrepFocus)},
		{Role: "user", Content: prompts.PrepUser(camp.Name, camp.System, lastDate, lastNotes, activeQuests, openHooks, keyEntities, characters, activeFronts, recentLedger)},
	}
	briefing, truncated, err := g.chat(ctx, "prep", g.cfg.LiteLLM.Recap(), msgs, g.cfg.LiteLLM.PrepTokens())
	if err != nil {
		return err
	}

	desc, overflow := embedReply(briefing, truncated)
	e := discord.Embed{
		Title:       discordfmt.Truncate("🗺️ Session prep — "+camp.Name, maxEmbedTitleRunes),
		Description: desc,
		Color:       colorSky,
		Footer:      &discord.EmbedFooter{Text: camp.Name},
	}
	var comps []discord.LayoutComponent
	if private && ic.guildID() != "" && strings.TrimSpace(overflow) == "" {
		comps = shareButtonRow(sharePrepCustomID)
	}
	return ic.followupEmbedLongWithOptions(e, overflow, comps, private)
}

// buildAskEmbed renders a /ask RAG answer as a sky-accented embed with the
// retrieved source count in the footer, splitting any overflow past Discord's
// 4096-char description cap into follow-up messages.
func buildAskEmbed(campName, question, answer string, truncated bool, sourceCount int) (discord.Embed, string) {
	desc, overflow := embedReply(answer, truncated)
	title := "🔎 Campaign Q&A"
	if q := strings.TrimSpace(question); q != "" {
		title = discordfmt.Truncate("🔎 "+q, maxEmbedTitleRunes)
	}
	footerText := fmt.Sprintf("grounded in %d source%s", sourceCount, plural(sourceCount, "", "s"))
	if strings.TrimSpace(campName) != "" {
		footerText = campName + " · " + footerText
	}
	return discord.Embed{
		Title:       title,
		Description: desc,
		Color:       colorSky,
		Footer:      &discord.EmbedFooter{Text: footerText},
	}, overflow
}

// buildLoreEmbed renders a /lore worldbuilding answer as a violet-accented
// embed with the campaign name in the footer, splitting any overflow past
// Discord's 4096-char description cap into follow-up messages.
func buildLoreEmbed(campName, prompt, answer string, truncated bool) (discord.Embed, string) {
	desc, overflow := embedReply(answer, truncated)
	title := "📖 Lore"
	if p := strings.TrimSpace(prompt); p != "" {
		title = discordfmt.Truncate("📖 "+p, maxEmbedTitleRunes)
	}
	var footer *discord.EmbedFooter
	if strings.TrimSpace(campName) != "" {
		footer = &discord.EmbedFooter{Text: campName}
	}
	return discord.Embed{
		Title:       title,
		Description: desc,
		Color:       colorViolet,
		Footer:      footer,
	}, overflow
}

// campaignPromptTuning parses optional PromptTuning from camp.Config. A nil
// campaign or invalid stored pack logs a warning and falls back to zero tuning
// so a bad pack never crashes a slash command.
func campaignPromptTuning(camp *db.Campaign, log *slog.Logger) campaignpack.PromptTuning {
	if camp == nil {
		return campaignpack.PromptTuning{}
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		if log != nil {
			log.Warn("parse campaign pack for prompt tuning; using defaults", "campaign", camp.ID, "err", err)
		}
		return campaignpack.PromptTuning{}
	}
	if pack.Prompts == nil {
		return campaignpack.PromptTuning{}
	}
	return *pack.Prompts
}

// nameRoster loads the campaign's canonical names for prompts that read session
// records, so a name the transcript misheard ("Brock" for Throk) is corrected on
// the way out. It is best-effort: a failed lookup costs name accuracy, not the
// reply, so it is logged and the command carries on. Call it after deferring —
// it is two queries, and the 3-second initial-response window is not theirs to
// spend. No player names are given: the gateway has no transcript to map
// speakers in, and the notes it reads have already been attributed.
func (g *Gateway) nameRoster(ctx context.Context, campaignID uuid.UUID) (characters, knownEntities []string) {
	log := logging.FromContext(ctx, g.log)
	if pcs, err := g.store.ListPCs(ctx, campaignID); err != nil {
		log.Warn("load player characters for name roster", "campaign", campaignID, "err", err)
	} else {
		for _, pc := range pcs {
			characters = append(characters, pc.RosterLine(""))
		}
	}
	if entities, err := g.store.ListAllWorldEntities(ctx, campaignID); err != nil {
		log.Warn("load world entities for name roster", "campaign", campaignID, "err", err)
	} else {
		for _, e := range entities {
			knownEntities = append(knownEntities, e.RosterLine())
		}
	}
	return characters, knownEntities
}

// entityPrepLine renders a world entity as a compact "Name — description (meta)"
// line for the prep briefing input.
func entityPrepLine(e db.WorldEntity) string {
	line := e.Name
	if d := strings.TrimSpace(e.Description); d != "" {
		line += " — " + d
	}
	if summary := worldMetaSummary(e); summary != "" {
		line += " (" + summary + ")"
	}
	return line
}

// selectPrepKeyEntities filters non-quest/non-hook world entities, prioritizes
// active and most recently updated entries, and caps the result to max so a
// large campaign does not flood /prep's prompt.
func selectPrepKeyEntities(entities []db.WorldEntity, max int) []string {
	candidates := make([]db.WorldEntity, 0, len(entities))
	for _, ent := range entities {
		if ent.Kind == db.KindQuest || ent.Kind == db.KindHook {
			continue
		}
		candidates = append(candidates, ent)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		ai, aj := isActivePrepEntity(candidates[i]), isActivePrepEntity(candidates[j])
		if ai != aj {
			return ai
		}
		if !candidates[i].UpdatedAt.Equal(candidates[j].UpdatedAt) {
			return candidates[i].UpdatedAt.After(candidates[j].UpdatedAt)
		}
		return strings.ToLower(candidates[i].Name) < strings.ToLower(candidates[j].Name)
	})
	if max > 0 && len(candidates) > max {
		candidates = candidates[:max]
	}
	out := make([]string, 0, len(candidates))
	for _, ent := range candidates {
		out = append(out, entityPrepLine(ent))
	}
	return out
}

// isActivePrepEntity reports whether a non-quest/non-hook world entity is still
// active in play (as opposed to explicitly dead, destroyed, disbanded, or
// retired). Entities without a status default to active.
func isActivePrepEntity(e db.WorldEntity) bool {
	status, _ := e.Metadata["status"].(string)
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "dead", "deceased", "destroyed", "disbanded", "inactive", "archived", "retired", "closed":
		return false
	default:
		return true
	}
}

// formatActiveFrontsForPrep formats non-completed world fronts for /prep,
// capping the result to max entries.
func formatActiveFrontsForPrep(fronts []db.WorldFront, max int) []string {
	out := make([]string, 0, len(fronts))
	for _, f := range fronts {
		if strings.EqualFold(strings.TrimSpace(f.Status), "completed") {
			continue
		}
		line := fmt.Sprintf("%s [%s, %d/%d]", strings.TrimSpace(f.Name), strings.TrimSpace(f.Status), f.Progress, f.MaxProgress)
		if g := strings.TrimSpace(f.Goal); g != "" {
			line += " — " + g
		}
		out = append(out, line)
		if max > 0 && len(out) >= max {
			break
		}
	}
	return out
}

// formatLedgerForPrompt renders recent campaign_ledger entries as compact
// "Title: Summary" lines for /prep and /recap prompts.
func formatLedgerForPrompt(entries []db.LedgerEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		title := strings.TrimSpace(e.Title)
		summary := strings.TrimSpace(e.Summary)
		switch {
		case title != "" && summary != "":
			out = append(out, fmt.Sprintf("%s: %s", title, summary))
		case title != "":
			out = append(out, title)
		case summary != "":
			out = append(out, summary)
		}
	}
	return out
}

// isActiveQuest reports whether a quest entity's status metadata marks it as
// still in play. A quest with no status is treated as active; only an explicit
// terminal status (completed/failed/resolved/…) excludes it.
func isActiveQuest(e db.WorldEntity) bool {
	status, _ := e.Metadata["status"].(string)
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "complete", "done", "failed", "resolved", "closed", "abandoned":
		return false
	default:
		return true
	}
}

// isOpenHook reports whether a story hook is still dangling. A hook with no
// status is treated as open; only an explicit terminal status excludes it.
func isOpenHook(e db.WorldEntity) bool {
	status, _ := e.Metadata["status"].(string)
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "dropped", "resolved", "closed", "done", "abandoned", "completed":
		return false
	default:
		return true
	}
}

// mergeAskPassages combines transcript and canon retrieval results into a single
// ranked, labeled passage list for the /ask prompt. Passages are ordered by
// ascending cosine distance (closest first) so the most relevant context leads,
// regardless of source. Each passage is prefixed with its source so the answer
// model can weigh curated canon appropriately. Total is capped to keep the
// prompt bounded.
func mergeAskPassages(transcripts, canon []db.RetrievedChunk) []string {
	const maxPassages = 14
	type labeled struct {
		text     string
		distance float64
	}
	merged := make([]labeled, 0, len(transcripts)+len(canon))
	for _, c := range canon {
		merged = append(merged, labeled{"[Campaign canon] " + strings.TrimSpace(c.Content), c.Distance})
	}
	for _, c := range transcripts {
		merged = append(merged, labeled{"[Session record] " + strings.TrimSpace(c.Content), c.Distance})
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].distance < merged[j].distance })
	if len(merged) > maxPassages {
		merged = merged[:maxPassages]
	}
	out := make([]string, 0, len(merged))
	for _, m := range merged {
		out = append(out, m.text)
	}
	return out
}

// handleReindex enqueues a job to (re)build the active campaign's /ask search
// memory from all completed session notes. Useful after enabling embeddings, or
// after changing the embedding model. Admin-gated (rebuilds can be expensive).
func (g *Gateway) handleReindex(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("Use `/reindex` inside a server with an active campaign.", true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	if err := g.queue.Enqueue(ctx, queue.JobReindexCampaign, queue.ReindexCampaignPayload{
		CampaignID: camp.ID.String(),
		GuildID:    guildID,
		ChannelID:  ic.channelID(),
	}); err != nil {
		return err
	}
	return ic.reply("🔎 Rebuilding this campaign's `/ask` memory from completed sessions. I'll post here when it's done.", true)
}

// buildArtPayload constructs the queued art job, snapshotting the campaign
// resolved for the invoking channel (or thread parent) so the worker loads that
// exact campaign's style and reference portraits even if the guild's active
// campaign changes before the job executes.
func buildArtPayload(ctx context.Context, st campaignResolverStore, guildID, channelID, parentChannelID, userID, prompt string) queue.GenerateArtPayload {
	campaignID := ""
	if st != nil {
		if camp, err := resolveCampaignForChannelStore(ctx, st, guildID, channelID, parentChannelID); err == nil && camp != nil {
			campaignID = camp.ID.String()
		}
	}
	return queue.GenerateArtPayload{
		GuildID:    guildID,
		ChannelID:  channelID,
		UserID:     userID,
		CampaignID: campaignID,
		Prompt:     prompt,
	}
}

// handleArt enqueues an art-generation job (offloaded to the worker so the
// gateway isn't blocked on a slow image model).
func (g *Gateway) handleArt(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("Use `/art` inside a server.", true)
	}

	scene := ic.optString("scene")

	if err := ic.ack(false); err != nil {
		return err
	}
	payload := buildArtPayload(ctx, g.store, guildID, ic.channelID(), ic.parentChannelID(), ic.userID(), scene)
	if err := g.queue.Enqueue(ctx, queue.JobGenerateArt, payload); err != nil {
		return err
	}
	return ic.followup("🎨 Painting your scene… I'll post it in this channel shortly.")
}

// markTruncated appends a short note when the model's reply was cut off at the
// token limit, so an incomplete answer reads as "there was more" instead of
// looking like the bot crashed mid-thought. Raising the relevant
// LITELLM_*_MAX_TOKENS is the fix if this shows up often.
func markTruncated(s string, truncated bool) string {
	if !truncated {
		return s
	}
	return strings.TrimRight(s, " \t\n") + "\n\n_…(cut off — the reply hit its length limit)_"
}

// truncateForDiscord trims content to Discord's message limit, breaking on a
// word boundary. Prefer ictx.followupLong for AI output: it continues into
// follow-up messages instead of discarding the remainder.
func truncateForDiscord(s string) string {
	return discordfmt.Truncate(s, discordfmt.MessageLimit)
}

// embedReply splits an AI reply into an embed description and the overflow that
// continues in follow-up messages. The truncation marker is added BEFORE the
// split, so it lands at the true end of the reply — in the overflow when there
// is one — instead of being cut away with the tail.
func embedReply(reply string, truncated bool) (desc, overflow string) {
	return splitForShow(markTruncated(reply, truncated), discordfmt.EmbedDescriptionLimit)
}

// truncateForEmbed trims content to Discord's embed-description limit, breaking
// on a word boundary.
func truncateForEmbed(s string) string {
	return discordfmt.Truncate(s, discordfmt.EmbedDescriptionLimit)
}
