// Package config loads all runtime configuration from the environment.
//
// Shared by every service (gateway, worker, api) for uniform, 12-factor
// config: everything comes from env vars, mapping cleanly to Kubernetes
// ConfigMaps/Secrets. Nothing is read from disk.
package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/kelseyhightower/envconfig"
)

// Config is the fully-resolved configuration for a discord-dnd-bot process.
type Config struct {
	// Service identifies which binary is running (gateway|worker|api). Used for
	// logging and metrics labels.
	Service string `envconfig:"SERVICE" default:"gateway"`

	// LogLevel controls slog verbosity: debug|info|warn|error.
	LogLevel string `envconfig:"LOG_LEVEL" default:"info"`

	// HTTPAddr is the address the health/metrics server binds to.
	HTTPAddr string `envconfig:"HTTP_ADDR" default:":8080"`

	Discord    DiscordConfig
	Database   DatabaseConfig
	Redis      RedisConfig
	Storage    StorageConfig
	LiteLLM    LiteLLMConfig
	Audio      AudioConfig
	Worker     WorkerConfig
	Extraction ExtractionConfig
	Broadcast  BroadcastConfig
	VTT        VTTConfig
}

// DiscordConfig holds Discord bot credentials and behavior toggles.
type DiscordConfig struct {
	// Token is the bot token. Required for the gateway service.
	Token string `envconfig:"DISCORD_TOKEN"`
	// AppID is the application (client) ID, used for registering slash commands.
	AppID string `envconfig:"DISCORD_APP_ID"`
	// GuildID is kept for single-guild dev setups; prefer GuildIDs in production.
	GuildID string `envconfig:"DISCORD_GUILD_ID"`
	// GuildIDs registers commands only in the listed guilds. Empty disables
	// guild integrations.
	GuildIDs []string `envconfig:"DISCORD_GUILD_IDS"`
	// AllowDirectMessages is DEPRECATED and no longer consulted: DMs are always
	// enabled. Retained so existing env/values with DISCORD_ALLOW_DIRECT_MESSAGES
	// still parse. Remove after the setting is dropped from deployments.
	AllowDirectMessages bool `envconfig:"DISCORD_ALLOW_DIRECT_MESSAGES" default:"false"`
	// DisableDAVE controls Discord's DAVE end-to-end voice encryption. Default
	// false (DAVE ENABLED) via the pure-Go thomas-vilte/dave-go backend.
	//
	// Earlier every incoming packet failed to DAVE-decrypt; the root cause was a
	// disgo bug (RTP padding bit masked as 0x04 instead of 0x20 — disgo #593,
	// fixed in #594) that left RTP padding attached and pushed the DAVE frame
	// marker off the end of the buffer. Fixed by upgrading disgo past that PR.
	//
	// Set DISCORD_DISABLE_DAVE=true to fall back to the noop session (advertises
	// DAVE v0): voice is then only transport-encrypted. Kept as an escape hatch.
	DisableDAVE bool `envconfig:"DISCORD_DISABLE_DAVE" default:"false"`
	// FeedbackDMUserID is the Discord user ID that receives a DM whenever someone
	// submits /feedback. Feedback is always stored in the DB regardless; this is
	// just a real-time notification. Empty disables the DM (DB-only).
	FeedbackDMUserID string `envconfig:"DISCORD_FEEDBACK_DM_USER_ID" default:"396406966458515460"`
}

// AllowedGuildIDs returns the configured command allowlist with empty and
// duplicate values removed. The legacy single-guild setting is a fallback.
func (c DiscordConfig) AllowedGuildIDs() []string {
	ids := c.GuildIDs
	if len(ids) == 0 && c.GuildID != "" {
		ids = []string{c.GuildID}
	}

	seen := make(map[string]struct{}, len(ids))
	allowed := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		allowed = append(allowed, id)
	}
	return allowed
}

