# Compose examples

Copy-paste examples for the most common setups. Each one shows the compose file, then what Mr-DNA
does when a new version comes out.

- [Part 1](#part-1-labels-on-your-containers) covers your own containers: the labels that tell
  Mr-DNA what to do with each one.
- [Part 2](#part-2-running-mr-dna-itself) covers Mr-DNA's own `.env` and compose file for
  different hosts.

![Policy at a glance: approve asks about everything; auto applies updates up to its level and asks about bigger ones; notify only tells you; ignore isn't checked](img/policies.svg)

**How to read the tables**

| Symbol | Meaning |
|---|---|
| ✅ | applies by itself once the [cooldown](how-it-works.md#cooldown-and-digest-pinning) is over (7 days by default) |
| 💬 | asks you: Approve / Skip buttons in Discord and the web UI |
| 📣 | tells you, with no buttons. You update it yourself |
| 🚫 | never offered |

Labels go under each service's `labels:`. Quote the values (`"0"`, `"true"`), because compose
wants strings there. A setting changed in the web UI's **Settings** panel overrides the label.

## Pick by goal

| I want... | Labels | Example |
|---|---|---|
| to approve every update myself | none (the default) | [1](#1-ask-me-about-everything-the-default) |
| bug fixes to apply on their own | `mrdna.policy: auto` | [2](#2-bug-fixes-on-their-own) |
| new features to apply on their own as well | `mrdna.policy: auto` + `mrdna.auto-level: minor` | [3](#3-new-features-too-but-ask-before-a-major) |
| to stay on one major version | `mrdna.tag-pattern: '^16\.'` | [4](#4-stay-on-one-major-version) |
| just a heads-up | `mrdna.policy: notify` | [5](#5-just-tell-me) |
| Mr-DNA to leave it alone | `mrdna.policy: ignore` | [6](#6-leave-it-alone) |
| `:latest` to stay current | `mrdna.track: digest` | [7](#7-latest-and-other-floating-tags) |
| new versions only, ignoring rebuilds | `mrdna.track: tags` | [8](#8-new-versions-only-ignore-rebuilds) |
| release notes from the right place | `mrdna.release-repo: owner/repo` | [10](#10-release-notes-from-the-right-place) |
| a shorter or longer wait | `mrdna.cooldown: "0"` / `"14d"` | [11](#11-a-different-cooldown-per-container) |
| Mr-DNA to watch only what I label | `MRDNA_LABEL_ENABLE=true` + `mrdna.enable: "true"` | [13](#13-opt-in-only-watch-what-i-label) |

---

## Part 1: labels on your containers

### 1. Ask me about everything (the default)

No labels needed. Every container that has no labels gets `approve`.

```yaml
services:
  gitea:
    image: gitea/gitea:1.22.3
```

| New version | Mr-DNA |
|---|---|
| `1.22.3`, rebuilt (same tag, new digest) | 💬 asks |
| `1.22.6` (patch) | 💬 asks |
| `1.23.1` (minor) | 💬 asks |
| `2.0.0` (major) | 💬 asks, **and** offers `1.23.x` next to it so you can take the safe step first |

When several new versions exist at once, you get the newest one (plus the safe step on a major
jump), not one message per version.

### 2. Bug fixes on their own

`auto` applies updates up to its level, which is `patch` by default. It asks about anything
bigger.

```yaml
services:
  uptime-kuma:
    image: louislam/uptime-kuma:1.23.13
    labels:
      mrdna.policy: auto          # auto-level defaults to patch
```

| New version | Mr-DNA |
|---|---|
| `1.23.13`, rebuilt | ✅ applies |
| `1.23.16` (patch) | ✅ applies |
| `1.24.0` (minor) | 💬 asks |
| `2.0.0` (major) | 💬 asks |

If `1.23.16` and `2.0.0` are both out, it applies `1.23.16` **and** asks you about `2.0.0`.

### 3. New features too, but ask before a major

```yaml
services:
  grafana:
    image: grafana/grafana:11.3.0
    labels:
      mrdna.policy: auto
      mrdna.auto-level: minor
```

| New version | Mr-DNA |
|---|---|
| `11.3.1` (patch) | ✅ applies |
| `11.4.0` (minor) | ✅ applies |
| `12.0.0` (major) | 💬 asks |

`mrdna.auto-level: major` applies everything by itself. Only use it on containers you could
rebuild from scratch without worrying.

### 4. Stay on one major version

Databases are the classic case: a new major version usually needs a manual migration.
`mrdna.tag-pattern` is a regular expression that candidate tags must match.

```yaml
services:
  db:
    image: postgres:16.4
    labels:
      mrdna.policy: auto
      mrdna.auto-level: minor     # see the note below
      mrdna.tag-pattern: '^16\.'  # single quotes, so the backslash survives
```

| New version | Mr-DNA |
|---|---|
| `16.4`, rebuilt | ✅ applies |
| `16.6` | ✅ applies |
| `17.2` | 🚫 never offered |

> **Two-number tags:** with a tag like `16.4`, the second number is the *minor* part, so
> `16.4 → 16.6` counts as a minor update. With `auto-level: patch`, that container would only
> get rebuilds automatically and would ask about `16.6`.

### 5. Just tell me

```yaml
services:
  home-assistant:
    image: ghcr.io/home-assistant/home-assistant:2024.11.3
    labels:
      mrdna.policy: notify
```

| New version | Mr-DNA |
|---|---|
| anything | 📣 posts it with release notes, with no buttons. You update it yourself |

Mr-DNA's own container always behaves like this: it never replaces itself.

### 6. Leave it alone

```yaml
services:
  my-app:
    build: .                      # built locally: there's no registry to check
    image: my-app:dev
    labels:
      mrdna.policy: ignore
```

| New version | Mr-DNA |
|---|---|
| anything | 🚫 not checked. The web UI shows it as skipped ("policy: ignore") |

Locally built images that were never pushed are skipped automatically ("tag not found in the
registry"). `ignore` just makes that explicit and keeps the dashboard tidy.

### 7. `:latest` and other floating tags

A tag with no version number in it (`latest`, `stable`, `lts`) can only get rebuild updates: a new
image pushed under the same tag.

```yaml
services:
  whoami:
    image: traefik/whoami:latest
    labels:
      mrdna.policy: auto
      mrdna.track: digest         # optional here; it's what happens anyway
```

| New version | Mr-DNA |
|---|---|
| `latest` pushed again (new digest) | ✅ applies |
| `v1.11.0` released | 🚫 never offered: you're on `latest`, not on a version |

`mrdna.track: digest` also works on versioned tags, to get the image author's rebuilds of
**your** version (security patches in the base image) but never a version change.

### 8. New versions only, ignore rebuilds

```yaml
services:
  vaultwarden:
    image: vaultwarden/server:1.32.5
    labels:
      mrdna.track: tags
```

| New version | Mr-DNA |
|---|---|
| `1.32.5`, rebuilt | 🚫 never offered |
| `1.32.7` | 💬 asks |
| `1.33.0` | 💬 asks |

### 9. Variants stay variants

You don't need a label for this: Mr-DNA only compares tags of the **same shape**, so an `-alpine`
image stays `-alpine`, and a linuxserver `-ls` image stays `-ls`.

```yaml
services:
  web:
    image: nginx:1.27.0-alpine
  sonarr:
    image: lscr.io/linuxserver/sonarr:4.0.11-ls262
```

| Running | Offered | Never offered |
|---|---|---|
| `nginx:1.27.0-alpine` | `1.27.3-alpine`, `1.28.0-alpine` | `1.28.0`, `1.28.0-bookworm`, `alpine` |
| `sonarr:4.0.11-ls262` | `4.0.11-ls263` (a patch), `4.0.12-ls264` | `4.0.12`, `latest`, `develop` |

### 10. Release notes from the right place

Mr-DNA finds the notes from the image's `org.opencontainers.image.source` label, or from a built-in
list for popular official images. Point it at the right project when an image is a repackage:

```yaml
services:
  sonarr:
    image: lscr.io/linuxserver/sonarr:4.0.11-ls262
    labels:
      mrdna.release-repo: Sonarr/Sonarr          # GitHub owner/repo

  my-tool:
    image: git.example.com/me/my-tool:2.1.0
    labels:
      mrdna.release-repo: https://git.example.com/me/my-tool   # Gitea, full URL
```

A full URL only works if its host is in `MRDNA_FORGE_HOSTS` (e.g.
`MRDNA_FORGE_HOSTS=github.com,git.example.com`). The list stops a hostile image from pointing
Mr-DNA at your internal network.

### 11. A different cooldown per container

Every update waits for the cooldown (`MRDNA_COOLDOWN`, 7 days by default) after Mr-DNA first sees
it, so a bad or hijacked release has time to be noticed and pulled. Change it per container:

```yaml
services:
  my-api:
    image: git.example.com/me/my-api:3.4.1
    labels:
      mrdna.policy: auto
      mrdna.cooldown: "0"         # my own image: apply as soon as it's seen

  nextcloud:
    image: nextcloud:30.0.2
    labels:
      mrdna.cooldown: "14d"       # wait longer for the risky one
```

| Day | `my-api` (`"0"`) | `nextcloud` (`"14d"`) |
|---|---|---|
| 0: new version seen | ✅ applies during that same check | 💬 asks. If you approve, the update is queued |
| 7 | | still waiting |
| 14 | | ✅ the queued update applies |

**⚡ Update now** in Discord or the web UI skips the wait for one update. It's logged as a
cooldown override.

### 12. A whole stack, mixed policies

Each service gets its own policy. Mr-DNA updates one service at a time (`up -d --no-deps`), so the
database isn't restarted when the app is updated.

```yaml
services:
  app:
    image: ghcr.io/example/app:2.8.1
    labels:
      mrdna.policy: auto
      mrdna.auto-level: minor
      mrdna.release-repo: example/app
    depends_on: [db, cache]

  db:
    image: postgres:16.4
    labels:
      mrdna.tag-pattern: '^16\.'  # approve (default), and only 16.x

  cache:
    image: redis:7.4.1-alpine
    labels:
      mrdna.policy: auto          # patch level
```

| Service | `x.y.Z` patch | `x.Y.0` minor | `X.0.0` major |
|---|---|---|---|
| `app` | ✅ | ✅ | 💬 |
| `db` | 💬 | 💬 | 🚫 |
| `cache` | ✅ | 💬 | 💬 |

### 13. Opt-in: only watch what I label

By default Mr-DNA watches every container on the host. To flip that, so it watches nothing unless
told to:

```ini
# Mr-DNA's .env
MRDNA_LABEL_ENABLE=true
```

```yaml
services:
  jellyfin:
    image: jellyfin/jellyfin:10.10.3
    labels:
      mrdna.enable: "true"        # watched
      mrdna.policy: auto

  plex:
    image: plexinc/pms-docker:1.41.2.9200-c6bbc1b53
    # no label: not watched while MRDNA_LABEL_ENABLE=true
```

`mrdna.enable: "false"` always excludes a container, whether or not opt-in mode is on.

### 14. Containers started with `docker run`

The same labels work on plain containers. Mr-DNA recreates them with the same settings, the way
Watchtower did.

```sh
docker run -d --name whoami \
  --label mrdna.policy=auto \
  --label mrdna.auto-level=minor \
  -p 8081:80 traefik/whoami:v1.10.3
```

### 15. Add a healthcheck so rollback can tell

After an update, Mr-DNA waits for the new container to be healthy. If it isn't, Mr-DNA rolls back.
With no healthcheck, "healthy" only means "still running, with no restarts, after 20 seconds".

```yaml
services:
  web:
    image: nginx:1.27.0-alpine
    labels:
      mrdna.policy: auto
    healthcheck:
      test: ["CMD", "wget", "-q", "--spider", "http://127.0.0.1/"]
      interval: 15s
      timeout: 5s
      retries: 3
```

| After the update | Without a healthcheck | With one |
|---|---|---|
| crashes on start | rolled back ✅ | rolled back ✅ |
| runs but serves errors | kept ❌ | rolled back ✅ |
| needs 2 minutes to start up | kept ✅ | waits up to `MRDNA_HEALTH_TIMEOUT` (3m) ✅ |

### 16. Avoid: a tag from a variable

```yaml
services:
  app:
    image: ghcr.io/example/app:${APP_TAG}   # ⚠
```

Mr-DNA edits the literal `image:` line, so it can't change a tag that comes from a variable. A
version update fails with "no literal `image: …` line … (set via a variable?)". Rebuild updates
still work, because they don't touch the file. Either write the tag out in full, or add
`mrdna.track: digest` so Mr-DNA doesn't offer version updates it can't apply.

---

## Part 2: running Mr-DNA itself

`docker-compose.yml` is the same on every host. Each setup below only changes `.env`, or adds a
`docker-compose.override.yml` next to it (copy it from `docker-compose.override.example.yml`;
`docker compose` merges it in automatically).

### A. The basic install

```ini
# .env
MRDNA_HOST_NAME=docker-host-1
MRDNA_STACKS_DIR=/opt/stacks                 # where your compose folders live
TZ=America/New_York
MRDNA_UI_PASSWORD='$2a$12$...'               # from: docker run --rm -it ghcr.io/jasonkuehl/mr-dna hash-password
DISCORD_BOT_TOKEN=<bot token>
DISCORD_CHANNEL_ID=<channel ID>
DISCORD_ALLOWED_USERS=<your user ID>
MRDNA_PUBLIC_URL=http://docker-host-1:8120
```

```sh
chmod 600 .env
docker compose up -d
docker exec mr-dna mr-dna selfcheck
```

```
/opt/stacks/
├── mr-dna/           ← docker-compose.yml + .env + data/
├── grafana/          ← docker-compose.yml   (labels from part 1)
└── media/            ← docker-compose.yml
```

Mr-DNA mounts `/opt/stacks` at the **same path** inside its container, so the paths that compose
recorded on each container still work.

### B. Stacks in more than one folder

```yaml
# docker-compose.override.yml
services:
  mr-dna:
    volumes:
      - /mnt/data:/mnt/data        # same path on both sides
      - /srv/apps:/srv/apps
```

The self-check lists every stack folder it can't see or can't write to.

### C. Private registries

Run `docker login` on the host, then hand Mr-DNA the credentials read-only:

```yaml
# docker-compose.override.yml
services:
  mr-dna:
    volumes:
      - ${HOME}/.docker/config.json:/config/docker/config.json:ro
```

### D. Rootless Docker

```ini
# .env: <uid> is the user that runs the Docker daemon (`id -u docker-runner`, for example).
# No PUID/PGID: root in the container is already that user, not real root.
DOCKER_SOCK=/run/user/1001/docker.sock
```

`./data` and any compose file Mr-DNA should edit must be writable by that user. Rebuild (digest)
updates work with read-only compose files; [Setup → Rootless Docker](setup.md#rootless-docker)
explains the rest.

### E. Rootful Docker, no capabilities at all

By default Mr-DNA runs as root with one capability, so it can edit compose files that other users
own. If one user owns all your stacks, run Mr-DNA as that user instead:

```ini
# .env
PUID=1000                          # owner of the stacks
PGID=1000
DOCKER_GID=999                     # stat -c %g /var/run/docker.sock
```

```sh
sudo chown -R 1000:1000 data
docker compose up -d
```

### F. Through a socket proxy

Mr-DNA gets no Docker socket at all, only the API calls that updating needs.

```ini
# .env
COMPOSE_FILE=docker-compose.yml:docker-compose.socket-proxy.yml
# with an override file too:
# COMPOSE_FILE=docker-compose.yml:docker-compose.socket-proxy.yml:docker-compose.override.yml
```

```
 Mr-DNA ──tcp:2375──▶ socket-proxy ──▶ /var/run/docker.sock
          (no exec, build, swarm, secrets, system or plugin calls)
```

`COMPOSE_FILE` replaces the automatic override lookup, so list your override file there if you
have one. Never put `DOCKER_HOST` in `.env`: compose on the host reads that file too. Use
`MRDNA_DOCKER_HOST`.

### G. Behind a reverse proxy

```ini
# .env
MRDNA_BIND=127.0.0.1               # only the proxy on this host can reach it
MRDNA_TRUSTED_PROXIES=172.18.0.1/32
MRDNA_PUBLIC_URL=https://mr-dna.example.com
```

`MRDNA_TRUSTED_PROXIES` is the address Mr-DNA sees the proxy connect from. With a `127.0.0.1` bind,
that's the Docker network's gateway (`docker network inspect mr-dna_default`). Only that address
is believed when it sends `X-Forwarded-For`, so login lockouts hit the real client and not the
proxy.

### H. Pin Mr-DNA's own version

Mr-DNA never updates itself, but it tells you (📣) when a newer version is out.

```ini
# .env
MRDNA_IMAGE=ghcr.io/jasonkuehl/mr-dna:0.1.0   # exactly this release
# MRDNA_IMAGE=ghcr.io/jasonkuehl/mr-dna:0.1   # the newest 0.1.x
# or your own mirror:
# MRDNA_IMAGE=registry.example.com/mirror/mr-dna:latest
```

### I. Secrets in files instead of `.env`

Every secret has a `_FILE` variant:

```yaml
# docker-compose.override.yml
services:
  mr-dna:
    environment:
      DISCORD_BOT_TOKEN_FILE: /run/secrets/discord_token
      MRDNA_UI_PASSWORD_FILE: /run/secrets/ui_password
    secrets: [discord_token, ui_password]

secrets:
  discord_token:
    file: ./secrets/discord_token.txt
  ui_password:
    file: ./secrets/ui_password.txt      # holds the bcrypt hash
```

Leave the plain variables out of `.env`: setting both a variable and its `_FILE` is an error.

---

Next: [How it works](how-it-works.md) explains why each example behaves the way it does.
[Configuration](configuration.md) lists every setting and label.
