package providers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// windowServer answers /v1/models with models and /props with props (404
// when empty), and counts /props calls.
func windowServer(t *testing.T, models, props string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var propsCalls atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			if models == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, models)
		case "/props":
			propsCalls.Add(1)
			if props == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, props)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, &propsCalls
}

func TestModelContextWindowsFromTheModelList(t *testing.T) {
	cases := map[string]struct {
		models string
		model  string
		want   int
	}{
		"openrouter":            {`{"data":[{"id":"a/b","context_length":200000}]}`, "a/b", 200000},
		"openrouter top":        {`{"data":[{"id":"a/b","top_provider":{"context_length":65536}}]}`, "a/b", 65536},
		"litellm":               {`{"data":[{"id":"m","max_input_tokens":128000}]}`, "m", 128000},
		"vllm":                  {`{"data":[{"id":"m","max_model_len":32768}]}`, "m", 32768},
		"llama.cpp slot window": {`{"data":[{"id":"glimmer","meta":{"n_ctx":65536,"n_ctx_train":262144}}]}`, "glimmer", 65536},
		"llama.cpp alias":       {`{"data":[{"id":"file.gguf","aliases":["glimmer"],"meta":{"n_ctx":8192}}]}`, "glimmer", 8192},
		"own id beats an alias": {`{"data":[{"id":"x","aliases":["m"],"context_length":1000},{"id":"m","context_length":2000}]}`, "m", 2000},
		"string value":          {`{"data":[{"id":"m","context_length":"131072"}]}`, "m", 131072},
		"float value":           {`{"data":[{"id":"m","context_length":4096.0}]}`, "m", 4096},
		"odd value is unknown":  {`{"data":[{"id":"m","context_length":{"x":1}}]}`, "m", 0},
		"other model":           {`{"data":[{"id":"other","context_length":1000}]}`, "m", 0},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ts, _ := windowServer(t, c.models, "")
			p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
			got, err := p.ModelContextWindows(context.Background())
			if err != nil || got[c.model] != c.want {
				t.Errorf("windows = %v, %v; want %s = %d", got, err, c.model, c.want)
			}
		})
	}
}

// Every page of a paginated model list is read.
func TestModelContextWindowsReadsEveryPage(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after_id") == "a" {
			fmt.Fprint(w, `{"data":[{"id":"b","context_length":222}],"has_more":false}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"a","context_length":111}],"has_more":true,"last_id":"a"}`)
	}))
	defer ts.Close()
	p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
	got, err := p.ModelContextWindows(context.Background())
	if err != nil || got["a"] != 111 || got["b"] != 222 {
		t.Errorf("windows = %v, %v; want both pages", got, err)
	}
}

// llama.cpp answers /props beside its OpenAI routes, per model on a router;
// a base path prefix is kept.
func TestServedContextWindowFromLlamaCppProps(t *testing.T) {
	seen := make(chan [3]string, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- [3]string{r.URL.Path, r.URL.Query().Get("model"), r.Header.Get("Authorization")}
		fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":49152}}`)
	}))
	defer ts.Close()
	p := NewOpenAICompat("up", "openai", ts.URL+"/proxy/v1/", "k")
	got, err := p.ServedContextWindow(context.Background(), "a b")
	if err != nil || got != 49152 {
		t.Fatalf("ServedContextWindow = %d, %v; want 49152", got, err)
	}
	if got := <-seen; got != [3]string{"/proxy/props", "a b", "Bearer k"} {
		t.Errorf("asked %q; want /proxy/props, the model, the key", got)
	}
}

// A server without /props does not say; a redirect is not followed, so the
// key goes nowhere else.
func TestServedContextWindowSilentAndRedirect(t *testing.T) {
	ts, _ := windowServer(t, `{"data":[]}`, "")
	p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
	if got, err := p.ServedContextWindow(context.Background(), "m"); err != nil || got != 0 {
		t.Errorf("no /props: %d, %v; want 0, nil", got, err)
	}
	var elsewhere atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":1}}`)
	}))
	defer other.Close()
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/props", http.StatusFound)
	}))
	defer redirecting.Close()
	p = NewOpenAICompat("up", "openai", redirecting.URL+"/v1", "k")
	if got, _ := p.ServedContextWindow(context.Background(), "m"); got != 0 || elsewhere.Load() != 0 {
		t.Errorf("redirect: %d, other server asked %d times; want 0 and never", got, elsewhere.Load())
	}
}

var _ ContextWindower = (*OpenAICompat)(nil)

// A model list entry that is not a model is an error, not a shorter list.
func TestListModelsRejectsAMalformedEntry(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"a"},{"id":123}]}`)
	}))
	defer ts.Close()
	p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
	if got, err := p.ListModels(context.Background()); err == nil {
		t.Errorf("ListModels = %v, want an error", got)
	}
	if got, err := p.ModelContextWindows(context.Background()); err == nil {
		t.Errorf("ModelContextWindows = %v, want an error", got)
	}
}

// A window field or alias list written some unexpected way is skipped; the
// rest of the list still counts.
func TestModelContextWindowsSkipsOddMetadata(t *testing.T) {
	ts, _ := windowServer(t, `{"data":[{"id":"a","meta":"legacy","context_length":1000},{"id":"b","aliases":"x","top_provider":7,"context_length":2000}]}`, "")
	p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
	got, err := p.ModelContextWindows(context.Background())
	if err != nil || got["a"] != 1000 || got["b"] != 2000 {
		t.Errorf("windows = %v, %v; want a=1000 b=2000", got, err)
	}
}

// A /props failure is an error, so a window known before is kept; only a
// missing route means the server does not say.
func TestServedContextWindowFailureIsAnError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "loading", http.StatusServiceUnavailable)
	}))
	defer ts.Close()
	p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
	if _, err := p.ServedContextWindow(context.Background(), "m"); err == nil {
		t.Error("503: want an error")
	}
}