// DatabaseConfig holds PostgreSQL connection settings. Either provide a full
// URL, or the discrete parts (Host/Port/User/Password/Name/SSLMode) and let the
// bot assemble the DSN — the latter keeps the password out of a hand-built URL
// so only DATABASE_PASSWORD needs to be a secret.
type DatabaseConfig struct {
	// URL is a full libpq/pgx connection string. When set it takes precedence
	// over the discrete fields below.
	URL string `envconfig:"DATABASE_URL"`

	// Discrete connection parts, used to build the DSN when URL is empty.
	Host     string `envconfig:"DATABASE_HOST" default:"localhost"`
	Port     int    `envconfig:"DATABASE_PORT" default:"5432"`
	User     string `envconfig:"DATABASE_USER" default:"discord_dnd_bot"`
	Password string `envconfig:"DATABASE_PASSWORD" default:"discord_dnd_bot"`
	Name     string `envconfig:"DATABASE_NAME" default:"discord_dnd_bot"`
	SSLMode  string `envconfig:"DATABASE_SSLMODE" default:"disable"`

	MaxConns        int32         `envconfig:"DATABASE_MAX_CONNS" default:"10"`
	ConnMaxLifetime time.Duration `envconfig:"DATABASE_CONN_MAX_LIFETIME" default:"1h"`
}

// DSN returns the connection string: DATABASE_URL if provided, otherwise a URL
// assembled from the discrete parts (with the password percent-escaped).
func (c DatabaseConfig) DSN() string {
	if strings.TrimSpace(c.URL) != "" {
		return c.URL
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(c.User, c.Password),
		Host:     fmt.Sprintf("%s:%d", c.Host, c.Port),
		Path:     "/" + c.Name,
		RawQuery: "sslmode=" + url.QueryEscape(c.SSLMode),
	}
	return u.String()
}

// RedisConfig holds Redis connection settings used for the job queue and cache.
type RedisConfig struct {
	Addr     string `envconfig:"REDIS_ADDR" default:"localhost:6379"`
	Password string `envconfig:"REDIS_PASSWORD"`
	DB       int    `envconfig:"REDIS_DB" default:"0"`
}

// StorageConfig holds S3-compatible object storage settings (MinIO/S3/R2).
// Raw session audio and generated art are stored here rather than in the DB.
type StorageConfig struct {
	Endpoint        string `envconfig:"STORAGE_ENDPOINT"` // empty => real AWS S3
	Region          string `envconfig:"STORAGE_REGION" default:"us-east-1"`
	Bucket          string `envconfig:"STORAGE_BUCKET" default:"discord-dnd-bot"`
	AccessKeyID     string `envconfig:"STORAGE_ACCESS_KEY_ID"`
	SecretAccessKey string `envconfig:"STORAGE_SECRET_ACCESS_KEY"`
	// UsePathStyle is required for MinIO and most S3-compatible services.
	UsePathStyle bool `envconfig:"STORAGE_USE_PATH_STYLE" default:"true"`
}

