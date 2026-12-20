package providers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/llm"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/openai"
)

// debugUpstreamSSE logs every upstream request body and raw SSE line when
// DEBUG_UPSTREAM_SSE=1. Diagnostic only — never enable where prompts must
// stay out of logs.
var debugUpstreamSSE = os.Getenv("DEBUG_UPSTREAM_SSE") == "1"

// logRateLimitHeaders records a vendor's OpenAI-style rate-limit headers
// when present, on every attempt (success or failure) — observability only,
// nothing in this codebase acts on these values yet. Header.Get is already
// case-insensitive (CanonicalHeaderKey), so the exact casing here doesn't
// matter.
func logRateLimitHeaders(name string, header http.Header) {
	limReq := header.Get("X-RateLimit-Limit-Requests")
	remReq := header.Get("X-RateLimit-Remaining-Requests")
	limTok := header.Get("X-RateLimit-Limit-Tokens")
	remTok := header.Get("X-RateLimit-Remaining-Tokens")
	if limReq == "" && remReq == "" && limTok == "" && remTok == "" {
		return
	}
	slog.Debug("upstream rate limit headers", "provider", name,
		"limit_requests", limReq, "remaining_requests", remReq,
		"limit_tokens", limTok, "remaining_tokens", remTok)
}

// sendChatCompletions posts an encoded body to an OpenAI-shaped
// /chat/completions endpoint and hands back a 2xx response for the caller to
// decode; the caller closes its body.
//
// It is the shared request half of what decodeSSEStream is the shared
// response half of. Several things a caller must not get wrong live here: a
// transport failure is retryable (the next attempt may well connect) UNLESS
// it's the caller's own context being canceled — in this codebase that is
// almost always the original client disconnecting, not something another
// tier could fix, so retrying would just make another real upstream call
// nobody is waiting for; and a non-2xx goes through httpError so the
// vendor's error envelope is classified in one place rather than per
// provider.
//
// bearer is omitted when empty, which is how a local upstream with no
// authentication is addressed.
func sendChatCompletions(ctx context.Context, hc *http.Client, name, baseURL, bearer string, body []byte, stream bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Set first, so none of them can override what follows: an operator
	// who forwards "Content-Type" or "Authorization" by mistake still
	// gets the gateway's own values on the wire.
	setForwardedHeaders(ctx, req)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}

	resp, err := hc.Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	logRateLimitHeaders(name, resp.Header)
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		return nil, httpError(name, resp.StatusCode, b, resp.Header)
	}
	return resp, nil
}

// streamDecodeOptions tunes decodeSSEStream for one upstream's quirks.
type streamDecodeOptions struct {
	// provider names the upstream in log lines. Diagnostics only.
	provider string

	// coalesceUsage holds usage back and reports it once, after the finish
	// signal, instead of forwarding every usage-bearing chunk as it arrives.
	//
	// Vendors differ here. OpenAI, xAI and Groq report usage once, at the end,
	// so forwarding each report is the same as forwarding one — leave this off
	// for them. Vertex AI reports *cumulative* usage on many chunks, and the
	// Anthropic-shaped egress emits an end-of-message event for every usage
	// chunk it sees, so forwarding each one would end that stream early and
	// then repeatedly.
	coalesceUsage bool

	// requireEnd fails a stream that ends without [DONE] and without a
	// finish reason of the upstream's own, instead of synthesizing one: such
	// an end is indistinguishable from a connection cut short. Set from the
	// call's context (WithRequireStreamEnd) by a caller that assembles the
	// stream before anything reaches the client and can still fall through.
	// Such a stream also keeps the chunks no client would see but the
	// assembler needs (see hasDelta).
	requireEnd bool
}

type requireStreamEndKey struct{}

// WithRequireStreamEnd marks ctx so a streaming chat call on it fails, as a
// retryable upstream error, when its stream ends with neither [DONE] nor a
// finish reason from the upstream. A client stream never sets it, so what
// reaches a client is unchanged.
func WithRequireStreamEnd(ctx context.Context) context.Context {
	return context.WithValue(ctx, requireStreamEndKey{}, true)
}

func requiresStreamEnd(ctx context.Context) bool {
	v, _ := ctx.Value(requireStreamEndKey{}).(bool)
	return v
}

