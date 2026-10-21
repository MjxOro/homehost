package worker

// Fixed setup step scripts, run inside the box with
// `incus exec <instance> -- bash -euo pipefail -c <script>`. No user text is
// ever interpolated: the only values are contract constants and the JVM
// heap, a number computed from the plan. Every script is idempotent so a
// retry from the dashboard re-runs the whole recipe safely on the same box.

import (
	"fmt"
	"strings"
	"text/template"

	"github.com/MjxOro/homehost/apps/worker/internal/contract"
)

// Guests may lack an IPv6 default route, so apt and curl stay on IPv4 (same
// as the cloud-init apt config). DPkg::Lock::Timeout waits out unattended
// upgrades instead of failing on the dpkg lock.
const prelude = `export DEBIAN_FRONTEND=noninteractive
APT_OPTS="-o Acquire::ForceIPv4=true -o Acquire::Retries=3 -o DPkg::Lock::Timeout=300"
fail() { echo "homehost-setup: $2" >&2; exit "$1"; }
wait_for_boot() {
  if command -v cloud-init >/dev/null 2>&1; then
    timeout 900 cloud-init status --wait >/dev/null 2>&1 || true
  fi
}
apt_install() {
  wait_for_boot
  apt-get $APT_OPTS install -y --no-install-recommends "$@" || fail {{.Exit.apt_failed}} "apt-get install $* failed"
}
motd_line() {
  touch /etc/motd
  grep -qxF "$1" /etc/motd || printf '%s\n' "$1" >> /etc/motd
}
fetch() {
  curl -4 -fsSL --retry 3 --retry-delay 5 --connect-timeout 20 --max-time 300 "$@"
}
`

const updatePackages = `wait_for_boot
apt-get $APT_OPTS update || fail {{.Exit.apt_failed}} "apt-get update failed"
apt_install ca-certificates curl
`

// Each Minecraft release names the Java it needs (26.x needs Java 25).
// mojang_java installs the Java that release's official version details ask
// for and links it at a fixed path so the unit never depends on the default
// `java`. Shared by the vanilla, Paper and Fabric install steps.
const javaLib = `mojang_java() {
  local version=$1 version_url=$2 details major candidate java_bin
  [[ "$version_url" == https://piston-meta.mojang.com/* ]] || fail {{.Exit.download_failed}} "version details are not on a Mojang host"
  details=$(fetch "$version_url") || fail {{.Exit.download_failed}} "version details download failed"
  major=$(printf '%s' "$details" | jq -er '.javaVersion.majorVersion') || fail {{.Exit.download_failed}} "no Java version for $version"
  [[ "$major" =~ ^[0-9]+$ ]] || fail {{.Exit.download_failed}} "malformed Java version for $version"
  candidate=$(apt-cache policy "openjdk-$major-jre-headless" | awk '/Candidate:/ {print $2}')
  if [ -z "$candidate" ] || [ "$candidate" = "(none)" ]; then
    fail {{.Exit.java_unavailable}} "openjdk-$major-jre-headless (needed by Minecraft $version) is not in this system's apt sources"
  fi
  apt_install "openjdk-$major-jre-headless"
  set -- /usr/lib/jvm/java-"$major"-openjdk-*/bin/java
  java_bin=$1
  [ -x "$java_bin" ] || fail {{.Exit.apt_failed}} "Java $major is not installed"
  "$java_bin" -version >/dev/null 2>&1 || fail {{.Exit.apt_failed}} "Java $major is not runnable"
  mkdir -p /usr/local/lib/homehost /opt/minecraft
  ln -sfn "$java_bin" /usr/local/lib/homehost/minecraft-java
  echo "Java $major for Minecraft $version"
}
mojang_release_url() {
  printf '%s' "$manifest" | jq -er --arg v "$1" 'first(.versions[] | select(.id == $v and .type == "release") | .url)'
}
`

// Resolves the latest release from Mojang's official manifest, installs its
// Java, and pins the release for download_minecraft.
const installJava = `apt_install screen jq
manifest=$(fetch https://piston-meta.mojang.com/mc/game/version_manifest_v2.json) || fail {{.Exit.download_failed}} "version manifest download failed"
version=$(printf '%s' "$manifest" | jq -er '.latest.release') || fail {{.Exit.download_failed}} "manifest has no latest release"
version_url=$(mojang_release_url "$version") || fail {{.Exit.download_failed}} "manifest has no entry for $version"
mojang_java "$version" "$version_url"
printf '%s\n' "$version_url" > /opt/minecraft/.homehost-release
`

