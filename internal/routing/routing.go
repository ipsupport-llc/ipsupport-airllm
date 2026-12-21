// Package routing resolves a client-requested model into a fallback/load-
// balancing plan: targets grouped into priority tiers, with a within-tier
// strategy (round-robin, least-busy, or lcr cost/availability ranking).
// Lower-priority tiers are fallback.
package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/audio"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/lookupcache"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/store"
)

// LCRRank is one target's price/availability figures for the `lcr`
// strategy, supplied by the caller (internal/httpapi) since internal/routing
// has no Redis or pricing access of its own. Price is math.Inf(1) for a
// target with no known price — it must sort after every priced target
// regardless of how large their own prices are, which a finite sentinel
// could not guarantee.
type LCRRank struct {
	Price        float64
	Availability float64
}

// Target is one resolved upstream destination.
type Target struct {
	Provider         string
	UpstreamModel    string
	UpstreamProtocol string
	// DisplayLabel is an operator-chosen name for this target, shown in the
	// X-Backend-Model response header (see Plan.ExposeBackendHeaders)
	// instead of Provider/UpstreamModel — those stay internal. Empty means
	// no label was configured for this target.
	DisplayLabel string
	// Options is the target's own failover policy (alias_targets.options).
	Options TargetOptions
	// Tier identifies the priority tier this target belongs to: the
	// configured alias_targets.priority, not its position in Plan.Tiers, so
	// it stays the same when a provider in another tier is disabled or
	// added. Lower is tried first; a passthrough target is tier 0.
	Tier int
}

// TargetOptions are the per-target knobs stored in alias_targets.options.
// The stored object is free-form so later behaviours can add keys without a
// migration; only the keys below are read here, and an unknown key is kept
// and ignored. A nil field means "not set on this target": the gateway-wide
// default from settings applies.
type TargetOptions struct {
	// TimeoutMS is the target's time budget. For a streamed chat it bounds
	// the wait for the first chunk; for a unary chat or an audio request it
	// bounds the whole call — unless StreamUpstream serves the unary chat
	// from a stream, when it bounds the wait for the first output. 0 means
	// no budget. A positive budget replaces the provider's own
	// non-streaming ceiling (UPSTREAM_CHAT_TIMEOUT) for the call, so it can
	// be longer than that ceiling as well as shorter.
	TimeoutMS *int `json:"timeout_ms,omitempty"`
	// StreamUpstream serves a unary chat by streaming from the target and
	// assembling the chunks into one ordinary response, so a model that
	// hangs is told from a slow one long before the whole budget runs out:
	// TimeoutMS bounds the wait for the first output, and StallTimeoutMS
	// any later silence. The client sees no difference. Unset takes the
	// gateway-wide default.
	StreamUpstream *bool `json:"stream_upstream,omitempty"`
	// StallTimeoutMS is the longest gap between two pieces of output a
	// StreamUpstream call may have once its output started; a longer one
	// abandons the attempt as a timeout. Positive; unset takes the
	// gateway-wide default.
	StallTimeoutMS *int `json:"stall_timeout_ms,omitempty"`
	// FallbackOnAuth makes an upstream authorisation or billing failure a
	// reason to try the next target instead of failing the request.
	FallbackOnAuth *bool `json:"fallback_on_auth,omitempty"`
	// Breaker overrides the circuit breaker thresholds for this target's
	// tier. The breaker is per tier, so when the targets of one tier
	// disagree, each key is taken from the first target that sets it.
	Breaker *BreakerOptions `json:"breaker,omitempty"`
	// Thinking "off" asks the target's model not to think: the client's own
	// reasoning settings are dropped, the provider kind's lowest-thinking
	// setting is sent instead, and <think> blocks are cut from the reply.
	// Unset leaves the client's settings as they are.
	Thinking *string `json:"thinking,omitempty"`
	// RecognitionModels picks the recognition model by the request's
	// language, keyed by BCP-47 tag: an exact tag wins over a bare language
	// ("en-US" over "en"), and a language with no entry uses the target's
	// upstream model. Read by providers that choose a model per language.
	RecognitionModels map[string]string `json:"recognition_models,omitempty"`
	// Voices maps a canonical voice — the identifier pipelines use, a Google
	// voice name or a Piper one — to the voice and model this target speaks
	// it with. On a first tier it is also the voice catalogue the
	// capabilities route reports, so entries may describe the canonical
	// voice's language and gender.
	Voices map[string]VoiceChoice `json:"voices,omitempty"`
	// DefaultVoices is the voice for a canonical voice Voices does not map,
	// keyed by the BCP-47 language it speaks; an exact tag wins over a bare
	// language. A target with either map that can place a voice in neither
	// is skipped for it, so the next tier speaks instead of the request
	// failing on a name this provider has never heard.
	DefaultVoices map[string]VoiceChoice `json:"default_voices,omitempty"`
	// SendLanguage makes an OpenAI-compatible target receive the speech
	// request's language as a "language" field, for a model that speaks
	// many languages with one voice and must be told which (OpenAI's own
	// API has no such field). Unset sends the request as before.
	SendLanguage *bool `json:"send_language,omitempty"`
	// StreamSpeech passes this target's speech audio to the client as it
	// arrives instead of after the whole clip, when its provider can stream
	// (OpenAI-compatible kinds). The time budget then bounds the wait for the
	// first audio, and no other tier can take over once audio has been sent.
	// Unset answers with the whole clip, as before.
	StreamSpeech *bool `json:"stream_speech,omitempty"`
}

