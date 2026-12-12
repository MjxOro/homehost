#!/usr/bin/env bash
# Build the SSH gateway from this checkout and restart it only when the
# binary or the unit changed: a restart drops every live SSH session, so
# deploys that do not touch the gateway must leave it alone. A host where
# the gateway was never set up (no infra/private/sshgw.env) is skipped.
set -euo pipefail

unit=homehost-sshgw
repo=$(git rev-parse --show-toplevel)
bin="$repo/apps/sshgw/bin/homehost-sshgw"
env_file="$repo/infra/private/sshgw.env"

if [[ ! -f "$env_file" ]]; then
  echo "$unit: $env_file missing, gateway not set up on this host (docs/ssh-gateway.md); skipped"
  exit 0
fi

# -trimpath and a fixed toolchain make the build reproducible, so an
# unchanged tree yields identical bytes and no restart.
mkdir -p "$(dirname "$bin")"
go -C "$repo/apps/sshgw" build -trimpath -o "$bin.new" .

changed=0
if ! cmp -s "$bin.new" "$bin"; then
  mv -f "$bin.new" "$bin"
  changed=1
else
  rm -f "$bin.new"
fi

installed=/etc/systemd/system/$unit.service
if ! cmp -s "$repo/infra/sshgw/$unit.service" "$installed"; then
  sudo install -m 644 "$repo/infra/sshgw/$unit.service" "$installed"
  sudo systemctl daemon-reload
  sudo systemctl enable "$unit" >/dev/null
  echo "$unit.service updated"
  changed=1
fi

if [[ $changed == 0 ]] && systemctl is-active --quiet "$unit"; then
  echo "$unit unchanged, still running"
  exit 0
fi

since=$(date '+%Y-%m-%d %H:%M:%S')
sudo systemctl restart "$unit"
for _ in $(seq 1 30); do
  if sudo journalctl -u "$unit" --since "$since" --no-pager -q | grep -q 'sshgw up'; then
    echo "$unit restarted on $(git rev-parse --short HEAD)"
    exit 0
  fi
  sleep 1
done
echo "$unit did not log 'sshgw up' within 30s:" >&2
sudo journalctl -u "$unit" --since "$since" --no-pager -n 30 >&2
exit 1
