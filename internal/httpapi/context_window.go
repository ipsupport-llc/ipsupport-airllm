package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/providers"
	"golang.org/x/sync/singleflight"
)

// How long an upstream's answer is reused (a window it reported, a catalog
// it served), how long one that did not say or could not be asked is left
// alone, how many upstream calls the gateway makes at once across every
// request, and how long one such call may take: it may outlive the wait of
// the request that started it, and then fills the cache for the next one.
const (
	contextWindowTTL           = 10 * time.Minute
	contextWindowUnknownTTL    = time.Minute
	contextWindowParallel      = 8
	contextWindowLookupTimeout = 10 * time.Second
)

// contextWindowWait bounds how long /v1/models waits for lookups in all. A
// variable only so tests can shorten it.
var contextWindowWait = 3 * time.Second

// errLookupNotStarted is a lookup that got no answer before its request's
// wait ended. Nothing is cached for it here.
var errLookupNotStarted = errors.New("context window lookup not finished")

// windowTarget is one provider/upstream-model pair of an alias.
type windowTarget struct{ provider, model string }

type catalogWindows struct {
	windows map[string]int // nil: the model list could not be read
	at      time.Time
}

type servedWindow struct {
	tokens int // 0: the server does not say
	at     time.Time
}

// contextWindowCache keeps what upstreams report about context windows: each
// provider's model list once (every model on it resolves from that one
// fetch), and the per-model answer of servers that report it themselves.
//
// It holds answers for one provider registry: a lookup names the registry it
// took its provider from, an answer for an older registry is neither read
// nor written, and the first use of a newer one drops what the old one
// learned. A provider edit therefore never leaves an old address's answer
// behind. The zero value is ready to use.
type contextWindowCache struct {
	mu       sync.Mutex
	reg      *providers.Registry
	catalogs map[string]catalogWindows
	served   map[windowTarget]servedWindow
	group    singleflight.Group
	slotsMu  sync.Once
	slots    chan struct{}
}

func (c *contextWindowCache) sem() chan struct{} {
	c.slotsMu.Do(func() { c.slots = make(chan struct{}, contextWindowParallel) })
	return c.slots
}

// syncLocked makes reg the cache's registry when it is newer, and reports
// whether answers for reg may be read and written. Callers hold c.mu.
func (c *contextWindowCache) syncLocked(reg *providers.Registry) bool {
	if c.reg == reg {
		return true
	}
	if c.reg != nil && c.reg.Generation() > reg.Generation() {
		return false // a lookup from before a reload
	}
	c.reg, c.catalogs, c.served = reg, nil, nil
	return true
}

func fresh(at time.Time, known bool, now time.Time) bool {
	ttl := contextWindowTTL
	if !known {
		ttl = contextWindowUnknownTTL
	}
	return now.Sub(at) <= ttl
}

// cached resolves t for reg from the cache alone: ok is false when a lookup
// is still needed.
func (c *contextWindowCache) cached(reg *providers.Registry, t windowTarget, now time.Time) (tokens int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return 0, false
	}
	cat, hit := c.catalogs[t.provider]
	if !hit || !fresh(cat.at, cat.windows != nil, now) {
		return 0, false
	}
	if n := cat.windows[t.model]; n > 0 {
		return n, true
	}
	sv, hit := c.served[t]
	if !hit || !fresh(sv.at, sv.tokens > 0, now) {
		return 0, false
	}
	return sv.tokens, true
}

func (c *contextWindowCache) catalogFresh(reg *providers.Registry, provider string) (map[string]int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return nil, false
	}
	cat, hit := c.catalogs[provider]
	if !hit || !fresh(cat.at, cat.windows != nil, time.Now()) {
		return nil, false
	}
	return cat.windows, true
}

func (c *contextWindowCache) putCatalog(reg *providers.Registry, provider string, w map[string]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return
	}
	if c.catalogs == nil {
		c.catalogs = map[string]catalogWindows{}
	}
	c.catalogs[provider] = catalogWindows{windows: w, at: time.Now()}
}

func (c *contextWindowCache) putServed(reg *providers.Registry, t windowTarget, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return
	}
	if c.served == nil {
		c.served = map[windowTarget]servedWindow{}
	}
	c.served[t] = servedWindow{tokens: n, at: time.Now()}
}

