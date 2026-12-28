#!/usr/bin/env bash
# Bakes the homehost-owned Proxmox VE templates every plan clones from, so
# first boot only does per-box config (users, keys, passwords, static v6,
# KasmVNC user) instead of apt. Proxmox twin of infra/host/build-images.sh.
#
# Templates built (default target VMIDs + canonical worker names):
#   container     VMID 9001  homehost-ubuntu-2404-container      (unprivileged LXC)
#   container-gpu VMID 9002  homehost-ubuntu-2404-container-gpu  (unprivileged LXC + pre-baked NVIDIA dev mappings)
#   vm            VMID 9003  homehost-ubuntu-2404-vm             (KVM VM + qemu-guest-agent + cloud-init)
#   desktop       VMID 9004  homehost-ubuntu-2404-desktop-xfce   (KVM VM + XFCE + KasmVNC 1.3.3)
#
# Idempotent and weekly-timer safe (homehost-proxmox-templates.timer):
#   - Builds in an isolated staging VMID (9100..9199) so any failure leaves live
#     templates untouched and trap cleans up the staging guest.
#   - Scrubs all per-box identity (apt lists, SSH host keys, snakeoil certs,
#     cloud-init state, machine-id, bash history, journal logs).
#   - Replaces the target VMID atomically; if existing linked clones on ZFS or
#     thin-LVM still pin the previous template's disk snapshot, the old template
#     is renamed/retagged `homehost-template-retired` and the fresh staging
#     template takes the canonical name immediately (and retired templates are
#     garbage-collected automatically on later runs once their last clone exits).
#
# Usage (as root on the Proxmox VE host):
#   WORKER_SSH_PUBKEY_FILE=/etc/homehost/worker-ssh.pub \
#   WORKER_SSH_SOURCE_IP=10.10.0.1 \
#   bash infra/proxmox/build-templates.sh [container] [container-gpu] [vm] [desktop]
#
# Default kinds when none given: container vm desktop (plus container-gpu
# automatically when /dev/nvidia0 is present on the PVE host).
set -euo pipefail

# --- Configuration & contract defaults ---

PVE_STORAGE="${PVE_STORAGE:-local-zfs}"
PVE_BRIDGE="${PVE_BRIDGE:-vmbr1}"
# Bridge used while baking (must provide DHCPv4 + IPv4 internet egress).
# Defaults to PVE_BRIDGE; override to vmbr0 if baking before homehost-cp is up.
PVE_BUILD_BRIDGE="${PVE_BUILD_BRIDGE:-$PVE_BRIDGE}"
# Space-separated DNS servers for staging LXC containers. Without --nameserver,
# PVE copies the host's /etc/resolv.conf (often a LAN router IP blocked by
# homehost_tenant on vmbr1).
PVE_BUILD_NAMESERVERS="${PVE_BUILD_NAMESERVERS:-1.1.1.1 8.8.8.8}"
PVE_VLAN_TAG="${PVE_VLAN_TAG:-}"
# Storage holding LXC vztmpl tarballs and temporary NoCloud seed ISOs.
PVE_TEMPLATE_STORAGE="${PVE_TEMPLATE_STORAGE:-local}"
PVE_ISO_STORAGE="${PVE_ISO_STORAGE:-$PVE_TEMPLATE_STORAGE}"

VMID_CONTAINER="${VMID_CONTAINER:-9001}"
VMID_CONTAINER_GPU="${VMID_CONTAINER_GPU:-9002}"
VMID_VM="${VMID_VM:-9003}"
VMID_DESKTOP="${VMID_DESKTOP:-9004}"

NAME_CONTAINER="${PROXMOX_TEMPLATE_CONTAINER:-homehost-ubuntu-2404-container}"
NAME_CONTAINER_GPU="${PROXMOX_TEMPLATE_CONTAINER_GPU:-homehost-ubuntu-2404-container-gpu}"
NAME_VM="${PROXMOX_TEMPLATE_VM:-homehost-ubuntu-2404-vm}"
NAME_DESKTOP="${PROXMOX_TEMPLATE_DESKTOP_XFCE:-homehost-ubuntu-2404-desktop-xfce}"

# Pinned worker SSH key for LXC exec (required when building container/container-gpu).
WORKER_SSH_PUBKEY_FILE="${WORKER_SSH_PUBKEY_FILE:-}"
WORKER_SSH_PUBKEY="${WORKER_SSH_PUBKEY:-}"
WORKER_SSH_SOURCE_IP="${WORKER_SSH_SOURCE_IP:-${PROXMOX_WORKER_SSH_SOURCE_IP:-}}"

# Ubuntu 24.04 cloud image (verified against official SHA256SUMS).
UBUNTU_CLOUD_BASE="https://cloud-images.ubuntu.com/noble/current"
UBUNTU_CLOUD_IMG="noble-server-cloudimg-amd64.img"
CACHE_DIR="${HOMEHOST_TEMPLATE_CACHE:-/var/cache/homehost-proxmox-templates}"

# Desktop packages and KasmVNC version (kept in parity with infra/host/build-images.sh).
KASMVNC_VERSION="1.3.3"
KASMVNC_DEB="kasmvncserver_noble_${KASMVNC_VERSION}_amd64.deb"
KASMVNC_URL="https://github.com/kasmtech/KasmVNC/releases/download/v${KASMVNC_VERSION}/${KASMVNC_DEB}"
# Optional SHA256 hex digest to pin the downloaded KasmVNC .deb before install.
KASMVNC_SHA256="${KASMVNC_SHA256:-}"
DESKTOP_PACKAGES="xfce4 tigervnc-standalone-server dbus-x11 ssl-cert websockify xauth sudo"

# GPU LXC userspace library install method:
#   runfile (default): official NVIDIA .run with --no-kernel-modules matching host driver version
#   apt:               Ubuntu nvidia-utils-<major> + libnvidia-compute-<major> (no kernel modules)
NVIDIA_USERSPACE_METHOD="${NVIDIA_USERSPACE_METHOD:-runfile}"
NVIDIA_RUNFILE="${NVIDIA_RUNFILE:-}"
# Required for runfile installs unless ALLOW_UNVERIFIED_NVIDIA_RUNFILE=true is explicitly set.
NVIDIA_RUNFILE_SHA256="${NVIDIA_RUNFILE_SHA256:-}"
ALLOW_UNVERIFIED_NVIDIA_RUNFILE="${ALLOW_UNVERIFIED_NVIDIA_RUNFILE:-false}"
# Container-side GID for /dev/nvidia* device nodes (Ubuntu `video` group = 44).
NV_DEV_GID="${NV_DEV_GID:-44}"

