// Package litellm is a thin OpenAI-compatible client for a LiteLLM proxy.
//
// LiteLLM fronts every model behind one base URL + key, exposing OpenAI REST
// shapes for chat, transcription, and image generation. We send a logical
// model name; routing to a specific provider is LiteLLM's concern, so the bot
// has zero provider-specific code and providers can swap without a redeploy.
package litellm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
)

// Client talks to a LiteLLM (OpenAI-compatible) endpoint.
type Client struct {
	baseURL string
	// transcribeBaseURL optionally overrides baseURL for /v1/audio/transcriptions
	// only (e.g. a local faster-whisper / speaches container). When set and
	// distinct from baseURL, apiKey is NOT sent so the LiteLLM key is never
	// leaked to a separate STT host.
	transcribeBaseURL string
	apiKey            string
	http              *http.Client
	log               *slog.Logger
	// maxRetries is the number of additional attempts on transient failures
	// (network errors, HTTP 429/5xx). 0 means a single attempt.
	maxRetries int
}

// Option configures a Client.
type Option func(*Client)

// WithLogger attaches a logger used for request/latency/error logging.
func WithLogger(log *slog.Logger) Option {
	return func(c *Client) { c.log = log }
}

// WithMaxRetries sets how many times a transient failure is retried.
func WithMaxRetries(n int) Option {
	return func(c *Client) {
		if n >= 0 {
			c.maxRetries = n
		}
	}
}

// WithTranscribeBaseURL routes /v1/audio/transcriptions to a dedicated
// OpenAI-compatible STT endpoint (empty keeps BaseURL).
func WithTranscribeBaseURL(baseURL string) Option {
	return func(c *Client) {
		c.transcribeBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	}
}