// upstreamCall makes one upstream call as the leader of key: it takes one of
// the gateway's slots, unless none frees up before wait ends, and runs fn
// detached from the request, so a call that outlives the wait still
// finishes and caches its answer. Callers of the same key share the leader's
// result without a slot of their own.
func (c *contextWindowCache) upstreamCall(wait context.Context, key string, fn func(context.Context) any) (any, error) {
	v, err, _ := c.group.Do(key, func() (any, error) {
		select {
		case c.sem() <- struct{}{}:
		case <-wait.Done():
			return nil, errLookupNotStarted
		}
		if wait.Err() != nil { // the wait ended while a slot was also free
			<-c.sem()
			return nil, errLookupNotStarted
		}
		done := make(chan any, 1)
		go func() {
			defer func() { <-c.sem() }()
			ctx, cancel := context.WithTimeout(context.Background(), contextWindowLookupTimeout)
			defer cancel()
			done <- fn(ctx)
		}()
		select {
		case v := <-done:
			return v, nil
		case <-wait.Done():
			return nil, errLookupNotStarted // still running: it caches when it ends
		}
	})
	return v, err
}

// lookupWindow resolves t for reg: its provider's model list, then the
// server's own answer for the model. ok is false when the answer is not
// known by the end of wait.
func (s *Server) lookupWindow(wait context.Context, reg *providers.Registry, t windowTarget) (tokens int, ok bool) {
	c := &s.windows
	if n, ok := c.cached(reg, t, time.Now()); ok {
		return n, true
	}
	e, found := reg.Get(t.provider)
	if !found {
		return 0, true
	}
	cw, can := e.Provider.(providers.ContextWindower)
	if !can {
		return 0, true
	}
	windows, fromCache := c.catalogFresh(reg, t.provider)
	if !fromCache {
		v, err := c.upstreamCall(wait, fmt.Sprintf("%p\x00catalog\x00%s", reg, t.provider), func(ctx context.Context) any {
			w, err := cw.ModelContextWindows(ctx)
			if err != nil {
				slog.Debug("model list for context windows failed", "provider", t.provider, "err", err)
				w = nil
			}
			c.putCatalog(reg, t.provider, w)
			return w
		})
		if err != nil {
			return 0, false
		}
		windows = v.(map[string]int)
	}
	if n := windows[t.model]; n > 0 {
		return n, true
	}
	v, err := c.upstreamCall(wait, fmt.Sprintf("%p\x00served\x00%s\x00%s", reg, t.provider, t.model), func(ctx context.Context) any {
		n, err := cw.ServedContextWindow(ctx, t.model)
		if err != nil {
			slog.Debug("served context window lookup failed", "provider", t.provider, "model", t.model, "err", err)
			n = 0
		}
		c.putServed(reg, t, n)
		return n
	})
	if err != nil {
		return 0, false
	}
	return v.(int), true
}

// aliasContextWindows resolves the context window of each alias whose own
// setting is 0 from its targets: the smallest window any of them reports,
// since a request may be served by any tier. An alias none of whose targets
// says gets none, and so does one with a target still unanswered when the
// wait ends, which might have been smaller.
//
// Cached answers are read first. The rest are worked through by a few
// workers within contextWindowWait from the start of the call; an upstream
// call takes one of the gateway's slots, and one that has not started when
// the wait ends is not started.
func (s *Server) aliasContextWindows(ctx context.Context, targets map[string][]windowTarget) map[string]int {
	wait, cancel := context.WithTimeout(ctx, contextWindowWait)
	defer cancel()
	reg := s.reg()
	now := time.Now()

	found := map[windowTarget]int{}
	var todo []windowTarget
	for _, ts := range targets {
		for _, t := range ts {
			if _, seen := found[t]; seen {
				continue
			}
			if n, ok := s.windows.cached(reg, t, now); ok {
				found[t] = n
				continue
			}
			found[t] = -1 // pending
			todo = append(todo, t)
		}
	}

	if len(todo) > 0 {
		var mu sync.Mutex
		queue := make(chan windowTarget, len(todo))
		for _, t := range todo {
			queue <- t
		}
		close(queue)
		var wg sync.WaitGroup
		for range min(contextWindowParallel, len(todo)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for t := range queue {
					if wait.Err() != nil {
						return
					}
					if n, ok := s.lookupWindow(wait, reg, t); ok {
						mu.Lock()
						found[t] = n
						mu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
		// An answer another request brought in meanwhile counts too.
		for _, t := range todo {
			if found[t] < 0 {
				if n, ok := s.windows.cached(reg, t, time.Now()); ok {
					found[t] = n
				}
			}
		}
	}

	out := map[string]int{}
	for alias, ts := range targets {
		smallest := 0
		for _, t := range ts {
			n := found[t]
			if n < 0 {
				smallest = 0
				break
			}
			if n > 0 && (smallest == 0 || n < smallest) {
				smallest = n
			}
		}
		if smallest > 0 {
			out[alias] = smallest
		}
	}
	return out
}
