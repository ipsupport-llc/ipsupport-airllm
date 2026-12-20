package providers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/llm"
)

// sseBody formats raw JSON payloads (plus a literal "[DONE]" when the test
// wants one) as an SSE response body, exactly as an upstream writes it.
func sseBody(payloads ...string) string {
	var b strings.Builder
	for _, p := range payloads {
		b.WriteString("data: " + p + "\n\n")
	}
	return b.String()
}

func decodeAll(t *testing.T, body string, opts streamDecodeOptions) []llm.StreamChunk {
	t.Helper()
	var got []llm.StreamChunk
	err := decodeSSEStream(strings.NewReader(body), opts, func(c llm.StreamChunk) error {
		got = append(got, c)
		return nil
	})
	if err != nil {
		t.Fatalf("decodeSSEStream: %v", err)
	}
	return got
}

func usage(prompt, completion, total int) *llm.Usage {
	return &llm.Usage{PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total}
}

// TestDecodeSSEStreamNonCoalescingOutput pins the exact chunk sequence the
// non-coalescing path produces for every upstream shape the gateway has met
// in the wild. It asserts whole chunks, not selected fields, so any drift in
// the extracted decoder — a reordered usage chunk, a stray empty chunk, a
// finish reason that stops being synthesized — fails here.
// TestSendChatCompletionsLogsRateLimitHeaders is observability-only (per
// operator direction: "log it for now, don't act on it") — a vendor's
// OpenAI-style rate-limit headers, when present, are logged at Debug level
// on every attempt, success included. Nothing in the codebase reads these
// values yet; this only proves they aren't silently dropped.
func TestSendChatCompletionsLogsRateLimitHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit-Requests", "3000")
		w.Header().Set("X-RateLimit-Remaining-Requests", "2998")
		w.Header().Set("X-RateLimit-Limit-Tokens", "4000000")
		w.Header().Set("X-RateLimit-Remaining-Tokens", "4000000")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[],"model":"m"}`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	resp, err := sendChatCompletions(context.Background(), srv.Client(), "muse", srv.URL, "", []byte(`{}`), false)
	if err != nil {
		t.Fatalf("sendChatCompletions: %v", err)
	}
	resp.Body.Close()

	logged := buf.String()
	for _, want := range []string{"provider=muse", "limit_requests=3000", "remaining_requests=2998", "limit_tokens=4000000", "remaining_tokens=4000000"} {
		if !strings.Contains(logged, want) {
			t.Errorf("expected log output to contain %q, got: %s", want, logged)
		}
	}
}

// TestSendChatCompletionsNoRateLimitHeadersLogsNothing proves the helper
// stays silent (no log line at all) when the upstream sends none of these
// headers — logRateLimitHeaders must not fabricate empty-string fields.
func TestSendChatCompletionsNoRateLimitHeadersLogsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[],"model":"m"}`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	resp, err := sendChatCompletions(context.Background(), srv.Client(), "muse", srv.URL, "", []byte(`{}`), false)
	if err != nil {
		t.Fatalf("sendChatCompletions: %v", err)
	}
	resp.Body.Close()

	if buf.Len() != 0 {
		t.Errorf("expected no log output with no rate-limit headers present, got: %s", buf.String())
	}
}

