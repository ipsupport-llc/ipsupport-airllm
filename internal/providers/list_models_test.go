package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestOpenAICompatListModels(t *testing.T) {
	var gotAuth, gotPath, gotVersion string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotVersion = r.Header.Get("anthropic-version")
		json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{
				{"id": "gpt-b"}, {"id": "gpt-a"}, {"id": "gpt-b"},
			},
		})
	}))
	defer ts.Close()

	p := NewOpenAICompat("up", "openai", ts.URL, "sk-test")
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if want := []string{"gpt-a", "gpt-b"}; !reflect.DeepEqual(models, want) {
		t.Errorf("models = %v, want %v (sorted, deduped)", models, want)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization = %q, want Bearer sk-test", gotAuth)
	}
	if gotPath != "/models" {
		t.Errorf("path = %q, want /models", gotPath)
	}
	if gotVersion != "" {
		t.Errorf("anthropic-version = %q sent to a non-Anthropic upstream", gotVersion)
	}
}

// Only Anthropic's base URL gets the anthropic-version header.
func TestIsAnthropicBase(t *testing.T) {
	for base, want := range map[string]bool{
		"https://api.anthropic.com/v1":   true,
		"https://api.anthropic.com/v1/":  true,
		"https://API.Anthropic.com/v1":   true,
		"https://api.openai.com/v1":      false,
		"https://openrouter.ai/api/v1":   false,
		"http://localhost:11434/v1":      false,
		"https://api.anthropic.com.evil": false,
	} {
		if got := isAnthropicBase(base); got != want {
			t.Errorf("isAnthropicBase(%q) = %v, want %v", base, got, want)
		}
	}
}

// Anthropic pages its model list (20 per page by default): every page must
// be followed via after_id, not just the first.
func TestOpenAICompatListModelsPaginated(t *testing.T) {
	var queries []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		switch r.URL.Query().Get("after_id") {
		case "":
			json.NewEncoder(w).Encode(map[string]any{
				"data":     []map[string]string{{"id": "claude-b"}, {"id": "claude-a"}},
				"has_more": true, "last_id": "claude-a",
			})
		case "claude-a":
			json.NewEncoder(w).Encode(map[string]any{
				"data":     []map[string]string{{"id": "claude-c"}},
				"has_more": false, "last_id": "claude-c",
			})
		default:
			http.Error(w, "unexpected after_id", http.StatusBadRequest)
		}
	}))
	defer ts.Close()

	p := NewOpenAICompat("up", "openai", ts.URL, "k")
	models, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if want := []string{"claude-a", "claude-b", "claude-c"}; !reflect.DeepEqual(models, want) {
		t.Errorf("models = %v, want %v", models, want)
	}
	if len(queries) != 2 {
		t.Fatalf("requests = %d (%q), want 2", len(queries), queries)
	}
}

// A list that cannot be walked to its end is an error, not a partial list
// the catalog would cache as complete: too many pages, a repeated cursor, or
// has_more without a cursor.
func TestOpenAICompatListModelsUnfinishedPagination(t *testing.T) {
	cases := map[string]struct {
		page     func(r *http.Request) map[string]any
		requests int64
	}{
		"page cap": {func(r *http.Request) map[string]any {
			return map[string]any{"data": []map[string]string{{"id": "m"}}, "has_more": true, "last_id": "m" + r.URL.Query().Get("after_id")}
		}, maxModelPages},
		"repeated cursor": {func(*http.Request) map[string]any {
			return map[string]any{"data": []map[string]string{{"id": "m"}}, "has_more": true, "last_id": "m"}
		}, 2},
		"no cursor": {func(*http.Request) map[string]any {
			return map[string]any{"data": []map[string]string{{"id": "m"}}, "has_more": true}
		}, 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var n atomic.Int64
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				json.NewEncoder(w).Encode(c.page(r))
			}))
			defer ts.Close()

			p := NewOpenAICompat("up", "openai", ts.URL, "")
			if models, err := p.ListModels(context.Background()); err == nil {
				t.Fatalf("models = %v, want an error", models)
			}
			if got := n.Load(); got != c.requests {
				t.Errorf("requests = %d, want %d", got, c.requests)
			}
		})
	}
}

func TestOpenAICompatListModelsNon200(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"nope"}`, http.StatusUnauthorized)
	}))
	defer ts.Close()

	p := NewOpenAICompat("up", "openai", ts.URL, "bad")
	_, err := p.ListModels(context.Background())
	perr, ok := err.(*Error)
	if !ok {
		t.Fatalf("err = %T (%v), want *Error", err, err)
	}
	if perr.Status != http.StatusUnauthorized {
		t.Errorf("Status = %d, want 401", perr.Status)
	}
}

func TestOpenAICompatListModelsBadJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not json"))
	}))
	defer ts.Close()

	p := NewOpenAICompat("up", "openai", ts.URL, "")
	if _, err := p.ListModels(context.Background()); err == nil {
		t.Fatal("malformed JSON must return an error")
	}
}

func TestMockListModels(t *testing.T) {
	m := NewMock("mock")
	models, err := m.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	want := []string{"mock-gpt", "mock-large", "mock-small"}
	if !reflect.DeepEqual(models, want) {
		t.Errorf("models = %v, want %v", models, want)
	}
}

func TestOpenAICompatListModelPricing(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "priced-a", "pricing": map[string]string{"prompt": "0.00000075", "completion": "0.0000045"}},
				{"id": "priced-b", "pricing": map[string]string{"prompt": "0.000001", "completion": "0.000002"}},
				{"id": "priced-b", "pricing": map[string]string{"prompt": "0.000001", "completion": "0.000002"}},
				{"id": "unpriced"},
				{"id": "garbage", "pricing": map[string]string{"prompt": "not-a-number", "completion": "0.000002"}},
				{"id": "overflow", "pricing": map[string]string{"prompt": "999999999", "completion": "0.000002"}},
			},
		})
	}))
	defer ts.Close()

	p := NewOpenAICompat("up", "openrouter", ts.URL, "")
	prices, err := p.ListModelPricing(context.Background())
	if err != nil {
		t.Fatalf("ListModelPricing: %v", err)
	}
	want := []ModelPrice{
		{ID: "priced-a", InputPer1M: 0.75, OutputPer1M: 4.5},
		{ID: "priced-b", InputPer1M: 1, OutputPer1M: 2},
	}
	if !reflect.DeepEqual(prices, want) {
		t.Errorf("prices = %+v, want %+v", prices, want)
	}
}

func TestOpenAICompatListModelPricingNon200(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"nope"}`, http.StatusUnauthorized)
	}))
	defer ts.Close()

	p := NewOpenAICompat("up", "openrouter", ts.URL, "bad")
	if _, err := p.ListModelPricing(context.Background()); err == nil {
		t.Fatal("non-200 upstream must return an error")
	}
}

func TestMockListModelPricing(t *testing.T) {
	m := NewMock("mock")
	prices, err := m.ListModelPricing(context.Background())
	if err != nil {
		t.Fatalf("ListModelPricing: %v", err)
	}
	want := []ModelPrice{{ID: "mock-gpt", InputPer1M: 1, OutputPer1M: 2}}
	if !reflect.DeepEqual(prices, want) {
		t.Errorf("prices = %+v, want %+v", prices, want)
	}
}

// Compile-time capability checks.
var (
	_ ModelLister       = (*OpenAICompat)(nil)
	_ ModelLister       = (*Mock)(nil)
	_ PricedModelLister = (*OpenAICompat)(nil)
	_ PricedModelLister = (*Mock)(nil)
)
