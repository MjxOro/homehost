# Networking (v6 boxes, SSH gateway, Traefik panel edge)

Every box gets a stable IPv6 address inside the routed /64 (`IPV6_PREFIX`)
and its own AAAA record, published at provision and removed at teardown.
Key users can reach a box directly with `ssh root@<subdomain>` over IPv6.
From any network, including IPv4-only ones, `ssh <handle>@ssh.<base>`
goes through the SSH gateway with the box's password or the owner's key
([ssh-gateway.md](ssh-gateway.md)). Boxes themselves accept keys only.

Readiness gate: for boxes with an IPv6, the worker marks a request `running`
only after the host can open a TCP connection to `[ipv6]:22` and, when
`CF_DNS_API_TOKEN` is set, Cloudflare DoH returns the box's AAAA with the
expected address (the user's resolvers are never queried). DoH is asked only
once the zone's authoritative nameservers serve that exact address: a fresh
record takes a few seconds to propagate, and until then lookups hit the
`*.homehost` wildcard (edge host), which a resolver would cache for the
wildcard's TTL, longer than the whole gate. It polls every 2s for
up to `WORKER_READY_TIMEOUT_MS` (default 120000). If the budget runs out the
job fails with the check that never passed and follows the normal attempts-capped
requeue, which relaunches the same instance name and address. Boxes without an
IPv6 skip the gate. The panel shows no SSH hostname while a box is `provisioning`.

The production worker publishes each box's AAAA, installs the requester's SSH
key for root, makes sshd keys-only, installs the gateway key, records the box's
host keys for the gateway, and derives the address deterministically from the
request ID so relaunches converge. Showcase mode only reserves names under
`lab.example.test`; it publishes no DNS and provisions no instances.

Data path (Proxmox production): Route64 routes the /64 to the control-plane VM
over the WireGuard tunnel `r64lan` (`wg-quick@r64lan`, which also carries the
host's default IPv6 route). The control-plane VM is the tenant gateway:
`<IPV6_PREFIX>::ffff/64` plus `10.10.0.1/24` (DHCPv4 and IPv4 masquerade NAT)
on its isolated tenant NIC (`enp6s19`, PVE bridge `vmbr1`). Tenant boxes are
attached only to `vmbr1`; they are never on the PVE management bridge `vmbr0`.
`netplan` persists the gateway address; `dnsmasq` serves DHCPv4; the
`homehost_tenant` nftables table enforces isolation and tenant NAT. Quick
check on the control-plane VM: `ip -addr show dev enp6s19` and
`ip -6 route show dev enp6s19`.

Panel edge: Traefik serves the panel hostname with Let's Encrypt DNS-01
(`CF_DNS_API_TOKEN`, `ACME_EMAIL` in `infra/private/traefik.env`, never
committed; see `infra/traefik/compose.yml`). The panel routes from labels on
the prod api/web containers (`infra/prod/compose.yml`). the worker never writes
per-server SSH route files: SSH never goes through Traefik (direct IPv6, or
the SSH gateway, which reads its routes from the database). Two HTTP exceptions, both written by the worker:
desktop GUI VMs (per-desktop `gui-<instanceName>.yml`, see below) and web
apps plus explicitly exposed boxes (one `apps-<env>.yml` per env, see
[services.md](services.md#web-addresses)). Both proxy HTTP to the box's
private IPv4; SSH, game ports and other TCP/UDP never go through the edge.

Keep names flat (`<server>-<owner>-<id>.lab...`) so one Let's Encrypt
certificate for `*.lab.yourdomain.com` covers them. Cloudflare Universal SSL
does **not** cover those deeper names on a normal `yourdomain.com` zone, and
is not used at all for DNS-only traffic. Traefik must serve its own certificate.

Certs: Traefik ACME DNS-01 via `CF_DNS_API_TOKEN` (template: Edit zone DNS,
scoped to the zone). See `infra/traefik/compose.yml`.

IPv4 CGNAT/port filtering affects the v4 panel edge and the gateway's IPv4
path (router WAN :22 → kitchen :2222): compare router WAN IPv4 with the
public address to diagnose either. Direct IPv6 SSH only needs the routed /64.
Traefik's Docker provider/socket is not the tenant isolation model: never
attach the host Docker socket to tenant workloads.

## Abuse attribution

`ip_assignments` records each public address, routed prefix, request/user IDs,
hostname, owner name/email at assignment time, and assignment/release timestamps.
The worker opens history atomically with `server_requests.ipv6`, preserves the
first snapshot on provision retries, and closes it as soon as teardown confirms
the instance is gone (an Incus "not found" counts as gone), before DNS and route
cleanup, never on stop. IDs have no foreign keys: deleting or
truncating live requests/users cannot erase or block this historical record.
Lookups LEFT JOIN live rows, retaining snapshot attribution if those rows vanish.
Keep history indefinitely for now; the owner will decide a retention period later.

Authenticated operators can call
`GET /api/admin/ip-lookup?address=2001%3Adb8%3A%3Aa&at=2026-10-02T14%3A03%3A00Z`.
The optional `at` is ISO 8601 (UTC or explicit offset). Windows include assignment
and exclude release: `assigned_at <= at < released_at`. Without `at`, results
contain the open assignment first, followed by up to 20 most recent closed ones.
Postgres normalizes equivalent IPv6 spellings, including IPv4-mapped IPv6;
plain IPv4 is a distinct address from its mapped IPv6 form. Invalid addresses or
network masks return 400; non-operators get 403. Dates in responses are UTC ISO.

Legacy backfill is approximate: earliest recorded `running` event, falling back
to request creation, clamped to `updated_at`; deleted requests close at
`updated_at`. New assignments use the actual worker write/teardown time.
Only well-formed IPv6 text (`^[0-9a-fA-F:]+$`) is backfilled.

Deploy order matters because the API migration and the host worker unit ship
separately: merge, then deploy (applies `0013_ip_assignments.sql`), then restart
the worker unit. A worker started before 0013 fails on `ip_assignments`. On
every start the worker runs a reconcile that inserts an open assignment for
each live request with an `ipv6` but none open (boxes an old worker provisioned
between the migration and its restart), and logs how many rows it inserted.

## Worker topology

The prod worker runs on the control-plane VM (`WORKER_PROVIDER=proxmox`,
`WORKER_ENV=prod`, `WORKER_BASE_DOMAIN=homehost.risktozero.sh`) against the
prod DB (`127.0.0.1:55434`). It drives PVE through the HTTPS API and keeps
tenant guests in PVE pools (`tenant-<owner>`, `tenant-dev-<owner>` for dev).
The dev loop uses the dev DB (`127.0.0.1:55433`) with `WORKER_ENV=dev`. The
retired showcase DB (`55432`, no listener) must never be a worker target.

## Desktop GUI exception (per-desktop HTTPS via Traefik)

SSH stays direct-v6 or goes through the SSH gateway (above). Desktop hostnames resolve via wildcard DNS
(`*.dev.<base>` + `*.homehost.risktozero.sh` A/AAAA at the edge host — no
per-VM desktop record). Traefik serves each `<label>-vnc.<base>` with the
same LE wildcard DNS-01 cert (flat names stay one level).
The worker owns per-desktop `infra/traefik/routes/gui-<instanceName>.yml` (written at
provision, removed at teardown; dev VMs mint `dev-req-*` instances so
their files/routers are `gui-dev-req-*`). Traefik proxies to KasmVNC over
HTTPS with `insecureSkipVerify` (KasmVNC self-signed backend cert).
Stopped desktop = Traefik 502; rows keep showing the real VM state.
Full runbook: `docs/desktop-gui.md`.

## Web apps and box web exposure

A managed service with a port is served at
`<service>-<8 hex>.<base>`, a flat name the `*.<base>` wildcard sends to the
edge, with the wildcard certificate. A box can also expose one HTTP port at
one explicit label under `<base>` (`server_requests.web_hostname` /
`web_port`), rendered as `box-<requestID>`. Custom domains CNAME to a
service hostname and get a per-domain certificate from the
`letsencrypt-http` resolver (HTTP-01 on :80; Let's Encrypt validates over
IPv6 when the name has an AAAA). The worker re-renders `apps-<env>.yml` from
the database every 5s: routes follow box start/stop, IPv4 changes, port
changes and teardown without jobs. Details and collision rules:
[services.md](services.md#web-addresses) and
[agent-access.md](agent-access.md#box-web-exposure-and-potluk-staging).
