package httpapi

import (
	"context"
	"testing"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/llm"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/providers"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/routing"
)

// reasoningRecordingSink is a recordingSink whose client format carries
// thinking text, as the OpenAI egress does.
type reasoningRecordingSink struct{ recordingSink }

func (*reasoningRecordingSink) showsReasoning() bool { return true }

// thinkingSteps: a model that thinks for ~200ms before its first text.
func thinkingSteps() []sseStep {
	return []sseStep{roleStep(),
		reasoningStep(20*time.Millisecond, "t1"), reasoningStep(40*time.Millisecond, "t2"),
		reasoningStep(40*time.Millisecond, "t3"), reasoningStep(40*time.Millisecond, "t4"),
		reasoningStep(40*time.Millisecond, "t5"),
		contentStep(20*time.Millisecond, "Hello"), finishStep("stop"), usageStep()}
}

// A client whose format carries thinking sees it as it streams, and under a
// time budget the thinking is the first output: a model that thinks past its
// budget is served, not taken for a silent one.
func TestStreamReasoningReachesAReasoningClient(t *testing.T) {
	up := newScriptedUpstream(t, okUnary, thinkingSteps())
	s := newUnavailTestServer(t, newFakeClock(), providers.NewOpenAICompat("slow", "openai", up.URL, ""), providers.NewMock("mock-ok"))
	plan := budgetPlan(routing.Target{Provider: "slow", UpstreamModel: "m", Options: routing.TargetOptions{TimeoutMS: ms(100)}})

	var thinking, content string
	sink := &reasoningRecordingSink{recordingSink{onChunk: func(c llm.StreamChunk) {
		thinking += c.Reasoning
		content += c.Content
	}}}
	req := hiRequest()
	req.Stream = true
	res, _, started, err := s.runStream(context.Background(), plan, req, sink)
	s.bg.Wait()
	if err != nil || !started || res.Provider != "slow" {
		t.Fatalf("served by %q, started=%v, err %v; want the thinking tier", res.Provider, started, err)
	}
	if thinking != "t1t2t3t4t5" || content != "Hello" {
		t.Errorf("client got thinking %q content %q, want t1t2t3t4t5 / Hello", thinking, content)
	}
}

// A client whose format does not carry thinking (the Anthropic egress) gets
// none, and thinking alone does not start its response: past the budget the
// next tier serves, as before.
func TestStreamReasoningHeldForAClientWithoutIt(t *testing.T) {
	up := newScriptedUpstream(t, okUnary, thinkingSteps())
	s := newUnavailTestServer(t, newFakeClock(), providers.NewOpenAICompat("slow", "openai", up.URL, ""), providers.NewMock("mock-ok"))
	plan := budgetPlan(routing.Target{Provider: "slow", UpstreamModel: "m", Options: routing.TargetOptions{TimeoutMS: ms(100)}})

	var thinking string
	sink := &recordingSink{onChunk: func(c llm.StreamChunk) { thinking += c.Reasoning }}
	req := hiRequest()
	req.Stream = true
	res, _, _, err := s.runStream(context.Background(), plan, req, sink)
	s.bg.Wait()
	if err != nil || res.Provider != "mock-ok" {
		t.Fatalf("served by %q, err %v; want the next tier", res.Provider, err)
	}
	if thinking != "" {
		t.Errorf("client got thinking %q, want none", thinking)
	}
}

// A target that asks its model not to think passes no thinking text on.
func TestStreamReasoningDroppedWithThinkingOff(t *testing.T) {
	up := newScriptedUpstream(t, okUnary, thinkingSteps())
	s := newRunChatTestServer(t, providers.NewOpenAICompat("slow", "openai", up.URL, ""))

	var thinking, content string
	sink := &reasoningRecordingSink{recordingSink{onChunk: func(c llm.StreamChunk) {
		thinking += c.Reasoning
		content += c.Content
	}}}
	req := hiRequest()
	req.Stream = true
	if _, _, _, err := s.runStream(context.Background(), soloPlan(thinkingOff()), req, sink); err != nil {
		t.Fatalf("runStream: %v", err)
	}
	if thinking != "" || content != "Hello" {
		t.Errorf("client got thinking %q content %q, want none / Hello", thinking, content)
	}
}

