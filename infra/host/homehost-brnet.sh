#!/usr/bin/env bash
# Keeps the tenant /64 gateway (<IPV6_PREFIX>::ffff/64) on incusbr0, and the
# SSH gateway's public IPv6 (<IPV6_PREFIX>::22) with its :22 -> :2222
# DNAT (docs/ssh-gateway.md): kitchen's own sshd holds [::]:22, so the
# gateway listens on :2222 and nftables sends [::22]:22 to [::22]:2222.
#
# incusbr0 runs with ipv6.address=none, so whenever the Incus daemon
# (re)starts (package upgrades restart it too) it brings the bridge back with
# IPv6 disabled. That drops this address and the on-link /64 route: Route64
# still delivers box traffic to the host over WireGuard, but the host has
# nowhere to send it, so every box loses IPv6 at once.
#
# Idempotent, run at boot, after every Incus start and every 30s by
# homehost-brnet.timer. Silent unless it had to repair something.
set -euo pipefail

env_file="${1:?usage: homehost-brnet <worker.env>}"
dev=incusbr0

# Same derivation as the worker (gatewayOf in apps/worker/internal/worker/access.go): strip trailing
# colons from IPV6_PREFIX, then append ::ffff.
prefix="$(sed -n 's/^IPV6_PREFIX=//p' "$env_file" | tail -n 1)"
prefix="${prefix%\"}"
prefix="${prefix#\"}"
prefix="${prefix%%/*}"
while [[ "$prefix" == *: ]]; do prefix="${prefix%:}"; done
if [[ -z "$prefix" ]]; then
  echo "<3>IPV6_PREFIX missing in ${env_file}" >&2
  exit 1
fi
gateway="${prefix}::ffff"
# ::22 never collides with a box: box interface IDs come from a v4 UUID
# tail whose first group has the variant bit set (8xxx-bxxx), never 0000.
sshgw="${prefix}::22"
sshgw_port=2222

# Bridge not created yet (Incus still starting): the next run catches it.
[[ -e "/sys/class/net/${dev}" ]] || exit 0

repaired=()
if [[ "$(sysctl -n "net.ipv6.conf.${dev}.disable_ipv6")" != 0 ]]; then
  sysctl -qw "net.ipv6.conf.${dev}.disable_ipv6=0"
  repaired+=("re-enabled IPv6")
fi
if ! ip -6 -o addr show dev "$dev" scope global | grep -qF " ${gateway}/64 "; then
  ip -6 addr replace "${gateway}/64" dev "$dev"
  repaired+=("restored ${gateway}/64")
fi
if ! ip -6 -o addr show dev "$dev" scope global | grep -qF " ${sshgw}/128 "; then
  ip -6 addr replace "${sshgw}/128" dev "$dev"
  repaired+=("restored ${sshgw}/128")
fi
# prerouting: clients from outside; output: connections from this host.
# dnat keeps the destination on ::22 (redirect would rewrite it to the
# incoming interface's address).
nft_rule="ip6 daddr ${sshgw} tcp dport 22 dnat ip6 to [${sshgw}]:${sshgw_port}"
nft_rules="table inet homehost_sshgw {
  chain prerouting {
    type nat hook prerouting priority dstnat; policy accept;
    ${nft_rule}
  }
  chain output {
    type nat hook output priority dstnat; policy accept;
    ${nft_rule}
  }
}"
if [[ "$(nft list table inet homehost_sshgw 2>/dev/null | grep -cF "$nft_rule")" != 2 ]]; then
  # Declare, delete, re-add in one transaction: no window without the rule.
  nft -f - <<EOF
table inet homehost_sshgw
delete table inet homehost_sshgw
${nft_rules}
EOF
  repaired+=("restored ssh gateway dnat")
fi
if ((${#repaired[@]})); then
  echo "<5>${dev}: ${repaired[*]}"
fi
