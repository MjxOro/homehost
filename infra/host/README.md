# Host setup (any machine, including this one)

Reproducible host prep for the private Homehost install. The demo needs none
of this; run it on a machine you intend to host tenants on.

```bash
bash infra/host/check.sh          # read-only probe, safe anywhere
POOL_SIZE_GB=200 sudo -E bash infra/host/setup-incus.sh
```

What `setup-incus.sh` does (idempotent, re-runnable): installs Incus +
ZFS tools on Ubuntu 24.04+, initializes the daemon from
`incus-preseed.yml.tpl` only when uninitialized (ZFS loop pool `homehost`,
bridge `incusbr0`), and adds your user to `incus-admin`. The loop pool is
pilot-grade; for real tenants replace `source` with a dedicated disk/partition
and re-run init on a fresh daemon.

Domain and Cloudflare are **not needed yet**. The LAN pilot works with IPs
and `APP_ORIGIN=http://<host-lan-ip>:5173`. When you buy the domain:

   `A homehost.<domain> -> <public-IP>`, `A *.homehost.<domain> -> <public-IP>`
   (grey cloud / DNS-only on both).
2. Token: Edit-zone-DNS scoped to that zone -> `CF_DNS_API_TOKEN` in the
   private deploy env (never committed; `.env*` is gitignored).
3. `ACME_EMAIL` for the Let's Encrypt account; Traefik DNS-01 reads both
   from the environment (see `infra/traefik/compose.yml`).
4. If `check.sh` reports CGNAT (public IP is `100.64-127.x.x` or differs
   from the router WAN IP), inbound ports die at the ISP: you need a public
   IP from the ISP or a VPS frontend before public ingress can work.

Docker sets `FORWARD` policy DROP with no Incus accept, which silently kills
tenant egress (apt, updates) even though Incus manages its own nftables NAT.
Re-apply after Docker restarts and persist with `iptables-persistent`:

```bash
sudo iptables -I FORWARD -i incusbr0 -j ACCEPT
sudo iptables -I FORWARD -o incusbr0 -j ACCEPT
sudo netfilter-persistent save
```

Tenant bridges also have no IPv6 route: guest package installs must force
IPv4 (`Acquire::ForceIPv4 "true"` in cloud-init) until the host routes v6.

## GPU plans

`container-gpu` boxes share the host's NVIDIA card: the worker launches them
with `nvidia.runtime=true` and a `gpu` device, so the card must stay on the
host driver (not bound to `vfio-pci` for VM passthrough) and Incus needs
`nvidia-container-cli`. `check.sh` reports both while a GPU plan exists.
The API caps GPU boxes host-wide at `GPU_SERVER_LIMIT`
(`packages/shared/src/control-plane.ts`, counted from request until teardown).

```bash
sudo apt install nvidia-driver-580    # or the current ubuntu-drivers pick
# NVIDIA Container Toolkit (apt repo: https://nvidia.github.io/libnvidia-container)
sudo apt install nvidia-container-toolkit
nvidia-smi -L && nvidia-container-cli --version
```

## Prod worker service

`homehost-worker.service` (host systemd, `WORKER_ENV=prod`) reads its
environment from `infra/private/worker.env` (mode 600, never committed) via
the drop-in `/etc/systemd/system/homehost-worker.service.d/env.conf`, which
replaces the unit's `EnvironmentFile=.env`. The repo `.env` belongs to the
host dev loop and must never point at prod.

```ini
# infra/private/worker.env
DATABASE_URL=postgres://homehost:<password>@127.0.0.1:55434/homehost  # prod DB only
IPV6_PREFIX=<same as infra/private/prod.env>
CF_DNS_API_TOKEN=<Edit-zone-DNS token, same as infra/private/traefik.env>
```

