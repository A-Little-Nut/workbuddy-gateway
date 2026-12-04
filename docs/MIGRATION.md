# Migrating from workbuddy2api

## Credentials

`auths/*.json` is read as-is: both the flat object and the plugin's nested
`{"auth": {...}}` shape are accepted, unknown fields are ignored, and a file
without `access_token` is reported and skipped rather than aborting the load.
Copy the directory and the pool picks the accounts up within five seconds.

## Configuration

The schema is smaller. Map the old keys as follows:

| workbuddy2api | workbuddy-gateway |
|---|---|
| `listen` | `listen` |
| `api_key` | `api_key` |
| `auth_dir` | `auth_dir` |
| `state_file` | `state_file` |
| `pool.max_in_flight` | `pool.max_in_flight` |
| `cooldown.soft_rate` | `pool.soft_cooldown` |
| `cooldown.soft_rate_max` | `pool.soft_cooldown_max` |
| `upstream.timeout_seconds` | `upstream.timeout` (duration string) |
| `upstream.user_agent` | `upstream.user_agent` |
| `upstream.client_version` | `upstream.client_version` |
| `schedule.*_hours` | `tasks.hours.<kind>` |

Not carried over on purpose: Upstash Redis mirroring, per-account egress
routes, cost ledger and exploration, travel/school/night-cat tasks, request
statistics. The web UI replaces the admin JSON endpoints.

## Accounts that must not run tasks

Set `"skip_tasks": true` in the credential file. Such an account still serves
traffic; the scheduler skips it.
