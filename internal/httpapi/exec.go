package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/ledger"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/limits"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/llm"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/openai"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/providers"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/routing"
)

// errAllBusy is returned when every target is at its concurrency cap.
var errAllBusy = errors.New("all upstreams are at capacity")

// Bounded wait when all targets are momentarily saturated.
const (
	busyRetries = 4
	busyBackoff = 40 * time.Millisecond
)

// classifyUpstreamErr maps an executor error to an HTTP status: all-busy is a
// 429 (back off and retry); a recognized context-length/model-not-found/
// multimodal-not-supported/reasoning-effort-unsupported/voice-not-supported
// error that still failed on every fallback tier is a 400 the client can act
// on; every tier quarantined by its breaker, or every target marked
// unavailable, is a 503; any other non-retryable 4xx the upstream itself
// reported passes through as that same status (see
// nonRetryableClientStatus); an attempt that ran out of time — its
// target's timeout_ms (tier_timeout) or the provider's own
// UPSTREAM_CHAT_TIMEOUT ceiling (upstream_timeout) — is a 504; anything
// else — a transport failure, a 5xx, an upstream 429 that exhausted every
// tier — is a 502 upstream error.
func classifyUpstreamErr(err error) (int, string) {
	if errors.Is(err, errAllBusy) {
		return http.StatusTooManyRequests, "rate_limit_error"
	}
	if errors.Is(err, errAllQuarantined) || errors.Is(err, errAllUnavailable) {
		return http.StatusServiceUnavailable, "upstream_error"
	}
	if isTimeout(err) {
		return http.StatusGatewayTimeout, "upstream_error"
	}
	if providers.IsTargetMismatch(err) {
		return http.StatusBadRequest, "invalid_request_error"
	}
	if status, ok := nonRetryableClientStatus(err); ok {
		return status, "invalid_request_error"
	}
	return http.StatusBadGateway, "upstream_error"
}

// nonRetryableClientStatus reports the real upstream status for a
// non-retryable 4xx *providers.Error nothing above already recognized — a
// well-formed client-shaped rejection (e.g. "assistant message must
// contain either content or tool_calls") that classifyErrorBody didn't
// match against any known vendor shape. Retrying it can never succeed, so
// coercing it into a 502 only teaches the client to retry a request that
// will always fail the same way.
//
// ErrCodeProviderAuth is excluded: a 401/403 there means the GATEWAY's own
// credentials to the real upstream are bad, not that the client's request
// was malformed — surfacing the real status would misleadingly tell the
// client its own request was unauthorized.
//
// A transport-level failure (no real upstream response at all) is
// unaffected: transportError always synthesizes Status: 502, which falls
// outside the 4xx range this checks.
func nonRetryableClientStatus(err error) (int, bool) {
	var pe *providers.Error
	if errors.As(err, &pe) && !pe.Retryable && pe.Status >= 400 && pe.Status < 500 && pe.Code != providers.ErrCodeProviderAuth {
		return pe.Status, true
	}
	return 0, false
}

// warnUnregisteredTarget logs the one case classifyUpstreamErr can never
// distinguish from an ordinary upstream failure: a provider row that's
// `enabled=true` in Postgres (so routing.Resolve's JOIN offers it as a
// valid target) but failed to build into the LIVE in-memory Registry — a
// malformed kind-specific config logs only at startup/reload time
// (registry_load.go), not when a real request actually hits the gap. If
// every tier hits this, the client just sees a generic 502 with nothing
// to tell an operator the alias is silently broken short of correlating
// an old reload log by hand.
func warnUnregisteredTarget(alias, provider string) {
	slog.Warn("executor: resolved target's provider is not in the live registry",
		"alias", alias, "provider", provider)
}

func (s *Server) freeFunc(reg *providers.Registry) func(string) int {
	return func(name string) int {
		if e, ok := reg.Get(name); ok {
			return e.Free()
		}
		return -1
	}
}

// defaultTokenReservation is the conservative headroom Check reserves
// against a key's token limit when the caller has no better estimate
// (e.g. the client didn't declare max_tokens) — completion length isn't
// knowable before the response, so this is a deliberate, documented
// heuristic ceiling, not a measured value.
const defaultTokenReservation = 4096

