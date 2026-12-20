// Package llm holds the provider-neutral intermediate representation for
// chat requests and responses. Ingress codecs decode client formats into
// these types; providers operate on them; egress codecs encode them back.
// The IR is OpenAI-shaped because most clients are; Anthropic maps onto it.
package llm

import (
	"encoding/json"
	"log/slog"
	"strings"
)

// Message is one chat message.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	Images     []Image    `json:"-"` // never serialized generically — see Persistence in the design spec
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// Image is one image attachment on a message, carried in OpenAI's
// image_url wire shape (a data: URI or a real http(s) URL) regardless of
// which ingress protocol produced it — the only upstream client this
// gateway has (OpenAICompat) speaks that shape natively.
type Image struct {
	URL    string
	Detail string // optional OpenAI "detail": "auto"|"low"|"high"; empty = unset
}

// messageAlias has Message's exact field layout without a custom
// UnmarshalJSON, so the plain-string-content case (the overwhelming
// majority of traffic) decodes via ordinary struct reflection with zero
// added cost.
type messageAlias Message

// contentPart is one element of an OpenAI multi-part content array.
type contentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL    string `json:"url"`
		Detail string `json:"detail,omitempty"`
	} `json:"image_url,omitempty"`
}

// UnmarshalJSON tries the plain-string content shape first (the common
// case, via messageAlias — a JSON array value for "content" fails this
// attempt with a type error, which is the intended discriminator); on
// failure, decodes Content as a multi-part array instead, joining text
// parts into Content and collecting image_url parts into Images.
func (m *Message) UnmarshalJSON(b []byte) error {
	var direct messageAlias
	if err := json.Unmarshal(b, &direct); err == nil {
		*m = Message(direct)
		return nil
	}

	var w struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		Name       string          `json:"name"`
		ToolCalls  []ToolCall      `json:"tool_calls"`
		ToolCallID string          `json:"tool_call_id"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	// Reset the receiver instead of only assigning fields piecemeal: Images
	// below is populated via append, and encoding/json can reuse existing
	// slice elements when decoding into an already-populated []Message, so
	// a stale receiver could otherwise leak a prior element's images into
	// this one.
	*m = Message{Role: w.Role, Name: w.Name, ToolCalls: w.ToolCalls, ToolCallID: w.ToolCallID}

	var parts []contentPart
	if err := json.Unmarshal(w.Content, &parts); err != nil {
		return err
	}
	var texts []string
	for _, p := range parts {
		switch p.Type {
		case "text":
			texts = append(texts, p.Text)
		case "image_url":
			if p.ImageURL != nil {
				m.Images = append(m.Images, Image{URL: p.ImageURL.URL, Detail: p.ImageURL.Detail})
			} else {
				slog.Warn("openai image_url content part missing image_url object; dropping")
			}
		default:
			slog.Warn("openai content part has unrecognized type; dropping", "type", p.Type)
		}
	}
	m.Content = strings.Join(texts, "")
	return nil
}

// ToolCall is a model-requested function call.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"` // always "function" today
	Function FunctionCall `json:"function"`
	// ExtraContent is a vendor's per-call metadata, carried opaquely. Vertex
	// puts Gemini's thought signature here, and Gemini 3 refuses the next
	// request unless it comes back unchanged.
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// ToolCallDelta is one streamed increment of a tool call. Index identifies
// the call within the message (OpenAI accumulation semantics): fragments
// sharing an Index belong to one call and their Arguments concatenate.
type ToolCallDelta struct {
	Index    int          `json:"index"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
	// ExtraContent is ToolCall.ExtraContent as it arrives in a stream: on the
	// delta that opens the call.
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// FunctionCall carries the called function name and JSON-string arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// UnmarshalJSON accepts arguments as the spec's JSON-encoded string, but
// also tolerates upstreams that send a raw object or array (kept as its
// JSON text) or null/absent (empty string).
func (f *FunctionCall) UnmarshalJSON(b []byte) error {
	var w struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	f.Name = w.Name
	args := string(w.Arguments)
	if len(w.Arguments) == 0 || args == "null" {
		f.Arguments = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(w.Arguments, &s); err == nil {
		f.Arguments = s
		return nil
	}
	f.Arguments = args
	return nil
}

// Tool is a function the model may call.
type Tool struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

// FunctionDef describes a callable function.
type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ChatRequest is a provider-neutral chat completion request.
type ChatRequest struct {
	Model             string
	Messages          []Message
	Tools             []Tool
	ToolChoice        json.RawMessage
	ParallelToolCalls *bool
	Temperature       *float64
	MaxTokens         *int
	Stream            bool

	// IncludeStreamUsage mirrors OpenAI's stream_options.include_usage: the
	// client's own preference for whether the OpenAI-shaped streaming
	// response gets a terminal usage-only chunk. Only read by the OpenAI
	// egress sink — this gateway's own billing never depends on it, that
	// always reads usage from the upstream call directly. Defaults to
	// false (no usage chunk) when the client omits stream_options
	// entirely, matching OpenAI's own documented default.
	IncludeStreamUsage bool

	// Extra carries unmapped OpenAI request fields verbatim (OpenAI ingress →
	// OpenAI-compatible upstream). Nil when the request had none.
	Extra map[string]json.RawMessage

	// ThinkingOff asks the upstream model not to think. The provider adapter
	// replaces the client's own reasoning fields in Extra with its kind's
	// lowest-thinking setting. Set by the gateway from the serving target's
	// options, never by a client.
	ThinkingOff bool
}

// Choice is one completion alternative.
type Choice struct {
	Index        int
	Message      Message
	FinishReason string
}

// ChatResponse is a provider-neutral chat completion response.
type ChatResponse struct {
	ID      string
	Model   string
	Created int64
	Choices []Choice
	Usage   Usage
}

// StreamChunk is one incremental piece of a streamed completion. A provider
// emits a sequence: an optional role chunk, content and/or tool-call deltas,
// a finish-reason chunk, and finally a usage chunk (Usage set, all else
// zero). Egress codecs translate these into the client's stream format.
type StreamChunk struct {
	Role    string // set on the first chunk only
	Content string // incremental text
	// Reasoning is incremental thinking text (reasoning_content). The OpenAI
	// stream egress passes it to the client as reasoning_content; the
	// Anthropic egress and non-streamed responses do not carry it. It is
	// output either way: it tells a model that is thinking from one that
	// hangs.
	Reasoning    string
	ToolCalls    []ToolCallDelta // incremental tool calls; Index per OpenAI accumulation semantics
	FinishReason string          // "stop" | "tool_calls" on the final delta chunk
	Usage        *Usage          // set on the terminal usage chunk only
	// OtherChoice marks a chunk whose upstream message carried a choice
	// other than the first (a several-choice answer). The IR holds one
	// choice; a caller assembling a response from the stream refuses it
	// rather than merge two choices into one.
	OtherChoice bool
}

// HasOutput reports whether the chunk carries model output — text, thinking
// or a tool call — rather than only a role, a finish reason, usage or
// nothing at all.
func (c StreamChunk) HasOutput() bool {
	return c.Content != "" || c.Reasoning != "" || len(c.ToolCalls) > 0
}