// Paper: the newest Minecraft release with a STABLE Paper build (PaperMC's
// current "fill" download API) that Mojang's manifest also lists as a
// release. The jar is verified against the API's SHA-256 and lands as the
// runnable /opt/minecraft/server.jar the minecraft unit already starts.
const installPaper = `apt_install screen jq
manifest=$(fetch https://piston-meta.mojang.com/mc/game/version_manifest_v2.json) || fail {{.Exit.download_failed}} "version manifest download failed"
index=$(fetch https://fill.papermc.io/v3/projects/paper) || fail {{.Exit.download_failed}} "Paper version list download failed"
candidates=$(printf '%s' "$index" | jq -er '[.versions[][] | select(test("^[0-9]+(\\.[0-9]+)*$"))] | sort_by(split(".") | map(tonumber)) | reverse | .[:8] | .[]') || fail {{.Exit.download_failed}} "Paper has no release versions"
version=
for v in $candidates; do
  build=$(fetch "https://fill.papermc.io/v3/projects/paper/versions/$v/builds/latest" 2>/dev/null) || continue
  [ "$(printf '%s' "$build" | jq -r '.channel')" = STABLE ] || continue
  url=$(printf '%s' "$build" | jq -er '.downloads["server:default"].url') || continue
  sha=$(printf '%s' "$build" | jq -er '.downloads["server:default"].checksums.sha256') || continue
  version_url=$(mojang_release_url "$v") || continue
  version=$v
  break
done
[ -n "$version" ] || fail {{.Exit.download_failed}} "no stable Paper build for a current Minecraft release"
[[ "$sha" =~ ^[0-9a-f]{64}$ ]] || fail {{.Exit.download_failed}} "malformed Paper checksum"
[[ "$url" == https://fill-data.papermc.io/* ]] || fail {{.Exit.download_failed}} "Paper download is not on a PaperMC host"
mojang_java "$version" "$version_url"
dir=/opt/minecraft
if [ -f "$dir/server.jar" ] && [ "$(sha256sum "$dir/server.jar" | cut -d' ' -f1)" = "$sha" ]; then
  echo "Paper server.jar for $version already installed"
else
  tmp=$(mktemp "$dir/.server.jar.XXXXXX")
  trap 'rm -f "$tmp"' EXIT
  fetch -o "$tmp" "$url" || fail {{.Exit.download_failed}} "Paper download failed"
  got=$(sha256sum "$tmp" | cut -d' ' -f1)
  [ "$got" = "$sha" ] || fail {{.Exit.checksum_mismatch}} "Paper SHA-256 $got does not match $sha"
  chmod 644 "$tmp"
  mv -f "$tmp" "$dir/server.jar"
fi
printf '%s\n' "$version" > "$dir/.homehost-version"
echo "Paper for Minecraft $version"
`

// Fabric: the newest stable Minecraft release Fabric's meta API lists (and
// Mojang's manifest agrees is a release), with the newest loader that
// supports it (stable if any) and the newest stable installer. The meta API
// publishes no checksum, so the download is only checked to be a jar from
// meta.fabricmc.net. The launcher fetches the vanilla server on first start.
const installFabric = `apt_install screen jq
manifest=$(fetch https://piston-meta.mojang.com/mc/game/version_manifest_v2.json) || fail {{.Exit.download_failed}} "version manifest download failed"
games=$(fetch https://meta.fabricmc.net/v2/versions/game) || fail {{.Exit.download_failed}} "Fabric version list download failed"
installers=$(fetch https://meta.fabricmc.net/v2/versions/installer) || fail {{.Exit.download_failed}} "Fabric installer list download failed"
installer=$(printf '%s' "$installers" | jq -er 'first(.[] | select(.stable) | .version)') || fail {{.Exit.download_failed}} "no stable Fabric installer"
candidates=$(printf '%s' "$games" | jq -er '[.[] | select(.stable) | .version | select(test("^[0-9]+(\\.[0-9]+)*$"))] | .[:8] | .[]') || fail {{.Exit.download_failed}} "Fabric has no stable game versions"
[[ "$installer" =~ ^[0-9][0-9A-Za-z.+-]*$ ]] || fail {{.Exit.download_failed}} "malformed Fabric installer version"
version=
for v in $candidates; do
  loaders=$(fetch "https://meta.fabricmc.net/v2/versions/loader/$v" 2>/dev/null) || continue
  loader=$(printf '%s' "$loaders" | jq -er 'first(.[] | select(.loader.stable) | .loader.version) // .[0].loader.version') || continue
  [[ "$loader" =~ ^[0-9][0-9A-Za-z.+-]*$ ]] || continue
  version_url=$(mojang_release_url "$v") || continue
  version=$v
  break
done
[ -n "$version" ] || fail {{.Exit.download_failed}} "no Fabric loader for a current Minecraft release"
mojang_java "$version" "$version_url"
dir=/opt/minecraft
tmp=$(mktemp "$dir/.server.jar.XXXXXX")
trap 'rm -f "$tmp"' EXIT
fetch -o "$tmp" "https://meta.fabricmc.net/v2/versions/loader/$version/$loader/$installer/server/jar" || fail {{.Exit.download_failed}} "Fabric server download failed"
[ "$(head -c 2 "$tmp")" = PK ] || fail {{.Exit.download_failed}} "Fabric download is not a jar"
chmod 644 "$tmp"
mv -f "$tmp" "$dir/server.jar"
printf '%s\n' "$version" > "$dir/.homehost-version"
echo "Fabric loader $loader for Minecraft $version"
`

