# AGENTS.md — homehost contributor guide

Read this before touching the repo. Violations get reverted.

**Commit:** 915a9fa
**Branch:** feat/proxmox-backend

## Overview

Self-hosted VM/container hosting portal: Fastify + Effect control plane, React SPA, a Go worker that provisions Proxmox VE (`WORKER_PROVIDER=proxmox`, HTTPS PVE API) or legacy Incus (default runtime, native Incus API) instances via `worker.Runtime` with v6 addresses and Cloudflare DNS, and a Go SSH gateway that routes `ssh <box>@ssh.<base>` to boxes from any network. Production runs the Proxmox backend.

## Structure

```
homehost/
├── apps/api/          # control plane; routes in src/app.ts (OAuth in src/auth/oauth.ts), domain in src/domain, SQL in migrations/
├── apps/web/          # SPA (TanStack Router/Query, Tailwind v4)
├── apps/worker/       # Go provisioning loop (Proxmox VE in production via WORKER_PROVIDER=proxmox; Incus remains the default legacy runtime); binary built from checkout, run by systemd (dev stack: image)
├── apps/sshgw/        # SSH gateway (Go): username-routed bastion, rate limits/bans, metadata-only tracking; host systemd unit `homehost-sshgw`
├── apps/cli/          # `homehost` Go CLI (stdlib only) for agent access tokens; `bun run cli:build`, `bun run test:cli`; released by tag `cli-vX.Y.Z`, installed via the panel's `/install.sh`
├── packages/shared/   # @homehost/shared cross-process contract; no build step, consumed from src
├── packages/sites/    # @homehost/sites: JSON site spec -> static site, LLM generation via OpenRouter
├── packages/bench/    # homehost-bench replay-cached grading harness for sites generation (README covers it)
├── infra/             # dev/prod/traefik compose, host/ (Incus) + proxmox/ (PVE setup/templates/check), worker units; private/ is gitignored
├── docs/              # design notes (networking, proxmox, ledger, concierge, recipes, agent access, roadmap)
├── scripts/test-reset.ts  # clean-room instance/request/DNS wipe
└── .github/workflows/ # ci.yml (typecheck+unit, worker contract freshness, integration + Go tests on pg service, gitleaks, images), deploy.yml, cli-release.yml (on `cli-v*` tags)
```

Child guides: `apps/api/AGENTS.md`, `apps/web/AGENTS.md`, `apps/worker/AGENTS.md`, `packages/shared/AGENTS.md`, `packages/sites/AGENTS.md`, `infra/AGENTS.md`.

## Where to look