// New constructs a Client. timeout bounds each request attempt.
func New(baseURL, apiKey string, timeout time.Duration, opts ...Option) *Client {
	c := &Client{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:     apiKey,
		http:       &http.Client{Timeout: timeout},
		log:        slog.Default(),
		maxRetries: 2,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// usage mirrors the OpenAI usage block so token accounting is available.
type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// CompletionTokensDetails breaks out reasoning (thinking) tokens, which
	// count toward CompletionTokens and max_tokens but never appear in the
	// reply. Absent when the provider doesn't report it.
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details,omitempty"`
}

// Tool describes a callable function exposed to the model via OpenAI-compatible
// tool calling.
type Tool struct {
	Type     string       `json:"type"` // "function"
	Function ToolFunction `json:"function"`
}

// ToolFunction is the JSON Schema specification of one callable tool.
type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall is a single function invocation requested by the assistant.
// ExtraContent and ProviderSpecificFields are preserved verbatim so providers
// that attach opaque continuity metadata (such as Gemini 3.1 Pro's
// thought_signature via LiteLLM) round-trip cleanly across multi-step tool
// loops.
type ToolCall struct {
	ID                     string           `json:"id"`
	Type                   string           `json:"type"` // "function"
	Function               ToolCallFunction `json:"function"`
	ExtraContent           json.RawMessage  `json:"extra_content,omitempty"`
	ProviderSpecificFields json.RawMessage  `json:"provider_specific_fields,omitempty"`
}

// ToolCallFunction carries the tool name and raw JSON arguments emitted by the
// model.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Message is a single chat message. Tool-calling fields use omitempty so plain
// Chat requests serialize identically to before tool calling was added.
type Message struct {
	Role       string     `json:"role"` // system|user|assistant|tool
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type chatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Temperature float64   `json:"temperature,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Tools       []Tool    `json:"tools,omitempty"`
	ToolChoice  any       `json:"tool_choice,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage    `json:"usage,omitempty"`
	Error *apiError `json:"error,omitempty"`
}

type apiError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

// ChatResult is a chat completion plus why generation stopped.
//
// Callers MUST consider Truncated. When a model hits max_tokens the reply is cut
// off MID-SENTENCE and the HTTP call still succeeds, so a completion that only
// returns the text cannot tell a finished answer from a chopped one. That gap
// silently produced half-written session notes and unparseable extraction JSON,
// which is why there is no text-only Chat method: the stop reason is part of the
// result, not optional metadata.
type ChatResult struct {
	Content string
	// ToolCalls holds any function calls requested by the assistant on a
	// tool-calling completion. When non-empty, Content may legitimately be "".
	ToolCalls []ToolCall
	// FinishReason is the provider's stop reason ("stop", "length", "tool_calls", ...).
	// Empty when the provider omits it.
	FinishReason string
	// Truncated is true when generation stopped because it ran out of tokens.
	Truncated bool
	// CompletionTokens and ReasoningTokens are the provider's usage counts, 0
	// when not reported. On a truncated reply they say WHY it ran out: a
	// thinking model can spend most of max_tokens reasoning before it writes a
	// word, so "hit the limit after 700 visible tokens" is only diagnosable
	// when the reasoning share is logged.
	CompletionTokens int
	ReasoningTokens  int
}

// Chat sends a chat completion and returns the assistant's reply together with
// the stop reason, so callers can detect and repair a reply that was cut off at
// max_tokens. It powers bot mentions, DM chat, session notes, and the
// campaign-state extraction.
func (c *Client) Chat(ctx context.Context, model string, msgs []Message, maxTokens int) (ChatResult, error) {
	return c.chat(ctx, chatRequest{
		Model:       model,
		Messages:    msgs,
		Temperature: 0.7,
		MaxTokens:   maxTokens,
	})
}

// ChatWithTools sends an OpenAI-compatible tool-calling chat completion through
// the standard retry, metrics, and truncation-detection path. When tools is
// non-empty, tool_choice is set to "auto". A response containing tool_calls may
// have empty Content and is returned without error.
func (c *Client) ChatWithTools(ctx context.Context, model string, msgs []Message, tools []Tool, maxTokens int) (ChatResult, error) {
	req := chatRequest{
		Model:       model,
		Messages:    msgs,
		Temperature: 0.7,
		MaxTokens:   maxTokens,
	}
	if len(tools) > 0 {
		req.Tools = tools
		req.ToolChoice = "auto"
	}
	return c.chat(ctx, req)
}

func (c *Client) chat(ctx context.Context, req chatRequest) (ChatResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return ChatResult{}, err
	}
	var out chatResponse
	if err := c.do(ctx, "chat", http.MethodPost, "/v1/chat/completions", "application/json", bytes.NewReader(body), &out); err != nil {
		return ChatResult{}, err
	}
	if out.Error != nil {
		return ChatResult{}, fmt.Errorf("litellm chat error: %s", out.Error.Message)
	}
	if len(out.Choices) == 0 {
		return ChatResult{}, fmt.Errorf("litellm chat: empty response")
	}
	recordTokens("chat", out.Usage)
	reason := out.Choices[0].FinishReason
	res := ChatResult{
		Content:      out.Choices[0].Message.Content,
		ToolCalls:    out.Choices[0].Message.ToolCalls,
		FinishReason: reason,
		// Providers spell the token-limit stop differently: OpenAI/LiteLLM use
		// "length", Anthropic-style routes surface "max_tokens".
		Truncated: reason == "length" || reason == "max_tokens",
	}
	if u := out.Usage; u != nil {
		res.CompletionTokens = u.CompletionTokens
		if u.CompletionTokensDetails != nil {
			res.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
		}
	}
	if res.Truncated {
		c.log.Warn("model output hit the token limit and was cut off",
			"model", req.Model, "max_tokens", req.MaxTokens, "finish_reason", reason,
			"completion_tokens", res.CompletionTokens, "reasoning_tokens", res.ReasoningTokens)
	}
	return res, nil
}

type transcriptionResponse struct {
	Text  string    `json:"text"`
	Error *apiError `json:"error,omitempty"`
}

type embeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *apiError `json:"error,omitempty"`
}

// Embed returns an embedding vector for each input string, in order. Powers
// grounded /ask retrieval: notes are embedded on write, the question on read,
// compared by vector distance in Postgres (pgvector).
func (c *Client) Embed(ctx context.Context, model string, inputs []string) ([][]float32, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(embeddingRequest{Model: model, Input: inputs})
	if err != nil {
		return nil, err
	}
	var out embeddingResponse
	if err := c.do(ctx, "embed", http.MethodPost, "/v1/embeddings", "application/json", bytes.NewReader(body), &out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, fmt.Errorf("litellm embed error: %s", out.Error.Message)
	}
	if len(out.Data) != len(inputs) {
		return nil, fmt.Errorf("litellm embed: expected %d vectors, got %d", len(inputs), len(out.Data))
	}
	vecs := make([][]float32, len(out.Data))
	for i, d := range out.Data {
		vecs[i] = d.Embedding
	}
	return vecs, nil
}

