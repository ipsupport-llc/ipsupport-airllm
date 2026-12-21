package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ipsupport-llc/ipsupport-airllm/internal/budget"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/pricing"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/providers"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/routing"
	"github.com/ipsupport-llc/ipsupport-airllm/internal/store"
)

func (s *Server) adminRoutes() {
	a := s.requireAdmin
	s.mux.HandleFunc("GET /api/admin/users", a(s.handleAdminUsers))
	s.mux.HandleFunc("POST /api/admin/users", a(s.handleCreateUser))
	s.mux.HandleFunc("PUT /api/admin/users/{id}", a(s.handleUpdateUser))
	s.mux.HandleFunc("POST /api/admin/users/{id}/password", a(s.handleResetPassword))
	s.mux.HandleFunc("DELETE /api/admin/users/{id}", a(s.handleDeleteUser))
	s.mux.HandleFunc("GET /api/admin/groups", a(s.handleAdminGroups))
	s.mux.HandleFunc("POST /api/admin/groups", a(s.handleAdminCreateGroup))
	s.mux.HandleFunc("PUT /api/admin/groups/{id}", a(s.handleAdminUpdateGroup))
	s.mux.HandleFunc("DELETE /api/admin/groups/{id}", a(s.handleAdminDeleteGroup))
	s.mux.HandleFunc("GET /api/admin/keys", a(s.handleAdminKeys))
	s.mux.HandleFunc("POST /api/admin/keys/{id}/revoke", a(s.handleAdminRevokeKey))
	s.mux.HandleFunc("GET /api/admin/usage", a(s.handleAdminUsage))
	s.mux.HandleFunc("GET /api/admin/usage/series", a(s.handleAdminUsageSeries))
	s.mux.HandleFunc("GET /api/admin/usage/breakdown", a(s.handleAdminUsageBreakdown))
	s.mux.HandleFunc("GET /api/admin/usage/recent", a(s.handleAdminUsageRecent))
	s.mux.HandleFunc("GET /api/admin/usage/groups", a(s.handleAdminUsageGroups))
	s.mux.HandleFunc("GET /api/admin/live", a(s.handleAdminLive))
	s.mux.HandleFunc("GET /api/admin/audit", a(s.handleAdminAudit))
	s.mux.HandleFunc("GET /api/admin/roles", a(s.handleAdminRoles))
	s.mux.HandleFunc("PUT /api/admin/roles/{role}", a(s.handleAdminPutRole))
	s.mux.HandleFunc("GET /api/admin/providers", a(s.handleAdminProviders))
	s.mux.HandleFunc("PUT /api/admin/providers/{name}", a(s.handleAdminPutProvider))
	s.mux.HandleFunc("GET /api/admin/providers/{name}/models", a(s.handleAdminProviderModels))
	s.mux.HandleFunc("GET /api/admin/aliases", a(s.handleAdminAliases))
	s.mux.HandleFunc("PUT /api/admin/aliases/{alias}", a(s.handleAdminPutAlias))
	s.mux.HandleFunc("DELETE /api/admin/aliases/{alias}", a(s.handleAdminDeleteAlias))
	s.mux.HandleFunc("GET /api/admin/aliases/{alias}/health", a(s.handleAdminAliasHealth))
	s.mux.HandleFunc("POST /api/admin/aliases/{alias}/tiers/{tier}/release", a(s.handleAdminReleaseTier))
	s.mux.HandleFunc("GET /api/admin/pricing", a(s.handleAdminPricing))
	s.mux.HandleFunc("PUT /api/admin/pricing/{model}", a(s.handleAdminPutPricing))
	s.mux.HandleFunc("POST /api/admin/pricing/import/{provider}", a(s.handleAdminPricingImport))

	// Dataset export for DLP model fine-tuning.
	s.mux.HandleFunc("POST /api/admin/dataset/export", a(s.handleAdminDatasetExport))
	s.mux.HandleFunc("GET /api/admin/dataset/download", a(s.handleAdminDatasetDownload))

	// DLP: config, pattern catalog, incidents, alert webhooks.
	s.mux.HandleFunc("GET /api/admin/dlp", a(s.handleAdminGetDLP))
	s.mux.HandleFunc("PUT /api/admin/dlp", a(s.handleAdminPutDLP))
	s.mux.HandleFunc("GET /api/admin/dlp/patterns", a(s.handleAdminDLPPatterns))

	// Capture: data-capture policy (sampling, redaction, retention, raw window).
	s.mux.HandleFunc("GET /api/admin/capture", a(s.handleAdminGetCapture))
	s.mux.HandleFunc("PUT /api/admin/capture", a(s.handleAdminPutCapture))

	// Second-pass: background DLP re-scan config.
	s.mux.HandleFunc("GET /api/admin/secondpass", a(s.handleAdminGetSecondpass))
	s.mux.HandleFunc("PUT /api/admin/secondpass", a(s.handleAdminPutSecondpass))
	s.mux.HandleFunc("GET /api/admin/dlp/incidents", a(s.handleAdminDLPIncidents))
	s.mux.HandleFunc("GET /api/admin/webhooks", a(s.handleAdminWebhooks))
	s.mux.HandleFunc("POST /api/admin/webhooks", a(s.handleAdminCreateWebhook))
	s.mux.HandleFunc("PUT /api/admin/webhooks/{id}", a(s.handleAdminUpdateWebhook))
	s.mux.HandleFunc("DELETE /api/admin/webhooks/{id}", a(s.handleAdminDeleteWebhook))

	// Failover: gateway-wide defaults for per-target failover options.
	s.mux.HandleFunc("GET /api/admin/failover", a(s.handleAdminGetFailover))
	s.mux.HandleFunc("PUT /api/admin/failover", a(s.handleAdminPutFailover))
}

