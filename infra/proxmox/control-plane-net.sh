#!/usr/bin/env bash
# Idempotent network, DHCPv4, NAT, IPv6 gateway, SSHGW DNAT, and tenant
# isolation firewall setup for the Homehost control-plane VM (`homehost-cp`).
#
# Run as root inside the control-plane VM, which has two virtio NICs:
#   - WAN_IF    (e.g. ens18, attached to vmbr0 / home LAN / management)
#   - TENANT_IF (e.g. ens19, attached to isolated tenant bridge vmbr1)
#
# Security highlight:
#   Tenant boxes on vmbr1 are NAT'd to the internet and routed over IPv6, but
#   nftables forward rules (priority filter - 10, ahead of Docker) explicitly
#   DROP all tenant traffic destined for RFC1918 / link-local / CGNAT / ULA
#   addresses, any configured home LAN GUA IPv6 prefixes, and the Proxmox
#   management host IP(s) (:8006). A compromised tenant box cannot reach your
#   home LAN, router, or Proxmox VE hypervisor.
#
# Never flushes the global nftables ruleset and never clobbers Docker's chains.
# Installs a persistent systemd unit (homehost-docker-user.service) so Docker
# DOCKER-USER forward rules survive reboots and Docker daemon restarts.
#
# Usage:
#   sudo TENANT_IF=ens19 PVE_MGMT_IPS=192.168.1.10,2001:db8:1::10 \
#     bash infra/proxmox/control-plane-net.sh [--dry-run] [--env <worker.env>]
set -euo pipefail

DRY_RUN=0
ENV_FILE="${WORKER_ENV_FILE:-}"
WAN_IF="${WAN_IF:-}"
TENANT_IF="${TENANT_IF:-}"
WG_IF="${WG_IF:-r64lan}"

TENANT_IPV4_CIDR="${TENANT_IPV4_CIDR:-10.10.0.1/24}"
DHCP_RANGE_START="${DHCP_RANGE_START:-10.10.0.10}"
DHCP_RANGE_END="${DHCP_RANGE_END:-10.10.0.250}"
DHCP_LEASE="${DHCP_LEASE:-12h}"
DHCP_DNS="${DHCP_DNS:-1.1.1.1,8.8.8.8}"

IPV6_PREFIX="${IPV6_PREFIX:-}"
SSHGW_PORT="${SSHGW_PORT:-2222}"
# Optional comma-separated IPv4/IPv6 management IPs of the Proxmox hypervisor(s)
# to block explicitly from tenant traffic (PVE_MGMT_IP kept as singular alias).
PVE_MGMT_IP="${PVE_MGMT_IP:-}"
PVE_MGMT_IPS="${PVE_MGMT_IPS:-}"

BLOCKED_V4_DEFAULT="10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 100.64.0.0/10"
# Append your home LAN GUA IPv6 prefix(es) here if your home LAN has native
# global IPv6 (e.g. "fc00::/7, fe80::/10, 2001:db8:home::/64").
BLOCKED_V6_DEFAULT="fc00::/7, fe80::/10"
BLOCKED_CIDRS_V4="${BLOCKED_CIDRS_V4:-$BLOCKED_V4_DEFAULT}"
BLOCKED_CIDRS_V6="${BLOCKED_CIDRS_V6:-$BLOCKED_V6_DEFAULT}"

