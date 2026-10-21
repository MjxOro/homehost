# Setup recipes

A request can carry a setup recipe (`recipeId` on `POST /api/requests`). Once
the box passes the readiness gate (see [networking.md](networking.md)) and is
marked `running`, the worker installs the recipe inside the box with fixed,
idempotent step scripts. The box stays usable over SSH the whole time;
`setupStatus` on the request shows where setup is.

## Requesting

`POST /api/requests` accepts `recipeId` (any id in `RECIPE_IDS`) and
`eulaAccepted`. It answers `400 invalid` when the recipe is not installable
yet ("coming soon": `code_server`, `minecraft_bedrock`), when the plan is
smaller than the recipe's `minMemoryMb` (Valheim: 4 GB; the Minecraft
recipes: 2 GB), or when it has a license and `eulaAccepted` is not `true`
(`minecraft_java`, `minecraft_paper`, `minecraft_fabric`). `none` or no
`recipeId` is plain Ubuntu.

Stored on `server_requests` (migrations 0015 and 0022): `recipe_id` (null for plain
Ubuntu), `setup_status` (`none` exactly when there is no recipe, otherwise
`pending → running → done | failed`), `setup_step`, `setup_error` and
`eula_accepted_at`. The EULA acceptance is recorded as `eula_accepted_at`
at request time, and only for recipes that have a license. The worker
refuses to write Minecraft's `eula=true` without it.

Each game recipe has a `connection` kind. `ServerRequest.gameAddress` is the
box hostname once a recipe with `connection: "address"` (all Minecraft Java
flavours) finished setup (`setupStatus: "done"`), otherwise null. Minecraft
Java players type just the hostname: the default port 25565 needs no suffix.
Players need IPv6. Valheim is `connection: "join_code"`: players enter the
crossplay join code through the relay, so it has no `gameAddress` and its
`setup_done` activity detail is the recipe id.

## What each recipe installs

| Recipe             | Steps                                                                                                         | Result                                                                                    |
| ------------------ | ------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------- |
| `node`             | `update_packages`, `install_node`                                                                             | Ubuntu's `nodejs` and `npm`                                                               |
| `python`           | `update_packages`, `install_python`                                                                           | `python3`, `python3-venv`, `python3-pip`                                                  |
| `docker`           | `update_packages`, `install_docker`                                                                           | `docker.io` and `docker-compose-v2`, `docker` enabled and started                         |
| `minecraft_java`   | `update_packages`, `install_java`, `download_minecraft`, `configure_minecraft`, `start_service`, `wait_ready` | Latest official Minecraft Java server as `minecraft.service`, in a `screen` session       |
| `minecraft_paper`  | `update_packages`, `install_paper`, `configure_minecraft`, `start_service`, `wait_ready`                      | Newest Minecraft release with a stable Paper build, same `minecraft.service` layout       |
| `minecraft_fabric` | `update_packages`, `install_fabric`, `configure_minecraft`, `start_service`, `wait_ready`                     | Newest stable Minecraft release Fabric supports, same `minecraft.service` layout          |
| `valheim`          | `update_packages`, `install_valheim`, `configure_valheim`, `start_valheim`, `wait_valheim`                    | Valheim dedicated server via anonymous SteamCMD as `valheim.service`, crossplay join code |

Every recipe also adds a fixed line to `/etc/motd` saying what was installed.

Docker runs on container and VM plans. New Incus containers are launched with
`security.nesting=true` so Docker can run inside the guest; VMs keep their
existing launch configuration. The host must have an Incus version that
supports nested Docker correctly. Guests never receive the host Docker socket.

All steps run apt non-interactively, wait for cloud-init (`cloud-init status
--wait`) and the dpkg lock first, and force IPv4 for apt and `curl -4`
because guests may lack an IPv6 default route. `update_packages` runs
`apt-get update` and installs `ca-certificates` and `curl`; it always runs
first because the baked plan images ship without apt lists.

### Minecraft Java

- `install_java`: installs `screen` and `jq`, resolves the latest release
  from Mojang's official manifest
  (`https://piston-meta.mojang.com/mc/game/version_manifest_v2.json`), reads
  the Java major version that release needs (`javaVersion.majorVersion`;
  26.x needs Java 25) and installs `openjdk-<major>-jre-headless`. The JVM is
  linked at `/usr/local/lib/homehost/minecraft-java` and the release is
  pinned in `/opt/minecraft/.homehost-release` so the download matches the
  installed Java. If Ubuntu has no such package, setup fails with
  `java_unavailable`.
- `download_minecraft`: downloads the pinned release's `server.jar` from
  Mojang to `/opt/minecraft/server.jar` and verifies its SHA-1 from the
  version JSON (`checksum_mismatch` otherwise; the bad file is discarded).
  An existing jar with the right SHA-1 is kept. The version is written to
  `/opt/minecraft/.homehost-version`.
- `configure_minecraft`: system user `minecraft` owning `/opt/minecraft`,
  `eula.txt` with `eula=true`, and `server.properties` defaults
  (`max-players=10`, `view-distance=8`, `simulation-distance=6`,
  `online-mode=true`, `enable-rcon=false`, empty `server-ip` so Java listens
  on IPv4 and IPv6). An existing `server.properties` and world are never
  overwritten.
- `start_service`: `/etc/systemd/system/minecraft.service` runs
  `screen -DmS minecraft <jvm> -Xms512M -Xmx<heap>M -jar server.jar nogui`
  as `minecraft` in `/opt/minecraft`. The heap is the plan memory minus
  512 MB, at least 1024 MB. The unit is enabled, so the server comes back
  after a reboot. `Restart=always` with `RestartSec=10`: screen exits 0
  even when Java crashes, so `on-failure` would never restart it. Stopping
  (`systemctl stop minecraft`) types `stop` into the console and waits for
  the world to save.
