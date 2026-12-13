# apps/worker

## OVERVIEW

Go provisioning loop: leases `provision_jobs` from Postgres and drives compute through `worker.Runtime` — either Incus (default, native unix socket API) or Proxmox VE (`WORKER_PROVIDER=proxmox`, HTTPS PVE REST API) — for launch, power, setup, desktop, and agent execs, plus Cloudflare DNS and IPv6 assignment. Earned its file: distinct runtime (systemd binary), high blast radius.

## WHERE TO LOOK

| Task                                          | Location                                                      | Notes                                                                                                      |
| --------------------------------------------- | ------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| Entry, env parsing, signals                   | `main.go`                                                     | builds `worker.Config`, connects pgx pool (max 4) + selected `worker.Runtime` (`WORKER_PROVIDER`)          |
| Main loop, job dispatch                       | `internal/worker/worker.go`, `jobs.go`                        | `Run()` -> `tick()` -> `leaseJob()` -> `handle(job)` switch on `job.action`                                |
| SQL                                           | `internal/worker/store.go`                                    | raw pgx SQL, ids cast `::text`                                                                             |
| Runtime contract                              | `internal/worker/ports.go`                                    | `worker.Runtime` interface, `Capabilities`, `HostKeyLookup`, `LaunchSpec`, `DNS`                           |
| Incus runtime (default)                       | `internal/incus/incus.go`                                     | implements `worker.Runtime` over the local Incus unix socket                                               |
| Proxmox VE runtime                            | `internal/proxmox/{client,lifecycle,agent,ssh}.go`            | implements `worker.Runtime` via HTTPS PVE REST API, QEMU Guest Agent (VMs), and host-key-pinned SSH (LXCs) |
| Project / instance naming                     | `projectOf`, `projectForReq`, `instanceNameOf` in `worker.go` | dev vs prod placement                                                                                      |
| Cloud-init, container sshd, netplan           | `internal/worker/access.go`                                   | also the box SSH baseline script, gateway key parsing, host key parsing                                    |
| SSH baseline reconcile                        | `internal/worker/sshreconcile.go`                             | 30s loop converts running boxes missing host keys or the current gateway key                               |
| Desktop (KasmVNC / Omarchy) + Traefik routes  | `internal/worker/desktop.go`                                  |                                                                                                            |
| Managed-service web routes (`apps-<env>.yml`) | `internal/worker/approutes.go`                                | 5s loop derives the file from `services`/`service_domains`; written only on change                         |
| Setup recipes                                 | `internal/worker/recipes.go`                                  | `setupScript` text/template step scripts                                                                   |
| Agent exec pool (`machine_execs`)             | `internal/worker/execs.go`                                    | claim/run/finish, recovery, purge; contract in `docs/agent-access.md`                                      |
| Cloudflare AAAA + DoH                         | `internal/worker/cloudflare.go`                               | `worker.DNS`; nil without `CF_DNS_API_TOKEN`                                                               |
| Shared catalog + ported helpers               | `internal/contract`                                           | `contract.json` + `testdata/vectors.json` are generated, never hand-edited                                 |

## RUNTIME FACTS