func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	// Spend is read before the users, in one query for all of them. Without
	// it the list is still answered, every row's spend null.
	spend, err := s.cachedSpendByUser(r.Context())
	if err != nil {
		slog.Error("users list: spend not read", "err", err)
	}
	rows, err := s.st.PG.Query(r.Context(), `
		SELECT u.id::text, u.subject, u.email, u.display, u.roles, u.disabled, u.auth_source, u.created_at,
		       u.group_id::text, COALESCE(g.name, ''), u.budgets
		FROM users u LEFT JOIN user_groups g ON g.id = u.group_id
		ORDER BY u.created_at`)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to list users")
		return
	}
	defer rows.Close()
	type user struct {
		ID         string               `json:"id"`
		Subject    string               `json:"subject"`
		Email      string               `json:"email"`
		Display    string               `json:"display"`
		Roles      []string             `json:"roles"`
		Disabled   bool                 `json:"disabled"`
		AuthSource string               `json:"auth_source"`
		CreatedAt  time.Time            `json:"created_at"`
		GroupID    *string              `json:"group_id"`
		GroupName  string               `json:"group_name"`
		Budgets    budget.Budgets       `json:"budgets"`
		Spend      map[string]spendView `json:"spend"` // null when it could not be read
	}
	out := []user{}
	for rows.Next() {
		var u user
		var rawBudgets []byte
		if err := rows.Scan(&u.ID, &u.Subject, &u.Email, &u.Display, &u.Roles, &u.Disabled, &u.AuthSource, &u.CreatedAt,
			&u.GroupID, &u.GroupName, &rawBudgets); err != nil {
			writeControlError(w, http.StatusInternalServerError, "failed to read users")
			return
		}
		u.Budgets = budget.Parse(rawBudgets)
		if spend != nil {
			u.Spend = spendViews(spend[u.ID])
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to read users")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

func (s *Server) handleAdminKeys(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.PG.Query(r.Context(), `
		SELECT k.id::text, u.subject, k.name, k.prefix, k.last4, k.status, k.created_at, k.last_used_at
		FROM api_keys k JOIN users u ON u.id = k.user_id
		ORDER BY k.created_at DESC`)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to list keys")
		return
	}
	defer rows.Close()
	type adminKey struct {
		ID         string     `json:"id"`
		Owner      string     `json:"owner"`
		Name       string     `json:"name"`
		Prefix     string     `json:"prefix"`
		Last4      string     `json:"last4"`
		Status     string     `json:"status"`
		CreatedAt  time.Time  `json:"created_at"`
		LastUsedAt *time.Time `json:"last_used_at"`
	}
	out := []adminKey{}
	for rows.Next() {
		var k adminKey
		if err := rows.Scan(&k.ID, &k.Owner, &k.Name, &k.Prefix, &k.Last4, &k.Status, &k.CreatedAt, &k.LastUsedAt); err != nil {
			writeControlError(w, http.StatusInternalServerError, "failed to read keys")
			return
		}
		out = append(out, k)
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

func (s *Server) handleAdminRevokeKey(w http.ResponseWriter, r *http.Request) {
	sess, _ := sessionFrom(r.Context())
	id := r.PathValue("id")
	tag, err := s.st.PG.Exec(r.Context(), `UPDATE api_keys SET status = 'revoked' WHERE id = $1`, id)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to revoke key")
		return
	}
	if tag.RowsAffected() == 0 {
		writeControlError(w, http.StatusNotFound, "key not found")
		return
	}
	s.audit(r.Context(), sess.principal.Subject, "key.revoke", id, nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	usage, err := s.usageWindows(r.Context(), "")
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to load usage")
		return
	}
	writeJSON(w, http.StatusOK, usage)
}

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.PG.Query(r.Context(),
		`SELECT ts, actor, action, target, detail FROM audit_log ORDER BY ts DESC LIMIT 200`)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to load audit")
		return
	}
	defer rows.Close()
	type entry struct {
		TS     time.Time       `json:"ts"`
		Actor  string          `json:"actor"`
		Action string          `json:"action"`
		Target string          `json:"target"`
		Detail json.RawMessage `json:"detail"`
	}
	out := []entry{}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.TS, &e.Actor, &e.Action, &e.Target, &e.Detail); err != nil {
			writeControlError(w, http.StatusInternalServerError, "failed to read audit")
			return
		}
		out = append(out, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"audit": out})
}

