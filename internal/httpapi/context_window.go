package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/providers"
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

// windowCall is one upstream call in flight. Whoever needs its answer waits
// on done with their own deadline; the call runs to its end even when all of
// them have given up, and its answer lands in the cache.
type windowCall struct {
	done chan struct{}
	v    any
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
	inflight map[string]*windowCall
	// started is closed (and replaced) whenever a call is registered, so a
	// caller waiting for a slot notices that its key got started.
	started chan struct{}
	slotsMu sync.Once
	slots   chan struct{}
}

func (c *contextWindowCache) startedLocked() chan struct{} {
	if c.started == nil {
		c.started = make(chan struct{})
	}
	return c.started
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

// catalog returns provider's model-list windows for reg; ok when fresh.
func (c *contextWindowCache) catalog(reg *providers.Registry, provider string) (windows map[string]int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return nil, false
	}
	cat, hit := c.catalogs[provider]
	return cat.windows, hit && fresh(cat.at, cat.windows != nil, time.Now())
}

// servedFor returns t's own answer for reg; ok when fresh.
func (c *contextWindowCache) servedFor(reg *providers.Registry, t windowTarget) (tokens int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return 0, false
	}
	sv, hit := c.served[t]
	return sv.tokens, hit && fresh(sv.at, sv.tokens > 0, time.Now())
}

// cached resolves t for reg from the cache alone: ok is false when a lookup
// is still needed.
func (c *contextWindowCache) cached(reg *providers.Registry, t windowTarget) (tokens int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return 0, false
	}
	return c.cachedLocked(t, time.Now())
}

func (c *contextWindowCache) cachedLocked(t windowTarget, now time.Time) (tokens int, ok bool) {
	cat, hit := c.catalogs[t.provider]
	if !hit || !fresh(cat.at, cat.windows != nil, now) {
		return 0, false
	}
	if n := cat.windows[t.model]; n > 0 {
		return n, true
	}
	sv, hit := c.served[t]
	return sv.tokens, hit && fresh(sv.at, sv.tokens > 0, now)
}

// putCatalog stores provider's model-list windows for reg. A failed read
// (nil) does not replace a list read before: what it said is kept, and
// asked again once the unknown TTL passes.
func (c *contextWindowCache) putCatalog(reg *providers.Registry, provider string, w map[string]int) map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return w
	}
	if c.catalogs == nil {
		c.catalogs = map[string]catalogWindows{}
	}
	if w == nil {
		if old := c.catalogs[provider]; old.windows != nil {
			c.catalogs[provider] = catalogWindows{windows: old.windows, at: time.Now().Add(contextWindowUnknownTTL - contextWindowTTL)}
			return old.windows
		}
	}
	c.catalogs[provider] = catalogWindows{windows: w, at: time.Now()}
	return w
}

// putServed stores t's own answer for reg. A failed lookup does not replace
// a window the server reported before; it is asked again once the unknown
// TTL passes.
func (c *contextWindowCache) putServed(reg *providers.Registry, t windowTarget, n int, failed bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.syncLocked(reg) {
		return n
	}
	if c.served == nil {
		c.served = map[windowTarget]servedWindow{}
	}
	if failed {
		if old := c.served[t]; old.tokens > 0 {
			c.served[t] = servedWindow{tokens: old.tokens, at: time.Now().Add(contextWindowUnknownTTL - contextWindowTTL)}
			return old.tokens
		}
	}
	c.served[t] = servedWindow{tokens: n, at: time.Now()}
	return n
}

// call returns the answer of the upstream call named key, starting it if
// none is in flight: it takes one of the gateway's slots, unless none frees
// up before wait ends, and the decision to start is made under the lock with
// wait still open. fn runs detached from every caller, so it finishes and
// caches its answer even when they have all given up. Each caller waits with
// its own wait; ok is false when it ended first.
func (c *contextWindowCache) call(wait context.Context, key string, fn func(context.Context) any) (v any, ok bool) {
	for {
		c.mu.Lock()
		running := c.inflight[key]
		started := c.startedLocked()
		c.mu.Unlock()
		if running == nil {
			select {
			case c.sem() <- struct{}{}:
				running = c.start(wait, key, fn)
			case <-started:
				continue // something got started: maybe this key
			case <-wait.Done():
				return nil, false
			}
			if running == nil {
				if wait.Err() != nil {
					return nil, false
				}
				continue
			}
		}
		select {
		case <-running.done:
			return running.v, true
		case <-wait.Done():
			return nil, false
		}
	}
}

// start registers and runs the call named key with the slot the caller
// holds, unless someone started it meanwhile or the wait has ended; then it
// gives the slot back and returns nil.
func (c *contextWindowCache) start(wait context.Context, key string, fn func(context.Context) any) *windowCall {
	c.mu.Lock()
	if c.inflight[key] != nil || wait.Err() != nil {
		c.mu.Unlock()
		<-c.sem()
		return nil
	}
	if c.inflight == nil {
		c.inflight = map[string]*windowCall{}
	}
	wc := &windowCall{done: make(chan struct{})}
	c.inflight[key] = wc
	close(c.startedLocked())
	c.started = make(chan struct{})
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), contextWindowLookupTimeout)
		wc.v = fn(ctx)
		cancel()
		c.mu.Lock()
		delete(c.inflight, key)
		c.mu.Unlock()
		close(wc.done)
		<-c.sem()
	}()
	return wc
}

// providerWindower is the provider named name in reg, when it can report
// context windows.
func providerWindower(reg *providers.Registry, name string) providers.ContextWindower {
	e, ok := reg.Get(name)
	if !ok {
		return nil
	}
	cw, _ := e.Provider.(providers.ContextWindower)
	return cw
}