func TestDecodeSSEStreamNonCoalescingOutput(t *testing.T) {
	toolCall := []llm.ToolCallDelta{{
		Index:    0,
		ID:       "call_1",
		Type:     "function",
		Function: llm.FunctionCall{Name: "file", Arguments: `{"a":1}`},
	}}

	cases := []struct {
		name     string
		payloads []string
		want     []llm.StreamChunk
	}{
		{
			name: "groq tool call with usage-only chunk and no finish_reason anywhere",
			payloads: []string{
				`{"choices":[{"delta":{"role":"assistant"},"finish_reason":null}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"file","arguments":"{\"a\":1}"}}]},"finish_reason":null}]}`,
				`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
				"[DONE]",
			},
			want: []llm.StreamChunk{
				{Role: "assistant"},
				{ToolCalls: toolCall},
				{FinishReason: "tool_calls"},
				{Usage: usage(10, 5, 15)},
			},
		},
		{
			name: "plain text with no finish_reason gets a synthesized stop",
			payloads: []string{
				`{"choices":[{"delta":{"role":"assistant"},"finish_reason":null}]}`,
				`{"choices":[{"delta":{"content":"hi"},"finish_reason":null}]}`,
				`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`,
				"[DONE]",
			},
			want: []llm.StreamChunk{
				{Role: "assistant"},
				{Content: "hi"},
				{FinishReason: "stop"},
				{Usage: usage(3, 1, 4)},
			},
		},
		{
			name: "well-behaved upstream gets no extra synthesized chunk",
			payloads: []string{
				`{"choices":[{"delta":{"content":"hi"},"finish_reason":null}]}`,
				`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`,
				"[DONE]",
			},
			want: []llm.StreamChunk{
				{Content: "hi"},
				{FinishReason: "stop"},
				{Usage: usage(3, 1, 4)},
			},
		},
		{
			name: "groq bundles finish_reason and usage in one object; they split apart",
			payloads: []string{
				`{"choices":[{"delta":{"role":"assistant"},"finish_reason":null}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"file","arguments":"{\"a\":1}"}}]},"finish_reason":null}]}`,
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":291,"completion_tokens":246,"total_tokens":537}}`,
				"[DONE]",
			},
			want: []llm.StreamChunk{
				{Role: "assistant"},
				{ToolCalls: toolCall},
				{FinishReason: "tool_calls"},
				{Usage: usage(291, 246, 537)},
			},
		},
		{
			name: "upstream bundles the finish reason onto a content delta; they split apart",
			payloads: []string{
				`{"choices":[{"delta":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`,
				"[DONE]",
			},
			want: []llm.StreamChunk{
				{Role: "assistant", Content: "hi"},
				{FinishReason: "stop"},
				{Usage: usage(3, 1, 4)},
			},
		},
		{
			name: "a finish reason bundled onto a tool-call delta splits too",
			payloads: []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"file","arguments":"{\"a\":1}"}}]},"finish_reason":"tool_calls"}]}`,
				"[DONE]",
			},
			want: []llm.StreamChunk{
				{ToolCalls: toolCall},
				{FinishReason: "tool_calls"},
			},
		},
		{
			name: "no usage chunk at all still ends with a finish signal",
			payloads: []string{
				`{"choices":[{"delta":{"content":"hi"},"finish_reason":null}]}`,
				"[DONE]",
			},
			want: []llm.StreamChunk{
				{Content: "hi"},
				{FinishReason: "stop"},
			},
		},
		{
			name: "stream that just stops, with no [DONE], still gets a finish signal",
			payloads: []string{
				`{"choices":[{"delta":{"content":"hi"},"finish_reason":null}]}`,
			},
			want: []llm.StreamChunk{
				{Content: "hi"},
				{FinishReason: "stop"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeAll(t, sseBody(tc.payloads...), streamDecodeOptions{provider: "up"})
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("chunks drifted\n got: %+v\nwant: %+v", got, tc.want)
			}
		})
	}
}

// TestDecodeSSEStreamCoalescesCumulativeUsage is the Vertex AI shape: usage
// repeats on nearly every chunk and grows as the response is generated. The
// client must see one usage report, holding the last totals, after the finish.
func TestDecodeSSEStreamCoalescesCumulativeUsage(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"role":"assistant","content":"he"},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":1,"total_tokens":8}}`,
		`{"choices":[{"delta":{"content":"llo"},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
		`{"choices":[{"delta":{"content":"!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
		"[DONE]",
	)

	got := decodeAll(t, body, streamDecodeOptions{provider: "vertex", coalesceUsage: true})
	// Vertex's last chunk carries all three of content, finish_reason and
	// usage. All three come apart: this is the shape observed live against
	// the real service, so it is the shape the contract is pinned against.
	want := []llm.StreamChunk{
		{Role: "assistant", Content: "he"},
		{Content: "llo"},
		{Content: "!"},
		{FinishReason: "stop"},
		{Usage: usage(7, 3, 10)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("coalesced stream wrong\n got: %+v\nwant: %+v", got, want)
	}
}

// A coalescing upstream that never sends a finish_reason must still get one,
// and it must land before the single usage report.
func TestDecodeSSEStreamCoalescingSynthesizesFinishBeforeUsage(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"file","arguments":"{}"}}]},"finish_reason":null}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`,
		`{"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":9,"total_tokens":13}}`,
		"[DONE]",
	)

	got := decodeAll(t, body, streamDecodeOptions{provider: "vertex", coalesceUsage: true})
	want := []llm.StreamChunk{
		{ToolCalls: []llm.ToolCallDelta{{Index: 0, ID: "call_1", Type: "function", Function: llm.FunctionCall{Name: "file", Arguments: "{}"}}}},
		{FinishReason: "tool_calls"},
		{Usage: usage(4, 9, 13)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("coalesced stream wrong\n got: %+v\nwant: %+v", got, want)
	}
}

// Coalescing changes when usage is reported, not whether it is: a stream that
// carries none must not gain an empty usage chunk.
func TestDecodeSSEStreamCoalescingEmitsNoUsageWhenUpstreamSendsNone(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`,
		"[DONE]",
	)

	got := decodeAll(t, body, streamDecodeOptions{provider: "vertex", coalesceUsage: true})
	want := []llm.StreamChunk{{Content: "hi"}, {FinishReason: "stop"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got: %+v, want: %+v", got, want)
	}
}