// SendsLanguage reports whether the target is sent the speech language.
func (o TargetOptions) SendsLanguage() bool { return o.SendLanguage != nil && *o.SendLanguage }

// StreamsSpeech reports whether the target streams its speech audio.
func (o TargetOptions) StreamsSpeech() bool { return o.StreamSpeech != nil && *o.StreamSpeech }

// thinkingOff is the one value TargetOptions.Thinking accepts.
const thinkingOff = "off"

// ThinkingOff reports whether the target asks its model not to think.
func (o TargetOptions) ThinkingOff() bool { return o.Thinking != nil && *o.Thinking == thinkingOff }

// BreakerOptions are circuit breaker knobs, as stored in a target's options
// and in the gateway-wide failover defaults. A nil field is unset.
type BreakerOptions struct {
	// Enabled switches the breaker on for the tier.
	Enabled *bool `json:"enabled,omitempty"`
	// Failures is the run of consecutive failures that opens the tier.
	Failures *int `json:"failures,omitempty"`
	// ErrorRate opens the tier when more than this fraction (0..1] of the
	// requests in a window of WindowMS failed, once MinRequests were seen.
	ErrorRate   *float64 `json:"error_rate,omitempty"`
	WindowMS    *int     `json:"window_ms,omitempty"`
	MinRequests *int     `json:"min_requests,omitempty"`
	// CooldownMS is the first trip's cooldown; each re-trip doubles it up to
	// MaxCooldownMS, and it resets after StableMS without a trip.
	CooldownMS    *int `json:"cooldown_ms,omitempty"`
	MaxCooldownMS *int `json:"max_cooldown_ms,omitempty"`
	StableMS      *int `json:"stable_ms,omitempty"`
}

// Validate rejects out-of-range values: every count and duration must be
// positive, and the error rate must lie in (0, 1].
func (b *BreakerOptions) Validate() error {
	if b == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		v    *int
	}{
		{"failures", b.Failures}, {"window_ms", b.WindowMS}, {"min_requests", b.MinRequests},
		{"cooldown_ms", b.CooldownMS}, {"max_cooldown_ms", b.MaxCooldownMS}, {"stable_ms", b.StableMS},
	} {
		if f.v != nil && *f.v <= 0 {
			return fmt.Errorf("breaker.%s must be positive", f.name)
		}
	}
	if b.ErrorRate != nil && (*b.ErrorRate <= 0 || *b.ErrorRate > 1) {
		return fmt.Errorf("breaker.error_rate must be in (0, 1]")
	}
	return nil
}

