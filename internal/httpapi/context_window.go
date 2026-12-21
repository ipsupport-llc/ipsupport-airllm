package httpapi

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/providers"
	"golang.org/x/sync/singleflight"
)

// How long an upstream's answer is reused (a window it reported, and a
// catalog it served), how long one that did not say or could not be asked is
// left alone, how long /v1/models waits for lookups in all, and how many
// lookups the gateway runs at once across every request.
const (
	contextWindowTTL           = 10 * time.Minute
	contextWindowUnknownTTL    = time.Minute
	contextWindowParallel      = 8
	contextWindowLookupTimeout = 10 * time.Second // one upstream call; it may outlive the wait
)

// contextWindowWait is a variable only so tests can shorten it.
var contextWindowWait = 3 * time.Second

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
// provider's model list once (every model on it is resolved from that one
// fetch), and the per-model answer of servers that report it themselves.
// reset drops everything when the providers are rebuilt; a lookup that
// started before a reset does not write its answer back. The zero value is
// ready to use.
type contextWindowCache struct {
	mu       sync.Mutex
	gen      uint64
	catalogs map[string]catalogWindows
	served   map[windowTarget]servedWindow
	group    singleflight.Group
	slots    chan struct{}
	once     sync.Once
}

func (c *contextWindowCache) sem() chan struct{} {
	c.once.Do(func() { c.slots = make(chan struct{}, contextWindowParallel) })
	return c.slots
}

func (c *contextWindowCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.catalogs = nil
	c.served = nil
}

func fresh(at time.Time, known bool, now time.Time) bool {
	ttl := contextWindowTTL
	if !known {
		ttl = contextWindowUnknownTTL
	}
	return now.Sub(at) <= ttl
}

// cached resolves t from the cache alone: ok is false when a lookup is
// still needed.
func (c *contextWindowCache) cached(t windowTarget, now time.Time) (tokens int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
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

// upstreamContextWindow looks t up: its provider's model list, then the
// server's own answer for the model. 0 when neither says or the provider
// cannot be asked.
func (s *Server) upstreamContextWindow(t windowTarget) int {
	c := &s.windows
	if n, ok := c.cached(t, time.Now()); ok {
		return n
	}
	e, ok := s.reg().Get(t.provider)
	if !ok {
		return 0
	}
	cw, ok := e.Provider.(providers.ContextWindower)
	if !ok {
		return 0
	}
	c.mu.Lock()
	gen := c.gen
	c.mu.Unlock()
	// Keys carry the generation, so a lookup started after a reset never
	// joins one started before it.
	keyPrefix := strconv.FormatUint(gen, 10) + "\x00"

	windows, _, _ := c.group.Do(keyPrefix+"catalog\x00"+t.provider, func() (any, error) {
		c.mu.Lock()
		if cat, hit := c.catalogs[t.provider]; hit && fresh(cat.at, cat.windows != nil, time.Now()) {
			c.mu.Unlock()
			return cat.windows, nil
		}
		c.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), contextWindowLookupTimeout)
		w, err := cw.ModelContextWindows(ctx)
		cancel()
		if err != nil {
			slog.Debug("model list for context windows failed", "provider", t.provider, "err", err)
			w = nil
		}
		c.mu.Lock()
		if c.gen == gen {
			if c.catalogs == nil {
				c.catalogs = map[string]catalogWindows{}
			}
			c.catalogs[t.provider] = catalogWindows{windows: w, at: time.Now()}
		}
		c.mu.Unlock()
		return w, nil
	})
	if n := windows.(map[string]int)[t.model]; n > 0 {
		return n
	}

	v, _, _ := c.group.Do(keyPrefix+"served\x00"+t.provider+"\x00"+t.model, func() (any, error) {
		c.mu.Lock()
		if sv, hit := c.served[t]; hit && fresh(sv.at, sv.tokens > 0, time.Now()) {
			c.mu.Unlock()
			return sv.tokens, nil
		}
		c.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), contextWindowLookupTimeout)
		n, err := cw.ServedContextWindow(ctx, t.model)
		cancel()
		if err != nil {
			slog.Debug("served context window lookup failed", "provider", t.provider, "model", t.model, "err", err)
			n = 0
		}
		c.mu.Lock()
		if c.gen == gen {
			if c.served == nil {
				c.served = map[windowTarget]servedWindow{}
			}
			c.served[t] = servedWindow{tokens: n, at: time.Now()}
		}
		c.mu.Unlock()
		return n, nil
	})
	return v.(int)
}

// aliasContextWindows resolves the context window of each alias whose own
// setting is 0 from its targets: the smallest window any of them reports,
// since a request may be served by any tier. An alias none of whose targets
// says gets none, and so does one with a target still unanswered when the
// wait ends, which might have been smaller.
//
// Cached answers are read first. The rest are looked up a few at a time
// across the whole gateway, within contextWindowWait from the start of the
// call: a lookup that has not started by then is not started, and one still
// running finishes in the background and fills the cache for the next
// caller.
func (s *Server) aliasContextWindows(ctx context.Context, targets map[string][]windowTarget) map[string]int {
	deadline := time.NewTimer(contextWindowWait)
	defer deadline.Stop()
	expired := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-deadline.C:
		case <-ctx.Done():
		case <-stop:
			return
		}
		close(expired)
	}()

	var mu sync.Mutex
	found := map[windowTarget]int{}
	now := time.Now()
	var wg sync.WaitGroup
	sem := s.windows.sem()
	for _, ts := range targets {
		for _, t := range ts {
			mu.Lock()
			_, seen := found[t]
			mu.Unlock()
			if seen {
				continue
			}
			n, ok := s.windows.cached(t, now)
			if !ok {
				n = -1 // pending
			}
			mu.Lock()
			found[t] = n
			mu.Unlock()
			if ok {
				continue
			}
			wg.Add(1)
			go func(t windowTarget) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-expired:
					return
				}
				defer func() { <-sem }()
				n := s.upstreamContextWindow(t)
				mu.Lock()
				found[t] = n
				mu.Unlock()
			}(t)
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-expired:
	}

	mu.Lock()
	defer mu.Unlock()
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