// Official server jar for the release install_java pinned, verified against
// the version's SHA-1. An existing jar that already matches is kept.
const downloadMinecraft = `dir=/opt/minecraft
[ -s "$dir/.homehost-release" ] || fail {{.Exit.download_failed}} "no Minecraft release pinned"
version_url=$(cat "$dir/.homehost-release")
[[ "$version_url" == https://piston-meta.mojang.com/* ]] || fail {{.Exit.download_failed}} "pinned release is not on a Mojang host"
details=$(fetch "$version_url") || fail {{.Exit.download_failed}} "version details download failed"
version=$(printf '%s' "$details" | jq -er '.id') || fail {{.Exit.download_failed}} "version details have no id"
url=$(printf '%s' "$details" | jq -er '.downloads.server.url') || fail {{.Exit.download_failed}} "no server download for $version"
sha=$(printf '%s' "$details" | jq -er '.downloads.server.sha1') || fail {{.Exit.download_failed}} "no server checksum for $version"
[[ "$sha" =~ ^[0-9a-f]{40}$ ]] || fail {{.Exit.download_failed}} "malformed server checksum"
[[ "$url" == https://piston-data.mojang.com/* || "$url" == https://launcher.mojang.com/* ]] || fail {{.Exit.download_failed}} "server download is not on a Mojang host"
if [ -f "$dir/server.jar" ] && [ "$(sha1sum "$dir/server.jar" | cut -d' ' -f1)" = "$sha" ]; then
  echo "server.jar for $version already installed"
else
  tmp=$(mktemp "$dir/.server.jar.XXXXXX")
  trap 'rm -f "$tmp"' EXIT
  fetch -o "$tmp" "$url" || fail {{.Exit.download_failed}} "server.jar download failed"
  got=$(sha1sum "$tmp" | cut -d' ' -f1)
  [ "$got" = "$sha" ] || fail {{.Exit.checksum_mismatch}} "server.jar SHA-1 $got does not match $sha"
  chmod 644 "$tmp"
  mv -f "$tmp" "$dir/server.jar"
fi
printf '%s\n' "$version" > "$dir/.homehost-version"
`

// eula=true: the owner accepted the Minecraft EULA when requesting the box
// (recorded as eula_accepted_at). Existing settings and worlds are kept.
const configureMinecraft = `dir=/opt/minecraft
if ! id -u minecraft >/dev/null 2>&1; then
  useradd --system --home-dir "$dir" --no-create-home --shell /usr/sbin/nologin minecraft
fi
mkdir -p "$dir"
printf 'eula=true\n' > "$dir/eula.txt"
if [ ! -e "$dir/server.properties" ]; then
  cat > "$dir/server.properties" <<'HOMEHOST_EOF'
motd=A Minecraft server on Homehost
max-players=10
view-distance=8
simulation-distance=6
online-mode=true
enable-rcon=false
server-ip=
server-port={{.MinecraftPort}}
HOMEHOST_EOF
fi
chown -R minecraft:minecraft "$dir"
`