// reserveTokensFor picks the token reservation Check should make: the
// client's own declared max_tokens when set (an honest, client-supplied
// worst case), else the default ceiling.
func reserveTokensFor(maxTokens *int) int64 {
	if maxTokens != nil && *maxTokens > 0 {
		return int64(*maxTokens)
	}
	return defaultTokenReservation
}

// limitDenied checks the key owner's calendar budgets, then the key's usage
// limits, optimistically reserving
// reserveTokens of token headroom when the check passes (see
// Limiter.Check's doc) — pass 0 to skip reservation (e.g. for ingresses,
// like audio, with no token dimension). It returns a 429-ready message and
// true when the request must be rejected, plus the Decision so the caller
// can thread its reservation fields through to finalizeUsage/Add. Redis
// errors fail open. The budget check runs first and reserves nothing, so a
// request it refuses leaves no key reservation behind.
func (s *Server) limitDenied(ctx context.Context, ak authedKey, reserveTokens int64) (string, bool, limits.Decision) {
	if msg, denied := s.budgetDenied(ctx, ak.UserID); denied {
		return msg, true, limits.Decision{}
	}
	dec, err := s.limiter.Check(ctx, ak.KeyID, ak.Policy.ParseLimits(), reserveTokens)
	if err != nil {
		slog.Error("limiter check failed; failing open", "err", err)
		return "", false, limits.Decision{}
	}
	if dec.Allowed {
		return "", false, dec
	}
	return limitMessage(dec), true, limits.Decision{}
}

func limitMessage(d limits.Decision) string {
	if d.Unit == "cost_usd" {
		return fmt.Sprintf("usage limit exceeded: cost over %s ($%.4f used, $%.4f cap)",
			d.Window, float64(d.Used)/1e6, float64(d.Limit)/1e6)
	}
	return fmt.Sprintf("usage limit exceeded: %s over %s (%d used, %d cap)",
		d.Unit, d.Window, d.Used, d.Limit)
}

// settleTimeout bounds the limiter writes that settle a finished request.
const settleTimeout = 2 * time.Second

// settleContext is the context a finished request's limiter writes run
// under: the request's own values without its cancellation, so a client that
// hung up still has its reservation netted down or refunded (a canceled
// context fails a Redis call at once), bounded by settleTimeout.
func settleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
}

// releaseReservation refunds the token headroom limitDenied reserved in rsv
// if nothing settled it yet. Handlers defer it right after a passed limit
// check, so every exit that never reaches finalizeUsage — a DLP block, an
// unsupported stream — gives the headroom back; finalizeUsage clears rsv
// when it settles, so the reservation is settled exactly once.
func (s *Server) releaseReservation(ctx context.Context, keyID string, rsv *limits.Decision) {
	if rsv == nil || rsv.ReservedTokens == 0 {
		return
	}
	sctx, cancel := settleContext(ctx)
	defer cancel()
	if err := s.limiter.Add(sctx, keyID, 0, 0, 0, 0, rsv.ReservedTokens, rsv.ReservedBucket); err != nil {
		slog.Error("limiter add failed", "err", err)
	}
	rsv.ReservedTokens, rsv.ReservedBucket = 0, 0
}