// VoiceChoice is how a target speaks one canonical voice. An empty Voice is
// the canonical voice itself; an empty Model is the target's upstream model.
// Language and Gender describe the canonical voice, for the capabilities
// route; they do not change what is sent.
type VoiceChoice struct {
	Voice    string `json:"voice,omitempty"`
	Model    string `json:"model,omitempty"`
	Language string `json:"language,omitempty"`
	Gender   string `json:"gender,omitempty"`
}

// voiceGenders are the genders a voice may be described with.
var voiceGenders = map[string]bool{"": true, "male": true, "female": true, "neutral": true}

// MaxTimeoutMS is the largest timeout_ms (and stall_timeout_ms) a target or
// the gateway-wide default may have: 24 hours, far past any real call and far short of
// overflowing a time.Duration.
const MaxTimeoutMS = 86_400_000

// ParseTargetOptions decodes a stored or submitted options object. Empty
// input and JSON null are the empty object. Anything that is not an object,
// or a known key of the wrong type or out of range, is an error.
func ParseTargetOptions(raw []byte) (TargetOptions, error) {
	var o TargetOptions
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return o, nil
	}
	if !strings.HasPrefix(trimmed, "{") {
		return o, fmt.Errorf("options must be a JSON object")
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return o, fmt.Errorf("invalid options: %w", err)
	}
	if o.TimeoutMS != nil && *o.TimeoutMS < 0 {
		return o, fmt.Errorf("invalid options: timeout_ms must not be negative")
	}
	if o.TimeoutMS != nil && *o.TimeoutMS > MaxTimeoutMS {
		return o, fmt.Errorf("invalid options: timeout_ms must be at most %d (24 hours)", MaxTimeoutMS)
	}
	if o.StallTimeoutMS != nil && *o.StallTimeoutMS <= 0 {
		return o, fmt.Errorf("invalid options: stall_timeout_ms must be positive")
	}
	if o.StallTimeoutMS != nil && *o.StallTimeoutMS > MaxTimeoutMS {
		return o, fmt.Errorf("invalid options: stall_timeout_ms must be at most %d (24 hours)", MaxTimeoutMS)
	}
	if err := o.Breaker.Validate(); err != nil {
		return o, fmt.Errorf("invalid options: %w", err)
	}
	if o.Thinking != nil && *o.Thinking != thinkingOff {
		return o, fmt.Errorf(`invalid options: thinking must be "off"`)
	}
	seen := map[string]bool{}
	for lang, model := range o.RecognitionModels {
		if strings.TrimSpace(lang) == "" || strings.TrimSpace(model) == "" {
			return o, fmt.Errorf("invalid options: recognition_models needs a language and a model in every entry")
		}
		// Keys match in any case, so two spellings of one language would
		// leave the choice between them to map order.
		tag := audio.CanonicalLanguage(lang)
		if seen[tag] {
			return o, fmt.Errorf("invalid options: recognition_models lists %s twice", tag)
		}
		seen[tag] = true
	}
	for id, v := range o.Voices {
		if strings.TrimSpace(id) == "" {
			return o, fmt.Errorf("invalid options: voices needs a canonical voice in every entry")
		}
		if !voiceGenders[v.Gender] {
			return o, fmt.Errorf("invalid options: voices: gender of %s must be male, female or neutral", id)
		}
	}
	seen = map[string]bool{}
	for lang, v := range o.DefaultVoices {
		if strings.TrimSpace(lang) == "" || strings.TrimSpace(v.Voice) == "" {
			return o, fmt.Errorf("invalid options: default_voices needs a language and a voice in every entry")
		}
		tag := audio.CanonicalLanguage(lang)
		if seen[tag] {
			return o, fmt.Errorf("invalid options: default_voices lists %s twice", tag)
		}
		seen[tag] = true
	}
	return o, nil
}