// decodeSSEStream reads an OpenAI-shaped SSE chat-completions body and yields
// the IR chunks it carries, in order. It is the shared streaming loop: any
// provider speaking the OpenAI wire format calls it with its own options
// rather than reimplementing the decode.
//
// Whatever the upstream does, the sequence it emits obeys the llm.StreamChunk
// contract: deltas, then exactly one finish-reason chunk — synthesized if the
// upstream never sent one — and then usage. Neither the finish reason nor usage
// ever rides along with a delta, however the upstream bundled them, because the
// egresses read a chunk by the first field they find on it. How many usage
// chunks come out is the upstream's business and coalesceUsage's: one per report
// when it is off, one in total when it is on, none either way if the upstream
// reported no usage.
//
// An error envelope in the stream (see streamErrorEnvelope) ends it with that
// error: nothing more is yielded, no finish reason is synthesized, and any
// coalesced usage is dropped, exactly as for a stream that broke mid-flight.
//
// With requireEnd, a stream that ends cleanly but with neither [DONE] nor a
// finish reason of the upstream's own fails with a retryable error instead
// (see streamDecodeOptions.requireEnd), after everything it carried was
// yielded and before anything is synthesized.
//
// If yield returns an error the stream stops and that error is returned.
func decodeSSEStream(body io.Reader, opts streamDecodeOptions, yield func(llm.StreamChunk) error) error {
	if !opts.requireEnd {
		yield = noThinkingAfterFinish(yield)
	}
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var sawFinish, sawToolCalls bool
	// ended is whether the upstream itself said the answer is complete:
	// [DONE], or a finish reason it sent (not one synthesized here).
	ended := false
	var coalescedUsage *llm.Usage
	// A held report rides on any error the stream ends with, the caller's
	// own (a client that went away) included.
	send := yield
	yield = func(c llm.StreamChunk) error {
		if err := send(c); err != nil {
			return withHeldUsage(err, coalescedUsage)
		}
		return nil
	}
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(line[len("data:"):])
		if data == "" {
			continue
		}
		if debugUpstreamSSE {
			slog.Info("upstream sse", "provider", opts.provider, "data", data)
		}
		if data == "[DONE]" {
			ended = true
			break
		}
		if err := streamErrorEnvelope(opts.provider, []byte(data)); err != nil {
			return withHeldUsage(err, coalescedUsage)
		}
		chunk, err := openai.ParseStreamChunk([]byte(data))
		if err != nil {
			// skip a malformed chunk rather than abort the stream, but
			// leave a trace: silent drops have hidden real defects.
			slog.Warn("dropping malformed upstream chunk", "provider", opts.provider, "err", err)
			continue
		}
		if chunk.FinishReason != "" {
			sawFinish, ended = true, true
		}
		if len(chunk.ToolCalls) > 0 {
			sawToolCalls = true
		}
		if chunk.Usage == nil {
			if err := yieldSplittingFinish(chunk, opts, yield); err != nil {
				return err
			}
			continue
		}
		// Usage is present. Either way it is split off the chunk it rode in on,
		// for the same reason the finish reason is: the IR documents both as
		// chunks of their own, and an egress reads a chunk by the first field it
		// finds on it — so a signal bundled onto a delta is a signal dropped.
		usage := chunk.Usage
		chunk.Usage = nil
		switch {
		case opts.coalesceUsage || !sawFinish:
			// The reports are cumulative, so the last one wins, and it goes
			// out after the loop once the finish signal is clear. Nothing is
			// emitted for it here. A report before any finish reason is held
			// the same way even without coalescing: Groq never populates
			// finish_reason at all, and an upstream may send a running report
			// on every delta, so a finish synthesized at the first report
			// would close the answer while the rest of it is still coming.
			// The missing finish reason is synthesized after the loop, before
			// the held report.
			coalescedUsage = usage
			usage = nil
		default:
			// After a finish reason a report goes out as it arrives, and it
			// supersedes one held before the finish. Until it is out it
			// counts as held, so an error on the way still carries it.
			coalescedUsage = usage
		}
		if hasPayload(chunk, opts) {
			if err := yieldSplittingFinish(chunk, opts, yield); err != nil {
				return err
			}
		}
		if usage != nil {
			if err := yield(llm.StreamChunk{Usage: usage}); err != nil {
				return err
			}
			coalescedUsage = nil
		}
	}
	if err := sc.Err(); err != nil {
		// The stream broke mid-flight. Any coalesced usage is dropped along
		// with the finish signal rather than flushed: the only way out of here
		// is yield, and a usage chunk reaching the Anthropic egress ends the
		// message — so flushing would dress a truncated response up as a
		// complete one to buy partial token counts. Not a coalescing-only
		// loss, either: an upstream that reports usage once, at the end, has
		// not sent it yet at this point. A report already held is kept on
		// the error, for the gateway's own accounting only.
		return withHeldUsage(err, coalescedUsage)
	}
	if opts.requireEnd && !ended {
		return withHeldUsage(&Error{Status: http.StatusBadGateway, Retryable: true,
			Message: "upstream " + opts.provider + " stream ended without [DONE] or a finish reason"}, coalescedUsage)
	}
	if !sawFinish {
		if err := yield(llm.StreamChunk{FinishReason: synthesizedFinishReason(sawToolCalls)}); err != nil {
			return err
		}
	}
	if coalescedUsage != nil {
		if err := yield(llm.StreamChunk{Usage: coalescedUsage}); err != nil {
			return err
		}
	}
	return nil
}

