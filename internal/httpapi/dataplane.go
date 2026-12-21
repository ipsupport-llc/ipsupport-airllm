package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/ledger"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/limits"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/llm"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/openai"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/routing"
)

// handleChatCompletions implements the OpenAI POST /v1/chat/completions
// ingress: policy gate, route resolution, provider call with fallback, and
// usage accounting.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	ak, _ := keyFromContext(r.Context())
	start := time.Now()

	req, err := openai.DecodeChatRequest(r.Body)
	if err != nil {
		writeProtocolError(w, r, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if !ak.Policy.Allows(req.Model) {
		writeProtocolError(w, r, http.StatusForbidden, "permission_error", "model not permitted for this key: "+req.Model)
		return
	}
	t0 := time.Now()
	plan, err := s.router.Resolve(r.Context(), req.Model, ak.Policy.AllowPassthrough)
	s.metrics.ObserveComponent("routing", time.Since(t0))
	if err != nil {
		writeProtocolError(w, r, http.StatusNotFound, "invalid_request_error", err.Error())
		return
	}
	t0 = time.Now()
	msg, denied, limDec := s.limitDenied(r.Context(), ak, reserveTokensFor(req.MaxTokens))
	if denied {
		s.metrics.ObserveComponent("limits", time.Since(t0))
		s.metrics.IncRateLimited("usage_limit")
		writeProtocolError(w, r, http.StatusTooManyRequests, "rate_limit_error", msg)
		return
	}
	defer s.releaseReservation(r.Context(), ak.KeyID, &limDec)
	s.metrics.ObserveComponent("limits", time.Since(t0))
	t0 = time.Now()
	blocked, msg, dlpRes := s.dlpEnforce(r.Context(), ak, "openai", &req, plan.DLPModelScan)
	s.metrics.ObserveComponent("dlp", time.Since(t0))
	if blocked {
		writeProtocolError(w, r, http.StatusBadRequest, "invalid_request_error", msg)
		return
	}

	if req.Stream {
		s.streamChatCompletions(w, r, req, ak, start, plan, dlpRes, &limDec)
		return
	}

	tp := time.Now()
	resp, target, callErr := s.runChat(r.Context(), plan, req)
	s.metrics.ObserveComponent("provider", time.Since(tp))
	entry := chatEntry(ak, req.Model, target, "openai", start)
	if callErr != nil {
		code, typ := classifyUpstreamErr(callErr)
		entry.Status = code
		entry.ErrorMsg = callErr.Error()
		s.finalizeUsage(r.Context(), entry, ak.KeyID, target.UpstreamModel, llm.Usage{}, &limDec)
		writeProtocolError(w, r, code, typ, clientErrorMessage(callErr, plan.ExposeBackendHeaders))
		return
	}

	resp.Model = req.Model
	entry.Status = http.StatusOK
	entry = s.finalizeUsage(r.Context(), entry, ak.KeyID, target.UpstreamModel, resp.Usage, &limDec)

	var responseText string
	if len(resp.Choices) > 0 {
		responseText = resp.Choices[0].Message.Content
	}
	s.enqueueCapture(ak, "openai", req.Model, target.Provider, target.UpstreamModel,
		http.StatusOK, resp.Usage.PromptTokens, resp.Usage.CompletionTokens, entry.CostUSD,
		dlpRes, req.Messages, responseText)

	body, err := openai.MarshalChatResponse(resp)
	if err != nil {
		writeProtocolError(w, r, http.StatusInternalServerError, "internal_error", "failed to encode response")
		return
	}
	setBackendLabel(w, target.Target, plan.ExposeBackendHeaders)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) streamChatCompletions(w http.ResponseWriter, r *http.Request, req llm.ChatRequest, ak authedKey, start time.Time, plan *routing.Plan, dlpRes dlpResult, limDec *limits.Decision) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeProtocolError(w, r, http.StatusInternalServerError, "internal_error", "streaming unsupported")
		return
	}

	sink := &openaiSink{
		w:             w,
		flush:         flusher.Flush,
		meta:          openai.StreamMeta{ID: "chatcmpl-" + newID(), Model: req.Model, Created: time.Now().Unix()},
		exposeBackend: plan.ExposeBackendHeaders,
		includeUsage:  req.IncludeStreamUsage,
	}

	tp := time.Now()
	target, usage, started, err := s.runStream(r.Context(), plan, req, sink)
	s.metrics.ObserveComponent("provider", time.Since(tp))
	entry := chatEntry(ak, req.Model, target, "openai", start)

	if err != nil {
		entry.ErrorMsg = err.Error()
		if !started {
			code, typ := classifyUpstreamErr(err)
			entry.Status = code
			s.finalizeUsage(r.Context(), entry, ak.KeyID, target.UpstreamModel, llm.Usage{}, limDec)
			writeProtocolError(w, r, code, typ, clientErrorMessage(err, plan.ExposeBackendHeaders))
			return
		}
		entry.Status = failCommittedStream(r, err, plan, func(_ int, typ, msg string) { sink.fail(typ, msg) })
		entry = s.finalizeUsage(r.Context(), entry, ak.KeyID, target.UpstreamModel, usage, limDec)
		s.enqueueCapture(ak, "openai", req.Model, target.Provider, target.UpstreamModel,
			entry.Status, usage.PromptTokens, usage.CompletionTokens, entry.CostUSD,
			dlpRes, req.Messages, sink.assembled())
		return
	}

	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
	entry.Status = http.StatusOK
	entry = s.finalizeUsage(r.Context(), entry, ak.KeyID, target.UpstreamModel, usage, limDec)
	s.enqueueCapture(ak, "openai", req.Model, target.Provider, target.UpstreamModel,
		http.StatusOK, usage.PromptTokens, usage.CompletionTokens, entry.CostUSD,
		dlpRes, req.Messages, sink.assembled())
}

