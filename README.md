# Homehost

[![ci](https://github.com/MjxOro/homehost/actions/workflows/ci.yml/badge.svg)](https://github.com/MjxOro/homehost/actions/workflows/ci.yml) · live at [homehost.risktozero.sh](https://homehost.risktozero.sh)

**Production runs live on Proxmox VE.** Requests, sessions, quota reservations, agent tokens and activity are persisted in Postgres; an approved request is provisioned by the worker through the PVE API, with Cloudflare DNS, an SSH gateway and optional HTTPS exposure for managed services or explicitly exposed box ports. Local showcase mode keeps the same request/approval flow without provisioning.

## Try it locally

Requires Bun 1.4+ and Docker with Compose. Bun runs the toolchain; a separate recent Node installation is not needed.

```bash
bun install
cp .env.example .env
bun run db:up
bun run db:migrate
bun run dev
```

Open **http://127.0.0.1:5173**. Use that exact origin, not `localhost`, unless you also change `APP_ORIGIN`.

API: `http://127.0.0.1:3000/api/health`. Postgres: `127.0.0.1:55432` (throwaway local credentials in `.env.example`). Both bind to loopback. `bun run db:down` stops Postgres without deleting the named data volume. Restarting the API preserves sessions and reservations.

### Walk through the product

1. Choose **Alice Chen** (untrusted): request a Container Small workload. Pending approval consumes her one-server quota.
2. Switch to **Lab Operator**: open Approvals and approve or reject it, optionally recording a reason.
3. Return to Alice: see the decision and activity. **Approved is not provisioned.** Delete the request to release its reservation.
4. Choose **Bob Martin** (trusted): larger plans are available. Total CPU/RAM/disk quotas apply across plans, not just a server count.

Persona switching is an explicit showcase feature. Anyone using this demo can select the operator. It is **not production authentication** and must never have access to real infrastructure or customer data.

## Architecture and roadmap

- `apps/web` — React control panel, Tailwind CSS design tokens and utilities, code-defined TanStack routes, shared API types, Query caching.
- `apps/api` — Fastify HTTP adapter with Effect-powered request workflows, server-owned sessions/roles/tiers, tenant-scoped transactional quotas, approval queue and audit events.
- `apps/worker` — Go provisioning loop for Proxmox VE (`WORKER_PROVIDER=proxmox`; Incus remains an optional legacy runtime), setup recipes, app routes and execs.
- `apps/sshgw` — Go SSH gateway for `ssh <handle>@ssh.<base>`.
- `apps/cli` — `homehost` Go CLI for agent tokens.
- `packages/shared` — plan catalog and shared contracts.
- `infra/` — dev/prod/traefik compose, Proxmox host setup/templates, worker units.
- `docs/roadmap.md` — staged production plan and acceptance gates.
- `docs/networking.md` — Proxmox tenant networking, v6 access and the Traefik edge.
- `docs/agent-access.md` — bearer tokens, MCP and `homehost` CLI.
- `docs/proxmox.md` — PVE backend, templates and control-plane topology.

One mainline serves the portfolio example and the private installation. Keep deployment secrets, actual host addresses and customer records outside the repository. Use separate databases and networks for demo and production; do not maintain a drifting example fork.

Production authenticates through GitHub OAuth with operator-approved accounts. Proxmox VE supplies compute; host/network/storage details are wired through `WORKER_PROVIDER=proxmox` rather than faked. GPU templates are not ready yet; payments remain deferred.

## Safety boundaries

- `SHOWCASE_MODE=true` enables demo personas for local/dev use; prod runs `SHOWCASE_MODE=false` and `/api/demo/session` returns 404. `NODE_ENV=production` refuses showcase identity switching.
- Browser mutations allow only `APP_ORIGIN` and the configured direct API origin, with JSON body validation. No permissive CORS or trusted proxy headers.
- Random session tokens are HttpOnly/SameSite cookies; Postgres stores their hashes. Rotation/logout invalidate the old token.
- The browser cannot provide owner, trust or role fields. Member reads/deletes are owner-scoped, including the operator's personal dashboard.
- Pending/approved requests reserve capacity. Admission serializes on the owner row; decisions and cancellation are locked, transactional state transitions with audit events.
- Migration files apply once under a database advisory lock with a transactional filename ledger. Add new migrations rather than editing previously applied files.
- `.env*` (except `.env.example`) and `infra/private/` are ignored. Live production needs GitHub OAuth, Cloudflare DNS, Proxmox API and SSH gateway credentials kept server-side in environment or `infra/private/`.

Showcase mode is for local/dev only: shared personas, unbounded request history and session creation need isolation/reset/rate-limit policies before internet exposure. Prod uses real GitHub OAuth sessions and operator approval.

## Development checks

```bash
bun run typecheck
bun run test
TEST_DATABASE_URL=postgres://homehost:homehost@127.0.0.1:55432/homehost bun run test:integration
bun run build
bun run format:check
```

Integration tests use a uniquely named temporary Postgres schema and drop only that schema afterward. They require the local `.env` showcase configuration, and are skipped when `TEST_DATABASE_URL` is absent. The coverage targets concurrency, tenant authority, retained cancellation history, and competing approval decisions.

## Environments and continuous deployment

Three stacks, three port sets, no overlap:

| Stack                | Postgres          | API              | Web              | Command               |
| -------------------- | ----------------- | ---------------- | ---------------- | --------------------- |
| Prod (live traffic)  | internal only     | internal `:3000` | via Traefik only | `bun run prod:deploy` |
| Dev (containers)     | `127.0.0.1:55433` | `127.0.0.1:3001` | `127.0.0.1:5174` | `bun run dev:up`      |
| Host (legacy manual) | `127.0.0.1:55432` | `127.0.0.1:3000` | `127.0.0.1:5173` | `bun run dev`         |

Dev loop: `bun install`, `cp .env.dev.example .env.dev`, fill GitHub OAuth + `OPERATOR_EMAILS`, add the matching callback URL to the OAuth app (see `.env.dev.example` for local vs public origin), then `bun run dev:up`. Requires the edge network (`docker network create homehost-edge_default` if Traefik never ran here). `dev:logs` follows, `dev:reset` wipes the dev database.

### Dev preflight

Run the read-only readiness probe before `dev:up` — it checks Bun, Docker,
the edge network, free ports (3001/5174/55433), `.env.dev` boot gates, host
capacity, and WARNs-only items (Proxmox/Incus runtime, Cloudflare token, GID
drift) that don't block web/API work:

```bash
bun run dev:check
```

`READY` means the stack should boot; `MISS` lines say exactly what to fix
(`dev:reset` only wipes the dev database, never host state).

Prod: built images tagged by git SHA (`TAG=$(git rev-parse --short HEAD)`). Secrets live in `infra/private/prod.env` (gitignored): `GITHUB_CLIENT_ID/SECRET`, `OPERATOR_EMAILS`, `APP_ORIGIN=https://homehost.risktozero.sh`, `BASE_DOMAIN=homehost.risktozero.sh`, `IPV6_PREFIX`. The prod worker runs with `WORKER_PROVIDER=proxmox`, `WORKER_ENV=prod` and `WORKER_BASE_DOMAIN=homehost.risktozero.sh`. `bun run prod:build && bun run prod:up` cold-starts the stack; `bun run prod:deploy` rolls a running one with no downtime (`docs/deploy.md`). Traefik routes `/api/*` to the api replicas and everything else to the Caddy web container from container labels, so the browser sees one origin and cookies stay first-party.

The dev stack is LAN-only staging: it provisions real boxes and showcase mode lets anyone pick the operator persona, so its ports bind to loopback (or the LAN address via `DEV_BIND_IP`) and it has no public hostname. CI (`.github/workflows/ci.yml`) runs on every push: typecheck, shared tests, integration tests against a Postgres service, web build, both image builds. CD (`deploy.yml`) runs `bun run prod:deploy` (checkout main → pull → build → edge up → rolling update → worker) on push to `main`, and needs one self-hosted runner on the prod host:

```bash
# on the prod host, as the deploy user, in /opt/homehost-runner
curl -o actions-runner.tar.gz -L <runner-tarball-from-repo-settings>
tar xzf actions-runner.tar.gz && ./config.sh --url https://github.com/<org>/homehost --token <token> --labels homehost-prod --unattended
sudo ./svc.sh install && sudo ./svc.sh start
```
