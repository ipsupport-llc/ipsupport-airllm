package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/auth"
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

// Several models on one provider are resolved from one model list fetch.
func TestAliasContextWindowsFetchEachCatalogOnce(t *testing.T) {
	var calls atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"data":[{"id":"a","context_length":1000},{"id":"b","context_length":2000},{"id":"c","context_length":3000}]}`)
	}))
	defer ts.Close()
	s := newRunChatTestServer(t, providers.NewOpenAICompat("up", "openai", ts.URL+"/v1", ""))
	got := s.aliasContextWindows(context.Background(), map[string][]windowTarget{
		"x": {{"up", "a"}, {"up", "b"}}, "y": {{"up", "c"}},
	})
	if got["x"] != 1000 || got["y"] != 3000 || calls.Load() != 1 {
		t.Errorf("windows %v after %d upstream calls; want x=1000 y=3000 from one call", got, calls.Load())
	}
}

// A target still unanswered when the wait ends might have been smaller: its
// alias publishes no window this time, and the lookup fills the cache for
// the next caller.
func TestAliasContextWindowsOmitWhilePending(t *testing.T) {
	old := contextWindowWait
	contextWindowWait = 100 * time.Millisecond
	defer func() { contextWindowWait = old }()
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		fmt.Fprint(w, `{"data":[{"id":"s","context_length":4096}]}`)
	}))
	defer slow.Close()
	var once sync.Once
	defer once.Do(func() { close(release) })
	fast, _ := windowUpstream(t, "f", 200000)
	s := newRunChatTestServer(t,
		providers.NewOpenAICompat("slow", "openai", slow.URL+"/v1", ""),
		providers.NewOpenAICompat("fast", "openai", fast.URL+"/v1", ""))
	targets := map[string][]windowTarget{"a": {{"fast", "f"}, {"slow", "s"}}}
	if got := s.aliasContextWindows(context.Background(), targets); got["a"] != 0 {
		t.Errorf("window %d published while a target was unanswered", got["a"])
	}
	once.Do(func() { close(release) })
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := s.aliasContextWindows(context.Background(), targets); got["a"] == 4096 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the background lookup never filled the cache")
}

// A provider rebuild drops what upstreams said: the new registry's provider
// (here, at a new address) is asked, and an answer for the old registry is
// neither read nor written any more.
func TestContextWindowCacheFollowsTheRegistry(t *testing.T) {
	oldUp, _ := windowUpstream(t, "m", 8192)
	newUp, newCalls := windowUpstream(t, "m", 4096)
	s := newRunChatTestServer(t, providers.NewOpenAICompat("up", "openai", oldUp.URL+"/v1", ""))
	targets := map[string][]windowTarget{"a": {{"up", "m"}}}
	oldReg := s.reg()
	if got := s.aliasContextWindows(context.Background(), targets); got["a"] != 8192 {
		t.Fatalf("old address: %v", got)
	}
	reg := providers.NewRegistry()
	reg.Register(providers.NewOpenAICompat("up", "openai", newUp.URL+"/v1", ""), 0)
	s.regPtr.Store(reg)
	if got := s.aliasContextWindows(context.Background(), targets); got["a"] != 4096 || newCalls.Load() == 0 {
		t.Errorf("after the edit: %v; want the new address's 4096", got)
	}
	s.windows.putCatalog(oldReg, "up", map[string]int{"m": 1})
	if n, ok := s.windows.cached(reg, windowTarget{"up", "m"}); !ok || n != 4096 {
		t.Errorf("a late answer for the old registry overwrote the new one: %d, %v", n, ok)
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

// A save that leaves context_window out (a console tab from before the field)
// keeps the stored window; an explicit 0 clears it.
func TestAliasSaveKeepsAnOmittedContextWindow(t *testing.T) {
	admin := auth.Principal{Subject: "cw-admin", Roles: []string{auth.AdminRole}}
	f := newCacheFixture(t, &admin)
	f.srv.ensureUserFn = func(context.Context, auth.Principal) (ensuredUser, error) {
		return ensuredUser{roles: admin.Roles}, nil
	}
	f.srv.auditHook = func(context.Context, string, string, string, any) {}
	var provider string
	if err := f.direct.QueryRow(context.Background(), `SELECT provider_name FROM alias_targets WHERE alias = $1`, f.alias).Scan(&provider); err != nil {
		t.Fatalf("provider: %v", err)
	}
	put := func(extra string) {
		t.Helper()
		body := fmt.Sprintf(`{"protocol":"openai","targets":[{"priority":0,"provider":%q,"upstream_model":"mock-gpt"}]%s}`, provider, extra)
		req := httptest.NewRequest(http.MethodPut, "/api/admin/aliases/"+f.alias, strings.NewReader(body))
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		if rec.Code/100 != 2 {
			t.Fatalf("save %s: %d %s", extra, rec.Code, rec.Body.String())
		}
	}
	stored := func() int {
		t.Helper()
		var n int
		if err := f.direct.QueryRow(context.Background(), `SELECT context_window FROM model_aliases WHERE alias = $1`, f.alias).Scan(&n); err != nil {
			t.Fatalf("read: %v", err)
		}
		return n
	}
	put(`,"context_window":131072`)
	if n := stored(); n != 131072 {
		t.Fatalf("stored %d, want 131072", n)
	}
	put("")
	if n := stored(); n != 131072 {
		t.Errorf("an omitted field reset the window to %d", n)
	}
	put(`,"context_window":0`)
	if n := stored(); n != 0 {
		t.Errorf("an explicit 0 left %d", n)
	}
}

// A failed refresh keeps the window the upstream reported before, rather
// than turning it into unknown and letting a larger tier's window through.
func TestContextWindowFailedRefreshKeepsTheKnownWindow(t *testing.T) {
	s := newRunChatTestServer(t)
	reg := s.reg()
	s.windows.putCatalog(reg, "up", map[string]int{"m": 4096})
	if got := s.windows.putCatalog(reg, "up", nil); got["m"] != 4096 {
		t.Errorf("failed refresh returned %v", got)
	}
	if n, ok := s.windows.cached(reg, windowTarget{"up", "m"}); !ok || n != 4096 {
		t.Errorf("cached %d, %v; want the earlier 4096", n, ok)
	}
	tg := windowTarget{"up", "x"}
	s.windows.putServed(reg, tg, 8192, false)
	if n := s.windows.putServed(reg, tg, 0, true); n != 8192 {
		t.Errorf("failed served refresh returned %d, want 8192", n)
	}
}

// Every caller waits for an upstream call with its own deadline, and a call
// that outlives the caller that started it is joined, not repeated.
func TestContextWindowCallersWaitWithTheirOwnDeadline(t *testing.T) {
	c := &contextWindowCache{}
	release := make(chan struct{})
	var started atomic.Int64
	fn := func(context.Context) any { started.Add(1); <-release; return 7 }

	short, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelShort()
	if _, ok := c.call(short, "k", fn); ok {
		t.Fatal("the short caller got an answer before the call ended")
	}
	long, cancelLong := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelLong()
	got := make(chan any, 1)
	go func() { v, _ := c.call(long, "k", fn); got <- v }()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if v := <-got; v != 7 || started.Load() != 1 {
		t.Errorf("long caller got %v after %d upstream calls; want 7 from the one call", v, started.Load())
	}
}

// A slow model list of one provider does not hold up the server lookups of
// another, whose list came in.
func TestContextWindowSlowCatalogDoesNotBlockOthers(t *testing.T) {
	old := contextWindowWait
	contextWindowWait = 300 * time.Millisecond
	defer func() { contextWindowWait = old }()
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer slow.Close()
	defer close(release)
	props := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":16384}}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
	}))
	defer props.Close()
	s := newRunChatTestServer(t,
		providers.NewOpenAICompat("slow", "openai", slow.URL+"/v1", ""),
		providers.NewOpenAICompat("props", "openai", props.URL+"/v1", ""))
	targets := map[string][]windowTarget{"blocked": {{"slow", "x"}}, "ok": {{"props", "m"}}}
	if got := s.aliasContextWindows(context.Background(), targets); got["ok"] != 16384 || got["blocked"] != 0 {
		t.Errorf("windows = %v; want ok=16384 from /props and nothing for the slow one", got)
	}
}
