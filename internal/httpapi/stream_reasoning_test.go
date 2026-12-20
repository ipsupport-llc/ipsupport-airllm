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
