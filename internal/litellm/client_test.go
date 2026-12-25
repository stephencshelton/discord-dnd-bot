package litellm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(handler http.HandlerFunc) (*Client, *httptest.Server) {
	srv := httptest.NewServer(handler)
	return New(srv.URL, "test-key", 5*time.Second), srv
}

func TestChatSuccess(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("auth header = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"model":"dnd-chat"`) {
			t.Errorf("request body missing model: %s", body)
		}
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello there"}}]}`))
	})
	defer srv.Close()

	got, err := c.Chat(context.Background(), "dnd-chat", []Message{{Role: "user", Content: "hi"}}, 100)
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if got.Content != "hello there" {
		t.Errorf("Chat = %q, want %q", got.Content, "hello there")
	}
	// A response with no finish_reason must not be mistaken for a truncated one.
	if got.Truncated {
		t.Error("absent finish_reason should not report truncation")
	}
}

func TestChatAPIError(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit"}}`))
	})
	defer srv.Close()

	_, err := c.Chat(context.Background(), "dnd-chat", nil, 10)
	if err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("expected API error, got %v", err)
	}
}

func TestChatEmptyChoices(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[]}`))
	})
	defer srv.Close()

	_, err := c.Chat(context.Background(), "dnd-chat", nil, 10)
	if err == nil || !strings.Contains(err.Error(), "empty response") {
		t.Fatalf("expected empty response error, got %v", err)
	}
}

// TestChatReportsTruncation covers the silent failure mode behind
// cut-off session notes and unparseable extraction JSON: hitting max_tokens is
// NOT an HTTP error, so the caller only learns about it from finish_reason.
func TestChatReportsTruncation(t *testing.T) {
	for _, reason := range []string{"length", "max_tokens"} {
		c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"cut off mid-sen"},"finish_reason":"` + reason + `"}]}`))
		})
		res, err := c.Chat(context.Background(), "dnd-chat", nil, 10)
		srv.Close()
		if err != nil {
			t.Fatalf("finish_reason=%s: unexpected error %v", reason, err)
		}
		if !res.Truncated {
			t.Errorf("finish_reason=%s should report Truncated", reason)
		}
		if res.Content != "cut off mid-sen" {
			t.Errorf("finish_reason=%s: content = %q", reason, res.Content)
		}
	}

	// A normal completion must NOT be flagged (that would trigger pointless
	// continuation round trips on every call).
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"all done"},"finish_reason":"stop"}]}`))
	})
	defer srv.Close()
	res, err := c.Chat(context.Background(), "dnd-chat", nil, 10)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Truncated || res.FinishReason != "stop" {
		t.Errorf("normal completion misreported: %+v", res)
	}
}

// TestChatReportsReasoningTokens protects the diagnosis of a thinking model that
// runs out of budget: the reasoning share of completion_tokens must reach the
// result (and so the truncation log), or a reply cut off after a few hundred
// visible words looks like a budget that was simply too small for the text.
func TestChatReportsReasoningTokens(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"## Where we left"},"finish_reason":"length"}],
			"usage":{"prompt_tokens":9000,"completion_tokens":2000,"total_tokens":11000,
			"completion_tokens_details":{"reasoning_tokens":1300}}}`))
	})
	defer srv.Close()
	res, err := c.Chat(context.Background(), "dnd-recap", nil, 2000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.CompletionTokens != 2000 || res.ReasoningTokens != 1300 {
		t.Errorf("usage = completion %d / reasoning %d, want 2000 / 1300", res.CompletionTokens, res.ReasoningTokens)
	}

	// A provider that omits the details block reports zero reasoning, not a crash.
	c2, srv2 := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"completion_tokens":5}}`))
	})
	defer srv2.Close()
	if res, err := c2.Chat(context.Background(), "dnd-chat", nil, 10); err != nil || res.CompletionTokens != 5 || res.ReasoningTokens != 0 {
		t.Errorf("no-details usage = %+v, err %v", res, err)
	}
}

func TestEmbedSuccess(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("path = %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"model":"dnd-embed"`) {
			t.Errorf("request body missing model: %s", body)
		}
		if !strings.Contains(string(body), `"input":["a","b"]`) {
			t.Errorf("request body missing inputs: %s", body)
		}
		w.Write([]byte(`{"data":[{"embedding":[0.1,0.2]},{"embedding":[0.3,0.4]}]}`))
	})
	defer srv.Close()

	got, err := c.Embed(context.Background(), "dnd-embed", []string{"a", "b"})
	if err != nil {
		t.Fatalf("Embed error: %v", err)
	}
	if len(got) != 2 || len(got[0]) != 2 || got[1][1] != 0.4 {
		t.Fatalf("Embed = %v, want 2 vectors of len 2", got)
	}
}