// DefaultAffinityTTL is how long a session stays pinned to a backup tier
// when the alias does not set its own TTL: longer than any phone call.
const DefaultAffinityTTL = 4 * time.Hour

// MaxAffinityTTLSeconds bounds an alias's own session pin TTL (one week).
const MaxAffinityTTLSeconds = 7 * 24 * 3600

// AffinityTTL is the pin TTL an alias's stored session_affinity_ttl_s means:
// 0 (unset) is DefaultAffinityTTL.
func AffinityTTL(seconds int) time.Duration {
	if seconds <= 0 {
		return DefaultAffinityTTL
	}
	return time.Duration(seconds) * time.Second
}

// ErrModelNotFound is what Resolve's error wraps when the requested model
// is not an alias.
var ErrModelNotFound = errors.New("model not found")

type modelNotFoundError struct{ model string }

func (e modelNotFoundError) Error() string { return fmt.Sprintf("model %q not found", e.model) }
func (e modelNotFoundError) Unwrap() error { return ErrModelNotFound }

// SpeakAs resolves how this target speaks voice, in language when the
// request names one and otherwise in the language the voice's name
// carries: its Voices entry, else its DefaultVoices entry for that
// language, else — on a target with neither map, or for a request naming
// no voice, which leaves the choice to the provider — the voice unchanged.
// ok is false when the target has a map but no place for a named voice.
func (o TargetOptions) SpeakAs(voice, language string) (VoiceChoice, bool) {
	if v, ok := o.Voices[voice]; ok {
		if v.Voice == "" {
			v.Voice = voice
		}
		return v, true
	}
	if language == "" {
		language = audio.VoiceLanguage(voice)
	}
	if v, ok := audio.ForLanguage(o.DefaultVoices, language); ok {
		return v, true
	}
	if voice == "" || len(o.Voices) == 0 && len(o.DefaultVoices) == 0 {
		return VoiceChoice{Voice: voice}, true
	}
	return VoiceChoice{}, false
}

// DefaultSynthesisCacheTTL is how long a cached clip lives when the alias
// does not set its own TTL: long enough to carry a greeting through a
// multi-day outage of the primary voice.
const DefaultSynthesisCacheTTL = 7 * 24 * time.Hour

// MaxContextWindow bounds the context window an operator can set on an
// alias, in tokens.
const MaxContextWindow = 100_000_000

// MaxSynthesisCacheTTLSeconds bounds an alias's own clip TTL (30 days).
const MaxSynthesisCacheTTLSeconds = 30 * 24 * 3600

// SynthesisCacheTTL is the clip TTL an alias's stored
// synthesis_cache_ttl_s means: 0 (unset) is DefaultSynthesisCacheTTL.
func SynthesisCacheTTL(seconds int) time.Duration {
	if seconds <= 0 {
		return DefaultSynthesisCacheTTL
	}
	return time.Duration(seconds) * time.Second
}

// Plan is the ordered set of priority tiers for a request, plus the within-
// tier balancing strategy.
type Plan struct {
	Alias                string
	Strategy             string     // round_robin | least_busy
	DLPModelScan         bool       // run the layer-2 BERT scan for this alias
	ExposeBackendHeaders bool       // set X-Backend-Provider/-Model on the response
	DLPAudioScan         bool       // run layer-1 DLP scanning on audio text for this alias
	Tiers                [][]Target // index 0 = highest priority (tried first)
	// SessionAffinity keeps a client session that a backup tier served on
	// that tier for its later requests; SessionAffinityTTL is how long the
	// pin lasts after the session's last request served there.
	SessionAffinity    bool
	SessionAffinityTTL time.Duration
	// SynthesisCache answers a repeated speech request from the clip the
	// serving tier rendered before; SynthesisCacheTTL is how long a clip is
	// kept.
	SynthesisCache    bool
	SynthesisCacheTTL time.Duration
	// LCRMode and LCRMinAvailability configure the `lcr` strategy; read only
	// when Strategy == "lcr" (see docs/superpowers/specs/2026-10-10-lcr-routing-design.md).
	LCRMode            string
	LCRMinAvailability float64
}