func TestDecodeSSEStreamSkipsMalformedChunksAndNonDataLines(t *testing.T) {
	body := "event: message\n" +
		"data: {not json\n\n" +
		"data:\n\n" +
		": keepalive\n\n" +
		`data: {"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"

	got := decodeAll(t, body, streamDecodeOptions{provider: "up"})
	want := []llm.StreamChunk{{Content: "hi"}, {FinishReason: "stop"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got: %+v, want: %+v", got, want)
	}
}

func TestDecodeSSEStreamStopsOnYieldError(t *testing.T) {
	boom := errors.New("client gone")
	body := sseBody(
		`{"choices":[{"delta":{"content":"a"},"finish_reason":null}]}`,
		`{"choices":[{"delta":{"content":"b"},"finish_reason":null}]}`,
		"[DONE]",
	)

	var n int
	err := decodeSSEStream(strings.NewReader(body), streamDecodeOptions{provider: "up"}, func(llm.StreamChunk) error {
		n++
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if n != 1 {
		t.Errorf("yield called %d times, want 1 — decoding must stop at the first error", n)
	}
}

// TestDecodeSSEStreamKeepsReasoningTokens pins the payload whose parts do not
// sum to its total. The difference is thinking the vendor billed and reported
// nowhere else, so it must survive the decode — under both coalescing modes,
// because the fix belongs to the shared loop and not to one provider.
func TestDecodeSSEStreamKeepsReasoningTokens(t *testing.T) {
	// Vertex's live shape: cumulative usage on every chunk, the last of which
	// reports 10 + 30 against a total of 186.
	body := sseBody(
		`{"choices":[{"delta":{"role":"assistant","content":"o"}}],"usage":{"prompt_tokens":10,"completion_tokens":0,"total_tokens":98}}`,
		`{"choices":[{"delta":{"content":"k"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":30,"total_tokens":186}}`,
		"[DONE]",
	)
	want := &llm.Usage{PromptTokens: 10, CompletionTokens: 176, TotalTokens: 186, ReasoningTokens: 146}

	for _, coalesce := range []bool{true, false} {
		t.Run(fmt.Sprintf("coalesceUsage=%v", coalesce), func(t *testing.T) {
			got := decodeAll(t, body, streamDecodeOptions{provider: "vertex", coalesceUsage: coalesce})
			last := got[len(got)-1]
			if last.Usage == nil {
				t.Fatalf("the stream ended without a usage chunk: %+v", got)
			}
			if *last.Usage != *want {
				t.Errorf("final usage = %+v, want %+v — the 146 tokens between the parts and the total were dropped",
					*last.Usage, *want)
			}
		})
	}
}

// The reasoning count OpenAI-shaped upstreams spell out is read too, and is
// NOT added to a completion count that already contains it.
func TestDecodeSSEStreamReadsCompletionTokensDetails(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":176,"total_tokens":186,"completion_tokens_details":{"reasoning_tokens":146}}}`,
		"[DONE]",
	)

	got := decodeAll(t, body, streamDecodeOptions{provider: "openai"})
	want := []llm.StreamChunk{
		{Content: "ok"},
		{FinishReason: "stop"},
		{Usage: &llm.Usage{PromptTokens: 10, CompletionTokens: 176, TotalTokens: 186, ReasoningTokens: 146}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stream wrong\n got: %+v\nwant: %+v", got, want)
	}
}

// Thinking chunks that carry a running usage report (Vertex) keep their
// thinking, in both usage modes: it is output, and a caller that watches for
// progress must see it.
func TestDecodeSSEStreamKeepsReasoningBesideUsage(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"role":"assistant","reasoning_content":"hm"},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":1,"total_tokens":8}}`,
		`{"choices":[{"delta":{"reasoning_content":"m"},"finish_reason":null}],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
		`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
		"[DONE]",
	)
	for _, coalesce := range []bool{true, false} {
		var thinking string
		for _, c := range decodeAll(t, body, streamDecodeOptions{provider: "vertex", coalesceUsage: coalesce, requireEnd: true}) {
			thinking += c.Reasoning
		}
		if thinking != "hmm" {
			t.Errorf("assembled, coalesce=%v: thinking = %q, want hmm", coalesce, thinking)
		}
	}

	// A client stream keeps a thinking-only remainder of a usage chunk (the
	// OpenAI egress sends it on as reasoning_content), in order: a running
	// report before the finish reason is held, never answered with a finish
	// reason of its own mid-answer.
	role := llm.StreamChunk{Role: "assistant", Reasoning: "hm"}
	for coalesce, want := range map[bool][]llm.StreamChunk{
		true:  {role, {Reasoning: "m"}, {Content: "ok"}, {FinishReason: "stop"}, {Usage: usage(7, 3, 10)}},
		false: {role, {Reasoning: "m"}, {Content: "ok"}, {FinishReason: "stop"}, {Usage: usage(7, 3, 10)}},
	} {
		got := decodeAll(t, body, streamDecodeOptions{provider: "vertex", coalesceUsage: coalesce})
		if !reflect.DeepEqual(got, want) {
			t.Errorf("client stream, coalesce=%v:\n got: %+v\nwant: %+v", coalesce, got, want)
		}
	}
}

// A second choice's chunk whose only payload is usage keeps its mark for an
// assembled stream, which must refuse it; a client stream drops it as before.
func TestDecodeSSEStreamKeepsTheOtherChoiceMark(t *testing.T) {
	body := sseBody(
		`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":"stop"}]}`,
		`{"choices":[{"index":1,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
		"[DONE]",
	)
	for _, coalesce := range []bool{true, false} {
		marked := func(opts streamDecodeOptions) bool {
			for _, c := range decodeAll(t, body, opts) {
				if c.OtherChoice {
					return true
				}
			}
			return false
		}
		if !marked(streamDecodeOptions{provider: "up", coalesceUsage: coalesce, requireEnd: true}) {
			t.Errorf("assembled, coalesce=%v: the second choice's mark was dropped", coalesce)
		}
		if marked(streamDecodeOptions{provider: "up", coalesceUsage: coalesce}) {
			t.Errorf("client stream, coalesce=%v: gained a chunk it did not get before", coalesce)
		}
	}
}

// requireEnd fails a stream that just stops; [DONE] or the upstream's own
// finish reason is an end. Without it such a stream is completed as before.
func TestDecodeSSEStreamRequireEnd(t *testing.T) {
	decode := func(body string, requireEnd bool) ([]llm.StreamChunk, error) {
		var got []llm.StreamChunk
		err := decodeSSEStream(strings.NewReader(body), streamDecodeOptions{provider: "up", requireEnd: requireEnd}, func(c llm.StreamChunk) error {
			got = append(got, c)
			return nil
		})
		return got, err
	}
	cut := sseBody(`{"choices":[{"delta":{"content":"he"},"finish_reason":null}]}`)
	if _, err := decode(cut, true); !IsRetryable(err) {
		t.Errorf("cut stream: err = %v, want a retryable failure", err)
	}
	// Usage alone (with the finish reason synthesized for it) is no end.
	cutWithUsage := cut + sseBody(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	if _, err := decode(cutWithUsage, true); !IsRetryable(err) {
		t.Errorf("cut stream with usage: err = %v, want a retryable failure", err)
	}
	for name, body := range map[string]string{
		"finish without [DONE]": sseBody(`{"choices":[{"delta":{"content":"he"},"finish_reason":"stop"}]}`),
		"[DONE] without finish": cut + sseBody("[DONE]"),
	} {
		got, err := decode(body, true)
		if err != nil || got[len(got)-1].FinishReason != "stop" {
			t.Errorf("%s: %+v, %v; want a complete stream", name, got, err)
		}
	}
	if got, err := decode(cut, false); err != nil || got[len(got)-1].FinishReason != "stop" {
		t.Errorf("without requireEnd: %+v, %v; want the finish synthesized as before", got, err)
	}
	if !requiresStreamEnd(WithRequireStreamEnd(context.Background())) || requiresStreamEnd(context.Background()) {
		t.Error("WithRequireStreamEnd is not what requiresStreamEnd reads")
	}
}

// A client stream gets thinking that shares a chunk with the finish reason
// before it, split off, and no thinking after a finish reason.
func TestDecodeSSEStreamThinkingAroundTheFinish(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"content":"ok","reasoning_content":"a"},"finish_reason":null}]}`,
		`{"choices":[{"delta":{"reasoning_content":"b"},"finish_reason":"stop"}]}`,
		`{"choices":[{"delta":{"reasoning_content":"late"},"finish_reason":null}]}`,
		"[DONE]",
	)
	want := []llm.StreamChunk{{Content: "ok", Reasoning: "a"}, {Reasoning: "b"}, {FinishReason: "stop"}}
	got := decodeAll(t, body, streamDecodeOptions{provider: "up"})
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got: %+v\nwant: %+v", got, want)
	}
}