TEMPLATE_TAG="homehost-template"
RETIRED_TAG="homehost-template-retired"
STAGING_TAG="homehost-staging"

log()  { printf '%s build-templates: %s\n' "$(date -u +%H:%M:%S)" "$*"; }
warn() { printf '%s build-templates: WARN: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die()  { printf '%s build-templates: ERROR: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; exit 1; }

# --- Cleanup tracking ---

ACTIVE_STAGE_KIND=""
ACTIVE_STAGE_VMID=""
ACTIVE_SEED_ISO=""
WORK_DIR=""

cleanup() {
  local rc=$?
  if [[ -n "$ACTIVE_STAGE_VMID" ]]; then
    log "cleaning up staging ${ACTIVE_STAGE_KIND} ${ACTIVE_STAGE_VMID}"
    case "$ACTIVE_STAGE_KIND" in
      qemu)
        qm stop "$ACTIVE_STAGE_VMID" --skiplock 1 >/dev/null 2>&1 || true
        qm destroy "$ACTIVE_STAGE_VMID" --purge 1 --destroy-unreferenced-disks 1 >/dev/null 2>&1 || true
        ;;
      lxc)
        pct stop "$ACTIVE_STAGE_VMID" --skiplock 1 >/dev/null 2>&1 || true
        pct destroy "$ACTIVE_STAGE_VMID" --purge 1 >/dev/null 2>&1 || true
        ;;
    esac
    ACTIVE_STAGE_VMID=""
    ACTIVE_STAGE_KIND=""
  fi
  if [[ -n "$ACTIVE_SEED_ISO" && -f "$ACTIVE_SEED_ISO" ]]; then
    rm -f "$ACTIVE_SEED_ISO" || true
    ACTIVE_SEED_ISO=""
  fi
  if [[ -n "$WORK_DIR" && -d "$WORK_DIR" ]]; then
    rm -rf "$WORK_DIR" || true
    WORK_DIR=""
  fi
  exit "$rc"
}
trap cleanup EXIT

# --- Preflight ---

[[ "$(id -u)" -eq 0 ]] || die "must run as root on the Proxmox VE host"

for cmd in qm pct pveam pvesm pvesh curl sha256sum jq genisoimage; do
  command -v "$cmd" >/dev/null 2>&1 || die "required command missing: $cmd (install jq / genisoimage on PVE host)"
done

pvesm status --storage "$PVE_STORAGE" >/dev/null 2>&1 \
  || die "storage '${PVE_STORAGE}' not found (check 'pvesm status' or set PVE_STORAGE)"
ip link show dev "$PVE_BRIDGE" >/dev/null 2>&1 \
  || die "tenant bridge '${PVE_BRIDGE}' not found (run infra/proxmox/setup-proxmox.sh first)"
ip link show dev "$PVE_BUILD_BRIDGE" >/dev/null 2>&1 \
  || die "build bridge '${PVE_BUILD_BRIDGE}' not found"

VLAN_OPT=""
if [[ -n "$PVE_VLAN_TAG" ]]; then
  [[ "$PVE_VLAN_TAG" =~ ^[0-9]+$ ]] && (( PVE_VLAN_TAG >= 1 && PVE_VLAN_TAG <= 4094 )) \
    || die "invalid PVE_VLAN_TAG: ${PVE_VLAN_TAG}"
  VLAN_OPT=",tag=${PVE_VLAN_TAG}"
fi

THIS_NODE="$(hostname -s)"
[[ -n "$THIS_NODE" ]] || die "could not determine local Proxmox node name via hostname -s"

for vmid_val in "$VMID_CONTAINER" "$VMID_CONTAINER_GPU" "$VMID_VM" "$VMID_DESKTOP"; do
  [[ "$vmid_val" =~ ^[0-9]+$ ]] && (( 10#$vmid_val >= 100 )) \
    || die "invalid template VMID '${vmid_val}' (expected integer >= 100)"
done

WORK_DIR="$(mktemp -d /tmp/homehost-pve-bake.XXXXXX)"

# --- Shared helpers ---

# Pick an unused staging VMID in 9100..9199 (outside template 9001..9004 and
# outside tenant prod/dev ranges 10000..29999), checking cluster-wide resources
# as well as local qm/pct state.
pick_staging_vmid() {
  local cluster_ids
  cluster_ids="$(pvesh get /cluster/resources --type vm --output-format json 2>/dev/null \
    | jq -r '.[].vmid' || true)"
  local id
  for id in $(seq 9100 9199); do
    if printf '%s\n' "$cluster_ids" | grep -Fxq "$id"; then
      continue
    fi
    if ! qm status "$id" >/dev/null 2>&1 && ! pct status "$id" >/dev/null 2>&1; then
      printf '%s\n' "$id"
      return 0
    fi
  done
  die "no free staging VMID available in 9100..9199"
}

# Validate and format the pinned worker SSH authorized_keys entry for LXC templates.
WORKER_KEY_LINE=""
prepare_worker_ssh_key() {
  local raw=""
  if [[ -n "$WORKER_SSH_PUBKEY_FILE" ]]; then
    [[ -r "$WORKER_SSH_PUBKEY_FILE" ]] || die "WORKER_SSH_PUBKEY_FILE not readable: ${WORKER_SSH_PUBKEY_FILE}"
    raw="$(cat "$WORKER_SSH_PUBKEY_FILE")"
  elif [[ -n "$WORKER_SSH_PUBKEY" ]]; then
    raw="$WORKER_SSH_PUBKEY"
  else
    die "container builds require WORKER_SSH_PUBKEY_FILE (or WORKER_SSH_PUBKEY) and WORKER_SSH_SOURCE_IP"
  fi

  [[ -n "$WORKER_SSH_SOURCE_IP" ]] \
    || die "container builds require WORKER_SSH_SOURCE_IP (e.g. 10.10.0.1) so the worker key is pinned with from=..."
  [[ "$WORKER_SSH_SOURCE_IP" =~ ^[0-9a-fA-F.:]+$ ]] \
    || die "invalid WORKER_SSH_SOURCE_IP: ${WORKER_SSH_SOURCE_IP}"

  # Must hold exactly one clean public key line with no pre-existing options.
  local trimmed line_count key_type key_data _rest
  trimmed="$(printf '%s\n' "$raw" | sed '/^[[:space:]]*$/d')"
  line_count="$(printf '%s\n' "$trimmed" | wc -l)"
  [[ "$line_count" -eq 1 ]] || die "worker SSH public key must contain exactly one key line"
  read -r key_type key_data _rest <<<"$trimmed"
  case "$key_type" in
    ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp256|ecdsa-sha2-nistp384|ecdsa-sha2-nistp521|sk-ssh-ed25519@openssh.com|sk-ecdsa-sha2-nistp256@openssh.com)
      ;;
    *)
      die "worker SSH public key must not contain leading options and must be a valid OpenSSH key (got: ${key_type})"
      ;;
  esac
  [[ "$key_data" =~ ^[A-Za-z0-9+/=]+$ ]] || die "worker SSH public key payload is malformed"

  WORKER_KEY_LINE="from=\"${WORKER_SSH_SOURCE_IP}\" ${key_type} ${key_data} homehost-worker"
}

