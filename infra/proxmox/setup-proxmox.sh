#!/usr/bin/env bash
# Idempotent Proxmox VE host preparation for Homehost.
# Run on the Proxmox VE host as root.
#
# Creates:
#   1. Isolated tenant L2 bridge (default: vmbr1, no host IP, VLAN-aware) via
#      /etc/network/interfaces.d/homehost-bridge (never modifies vmbr0).
#   2. Least-privilege PVE role `HomehostWorker` (no root@pam, no Sys.Modify,
#      no Sys.Console, no Permissions.Modify).
#   3. Dedicated PVE user `homehost@pve` and API token `homehost@pve!worker`
#      with privilege separation ENABLED (--privsep 1).
#   4. Scoped ACLs on /vms, /pool, /storage/<storage>, and /sdn for BOTH the
#      user and the API token.
#
# Usage:
#   sudo bash infra/proxmox/setup-proxmox.sh [--dry-run] [--token-out /path/mode0600] [--pve-major <8|9>]
#
# Env overrides:
#   PVE_STORAGE=local-zfs      Target storage pool for tenant disks/volumes
#   PVE_BRIDGE=vmbr1           Isolated tenant bridge name (must not be vmbr0)
#   PVE_USER=homehost@pve      Dedicated @pve user (must not be root@pam)
#   PVE_ROLE=HomehostWorker    Custom least-privilege role name
#   PVE_TOKEN_NAME=worker      API token name under PVE_USER
#   PVE_MAJOR=                 Optional major version override (8 or 9; auto-detected from pveversion)
set -euo pipefail

PVE_STORAGE="${PVE_STORAGE:-local-zfs}"
PVE_BRIDGE="${PVE_BRIDGE:-vmbr1}"
PVE_USER="${PVE_USER:-homehost@pve}"
PVE_ROLE="${PVE_ROLE:-HomehostWorker}"
PVE_TOKEN_NAME="${PVE_TOKEN_NAME:-worker}"
PVE_MAJOR="${PVE_MAJOR:-}"
DRY_RUN=0
TOKEN_OUT=""

# Base least-privilege set required by apps/worker/internal/proxmox on both
# Proxmox VE 8 and Proxmox VE 9. Deliberately excludes Sys.Modify, Sys.Console,
# Permissions.Modify, and Datastore.Allocate (only AllocateSpace + Audit).
# Version-specific QEMU Guest Agent privileges (VM.Monitor on PVE <= 8 vs
# VM.GuestAgent.* on PVE >= 9) are appended below after version detection.
ROLE_PRIVS_BASE=(
  VM.Allocate
  VM.Audit
  VM.Clone
  VM.Config.Cloudinit
  VM.Config.CPU
  VM.Config.Disk
  VM.Config.Memory
  VM.Config.Network
  VM.Config.Options
  VM.Config.HWType
  VM.PowerMgmt
  Datastore.AllocateSpace
  Datastore.Audit
  Pool.Allocate
  Pool.Audit
  SDN.Use
)

usage() {
  cat <<'EOF'
Usage: setup-proxmox.sh [--dry-run] [--token-out <path>] [--pve-major <8|9>] [--help]

Prepares a Proxmox VE host for Homehost (isolated tenant bridge, least-privilege
role, user, privsep API token, and scoped ACLs). Idempotent and safe to re-run
(including after a PVE 8 -> 9 upgrade to migrate VM.Monitor to VM.GuestAgent.*).

Options:
  --dry-run             Print planned actions without making any changes
  --token-out <path>    Write a newly created token secret atomically (mode 0600)
                        instead of printing it to stdout
  --pve-major <8|9>     Override detected Proxmox VE major version (for dry-run/testing)
  -h, --help            Show this help

Environment overrides:
  PVE_STORAGE           Target storage pool (default: local-zfs)
  PVE_BRIDGE            Isolated tenant bridge (default: vmbr1; never vmbr0)
  PVE_USER              PVE user (default: homehost@pve; must be @pve)
  PVE_ROLE              PVE role (default: HomehostWorker)
  PVE_TOKEN_NAME        API token name (default: worker)
  PVE_MAJOR             Override detected PVE major version (8 or 9)
EOF
}