// finalizeUsage computes cost, fills the ledger entry, records it, and (on a
// successful request with non-zero usage) increments the rolling counters.
// rsv is the request's reservation (nil when none was made): it is netted
// against the real usage, or refunded, and then cleared so a deferred
// releaseReservation does nothing. It returns the finalized entry, cost
// included.
//
// It takes the whole llm.Usage rather than a pair of counts because that type
// carries the invariant the money depends on: CompletionTokens is everything
// billed at the output rate, thinking included, and ReasoningTokens is the
// share of it that was thinking. Cost and the rolling caps therefore read the
// same two numbers they always did and are right for a reasoning model without
// knowing what one is; the reasoning count rides along for the ledger, the
// metrics and the log line, where an operator can see the split.
func (s *Server) finalizeUsage(ctx context.Context, entry ledger.Entry, keyID, upstreamModel string, u llm.Usage, rsv *limits.Decision) ledger.Entry {
	entry.TS = s.clock()
	entry.PromptTokens = u.PromptTokens
	entry.CompletionTokens = u.CompletionTokens
	entry.ReasoningTokens = u.ReasoningTokens
	costMicro := s.pricing.CostMicroUSD(entry.ProviderName, upstreamModel, u.PromptTokens, u.CompletionTokens)
	entry.CostUSD = float64(costMicro) / 1e6
	s.ledger.Record(ctx, entry)
	s.metrics.RecordUsage(entry.IngressProtocol, u, entry.CostUSD)

	logAttrs := []any{
		"alias", entry.Alias, "provider", entry.ProviderName, "upstream_model", upstreamModel,
		"ingress", entry.IngressProtocol, "status", entry.Status,
		"prompt_tokens", u.PromptTokens, "completion_tokens", u.CompletionTokens,
		"cost_usd", entry.CostUSD, "latency_ms", entry.LatencyMS,
	}
	// Logged only when there is one, so the shape of every existing log line
	// is untouched and a search for the attribute finds reasoning traffic.
	if u.ReasoningTokens > 0 {
		logAttrs = append(logAttrs, "reasoning_tokens", u.ReasoningTokens)
	}
	if entry.ErrorMsg != "" {
		slog.Error("request completed", append(logAttrs, "error", entry.ErrorMsg)...)
	} else {
		slog.Info("request completed", logAttrs...)
	}

	var reservedTokens, reservedBucket int64
	if rsv != nil {
		reservedTokens, reservedBucket = rsv.ReservedTokens, rsv.ReservedBucket
		rsv.ReservedTokens, rsv.ReservedBucket = 0, 0
	}
	sctx, cancel := settleContext(ctx)
	defer cancel()
	if entry.Status == http.StatusOK && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
		if err := s.limiter.Add(sctx, keyID, u.BilledTokens(), costMicro, 0, 0, reservedTokens, reservedBucket); err != nil {
			slog.Error("limiter add failed", "err", err)
		}
	} else if reservedTokens != 0 {
		// No billable usage (failed request, or a success with zero usage),
		// but Check still reserved headroom optimistically before the
		// outcome was known — refund it now rather than leak it forever.
		if err := s.limiter.Add(sctx, keyID, 0, 0, 0, 0, reservedTokens, reservedBucket); err != nil {
			slog.Error("limiter add failed", "err", err)
		}
	}
	// Budgets count what the ledger row records, whatever the status: a
	// stream that broke after it started still spent its tokens.
	s.addBudgetUsage(sctx, entry.UserID, entry.TS, u.BilledTokens(), costMicro)
	return entry
}

// finalizeAudioUsage records an audio request's usage the same way
// finalizeUsage does for chat: it fills cost onto the ledger entry, records
// it, updates the RecordUsage cost metric, and emits the same "request
// completed" structured log line, so audio requests are visible in
// Prometheus/Grafana and log-based tooling exactly like chat requests are.
// Unlike finalizeUsage, the limiter increment is not gated on
// entry.Status == 200: a transcription DLP-blocks AFTER the real upstream
// call already ran (see dlpScanText's call site in api_audio.go), so a
// blocked response can still carry real, billable usage that must count
// against both cost_usd and audio_seconds/tts_chars caps. Add already
// no-ops when every quantity is zero, so gating on "any non-zero quantity"
// (rather than status) correctly skips the Redis round trip for requests
// that never reached a provider.
//
// cache is the synthesis cache outcome of an answered speech request on an
// alias that has the cache, logged as "cache"; empty for every other
// request, whose log line keeps its shape.
func (s *Server) finalizeAudioUsage(ctx context.Context, entry ledger.Entry, keyID string, costMicro, audioSeconds, ttsChars int64, cache cacheOutcome) {
	entry.TS = s.clock()
	entry.CostUSD = float64(costMicro) / 1e6
	s.ledger.Record(ctx, entry)
	s.metrics.RecordUsage(entry.IngressProtocol, llm.Usage{}, entry.CostUSD)

	logAttrs := []any{
		"alias", entry.Alias, "provider", entry.ProviderName, "upstream_model", entry.UpstreamModel,
		"ingress", entry.IngressProtocol, "status", entry.Status,
		"audio_seconds", audioSeconds, "tts_chars", ttsChars,
		"cost_usd", entry.CostUSD, "latency_ms", entry.LatencyMS,
	}
	if cache != "" {
		logAttrs = append(logAttrs, "cache", string(cache))
	}
	if entry.ErrorMsg != "" {
		slog.Error("request completed", append(logAttrs, "error", entry.ErrorMsg)...)
	} else {
		slog.Info("request completed", logAttrs...)
	}

	if costMicro != 0 || audioSeconds != 0 || ttsChars != 0 {
		sctx, cancel := settleContext(ctx)
		defer cancel()
		if err := s.limiter.Add(sctx, keyID, 0, costMicro, audioSeconds, ttsChars, 0, 0); err != nil {
			slog.Error("limiter add failed", "err", err)
		}
		s.addBudgetUsage(sctx, entry.UserID, entry.TS, 0, costMicro)
	}
}