type rolePolicyView struct {
	Role             string          `json:"role"`
	AllowedModels    []string        `json:"allowed_models"`
	AllowPassthrough bool            `json:"allow_passthrough"`
	Limits           json.RawMessage `json:"limits"`
}

func (s *Server) handleAdminRoles(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.PG.Query(r.Context(),
		`SELECT role, allowed_models, allow_passthrough, limits FROM roles_policy ORDER BY role`)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to list roles")
		return
	}
	defer rows.Close()
	out := []rolePolicyView{}
	for rows.Next() {
		var rp rolePolicyView
		if err := rows.Scan(&rp.Role, &rp.AllowedModels, &rp.AllowPassthrough, &rp.Limits); err != nil {
			writeControlError(w, http.StatusInternalServerError, "failed to read roles")
			return
		}
		out = append(out, rp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"roles": out})
}

func (s *Server) handleAdminPutRole(w http.ResponseWriter, r *http.Request) {
	sess, _ := sessionFrom(r.Context())
	role := r.PathValue("role")
	var body struct {
		AllowedModels    []string        `json:"allowed_models"`
		AllowPassthrough bool            `json:"allow_passthrough"`
		Limits           json.RawMessage `json:"limits"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeControlError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if len(body.Limits) == 0 {
		body.Limits = json.RawMessage("{}")
	}
	tx, err := s.st.PG.Begin(r.Context())
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save role")
		return
	}
	defer tx.Rollback(r.Context())
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO roles_policy (role, allowed_models, allow_passthrough, limits)
		VALUES ($1, $2, $3, $4::jsonb)
		ON CONFLICT (role) DO UPDATE SET
			allowed_models = EXCLUDED.allowed_models,
			allow_passthrough = EXCLUDED.allow_passthrough,
			limits = EXCLUDED.limits,
			updated_at = now()`,
		role, body.AllowedModels, body.AllowPassthrough, string(body.Limits)); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save role")
		return
	}
	// Keep existing keys honest: re-snapshot every affected user's active
	// keys in the same transaction (the missing half of the original design).
	if err := store.RebuildKeySnapshotsRole(r.Context(), tx, role); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to rebuild key snapshots")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save role")
		return
	}
	s.audit(r.Context(), sess.principal.Subject, "role.put", role, body)
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *Server) handleAdminProviders(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.PG.Query(r.Context(),
		`SELECT name, kind, base_url, enabled, max_concurrency, (cred_enc IS NOT NULL), config FROM providers ORDER BY name`)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to list providers")
		return
	}
	defer rows.Close()
	// The credential itself is never returned, only whether one is stored:
	// reading the configuration must not disclose it.
	type provider struct {
		Name           string          `json:"name"`
		Kind           string          `json:"kind"`
		BaseURL        string          `json:"base_url"`
		Enabled        bool            `json:"enabled"`
		MaxConcurrency int             `json:"max_concurrency"`
		HasCredential  bool            `json:"has_credential"`
		Config         json.RawMessage `json:"config"`
	}
	out := []provider{}
	for rows.Next() {
		var p provider
		if err := rows.Scan(&p.Name, &p.Kind, &p.BaseURL, &p.Enabled, &p.MaxConcurrency, &p.HasCredential, &p.Config); err != nil {
			writeControlError(w, http.StatusInternalServerError, "failed to read providers")
			return
		}
		out = append(out, p)
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": out})
}

