# SSH gateway

Every box can be reached with plain SSH from any network:

```
ssh <handle>@ssh.homehost.risktozero.sh
```

with the box's SSH password (the default) or the owner's key. No `-p`, no
`-J`, no client config. Owners with IPv6 can still connect straight to the
box with `ssh root@<subdomain>` (keys only, end to end).

## Why a gateway

SSH has no equivalent of TLS SNI or the HTTP `Host` header: the client never
tells the server which host name it dialled, and it sends the username only
after encryption is set up. Per-box IPv6 addresses solve this for IPv6
clients; with one public IPv4 address, the only thing an IPv4-only client
can name a box with is the username. So the gateway ends the client's SSH
connection, reads the username, authenticates the client, and opens its own
SSH connection to the box. This is the standard bastion design (Warpgate,
Teleport, StrongDM); the gateway is our own code (`apps/sshgw`) so policy and
tracking live in homehost's database.

```
client ──IPv4──> router WAN :22 ──> kitchen :2222 ┐
client ──IPv6──> [<IPV6_PREFIX>::22]:22 ─(nft)──> ┤ homehost-sshgw ──SSH──> box 10.0.0.x:22
                                                  │  (from 10.0.0.1)
                                     Postgres <───┘  routes, bans, sessions, stats
```

## Names

The username is the box **handle**: the box label with its 32-hex id cut to
8 (`web-matt-0123456789abcdef…` → `web-matt-01234567`;
`sshGatewayHandle` in `packages/shared/src/ssh.ts`, `routes.Handle` in Go).
The full label works too. If two boxes ever share a handle, only their full
labels route. The panel shows the exact command once the box is ready.

`ssh.homehost.risktozero.sh` has its own DNS records: A = the router's WAN
IPv4, AAAA = `<IPV6_PREFIX>::22`. They must exist explicitly: without them
the `*.homehost` wildcard would answer, and its AAAA is kitchen's own
address, so dual-stack clients would reach kitchen's sshd instead.

## Authentication

| Path | Client proves | Gateway → box |
|---|---|---|
| password | the box's SSH password (sha256 compared in constant time) | gateway key |
| publickey | the owner's key (`server_requests.ssh_pubkey`) | gateway key |

- The password is generated at provisioning (18 random bytes), shown once in
  the panel, and stored only as `ssh_password_hash`. **Reset SSH password**
  mints a new one. Because it is random and long, a fast hash is enough.
- Boxes accept keys only (`/etc/ssh/sshd_config.d/01-homehost.conf`). The
  password exists only at the gateway, so password guessing can only happen
  where it is rate-limited and logged.
- The gateway key is installed in `/etc/ssh/homehost/root.keys` with
  `from="10.0.0.1"`: it works only from the host. The owner's own
  `~/.ssh/authorized_keys` is never rewritten after provisioning.
- The gateway pins each box's host keys (captured by the worker into
  `ssh_host_keys`) and refuses to log in to anything else. A box without
  captured keys is not routed.
- Unknown boxes and wrong credentials get the same answer: the gateway does
  not reveal which boxes exist.

## Usage policy

Limits (defaults in `apps/sshgw/internal/policy`):

| Limit | Default | Effect |
|---|---|---|
| failed sign-ins per IP | 10 per 10 min | IP ban |
| scanner failures per IP (handshake errors, unknown names, no credential) | 30 per 10 min | IP ban |
| ban length | 15 min, ×4 per repeat within 30 days, max 7 days | |
| wrong passwords against one box, from any IPs | 30 per 10 min | password sign-in to that box locked 15 min; keys keep working |
| unauthenticated connections | 8 per IP, 1024 total | extra connections closed |
| sessions | 32 per owner, 16 per box | extra sessions refused |

IPv6 clients are counted and banned per /64, IPv4 per address. Banned
clients are disconnected before any SSH bytes are exchanged. A connection
offering many keys from an agent counts as one failure, not one per key.

Sessions follow the panel: when a box stops, is rebuilt, or its owner is
suspended, live sessions close within 5 seconds. An operator ban also
closes the banned client's live sessions.

## What is tracked (and what is not)

Stored in Postgres:

- `ssh_gateway_sessions`: one row per connection that named a real box:
  time, client IP and port, box, owner, method, key fingerprint, outcome,
  failure count, bytes each way, client software version.
- `ssh_gateway_bans`: bans and password locks, who created them, when they
  end, who lifted them.
- `ssh_gateway_stats`: per-minute counters, including connections that never
  named a real box (internet scanners), which get no row of their own.

Never stored: what is typed or shown in a session, commands, file contents,
passwords, environment values.

Retention: sessions 90 days, stats 30 days, ended bans 90 days. Owners see
their own boxes' recent sign-ins in the panel; operators see everything in
the admin SSH gateway panel and can ban or lift.

The box's own logs show every gateway login as coming from `10.0.0.1`; the
gateway's records are where the real client address lives.

## Performance

- Route, ban and limit checks are in-memory (lock-free route snapshot,
  sharded limiter); the database is never on the connection path.
- Tracking writes are batched by one goroutine (COPY for new rows, one
  statement for closes, one upsert per stats minute) every second.
- Routes and bans refresh from the database every 5 seconds.

## Setup (once per host)

1. `bash infra/sshgw/setup.sh`: creates the gateway host key and box key in
   `infra/private/sshgw/`, `infra/private/sshgw.env`, and adds
   `SSH_GATEWAY_PUBKEY_FILE` / `SSH_GATEWAY_SOURCE_IP` to `worker.env`.
2. Reinstall the bridge script (it now also keeps `<IPV6_PREFIX>::22` and the
   `[::22]:22 → :2222` redirect): see `infra/host/README.md`.
3. `bun run prod:worker` (the worker starts installing the gateway key on
   running boxes) and `bun run prod:sshgw`.
4. DNS: `ssh.homehost.risktozero.sh` A = WAN IPv4, AAAA = `<IPV6_PREFIX>::22`,
   DNS-only.
5. Router: forward WAN TCP 22 to `192.168.1.16:2222`. Never to `:22`.

Deploys rebuild the gateway but restart it only when its binary or unit
changed (`infra/sshgw/restart.sh`), because a restart drops every live
session.

## Static routes

Machines that are not homehost boxes can be routed with
`SSHGW_STATIC_ROUTES` (JSON, keys only):

```json
[{"name": "potluk-desmond", "addr": "10.0.0.26:22", "user": "potluk",
  "authorizedKeys": ["ssh-ed25519 AAAA… desmond"],
  "hostKeys": ["ssh-ed25519 AAAA…"]}]
```

The machine must trust the gateway key (`from="10.0.0.1"`) for that user.