// The server runs inside a detached screen session so the owner can attach
// a console. screen exits 0 even when Java crashes, so Restart=always (not
// on-failure) is what keeps it running; `systemctl stop minecraft` still
// stops it for good. ExecStop types `stop` into the console and waits for
// the world to save before systemd moves on.
const startService = `[ -x /usr/local/lib/homehost/minecraft-java ] || fail {{.Exit.service_failed}} "the Minecraft JVM link is missing"
mkdir -p /usr/local/lib/homehost
cat > /usr/local/lib/homehost/minecraft-stop <<'HOMEHOST_EOF'
#!/bin/sh
# Ask the server to save and stop through its console, then wait for it.
/usr/bin/screen -p 0 -S minecraft -X stuff "stop$(printf '\r')" || exit 0
i=0
while [ -n "$1" ] && kill -0 "$1" 2>/dev/null && [ "$i" -lt 100 ]; do
  sleep 1
  i=$((i + 1))
done
HOMEHOST_EOF
chmod 755 /usr/local/lib/homehost/minecraft-stop
cat > /usr/local/bin/minecraft-console <<'HOMEHOST_EOF'
#!/bin/sh
# Attach to the Minecraft server console. Detach with Ctrl-A then D.
# script(1) gives the minecraft user a terminal it owns, which screen needs.
exec runuser -u minecraft -- script -qc "screen -x minecraft" /dev/null
HOMEHOST_EOF
chmod 755 /usr/local/bin/minecraft-console
unit=/etc/systemd/system/minecraft.service
tmp=$(mktemp)
cat > "$tmp" <<'HOMEHOST_EOF'
[Unit]
Description=Minecraft Java server (Homehost)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=minecraft
Group=minecraft
WorkingDirectory=/opt/minecraft
ExecStart=/usr/bin/screen -DmS minecraft /usr/local/lib/homehost/minecraft-java -Xms512M -Xmx{{.HeapMb}}M -jar server.jar nogui
ExecStop=/usr/local/lib/homehost/minecraft-stop $MAINPID
TimeoutStopSec=120
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
HOMEHOST_EOF
changed=0
if ! cmp -s "$tmp" "$unit"; then
  install -m 644 "$tmp" "$unit"
  changed=1
fi
rm -f "$tmp"
systemctl daemon-reload || fail {{.Exit.service_failed}} "systemctl daemon-reload failed"
systemctl enable minecraft.service || fail {{.Exit.service_failed}} "could not enable minecraft.service"
if [ "$changed" = 1 ]; then
  systemctl restart minecraft.service || fail {{.Exit.service_failed}} "could not start minecraft.service"
else
  systemctl start minecraft.service || fail {{.Exit.service_failed}} "could not start minecraft.service"
fi
sleep 5
if ! systemctl is-active --quiet minecraft.service; then
  journalctl -u minecraft.service -n 30 --no-pager >&2 || true
  fail {{.Exit.service_failed}} "minecraft.service is not active"
fi
motd_line "Minecraft Java server: minecraft.service, files in /opt/minecraft. Console: minecraft-console (detach with Ctrl-A then D)."
`

// World generation is slow on small plans: allow 5 minutes to listen.
const waitReady = `i=0
while [ "$i" -lt 100 ]; do
  if [ -n "$(ss -Hltn 'sport = :{{.MinecraftPort}}')" ]; then
    echo "listening on {{.MinecraftPort}}"
    exit 0
  fi
  sleep 3
  i=$((i + 1))
done
journalctl -u minecraft.service -n 30 --no-pager >&2 || true
fail {{.Exit.not_ready}} "nothing listening on {{.MinecraftPort}} after 5 minutes"
`