# Apt runs over IPv4 during bake (tenant bridges may have no IPv6 egress during early bring-up).
APT_PREAMBLE='export DEBIAN_FRONTEND=noninteractive
apt_get() { apt-get -o Acquire::ForceIPv4=true -o Dpkg::Options::=--force-confold -y "$@"; }
apt_get update
apt_get full-upgrade
'

# Keys-only sshd baseline (matches apps/worker/internal/worker/access.go verbatim).
SSHD_BASELINE_CONF='# homehost: keys only. The SSH password is checked by the homehost gateway.
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin prohibit-password
AuthorizedKeysFile .ssh/authorized_keys /etc/ssh/homehost/%u.keys
'

# First-boot SSH host key regeneration unit for scrubbed LXC clones.
# Runs in early boot (DefaultDependencies=no, After=local-fs.target, WantedBy=sysinit.target)
# strictly before Ubuntu 24.04's socket-activated ssh.socket opens port 22.
HOSTKEYS_UNIT='[Unit]
Description=Generate unique SSH host keys on first boot
DefaultDependencies=no
After=local-fs.target
Before=ssh.socket ssh.service sshd.service
ConditionPathExistsGlob=!/etc/ssh/ssh_host_*_key

[Service]
Type=oneshot
ExecStart=/usr/bin/ssh-keygen -A

[Install]
WantedBy=sysinit.target
'

