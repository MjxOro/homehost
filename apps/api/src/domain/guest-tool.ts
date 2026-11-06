// Guest tool the API writes to a box before every managed operation
// (docs/services.md). The script is plain bash kept in this template literal:
// escape backslashes, backticks and `${`. Bump VERSION when behaviour changes.
// Values never travel as arguments to this tool; they arrive as files.
export const GUEST_TOOL_DIR = "/usr/local/lib/homehost";
export const GUEST_TOOL_PATH = `${GUEST_TOOL_DIR}/hh`;

export const GUEST_TOOL = `#!/bin/bash
# Homehost guest tool. Written by the control plane before every managed
# operation (docs/services.md); never edit by hand, it is overwritten.
# Secrets are never arguments: values arrive as files the API wrote with
# write_file (env.incoming, <config>.homehost-incoming) and are merged here.
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
set -u
VERSION=2
SVC_ROOT=/opt/homehost/services
ETC_ROOT=/etc/homehost/services
NAME_RE='^[a-z][a-z0-9-]{0,30}[a-z0-9]$'

usage() { echo "usage: hh <subcommand> ..." >&2; exit 2; }

check_name() {
  [[ "\${1:-}" =~ $NAME_RE ]] || { echo "hh: invalid service name" >&2; exit 2; }
}

# useradd refuses names over 32 characters; longer unit names get a stable
# shortened account.
user_for() {
  local u="hh-$1"
  if [ "\${#u}" -le 32 ]; then echo "$u"; return; fi
  echo "hh-\${1:0:19}-$(printf '%s' "$1" | md5sum | cut -c1-8)"
}

load_service() {
  check_name "\${1:-}"
  NAME=$1
  UNIT=hh-$NAME
  SVC_USER=$(user_for "$NAME")
  ETC=$ETC_ROOT/$NAME
  DIR=$SVC_ROOT/$NAME
  APP=$DIR/app
}

# Bundle lines: "S <key> <base64>" for spec fields, "F <path> <base64>" for
# files that land in the app directory. An empty S value removes the field.
apply_bundle() {
  local f=$ETC/bundle.incoming kind key b64 target
  [ -f "$f" ] || return 0
  while IFS=' ' read -r kind key b64 || [ -n "\${kind:-}" ]; do
    case "$kind" in
      S)
        case "$key" in
          runtime|repo_url|repo_ref|install|start|port) ;;
          *) echo "hh: bad spec key" >&2; exit 2 ;;
        esac
        if [ -z "\${b64:-}" ]; then rm -f "$ETC/$key"
        else printf '%s' "$b64" | base64 -d > "$ETC/$key" || exit 2; fi
        ;;
      F)
        if [[ ! "$key" =~ ^[A-Za-z0-9._/-]+$ ]] || [[ "$key" == /* ]] ||
          [[ "$key" == *..* ]] || [[ "$key" == */ ]]; then
          echo "hh: bad file path" >&2; exit 2
        fi
        target=$APP/$key
        mkdir -p "$(dirname "$target")"
        printf '%s' "\${b64:-}" | base64 -d > "$target" || exit 2
        ;;
    esac
  done < "$f"
  rm -f "$f"
}

runtime_ok() {
  case "$1" in
    node) command -v node >/dev/null && command -v npm >/dev/null ;;
    python) command -v python3 >/dev/null && python3 -c 'import venv, ensurepip' >/dev/null 2>&1 ;;
    docker) command -v docker >/dev/null && docker compose version >/dev/null 2>&1 ;;
    *) return 1 ;;
  esac
}

as_user() {
  runuser -u "$SVC_USER" -- env HOME="$DIR/home" \\
    PATH="$APP/.venv/bin:$APP/node_modules/.bin:$PATH" \\
    GIT_TERMINAL_PROMPT=0 "$@"
}

# Waits while the unit must stay active; a crash-looping unit reads
# "activating" between restarts, so anything but "active" counts as failed.
wait_stable() {
  local seconds=$1 i state
  for ((i = 0; i < seconds; i++)); do
    sleep 1
    state=$(systemctl show -p ActiveState --value "$UNIT")
    if [ "$state" != active ]; then
      journalctl -u "$UNIT" -n 30 --no-pager -o cat >&2
      systemctl stop "$UNIT" >/dev/null 2>&1
      systemctl reset-failed "$UNIT" >/dev/null 2>&1
      return 1
    fi
  done
  return 0
}

# The panel's PORT, set after the user's env file so it wins. $ETC/port holds
# the number (written by apply_bundle); no valid port means no port.env.
write_port_env() {
  local p
  p=$(cat "$ETC/port" 2>/dev/null)
  if [[ "$p" =~ ^[0-9]{1,5}$ ]]; then
    printf 'PORT=%s\\n' "$p" > "$ETC/port.env"
    chmod 600 "$ETC/port.env"
  else
    rm -f "$ETC/port.env"
  fi
}

write_unit() {
  cat > "/etc/systemd/system/$UNIT.service" <<UNIT_EOF
[Unit]
Description=Homehost service $NAME
After=network-online.target
Wants=network-online.target

[Service]
User=$SVC_USER
WorkingDirectory=$APP
EnvironmentFile=-$ETC/env
EnvironmentFile=-$ETC/port.env
Environment=HOME=$DIR/home
ExecStart=/usr/local/lib/homehost/hh service-exec $NAME
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
UNIT_EOF
}

default_install() {
  case "$1" in
    node)
      if [ -f "$APP/package-lock.json" ]; then echo 'npm ci --omit=dev'
      elif [ -f "$APP/package.json" ]; then echo 'npm install --omit=dev'
      fi ;;
    python)
      if [ -f "$APP/requirements.txt" ]; then echo 'pip install -r requirements.txt'; fi ;;
    docker)
      local f
      for f in compose.yaml compose.yml docker-compose.yml docker-compose.yaml; do
        if [ -f "$APP/$f" ]; then echo 'docker compose build'; return; fi
      done ;;
  esac
}

cmd_service_deploy() {
  load_service "\${1:-}"
  local runtime repo_url repo_ref install
  mkdir -p "$ETC" "$DIR" "$APP"
  chmod 700 "$ETC"
  apply_bundle
  runtime=$(cat "$ETC/runtime" 2>/dev/null)
  repo_url=$(cat "$ETC/repo_url" 2>/dev/null)
  repo_ref=$(cat "$ETC/repo_ref" 2>/dev/null)
  runtime_ok "$runtime" || { echo "hh: runtime $runtime is not installed" >&2; exit 20; }

  if ! id "$SVC_USER" >/dev/null 2>&1; then
    useradd --system --home-dir "$DIR/home" --no-create-home \\
      --shell /usr/sbin/nologin "$SVC_USER" || exit 1
  fi
  if [ "$runtime" = docker ]; then usermod -aG docker "$SVC_USER" || exit 1; fi
  mkdir -p "$DIR/home"
  chown "$SVC_USER": "$DIR/home" "$APP"
  chown -R "$SVC_USER": "$APP"

  if [ -n "$repo_url" ]; then
    if ! command -v git >/dev/null; then
      { DEBIAN_FRONTEND=noninteractive apt-get update -qq &&
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq git; } >&2 || exit 21
    fi
    local ref=\${repo_ref:-HEAD}
    if [ ! -d "$APP/.git" ]; then
      as_user git -C "$APP" init -q || exit 21
      as_user git -C "$APP" remote add origin "$repo_url" || exit 21
    fi
    timeout 300 runuser -u "$SVC_USER" -- env HOME="$DIR/home" GIT_TERMINAL_PROMPT=0 \\
      git -C "$APP" fetch -q --depth 1 origin "$ref" >&2 || exit 21
    as_user git -C "$APP" checkout -q -f FETCH_HEAD >&2 || exit 21
  fi

  if [ "$runtime" = python ] && [ ! -x "$APP/.venv/bin/python" ]; then
    (cd "$APP" && as_user python3 -m venv "$APP/.venv") >&2 || exit 22
  fi
  install=$(cat "$ETC/install" 2>/dev/null)
  [ -n "$install" ] || install=$(default_install "$runtime")
  if [ -n "$install" ]; then
    (cd "$APP" && as_user bash -c "$install") >&2 || exit 22
  fi

  # The service user cannot read /etc/homehost; the start command is not secret.
  cp "$ETC/start" "$DIR/start" || exit 1
  chmod 644 "$DIR/start"

  write_port_env
  write_unit
  systemctl daemon-reload || exit 23
  systemctl enable "$UNIT" >/dev/null 2>&1
  systemctl restart "$UNIT" || exit 23
  wait_stable 15 || exit 23
}

# Applies a new port to a deployed service: bundle.incoming carries only the
# "S port" line. The unit is rewritten so it lists port.env, then restarted if
# it was running.
cmd_service_port() {
  load_service "\${1:-}"
  mkdir -p "$ETC"
  chmod 700 "$ETC"
  apply_bundle
  write_port_env
  if [ -f "/etc/systemd/system/$UNIT.service" ]; then
    write_unit
    systemctl daemon-reload || exit 1
    case "$(systemctl show -p ActiveState --value "$UNIT" 2>/dev/null)" in
      active|activating) systemctl restart "$UNIT" || exit 1 ;;
    esac
  fi
}

cmd_service_exec() {
  load_service "\${1:-}"
  local start
  start=$(cat "$DIR/start") || exit 1
  cd "$APP" || exit 1
  export PATH="$APP/.venv/bin:$APP/node_modules/.bin:$PATH"
  if [ -d "$APP/.venv" ]; then export VIRTUAL_ENV=$APP/.venv; fi
  exec /bin/bash -c "$start"
}

cmd_service_env() {
  load_service "\${1:-}"
  local incoming=$ETC/env.incoming tmp line key existing k skip
  [ -f "$incoming" ] || { echo "hh: nothing to apply" >&2; exit 1; }
  touch "$ETC/env"
  chmod 600 "$ETC/env"
  tmp=$(mktemp "$ETC/env.XXXXXX")
  local -a keys=()
  while IFS= read -r line || [ -n "$line" ]; do
    key=\${line%%=*}
    [[ "$key" =~ ^[A-Z][A-Z0-9_]*$ ]] || { rm -f "$tmp" "$incoming"; echo "hh: bad env key" >&2; exit 2; }
    keys+=("$key")
  done < "$incoming"
  while IFS= read -r existing || [ -n "$existing" ]; do
    k=\${existing%%=*}
    skip=0
    for key in "\${keys[@]}"; do [ "$key" = "$k" ] && skip=1; done
    [ "$skip" = 1 ] || printf '%s\\n' "$existing"
  done < "$ETC/env" > "$tmp"
  while IFS= read -r line || [ -n "$line" ]; do
    [ "\${line#*=}" = '""' ] || printf '%s\\n' "$line"
  done < "$incoming" >> "$tmp"
  chmod 600 "$tmp"
  mv -f "$tmp" "$ETC/env"
  rm -f "$incoming"
  case "$(systemctl show -p ActiveState --value "$UNIT" 2>/dev/null)" in
    active|activating) systemctl restart "$UNIT" || exit 1 ;;
  esac
}

cmd_service_ctl() {
  load_service "\${1:-}"
  case "\${2:-}" in
    start|restart)
      systemctl "$2" "$UNIT" || exit 23
      wait_stable 5 || exit 23 ;;
    stop) systemctl stop "$UNIT" || exit 1 ;;
    *) usage ;;
  esac
}

cmd_service_state() {
  load_service "\${1:-}"
  systemctl show -p ActiveState --value "$UNIT" 2>/dev/null || echo inactive
}

cmd_service_logs() {
  load_service "\${1:-}"
  local n=\${2:-200}
  [[ "$n" =~ ^[0-9]{1,4}$ ]] || usage
  journalctl -u "$UNIT" -n "$n" --no-pager -o cat
}

cmd_service_remove() {
  load_service "\${1:-}"
  if [ -f "$APP/compose.yaml" ] || [ -f "$APP/compose.yml" ] ||
    [ -f "$APP/docker-compose.yml" ] || [ -f "$APP/docker-compose.yaml" ]; then
    (cd "$APP" && docker compose down -v >/dev/null 2>&1)
  fi
  systemctl disable --now "$UNIT" >/dev/null 2>&1
  rm -f "/etc/systemd/system/$UNIT.service"
  systemctl daemon-reload
  systemctl reset-failed "$UNIT" >/dev/null 2>&1
  if id "$SVC_USER" >/dev/null 2>&1; then userdel "$SVC_USER" >/dev/null 2>&1; fi
  rm -rf "$DIR" "$ETC"
}

# Only the files the API manages, never a caller-chosen path.
check_config_path() {
  case "$1" in
    /opt/minecraft/server.properties|/opt/valheim/server.env) ;;
    *) echo "hh: path not allowed" >&2; exit 2 ;;
  esac
  case "$2" in properties|env) ;; *) usage ;; esac
}

cmd_config_get() {
  local format=\${1:-} path=\${2:-}
  check_config_path "$path" "$format"
  shift 2
  [ -r "$path" ] || exit 0
  local line k want
  while IFS= read -r line || [ -n "$line" ]; do
    k=\${line%%=*}
    for want in "$@"; do
      if [ "$k" = "$want" ]; then printf '%s\\n' "$line"; fi
    done
  done < "$path"
}

cmd_config_set() {
  local format=\${1:-} path=\${2:-} owner=\${3:-} unit=\${4:-}
  check_config_path "$path" "$format"
  [[ "$owner" =~ ^[a-z_][a-z0-9_-]*$ ]] || usage
  [[ "$unit" =~ ^[a-z][a-z0-9_-]*$ ]] || usage
  local incoming=$path.homehost-incoming tmp line key
  [ -f "$incoming" ] || { echo "hh: nothing to apply" >&2; exit 1; }
  declare -A want=()
  declare -A done_keys=()
  while IFS= read -r line || [ -n "$line" ]; do
    key=\${line%%=*}
    [[ "$key" =~ ^[A-Za-z][A-Za-z0-9._-]*$ ]] || { rm -f "$incoming"; echo "hh: bad key" >&2; exit 2; }
    want[$key]=$line
  done < "$incoming"
  touch "$path"
  tmp=$(mktemp "$path.XXXXXX")
  while IFS= read -r line || [ -n "$line" ]; do
    key=\${line%%=*}
    if [ -n "\${want[$key]+x}" ]; then
      printf '%s\\n' "\${want[$key]}"
      done_keys[$key]=1
    else
      printf '%s\\n' "$line"
    fi
  done < "$path" > "$tmp"
  for key in "\${!want[@]}"; do
    [ -n "\${done_keys[$key]+x}" ] || printf '%s\\n' "\${want[$key]}" >> "$tmp"
  done
  chmod --reference="$path" "$tmp"
  chown "$owner": "$tmp" 2>/dev/null || chown "$owner" "$tmp"
  mv -f "$tmp" "$path"
  rm -f "$incoming"
  systemctl restart "$unit" || exit 1
}

cmd_join_code() {
  local since out
  since=$(systemctl show -p ActiveEnterTimestamp --value valheim 2>/dev/null)
  if [ -n "$since" ]; then
    out=$(journalctl -u valheim --since "$since" --no-pager -o cat 2>/dev/null)
  else
    out=$(journalctl -u valheim --no-pager -o cat -n 2000 2>/dev/null)
  fi
  printf '%s\\n' "$out" | grep -oE 'join code [0-9]{6}' | tail -n 1 | grep -oE '[0-9]{6}'
  return 0
}

sub=\${1:-}
[ $# -gt 0 ] && shift
case "$sub" in
  version) echo "$VERSION" ;;
  service-deploy) cmd_service_deploy "$@" ;;
  service-exec) cmd_service_exec "$@" ;;
  service-env) cmd_service_env "$@" ;;
  service-port) cmd_service_port "$@" ;;
  service-ctl) cmd_service_ctl "$@" ;;
  service-state) cmd_service_state "$@" ;;
  service-logs) cmd_service_logs "$@" ;;
  service-remove) cmd_service_remove "$@" ;;
  config-get) cmd_config_get "$@" ;;
  config-set) cmd_config_set "$@" ;;
  join-code) cmd_join_code ;;
  *) usage ;;
esac
`;