// Valheim dedicated server through SteamCMD with an anonymous login (app
// 896660, no Steam account). SteamCMD comes from Valve's own CDN; it needs
// the 32-bit runtime. Server files live in /opt/valheim/server, saves and
// config next to it, so re-running only updates the game files.
const installValheim = `if ! dpkg --print-foreign-architectures | grep -qx i386; then
  dpkg --add-architecture i386
fi
wait_for_boot
apt-get $APT_OPTS update || fail {{.Exit.apt_failed}} "apt-get update failed"
apt_install ca-certificates curl lib32gcc-s1 lib32stdc++6 libatomic1 libpulse0 libpulse-mainloop-glib0
if ! id -u valheim >/dev/null 2>&1; then
  useradd --system --home-dir /opt/valheim --no-create-home --shell /usr/sbin/nologin valheim
fi
mkdir -p /opt/valheim/server /opt/valheim/saves /opt/steamcmd
if [ ! -x /opt/steamcmd/steamcmd.sh ]; then
  tmp=$(mktemp)
  trap 'rm -f "$tmp"' EXIT
  fetch -o "$tmp" https://steamcdn-a.akamaihd.net/client/installer/steamcmd_linux.tar.gz || fail {{.Exit.download_failed}} "SteamCMD download failed"
  tar -xzf "$tmp" -C /opt/steamcmd || fail {{.Exit.download_failed}} "SteamCMD archive is not valid"
fi
chown -R valheim:valheim /opt/valheim /opt/steamcmd
ok=0
for attempt in 1 2 3; do
  if runuser -u valheim -- env HOME=/opt/valheim /opt/steamcmd/steamcmd.sh +force_install_dir /opt/valheim/server +login anonymous +app_update 896660 validate +quit; then
    ok=1
    break
  fi
  echo "steamcmd attempt $attempt failed" >&2
  sleep 10
done
[ "$ok" = 1 ] || fail {{.Exit.download_failed}} "steamcmd could not download the Valheim server"
[ -x /opt/valheim/server/valheim_server.x86_64 ] || fail {{.Exit.download_failed}} "the Valheim server binary is missing after download"
# libparty.so carries crossplay; a missing library only shows up at run time.
if ldd /opt/valheim/server/valheim_server_Data/Plugins/libparty.so 2>/dev/null | grep -q "not found"; then
  fail {{.Exit.apt_failed}} "the Valheim crossplay library has unmet dependencies"
fi
`

// First-boot settings; an existing server.env (and every world) is kept. The
// password is random, generated here and never leaves the box except through
// the owner's settings panel. Valheim refuses passwords that contain the
// server name, so the generated one is checked against both names.
const configureValheim = `dir=/opt/valheim
id -u valheim >/dev/null 2>&1 || fail {{.Exit.service_failed}} "the valheim user is missing"
mkdir -p "$dir/saves"
if [ ! -e "$dir/server.env" ]; then
  name="Homehost Valheim"
  world="Homehost"
  password=
  for _ in 1 2 3 4 5; do
    candidate=$(head -c 32 /dev/urandom | base64 | tr -dc 'A-Za-z0-9')
    candidate=${candidate:0:16}
    [ "${#candidate}" -ge 8 ] || continue
    lower=${candidate,,}
    [[ "$lower" != *"${name,,}"* && "$lower" != *"${world,,}"* ]] || continue
    password=$candidate
    break
  done
  [ -n "$password" ] || fail {{.Exit.service_failed}} "could not generate a server password"
  tmp=$(mktemp "$dir/.server.env.XXXXXX")
  printf 'SERVER_NAME="%s"\nWORLD_NAME="%s"\nSERVER_PASSWORD="%s"\nSERVER_PUBLIC="false"\n' "$name" "$world" "$password" > "$tmp"
  mv -f "$tmp" "$dir/server.env"
fi
chown valheim:valheim "$dir/server.env"
chmod 600 "$dir/server.env"
chown -R valheim:valheim "$dir/saves"
`

// -crossplay makes the server register with the PlayFab relay, so players
// join with a code and no inbound port is needed. SIGINT is Valheim's clean
// "save and exit"; the wrapper maps the SERVER_PUBLIC bool to the 0/1 flag.
const startValheim = `[ -x /opt/valheim/server/valheim_server.x86_64 ] || fail {{.Exit.service_failed}} "the Valheim server is not installed"
mkdir -p /usr/local/lib/homehost
cat > /usr/local/lib/homehost/valheim-start <<'HOMEHOST_EOF'
#!/bin/sh
cd /opt/valheim/server || exit 1
export LD_LIBRARY_PATH="./linux64:${LD_LIBRARY_PATH:-}"
export SteamAppId=892970
if [ "${SERVER_PUBLIC:-false}" = true ]; then public=1; else public=0; fi
exec ./valheim_server.x86_64 -nographics -batchmode -name "$SERVER_NAME" -port 2456 -world "$WORLD_NAME" -password "$SERVER_PASSWORD" -public "$public" -crossplay -savedir /opt/valheim/saves
HOMEHOST_EOF
chmod 755 /usr/local/lib/homehost/valheim-start
unit=/etc/systemd/system/valheim.service
tmp=$(mktemp)
cat > "$tmp" <<'HOMEHOST_EOF'
[Unit]
Description=Valheim dedicated server (Homehost)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=valheim
Group=valheim
WorkingDirectory=/opt/valheim/server
EnvironmentFile=/opt/valheim/server.env
ExecStart=/usr/local/lib/homehost/valheim-start
KillSignal=SIGINT
TimeoutStopSec=90
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
HOMEHOST_EOF
changed=0
if ! cmp -s "$tmp" "$unit"; then
  install -m 644 "$tmp" "$unit"
  changed=1
fi
rm -f "$tmp"
systemctl daemon-reload || fail {{.Exit.service_failed}} "systemctl daemon-reload failed"
systemctl enable valheim.service || fail {{.Exit.service_failed}} "could not enable valheim.service"
if [ "$changed" = 1 ]; then
  systemctl restart valheim.service || fail {{.Exit.service_failed}} "could not start valheim.service"
else
  systemctl start valheim.service || fail {{.Exit.service_failed}} "could not start valheim.service"
fi
sleep 5
if ! systemctl is-active --quiet valheim.service; then
  journalctl -u valheim.service -n 30 --no-pager >&2 || true
  fail {{.Exit.service_failed}} "valheim.service is not active"
fi
motd_line "Valheim server: valheim.service, files in /opt/valheim. Players join with the join code: journalctl -u valheim | grep 'join code'."
`

