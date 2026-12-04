# Changelog

## 0.5.0 — 2026-12-05

### Added

- `usage.json`: per-model credit accounting from the upstream's own `usage`
  object. `credit` is the charge for one request, which is the only figure that
  can be attributed to a model — the billing endpoint returns balance snapshots
  and a delta between two of them cannot say who spent it. Buckets are keyed by
  day × model × account, kept for 30 days, and written at most once per 30 s with
  a flush on shutdown.
- Credits page: a "按模型" card with today / 7-day / 30-day ranges, ranked by
  credit spent, and a per-account breakdown for the selected model. It carries
  its own wording ("来自上游响应 usage.credit") and stays separate from the
  sampled ledger above it.
- `upstream.StreamObserved`: relays a stream byte-for-byte and reports the usage
  the upstream declared, so the streaming path records without buffering or
  rewriting the client's response.

### Notes

- A response without a `credit` field is an unobserved charge, not a free
  request: it is counted, excluded from the credit sum, and shown as "未观测".
  Same for a client that disconnects before the final usage frame.
- README's "为什么没有请求统计" is replaced by "用量与积分统计": the gateway now
  records upstream-declared usage for its own admin page, and still exposes no
  stats API and no per-caller accounting.

## 0.4.0 — 2026-12-04

### Added

- `rate_limit`: per-caller token bucket on `/v1` (429 + `Retry-After`).
- `prompt`: operator system prompt with `append` and `override` modes, applied
  after fingerprint sanitising.
- `pool.session_affinity` / `pool.affinity_ttl`: a conversation stays on the
  account that served it, so the upstream keeps one context.
- `pool.credit_floor`: low-balance accounts leave rotation while a richer one
  can serve; the pool still serves when every account is below the floor.
- `pool.expiry_warn_days`: balance samples project days-to-zero from the
  observed burn rate, surfaced as `BurnPerDay`/`DaysLeft`/`Expiring` in
  `/status` and the account table. The upstream exposes no expiry date, so this
  is a measurement, not a field read.

## 0.3.1 — 2026-12-04

### Removed

- The `proxy` credential field, the per-account route table and the
  `gateway_hint` subsystem. They were carried over from the previous gateway
  without a consumer: the field was parsed and ignored, the route table had no
  configuration surface, and hints were never requested. Half-wired options are
  worse than missing ones, so they are deleted rather than warned about. The
  transport keeps only what is used: connection hardening and idle-pool cleanup.

### Fixed

- A truncated upstream stream is recorded as an account failure instead of
  passing silently.

## 0.3.0 — 2026-12-04

### Fixed

- Credential files are read in every shape that exists in the wild (nested
  camelCase from the panel and login.sh, flat snake_case from the old CLI), and
  saving no longer drops `enterpriseId`, `proxy` or unknown fields.
- The global realm switch now gates the whole fingerprint, not just the base
  URL: with it off, a global account no longer sends global headers to the CN
  host.
- Channel-check detection recognises both codes (`11128` and `11-128`), gzip
  retries use the measured marker list, and an incompressible body is no longer
  sent gzipped.
- Conversation ids are derived with a per-process salt and a turn key, so the
  header family aggregates per turn without exposing a computable hash of the
  prompt.
- Cooldown policy moved into the pool and reads its durations from the
  configuration; model-level rejections block only that model, and repeated 401s
  are needed before an account is disabled.
- A transient auth-directory read failure no longer empties the pool and wipes
  the saved state; temporary files are unique; snapshots read accounts under the
  lock.
- The version string is injected at the right symbol, so `/healthz` no longer
  reports `dev` for release builds.

## 0.2.0 — 2026-12-04

### Added

- Upstream chat path: official client headers, request body rewrite, gzip,
  path fallback, SSE relay and non-streaming aggregation.
- Error classification ported from the previous gateway, with cooldowns that
  follow the same rules; account rotation on retryable failures.
- Model catalogue fetched from upstream per realm and refreshed every 30
  minutes; `/v1/models` reports context length and max output.
- Web UI actions: credits refresh, disable/enable, clear cooldown, and account
  sign-in by device code with Datastar interval polling.
- JavaScript task runtime host calls (`checkin`, `refresh`, `credits`) and a
  jittered scheduler; `tasks/checkin.js` and `tasks/keepalive.js`.
- Dockerfile and Gitea CI.

## 0.1.0 — 2026-12-04

### Added

- Repository skeleton: config, credential loading, account pool, `/healthz`,
  `/v1/models`, server-rendered UI shell, goja runtime.
