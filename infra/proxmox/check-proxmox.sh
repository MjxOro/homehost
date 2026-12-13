#!/usr/bin/env bash
# Read-only readiness probe for Homehost on Proxmox VE. Never mutates anything.
# Proxmox twin of infra/host/check.sh.
#
# Can run on:
#   - The Proxmox VE host (checks KVM, PVE version, storage, vmbr1, RBAC/token,
#     NVIDIA host devices, and baked templates).
#   - The control-plane VM (checks worker env, TLS/CA config, token & SSH key
#     file permissions, VMID fencing, live PVE API connectivity + templates,
#     tenant router forwarding/nftables, and Traefik edge).
#
# Usage:
#   bash infra/proxmox/check-proxmox.sh [--host|--control-plane] [--env <worker.env>]
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
CONTRACT_FILE="${REPO_ROOT}/apps/worker/internal/contract/contract.json"

MODE="auto"
ENV_FILE=""

fail=0
warn_count=0

ok()   { printf 'ok   %s\n' "$1"; }
warn() { printf 'WARN %s\n' "$1"; warn_count=$((warn_count + 1)); }
miss() { printf 'MISS %s\n' "$1"; fail=1; }
info() { printf 'info %s\n' "$1"; }

usage() {
  cat <<'EOF'
Usage: check-proxmox.sh [--host | --control-plane] [--env <worker.env>] [--help]

Read-only preflight probe for Homehost on Proxmox VE. Never modifies anything.
Auto-detects whether it is running on a Proxmox host or a control-plane VM.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --host)
      MODE="host"
      shift
      ;;
    --control-plane)
      MODE="control-plane"
      shift
      ;;
    --env)
      [[ $# -ge 2 ]] || { echo "check-proxmox: --env requires a path" >&2; exit 2; }
      ENV_FILE="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "check-proxmox: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

# Safely parse a KEY=VALUE from an env file without executing shell code.
read_env_file_var() {
  local file=$1 key=$2 val=""
  [[ -r "$file" ]] || return 0
  val="$(awk -v k="$key" '
    /^[[:space:]]*#/ || /^[[:space:]]*$/ { next }
    {
      line = $0
      sub(/^[[:space:]]*export[[:space:]]+/, "", line)
      idx = index(line, "=")
      if (idx > 0 && substr(line, 1, idx - 1) == k) {
        v = substr(line, idx + 1)
        sub(/[[:space:]]+$/, "", v)
        if ((substr(v, 1, 1) == "\"" && substr(v, length(v), 1) == "\"") ||
            (substr(v, 1, 1) == "'"'"'" && substr(v, length(v), 1) == "'"'"'")) {
          v = substr(v, 2, length(v) - 2)
        }
        last = v
      }
    }
    END { if (last != "") print last }
  ' "$file")"
  printf '%s' "$val"
}

# Prefer already-exported environment; fall back to ENV_FILE when present.
get_cfg() {
  local key=$1 default_val=${2:-}
  local val="${!key-}"
  if [[ -z "$val" && -n "$ENV_FILE" && -r "$ENV_FILE" ]]; then
    val="$(read_env_file_var "$ENV_FILE" "$key")"
  fi
  if [[ -z "$val" ]]; then
    val="$default_val"
  fi
  printf '%s' "$val"
}

check_secret_perms() {
  local path=$1 label=$2
  if [[ ! -f "$path" ]]; then
    miss "${label} not found: ${path}"
    return 1
  fi
  if [[ ! -r "$path" ]]; then
    miss "${label} not readable: ${path}"
    return 1
  fi
  local mode
  mode="$(stat -c '%a' "$path" 2>/dev/null || echo unknown)"
  if [[ "$mode" == "600" || "$mode" == "400" ]]; then
    ok "${label} permissions ${mode} (${path})"
    return 0
  else
    miss "${label} permissions are ${mode} (must be 600 or 400): ${path}"
    return 1
  fi
}

has_gpu_plan() {
  if [[ -r "$CONTRACT_FILE" ]] && command -v jq >/dev/null 2>&1; then
    local n
    n="$(jq '[.plans[] | select(.gpu)] | length' "$CONTRACT_FILE" 2>/dev/null || echo 0)"
    [[ "${n:-0}" -gt 0 ]]
    return $?
  fi
  return 1
}

if [[ -z "$ENV_FILE" && -r "${REPO_ROOT}/infra/private/worker.env" ]]; then
  ENV_FILE="${REPO_ROOT}/infra/private/worker.env"
fi

if [[ "$MODE" == "auto" ]]; then
  if command -v pveversion >/dev/null 2>&1; then
    MODE="host"
  else
    MODE="control-plane"
  fi
fi

info "mode: ${MODE}"
[[ -n "$ENV_FILE" ]] && info "env file: ${ENV_FILE}"

# Shared template contract defaults.
TPL_CONTAINER="$(get_cfg PROXMOX_TEMPLATE_CONTAINER homehost-ubuntu-2404-container)"
TPL_CONTAINER_GPU="$(get_cfg PROXMOX_TEMPLATE_CONTAINER_GPU homehost-ubuntu-2404-container-gpu)"
TPL_VM="$(get_cfg PROXMOX_TEMPLATE_VM homehost-ubuntu-2404-vm)"
TPL_DESKTOP="$(get_cfg PROXMOX_TEMPLATE_DESKTOP_XFCE homehost-ubuntu-2404-desktop-xfce)"
CFG_STORAGE="$(get_cfg PROXMOX_STORAGE local-zfs)"
CFG_BRIDGE="$(get_cfg PROXMOX_BRIDGE vmbr1)"

# ==============================================================================
# MODE 1: PROXMOX VE HOST CHECKS
# ==============================================================================
check_host() {
  if [[ -c /dev/kvm ]]; then
    ok "/dev/kvm present"
  else
    miss "/dev/kvm missing (enable VT-x/AMD-V in firmware)"
  fi

  if grep -qE '^flags.*(vmx|svm)' /proc/cpuinfo 2>/dev/null; then
    ok "CPU virtualization flags"
  else
    miss "CPU virtualization flags missing"
  fi

  for bin in pveversion pveum pvesm pvesh qm pct jq; do
    if command -v "$bin" >/dev/null 2>&1; then
      if [[ "$bin" == "pveversion" ]]; then
        ok "pveversion $(pveversion 2>/dev/null | head -n 1)"
      else
        ok "$bin installed"
      fi
    else
      miss "$bin not installed"
    fi
  done

  local mem_gb
  mem_gb="$(free -g | awk '/^Mem:/ {print $2}')"
  if [[ "${mem_gb:-0}" -ge 16 ]]; then
    ok "RAM ${mem_gb}G"
  else
    miss "RAM ${mem_gb}G (<16G thin for tenants)"
  fi

  if command -v pvesm >/dev/null 2>&1; then
    if pvesm status --storage "$CFG_STORAGE" >/dev/null 2>&1; then
      local st_line
      st_line="$(pvesm status --storage "$CFG_STORAGE" 2>/dev/null | awk 'NR==2 {print $2, $3, $6, $7}')"
      ok "storage ${CFG_STORAGE} active (${st_line})"
    else
      miss "storage ${CFG_STORAGE} missing or inactive (check 'pvesm status')"
    fi
  fi

  if ip link show dev "$CFG_BRIDGE" >/dev/null 2>&1; then
    if ip -o addr show dev "$CFG_BRIDGE" scope global 2>/dev/null | grep -q .; then
      warn "tenant bridge ${CFG_BRIDGE} has a global host IP (remove it for strict L2 isolation)"
    else
      ok "tenant bridge ${CFG_BRIDGE} present and L2-isolated (no host IP)"
    fi
  else
    miss "tenant bridge ${CFG_BRIDGE} missing (run infra/proxmox/setup-proxmox.sh)"
  fi

  if command -v pveum >/dev/null 2>&1; then
    local pve_role pve_token_id pve_user pve_tok_name
    pve_role="$(get_cfg PVE_ROLE HomehostWorker)"
    pve_token_id="$(get_cfg PROXMOX_TOKEN_ID 'homehost@pve!worker')"
    pve_user="${pve_token_id%!*}"
    pve_tok_name="${pve_token_id#*!}"

    local roles_json users_json
    roles_json="$(pveum role list --output-format json 2>/dev/null || echo '[]')"
    if command -v jq >/dev/null 2>&1; then
      if printf '%s' "$roles_json" | jq -e --arg r "$pve_role" 'any(.[]; .roleid == $r)' >/dev/null 2>&1; then
        ok "PVE role ${pve_role} present"
      else
        miss "PVE role ${pve_role} missing (run infra/proxmox/setup-proxmox.sh)"
      fi
    elif printf '%s' "$roles_json" | tr -d ' \t\r\n' | grep -Fq "\"roleid\":\"${pve_role}\""; then
      ok "PVE role ${pve_role} present"
    else
      miss "PVE role ${pve_role} missing (run infra/proxmox/setup-proxmox.sh)"
    fi

    users_json="$(pveum user list --output-format json 2>/dev/null || echo '[]')"
    local user_found=0
    if command -v jq >/dev/null 2>&1; then
      if printf '%s' "$users_json" | jq -e --arg u "$pve_user" 'any(.[]; .userid == $u)' >/dev/null 2>&1; then
        user_found=1
      fi
    elif printf '%s' "$users_json" | tr -d ' \t\r\n' | grep -Fq "\"userid\":\"${pve_user}\""; then
      user_found=1
    fi

    if [[ "$user_found" -eq 1 ]]; then
      ok "PVE user ${pve_user} present"
      if command -v jq >/dev/null 2>&1; then
        local tok_json privsep
        tok_json="$(pveum user token list "$pve_user" --output-format json 2>/dev/null \
          | jq -c --arg t "$pve_tok_name" '[.[] | select(.tokenid == $t)] | .[0] // empty' || true)"
        if [[ -z "$tok_json" ]]; then
          miss "PVE API token ${pve_token_id} missing (run infra/proxmox/setup-proxmox.sh)"
        else
          privsep="$(printf '%s' "$tok_json" \
            | jq -r 'if has("privsep") then (.privsep | tostring) else "0" end')"
          if [[ "$privsep" == "1" || "$privsep" == "true" ]]; then
            ok "PVE API token ${pve_token_id} present with privsep=1"
          else
            miss "PVE API token ${pve_token_id} has privsep disabled (${privsep}; must be 1)"
          fi
        fi
      fi
    else
      miss "PVE user ${pve_user} missing (run infra/proxmox/setup-proxmox.sh)"
    fi
  fi

  if [[ -r /etc/pve/pve-root-ca.pem ]]; then
    ok "/etc/pve/pve-root-ca.pem readable (copy to control-plane PROXMOX_CA_CERT_FILE)"
  else
    miss "/etc/pve/pve-root-ca.pem missing"
  fi

  # Check baked templates locally via pvesh.
  if command -v pvesh >/dev/null 2>&1 && command -v jq >/dev/null 2>&1; then
    local resources
    resources="$(pvesh get /cluster/resources --type vm --output-format json 2>/dev/null || echo '[]')"
    local required_tpls=("$TPL_CONTAINER" "$TPL_VM" "$TPL_DESKTOP")
    if has_gpu_plan || [[ -c /dev/nvidia0 ]]; then
      required_tpls+=("$TPL_CONTAINER_GPU")
    fi
    local tpl vmid
    for tpl in "${required_tpls[@]}"; do
      vmid="$(printf '%s' "$resources" | jq -r --arg n "$tpl" \
        '.[] | select(.template == 1 and .name == $n) | .vmid' | head -n 1)"
      if [[ -n "$vmid" ]]; then
        ok "template ${tpl} (VMID ${vmid})"
      else
        miss "template ${tpl} missing (run infra/proxmox/build-templates.sh)"
      fi
    done
  fi

  # Check NVIDIA GPU host prerequisites when GPU plans exist or GPU hardware is present.
  if has_gpu_plan || [[ -c /dev/nvidia0 ]]; then
    if command -v nvidia-smi >/dev/null 2>&1 && nvidia-smi -L >/dev/null 2>&1; then
      ok "NVIDIA GPU $(nvidia-smi --query-gpu=name,driver_version --format=csv,noheader 2>/dev/null | head -n 1)"
    else
      miss "no usable NVIDIA GPU on PVE host (GPU container plans will fail)"
    fi
    if [[ -c /dev/nvidia0 && -c /dev/nvidiactl ]]; then
      ok "NVIDIA host device nodes (/dev/nvidia0, /dev/nvidiactl) present"
    else
      miss "NVIDIA device nodes missing on PVE host"
    fi
  else
    info "no NVIDIA GPU detected on host (GPU template optional)"
  fi
}

# ==============================================================================
# MODE 2: CONTROL-PLANE VM CHECKS
# ==============================================================================
check_control_plane() {
  local provider api_url node token_id token_secret token_secret_file
  local ca_file tls_insecure vmid_min vmid_max worker_ssh_key worker_ssh_src
  local ipv6_prefix base_domain

  provider="$(get_cfg WORKER_PROVIDER incus)"
  api_url="$(get_cfg PROXMOX_API_URL '')"
  node="$(get_cfg PROXMOX_NODE '')"
  token_id="$(get_cfg PROXMOX_TOKEN_ID '')"
  token_secret="$(get_cfg PROXMOX_TOKEN_SECRET '')"
  token_secret_file="$(get_cfg PROXMOX_TOKEN_SECRET_FILE '')"
  ca_file="$(get_cfg PROXMOX_CA_CERT_FILE '')"
  tls_insecure="$(get_cfg PROXMOX_TLS_INSECURE false)"
  vmid_min="$(get_cfg PROXMOX_VMID_MIN 10000)"
  vmid_max="$(get_cfg PROXMOX_VMID_MAX 19999)"
  worker_ssh_key="$(get_cfg PROXMOX_WORKER_SSH_KEY_FILE '')"
  worker_ssh_src="$(get_cfg PROXMOX_WORKER_SSH_SOURCE_IP '')"
  ipv6_prefix="$(get_cfg IPV6_PREFIX '')"
  base_domain="$(get_cfg WORKER_BASE_DOMAIN '')"

  for bin in curl jq ss; do
    if command -v "$bin" >/dev/null 2>&1; then
      ok "$bin installed"
    else
      miss "$bin not installed"
    fi
  done

  if [[ "$provider" == "proxmox" ]]; then
    ok "WORKER_PROVIDER=proxmox"
  else
    miss "WORKER_PROVIDER=${provider} (expected proxmox)"
  fi

  if [[ -n "$ENV_FILE" && -f "$ENV_FILE" ]]; then
    local env_mode
    env_mode="$(stat -c '%a' "$ENV_FILE" 2>/dev/null || echo unknown)"
    if [[ "$env_mode" == "600" || "$env_mode" == "400" ]]; then
      ok "worker env permissions ${env_mode} (${ENV_FILE})"
    else
      miss "worker env permissions are ${env_mode} (must be 600): ${ENV_FILE}"
    fi
  fi

  # API URL & TLS checks.
  local api_url_valid=0
  if [[ "$api_url" =~ ^https://[^[:space:][:cntrl:]]+$ ]]; then
    ok "PROXMOX_API_URL uses HTTPS (${api_url})"
    api_url_valid=1
  else
    miss "PROXMOX_API_URL must start with https:// and contain no whitespace (got: ${api_url:-<unset>})"
  fi

  local tls_insecure_flag=0
  case "${tls_insecure,,}" in
    false|0|"")
      ok "PROXMOX_TLS_INSECURE=false (strict TLS verification enabled)"
      ;;
    true|1|yes)
      # Deliberately fail readiness and refuse sending API tokens over unverified TLS.
      tls_insecure_flag=1
      miss "PROXMOX_TLS_INSECURE=true (INSECURE: copy /etc/pve/pve-root-ca.pem to PROXMOX_CA_CERT_FILE and set PROXMOX_TLS_INSECURE=false)"
      ;;
    *)
      tls_insecure_flag=1
      miss "PROXMOX_TLS_INSECURE has invalid boolean value: ${tls_insecure}"
      ;;
  esac

  if [[ -n "$ca_file" ]]; then
    if [[ -r "$ca_file" ]] && grep -q 'BEGIN CERTIFICATE' "$ca_file" 2>/dev/null; then
      ok "PROXMOX_CA_CERT_FILE readable PEM (${ca_file})"
    else
      miss "PROXMOX_CA_CERT_FILE missing or not a PEM certificate: ${ca_file}"
    fi
  else
    info "PROXMOX_CA_CERT_FILE unset (using system trust store)"
  fi

  # Token ID & least-privilege check (strict format + case-insensitive root@pam block).
  local token_id_valid=0
  if [[ -z "$token_id" ]]; then
    miss "PROXMOX_TOKEN_ID is not set"
  elif [[ "${token_id,,}" == root@pam!* || "${token_id,,}" == root@pam ]]; then
    miss "PROXMOX_TOKEN_ID uses root@pam (forbidden: use least-privilege homehost@pve!worker)"
  elif [[ "$token_id" =~ ^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+![A-Za-z0-9._-]+$ ]]; then
    ok "PROXMOX_TOKEN_ID=${token_id}"
    token_id_valid=1
  else
    miss "PROXMOX_TOKEN_ID malformed (expected user@realm!tokenname, got: ${token_id})"
  fi

  # Token secret check (prefer _FILE with 0600; never print secret value).
  local resolved_secret=""
  local secret_valid=0
  if [[ -n "$token_secret_file" ]]; then
    if check_secret_perms "$token_secret_file" "PROXMOX_TOKEN_SECRET_FILE"; then
      resolved_secret="$(tr -d '\r\n' <"$token_secret_file")"
      resolved_secret="${resolved_secret#"${resolved_secret%%[![:space:]]*}"}"
      resolved_secret="${resolved_secret%"${resolved_secret##*[![:space:]]}"}"
      if [[ -z "$resolved_secret" ]]; then
        miss "PROXMOX_TOKEN_SECRET_FILE is empty: ${token_secret_file}"
      else
        secret_valid=1
      fi
    fi
  elif [[ -n "$token_secret" ]]; then
    resolved_secret="${token_secret//$'\r'/}"
    resolved_secret="${resolved_secret//$'\n'/}"
    resolved_secret="${resolved_secret#"${resolved_secret%%[![:space:]]*}"}"
    resolved_secret="${resolved_secret%"${resolved_secret##*[![:space:]]}"}"
    if [[ -z "$resolved_secret" ]]; then
      miss "PROXMOX_TOKEN_SECRET is empty after trimming whitespace"
    else
      secret_valid=1
      warn "PROXMOX_TOKEN_SECRET set inline (prefer PROXMOX_TOKEN_SECRET_FILE with mode 0600 in prod)"
    fi
  else
    miss "neither PROXMOX_TOKEN_SECRET_FILE nor PROXMOX_TOKEN_SECRET is set"
  fi

  # Prevent curl -K - config-file injection by rejecting quotes, backslashes,
  # whitespace, or control characters in the token secret.
  if [[ "$secret_valid" -eq 1 ]]; then
    if [[ "$resolved_secret" =~ [[:space:][:cntrl:]] || "$resolved_secret" == *'"'* || "$resolved_secret" == *'\'* ]]; then
      miss "PROXMOX_TOKEN_SECRET contains invalid characters (quotes, backslash, whitespace, or control chars)"
      secret_valid=0
    fi
  fi

  local node_valid=0 storage_valid=0
  if [[ -z "$node" ]]; then
    miss "PROXMOX_NODE is not set"
  elif [[ "$node" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
    ok "PROXMOX_NODE=${node}"
    node_valid=1
  else
    miss "PROXMOX_NODE contains invalid characters: ${node}"
  fi

  if [[ "$CFG_STORAGE" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
    storage_valid=1
  else
    miss "PROXMOX_STORAGE contains invalid characters: ${CFG_STORAGE}"
  fi

  # VMID fencing range check (must not overlap template IDs 9001..9004).
  if [[ "$vmid_min" =~ ^[0-9]+$ && "$vmid_max" =~ ^[0-9]+$ ]] \
    && (( 10#$vmid_min >= 100 && 10#$vmid_min < 10#$vmid_max )); then
    if (( 10#$vmid_min <= 9004 && 10#$vmid_max >= 9001 )); then
      miss "PROXMOX_VMID_MIN..MAX (${vmid_min}..${vmid_max}) overlaps template VMIDs 9001..9004"
    else
      ok "VMID fence [${vmid_min}, ${vmid_max}] disjoint from template VMIDs 9001..9004"
    fi
  else
    miss "invalid PROXMOX_VMID_MIN..MAX (${vmid_min}..${vmid_max})"
  fi

  # Worker LXC SSH key & pinned source IP check.
  if [[ -n "$worker_ssh_key" ]]; then
    check_secret_perms "$worker_ssh_key" "PROXMOX_WORKER_SSH_KEY_FILE" || true
    if [[ -n "$worker_ssh_src" && "$worker_ssh_src" =~ ^[0-9a-fA-F.:]+$ ]]; then
      ok "PROXMOX_WORKER_SSH_SOURCE_IP=${worker_ssh_src}"
    else
      miss "PROXMOX_WORKER_SSH_KEY_FILE is set but PROXMOX_WORKER_SSH_SOURCE_IP is missing or invalid"
    fi
  else
    warn "PROXMOX_WORKER_SSH_KEY_FILE unset (required for LXC container provisioning and exec)"
  fi

  # Live read-only PVE API probes (pass Authorization header via stdin config,
  # never in argv where other local users could inspect /proc/<pid>/cmdline).
  # Never transmit real credentials when PROXMOX_TLS_INSECURE is enabled.
  if [[ "$tls_insecure_flag" -eq 1 ]]; then
    info "skipping live Proxmox API probe while PROXMOX_TLS_INSECURE is enabled (refusing to transmit token with -k)"
  elif [[ "$api_url_valid" -eq 1 && "$token_id_valid" -eq 1 && "$secret_valid" -eq 1 ]] \
    && command -v curl >/dev/null 2>&1 && command -v jq >/dev/null 2>&1; then
    local curl_tls_args=(--proto '=https' --tlsv1.2)
    if [[ -n "$ca_file" && -r "$ca_file" ]]; then
      curl_tls_args+=(--cacert "$ca_file")
    fi

    pve_get() {
      local ep=$1
      local base="${api_url%/}"
      curl -fsS --max-time 10 "${curl_tls_args[@]}" -K - "${base}/api2/json${ep}" <<EOF
header = "Authorization: PVEAPIToken=${token_id}=${resolved_secret}"
EOF
    }

    local ver_json pve_ver
    if ver_json="$(pve_get /version 2>/dev/null)"; then
      pve_ver="$(printf '%s' "$ver_json" | jq -r '.data.version // "unknown"')"
      ok "Proxmox API reachable and authenticated (PVE ${pve_ver})"

      if [[ "$node_valid" -eq 1 && "$storage_valid" -eq 1 ]]; then
        if pve_get "/nodes/${node}/storage/${CFG_STORAGE}/status" >/dev/null 2>&1; then
          ok "storage ${CFG_STORAGE} accessible on node ${node}"
        else
          miss "storage ${CFG_STORAGE} inaccessible on node ${node} (check node name and Datastore.Audit ACL)"
        fi
      fi

      local res_json
      if res_json="$(pve_get '/cluster/resources?type=vm' 2>/dev/null)"; then
        local required_tpls=("$TPL_CONTAINER" "$TPL_VM" "$TPL_DESKTOP")
        if has_gpu_plan; then
          required_tpls+=("$TPL_CONTAINER_GPU")
        fi
        local tpl found_vmid
        for tpl in "${required_tpls[@]}"; do
          found_vmid="$(printf '%s' "$res_json" | jq -r --arg n "$tpl" --arg node "$node" \
            '.data[] | select(.template == 1 and .name == $n and ($node == "" or .node == $node)) | .vmid' \
            | head -n 1)"
          if [[ -n "$found_vmid" ]]; then
            ok "API template ${tpl} (VMID ${found_vmid})"
          else
            if [[ "$tpl" == "$TPL_CONTAINER_GPU" ]]; then
              warn "GPU template ${tpl} not found on node ${node} (GPU container plans will fail until built on a GPU host)"
            else
              miss "API template ${tpl} missing on node ${node} (run infra/proxmox/build-templates.sh on PVE host)"
            fi
          fi
        done
      else
        miss "GET /cluster/resources?type=vm failed (check VM.Audit ACL on /vms)"
      fi
    else
      miss "Proxmox API unreachable or TLS/auth failed (${api_url}/api2/json/version)"
    fi
  fi
  unset resolved_secret token_secret

  # Control-plane networking & routing probes.
  if [[ "$(sysctl -n net.ipv4.ip_forward 2>/dev/null || echo 0)" == "1" ]]; then
    ok "net.ipv4.ip_forward=1"
  else
    miss "net.ipv4.ip_forward is not 1 (run infra/proxmox/control-plane-net.sh)"
  fi

  if [[ -n "$ipv6_prefix" ]]; then
    if [[ "$(sysctl -n net.ipv6.conf.all.forwarding 2>/dev/null || echo 0)" == "1" ]]; then
      ok "net.ipv6.conf.all.forwarding=1"
    else
      miss "net.ipv6.conf.all.forwarding is not 1 (run infra/proxmox/control-plane-net.sh)"
    fi

    local pfx="${ipv6_prefix%%/*}"
    while [[ "$pfx" == *: ]]; do pfx="${pfx%:}"; done
    if ip -6 -o addr show scope global 2>/dev/null | grep -qF " ${pfx}::ffff/64 "; then
      ok "tenant IPv6 gateway ${pfx}::ffff/64 present"
    else
      miss "tenant IPv6 gateway ${pfx}::ffff/64 missing (run infra/proxmox/control-plane-net.sh)"
    fi
    if ip -6 -o addr show scope global 2>/dev/null | grep -qF " ${pfx}::22/128 "; then
      ok "SSH gateway IPv6 ${pfx}::22/128 present"
    else
      miss "SSH gateway IPv6 ${pfx}::22/128 missing (run infra/proxmox/control-plane-net.sh)"
    fi
  else
    info "IPV6_PREFIX unset (IPv6 checks skipped)"
  fi

  if command -v nft >/dev/null 2>&1; then
    if nft list table inet homehost_tenant >/dev/null 2>&1; then
      ok "nftables table inet homehost_tenant active (tenant NAT + RFC1918 isolation)"
    else
      warn "nftables table inet homehost_tenant not visible (may need sudo or run control-plane-net.sh)"
    fi
    if [[ -n "$ipv6_prefix" ]]; then
      if nft list table inet homehost_sshgw >/dev/null 2>&1; then
        ok "nftables table inet homehost_sshgw active ([::22]:22 -> :2222)"
      else
        warn "nftables table inet homehost_sshgw not visible (may need sudo or run control-plane-net.sh)"
      fi
    fi
  fi

  # Edge Traefik & ports probe (mirrors infra/host/check.sh).
  if command -v docker >/dev/null 2>&1 && docker ps --format '{{.Names}}' 2>/dev/null | grep -q '^homehost-edge-traefik-1$'; then
    ok "edge traefik container running"
    local gui_count=0
    if [[ -d "${REPO_ROOT}/infra/traefik/routes" ]]; then
      gui_count="$(find "${REPO_ROOT}/infra/traefik/routes" -maxdepth 1 -name 'gui-*.yml' 2>/dev/null | wc -l)"
    fi
    info "desktop route files (gui-*.yml): ${gui_count}"
    if command -v dig >/dev/null 2>&1 && [[ -n "$base_domain" ]]; then
      local probe got got6
      probe="probe-vnc.${base_domain}"
      got="$(dig +short A "$probe" @1.1.1.1 2>/dev/null | head -n 1 || true)"
      got6="$(dig +short AAAA "$probe" @1.1.1.1 2>/dev/null | head -n 1 || true)"
      info "desktop wildcard probe ${probe} -> ${got:-<none>} ${got6:-<none>}"
    fi
  else
    info "edge traefik not running yet"
    for port in 80 443; do
      if ss -tln 2>/dev/null | grep -q ":${port} "; then
        warn "port ${port} already bound (Traefik will need it)"
      else
        ok "port ${port} free"
      fi
    done
  fi

  local pub
  pub="$(curl -fsS --proto '=https' --tlsv1.2 --max-time 6 https://ifconfig.me 2>/dev/null || echo UNKNOWN)"
  info "public IPv4 as seen from internet: ${pub}"
  info "if 100.64-127.x.x or different from router WAN IP, inbound IPv4 is behind CGNAT"
}

case "$MODE" in
  host)          check_host ;;
  control-plane) check_control_plane ;;
  *)             echo "check-proxmox: invalid mode ${MODE}" >&2; exit 2 ;;
esac

if [[ "$fail" -eq 0 && "$warn_count" -eq 0 ]]; then
  printf 'READY\n'
elif [[ "$fail" -eq 0 ]]; then
  printf 'READY WITH WARNINGS (%d warning(s); see WARN lines)\n' "$warn_count"
else
  printf 'NOT READY (see MISS lines)\n'
fi

exit "$fail"
