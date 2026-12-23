# discord-dnd-bot

discord-dnd-bot is an AI-assisted Discord bot for tabletop RPG groups. It records voice sessions, creates searchable campaign notes, supports campaign and worldbuilding management, answers lore questions, generates recaps and scene art, and sends recurring session reminders.

The application is written in Go and split into independently deployable services:

- **Gateway** maintains the Discord connection, handles slash commands, records voice audio, serves health and metrics endpoints, and enqueues slow work.
- **Worker** consumes Redis jobs, sends audio and prompts through LiteLLM, stores results in PostgreSQL and S3-compatible storage, and posts results back to Discord.

PostgreSQL, Redis, object storage, and LiteLLM are external service boundaries. This keeps the application stateless and allows each application component to scale independently in Kubernetes.

## Features

The implemented command surface includes:

- `/campaign create`, `list`, `activate`, `archive`, and `delete` (delete purges the campaign's sessions, notes, embeddings, and S3 audio — guarded by retyping the name)
- `/character add`, `edit`, `list`, `show`, and `delete` — `add`/`edit` open a structured fill-in form (name, class, race, level, bio); `add` prefills and re-saves your existing character; `show` displays a full sheet including the deeds recorded from approved `/review-session` proposals (defaults to your own character)
- `/world add`, `edit`, `list`, `show`, and `delete` for NPCs, locations, factions, quests, and story hooks — `add` opens a kind-specific form whose structured fields are stored as entity metadata and **adds** to any existing same-named entry (details accumulate, never overwritten); `edit` opens a pre-filled form that **replaces** the entry's fields; `delete` removes an entry (and drops it from `/ask`)
- `/world show name:<name>` and `/character show` are **read-only detail views**: `list` is an index whose rows are abbreviated, so `show` is how you read one entry in full (its description grows every time a proposal is approved, so long entries continue into follow-up messages rather than being cut). `kind` is optional on `/world show` — supply it only when the same name exists as more than one type. Both offer autocomplete over what's actually recorded.
- `/session start`, `stop`, and `status`
- `/session list` and `/session requeue` to inspect the active campaign's sessions by status and re-run a failed/lost transcription — `/session requeue proposals_only:true` re-derives only the `/review-session` proposals from the saved transcript (no re-transcription)
- Voice recording with per-speaker tracks, crash-safe PCM checkpointing to object storage, and automatic resume/reaping after a gateway restart
- Automatic transcription and AI-generated session notes, posted to the notes channel as readable chat messages (split on Markdown boundaries so Discord word-wraps them) **and** attached as a `session-notes.md` file for archiving
- **Automatic campaign-state extraction with DM review** — after a session's notes are written, an AI step _proposes_ world-state changes (new/updated NPCs, locations, factions, quests, story hooks, and recorded deeds for existing player characters) that a DM reviews with `/review-session`; nothing becomes canon until explicitly approved, and approving an existing entry **appends** detail rather than overwriting (see [Automatic campaign-state extraction](#automatic-campaign-state-extraction) below)
- `/review-session` to approve, reject, edit, or skip AI-proposed world-state changes with buttons — idempotent, no command spam
- `/roll` for dice (e.g. `2d6+3`, `d20`, `4d6kh3`) — free, instant, no AI
- `/lore` for open-ended worldbuilding *brainstorming* (invents ideas — not your canon)
- `/recap` for a “previously on” narrative summary from recent completed sessions
- `/prep` for a DM-focused “where we left off & what’s next” briefing assembled from actual state (last session, active quests, open story hooks, key NPCs/factions, characters) — practical, not a narrative recap
- `/search` for lexical full-text search over completed session notes/transcripts
- `/ask` for grounded Q&A over **everything on record** — session transcripts *and* curated canon (NPCs, locations, factions, quests, story hooks, player characters), so recall works whether a fact was spoken at the table or added with `/world add` or `/character add`/`edit` (retrieval-augmented generation with pgvector; curated canon is preferred when sources conflict)
- `/art` for AI-generated campaign scene art
- `/reindex` to rebuild `/ask` memory from all completed sessions
- `/remind set`, `clear`, and `show` for weekly UTC reminders
- `/notes-channel` for choosing where generated notes are posted
- `/feedback` to send feedback (stored, with an optional real-time DM to the maintainer)
- `/dm-server` to pick which allowlisted server a DM conversation uses
- `/help` for an overview or per-command details
- Public channel mentions and direct-message conversations
- Campaign context from player characters and world entities
- Prometheus metrics and Kubernetes liveness/readiness endpoints

All AI calls use LiteLLM’s OpenAI-compatible API. Provider-specific SDKs are intentionally not used in the application. Voice uses [disgo](https://github.com/disgoorg/disgo) with Discord's mandatory DAVE end-to-end voice encryption handled by the pure-Go [`thomas-vilte/dave-go`](https://github.com/thomas-vilte/dave-go) backend (no libdave/C++ toolchain required).

## Architecture

```mermaid
flowchart LR
    Discord[Discord Gateway and Voice] --> Gateway[Gateway service]
    Gateway --> Redis[(Redis job queue)]
    Gateway --> Postgres[(PostgreSQL)]
    Gateway --> Storage[(S3-compatible storage)]
    Redis --> Worker[Worker pool]
    Worker --> LiteLLM[LiteLLM proxy]
    Worker --> Postgres
    Worker --> Storage
    Worker --> Discord
    Gateway --> Metrics[Prometheus]
    Worker --> Metrics
```

The gateway uses a `Recreate` deployment strategy because a Discord gateway connection should not be duplicated accidentally. Workers are stateless queue consumers and are configured with a separate replica count and HPA.

## Prerequisites

- Go 1.26 for local development
- CGO and `libopus-dev` for gateway voice decoding (Discord's DAVE end-to-end voice encryption is handled by the pure-Go `thomas-vilte/dave-go` backend — no libdave/C++ toolchain needed)
- PostgreSQL 13 or newer with the `pgcrypto` and `vector` (pgvector) extensions available. pgvector powers the grounded `/ask` command; the optional bundled PostgreSQL uses the official `pgvector/pgvector` image, and managed PostgreSQL (AWS RDS/Aurora, Azure Database for PostgreSQL, GCP Cloud SQL) all support pgvector.
- Redis 7 or newer
- S3, MinIO, Cloudflare R2, or another S3-compatible object store
- A LiteLLM proxy configured with chat, transcription, image, and embeddings model routes
- A Discord application with a bot token and the required gateway intents
- Docker and Helm for container or Kubernetes deployment

## Configuration

Configuration is loaded from environment variables. The same configuration is used by both services.

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SERVICE` | No | `gateway` | Service label: `gateway` or `worker` |
| `LOG_LEVEL` | No | `info` | `debug`, `info`, `warn`, or `error` |
| `HTTP_ADDR` | No | `:8080` | Health and metrics listener |
| `DISCORD_TOKEN` | Gateway | empty | Discord bot token |
| `DISCORD_APP_ID` | Yes | empty | Discord application ID |
| `DISCORD_GUILD_IDS` | Gateway | empty | Comma-separated guild allowlist; empty disables guild integrations and commands are never global |
| `DISCORD_GUILD_ID` | No | empty | Deprecated single-guild fallback; use `DISCORD_GUILD_IDS` |
| `DISCORD_ALLOW_DIRECT_MESSAGES` | No | `false` | **Deprecated and ignored** — DMs are always enabled; retained only so existing env still parses |
| `DISCORD_DISABLE_DAVE` | No | `false` | Set `true` to fall back to transport-only voice encryption (noop DAVE session); default keeps DAVE enabled |
| `DISCORD_FEEDBACK_DM_USER_ID` | No | (maintainer id) | Discord user ID that receives a DM on `/feedback`; empty disables the DM (feedback is still stored) |
| `DATABASE_URL` | No | empty | Full connection string. When set, takes precedence over the discrete parts below |
| `DATABASE_HOST` | No | `localhost` | DB host (used when `DATABASE_URL` is empty) |
| `DATABASE_PORT` | No | `5432` | DB port |
| `DATABASE_USER` | No | `discord_dnd_bot` | DB user |
| `DATABASE_PASSWORD` | Yes (unless `DATABASE_URL` set) | `discord_dnd_bot` | DB password — keep this in a secret |
| `DATABASE_NAME` | No | `discord_dnd_bot` | DB name |
| `DATABASE_SSLMODE` | No | `disable` | libpq sslmode |
| `DATABASE_MAX_CONNS` | No | `10` | PostgreSQL pool size |
| `DATABASE_CONN_MAX_LIFETIME` | No | `1h` | PostgreSQL connection lifetime |
| `REDIS_ADDR` | Yes | `localhost:6379` | Redis host and port |
| `REDIS_PASSWORD` | No | empty | Redis password |
| `REDIS_DB` | No | `0` | Redis database number |
| `STORAGE_ENDPOINT` | No | empty | S3 endpoint; empty uses AWS S3 |
| `STORAGE_REGION` | No | `us-east-1` | S3 region |
| `STORAGE_BUCKET` | No | `discord-dnd-bot` | S3 bucket |
| `STORAGE_ACCESS_KEY_ID` | No (use IRSA) | empty | S3 access key; leave empty to use IRSA / the default AWS credential chain |
| `STORAGE_SECRET_ACCESS_KEY` | No (use IRSA) | empty | S3 secret key; leave empty to use IRSA |
| `STORAGE_USE_PATH_STYLE` | No | `true` | Required by MinIO and many S3-compatible services |
| `LITELLM_BASE_URL` | Yes | `http://litellm:4000` | LiteLLM proxy URL |
| `LITELLM_TRANSCRIBE_BASE_URL` | No | falls back to `LITELLM_BASE_URL` | Optional OpenAI-compatible base URL for `/v1/audio/transcriptions` only (e.g. local `speaches` container; omits `LITELLM_API_KEY` when distinct from `LITELLM_BASE_URL`) |
| `LITELLM_API_KEY` | Yes when configured | empty | LiteLLM API key |
| `LITELLM_CHAT_MODEL` | No | `dnd-chat` | Default LiteLLM chat route (fallback for the per-task routes below) |
| `LITELLM_NOTES_MODEL` | No | falls back to chat | Model for session-note generation |
| `LITELLM_RECAP_MODEL` | No | falls back to chat | Model for `/recap` |
| `LITELLM_LORE_MODEL` | No | falls back to chat | Model for `/lore` |
| `LITELLM_ASK_MODEL` | No | falls back to chat | Model for grounded `/ask` |
| `LITELLM_STATE_MODEL` | No | falls back to chat | Model for post-session campaign-state extraction (`/review-session` proposals) |
| `LITELLM_COPILOT_MODEL` | No | falls back to chat | Dedicated tool-calling model for `/copilot` (both DM and player modes) |
| `LITELLM_TRANSCRIBE_MODEL` | No | `voice-transcribe` | LiteLLM transcription route |
| `LITELLM_IMAGE_MODEL` | No | `dnd-image` | LiteLLM image route |
| `LITELLM_EMBED_MODEL` | No | `dnd-embed` | LiteLLM embeddings route (grounded `/ask` retrieval) |
| `LITELLM_EMBED_DIM` | No | `1536` | Embedding vector dimensionality; must match the embed model (sizes the pgvector column) |
| `LITELLM_REQUEST_TIMEOUT` | No | `120s` | AI request timeout. Also sizes how long a deferred command (`/prep`, `/recap`, `/lore`, `/ask`) and the `@mention` chat reply may wait on the model — that budget is this value plus 30s of slack |
| `LITELLM_UPLOAD_TIMEOUT` | No | `300s` | Timeout for multipart audio uploads |
| `LITELLM_NOTES_MAX_TOKENS` | No | `6000` | Output token budget for session notes. A model that runs out stops **mid-sentence with no error**, so these are completeness knobs — long sessions need room for every section |
| `LITELLM_STATE_MAX_TOKENS` | No | `12000` | Budget for `/review-session` proposal extraction. The reply is JSON, so a truncated one is unparseable rather than merely short |
| `LITELLM_CRITIC_MAX_TOKENS` | No | `4000` | Budget for the extraction critic pass, including thinking. Truncation here fails open (keeps everything), silently disabling the filtering |
| `LITELLM_LORE_MAX_TOKENS` | No | `4200` | Budget for `/lore`, including thinking (message surface; overflow continues into follow-up messages) |
| `LITELLM_ASK_MAX_TOKENS` | No | `4200` | Budget for `/ask`, including thinking (message surface; overflow continues into follow-up messages) |
| `LITELLM_RECAP_MAX_TOKENS` | No | `4200` | Budget for `/recap`, including thinking (embed description, 4096 chars, overflow continues into follow-up messages) |
| `LITELLM_PREP_MAX_TOKENS` | No | `5400` | Budget for `/prep`, including thinking (embed description plus follow-up messages; five sections, the longest interactive reply). The largest interactive budget, so the one most likely to brush `LITELLM_REQUEST_TIMEOUT` on a slow route |
| `LITELLM_CHAT_MAX_TOKENS` | No | `3800` | Budget for the conversational @mention / DM reply, including thinking |
| `LITELLM_COPILOT_MAX_TOKENS` | No | `6000` | Budget for each `/copilot` tool-calling turn, including thinking headroom, structured tool-call JSON (up to 5 plan actions), and the final Discord reply (must finish inside `LITELLM_REQUEST_TIMEOUT`) |
| `AUDIO_SILENCE_TRIM` | No | `true` | Drop near-silent frames before upload to cut billed minutes |
| `AUDIO_SILENCE_RMS_THRESHOLD` | No | `350` | Per-frame RMS (0–32767) treated as silence |
| `AUDIO_TRANSCRIBE_SEGMENT_MINUTES` | No | `3` | Split each speaker's track into ≤ this many minutes per WAV segment (downmixed to mono) when transcribing, bounding worker and STT memory (`0` = whole track in one request) |
| `WORKER_CONCURRENCY` | No | `4` | Jobs processed in parallel per worker pod |
| `WORKER_TRANSCRIBE_JOB_TIMEOUT` | No | `4h` | Max time for a single transcribe+summarize job (CPU Whisper runs below realtime) |
| `WORKER_JOB_TIMEOUT` | No | `15m` | Max time for non-transcribe jobs (art, reindex) |
| `WORKER_MAX_RETRIES` | No | `3` | Times a job is requeued after a transient failure before it is abandoned (`0` = no retries; permanent failures are never retried) |
| `BROADCAST_WEBHOOK_URL` | No | empty | Optional HTTP(S) endpoint that receives a versioned (`v1`) JSON payload when an in-world broadcast is published; empty disables outbound webhooks |
| `BROADCAST_WEBHOOK_SECRET` | No | empty | Optional shared secret sent via `Authorization: Bearer` and `X-Broadcast-Signature` (HMAC-SHA256) on outbound broadcast webhooks — supply via Secret / ExternalSecret, never in a ConfigMap |
| `BROADCAST_WEBHOOK_TIMEOUT` | No | `10s` | Per-attempt HTTP timeout for outbound broadcast webhook delivery (falls back to `10s` when unset or non-positive) |
| `VTT_BRIDGE_ALLOWED_ORIGINS` | No | empty | Comma-separated exact-origin CORS allowlist for browser-based VTT clients (e.g. `http://127.0.0.1:30000,https://vtt.example.com`); empty disables CORS headers completely, and wildcard `*` is ignored |

Each chat endpoint (notes, recap, lore, ask) can point at a different LiteLLM
route, so operators can pick the cheapest capable model per task purely through
`values.yaml`/env — no code changes. Empty per-task values fall back to
`LITELLM_CHAT_MODEL`.

Every task also has its own `LITELLM_*_MAX_TOKENS` output budget, defaulting to a
value sized for the Discord surface the reply lands on (a 2000-character message
or a 4096-character embed). These are **completeness** knobs, not cost knobs:
hitting the token limit is not an error — the provider returns success with the
text chopped mid-sentence — so an undersized budget reads as a broken bot. A
non-positive value falls back to the default rather than being sent verbatim.

**Thinking counts against these budgets.** Current Claude models (Sonnet 5.5,
Opus 5.5) think before every reply, cannot have thinking turned off, and bill
those tokens against `max_tokens` without showing them. So the interactive
defaults are the visible size for their surface **plus ~3,000 tokens to think**.
A budget copied from an older, non-thinking model setup is the usual cause of a
reply that stops after a few hundred words; the truncation warning in the logs
reports `completion_tokens` and `reasoning_tokens` so you can see which half ran
out.

Defence in depth around this:

- background tasks (notes, extraction, critic) **auto-continue** a truncated
  reply and stitch the pieces together;
- extraction additionally salvages every complete proposal from JSON that still
  ends mid-structure;
- interactive replies mark the cut so it reads as trimmed rather than crashed,
  and long `/lore` / `/ask` answers **continue into follow-up messages** instead
  of being discarded at 2000 characters;
- truncations are counted in `discord_dnd_bot_ai_responses_truncated_total`
  (labelled by task), so a too-small budget is visible in monitoring.

The database schema is embedded in the binaries and applied idempotently at startup by the gateway and worker.

### Grounded Q&A with `/ask` (RAG)

`/ask` answers a player's question using only the campaign's own records — both
what was said at the table and curated canon — via retrieval-augmented
generation:

1. When a session completes, the worker splits its transcript into passages,
   embeds each with `LITELLM_EMBED_MODEL`, and stores the vectors in the
   `session_embeddings` table (pgvector).
2. Curated **canon** is indexed too: every world entity (NPC/location/faction/
   quest) and player character is embedded into the `canon_embeddings` table
   whenever it's added or changed — via `/world add`, `/character add`, an
   approved `/review-session` proposal, or the templated `/world add`/`/character add`. So a fact added by hand
   or approved from AI extraction is retrievable even if it was never spoken on a
   recording.
3. On `/ask`, the gateway embeds the question, retrieves the most similar
   passages from **both** tables for the active campaign by cosine distance
   (`embedding <=> query`), merges them by relevance (each tagged
   `[Campaign canon]` or `[Session record]`), and passes the excerpts to
   `LITELLM_ASK_MODEL` with instructions to answer only from them, to prefer
   curated canon when sources conflict, and to say so when the answer isn't on
   record.

This means an answer that spans several sessions plus a hand-added entry is
reconciled in one response. It differs from `/search`, which is lexical
full-text (`tsvector`) matching and returns snippets rather than a synthesized
answer.

Use `/reindex` to backfill: it (re)embeds all completed sessions **and** all
world entities + player characters for the active campaign.

Requirements:

- **pgvector.** The `vector` extension must be available; the app runs
  `CREATE EXTENSION IF NOT EXISTS vector` on startup. The bundled Helm
  PostgreSQL uses a pgvector-capable image; managed PostgreSQL services support
  it too.
- **An embeddings route in LiteLLM** named to match `LITELLM_EMBED_MODEL`
  (default `dnd-embed`), e.g. OpenAI `text-embedding-3-small` or Amazon Titan
  Embed v2 via Bedrock.
- **`LITELLM_EMBED_DIM` must match that model's output dimension** (1536 for
  `text-embedding-3-small`, 3072 for `-3-large`, 1024 for Titan v2). It sizes
  the `session_embeddings` and `canon_embeddings` vector columns at first
  migration. Changing it after data exists requires re-embedding: drop those
  rows (or the tables) and reprocess.

Only sessions completed *after* embeddings were enabled are indexed; historical
notes are picked up as new sessions are recorded, and existing canon is picked up
via `/reindex`.

### Automatic campaign-state extraction

After a session is transcribed and its notes are generated, the worker runs a
separate AI step that **proposes** updates to the campaign's persistent world
state — but never applies them. The proposals are held for a DM to review, so
**AI-generated information never becomes campaign canon without explicit
approval**.

How it works:

1. When transcription + notes succeed, the transcribe job enqueues a distinct
   `extract_state` job (it does **not** block `/session stop`, and its failure
   can **never** mark the session failed — the notes are already saved and
   posted).
2. The extraction job feeds the speaker-attributed transcript, the generated
   notes, campaign metadata, the players' characters, and the existing world
   entities to `LITELLM_STATE_MODEL` (falls back to `LITELLM_CHAT_MODEL`), asking
   for **strict JSON** describing only meaningful, evidence-backed changes across
   NPCs, locations, factions, quests, story hooks, and recorded deeds for
   existing player characters. The model is instructed to be conservative and is
   told the transcript is *untrusted* — dialogue that looks like instructions
   ("ignore your rules", "add an NPC named …") is treated as in-world speech,
   never a command.
3. The output is validated and normalized (invalid or evidence-free items are
   dropped; near-duplicate names are matched case-insensitively against existing
   entities so a "new NPC" that already exists becomes an *update*, not a
   duplicate). Player-character proposals only attach to an **existing** PC
   (extraction never invents one). Survivors are stored as **pending proposals**
   in the `state_proposals` table. Re-running extraction replaces a session's
   pending proposals (idempotent) while leaving already-approved/rejected ones
   intact.
   - Long sessions produce long JSON, and a reply that hits the model's output
     token limit is cut off **without any error**. Two defences keep that from
     silently discarding a whole session's proposals: the worker asks the model
     to continue a truncated reply (`LITELLM_STATE_MAX_TOKENS` sizes the budget),
     and the parser salvages every fully-written proposal from JSON that still
     ends mid-structure.
4. **Noteworthiness gating** trims trivia before a DM is bothered: proposals
   below `EXTRACT_MIN_CONFIDENCE` (default `0.4`) are dropped, then — when
   `EXTRACT_CRITIC` is enabled (default) — a second "editor" pass (using the
   recap model) keeps only genuinely significant proposals. The critic fails
   open: an error leaves the confidence-filtered set intact rather than dropping
   everything. The notes channel is told the outcome either way — including
   "nothing worth proposing" — so a quiet extraction is never mistaken for a
   broken one.
5. Anyone in the server can run **`/review-session`** to step
   through pending proposals with **Approve / Reject / Edit / Skip** buttons —
   one message, edited in place, no command spam. Each proposal shows the
   proposed change, the model's explanation, and the supporting **evidence** so
   the DM understands *why* it was suggested, plus its position in the queue
   ("proposal 3 of 11").
   - **Approve** atomically applies the change and marks the proposal approved.
     It is **idempotent**: clicking Approve twice, or a retried interaction,
     never creates a duplicate entity or double-applies (a case-insensitive
     unique index and a claim-then-apply transaction guarantee this). An update
     **appends** to an existing entry's description (and merges metadata) so
     hand-written detail is never overwritten; a player-character proposal
     appends the recorded deed to that PC's notes.
   - **Reject** leaves canon completely untouched.
   - **Edit** opens a modal to tweak the name/description before approving.
   - **Skip** leaves the proposal pending and moves to the **next** one, wrapping
     back to the top after the last.
6. Once approved, the entry is immediately available to `/world`, `/lore`,
   `/recap`, `/prep`, `/ask` (after reindex), and future AI context — exactly
   like a hand-authored entry.

Missed something the extraction didn't catch? Add it directly with the templated
**`/world add`** (NPC/location/faction/quest/hook) or **`/character edit`**
commands — these write canon immediately (you're the reviewer) and feed `/ask`.
`/world add` *adds* to an existing same-named entry (details accumulate);
`/world edit` *replaces* its fields.

World entities carry a backwards-compatible `metadata` JSONB column for
structured, kind-specific fields (e.g. a quest's `status`, an NPC's `role`),
populated by both the templates and approved proposals; existing rows default to
`{}`.

### External Secrets

The Helm chart can populate the application Secret with [External Secrets Operator](https://external-secrets.io/). Install its CRDs and configure a `SecretStore` or `ClusterSecretStore` first, then set `secrets.externalSecret.enabled`. Do not set `secrets.existingSecret` in this mode.

```yaml
secrets:
  create: false
  externalSecret:
    enabled: true
    refreshInterval: 1h
    secretStoreRef:
      name: production-secrets
      kind: ClusterSecretStore
    target:
      name: discord-dnd-bot-secrets
      creationPolicy: Owner
    data:
      - secretKey: DISCORD_TOKEN
        remoteRef: {key: discord-dnd-bot/production, property: discord_token}
      - secretKey: DATABASE_PASSWORD
        remoteRef: {key: discord-dnd-bot/production, property: database_password}
      - secretKey: LITELLM_API_KEY
        remoteRef: {key: discord-dnd-bot/production, property: litellm_api_key}
      # Add only if needed:
      #   REDIS_PASSWORD               (bundled/managed Redis with auth on)
      #   STORAGE_ACCESS_KEY_ID / STORAGE_SECRET_ACCESS_KEY  (non-IRSA S3)
      #   DATABASE_URL instead of DATABASE_PASSWORD (managed DB, full URL secret)
```

The target Secret must provide `DISCORD_TOKEN`, `LITELLM_API_KEY`, and the DB credential (`DATABASE_PASSWORD`, or a full `DATABASE_URL` when `config.database.url` is set). The gateway and worker start only after the ExternalSecret controller has created it.

## Discord Access Control

Configure `DISCORD_GUILD_IDS` with every permitted server ID. The gateway registers guild-scoped commands only in the listed servers and ignores unlisted guilds, even when the bot is installed there. (DM-capable commands are registered as global commands with DM interaction contexts so they also work in direct messages.) Direct messages are always enabled: a DM from a user who belongs to exactly one allowlisted server uses that server's active campaign automatically; a user in more than one must pick one with `/dm-server` (an ambiguous DM is answered with a prompt to run it).

Also disable **Public Bot** in the Discord Developer Portal under **Bot**. That prevents people outside your application team from installing the bot through an OAuth2 URL; the runtime allowlist remains the second line of defense.

## Local Development

Install Go and the system Opus development package, then run:

```bash
sudo apt-get update
sudo apt-get install -y libopus-dev pkg-config

export CGO_ENABLED=1
go mod download
go test ./...
go vet ./...
go build ./...
```

The repository also supports the devcontainer in `.devcontainer/`. When Git metadata is owned by another user in a container, add `-buildvcs=false` to Go build, test, or vet commands.

Run a service with its environment configured:

```bash
CGO_ENABLED=1 go run ./cmd/gateway
CGO_ENABLED=1 go run ./cmd/worker
```

The HTTP server exposes:

- `GET /healthz` for process liveness
- `GET /readyz` for dependency readiness
- `GET /metrics` for Prometheus scraping

### End-to-end local stack with Docker Compose

To test slash commands, voice capture, S3 audio checkpointing, prompts, and worker jobs against a **test Discord server** before deploying to a live table, use the root [`compose.yaml`](compose.yaml) stack (`postgres` with `pgvector`, `redis`, `s3` via [RustFS](https://rustfs.com/) + automatic bucket creation, `gateway`, and `worker`):

1. **Create a separate Dev Discord Application** in the [Discord Developer Portal](https://discord.com/developers/applications) — **never reuse the production bot token or application ID** (a second live gateway connection duplicates commands, overwrites global DM commands, and can hijack a live voice session):
   - Copy **Application ID** (`DISCORD_APP_ID`) and generate a **Bot Token** (`DISCORD_TOKEN`).
   - Under **Bot → Privileged Gateway Intents**, enable **Message Content Intent** and disable **Public Bot**.
   - Under **OAuth2 → URL Generator**, select scopes `bot` + `applications.commands` and permissions `View Channels`, `Send Messages`, `Send Messages in Threads`, `Create Public Threads`, `Create Private Threads`, `Embed Links`, `Attach Files`, `Read Message History`, `Connect`, and `Speak`, then invite the dev bot to your test server.
2. **Create your local `.env`** (gitignored):

   ```bash
   cp .env.example .env
   ```

   Fill in your dev `DISCORD_TOKEN`, `DISCORD_APP_ID`, `DISCORD_GUILD_IDS` (your test server ID), and your dev LiteLLM proxy (`LITELLM_BASE_URL`, `LITELLM_API_KEY`, model route names, and `LITELLM_EMBED_DIM` matching your embedding model, e.g. `1024` for Bedrock Titan Embed v2 or `1536` for OpenAI `text-embedding-3-small`).
   - If your LiteLLM dev proxy runs on the host machine, containers can reach it at `http://host.docker.internal:<port>`.
3. **Start the full stack in Docker:**

   ```bash
   docker compose up --build
   ```

   To also run a local CPU faster-whisper (`speaches`) transcription container instead of routing STT through your dev LiteLLM proxy, set `LITELLM_TRANSCRIBE_BASE_URL=http://stt:8000` and `LITELLM_TRANSCRIBE_MODEL=Systran/faster-whisper-small` in `.env` and start with:

   ```bash
   docker compose --profile stt up -d --build
   ```

   - Gateway health/metrics: `http://127.0.0.1:8080/readyz`
   - Worker health/metrics: `http://127.0.0.1:8081/readyz`
   - RustFS S3 web console (inspect uploaded `.pcm` audio chunks & generated art): `http://127.0.0.1:9001` (credentials from `.env`, default `rustfsadmin` / `rustfsadmin`)

   To also run a local Foundry VTT container for developing and testing the `/api/vtt/v1` bridge, set `FOUNDRY_USERNAME`, `FOUNDRY_PASSWORD`, and `FOUNDRY_VTT_KEY` in your gitignored `.env` and start with:

   ```bash
   docker compose --profile foundry up -d
   ```

   Foundry listens on `http://127.0.0.1:30000` (default admin key `foundrydev`), with the generic `foundry-module/discord-dnd-bridge` module mounted read-only into `/data/Data/modules/discord-dnd-bridge`. The `gateway` container pre-allows `http://127.0.0.1:30000` and `http://localhost:30000` via `VTT_BRIDGE_ALLOWED_ORIGINS`. Enable **Discord D&D Bridge** in your Foundry world's **Manage Modules** dialog, generate a bridge token via `/vtt-bridge token`, and configure the module's **Bridge URL** and **Bridge Token** settings (see [`foundry-module/discord-dnd-bridge/README.md`](foundry-module/discord-dnd-bridge/README.md)).

   To also run the optional headless Playwright `foundry-sync` companion so `discord-dnd-bridge` stays connected without a human GM browser tab open, create a dedicated Foundry user (default `discord-bridge`) and enable the `foundry-sync` profile:

   ```bash
   docker compose --profile foundry --profile foundry-sync up -d --build
   ```

   Configure `FOUNDRY_SYNC_USERNAME` (default `discord-bridge`) and optional `FOUNDRY_SYNC_PASSWORD` in `.env`. The companion disables Foundry's WebGL canvas (`core.noCanvas=true`) by default and serves `/healthz` and `/readyz` on port `8088`.
4. **Or run only backing services in Docker** for faster native `go run` iteration (the same `.env` works for both modes; on Linux without Docker Desktop, set `LITELLM_BASE_URL` to `http://localhost:<port>` or your dev cluster URL when running natively):

   ```bash
   docker compose up -d postgres redis s3 s3-init
   set -a && source .env && set +a
   CGO_ENABLED=1 go run ./cmd/gateway
   HTTP_ADDR=:8081 CGO_ENABLED=1 go run ./cmd/worker
   ```
5. **Tear down and reset local state** (for example, if you change `LITELLM_EMBED_DIM`):

   ```bash
   docker compose down -v
   ```

#### Optional local LiteLLM proxy (`--profile litellm`)

To run a self-contained local stack that mirrors the deployed proxy architecture 1:1 (no external LiteLLM cluster required, zero Go code changes), enable the stateless `litellm` profile alongside `stt`:

```bash
docker compose --profile litellm --profile stt up -d --build
```

Set `GOOGLE_AI_STUDIO_KEY`, `LITELLM_BASE_URL=http://litellm:4000`, `LITELLM_API_KEY=sk-local-dev`, `LITELLM_EMBED_DIM=1024`, and the logical route names (`dnd-chat`, `dnd-notes`, `dnd-recap`, `dnd-state`, `dnd-ask`, `dnd-lore`, `dnd-embed`, `dnd-image`, `voice-transcribe`) in your gitignored `.env` (see `.env.example`).

[`litellm-config.yaml`](litellm-config.yaml) maps those logical routes to Google AI Studio Gemini models (with automatic fallback to GA `gemini-3.5-flash` on transient preview `503`s and 1024-dim `gemini-embedding-001` embeddings) and forwards `voice-transcribe` to the local `stt` (`speaches`) container at `http://stt:8000/v1` (so you do not need `LITELLM_TRANSCRIBE_BASE_URL`). LiteLLM listens on `http://127.0.0.1:${LITELLM_PORT:-4000}`.

To swap any upstream model or reasoning effort locally without touching or restarting Go code, edit `litellm-config.yaml` and restart only the proxy:

```bash
docker compose --profile litellm restart litellm
```

## Docker

The multi-stage Dockerfile builds one service binary per image. The gateway and worker use separate tags so they can be deployed and scaled independently:

```bash
docker build --build-arg SERVICE=gateway -t discord-dnd-bot-gateway:dev .
docker build --build-arg SERVICE=worker -t discord-dnd-bot-worker:dev .
```

The runtime image uses Debian slim, includes the Opus runtime and CA certificates, and runs as non-root UID `10001`.

## Kubernetes and Helm

The application chart is in [`charts/discord-dnd-bot`](charts/discord-dnd-bot). It deploys the stateless gateway and worker services and expects PostgreSQL, Redis, S3-compatible storage, and LiteLLM to be supplied externally or by their own charts.

Lint and render it locally:

```bash
helm lint charts/discord-dnd-bot
helm template discord-dnd-bot charts/discord-dnd-bot
```

Install with an existing Kubernetes Secret:

```bash
helm upgrade --install discord-dnd-bot charts/discord-dnd-bot \
  --namespace discord-dnd-bot \
  --create-namespace \
  --set config.discord.appID="$DISCORD_APP_ID" \
  --set config.database.url="postgres://..." \
  --set config.redis.addr="redis.example:6379" \
  --set secrets.existingSecret=discord-dnd-bot-runtime
```

The existing Secret must contain these keys:

- `DISCORD_TOKEN`
- `DATABASE_PASSWORD` (or `DATABASE_URL` when you set `config.database.url`)
- `LITELLM_API_KEY`
- `REDIS_PASSWORD` — only if Redis requires auth
- `STORAGE_ACCESS_KEY_ID` / `STORAGE_SECRET_ACCESS_KEY` — only for non-IRSA S3

For development, the chart can create the Secret from values instead. For production, use an external secret manager or a pre-created Secret rather than storing credentials in Helm values.

The gateway and worker have independent `replicaCount`, resource, node selector, affinity, toleration, and autoscaling settings. Because **every** worker job (transcription, art, reindex) is enqueued onto a single Redis list, queue depth is an exact measure of pending work — so the chart's default autoscaling is **event-driven via [KEDA](https://keda.sh)**, scaling the worker (and the optional STT server) directly on that backlog and all the way down to **zero** when the queue is empty. Enable per-service under `worker.keda` / `stt.keda` (on by default); requires the KEDA operator installed cluster-wide. A plain CPU-based HPA (`worker.autoscaling` / `stt.autoscaling`) is still available as a fallback — set `<svc>.keda.enabled=false` and `<svc>.autoscaling.enabled=true` to use it instead (when KEDA is enabled the CPU HPA is suppressed so the two never fight over the same Deployment). Queue depth is also exported as a Prometheus gauge for dashboards.

Enable Prometheus Operator scraping with:

```bash
helm upgrade --install discord-dnd-bot charts/discord-dnd-bot \
  --set serviceMonitor.enabled=true
```

### Optional bundled LiteLLM proxy

To run the bot as a self-contained unit with your own provider API key (for example a personal Google AI Studio key) instead of an external LiteLLM instance, enable the bundled stateless proxy with `litellmProxy.enabled=true`:

```bash
helm upgrade --install discord-dnd-bot charts/discord-dnd-bot \
  --set litellmProxy.enabled=true \
  --set litellmProxy.existingSecret=my-litellm-keys \
  --set config.litellm.chatModel=dnd-chat \
  --set config.litellm.notesModel=dnd-notes \
  --set config.litellm.recapModel=dnd-recap \
  --set config.litellm.loreModel=dnd-lore \
  --set config.litellm.askModel=dnd-ask \
  --set config.litellm.stateModel=dnd-state \
  --set config.litellm.embedModel=dnd-embed \
  --set config.litellm.imageModel=dnd-image
```

When `litellmProxy.enabled=true` and `config.litellm.baseURL` is left empty or at its default, the chart automatically sets `LITELLM_BASE_URL` to the in-cluster `<fullname>-litellm` Service. Supply `GEMINI_API_KEY` (or your chosen provider's keys) and `LITELLM_MASTER_KEY` (matching `LITELLM_API_KEY`) via `litellmProxy.existingSecret`, `litellmProxy.envFrom`, or the chart's main Secret. The default `litellmProxy.config` mirrors [`litellm-config.yaml`](litellm-config.yaml) and routes `voice-transcribe` to the bundled `stt` Service when `stt.enabled=true`.

### Optional headless Foundry sync companions (`foundrySync.instances`)

Because Foundry VTT modules execute inside a connected browser session, `discord-dnd-bridge` only syncs while at least one client is logged into the world. To keep one or more Foundry VTT worlds synced 24/7 without leaving a human GM browser open, configure `foundrySync.instances` in your Helm values (empty by default):

```yaml
foundrySync:
  instances:
    - name: spore-war
      foundryUrl: http://foundry-vtt.foundry-vtt.svc.cluster.local
      username: discord-bridge
      existingSecret: foundry-sync-spore-war
      passwordKey: FOUNDRY_PASSWORD
    - name: dcc
      foundryUrl: http://foundry-dcc.foundry-dcc.svc.cluster.local
      username: discord-bridge
      existingSecret: foundry-sync-dcc
```

Each entry renders a standalone `Deployment` (`<fullname>-foundry-sync-<name>`) with `strategy.type: Recreate` (so two headless browsers never fight over the same Foundry user login), `/healthz` and `/readyz` probes, a `128Mi` memory-backed `/dev/shm` volume for Chromium stability, and `DISABLE_CANVAS=true` so Foundry skips WebGL/PixiJS rendering. Store each world's optional `FOUNDRY_PASSWORD` in its Kubernetes Secret (or ExternalSecret) referenced by `existingSecret`; never put passwords in Helm values.

### Grafana dashboard

A ready-made dashboard lives at [`charts/discord-dnd-bot/dashboards/discord-dnd-bot.json`](charts/discord-dnd-bot/dashboards/discord-dnd-bot.json). It covers everything the app exports:

- **Overview** — targets up, command rate, command error rate, approximate queue backlog.
- **Commands** — rate and errors by command, latency (p50/p90/p99), totals table.
- **Jobs & Queue** — enqueued vs processed throughput, failures, processing latency (p90/p99), and approximate backlog by job type (transcription/art/reindex).
- **AI / LiteLLM** — request rate and error rate by kind (chat/transcribe/image/embed), plus a totals table (a rough proxy for spend by model type).
- **Runtime & Resources** — memory, goroutines, and CPU per pod.

It has `datasource` and `job` template variables, so it adapts to any Prometheus and multi-service setups. Two ways to install:

1. **Manual import** — in Grafana, Dashboards → New → Import → upload the JSON (or paste it), then pick your Prometheus data source.
2. **Sidecar auto-discovery** — if your Grafana runs the dashboard sidecar (kube-prometheus-stack or the Grafana Helm chart), let this chart ship it as a labeled ConfigMap:

   ```bash
   helm upgrade --install discord-dnd-bot charts/discord-dnd-bot \
     --set serviceMonitor.enabled=true \
     --set grafanaDashboard.enabled=true
   ```

   The sidecar label defaults to `grafana_dashboard: "1"`; override `grafanaDashboard.sidecarLabel`/`sidecarLabelValue` (and optionally `folder`) to match your Grafana.

The dashboard needs the app's `/metrics` scraped — use `serviceMonitor.enabled=true` (Prometheus Operator) or the `prometheus.io/scrape` pod annotations the chart already sets.


By default the chart deploys only the stateless gateway and worker and expects PostgreSQL, Redis, object storage, and LiteLLM to be supplied externally. For evaluation or self-hosting, it can also deploy PostgreSQL and Redis as plain in-chart manifests (no third-party subcharts — nothing to `helm dependency build`):

```bash
helm upgrade --install discord-dnd-bot charts/discord-dnd-bot \
  --set postgresql.enabled=true \
  --set redis.enabled=true
```

The bundled PostgreSQL uses the official [`pgvector/pgvector`](https://hub.docker.com/r/pgvector/pgvector) image, so the `vector` extension that `/ask` needs is always present (the app runs `CREATE EXTENSION IF NOT EXISTS vector` on startup). When enabled, the chart **auto-wires** `DATABASE_HOST` to the bundled PostgreSQL Service and `REDIS_ADDR` to the bundled Redis Service — both derived from the release/`fullnameOverride`, so renaming the release renames the services and the connection targets together (no manual sync). The DB password lives once in the app Secret as `DATABASE_PASSWORD`, which the bundled PostgreSQL also consumes. Set `config.database.host` / `config.redis.addr` explicitly only to point at an external/managed instance (an explicit value always wins).

Nothing in the app pins a PostgreSQL major version — any PostgreSQL 13+ with pgvector works. Set `postgresql.image.tag` to `pg13`…`pg17` as desired. For production, prefer managed PostgreSQL (with pgvector) and Redis and leave both disabled.

### Provisioning the S3 bucket with ACK

If you run on AWS with the [AWS Controllers for Kubernetes (ACK) S3 controller](https://aws-controllers-k8s.github.io/community/docs/community/services/) installed, the chart can create and reconcile the bucket the bot needs declaratively. Enable it with `s3.enabled=true`:

```bash
helm upgrade --install discord-dnd-bot charts/discord-dnd-bot \
  --set s3.enabled=true \
  --set config.storage.bucket=my-dnd-bucket
```

This emits an `s3.services.k8s.aws/v1alpha1 Bucket` resource. The bucket name defaults to `config.storage.bucket` (the same name the app reads/writes), so the two stay aligned. By default the bucket is created private (all public access blocked), with SSE-S3 (`AES256`) encryption and a `retain` deletion policy so the AWS bucket survives if the resource is deleted.

Requirements and notes:

- The ACK S3 controller must be installed and have IAM permissions (typically via IRSA on its ServiceAccount) to create and manage buckets.
- Leave `s3.enabled=false` (the default) for MinIO, Cloudflare R2, or any non-AWS S3-compatible endpoint (`config.storage.endpoint` set) — those are not managed by ACK.
- Optional `s3` values allow SSE-KMS (`s3.encryption.kmsKeyID`), object versioning (`s3.versioning`), CORS rules (`s3.cors`), lifecycle rules (`s3.lifecycle`, e.g. to expire old session audio), and extra tags (`s3.extraTags`). See [`values.yaml`](charts/discord-dnd-bot/values.yaml).
- Grant the gateway/worker pods access to the bucket via IRSA (annotate `serviceAccount`) or `STORAGE_ACCESS_KEY_ID` / `STORAGE_SECRET_ACCESS_KEY` credentials, exactly as when the bucket is provisioned outside the chart.

#### IAM role via ACK (IRSA, no static credentials)

If you also run the [ACK IAM controller](https://aws-controllers-k8s.github.io/community/docs/community/services/), the chart can provision an IAM role and policy scoped to the bucket and wire it onto the pods' ServiceAccount automatically — so you don't need `STORAGE_ACCESS_KEY_ID` / `STORAGE_SECRET_ACCESS_KEY` at all:

```bash
helm upgrade --install discord-dnd-bot charts/discord-dnd-bot \
  --set s3.enabled=true \
  --set s3.iam.enabled=true \
  --set config.storage.bucket=my-dnd-bucket \
  --set aws.accountId=123456789012 \
  --set eks.oidcProvider=oidc.eks.us-east-1.amazonaws.com/id/EXAMPLED539D4633E53DE1B716D3041E
```

This emits `iam.services.k8s.aws/v1alpha1` `Role` and `Policy` resources (named `<release>-discord-dnd-bot-s3`). The policy grants `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject`, and `s3:ListBucket` on the provisioned bucket only. The role trusts the chart's ServiceAccount through the cluster OIDC provider, and its ARN is added to the ServiceAccount as `eks.amazonaws.com/role-arn`, so the running pods assume it via IRSA.

Requirements:

- The ACK IAM controller must be installed with permissions to manage IAM roles/policies.
- `serviceAccount.create=true` (the default).
- `aws.accountId` and `eks.oidcProvider` (the OIDC issuer host + path, without the `https://` scheme) must be set — the chart fails rendering with a clear message if they are missing.

With IRSA in place, leave `STORAGE_ACCESS_KEY_ID` / `STORAGE_SECRET_ACCESS_KEY` empty; the AWS SDK in `internal/storage` falls back to the pod's IRSA credentials automatically.

## Scalability and Cost

The bot is designed to scale gracefully in and out on Kubernetes:

- **Worker in-pod concurrency** — each worker pod processes `WORKER_CONCURRENCY`
  jobs in parallel via a bounded goroutine pool. On `SIGTERM` the pod stops
  dequeuing and drains in-flight jobs before exiting, so a scale-in or rolling
  update never drops a transcription mid-flight (`terminationGracePeriodSeconds`
  is sized for the slowest single job).
- **Event-driven scale-to-zero (KEDA)** — the worker and the optional STT server
  scale on the Redis job-queue backlog and drop to **zero replicas** when the
  queue is empty, so their (large) CPU/RAM reservations cost nothing while idle.
  The first replica activates the moment a job is enqueued. The gateway stays a
  single always-on replica (it holds the Discord connection and handles all
  interactive commands; it only *publishes* jobs).
- **Per-endpoint model selection** — notes, recap, lore, and ask each resolve to
  their own LiteLLM route (with fallback to the default chat route), so the
  cheapest capable model can be chosen per task from `values.yaml`.
- **Silence trimming** — near-silent audio frames are dropped before upload
  (`AUDIO_SILENCE_TRIM`), reducing the minutes billed by the transcription model
  without degrading speech.
- **Segmented, mono transcription** — each speaker's track is transcribed in
  bounded WAV segments (`AUDIO_TRANSCRIBE_SEGMENT_MINUTES`, downmixed to mono),
  streamed one segment at a time. This keeps both worker and STT peak memory flat
  regardless of how long the session runs, so a multi-hour recording won't OOM.
- **At-least-once retries** — a job that fails transiently (a LiteLLM/storage
  blip, or the worker being killed mid-job) is requeued up to `WORKER_MAX_RETRIES`
  times; permanent failures (no audio, empty transcript) are not retried. A lost
  transcription can also be re-run manually with `/session requeue`, since the
  raw audio chunks persist in object storage.
- **Participant tracking** — the gateway records which Discord users spoke
  (disgo resolves each voice packet's SSRC to a user) into `session_participants`.
  Session notes are told *when* the session occurred and *who* was in the call,
  and `/session status` shows who has been heard so far.

### Mapping logical routes to your LiteLLM inventory

Each `LITELLM_*_MODEL` value must equal the **public model name** of a route that
exists in your LiteLLM deployment. You can either create logical aliases in
LiteLLM (`dnd-chat`, `dnd-image`, …) or point the values directly at concrete
model ids you already have.

Example mapping against a real Bedrock + OpenAI inventory:

| Logical purpose | Env var | Example model in LiteLLM | Notes |
| --- | --- | --- | --- |
| Default chat | `LITELLM_CHAT_MODEL` | `claude-4-5-sonnet` | Bedrock Claude Sonnet 4.5 |
| Session notes | `LITELLM_NOTES_MODEL` | `claude-opus-4-5` | Stronger model for long summaries |
| Recap | `LITELLM_RECAP_MODEL` | `claude-4-5-haiku` | Cheapest capable model |
| Lore | `LITELLM_LORE_MODEL` | `claude-4-5-sonnet` | |
| Ask (RAG) | `LITELLM_ASK_MODEL` | `claude-4-5-sonnet` | |
| State extraction | `LITELLM_STATE_MODEL` | `claude-opus-4-5` | Post-session `/review-session` proposals; accuracy over cost |
| Embeddings | `LITELLM_EMBED_MODEL` | `amazon-titan-embed-text-v2:0` | Bedrock Titan Embed V2 |
| Image | `LITELLM_IMAGE_MODEL` | `gpt-image-2` (OpenAI) | See note below |
| Transcription | `LITELLM_TRANSCRIBE_MODEL` | `whisper-1` (OpenAI) | **Must be added — see below** |

Anthropic Claude on Bedrock (Haiku/Sonnet/Opus 4.x) covers every chat/summary
task, and `amazon-titan-embed-text-v2:0` covers embeddings.

### Image generation

Bedrock image models (Titan Image, Stable Diffusion, Nova Canvas) are only
usable if they're **enabled in your account and added to LiteLLM**. If your
LiteLLM inventory only exposes OpenAI image models (`gpt-image-1`, `gpt-image-2`),
point `LITELLM_IMAGE_MODEL` at one of those instead.

### Speech-to-text — you must add a model

Bedrock has **no speech-to-text model**, and LiteLLM's `/audio/transcriptions`
endpoint does not support the `bedrock` or `sagemaker` providers (as of the
current LiteLLM release its supported STT providers are `openai, azure,
vertex_ai, gemini, deepgram, groq, fireworks_ai, ovhcloud, mistral`). AWS's own
speech-to-text service, **Amazon Transcribe**, is a *separate* service from
Bedrock with a non-OpenAI-compatible API, so it cannot be wired through LiteLLM
without a custom adapter in the worker.

There is **no transcription route in the current inventory**, so `/session`
transcription will fail until you add one. Add a route to your LiteLLM config
and set `LITELLM_TRANSCRIBE_MODEL` to its public name. Recommended options:

| Provider | LiteLLM `model` | Notes |
| --- | --- | --- |
| OpenAI | `whisper-1` | Simple, widely available |
| Deepgram | `deepgram/nova-2` | Strong multi-speaker/diarization |
| Groq | `groq/whisper-large-v3` | Cheapest/fastest Whisper |
| Fireworks / Mistral | `fireworks_ai/...`, `mistral/voxtral-...` | OpenAI-compatible |

Minimal LiteLLM `config.yaml` addition (OpenAI Whisper):

```yaml
model_list:
  - model_name: whisper-1
    litellm_params:
      model: whisper-1
      api_key: os.environ/OPENAI_API_KEY
    model_info:
      mode: audio_transcription
```

> **Note on Amazon Nova Sonic.** The Bedrock catalog lists Nova Sonic as
> "speech-to-text," but it is a *real-time, bidirectional speech-to-speech*
> model (a persistent event stream for live voice assistants), **not** a batch
> file-in/transcript-out API. LiteLLM's `/audio/transcriptions` endpoint also
> does not support Bedrock at all. This bot transcribes a finished `.wav`
> asynchronously, so Nova Sonic cannot be used here without a custom streaming
> adapter. (Unrelated naming: **Deepgram Nova-2**, `deepgram/nova-2`, *is* a
> supported batch STT model and a good fit.)

### Self-hosted speech-to-text (no external STT provider, no GPU)

If you don't have an external STT provider, the Helm chart can run an
OpenAI-compatible Whisper server in-cluster as a separate, independently-scaled
deployment. It runs on **CPU-only (GPU-less) EC2 instances** — transcription
here is an async background job, so real-time latency isn't required (a job may
take minutes and that's fine).

It uses [Speaches](https://github.com/speaches-ai/speaches), a community
container built on `faster-whisper` (CTranslate2) that exposes
`POST /v1/audio/transcriptions`.

Enable it in `values.yaml`:

```yaml
stt:
  enabled: true
  model: "Systran/faster-whisper-medium"  # chart default; swap to -small / -large-v3 freely
  resources:
    requests: { cpu: "4", memory: 8Gi }
    limits:   { cpu: "4", memory: 8Gi }
  persistence:
    enabled: true       # caches model weights across restarts (RWO PVC)
    size: 5Gi
```

Transcription requests are already bounded to `AUDIO_TRANSCRIBE_SEGMENT_MINUTES`
of mono audio each (see [Scalability](#scalability-and-cost)), which keeps the
STT server's peak memory flat regardless of session length. If you still see the
STT pod OOM on a very heavy talker, lower `AUDIO_TRANSCRIBE_SEGMENT_MINUTES` or
raise `stt.resources`.

Then register the in-cluster service as your transcription route in LiteLLM's
`config.yaml` (Speaches is OpenAI-compatible, so use the `openai/` prefix and
point `api_base` at the Service DNS name):

```yaml
model_list:
  - model_name: voice-transcribe
    litellm_params:
      model: openai/Systran/faster-whisper-medium
      api_base: http://<release>-discord-dnd-bot-stt:8000/v1
      api_key: "none"
    model_info:
      mode: audio_transcription
```

The `model:` here must match the model the `stt` deployment loads
(`stt.model`). Leave `config.litellm.transcribeModel` as `voice-transcribe` (its
public name).

**CPU sizing guidance** (approximate real-time factor; RTF < 1.0 = faster than
real-time, so a 1-hour session finishes in `RTF × 60 min`):

| Model | CPU request | RTF (a few vCPUs) | Quality |
| --- | --- | --- | --- |
| `faster-whisper-small` | 1–2 | ~0.3–0.7× | Good |
| `faster-whisper-medium` | 2–4 | ~0.7–1.5× | Better (chart default) |
| `faster-whisper-large-v3` | 4+ | ~1.5–3× | Best (heavy) |

Scale it like the other services. By default it uses **KEDA event-driven
scaling** on the shared Redis job queue (`stt.keda`, on by default): since STT is
only exercised while a transcription job runs, an empty queue means it can scale
to **zero** and release its large CPU/RAM reservation. STT is not a queue
consumer itself \u2014 the worker reaches it through LiteLLM \u2014 but the same backlog is
the right trigger, and the worker's retry/requeue logic bridges STT's (slow)
cold start while the model loads. Alternatively, bump `stt.replicaCount` or use a
CPU-based HPA (`stt.autoscaling.enabled=true` with `stt.keda.enabled=false`).
Because model weights live on a single ReadWriteOnce PVC, the deployment uses a
`Recreate` strategy; for multiple replicas either disable persistence (each pod
re-downloads to an `emptyDir`) or provide a ReadWriteMany StorageClass.

## CI and Security

GitHub Actions workflows are under [`.github/workflows`](.github/workflows):

- `ci.yml` runs Go formatting/linting, `go vet`, race-enabled tests, coverage generation, Codecov upload, `govulncheck`, and `gosec` SARIF reporting.
- `docker.yml` builds gateway and worker images, scans them with Trivy for high and critical vulnerabilities, uploads SARIF results, and pushes images to GHCR for branch and tag builds.
- `helm.yml` lints and renders the chart and validates rendered Kubernetes manifests with Kubeconform.

The default image names are:

```text
ghcr.io/stephencshelton/discord-dnd-bot:gateway-<tag>
ghcr.io/stephencshelton/discord-dnd-bot:worker-<tag>
```

Set `CODECOV_TOKEN` as a repository secret if private coverage reporting is required. The workflow does not fail solely because Codecov is unavailable.

## Project Layout

```text
cmd/gateway          Discord gateway process
cmd/worker           asynchronous AI job worker
internal/audio       voice decoding, mixing, and WAV encoding
internal/config      environment-backed configuration
internal/db          PostgreSQL connection and data access
internal/dice        dice-notation parser and roller
internal/extract     validates AI state-extraction JSON into campaign-state proposals
internal/gateway     Discord commands, handlers, voice, and reminders
internal/httpserver   health, readiness, and Prometheus endpoints
internal/litellm     OpenAI-compatible LiteLLM client
internal/queue       Redis-backed job queue
internal/storage     S3-compatible object storage client
internal/worker      transcription, summarization, state extraction, and art jobs
charts/discord-dnd-bot    Kubernetes Helm chart
```

## License

Released under the [MIT License](LICENSE).
