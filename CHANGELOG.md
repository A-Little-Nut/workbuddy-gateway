# Changelog

## 0.2.0 — 2026-12-04

### Added

- Upstream chat path: official client headers, request body rewrite, gzip,
  path fallback, SSE relay and non-streaming aggregation.
- Error classification ported from the previous gateway, with cooldowns that
  follow the same rules; account rotation on retryable failures.
- Model catalogue fetched from upstream per realm and refreshed every 30
  minutes; `/v1/models` reports context length and max output.
- Web UI actions: credits refresh, disable/enable, clear cooldown, and account
  sign-in by device code with htmx polling.
- JavaScript task runtime host calls (`checkin`, `refresh`, `credits`) and a
  jittered scheduler; `tasks/checkin.js` and `tasks/keepalive.js`.
- Dockerfile and Gitea CI.

## 0.1.0 — 2026-12-04

### Added

- Repository skeleton: config, credential loading, account pool, `/healthz`,
  `/v1/models`, server-rendered UI shell, goja runtime.
