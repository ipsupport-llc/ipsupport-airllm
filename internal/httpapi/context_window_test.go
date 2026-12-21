package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/providers"
)

// windowUpstream publishes model with window in its model list and counts
// how often it is asked.
func windowUpstream(t *testing.T, model string, window int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"data":[{"id":%q,"context_length":%d}]}`, model, window)
	}))
	t.Cleanup(ts.Close)
	return ts, &calls
}

// An alias gets the smallest window its targets report (any tier may serve
// it); a target that does not say is left out; one with none known gets none.
// A window once found is reused rather than asked again.
func TestAliasContextWindowsTakeTheSmallest(t *testing.T) {
	big, bigCalls := windowUpstream(t, "big", 200000)
	small, _ := windowUpstream(t, "small", 32768)
	silent, _ := windowUpstream(t, "other", 1)
	s := newRunChatTestServer(t,
		providers.NewOpenAICompat("big", "openai", big.URL+"/v1", ""),
		providers.NewOpenAICompat("small", "openai", small.URL+"/v1", ""),
		providers.NewOpenAICompat("silent", "openai", silent.URL+"/v1", ""),
		providers.NewMock("mock"))
	targets := map[string][]windowTarget{
		"two-tier":  {{"big", "big"}, {"small", "small"}},
		"one-known": {{"big", "big"}, {"silent", "m"}, {"mock", "mock-gpt"}},
		"unknown":   {{"silent", "m"}, {"mock", "mock-gpt"}, {"missing", "x"}},
	}
	got := s.aliasContextWindows(context.Background(), targets)
	want := map[string]int{"two-tier": 32768, "one-known": 200000}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("windows = %v, want %v", got, want)
	}
	before := bigCalls.Load()
	s.aliasContextWindows(context.Background(), targets)
	if bigCalls.Load() != before {
		t.Errorf("a known window was looked up again (%d more calls)", bigCalls.Load()-before)
	}
}

// GET /v1/models publishes an alias's own window as context_length, and
// leaves the field out when neither the alias nor its upstreams say.
func TestModelsPublishContextLength(t *testing.T) {
	f := newCacheFixture(t, nil)
	models := func() map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		wantStatus(t, rec, http.StatusOK, "list models")
		var out struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, m := range out.Data {
			if m["id"] == f.alias {
				return m
			}
		}
		t.Fatalf("alias %s not listed: %s", f.alias, rec.Body.String())
		return nil
	}
	if m := models(); m["context_length"] != nil {
		t.Errorf("unknown window published: %v", m)
	}
	if _, err := f.direct.Exec(context.Background(), `UPDATE model_aliases SET context_window = 131072 WHERE alias = $1`, f.alias); err != nil {
		t.Fatalf("set window: %v", err)
	}
	if m := models(); m["context_length"] != float64(131072) {
		t.Errorf("context_length = %v, want 131072", m["context_length"])
	}
}
