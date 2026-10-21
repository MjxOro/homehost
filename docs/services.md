# Managed services and game settings

Users can run a bot or app as a managed service on one of their boxes, and edit
typed settings of a game server, from the server page or by asking the chat
agent. The agent only proposes; every change happens when the user clicks a
card button that calls a normal session route, which validates again. Shared
types live in `packages/shared/src/services.ts` and `game-config.ts`.

## User flow

1. The box has a finished Node, Python or Docker setup (`setup_status =
   done`). A service's runtime must match the box recipe
   (`SERVICE_RUNTIME_RECIPE`): `409 runtime_mismatch` otherwise.
2. **Add** a service: a starter template (`discord_js_starter`,
   `discord_py_starter`, `telegram_py_starter`), a public https git repository
   (GitHub, GitLab, Codeberg) or pasted files (64 KB total). The row is
   `draft`; nothing touches the box yet. At most 5 services per box.
3. **Set variables** in the secure form (`PUT /api/services/:id/env`). Values
   are written to the box immediately; the panel only remembers which keys
   have a value.
4. **Deploy** (`POST .../actions {action: "deploy"}`). It returns at once with
   `deploying`; install and start run in the background (up to 10 minutes).
   Start/Stop/Restart, logs (last 200 lines) and Delete follow.
5. The chat agent proposes a service (`propose_service`) or a settings change
   (`propose_config_change`); the card's button calls the routes below with
   `proposalMessageId`.

## Routes

Session cookie, owner-only: a foreign or deleted box/service is `404
not_found`. Writes need an approved account (`403 AccountPending`). Errors are
`{ error, code }`.

| Route | Result |
| --- | --- |
| `GET /api/requests/:id/services` | `ServiceListResponse` |
| `POST /api/requests/:id/services` | `201 ManagedService` (`draft`) |
| `PUT /api/services/:id/env` | `ManagedService`; restarts the unit if active |
| `POST /api/services/:id/actions` | `ManagedService` (`deploy`, `start`, `stop`, `restart`) |
| `GET /api/services/:id/logs` | `ServiceLogs` |
| `DELETE /api/services/:id` | `204`; row removed even if the box can't be cleaned |
| `GET /api/requests/:id/config` | `GameConfigResponse` (Valheim includes `joinCode`) |
| `PUT /api/requests/:id/config` | `GameConfigResponse` after writing and restarting the game unit |

| Status | `code` | Meaning |
| --- | --- | --- |
| 400 | `invalid` | body or settings failed validation (message says why) |
| 400 | `proposal_mismatch` | `proposalMessageId` isn't this user's matching proposal |
| 404 | `not_found` / `no_config` | missing or foreign / recipe has no editable settings |
| 409 | `service_exists`, `service_limit`, `runtime_mismatch`, `setup_not_done` | create preconditions |
| 409 | `machine_not_running` | the box is stopped or the worker reports it so |
| 409 | `env_missing` | deploy with required variables unset |
| 409 | `busy` | a deploy is in progress |
| 409 | `not_deployed` | start/stop/restart before the first successful deploy |
| 429 | `ops_busy` | 4 panel operations already in flight for this user |
| 502 | `exec_failed` | the box ran the operation and it failed |
| 504 | `exec_timeout` | no worker finished it in time |

Stable `error` on a failed service: `runtime_missing`, `clone_failed`,
`install_failed`, `start_failed`, `timeout`, `machine_not_running`, `unknown`.

## Execution model

Every box operation is a `machine_execs` row with `token_id` NULL and the
owner as `user_id`, through the same enqueue-and-wait code as agent tokens
(docs/agent-access.md); the worker is unchanged. Before an operation the API
writes the guest tool `/usr/local/lib/homehost/hh` (bash, constant in
`apps/api/src/domain/guest-tool.ts`, mode 0755), so it also works on boxes
created before this feature. Commands only interpolate validated service names
and constants; every value travels as the input of a `write_file` row, which
the worker clears when the row finishes.

Deploy sends one `write_file` bundle (`bundle.incoming`: spec fields and files,
base64 lines) and then one `command` row, `hh service-deploy <name>`, whose id
is stored as `op_exec_id`. Every read of the service settles it from that row:

| Exec outcome | Service |
| --- | --- |
| exit 0 | `running`, `deployed_at` set |
| exit 20 / 21 / 22 / 23 | `failed`: `runtime_missing` / `clone_failed` / `install_failed` / `start_failed` |
| timed out, or still unfinished 15 s past its timeout (the row is expired) | `failed`: `timeout` |
| worker error `machine_not_running` | `failed`: `machine_not_running` |
| anything else, or the row is gone (purged after 24 h) | `failed`: `unknown` |

A deploy that never recorded its exec row (the request died while writing
files) fails as `unknown` after 3 minutes.

## On the box

| Path | Contents |
| --- | --- |
| `/usr/local/lib/homehost/hh` | the guest tool |
| `/etc/homehost/services/<name>/` (root, 0700) | `runtime`, `repo_url`, `repo_ref`, `install`, `start`, `env` (0600) |
| `/opt/homehost/services/<name>/app` | the code, owned by the service user; Python gets `.venv` |
| `/opt/homehost/services/<name>/start` | readable copy of the start command (not secret) |
| `/etc/systemd/system/hh-<name>.service` | `User=hh-<name>` (shortened with a hash if over 32 characters), `EnvironmentFile=-.../env`, `Restart=on-failure`, `RestartSec=5` |

Subcommands: `service-deploy`, `service-exec`, `service-env`, `service-ctl
<name> start|stop|restart`, `service-state`, `service-logs <name> <n>`,
`service-remove`, `config-get <format> <path> <keys...>`, `config-set <format>
<path> <owner> <unit>`, `join-code`. Deploy exit codes: 20 runtime missing
(Node needs `node`+`npm`, Python `python3`+`venv`, Docker `docker compose`), 21
clone failed, 22 install failed, 23 start failed (the unit must stay active for
15 seconds; a failing unit is stopped so it doesn't loop on a bad token).
Default installs: Node `npm ci --omit=dev` with a lockfile, else `npm install
--omit=dev`; Python `pip install -r requirements.txt` inside `.venv`; Docker
`docker compose build` when a compose file exists. `config-get/set` only accept
the two managed paths.

## Game settings

`GAME_CONFIGS` lists the typed fields per recipe: Minecraft (Java, Paper,
Fabric) in `/opt/minecraft/server.properties`, Valheim in
`/opt/valheim/server.env`. Only listed keys are read or changed; the rest of the
file is untouched. Values are validated (`validateGameConfig`), escaped
(properties: `\` and non-ASCII as `\uXXXX`; env: `KEY="v"` with `\` and `"`
escaped), written to `<path>.homehost-incoming` by `write_file`, merged by
`config-set`, and the unit is restarted. Minecraft rewrites
`server.properties` itself on start, so non-ASCII text ends up as plain UTF-8
in the file.

Secret fields (Valheim's join password) are different from service env values:
the owner needs to share them with players, so `GET /api/requests/:id/config`
returns them to the owner and the settings form shows them masked with a Show
button. They still never reach the chat agent (`read_game_config` leaves them
out), and the read passes through `machine_execs.stdout`, which is purged 24
hours after the operation.

## What is never stored or shown

Env values and pasted tokens are never in the database
(only key names in `services.env_set`), never in logs, never returned by any
route, and never visible to the chat agent: chat refuses token-shaped text and
the proposal tools reject secrets. The only carrier is `machine_execs.input`
for the length of one operation. Pasted code that contains something
token-shaped is refused. Service logs are the box's own journal output and are
shown only to the owner.