// Ordered flattens the tiers into the try-order for one request: tier by
// tier, each tier internally ordered by the strategy. rr rotates round-robin;
// free(provider) drives least-busy; rank supplies price/availability for the
// lcr strategy and is ignored (may be nil) otherwise.
func (p *Plan) Ordered(rr uint64, free func(provider string) int, rank func(Target) LCRRank) []Target {
	var out []Target
	for _, tier := range p.Tiers {
		if p.Strategy == "lcr" {
			out = append(out, orderTierLCR(tier, p.LCRMode, p.LCRMinAvailability, rr, rank)...)
			continue
		}
		out = append(out, orderTier(tier, p.Strategy, rr, free)...)
	}
	return out
}

func orderTier(tier []Target, strategy string, rr uint64, free func(string) int) []Target {
	n := len(tier)
	if n <= 1 {
		return tier
	}
	if strategy == "least_busy" {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(a, b int) bool {
			return free(tier[idx[a]].Provider) > free(tier[idx[b]].Provider)
		})
		out := make([]Target, n)
		for i, j := range idx {
			out[i] = tier[j]
		}
		return out
	}
	// round_robin: rotate the tier by rr.
	rot := int(rr % uint64(n))
	out := make([]Target, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, tier[(rot+i)%n])
	}
	return out
}

// orderTierLCR orders one tier under the `lcr` strategy. price mode sorts by
// price ascending; availability mode sorts by availability descending; both
// partitions into "at/above minAvail" then "below it" and price-sorts each
// group — a threshold gate, never a weighted blend (see the spec for why).
// Exact ties round-robin via rr, rotating only within the tied sub-group (by
// walking the stably-sorted result for runs of adjacent equal elements) so
// an untied neighbor can't skew a tied pair's own rotation.
func orderTierLCR(tier []Target, mode string, minAvail float64, rr uint64, rank func(Target) LCRRank) []Target {
	n := len(tier)
	if n <= 1 {
		return tier
	}
	ranks := make([]LCRRank, n)
	for i, t := range tier {
		ranks[i] = rank(t)
	}
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return lessLCR(ranks, idx[a], idx[b], mode, minAvail) })

	// Rotate each maximal run of adjacent, equally-ranked elements by rr,
	// independently of any other run — a strictly-better or strictly-worse
	// neighbor must never affect a tied pair's own rotation.
	for i := 0; i < n; {
		j := i + 1
		for j < n && tiedLCR(ranks, idx[i], idx[j], mode, minAvail) {
			j++
		}
		if j-i > 1 {
			rot := int(rr % uint64(j-i))
			group := append([]int{}, idx[i:j]...)
			for k := range group {
				idx[i+k] = group[(rot+k)%len(group)]
			}
		}
		i = j
	}

	out := make([]Target, n)
	for i, j := range idx {
		out[i] = tier[j]
	}
	return out
}

// lessLCR orders two tier indices under mode: price ascending, availability
// descending, or (for "both") the at/above-threshold group before the
// below-threshold group, price ascending within each.
func lessLCR(ranks []LCRRank, a, b int, mode string, minAvail float64) bool {
	switch mode {
	case "availability":
		return ranks[a].Availability > ranks[b].Availability
	case "both":
		ga, gb := ranks[a].Availability >= minAvail, ranks[b].Availability >= minAvail
		if ga != gb {
			return ga
		}
		return ranks[a].Price < ranks[b].Price
	default: // "price"
		return ranks[a].Price < ranks[b].Price
	}
}