// fetchCatalog makes sure provider's model list for reg is known, asking
// the upstream when it is not; ok is false when wait ended first.
func (s *Server) fetchCatalog(wait context.Context, reg *providers.Registry, provider string, cw providers.ContextWindower) bool {
	c := &s.windows
	if _, ok := c.catalog(reg, provider); ok {
		return true
	}
	_, ok := c.call(wait, fmt.Sprintf("%p\x00catalog\x00%s", reg, provider), func(ctx context.Context) any {
		if w, ok := c.catalog(reg, provider); ok {
			return w // filled by a call that just ended
		}
		w, err := cw.ModelContextWindows(ctx)
		if err != nil {
			slog.Debug("model list for context windows failed", "provider", provider, "err", err)
			w = nil
		}
		return c.putCatalog(reg, provider, w)
	})
	return ok
}

// fetchServed makes sure t's own answer for reg is known, asking the server
// when it is not; ok is false when wait ended first.
func (s *Server) fetchServed(wait context.Context, reg *providers.Registry, t windowTarget, cw providers.ContextWindower) bool {
	c := &s.windows
	if _, ok := c.servedFor(reg, t); ok {
		return true
	}
	_, ok := c.call(wait, fmt.Sprintf("%p\x00served\x00%s\x00%s", reg, t.provider, t.model), func(ctx context.Context) any {
		if n, ok := c.servedFor(reg, t); ok {
			return n
		}
		n, err := cw.ServedContextWindow(ctx, t.model)
		if err != nil {
			slog.Debug("served context window lookup failed", "provider", t.provider, "model", t.model, "err", err)
		}
		return c.putServed(reg, t, n, err != nil)
	})
	return ok
}

// windowJob is one lookup: a provider's model list (target nil), or one
// model's own answer from its server.
type windowJob struct {
	provider string
	target   *windowTarget
}

// aliasContextWindows resolves the context window of each alias whose own
// setting is 0 from its targets: the smallest window any of them reports,
// since a request may be served by any tier. An alias none of whose targets
// says gets none, and so does one with a target still unanswered when the
// wait ends, which might have been smaller.
//
// A target whose provider cannot report a window counts as silent at once.
// Within contextWindowWait from the start of the call, a few workers fetch
// each provider's model list once and, as soon as one is in, ask the
// servers of the models it does not cover; no job starts after the wait.
// The answer is read from one snapshot of the cache.
func (s *Server) aliasContextWindows(ctx context.Context, targets map[string][]windowTarget) map[string]int {
	wait, cancel := context.WithTimeout(ctx, contextWindowWait)
	defer cancel()
	reg := s.reg()
	c := &s.windows

	windowers := map[string]providers.ContextWindower{}
	byProvider := map[string][]windowTarget{}
	seen := map[windowTarget]bool{}
	for _, ts := range targets {
		for _, t := range ts {
			if seen[t] {
				continue
			}
			seen[t] = true
			if _, known := windowers[t.provider]; !known {
				windowers[t.provider] = providerWindower(reg, t.provider)
			}
			if windowers[t.provider] != nil {
				byProvider[t.provider] = append(byProvider[t.provider], t)
			}
		}
	}

	if len(byProvider) > 0 {
		jobs := make(chan windowJob, len(seen)+len(byProvider))
		var pending sync.WaitGroup
		for p := range byProvider {
			pending.Add(1)
			jobs <- windowJob{provider: p}
		}
		go func() { pending.Wait(); close(jobs) }()
		var workers sync.WaitGroup
		for range min(contextWindowParallel, len(seen)) {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for job := range jobs {
					if wait.Err() == nil {
						s.runWindowJob(wait, reg, job, windowers[job.provider], byProvider[job.provider], jobs, &pending)
					}
					pending.Done()
				}
			}()
		}
		done := make(chan struct{})
		go func() { workers.Wait(); close(done) }()
		select {
		case <-done:
		case <-wait.Done():
			// Workers drain the queue without starting anything more.
		}
	}

	return c.smallestWindows(reg, targets, windowers)
}

// runWindowJob runs one job; a model list that came in queues the server
// lookups for the models it does not cover.
func (s *Server) runWindowJob(wait context.Context, reg *providers.Registry, job windowJob, cw providers.ContextWindower, ts []windowTarget, jobs chan<- windowJob, pending *sync.WaitGroup) {
	if job.target != nil {
		s.fetchServed(wait, reg, *job.target, cw)
		return
	}
	if !s.fetchCatalog(wait, reg, job.provider, cw) {
		return
	}
	w, ok := s.windows.catalog(reg, job.provider)
	if !ok {
		return
	}
	for i := range ts {
		if w[ts[i].model] == 0 {
			pending.Add(1)
			jobs <- windowJob{provider: job.provider, target: &ts[i]}
		}
	}
}

// smallestWindows reads, under one lock, the smallest window each alias's
// targets report. A target whose provider cannot report one is skipped; an
// alias with a target not known yet gets none.
func (c *contextWindowCache) smallestWindows(reg *providers.Registry, targets map[string][]windowTarget, windowers map[string]providers.ContextWindower) map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]int{}
	if !c.syncLocked(reg) {
		return out
	}
	now := time.Now()
	for alias, ts := range targets {
		smallest, pending := 0, false
		for _, t := range ts {
			if windowers[t.provider] == nil {
				continue // cannot say
			}
			n, ok := c.cachedLocked(t, now)
			if !ok {
				pending = true
				break
			}
			if n > 0 && (smallest == 0 || n < smallest) {
				smallest = n
			}
		}
		if !pending && smallest > 0 {
			out[alias] = smallest
		}
	}
	return out
}