// yieldSplittingFinish emits one non-usage chunk, moving the finish reason onto
// a chunk of its own when the chunk it arrived on also carries a delta. It is
// the same split usage gets in the loop above, for the reason stated there.
//
// Vendors differ about where the finish reason goes. OpenAI and xAI send it
// alone, on a chunk with an empty delta, so nothing here fires for them. Vertex
// AI bundles it onto the last content chunk (observed live), and Groq needs it
// synthesized onto a chunk that may already carry a delta.
func yieldSplittingFinish(c llm.StreamChunk, opts streamDecodeOptions, yield func(llm.StreamChunk) error) error {
	if c.FinishReason == "" || !hasDelta(c, opts) {
		return yield(c)
	}
	finish := c.FinishReason
	c.FinishReason = ""
	if err := yield(c); err != nil {
		return err
	}
	return yield(llm.StreamChunk{FinishReason: finish})
}

// hasDelta reports whether a chunk carries incremental output of its own —
// something a client renders, thinking included — as opposed to being a bare
// signal chunk. For a stream being assembled (requireEnd) the mark of a
// second choice counts too: no client sees it, but the assembler needs it to
// refuse the answer.
func hasDelta(c llm.StreamChunk, opts streamDecodeOptions) bool {
	if opts.requireEnd && c.OtherChoice {
		return true
	}
	return c.Role != "" || c.Content != "" || c.Reasoning != "" || len(c.ToolCalls) > 0
}

// noThinkingAfterFinish wraps a client stream's yield so that no thinking
// text follows a finish reason that already went out: a client may close the
// answer on its finish reason, and an upstream may still send thinking after
// its own. A chunk left with nothing is dropped.
func noThinkingAfterFinish(yield func(llm.StreamChunk) error) func(llm.StreamChunk) error {
	finished := false
	return func(c llm.StreamChunk) error {
		if finished && c.Reasoning != "" {
			c.Reasoning = ""
			if c.Role == "" && c.Content == "" && len(c.ToolCalls) == 0 && c.FinishReason == "" && c.Usage == nil && !c.OtherChoice {
				return nil
			}
		}
		if c.FinishReason != "" {
			finished = true
		}
		return yield(c)
	}
}

// hasPayload reports whether a chunk still carries something a client needs
// once usage has been split off it — an all-zero remainder is dropped rather
// than yielded as an empty chunk.
func hasPayload(c llm.StreamChunk, opts streamDecodeOptions) bool {
	return hasDelta(c, opts) || c.FinishReason != ""
}

// synthesizedFinishReason picks the finish reason to fabricate for an
// upstream that never sent one.
func synthesizedFinishReason(sawToolCalls bool) string {
	if sawToolCalls {
		return "tool_calls"
	}
	return "stop"
}

// usageError carries the last usage report an upstream sent before its
// stream failed. It is for the gateway's own accounting: no client is sent
// a report for a stream that broke.
type usageError struct {
	error
	usage llm.Usage
}

func (e *usageError) Unwrap() error { return e.error }

// withHeldUsage attaches a held usage report, if any, to a stream error.
func withHeldUsage(err error, u *llm.Usage) error {
	if u == nil {
		return err
	}
	return &usageError{error: err, usage: *u}
}

// PartialUsage returns the usage report an upstream sent before err ended
// its stream, if it sent one that was not passed on.
func PartialUsage(err error) (llm.Usage, bool) {
	var ue *usageError
	if errors.As(err, &ue) {
		return ue.usage, true
	}
	return llm.Usage{}, false
}