// An upstream that sends a running usage report on every delta and no
// finish reason gets one finish reason, at the end, after all of its text:
// the answer is not closed at the first report.
func TestDecodeSSEStreamRunningUsageDoesNotCloseTheAnswer(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"content":"a"},"finish_reason":null}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`,
		`{"choices":[{"delta":{"content":"b"},"finish_reason":null}],"usage":{"prompt_tokens":2,"completion_tokens":2,"total_tokens":4}}`,
		"[DONE]",
	)
	want := []llm.StreamChunk{{Content: "a"}, {Content: "b"}, {FinishReason: "stop"}, {Usage: usage(2, 2, 4)}}
	if got := decodeAll(t, body, streamDecodeOptions{provider: "up"}); !reflect.DeepEqual(got, want) {
		t.Errorf("got: %+v\nwant: %+v", got, want)
	}
}

// A usage report held for the end is not lost when the stream then fails:
// it rides on the error for the gateway's accounting, and no usage chunk is
// yielded for a broken stream.
func TestDecodeSSEStreamKeepsHeldUsageOnError(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"content":"a"},"finish_reason":null}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`,
		`{"error":{"code":500,"message":"boom","type":"server_error"}}`,
	)
	var got []llm.StreamChunk
	err := decodeSSEStream(strings.NewReader(body), streamDecodeOptions{provider: "up"}, func(c llm.StreamChunk) error {
		got = append(got, c)
		return nil
	})
	if err == nil {
		t.Fatal("want the upstream error")
	}
	if u, ok := PartialUsage(err); !ok || u != *usage(2, 1, 3) {
		t.Errorf("PartialUsage = %+v, %v; want the held report", u, ok)
	}
	if !IsRetryable(err) {
		t.Errorf("err = %v: wrapping lost its classification", err)
	}
	for _, c := range got {
		if c.Usage != nil {
			t.Errorf("a usage chunk was yielded for a broken stream: %+v", got)
		}
	}
}

