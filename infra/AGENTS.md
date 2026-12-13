# infra

## OVERVIEW
Compose stacks, host prep scripts and systemd units for dev, prod and the edge. Earned its file: distinct ops domain whose gotchas silently break tenants.

## STRUCTURE
```
infra/
├── compose.yml        # legacy host-dev Postgres (127.0.0.1:55432) for `db:up`
├── dev/               # containerized dev stack: pg :55433, api :3001, web :5174, worker (Go image, host network)
├── prod/              # prod stack: pg 127.0.0.1:55434, homehost-api/web images tagged by git sha, routed by Traefik labels; rollout.sh
├── traefik/           # edge: :80/:443, DNS-01 ACME, file routes in routes/, label routes via a read-only socket proxy
├── host/              # Incus + ZFS host setup, readiness probe, bridge-net unit/timer, baked image build + weekly timer
├── proxmox/           # Proxmox VE setup-proxmox.sh, build-templates.sh, check-proxmox.sh, control-plane-net.sh, homehost-proxmox-templates.{service,timer}, worker.proxmox.env.example, README.md
├── worker/            # homehost-worker.service (Incus host) + homehost-worker.proxmox.service (Proxmox control-plane VM, hardened) + restart.sh (build, sync unit, restart)
├── sshgw/             # homehost-sshgw.service (SSH gateway binary, host systemd, hardened) + restart.sh (restart only when changed) + setup.sh (keys, env)
└── private/           # gitignored secrets: prod.env, worker.env, traefik.env
```

## WHERE TO LOOK
| Task | Location | Notes |
|------|----------|-------|
| Host readiness (read-only) | `host/check.sh` | `bun run host:check`; detects CGNAT |
| Install/init Incus | `host/setup-incus.sh`, `host/incus-preseed.yml.tpl` | idempotent; ZFS loop pool `homehost`, bridge `incusbr0` |
| Baked plan images | `host/build-images.sh`, `host/homehost-images.{service,timer}` | aliases in `default`; `host:check`/`dev:check` report missing ones |
| Tenant bridge networking | `host/homehost-brnet.{sh,service,timer}` | re-applied periodically; also keeps the SSH gateway's `<IPV6_PREFIX>::22` and its nft `[::22]:22 → :2222` redirect |
| SSH gateway | `sshgw/`, `docs/ssh-gateway.md` | `bun run prod:sshgw`; env `infra/private/sshgw.env`; router WAN :22 → `192.168.1.16:2222`, never kitchen `:22` |
| Host procedures | `host/README.md` | DNS records, CF token, worker drop-in, FORWARD rules |
| Proxmox VE setup & readiness | `proxmox/setup-proxmox.sh`, `proxmox/check-proxmox.sh` | `bun run proxmox:setup` (`vmbr1` + `homehost@pve!worker`), `bun run proxmox:check` (read-only); see `infra/proxmox/README.md`, `docs/proxmox.md` |
| Proxmox baked templates | `proxmox/build-templates.sh`, `proxmox/homehost-proxmox-templates.{service,timer}` | bakes `9001..9004` (container, container-gpu, vm, desktop) + weekly rebuild timer |
| Proxmox control-plane VM | `proxmox/control-plane-net.sh`, `proxmox/worker.proxmox.env.example`, `worker/homehost-worker.proxmox.service` | `vmbr1` DHCPv4/NAT, `[::22]:22 → :2222` DNAT, RFC1918/LAN/`:8006` nftables isolation, hardened worker unit; spec `docs/proxmox.md` |
| Prod deploy | `prod/compose.yml`, `prod/rollout.sh`, `prod/api-entrypoint.sh` | `bun run prod:deploy` (pull, build with `TAG`, edge up, rolling update); see `docs/deploy.md` |
| Dev stack | `dev/compose.yml`, `dev/api-entrypoint.sh`, `dev/check.sh` | `bun run dev:check` |
| Edge routes | `prod/compose.yml` labels (panel), `traefik/routes/` (worker-written `gui-*.yml` desktops and `apps-<env>.yml` service web apps, other sites) | HTTP only (no TCP routes; SSH goes through the SSH gateway); label routes only for compose project `homehost-prod`; resolvers `letsencrypt` (DNS-01, our zone) and `letsencrypt-http` (HTTP-01, custom domains) |

## GOTCHAS
- `prod:deploy` only pulls, then runs `prod:release`: a fresh `bun run` that reads the pulled `package.json`. Deploy steps belong in `prod:release`; anything added to `prod:deploy` itself runs one deploy late.
- The worker unit runs a binary built from the checkout, not an image; `prod:release` ends with `bun run prod:worker` (`worker/restart.sh`) to build it, install the unit if it changed, restart, and confirm `worker up`. Keep that step if you touch the deploy chain; the runner needs `go` on its PATH.
- `prod:release` ends with `bun run prod:sshgw`: it rebuilds the gateway but restarts it only if the binary or unit changed, because a restart drops every live SSH session. Keep the build reproducible (`-trimpath`).
- Kitchen's own sshd stays keys-only (`/etc/ssh/sshd_config.d/00-no-password.conf`) and must never be the target of a router port forward.
- Worker prod env comes from `infra/private/worker.env` via drop-in `/etc/systemd/system/homehost-worker.service.d/env.conf`; the repo `.env` is the host dev loop and must never point at prod.
- DB ports: 55432 = retired showcase/host-dev, 55433 = dev, 55434 = prod. Everything binds 127.0.0.1.
- Docker sets FORWARD policy DROP, killing tenant egress; `iptables -I FORWARD -i/-o incusbr0 -j ACCEPT` + `netfilter-persistent save` after Docker restarts.
- Plans boot from baked images in the `default` project; a missing alias fails provisioning outright. Rebuild with `bash infra/host/build-images.sh` (weekly timer); never hand-edit the published images.
- Tenant bridges have no IPv6 route for egress: guest installs force IPv4 (`Acquire::ForceIPv4`) in cloud-init.
- Dev worker uses `network_mode: host` because Docker bridge has no IPv6 for readiness checks.
- Dev web binds `${DEV_BIND_IP:-127.0.0.1}`; never publish dev on a public name.
- Prod api/web run two replicas during every deploy: no `container_name`, no host `ports:`, and migrations must keep the previous release working (`docs/deploy.md`).

## ANTI-PATTERNS
- Adding secrets to any tracked compose/unit file; use `infra/private/*.env`.
- Exposing Postgres on a non-loopback address.
- Treating the ZFS loop pool as production storage (pilot-grade; use a dedicated disk).
