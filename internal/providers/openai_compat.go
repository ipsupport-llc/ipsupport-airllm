package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	neturl "net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/audio"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/llm"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/openai"
)

// OpenAICompat is a real upstream that speaks the OpenAI chat-completions API:
// OpenAI, OpenRouter, xAI (Grok), and Ollama. They differ only by base URL and
// API key.
type OpenAICompat struct {
	name        string
	kind        string
	baseURL     string // e.g. https://api.openai.com/v1 (no trailing slash)
	apiKey      string
	hc          *http.Client
	chatTimeout time.Duration // 0 = defaultChatTimeout; see SetChatTimeout
}

// defaultChatTimeout is the ceiling Chat enforces when SetChatTimeout was
// never called.
const defaultChatTimeout = 120 * time.Second

// NewOpenAICompat builds an OpenAI-compatible provider.
func NewOpenAICompat(name, kind, baseURL, apiKey string) *OpenAICompat {
	return &OpenAICompat{
		name:    name,
		kind:    kind,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		hc:      &http.Client{},
	}
}

// SetChatTimeout overrides the ceiling Chat (and Embeddings) enforce on a
// single non-streaming call. Zero or negative restores defaultChatTimeout.
// It applies only to a call that carries no budget of its own: a target's
// timeout_ms (routing.TargetOptions, or the gateway-wide default) is
// enforced by the caller cancelling the call's context, and recorded on it
// with WithCallBudget, and a call that carries one skips this ceiling — the
// budget replaces it. A call the ceiling cuts off while its caller still
// waits fails with ErrCodeUpstreamTimeout.
func (p *OpenAICompat) SetChatTimeout(d time.Duration) { p.chatTimeout = d }

// ChatCeiling is the ceiling Chat applies to a call without a budget.
func (p *OpenAICompat) ChatCeiling() time.Duration { return p.chatTimeout }

func (p *OpenAICompat) Name() string     { return p.name }
func (p *OpenAICompat) Kind() string     { return p.kind }
func (p *OpenAICompat) Protocol() string { return "openai" }

// audioHTTPError wraps httpError with a hint for 404, the most common
// signature of a real, non-mock provider that doesn't actually implement
// the OpenAI audio API — every OpenAICompat instance structurally passes
// the Transcriber/Synthesizer type assertion regardless of whether the
// configured vendor/base_url has these endpoints, so a misconfigured audio
// alias reaches this point instead of failing a local capability check.
func audioHTTPError(name string, status int, body []byte, header http.Header) error {
	err := httpError(name, status, body, header)
	if status == http.StatusNotFound {
		if pe, ok := err.(*Error); ok {
			pe.Message += " (this provider/model may not support the OpenAI audio API)"
		}
	}
	return err
}

// Chat performs a non-streaming upstream call.
func (p *OpenAICompat) Chat(parent context.Context, in llm.ChatRequest) (_ llm.ChatResponse, err error) {
	ctx, cancel, ceiling := withCeiling(parent, p.chatTimeout)
	defer cancel()
	defer func() { err = ceilingError(parent, ctx, p.name, ceiling, err) }()

	body, err := openai.EncodeChatRequest(withoutToolCallExtras(withThinkingOff(p.kind, in)), false)
	if err != nil {
		return llm.ChatResponse{}, err
	}
	resp, err := sendChatCompletions(ctx, p.hc, p.name, p.baseURL, p.apiKey, body, false)
	if err != nil {
		return llm.ChatResponse{}, thinkingRejection(p.kind, in, err)
	}
	defer resp.Body.Close()
	return openai.DecodeChatResponse(resp.Body)
}