| Task                                          | Location                                                                           | Notes                                                                                                                                                                                                      |
| --------------------------------------------- | ---------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Add/change an API route                       | `apps/api/src/app.ts`                                                              | errors mapped only in `send*Error` helpers                                                                                                                                                                 |
| Domain logic / DB access                      | `apps/api/src/domain`, `apps/api/src/db/schema.ts`                                 | Effect services, Drizzle tables                                                                                                                                                                            |
| Schema change                                 | `apps/api/migrations/`                                                             | runner `apps/api/src/db/migrate.ts`                                                                                                                                                                        |
| Shared API types / plans                      | `packages/shared/src/control-plane.ts`, `plans.ts`                                 | contract for api + web; worker reads it via generated `apps/worker/internal/contract/contract.json`                                                                                                        |
| Web data fetching                             | `apps/web/src/lib/api.ts`, `lib/query.ts`                                          | entry `src/main.tsx` -> `router.tsx`                                                                                                                                                                       |
| Provisioning behaviour                        | `apps/worker/internal/worker/jobs.go`                                              | `worker.Runtime` (`internal/worker/ports.go`): Proxmox `internal/proxmox` (`WORKER_PROVIDER=proxmox`, production) + legacy Incus `internal/incus`; units `infra/worker/homehost-worker{,.proxmox}.service` |
| Proxmox VE backend                            | `apps/worker/internal/proxmox/`, `infra/proxmox/`                                  | `WORKER_PROVIDER=proxmox`; PVE setup, templates, check, control-plane net; spec `docs/proxmox.md`                                                                                                          |
| Box web exposure + app routes                 | `apps/api/src/domain/box-web.ts`, `apps/worker/internal/worker/approutes.go`       | `PUT /api/requests/:id/web` / bearer `PUT /api/machines/:machine/web`; worker renders `apps-<env>.yml`                                                                                                     |
| Agent manage routes                           | `apps/api/src/agent-access.ts`, `apps/cli`                                         | scopes: read/exec/power/provision/approve/services; MCP tools; `homehost` CLI                                                                                                                              |
| SSH gateway (routing, auth, limits, tracking) | `apps/sshgw/internal/{gateway,routes,policy,audit}`                                | spec `docs/ssh-gateway.md`; unit `infra/sshgw/homehost-sshgw.service`; box side `apps/worker/internal/worker/access.go` + `sshreconcile.go`                                                                |
| Agent access (tokens, MCP, `homehost`)        | `apps/api/src/agent-access.ts`, `apps/worker/internal/worker/execs.go`, `apps/cli` | spec `docs/agent-access.md`; exec queue `machine_execs`                                                                                                                                                    |
| Site generation                               | `packages/sites/src/index.ts`, `cli.ts`                                            | graded by `packages/bench/src/cli.ts`                                                                                                                                                                      |
| Plan images / templates                       | `infra/host/build-images.sh`, `infra/proxmox/build-templates.sh`                   | Incus aliases in `plans.ts` (`homehost-images.timer`); Proxmox templates `9001..9004` (`homehost-proxmox-templates.timer`)                                                                                 |
| Ports / compose stacks                        | `infra/`                                                                           |                                                                                                                                                                                                            |

## Code map

| Symbol                                             | Type                  | Location                                    | Refs                                 | Role                                                                    |
| -------------------------------------------------- | --------------------- | ------------------------------------------- | ------------------------------------ | ----------------------------------------------------------------------- |
| `PLANS` / `Plan`                                   | const/type            | packages/shared/src/plans.ts                | ~30                                  | plan catalog; ids are persisted                                         |
| `ServerRequest`, `DashboardResponse`, `PortalUser` | types                 | packages/shared/src/control-plane.ts        | many                                 | API contract                                                            |
| `containsSecret`                                   | fn                    | packages/shared/src/secrets.ts              | ~20                                  | secret guard for user/LLM text                                          |
| `buildApp`                                         | fn                    | apps/api/src/app.ts                         | server + every integration suite     | app factory                                                             |
| `DatabaseTag` / `DatabaseLive`                     | Effect service        | apps/api/src/domain/Database.ts             | Effect-based domain modules          | DB dependency                                                           |
| `DomainError`                                      | tagged union          | apps/api/src/domain/errors.ts               | domain + app.ts                      | error contract                                                          |
| `queryKeys` / `queryClient` / `useSession`         | TanStack Query        | apps/web/src/lib/query.ts                   | most routes                          | server state                                                            |
| `api` / `ApiError`                                 | method object / class | apps/web/src/lib/api.ts                     | all web data code                    | fetch wrapper                                                           |
| `leaseJob` / `handle`                              | Go func               | apps/worker/internal/worker/{store,jobs}.go | `Worker.Run` loop                    | job execution                                                           |
| `Runtime`                                          | Go interface          | apps/worker/internal/worker/ports.go        | `internal/proxmox`, `internal/incus` | compute runtime contract (`proxmox` production, `incus` legacy default) |
| `renderSite` / `validateSpec` / `generateSite`     | fn                    | packages/sites/src/index.ts                 | bench + tests                        | sites pipeline                                                          |

## Stack

- Runtime `bun`, language TypeScript (worker: Go), auth GitHub OAuth, DB Postgres 17, edge Traefik, compute Proxmox VE (production; Incus is an optional legacy runtime).
- Packages: `apps/api` (Fastify control plane), `apps/web` (React + Vite + Tailwind), `apps/worker` (Go module, systemd unit on the host), `packages/shared` (`@homehost/shared`), `packages/sites`, `packages/bench`.
- `tsconfig.base.json` is `strict` everywhere; only `apps/web` adds `noUncheckedIndexedAccess`.
- No new dependencies without asking. Tailwind only for styling.