func TestEmbedCountMismatch(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[{"embedding":[0.1]}]}`))
	})
	defer srv.Close()

	_, err := c.Embed(context.Background(), "dnd-embed", []string{"a", "b"})
	if err == nil || !strings.Contains(err.Error(), "expected 2 vectors") {
		t.Fatalf("expected count mismatch error, got %v", err)
	}
}

func TestEmbedEmptyInputNoCall(t *testing.T) {
	called := false
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})
	defer srv.Close()

	got, err := c.Embed(context.Background(), "dnd-embed", nil)
	if err != nil || got != nil {
		t.Fatalf("Embed(nil) = (%v, %v), want (nil, nil)", got, err)
	}
	if called {
		t.Error("Embed made an HTTP call for empty input")
	}
}

func TestTranscribeSuccess(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("not multipart: %v", err)
		}
		if _, ok := r.MultipartForm.Value["prompt"]; ok {
			t.Error("empty prompt should send no prompt field")
		}
		w.Write([]byte(`{"text":"the transcript"}`))
	})
	defer srv.Close()

	got, err := c.Transcribe(context.Background(), "voice-transcribe", "a.wav", "", strings.NewReader("audio-bytes"))
	if err != nil {
		t.Fatalf("Transcribe error: %v", err)
	}
	if got != "the transcript" {
		t.Errorf("Transcribe = %q", got)
	}
}

// TestTranscribeSendsPrompt protects the name-spelling hint: the vocabulary must
// reach the STT backend as the OpenAI `prompt` form field, or Whisper falls back
// to guessing invented names from sound alone.
func TestTranscribeSendsPrompt(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("not multipart: %v", err)
		}
		if got := r.FormValue("prompt"); got != "Throk Bloodrend, Zoldanox." {
			t.Errorf("prompt field = %q", got)
		}
		w.Write([]byte(`{"text":"ok"}`))
	})
	defer srv.Close()

	if _, err := c.Transcribe(context.Background(), "voice-transcribe", "a.wav", "Throk Bloodrend, Zoldanox.", strings.NewReader("audio")); err != nil {
		t.Fatalf("Transcribe error: %v", err)
	}
}

func TestGenerateImageSuccess(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{"data":[{"url":"https://img/1.png","b64_json":""}]}`))
	})
	defer srv.Close()

	url, b64, err := c.GenerateImage(context.Background(), "dnd-image", "a dragon", "1024x1024")
	if err != nil {
		t.Fatalf("GenerateImage error: %v", err)
	}
	if url != "https://img/1.png" || b64 != "" {
		t.Errorf("url=%q b64=%q", url, b64)
	}
}

func TestGenerateImageEmpty(t *testing.T) {
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[]}`))
	})
	defer srv.Close()

	_, _, err := c.GenerateImage(context.Background(), "dnd-image", "x", "512x512")
	if err == nil || !strings.Contains(err.Error(), "empty response") {
		t.Fatalf("expected empty response error, got %v", err)
	}
}

func TestDoNoAuthHeaderWhenKeyEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("expected no auth header, got %q", r.Header.Get("Authorization"))
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "", time.Second)

	if _, err := c.Chat(context.Background(), "m", nil, 1); err != nil {
		t.Fatalf("Chat error: %v", err)
	}
}

func TestRetriesOnTransient5xxThenSucceeds(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n < 3 {
			// First two attempts fail transiently.
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("upstream unavailable"))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"eventually ok"}}]}`))
	}))
	defer srv.Close()

	// maxRetries=2 => up to 3 attempts total.
	c := New(srv.URL, "k", 2*time.Second, WithMaxRetries(2))
	got, err := c.Chat(context.Background(), "m", nil, 1)
	if err != nil {
		t.Fatalf("expected success after retries, got: %v", err)
	}
	if got.Content != "eventually ok" {
		t.Errorf("Chat = %q", got.Content)
	}
	if n := atomic.LoadInt32(&attempts); n != 3 {
		t.Errorf("expected 3 attempts, got %d", n)
	}
}