// The caller's own error (a client that went away) keeps a held report too.
func TestDecodeSSEStreamKeepsHeldUsageOnYieldError(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"content":"a"},"finish_reason":null}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`,
		`{"choices":[{"delta":{"content":"b"},"finish_reason":null}]}`,
		"[DONE]",
	)
	gone := errors.New("client went away")
	n := 0
	err := decodeSSEStream(strings.NewReader(body), streamDecodeOptions{provider: "up"}, func(llm.StreamChunk) error {
		n++
		if n == 2 {
			return gone
		}
		return nil
	})
	if !errors.Is(err, gone) {
		t.Fatalf("err = %v, want the caller's error", err)
	}
	if u, ok := PartialUsage(err); !ok || u != *usage(2, 1, 3) {
		t.Errorf("PartialUsage = %+v, %v; want the held report", u, ok)
	}
}

// A report that arrives with the finish reason is kept on an error raised
// while the finish goes out, before the report itself does.
func TestDecodeSSEStreamKeepsUsageBundledWithFinishOnYieldError(t *testing.T) {
	body := sseBody(
		`{"choices":[{"delta":{"content":"a"},"finish_reason":null}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`,
		"[DONE]",
	)
	gone := errors.New("client went away")
	err := decodeSSEStream(strings.NewReader(body), streamDecodeOptions{provider: "up"}, func(c llm.StreamChunk) error {
		if c.FinishReason != "" {
			return gone
		}
		return nil
	})
	if u, ok := PartialUsage(err); !errors.Is(err, gone) || !ok || u != *usage(2, 1, 3) {
		t.Errorf("err %v, PartialUsage = %+v, %v; want the caller's error carrying the report", err, u, ok)
	}
}
