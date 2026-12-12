#!/usr/bin/env bash
# One-time host setup for the SSH gateway (docs/ssh-gateway.md, "Setup").
# Idempotent: existing keys and env files are never overwritten, so the
# gateway's host key (what clients pin) and its box key stay stable.
#   infra/private/sshgw/host_ed25519      gateway host key (clients see this)
#   infra/private/sshgw/upstream_ed25519  key the gateway logs in to boxes with
#   infra/private/sshgw.env               gateway unit environment
# It also points the worker at the box key so new and existing boxes trust it.
set -euo pipefail

repo=$(git rev-parse --show-toplevel)
dir="$repo/infra/private/sshgw"
env_file="$repo/infra/private/sshgw.env"
worker_env="$repo/infra/private/worker.env"

umask 077
mkdir -p "$dir"
for key in host_ed25519 upstream_ed25519; do
  if [[ ! -f "$dir/$key" ]]; then
    ssh-keygen -q -t ed25519 -N '' -C "homehost-gateway-${key%_ed25519}" -f "$dir/$key"
    echo "created $dir/$key"
  fi
done

if [[ ! -f "$env_file" ]]; then
  db=$(sed -n 's/^DATABASE_URL=//p' "$worker_env" | tail -n 1)
  [[ -n "$db" ]] || { echo "DATABASE_URL missing in $worker_env" >&2; exit 1; }
  cat >"$env_file" <<EOF
DATABASE_URL=$db
SSHGW_LISTEN=:2222
SSHGW_BASE_DOMAIN=homehost.risktozero.sh
SSHGW_SOURCE_IP=10.0.0.1
SSHGW_HOST_KEYS=infra/private/sshgw/host_ed25519
SSHGW_CLIENT_KEY=infra/private/sshgw/upstream_ed25519
EOF
  echo "created $env_file"
fi

add_worker_env() {
  grep -q "^$1=" "$worker_env" && return
  # A missing final newline would glue the new line onto the last value.
  [[ -s "$worker_env" && -n "$(tail -c 1 "$worker_env")" ]] && echo >>"$worker_env"
  echo "$1=$2" >>"$worker_env"
  echo "worker.env: added $1"
}
add_worker_env SSH_GATEWAY_PUBKEY_FILE "$dir/upstream_ed25519.pub"
add_worker_env SSH_GATEWAY_SOURCE_IP 10.0.0.1

echo "gateway host key: $(ssh-keygen -lf "$dir/host_ed25519.pub")"
