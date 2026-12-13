# Proxmox VE infrastructure (`infra/proxmox`)

Scripts, systemd units, and configuration templates for running Homehost on Proxmox VE with a dedicated control-plane VM (`homehost-cp`).

Full architecture, security model, configuration reference, and `kitchen` (Incus) migration runbook: **[`docs/proxmox.md`](../../docs/proxmox.md)**.

## Files at a glance

| File | Where it runs | Purpose |
|---|---|---|
| [`setup-proxmox.sh`](setup-proxmox.sh) | PVE host (root) | Creates isolated L2 tenant bridge (`vmbr1`), least-privilege role `HomehostWorker`, user `homehost@pve`, privsep API token `homehost@pve!worker`, and scoped ACLs |
| [`build-templates.sh`](build-templates.sh) | PVE host (root) | Bakes scrubbed Proxmox templates (`9001` container, `9002` container-gpu, `9003` vm, `9004` desktop) with SHA256 verification and linked-clone-safe atomic replacement |
| [`homehost-proxmox-templates.service`](homehost-proxmox-templates.service) / [`.timer`](homehost-proxmox-templates.timer) | PVE host (systemd) | Weekly (Sun 04:00) security-update template rebuild |
| [`control-plane-net.sh`](control-plane-net.sh) | `homehost-cp` VM (root) | Configures `vmbr1` gateway (`10.10.0.1/24` + `<IPV6_PREFIX>::ffff/64`), `dnsmasq` DHCPv4, IPv4 NAT, SSHGW `[::22]:22 -> :2222` DNAT, and nftables RFC1918/LAN/PVE `:8006` isolation |
| [`check-proxmox.sh`](check-proxmox.sh) | PVE host or `homehost-cp` | Read-only preflight probe (never mutates anything); auto-detects host vs control-plane mode |
| [`worker.proxmox.env.example`](worker.proxmox.env.example) | `homehost-cp` VM | Documented example for `infra/private/worker.env` (mode `0600`, never committed) |
| [`../worker/homehost-worker.proxmox.service`](../worker/homehost-worker.proxmox.service) | `homehost-cp` VM (systemd) | Hardened worker unit (no `incus-admin`, `ProtectSystem=strict`, `ReadWritePaths` limited to `infra/traefik/routes`) |

## Quickstart order

1. **On the Proxmox VE host** (as `root`):
   ```bash
   apt-get update && apt-get install -y jq genisoimage
   PVE_STORAGE=local-zfs PVE_BRIDGE=vmbr1 bash infra/proxmox/setup-proxmox.sh
   ```
   Copy `/etc/pve/pve-root-ca.pem` to `homehost-cp` (`infra/private/proxmox-ca.pem`) and store the printed token secret in `infra/private/proxmox-token.secret` (mode `0600`).

2. **Inside `homehost-cp`** (Ubuntu 24.04 VM with `ens18` on `vmbr0` and `ens19` on `vmbr1`):
   ```bash
   (umask 077 && ssh-keygen -t ed25519 -N '' -C homehost-worker \
     -f infra/private/proxmox-worker-ssh_ed25519)
   install -m 0600 infra/proxmox/worker.proxmox.env.example infra/private/worker.env
   # Fill in infra/private/worker.env, then configure tenant networking & isolation:
   sudo TENANT_IF=ens19 PVE_MGMT_IPS=<pve-host-v4>,<pve-host-v6> \
     bash infra/proxmox/control-plane-net.sh --env infra/private/worker.env
   ```

3. **Back on the Proxmox VE host** (copy `proxmox-worker-ssh_ed25519.pub` to `/etc/homehost/worker-ssh.pub`):
   ```bash
   WORKER_SSH_PUBKEY_FILE=/etc/homehost/worker-ssh.pub \
   WORKER_SSH_SOURCE_IP=10.10.0.1 \
   PVE_STORAGE=local-zfs PVE_BRIDGE=vmbr1 \
   bash infra/proxmox/build-templates.sh

   # Optional: install weekly rebuild timer (requires /etc/homehost/proxmox-templates.env)
   install -m 0755 infra/proxmox/build-templates.sh /usr/local/sbin/homehost-build-proxmox-templates
   install -m 0644 infra/proxmox/homehost-proxmox-templates.service \
     infra/proxmox/homehost-proxmox-templates.timer /etc/systemd/system/
   systemctl daemon-reload
   systemctl enable --now homehost-proxmox-templates.timer
   ```

4. **Inside `homehost-cp`** — pre-create `infra/traefik/routes` owned by the worker user **before** starting Traefik or `homehost-worker` (otherwise Docker creates it as `root:root` and the sandboxed worker cannot write route files), then build/install the hardened worker unit and verify:
   ```bash
   sudo install -d -o homehost -g homehost -m 0755 infra/traefik/routes
   go -C apps/worker build -trimpath -o apps/worker/bin/homehost-worker .
   sudo install -m 0644 infra/worker/homehost-worker.proxmox.service \
     /etc/systemd/system/homehost-worker.service
   sudo systemctl daemon-reload
   sudo systemctl enable --now homehost-worker.service

   bash infra/proxmox/check-proxmox.sh --control-plane
   ```