# Scrubs all per-box identity before templating.
SCRUB_SCRIPT='apt-get clean
rm -rf /var/lib/apt/lists/*
rm -f /etc/ssh/ssh_host_*
rm -f /etc/ssl/private/ssl-cert-snakeoil.key /etc/ssl/certs/ssl-cert-snakeoil.pem
if command -v cloud-init >/dev/null 2>&1; then
  if id ubuntu >/dev/null 2>&1; then userdel -r ubuntu 2>/dev/null || userdel ubuntu; fi
  rm -f /etc/sudoers.d/90-cloud-init-users
  cloud-init clean --logs --machine-id
else
  truncate -s 0 /etc/machine-id
fi
rm -f /var/lib/dbus/machine-id /root/.bash_history
journalctl --rotate >/dev/null 2>&1 && journalctl --vacuum-time=1s >/dev/null 2>&1 || true
sync
'

# Verify a local guest VMID is actually a Proxmox template (template: 1).
# Prevents ever destroying a regular non-template VM or container.
is_local_template() {
  local kind=$1 vmid=$2
  if [[ "$kind" == "qemu" ]]; then
    qm config "$vmid" 2>/dev/null | grep -Eq '^template:[[:space:]]*1([[:space:]]|$)'
  else
    pct config "$vmid" 2>/dev/null | grep -Eq '^template:[[:space:]]*1([[:space:]]|$)'
  fi
}

# Sweep previously retired templates on THIS_NODE whose linked clones have all been torn down.
gc_retired_templates() {
  local kind=$1 name_prefix=$2
  local pve_type
  [[ "$kind" == "qemu" ]] && pve_type="qemu" || pve_type="lxc"

  local retired_ids
  retired_ids="$(pvesh get /cluster/resources --type vm --output-format json 2>/dev/null \
    | jq -r --arg t "$pve_type" --arg node "$THIS_NODE" --arg p "${name_prefix}-retired-" --arg tag "$RETIRED_TAG" \
      '.[] | select(.type == $t and .template == 1 and .node == $node and ((.name // "") | startswith($p)) and ((.tags // "") | split(";") | index($tag) != null)) | .vmid' \
    || true)"

  local rid
  for rid in $retired_ids; do
    is_local_template "$kind" "$rid" || continue
    if [[ "$kind" == "qemu" ]]; then
      if qm destroy "$rid" --purge 1 --destroy-unreferenced-disks 1 >/dev/null 2>&1; then
        log "garbage-collected retired qemu template ${rid}"
      fi
    else
      if pct destroy "$rid" --purge 1 >/dev/null 2>&1; then
        log "garbage-collected retired lxc template ${rid}"
      fi
    fi
  done
}

# Promote a finished staging template (stage_vmid) into target_vmid with
# canonical name and TEMPLATE_TAG. Falls back cleanly to retiring an in-use
# linked-clone base template so active tenant boxes are never disrupted.
# Never touches guests on other cluster nodes and refuses to destroy any
# non-template VM/CT occupying target_vmid.
promote_template() {
  local kind=$1 stage_vmid=$2 target_vmid=$3 target_name=$4 desc=$5 with_gpu=${6:-0}
  local stamp retired_name
  stamp="$(date -u +%Y%m%d%H%M%S)"
  retired_name="${target_name}-retired-${stamp}"

  local resources pve_type existing_named
  [[ "$kind" == "qemu" ]] && pve_type="qemu" || pve_type="lxc"
  resources="$(pvesh get /cluster/resources --type vm --output-format json 2>/dev/null || echo '[]')"

  # Fail closed if another cluster node owns target_vmid.
  local foreign_node
  foreign_node="$(printf '%s' "$resources" \
    | jq -r --argjson vmid "$target_vmid" --arg node "$THIS_NODE" \
      '.[] | select(.vmid == $vmid and .node != $node) | .node' | head -n 1)"
  [[ -z "$foreign_node" ]] \
    || die "target VMID ${target_vmid} is owned by another cluster node (${foreign_node}); refusing to overwrite"

  # Fail closed if a guest of the opposite type occupies target_vmid locally.
  if [[ "$kind" == "qemu" ]] && pct status "$target_vmid" >/dev/null 2>&1; then
    die "target VMID ${target_vmid} is occupied by an LXC container; refusing to overwrite"
  elif [[ "$kind" == "lxc" ]] && qm status "$target_vmid" >/dev/null 2>&1; then
    die "target VMID ${target_vmid} is occupied by a QEMU VM; refusing to overwrite"
  fi

  # Also check if another template on THIS_NODE currently holds the canonical name
  # (e.g. from a previous run where target_vmid was pinned by linked clones).
  existing_named="$(printf '%s' "$resources" \
    | jq -r --arg t "$pve_type" --arg node "$THIS_NODE" --arg n "$target_name" \
      '.[] | select(.type == $t and .template == 1 and .node == $node and .name == $n) | .vmid' || true)"

  local target_pinned=0
  local old_id
  for old_id in $existing_named; do
    [[ "$old_id" == "$stage_vmid" ]] && continue
    is_local_template "$kind" "$old_id" \
      || die "refusing to replace non-template ${kind} ${old_id} holding name '${target_name}'"
    log "retiring previous ${kind} template ${old_id} (${target_name})"
    if [[ "$kind" == "qemu" ]]; then
      if ! qm destroy "$old_id" --purge 1 --destroy-unreferenced-disks 1 >/dev/null 2>&1; then
        warn "template ${old_id} still has linked clones; renaming to ${retired_name}"
        qm set "$old_id" --name "$retired_name" --tags "$RETIRED_TAG" >/dev/null
        [[ "$old_id" == "$target_vmid" ]] && target_pinned=1
      fi
    else
      if ! pct destroy "$old_id" --purge 1 >/dev/null 2>&1; then
        warn "template ${old_id} still has linked clones; renaming to ${retired_name}"
        pct set "$old_id" --hostname "$retired_name" --tags "$RETIRED_TAG" >/dev/null
        [[ "$old_id" == "$target_vmid" ]] && target_pinned=1
      fi
    fi
  done

  # If target_vmid is still occupied locally (e.g. unnamed or retired template),
  # verify it is a template before attempting destruction; fail closed otherwise.
  if [[ "$target_pinned" -eq 0 ]]; then
    if [[ "$kind" == "qemu" ]] && qm status "$target_vmid" >/dev/null 2>&1; then
      is_local_template qemu "$target_vmid" \
        || die "target VMID ${target_vmid} is occupied by a non-template QEMU VM; refusing to destroy"
      if ! qm destroy "$target_vmid" --purge 1 --destroy-unreferenced-disks 1 >/dev/null 2>&1; then
        warn "target VMID ${target_vmid} cannot be destroyed (active clones); keeping new template on VMID ${stage_vmid}"
        target_pinned=1
      fi
    elif [[ "$kind" == "lxc" ]] && pct status "$target_vmid" >/dev/null 2>&1; then
      is_local_template lxc "$target_vmid" \
        || die "target VMID ${target_vmid} is occupied by a non-template LXC container; refusing to destroy"
      if ! pct destroy "$target_vmid" --purge 1 >/dev/null 2>&1; then
        warn "target VMID ${target_vmid} cannot be destroyed (active clones); keeping new template on VMID ${stage_vmid}"
        target_pinned=1
      fi
    fi
  fi

  if [[ "$target_pinned" -eq 1 ]]; then
    # Promote staging VMID in place under the canonical name.
    if [[ "$kind" == "qemu" ]]; then
      qm set "$stage_vmid" --name "$target_name" --tags "$TEMPLATE_TAG" --description "$desc" >/dev/null
    else
      pct set "$stage_vmid" --hostname "$target_name" --tags "$TEMPLATE_TAG" --description "$desc" >/dev/null
    fi
    ACTIVE_STAGE_VMID=""
    ACTIVE_STAGE_KIND=""
    log "${target_name} -> VMID ${stage_vmid} (canonical name live; old VMID ${target_vmid} retired)"
  else
    # Clone staging template cleanly onto the canonical target VMID, template it, then remove staging.
    log "promoting ${stage_vmid} -> ${target_vmid} (${target_name})"
    if [[ "$kind" == "qemu" ]]; then
      qm clone "$stage_vmid" "$target_vmid" --name "$target_name" --full 1 --storage "$PVE_STORAGE" >/dev/null
      qm set "$target_vmid" --tags "$TEMPLATE_TAG" --description "$desc" >/dev/null
      qm template "$target_vmid" >/dev/null
      qm destroy "$stage_vmid" --purge 1 --destroy-unreferenced-disks 1 >/dev/null
    else
      pct clone "$stage_vmid" "$target_vmid" --hostname "$target_name" --full 1 --storage "$PVE_STORAGE" >/dev/null
      if [[ "$with_gpu" -eq 1 ]] && ! pct config "$target_vmid" | grep -q '^dev0:'; then
        attach_nvidia_devices_to_ct "$target_vmid"
      fi
      pct set "$target_vmid" --tags "$TEMPLATE_TAG" --description "$desc" >/dev/null
      pct template "$target_vmid" >/dev/null
      pct destroy "$stage_vmid" --purge 1 >/dev/null
    fi
    ACTIVE_STAGE_VMID=""
    ACTIVE_STAGE_KIND=""
    log "${target_name} -> VMID ${target_vmid}"
  fi

  gc_retired_templates "$kind" "$target_name"
}

# --- VM helpers (QEMU + qemu-guest-agent) ---

# Download Ubuntu 24.04 cloud image and verify against official SHA256SUMS.
CLOUD_IMG_PATH=""
ensure_ubuntu_cloud_image() {
  if [[ -n "$CLOUD_IMG_PATH" && -f "$CLOUD_IMG_PATH" ]]; then
    return 0
  fi
  mkdir -p "$CACHE_DIR"
  local sums_tmp img_tmp expected_line expected_sha
  sums_tmp="$(mktemp "${CACHE_DIR}/.SHA256SUMS.XXXXXX")"
  log "fetching ${UBUNTU_CLOUD_BASE}/SHA256SUMS"
  curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$sums_tmp" "${UBUNTU_CLOUD_BASE}/SHA256SUMS"
  expected_line="$(grep -E "[[:space:]]\*?${UBUNTU_CLOUD_IMG}\$" "$sums_tmp" | head -n 1 || true)"
  rm -f "$sums_tmp"
  [[ -n "$expected_line" ]] || die "could not find ${UBUNTU_CLOUD_IMG} in SHA256SUMS"
  expected_sha="$(awk '{print $1}' <<<"$expected_line")"
  [[ "$expected_sha" =~ ^[0-9a-fA-F]{64}$ ]] || die "malformed SHA256 for ${UBUNTU_CLOUD_IMG}"

  local cached="${CACHE_DIR}/${UBUNTU_CLOUD_IMG}"
  if [[ -f "$cached" ]] && printf '%s  %s\n' "$expected_sha" "$cached" | sha256sum -c --strict --status; then
    log "using verified cached ${cached} (${expected_sha:0:12})"
    CLOUD_IMG_PATH="$cached"
    return 0
  fi

  log "downloading ${UBUNTU_CLOUD_BASE}/${UBUNTU_CLOUD_IMG}"
  img_tmp="$(mktemp "${CACHE_DIR}/.${UBUNTU_CLOUD_IMG}.XXXXXX")"
  curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$img_tmp" "${UBUNTU_CLOUD_BASE}/${UBUNTU_CLOUD_IMG}"
  if ! printf '%s  %s\n' "$expected_sha" "$img_tmp" | sha256sum -c --strict --status; then
    rm -f "$img_tmp"
    die "SHA256 verification failed for ${UBUNTU_CLOUD_IMG}"
  fi
  mv -f "$img_tmp" "$cached"
  log "verified ${cached} (${expected_sha:0:12})"
  CLOUD_IMG_PATH="$cached"
}

# Run a shell script in a staging QEMU VM via async qemu-guest-agent exec
# (avoids PVE's 30s/300s synchronous RPC cap during full-upgrade / desktop bake)
# and enforce guest exitcode == 0.
vm_guest() {
  local vmid=$1 script=$2 timeout_sec=${3:-1800}
  local pid res exited exitcode out_data err_data deadline
  pid="$(qm guest exec "$vmid" --synchronous 0 -- /bin/sh -euc "$script" | jq -r '.pid // empty')"
  [[ -n "$pid" ]] || die "VM ${vmid}: qm guest exec did not return a PID"

  deadline=$((SECONDS + timeout_sec))
  while true; do
    res="$(qm guest exec-status "$vmid" "$pid")"
    exited="$(printf '%s' "$res" | jq -r '.exited // 0')"
    if [[ "$exited" == "1" ]]; then
      break
    fi
    [[ "$SECONDS" -lt "$deadline" ]] || die "VM ${vmid}: guest command (pid ${pid}) timed out after ${timeout_sec}s"
    sleep 2
  done

  exitcode="$(printf '%s' "$res" | jq -r '.exitcode // 1')"
  if [[ "$exitcode" != "0" ]]; then
    out_data="$(printf '%s' "$res" | jq -r '.["out-data"] // ""')"
    err_data="$(printf '%s' "$res" | jq -r '.["err-data"] // ""')"
    [[ -n "$out_data" ]] && printf '%s\n' "$out_data" >&2
    [[ -n "$err_data" ]] && printf '%s\n' "$err_data" >&2
    die "VM ${vmid}: guest command failed with exitcode ${exitcode}"
  fi
}

vm_wait_agent() {
  local vmid=$1 timeout_sec=$2
  local deadline=$((SECONDS + timeout_sec))
  until qm agent "$vmid" ping >/dev/null 2>&1; do
    [[ "$SECONDS" -lt "$deadline" ]] || die "VM ${vmid}: timed out waiting for qemu-guest-agent (${timeout_sec}s)"
    sleep 3
  done
}

build_vm_common() {
  local kind=$1 target_vmid=$2 target_name=$3 disk_gb=$4 install_script=$5
  ensure_ubuntu_cloud_image

  local stage_vmid iso_dir seed_dir seed_name seed_iso
  stage_vmid="$(pick_staging_vmid)"
  ACTIVE_STAGE_KIND="qemu"
  ACTIVE_STAGE_VMID="$stage_vmid"

  # Resolve the filesystem directory backing PVE_ISO_STORAGE's iso store.
  local sample_path
  sample_path="$(pvesm path "${PVE_ISO_STORAGE}:iso/probe.iso" 2>/dev/null || true)"
  [[ -n "$sample_path" ]] || die "storage '${PVE_ISO_STORAGE}' does not support 'iso' content (set PVE_ISO_STORAGE)"
  iso_dir="$(dirname "$sample_path")"
  mkdir -p "$iso_dir"

  seed_dir="${WORK_DIR}/seed-${stage_vmid}"
  mkdir -p "$seed_dir"
  cat >"${seed_dir}/meta-data" <<EOF
instance-id: hh-bake-${stage_vmid}
local-hostname: hh-bake-${kind}
EOF
  # Minimal bootstrap user-data: installs and starts qemu-guest-agent so all
  # subsequent bake/scrub steps run out-of-band via `qm guest exec` without
  # needing host L3 access to vmbr1.
  cat >"${seed_dir}/user-data" <<'EOF'
#cloud-config
apt:
  conf: |
    Acquire::ForceIPv4 "true";
package_update: true
packages:
  - qemu-guest-agent
runcmd:
  - systemctl enable --now qemu-guest-agent
EOF

  seed_name="hh-bake-seed-${stage_vmid}-$$.iso"
  seed_iso="${iso_dir}/${seed_name}"
  ACTIVE_SEED_ISO="$seed_iso"
  genisoimage -quiet -output "$seed_iso" -volid cidata -joliet -rock \
    "${seed_dir}/user-data" "${seed_dir}/meta-data"

  log "${target_name}: creating staging VM ${stage_vmid}"
  qm create "$stage_vmid" \
    --name "hh-stage-${kind}-$$" \
    --ostype l26 \
    --memory 4096 \
    --cores 4 \
    --cpu host \
    --scsihw virtio-scsi-single \
    --net0 "virtio,bridge=${PVE_BUILD_BRIDGE}${VLAN_OPT},firewall=1" \
    --serial0 socket \
    --vga serial0 \
    --agent enabled=1,fstrim_cloned_disks=1 \
    --tags "$STAGING_TAG" >/dev/null

  log "${target_name}: importing Ubuntu 24.04 cloud disk to ${PVE_STORAGE}"
  qm importdisk "$stage_vmid" "$CLOUD_IMG_PATH" "$PVE_STORAGE" >/dev/null
  local unused_vol
  unused_vol="$(qm config "$stage_vmid" | awk '/^unused0:/ {print $2; exit}')"
  [[ -n "$unused_vol" ]] || die "VM ${stage_vmid}: imported disk not found in unused0"

  # Set scsi0, ide2, and boot order in separate calls: PVE 9 rewrites boot
  # order to net0;ide2 when --scsi0/--ide2/--boot are combined in one qm set.
  qm set "$stage_vmid" --scsi0 "${unused_vol},discard=on,iothread=1,ssd=1" >/dev/null
  qm set "$stage_vmid" --ide2 "${PVE_ISO_STORAGE}:iso/${seed_name},media=cdrom" >/dev/null
  qm set "$stage_vmid" --boot order=scsi0 >/dev/null

  qm disk resize "$stage_vmid" scsi0 "${disk_gb}G" >/dev/null

  log "${target_name}: booting staging VM ${stage_vmid} (waiting for cloud-init + qemu-guest-agent)"
  qm start "$stage_vmid" >/dev/null
  vm_wait_agent "$stage_vmid" 360

  vm_guest "$stage_vmid" 'cloud-init status --wait >/dev/null || true' 300
  vm_guest "$stage_vmid" 'i=0; until ip -4 route show default | grep -q .; do i=$((i+1)); [ "$i" -lt 60 ] || exit 1; sleep 2; done' 150

  log "${target_name}: upgrading and installing packages"
  vm_guest "$stage_vmid" "${APT_PREAMBLE}${install_script}" 1800

  log "${target_name}: scrubbing per-box state"
  vm_guest "$stage_vmid" "$SCRUB_SCRIPT" 300

  log "${target_name}: shutting down staging VM ${stage_vmid}"
  qm shutdown "$stage_vmid" --timeout 120 >/dev/null 2>&1 || qm stop "$stage_vmid" >/dev/null

  # Swap temporary NoCloud seed ISO for the real PVE cloud-init drive and final tenant bridge.
  qm set "$stage_vmid" --delete ide2 >/dev/null
  rm -f "$seed_iso"
  ACTIVE_SEED_ISO=""

  qm set "$stage_vmid" \
    --ide2 "${PVE_STORAGE}:cloudinit" \
    --net0 "virtio,bridge=${PVE_BRIDGE}${VLAN_OPT},firewall=1" \
    --ciupgrade 0 \
    --memory 2048 \
    --cores 2 >/dev/null

  log "${target_name}: converting staging VM ${stage_vmid} to template"
  qm template "$stage_vmid" >/dev/null

  promote_template qemu "$stage_vmid" "$target_vmid" "$target_name" \
    "homehost ${kind} template (baked $(date -u +%Y-%m-%d))"
}

# --- LXC helpers ---

LXC_OSTEMPLATE=""
ensure_ubuntu_lxc_ostemplate() {
  if [[ -n "$LXC_OSTEMPLATE" ]]; then
    return 0
  fi
  log "updating pveam appliance catalog"
  pveam update >/dev/null
  local avail
  avail="$(pveam available --section system \
    | awk '$2 ~ /^ubuntu-24\.04-standard_.*_amd64\.tar\.(zst|gz|xz)$/ {print $2}' \
    | sort -V | tail -n 1)"
  [[ -n "$avail" ]] || die "no Ubuntu 24.04 LXC template found in pveam available"

  if ! pveam list "$PVE_TEMPLATE_STORAGE" | awk '{print $1}' | grep -Fq ":vztmpl/${avail}"; then
    log "downloading ${avail} to ${PVE_TEMPLATE_STORAGE}"
    pveam download "$PVE_TEMPLATE_STORAGE" "$avail" >/dev/null
  else
    log "using cached LXC base template ${avail}"
  fi
  LXC_OSTEMPLATE="${PVE_TEMPLATE_STORAGE}:vztmpl/${avail}"
}

ct_guest() {
  local vmid=$1 script=$2
  pct exec "$vmid" -- /bin/sh -euc "$script" </dev/null
}

configure_lxc_ssh_and_scrub() {
  local vmid=$1
  local key_b64 conf_b64 unit_b64
  key_b64="$(printf '%s\n' "$WORKER_KEY_LINE" | base64 | tr -d '\n')"
  conf_b64="$(printf '%s' "$SSHD_BASELINE_CONF" | base64 | tr -d '\n')"
  unit_b64="$(printf '%s' "$HOSTKEYS_UNIT" | base64 | tr -d '\n')"

  ct_guest "$vmid" "umask 022
mkdir -p /etc/ssh/sshd_config.d /etc/ssh/homehost /run/sshd
echo '${conf_b64}' | base64 -d > /etc/ssh/sshd_config.d/01-homehost.conf
chmod 0644 /etc/ssh/sshd_config.d/01-homehost.conf
echo '${key_b64}' | base64 -d > /etc/ssh/homehost/root.keys
chmod 0644 /etc/ssh/homehost/root.keys
echo '${unit_b64}' | base64 -d > /etc/systemd/system/homehost-ssh-hostkeys.service
chmod 0644 /etc/systemd/system/homehost-ssh-hostkeys.service
systemctl daemon-reload
systemctl enable homehost-ssh-hostkeys.service
systemctl enable ssh.service
ssh-keygen -A >/dev/null
sshd -t
sshd -T -C user=root,host=worker,addr=${WORKER_SSH_SOURCE_IP} | grep -qx 'passwordauthentication no'
"
  ct_guest "$vmid" "$SCRUB_SCRIPT"
}

attach_nvidia_devices_to_ct() {
  local vmid=$1
  # Ensure UVM device node is instantiated on host if nvidia-modprobe is present.
  if command -v nvidia-modprobe >/dev/null 2>&1; then
    nvidia-modprobe -u -c=0 >/dev/null 2>&1 || true
  fi

  local devs=()
  local d
  for d in /dev/nvidiactl /dev/nvidia-uvm /dev/nvidia-uvm-tools /dev/nvidia-modeset; do
    [[ -c "$d" ]] && devs+=("$d")
  done
  for d in /dev/nvidia[0-9]*; do
    [[ -c "$d" ]] && devs+=("$d")
  done
  for d in /dev/nvidia-caps/nvidia-cap*; do
    [[ -c "$d" ]] && devs+=("$d")
  done

  [[ "${#devs[@]}" -gt 0 ]] || die "no /dev/nvidia* character devices found on host"

  local idx=0
  for d in "${devs[@]}"; do
    pct set "$vmid" "--dev${idx}" "${d},uid=0,gid=${NV_DEV_GID},mode=0660" >/dev/null
    idx=$((idx + 1))
  done
  log "CT ${vmid}: attached ${idx} NVIDIA device node(s) (uid=0, gid=${NV_DEV_GID}, mode=0660)"
}

install_nvidia_userspace_in_ct() {
  local vmid=$1 host_ver=$2
  local host_major="${host_ver%%.*}"

  case "$NVIDIA_USERSPACE_METHOD" in
    runfile)
      if [[ -n "$NVIDIA_RUNFILE_SHA256" ]]; then
        [[ "$NVIDIA_RUNFILE_SHA256" =~ ^[0-9a-fA-F]{64}$ ]] \
          || die "invalid NVIDIA_RUNFILE_SHA256 (expected 64 hex chars)"
      else
        case "${ALLOW_UNVERIFIED_NVIDIA_RUNFILE,,}" in
          true|1|yes)
            warn "ALLOW_UNVERIFIED_NVIDIA_RUNFILE=true: skipping SHA256 verification of NVIDIA runfile (NOT recommended)"
            ;;
          *)
            die "NVIDIA_RUNFILE_SHA256 is required for runfile installs (set NVIDIA_RUNFILE_SHA256=<64-hex> or opt out explicitly with ALLOW_UNVERIFIED_NVIDIA_RUNFILE=true)"
            ;;
        esac
      fi

      local runfile_path="$NVIDIA_RUNFILE"
      if [[ -z "$runfile_path" ]]; then
        mkdir -p "$CACHE_DIR"
        local fname="NVIDIA-Linux-x86_64-${host_ver}.run"
        runfile_path="${CACHE_DIR}/${fname}"
        if [[ ! -f "$runfile_path" ]]; then
          local url="https://us.download.nvidia.com/XFree86/Linux-x86_64/${host_ver}/${fname}"
          log "downloading NVIDIA userspace installer ${fname} (host driver ${host_ver})"
          local tmp_run
          tmp_run="$(mktemp "${CACHE_DIR}/.${fname}.XXXXXX")"
          curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$tmp_run" "$url"
          if [[ -n "$NVIDIA_RUNFILE_SHA256" ]]; then
            printf '%s  %s\n' "$NVIDIA_RUNFILE_SHA256" "$tmp_run" | sha256sum -c --strict --status \
              || { rm -f "$tmp_run"; die "SHA256 mismatch for downloaded ${fname}"; }
          fi
          mv -f "$tmp_run" "$runfile_path"
        else
          log "using cached NVIDIA installer ${runfile_path}"
        fi
      else
        [[ -r "$runfile_path" ]] || die "NVIDIA_RUNFILE not readable: ${runfile_path}"
      fi

      # Always verify SHA256 unconditionally (including cache hits and local NVIDIA_RUNFILE).
      if [[ -n "$NVIDIA_RUNFILE_SHA256" ]]; then
        printf '%s  %s\n' "$NVIDIA_RUNFILE_SHA256" "$runfile_path" | sha256sum -c --strict --status \
          || die "SHA256 mismatch for ${runfile_path} (remove corrupt cached file or update NVIDIA_RUNFILE_SHA256)"
        log "verified SHA256 for ${runfile_path} (${NVIDIA_RUNFILE_SHA256:0:12})"
      fi

      pct push "$vmid" "$runfile_path" /tmp/nvidia-userspace.run --perms 0700
      # STRICTLY --no-kernel-modules: unprivileged containers share the host's
      # kernel driver and must never attempt to build or install kernel modules.
      ct_guest "$vmid" 'sh /tmp/nvidia-userspace.run \
  --tmpdir /var/tmp \
  --silent \
  --no-kernel-modules \
  --no-kernel-module-source \
  --no-nouveau-check \
  --no-dkms \
  --no-nvidia-modprobe \
  --no-distro-scripts \
  --no-rpms \
  --no-backup \
  --no-check-for-alternate-installs \
  --no-libglx-indirect \
  --install-libglvnd
rm -f /tmp/nvidia-userspace.run
ldconfig
'
      ;;
    apt)
      log "installing Ubuntu userspace packages nvidia-utils-${host_major} libnvidia-compute-${host_major} (no kernel modules)"
      ct_guest "$vmid" "${APT_PREAMBLE}apt_get install --no-install-recommends nvidia-utils-${host_major} libnvidia-compute-${host_major}
if dpkg -l 'nvidia-dkms-*' 'nvidia-kernel-*' 'linux-modules-nvidia-*' 2>/dev/null | grep -q '^ii'; then
  echo 'ERROR: kernel module package installed inside LXC!' >&2
  exit 1
fi
"
      ;;
    *)
      die "unknown NVIDIA_USERSPACE_METHOD=${NVIDIA_USERSPACE_METHOD} (use runfile or apt)"
      ;;
  esac

  # Verify GPU userspace + host driver ABI parity inside the unprivileged CT.
  local gpu_check
  gpu_check="$(ct_guest "$vmid" 'nvidia-smi -L')"
  log "CT ${vmid}: verified GPU access inside unprivileged LXC: $(printf '%s' "$gpu_check" | head -n 1)"
}

build_lxc_common() {
  local kind=$1 target_vmid=$2 target_name=$3 with_gpu=$4
  prepare_worker_ssh_key
  ensure_ubuntu_lxc_ostemplate

  local host_nv_ver=""
  if [[ "$with_gpu" -eq 1 ]]; then
    command -v nvidia-smi >/dev/null 2>&1 || die "container-gpu requires nvidia-smi on the PVE host"
    nvidia-smi -L >/dev/null 2>&1 || die "container-gpu: nvidia-smi failed on PVE host"
    [[ -c /dev/nvidia0 && -c /dev/nvidiactl ]] \
      || die "container-gpu: /dev/nvidia0 and /dev/nvidiactl must exist on PVE host"
    host_nv_ver="$(nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -n 1 | tr -d '[:space:]')"
    [[ -n "$host_nv_ver" ]] || die "container-gpu: could not detect host NVIDIA driver version"
    log "${target_name}: detected host NVIDIA driver ${host_nv_ver}"
  fi

  local stage_vmid
  stage_vmid="$(pick_staging_vmid)"
  ACTIVE_STAGE_KIND="lxc"
  ACTIVE_STAGE_VMID="$stage_vmid"

  local -a ns_args=()
  if [[ -n "$PVE_BUILD_NAMESERVERS" ]]; then
    ns_args=(--nameserver "$PVE_BUILD_NAMESERVERS")
  fi

  log "${target_name}: creating staging unprivileged LXC ${stage_vmid}"
  pct create "$stage_vmid" "$LXC_OSTEMPLATE" \
    --hostname "hh-stage-${kind}-$$" \
    --unprivileged 1 \
    --features nesting=1 \
    --ostype ubuntu \
    --cores 4 \
    --memory 4096 \
    --swap 0 \
    --rootfs "${PVE_STORAGE}:8" \
    --net0 "name=eth0,bridge=${PVE_BUILD_BRIDGE}${VLAN_OPT},ip=dhcp,firewall=1" \
    "${ns_args[@]}" \
    --tags "$STAGING_TAG" >/dev/null

  if [[ "$with_gpu" -eq 1 ]]; then
    attach_nvidia_devices_to_ct "$stage_vmid"
  fi

  pct start "$stage_vmid" >/dev/null
  ct_guest "$stage_vmid" 'i=0; until ip -4 route show default | grep -q .; do i=$((i+1)); [ "$i" -lt 60 ] || exit 1; sleep 2; done'

  log "${target_name}: upgrading and installing openssh-server"
  ct_guest "$stage_vmid" "${APT_PREAMBLE}apt_get install openssh-server ca-certificates curl sudo xz-utils"

  if [[ "$with_gpu" -eq 1 ]]; then
    log "${target_name}: installing host-matching NVIDIA userspace libs (no kernel modules)"
    install_nvidia_userspace_in_ct "$stage_vmid" "$host_nv_ver"
  fi

  log "${target_name}: configuring keys-only sshd, pinned worker key, firstboot hostkeys, and scrubbing"
  configure_lxc_ssh_and_scrub "$stage_vmid"

  log "${target_name}: shutting down staging LXC ${stage_vmid}"
  pct shutdown "$stage_vmid" --timeout 120 >/dev/null 2>&1 || pct stop "$stage_vmid" >/dev/null

  # Switch NIC to final tenant bridge and trim build resources to baseline defaults.
  pct set "$stage_vmid" \
    --net0 "name=eth0,bridge=${PVE_BRIDGE}${VLAN_OPT},ip=dhcp,firewall=1" \
    --cores 2 \
    --memory 2048 >/dev/null

  log "${target_name}: converting staging LXC ${stage_vmid} to template"
  pct template "$stage_vmid" >/dev/null

  promote_template lxc "$stage_vmid" "$target_vmid" "$target_name" \
    "homehost ${kind} template (baked $(date -u +%Y-%m-%d))" "$with_gpu"
}

# --- Target builders ---

build_container() {
  build_lxc_common container "$VMID_CONTAINER" "$NAME_CONTAINER" 0
}

build_container_gpu() {
  build_lxc_common container-gpu "$VMID_CONTAINER_GPU" "$NAME_CONTAINER_GPU" 1
}

build_vm() {
  build_vm_common vm "$VMID_VM" "$NAME_VM" 10 \
    'apt_get install openssh-server qemu-guest-agent ca-certificates curl'
}

build_desktop() {
  local kasm_verify=""
  if [[ -n "$KASMVNC_SHA256" ]]; then
    [[ "$KASMVNC_SHA256" =~ ^[0-9a-fA-F]{64}$ ]] \
      || die "invalid KASMVNC_SHA256 (expected 64 hex chars)"
    kasm_verify="printf '%s  /tmp/%s\n' '${KASMVNC_SHA256}' '${KASMVNC_DEB}' | sha256sum -c --strict --status
"
  fi
  build_vm_common desktop "$VMID_DESKTOP" "$NAME_DESKTOP" 16 \
    "apt_get install openssh-server qemu-guest-agent ca-certificates curl ${DESKTOP_PACKAGES}
curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o /tmp/${KASMVNC_DEB} ${KASMVNC_URL}
${kasm_verify}dpkg-deb -I /tmp/${KASMVNC_DEB} >/dev/null
apt_get install /tmp/${KASMVNC_DEB}
rm -f /tmp/${KASMVNC_DEB}"
}

# --- Dispatch ---

kinds=("$@")
if [[ "${#kinds[@]}" -eq 0 ]]; then
  kinds=(container vm desktop)
  if [[ -c /dev/nvidia0 ]]; then
    log "/dev/nvidia0 detected on host; including container-gpu in default build set"
    kinds+=(container-gpu)
  fi
fi

for kind in "${kinds[@]}"; do
  case "$kind" in
    container)     build_container ;;
    container-gpu) build_container_gpu ;;
    vm)            build_vm ;;
    desktop)       build_desktop ;;
    -h|--help)
      printf 'Usage: %s [container] [container-gpu] [vm] [desktop]\n' "$0"
      exit 0
      ;;
    *)
      die "unknown template kind '${kind}' (expected: container | container-gpu | vm | desktop)"
      ;;
  esac
done

log "done"