func (s *Server) handleAdminPutProvider(w http.ResponseWriter, r *http.Request) {
	sess, _ := sessionFrom(r.Context())
	name := r.PathValue("name")
	var body struct {
		Kind            string          `json:"kind"`
		BaseURL         string          `json:"base_url"`
		Enabled         bool            `json:"enabled"`
		MaxConcurrency  int             `json:"max_concurrency"`
		Config          json.RawMessage `json:"config"`           // kind-specific structured configuration
		APIKey          string          `json:"api_key"`          // blank = keep existing
		CredentialJSON  string          `json:"credential_json"`  // a service-account key; blank = keep existing
		ClearCredential bool            `json:"clear_credential"` // remove the stored credential
	}
	if err := decodeJSON(r, &body); err != nil {
		writeControlError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if body.Kind == "" {
		writeControlError(w, http.StatusBadRequest, "kind is required")
		return
	}
	if body.MaxConcurrency < 0 {
		// 0 means unlimited (internal/providers.Registry.Register — nil
		// semaphore, Acquire always succeeds): silently clamping a negative
		// value to 0 would turn a fat-fingered or buggy request into the
		// MOST permissive possible outcome instead of rejecting it.
		writeControlError(w, http.StatusBadRequest, "max_concurrency must be >= 0")
		return
	}
	secret, change, err := credentialToStore(body.APIKey, body.CredentialJSON, body.ClearCredential)
	if err != nil {
		writeControlError(w, http.StatusBadRequest, err.Error())
		return
	}

	// A save that omits the configuration keeps the one already stored, so
	// reading it is what "keep" means. Read and write happen in the SAME
	// transaction, with the row locked FOR UPDATE for its duration: without
	// that, two concurrent saves of the same provider (e.g. one flipping
	// `enabled` with config omitted, another genuinely changing config) can
	// both read the same pre-write state, and whichever COMMITs last
	// silently discards the other's change — a lost update, not just a
	// theoretical race (config is Go-merged from a prior read, not a SQL
	// JSONB merge, so there's no way for the database to reconcile it
	// after the fact). A provider that does not exist yet has no row to
	// lock (pgx.ErrNoRows), which keeps the prior create-time defaults.
	tx, err := s.st.PG.Begin(r.Context())
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save provider")
		return
	}
	defer tx.Rollback(r.Context())

	var stored string
	var hadCredential bool
	if err := tx.QueryRow(r.Context(),
		`SELECT config::text, cred_enc IS NOT NULL FROM providers WHERE name = $1 FOR UPDATE`, name,
	).Scan(&stored, &hadCredential); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeControlError(w, http.StatusInternalServerError, "failed to read provider")
		return
	}
	config, err := providerConfigToStore(body.Kind, body.Config, stored, body.BaseURL)
	if err != nil {
		writeControlError(w, http.StatusBadRequest, err.Error())
		return
	}

	// nil leaves whatever credential is already stored in place (see the
	// COALESCE below) unless the save clears it; a non-nil value replaces it.
	var sealed []byte
	if change == credentialSet {
		sealed, err = s.sealer.Seal([]byte(secret))
		if err != nil {
			writeControlError(w, http.StatusInternalServerError, "failed to seal credential")
			return
		}
	}
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO providers (name, kind, base_url, enabled, max_concurrency, config, cred_enc)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (name) DO UPDATE SET
			kind = EXCLUDED.kind, base_url = EXCLUDED.base_url, enabled = EXCLUDED.enabled,
			max_concurrency = EXCLUDED.max_concurrency, config = EXCLUDED.config,
			cred_enc = CASE WHEN $8 THEN NULL ELSE COALESCE(EXCLUDED.cred_enc, providers.cred_enc) END,
			updated_at = now()`,
		name, body.Kind, body.BaseURL, body.Enabled, body.MaxConcurrency, config, sealed,
		change == credentialCleared,
	); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save provider")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save provider")
		return
	}

	// Apply immediately (rebuild the registry with new creds/limits/clients).
	if err := s.ReloadProviders(r.Context()); err != nil {
		slog.Error("provider reload failed", "err", err)
	}

	if change == credentialCleared && !hadCredential {
		change = credentialKept
	}

	// Audit without the secret. has_key predates credential and stays for the
	// readers of existing entries. The configuration is not one — it holds a
	// cloud project and location, both of which the operator just typed.
	s.audit(r.Context(), sess.principal.Subject, "provider.put", name, map[string]any{
		"kind": body.Kind, "base_url": body.BaseURL, "enabled": body.Enabled,
		"max_concurrency": body.MaxConcurrency, "config": json.RawMessage(config),
		"has_key": sealed != nil, "credential": change,
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

// credentialChange is what a provider save did to the stored credential. The
// audit trail records it, because has_key alone — whether this save supplied
// one — cannot tell a clear from a save that left the credential alone.
type credentialChange string

const (
	credentialKept    credentialChange = "kept"
	credentialSet     credentialChange = "set"
	credentialCleared credentialChange = "cleared"
)

// credentialToStore decides what a provider save does to the stored
// credential, and returns the secret to seal when it sets one.
//
// A blank credential keeps the stored one, deliberately: a client that knows
// nothing about credentials — a script toggling "enabled", a console that
// predates a field — must not wipe a secret as a side effect of an unrelated
// edit. Removing one therefore takes its own explicit flag, which no such
// client sends.
//
// Clearing is offered for every kind, not only Vertex. Vertex is the kind with
// the obvious working state on the far side — the pod's federated identity —
// but ollama and an openai-compatible endpoint behind a custom base_url can run
// keyless too, and for the rest, taking a leaked or revoked key out of storage
// is a legitimate act in itself: the operator asked for a provider that can
// only fail, and the provider list shows it has no credential.
func credentialToStore(apiKey, credentialJSON string, clear bool) (string, credentialChange, error) {
	// Both fields seal into the same column, so a request setting both leaves
	// it ambiguous which identity was meant. Say so rather than pick one.
	if apiKey != "" && credentialJSON != "" {
		return "", "", errors.New("set api_key or credential_json, not both")
	}
	secret := apiKey
	if credentialJSON != "" {
		secret = credentialJSON
	}
	switch {
	case clear && secret != "":
		return "", "", errors.New("set a credential or clear_credential, not both")
	case clear:
		return "", credentialCleared, nil
	case secret != "":
		return secret, credentialSet, nil
	default:
		return "", credentialKept, nil
	}
}

// providerConfigToStore decides which structured configuration a save should
// persist, and rejects one that could never serve a request.
//
// A supplied configuration replaces what was stored; an omitted one keeps it.
// That is deliberately unlike base_url or enabled, which this endpoint
// replaces wholesale, and deliberately like the credential: a client that
// does not know a kind has configuration at all — today's console, or a
// script toggling "enabled" — would otherwise erase the cloud project a
// Vertex provider is addressed by, as a side effect of an unrelated edit.
//
// Rejecting an incomplete configuration here is the other half: the
// alternative is an operator learning about the mistake from a failed request
// hours later, with nothing in the form to suggest what was wrong.
func providerConfigToStore(kind string, supplied json.RawMessage, stored, baseURL string) (string, error) {
	config := strings.TrimSpace(string(supplied))
	if config == "" || config == "null" {
		config = strings.TrimSpace(stored)
	}
	if config == "" {
		config = "{}"
	}
	if err := providers.ValidateProviderConfig(kind, []byte(config), baseURL); err != nil {
		return "", err
	}
	return config, nil
}

// aliasTarget has no upstream_protocol field: it's derived from the
// provider's own kind (see routing.Router.Resolve), never operator-chosen —
// alias_targets.upstream_protocol is legacy, unread schema kept only to
// avoid a migration.
//
// Options is the target's free-form options object (see
// routing.TargetOptions for the keys the gateway reads). It always reads
// back as an object; a save may omit it or send null for an empty one.
type aliasTarget struct {
	Priority      int             `json:"priority"`
	Provider      string          `json:"provider"`
	UpstreamModel string          `json:"upstream_model"`
	DisplayLabel  string          `json:"display_label"`
	Options       json.RawMessage `json:"options"`
}

func (s *Server) handleAdminAliases(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.PG.Query(r.Context(), `
		SELECT a.alias, a.protocol, a.strategy, a.dlp_model_scan, a.expose_backend_headers, a.dlp_audio_scan,
			a.session_affinity, a.session_affinity_ttl_s,
			a.synthesis_cache, a.synthesis_cache_ttl_s,
			a.lcr_mode, a.lcr_min_availability, a.context_window,
			COALESCE(t.priority, 0), COALESCE(t.provider_name, ''),
			COALESCE(t.upstream_model, ''), COALESCE(t.display_label, ''), COALESCE(t.options, '{}')
		FROM model_aliases a
		LEFT JOIN alias_targets t ON t.alias = a.alias
		ORDER BY a.alias, t.priority`)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to list aliases")
		return
	}
	defer rows.Close()
	type aliasView struct {
		Alias                string        `json:"alias"`
		Protocol             string        `json:"protocol"`
		Strategy             string        `json:"strategy"`
		DLPModelScan         bool          `json:"dlp_model_scan"`
		ExposeBackendHeaders bool          `json:"expose_backend_headers"`
		DLPAudioScan         bool          `json:"dlp_audio_scan"`
		SessionAffinity      bool          `json:"session_affinity"`
		SessionAffinityTTLS  int           `json:"session_affinity_ttl_s"`
		SynthesisCache       bool          `json:"synthesis_cache"`
		SynthesisCacheTTLS   int           `json:"synthesis_cache_ttl_s"`
		LCRMode              string        `json:"lcr_mode"`
		LCRMinAvailability   float64       `json:"lcr_min_availability"`
		ContextWindow        int           `json:"context_window"`
		Targets              []aliasTarget `json:"targets"`
	}
	byAlias := map[string]*aliasView{}
	var order []string
	for rows.Next() {
		var alias, protocol, strategy, provider, upModel, label string
		var options []byte
		var priority, affinityTTLS, synthesisCacheTTLS, contextWindow int
		var dlpModelScan, exposeBackendHeaders, dlpAudioScan, sessionAffinity, synthesisCache bool
		var lcrMode string
		var lcrMinAvailability float64
		if err := rows.Scan(&alias, &protocol, &strategy, &dlpModelScan, &exposeBackendHeaders, &dlpAudioScan, &sessionAffinity, &affinityTTLS, &synthesisCache, &synthesisCacheTTLS, &lcrMode, &lcrMinAvailability, &contextWindow, &priority, &provider, &upModel, &label, &options); err != nil {
			writeControlError(w, http.StatusInternalServerError, "failed to read aliases")
			return
		}
		av, ok := byAlias[alias]
		if !ok {
			av = &aliasView{Alias: alias, Protocol: protocol, Strategy: strategy, DLPModelScan: dlpModelScan, ExposeBackendHeaders: exposeBackendHeaders, DLPAudioScan: dlpAudioScan,
				SessionAffinity: sessionAffinity, SessionAffinityTTLS: affinityTTLS,
				SynthesisCache: synthesisCache, SynthesisCacheTTLS: synthesisCacheTTLS,
				LCRMode: lcrMode, LCRMinAvailability: lcrMinAvailability, ContextWindow: contextWindow, Targets: []aliasTarget{}}
			byAlias[alias] = av
			order = append(order, alias)
		}
		if provider != "" {
			av.Targets = append(av.Targets, aliasTarget{priority, provider, upModel, label, options})
		}
	}
	out := make([]aliasView, 0, len(order))
	for _, a := range order {
		out = append(out, *byAlias[a])
	}
	writeJSON(w, http.StatusOK, map[string]any{"aliases": out})
}

func (s *Server) handleAdminPutAlias(w http.ResponseWriter, r *http.Request) {
	sess, _ := sessionFrom(r.Context())
	alias := r.PathValue("alias")
	var body struct {
		Protocol             string   `json:"protocol"`
		Strategy             string   `json:"strategy"`
		DLPModelScan         *bool    `json:"dlp_model_scan"`
		ExposeBackendHeaders bool     `json:"expose_backend_headers"`
		DLPAudioScan         *bool    `json:"dlp_audio_scan"`
		SessionAffinity      bool     `json:"session_affinity"`
		SessionAffinityTTLS  int      `json:"session_affinity_ttl_s"`
		SynthesisCache       bool     `json:"synthesis_cache"`
		SynthesisCacheTTLS   int      `json:"synthesis_cache_ttl_s"`
		LCRMode              string   `json:"lcr_mode"`
		LCRMinAvailability   *float64 `json:"lcr_min_availability"`
		// ContextWindow is a pointer so a save that leaves it out (a console
		// tab from before the field existed) keeps the stored value; an
		// explicit 0 hands the window back to the upstreams.
		ContextWindow *int          `json:"context_window"`
		Targets       []aliasTarget `json:"targets"`
	}
	// Plain decoding, NOT the strict decodeJSON helper: that helper sets
	// DisallowUnknownFields, which would hard-reject a browser tab that had
	// the alias editor open from before upstream_protocol was removed from
	// this shape — its cached JS still sends that field per target. Ignoring
	// an unknown field here is strictly better than rejecting an otherwise-
	// valid save from a stale tab (reloading the page fixes it either way).
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeControlError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if body.Protocol == "" {
		body.Protocol = "openai"
	}
	switch body.Strategy {
	case "least_busy", "lcr":
		// keep as-is
	default:
		body.Strategy = "round_robin"
	}
	scan := true
	if body.DLPModelScan != nil {
		scan = *body.DLPModelScan
	}
	audioScan := true
	if body.DLPAudioScan != nil {
		audioScan = *body.DLPAudioScan
	}
	if body.SessionAffinityTTLS < 0 || body.SessionAffinityTTLS > routing.MaxAffinityTTLSeconds {
		writeControlError(w, http.StatusBadRequest, fmt.Sprintf("session_affinity_ttl_s must be between 0 (default) and %d", routing.MaxAffinityTTLSeconds))
		return
	}
	if body.SynthesisCacheTTLS < 0 || body.SynthesisCacheTTLS > routing.MaxSynthesisCacheTTLSeconds {
		writeControlError(w, http.StatusBadRequest, fmt.Sprintf("synthesis_cache_ttl_s must be between 0 (default) and %d", routing.MaxSynthesisCacheTTLSeconds))
		return
	}
	if cw := body.ContextWindow; cw != nil && (*cw < 0 || *cw > routing.MaxContextWindow) {
		writeControlError(w, http.StatusBadRequest, fmt.Sprintf("context_window must be between 0 (from the upstream) and %d", routing.MaxContextWindow))
		return
	}
	if body.Strategy == "lcr" {
		switch body.LCRMode {
		case "price", "availability", "both":
		default:
			writeControlError(w, http.StatusBadRequest, `lcr_mode must be "price", "availability" or "both"`)
			return
		}
	}
	lcrMinAvailability := 0.5
	if body.LCRMinAvailability != nil {
		lcrMinAvailability = *body.LCRMinAvailability
	}
	if lcrMinAvailability < 0 || lcrMinAvailability > 1 {
		writeControlError(w, http.StatusBadRequest, "lcr_min_availability must be between 0 and 1")
		return
	}
	for i, t := range body.Targets {
		if _, err := routing.ParseTargetOptions(t.Options); err != nil {
			writeControlError(w, http.StatusBadRequest, fmt.Sprintf("target %d (%s/%s): %v", i, t.Provider, t.UpstreamModel, err))
			return
		}
		if trimmed := strings.TrimSpace(string(t.Options)); trimmed == "" || trimmed == "null" {
			body.Targets[i].Options = json.RawMessage(`{}`)
		}
	}

	tx, err := s.st.PG.Begin(r.Context())
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save alias")
		return
	}
	defer tx.Rollback(r.Context())

	if _, err := tx.Exec(r.Context(), `
		INSERT INTO model_aliases (alias, protocol, strategy, dlp_model_scan, expose_backend_headers, dlp_audio_scan, session_affinity, session_affinity_ttl_s, synthesis_cache, synthesis_cache_ttl_s, lcr_mode, lcr_min_availability, context_window)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, COALESCE($13::int, 0))
		ON CONFLICT (alias) DO UPDATE SET protocol = EXCLUDED.protocol, strategy = EXCLUDED.strategy, dlp_model_scan = EXCLUDED.dlp_model_scan, expose_backend_headers = EXCLUDED.expose_backend_headers, dlp_audio_scan = EXCLUDED.dlp_audio_scan,
			session_affinity = EXCLUDED.session_affinity, session_affinity_ttl_s = EXCLUDED.session_affinity_ttl_s,
			synthesis_cache = EXCLUDED.synthesis_cache, synthesis_cache_ttl_s = EXCLUDED.synthesis_cache_ttl_s,
			lcr_mode = EXCLUDED.lcr_mode, lcr_min_availability = EXCLUDED.lcr_min_availability,
			context_window = COALESCE($13::int, model_aliases.context_window)`,
		alias, body.Protocol, body.Strategy, scan, body.ExposeBackendHeaders, audioScan, body.SessionAffinity, body.SessionAffinityTTLS, body.SynthesisCache, body.SynthesisCacheTTLS, body.LCRMode, lcrMinAvailability, body.ContextWindow); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save alias")
		return
	}
	if _, err := tx.Exec(r.Context(), `DELETE FROM alias_targets WHERE alias = $1`, alias); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save alias")
		return
	}
	for _, t := range body.Targets {
		// upstream_protocol has no operator-supplied value anymore (see the
		// aliasTarget doc comment) — the column is NOT NULL with no default,
		// so it still needs something; the literal value written here is
		// never read back by anything.
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO alias_targets (alias, priority, provider_name, upstream_model, upstream_protocol, display_label, options)
			VALUES ($1, $2, $3, $4, 'unused', $5, $6::jsonb)`, alias, t.Priority, t.Provider, t.UpstreamModel, t.DisplayLabel, string(t.Options)); err != nil {
			writeControlError(w, http.StatusBadRequest, "invalid target (provider must exist): "+err.Error())
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save alias")
		return
	}
	s.audit(r.Context(), sess.principal.Subject, "alias.put", alias, body)
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *Server) handleAdminDeleteAlias(w http.ResponseWriter, r *http.Request) {
	sess, _ := sessionFrom(r.Context())
	alias := r.PathValue("alias")
	tag, err := s.st.PG.Exec(r.Context(), `DELETE FROM model_aliases WHERE alias = $1`, alias)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to delete alias")
		return
	}
	if tag.RowsAffected() == 0 {
		writeControlError(w, http.StatusNotFound, "alias not found")
		return
	}
	s.audit(r.Context(), sess.principal.Subject, "alias.delete", alias, nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// priceRow is the wire shape of a pricing row, shared by the list and save
// handlers so the two cannot drift. The context-tier fields are always present:
// an untiered row reports a zero threshold, which is what it is.
//
// Model is the row's identity and the save path takes it from the URL, so a
// body carrying a different one is checked rather than quietly discarded.
type priceRow struct {
	Provider    string  `json:"provider"`
	Model       string  `json:"model"`
	InputPer1M  float64 `json:"input_per_1m"`
	OutputPer1M float64 `json:"output_per_1m"`
	Unit        string  `json:"unit"`

	ContextThreshold int     `json:"context_threshold"`
	InputPer1MAbove  float64 `json:"input_per_1m_above"`
	OutputPer1MAbove float64 `json:"output_per_1m_above"`
}

func (s *Server) handleAdminPricing(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.PG.Query(r.Context(),
		`SELECT provider, model, input_per_1m, output_per_1m, unit,
			context_threshold, input_per_1m_above, output_per_1m_above
		 FROM pricing ORDER BY provider, model`)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to list pricing")
		return
	}
	defer rows.Close()
	out := []priceRow{}
	for rows.Next() {
		var p priceRow
		if err := rows.Scan(&p.Provider, &p.Model, &p.InputPer1M, &p.OutputPer1M, &p.Unit,
			&p.ContextThreshold, &p.InputPer1MAbove, &p.OutputPer1MAbove); err != nil {
			writeControlError(w, http.StatusInternalServerError, "failed to read pricing")
			return
		}
		out = append(out, p)
	}
	writeJSON(w, http.StatusOK, map[string]any{"pricing": out})
}