## Commands (repo root)

- `bun run dev` — host-side dev loop (api `:3000` + web `:5173`, needs `db:up` + `.env`).
- `bun run dev:up / dev:down / dev:logs / dev:reset` — containerized dev stack (pg `:55433`, api `:3001`, web `:5174`). Needs `bun install`, `.env.dev` (copy `.env.dev.example`), and the edge network (comes with Traefik).
- `bun run typecheck` — MUST be 0 errors before every commit and merge.
- `bun test` (root script) — unit tests for shared, sites, bench (`bun test packages/shared` for shared only). `bun run test:integration` — needs live DB (`TEST_DATABASE_URL`); forces `SHOWCASE_MODE=true` (suites log in via `/api/demo/session`), one `test_<uuid>` schema per suite.
- `bun run build` — api (`tsc`) + web (`vite build`) only; shared/sites/bench are source-consumed.
- `bun run db:migrate` — ledger-tracked, advisory-locked, safe to re-run.
- `bun run worker:contract` — regenerate the Go worker's contract + parity vectors from `@homehost/shared`; run after changing plans, recipes, setup rules or stream profiles, and commit the output (CI diffs it).
- `bun run test:worker` — `go vet` + `go test` for the worker; DB suites run when `TEST_DATABASE_URL` is set.
- `bun run test:sshgw` — `go vet` + `go test -race` for the SSH gateway; DB suites run when `TEST_DATABASE_URL` is set.
- `bun run bench:provision [--env prod|dev] [--days N] [--recent N] [--json]` — read-only provisioning benchmark: build time per plan, per-phase p50/p90 from `provision_jobs.timings`, recipe setup steps, recent builds, failure rate.
- Also: `dev:check`, `dev:migrate`, `host:check`, `host:setup`, `proxmox:check`, `proxmox:setup`, `prod:build|up|down|logs|deploy`, `worker`, `bench`, `test:reset`, `format`, `format:check`.

## Live vs showcase

- Prod is live mode (`SHOWCASE_MODE=false`). NEVER ship showcase copy, personas, or demo sessions in live paths.
- `/api/demo/session` 404s in live. Signed-out landing stays chromeless by design.

## Networking (v6 boxes + SSH gateway)