// LiteLLMConfig points at the LiteLLM proxy, which presents an OpenAI-compatible
// API so one base URL + key fronts every model. Each endpoint (notes, recap,
// lore, transcribe, image, embeddings) has its own model setting so operators
// can pick the cheapest capable model per task without code changes.
type LiteLLMConfig struct {
	BaseURL string `envconfig:"LITELLM_BASE_URL" default:"http://litellm:4000"`
	// TranscribeBaseURL optionally routes /v1/audio/transcriptions to a
	// dedicated OpenAI-compatible STT endpoint (e.g. a local faster-whisper /
	// speaches container in Docker Compose) while chat, notes, and embeddings
	// stay on BaseURL. Empty falls back to BaseURL via TranscribeURL().
	TranscribeBaseURL string `envconfig:"LITELLM_TRANSCRIBE_BASE_URL"`
	APIKey            string `envconfig:"LITELLM_API_KEY"`

	// ChatModel is the default chat route used when a task-specific model below
	// is left empty. Retained for backward compatibility.
	ChatModel string `envconfig:"LITELLM_CHAT_MODEL" default:"dnd-chat"`

	// Task-specific chat routes. Empty values fall back to ChatModel via the
	// resolver methods, so existing single-model deployments keep working.
	NotesModel string `envconfig:"LITELLM_NOTES_MODEL"`
	RecapModel string `envconfig:"LITELLM_RECAP_MODEL"`
	LoreModel  string `envconfig:"LITELLM_LORE_MODEL"`
	AskModel   string `envconfig:"LITELLM_ASK_MODEL"`
	// StateModel powers the post-session campaign-state extraction step, which
	// proposes (never applies) world-state changes for DM review. Empty falls
	// back to ChatModel, exactly like the other task-specific routes, so a
	// single-model deployment keeps working with no extra configuration.
	StateModel string `envconfig:"LITELLM_STATE_MODEL"`
	// CopilotModel powers the /copilot tool-calling assistant (both DM and
	// player modes). A strong tool-calling model pays off here because it must
	// respect strict JSON schemas and multi-step tool loops. Empty falls back
	// to ChatModel via CopilotModelRoute().
	CopilotModel string `envconfig:"LITELLM_COPILOT_MODEL"`

	TranscribeModel string `envconfig:"LITELLM_TRANSCRIBE_MODEL" default:"voice-transcribe"`
	ImageModel      string `envconfig:"LITELLM_IMAGE_MODEL" default:"dnd-image"`
	// EmbedModel powers transcript retrieval for the grounded /ask command.
	EmbedModel string `envconfig:"LITELLM_EMBED_MODEL" default:"dnd-embed"`
	// EmbedDim is the vector dimensionality EmbedModel returns; it sizes the
	// pgvector column and must match the embed route (e.g. 1536 for OpenAI
	// text-embedding-3-small, 1024 for Titan Embed v2). Changing it requires
	// re-embedding existing rows.
	EmbedDim int `envconfig:"LITELLM_EMBED_DIM" default:"1536"`

	RequestTimeout time.Duration `envconfig:"LITELLM_REQUEST_TIMEOUT" default:"120s"`
	// UploadTimeout bounds large multipart uploads (audio transcription), kept
	// separate from RequestTimeout since audio chunks can take longer than a
	// chat completion.
	UploadTimeout time.Duration `envconfig:"LITELLM_UPLOAD_TIMEOUT" default:"300s"`

	// Per-task output token budgets.
	//
	// These are COMPLETENESS knobs, not cost knobs. A model that runs out of
	// output tokens stops MID-SENTENCE and returns HTTP 200 with no error, so a
	// budget that's too small silently produces a reply that looks like a broken
	// generation. Each default is sized to the Discord surface the reply is
	// rendered into (a 2000-char message or a 4096-char embed), with headroom so
	// the model finishes its thought rather than being cut off — PLUS room for the
	// model's thinking, which current models always do and which is billed
	// against the same budget (see thinkingHeadroomTokens).
	//
	// NotesMaxTokens caps session-note generation. A long (3-4 hour) session's
	// structured notes need room for every section. The worker also auto-continues
	// a truncated reply, so raising this mainly saves the extra round trips.
	NotesMaxTokens int `envconfig:"LITELLM_NOTES_MAX_TOKENS" default:"6000"`
	// StateMaxTokens caps the post-session state-extraction reply. It must be
	// generous because the model emits JSON: a cut-off reply isn't merely short,
	// it's unparseable, which historically threw away EVERY proposal from a long
	// session (so /review-session had nothing to show).
	StateMaxTokens int `envconfig:"LITELLM_STATE_MAX_TOKENS" default:"12000"`
	// CriticMaxTokens caps the extraction critic pass (it emits a short JSON list
	// of the candidate indices worth keeping). Truncation here fails open — every
	// candidate survives — so a small budget silently disables the filtering
	// rather than erroring.
	CriticMaxTokens int `envconfig:"LITELLM_CRITIC_MAX_TOKENS" default:"4000"`
	// LoreMaxTokens caps /lore. Rendered as a message; overflow is split across
	// follow-up messages, so this bounds total length rather than one message.
	LoreMaxTokens int `envconfig:"LITELLM_LORE_MAX_TOKENS" default:"4200"`
	// AskMaxTokens caps grounded /ask answers. Rendered as a message (overflow
	// split across follow-ups).
	AskMaxTokens int `envconfig:"LITELLM_ASK_MAX_TOKENS" default:"4200"`
	// RecapMaxTokens caps /recap. Rendered in an embed description (4096 chars).
	RecapMaxTokens int `envconfig:"LITELLM_RECAP_MAX_TOKENS" default:"4200"`
	// PrepMaxTokens caps /prep. Rendered in an embed description, continued in
	// follow-up messages; a prep sheet has five sections and is the longest of the
	// interactive replies, so it is sized for two embeds' worth of text.
	PrepMaxTokens int `envconfig:"LITELLM_PREP_MAX_TOKENS" default:"5400"`
	// ChatMaxTokens caps the conversational @mention / DM reply. Rendered as a
	// message.
	ChatMaxTokens int `envconfig:"LITELLM_CHAT_MAX_TOKENS" default:"3800"`
	// CopilotMaxTokens caps each /copilot tool-calling turn. It must cover
	// thinking headroom plus structured tool-call JSON (including multi-action
	// propose_plan payloads) and the final Discord reply; a cut-off tool-call
	// response truncates JSON mid-object and fails the turn. Must finish inside
	// LITELLM_REQUEST_TIMEOUT.
	CopilotMaxTokens int `envconfig:"LITELLM_COPILOT_MAX_TOKENS" default:"6000"`
}