func (s *Server) handleAdminPutPricing(w http.ResponseWriter, r *http.Request) {
	sess, _ := sessionFrom(r.Context())
	model := r.PathValue("model")
	var body priceRow
	if err := decodeJSON(r, &body); err != nil {
		writeControlError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if body.Model != "" && body.Model != model {
		writeControlError(w, http.StatusBadRequest, "model in body does not match the URL")
		return
	}
	if body.Unit == "" {
		body.Unit = pricing.UnitTokens
	}
	p := pricing.Price{
		InputPer1M: body.InputPer1M, OutputPer1M: body.OutputPer1M, Unit: body.Unit,
		ContextThreshold: body.ContextThreshold,
		InputPer1MAbove:  body.InputPer1MAbove, OutputPer1MAbove: body.OutputPer1MAbove,
	}
	// Rejected here rather than stored and discovered on a bill: a threshold
	// with a missing rate above it would price a long prompt at nothing.
	if err := p.Validate(); err != nil {
		writeControlError(w, http.StatusBadRequest, err.Error())
		return
	}
	_, err := s.st.PG.Exec(r.Context(), `
		INSERT INTO pricing (provider, model, input_per_1m, output_per_1m, unit,
			context_threshold, input_per_1m_above, output_per_1m_above)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (provider, model) DO UPDATE SET
			input_per_1m = EXCLUDED.input_per_1m, output_per_1m = EXCLUDED.output_per_1m,
			unit = EXCLUDED.unit, context_threshold = EXCLUDED.context_threshold,
			input_per_1m_above = EXCLUDED.input_per_1m_above,
			output_per_1m_above = EXCLUDED.output_per_1m_above, updated_at = now()`,
		body.Provider, model, body.InputPer1M, body.OutputPer1M, body.Unit,
		body.ContextThreshold, body.InputPer1MAbove, body.OutputPer1MAbove)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to save pricing")
		return
	}
	s.setPrices([]pricing.Row{{Provider: body.Provider, Model: model, Price: p}})
	s.audit(r.Context(), sess.principal.Subject, "pricing.put", model, body)
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

// handleAdminUsageSeries returns global hourly usage buckets.
func (s *Server) handleAdminUsageSeries(w http.ResponseWriter, r *http.Request) {
	hours := clampHours(r.URL.Query().Get("hours"))
	series, err := s.usageSeries(r.Context(), ``, hours)
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "failed to load usage series")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"series": series})
}

// audit records a control-plane mutation. Best-effort. When auditHook is set
// (e.g. in tests) it is called instead of writing to the database.
func (s *Server) audit(ctx context.Context, actor, action, target string, detail any) {
	if s.auditHook != nil {
		s.auditHook(ctx, actor, action, target, detail)
		return
	}
	b, err := json.Marshal(detail)
	if err != nil || len(b) == 0 || string(b) == "null" {
		b = []byte("{}")
	}
	if _, err := s.st.PG.Exec(ctx,
		`INSERT INTO audit_log (actor, action, target, detail) VALUES ($1, $2, $3, $4::jsonb)`,
		actor, action, target, string(b)); err != nil {
		slog.Error("audit write failed", "err", err, "action", action, "target", target)
	}
}
