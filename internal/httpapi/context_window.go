package httpapi

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/providers"
	"golang.org/x/sync/singleflight"
)

// How long a context window an upstream reported is reused, and how long
// an upstream that did not say (or could not be asked) is left alone.
const (
	contextWindowTTL        = 10 * time.Minute
	contextWindowUnknownTTL = time.Minute
	contextWindowTimeout    = 3 * time.Second
	contextWindowParallel   = 8
)

type contextWindowEntry struct {
	tokens int // 0: the upstream does not say
	at     time.Time
}

// contextWindowCache keeps the context windows upstreams report, keyed by
// provider and upstream model. The zero value is ready to use.
type contextWindowCache struct {
	mu      sync.Mutex
	entries map[string]contextWindowEntry
	group   singleflight.Group
}

func (c *contextWindowCache) get(key string, now time.Time) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return 0, false
	}
	ttl := contextWindowTTL
	if e.tokens == 0 {
		ttl = contextWindowUnknownTTL
	}
	if now.Sub(e.at) > ttl {
		return 0, false
	}
	return e.tokens, true
}

func (c *contextWindowCache) put(key string, tokens int, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]contextWindowEntry{}
	}
	c.entries[key] = contextWindowEntry{tokens: tokens, at: now}
}

// windowTarget is one provider/upstream-model pair of an alias.
type windowTarget struct{ provider, model string }

// upstreamContextWindow is the context window provider reports for model:
// 0 when the provider does not say, cannot be asked, or is not loaded.
func (s *Server) upstreamContextWindow(ctx context.Context, t windowTarget) int {
	key := t.provider + "\x00" + t.model
	if n, ok := s.windows.get(key, time.Now()); ok {
		return n
	}
	v, _, _ := s.windows.group.Do(key, func() (any, error) {
		if n, ok := s.windows.get(key, time.Now()); ok {
			return n, nil
		}
		n := 0
		if e, ok := s.reg().Get(t.provider); ok {
			if cw, ok := e.Provider.(providers.ContextWindower); ok {
				// Detached from the caller: a client that hangs up must not
				// fail a lookup every other caller of the key is waiting on.
				cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), contextWindowTimeout)
				got, err := cw.ContextWindow(cctx, t.model)
				cancel()
				if err != nil {
					slog.Debug("context window lookup failed", "provider", t.provider, "model", t.model, "err", err)
				} else {
					n = got
				}
			}
		}
		s.windows.put(key, n, time.Now())
		return n, nil
	})
	return v.(int)
}

// aliasContextWindows resolves the context window of each alias whose own
// setting is 0 from its targets: the smallest window any of them reports,
// since a request may be served by any tier. An alias none of whose targets
// says gets none. Lookups run in parallel, a few at a time, and the answer
// waits for them at most contextWindowTimeout in all: a lookup still running
// then finishes in the background and fills the cache for the next caller.
func (s *Server) aliasContextWindows(ctx context.Context, targets map[string][]windowTarget) map[string]int {
	var mu sync.Mutex
	found := map[windowTarget]int{}
	var wg sync.WaitGroup
	sem := make(chan struct{}, contextWindowParallel)
	started := map[windowTarget]bool{}
	for _, ts := range targets {
		for _, t := range ts {
			if started[t] {
				continue
			}
			started[t] = true
			wg.Add(1)
			go func(t windowTarget) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				n := s.upstreamContextWindow(ctx, t)
				mu.Lock()
				found[t] = n
				mu.Unlock()
			}(t)
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	timer := time.NewTimer(contextWindowTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
	mu.Lock()
	defer mu.Unlock()
	out := map[string]int{}
	for alias, ts := range targets {
		for _, t := range ts {
			if n := found[t]; n > 0 && (out[alias] == 0 || n < out[alias]) {
				out[alias] = n
			}
		}
	}
	return out
}
