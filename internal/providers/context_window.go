package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
)

// ContextWindow reports the context window model is served with, from what
// the upstream publishes: first its model list (OpenRouter's context_length
// and top_provider.context_length, LiteLLM's max_input_tokens, vLLM's
// max_model_len, llama.cpp's meta.n_ctx — the window a slot is loaded with,
// not the training one), then llama.cpp's /props, which a router serving
// several models answers per model. 0 with a nil error: the upstream does
// not say.
func (p *OpenAICompat) ContextWindow(ctx context.Context, model string) (int, error) {
	n, err := p.listedContextWindow(ctx, model)
	if err != nil || n > 0 {
		return n, err
	}
	return p.propsContextWindow(ctx, model), nil
}

// listedContextWindow reads the window from the model list entry for model.
func (p *OpenAICompat) listedContextWindow(ctx context.Context, model string) (int, error) {
	var out struct {
		Data []struct {
			ID            string     `json:"id"`
			Aliases       []string   `json:"aliases"`
			ContextLength tokenCount `json:"context_length"`
			TopProvider   struct {
				ContextLength tokenCount `json:"context_length"`
			} `json:"top_provider"`
			MaxInputTokens tokenCount `json:"max_input_tokens"`
			MaxModelLen    tokenCount `json:"max_model_len"`
			Meta           struct {
				NCtx tokenCount `json:"n_ctx"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := p.getJSON(ctx, p.baseURL+"/models", &out); err != nil {
		return 0, err
	}
	for _, m := range out.Data {
		if m.ID != model && !slices.Contains(m.Aliases, model) {
			continue
		}
		for _, n := range []tokenCount{m.ContextLength, m.TopProvider.ContextLength, m.MaxInputTokens, m.MaxModelLen, m.Meta.NCtx} {
			if n > 0 {
				return int(n), nil
			}
		}
		return 0, nil
	}
	return 0, nil
}

// propsContextWindow asks llama.cpp's /props, at the server root rather than
// under /v1, for the window a slot of model is loaded with. Anything else
// answering there — or not — means the upstream does not say.
func (p *OpenAICompat) propsContextWindow(ctx context.Context, model string) int {
	root := strings.TrimSuffix(p.baseURL, "/v1")
	var props struct {
		DefaultGenerationSettings struct {
			NCtx tokenCount `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := p.getJSON(ctx, root+"/props?model="+neturl.QueryEscape(model), &props); err != nil {
		return 0
	}
	return int(props.DefaultGenerationSettings.NCtx)
}

// getJSON GETs url with the provider's key and decodes a 2xx JSON body.
func (p *OpenAICompat) getJSON(ctx context.Context, url string, out any) error {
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
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return httpError(p.name, resp.StatusCode, b, resp.Header)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out); err != nil {
		return fmt.Errorf("decode %s %s: %w", p.name, url, err)
	}
	return nil
}

// tokenCount reads a token count however an upstream writes it: an integer,
// a float, or a numeric string. Anything else, or a value that is not a
// positive count, reads as 0 rather than failing the whole document.
type tokenCount int

func (t *tokenCount) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil
	}
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case string:
		if g, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			f = g
		}
	}
	if f >= 1 && f <= math.MaxInt32 {
		*t = tokenCount(f)
	}
	return nil
}