// tiedLCR reports whether tier indices a and b sort equally under mode — the
// exact condition lessLCR's stable sort already placed adjacent equal
// elements next to each other for.
func tiedLCR(ranks []LCRRank, a, b int, mode string, minAvail float64) bool {
	switch mode {
	case "availability":
		return ranks[a].Availability == ranks[b].Availability
	case "both":
		return (ranks[a].Availability >= minAvail) == (ranks[b].Availability >= minAvail) && ranks[a].Price == ranks[b].Price
	default:
		return ranks[a].Price == ranks[b].Price
	}
}

// Router resolves models against the catalog and keeps round-robin counters.
type Router struct {
	st      *store.Store
	rr      sync.Map                  // alias -> *atomic.Uint64
	aliases *lookupcache.Cache[*Plan] // nil = every Resolve asks the database
}

// NewRouter returns a Router backed by the store.
func NewRouter(st *store.Store) *Router { return &Router{st: st} }

// NewCachedRouter returns a Router that caches alias plans (see lookupcache).
// A cached Plan is shared between requests and must not be modified.
func NewCachedRouter(st *store.Store, opts lookupcache.Options) *Router {
	return &Router{st: st, aliases: lookupcache.New[*Plan](opts)}
}

// PurgeCache forgets every cached alias plan.
func (r *Router) PurgeCache() { r.aliases.Purge() }

// NextRR returns the next round-robin tick for an alias. A passthrough
// "provider/model" name gets no counter: its plan is one target, so there is
// nothing to rotate, and the name is whatever the client sent — keeping a
// counter per name would grow the map without bound.
func (r *Router) NextRR(alias string) uint64 {
	if strings.Contains(alias, "/") {
		return 0
	}
	v, _ := r.rr.LoadOrStore(alias, new(atomic.Uint64))
	return v.(*atomic.Uint64).Add(1) - 1
}

// Resolve builds the plan for a requested model. "provider/upstream-model"
// routes directly (single tier) when allowPassthrough is set; otherwise the
// alias catalog is expanded into priority tiers.
func (r *Router) Resolve(ctx context.Context, model string, allowPassthrough bool) (*Plan, error) {
	if strings.Contains(model, "/") {
		if !allowPassthrough {
			return nil, fmt.Errorf("explicit provider routing is not permitted for this key")
		}
		provider, upstream, _ := strings.Cut(model, "/")
		t, err := r.passthroughTarget(ctx, provider, upstream)
		if err != nil {
			return nil, err
		}
		// The client already named the provider/model explicitly, so echoing
		// it back in headers reveals nothing new — same reasoning as the
		// DLPModelScan default above.
		return &Plan{Alias: model, Strategy: "round_robin", DLPModelScan: true, ExposeBackendHeaders: true, DLPAudioScan: true, Tiers: [][]Target{{t}}}, nil
	}
	return r.aliases.Get(ctx, model, func(ctx context.Context) (*Plan, error) {
		return r.resolveAlias(ctx, model)
	})
}

