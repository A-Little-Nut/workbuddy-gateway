# workbuddy-gateway

A lean, self-hosted gateway that turns CodeBuddy accounts into an
OpenAI-compatible endpoint, with the admin UI built in rather than shipped as a
second project.

- `POST /v1/chat/completions` — streaming and non-streaming, for use as an
  upstream of new-api or any OpenAI client
- `GET /v1/models` — the model list the gateway will accept
- `GET /healthz` — liveness, 503 when no account can serve
- `/ui` — accounts, credits, cooldowns and sign-in, served by the same binary

Status: **skeleton (phase 0)**. The account pool, config, web UI shell and the
JavaScript task runtime exist; the upstream protocol layer is phase 1. See
[docs/SPEC.md](docs/SPEC.md) for the milestone list and acceptance criteria.

## Quick start

```bash
cp config.example.json config.json   # set api_key, ui.password_hash
bin/wb2api hash-password             # prints a hash to paste into config.json
bin/wb2api
```

## Layout

| Path | Contents |
|---|---|
| `cmd/wb2api` | entrypoint, subcommands, wiring |
| `internal/config` | config schema, defaults, password hashing |
| `internal/auth` | account credentials, load/save from `auths/` |
| `internal/pool` | selection, cooldowns, manual disable, persistence |
| `internal/upstream` | CodeBuddy protocol (phase 1) |
| `internal/httpapi` | the `/v1` data plane |
| `internal/webui` | server-rendered admin UI, htmx, vendored CSS |
| `internal/taskjs` | goja runtime that executes the task scripts in `tasks/` |
| `tasks/` | JavaScript task scripts (check-in, keep-alive, …) |

## Task scripts

Task scripts are JavaScript executed in-process by [goja](https://github.com/dop251/goja),
a pure-Go ECMAScript engine — no Python, no Node, no external runtime. A script
exports `run(ctx)`; the host provides `http`, `log` and `sleep`.

## License

MIT for this codebase. Account credentials are yours; nothing is collected.