func TestDoesNotRetryOn4xx(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
	}))
	defer srv.Close()

	c := New(srv.URL, "k", 2*time.Second, WithMaxRetries(3))
	_, err := c.Chat(context.Background(), "m", nil, 1)
	if err == nil {
		t.Fatal("expected an error on 400")
	}
	if n := atomic.LoadInt32(&attempts); n != 1 {
		t.Errorf("400 must not be retried; got %d attempts", n)
	}
}

func TestRetriesExhaustedReturnsError(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := New(srv.URL, "k", 2*time.Second, WithMaxRetries(1)) // 2 attempts
	_, err := c.Chat(context.Background(), "m", nil, 1)
	if err == nil {
		t.Fatal("expected an error after exhausting retries")
	}
	if n := atomic.LoadInt32(&attempts); n != 2 {
		t.Errorf("expected 2 attempts (1 retry), got %d", n)
	}
}

// TestTranscribeBaseURLOverride verifies that WithTranscribeBaseURL routes
// audio transcriptions to the dedicated STT endpoint without leaking the
// LiteLLM API key, while chat calls remain on the primary BaseURL with auth.
func TestTranscribeBaseURLOverride(t *testing.T) {
	var mainHits, sttHits int32
	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&mainHits, 1)
		if got := r.Header.Get("Authorization"); got != "Bearer litellm-secret" {
			t.Errorf("main auth = %q, want Bearer litellm-secret", got)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer mainSrv.Close()

	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&sttHits, 1)
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("stt path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("stt received LiteLLM auth header %q, want empty", got)
		}
		_, _ = w.Write([]byte(`{"text":"hello from local stt"}`))
	}))
	defer sttSrv.Close()

	c := New(mainSrv.URL, "litellm-secret", 5*time.Second, WithTranscribeBaseURL(sttSrv.URL+"/"))
	got, err := c.Transcribe(context.Background(), "Systran/faster-whisper-small", "clip.wav", "", strings.NewReader("RIFF"))
	if err != nil {
		t.Fatalf("Transcribe error: %v", err)
	}
	if got != "hello from local stt" {
		t.Errorf("Transcribe = %q, want %q", got, "hello from local stt")
	}
	if _, err := c.Chat(context.Background(), "dnd-chat", []Message{{Role: "user", Content: "hi"}}, 10); err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if atomic.LoadInt32(&sttHits) != 1 || atomic.LoadInt32(&mainHits) != 1 {
		t.Errorf("hits stt=%d main=%d, want 1 and 1", sttHits, mainHits)
	}
}

// TestChatOmitsToolFields guards backward compatibility: existing Chat callers
// must emit the exact same JSON wire format without tools, tool_choice,
// tool_calls, tool_call_id, or name fields.
func TestChatOmitsToolFields(t *testing.T) {
	var captured string
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		captured = string(b)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
	})
	defer srv.Close()

	_, err := c.Chat(context.Background(), "dnd-chat", []Message{{Role: "user", Content: "hello"}}, 100)
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	want := `{"model":"dnd-chat","messages":[{"role":"user","content":"hello"}],"temperature":0.7,"max_tokens":100}`
	if captured != want {
		t.Errorf("Chat payload = %s\nwant exact = %s", captured, want)
	}
}

