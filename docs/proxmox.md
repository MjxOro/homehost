# Proxmox VE backend

Homehost can provision tenant containers, VMs, and KasmVNC desktops on **Proxmox VE** as an alternative to the default single-host Incus backend. Instead of installing Docker, Postgres, Traefik, the worker, and the SSH gateway directly on the hypervisor OS, the control plane runs inside a dedicated VM (`homehost-cp`) and talks to Proxmox over HTTPS using a least-privilege, privilege-separated API token.

All Proxmox automation scripts, templates, and example configs live in [`infra/proxmox/`](../infra/proxmox/README.md).

## Incus vs Proxmox VE

| Dimension                       | Incus (default, `WORKER_PROVIDER=incus`)                                                                                    | Proxmox VE (`WORKER_PROVIDER=proxmox`)                                                                                                                                                                                           |
| ------------------------------- | --------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Host OS cleanliness**         | Control plane (Docker, Postgres, Traefik, worker, SSHGW, WireGuard) shares the bare-metal Ubuntu host with tenant workloads | Hypervisor stays a stock Proxmox VE appliance; the entire control plane runs inside an isolated `homehost-cp` VM                                                                                                                 |
| **Tenant isolation**            | Incus projects (`tenant-*`), shared host kernel for LXCs, QEMU for VMs, bridge `incusbr0` directly on the host              | PVE Resource Pools (`tenant-*`, `tenant-dev-*`), unprivileged LXCs + KVM VMs on an L2-only bridge (`vmbr1`) with no PVE host IP, plus nftables RFC1918/LAN egress drops on `homehost-cp` and per-NIC PVE firewall (`firewall=1`) |
| **UI & operational visibility** | CLI-first (`incus list`, `incus monitor`); web UI optional                                                                  | Built-in Proxmox web UI: live CPU/RAM/disk graphs, task history, noVNC/serial consoles, pool & tag views, cluster support                                                                                                        |
| **Backups & snapshots**         | Manual ZFS/Incus snapshots or external tooling                                                                              | Native `vzdump`, Proxmox Backup Server (PBS) deduplicated incremental backups, scheduled retention per pool/tag                                                                                                                  |
| **Guest exec channel**          | Native Incus agent over local Unix socket (`/var/lib/incus/unix.socket`) for both VMs and LXCs                              | **QEMU VMs:** out-of-band `qemu-guest-agent` over virtio-serial via PVE API (survives tenant `ufw` changes). **LXCs:** dedicated worker ed25519 SSH/SFTP key pinned with `from=` + strict OpenSSH host-key pinning               |
| **GPU sharing**                 | Incus `nvidia.runtime=true` + `gpu` device via `nvidia-container-toolkit` on host                                           | Pre-baked unprivileged GPU LXC template (`9002`) with `dev0..devN` NVIDIA device nodes + host-matching `--no-kernel-modules` userspace libs; runtime clones never need `root@pam`                                                |
| **Multi-workload homelab**      | Dedicated host or manual coexistence on Ubuntu                                                                              | Cleanly shares one Proxmox box/cluster with unrelated VMs (e.g. k3s, NAS, home automation) thanks to VMID fencing + `homehost` tag guards                                                                                        |

## Control-plane VM topology

The Proxmox hypervisor holds two separate bridges:

- **`vmbr0` (management / home LAN):** PVE host management (`:8006`), your router/LAN, and `homehost-cp`'s uplink NIC (`ens18`). Tenant boxes are **never** attached to `vmbr0`.
- **`vmbr1` (isolated tenant bridge):** L2-only bridge on the PVE host (`bridge-ports none`, **no IP address on the PVE host**). Only `homehost-cp`'s second NIC (`ens19`) and Homehost tenant VMs/LXCs attach here.

`homehost-cp` acts as the tenant gateway (`10.10.0.1/24` DHCPv4 + IPv4 masquerade NAT, and `<IPV6_PREFIX>::ffff/64` routed over WireGuard `r64lan`), while running Traefik (`:80`/`:443`), `homehost-sshgw` (`:2222`, with WAN `:22` and `[<IPV6_PREFIX>::22]:22` redirected to `:2222`), Postgres (`127.0.0.1:55434`), API/Web, and `homehost-worker`.

```mermaid
flowchart LR
    inet["Internet (IPv4 WAN + Route64 /64 IPv6)"]
    router["Home Router (WAN :80/:443 -> cp, WAN :22 -> cp:2222)"]

    subgraph pve["Proxmox VE Hypervisor"]
        vmbr0["vmbr0 (Management / Home LAN + PVE API :8006)"]
        pveapi["PVE API :8006 (homehost@pve!worker + pve-root-ca.pem)"]

        subgraph cp["homehost-cp VM (Control Plane + Tenant Router)"]
            wg["WireGuard r64lan (Routed /64 IPv6)"]
            edge["Traefik Edge (:80/:443) + API/Web + Postgres (:55434)"]
            sshgw["homehost-sshgw (:2222, [::22]:22 DNAT)"]
            worker["homehost-worker (WORKER_PROVIDER=proxmox)"]
            fw["nftables inet homehost_tenant (NAT + DROP RFC1918/LAN/:8006) + dnsmasq DHCPv4"]
        end

        vmbr1["vmbr1 (Isolated Tenant L2 Bridge - No Host IP, 10.10.0.1/24 + IPV6_PREFIX::ffff/64)"]

        subgraph pool_prod["PVE Pool: tenant-<owner> (VMID 10000..19999, tag: homehost)"]
            vm1["Tenant KVM VMs (qemu-guest-agent exec, cloud-init)"]
            ct1["Tenant Unprivileged LXCs (pinned worker SSH exec)"]
            gpu1["Tenant GPU LXCs (shared NVIDIA dev0..devN)"]
        end

        subgraph pool_dev["PVE Pool: tenant-dev-<owner> (VMID 20000..29999, tag: homehost)"]
            dev1["Dev Tenant VMs & LXCs"]
        end

        tpl["Baked Templates (VMID 9001..9004, tag: homehost-template)"]
    end

    inet --> router
    router --> vmbr0
    inet -. "WG r64lan" .-> wg
    vmbr0 --> edge
    vmbr0 --> sshgw
    worker -- "HTTPS + TLS CA" --> pveapi
    pveapi -. "clone / power / qga" .-> pool_prod
    pveapi -. "clone / power / qga" .-> pool_dev
    tpl -. "linked clone" .-> pool_prod
    tpl -. "linked clone" .-> pool_dev
    edge --> fw
    sshgw --> fw
    worker -- "LXC SSH from 10.10.0.1" --> fw
    wg --> fw
    fw --> vmbr1
    vmbr1 --> pool_prod
    vmbr1 --> pool_dev
```