log()  { printf '%s setup-proxmox: %s\n' "$(date -u +%H:%M:%S)" "$*"; }
warn() { printf '%s setup-proxmox: WARN: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die()  { printf '%s setup-proxmox: ERROR: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    --token-out)
      [[ $# -ge 2 ]] || die "--token-out requires a file path"
      TOKEN_OUT="$2"
      shift 2
      ;;
    --pve-major)
      [[ $# -ge 2 ]] || die "--pve-major requires an integer version (e.g. 8 or 9)"
      PVE_MAJOR="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown argument: $1 (try --help)"
      ;;
  esac
done

run() {
  if [[ "$DRY_RUN" -eq 1 ]]; then
    printf '[dry-run]'
    printf ' %q' "$@"
    printf '\n'
    return 0
  fi
  "$@"
}

# --- Preflight validation ---

[[ "$(id -u)" -eq 0 ]] || die "must run as root on the Proxmox VE host"

for cmd in pveversion pveum pvesm qm pct; do
  command -v "$cmd" >/dev/null 2>&1 || die "required Proxmox command not found: $cmd (run this on a PVE host)"
done

[[ "$PVE_BRIDGE" =~ ^vmbr[0-9]+$ ]] || die "PVE_BRIDGE must match vmbr<N> (got: $PVE_BRIDGE)"
[[ "$PVE_BRIDGE" != "vmbr0" ]] || die "refusing to use vmbr0 as tenant bridge: keep management and tenant bridges separate"
[[ "${PVE_USER,,}" != "root@pam" ]] || die "refusing to use root@pam for runtime worker credentials"
[[ "$PVE_USER" =~ ^[A-Za-z0-9._-]+@pve$ ]] || die "PVE_USER must be a @pve user (got: $PVE_USER)"
[[ "$PVE_ROLE" =~ ^[A-Za-z0-9._-]+$ ]] || die "invalid PVE_ROLE: $PVE_ROLE"
[[ "$PVE_TOKEN_NAME" =~ ^[A-Za-z0-9._-]+$ ]] || die "invalid PVE_TOKEN_NAME: $PVE_TOKEN_NAME"
[[ "$PVE_STORAGE" =~ ^[A-Za-z0-9._-]+$ ]] || die "invalid PVE_STORAGE: $PVE_STORAGE"

# Validate --token-out destination BEFORE minting any token (fail closed on
# symlinks, directories, or missing/unwritable parent directories).
if [[ -n "$TOKEN_OUT" ]]; then
  [[ ! -L "$TOKEN_OUT" ]] || die "--token-out must not be a symlink: ${TOKEN_OUT}"
  [[ ! -d "$TOKEN_OUT" ]] || die "--token-out must not be a directory: ${TOKEN_OUT}"
  token_out_dir="$(dirname "$TOKEN_OUT")"
  [[ -d "$token_out_dir" ]] || die "--token-out parent directory does not exist: ${token_out_dir}"
  [[ -w "$token_out_dir" ]] || die "--token-out parent directory is not writable: ${token_out_dir}"
fi

PVE_FULL_TOKEN="${PVE_USER}!${PVE_TOKEN_NAME}"
PVE_VER="$(pveversion 2>/dev/null | head -n 1 || echo unknown)"
PVE_NODE="$(hostname -s)"

# Determine Proxmox VE major version for RBAC compatibility:
#   - PVE <= 8: VM.Monitor is required for QEMU Guest Agent (agent/exec, file-read/write).
#   - PVE >= 9: VM.Monitor was removed and replaced by granular VM.GuestAgent.* privileges.
if [[ -z "$PVE_MAJOR" ]]; then
  if [[ "$PVE_VER" =~ pve-manager/([0-9]+)\. ]]; then
    PVE_MAJOR="${BASH_REMATCH[1]}"
  else
    die "could not parse Proxmox major version from pveversion '${PVE_VER}'; pass --pve-major <8|9>"
  fi
fi
[[ "$PVE_MAJOR" =~ ^[0-9]+$ ]] && (( 10#$PVE_MAJOR >= 1 )) \
  || die "invalid PVE major version '${PVE_MAJOR}' (expected positive integer, e.g. 8 or 9)"

ROLE_PRIVS=("${ROLE_PRIVS_BASE[@]}")
if (( 10#$PVE_MAJOR >= 9 )); then
  ROLE_PRIVS+=(
    VM.GuestAgent.Audit
    VM.GuestAgent.FileRead
    VM.GuestAgent.FileWrite
    VM.GuestAgent.Unrestricted
  )
else
  ROLE_PRIVS+=(
    VM.Monitor
  )
fi
PRIVS_CSV="$(IFS=,; printf '%s' "${ROLE_PRIVS[*]}")"

log "Proxmox host: ${PVE_NODE} (${PVE_VER}, RBAC profile: PVE ${PVE_MAJOR})"
log "Config: storage=${PVE_STORAGE} bridge=${PVE_BRIDGE} user=${PVE_USER} token=${PVE_FULL_TOKEN} role=${PVE_ROLE}"

if ! pvesm status --storage "$PVE_STORAGE" >/dev/null 2>&1; then
  die "storage '${PVE_STORAGE}' not found on this node (check 'pvesm status' or set PVE_STORAGE)"
fi

# --- 1. Isolated tenant bridge (vmbr1) ---

BRIDGE_FILE="/etc/network/interfaces.d/homehost-bridge"
bridge_defined_elsewhere=0

if grep -Eq "^[[:space:]]*iface[[:space:]]+${PVE_BRIDGE}[[:space:]]+" /etc/network/interfaces 2>/dev/null; then
  bridge_defined_elsewhere=1
else
  for f in /etc/network/interfaces.d/*; do
    [[ -f "$f" ]] || continue
    [[ "$f" == "$BRIDGE_FILE" ]] && continue
    if grep -Eq "^[[:space:]]*iface[[:space:]]+${PVE_BRIDGE}[[:space:]]+" "$f" 2>/dev/null; then
      bridge_defined_elsewhere=1
      break
    fi
  done
fi

if [[ "$bridge_defined_elsewhere" -eq 1 ]]; then
  log "bridge ${PVE_BRIDGE} already defined outside ${BRIDGE_FILE}; leaving existing definition untouched"
else
  if ! grep -Eq '^[[:space:]]*(source[[:space:]]+/etc/network/interfaces\.d/\*|source-directory[[:space:]]+/etc/network/interfaces\.d)([[:space:]]|$)' /etc/network/interfaces 2>/dev/null; then
    if [[ "$DRY_RUN" -eq 1 ]]; then
      warn "/etc/network/interfaces does not include /etc/network/interfaces.d (missing 'source /etc/network/interfaces.d/*' or 'source-directory /etc/network/interfaces.d')"
    else
      die "/etc/network/interfaces does not include /etc/network/interfaces.d (add 'source /etc/network/interfaces.d/*' or 'source-directory /etc/network/interfaces.d' before running)"
    fi
  fi

  bridge_content="# Managed by Homehost (infra/proxmox/setup-proxmox.sh)
# Isolated tenant L2 bridge: NO host IP, NO management port, VLAN-aware.
# The control-plane VM attaches a second NIC here as the tenant gateway.
auto ${PVE_BRIDGE}
iface ${PVE_BRIDGE} inet manual
	bridge-ports none
	bridge-stp off
	bridge-fd 0
	bridge-vlan-aware yes
	bridge-vids 2-4094
# Homehost isolated tenant bridge
"

  bridge_changed=0
  if [[ -f "$BRIDGE_FILE" ]] && cmp -s <(printf '%s' "$bridge_content") "$BRIDGE_FILE"; then
    log "bridge config ${BRIDGE_FILE} already up to date"
  else
    bridge_changed=1
    if [[ "$DRY_RUN" -eq 1 ]]; then
      log "[dry-run] would write ${BRIDGE_FILE} for ${PVE_BRIDGE}"
    else
      mkdir -p /etc/network/interfaces.d
      tmp_br="$(mktemp /etc/network/interfaces.d/.homehost-bridge.XXXXXX)"
      trap 'rm -f "${tmp_br:-}"' EXIT
      printf '%s' "$bridge_content" >"$tmp_br"
      chmod 0644 "$tmp_br"
      mv -f "$tmp_br" "$BRIDGE_FILE"
      trap - EXIT
      log "wrote ${BRIDGE_FILE}"
    fi
  fi

  if [[ "$bridge_changed" -eq 1 ]] || ! ip link show dev "$PVE_BRIDGE" >/dev/null 2>&1; then
    if command -v ifreload >/dev/null 2>&1; then
      log "applying network config with ifreload -a"
      run ifreload -a
    elif command -v ifup >/dev/null 2>&1; then
      log "bringing up ${PVE_BRIDGE} with ifup"
      run ifup "$PVE_BRIDGE"
    else
      warn "neither ifreload nor ifup found; apply ${PVE_BRIDGE} via Proxmox UI (Node -> Network -> Apply Configuration)"
    fi
  fi
fi

# Verify no host IP is accidentally configured on the tenant bridge.
if [[ "$DRY_RUN" -eq 0 ]] && ip link show dev "$PVE_BRIDGE" >/dev/null 2>&1; then
  if ip -o addr show dev "$PVE_BRIDGE" scope global 2>/dev/null | grep -q .; then
    warn "${PVE_BRIDGE} has a global IP on the PVE host; for strict isolation remove host IPs from ${PVE_BRIDGE}"
  else
    log "bridge ${PVE_BRIDGE} is up with no host IP (L2 isolated)"
  fi
fi

# --- 2. Least-privilege role ---

json_array_has_field() {
  local json=$1 field=$2 value=$3
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$json" | jq -e --arg f "$field" --arg v "$value" 'any(.[]; .[$f] == $v)' >/dev/null 2>&1
  else
    printf '%s' "$json" | tr -d ' \t\r\n' | grep -Fq "\"${field}\":\"${value}\""
  fi
}

role_exists() {
  local json
  json="$(pveum role list --output-format json 2>/dev/null || echo '[]')"
  json_array_has_field "$json" roleid "$PVE_ROLE"
}

if role_exists; then
  log "updating role ${PVE_ROLE} privileges"
  run pveum role modify "$PVE_ROLE" -privs "$PRIVS_CSV"
else
  log "creating role ${PVE_ROLE}"
  run pveum role add "$PVE_ROLE" -privs "$PRIVS_CSV"
fi

# --- 3. Dedicated PVE user ---

user_exists() {
  local json
  json="$(pveum user list --output-format json 2>/dev/null || echo '[]')"
  json_array_has_field "$json" userid "$PVE_USER"
}

if user_exists; then
  log "user ${PVE_USER} already exists; ensuring enabled"
  run pveum user modify "$PVE_USER" --enable 1 --comment "Homehost provisioning worker (least-privilege)"
else
  log "creating user ${PVE_USER}"
  run pveum user add "$PVE_USER" --enable 1 --comment "Homehost provisioning worker (least-privilege)"
fi

# --- 4. API token with privilege separation (--privsep 1) ---

token_exists() {
  local json
  json="$(pveum user token list "$PVE_USER" --output-format json 2>/dev/null || echo '[]')"
  json_array_has_field "$json" tokenid "$PVE_TOKEN_NAME"
}

created_token_secret=""
if token_exists; then
  log "API token ${PVE_FULL_TOKEN} already exists; enforcing --privsep 1"
  run pveum user token modify "$PVE_USER" "$PVE_TOKEN_NAME" --privsep 1 \
    --comment "Homehost worker API token"
else
  log "creating API token ${PVE_FULL_TOKEN} with --privsep 1"
  if [[ "$DRY_RUN" -eq 1 ]]; then
    printf '[dry-run] pveum user token add %q %q --privsep 1 --output-format json\n' \
      "$PVE_USER" "$PVE_TOKEN_NAME"
  else
    # Keep token output strictly in memory with restricted umask.
    old_umask="$(umask)"
    umask 077
    token_json="$(pveum user token add "$PVE_USER" "$PVE_TOKEN_NAME" \
      --privsep 1 \
      --comment "Homehost worker API token" \
      --output-format json)"
    umask "$old_umask"

    if command -v jq >/dev/null 2>&1; then
      created_token_secret="$(printf '%s' "$token_json" | jq -r '.value // empty')"
    else
      created_token_secret="$(printf '%s' "$token_json" | sed -n 's/.*"value"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
    fi
    unset token_json
    [[ -n "$created_token_secret" ]] || die "failed to parse token secret from pveum output"
  fi
fi

# --- 5. Scoped ACLs (granted to BOTH user and privsep token) ---
# Because --privsep 1 is enabled, the effective permissions of an API token are
# the intersection of the user's ACLs and the token's own ACLs.

ACL_PATHS=(
  "/vms"
  "/pool"
  "/storage/${PVE_STORAGE}"
)

for acl_path in "${ACL_PATHS[@]}"; do
  log "granting ${PVE_ROLE} on ${acl_path} to user and token"
  run pveum acl modify "$acl_path" -user "$PVE_USER" -role "$PVE_ROLE" -propagate 1
  run pveum acl modify "$acl_path" -token "$PVE_FULL_TOKEN" -role "$PVE_ROLE" -propagate 1
done

# /sdn is standard on PVE 8+; apply cleanly and warn only on older PVE without SDN paths.
if [[ "$DRY_RUN" -eq 1 ]]; then
  run pveum acl modify /sdn -user "$PVE_USER" -role "$PVE_ROLE" -propagate 1
  run pveum acl modify /sdn -token "$PVE_FULL_TOKEN" -role "$PVE_ROLE" -propagate 1
else
  if pveum acl modify /sdn -user "$PVE_USER" -role "$PVE_ROLE" -propagate 1 2>/dev/null \
    && pveum acl modify /sdn -token "$PVE_FULL_TOKEN" -role "$PVE_ROLE" -propagate 1 2>/dev/null; then
    log "granted ${PVE_ROLE} on /sdn to user and token"
  else
    warn "could not apply ACL on /sdn (expected only on PVE < 8 without SDN)"
  fi
fi

# --- 6. Output token secret safely (once) and next steps ---

if [[ -n "$created_token_secret" ]]; then
  if [[ -n "$TOKEN_OUT" ]]; then
    old_umask="$(umask)"
    umask 077
    out_dir="$(dirname "$TOKEN_OUT")"
    tmp_tok="$(mktemp "${out_dir}/.proxmox-token.XXXXXX")"
    trap 'rm -f "${tmp_tok:-}"' EXIT
    printf '%s\n' "$created_token_secret" >"$tmp_tok"
    chmod 0600 "$tmp_tok"
    mv -fT -- "$tmp_tok" "$TOKEN_OUT"
    trap - EXIT
    umask "$old_umask"
    log "wrote token secret atomically to ${TOKEN_OUT} (mode 0600)"
  else
    cat <<EOF

========================================================================
NEW PROXMOX API TOKEN (shown ONCE — store in PROXMOX_TOKEN_SECRET_FILE)
========================================================================
PROXMOX_TOKEN_ID=${PVE_FULL_TOKEN}
PROXMOX_TOKEN_SECRET=${created_token_secret}
========================================================================

Save the secret on your control-plane VM with mode 0600:
  (umask 077 && cat > infra/private/proxmox-token.secret)
EOF
  fi
  unset created_token_secret
elif [[ "$DRY_RUN" -eq 0 ]]; then
  log "existing token ${PVE_FULL_TOKEN} preserved (Proxmox never re-displays an existing secret)"
  log "to rotate: pveum user token remove ${PVE_USER} ${PVE_TOKEN_NAME} && re-run this script"
fi

cat <<EOF

Next steps:
  1. Copy the Proxmox cluster root CA to your control-plane VM so TLS verification stays ON:
       scp /etc/pve/pve-root-ca.pem <cp-user>@<homehost-cp>:~/projects/homehost/infra/private/proxmox-ca.pem
     Then set PROXMOX_CA_CERT_FILE to that path (keep PROXMOX_TLS_INSECURE=false).
  2. Attach a second virtio NIC on your control-plane VM to bridge '${PVE_BRIDGE}'
     and run infra/proxmox/control-plane-net.sh inside the control-plane VM.
  3. Bake the Homehost Proxmox templates on this PVE host:
       WORKER_SSH_PUBKEY_FILE=/path/to/proxmox-worker-ssh_ed25519.pub \\
       WORKER_SSH_SOURCE_IP=10.10.0.1 \\
       PVE_STORAGE=${PVE_STORAGE} PVE_BRIDGE=${PVE_BRIDGE} \\
       bash infra/proxmox/build-templates.sh
  4. Verify everything read-only:
       bash infra/proxmox/check-proxmox.sh
EOF
log "done"
