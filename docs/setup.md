# Setup

Allow about 15 minutes per host, plus about 5 minutes once for the Discord bot.

**You need:** Docker 25 or newer with the compose plugin, on linux/amd64 or linux/arm64
(a Raspberry Pi 4 or 5 with a 64-bit OS works).

- [1. Install](#1-install)
- [2. Pick your host layout](#2-pick-your-host-layout)
- [3. Create the Discord bot (once)](#3-create-the-discord-bot-once)
- [4. Start and run the self-check](#4-start-and-run-the-self-check)
- [5. Tell Mr-DNA what to do per container](#5-tell-mr-dna-what-to-do-per-container)
- [More hosts](#more-hosts) · [Private registries](#private-registries) · [Backups](#backups-and-restore) · [Upgrading Mr-DNA](#upgrading-mr-dna)

## 1. Install

```bash
git clone https://github.com/jasonkuehl/Mr-DNA.git && cd Mr-DNA
cp .env.example .env
chmod 600 .env                 # it will hold secrets
```

Make a password hash for the web UI. Type the password twice; nothing is echoed:

```bash
docker run --rm -it ghcr.io/jasonkuehl/mr-dna hash-password
```

Open `.env` and set at least these:

| Setting | Example | Why |
|---|---|---|
| `MRDNA_HOST_NAME` | `nas` | shown in Discord; must be unique per host |
| `MRDNA_STACKS_DIR` | `/opt/stacks` | the folder that holds your compose stacks (see below) |
| `MRDNA_UI_PASSWORD` | `'$2a$12$...'` | the hash, **in single quotes** (compose would expand the `$` signs otherwise) |
| `MRDNA_PUBLIC_URL` | `http://nas:8120` | links from Discord to this host's UI |
| `TZ` | `Europe/Berlin` | the schedule runs in this time zone |

> **Why `MRDNA_STACKS_DIR` matters.** To update a compose service, Mr-DNA edits its compose file and
> runs `docker compose` itself. Compose records the *host* path of each project, so the folder must
> appear inside the container at exactly the same path. `docker-compose.yml` mounts it 1:1 for you.
> Stacks somewhere else go in `docker-compose.override.yml` (copy
> `docker-compose.override.example.yml`).

## 2. Pick your host layout

`docker-compose.yml` is the same on every host; only `.env` changes.

Find the row that matches your host:

| Layout | `.env` |
|---|---|
| **Rootful, simplest** | nothing extra. Runs as root with every capability dropped except `DAC_OVERRIDE`, so it can edit compose files owned by other users |
| **Rootful, no capabilities** | `PUID` and `PGID` = owner of the stacks, `DOCKER_GID` = `stat -c %g /var/run/docker.sock`, then `sudo chown -R $PUID:$PGID data` |
| **Rootless Docker** | `DOCKER_SOCK=/run/user/<uid>/docker.sock`, where `<uid>` is the user that runs the Docker daemon. **Leave `PUID`/`PGID` unset**: root in the container *is* that user (not real root). See [Rootless Docker](#rootless-docker) below |
| **Socket proxy** | `COMPOSE_FILE=docker-compose.yml:docker-compose.socket-proxy.yml`. Mr-DNA then reaches Docker over TCP through [linuxserver/socket-proxy](https://github.com/linuxserver/docker-socket-proxy) and never mounts the socket. Add `:docker-compose.override.yml` at the end if you use one |

Other connection options (a remote daemon over TLS, a different port or bind address) are in
[Configuration → Docker connection](configuration.md#docker-connection).

### Rootless Docker

With rootless Docker, the daemon runs as an ordinary user (for example `docker-runner`), and so does
everything in its containers. Root in a container is that user on the host. Two things follow:

- **`./data` must be writable by the daemon's user.** Let Docker create it on the first start, or
  `chown` it to that user. A folder you made as your own login user won't work: Mr-DNA stops with
  `unable to open database file` and tells you who owns the folder.
- **Your compose files are read-only to Mr-DNA unless the daemon's user can write them.** Files
  that belong to your login user show up inside the container as owned by uid 65534. Mr-DNA can still
  apply *rebuild* updates (a new build of the same tag, such as `:latest`): those never edit a file.
  *Version* updates (`1.27` → `1.31`) edit the `image:` line, so for those, give the files to the
  daemon's user (or make them group-writable for its group), or give those containers
  `mrdna.policy: notify`. The setup check names every container affected.

If your compose files are in git, remember that a version update edits them on the host: commit
the change, or keep version-tagged containers on `notify`.

## 3. Create the Discord bot (once)

One bot and one channel serve all your hosts.

1. Open <https://discord.com/developers/applications> → **New Application** → name it `Mr-DNA`.
   For the avatar, export `web/logo.svg` as a PNG.
2. **Bot** → **Reset Token** → copy it into `DISCORD_BOT_TOKEN` (on every host). Leave all
   *Privileged Gateway Intents* off; Mr-DNA needs none.
3. **OAuth2 → URL Generator** → scope `bot`, permissions **View Channel, Send Messages, Embed Links,
   Read Message History** → open the URL → add the bot to your server.
4. In Discord: **Settings → Advanced → Developer Mode** on. Right-click the channel → **Copy
   Channel ID** → `DISCORD_CHANNEL_ID`.
5. Right-click yourself → **Copy User ID** → `DISCORD_ALLOWED_USERS`. Only these users can press
   the buttons. **Don't skip this one**; see [Security](security.md#discord).

Optional: `DISCORD_MENTION=<@your-user-id>` pings you on failures.

The bot connects **outbound** to Discord, so nothing on your network is exposed. Skip this whole
step if you only want the web UI.

## 4. Start and run the self-check

```bash
docker compose up -d
docker exec mr-dna mr-dna selfcheck
```

```text
✔ Docker 29.1.2 (API 1.52) at unix:///var/run/docker.sock
✔ docker compose 2.40.0
✔ 4 compose stack(s) visible and editable
```

Every ✖ or ! line says what to change. The same list appears in the **Setup check** box on the
dashboard and in the log, and is refreshed after every check.
[Troubleshooting](troubleshooting.md) explains each message.

Then open `http://<host>:8120`, log in, and press **Check now** for a first check. Without it, the
first check runs about 10 seconds after start-up.

## 5. Tell Mr-DNA what to do per container

By default every container gets the `approve` policy: every update is posted and waits for you.
Change it per container with labels in your compose files, or with the **Settings** panel in the
web UI (UI settings win over labels):

```yaml
services:
  grafana:
    image: grafana/grafana:11.3.0
    labels:
      mrdna.policy: auto
      mrdna.auto-level: minor        # 11.3 → 11.4 applies by itself; 12.0 asks first
  postgres:
    image: postgres:16.4
    labels:
      mrdna.tag-pattern: '^16\.'     # never offer 17.x
  whoami:
    image: traefik/whoami:latest
    labels:
      mrdna.track: digest            # only "same tag, new build"
```

[Compose examples](examples.md) shows every option with a table of what happens;
[How it works → Policies](how-it-works.md#policies) explains the options;
[Configuration → Labels](configuration.md#container-labels) lists them all.

## More hosts

Repeat steps 1, 2 and 4 on every Docker host with a **different `MRDNA_HOST_NAME`** and the same
Discord token and channel. Each host has its own web UI. In Discord, every message is tagged with
its host, and a button press is only acted on by the host named in it.

For one page over all of them, add [Mr-DNA Control](fleet.md) (optional). Each host still needs
its own Mr-DNA from the steps above: Control only shows what they report.

## Private registries

After `docker login` on the host, mount its credentials read-only in `docker-compose.override.yml`:

```yaml
services:
  mr-dna:
    volumes:
      - ${HOME}/.docker/config.json:/config/docker/config.json:ro
```

## Backups and restore

Everything Mr-DNA knows lives in `./data` next to `docker-compose.yml`:

| File | Holds |
|---|---|
| `mrdna.db` | updates, history, approvals, events |
| `mrdna-settings.json` | per-container settings saved in the UI, and skipped versions |

Back up the folder. If the database is ever lost, Mr-DNA re-imports `mrdna-settings.json` on
start-up ("restored N container settings" in the log), so your policies survive even then.

## Upgrading Mr-DNA

Mr-DNA watches its own container like any other (the example compose file gives it `notify`):
press **Update** on its update and it upgrades itself through a short-lived helper container
([how](how-it-works.md#updating-mr-dna-itself)). Or by hand:

```bash
docker compose pull && docker compose up -d
```

To pin a version, set `MRDNA_IMAGE=ghcr.io/jasonkuehl/mr-dna:0.2.0` in `.env` (or `:0.2` for the
newest 0.2.x). Mr-DNA still tells you when a newer version is out. Releases and their notes are
on the [releases page](https://github.com/jasonkuehl/Mr-DNA/releases): every merged change is
a release, usually a patch version. [CHANGELOG.md](../CHANGELOG.md) has the history up to 0.2.1.

<details><summary>Upgrading an early install that used a named volume</summary>

```bash
docker compose down
mkdir -p data
docker run --rm -v mr-dna_mr-dna-data:/from -v "$PWD/data":/to alpine cp -a /from/. /to/
docker compose up -d                   # same settings and history, now in ./data
docker volume rm mr-dna_mr-dna-data    # once you're happy
```

</details>