- Prod: `infra/worker/homehost-worker.service` (Incus host) or `infra/worker/homehost-worker.proxmox.service` (hardened unit for Proxmox control-plane VM deployments: no `incus-admin`, `ProtectSystem=strict`, `ReadWritePaths` limited to `infra/traefik/routes`) runs `apps/worker/bin/homehost-worker` with the checkout as cwd (route files go to `infra/traefik/routes`). `bun run prod:worker` (`infra/worker/restart.sh`) builds the binary atomically, installs the unit if it changed, restarts, and fails the deploy unless `worker up` is logged within 30s.
- Dev stack: `infra/dev/compose.yml` builds `apps/worker/Dockerfile`; it mounts only the Incus socket and the routes dir. `bun run worker` runs it from source with the repo `.env`.
- Env: `DATABASE_URL`, `IPV6_PREFIX`, `CF_DNS_API_TOKEN`, `WORKER_PROVIDER` (`incus` default, or `proxmox`), `WORKER_ENV`, `WORKER_BASE_DOMAIN`, tuning `WORKER_POLL_MS`, `WORKER_*_ATTEMPTS`, `WORKER_BOOT_TIMEOUT_MS`, `WORKER_READY_TIMEOUT_MS`, `WORKER_EXEC_CONCURRENCY` (default 8), optional `SSH_GATEWAY_PUBKEY_FILE` (gateway client `.pub`) and `SSH_GATEWAY_SOURCE_IP` (its upstream source, pinned with `from=`). A malformed number, an unparsable IP, an unreadable/invalid key file, or a key file without a source IP fails startup. Prod values come from `infra/private/worker.env` via a systemd drop-in.
- Proxmox env (`WORKER_PROVIDER=proxmox`, see `infra/proxmox/worker.proxmox.env.example` and `docs/proxmox.md`): `PROXMOX_API_URL`, `PROXMOX_NODE`, `PROXMOX_TOKEN_ID`, `PROXMOX_TOKEN_SECRET` / `PROXMOX_TOKEN_SECRET_FILE`, `PROXMOX_STORAGE`, `PROXMOX_BRIDGE`, `PROXMOX_VLAN_TAG`, `PROXMOX_VMID_MIN` / `PROXMOX_VMID_MAX`, `PROXMOX_CA_CERT_FILE`, `PROXMOX_TLS_INSECURE`, `PROXMOX_FULL_CLONE`, `PROXMOX_FIREWALL`, `PROXMOX_TEMPLATE_*` (`PROXMOX_TEMPLATE_CONTAINER`, `PROXMOX_TEMPLATE_CONTAINER_GPU`, `PROXMOX_TEMPLATE_VM`, `PROXMOX_TEMPLATE_DESKTOP_XFCE`), `PROXMOX_WORKER_SSH_KEY_FILE`, and `PROXMOX_WORKER_SSH_SOURCE_IP`.
- Proxmox security invariants: refuses `root@pam` API tokens at startup; enforces HTTPS (`PROXMOX_API_URL`) + TLS verification by default (`PROXMOX_CA_CERT_FILE`); fences all mutations (power, exec, delete) to VMIDs within `[PROXMOX_VMID_MIN, PROXMOX_VMID_MAX]` carrying the `homehost` tag; QEMU VMs run guest exec/files via out-of-band `qemu-guest-agent` over PVE API while unprivileged LXCs use `PROXMOX_WORKER_SSH_KEY_FILE` pinned with `from="<PROXMOX_WORKER_SSH_SOURCE_IP>"` and verify stored `ssh_host_keys` on every steady-state LXC SSH exec.
- SSH model (`docs/ssh-gateway.md`): boxes accept keys only. Provisioning mints the SSH password and stores `instance_password` (one dashboard read) plus `ssh_password_hash` (sha256 hex) in one UPDATE; the box never gets it (no `chpasswd`). VM user-data sets `ssh_pwauth: false` and writes `/etc/ssh/sshd_config.d/01-homehost.conf` + `/etc/ssh/homehost/root.keys`; containers get the same through `containerSSHScript`. After the readiness gate (v4-only hosts: the private IPv4's port 22) the baseline script runs via `Exec`, and the host keys it prints after its marker are stored as `ssh_host_keys` with `ssh_gateway_key` (gateway key fingerprint, NULL without `SSH_GATEWAY_PUBKEY_FILE`); a failure fails the attempt. The reconcile loop (concurrency 4, 60s per box, 5-min in-memory backoff per request) re-runs it for running boxes with NULL keys or a stale gateway key, and stores only if the row did not move meanwhile.
- Startup requeues every `leased` job (crash recovery) and reconciles `ip_assignments`.
- Benchmarks: each leased job carries a `phaseTimer`; `finishJob` stores its phases in `provision_jobs.timings` (`queued_ms`, `total_ms`, ordered `phases`; `ready_gate.ssh`/`ready_gate.dns` overlap `ready_gate`). `markBuilt` sets `server_requests.build_ms` once the box is usable (running, or setup done). Keep phase names stable: `scripts/provision-bench.ts` reads them.
- Leasing: `SELECT ... FOR UPDATE SKIP LOCKED`, status `queued -> leased`, attempts++.
- Agent exec pool: `WORKER_EXEC_CONCURRENCY` goroutines beside the serial job loop claim `machine_execs` (`queued -> running`, env-scoped like jobs, woken by `LISTEN machine_execs`) and run each row once through `Runtime.Run`/`ReadFile`/`WriteFile`, never retried. Startup fails orphaned `running` rows (`worker_restarted`) and queued rows older than 10 min (`expired`); finished rows are purged after 24h. `error` holds a stable code only, and commands/output never reach logs. Shutdown drains in-flight execs before `worker down`.
- Pickup: a dedicated pgx connection `LISTEN`s on `provision_jobs` (trigger from migration `0017`) and wakes the idle loop at once, reconnecting with backoff; `WORKER_POLL_MS` polling stays the fallback. The boot wait polls instance state every 1s.
- Images / templates: on Incus, plans name baked aliases in the `default` project (`infra/host/build-images.sh`); `Launch` copies the current build into the tenant project by fingerprint (tenant projects have `features.images`) and deletes older builds there. On Proxmox, plans resolve to baked templates (`infra/proxmox/build-templates.sh`, `PROXMOX_TEMPLATE_*`). On either backend, a missing image/template wraps `worker.ErrImageMissing` and fails the job without retries.
- SIGINT/SIGTERM: the current job finishes (setup requeues between steps); jobs never run on a cancelled context.

## ENV SCOPING

- `WORKER_BASE_DOMAIN` set => only handle requests whose subdomain sits under it; other-env jobs are requeued (`wrong-env:`) untouched.
- Dev rows (`*.dev.homehost.risktozero.sh`) live in Incus project `tenant-dev-<owner>` with instance `dev-req-<id8>`; prod/showcase keep legacy `tenant-<owner>` / `req-<id8>`.
- Teardown/power MUST resolve the project with `projectForReq` (stored name wins), never `projectOf`, or pre-split VMs become orphans.

## CONVENTIONS

- Relaunches must be idempotent: instance names are derived from the request id.
- Table/column names must match `apps/api/migrations`.
- Shared rules come from `@homehost/shared` through `internal/contract`: change them in shared, run `bun run worker:contract`, commit. Helpers the worker re-implements (`Ipv6ForInstance`, `ToDesktopHostname`, `SameIpv6`, `DohHasAaaa`, `SetupErrorOf`, `IsTransientSetupFailure`, `GameAddressOf`) are pinned to the TS originals by `TestSharedHelperParity`.
- Runtime errors: missing instance or project/pool (e.g. 404) wraps `worker.ErrNotFound`; teardown treats it as gone.
- `gofmt` clean; `bun run test:worker` before committing (set `TEST_DATABASE_URL` to run the DB suites).

## ANTI-PATTERNS

- Falling back to `images:` when a baked alias is missing, or apt-installing at first boot what every box needs (bake it into the image instead).
- Shelling out to the `incus` CLI: user-data (passwords, keys) would travel in argv and error text.
- `Exec` without a closed stdin: an open stdin lets a guest prompt block forever.
- Querying DoH (or any recursive resolver) for a box before the zone's authoritative nameservers serve its exact AAAA: until the record propagates, the name matches the `*.homehost` wildcard and the resolver caches the edge address for the wildcard's TTL, outlasting the readiness gate (`Visible` in `cloudflare.go`).
- Putting instance config or guest scripts into error messages or logs (or host/gateway key material: baseline errors quote guest output only up to the host key marker).
- Giving a box the SSH password or re-enabling `PasswordAuthentication`: the gateway checks the password; boxes stay keys-only. Rewriting the owner's `~/.ssh/authorized_keys` after provisioning: the gateway key lives in `/etc/ssh/homehost/root.keys`.
- Pointing the host unit at the dev DB (`:55433`) or the retired showcase DB (`:55432`); prod is `:55434`.
- Moving existing VMs between projects by changing naming helpers.
- Hand-editing `internal/contract/contract.json` or `testdata/vectors.json`.
- Using `root@pam` for `PROXMOX_TOKEN_ID`, enabling `PROXMOX_TLS_INSECURE=true` in prod, or bypassing the `[PROXMOX_VMID_MIN, PROXMOX_VMID_MAX]` + `homehost` tag fence.
- Skipping stored `ssh_host_keys` verification on steady-state Proxmox LXC SSH execs, or installing the worker LXC SSH key without `from="<PROXMOX_WORKER_SSH_SOURCE_IP>"`.