// runChat executes the plan for a unary chat request (see executePlan). On
// total exhaustion the LAST attempted target is returned (not an empty one)
// so the ledger/log can still attribute the failure to a real provider —
// this matters most for the fallback-worthy-error case, where every tier
// gave a real (non-busy) answer.
//
// A target with stream_upstream is called through streamChat instead of
// Chat, decided per target: tier 1 may stream while tier 2 does not.
func (s *Server) runChat(ctx context.Context, plan *routing.Plan, req llm.ChatRequest) (llm.ChatResponse, execResult, error) {
	var resp llm.ChatResponse
	res, _, err := s.executePlan(ctx, plan, nil, func(ctx context.Context, p providers.Provider, t routing.Target, gate attemptGate) error {
		var err error
		if pol := s.policyFor(t); streamsUpstream(pol, req) {
			resp, err = streamChat(ctx, p, t, upstreamRequest(req, t), pol.stall, gate)
		} else {
			resp, err = p.Chat(ctx, upstreamRequest(req, t))
		}
		if err == nil && len(resp.Choices) == 0 {
			// A 2xx with no choices is no answer — often an error envelope
			// sent with a success status. Fail it like any upstream error so
			// the next target is tried and the client never gets
			// "choices": null.
			return &providers.Error{
				Status:    http.StatusBadGateway,
				Retryable: true,
				Message:   fmt.Sprintf("upstream %s returned no choices", t.Provider),
			}
		}
		if err == nil && t.Options.ThinkingOff() {
			for i := range resp.Choices {
				resp.Choices[i].Message.Content = stripThinkBlocks(resp.Choices[i].Message.Content)
			}
		}
		return err
	})
	if err != nil {
		return llm.ChatResponse{}, res, err
	}
	return resp, res, nil
}

// streamSink encodes IR stream chunks into a client wire format. begin is
// called exactly once, on the first chunk, so headers are written lazily and
// fallback remains possible until the first byte is sent. It receives the
// target that actually started answering, once known.
type streamSink interface {
	begin(t routing.Target)
	chunk(llm.StreamChunk) error
}

// reasoningSink is a streamSink whose client format carries thinking text,
// so a thinking chunk is output the client sees.
type reasoningSink interface {
	showsReasoning() bool
}

// emptyChunk reports whether c carries nothing at all.
func emptyChunk(c llm.StreamChunk) bool {
	return c.Role == "" && c.Content == "" && c.Reasoning == "" && len(c.ToolCalls) == 0 &&
		c.FinishReason == "" && c.Usage == nil && !c.OtherChoice
}

func sinkShowsReasoning(s streamSink) bool {
	r, ok := s.(reasoningSink)
	return ok && r.showsReasoning()
}

// errFirstChunkLate aborts a stream whose first chunk arrived after its
// target's budget had already run out; runAttempt reports it as a timeout.
var errFirstChunkLate = errors.New("first chunk arrived after the time budget")