log()  { printf '%s control-plane-net: %s\n' "$(date -u +%H:%M:%S)" "$*"; }
warn() { printf '%s control-plane-net: WARN: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; }
die()  { printf '%s control-plane-net: ERROR: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
Usage: control-plane-net.sh [--dry-run] [--env <worker.env>] [--help]

Configures the Homehost control-plane VM as the tenant router on vmbr1:
  - Static IPv4 gateway (10.10.0.1/24) + dnsmasq DHCPv4 (port=0, no DNS conflict)
  - IPv4 masquerade NAT out WAN_IF + persistent Docker DOCKER-USER systemd unit
  - Routed IPv6 gateway (<IPV6_PREFIX>::ffff/64) + SSH gateway (<IPV6_PREFIX>::22/128)
  - nftables `inet homehost_sshgw` ([::22]:22 -> :2222 DNAT)
  - nftables `inet homehost_tenant` blocking tenant -> LAN/RFC1918/Proxmox :8006

Environment variables:
  TENANT_IF          Second NIC attached to vmbr1 (required if not auto-detectable)
  WAN_IF             Uplink NIC attached to vmbr0 (default: default IPv4 route dev)
  WG_IF              WireGuard interface carrying routed IPv6 (default: r64lan)
  IPV6_PREFIX        Routed /64 prefix (or read from --env / worker.env)
  TENANT_IPV4_CIDR   Tenant gateway IPv4/prefix (default: 10.10.0.1/24)
  DHCP_RANGE_START   First DHCPv4 lease IP (default: 10.10.0.10)
  DHCP_RANGE_END     Last DHCPv4 lease IP (default: 10.10.0.250)
  DHCP_LEASE         DHCPv4 lease duration, e.g. 12h or infinite (default: 12h)
  DHCP_DNS           Comma-separated IPv4 DNS servers (default: 1.1.1.1,8.8.8.8)
  PVE_MGMT_IPS       Comma-separated Proxmox management IPv4/IPv6 addresses to block
  PVE_MGMT_IP        Single Proxmox management IPv4/IPv6 (combined with PVE_MGMT_IPS)
  BLOCKED_CIDRS_V4   Comma-separated IPv4 CIDRs blocked from tenants
  BLOCKED_CIDRS_V6   Comma-separated IPv6 CIDRs blocked from tenants (add home LAN GUA /64s here)
  SSHGW_PORT         Local SSH gateway listen port, 1..65535 (default: 2222)
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    --env)
      [[ $# -ge 2 ]] || die "--env requires a file path"
      ENV_FILE="$2"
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

write_atomic() {
  local dest=$1 mode=$2 content=$3
  if [[ "$DRY_RUN" -eq 1 ]]; then
    log "[dry-run] would write ${dest} (mode ${mode})"
    return 0
  fi
  local dir tmp
  dir="$(dirname "$dest")"
  mkdir -p "$dir"
  tmp="$(mktemp "${dir}/.$(basename "$dest").XXXXXX")"
  if ! printf '%s' "$content" >"$tmp" || ! chmod "$mode" "$tmp" || ! mv -fT -- "$tmp" "$dest"; then
    rm -f "$tmp"
    return 1
  fi
}

# --- Strict input validation helpers (prevent nftables / dnsmasq injection) ---

trim_spaces() {
  local s=$1
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
  printf '%s' "$s"
}

validate_no_newlines() {
  local name=$1 val=$2
  [[ "$val" != *$'\n'* && "$val" != *$'\r'* ]] || die "${name} must not contain newlines"
}

validate_ipv4() {
  local ip=$1
  [[ "$ip" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || return 1
  local o1 o2 o3 o4 oct
  IFS=. read -r o1 o2 o3 o4 <<<"$ip"
  for oct in "$o1" "$o2" "$o3" "$o4"; do
    (( 10#$oct >= 0 && 10#$oct <= 255 )) || return 1
  done
  return 0
}

validate_ipv6() {
  local ip=$1
  [[ -n "$ip" && "$ip" =~ ^[0-9a-fA-F:]+$ && "$ip" == *:* ]] || return 1
  [[ "$ip" != ":" && "$ip" != *:::* ]] || return 1
  [[ ! "$ip" =~ ^:[^:] && ! "$ip" =~ [^:]:$ ]] || return 1
  # Allow at most one "::" zero-compression marker.
  local stripped="${ip/::/}"
  [[ "$stripped" != *::* ]] || return 1
  local groups=0 grp
  local -a parts=()
  local IFS=:
  read -ra parts <<<"$ip"
  for grp in "${parts[@]}"; do
    [[ -z "$grp" ]] && continue
    [[ "$grp" =~ ^[0-9a-fA-F]{1,4}$ ]] || return 1
    groups=$((groups + 1))
  done
  if [[ "$ip" == *::* ]]; then
    (( groups <= 7 )) || return 1
  else
    (( groups == 8 )) || return 1
  fi
  return 0
}

validate_ipv4_cidr() {
  local cidr=$1
  [[ "$cidr" == */* && "${cidr#*/}" != */* ]] || return 1
  local addr="${cidr%/*}" plen="${cidr#*/}"
  validate_ipv4 "$addr" || return 1
  [[ "$plen" =~ ^[0-9]+$ ]] && (( 10#$plen >= 0 && 10#$plen <= 32 ))
}

validate_ipv6_cidr() {
  local cidr=$1
  [[ "$cidr" == */* && "${cidr#*/}" != */* ]] || return 1
  local addr="${cidr%/*}" plen="${cidr#*/}"
  validate_ipv6 "$addr" || return 1
  [[ "$plen" =~ ^[0-9]+$ ]] && (( 10#$plen >= 0 && 10#$plen <= 128 ))
}

# --- Preflight & interface discovery ---

[[ "$(id -u)" -eq 0 ]] || die "must run as root inside the control-plane VM"

for cmd in ip sysctl nft; do
  command -v "$cmd" >/dev/null 2>&1 || die "required command missing: $cmd"
done

if [[ -z "$WAN_IF" ]]; then
  WAN_IF="$(ip -4 route show default 2>/dev/null | awk '{for (i=1;i<=NF;i++) if ($i=="dev") {print $(i+1); exit}}')"
fi
[[ -n "$WAN_IF" ]] || die "could not auto-detect WAN_IF; set WAN_IF=<nic> explicitly"
[[ -e "/sys/class/net/${WAN_IF}" ]] || die "WAN_IF '${WAN_IF}' does not exist"

if [[ -z "$TENANT_IF" ]]; then
  # Pick the sole non-loopback, non-WAN, non-virtual ethernet NIC if unambiguous.
  candidates=()
  for p in /sys/class/net/*; do
    dev="$(basename "$p")"
    [[ "$dev" == "lo" || "$dev" == "$WAN_IF" ]] && continue
    [[ "$dev" == docker* || "$dev" == br-* || "$dev" == veth* || "$dev" == wg* || "$dev" == "$WG_IF" ]] && continue
    [[ -d "${p}/device" ]] || continue
    candidates+=("$dev")
  done
  if [[ "${#candidates[@]}" -eq 1 ]]; then
    TENANT_IF="${candidates[0]}"
  else
    die "could not unambiguously detect TENANT_IF (found: ${candidates[*]:-none}); set TENANT_IF=<nic> explicitly"
  fi
fi

[[ -e "/sys/class/net/${TENANT_IF}" ]] || die "TENANT_IF '${TENANT_IF}' does not exist"
[[ "$TENANT_IF" != "$WAN_IF" ]] || die "TENANT_IF and WAN_IF must be distinct interfaces (both are ${WAN_IF})"
[[ "$TENANT_IF" =~ ^[A-Za-z0-9_.-]+$ ]] || die "invalid TENANT_IF: ${TENANT_IF}"
[[ "$WAN_IF" =~ ^[A-Za-z0-9_.-]+$ ]] || die "invalid WAN_IF: ${WAN_IF}"
[[ "$WG_IF" =~ ^[A-Za-z0-9_.-]+$ ]] || die "invalid WG_IF: ${WG_IF}"

# Escape dots as slashes for sysctl keys on VLAN subinterfaces (e.g. ens19.100 -> ens19/100).
TENANT_IF_SYSCTL="$(printf '%s' "$TENANT_IF" | tr '.' '/')"

# Validate SSHGW_PORT strictly (1..65535).
validate_no_newlines "SSHGW_PORT" "$SSHGW_PORT"
[[ "$SSHGW_PORT" =~ ^[0-9]+$ ]] && (( 10#$SSHGW_PORT >= 1 && 10#$SSHGW_PORT <= 65535 )) \
  || die "invalid SSHGW_PORT '${SSHGW_PORT}' (expected integer 1..65535)"
SSHGW_PORT="$((10#$SSHGW_PORT))"

# Parse and validate IPv4 gateway address, prefix length, canonical subnet, and netmask.
validate_no_newlines "TENANT_IPV4_CIDR" "$TENANT_IPV4_CIDR"
[[ "$TENANT_IPV4_CIDR" == */* && "${TENANT_IPV4_CIDR#*/}" != */* ]] \
  || die "invalid TENANT_IPV4_CIDR: ${TENANT_IPV4_CIDR}"
TENANT_IPV4="${TENANT_IPV4_CIDR%/*}"
TENANT_PREFIXLEN="${TENANT_IPV4_CIDR#*/}"
validate_ipv4 "$TENANT_IPV4" || die "invalid IPv4 in TENANT_IPV4_CIDR: ${TENANT_IPV4_CIDR}"
[[ "$TENANT_PREFIXLEN" =~ ^[0-9]+$ ]] && (( 10#$TENANT_PREFIXLEN >= 16 && 10#$TENANT_PREFIXLEN <= 30 )) \
  || die "invalid IPv4 prefix length in TENANT_IPV4_CIDR: ${TENANT_IPV4_CIDR}"
TENANT_PREFIXLEN="$((10#$TENANT_PREFIXLEN))"

IFS=. read -r o1 o2 o3 o4 <<<"$TENANT_IPV4"
ip_int=$(( (10#$o1 << 24) | (10#$o2 << 16) | (10#$o3 << 8) | 10#$o4 ))
mask_int=$(( (0xFFFFFFFF << (32 - TENANT_PREFIXLEN)) & 0xFFFFFFFF ))
net_int=$(( ip_int & mask_int ))
TENANT_NETMASK="$(( (mask_int >> 24) & 255 )).$(( (mask_int >> 16) & 255 )).$(( (mask_int >> 8) & 255 )).$(( mask_int & 255 ))"
TENANT_SUBNET="$(( (net_int >> 24) & 255 )).$(( (net_int >> 16) & 255 )).$(( (net_int >> 8) & 255 )).$(( net_int & 255 ))/${TENANT_PREFIXLEN}"

# Validate DHCP parameters strictly before writing /etc/dnsmasq.d/homehost-tenant.conf.
validate_no_newlines "DHCP_RANGE_START" "$DHCP_RANGE_START"
validate_no_newlines "DHCP_RANGE_END" "$DHCP_RANGE_END"
validate_no_newlines "DHCP_LEASE" "$DHCP_LEASE"
validate_no_newlines "DHCP_DNS" "$DHCP_DNS"

validate_ipv4 "$DHCP_RANGE_START" || die "invalid DHCP_RANGE_START: ${DHCP_RANGE_START}"
validate_ipv4 "$DHCP_RANGE_END" || die "invalid DHCP_RANGE_END: ${DHCP_RANGE_END}"
[[ "$DHCP_LEASE" =~ ^([0-9]+[smhd]|infinite)$ ]] \
  || die "invalid DHCP_LEASE '${DHCP_LEASE}' (expected <N>[smhd] or infinite)"

DHCP_DNS_ITEMS=()
IFS=, read -ra raw_dns <<<"$DHCP_DNS"
for entry in "${raw_dns[@]}"; do
  entry="$(trim_spaces "$entry")"
  [[ -n "$entry" ]] || die "empty entry in DHCP_DNS: ${DHCP_DNS}"
  validate_ipv4 "$entry" || die "invalid IPv4 address in DHCP_DNS: ${entry}"
  DHCP_DNS_ITEMS+=("$entry")
done
[[ "${#DHCP_DNS_ITEMS[@]}" -gt 0 ]] || die "DHCP_DNS must contain at least one IPv4 address"
DHCP_DNS_CLEAN="$(IFS=,; printf '%s' "${DHCP_DNS_ITEMS[*]}")"

# Validate BLOCKED_CIDRS_V4 and BLOCKED_CIDRS_V6 strictly before nftables interpolation.
validate_no_newlines "BLOCKED_CIDRS_V4" "$BLOCKED_CIDRS_V4"
validate_no_newlines "BLOCKED_CIDRS_V6" "$BLOCKED_CIDRS_V6"

BLOCKED_V4_LIST=()
IFS=, read -ra raw_b4 <<<"$BLOCKED_CIDRS_V4"
for entry in "${raw_b4[@]}"; do
  entry="$(trim_spaces "$entry")"
  [[ -n "$entry" ]] || die "empty entry in BLOCKED_CIDRS_V4"
  validate_ipv4_cidr "$entry" || die "invalid IPv4 CIDR in BLOCKED_CIDRS_V4: ${entry}"
  BLOCKED_V4_LIST+=("$entry")
done
[[ "${#BLOCKED_V4_LIST[@]}" -gt 0 ]] || die "BLOCKED_CIDRS_V4 must contain at least one CIDR"
BLOCKED_V4_ELEMS="$(printf '%s, ' "${BLOCKED_V4_LIST[@]}")"
BLOCKED_V4_ELEMS="${BLOCKED_V4_ELEMS%, }"

BLOCKED_V6_LIST=()
IFS=, read -ra raw_b6 <<<"$BLOCKED_CIDRS_V6"
for entry in "${raw_b6[@]}"; do
  entry="$(trim_spaces "$entry")"
  [[ -n "$entry" ]] || die "empty entry in BLOCKED_CIDRS_V6"
  validate_ipv6_cidr "$entry" || die "invalid IPv6 CIDR in BLOCKED_CIDRS_V6: ${entry}"
  BLOCKED_V6_LIST+=("$entry")
done
[[ "${#BLOCKED_V6_LIST[@]}" -gt 0 ]] || die "BLOCKED_CIDRS_V6 must contain at least one CIDR"
BLOCKED_V6_ELEMS="$(printf '%s, ' "${BLOCKED_V6_LIST[@]}")"
BLOCKED_V6_ELEMS="${BLOCKED_V6_ELEMS%, }"

# Validate PVE_MGMT_IP + PVE_MGMT_IPS (comma-separated IPv4 and/or IPv6 addresses).
validate_no_newlines "PVE_MGMT_IP" "$PVE_MGMT_IP"
validate_no_newlines "PVE_MGMT_IPS" "$PVE_MGMT_IPS"
combined_pve_ips=""
if [[ -n "$PVE_MGMT_IP" && -n "$PVE_MGMT_IPS" ]]; then
  combined_pve_ips="${PVE_MGMT_IP},${PVE_MGMT_IPS}"
else
  combined_pve_ips="${PVE_MGMT_IP}${PVE_MGMT_IPS}"
fi

PVE_BLOCK_V4=()
PVE_BLOCK_V6=()
if [[ -n "$combined_pve_ips" ]]; then
  IFS=, read -ra raw_pve <<<"$combined_pve_ips"
  for entry in "${raw_pve[@]}"; do
    entry="$(trim_spaces "$entry")"
    [[ -n "$entry" ]] || continue
    if validate_ipv4 "$entry"; then
      PVE_BLOCK_V4+=("$entry")
    elif validate_ipv6 "$entry"; then
      PVE_BLOCK_V6+=("$entry")
    else
      die "invalid IP address in PVE_MGMT_IP/PVE_MGMT_IPS: ${entry}"
    fi
  done
fi

# Read IPV6_PREFIX from ENV_FILE if not set in environment; strip both ' and " quotes.
if [[ -z "$IPV6_PREFIX" && -n "$ENV_FILE" && -r "$ENV_FILE" ]]; then
  IPV6_PREFIX="$(sed -n 's/^[[:space:]]*\(export[[:space:]]\+\)\{0,1\}IPV6_PREFIX=//p' "$ENV_FILE" | tail -n 1)"
fi
validate_no_newlines "IPV6_PREFIX" "$IPV6_PREFIX"
IPV6_PREFIX="$(trim_spaces "$IPV6_PREFIX")"
if (( ${#IPV6_PREFIX} >= 2 )) && [[ ( "$IPV6_PREFIX" == \"*\" ) || ( "$IPV6_PREFIX" == \'*\' ) ]]; then
  IPV6_PREFIX="${IPV6_PREFIX:1:${#IPV6_PREFIX}-2}"
fi
IPV6_PREFIX="${IPV6_PREFIX%%/*}"
while [[ "$IPV6_PREFIX" == *: ]]; do IPV6_PREFIX="${IPV6_PREFIX%:}"; done

IPV6_GW=""
IPV6_SSHGW=""
if [[ -n "$IPV6_PREFIX" ]]; then
  # Same derivation as apps/worker/internal/worker/access.go & infra/host/homehost-brnet.sh.
  IPV6_GW="${IPV6_PREFIX}::ffff"
  IPV6_SSHGW="${IPV6_PREFIX}::22"
  validate_ipv6 "$IPV6_GW" && validate_ipv6 "$IPV6_SSHGW" \
    || die "invalid IPV6_PREFIX: ${IPV6_PREFIX}"
fi

log "WAN_IF=${WAN_IF} TENANT_IF=${TENANT_IF} TENANT_IPV4=${TENANT_IPV4_CIDR} WG_IF=${WG_IF}"
if [[ -n "$IPV6_PREFIX" ]]; then
  log "IPv6 gateway=${IPV6_GW}/64 sshgw=${IPV6_SSHGW}/128 (DNAT :22 -> :${SSHGW_PORT})"
else
  warn "IPV6_PREFIX not set: skipping tenant IPv6 gateway and SSHGW IPv6 DNAT"
fi

# --- 1. Kernel forwarding sysctls ---

sysctl_content="# Managed by Homehost (infra/proxmox/control-plane-net.sh)
net.ipv4.ip_forward = 1
net.ipv6.conf.all.forwarding = 1
net.ipv6.conf.${TENANT_IF_SYSCTL}.disable_ipv6 = 0
net.ipv6.conf.${TENANT_IF_SYSCTL}.accept_ra = 0
"
write_atomic /etc/sysctl.d/99-homehost-router.conf 0644 "$sysctl_content"
run sysctl -qw net.ipv4.ip_forward=1
run sysctl -qw net.ipv6.conf.all.forwarding=1
run sysctl -qw "net.ipv6.conf.${TENANT_IF_SYSCTL}.disable_ipv6=0"
run sysctl -qw "net.ipv6.conf.${TENANT_IF_SYSCTL}.accept_ra=0"
log "enabled IPv4/IPv6 forwarding"

# --- 2. Tenant NIC static addressing (live + persistent netplan) ---

run ip link set dev "$TENANT_IF" up
run ip -4 addr replace "$TENANT_IPV4_CIDR" dev "$TENANT_IF"
if [[ -n "$IPV6_PREFIX" ]]; then
  run ip -6 addr replace "${IPV6_GW}/64" dev "$TENANT_IF"
  run ip -6 addr replace "${IPV6_SSHGW}/128" dev "$TENANT_IF"
fi

if [[ -d /etc/netplan ]]; then
  netplan_addrs="        - ${TENANT_IPV4_CIDR}"
  if [[ -n "$IPV6_PREFIX" ]]; then
    netplan_addrs="${netplan_addrs}
        - ${IPV6_GW}/64
        - ${IPV6_SSHGW}/128"
  fi
  netplan_content="# Managed by Homehost (infra/proxmox/control-plane-net.sh)
network:
  version: 2
  ethernets:
    ${TENANT_IF}:
      dhcp4: false
      dhcp6: false
      accept-ra: false
      addresses:
${netplan_addrs}
"
  write_atomic /etc/netplan/60-homehost-tenant.yaml 0600 "$netplan_content"
  log "wrote persistent /etc/netplan/60-homehost-tenant.yaml"
else
  warn "/etc/netplan not found; persist ${TENANT_IF} addresses in your distro network config"
fi

# --- 3. dnsmasq DHCPv4 server (bound strictly to TENANT_IF, DNS disabled) ---

if command -v dnsmasq >/dev/null 2>&1; then
  dnsmasq_content="# Managed by Homehost (infra/proxmox/control-plane-net.sh)
# DHCPv4 only on the isolated tenant interface (port=0 avoids colliding with
# systemd-resolved on 127.0.0.53:53).
interface=${TENANT_IF}
bind-interfaces
except-interface=lo
port=0
dhcp-authoritative
dhcp-range=${DHCP_RANGE_START},${DHCP_RANGE_END},${TENANT_NETMASK},${DHCP_LEASE}
dhcp-option=option:router,${TENANT_IPV4}
dhcp-option=option:dns-server,${DHCP_DNS_CLEAN}
"
  write_atomic /etc/dnsmasq.d/homehost-tenant.conf 0644 "$dnsmasq_content"
  if [[ "$DRY_RUN" -eq 0 ]]; then
    dnsmasq --test >/dev/null 2>&1 || die "dnsmasq configuration test failed"
    systemctl enable dnsmasq >/dev/null 2>&1 || true
    systemctl restart dnsmasq
  else
    log "[dry-run] would validate and restart dnsmasq"
  fi
  log "configured dnsmasq DHCPv4 on ${TENANT_IF} (${DHCP_RANGE_START}..${DHCP_RANGE_END})"
else
  warn "dnsmasq not installed: install it with 'apt-get install -y dnsmasq' and re-run this script"
fi

# --- 4. nftables: tenant NAT + RFC1918/PVE isolation + SSHGW IPv6 DNAT ---

pve_block_rules=""
if (( ${#PVE_BLOCK_V4[@]} > 0 )); then
  for pve_ip in "${PVE_BLOCK_V4[@]}"; do
    pve_block_rules+=$'\n'"    iifname \"${TENANT_IF}\" ip daddr ${pve_ip} drop"
  done
fi
if (( ${#PVE_BLOCK_V6[@]} > 0 )); then
  for pve_ip in "${PVE_BLOCK_V6[@]}"; do
    pve_block_rules+=$'\n'"    iifname \"${TENANT_IF}\" ip6 daddr ${pve_ip} drop"
  done
fi

v6_input_rules=""
v6_forward_rules=""
if [[ -n "$IPV6_PREFIX" ]]; then
  v6_input_rules=$'\n'"    iifname \"${TENANT_IF}\" ip6 daddr ${IPV6_GW} tcp dport { 80, 443 } accept"
  v6_input_rules+=$'\n'"    iifname \"${TENANT_IF}\" ip6 daddr ${IPV6_SSHGW} tcp dport ${SSHGW_PORT} accept"
  v6_forward_rules=$'\n'"    # Allow routed /64 IPv6 traffic between tenants and WireGuard tunnel (${WG_IF})."
  v6_forward_rules+=$'\n'"    iifname \"${TENANT_IF}\" oifname \"${WG_IF}\" ip6 saddr ${IPV6_PREFIX}::/64 accept"
  v6_forward_rules+=$'\n'"    iifname \"${WG_IF}\" oifname \"${TENANT_IF}\" ip6 daddr ${IPV6_PREFIX}::/64 accept"
fi

# Priority filter - 10 runs BEFORE Docker's iptables-nft `ip filter` (priority 0),
# so tenant -> LAN/RFC1918/Proxmox drops apply regardless of Docker FORWARD rules.
tenant_nft="# Managed by Homehost (infra/proxmox/control-plane-net.sh)
table inet homehost_tenant
delete table inet homehost_tenant
table inet homehost_tenant {
  set blocked_v4 {
    type ipv4_addr
    flags interval; auto-merge;
    elements = { ${BLOCKED_V4_ELEMS} }
  }

  set blocked_v6 {
    type ipv6_addr
    flags interval; auto-merge;
    elements = { ${BLOCKED_V6_ELEMS} }
  }

  chain input {
    type filter hook input priority filter - 10; policy accept;
    # Restrict what tenant boxes on ${TENANT_IF} can reach on homehost-cp itself.
    # HTTP/HTTPS is scoped strictly to the tenant gateway IP, never homehost-cp's WAN IP.
    iifname \"${TENANT_IF}\" ct state established,related accept
    iifname \"${TENANT_IF}\" ip protocol icmp accept
    iifname \"${TENANT_IF}\" ip6 nexthdr icmpv6 accept
    iifname \"${TENANT_IF}\" udp dport 67 accept
    iifname \"${TENANT_IF}\" ip daddr ${TENANT_IPV4} tcp dport { 80, 443 } accept${v6_input_rules}
    iifname \"${TENANT_IF}\" drop
  }

  chain forward {
    type filter hook forward priority filter - 10; policy accept;
    ct state established,related accept

    # Hard isolation: tenants on ${TENANT_IF} must NEVER reach home LAN, RFC1918,
    # link-local, CGNAT, ULA, configured LAN GUA IPv6, or Proxmox VE (:8006).${pve_block_rules}
    iifname \"${TENANT_IF}\" ip daddr @blocked_v4 drop
    iifname \"${TENANT_IF}\" ip6 daddr @blocked_v6 drop

    # Permit tenant IPv4 internet egress (masqueraded out ${WAN_IF} below).
    iifname \"${TENANT_IF}\" oifname \"${WAN_IF}\" ip saddr ${TENANT_SUBNET} accept${v6_forward_rules}
    # Default-deny any other forwarding from tenant bridge.
    iifname \"${TENANT_IF}\" drop
  }

  chain postrouting {
    type nat hook postrouting priority srcnat - 10; policy accept;
    oifname \"${WAN_IF}\" ip saddr ${TENANT_SUBNET} masquerade
  }
}
"

write_atomic /etc/nftables.d/homehost-tenant.nft 0644 "$tenant_nft"
if [[ "$DRY_RUN" -eq 0 ]]; then
  nft -f /etc/nftables.d/homehost-tenant.nft
else
  log "[dry-run] would load /etc/nftables.d/homehost-tenant.nft"
fi
log "loaded nftables table inet homehost_tenant (NAT + RFC1918/PVE isolation)"

if [[ -n "$IPV6_PREFIX" ]]; then
  # Matches infra/host/homehost-brnet.sh: routes [<IPV6_PREFIX>::22]:22 to :2222
  # while keeping the control plane's own sshd on :22 separate.
  sshgw_nft="# Managed by Homehost (infra/proxmox/control-plane-net.sh)
table inet homehost_sshgw
delete table inet homehost_sshgw
table inet homehost_sshgw {
  chain prerouting {
    type nat hook prerouting priority dstnat; policy accept;
    ip6 daddr ${IPV6_SSHGW} tcp dport 22 dnat ip6 to [${IPV6_SSHGW}]:${SSHGW_PORT}
  }
  chain output {
    type nat hook output priority dstnat; policy accept;
    ip6 daddr ${IPV6_SSHGW} tcp dport 22 dnat ip6 to [${IPV6_SSHGW}]:${SSHGW_PORT}
  }
}
"
  write_atomic /etc/nftables.d/homehost-sshgw.nft 0644 "$sshgw_nft"
  if [[ "$DRY_RUN" -eq 0 ]]; then
    nft -f /etc/nftables.d/homehost-sshgw.nft
  else
    log "[dry-run] would load /etc/nftables.d/homehost-sshgw.nft"
  fi
  log "loaded nftables table inet homehost_sshgw ([${IPV6_SSHGW}]:22 -> :${SSHGW_PORT})"
fi

# Persist across reboots via /etc/nftables.conf include (without overwriting existing rules).
if [[ -f /etc/nftables.conf ]]; then
  if ! grep -Fq 'include "/etc/nftables.d/*.nft"' /etc/nftables.conf; then
    if [[ "$DRY_RUN" -eq 1 ]]; then
      log "[dry-run] would append 'include \"/etc/nftables.d/*.nft\"' to /etc/nftables.conf"
    else
      printf '\n# Homehost tenant isolation and SSH gateway rules\ninclude "/etc/nftables.d/*.nft"\n' >>/etc/nftables.conf
      log "appended /etc/nftables.d/*.nft include to /etc/nftables.conf"
    fi
  fi
  if [[ "$DRY_RUN" -eq 0 ]]; then
    systemctl enable nftables >/dev/null 2>&1 || true
  fi
else
  warn "/etc/nftables.conf not found; ensure /etc/nftables.d/*.nft is loaded on boot"
fi

# --- 5. Persistent Docker FORWARD compatibility (non-destructive) ---
# Docker sets the ip filter FORWARD policy to DROP and recreates DOCKER-USER on
# boot / daemon restart. Installing a dedicated oneshot unit triggered after
# docker.service keeps tenant forwarding working across reboots and Docker
# restarts; tenant RFC1918/LAN/PVE drops already ran in homehost_tenant at
# priority filter - 10 above.

ipv6_enabled=0
[[ -n "$IPV6_PREFIX" ]] && ipv6_enabled=1

docker_user_helper="#!/usr/bin/env bash
# Managed by Homehost (infra/proxmox/control-plane-net.sh)
# Ensures Docker's DOCKER-USER chain permits tenant traffic on ${TENANT_IF}.
# Tenant RFC1918/LAN/Proxmox isolation is enforced earlier in nftables
# table inet homehost_tenant (priority filter - 10).
set -euo pipefail

TENANT_IF=${TENANT_IF}
IPV6_ENABLED=${ipv6_enabled}

ensure_rule() {
  local ipt=\$1 chain=\$2
  shift 2
  if ! \"\$ipt\" -C \"\$chain\" \"\$@\" >/dev/null 2>&1; then
    \"\$ipt\" -I \"\$chain\" 1 \"\$@\"
  fi
}

if command -v iptables >/dev/null 2>&1 && iptables -nL DOCKER-USER >/dev/null 2>&1; then
  ensure_rule iptables DOCKER-USER -i \"\$TENANT_IF\" -j ACCEPT
  ensure_rule iptables DOCKER-USER -o \"\$TENANT_IF\" -j ACCEPT
fi

if [[ \"\$IPV6_ENABLED\" -eq 1 ]] && command -v ip6tables >/dev/null 2>&1 && ip6tables -nL DOCKER-USER >/dev/null 2>&1; then
  ensure_rule ip6tables DOCKER-USER -i \"\$TENANT_IF\" -j ACCEPT
  ensure_rule ip6tables DOCKER-USER -o \"\$TENANT_IF\" -j ACCEPT
fi
"

docker_user_unit="# Managed by Homehost (infra/proxmox/control-plane-net.sh)
# Re-applies DOCKER-USER rules for ${TENANT_IF} on boot and after every Docker restart.
[Unit]
Description=Homehost tenant forwarding rules in Docker DOCKER-USER
After=docker.service network-online.target
Wants=docker.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/homehost-docker-user

[Install]
WantedBy=multi-user.target docker.service
"

write_atomic /usr/local/sbin/homehost-docker-user 0755 "$docker_user_helper"
write_atomic /etc/systemd/system/homehost-docker-user.service 0644 "$docker_user_unit"

if [[ "$DRY_RUN" -eq 0 ]]; then
  if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload
    systemctl enable homehost-docker-user.service >/dev/null 2>&1 || true
  fi
  /usr/local/sbin/homehost-docker-user
  log "installed and ran persistent /usr/local/sbin/homehost-docker-user (homehost-docker-user.service)"
else
  log "[dry-run] would enable and run homehost-docker-user.service"
fi

log "done"