The unit runs a binary built from this checkout (`apps/worker/bin/homehost-worker`,
gitignored), not an image, so `prod:deploy` (run by
`.github/workflows/deploy.yml` on every merge to `main`) finishes with
`bun run prod:worker` (`infra/worker/restart.sh`). That script builds the
binary beside the live one and swaps it in (a failed build fails the deploy
and leaves the running worker untouched), installs
`infra/worker/homehost-worker.service` into `/etc/systemd/system` when it
differs, restarts the unit, and fails the deploy unless the worker logs
`worker up` within 30s, since `Restart=always` would otherwise hide a crash
loop. It needs `go` (version per `apps/worker/go.mod`) on the PATH of the
deploy runner; this host installs it under `~/.local/go` with
`~/.local/bin/go` on the runner's `.path`. To restart by hand after updating
the checkout:

```bash
git pull --ff-only
bun run prod:worker   # expect: homehost-worker restarted on <sha>
```

## Tenant IPv6 gateway

Boxes reach the internet over IPv6 only while `incusbr0` holds the /64
gateway (`<IPV6_PREFIX>::ffff/64`, see `docs/networking.md`). Incus disables
IPv6 on the bridge on every daemon start, so a checker keeps it in place:
`homehost-brnet.sh` reads `IPV6_PREFIX` from `infra/private/worker.env`,
re-enables IPv6 on the bridge and re-adds the address when missing. It also
keeps the SSH gateway's public address `<IPV6_PREFIX>::22/128` on the bridge
and the nftables table `inet homehost_sshgw` that redirects `[::22]:22` to the
gateway's `:2222` (kitchen's own sshd holds `[::]:22`; `docs/ssh-gateway.md`).
It runs after every Incus start and every 30s, and logs only when it repairs
something. Install or update:

```bash
sudo install -m 0755 infra/host/homehost-brnet.sh /usr/local/sbin/homehost-brnet
sudo install -m 0644 infra/host/homehost-brnet.service infra/host/homehost-brnet.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl reenable homehost-brnet.service homehost-brnet.timer
sudo systemctl start homehost-brnet.timer homehost-brnet.service
journalctl -u homehost-brnet -n 5   # "incusbr0: restored ..." after a repair
```

## SSH gateway

`homehost-sshgw.service` (host systemd) runs the gateway built from
`apps/sshgw`; setup, DNS and router steps are in `docs/ssh-gateway.md`
("Setup"). `bun run prod:sshgw` builds it and restarts it only when the
binary or unit changed. The router forwards WAN TCP 22 to
`192.168.1.16:2222`; it must never forward to kitchen's own `:22`.

## Baked plan images

Plans launch from homehost-owned images in the `default` Incus project, not
from `images:`: `homehost/ubuntu-24.04/container`, `homehost/ubuntu-24.04/vm`
and `homehost/ubuntu-24.04/desktop-xfce` (the `image` field of each plan in
`packages/shared/src/plans.ts`). They carry everything every box used to
apt-install at first boot (`openssh-server`; on the desktop also XFCE and
KasmVNC), so cloud-init only does per-box config: users, keys, passwords,
the static v6, the KasmVNC user and TLS cert. Images ship without ssh host
keys, machine-id, cloud-init state, apt lists or a snakeoil cert; each box
generates its own.

`build-images.sh` launches each image from `images:`, upgrades and installs,
scrubs that per-box state, publishes it, moves the alias to the new build and
deletes the previous one. It is idempotent; a rerun picks up security
updates. The worker refuses (fails the job, no retry) a plan whose alias is
missing; `bun run host:check` and `bun run dev:check` report missing aliases.

Tenant projects have their own image store (`features.images`), so the
worker copies the current build into a tenant project on its next launch
there and deletes that project's older builds (see `ensureImage` in
`apps/worker/internal/incus/incus.go`). The copy is a database record: the
pool keeps one image volume per fingerprint. Build or rebuild by hand, and
install the weekly rebuild:

```bash
bash infra/host/build-images.sh                 # all; or: container vm desktop
sudo install -m 0755 infra/host/build-images.sh /usr/local/sbin/homehost-build-images
sudo install -m 0644 infra/host/homehost-images.service infra/host/homehost-images.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now homehost-images.timer
journalctl -u homehost-images -n 20               # "<alias> -> <fingerprint>" per image
```