// Without a budget the first chunk starts the response, but thinking a
// client does not get is no chunk for it: a tier that only thinks and then
// breaks still falls through instead of leaving that client an error.
func TestStreamReasoningUnseenThinkingDoesNotCommit(t *testing.T) {
	steps := []sseStep{reasoningStep(0, "t1"), reasoningStep(0, "t2"),
		{data: `{"choices":[{"index":1,"delta":{"reasoning_content":"other"},"finish_reason":null}]}`},
		{data: `{"error":{"code":500,"message":"output does not match the expected format","type":"server_error"}}`}}
	for name, opts := range map[string]routing.TargetOptions{"anthropic client": {}, "thinking off": thinkingOff()} {
		t.Run(name, func(t *testing.T) {
			up := newScriptedUpstream(t, okUnary, steps)
			s := newUnavailTestServer(t, newFakeClock(), providers.NewOpenAICompat("slow", "openai", up.URL, ""), providers.NewMock("mock-ok"))
			plan := budgetPlan(routing.Target{Provider: "slow", UpstreamModel: "m", Options: opts})

			var begun []string
			rec := recordingSink{onBegin: func(t routing.Target) { begun = append(begun, t.Provider) }}
			var sink streamSink = &rec
			if name == "thinking off" {
				sink = &reasoningRecordingSink{rec}
			}
			req := hiRequest()
			req.Stream = true
			res, _, _, err := s.runStream(context.Background(), plan, req, sink)
			s.bg.Wait()
			if err != nil || res.Provider != "mock-ok" || len(begun) != 1 || begun[0] != "mock-ok" {
				t.Fatalf("served by %q, began %v, err %v; want only the next tier", res.Provider, begun, err)
			}
		})
	}
}

// Empty keepalive deltas carry nothing either: before an upstream error they
// do not start the response, and the next tier serves.
func TestStreamReasoningKeepaliveDeltasDoNotCommit(t *testing.T) {
	keepalive := sseStep{data: `{"choices":[{"index":0,"delta":{},"finish_reason":null}]}`}
	steps := []sseStep{keepalive, keepalive,
		{data: `{"error":{"code":500,"message":"boom","type":"server_error"}}`}}
	up := newScriptedUpstream(t, okUnary, steps)
	s := newUnavailTestServer(t, newFakeClock(), providers.NewOpenAICompat("slow", "openai", up.URL, ""), providers.NewMock("mock-ok"))
	plan := budgetPlan(routing.Target{Provider: "slow", UpstreamModel: "m"})

	var begun []string
	sink := &reasoningRecordingSink{recordingSink{onBegin: func(t routing.Target) { begun = append(begun, t.Provider) }}}
	req := hiRequest()
	req.Stream = true
	res, _, _, err := s.runStream(context.Background(), plan, req, sink)
	s.bg.Wait()
	if err != nil || res.Provider != "mock-ok" || len(begun) != 1 || begun[0] != "mock-ok" {
		t.Fatalf("served by %q, began %v, err %v; want only the next tier", res.Provider, begun, err)
	}
}

// A committed stream that breaks after its upstream reported usage (held
// for the end) is billed what was reported, not zero.
func TestStreamBrokenAfterHeldUsageIsBilled(t *testing.T) {
	steps := []sseStep{
		{data: `{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`},
		{data: `{"error":{"code":500,"message":"boom","type":"server_error"}}`},
	}
	up := newScriptedUpstream(t, okUnary, steps)
	s := newRunChatTestServer(t, providers.NewOpenAICompat("slow", "openai", up.URL, ""))
	req := hiRequest()
	req.Stream = true
	_, usage, started, err := s.runStream(context.Background(), soloPlan(routing.TargetOptions{}), req, &reasoningRecordingSink{})
	if err == nil || !started {
		t.Fatalf("started=%v err=%v; want a committed stream that failed", started, err)
	}
	if usage.TotalTokens != 3 || usage.CompletionTokens != 1 {
		t.Errorf("usage = %+v, want the reported 2+1", usage)
	}
}