// Transcribe uploads audio bytes and returns the transcript text. audioName is
// used only for the multipart filename (its extension hints at the format).
// prompt is the optional OpenAI `prompt` field — Whisper's initial_prompt — used
// to steer the spelling of names; empty sends no field, so the request is the
// same as it was before prompts existed.
func (c *Client) Transcribe(ctx context.Context, model, audioName, prompt string, audio io.Reader) (string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("model", model); err != nil {
		return "", err
	}
	if prompt != "" {
		if err := w.WriteField("prompt", prompt); err != nil {
			return "", err
		}
	}
	fw, err := w.CreateFormFile("file", audioName)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(fw, audio); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	var out transcriptionResponse
	if err := c.do(ctx, "transcribe", http.MethodPost, "/v1/audio/transcriptions", w.FormDataContentType(), &buf, &out); err != nil {
		return "", err
	}
	if out.Error != nil {
		return "", fmt.Errorf("litellm transcribe error: %s", out.Error.Message)
	}
	return out.Text, nil
}

type imageRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	N      int    `json:"n"`
	Size   string `json:"size"`
}

type imageResponse struct {
	Data []struct {
		URL     string `json:"url"`
		B64JSON string `json:"b64_json"`
	} `json:"data"`
	Error *apiError `json:"error,omitempty"`
}

// maxImageDownloadBytes bounds provider-hosted image URL fetches in
// GenerateImageWithReferences so a misbehaving upstream cannot exhaust memory.
const maxImageDownloadBytes = 25 << 20 // 25 MiB

// ReferenceImage is a single reference portrait attached to a multimodal
// /v1/images/edits request.
type ReferenceImage struct {
	Name        string
	ContentType string
	Data        []byte
}

// GenerateImage requests AI scene art and returns the first result's URL (or an
// empty string if the provider returned base64 only, in which case B64 is set).
func (c *Client) GenerateImage(ctx context.Context, model, prompt, size string) (url, b64 string, err error) {
	body, err := json.Marshal(imageRequest{Model: model, Prompt: prompt, N: 1, Size: size})
	if err != nil {
		return "", "", err
	}
	var out imageResponse
	if err := c.do(ctx, "image", http.MethodPost, "/v1/images/generations", "application/json", bytes.NewReader(body), &out); err != nil {
		return "", "", err
	}
	if out.Error != nil {
		return "", "", fmt.Errorf("litellm image error: %s", out.Error.Message)
	}
	if len(out.Data) == 0 {
		return "", "", fmt.Errorf("litellm image: empty response")
	}
	return out.Data[0].URL, out.Data[0].B64JSON, nil
}

// GenerateImageWithReferences requests AI scene art with zero or more reference
// portraits and returns the decoded image bytes. When refs is empty it
// delegates directly to GenerateImage; when non-empty it sends a
// multipart/form-data POST to /v1/images/edits with image[] parts carrying each
// portrait's real Content-Type header (PNG/JPEG/WebP).
func (c *Client) GenerateImageWithReferences(ctx context.Context, model, prompt, size string, refs []ReferenceImage) ([]byte, error) {
	if len(refs) == 0 {
		imgURL, b64, err := c.GenerateImage(ctx, model, prompt, size)
		if err != nil {
			return nil, err
		}
		return c.resolveImageResult(ctx, imgURL, b64)
	}

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("model", model); err != nil {
		return nil, err
	}
	if err := w.WriteField("prompt", prompt); err != nil {
		return nil, err
	}
	if size != "" {
		if err := w.WriteField("size", size); err != nil {
			return nil, err
		}
	}
	if err := w.WriteField("response_format", "b64_json"); err != nil {
		return nil, err
	}
	for i, ref := range refs {
		filename := strings.TrimSpace(ref.Name)
		if filename == "" {
			filename = fmt.Sprintf("reference_%d.png", i+1)
		}
		contentType := strings.TrimSpace(ref.ContentType)
		if contentType == "" {
			if len(ref.Data) > 0 {
				contentType = http.DetectContentType(ref.Data)
			} else {
				contentType = "image/png"
			}
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image[]"; filename="%s"`, escapeMultipartQuotes(filename)))
		h.Set("Content-Type", contentType)
		part, err := w.CreatePart(h)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(ref.Data); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}

	var out imageResponse
	if err := c.do(ctx, "image", http.MethodPost, "/v1/images/edits", w.FormDataContentType(), &buf, &out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, fmt.Errorf("litellm image edit error: %s", out.Error.Message)
	}
	if len(out.Data) == 0 {
		return nil, fmt.Errorf("litellm image edit: empty response")
	}
	return c.resolveImageResult(ctx, out.Data[0].URL, out.Data[0].B64JSON)
}

var multipartQuoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, `\"`, "\r", "", "\n", "")

