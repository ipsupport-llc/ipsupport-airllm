package providers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// windowServer answers /v1/models with models and /props with props (404
// when empty), and counts /props calls.
func windowServer(t *testing.T, models, props string) (*httptest.Server, *int) {
	t.Helper()
	propsCalls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, models)
		case "/props":
			propsCalls++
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

func TestContextWindowFromTheModelList(t *testing.T) {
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
		"float and string":      {`{"data":[{"id":"m","context_length":"131072"},{"id":"n","context_length":4096.0}]}`, "m", 131072},
		"odd value is unknown":  {`{"data":[{"id":"m","context_length":{"x":1}}]}`, "m", 0},
		"other model":           {`{"data":[{"id":"other","context_length":1000}]}`, "m", 0},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ts, _ := windowServer(t, c.models, "")
			p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
			got, err := p.ContextWindow(context.Background(), c.model)
			if err != nil || got != c.want {
				t.Errorf("ContextWindow = %d, %v; want %d", got, err, c.want)
			}
		})
	}
}

// A llama.cpp router lists models without their window; /props, at the
// server root, answers per model.
func TestContextWindowFromLlamaCppProps(t *testing.T) {
	ts, calls := windowServer(t, `{"data":[{"id":"glimmer"}]}`, `{"default_generation_settings":{"n_ctx":49152}}`)
	p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
	got, err := p.ContextWindow(context.Background(), "glimmer")
	if err != nil || got != 49152 || *calls != 1 {
		t.Errorf("ContextWindow = %d, %v after %d /props calls; want 49152 from one", got, err, *calls)
	}
}

// An upstream that publishes nothing is unknown, not an error; one whose
// model list fails is an error.
func TestContextWindowUnknownAndFailing(t *testing.T) {
	ts, _ := windowServer(t, `{"data":[{"id":"m"}]}`, "")
	p := NewOpenAICompat("up", "openai", ts.URL+"/v1", "")
	if got, err := p.ContextWindow(context.Background(), "m"); err != nil || got != 0 {
		t.Errorf("silent upstream: %d, %v; want 0, nil", got, err)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer failing.Close()
	p = NewOpenAICompat("up", "openai", failing.URL+"/v1", "")
	if _, err := p.ContextWindow(context.Background(), "m"); err == nil {
		t.Error("failing model list: want an error")
	}
}

var _ ContextWindower = (*OpenAICompat)(nil)
