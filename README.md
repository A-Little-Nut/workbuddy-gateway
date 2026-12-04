# workbuddy-gateway

A lean, self-hosted gateway that turns CodeBuddy accounts into an
OpenAI-compatible endpoint, with the admin UI built in rather than shipped as a
second project.

- `POST /v1/chat/completions` — streaming and non-streaming, for use as an
  upstream of new-api or any OpenAI client
- `GET /v1/models` — the model list the gateway will accept
- `GET /healthz` — liveness, 503 when no account can serve
- `/ui` — accounts, credits, cooldowns and sign-in, served by the same binary

Status: **0.2.0**. Chat completions, the model catalogue, the account pool, the
web UI and the JavaScript task runtime are in place. See
[docs/SPEC.md](docs/SPEC.md) for the milestone list and known gaps.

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
| `internal/webui` | server-rendered admin UI, templ + Datastar, vendored Franken UI assets |
| `internal/taskjs` | goja runtime that executes the task scripts in `tasks/` |
| `tasks/` | JavaScript task scripts (check-in, keep-alive, …) |

## Task scripts

Task scripts are JavaScript executed in-process by [goja](https://github.com/dop251/goja),
a pure-Go ECMAScript engine — no Python, no Node, no external runtime. A script
exports `run(ctx)`. Besides `http`, `log` and `sleep`, the scheduler binds
`checkin()`, `refresh()` and `credits()` for the account being processed, so
tokens never reach the script.

## License

MIT for this codebase. Account credentials are yours; nothing is collected.