// Building blocks for the default budgets. These are derivations, not knobs:
// the knobs are the *MaxTokens fields above.
const (
	// thinkingHeadroomTokens is room for the model to think before it answers.
	// Claude Sonnet 5.5 and Opus 5.5 think on every request, thinking cannot be
	// turned off on either, and thinking tokens count against max_tokens without
	// appearing in the reply. A /prep at Sonnet 5.5's default effort spent about
	// 1,300 tokens thinking, wrote about 750 tokens of visible text, and hit the
	// old 2,000-token budget halfway through its second section. 3,000 is a bit
	// over twice that observation. Measured once, not profiled: if the
	// truncation warning keeps firing, its reasoning_tokens field says by how
	// much to grow it.
	thinkingHeadroomTokens = 3000
	// embedReplyTokens fills a 4096-character embed description at ~3.5
	// characters per token.
	embedReplyTokens = 1200
	// messageReplyTokens is the visible length the message-surface replies were
	// sized to before thinking: about two 2000-character messages (overflow is
	// split across follow-ups, so this bounds total length, not one message).
	messageReplyTokens = 1200
	// chatReplyTokens is the visible size of a conversational reply, which is
	// meant to be shorter than a command answer.
	chatReplyTokens = 800
	// criticReplyTokens is the critic's visible JSON index list.
	criticReplyTokens = 1000
	// copilotReplyTokens covers a structured multi-action tool call (up to 5
	// actions in propose_plan) or a full Discord reply alongside thinking.
	copilotReplyTokens = 3000
)