## Security model

### 1. Least-privilege Proxmox RBAC (zero `root@pam`)

`infra/proxmox/setup-proxmox.sh` creates a dedicated `@pve` user (`homehost@pve`), a custom role (`HomehostWorker`), and a privilege-separated API token (`homehost@pve!worker`, `--privsep 1`). Because privilege separation is enabled, effective permissions are the intersection of the user's ACLs and the token's ACLs; ACLs are granted to both on `/vms`, `/pool`, `/storage/<PROXMOX_STORAGE>`, and `/sdn`.

Exact `HomehostWorker` privileges (base set shared across Proxmox VE 8 and 9):

```text
VM.Allocate VM.Audit VM.Clone VM.Config.Cloudinit VM.Config.CPU VM.Config.Disk
VM.Config.Memory VM.Config.Network VM.Config.Options VM.Config.HWType
VM.PowerMgmt Datastore.AllocateSpace Datastore.Audit
Pool.Allocate Pool.Audit SDN.Use
```

Version-specific QEMU Guest Agent privileges (auto-selected by `setup-proxmox.sh` from `pveversion`, with `--pve-major <8|9>` override for dry-runs/testing):

- **Proxmox VE 8:** adds `VM.Monitor` (required for `agent/exec`, `agent/file-read`, and `agent/file-write`).
- **Proxmox VE 9+:** omits `VM.Monitor` (removed in PVE 9) and instead adds `VM.GuestAgent.Audit`, `VM.GuestAgent.FileRead`, `VM.GuestAgent.FileWrite`, and `VM.GuestAgent.Unrestricted` (required for `agent/exec`).

After an in-place Proxmox VE 8 → 9 upgrade, re-run `setup-proxmox.sh` on the host to migrate the `HomehostWorker` role cleanly to the PVE 9 privilege set.

Explicitly **never** granted:

- No `root@pam` user or token at runtime.
- No `Sys.Modify` or `Sys.Console` (the worker cannot modify host files, attach arbitrary host devices, or open a host shell).
- No `Permissions.Modify` (cannot escalate its own privileges or mint tokens).
- No `Datastore.Allocate` (cannot reconfigure or delete storage pools — only allocate/free guest disk volumes via `Datastore.AllocateSpace`).

The token secret is stored in a mode-`0600` file (`PROXMOX_TOKEN_SECRET_FILE`) rather than inline in shell history or world-readable config files.

### 2. Blast-radius guard: VMID fencing + mandatory `homehost` tag

A Proxmox host often runs other critical workloads (including `homehost-cp` itself, routers, NAS VMs, or a homelab Kubernetes cluster). Every worker mutation or exec call enforces two independent fences before touching any guest:

1. **VMID range fence:** the target VMID must lie strictly inside `[PROXMOX_VMID_MIN, PROXMOX_VMID_MAX]` (defaults: `10000..19999` for prod; `20000..29999` for dev). Baked templates (`9001..9004`) and your non-Homehost VMs (`100..999`) sit outside the fence and can never be modified or deleted by the worker.
2. **Mandatory tag fence:** the guest must carry the `homehost` tag before any power action, teardown, or exec call. Any manually created VM that happens to fall in the numeric range without the `homehost` tag is refused.

### 3. Strict TLS verification

Proxmox VE generates its own cluster CA at `/etc/pve/pve-root-ca.pem`. Copy that public PEM certificate to `homehost-cp` and point `PROXMOX_CA_CERT_FILE` at it so Go's TLS client verifies the hypervisor's certificate chain and hostname strictly while keeping `PROXMOX_TLS_INSECURE=false`. Never set `PROXMOX_TLS_INSECURE=true` in production; `check-proxmox.sh` refuses to report `READY` if TLS verification is disabled.

Note on certificate SANs: `/etc/pve/pve-root-ca.pem` signs each node's `/etc/pve/local/pve-ssl.pem` for the node's hostname, FQDN, and primary management IP. Make sure the host/IP in `PROXMOX_API_URL` matches a SAN in `pve-ssl.pem` (`openssl x509 -in /etc/pve/local/pve-ssl.pem -noout -text | grep -A1 'Subject Alternative Name'`).

### 4. Tenant network isolation (hard L2 + L3 boundary)

Running `homehost-cp` as the dedicated router for `vmbr1` delivers a major security improvement over hosting tenants directly on a LAN-attached hypervisor:

