package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
)

// ModelContextWindows returns the context windows the upstream's model list
// publishes, by model id and alias: OpenRouter's context_length and
// top_provider.context_length, LiteLLM's max_input_tokens, vLLM's
// max_model_len, llama.cpp's meta.n_ctx (the window a slot is loaded with,
// not the training one). Every page is read. An entry's own id wins over
// another entry's alias. A model listed without a window maps to 0. Only an
// entry's id is strict: a window field or an alias list an upstream writes
// some other way is skipped, not a reason to lose the rest of the list.
func (p *OpenAICompat) ModelContextWindows(ctx context.Context) (map[string]int, error) {
	type listed struct {
		aliases []string
		window  int
	}
	var all []listed
	out := map[string]int{}
	err := p.walkModelPages(ctx, 32<<20, func(body io.Reader) (modelPage, error) {
		var page struct {
			modelPage
			Data []json.RawMessage `json:"data"`
		}
		if err := json.NewDecoder(body).Decode(&page); err != nil {
			return modelPage{}, err
		}
		for _, raw := range page.Data {
			id, aliases, window, err := parseModelWindow(raw)
			if err != nil {
				return modelPage{}, err
			}
			if id == "" {
				continue
			}
			all = append(all, listed{aliases, window})
			if _, seen := out[id]; !seen {
				out[id] = window
			}
		}
		return page.modelPage, nil
	})
	if err != nil {
		return nil, err
	}
	for _, e := range all {
		for _, a := range e.aliases {
			if _, taken := out[a]; !taken {
				out[a] = e.window
			}
		}
	}
	return out, nil
}

// parseModelWindow reads one model list entry: its id (strictly), its
// aliases and its window (each skipped when written some unexpected way).
func parseModelWindow(raw json.RawMessage) (id string, aliases []string, window int, err error) {
	var e struct {
		ID             string          `json:"id"`
		Aliases        json.RawMessage `json:"aliases"`
		ContextLength  tokenCount      `json:"context_length"`
		TopProvider    json.RawMessage `json:"top_provider"`
		MaxInputTokens tokenCount      `json:"max_input_tokens"`
		MaxModelLen    tokenCount      `json:"max_model_len"`
		Meta           json.RawMessage `json:"meta"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return "", nil, 0, err
	}
	if json.Unmarshal(e.Aliases, &aliases) != nil {
		aliases = nil
	}
	var top struct {
		ContextLength tokenCount `json:"context_length"`
	}
	_ = json.Unmarshal(e.TopProvider, &top)
	var meta struct {
		NCtx tokenCount `json:"n_ctx"`
	}
	_ = json.Unmarshal(e.Meta, &meta)
	for _, n := range []tokenCount{e.ContextLength, top.ContextLength, e.MaxInputTokens, e.MaxModelLen, meta.NCtx} {
		if n > 0 {
			return e.ID, aliases, int(n), nil
		}
	}
	return e.ID, aliases, 0, nil
}

// ServedContextWindow asks the server itself for the window a slot of model
// is loaded with: llama.cpp's /props, which a router serving several models
// answers per model. It sits beside the OpenAI routes, at the base URL with
// its trailing /v1 removed, on the same origin; a redirect is not followed,
// so the key never leaves for another address. 0 with a nil error: the
// server does not say (no such route); any other answer, a redirect
// included, is an error, which keeps a window known before.
func (p *OpenAICompat) ServedContextWindow(ctx context.Context, model string) (int, error) {
	u, err := neturl.Parse(p.baseURL)
	if err != nil {
		return 0, err
	}
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1") + "/props"
	u.RawPath = ""
	u.RawQuery = neturl.Values{"model": {model}}.Encode()
	u.Fragment = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	hc := *p.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		switch resp.StatusCode {
		case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
			return 0, nil // no /props here: the server does not say
		}
		return 0, httpError(p.name, resp.StatusCode, b, resp.Header)
	}
	var props struct {
		DefaultGenerationSettings struct {
			NCtx tokenCount `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&props); err != nil {
		return 0, fmt.Errorf("decode %s props: %w", p.name, err)
	}
	return int(props.DefaultGenerationSettings.NCtx), nil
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