// ChatStream streams an upstream call, translating SSE chunks into the IR.
func (p *OpenAICompat) ChatStream(ctx context.Context, in llm.ChatRequest, yield func(llm.StreamChunk) error) error {
	body, err := openai.EncodeChatRequest(withoutToolCallExtras(withThinkingOff(p.kind, in)), true)
	if err != nil {
		return err
	}
	if debugUpstreamSSE {
		slog.Info("upstream request", "provider", p.name, "body", string(body))
	}
	resp, err := sendChatCompletions(ctx, p.hc, p.name, p.baseURL, p.apiKey, body, true)
	if err != nil {
		return thinkingRejection(p.kind, in, err)
	}
	defer resp.Body.Close()

	return decodeSSEStream(resp.Body, streamDecodeOptions{provider: p.name, requireEnd: requiresStreamEnd(ctx)}, yield)
}

// Embeddings performs a non-streaming embeddings call, at base_url+
// "/embeddings" — a sibling of the chat-completions path every
// OpenAI-compatible vendor this gateway talks to also serves. Vertex does
// not implement this interface; see its own doc comment for why it stays
// scoped to chat and streaming only.
func (p *OpenAICompat) Embeddings(parent context.Context, in llm.EmbeddingsRequest) (_ llm.EmbeddingsResponse, err error) {
	ctx, cancel, ceiling := withCeiling(parent, p.chatTimeout)
	defer cancel()
	defer func() { err = ceilingError(parent, ctx, p.name, ceiling, err) }()

	body, err := openai.EncodeEmbeddingsRequest(in)
	if err != nil {
		return llm.EmbeddingsResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return llm.EmbeddingsResponse{}, err
	}
	setForwardedHeaders(ctx, req)
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.hc.Do(req)
	if err != nil {
		return llm.EmbeddingsResponse{}, transportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return llm.EmbeddingsResponse{}, httpError(p.name, resp.StatusCode, b, resp.Header)
	}
	out, err := openai.DecodeEmbeddingsResponse(resp.Body)
	if err != nil {
		return llm.EmbeddingsResponse{}, err
	}
	// A 2xx body short of one vector per input, or with a duplicate/
	// out-of-range index leaving a slot unfilled, is not a usable success:
	// the caller would get a nil vector or fewer than it asked for. Treat
	// it as a retryable upstream failure so the router falls over to the
	// next tier instead of handing the client silently corrupt data.
	if len(out.Data) != len(in.Input) {
		return llm.EmbeddingsResponse{}, &Error{Status: http.StatusBadGateway, Retryable: true,
			Message: fmt.Sprintf("upstream %s returned %d embeddings for %d inputs", p.name, len(out.Data), len(in.Input))}
	}
	for _, vec := range out.Data {
		if vec == nil {
			return llm.EmbeddingsResponse{}, &Error{Status: http.StatusBadGateway, Retryable: true,
				Message: "upstream " + p.name + " response is missing an embedding for one or more inputs"}
		}
	}
	return out, nil
}

// withoutToolCallExtras drops every tool call's ExtraContent. It is Vertex's
// field (Gemini's thought signature), and a turn that falls back from a
// Vertex tier still carries it; other vendors get exactly the request they
// got before the field existed. The caller's request is shared across tiers,
// so it is copied, never edited.
func withoutToolCallExtras(in llm.ChatRequest) llm.ChatRequest {
	return rewriteToolCalls(in, func(calls []llm.ToolCall) []llm.ToolCall {
		if !slices.ContainsFunc(calls, func(tc llm.ToolCall) bool { return len(tc.ExtraContent) > 0 }) {
			return nil
		}
		stripped := slices.Clone(calls)
		for j := range stripped {
			stripped[j].ExtraContent = nil
		}
		return stripped
	})
}

// anthropicVersion is sent on model-list requests to Anthropic: its OpenAI
// compatibility endpoint answers GET /models with a 400 without it.
const anthropicVersion = "2023-06-01"

// isAnthropicBase reports whether base points at Anthropic's API, the only
// OpenAI-compatible upstream that needs the anthropic-version header.
func isAnthropicBase(base string) bool {
	u, err := neturl.Parse(base)
	return err == nil && strings.EqualFold(u.Hostname(), "api.anthropic.com")
}