// runStream executes the plan for a streaming request (see executePlan).
// The target's time budget bounds the wait for the first chunk; once that
// chunk is emitted the response is committed and a later error cannot be
// recovered (returned with started=true). On total exhaustion the LAST
// attempted target is returned, same reasoning as runChat.
//
// Under a budget, only a chunk carrying output counts as the first: text, a
// tool call, or thinking text when the client's format carries it (the
// OpenAI egress does; the Anthropic one does not). The role-only and empty
// deltas a model sends before that are held back until output follows, so a
// tier silent past its budget falls through instead of holding the caller.
// Thinking a client would not see is held too: committing on it would send
// the client empty deltas and give up the fall-through. Without a budget the
// first chunk of any kind starts the response, as it always has. A target
// that asks its model not to think gets no thinking text through.
func (s *Server) runStream(ctx context.Context, plan *routing.Plan, req llm.ChatRequest, sink streamSink) (served execResult, usage llm.Usage, started bool, err error) {
	live := liveFrom(ctx)
	live.setStream()
	served, started, err = s.executePlan(ctx, plan, nil, func(ctx context.Context, p providers.Provider, t routing.Target, gate attemptGate) error {
		attemptStarted := false
		var attemptUsage llm.Usage
		var held []llm.StreamChunk
		waitForContent := s.policyFor(t).budget > 0
		var think *thinkFilter
		if t.Options.ThinkingOff() {
			think = &thinkFilter{}
		}
		showsReasoning := sinkShowsReasoning(sink)
		emit := func(c llm.StreamChunk) error {
			if !attemptStarted {
				if !gate.commit() {
					return errFirstChunkLate
				}
				sink.begin(t)
				attemptStarted = true
				for _, h := range held {
					if err := sink.chunk(h); err != nil {
						return err
					}
				}
				held = nil
			}
			return sink.chunk(c)
		}
		err := p.ChatStream(ctx, upstreamRequest(req, t), func(c llm.StreamChunk) error {
			if think != nil {
				c.Content = think.push(c.Content)
				if c.FinishReason != "" {
					c.Content += think.flush()
				}
			}
			live.observeChunk(c)
			if c.Usage != nil {
				attemptUsage = *c.Usage
			}
			if think != nil || !showsReasoning {
				c.Reasoning = ""
			}
			rest := c
			rest.OtherChoice = false // a mark no client sink renders
			if emptyChunk(rest) {
				// Nothing to send (a keepalive delta, or thinking this
				// client does not get): an empty chunk must not start the
				// response and give up the fall-through.
				return nil
			}
			if waitForContent && !attemptStarted && c.Content == "" && len(c.ToolCalls) == 0 && c.Reasoning == "" {
				held = append(held, c)
				return nil
			}
			return emit(c)
		})
		if u, ok := providers.PartialUsage(err); ok && attemptUsage == (llm.Usage{}) {
			// The stream broke after the upstream reported usage that was
			// held for the end: bill what it reported.
			attemptUsage = u
		}
		if err == nil && think != nil {
			if tail := think.flush(); tail != "" {
				err = emit(llm.StreamChunk{Content: tail})
			}
		}
		if err == nil && !attemptStarted && len(held) > 0 {
			// The stream ended without any content: what it did send is the
			// whole answer.
			last := held[len(held)-1]
			held = held[:len(held)-1]
			err = emit(last)
		}
		usage = attemptUsage
		return err
	})
	if err == nil {
		// A stream that ended cleanly without a single chunk still counts
		// as answered: the handler finishes it like any other.
		started = true
	} else if !started {
		usage = llm.Usage{}
	}
	return served, usage, started, err
}

// openaiSink streams OpenAI chat.completion.chunk SSE events and accumulates
// the response text for the capture pipeline.
type openaiSink struct {
	w             http.ResponseWriter
	flush         func()
	meta          openai.StreamMeta
	content       strings.Builder
	exposeBackend bool
	includeUsage  bool // client's own stream_options.include_usage preference
}

func (o *openaiSink) begin(t routing.Target) {
	writeSSEHeaders(o.w, t, o.exposeBackend)
}

func (o *openaiSink) showsReasoning() bool { return true }

func (o *openaiSink) chunk(c llm.StreamChunk) error {
	if c.Content != "" {
		o.content.WriteString(c.Content)
	}
	if c.Usage != nil && !o.includeUsage {
		// This gateway's own billing already captured usage straight from
		// the upstream call (runStream), independent of what reaches the
		// client here — so skipping this chunk only affects what the
		// client sees, matching OpenAI's own default of omitting it unless
		// stream_options.include_usage was set.
		return nil
	}
	b, err := openai.MarshalStreamChunk(o.meta, c)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(o.w, "data: %s\n\n", b); err != nil {
		return err
	}
	o.flush()
	return nil
}