// resolveAlias expands an alias from the catalog into priority tiers.
func (r *Router) resolveAlias(ctx context.Context, model string) (*Plan, error) {
	var strategy, lcrMode string
	var lcrMinAvailability float64
	var dlpModelScan, exposeBackendHeaders, dlpAudioScan, sessionAffinity, synthesisCache bool
	var affinityTTLSeconds, synthesisCacheTTLSeconds int
	err := r.st.PG.QueryRow(ctx, `
		SELECT strategy, lcr_mode, lcr_min_availability, dlp_model_scan, expose_backend_headers, dlp_audio_scan, session_affinity, session_affinity_ttl_s, synthesis_cache, synthesis_cache_ttl_s
		FROM model_aliases WHERE alias = $1`, model).Scan(&strategy, &lcrMode, &lcrMinAvailability, &dlpModelScan, &exposeBackendHeaders, &dlpAudioScan, &sessionAffinity, &affinityTTLSeconds, &synthesisCache, &synthesisCacheTTLSeconds)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, lookupcache.Miss(modelNotFoundError{model})
		}
		return nil, err
	}

	rows, err := r.st.PG.Query(ctx, `
		SELECT t.priority, t.provider_name, t.upstream_model, p.kind, t.display_label, t.options
		FROM alias_targets t
		JOIN providers p ON p.name = t.provider_name AND p.enabled = true
		WHERE t.alias = $1
		ORDER BY t.priority`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tiers [][]Target
	lastPriority := -1
	for rows.Next() {
		var priority int
		var kind string
		var t Target
		var options []byte
		if err := rows.Scan(&priority, &t.Provider, &t.UpstreamModel, &kind, &t.DisplayLabel, &options); err != nil {
			return nil, err
		}
		// The admin API validates options on save, so a parse failure here
		// means a hand-edited row. Serving the target under the gateway
		// defaults beats failing every request for the alias.
		if t.Options, err = ParseTargetOptions(options); err != nil {
			slog.Warn("routing: ignoring invalid target options", "alias", model, "provider", t.Provider, "err", err)
			t.Options = TargetOptions{}
		}
		// UpstreamProtocol is derived from the provider's own kind, the same
		// way passthroughTarget below does it — never operator-chosen. Every
		// registered kind (openai/openrouter/xai/groq/ollama/vertex/...)
		// currently speaks OpenAI wire format regardless of what a human
		// might have picked per-target; "anthropic" only means anything once
		// a real Anthropic-speaking provider kind exists.
		t.UpstreamProtocol = "openai"
		if kind == "anthropic" {
			t.UpstreamProtocol = "anthropic"
		}
		t.Tier = priority
		if len(tiers) == 0 || priority != lastPriority {
			tiers = append(tiers, []Target{})
			lastPriority = priority
		}
		tiers[len(tiers)-1] = append(tiers[len(tiers)-1], t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(tiers) == 0 {
		return nil, lookupcache.Miss(fmt.Errorf("model %q has no available targets", model))
	}
	return &Plan{
		Alias: model, Strategy: strategy, DLPModelScan: dlpModelScan, ExposeBackendHeaders: exposeBackendHeaders, DLPAudioScan: dlpAudioScan,
		SessionAffinity: sessionAffinity, SessionAffinityTTL: AffinityTTL(affinityTTLSeconds),
		SynthesisCache: synthesisCache, SynthesisCacheTTL: SynthesisCacheTTL(synthesisCacheTTLSeconds), Tiers: tiers,
		LCRMode: lcrMode, LCRMinAvailability: lcrMinAvailability,
	}, nil
}

func (r *Router) passthroughTarget(ctx context.Context, provider, upstreamModel string) (Target, error) {
	if upstreamModel == "" {
		return Target{}, fmt.Errorf("explicit model %q missing upstream name", provider+"/")
	}
	var kind string
	var enabled bool
	err := r.st.PG.QueryRow(ctx,
		`SELECT kind, enabled FROM providers WHERE name = $1`, provider,
	).Scan(&kind, &enabled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Target{}, fmt.Errorf("provider %q not found", provider)
		}
		return Target{}, err
	}
	if !enabled {
		// A passthrough-capable key already knows the provider's name (it had
		// to supply it); "not found" would be misleading when it in fact
		// exists but an admin disabled it — the same pgx.ErrNoRows branch
		// above used to cover both cases identically.
		return Target{}, fmt.Errorf("provider %q is disabled", provider)
	}
	proto := "openai"
	if kind == "anthropic" {
		proto = "anthropic"
	}
	return Target{Provider: provider, UpstreamModel: upstreamModel, UpstreamProtocol: proto}, nil
}