// maxModelPages bounds how many pages ListModels follows.
const maxModelPages = 50

// ListModels fetches GET {base}/models and returns the sorted, de-duplicated
// model ids. All OpenAI-compatible upstreams expose this endpoint.
func (p *OpenAICompat) ListModels(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	var ids []string
	err := p.walkModelPages(ctx, 0, func(body io.Reader) (modelPage, error) {
		var out struct {
			modelPage
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.NewDecoder(body).Decode(&out); err != nil {
			return modelPage{}, err
		}
		for _, m := range out.Data {
			if m.ID == "" || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			ids = append(ids, m.ID)
		}
		return out.modelPage, nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(ids)
	return ids, nil
}

// modelPage is the pagination part of a model list page.
type modelPage struct {
	HasMore bool   `json:"has_more"`
	LastID  string `json:"last_id"`
}

// walkModelPages fetches GET {base}/models and hands each page's body to
// decode, which reads the entries it needs and returns the page's
// pagination. A paginated answer (has_more + last_id, as Anthropic's) is
// followed with after_id until the last page; a list that cannot be walked
// to its end is an error, never a partial list passed off as complete.
// maxPageBytes > 0 caps the size of one page.
func (p *OpenAICompat) walkModelPages(ctx context.Context, maxPageBytes int64, decode func(io.Reader) (modelPage, error)) error {
	cursors := map[string]bool{}
	url := p.baseURL + "/models"
	for page := 0; ; page++ {
		if page == maxModelPages {
			return fmt.Errorf("%s models: more than %d pages", p.name, maxModelPages)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		if p.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.apiKey)
		}
		if isAnthropicBase(p.baseURL) {
			req.Header.Set("anthropic-version", anthropicVersion)
		}
		resp, err := p.hc.Do(req)
		if err != nil {
			return &Error{Status: http.StatusBadGateway, Retryable: true, Message: err.Error()}
		}
		if resp.StatusCode/100 != 2 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			resp.Body.Close()
			return httpError(p.name, resp.StatusCode, b, resp.Header)
		}
		var body io.Reader = resp.Body
		if maxPageBytes > 0 {
			body = io.LimitReader(resp.Body, maxPageBytes)
		}
		pg, err := decode(body)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("decode %s models: %w", p.name, err)
		}
		if !pg.HasMore {
			return nil
		}
		if pg.LastID == "" || cursors[pg.LastID] {
			return fmt.Errorf("%s models: has_more without a new last_id cursor", p.name)
		}
		cursors[pg.LastID] = true
		url = p.baseURL + "/models?limit=1000&after_id=" + neturl.QueryEscape(pg.LastID)
	}
}