// assembled returns the full accumulated response text.
func (o *openaiSink) assembled() string { return o.content.String() }

// failCommittedStream handles a stream that failed after its first chunk
// went out, when the status line is long sent. Unless the client itself went
// away, it ends the stream with a protocol error event (emit, given the
// classified status, OpenAI error type and client-facing message) and
// returns the classified status for the ledger, so the request is recorded
// as the failure it was rather than a 200. A client that hung up is not an
// upstream failure: 200, and nothing is written.
func failCommittedStream(r *http.Request, err error, plan *routing.Plan, emit func(code int, typ, msg string)) int {
	if r.Context().Err() != nil {
		return http.StatusOK
	}
	code, typ := classifyUpstreamErr(err)
	emit(code, typ, clientErrorMessage(err, plan.ExposeBackendHeaders))
	return code
}

// fail ends a committed stream that broke: an error event in the same
// envelope a non-streamed error uses, and no [DONE], so a client cannot take
// the truncated answer for a complete one.
func (o *openaiSink) fail(typ, msg string) {
	b, _ := json.Marshal(apiError{Error: apiErrorBody{Message: msg, Type: typ}})
	_, _ = fmt.Fprintf(o.w, "data: %s\n\n", b)
	o.flush()
}

// upstreamURLPattern and gcpProjectPattern match what clientErrorMessage
// strips from a vendor's own message: endpoint URLs, and the Google project
// a Vertex error names its resources under.
var (
	upstreamURLPattern = regexp.MustCompile(`https?://[^\s"']+`)
	gcpProjectPattern  = regexp.MustCompile(`projects/[^\s"'/]+`)
)

// maxClientErrorRunes caps the vendor message a client is shown.
const maxClientErrorRunes = 500

// clientErrorMessage is the text of an upstream failure a client is shown.
// The full error — provider name, base URL, raw upstream body — goes to the
// server log and the ledger; the client gets it too only on a plan that
// exposes its backend (Plan.ExposeBackendHeaders, always set for an explicit
// provider/model passthrough). Otherwise a provider failure is reduced to
// the vendor's own error message, sanitized, and anything else the gateway
// did not phrase itself to a generic line.
func clientErrorMessage(err error, exposeBackend bool) string {
	if exposeBackend {
		return err.Error()
	}
	var pe *providers.Error
	if !errors.As(err, &pe) {
		switch {
		case errors.Is(err, errAllBusy), errors.Is(err, errAllQuarantined), errors.Is(err, errAllUnavailable):
			return err.Error()
		}
		return "upstream request failed"
	}
	if isTimeout(pe) {
		return "upstream did not answer within its time budget"
	}
	msg := strings.TrimSpace(pe.VendorMessage)
	if msg == "" {
		if pe.Status >= 400 && pe.Status < 500 {
			return "upstream rejected the request"
		}
		return "upstream request failed"
	}
	msg = upstreamURLPattern.ReplaceAllString(msg, "[url]")
	msg = gcpProjectPattern.ReplaceAllString(msg, "projects/[redacted]")
	if r := []rune(msg); len(r) > maxClientErrorRunes {
		msg = string(r[:maxClientErrorRunes]) + "…"
	}
	return msg
}

// setBackendLabel names the target that served a response in its
// X-Backend-Model header: only on an alias that exposes backend headers, and
// only for a target the operator gave a display label.
func setBackendLabel(w http.ResponseWriter, t routing.Target, exposeBackend bool) {
	if exposeBackend && t.DisplayLabel != "" {
		w.Header().Set("X-Backend-Model", t.DisplayLabel)
	}
}

func writeSSEHeaders(w http.ResponseWriter, t routing.Target, exposeBackend bool) {
	setBackendLabel(w, t, exposeBackend)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
}

// upstreamRequest builds the provider-facing request for target t: its
// upstream model substituted in, and its thinking setting applied.
func upstreamRequest(req llm.ChatRequest, t routing.Target) llm.ChatRequest {
	out := req
	out.Model = t.UpstreamModel
	out.ThinkingOff = t.Options.ThinkingOff()
	return out
}