- Hosts get a stable IPv6 from `IPV6_PREFIX` + Cloudflare AAAA. Key users can `ssh root@<sub>` directly over IPv6.
- Everyone else, including IPv4-only networks, uses the SSH gateway: `ssh <handle>@ssh.<base>` (password or key), `docs/ssh-gateway.md`. No `-p`, no ProxyCommand, no per-box NAT, no Traefik TCP routes.
- Boxes accept SSH keys only; the SSH password is verified at the gateway (sha256 in `server_requests.ssh_password_hash`). Never re-enable password auth on a box.
- Proxmox production attaches tenant guests only to `vmbr1`; the control-plane VM is the tenant gateway (`10.10.0.1/24`, `<IPV6_PREFIX>::ffff/64` on `enp6s19`), with dnsmasq DHCPv4 and the `homehost_tenant` nftables table. Legacy Incus containers configure v6 in-guest via netplan; do not use `incus config device override eth0 ipv6.address`.
- Keep the `ssh_port` DB column. Never surface SSH ports in UI, types, or API responses (a managed service's app `port` is user config, not an SSH port). The gateway's `:2222` is a host detail behind the router's `:22`; never show it either.
- The edge proxies HTTP only, in two worker-written cases: desktops (`gui-*.yml`) and web apps plus explicitly exposed boxes (`apps-<env>.yml`, `docs/services.md#web-addresses`, `docs/agent-access.md`).

## Workflow

- One branch per change, cut from `main`. Micro-commits, one logical change each, imperative subject (`admin: ...`, `web: ...`, `infra: ...`).
- Before push: `typecheck` 0, `build` green, relevant tests pass, secret scan clean (`gitleaks detect --source . --log-opts='main...HEAD'`; one-time install to `~/.local/bin` from the gitleaks releases). Merge with `--ff-only`, push, delete the branch.
- Never commit `.env`, `.env.dev`, `infra/private/`, live creds, or anything under `dist/` / `node_modules/` (all gitignored). Untracked (`??`) files are never swept in bulk — `git add` named paths only, and every `??` gets an explicit track-or-ignore decision before commit.
- Never rewrite public history (`main`). Reflog-expiring purges only for secret removal, coordinated explicitly.

## Code conventions

- Fix source, never suppress symptoms. Clean cutover: migrate every caller, delete dead code, no shims or aliases.
- Reuse existing patterns; a second convention beside an existing one is a bug.
- Desktop `lg:` layout unchanged when doing mobile passes. Touch targets ≥ 44px. Keep `:focus-visible` rings. Respect `prefers-reduced-motion`.
- Web: `noUncheckedIndexedAccess` is on — index access returns `T | undefined`, handle it. Unknown enum-ish values (e.g. account status) render a neutral fallback, never crash.
- Hooks before early returns. `translate` (not `transform`) for drawer motion.
- Import suffixes follow the package: `packages/shared` uses `.js` relative imports, sites/bench are extensionless.

## Database

- Changes go in `apps/api/migrations/NNNN_name.sql`, applied in order by `migrate.ts`. Seeds live inside the migration so they insert once.
- `users.account_status`: `pending | approved | rejected | suspended` (default `pending`). `technical_level`: `technical | non_technical` (nullable).
- `moderation_actions` is the audit trail — every approve/reject/classify writes one row.
- Non-approved users get `403 { code: 'AccountPending' }` on provisioning writes. Operator = `OPERATOR_EMAILS`.

## Security guardrails

- Secrets only in environment or `infra/private/` (never tracked). OAuth/CF tokens stay server-side; the browser never sees them.
- GitHub scanner alerts on fixture literals: test passwords are `randomUUID()` per run, never string literals.
- Passwords: `randomBytes(18).base64url`, one-read `credentials`, then `CONSUMED`. Shred temp keys. The worker passes user-data through the runtime API (Proxmox or Incus), never argv or error text.
- Cookies: `__Host-` prefix, `Secure`, `HttpOnly`, `SameSite=Lax`. No auth state in `localStorage`.
- Boxes: sshd keys only (`PasswordAuthentication no`, `PermitRootLogin prohibit-password`); the gateway key sits in `/etc/ssh/homehost/root.keys` restricted to the gateway source address (`from="<SSHGW_SOURCE_IP>"`); keys `600`. The one-time SSH password is a gateway credential, never set on the box.
- Worker exec/files: Proxmox VMs use QEMU Guest Agent (`/agent/exec`); Proxmox LXC containers use pinned worker SSH with strict host-key checks. Do not fall back to host-level exec.
- SSH gateway tracking is metadata only (time, IP, box, method, key fingerprint, outcome, bytes); never record session content, commands or passwords.
- Multi-agent work: disjoint file ownership per agent, contracts up front (shared types in `@homehost/shared`), orchestrator runs gates — workers skip them.

## Notes

- DB ports (all loopback): `55432` retired showcase/host-dev (`db:up`), `55433` dev, `55434` prod. Never point repo `.env` or the worker unit at the prod DB from the dev loop, or vice versa.
- Prod worker currently runs on the Proxmox control-plane VM with `WORKER_PROVIDER=proxmox`, `WORKER_ENV=prod`, `WORKER_BASE_DOMAIN=homehost.risktozero.sh`. Never start `homehost-brnet` timers or reset `nftables.service` casually on the control-plane host.
- `prod:deploy` (CI on every merge to `main`) ends with `bun run prod:worker`, which builds `apps/worker/bin/homehost-worker` (needs `go` on the runner's PATH), syncs the unit file, restarts the host worker and fails unless it logs `worker up` within 30s. Manual restart: `bun run prod:worker`.