// ListModelPricing fetches GET {base}/models and returns the catalog entries
// that publish pricing (OpenRouter's `pricing.prompt`/`pricing.completion`,
// USD per token as strings). Prices are converted to USD per 1M tokens.
// Entries with a missing or unparseable pricing object are skipped. Results
// are sorted by id.
func (p *OpenAICompat) ListModelPricing(ctx context.Context) ([]ModelPrice, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.hc.Do(req)
	if err != nil {
		return nil, &Error{Status: http.StatusBadGateway, Retryable: true, Message: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, httpError(p.name, resp.StatusCode, b, resp.Header)
	}
	var out struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing *struct {
				Prompt     string `json:"prompt"`
				Completion string `json:"completion"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode %s models: %w", p.name, err)
	}
	seen := map[string]bool{}
	var prices []ModelPrice
	for _, m := range out.Data {
		if m.ID == "" || m.Pricing == nil || seen[m.ID] {
			continue
		}
		inPer, err := strconv.ParseFloat(m.Pricing.Prompt, 64)
		if err != nil {
			continue
		}
		outPer, err := strconv.ParseFloat(m.Pricing.Completion, 64)
		if err != nil {
			continue
		}
		inPer1M := inPer * 1e6
		outPer1M := outPer * 1e6
		// pricing columns are numeric(12,4), which holds values < 10^8;
		// treat anything outside that range as garbage and skip it rather
		// than let the import tx abort on an overflow.
		if inPer1M < 0 || inPer1M >= 1e8 || outPer1M < 0 || outPer1M >= 1e8 {
			continue
		}
		seen[m.ID] = true
		prices = append(prices, ModelPrice{ID: m.ID, InputPer1M: inPer1M, OutputPer1M: outPer1M})
	}
	sort.Slice(prices, func(i, j int) bool { return prices[i].ID < prices[j].ID })
	return prices, nil
}

// Transcribe uploads audio for transcription.
//
// The Whisper family treats language as an order: speech in another
// language comes back translated into it. So a request with alternatives
// sends none and lets the upstream detect. A detection among the primary and
// the alternatives is the answer; any other language — or none the gateway
// can read — decodes once more with the primary forced, so a stray detection
// (a short utterance heard as a third language) never leaks into the call.
// That miss costs a second upstream call. Without alternatives the primary
// is forced, and no language at all means detection.
func (p *OpenAICompat) Transcribe(ctx context.Context, in audio.TranscriptionRequest) (audio.TranscriptionResponse, error) {
	primary := audio.PrimaryLanguage(in.Language)
	if len(in.AlternativeLanguages) == 0 || primary == "" {
		return p.transcribeOnce(ctx, in, primary)
	}
	out, err := p.transcribeOnce(ctx, in, "")
	if err != nil || in.RequestedLanguage(out.Language) != "" {
		return out, err
	}
	return p.transcribeOnce(ctx, in, primary)
}

// transcribeOnce makes one upstream transcription call, sending
// forceLanguage when it is non-empty; in.Language is not read. It always
// requests response_format=verbose_json
// upstream — regardless of what the gateway's own client asked for —
// because the gateway needs the reported duration for pricing.
func (p *OpenAICompat) transcribeOnce(ctx context.Context, in audio.TranscriptionRequest, forceLanguage string) (audio.TranscriptionResponse, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", in.Model); err != nil {
		return audio.TranscriptionResponse{}, err
	}
	if err := mw.WriteField("response_format", "verbose_json"); err != nil {
		return audio.TranscriptionResponse{}, err
	}
	// The Whisper family takes a bare ISO-639-1 language and fails on a
	// region, which is why forceLanguage is a primary subtag.
	if forceLanguage != "" {
		if err := mw.WriteField("language", forceLanguage); err != nil {
			return audio.TranscriptionResponse{}, err
		}
	}
	if in.Prompt != "" {
		if err := mw.WriteField("prompt", in.Prompt); err != nil {
			return audio.TranscriptionResponse{}, err
		}
	}
	fw, err := mw.CreateFormFile("file", in.Filename)
	if err != nil {
		return audio.TranscriptionResponse{}, err
	}
	if _, err := fw.Write(in.Audio); err != nil {
		return audio.TranscriptionResponse{}, err
	}
	if err := mw.Close(); err != nil {
		return audio.TranscriptionResponse{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/audio/transcriptions", &buf)
	if err != nil {
		return audio.TranscriptionResponse{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.hc.Do(req)
	if err != nil {
		return audio.TranscriptionResponse{}, transportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return audio.TranscriptionResponse{}, audioHTTPError(p.name, resp.StatusCode, b, resp.Header)
	}

	var w struct {
		Text     string  `json:"text"`
		Language string  `json:"language"`
		Duration float64 `json:"duration"`
		Segments []struct {
			Text       string  `json:"text"`
			AvgLogprob float64 `json:"avg_logprob"`
		} `json:"segments"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
		return audio.TranscriptionResponse{}, err
	}
	// The transcript is the segments' texts run together: each carries its
	// own leading space, while whisper.cpp's server joins them with newlines
	// in the verbose text even where a segment ends mid-word.
	var spoken strings.Builder
	for _, seg := range w.Segments {
		spoken.WriteString(seg.Text)
	}
	text := w.Text
	if spoken.Len() > 0 {
		text = spoken.String()
	}
	out := audio.TranscriptionResponse{Text: strings.TrimSpace(text), Language: audio.LanguageFromName(w.Language), DurationSeconds: w.Duration}
	// The Whisper family reports no confidence, only each segment's mean
	// token log-probability (-∞..0). Its mean maps onto 0..1 as 1 + lp/5,
	// clamped — the same heuristic the in-process Whisper recognisers use,
	// so a confidence floor tuned against them keeps its meaning.
	if n := len(w.Segments); n > 0 {
		var sum float64
		for _, seg := range w.Segments {
			sum += seg.AvgLogprob
		}
		out.Confidence = min(1, max(0, 1+sum/float64(n)/5))
	}
	return out, nil
}

// RecognitionLanguages is the telephony-grade set the Whisper family, which
// every OpenAI-compatible transcription route serves, recognises well at
// phone bandwidth.
func (p *OpenAICompat) RecognitionLanguages() []string {
	return append([]string(nil), audio.TelephonyLanguages...)
}

// Synthesize requests text-to-speech audio. The response is read whole —
// batch only, no streaming — and the upstream Content-Type is passed
// through so the client gets the right audio format.
func (p *OpenAICompat) Synthesize(ctx context.Context, in audio.SpeechRequest) (audio.SpeechResponse, error) {
	st, err := p.SynthesizeStream(ctx, in)
	if err != nil {
		return audio.SpeechResponse{}, err
	}
	defer st.Body.Close()
	audioBytes, err := io.ReadAll(st.Body)
	if err != nil {
		return audio.SpeechResponse{}, err
	}
	return audio.SpeechResponse{Audio: audioBytes, ContentType: st.ContentType}, nil
}

// SynthesizeStream sends the speech request and returns the upstream's
// body unread once it has answered 2xx.
func (p *OpenAICompat) SynthesizeStream(ctx context.Context, in audio.SpeechRequest) (audio.SpeechStream, error) {
	return p.speechPost(ctx, "/audio/speech", in)
}

// SpeakVideo sends the request to the upstream's /video/speech (the
// k8s-llm-router routes it to a talking-face container next to its speech
// server) and returns the video stream unread once it has answered 2xx.
func (p *OpenAICompat) SpeakVideo(ctx context.Context, in audio.SpeechRequest) (audio.SpeechStream, error) {
	return p.speechPost(ctx, "/video/speech", in)
}

func (p *OpenAICompat) speechPost(ctx context.Context, path string, in audio.SpeechRequest) (audio.SpeechStream, error) {
	body, err := json.Marshal(struct {
		Model          string `json:"model"`
		Input          string `json:"input"`
		Voice          string `json:"voice"`
		ResponseFormat string `json:"response_format,omitempty"`
		Language       string `json:"language,omitempty"`
		Placeholder    *bool  `json:"placeholder,omitempty"`
		Idle           string `json:"idle,omitempty"`
	}{Model: in.Model, Input: in.Input, Voice: in.Voice, ResponseFormat: in.ResponseFormat, Language: in.SendLanguage,
		Placeholder: in.Placeholder, Idle: in.Idle})
	if err != nil {
		return audio.SpeechStream{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return audio.SpeechStream{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.hc.Do(req)
	if err != nil {
		return audio.SpeechStream{}, transportError(err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return audio.SpeechStream{}, classifyVoiceRejection(audioHTTPError(p.name, resp.StatusCode, b, resp.Header))
	}
	return audio.SpeechStream{Body: resp.Body, ContentType: resp.Header.Get("Content-Type")}, nil
}