// Ready = the crossplay relay handed out a join code (UDP/relay, so the host
// TCP probe used for Minecraft does not apply). Allow 8 minutes.
const waitValheim = `i=0
while [ "$i" -lt 160 ]; do
  code=$(journalctl -u valheim.service --no-pager -o cat | grep -Eo 'join code [0-9]+' | tail -n 1 || true)
  if [ -n "$code" ]; then
    echo "Valheim $code"
    exit 0
  fi
  sleep 3
  i=$((i + 1))
done
journalctl -u valheim.service -n 30 --no-pager >&2 || true
fail {{.Exit.not_ready}} "no Valheim join code after 8 minutes"
`

const installNode = `apt_install nodejs npm
node --version >/dev/null || fail {{.Exit.apt_failed}} "node is not runnable after install"
motd_line "Node.js and npm are installed (node, npm)."
`

const installPython = `apt_install python3 python3-venv python3-pip
motd_line "Python 3 is installed with pip and venv (python3 -m venv .venv)."
`

// Recommends kept on purpose: docker.io relies on them (apparmor, pigz, ...).
const installDocker = `wait_for_boot
apt-get $APT_OPTS install -y docker.io docker-compose-v2 || fail {{.Exit.apt_failed}} "apt-get install docker failed"
systemctl enable --now docker || fail {{.Exit.service_failed}} "could not start docker"
docker info >/dev/null 2>&1 || fail {{.Exit.service_failed}} "docker is not answering"
motd_line "Docker is installed with Compose (docker compose up -d)."
`

var stepScripts = map[string]*template.Template{}

// javaSteps get the shared Java installer function on top of the prelude.
var javaSteps = map[string]bool{"install_java": true, "install_paper": true, "install_fabric": true}

func init() {
	for step, body := range map[string]string{
		"update_packages":     updatePackages,
		"install_java":        installJava,
		"download_minecraft":  downloadMinecraft,
		"install_paper":       installPaper,
		"install_fabric":      installFabric,
		"configure_minecraft": configureMinecraft,
		"install_valheim":     installValheim,
		"configure_valheim":   configureValheim,
		"start_valheim":       startValheim,
		"wait_valheim":        waitValheim,
		"start_service":       startService,
		"wait_ready":          waitReady,
		"install_node":        installNode,
		"install_python":      installPython,
		"install_docker":      installDocker,
	} {
		src := prelude
		if javaSteps[step] {
			src += javaLib
		}
		stepScripts[step] = template.Must(template.New(step).Option("missingkey=error").Parse(src + body))
	}
}

// setupScript is the bash source for one step; heapMb is required by
// start_service.
func setupScript(step string, heapMb *int) (string, error) {
	tmpl, ok := stepScripts[step]
	if !ok {
		return "", fmt.Errorf("no setup script for step %s", step)
	}
	data := map[string]any{
		"Exit":          contract.SetupExitCodes,
		"MinecraftPort": contract.MinecraftPort,
		"HeapMb":        0,
	}
	if step == "start_service" {
		if heapMb == nil || *heapMb <= 0 {
			return "", fmt.Errorf("start_service needs a positive heap, got %v", heapMb)
		}
		data["HeapMb"] = *heapMb
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, data); err != nil {
		return "", err
	}
	return out.String(), nil
}
