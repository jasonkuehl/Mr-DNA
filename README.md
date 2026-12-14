<p align="center"><img src="web/logo.svg" width="120" alt="Mr-DNA mascot"></p>

# Mr-DNA

A self-hosted Docker image updater for homelabs, built to replace the unmaintained Watchtower.
Run one container per Docker host. It finds new image versions, posts them to Discord with
**Approve / Skip / Notes** buttons, applies updates through `docker compose` (or recreates plain
containers the way Watchtower did), waits for the new container to be healthy, and **rolls back**
if it isn't.

| | |
|---|---|
| **Finds** | rebuilt images under the same tag (digest), **and** newer version tags (`1.26.1` → `1.26.3` patch / `1.27.0` minor / `2.0.0` major) |
| **Asks** | Discord bot message per update: Approve · Skip version · Approve + auto from now · Notes |
| **Explains** | release notes from GitHub / Gitea releases, covering every release between your version and the new one |
| **Applies** | compose services: edits the `image:` tag in your compose file, then `pull` + `up -d`. Plain containers: recreated with the same config |
| **Protects** | health-gated: on failure it restores the old version and alerts Discord with the last 20 log lines |
| **Waits** | supply-chain cooldown: a new release waits 7 days before it can apply, even once approved. **Update now** overrides it |
| **Pins** | deploys the exact digest you reviewed; a tag re-pushed during the cooldown is caught, flagged and restarts the clock |
| **Shows** | LAN web UI per host: containers, open updates, policy overrides, history, log |

## Quick start (one host)

```bash
git clone https://github.com/jasonkuehl/Mr-DNA.git && cd Mr-DNA
cp .env.example .env && chmod 600 .env   # set MRDNA_HOST_NAME, MRDNA_STACKS_DIR, Discord
docker run --rm -it ghcr.io/jasonkuehl/mr-dna hash-password   # paste the hash into MRDNA_UI_PASSWORD (single quotes)
docker compose up -d        # UI on :8120
```

`docker-compose.yml` is the same on every host: socket, stacks folder, port and user all come
from `.env`. Host-only extras (a second stacks folder, registry logins) go in
`docker-compose.override.yml`; start from `docker-compose.override.example.yml`.

Repeat on every Docker host with a different `MRDNA_HOST_NAME`. All hosts share the same Discord
bot token and channel.

### Host settings (.env)

| Variable | Default | |
|---|---|---|
| `MRDNA_STACKS_DIR` | **required** | folder holding your compose stacks, mounted at the same path |
| `DOCKER_SOCK` | `/var/run/docker.sock` | rootless: `/run/user/<uid>/docker.sock` |
| `MRDNA_DOCKER_HOST` | – | `unix:///path` or `tcp://host:port` instead of the mounted socket |
| `MRDNA_PORT` / `MRDNA_BIND` | `8120` / `0.0.0.0` | `MRDNA_BIND=127.0.0.1` behind a local reverse proxy |
| `PUID` / `PGID` | `0` / `0` | run as the stacks' owner instead of root |
| `DOCKER_GID` | – | the socket's group (`stat -c %g /var/run/docker.sock`) when PUID isn't root |

Typical setups:

* **Rootful, simplest:** leave `PUID` unset. Mr-DNA runs as root with every capability dropped
  except `DAC_OVERRIDE`, which lets it edit compose files owned by other users.
* **Rootful, no capabilities at all:** `PUID`/`PGID` = owner of the stacks, `DOCKER_GID` = the
  socket's group, and `sudo chown -R $PUID:$PGID data`.
* **Rootless Docker** (e.g. a `dockeruser` with UID 1001): `PUID=1001`, `PGID=1001`,
  `DOCKER_SOCK=/run/user/1001/docker.sock`.

### Self-check

At startup and after every check Mr-DNA tests its own setup and says what's wrong in plain
words: Docker unreachable (with the likely fix: socket not mounted, wrong group, proxy not
running), Docker too old, a socket proxy blocking endpoints it needs, compose stacks not
mounted at the same path or not editable by its user, `./data` not writable, and the security
settings below. Results are in the log (`self-check: ✖ …`) and in a *Setup check* box on the
dashboard. Run it by hand on a new host:

```bash
docker compose run --rm mr-dna selfcheck      # before the first start
docker exec mr-dna mr-dna selfcheck           # on a running one; exit 1 on errors
```

### Socket proxy (optional)