- `wait_ready`: waits up to 5 minutes for something to listen on 25565
  inside the box (world generation is slow), then the worker connects from
  the host to `[<box ipv6>]:25565` for up to `WORKER_READY_TIMEOUT_MS`.

Files: `/opt/minecraft` (jar, world, `server.properties`, logs),
`/etc/systemd/system/minecraft.service`, `/usr/local/lib/homehost/`.

Console: `minecraft-console` as root (SSH in as root first). Detach with
Ctrl-A then D; the server keeps running. It runs
`runuser -u minecraft -- script -qc "screen -x minecraft" /dev/null`: a plain
`sudo -u minecraft screen -r minecraft` from a root login fails with "Cannot
open your terminal" because the terminal belongs to root. Logs:
`journalctl -u minecraft` and `/opt/minecraft/logs/latest.log`.

### Minecraft Paper and Fabric

`install_paper` / `install_fabric` replace `install_java` and
`download_minecraft` (one step: the Java a release needs depends on which
release the loader supports). Both pick the newest Minecraft release that is
also a `release` in Mojang's manifest, install the Java that release names
(`openjdk-<major>-jre-headless`, linked at
`/usr/local/lib/homehost/minecraft-java` like vanilla) and drop the runnable
jar at `/opt/minecraft/server.jar`, so `configure_minecraft`,
`start_service`, `wait_ready`, `minecraft.service`, `minecraft-console` and
`/opt/minecraft/server.properties` are identical to Minecraft Java.

- Paper: PaperMC's current download API, `fill.papermc.io/v3` (the old
  `api.papermc.io/v2` is sunset). Walks the newest 8 release versions for one
  whose latest build is on the `STABLE` channel, downloads from
  `fill-data.papermc.io` and verifies the API's SHA-256 (a matching existing
  jar is kept).
- Fabric: `meta.fabricmc.net/v2`: newest stable game version, its newest
  stable loader (newest loader when none is stable), newest stable installer,
  fetched as the server launcher jar. The meta API publishes no checksum, so
  only the `PK` jar header is checked; the launcher downloads the vanilla
  server on first start.

Both write `.homehost-version` and never touch `eula.txt` beyond
`eula=true`, `server.properties` or the world. Re-running swaps only
`server.jar`. Memory: heap is plan memory minus 512 MB, like Minecraft Java.

### Valheim

- `install_valheim`: enables `i386`, installs the SteamCMD 32-bit runtime
  and `libatomic1`, `libpulse0` and `libpulse-mainloop-glib0` (crossplay), creates system user `valheim` (home
  `/opt/valheim`), fetches Valve's `steamcmd_linux.tar.gz` into
  `/opt/steamcmd` and runs `+login anonymous +app_update 896660 validate`
  (3 tries) into `/opt/valheim/server`. No Steam account is ever used.
- `configure_valheim`: only when absent, writes `/opt/valheim/server.env`
  (0600, owner `valheim`) with `SERVER_NAME="Homehost Valheim"`,
  `WORLD_NAME="Homehost"`, a random 16-character `SERVER_PASSWORD` generated in
  the guest (never containing the names) and `SERVER_PUBLIC="false"`. These are
  exactly the keys of `GAME_CONFIGS.valheim`. Saves live in
  `/opt/valheim/saves`.
- `start_valheim`: `valheim.service` (`EnvironmentFile=/opt/valheim/server.env`)
  runs `/usr/local/lib/homehost/valheim-start`, which execs the server with
  `-crossplay -port 2456 -savedir /opt/valheim/saves`; stop is SIGINT (save and
  exit).
- `wait_valheim`: ready when `join code <digits>` appears in
  `journalctl -u valheim` (up to 8 minutes). The host TCP check does not apply:
  Valheim is UDP behind the PlayFab relay.

Needs a 4 GB plan (`minMemoryMb: 4096`). Players use the join code from the
journal (or the settings panel), plus the password from `server.env`.

## Failure and retry

Each step has a time limit. Apt-lock and network failures are retried
inside the step (3 runs, with backoff). Any other failure sets
`setup_status = 'failed'`, keeps the failing step in `setup_step`, and sets
`setup_error` to a stable code: `apt_failed`, `download_failed`,
`checksum_mismatch`, `java_unavailable`, `service_failed`, `not_ready`,
`timeout` or `unknown`. The job's `last_error` keeps the output tail for the
operator. The box is never reimaged or relaunched for a setup failure.

The owner retries with `POST /api/requests/:id/setup/retry` (only while the
box is `running` and setup is `failed`; `409` otherwise, `404` for anyone
else). It resets setup to `pending` and queues one `setup` job; the scripts
are idempotent, so the whole recipe re-runs safely on the same box.

## Worker jobs

Setup is its own `provision_jobs` action, `setup`. `provision_jobs_active_unique`
keys on `(request_id, action)`, so a request has at most one queued or
leased setup job; a second retry while one is queued gets `409`. The worker
queues it right after marking a box `running` (provision or start) when
`setup_status = 'pending'`. A setup job that finds the box stopped leaves
setup `pending` for the next start. A worker restart re-leases an
interrupted job and the steps re-run; after `WORKER_SETUP_ATTEMPTS` leases
(default 3) it fails with `unknown`. Jobs run one at a time, so a long setup
delays other queued jobs.

Activity events (actor "Homehost worker"): `setup_started` (detail: the
recipe id), `setup_done` (detail: the game address for `address` games, otherwise the recipe id), and
`setup_failed` (detail: the error code).
