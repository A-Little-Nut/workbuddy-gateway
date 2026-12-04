# Rewrite specification

This repository is a from-scratch rewrite, not a copy of the previous
`workbuddy2api` tree. The goal is the same job — CodeBuddy accounts behind an
OpenAI-compatible endpoint — with the admin UI in the same binary, a smaller
surface, and a JavaScript task runtime instead of Python scripts.

## Decisions

| Topic | Decision |
|---|---|
| Governance | single admin password (`ui.password_hash`, PBKDF2-SHA256), HMAC-signed cookie, 12 h rolling |
| Frontend | server-rendered `templ` + Datastar (SSE), vendored Franken UI assets embedded in the binary; `templ generate` is committed, so no Node and no runtime build step |
| Control plane | UI and CLI only. No public `/admin/*` JSON API. Actions call the pool in-process |
| JS runtime | `github.com/dop251/goja` (pure Go, no cgo). Scripts live in `tasks/*.js` |
| Go | 1.27.4 |
| Dependencies | stdlib first; goja is the only non-stdlib runtime dependency in scope |

## Layout

```
cmd/wb2api            entrypoint, subcommands (serve, hash-password)
internal/config       schema, defaults, validation, password hashing
internal/auth         account credentials and auths/ IO
internal/pool         account pool: selection, cooldown, disable, persistence
internal/upstream     CodeBuddy HTTP: chat, billing, check-in, error classes
internal/httpapi      /v1 data plane and /healthz
internal/webui        /ui pages, forms, sessions, embedded assets
internal/taskjs       goja runtime and host bindings
tasks/                JavaScript task scripts
docs/                 this spec and operations notes
```

Packages depend downward only: `httpapi`/`webui` → `pool` → `auth`, and
`pool` → `upstream` for account-scoped calls. No package imports `webui`.

## Compatibility

- `auths/*.json` from the previous gateway must load unchanged (unknown fields
  ignored, missing fields defaulted). Adding an account is writing one file;
  the pool watches the directory and picks it up without a restart.
- `config.json` is a new, smaller schema. Migration notes live in
  `docs/MIGRATION.md` (phase 4).

## Milestones

Status: M0–M4 landed. Remaining known gaps are listed under "Known gaps".

### M0 — skeleton (done when this lands)

- Config: load, defaults, validation, `hash-password` subcommand.
- Auth: read/write `auths/*.json`, realm handling.
- Pool: entries, weighted selection, cooldown, manual disable, JSON state file,
  directory watch.
- HTTP: `/healthz`, `/v1/models` (static list), `/ui` read-only account table.
- Task runtime: goja host bindings (`http`, `log`, `sleep`), one reference task,
  test with a fake upstream.
- `go build ./...`, `go test ./...`, `go vet ./...` clean.

### M1 — upstream protocol — done

- Chat client: headers, payload rewrite, gzip, HTTP/2, timeouts.
- SSE relay: frame whitelist, `[DONE]` detection, truncation signal.
- Error classification driving cooldowns (429/402/404/403/WAF/model-level).
- `/v1/chat/completions` streaming and non-streaming.
- Model list sourced from upstream instead of config.

### M2 — web UI actions — done

- Sign-in/sign-out, CSRF, session cookies.
- Disable/enable/revive, clear cooldown, refresh credits (single + all).
- Account sign-in (device code) with Datastar interval polling.

### M3 — tasks — done (check-in and keep-alive; activity report pending)

- Port check-in, activity report, token keep-alive to `tasks/*.js`.
- Scheduler with per-task hours and jitter.

### M4 — operations — done

- Dockerfile, CI, `docs/MIGRATION.md`, `CHANGELOG.md`.

## Non-goals

- Multi-user accounts, quotas, key distribution, billing — new-api owns those.
  The gateway does record the usage the upstream declares, but only to render
  its own admin page: no stats API, no per-caller accounting.
- Protocol conversion (Anthropic/Gemini). One protocol in, one protocol out.
- Python compatibility. Scripts are JavaScript from M3 onwards.

## Usage accounting

The upstream reports a `usage` object on every response that carries more than
the OpenAI fields: `credit` (the charge for that one request) plus
`prompt_cache_hit_tokens`, `prompt_cache_miss_tokens` and
`prompt_cache_write_tokens`. `credit` is the only figure that can be attributed
to a model — the billing endpoint returns balance snapshots, and a delta between
two snapshots cannot say which model spent it.

- `upstream.Usage` reads one usage object; `upstream.StreamObserved` relays a
  stream byte-for-byte and reports the usage once the stream ends;
  `upstream.UsageFromResponse` does the same for an aggregated response. Only
  the upstream's numbers are used — no token estimation, no local pricing.
- `httpapi` files one observation per served request: the model comes from the
  request body (the name the client asked for, not the one the upstream echoes),
  the account from the pool pick. A failed write is logged as `WARN: [usage]`
  and never fails the request.
- `store.RecordUsage` aggregates into day × model × account buckets, keeps 30
  local days, and debounces `usage.json` writes to at most one per 30 seconds;
  `FlushUsage` covers shutdown, so an unclean kill can lose at most one interval.
- A missing `credit` field is an unobserved charge, never zero: such a request is
  counted and shown separately. A client that disconnects early may never receive
  the final usage frame, and that request then has no observation at all.
- The credits page renders model totals for today / 7 days / 30 days and a
  per-account breakdown for one model. Balance KPIs and the ledger stay sampled
  and keep their own wording.

## Tuning surface

Six behaviours are configurable and enforced in-process. Each defaults to
"changes nothing", so an existing config keeps its current behaviour:

- `rate_limit` — a token bucket per caller (the API key) on `/v1`, answering
  `429 rate_limit_exceeded` with `Retry-After`. Disabled by default.
- `prompt` — system-message rewrite, see Known gaps.
- `pool.session_affinity` + `pool.affinity_ttl` — a conversation stays on the
  account that served it while that account is healthy, so the upstream keeps
  one context instead of interleaving several. Bindings expire on their own and
  are refreshed by each served turn.
- `pool.credit_floor` — accounts below the floor are skipped while a richer
  account can serve. It is a preference: if every account is below the floor the
  pool still serves rather than failing the request.
- `pool.expiry_warn_days` — the upstream publishes a balance and no expiry date,
  so "expiring" is measured, not read: the pool keeps balance samples and
  projects days-to-zero from the observed burn rate. `Status.BurnPerDay`,
  `DaysLeft` and `Expiring` carry the result to `/status` and the UI.
- `pool.prefer_expiring` — when on, accounts whose projected exhaustion falls
  inside `pool.expiry_warn_days` are picked before the rest of their priority
  band. Manual priority remains the outer order, and the preference is off when
  the warning horizon is zero.

## Known gaps

- Effort downgrade uses the live catalogue: each model's accepted levels and
  default come from the model refresh, per realm. Without a catalogue (first
  start, upstream unreachable) the request passes through unchanged.
- Prompt modes are `off`, `append` and `override` (`prompt.mode` +
  `prompt.text`). They run after fingerprint sanitisation, so appending keeps
  both the client's upstream-compatible wording and the operator's rules. A
  `custom` mode that replaces the whole message list is still not ported: it
  would have to rebuild messages the client sent, and the upstream checks that
  shape.
- Activity report and cat-travel style tasks are not ported. Check-in and
  keep-alive cover account survival and credit accrual.
- Per-account egress routes were dropped with the review fixes: the `proxy`
  field, the route table and the hint subsystem are gone rather than half-wired.
  Every request leaves through the process default (environment proxy or
  direct). Reintroducing per-account egress means a new design, not restoring
  deleted code.