// Default per-task token budgets, used when the configured value is unset or
// non-positive. Interactive defaults are visible size + thinkingHeadroomTokens.
// The largest (prep, 5,400) has to finish inside LITELLM_REQUEST_TIMEOUT
// (default 120s), which requires at least ~45 output tokens per second over the
// whole budget; that is an estimate, and a model rarely uses the full ceiling.
//
// Notes and state extraction are left as they were: they run in the worker,
// which auto-continues a truncated reply, so thinking costs an extra round trip
// there rather than a cut-off answer, and a larger single reply would risk the
// same request timeout.
const (
	defaultNotesMaxTokens   = 6000
	defaultStateMaxTokens   = 12000
	defaultCriticMaxTokens  = criticReplyTokens + thinkingHeadroomTokens
	defaultLoreMaxTokens    = messageReplyTokens + thinkingHeadroomTokens
	defaultAskMaxTokens     = messageReplyTokens + thinkingHeadroomTokens
	defaultRecapMaxTokens   = embedReplyTokens + thinkingHeadroomTokens
	defaultPrepMaxTokens    = 2*embedReplyTokens + thinkingHeadroomTokens
	defaultChatMaxTokens    = chatReplyTokens + thinkingHeadroomTokens
	defaultCopilotMaxTokens = copilotReplyTokens + thinkingHeadroomTokens
)

// Token-budget resolvers. Each falls back to its default when unset or
// non-positive: a 0/negative max_tokens would otherwise be marshalled away or
// sent verbatim, letting the provider pick a tiny default and truncate the reply.
func (c LiteLLMConfig) NotesTokens() int { return positiveOr(c.NotesMaxTokens, defaultNotesMaxTokens) }
func (c LiteLLMConfig) StateTokens() int { return positiveOr(c.StateMaxTokens, defaultStateMaxTokens) }
func (c LiteLLMConfig) CriticTokens() int {
	return positiveOr(c.CriticMaxTokens, defaultCriticMaxTokens)
}
func (c LiteLLMConfig) LoreTokens() int  { return positiveOr(c.LoreMaxTokens, defaultLoreMaxTokens) }
func (c LiteLLMConfig) AskTokens() int   { return positiveOr(c.AskMaxTokens, defaultAskMaxTokens) }
func (c LiteLLMConfig) RecapTokens() int { return positiveOr(c.RecapMaxTokens, defaultRecapMaxTokens) }
func (c LiteLLMConfig) PrepTokens() int  { return positiveOr(c.PrepMaxTokens, defaultPrepMaxTokens) }
func (c LiteLLMConfig) ChatTokens() int  { return positiveOr(c.ChatMaxTokens, defaultChatMaxTokens) }
func (c LiteLLMConfig) CopilotTokens() int {
	return positiveOr(c.CopilotMaxTokens, defaultCopilotMaxTokens)
}