Instead of mounting the Docker socket, Mr-DNA can talk to Docker over TCP through
[linuxserver/socket-proxy](https://github.com/linuxserver/docker-socket-proxy), which only lets
through the API calls Mr-DNA and `docker compose up` need. Add to `.env`:

```bash
COMPOSE_FILE=docker-compose.yml:docker-compose.socket-proxy.yml
```

(append `:docker-compose.override.yml` if you have one). The proxy needs `CONTAINERS`, `IMAGES`,
`NETWORKS`, `VOLUMES`, `INFO`, `POST`, `ALLOW_START`, `ALLOW_STOP`, `ALLOW_RESTARTS`, and
`ALLOW_LOGS` for log lines in failure alerts; the self-check names any that are missing. Any
`unix://` or `tcp://` daemon works the same way via `MRDNA_DOCKER_HOST` (TLS: `DOCKER_TLS_VERIFY`
+ `DOCKER_CERT_PATH`). A proxy narrows what Mr-DNA can call, but creating containers is still
allowed, so it remains root-equivalent: keep the login and Discord allowlist set.

### Hardening (on by default)

The container runs with a read-only root filesystem, all Linux capabilities dropped (only
`DAC_OVERRIDE` is kept, and only when it runs as root), `no-new-privileges`, a process limit
and rotated logs. Writable places: `./data`, and tmpfs at `/tmp` and `/config/docker`.
It still holds the Docker socket, which is root on the host: see [Security](#security).

### Volumes that matter

* **`./data`** (bind mount next to `docker-compose.yml`): `mrdna.db` plus `mrdna-settings.json`.
  Back this folder up. The JSON file holds every setting saved in the UI and every skipped
  version. If the database is ever missing, Mr-DNA re-imports it on startup ("restored N
  container settings…" in the log).
* **Compose stacks at the same path as on the host.** Compose labels record host paths, and
  `docker compose` resolves bind mounts relative to them, so the folder is mounted 1:1. Stacks
  outside `MRDNA_STACKS_DIR` need their own line in `docker-compose.override.yml`. If one is
  missing, Mr-DNA tells you which folder to mount when you approve.
* **Private registries** (optional): after `docker login`, mount
  `~/.docker/config.json:/config/docker/config.json:ro` (in the override file).

## Supply chain: cooldown + digest pinning

Most poisoned-image and hijacked-release incidents are caught and pulled within days, so new
versions sit in quarantine first.

* **Cooldown** (`MRDNA_COOLDOWN`, default `7d`; per container in Settings or the `mrdna.cooldown`
  label). The clock starts when **Mr-DNA first sees the digest**. Registry and image timestamps are
  set by whoever pushed, so they aren't trusted.
* **Approve** during the cooldown queues the update (status *approved*). It applies by itself
  when the cooldown ends. A 15-minute ticker handles this, so you don't wait for the nightly check.
* **⚡ Update now** is the override: it applies immediately and is recorded on the update
  (*override*, who, when) and in the log as `COOLDOWN OVERRIDE`.
* **Auto** policies also respect the cooldown. An auto-update is announced, waits out its cooldown,
  then applies. Skip or Update now still work while it waits.
* **Digest pinning.** Every offer records the digest the registry served when it was found. The
  update pulls **that digest** (never the tag), tags it locally, runs compose with `--pull never`,
  and after the health check confirms the running container has that digest. If it doesn't, the
  update rolls back.
* **Re-pushed tags.** If a version tag starts pointing at different content during its cooldown,
  the pending/approved update is retired with a ⚠️ supply-chain warning in Discord and the log.
  The new content gets its own row and a fresh cooldown, and needs approving again.

## Policies

Each container's policy comes from three places. Later ones win:
**`.env` default → container labels → web UI override.**

| Policy | Behaviour |
|---|---|
| `approve` (default) | Posts every update to Discord and waits for a click |
| `auto` | Applies updates up to `auto-level` by itself, and still asks about bigger ones |
| `notify` | Tells you, never applies (Mr-DNA uses this for its own container) |
| `ignore` | Not checked |

Auto levels, smallest to largest: `digest` (same tag, rebuilt) < `patch` < `minor` < `major`.

```yaml
services:
  grafana:
    image: grafana/grafana:11.3.0
    labels:
      mrdna.policy: auto
      mrdna.auto-level: minor           # 11.3.0 → 11.4.x happens by itself; 12.0 asks first
  postgres:
    image: postgres:16.4
    labels:
      mrdna.policy: approve
      mrdna.tag-pattern: '^16\.'        # never offer 17.x
  whoami:
    image: traefik/whoami:latest
    labels:
      mrdna.track: digest               # only "same tag, new build"
  sonarr:
    image: lscr.io/linuxserver/sonarr:4.0.11
    labels:
      mrdna.release-repo: Sonarr/Sonarr # notes from the app, not the docker packaging repo
```

| Label | Values |
|---|---|
| `mrdna.enable` | `false` excludes a container. With `MRDNA_LABEL_ENABLE=true`, only `true` ones are watched |
| `mrdna.policy` | `auto` · `approve` · `notify` · `ignore` |
| `mrdna.auto-level` | `digest` · `patch` · `minor` · `major` |
| `mrdna.track` | `both` (default) · `digest` · `tags` |
| `mrdna.tag-pattern` | regex that candidate tags must match |
| `mrdna.release-repo` | `owner/repo` (GitHub) or a full URL (GitHub/Gitea) |
| `mrdna.cooldown` | `7d`, `3d`, `36h`, `0` |

### How versions are compared

A new tag only counts if it has the same **shape** as the running one: same prefix, same number of
numeric parts, and the same suffix. So `1.27.0-alpine` only moves to `x.y.z-alpine`, `v2.3` only
to `vX.Y`, and linuxserver `4.2.1-ls45` moves through `-lsNN` builds. `latest`, `stable` and
similar tags have no version, so they're tracked by digest only. For a **major** jump, the newest
same-major release is offered alongside it, so you can pick the safe one.

## Discord setup (once, ~5 minutes)

1. <https://discord.com/developers/applications> → **New Application** → name it `Mr-DNA` (upload `web/logo.svg` as a PNG for the avatar).
2. **Bot** → **Reset Token** → copy it into `DISCORD_BOT_TOKEN` on every host. Leave all *Privileged Gateway Intents* off; none are needed.
3. **OAuth2 → URL Generator** → scope `bot`, permissions **View Channel, Send Messages, Embed Links, Read Message History** → open the URL → add the bot to your server.
4. Discord **Settings → Advanced → Developer Mode** on, then right-click the channel → **Copy Channel ID** → `DISCORD_CHANNEL_ID`.
5. Optional: right-click yourself → **Copy User ID** → `DISCORD_ALLOWED_USERS` so only you can approve.

The bot connects **outbound** over Discord's gateway, so nothing is exposed to the internet. Every
host receives every button click; the host name inside each button's ID decides which host acts.

## Updates and rollback in detail

**Compose service, tag bump:** finds the literal `image: <old>` line in the project's compose
files (quotes and comments kept), writes the new tag, runs `docker compose pull` + `up -d --no-deps`
for every service in the project using that image, then waits for health. **Rollback** restores
the original file bytes and runs `up -d --pull never`.
*Images set through variables (`image: app:${TAG}`) are refused with a clear message; edit those by hand.*
The edit shows up as an uncommitted change if your compose folder is a git repo.

**Compose service, digest update:** `pull` + `up -d`. Rollback re-tags the old image ID and runs `up -d --pull never`.

**Plain container:** pulls the image, stops the old container and parks it as `<name>-mrdna-old`,
then creates the new one with the same config, networks, ports and volumes. Settings that only came
from the old image (its Env, Cmd, labels…) are dropped so the new image's defaults apply. On success
the parked container is removed. On failure the new one is removed and the old one renamed back and started.

**Healthy means:** the container's healthcheck reports `healthy` within `MRDNA_HEALTH_TIMEOUT`
(default 3 min), or, if there's no healthcheck, the container stays running with no restarts for
`MRDNA_STABLE_FOR` (default 20 s).

> **Rollback restores images, not data.** If the new version migrates a volume (a newer DB file
> format, for example) and then fails, the old version may not start on the migrated data. Mr-DNA
> reports this as *ROLLBACK ALSO FAILED* with logs. Back up stateful volumes before approving
> major updates. (The e2e test hit exactly this: redis 7.4 → 7.2.)

## Web UI

`http://<host>:8120`. Without `MRDNA_UI_PASSWORD` it's **read-only**, and the Discord buttons
still work. With it set, the whole UI needs basic auth and gets Approve / Retry / Skip buttons,
"Check now", and a **Settings** panel on every container: policy, auto-update level, track, tag regex
and release-notes repo. **Save** stores them in Mr-DNA's database, so they survive restarts and
redeploys and win over labels; the container is re-checked straight away. **Reset to labels**
clears them. Containers with saved settings show a *saved in UI* badge. The `/update/<id>` page shows the full release notes.

## Settings

All settings live in [.env.example](.env.example). The main ones:

| Variable | Default | |
|---|---|---|
| `MRDNA_HOST_NAME` | hostname | unique per host, shown in Discord |
| `MRDNA_SCHEDULE` | `0 4 * * *` | cron; set `TZ` |
| `MRDNA_DEFAULT_POLICY` | `approve` | |
| `MRDNA_DEFAULT_AUTO_LEVEL` | `patch` | for `auto` without a label |
| `MRDNA_HEALTH_TIMEOUT` / `MRDNA_STABLE_FOR` | `3m` / `20s` | |
| `MRDNA_CLEANUP` | `false` | delete the old image after a healthy update |
| `MRDNA_COOLDOWN` | `7d` | how long a new release waits; `0` turns it off |
| `MRDNA_SETTINGS_FILE` | `/data/mrdna-settings.json` | settings backup, re-imported into an empty DB |
| `DISCORD_BOT_TOKEN` / `DISCORD_CHANNEL_ID` | – | both or neither |
| `DISCORD_MENTION` | – | e.g. `<@id>` or `@here`, prepended to failures |
| `DISCORD_ALLOWED_USERS` | anyone | comma-separated user IDs |
| `GITHUB_TOKEN` | – | raises the release-notes API limit from 60 to 5000/h; needs no scopes |
| `MRDNA_UI_PASSWORD` | – | blank = read-only UI; 12+ chars or a bcrypt hash |
| `MRDNA_UI_USERS` | – | extra users `name:pw,name2:$2y$…` (single-quote it in `.env`) |
| `MRDNA_LOGIN_MAX_FAILS` / `_WINDOW` / `_LOCKOUT` | `10` / `15m` / `15m` | per-IP login lockout |
| `MRDNA_TRUSTED_PROXIES` | – | reverse-proxy CIDRs whose `X-Forwarded-For` is believed |
| `MRDNA_TLS_CERT` / `MRDNA_TLS_KEY` | – | serve HTTPS directly (both or neither) |
| `MRDNA_FORGE_HOSTS` | `github.com` | hosts release notes may be fetched from |
| `MRDNA_DISCORD_LOGS` | `true` | include (redacted) log lines in failure alerts |
| `MRDNA_PUBLIC_URL` | – | links from Discord to `/update/<id>` |

## Security

Mr-DNA holds the Docker socket, which is root on the host, so treat its UI like SSH:

* **Set a UI password, as a bcrypt hash** (`mr-dna hash-password`; `MRDNA_UI_USERS` for more
  users). Without one the UI is read-only. Keep `.env` at `chmod 600`, or move secrets to files
  with the `*_FILE` variables (Docker secrets).
  Bad logins lock the client IP out for 15 minutes after 10 tries.
* **Set `DISCORD_ALLOWED_USERS`.** Without it anyone who can see the channel can approve updates.
  Button presses are only accepted from the configured channel.
* **Don't expose it to the internet.** For remote access put it behind a VPN, or a reverse proxy
  with its own auth and `MRDNA_TRUSTED_PROXIES` set, or use `MRDNA_TLS_CERT`/`MRDNA_TLS_KEY`.
* Failure alerts redact obvious secrets (passwords, tokens, keys, URL credentials) from log lines;
  set `MRDNA_DISCORD_LOGS=false` to send no log lines at all.
* Release notes are only fetched from `MRDNA_FORGE_HOSTS`, responses are size-capped.
* The dashboard shows a yellow banner for any of these that isn't set up.
* The image's base layers are pinned by digest and CI rebuilds it weekly for Alpine fixes.

The image is published for **linux/amd64 and linux/arm64** (Raspberry Pi 4/5 with a 64-bit OS,
ARM servers); Docker picks the right one. Mr-DNA compares digests for its own architecture
(`MRDNA_PLATFORM`, default `linux/<arch>`).

## Moving from the named volume (first installs before ./data)

```bash
docker compose down
mkdir -p data
docker run --rm -v mr-dna_mr-dna-data:/from -v "$PWD/data":/to alpine cp -a /from/. /to/
docker compose up -d          # same settings and history, now in ./data
docker volume rm mr-dna_mr-dna-data   # once you're happy
```

## Development

```bash
go test ./...                       # version matching, compose rewrite, source parsing
docker build -t mr-dna:dev .        # vet + tests run inside the build too
tests/smoke.sh mr-dna:dev           # what CI runs against the built image
```

There is no Docker SDK dependency: `docker.go` talks to the Engine API (v1.44, Docker 25+) over the
socket. The other modules are go-containerregistry (registry), discordgo, robfig/cron, and
modernc sqlite (pure Go, so `CGO_ENABLED=0`).
CI runs on Gitea Actions (`.gitea/workflows/ci.yml`): hadolint, shellcheck, compose validation,
build (with `go vet` and the tests), smoke test, then a linux/amd64 + linux/arm64 image is
published as `:latest` and `:<sha>` to `ghcr.io/jasonkuehl/mr-dna` (and the author's Gitea
registry) on `main`, plus a weekly rebuild for base-image fixes. Security problems: see
[SECURITY.md](SECURITY.md).

The mascot is an original design: a smiling double helix with a wrench, standing on a shipping container.

*Mr-DNA is a fan-named hobby project with a Jurassic Park theme. It is not affiliated with, endorsed
by, or sponsored by Universal Pictures, Amblin Entertainment or the Jurassic Park franchise; their
names and characters are their trademarks. No artwork, audio or text from the films is used.*

## License

[MIT](LICENSE). The mascot artwork (`web/logo.svg`) is included under the same license.
