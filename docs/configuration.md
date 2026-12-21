# Configuration

The gateway is configured in two layers:

1. **Environment variables** — read once at startup (process identity, datastore
   connections, secrets). Changing them requires a restart.
2. **Runtime settings** — DLP, capture, and second-pass policy, stored in
   Postgres and editable from the admin console or API. These hot-reload; no
   restart is needed.

## Environment variables

Read by `internal/config` at startup. Invalid values fail fast.

| Variable | Default | Required | Notes |
|----------|---------|----------|-------|
| `DATABASE_URL` | — | **yes** | Postgres DSN, e.g. `postgres://airllm:airllm@host:5432/airllm?sslmode=disable` |
| `HTTP_ADDR` | `:8080` | no | Listen address. In compose this stays `:8080` inside the container; the host binding is controlled by `APP_BIND`. |
| `REDIS_URL` | `redis://localhost:6379/0` | no | Redis URL for rolling usage counters |
| `ENV` | `dev` | no | `dev` or `prod`. Used as the API-key environment tag (`air_<env>_…`). `dev` alone seeds nothing (see `SEED_DEV`). |
| `SEED_DEV` | `0` | no | `1` seeds the local demo data: `operator`/`dev-auditor`/`dev-admin` users with the fixed password `devpass123`, the mock provider, and the well-known API key `air_dev_demo…`. Only accepted with `ENV=dev` and `AUTH_MODE=local`; startup fails otherwise. Never set it on a reachable deployment. The dev compose stack sets it. |
| `AUTH_MODE` | `local` | no | `local` (DB-backed username/password) or `oidc` (generic OpenID Connect). `mock` is a **deprecated alias** for `local` — existing configs keep working but a deprecation warning is logged at startup. |
| `AIRLLM_SESSION_KEY` | — | no | Base64-encoded **32-byte** HMAC session signing key. Optional: if unset, the key is derived deterministically from `AIRLLM_MASTER_KEY` via HKDF-SHA256 (`info="airllm-session-v1"`), so sessions survive restarts and work across replicas with no extra secret to manage. Never logged. |
| `AIRLLM_ADMIN_USERNAME` | `admin` | no | Username for the bootstrap admin account created on first run. |
| `AIRLLM_ADMIN_PASSWORD` | — | no | Password for the bootstrap admin. If unset, a random password is generated on first boot, written to `/tmp/airllm-bootstrap-admin-password` inside the container (never logged, since this process's logs are shipped to centralized storage), and then permanently stored — it is never regenerated. If set, the value is hashed and stored silently and **never logged**. Has no effect once an admin account already exists. |
| `AIRLLM_MASTER_KEY` | — | in `prod` | Base64-encoded **32-byte** AES key that seals provider credentials at rest. **Required when `ENV=prod`.** In `dev`, a random key is generated on first boot and persisted in the `settings` table (per install, not a shared hardcoded value) so sealed credentials survive restarts without configuration. |
| `LOOKUP_CACHE_TTL` | `30s` | no | How long an API-key or alias lookup is trusted without asking Postgres again (Go duration). The longest a revocation or alias edit made on another replica takes to apply. Must be positive. |
| `LOOKUP_CACHE_MAX_STALE` | `5m` | no | How old a cached key or alias may get while Postgres is unreachable before it stops being served (Go duration, not below `LOOKUP_CACHE_TTL`). `/readyz` also stays ready through a Postgres outage this long. |
| `CONFIG_REFRESH_INTERVAL` | `10s` | no | How often providers, prices, the DLP, capture, second-pass and failover settings, and the users' budgets and groups are re-read from Postgres (Go duration, positive). The longest a provider, price, policy, budget or group save made on another replica takes to apply here; see [Hot-reload](architecture.md#hot-reload). |
| `SHUTDOWN_DRAIN` | `0s` | no | How long the server keeps accepting requests after `SIGTERM`, with `/readyz` answering `503 draining`, while the load balancer stops routing to it (Go duration). The Helm chart sets `5s`. |
| `SHUTDOWN_TIMEOUT` | `10s` | no | How long in-flight requests, streams included, may then take to finish before the process exits (Go duration, positive). The Helm chart sets `20s`. |
| `CAPTURE_BLOB_DIR` | `capture-blobs` | no | Filesystem directory for the capture blob store (relative to the working directory by default). The process runs as a non-root user, so point this at a writable path (compose uses `/tmp/airllm-captures`). Back it with a volume or object store on deploy. |
| `UPSTREAM_CHAT_TIMEOUT` | `120s` | no | Ceiling on a single non-streaming call to an OpenAI-compatible or Vertex upstream — chat completions and embeddings (Go duration, positive) — for a target **without a time budget**: its `timeout_ms` is set to `0`, or unset while the gateway-wide default `timeout_ms` is `0` (see [Failover policy](#failover-policy-getput-apiadminfailover)). A target with a positive `timeout_ms` (its own or the default) is bounded by that budget instead, whether longer or shorter than this ceiling. A call the ceiling cuts off fails over like a [timeout](#target-unavailability-retry-after) (reason `timeout`); if no other tier answers, the client gets `504`. Raise it, or give the target a `timeout_ms`, for a local upstream that takes long on non-streaming requests. |
| `LIMITS_TZ` | `UTC` | no | IANA time zone (e.g. `Europe/Berlin`) the [per-user budget](#per-user-budgets-and-groups) periods follow: a day starts at 00:00, a week on Monday 00:00 (ISO week), a month on the 1st at 00:00 there. An unknown zone fails startup. |
| `TRUSTED_PROXY_CIDRS` | loopback, private and link-local ranges | no | Comma-separated CIDRs whose `X-Forwarded-For` is believed when working out a client's IP (login lockout, live view). Set it to your ingress controller's pod CIDR; see [Operations → Security posture](operations.md#security-posture). |
| `FORWARD_HEADERS` | — | no | Comma-separated request header names to copy onto the outbound upstream request for `/v1/chat/completions` and `/v1/embeddings` (OpenAI-compatible and Vertex providers; audio and the Google Speech/TTS kinds don't forward headers). Forwarding can never override `Content-Type`, `Authorization`, or (on a streaming call, the only one that sets it) `Accept`. A name matching `Authorization`, `X-Api-Key`, or another header the gateway needs for itself (see the full denylist in `internal/config`) is rejected at startup. Empty by default: no client header reaches an upstream unless named here. |

### Compose-only

| Variable | Default | Notes |
|----------|---------|-------|
| `APP_BIND` | `127.0.0.1:8080` | Host interface the gateway publishes on. See [`deploy/.env.example`](../deploy/.env.example). Never set this to `0.0.0.0` on a host with a public IP. |
| `GF_SECURITY_ADMIN_PASSWORD` | `admin` | Grafana admin password when the `metrics` compose profile is active. **Change on any real deploy.** No effect unless Grafana is running. |

### OIDC settings (required when `AUTH_MODE=oidc`)

| Variable | Default | Notes |
|----------|---------|-------|
| `OIDC_ISSUER` | — | **required** | Issuer URL; discovery document fetched from `<issuer>/.well-known/openid-configuration`. Placeholder: `https://idp.example.com`. Must be `https://`; plain `http://` is only accepted for `localhost`/`127.0.0.1` with `ENV=dev`, or with `OIDC_ALLOW_HTTP_ISSUER=1`. |
| `OIDC_CLIENT_ID` | — | **required** | Relying-party client ID. Placeholder: `CHANGE_ME`. |
| `OIDC_CLIENT_SECRET` | — | **required** | Relying-party client secret. Placeholder: `CHANGE_ME`. |
| `OIDC_REDIRECT_URL` | — | **required** | Callback URL registered with the IdP, e.g. `https://airllm.example.com/auth/callback`. |
| `OIDC_ROLES_CLAIM` | — | **required** | ID-token claim that carries roles. Supports a string array (`["admin","viewer"]`) or an object whose keys are role names (e.g. Zitadel's `urn:zitadel:iam:org:project:roles` map). |
| `OIDC_SCOPES` | `openid profile email` | no | Space-separated scopes to request. |
| `OIDC_ALLOW_HTTP_ISSUER` | `0` | no | `1` accepts a plain-http `OIDC_ISSUER` anywhere (an existing IdP reachable only over http inside a private network) and logs a `WARN` at startup. Discovery, the JWKS and the token exchange, which carries the client secret, then travel unencrypted. |
| `OIDC_ROLE_MAP` | — | no | Optional mapping from IdP role names to AirLLM roles, as a comma-separated list of `idpRole:airllmRole` pairs, e.g. `admins:airllm_admin,devs:airllm_user`. When unset, role names are used as-is and must match `airllm_admin`, `airllm_user`, or `airllm_auditor` exactly. |

Generate a production master key:

```sh
openssl rand -base64 32
```

## Metrics endpoint and compose profile

### `/metrics` endpoint

`GET /metrics` returns Prometheus text-format metrics on the same listener as
the rest of the API. It is **unauthenticated** (mirrors `/healthz` and
`/readyz`) so that the in-cluster Prometheus scraper can reach it without an
API key.

> **Internal-scrape only — do not route `/metrics` through the public
> ingress.** The endpoint exposes usage volume and latency (not secrets), but
> traffic patterns are still operator-sensitive. In kubernetes a
> `ServiceMonitor` scrapes it inside the cluster; in compose Prometheus reaches
> it over the container network.

### Compose `metrics` profile

Adds Prometheus and Grafana as loopback-bound services:

```sh
docker compose -f deploy/docker-compose.yml --profile metrics up
```

| Service | Host binding | Notes |
|---------|-------------|-------|
| `prometheus` | `127.0.0.1:9090` | Scrapes `app:8080/metrics` inside the container network |
| `grafana` | `127.0.0.1:3000` | Pre-provisioned with the AirLLM Overview dashboard |

Grafana admin credentials: username `admin`, password controlled by
`GF_SECURITY_ADMIN_PASSWORD` (default `admin` — **change on any real
deploy**). The dashboard datasource is a `${DS_PROMETHEUS}` variable so the
same JSON can be imported into any Grafana instance.

## Runtime settings

These live in the `settings` table and are edited via the admin console
(**Admin → DLP** for the DLP, capture and second-pass policies; **Admin →
Aliases → Failover defaults** for the failover policy) or the corresponding
admin API endpoints. Each is cached in
an atomic pointer and reloaded on save, so changes take effect on the next
request/job without a restart.

### DLP policy (`GET/PUT /api/admin/dlp`)

| Field | Default | Meaning |
|-------|---------|---------|
| `enabled` | `true` | Master switch for request scanning |
| `action` | `redact` | `off` \| `flag` \| `redact` \| `block` — what to do on a detection |
| `scan_responses` | `false` | **Reserved and not enforced.** DLP scans prompts only by design — see [DLP, capture & audit](dlp-capture-audit.md#prompts-only). |
| `model_enabled` | `false` | Enable the BERT-NER sidecar (layer 2) |
| `model_url` | — | Sidecar URL; pre-seeded on first boot from the deployment's DLP_MODEL_URL_DEFAULT (chart/compose set it automatically) — set manually only for custom setups |
| `model_urls` | — | Array of sidecar URLs; overrides `model_url` when non-empty. A single hostname is resolved to all its A-records (one pool endpoint per IP), so `docker compose --scale` and k8s Services fan out automatically. |
| `model_min_score` | `0` | Minimum sidecar confidence to accept a span (the console pre-fills `0.5` as a suggested starting value) |
| `model_max_concurrency` | `0` | Per-endpoint cap on concurrent scans (0 = unlimited); when every endpoint is at the cap the scan is skipped and only the deterministic layer runs. |
| `model_scan_scope` | `last_user` | Which messages the model scan covers: `last_user` (each user message is scanned the turn it first appears; history is not re-scanned) or `all` |
| `model_scan_budget_ms` | `2000` | Total model-scan time budget per request; on exhaustion remaining scans fail open (skip metric reason `budget`) |
| `patterns` | `{}` | Sensitive Info Detection toggles: built-in pattern label → on/off. A label absent from the map uses its default (secrets on, PII off), so a partial map is fine. See [DLP, capture & audit](dlp-capture-audit.md#sensitive-info-detection). |
| `custom_patterns` | `[]` | Operator regexes: `[{ "label", "regex", "enabled" }]`. Validated on save (must compile, ≤ 512 chars, ≤ 50 entries). |

### Capture policy (`GET/PUT /api/admin/capture`)

| Field | Default | Meaning |
|-------|---------|---------|
| `enabled` | `false` | Master switch for traffic capture (off by default) |
| `sample_rate` | `0` | Fraction `[0,1]` of non-incident traffic to capture; incidents are always captured |
| `redact` | `true` | Redact secrets from stored bodies (redacted-by-default) |
| `retention_days` | `30` | How long capture rows + blobs are kept (clamped ≥ 1) |
| `raw_training` | `false` | Also store a short-lived **un-redacted** copy so the flywheel scans byte-aligned text. Stores real secrets (encrypted) until the TTL. |
| `raw_ttl_hours` | `24` | Lifetime of the raw copy. Clamped ≥ 1 and **≤ `retention_days × 24`** so a raw copy can never outlive its row. |

### Second-pass policy (`GET/PUT /api/admin/secondpass`)

| Field | Default | Meaning |
|-------|---------|---------|
| `enabled` | `false` | Run the off-hot-path re-scan job |
| `model` | — | Model alias the job uses to scan |
| `interval_sec` | `60` | Ticker interval (applied at start) |
| `min_score` | `0.7` | Minimum confidence to report a finding |
| `allow_raw` | `false` | Send the un-redacted `raw_training` window to `model` for byte-aligned re-scanning. **`model` may be a third-party provider** — leave this off unless you've chosen a model you trust with real secrets; without it, second-pass always scans the (possibly redacted) main capture body |

### Failover policy (`GET/PUT /api/admin/failover`)

Gateway-wide defaults for the per-target failover options. A target's own
`options` (set per alias target in **Admin → Aliases** or the aliases API)
override them key by key; an unset key falls back to the value here. The
defaults below reproduce the behaviour from before these options existed, so
nothing changes until an operator opts in.

| Field | Default | Meaning |
|-------|---------|---------|
| `timeout_ms` | `0` | Time budget per target attempt; `0` means none. For a **streamed** chat it bounds the wait for the **first chunk carrying text or a tool call** — the role-only and empty deltas a model sends while it thinks do not count, so a tier that thinks past its budget falls through instead of holding the client silent (a slow stream that has started is never cut); for a unary chat, a transcription or a speech request it bounds the **whole call** — except a unary chat on a target with `stream_upstream`, where it bounds the time to the **first output** (see below) — and for a non-streaming chat or embeddings call it replaces `UPSTREAM_CHAT_TIMEOUT`, so it may be longer than that ceiling. A breach abandons the attempt and moves to the next target, exactly like a retryable error; the client sees one clean response from whichever target answers, or `504` when no target does. A breach counts against the tier's breaker; it marks the target unavailable only as the third timeout in a row (see "Target unavailability" below). A target that failed is not called again within the same request. At most `86400000` (24 hours). |
| `fallback_on_auth` | `false` | Also move on when the upstream refuses the gateway's own credentials or account: HTTP `401`/`403`, and Google `PERMISSION_DENIED`, `UNAUTHENTICATED`, `FAILED_PRECONDITION` or a `BILLING_DISABLED` reason. Off, such an error fails the request as before. |
| `stream_upstream` | `false` | Serve a **unary** (non-streaming) chat by streaming from the target and assembling the chunks into one ordinary response — content, tool calls, finish reason and usage as the unary call would have returned them; the client sees no difference. See "Streaming from upstream" below. Client streams are unaffected. |
| `stall_timeout_ms` | `60000` | With `stream_upstream`: the longest silence between two pieces of output once the target started answering; a longer one abandons the attempt as a timeout. Must be positive (per target); `0` or unset in the gateway-wide defaults is the built-in 60 s. At most `86400000` (24 hours). |
| `unavailable_initial_ms` | `200` | Gateway-wide only (no per-target override) — see "Target unavailability" below. |
| `unavailable_max_ms` | `25600` | Gateway-wide only — see "Target unavailability" below. |

#### Streaming from upstream

A unary call shows nothing until the whole answer is there, so a model that
hangs cannot be told from one that is slow until `timeout_ms` has run out —
for a local model whose answers take minutes, that budget has to be long,
and a hung model holds every request for all of it. With `stream_upstream`
the gateway asks the target for a stream (with `stream_options.include_usage`)
and watches it arrive:

- `timeout_ms` bounds the wait for the **first output**: the first chunk that
  carries text, thinking (`reasoning_content`) or a tool call. The role chunk
  and empty deltas an upstream sends while it reads a long prompt do not
  count, so a slow prefill is not a stall. Without a budget the provider's
  `UPSTREAM_CHAT_TIMEOUT` bounds that wait, as it would bound the unary call.
- After the first output, a gap longer than `stall_timeout_ms` between two
  pieces of output abandons the attempt. A stall is a timeout: reason
  `timeout` in the `tier attempt failed` log line, counted against the
  breaker and towards the three-in-a-row run that marks the target
  unavailable (see "Target unavailability" below), `504` if no tier answers.
- Once output flows, **nothing bounds the whole answer** except
  `stall_timeout_ms` between two pieces of output: a model that keeps
  producing is never cut off, however long it takes. That is intended — the
  point is to stop waiting on a model that hangs, not on one that is slow.
- Nothing is sent to the client until the stream has ended, so any failure
  on the way — a stall, an error event in the stream, a dropped connection,
  a stream that just stops without `[DONE]` or a finish reason of the
  upstream's own, a chunk of a second choice, an answer with neither text
  nor a tool call (only thinking, or nothing) — falls through to the next
  tier exactly like a failed unary call.
- A stream that reports no usage is billed an estimate rather than zero, and
  a warning is logged: about four characters a token, over the whole request
  (messages, earlier tool calls and the tool schemas) for the prompt and over
  everything the model produced (text, thinking, tool call names and
  arguments) for the completion. A report that counts a total is trusted for
  the prompt side — tokens a total holds beyond its parts are billed as
  completion, as for a unary answer, never with an estimate on top — and
  only a completion reported as `0` although output came is estimated. The
  response carries the same numbers.
- A request whose answer a stream would not carry the same way — one that
  asks for `logprobs` or `top_logprobs` — is served by the plain unary call.
- The response is the assembled one: its `model` is the target's upstream
  model (the client-facing handlers then put the requested alias there, as
  for any unary answer) and its `id` is generated by the gateway, since the
  stream's own id is not kept.
- A breaker probe holds its tier for as long as its attempt runs, renewing
  its lease from admission until the attempt ends, so no second probe is let
  in while an assembled stream keeps going. A replica that dies stops
  renewing, and the lease runs out as before.

While it assembles, the request's running output tokens show in **Live**
(one per chunk of output, thinking included).

For a **client** stream in the OpenAI format (`/v1/chat/completions`), the
gateway forwards the model's thinking as `reasoning_content` deltas, the
field llama.cpp and DeepSeek use. A client that knows it can show it and can
tell a thinking model from a hung one; others ignore it. There thinking
counts as the first output for `timeout_ms`, so a model that is still
thinking when its budget ends is served, not failed over. The Anthropic
format (`/v1/messages`) does not carry thinking: there it is not forwarded
and does not count as the first chunk, so a tier that only thinks past its
`timeout_ms` still falls through. A target with `thinking: "off"` forwards
no thinking text.

Per-target `options` is a free-form JSON object: the keys above are the ones
the gateway reads today, plus one that only makes sense per target and so has
no gateway-wide default:

| Key | Meaning |
|-----|---------|
| `voices` | How this target speaks each canonical voice — the voice identifiers pipelines use (Google voice names in cloud, Piper voice names locally) — as `{"<canonical>": {"voice": "...", "model": "..."}}`: `voice` empty is the canonical voice itself, `model` empty the target's `upstream_model`. Optional `language` (BCP-47) and `gender` (`male`, `female`, `neutral`) describe the canonical voice; on a first-tier target the entries are the voice catalogue [`/v1/audio/capabilities`](api.md) reports, so a local alias lists its Piper voices here. The ledger records the model that actually spoke, so price each one. |
| `default_voices` | The voice for a canonical voice `voices` does not map, keyed by the BCP-47 language it speaks: `{"en": {"voice": "onyx"}, "es": {"voice": "nova", "model": "tts-1"}}`. The language is the request's `language`, else the one the voice's name starts with (`en-US-Neural2-F`, `en_US-lessac-medium`); an exact tag wins over a bare language. A target with **either** map that can place a voice in neither is skipped for it — the next tier speaks instead — while a target with neither sends the voice unchanged. |
| `send_language` | `true` sends an OpenAI-compatible target the speech request's language as a `language` field: the request's `language`, else the one the requested voice's name starts with; nothing when neither names one. For a model that speaks many languages with one voice and must be told which (for example Chatterbox Multilingual behind k8s-llm-router). Off by default: OpenAI's own API has no such field, and other compatible servers may refuse unknown fields. |
| `stream_speech` | `true` passes this target's speech audio to the client as the upstream sends it instead of after the whole clip, when its provider can stream (the OpenAI-compatible kinds; others answer whole). The target's `timeout_ms` then bounds the wait for the first audio, not the whole call; a WAV request's header is checked before anything is sent, so a target that answers something else still falls through to the next tier, but once audio has gone out no other tier can take over and a break ends the reply short (the ledger keeps the error; the text is charged). A streamed clip of up to 16 MiB is stored in the [synthesis cache](#synthesis-cache) like any other. Off by default: the reply is the whole clip, as before. |
| `recognition_models` | The recognition model per language, keyed by BCP-47 tag, for a provider that chooses its model by language (today `google-speech`): `{"en-US": "telephony", "es-ES": "telephony"}`. An exact tag wins over a bare language, so `"en"` covers every English region unless `"en-GB"` is listed too. A language with no entry is recognised with the target's `upstream_model`. The ledger records the model that actually ran, so price each one. |

Any other key is stored and returned untouched. A known key with the wrong
type, a negative `timeout_ms`, a `stall_timeout_ms` that is not positive, a `recognition_models` entry with an empty
language or model or one language listed twice (in any case), a `voices`
entry with an unknown gender, a `default_voices` entry without a voice or
one language listed twice, or a non-object is rejected on save with `400`. For example, a voice alias whose first tier must
answer within two seconds and may fail over on an expired credential:

```json
{"priority": 0, "provider": "vertex", "upstream_model": "gemini-flash",
 "options": {"timeout_ms": 2000, "fallback_on_auth": true}}
```

#### Thinking off (`options.thinking`)

A target's `"thinking": "off"` asks its model not to think: useful where the
first words matter more than deliberation, such as a voice reply. There is no
gateway-wide default; only `"off"` is accepted. The gateway then:

- drops the client's own `reasoning_effort`, `reasoning` and `think` fields
  for that target, so the client never needs to know which tier answers;
- sends the provider kind's lowest-thinking setting instead:

  | Kind | Sent |
  |------|------|
  | `ollama` | `reasoning_effort: "none"` |
  | `vertex` | `reasoning_effort: "minimal"` (Gemini 3 rejects `"none"`) |
  | `openrouter` | `reasoning: {"effort": "none"}` |
  | `xai` | `reasoning_effort: "minimal"` (rejects `"none"`) |
  | any other | nothing — the client's fields are only dropped |

- cuts leading `<think>…</think>` blocks out of the reply text, streamed or
  not, for models that write their thoughts inline anyway. A `<think>` after
  the answer has started is part of the answer and is left alone.

If the upstream still refuses the setting the gateway chose (a `400` naming
the field it set), that is the tier's configuration, not the client's request:
the attempt falls through to the next tier. Without the option, the same refusal
of a client-chosen setting fails the request as before.

```json
{"priority": 0, "provider": "ollama", "upstream_model": "gemma4:12b",
 "options": {"timeout_ms": 3000, "thinking": "off"}}
```

Every failed attempt logs a `tier attempt failed` line with `alias`, `tier`
(the target's configured priority), `provider`, `upstream_model`, `reason` (`timeout`,
`provider_auth`, `model_not_found`, `rate_limited`, `http_<status>`, …),
`latency_ms` and, when the client sent one, `session` (the `X-Session-Id`
request header). The usage ledger records the serving `tier` (again the
configured priority, so it stays meaningful when another tier is disabled),
the number of upstream `attempts` and the client `session` per request.

#### Circuit breaker

A tier that keeps failing can be quarantined so requests stop paying its
timeout. The breaker is keyed by **(alias, tier)** — the tier being the
configured priority — not by provider: the same provider behind another
alias, with its own budgets, is unaffected.

- **Opening.** A tier opens after `failures` consecutive failures, or when
  more than `error_rate` of the requests in the current `window_ms` failed
  once `min_requests` were seen in it. Only failures that say something about
  the tier count: retryable errors, timeouts, model-not-found and (with
  `fallback_on_auth`) auth refusals. A request the tier cannot serve because
  of the request itself — context too long, images or reasoning the model
  does not take, or any error that fails the request outright — is no verdict
  on the tier: it neither counts as a failure nor breaks a run of them, and
  neither does a client hanging up. The error-rate window is fixed, not
  sliding: it starts with the first request after the previous one ran out.
- **Open.** Every request skips the tier at once, without a call.
- **Every tier open.** A request with no tier left does not fail at once: it
  forces the probe (below) of the open tier whose cooldown ends first — the
  lowest priority on a tie — without waiting for that cooldown, so tiers that
  tripped together on a gateway-side blip (network, DNS) do not keep the
  alias down once the providers answer again. Only one probe is out on a tier
  at a time, across all replicas: a request that finds it taken fails fast
  with `503`, and so does one whose forced target is still marked
  unavailable (see below), which spaces forced calls to a dead provider by
  that backoff. A forced probe handed back without a call leaves the tier
  open for the rest of its cooldown.
- **Probe.** When the cooldown runs out exactly one request — across all
  replicas — is let through; a stream counts as answered at its first chunk.
  If the probe's request turns out to be no verdict on the tier, the next
  request probes instead. Success closes the tier; failure re-opens it
  with the cooldown doubled, up to `max_cooldown_ms`. Once the tier has stayed
  closed for `stable_ms`, the next trip starts at `cooldown_ms` again.
- **Release.** `POST /api/admin/aliases/{alias}/tiers/{tier}/release` (or
  **Release** in the console's tier-health view, **Admin → Aliases → Health**)
  closes a tier by hand and forgets its history.

The breaker is **off** unless switched on, so existing aliases see no change.
Switch it on for every tier with the gateway-wide default, or per tier in a
target's options. Every knob below can be set in both places; a tier's own
value wins, then the gateway-wide one, then the built-in default. A tier with
several load-balanced targets resolves key by key: each key comes from the
first of its targets (by provider, then upstream model) that sets it.

| Key (`breaker.*`) | Default | Meaning |
|-------------------|---------|---------|
| `enabled` | `false` | Guard the tier with the breaker. |
| `failures` | `3` | Consecutive failures that open the tier. |
| `error_rate` | `0.5` | Open when more than this fraction of the window's requests failed. |
| `window_ms` | `30000` | Length of the error-rate window. |
| `min_requests` | `5` | Requests the window needs before `error_rate` applies. |
| `cooldown_ms` | `60000` | Cooldown of the first trip. |
| `max_cooldown_ms` | `1800000` | Ceiling the doubling cooldown stops at. |
| `stable_ms` | `600000` | Closed this long, the cooldown resets to `cooldown_ms`. |

```json
{"priority": 0, "provider": "vertex", "upstream_model": "gemini-flash",
 "options": {"timeout_ms": 2000, "breaker": {"enabled": true}}}
```

State is shared by every replica through Redis. If Redis cannot be reached a
replica keeps serving on its own in-memory breaker state and goes back to the
shared state when Redis answers again.

Transitions log `tier breaker opened` (with `reason`: `consecutive_failures`,
`error_rate` or `probe_failed`, `cooldown_ms` and `open_until`), `tier breaker
probe` and `tier breaker closed` (with `via`: `probe` or `manual`). Metrics:

| Metric | Labels | Meaning |
|--------|--------|---------|
| `airllm_breaker_state` | `alias`, `tier` | `0` closed, `1` open, `2` half-open (probing); read from the shared state at scrape time, for the tiers this replica has served since it started. |
| `airllm_breaker_transitions_total` | `alias`, `tier`, `to` | State changes, counted once by the replica that made them. |
| `airllm_breaker_forced_probes_total` | `alias`, `tier` | Probes forced into an open tier before its cooldown ran out because every tier of the alias was open. Also logged as `tier breaker forced probe`. |
| `airllm_tier_fallbacks_total` | `alias`, `from_tier`, `to_tier`, `reason` | Requests that moved past `from_tier`, served in the end by `to_tier` (`none` if nothing served them); `reason` is a failure reason, `quarantined` or `unavailable`. |
| `airllm_tier_outcomes_total` | `alias`, `tier`, `outcome` | Attempts per tier: `success`, `failure`, `request_error` (failed because of the request, no verdict on the tier) `quarantined` (skipped while open) or `unavailable` (skipped while its provider and model are marked down). |
| `airllm_tier_attempt_duration_seconds` | `alias`, `tier`, `outcome` | Histogram of the time from an attempt's start to its verdict — for a stream, its first chunk, not its end. Same outcomes as above except `quarantined` and `unavailable`, which make no call. |

#### Target unavailability (`Retry-After`)

A second, simpler mechanism alongside the circuit breaker above, for the
same "stop hammering a target that just failed" problem from a different
angle. Where the breaker is per **(alias, tier)** and off unless switched
on, this one is keyed by **(provider, upstream model)** directly and always
on: a target's health is a fact about the vendor and model, not about any
one alias's fallback chain, so a failure discovered via one alias
immediately protects every other alias whose own tiers happen to resolve
to the exact same target.

A tier-attributable failure (the same ones the breaker counts — see "Only
failures that say something about the tier count" above) marks its
`(provider, upstream_model)` unavailable. A timeout — a target that ran
past its `timeout_ms` or, without one, past `UPSTREAM_CHAT_TIMEOUT`, or a
`stream_upstream` target that stalled past its `stall_timeout_ms` — is
treated as slow rather than down: it logs `tier attempt failed` with reason
`timeout`, counts against the breaker and moves the request on to the next
tier, but marks the target only when it is the **third timeout in a row**
for that `(provider, upstream_model)`, counted across every alias and
replica. Any answer from the target in between — a success, an error the
request itself caused, or any other failure (which marks it at once) —
starts the count again; while the run goes on, each further timeout marks
it again. A run is forgotten 25 hours after its last timeout. One slow
request therefore never takes a target out of rotation, but one that hangs
on every call does, breaker or no breaker. The reset is best effort: it is
written after the answer, off the response path, so a success that races
a third timeout on another replica may still leave the target marked
briefly, and while Redis is unreachable each replica counts on its own.
The rest of that request is
unaffected — it still tries every other target as normal — but the next
request that resolves to that exact target skips it without a call, until
the mark expires. There is no separate background prober: the next real
request past the mark IS the retry, and if it fails too, it falls through
to the next tier exactly like any other failed attempt, invisibly to
whoever is waiting on it.

How long a mark lasts:

- **The upstream sent a `Retry-After` header** (seconds, or an HTTP-date,
  per RFC 9110 §10.2.3) on the failing response: honored exactly, never
  clamped by the defaults below — the vendor's own statement of when it
  expects to be ready again is not second-guessed.
- **No `Retry-After`:** the gateway-wide `unavailable_initial_ms` /
  `unavailable_max_ms` from the failover policy table above. The first
  mark against a target uses `unavailable_initial_ms`; each further mark
  against the SAME target (its previous mark having already expired)
  doubles from the last one, capped at `unavailable_max_ms`. A target that
  goes on to succeed resets this memory (best effort, as above), so its
  next failure (if any) starts again at `unavailable_initial_ms` rather
  than wherever the doubling had climbed to.

State is shared by every replica through Redis, the same as the breaker;
Redis unreachable fails open (nothing is treated as unavailable, same as
before this existed) rather than blocking traffic.

Logs `target marked unavailable` with `provider`, `upstream_model`,
`duration_ms` and `source` (`retry_after`, `default_backoff`, or
`consecutive_timeouts` for a mark after a run of timeouts). A skipped
attempt counts in the `tier attempt failed` / fallback bookkeeping with
reason `unavailable`, the same as a `quarantined` breaker skip. A request
whose every target is marked unavailable fails with `503`, as when every tier
is quarantined.

#### Cost/availability-aware ordering (lcr)

A third within-tier ordering strategy, alongside `round_robin` and
`least_busy`: order a tier's targets by price and/or a live measured
availability signal, the way a telecom least-cost-routing engine picks the
cheapest carrier among those that clear a quality bar. It only decides the
order candidates within a tier are tried in — the circuit breaker and target
unavailability above still decide whether a target is tried at all.

`lcr_mode=price` sorts candidates cheapest first, by a price proxy (input +
output rate per 1M tokens) from the pricing table; a target with no price on
record sorts last, never first, so an unpriced target never wins traffic by
looking free. `lcr_mode=availability` sorts candidates by a live EWMA
success rate, highest first: a target with no history yet starts at `1.0`
(cold start), competitive from its first request, and that history expires
after a while so a target that failed once gets another chance to prove it
recovered. `lcr_mode=both` is a threshold gate, not a weighted blend:
targets at or above `lcr_min_availability` sort before those below it, and
price decides ties within each group.

| Alias field | Default | Meaning |
|-------------|---------|---------|
| `lcr_mode` | `price` | Only read when `strategy=lcr`. `price` (cheapest first), `availability` (highest live EWMA success rate first), or `both` (targets below `lcr_min_availability` sort last; price decides within each group). |
| `lcr_min_availability` | `0.5` | Only read when `strategy=lcr` and `lcr_mode=both`. Range `[0, 1]`. |

`strategy` is set per alias, so it applies to every tier of that alias — but
a tier with a single target has nothing to reorder, so one alias can freely
mix a tier with one pinned target and a tier of several `lcr`-ranked
targets. Two configurations this is meant to support cleanly:

- **A voice alias** (STT/TTS): tier 0 is the local provider alone, sized by
  its own `max_concurrency`; tier 1, the fallback, is the remote providers
  with `strategy=lcr`. When the local tier's concurrency is exhausted, the
  request falls through to tier 1's LCR-ordered remote candidates exactly as
  any busy target falls through today — local-first for latency and cost,
  with LCR-ranked remote providers as the overflow or outage fallback.
- **A chat alias**: tier 0 is several remote providers with `strategy=lcr`
  ranking them; the last tier is the local model alone, a safety net tried
  only once every remote tier has failed. Remote-first for quality and cost
  via LCR, with the local model as the always-available floor.

Both are pure configuration — tier composition plus the existing
`max_concurrency` cap — once the alias itself sets `strategy=lcr`; no
additional mechanism is needed beyond the ordering rule above.

#### Call affinity

A client that ties its requests together with the `X-Session-Id` header — a
voice agent sending the call's id on every turn — can be kept on the tier that
took over when the primary failed, so the call does not switch voice again
when the primary recovers.

Once a request of a session is served by any tier after the alias's first, the
gateway pins the session to that tier (the configured priority) in Redis. The
session's later requests start at the pinned tier: earlier tiers are not
tried, even after they recover or their breaker closes. A pinned tier that
fails still falls through to the next one, and the pin moves forward with it;
it never moves back. Every request the pinned tier serves renews the pin, which
expires `session_affinity_ttl_s` after the session's last such request. A new
session starts at the first tier. A pin to a tier the alias no longer has —
it and every later tier were removed or disabled — is dropped, and the
session starts over at the first tier.

Affinity is set per alias, and off by default: without it, or for a request
without the header, routing is exactly as before. It applies to chat (unary
and streamed, both ingress protocols), transcription and speech.

| Alias field | Default | Meaning |
|-------------|---------|---------|
| `session_affinity` | `false` | Pin sessions to the fallback tier that served them. |
| `session_affinity_ttl_s` | `0` | Pin lifetime after the session's last request on the pinned tier; `0` is 4 hours, at most 604800 (one week). |

Pins are shared by every replica through Redis (key
`air:affinity:<alias>:<sha256 of the session>`). Each replica also keeps
the pins it wrote itself, so its sessions stay pinned through a Redis outage.
A session moving to a new tier logs `session pinned to tier` with `alias`,
`session`, `tier` and `ttl_s`. Every request of a call can be listed from the
usage ledger:

```sql
SELECT ts, alias, tier, attempts, provider_name, status
FROM usage_ledger WHERE session = 'call-42' ORDER BY ts;
```

### Synthesis cache

A voice agent says the same phrases over and over — a greeting, "one moment,
please", a goodbye. An alias with the synthesis cache answers a speech request
it has answered before from the clip it kept, without calling a provider.

A clip is kept per **voice that actually spoke it**: its key is the alias, the
provider that served the request, the voice and model that provider was sent
after the target's [`voices` / `default_voices`](#failover-policy-getput-apiadminfailover)
mapping, the request's `language`, the `response_format` and the text. The
cache is asked once the attempt loop has picked a tier, inside that tier's
attempt, so it only ever offers the clip that tier rendered — and a tier the
loop passes over (busy at its `max_concurrency`, or failing) does not serve
its clips either:

- While the primary tier is out, the backup voice renders a phrase once and
  serves it from the cache after that. Those clips are kept under the backup
  provider and are never served for the primary.
- When the primary comes back, the clips it rendered before the outage are
  still there and are hits again at once.
- Editing a voice mapping changes the key of the voices it touches, so their
  old clips stop matching by themselves and expire; every other voice keeps
  its clips.

A hit answers like the provider would have — the same audio, content type and
sample rate — and costs nothing: the ledger row has `cached = true`,
`cost_usd = 0`, the provider and model that rendered the clip, and an
`attempts` count of only the tiers that failed before it (so a plain hit is
`0`). On an alias with `expose_backend_headers`, its `X-Backend-Model` header
is the display label the rendering target had when it made the clip, kept
with the clip — renaming a label does not relabel clips already cached, and a
clip cached before the gateway kept labels (before `v0.1.82`) is served with
no header. Its characters still count against the key's `tts_chars` limit, which
exists to stop a runaway client. The `request completed` log line of every
answered speech request on such an alias carries `cache` (`hit`, `miss`, or
`error` when the cache could not be read), and `airllm_synthesis_cache_total`
counts the same outcomes per alias and serving provider — so during an outage
the backup provider's hits show apart from the primary's. A request every
tier failed has no outcome.

| Alias field | Default | Meaning |
|-------------|---------|---------|
| `synthesis_cache` | `false` | Answer repeated speech requests from the cache. |
| `synthesis_cache_ttl_s` | `0` | How long a clip is kept after it was rendered; `0` is 7 days, at most 2592000 (30 days). |

Clips live in Redis, shared by every replica, under
`air:tts:<alias>:<sha256 of the rest of the key>` — so one alias's clips can
be listed or dropped with `SCAN … MATCH air:tts:<alias>:*`. A clip over
4 MiB is served but not kept. The cache is best-effort: when Redis cannot be
read the request goes to the provider (outcome `error`), and the gateway leaves
Redis alone for five seconds before trying it again, so an outage costs a
speech request at most one short timeout per interval.

### Context window

`GET /v1/models` publishes each alias's context window, in tokens, as
`context_length` (the field OpenRouter uses), so a client such as a coding
agent can trim a long task to fit. The alias field `context_window` sets it
("Context window, tokens" in the alias editor, which also takes `128k`). Left
at `0`, the gateway asks the upstreams of the alias's targets and publishes
the smallest window any of them reports, since any tier may serve a request:

- the model list entry: `context_length` or `top_provider.context_length`
  (OpenRouter), `max_input_tokens` (LiteLLM), `max_model_len` (vLLM),
  `meta.n_ctx` (llama.cpp: the window a slot is loaded with, not the one the
  model was trained with);
- otherwise llama.cpp's `/props?model=<model>`, beside the OpenAI routes
  (the base URL with its trailing `/v1` removed, on the same origin; a
  redirect is not followed, so the key goes nowhere else), which a router
  serving several models answers per model.

Each provider's model list is fetched once for all its models (every page).
A reported window is reused for 10 minutes, a target that did not say is
asked again after a minute, and editing providers drops what was learned. At
most 8 upstream calls run at once across the gateway, each for up to 10
seconds (a target may take two: the model list, then `/props`), and
`/v1/models` waits for them at most 3 seconds: an alias with a target still
unanswered then publishes no window this time (that target might have been
smaller), and a call still running fills the cache for the next request. With neither a setting nor an
answer the field is left out. A save that leaves `context_window` out keeps
the stored value; `0` hands it back to the upstreams.

| Alias field | Default | Meaning |
|-------------|---------|---------|
| `context_window` | `0` | Context window published in `/v1/models`, in tokens; `0` asks the upstreams. At most 100000000. |

## Provider kinds

Providers live in the `providers` table and are edited from the admin console
(**Admin → Providers**) or `PUT /api/admin/providers/{name}`. A provider row is
a **kind** (which client speaks to it), an **address**, a **credential**, and —
for kinds that need more than a URL — a structured **configuration**. Saving
one rebuilds the registry immediately; no restart.

`openai`, `openrouter`, `xai`, `groq`, `ollama` and `muse` are one
OpenAI-compatible HTTP client pointed at different addresses,
authenticating with `Authorization: Bearer <api_key>`; an explicit
`base_url` always overrides the default below. The other five are each
their own thing: `mock` answers in-process, `anthropic` has no client yet,
and `vertex`, `google-speech` and `google-tts` are described in full further
down.

| Kind | Default address | Credential |
|------|-----------------|------------|
| `mock` | in-process, no network | none — always registered, even with no row |
| `openai` | `https://api.openai.com/v1` | `api_key` |
| `openrouter` | `https://openrouter.ai/api/v1` | `api_key` |
| `xai` | `https://api.x.ai/v1` | `api_key` |
| `groq` | `https://api.groq.com/openai/v1` | `api_key` |
| `ollama` | `http://localhost:11434/v1` | none — leave it blank and point `base_url` at the host running the daemon |
| `muse` | `https://api.meta.ai/v1` | `api_key` — Meta Model API (Muse Spark); also exposes an Anthropic-shaped `/v1/messages` surface this codebase doesn't use, since every kind here speaks OpenAI wire format upstream regardless |
| `anthropic` | — | **no client yet**: a row of this kind is skipped when the registry is built, with a warning. To reach Anthropic today, add an `openai` provider with base URL `https://api.anthropic.com/v1` (Anthropic's OpenAI compatibility layer; its model list works too). Unrelated to the Anthropic-shaped `/v1/messages` *ingress*, which works with any kind. |
| `vertex` | assembled from its configuration — see below | a short-lived OAuth2 access token, consulted per request and refreshed when it expires |
| `google-speech` | assembled from its configuration — see below | the same short-lived token as `vertex` |
| `google-tts` | assembled from its configuration — see below | the same short-lived token as `vertex` |

Two things about the compatible kinds are worth knowing. They structurally
expose the audio endpoints whether or not the vendor implements them, so an
audio alias pointed at a chat-only vendor fails at request time rather than on
save. And their credential is captured once when the registry is built, which
is exactly why Vertex — whose token expires — is a separate kind.

A credential is sealed with `AIRLLM_MASTER_KEY` before it is stored and is
never returned by the admin API: `GET /api/admin/providers` reports only
`has_credential`. Saving with a blank credential keeps the stored one.

Importing prices (`POST /api/admin/pricing/import/{provider}`) reads the kind's
own `/models` catalogue. Every compatible kind accepts the call, but in
practice only OpenRouter publishes prices there, so the others import nothing.
`vertex`, `google-speech` and `google-tts` do not implement the interface at all and answer
`unsupported: true` — see their pricing notes below. A catalogue publishes flat
rates only, so an import leaves any hand-entered long-prompt tier on the row
alone rather than flattening it.

### Long-prompt price tiers

Some vendors charge a second, higher pair of rates once the prompt crosses a
context threshold. Gemini 2.5 Pro is $1.25 / $10.00 per 1M tokens up to 200 000
prompt tokens and $2.50 / $15.00 above it — exactly double, input and output
both. A `tokens` price row carries that on itself, under **Admin → Pricing**:

- **Long-prompt threshold** — the prompt-token count the vendor's higher rates
  start above. `0` means the model has no tier, which is the default and what
  every existing row reads.
- **Input / Output $ / 1M above the threshold** — the second pair of rates.

Three things about how it prices, all of them the vendor's arithmetic rather
than a choice made here:

- The threshold is read off the **prompt** count, and it reprices the **whole
  call** — the output of a long prompt is billed at the high output rate too.
  It is not a blended rate applied only to the tokens past the breakpoint.
- The breakpoint itself is still the low rate, matching the vendor's "up to N
  tokens" wording; only a strictly larger prompt crosses over.
- Cost feeds the rolling `cost_usd` cap on the key from the same figure, so a
  long prompt counts against the cap at what it actually cost. Before this
  existed the cap let through twice the spend on a tiered model.

The tier belongs to the row the lookup picked, so a provider-specific row is
not lent the wildcard row's threshold. A threshold with either above-rate left
at zero is refused when you save it — it would price a long prompt at nothing,
which is worse than the flat rate it replaced — and a threshold cannot be set
on an `audio_second` or `text_char` row, which are not priced by prompt tokens
at all.

### Vertex AI (`vertex`)

Google Vertex AI, reached over its OpenAI-compatible chat surface. It declares
chat, streaming and model listing only — deliberately no audio, so an audio
alias cannot resolve here.

**Configuration — two keys.** Both live in the provider's `config` object; the
console renders them as *Cloud project* and *Location*.

| Key | Required | Meaning |
|-----|----------|---------|
| `project` | yes, unless `base_url` is set | The Google Cloud project billed for the call |
| `location` | no — defaults to `global` | The Vertex location serving the request, e.g. `us-central1` |

They are stored structured rather than folded into a URL because an assembled
endpoint cannot be taken apart again, and because an operator entering them
separately cannot spell the project differently in two places. A save with
neither `project` nor `base_url` is rejected on the spot, rather than becoming
a failed request hours later.

**Address — the host rule.** The endpoint is assembled as:

```
https://<host>/v1/projects/<project>/locations/<location>/endpoints/openapi
```

`global` uses the unprefixed host `aiplatform.googleapis.com`; **every other
location prefixes its own name**, so `us-central1` is served by
`us-central1-aiplatform.googleapis.com`. An explicit `base_url` overrides the
whole assembly and is used verbatim — which is what makes the provider testable
against a local stub, and what covers a proxy or an endpoint pinned to another
API version.

**Model names carry a publisher prefix.** Vertex addresses models as
`publisher/model`, so an alias target reads `google/gemini-2.5-pro`. A bare
`gemini-2.5-pro` is accepted and qualified with `google/` on the way out, as a
defence against an easy slip — but see the pricing note below before relying on
that. The alias editor's dropdown offers a **curated** list of Gemini ids, not a
live catalogue: the compatibility surface publishes no model list, so a model
missing from the dropdown can still be typed in by hand.

**Credential — federated identity, or an explicit key.**

- **Leave it blank** and the gateway authenticates with the ambient Google
  application default credentials: the pod's own federated identity in the
  cluster, your own `gcloud` credentials on a laptop. Nothing long-lived is
  stored anywhere, and this is the intended configuration in the cluster — the
  Helm chart projects that identity into the pod, off by default, under
  [Operations → Google Workload Identity Federation](operations.md#google-workload-identity-federation).
- **Paste a service-account JSON key** where no federated identity exists — on a
  plain VM, say. It is sealed at rest like any other credential. The console
  gives it a field of its own; the API-key field is not used by this kind.

A blank credential on a save *keeps* whatever is stored, so an unrelated edit
never removes a key. To return a provider that has been given an explicit key to
federated identity, open it in the console, tick **Remove the stored
credential** — offered only while one is stored — and save. The provider list
then reads `federated` again, and the next request authenticates as the pod's
own identity; the registry rebuilt by that save resolves a fresh ambient token
source rather than reusing the one minted from the removed key. Over the admin
API, the same is a `PUT` with `"clear_credential": true` (see
[API → Provider fields](api.md#provider-fields)).

Credential bytes that do not resolve **disable that provider**, loudly, with an
error in the log — never a silent fall back to the ambient identity, which
would run the gateway as a different principal than you configured. A provider
disabled this way never stops the gateway from starting, and the others keep
serving.

**A correct Vertex provider shows no stored credential.** Its credential column
in the provider list reads `federated`, not `none`: with federated identity
there is deliberately nothing to store, so a blank there is the healthy state
rather than a missing key.

**Prices are entered by hand, spelled the way the alias target is.** Google
publishes no machine-readable price list for these models, so importing prices
for a `vertex` provider is unsupported by design — it answers `unsupported:
true` instead of importing nothing while looking like it worked. Add the rows
under **Admin → Pricing**, and spell each model exactly as the alias target
spells it: cost is looked up by the target's `upstream_model` string, before
the publisher prefix is normalised for the wire. A target spelled
`gemini-2.5-pro` and priced as `google/gemini-2.5-pro` therefore costs nothing.
Spelling both with the prefix is the convention. Pro charges more above 200 000
prompt tokens, which the row expresses as a
[long-prompt tier](#long-prompt-price-tiers). The rates for every id the curated
list offers, and why each is or is not offered, are listed under
[Operations → Vertex AI prices](operations.md#vertex-ai-prices).

**Thinking tokens are billed and are now counted.** Gemini 2.5 models think by
default, Google bills the thinking at the output rate, and its
OpenAI-compatible surface reports it nowhere except inside `total_tokens`. The
gateway folds that difference into the completion count on decode, so cost and
the rolling per-key caps see it; the thinking share is recorded separately —
see [Operations → Reasoning tokens](operations.md#reasoning-tokens). Two
practical consequences: a Vertex tier costs meaningfully more per request than
its unit price suggests, and a small `max_tokens` can be spent entirely on
thinking before any text is produced.

### Google Speech (`google-speech`)

Google Cloud Speech-to-Text, reached over its native v2 REST API — it has no
OpenAI-shaped surface. It declares transcription and a curated model list
only: it cannot synthesize, and chat on it fails as a configuration mistake.
A transcription alias can put it in any tier, ahead of or behind the
OpenAI-compatible recognisers, and failover between them works with the same
request.

**Configuration** is the same `config` object as `vertex`, with one
difference:

| Key | Required | Meaning |
|-----|----------|---------|
| `project` | **yes**, even with `base_url` | The project recognising and billed. It is part of every request's path, and it is sent as the quota project (`X-Goog-User-Project`), so recognition is billed there whatever project the identity belongs to — the identity needs `roles/serviceusage.serviceUsageConsumer` on it, besides `roles/speech.client`. |
| `location` | no — defaults to `global` | The recognition location. `global` uses `speech.googleapis.com`; any other location its own host, e.g. `eu-speech.googleapis.com`. |

Each request goes to `<host>/v2/projects/<project>/locations/<location>/recognizers/_:recognize`,
the project's default recognizer, so nothing has to be created on the Google
side. An explicit `base_url` replaces the host — what makes the provider
testable against a stub.

**Credential** works exactly as for `vertex`: blank for the pod's federated
identity, or a service-account JSON key; credential bytes that do not resolve
disable the provider, never fall back to the ambient identity.

**What a request becomes:**

- **Language.** Google wants a locale, so a bare language gets its usual
  region (`uk` → `uk-UA`, `en` → `en-US`, `zh` → `cmn-Hans-CN`, `ar` →
  `ar-EG`); a request with none is recognised as `en-US`. Alternative languages follow the primary
  in the same list, up to Google's four in all.
- **Model.** The target's `recognition_models` entry for the primary language
  — matched against Google's locale first, then against the language as the
  client sent it, so a `"zh"` entry still applies — else the target's
  `upstream_model` (see [Failover policy](#failover-policy-getput-apiadminfailover)).
  The alias editor offers `chirp_3`, `long`, `short`, `telephony` and
  `telephony_short`; any other model can be typed in.
- **Audio** is sent as is, and Google reads the format from its header — send
  WAV, FLAC or MP3, not raw PCM.
- **Punctuation** is requested. Some model and language pairs refuse it with a
  `400`; the gateway then retries once without it and remembers the pair, so
  those transcripts come back unpunctuated instead of failing.

**What comes back:** the results' transcripts joined, the language Google
detected, the mean of the confidences it reported, and its **billed** duration
— which is what prices the request and counts against `audio_seconds` caps.
Should a reply carry no billed duration, a WAV upload is metered by its own
length, rounded up to the second as Google bills, rather than going free.

**Prices are entered by hand**, one `audio_second` row per model an alias can
run, under the provider's name; see
[Operations → Google Speech-to-Text prices](operations.md#google-speech-to-text-prices).

### Google Text-to-Speech (`google-tts`)

Google Cloud Text-to-Speech, reached over its native v1 REST API. It
synthesizes and lists its voices, nothing else: chat on it fails as a
configuration mistake. A synthesis alias can put it in any tier, and failover
to and from the OpenAI-compatible speech routes works with the same request.

**Configuration** is the same `config` object as `google-speech`: `project`
is **required** — it is sent as the quota project (`X-Goog-User-Project`), so
the identity needs `roles/serviceusage.serviceUsageConsumer` on it —
and `location` defaults to `global` (`texttospeech.googleapis.com`; any other
location its own host, e.g. `eu-texttospeech.googleapis.com`). An explicit
`base_url` replaces the host. The **credential** works exactly as for
`vertex`.

**What a request becomes:** `POST <host>/v1/text:synthesize` with the voice
name and the language it starts with (Google wants both; a name without one
takes the request's `language` in Google's locale form, else `en-US`).
`response_format` `wav` (the default) asks for `LINEAR16`, which Google
returns as a WAV at the voice's natural rate; `mp3` and `opus` are also
accepted, anything else is refused. A voice name Google does not know is
passed over for the next tier, like any target that cannot speak the voice.

**Model.** Google bills by voice family, not by a model in the request, so
the ledger records the family the voice name carries — `en-US-Chirp3-HD-Charon`
is `chirp3-hd`, `en-US-Neural2-F` is `neural2` — and the target's
`upstream_model` (or a `voices` entry's `model`) only for a name without
one; nothing but the voice name is sent to Google. The alias editor offers the
families `chirp3-hd`, `chirp-hd`, `neural2`, `polyglot`, `standard`, `studio`
and `wavenet` as models.

**Voices.** `GET <host>/v1/voices` is the catalogue `/v1/audio/capabilities`
reports for an alias whose first tier is this provider and lists no `voices`
of its own; it is fetched at most every six hours.

**Prices are entered by hand**, one `text_char` row per voice family an alias
can speak, under the provider's name; see
[Operations → Google Text-to-Speech prices](operations.md#google-text-to-speech-prices).

## Per-role policy

Roles (`airllm_admin`, `airllm_user`, `airllm_auditor`) carry a policy that is
snapshotted onto each API key at issue time (`GET/PUT /api/admin/roles`):

- `allowed_models` — list of permitted aliases; `*` means all.
- `allow_passthrough` — whether explicit `provider/model` passthrough is allowed.
- `limits` — rolling-window caps, shaped as `{ "tokens": {"24h": 200000}, "cost_usd": {"7d": 5} }`.
  Windows are `5h`, `24h`, `7d`; dimensions are `tokens`, `cost_usd`, and (for
  batch audio) `audio_seconds` and `tts_chars`.

Snapshots are rebuilt automatically — in the same transaction — when a role
policy or a user's role list changes, and on every OIDC login; existing keys
pick up policy edits immediately, no re-issue needed.

See the [API reference](api.md) for request/response shapes.

## Per-user budgets and groups

An admin can cap what one **user** spends, across all of that user's API keys,
per calendar day, ISO week and month, in tokens and in dollars
(`PUT /api/admin/users/{id}` with `budgets`):

```json
{"tokens": {"day": 0, "week": 2000000, "month": 0}, "cost_usd": {"day": 5, "week": 0, "month": 50}}
```

A missing key or `0` is no cap. Tokens are prompt plus completion tokens, the
same count the role limits use; cost is the ledger's cost. Periods follow
`LIMITS_TZ` (default UTC). A request from a user who has reached a cap is
refused with `429` in the protocol's error shape, e.g. `monthly cost budget
$50.00 reached; resets 2026-12-01 00:00 UTC`. Usage is known only once a
response finishes, so the request that crosses a cap is served and the next
one is refused. The budget is checked before the role limits above; both
apply, so the stricter wins. An edit applies at once on the replica that saved
it and within `CONFIG_REFRESH_INTERVAL` (default 10 s) on the others — keys
need no re-issue. A key without an owner has no budget, and the second-pass
job is not counted.

Usage is counted in Redis in one hash per user and period,
`air:ub:<user id>:<period>` (e.g. `2026-11-24`, `2026-W48`, `2026-11`) with
fields `tok` and `cost`, kept until a day after the period ends. The hash is a
cache of the usage ledger: settled requests add to it, and every 10 minutes
(a marker `air:ub:<user id>:fresh:<period>` expiring) a background refresh
re-derives it from the ledger while checks keep enforcing the current values
without waiting. A refresh never lowers a counter — it stores the larger of
the counter and the ledger sum — so a request that settles during it is not
lost. A failed Redis write or a dropped ledger row can leave a counter low by
that request; **an under-count lasts at most about 10 minutes**, until the
next refresh. A request counted twice (by the refresh's ledger read and by
its own increment) stays over-counted until the period ends, erring on the
side of refusing. When there is no hash at all (first use, or Redis lost it),
the check builds it from the ledger; checks on other replicas wait up to 2 s
for that, then read the ledger themselves. Building and refreshing run on one
replica at a time per user and period (lock `air:ub:<user id>:lock:<period>`).
A failed refresh is retried after 30 s. Losing Redis's data loses nothing.
If Redis cannot be reached, or a user has no hash and the ledger cannot be
read, the request is let through and the error is logged. A request's ledger row and its counters use the same settle
timestamp, so both put it in the same day, week and month.

**Groups** (`/api/admin/groups`) label users for reporting — "developers",
"finance" — and carry no budget. A user is in at most one group; deleting a
group leaves its members ungrouped, as are users created by an OIDC login.
`GET /api/admin/usage/groups` reports the current day, week or month per group
and per user, attributing usage to each user's current group; users without
one, and usage of deleted users, are reported as `Ungrouped`. Each replica
reuses that report, and the spend in the admin users list, for up to 15 s
(forgotten on any admin save), so consoles polling them do not each scan the
ledger; new usage shows within that time.

## Kubernetes (Helm chart)

On kubernetes the env vars above are supplied by the Helm chart
(`deploy/helm/airllm`) rather than set by hand: non-secret config comes from a
`ConfigMap` (chart `config.*` values) and sensitive values are read from an
**existing Secret** you create out-of-band (`existingSecret`). The Secret keys map
to env vars as:

| Secret key | Env var | Required |
|------------|---------|----------|
| `database-url` | `DATABASE_URL` | yes |
| `redis-url` | `REDIS_URL` | yes |
| `master-key` | `AIRLLM_MASTER_KEY` | yes |
| `session-key` | `AIRLLM_SESSION_KEY` | yes |
| `oidc-client-secret` | `OIDC_CLIENT_SECRET` | when `config.authMode=oidc` |
| `admin-password` | `AIRLLM_ADMIN_PASSWORD` | optional (else generated on first boot) |

See [Operations → Kubernetes (Helm chart)](operations.md#kubernetes-helm-chart)
for install, autoscaling (`app` HPA; `dlpBert.autoscaling.kind` = hpa/keda/none),
observability toggles, and ArgoCD.