- **L2 isolation on the hypervisor:** `vmbr1` has `bridge-ports none` and **no host IP** on Proxmox VE. Tenant packets never terminate on the hypervisor's IP stack.
- **L3 isolation in `homehost-cp` (`control-plane-net.sh`):** the nftables table `inet homehost_tenant` hooks `input` and `forward` at `priority filter - 10` (evaluated **before** Docker's `ip filter` at priority `0`):
  - **Blocks all RFC1918 / private / link-local / CGNAT / ULA destinations** from `TENANT_IF` (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `169.254.0.0/16`, `100.64.0.0/10`, `fc00::/7`, `fe80::/10`) plus optional comma-separated `PVE_MGMT_IPS` (IPv4 and/or IPv6). If your home LAN also has native global unicast IPv6 (GUA), include those LAN prefixes in `BLOCKED_CIDRS_V6`. A compromised tenant box **cannot** reach your home LAN (`192.168.x.x`), your router admin UI, or the Proxmox VE API (`:8006`).
  - **Locks down `input` on `homehost-cp`:** tenant boxes on `vmbr1` can only talk to DHCPv4 (`udp/67`), ICMP/ICMPv6 (NDP), HTTP/HTTPS (`80`/`443`) scoped strictly to the tenant gateway IP (`10.10.0.1` / `<IPV6_PREFIX>::ffff`, never `homehost-cp`'s WAN/management IP), `[<IPV6_PREFIX>::22]:2222` (the rate-limited SSH gateway), and `established,related` return packets (from SSHGW, Traefik proxying KasmVNC/managed-service ports, or worker SSH exec). Control-plane SSH (`:22`) and internal ports are dropped from `vmbr1`.
  - **Allows only internet egress (survives Docker restarts):** tenant IPv4 egress is masqueraded out `WAN_IF`; routed `/64` IPv6 flows cleanly between `TENANT_IF` and WireGuard `r64lan`. `control-plane-net.sh` also installs and enables `homehost-docker-user.service` (`/usr/local/sbin/homehost-docker-user`) so Docker's `DOCKER-USER` forward rules persist across reboots and `docker.service` restarts.
- **Per-NIC Proxmox firewall (`PROXMOX_FIREWALL=true`):** every cloned tenant NIC gets `firewall=1`. Enabling the Proxmox datacenter firewall (with MAC filter + IP filter / DHCP-server drop for tenant NICs) prevents L2 ARP/ND/DHCP spoofing between tenants on `vmbr1`.
- **Guest IPv4 anti-SSRF guard (`net0` MAC pinning + `PROXMOX_TENANT_CIDR`):** guest-reported IPv4 addresses (from `qemu-guest-agent` or LXC interface inspection) are untrusted input — a compromised guest could otherwise add a secondary interface reporting `127.0.0.1`, `10.10.0.1`, or a management-LAN IP to redirect Traefik routes (`gui-*.yml`, `apps-<env>.yml`) or worker SSH. The worker matches guest-reported addresses strictly against the hypervisor-configured `net0` MAC address and, with `PROXMOX_TENANT_CIDR` (or `WORKER_TENANT_CIDR`, e.g. `10.10.0.0/24`), rejects any IPv4 outside the tenant bridge subnet or equal to `PROXMOX_WORKER_SSH_SOURCE_IP`.

### 5. Guest exec & SSH security

Boxes remain **keys-only** (`/etc/ssh/sshd_config.d/01-homehost.conf`: `PasswordAuthentication no`, `KbdInteractiveAuthentication no`, `PermitRootLogin prohibit-password`). The one-time SSH password is checked only at `homehost-sshgw` ([ssh-gateway.md](ssh-gateway.md)) and is never set on any box.

- **QEMU VMs (`vm`, `desktop`):** the worker executes commands and reads/writes files out-of-band via `qemu-guest-agent` over virtio-serial (`POST /nodes/{node}/qemu/{vmid}/agent/exec`, `file-read`, `file-write`). No SSH connection is required for worker orchestration, so provisioning, recipes, agent execs (`machine_execs`), and SSH reconcile keep working even if a tenant enables `ufw` or misconfigures `sshd`.
- **Unprivileged LXC containers (`container`, `container-gpu`):** Proxmox exposes no guest-exec API for LXCs to non-root API tokens (`Sys.Console` is deliberately withheld). Instead:
  1. `build-templates.sh` bakes a dedicated worker ed25519 public key into `/etc/ssh/homehost/root.keys` pinned with `from="<PROXMOX_WORKER_SSH_SOURCE_IP>"` (e.g. `10.10.0.1`), along with keys-only `01-homehost.conf` and `homehost-ssh-hostkeys.service` (which runs `ssh-keygen -A` during early boot before `ssh.socket`/`ssh.service` open port 22 so every clone gets unique host keys).
  2. The worker holds the corresponding mode-`0600` private key (`PROXMOX_WORKER_SSH_KEY_FILE`), derives its public key automatically, and enforces `PROXMOX_WORKER_SSH_SOURCE_IP` at startup.
  3. **Strict host-key verification (no steady-state TOFU):** TOFU occurs strictly once during initial provisioning bootstrap, verified against the host keys captured by the SSH baseline script and persisted in `server_requests.ssh_host_keys`. Every steady-state LXC operation — including all agent `machine_execs` — strictly requires pinned `ssh_host_keys` with **no TOFU fallback**; any missing or mismatched host key is rejected immediately.

### 6. GPU sharing security boundary

`container-gpu` plans share a host NVIDIA GPU across unprivileged LXCs without ever granting the runtime worker `root@pam` or `Sys.Modify`:

- **Pre-baked at template-build time (as host admin):** `build-templates.sh container-gpu` runs on the Proxmox host as root, enumerates the host's `/dev/nvidia*` character devices (`/dev/nvidia0`, `/dev/nvidiactl`, `/dev/nvidia-uvm`, `/dev/nvidia-uvm-tools`, `/dev/nvidia-modeset`, `/dev/nvidia-caps/*`), attaches them via unprivileged LXC `dev0..devN` entries (`uid=0,gid=44,mode=0660`), and installs **host-version-matched NVIDIA userspace libraries strictly with `--no-kernel-modules`** (refusing kernel module installation inside the container).
- **Least-privilege runtime clones:** when `homehost@pve!worker` clones template `9002` (`homehost-ubuntu-2404-container-gpu`), Proxmox inherits the template's pre-approved `dev0..devN` device config while keeping the container unprivileged (`unprivileged: 1`). The worker never modifies host device mappings at runtime.
- **Mutual exclusivity with PCIe passthrough:** a physical NVIDIA GPU can run in **either** host-driver mode (bound to `nvidia` on the PVE host, shared across unprivileged GPU LXCs via template `9002`) **or** VFIO PCIe passthrough mode (bound to `vfio-pci` for exclusive attachment to a single KVM VM, such as a k3s GPU worker node) — **not both simultaneously** (absent enterprise vGPU/SR-IOV licensing). On a single-GPU host, pick one mode; on a multi-GPU host, you can bind one card to `vfio-pci` for VM passthrough and keep another on the host `nvidia` driver for Homehost GPU LXCs.
- **Time-sliced sharing:** GPU LXCs share VRAM and compute on the host card (just like Incus `nvidia.runtime`), capped host-wide by `GPU_SERVER_LIMIT` (`packages/shared/src/control-plane.ts`).

### 7. Hardened worker systemd unit

On `homehost-cp`, [`infra/worker/homehost-worker.proxmox.service`](../infra/worker/homehost-worker.proxmox.service) runs without `Group=incus-admin` and locks down the worker with `ProtectSystem=strict`, `ProtectHome=read-only`, `ReadWritePaths` restricted solely to `infra/traefik/routes`, `NoNewPrivileges=true`, `PrivateTmp=true`, `PrivateDevices=true`, `CapabilityBoundingSet=`, `MemoryDenyWriteExecute=true`, and `@system-service` syscall filtering.

## Configuration reference (worker contract)

See [`infra/proxmox/worker.proxmox.env.example`](../infra/proxmox/worker.proxmox.env.example) for a copyable starting point.

| Variable                         | Default                              | Description                                                                                                                                                                                                      |
| -------------------------------- | ------------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `WORKER_PROVIDER`                | `incus`                              | Set to `proxmox` to enable the Proxmox VE backend                                                                                                                                                                |
| `PROXMOX_API_URL`                | _(required)_                         | `https://<pve-host>:8006` (HTTPS strictly required)                                                                                                                                                              |
| `PROXMOX_NODE`                   | _(required)_                         | Target Proxmox node name                                                                                                                                                                                         |
| `PROXMOX_TOKEN_ID`               | _(required)_                         | Least-privilege token ID, e.g. `homehost@pve!worker` (never `root@pam`)                                                                                                                                          |
| `PROXMOX_TOKEN_SECRET_FILE`      | _(recommended)_                      | Path to mode-`0600` file holding the API token secret (preferred in prod)                                                                                                                                        |
| `PROXMOX_TOKEN_SECRET`           | _(avoid in prod)_                    | Inline API token secret (fallback if `_FILE` is unset)                                                                                                                                                           |
| `PROXMOX_CA_CERT_FILE`           | _(system store)_                     | Path to PEM CA certificate copied from `/etc/pve/pve-root-ca.pem`                                                                                                                                                |
| `PROXMOX_TLS_INSECURE`           | `false`                              | Never set `true` in production                                                                                                                                                                                   |
| `PROXMOX_STORAGE`                | `local-zfs`                          | Target storage pool (`local-zfs`, `local-lvm`, etc.)                                                                                                                                                             |
| `PROXMOX_BRIDGE`                 | `vmbr1`                              | Dedicated isolated tenant bridge (never `vmbr0`)                                                                                                                                                                 |
| `PROXMOX_VLAN_TAG`               | _(unset)_                            | Optional 802.1Q VLAN tag (`1..4094`) on tenant NICs                                                                                                                                                              |
| `PROXMOX_TENANT_CIDR`            | _(recommended)_                      | Optional tenant IPv4 CIDR (e.g. `10.10.0.0/24`; alias `WORKER_TENANT_CIDR`); rejects guest-reported IPv4s outside the subnet or matching `PROXMOX_WORKER_SSH_SOURCE_IP` (anti-SSRF alongside `net0` MAC pinning) |
| `PROXMOX_VMID_MIN`               | `10000`                              | Lower bound of worker VMID fence (dev: e.g. `20000`)                                                                                                                                                             |
| `PROXMOX_VMID_MAX`               | `19999`                              | Upper bound of worker VMID fence (dev: e.g. `29999`); must not overlap `9001..9004`                                                                                                                              |
| `PROXMOX_FULL_CLONE`             | `false`                              | `false` uses fast linked clones on ZFS / thin-LVM; set `true` on storage without linked clones                                                                                                                   |
| `PROXMOX_FIREWALL`               | `true`                               | Sets `firewall=1` on every cloned tenant NIC                                                                                                                                                                     |
| `PROXMOX_TEMPLATE_CONTAINER`     | `homehost-ubuntu-2404-container`     | Baked LXC template name (default VMID `9001`)                                                                                                                                                                    |
| `PROXMOX_TEMPLATE_CONTAINER_GPU` | `homehost-ubuntu-2404-container-gpu` | Baked GPU LXC template name (default VMID `9002`)                                                                                                                                                                |
| `PROXMOX_TEMPLATE_VM`            | `homehost-ubuntu-2404-vm`            | Baked KVM VM template name (default VMID `9003`)                                                                                                                                                                 |
| `PROXMOX_TEMPLATE_DESKTOP_XFCE`  | `homehost-ubuntu-2404-desktop-xfce`  | Baked XFCE + KasmVNC desktop VM template name (default VMID `9004`)                                                                                                                                              |
| `PROXMOX_WORKER_SSH_KEY_FILE`    | _(required for LXC)_                 | Mode-`0600` ed25519 private key for LXC SSH/SFTP exec                                                                                                                                                            |
| `PROXMOX_WORKER_SSH_SOURCE_IP`   | _(required with key)_                | Control-plane IP on `vmbr1` (e.g. `10.10.0.1`), pinned via `from="..."`                                                                                                                                          |
| `SSH_GATEWAY_SOURCE_IP`          | _(required with SSHGW)_              | Control-plane IP on `vmbr1` (`10.10.0.1`, replacing Incus's `10.0.0.1`)                                                                                                                                          |
| `PROXMOX_EXTRA_NODES_FILE`       | _(unset)_                            | Mode-`0600` JSON array of extra Proxmox nodes; when set the worker runs a multi-node `proxmox.Pool` (see [Multi-node pool](#multi-node-pool))                                                                      |
| `PROXMOX_GPU`                    | `false`                              | Primary node scheduling attribute (multi-node only): `true` if it can host GPU LXCs                                                                                                                              |
| `PROXMOX_MAX_MEMORY_MB`          | `0`                                  | Primary node memory cap for scheduling; `0` means uncapped (ranked with a 64 GiB default capacity)                                                                                                               |
| `PROXMOX_WEIGHT`                 | `1`                                  | Primary node relative capacity weight when ranking utilization                                                                                                                                                   |

### Baked templates

| Kind            | Default VMID | Canonical Name                       | Tag                 | Contents                                                                                                                                         |
| --------------- | ------------ | ------------------------------------ | ------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------ |
| `container`     | `9001`       | `homehost-ubuntu-2404-container`     | `homehost-template` | Ubuntu 24.04 unprivileged LXC, `nesting=1`, `openssh-server`, keys-only `01-homehost.conf`, pinned worker key, `homehost-ssh-hostkeys.service`   |
| `container-gpu` | `9002`       | `homehost-ubuntu-2404-container-gpu` | `homehost-template` | Same as `container` + `dev0..devN` `/dev/nvidia*` (`uid=0,gid=44,mode=0660`) + host-matched `--no-kernel-modules` NVIDIA userspace libs          |
| `vm`            | `9003`       | `homehost-ubuntu-2404-vm`            | `homehost-template` | Official SHA256-verified Ubuntu 24.04 cloud image, virtio-scsi, `qemu-guest-agent`, `openssh-server`, cloud-init `ide2`, `fstrim_cloned_disks=1` |
| `desktop`       | `9004`       | `homehost-ubuntu-2404-desktop-xfce`  | `homehost-template` | Same as `vm` + `xfce4`, `tigervnc-standalone-server`, `dbus-x11`, `ssl-cert`, `websockify`, `xauth`, `sudo`, KasmVNC `1.3.3`                     |

## Multi-node pool

A standalone Proxmox VE node (e.g. a gaming PC with a GPU) can join the pool as an extra scheduling target without clustering it with the primary host. Set `PROXMOX_EXTRA_NODES_FILE` to a mode-`0600` JSON file listing extra nodes; when unset the worker stays a single-node `*proxmox.Client` exactly as before.

```json
[
  {
    "apiUrl": "https://<pve-secondary-host>:8006",
    "node": "<pve-secondary-node>",
    "tokenSecretFile": "/home/homehost/projects/homehost/infra/private/proxmox-secondary-token.secret",
    "caCertFile": "/home/homehost/projects/homehost/infra/private/proxmox-secondary-ca.pem",
    "storage": "local-lvm",
    "gpu": true,
    "maxMemoryMb": 12288,
    "weight": 1,
    "templates": {
      "homehost/ubuntu-24.04/container": "homehost-ubuntu-2404-container",
      "homehost/ubuntu-24.04/container-gpu": "homehost-ubuntu-2404-container-gpu"
    }
  }
]
```

Each entry requires `apiUrl`, `node`, and `storage`, plus a token (`tokenSecretFile` preferred, or `tokenSecret`; both together are refused) and a least-privilege `HomehostWorker` token on that node — `root@pam!` tokens are refused. Optional fields inherit from the primary config: `tokenId`, `bridge`, `vlanTag`, `vmidMin`, `vmidMax`, `fullClone`, `firewall`, `tlsInsecure`, `caCertFile`, and `templates` (per-node `templates` merge over the primary map). `EnvTag`, `WorkerSSHKey`, `HostKeys`, `TenantCIDR`, and `ExcludeIP` are always shared and cannot be overridden per node. Primary-node scheduling attributes come from `PROXMOX_GPU` / `PROXMOX_MAX_MEMORY_MB` / `PROXMOX_WEIGHT`.

Scheduling and routing:

- `EnsureProject` runs on every node with a 10s per-node timeout and succeeds if at least one node accepts the pool; unreachable nodes are logged and skipped.
- `Launch` probes all nodes concurrently (one `/cluster/resources?type=vm` call each, needing no extra RBAC), filters to reachable nodes that have the required template and — for `spec.GPU` — `gpu: true`, skips nodes whose running guest memory (`maxmem` of all running non-template guests, including non-Homehost VMs) plus the request exceeds `maxMemoryMb`, and picks the lowest utilization `usedMemMiB / (effectiveCapacity * weight)` (uncapped nodes use a 64 GiB effective capacity). Missing templates on all reachable nodes return `worker.ErrImageMissing`. An instance that already exists on a reachable node is delegated there to keep launch idempotent.
- All later operations (`Exists`, `State`, `SetPower`, `Delete`, `Exec`, `Run`, `ReadFile`, `WriteFile`) resolve the owning node through an in-memory `project/name` cache (verified with `Exists`), falling back to a scan of all nodes. If a node is unreachable and the guest is not found on the reachable ones, the pool returns the transport error instead of a false `worker.ErrNotFound`.

**Networking:** the standalone node must join the same tenant L2 as the primary host's `vmbr1` — e.g. a VXLAN tunnel or a dedicated VLAN trunk carrying the tenant bridge — so tenant IPv4/IPv6 addresses, the SSH gateway (`from="10.10.0.1"`), and Traefik routes stay reachable regardless of which node hosts a guest. Never attach `vmbr1` to `vmbr0`/the home LAN. Because the standalone node is not in a Proxmox cluster, the worker's blast-radius fence (VMID range + `homehost` tag + project pool) is enforced independently per node by each `Client`.

## Fresh Proxmox VE setup

### Step 1: Prepare the Proxmox VE host

SSH to the Proxmox VE host as `root`:

```bash
# Install jq and genisoimage (needed for template baking & checks)
apt-get update && apt-get install -y jq genisoimage

# Dry-run first, then create vmbr1 + HomehostWorker role + homehost@pve!worker token
PVE_STORAGE=local-zfs PVE_BRIDGE=vmbr1 bash infra/proxmox/setup-proxmox.sh --dry-run
PVE_STORAGE=local-zfs PVE_BRIDGE=vmbr1 bash infra/proxmox/setup-proxmox.sh
```

Save the one-time API token secret printed by `setup-proxmox.sh` (or pass `--token-out /root/proxmox-token.secret` and move it securely to `homehost-cp`).

### Step 2: Provision the `homehost-cp` control-plane VM

Create an Ubuntu 24.04 VM on Proxmox (e.g. VMID `200`, outside `10000..29999`, 2–4 vCPU, 4–8 GiB RAM, 40+ GiB disk) with **two virtio NICs**:

- `net0` (`ens18`): `bridge=vmbr0` (static LAN IP, e.g. `192.168.1.20/24`, default gateway = home router)
- `net1` (`ens19`): `bridge=vmbr1` (no DHCP; configured by `control-plane-net.sh`)

Inside `homehost-cp`, install Docker, Go (per `apps/worker/go.mod`), Bun, `dnsmasq`, `nftables`, `wireguard`, `jq`, and clone the repo. Keep `homehost-cp`'s own `sshd` keys-only.

### Step 3: Copy CA cert, token secret, and mint worker SSH key

On the PVE host, copy `/etc/pve/pve-root-ca.pem` to `homehost-cp`:

```bash
scp /etc/pve/pve-root-ca.pem <cp-user>@<homehost-cp>:~/projects/homehost/infra/private/proxmox-ca.pem
```

Inside `homehost-cp`:

```bash
cd ~/projects/homehost
mkdir -p infra/private

# Store the PVE API token secret (mode 0600)
(umask 077 && cat > infra/private/proxmox-token.secret)
# paste secret, Ctrl-D

# Generate the dedicated worker ed25519 keypair for LXC exec (mode 0600)
(umask 077 && ssh-keygen -t ed25519 -N '' -C homehost-worker \
  -f infra/private/proxmox-worker-ssh_ed25519)

# Create infra/private/worker.env from the example (mode 0600)
install -m 0600 infra/proxmox/worker.proxmox.env.example infra/private/worker.env
# Edit infra/private/worker.env and fill in every <...> placeholder
```

### Step 4: Configure control-plane networking, DHCPv4, NAT & tenant isolation

Inside `homehost-cp`:

```bash
# Include both IPv4 and IPv6 PVE management IPs in PVE_MGMT_IPS; if your home
# LAN has native GUA IPv6 prefixes, also add them to BLOCKED_CIDRS_V6.
sudo TENANT_IF=ens19 PVE_MGMT_IPS=<pve-host-v4>,<pve-host-v6> \
  bash infra/proxmox/control-plane-net.sh --env infra/private/worker.env
```

Verify that `ens19` holds `10.10.0.1/24` (plus `<IPV6_PREFIX>::ffff/64` and `<IPV6_PREFIX>::22/128`), `dnsmasq` is serving DHCPv4 on `ens19`, `homehost-docker-user.service` is enabled, and `sudo nft list table inet homehost_tenant` shows the RFC1918/LAN drop rules.

### Step 5: Bake templates on the Proxmox VE host

Copy the **public** worker SSH key (`proxmox-worker-ssh_ed25519.pub`) to the PVE host (never copy the private key to the PVE host!):

```bash
# On homehost-cp:
scp infra/private/proxmox-worker-ssh_ed25519.pub root@<pve-host>:/etc/homehost/worker-ssh.pub
```

On the PVE host:

```bash
mkdir -p /etc/homehost
chmod 0700 /etc/homehost
cat >/etc/homehost/proxmox-templates.env <<'EOF'
PVE_STORAGE=local-zfs
PVE_BRIDGE=vmbr1
WORKER_SSH_PUBKEY_FILE=/etc/homehost/worker-ssh.pub
WORKER_SSH_SOURCE_IP=10.10.0.1
EOF
chmod 0600 /etc/homehost/proxmox-templates.env

# Bake container, vm, desktop (and container-gpu automatically if /dev/nvidia0 exists)
set -a && source /etc/homehost/proxmox-templates.env && set +a
bash infra/proxmox/build-templates.sh

# Install the weekly security-update rebuild timer
install -m 0755 infra/proxmox/build-templates.sh /usr/local/sbin/homehost-build-proxmox-templates
install -m 0644 infra/proxmox/homehost-proxmox-templates.service \
  infra/proxmox/homehost-proxmox-templates.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now homehost-proxmox-templates.timer
```

### Step 6: Start control plane, SSH gateway, and Proxmox worker

Inside `homehost-cp`:

```bash
# 0. Pre-create infra/traefik/routes owned by the worker user BEFORE starting
# Traefik or homehost-worker (otherwise Docker auto-creates it as root:root and
# the sandboxed worker fails on ReadWritePaths / permission denied).
sudo install -d -o homehost -g homehost -m 0755 infra/traefik/routes

# 1. Start Traefik edge and prod stack (Postgres + API + Web)
bun run prod:build && bun run prod:up

# 2. Set up SSH gateway keys (update SSHGW_SOURCE_IP=10.10.0.1 in infra/private/sshgw.env)
bash infra/sshgw/setup.sh
sed -i 's/^SSHGW_SOURCE_IP=.*/SSHGW_SOURCE_IP=10.10.0.1/' infra/private/sshgw.env
sed -i 's/^SSH_GATEWAY_SOURCE_IP=.*/SSH_GATEWAY_SOURCE_IP=10.10.0.1/' infra/private/worker.env
bun run prod:sshgw

# 3. Build and install the hardened Proxmox worker unit
go -C apps/worker build -trimpath -o apps/worker/bin/homehost-worker .
sudo install -m 0644 infra/worker/homehost-worker.proxmox.service \
  /etc/systemd/system/homehost-worker.service
# (Adjust User=/Group=/WorkingDirectory=/paths via drop-in if user != homehost)
sudo systemctl daemon-reload
sudo systemctl enable --now homehost-worker.service
journalctl -u homehost-worker -n 30   # expect: worker up

# 4. Run read-only preflight checks on both control plane and PVE host
bash infra/proxmox/check-proxmox.sh --control-plane
```

## Migrating from Incus (`kitchen`) to Proxmox VE

This runbook migrates an existing single-host Incus installation (such as `kitchen`) onto Proxmox VE with a clean rollback path.

### Phase 1: Inventory & parallel bring-up (zero downtime)

1. Build the Proxmox host, `homehost-cp` VM, `vmbr1`, RBAC token, baked templates (`9001..9004`), and `control-plane-net.sh` using the Fresh Setup steps above. Leave `homehost-worker` and `homehost-sshgw` **stopped** on `homehost-cp` until cutover.
2. On `kitchen`, inventory active boxes and projects:
   ```bash
   incus project list
   incus list --all-projects
   psql "postgres://homehost:<password>@127.0.0.1:55434/homehost" \
     -c "SELECT id, status, plan_id, subdomain, instance_name, ipv6 FROM server_requests WHERE status NOT IN ('deleted','rejected');"
   ```
3. Verify `bash infra/proxmox/check-proxmox.sh --host` (on PVE) and `--control-plane` (on `homehost-cp`) both pass all Proxmox API and template checks.

### Phase 2: Migrate secrets, WireGuard, Traefik ACME, and SSHGW keys

Preserving the SSH gateway host key (`host_ed25519`) prevents `REMOTE HOST IDENTIFICATION HAS CHANGED` warnings for every user connecting to `ssh.<base>`. Preserving `acme.json` avoids Let's Encrypt rate limits on cutover.

Copy from `kitchen` to `homehost-cp` (keep mode `0600` on every secret file):

- `infra/private/prod.env` (OAuth, session secret, `IPV6_PREFIX`, `OPERATOR_EMAILS`)
- `infra/private/traefik.env` (`CF_DNS_API_TOKEN`, `ACME_EMAIL`)
- `infra/traefik/letsencrypt/acme.json` (mode `0600`)
- `infra/private/sshgw/host_ed25519` and `host_ed25519.pub`
- `infra/private/sshgw/upstream_ed25519` and `upstream_ed25519.pub`
- `/etc/wireguard/r64lan.conf` (do **not** enable `wg-quick@r64lan` on `homehost-cp` until you stop it on `kitchen`, or the two peers will fight over the same WireGuard session!)

Update `infra/private/sshgw.env` and `infra/private/worker.env` on `homehost-cp`:

- Set `SSHGW_SOURCE_IP=10.10.0.1` and `SSH_GATEWAY_SOURCE_IP=10.10.0.1` (Proxmox `vmbr1` uses `10.10.0.1/24` instead of Incus `10.0.0.1/24`).
- Set `WORKER_PROVIDER=proxmox` and all `PROXMOX_*` variables from `worker.proxmox.env.example`.

### Phase 3: Quiesce `kitchen` and dump/restore Postgres

Start your maintenance window:

```bash
# On kitchen: stop the worker and SSH gateway so no jobs or sessions mutate DB state
sudo systemctl stop homehost-worker homehost-sshgw
# Stop API so no new requests arrive during pg_dump
docker compose -f infra/prod/compose.yml stop api web

# Dump the production database from kitchen (loopback :55434)
pg_dump --format=custom --no-owner --no-acl \
  "postgres://homehost:<password>@127.0.0.1:55434/homehost" \
  -f /tmp/homehost-prod-migration.dump
chmod 0600 /tmp/homehost-prod-migration.dump
```

Transfer `/tmp/homehost-prod-migration.dump` to `homehost-cp` over `scp`, then restore:

```bash
# On homehost-cp: start only Postgres first
docker compose -f infra/prod/compose.yml up -d postgres
# Wait for healthy, then restore
pg_restore --clean --if-exists --no-owner --no-acl \
  -d "postgres://homehost:<password>@127.0.0.1:55434/homehost" \
  /tmp/homehost-prod-migration.dump
shred -u /tmp/homehost-prod-migration.dump
```

### Phase 4: Choose box migration strategy (Option A vs Option B)

#### Option A: Clean cutover / reprovision (recommended)

Best when boxes are ephemeral dev/lab environments or tenants can back up their own data before cutover:

1. Mark legacy Incus boxes torn down or reprovision them from the panel after cutover so every box starts clean on baked Proxmox templates (`9001..9004`) with fresh linked clones, `homehost` tags, `tenant-<owner>` pools, `qemu-guest-agent`, and `from="10.10.0.1"` SSH keys.
2. Zero legacy Incus disk/driver artifacts, fastest cutover, and full parity with weekly template rebuilds.

#### Option B: Import existing Incus VMs and containers into Proxmox VE

Use this when specific long-lived tenant VMs or containers must keep their exact disk contents. Perform imports on the Proxmox host as `root`, assigning each imported guest an unused VMID inside `10000..19999`, the `homehost` tag, the tenant's PVE Resource Pool (`tenant-<owner>`), and a NIC on `vmbr1`:

**Importing an Incus KVM VM (`qm importdisk`):**

1. On `kitchen`, stop the Incus VM cleanly and export its root volume to raw disk:
   ```bash
   incus --project tenant-<owner> stop <instance>
   # Locate its ZFS zvol (or use `incus export` and extract backup/virtual-machine.img):
   dd if=/dev/zvol/homehost/virtual-machines/tenant-<owner>_<instance>.block \
     of=/tmp/<instance>.raw bs=4M status=progress
   ```
2. Copy `/tmp/<instance>.raw` to the Proxmox VE host, pick a free VMID (e.g. `10050`), ensure pool `tenant-<owner>` exists (`pvesh create /pools --poolid tenant-<owner>`), and import:
   ```bash
   qm create 10050 --name "<instance>" --pool "tenant-<owner>" \
     --ostype l26 --cores 4 --memory 4096 --cpu host \
     --scsihw virtio-scsi-single --serial0 socket --vga serial0 \
     --net0 "virtio,bridge=vmbr1,firewall=1" \
     --agent enabled=1,fstrim_cloned_disks=1 \
     --tags homehost
   qm importdisk 10050 /tmp/<instance>.raw local-zfs
   qm set 10050 --scsi0 local-zfs:vm-10050-disk-0,discard=on,iothread=1,ssd=1 \
     --boot order=scsi0 --ide2 local-zfs:cloudinit
   qm start 10050
   ```
3. Open console (`qm terminal 10050`), install `qemu-guest-agent` (`apt-get update && apt-get install -y qemu-guest-agent && systemctl enable --now qemu-guest-agent`), and update `/etc/ssh/homehost/root.keys` source IP from `10.0.0.1` to `10.10.0.1` (the worker's 30s `sshreconcile` loop also converges `root.keys` automatically once `qemu-guest-agent` is up).

**Importing an Incus container (`pct create`):**

1. On `kitchen`, stop the Incus container and tar its rootfs:
   ```bash
   incus --project tenant-<owner> stop <instance>
   incus --project tenant-<owner> export <instance> /tmp/<instance>.tar.zst --optimized-storage=false
   ```
2. On the Proxmox host, extract the rootfs directory from the Incus backup tarball and repack a clean rootfs tarball suitable for `pct create` (so `/` is at the archive root, not `backup/container/rootfs/`):
   ```bash
   mkdir -p /tmp/import-<instance>
   tar --zstd -xf /tmp/<instance>.tar.zst -C /tmp/import-<instance>
   tar --numeric-owner --xattrs --acls -C /tmp/import-<instance>/backup/container/rootfs \
     --zstd -cf /var/lib/vz/template/cache/import-<instance>.tar.zst .
   rm -rf /tmp/import-<instance>
   ```
3. Create the unprivileged LXC on Proxmox (e.g. VMID `10051`) in pool `tenant-<owner>` with tag `homehost`:
   ```bash
   pvesh create /pools --poolid "tenant-<owner>" 2>/dev/null || true
   pct create 10051 local:vztmpl/import-<instance>.tar.zst \
     --hostname "<instance>" --pool "tenant-<owner>" \
     --unprivileged 1 --features nesting=1 --ostype ubuntu \
     --cores 2 --memory 2048 --swap 0 --rootfs local-zfs:20 \
     --net0 "name=eth0,bridge=vmbr1,ip=dhcp,firewall=1" \
     --tags homehost
   pct start 10051
   ```
4. Inside the container (`pct exec 10051 -- ...`), add the pinned worker key (`from="10.10.0.1" ... homehost-worker`) and updated gateway key (`from="10.10.0.1" ... homehost-gateway`) to `/etc/ssh/homehost/root.keys`, verify `/etc/netplan/60-homehost-v6.yaml` has the box's static IPv6 + gateway `<IPV6_PREFIX>::ffff`, then delete `/var/lib/vz/template/cache/import-<instance>.tar.zst`.

### Phase 5: Network, WireGuard, and DNS cutover

1. **Move WireGuard `r64lan`:**
   - On `kitchen`: `sudo systemctl disable --now wg-quick@r64lan`
   - On `homehost-cp`: `sudo systemctl enable --now wg-quick@r64lan`
   - Re-run `sudo TENANT_IF=ens19 bash infra/proxmox/control-plane-net.sh --env infra/private/worker.env` on `homehost-cp` so `<IPV6_PREFIX>::ffff/64`, `<IPV6_PREFIX>::22/128`, and nftables rules are verified live.
2. **Start services on `homehost-cp`:**
   ```bash
   bun run prod:build && bun run prod:up
   bun run prod:sshgw
   sudo systemctl enable --now homehost-worker.service
   ```
3. **Flip router port forwards:**
   - Router WAN TCP `80` & `443` → `<homehost-cp LAN IP>:80` & `:443`
   - Router WAN TCP `22` → `<homehost-cp LAN IP>:2222` (never `:22`!)
4. **Verify DNS & end-to-end paths:**
   - `A` records (`homehost.<base>`, `*.homehost.<base>`, `ssh.<base>`) still match your WAN IPv4 (no change needed if behind the same router).
   - `AAAA` record for `ssh.<base>` matches `<IPV6_PREFIX>::22`.
   - Test panel HTTPS (`https://homehost.<base>/api/health`), SSH gateway (`ssh <handle>@ssh.<base>`), direct IPv6 SSH (`ssh root@<box>.<base>`), and provisioning one new test container + one test VM.
   - Verify tenant isolation from inside a test box:
     - `curl -sI https://1.1.1.1` succeeds (internet egress works).
     - `curl -sk --max-time 3 https://<pve-host-ip>:8006` times out / drops (Proxmox API unreachable from tenants).
     - `ping -c 1 -W 2 <router-lan-ip>` drops (home LAN unreachable from tenants).

### Rollback checklist

Keep `kitchen` powered on (with `homehost-worker`, `homehost-sshgw`, `wg-quick@r64lan`, and prod compose stopped) for 24–72 hours until cutover is validated. To roll back cleanly:

1. On `homehost-cp`: stop `homehost-worker`, `homehost-sshgw`, `wg-quick@r64lan`, and `infra/prod/compose.yml`.
2. Flip router port forwards (`80`, `443`, `22 -> :2222`) back to `kitchen`'s LAN IP.
3. On `kitchen`: `sudo systemctl enable --now wg-quick@r64lan`, `sudo systemctl start homehost-brnet.service`, start `infra/prod/compose.yml`, then `sudo systemctl start homehost-sshgw homehost-worker`.
4. Confirm `journalctl -u homehost-worker -n 20` logs `worker up` and panel/SSH gateway traffic resumes.

## Operations & troubleshooting

- **Preflight probe anytime:** run `bash infra/proxmox/check-proxmox.sh --host` on the PVE host or `bash infra/proxmox/check-proxmox.sh --control-plane` on `homehost-cp` (100% read-only).
- **Weekly template rebuilds & linked clones:** `homehost-proxmox-templates.timer` rebuilds templates every Sunday at 04:00 UTC. If active tenant linked clones still reference the previous template's disk snapshot on ZFS/thin-LVM, `build-templates.sh` renames the old template to `<name>-retired-<timestamp>` (tag `homehost-template-retired`) and immediately publishes the new template under the canonical name. Once the last clone of a retired template is torn down, the next run garbage-collects it automatically.
- **PVE TLS certificate rotation:** `/etc/pve/pve-root-ca.pem` is valid for 10 years by default; node leaf certs (`pve-ssl.pem`) renew automatically under the same CA. If you ever regenerate the cluster CA, re-copy `/etc/pve/pve-root-ca.pem` to `PROXMOX_CA_CERT_FILE` on `homehost-cp` and restart `homehost-worker`.
- **Host NVIDIA driver upgrade:** whenever you upgrade the NVIDIA driver on the Proxmox host, re-run `build-templates.sh container-gpu` so the GPU LXC template's `--no-kernel-modules` userspace libraries match the new host kernel driver version.
- **Proxmox VE 8 → 9 upgrade:** re-run `bash infra/proxmox/setup-proxmox.sh` on the PVE host after upgrading to PVE 9 so the `HomehostWorker` role switches from the removed `VM.Monitor` privilege to `VM.GuestAgent.Audit`, `VM.GuestAgent.FileRead`, `VM.GuestAgent.FileWrite`, and `VM.GuestAgent.Unrestricted`.