// handleModels lists the model aliases the calling key is permitted to use.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	ak, _ := keyFromContext(r.Context())
	rows, err := s.st.PG.Query(r.Context(), `
		SELECT a.alias, a.context_window, COALESCE(t.provider_name, ''), COALESCE(t.upstream_model, '')
		FROM model_aliases a
		LEFT JOIN alias_targets t ON t.alias = a.alias
		ORDER BY a.alias, t.priority`)
	if err != nil {
		writeProtocolError(w, r, http.StatusInternalServerError, "internal_error", "failed to list models")
		return
	}
	defer rows.Close()

	// ContextLength is the alias's context window in tokens, under the field
	// name OpenRouter uses; absent when neither the alias nor its upstreams
	// say.
	type model struct {
		ID            string `json:"id"`
		Object        string `json:"object"`
		OwnedBy       string `json:"owned_by"`
		ContextLength int    `json:"context_length,omitempty"`
	}
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list", Data: []model{}}

	set := map[string]int{}
	lookup := map[string][]windowTarget{}
	for rows.Next() {
		var alias, provider, upstreamModel string
		var window int
		if err := rows.Scan(&alias, &window, &provider, &upstreamModel); err != nil {
			writeProtocolError(w, r, http.StatusInternalServerError, "internal_error", "failed to read models")
			return
		}
		if !ak.Policy.Allows(alias) {
			continue
		}
		if _, seen := set[alias]; !seen {
			set[alias] = window
			out.Data = append(out.Data, model{ID: alias, Object: "model", OwnedBy: "airllm", ContextLength: window})
		}
		if window == 0 && provider != "" {
			lookup[alias] = append(lookup[alias], windowTarget{provider, upstreamModel})
		}
	}
	if err := rows.Err(); err != nil {
		writeProtocolError(w, r, http.StatusInternalServerError, "internal_error", "failed to read models")
		return
	}
	if len(lookup) > 0 {
		found := s.aliasContextWindows(r.Context(), lookup)
		for i := range out.Data {
			if out.Data[i].ContextLength == 0 {
				out.Data[i].ContextLength = found[out.Data[i].ID]
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// chatEntry seeds a ledger entry common to the chat, messages and
// embeddings paths.
func chatEntry(ak authedKey, alias string, res execResult, ingress string, start time.Time) ledger.Entry {
	return ledger.Entry{
		KeyID:            ak.KeyID,
		UserID:           ak.UserID,
		Alias:            alias,
		ProviderName:     res.Provider,
		UpstreamModel:    res.UpstreamModel,
		IngressProtocol:  ingress,
		UpstreamProtocol: res.UpstreamProtocol,
		Tier:             res.Tier,
		Attempts:         res.Attempts,
		Session:          res.Session,
		LatencyMS:        time.Since(start).Milliseconds(),
	}
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
