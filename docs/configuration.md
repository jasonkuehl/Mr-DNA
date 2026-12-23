# Configuration

All settings go in `.env` next to `docker-compose.yml`; [.env.example](../.env.example) has
every one with a comment. Durations use Go syntax (`90s`, `3m`, `1h30m`). Cooldowns also accept
days (`7d`, `1d12h`; `0` turns it off; at most `365d`).

- [Basics](#basics) · [Schedule and defaults](#schedule-and-defaults) · [Applying updates](#applying-updates)
- [Discord](#discord) · [Release notes](#release-notes) · [Web UI and login](#web-ui-and-login)
- [Docker connection](#docker-connection) · [Compose file settings](#compose-file-settings) · [Stacks from git](#stacks-from-git) · [Paths](#paths)
- [Container labels](#container-labels) · [Commands](#commands)

Settings marked 🔑 are secrets. Each can also be read from a file with a `_FILE` suffix, e.g.
`DISCORD_BOT_TOKEN_FILE=/run/secrets/discord_token` ([why](security.md#secrets)).

## Basics

| Setting | Default | |
|---|---|---|
| `MRDNA_HOST_NAME` | container hostname | shown in Discord, routes button presses; **unique per host**, no `\|` |
| `TZ` | UTC | time zone for the schedule and the UI |
| `MRDNA_PUBLIC_URL` | – | this host's UI address, for links in Discord (`http://nas:8120`) |

## Schedule and defaults

| Setting | Default | |
|---|---|---|
| `MRDNA_SCHEDULE` | `0 4 * * *` | when to check; 5-field cron in `TZ` |
| `MRDNA_CHECK_ON_START` | `true` | also check about 10 s after start-up |
| – | every 2 min | between checks, containers are re-read from Docker (no registry calls), so new labels, manual updates and new containers show up in the UI and Control |
| `MRDNA_DEFAULT_POLICY` | `approve` | for containers without a `mrdna.policy` label: `auto` · `approve` · `notify` · `ignore` |
| `MRDNA_DEFAULT_AUTO_LEVEL` | `patch` | for `auto` containers without `mrdna.auto-level`: `digest` · `patch` · `minor` · `major` |
| `MRDNA_LABEL_ENABLE` | `false` | `true` = only watch containers labelled `mrdna.enable=true` |
| `MRDNA_COOLDOWN` | `7d` | how long a new version waits before it can apply ([details](how-it-works.md#cooldown-and-digest-pinning)) |
| `MRDNA_COOLDOWN_FROM` | `release` | when the wait starts: `release` = the image's build time (never later than first seen) · `seen` = when Mr-DNA first saw it |
| `MRDNA_TRUSTED_REGISTRIES` | – | registry hosts you run yourself (`git.example.com`, `docker.io` for Docker Hub): their images wait `MRDNA_TRUSTED_COOLDOWN` instead; a label or Settings value still wins ([details](how-it-works.md#shorter-lanes-your-own-registry-and-security-fixes)) |
| `MRDNA_TRUSTED_COOLDOWN` | `0` | the wait for images from trusted registries |
| `MRDNA_SECURITY_LANE` | `false` | `true` = a release whose notes mention a security fix waits `MRDNA_SECURITY_COOLDOWN` and, up to `MRDNA_SECURITY_AUTO_LEVEL`, applies by itself for `approve` and `auto` containers (`notify` and `ignore` are left alone) |
| `MRDNA_SECURITY_MARKERS` | `[security],CVE-,GHSA-` | what marks such a release: any of these in the release notes, case ignored |
| `MRDNA_SECURITY_COOLDOWN` | `0` | the wait for security releases; never longer than the container's own cooldown |
| `MRDNA_SECURITY_AUTO_LEVEL` | `patch` | the biggest security release that applies by itself: `none` · `digest` · `patch` · `minor` · `major` |

## Applying updates

| Setting | Default | |
|---|---|---|
| `MRDNA_HEALTH_TIMEOUT` | `3m` | how long to wait for a healthcheck to report `healthy` |
| `MRDNA_STABLE_FOR` | `20s` | for containers without a healthcheck: running this long without restarts = healthy |
| `MRDNA_CLEANUP` | `false` | remove the old image after a healthy update (keep it `false` if you like quick manual rollbacks) |

## Discord

Leave the token and channel empty to use the web UI only. With
[Mr-DNA Control](fleet.md#discord-one-bot-for-every-host), put these in Control's `control.env`
instead, for one bot and one channel for every host.

| Setting | Default | |
|---|---|---|
| `DISCORD_BOT_TOKEN` 🔑 | – | bot token; set it together with the channel |
| `DISCORD_CHANNEL_ID` | – | the one channel Mr-DNA posts to and accepts buttons from |
| `DISCORD_ALLOWED_USERS` | anyone in the channel | comma-separated user IDs allowed to press buttons. **Set it** |
| `DISCORD_MENTION` | – | put in front of failure alerts: `<@123456789012345678>`, `<@&role-id>`, `@here` |
| `MRDNA_DISCORD_LOGS` | `true` | include the last 20 log lines (secrets redacted) in failure alerts |

## Mr-DNA Control (optional)

Report this host to a [Mr-DNA Control](fleet.md). Without these, the host runs standalone.

| Setting | Default | |
|---|---|---|
| `MRDNA_CONTROL_URL` | – | Control's address, from its **Add host** page; set it together with the token |
| `MRDNA_CONTROL_TOKEN` 🔑 | – | this host's token, shown once by Control |
| `MRDNA_CONTROL_INSECURE` | `false` | `true` allows plain http to a public address (http to private IPs and single-label names is always allowed) |

Control itself runs from the same image with `command: ["control"]`: see
`docker-compose.control.yml`, `control.env.example` and the [guide](fleet.md). It needs
`MRDNA_UI_PASSWORD` or `MRDNA_UI_USERS`. Its database is `MRDNA_CONTROL_DB`, by default
`control.db` in `/data` (a Control set up with 0.2.0 keeps using its `/data/mrdna.db`).

## Release notes

| Setting | Default | |
|---|---|---|
| `GITHUB_TOKEN` 🔑 | – | raises GitHub's limit from 60 to 5,000 requests an hour; a token with **no scopes** is enough |
| `MRDNA_FORGE_HOSTS` | `github.com` | hosts notes may be fetched from; add your Gitea: `github.com,git.example.com` |

## Web UI and login

| Setting | Default | |
|---|---|---|
| `MRDNA_UI_USER` | `admin` | user name for `MRDNA_UI_PASSWORD` |
| `MRDNA_UI_PASSWORD` 🔑 | – | bcrypt hash (from `mr-dna hash-password`, in single quotes) or a password. Empty = read-only UI |
| `MRDNA_UI_USERS` 🔑 | – | more users: `'alice:$2a$12$...,bob:$2a$12$...'` (single quotes) |
| `MRDNA_LOGIN_MAX_FAILS` | `10` | failed logins per IP before a lockout |
| `MRDNA_LOGIN_WINDOW` | `15m` | ... counted within this window |
| `MRDNA_LOGIN_LOCKOUT` | `15m` | how long the IP stays locked out |
| `MRDNA_TRUSTED_PROXIES` | – | reverse-proxy addresses (CIDRs) whose `X-Forwarded-For` is believed |
| `MRDNA_TLS_CERT` / `MRDNA_TLS_KEY` | – | serve HTTPS directly; both or neither; mount the files (e.g. under `./data/tls/`) |

## Docker connection

By default Mr-DNA uses the socket mounted at `/var/run/docker.sock`. To connect differently:

| Setting | |
|---|---|
| `MRDNA_DOCKER_HOST` | `unix:///path/docker.sock` or `tcp://host:port`; wins over everything below |
| `MRDNA_DOCKER_SOCK` | older form: just a socket path |
| `DOCKER_HOST` | read like the Docker CLI does, if set **inside** the container. Don't put it in `.env`: `docker compose` on the host reads `.env` too and would connect there itself |
| `DOCKER_TLS_VERIFY` / `DOCKER_CERT_PATH` | TLS for `tcp://`, with `ca.pem`, `cert.pem`, `key.pem` from the cert folder |
| `MRDNA_PLATFORM` | `linux/<arch>`: which architecture's digests to compare; set it only for unusual setups |

## Compose file settings

These are read by `docker compose` on the host when it starts Mr-DNA, not by Mr-DNA itself.

| Setting | Default | |
|---|---|---|
| `MRDNA_STACKS_DIR` | **required** | folder holding your compose stacks, mounted at the same path |
| `MRDNA_IMAGE` | `ghcr.io/jasonkuehl/mr-dna:latest` | your own registry mirror, or a pinned version (`:0.1.0`, `:0.1`) |
| `DOCKER_SOCK` | `/var/run/docker.sock` | host path of the socket; rootless: `/run/user/<uid>/docker.sock` |
| `MRDNA_PORT` / `MRDNA_BIND` | `8120` / `0.0.0.0` | published port and address (`127.0.0.1` behind a local proxy) |
| `PUID` / `PGID` | `0` / `0` | run as this user instead of root ([layouts](setup.md#2-pick-your-host-layout)) |
| `DOCKER_GID` | – | the socket's group, when `PUID` isn't root on rootful Docker |
| `COMPOSE_FILE` | – | e.g. `docker-compose.yml:docker-compose.socket-proxy.yml` to add the socket proxy |

| File | Purpose |
|---|---|
| `docker-compose.yml` | the service; the same on every host |
| `docker-compose.override.yml` | your host's extras: more stack folders, registry logins (copy the `.example`; gitignored) |
| `docker-compose.socket-proxy.yml` | optional: reach Docker through a socket proxy instead of the socket |

## Stacks from git

Optional: keep git checkouts of your compose files up to date and deploy what changed. Setup,
deploy keys and webhooks: [Stacks from git](git.md).

| Setting | Default | |
|---|---|---|
| `MRDNA_GIT_PULL` | `false` | `git pull --ff-only` the checkouts holding watched compose files before each check |
| `MRDNA_GIT_SSH_KEY` | – | private key for ssh remotes (a read-only deploy key) |
| `MRDNA_GIT_KNOWN_HOSTS` | `known_hosts` in `git/` next to the database | ssh host keys; unknown hosts are added on first use |
| `MRDNA_WEBHOOK_SECRET` 🔑 | – | enables `POST /hooks/git` for push webhooks (on a host or on Control) |

## Paths

You rarely need these.

| Setting | Default | |
|---|---|---|
| `MRDNA_DB` | `/data/mrdna.db` | the database |
| `MRDNA_SETTINGS_FILE` | `mrdna-settings.json` next to the database | backup of UI settings and skipped versions |
| `MRDNA_LISTEN` | `:8080` | address inside the container |

## Container labels

Set these on the containers Mr-DNA watches (in their compose files). The web UI **Settings** panel
can set the same things per container; UI settings win over labels, and **Reset to labels** removes
them.

| Label | Values | |
|---|---|---|
| `mrdna.enable` | `true` · `false` | `false` always excludes. With `MRDNA_LABEL_ENABLE=true`, only `true` is watched |
| `mrdna.policy` | `auto` · `approve` · `notify` · `ignore` | [policies](how-it-works.md#policies) |
| `mrdna.auto-level` | `digest` · `patch` · `minor` · `major` | the biggest update `auto` applies by itself |
| `mrdna.track` | `both` (default) · `digest` · `tags` | which kinds of update to look for |
| `mrdna.tag-pattern` | regex | candidate tags must match, e.g. `'^16\.'` |
| `mrdna.release-repo` | `owner/repo` (GitHub) or a full URL (GitHub or Gitea) | where release notes come from |
| `mrdna.cooldown` | `7d`, `36h`, `0`, ... | this container's cooldown |

## Commands

The image's entry point is `mr-dna`. Besides running the service:

| Command | |
|---|---|
| `mr-dna selfcheck` | check the setup and print ✔ / ! / ✖ lines; exit 1 if anything is broken |
| `mr-dna hash-password` | read a password (no echo) and print its bcrypt hash |
| `mr-dna healthcheck` | used by the image's `HEALTHCHECK` |

Run them in the running container (`docker exec -it mr-dna mr-dna selfcheck`) or from the image
(`docker run --rm -it ghcr.io/jasonkuehl/mr-dna hash-password`).