func escapeMultipartQuotes(s string) string {
	return multipartQuoteEscaper.Replace(s)
}

func (c *Client) resolveImageResult(ctx context.Context, imgURL, b64 string) ([]byte, error) {
	if b64 != "" {
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("litellm decode image base64: %w", err)
		}
		return data, nil
	}
	if imgURL == "" {
		return nil, fmt.Errorf("litellm image: empty response data")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imgURL, nil)
	if err != nil {
		return nil, fmt.Errorf("litellm build image fetch request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("litellm fetch image url: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("litellm fetch image url: status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxImageDownloadBytes))
}

// do performs the HTTP request and decodes JSON into out. kind labels the call
// (chat|embed|transcribe|image) for logging and metrics. Transient failures
// (network errors, HTTP 429/5xx) are retried with exponential backoff up to
// c.maxRetries; the request body is buffered so it can be replayed per attempt.
func (c *Client) do(ctx context.Context, kind, method, path, contentType string, body io.Reader, out any) error {
	var buf []byte
	if body != nil {
		b, err := io.ReadAll(body)
		if err != nil {
			return fmt.Errorf("litellm read body: %w", err)
		}
		buf = b
	}

	start := time.Now()
	log := logging.FromContext(ctx, c.log).With("ai_kind", kind, "path", path)

	var lastErr error
	attempts := c.maxRetries + 1
	for attempt := 1; attempt <= attempts; attempt++ {
		var reader io.Reader
		if buf != nil {
			reader = bytes.NewReader(buf)
		}
		status, retryable, err := c.attempt(ctx, kind, method, path, contentType, reader, out)
		if err == nil {
			dur := time.Since(start)
			metrics.AIRequests.WithLabelValues(kind, "ok").Inc()
			metrics.AIRequestDuration.WithLabelValues(kind).Observe(dur.Seconds())
			log.Debug("litellm request ok",
				"status", status, "attempt", attempt, "duration_ms", dur.Milliseconds())
			return nil
		}
		lastErr = err
		if !retryable || attempt == attempts || ctx.Err() != nil {
			break
		}
		backoff := time.Duration(attempt) * 250 * time.Millisecond
		log.Warn("litellm request failed; retrying",
			"status", status, "attempt", attempt, "err", err, "backoff_ms", backoff.Milliseconds())
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			lastErr = ctx.Err()
		}
	}

	metrics.AIRequests.WithLabelValues(kind, "error").Inc()
	metrics.AIRequestDuration.WithLabelValues(kind).Observe(time.Since(start).Seconds())
	metrics.ComponentError("litellm", kind)
	log.Error("litellm request failed", "err", lastErr)
	return lastErr
}

// attempt performs a single HTTP attempt. It returns the HTTP status (0 on a
// transport error), whether the failure is retryable, and any error.
func (c *Client) attempt(ctx context.Context, kind, method, path, contentType string, body io.Reader, out any) (int, bool, error) {
	base := c.baseURL
	sendAuth := true
	if kind == "transcribe" && c.transcribeBaseURL != "" && c.transcribeBaseURL != c.baseURL {
		base = c.transcribeBaseURL
		sendAuth = false
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return 0, false, err
	}
	req.Header.Set("Content-Type", contentType)
	if sendAuth && c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Transport-level errors (timeouts, connection resets) are retryable.
		return 0, true, fmt.Errorf("litellm request %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, true, err
	}
	if resp.StatusCode >= 400 {
		// 429 and 5xx are transient; 4xx (except 429) are permanent.
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return resp.StatusCode, retryable, fmt.Errorf("litellm %s %s: status %d: %s", method, path, resp.StatusCode, string(data))
	}
	if out == nil {
		return resp.StatusCode, false, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return resp.StatusCode, false, fmt.Errorf("litellm decode %s: %w", path, err)
	}
	return resp.StatusCode, false, nil
}

// recordTokens publishes token-usage metrics for a chat response, if present.
func recordTokens(kind string, u *usage) {
	if u == nil {
		return
	}
	if u.PromptTokens > 0 {
		metrics.AITokens.WithLabelValues(kind, "prompt").Add(float64(u.PromptTokens))
	}
	if u.CompletionTokens > 0 {
		metrics.AITokens.WithLabelValues(kind, "completion").Add(float64(u.CompletionTokens))
	}
}