func positiveOr(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

// Notes returns the model for session-note generation, falling back to ChatModel.
func (c LiteLLMConfig) Notes() string { return firstNonEmpty(c.NotesModel, c.ChatModel) }

// Recap returns the model for /recap, falling back to ChatModel.
func (c LiteLLMConfig) Recap() string { return firstNonEmpty(c.RecapModel, c.ChatModel) }

// Lore returns the model for /lore, falling back to ChatModel.
func (c LiteLLMConfig) Lore() string { return firstNonEmpty(c.LoreModel, c.ChatModel) }

// Ask returns the model for the grounded /ask command, falling back to ChatModel.
func (c LiteLLMConfig) Ask() string { return firstNonEmpty(c.AskModel, c.ChatModel) }

// State returns the model for post-session campaign-state extraction, falling
// back to ChatModel (same pattern as the other task-specific routes).
func (c LiteLLMConfig) State() string { return firstNonEmpty(c.StateModel, c.ChatModel) }

// CopilotModelRoute returns the model for /copilot tool-calling turns, falling
// back to ChatModel when LITELLM_COPILOT_MODEL is unset or blank.
func (c LiteLLMConfig) CopilotModelRoute() string {
	return firstNonEmpty(c.CopilotModel, c.ChatModel)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// AudioConfig tunes recording/transcription behavior, letting a deployment
// trade cost (silence trimming) against quality/latency without code changes.
type AudioConfig struct {
	// SilenceTrim enables dropping near-silent frames before upload to cut
	// billed transcription minutes.
	SilenceTrim bool `envconfig:"AUDIO_SILENCE_TRIM" default:"true"`
	// SilenceRMSThreshold is the per-frame RMS amplitude (0..32767) below which
	// a frame is considered silence when SilenceTrim is enabled.
	SilenceRMSThreshold int `envconfig:"AUDIO_SILENCE_RMS_THRESHOLD" default:"350"`
	// TranscribeSegmentMinutes bounds how much of a speaker's track the worker
	// buffers and transcribes at once. A long track is split into <= this many
	// minutes per WAV segment (with a few seconds of overlap so a word spanning
	// a boundary isn't lost), so BOTH the worker's peak RAM and the STT backend's
	// scale with the segment length, NOT the (possibly multi-hour) session length.
	// Segments are downmixed to mono before encoding, halving STT input size.
	// Keep this small enough that one mono segment fits the STT backend's memory
	// (faster-whisper-medium OOMs on ~10-min segments at 8Gi; 3 min is safe). 0
	// disables segmenting (whole track in one request — only safe for short sessions).
	TranscribeSegmentMinutes int `envconfig:"AUDIO_TRANSCRIBE_SEGMENT_MINUTES" default:"3"`
}

// WorkerConfig controls in-pod job concurrency. Combined with HPA on queue
// depth, this scales the worker fleet up under load and down when idle.
type WorkerConfig struct {
	// Concurrency is jobs processed in parallel per pod, bounded so memory
	// (each job buffers audio) stays predictable. Default 4.
	Concurrency int `envconfig:"WORKER_CONCURRENCY" default:"4"`
	// TranscribeJobTimeout bounds a single transcribe+summarize job. Whisper on
	// CPU runs well below realtime, so a multi-hour recording can take tens of
	// minutes; the default is generous so long sessions complete rather than
	// being cancelled mid-transcription. Other job types use JobTimeout.
	TranscribeJobTimeout time.Duration `envconfig:"WORKER_TRANSCRIBE_JOB_TIMEOUT" default:"4h"`
	// JobTimeout bounds non-transcribe jobs (art, reindex).
	JobTimeout time.Duration `envconfig:"WORKER_JOB_TIMEOUT" default:"15m"`
	// MaxRetries is how many times a job is requeued after a transient failure
	// before it is abandoned. Attempt 0 is the first try, so with MaxRetries=3 a
	// job runs at most 4 times total. Permanent failures (bad input, no audio)
	// are never retried regardless of this setting. 0 disables retries entirely
	// (a failed job is dropped immediately, the pre-retry behavior).
	MaxRetries int `envconfig:"WORKER_MAX_RETRIES" default:"3"`
}

// ExtractionConfig tunes the post-session campaign-state extraction's
// noteworthiness gating — how aggressively low-value proposals are filtered out
// before a DM is asked to review them.
type ExtractionConfig struct {
	// MinConfidence is the floor (0..1) a proposal's model-reported confidence
	// must meet to be kept. Proposals below it are dropped (never shown to the
	// DM). 0 disables the floor. Default 0.4 trims the obviously-trivial while
	// keeping borderline-but-plausible items.
	MinConfidence float64 `envconfig:"EXTRACT_MIN_CONFIDENCE" default:"0.4"`
	// Critic enables a second AI pass that scores each surviving proposal for
	// genuine campaign significance and drops the trivial ones, so a human isn't
	// bugged with noise. It uses the recap model (cheap, capable). Default true.
	Critic bool `envconfig:"EXTRACT_CRITIC" default:"true"`
}

// defaultBroadcastWebhookTimeout is the fallback HTTP timeout for outbound
// broadcast webhook delivery when BROADCAST_WEBHOOK_TIMEOUT is unset or
// non-positive. Bounded so a stalled external webhook receiver cannot wedge a
// worker goroutine.
const defaultBroadcastWebhookTimeout = 10 * time.Second

// BroadcastConfig controls the optional outbound webhook seam for published
// in-world broadcasts (#51). All fields are optional: leaving WebhookURL empty
// disables outbound webhooks while Discord posting continues normally.
type BroadcastConfig struct {
	// WebhookURL is an optional HTTP(S) endpoint that receives a versioned JSON
	// payload whenever a broadcast is published. Empty disables outbound
	// webhooks. Never log this value raw because operators may include query
	// parameters or tokens in a webhook URL.
	WebhookURL string `envconfig:"BROADCAST_WEBHOOK_URL"`
	// WebhookSecret is an optional shared secret sent as both an
	// Authorization: Bearer header and an HMAC-SHA256 X-Broadcast-Signature
	// header. Arrives via Secret/ExternalSecret env; NEVER place in a ConfigMap
	// and NEVER log.
	WebhookSecret string `envconfig:"BROADCAST_WEBHOOK_SECRET"`
	// WebhookTimeoutDuration bounds each outbound webhook HTTP attempt. Too
	// small causes premature timeouts on slow receivers (e.g. cold serverless
	// TTS bridges); too large stalls worker slots.
	WebhookTimeoutDuration time.Duration `envconfig:"BROADCAST_WEBHOOK_TIMEOUT" default:"10s"`
}

// WebhookTimeout returns the configured outbound webhook timeout, falling back
// to defaultBroadcastWebhookTimeout (10s) when unset or non-positive.
func (c BroadcastConfig) WebhookTimeout() time.Duration {
	if c.WebhookTimeoutDuration > 0 {
		return c.WebhookTimeoutDuration
	}
	return defaultBroadcastWebhookTimeout
}

// VTTConfig controls the external VTT bridge HTTP API (/api/vtt/v1/*).
type VTTConfig struct {
	// AllowedOrigins is a comma-separated exact-origin allowlist (e.g.
	// "http://127.0.0.1:30000,https://vtt.example.com") for browser-based VTT
	// clients such as Foundry VTT that send cross-origin OPTIONS preflight and
	// Bearer-authenticated fetch requests. Empty (the default) disables CORS
	// headers completely. Never use "*" here: the bridge uses Bearer auth, so
	// every permitted browser origin must be listed explicitly.
	AllowedOrigins string `envconfig:"VTT_BRIDGE_ALLOWED_ORIGINS" default:""`
}

// ParsedAllowedOrigins splits AllowedOrigins on commas, trims surrounding
// whitespace, ignores empty entries and the wildcard "*", and removes
// duplicates while preserving order. Returns an empty slice when CORS is
// disabled.
func (c VTTConfig) ParsedAllowedOrigins() []string {
	if strings.TrimSpace(c.AllowedOrigins) == "" {
		return []string{}
	}
	parts := strings.Split(c.AllowedOrigins, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, raw := range parts {
		origin := strings.TrimSpace(raw)
		if origin == "" || origin == "*" {
			continue
		}
		if _, exists := seen[origin]; exists {
			continue
		}
		seen[origin] = struct{}{}
		out = append(out, origin)
	}
	return out
}

// TranscribeURL returns TranscribeBaseURL when explicitly set, otherwise falls
// back to BaseURL so deployments routing STT through LiteLLM need no extra knob.
func (c LiteLLMConfig) TranscribeURL() string {
	if u := strings.TrimSpace(c.TranscribeBaseURL); u != "" {
		return u
	}
	return c.BaseURL
}

// Load reads configuration from the environment. It returns an error only for
// malformed values; missing optional values fall back to defaults.
func Load() (*Config, error) {
	var c Config
	if err := envconfig.Process("", &c); err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	// Normalize the Discord bot token. Secrets frequently arrive with a
	// trailing newline (e.g. from `echo`/`kubectl create secret`) or with an
	// accidental "Bot " prefix; both make Discord reject the identify with
	// close code 4004 ("Authentication failed") even though the raw token is
	// valid. The session code adds the "Bot " scheme itself, so strip it here.
	c.Discord.Token = strings.TrimSpace(c.Discord.Token)
	c.Discord.Token = strings.TrimSpace(strings.TrimPrefix(c.Discord.Token, "Bot "))
	return &c, nil
}