// TestChatWithToolsRoundTripsThoughtSignature verifies that ChatWithTools
// accepts tool-only responses with empty content and preserves opaque provider
// metadata (extra_content and provider_specific_fields such as Gemini 3.1 Pro's
// thought_signature) verbatim across a multi-step tool loop.
func TestChatWithToolsRoundTripsThoughtSignature(t *testing.T) {
	var step int32
	var step2Body []byte
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&step, 1)
		body, _ := io.ReadAll(r.Body)
		if n == 1 {
			if !strings.Contains(string(body), `"tools":[`) || !strings.Contains(string(body), `"tool_choice":"auto"`) {
				t.Errorf("step 1 missing tools/tool_choice: %s", body)
			}
			_, _ = w.Write([]byte(`{
				"choices":[{
					"message":{
						"role":"assistant",
						"content":"",
						"tool_calls":[{
							"id":"call_abc",
							"type":"function",
							"function":{"name":"get_my_overview","arguments":"{}"},
							"extra_content":{"google":{"thought_signature":"sig-extra-123"}},
							"provider_specific_fields":{"thought_signature":"sig-psf-456"}
						}]
					},
					"finish_reason":"tool_calls"
				}]
			}`))
			return
		}
		step2Body = body
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"All set!"},"finish_reason":"stop"}]}`))
	})
	defer srv.Close()

	tools := []Tool{{
		Type: "function",
		Function: ToolFunction{
			Name:        "get_my_overview",
			Description: "Inspect player overview",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		},
	}}

	msgs := []Message{{Role: "user", Content: "Show my overview"}}
	res1, err := c.ChatWithTools(context.Background(), "dnd-copilot", msgs, tools, 6000)
	if err != nil {
		t.Fatalf("step 1 ChatWithTools error: %v", err)
	}
	if res1.Content != "" {
		t.Errorf("step 1 content = %q, want empty", res1.Content)
	}
	if res1.Truncated {
		t.Error("finish_reason=tool_calls must not be flagged as Truncated")
	}
	if len(res1.ToolCalls) != 1 {
		t.Fatalf("step 1 tool_calls len = %d, want 1", len(res1.ToolCalls))
	}
	tc := res1.ToolCalls[0]
	if tc.ID != "call_abc" || tc.Function.Name != "get_my_overview" || tc.Function.Arguments != "{}" {
		t.Errorf("unexpected tool call: %+v", tc)
	}
	if !strings.Contains(string(tc.ExtraContent), "sig-extra-123") {
		t.Errorf("extra_content lost: %s", tc.ExtraContent)
	}
	if !strings.Contains(string(tc.ProviderSpecificFields), "sig-psf-456") {
		t.Errorf("provider_specific_fields lost: %s", tc.ProviderSpecificFields)
	}

	// Step 2: echo the assistant tool_calls message plus the tool result back to LiteLLM.
	msgs = append(msgs,
		Message{Role: "assistant", Content: res1.Content, ToolCalls: res1.ToolCalls},
		Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: `{"ok":true}`},
	)
	res2, err := c.ChatWithTools(context.Background(), "dnd-copilot", msgs, tools, 6000)
	if err != nil {
		t.Fatalf("step 2 ChatWithTools error: %v", err)
	}
	if res2.Content != "All set!" || len(res2.ToolCalls) != 0 {
		t.Errorf("step 2 unexpected result: %+v", res2)
	}
	if !strings.Contains(string(step2Body), `"thought_signature":"sig-extra-123"`) {
		t.Errorf("step 2 dropped extra_content thought_signature: %s", step2Body)
	}
	if !strings.Contains(string(step2Body), `"thought_signature":"sig-psf-456"`) {
		t.Errorf("step 2 dropped provider_specific_fields thought_signature: %s", step2Body)
	}
	if !strings.Contains(string(step2Body), `"tool_call_id":"call_abc"`) {
		t.Errorf("step 2 missing tool_call_id: %s", step2Body)
	}
}

// TestGenerateImageWithReferencesDelegatesWhenEmpty ensures calling
// GenerateImageWithReferences with zero references delegates to
// /v1/images/generations (text-only) rather than /v1/images/edits.
func TestGenerateImageWithReferencesDelegatesWhenEmpty(t *testing.T) {
	wantBytes := []byte("fake-png-bytes")
	wantB64 := base64.StdEncoding.EncodeToString(wantBytes)

	var gotPath string
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Write([]byte(`{"data":[{"b64_json":"` + wantB64 + `"}]}`))
	})
	defer srv.Close()

	got, err := c.GenerateImageWithReferences(context.Background(), "dnd-art", "dragon", "1024x1024", nil)
	if err != nil {
		t.Fatalf("GenerateImageWithReferences error: %v", err)
	}
	if gotPath != "/v1/images/generations" {
		t.Errorf("path = %q, want /v1/images/generations", gotPath)
	}
	if !bytes.Equal(got, wantBytes) {
		t.Errorf("bytes = %q, want %q", got, wantBytes)
	}
}

// TestGenerateImageWithReferencesMultipartEdits verifies multipart/form-data
// encoding on /v1/images/edits: form fields (model, prompt, size,
// response_format=b64_json), image[] parts carrying per-part Content-Type
// headers for PNG/JPEG/WebP, and b64_json response decoding.
func TestGenerateImageWithReferencesMultipartEdits(t *testing.T) {
	wantOut := []byte("multimodal-scene-png")
	wantB64 := base64.StdEncoding.EncodeToString(wantOut)

	type gotPart struct {
		fieldName   string
		fileName    string
		contentType string
		data        []byte
	}
	var fields map[string]string
	var parts []gotPart

	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/edits" {
			t.Errorf("path = %q, want /v1/images/edits", r.URL.Path)
		}
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Fatalf("parse Content-Type: %v", err)
		}
		if mediaType != "multipart/form-data" {
			t.Fatalf("mediaType = %q, want multipart/form-data", mediaType)
		}
		fields = make(map[string]string)
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("NextPart: %v", err)
			}
			data, _ := io.ReadAll(p)
			if p.FileName() == "" {
				fields[p.FormName()] = string(data)
			} else {
				parts = append(parts, gotPart{
					fieldName:   p.FormName(),
					fileName:    p.FileName(),
					contentType: p.Header.Get("Content-Type"),
					data:        data,
				})
			}
		}
		w.Write([]byte(`{"data":[{"b64_json":"` + wantB64 + `"}]}`))
	})
	defer srv.Close()

	refs := []ReferenceImage{
		{Name: "odette.png", ContentType: "image/png", Data: []byte("png-1")},
		{Name: "grog.jpg", ContentType: "image/jpeg", Data: []byte("jpg-2")},
		{Name: "vault.webp", ContentType: "image/webp", Data: []byte("webp-3")},
	}
	got, err := c.GenerateImageWithReferences(context.Background(), "dnd-art", "Odette and Grog", "1024x1024", refs)
	if err != nil {
		t.Fatalf("GenerateImageWithReferences error: %v", err)
	}
	if !bytes.Equal(got, wantOut) {
		t.Fatalf("output bytes = %q, want %q", got, wantOut)
	}
	if fields["model"] != "dnd-art" || fields["prompt"] != "Odette and Grog" || fields["size"] != "1024x1024" || fields["response_format"] != "b64_json" {
		t.Errorf("unexpected form fields: %+v", fields)
	}
	if len(parts) != 3 {
		t.Fatalf("got %d file parts, want 3", len(parts))
	}
	for i, want := range refs {
		if parts[i].fieldName != "image[]" {
			t.Errorf("part[%d] fieldName = %q, want image[]", i, parts[i].fieldName)
		}
		if parts[i].fileName != want.Name {
			t.Errorf("part[%d] fileName = %q, want %q", i, parts[i].fileName, want.Name)
		}
		if parts[i].contentType != want.ContentType {
			t.Errorf("part[%d] Content-Type = %q, want %q", i, parts[i].contentType, want.ContentType)
		}
		if !bytes.Equal(parts[i].data, want.Data) {
			t.Errorf("part[%d] data = %q, want %q", i, parts[i].data, want.Data)
		}
	}
}

// TestGenerateImageWithReferencesURLResponse verifies that when a provider
// ignores response_format=b64_json and returns a hosted URL, the client fetches
// and returns the image bytes.
func TestGenerateImageWithReferencesURLResponse(t *testing.T) {
	wantBytes := []byte("hosted-image-bytes")
	var srv *httptest.Server
	var c *Client
	c, srv = newTestClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/images/edits":
			w.Write([]byte(`{"data":[{"url":"` + srv.URL + `/img.png"}]}`))
		case "/img.png":
			w.Write(wantBytes)
		default:
			http.NotFound(w, r)
		}
	})
	defer srv.Close()

	got, err := c.GenerateImageWithReferences(context.Background(), "dnd-art", "scene", "1024x1024", []ReferenceImage{
		{Name: "ref.png", ContentType: "image/png", Data: []byte("ref")},
	})
	if err != nil {
		t.Fatalf("GenerateImageWithReferences error: %v", err)
	}
	if !bytes.Equal(got, wantBytes) {
		t.Errorf("got %q, want %q", got, wantBytes)
	}
}

// TestGenerateImageWithReferencesAPIError verifies that HTTP 400 (e.g. model
// does not support /v1/images/edits) fails immediately without retries so the
// worker can fall back promptly to text-only generation.
func TestGenerateImageWithReferencesAPIError(t *testing.T) {
	var hits atomic.Int32
	c, srv := newTestClient(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"message":"images/edits not supported for this model"}}`))
	})
	defer srv.Close()

	_, err := c.GenerateImageWithReferences(context.Background(), "dnd-art", "scene", "1024x1024", []ReferenceImage{
		{Name: "ref.png", ContentType: "image/png", Data: []byte("ref")},
	})
	if err == nil {
		t.Fatal("expected error on HTTP 400")
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("400 should not retry; got %d attempts", got)
	}
}
