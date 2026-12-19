# Changelog

All notable changes to Mr-DNA. Versions follow [semantic versioning](https://semver.org/);
before 1.0, a minor version may change settings or behaviour.

## [0.2.0] - 2026-12-19

### Mr-DNA Control (optional)
- **One page for many hosts.** Run the same image with `command: ["control"]`
  (`docker-compose.control.yml`), add a host, and put the lines it shows into that host's `.env`.
  Fleet page (every host, every open update), a page per host (containers, policies, labels,
  history, logs) and Add host.
- **Hosts report in; Control never connects to them** and has no Docker socket. Check-ins are
  HTTPS with long-poll, so **Check now · Approve · Update now · Skip** reach a host in about a
  second, and the button shows the host's answer.
- **Standalone is unchanged.** Without `MRDNA_CONTROL_URL` a host runs exactly as in 0.1.0, and
  with it the host keeps its labels, schedule, cooldowns, Discord and its own UI.
- Per-host tokens, stored hashed, shown once, rotate or revoke from the host page. Reports carry
  only `mrdna.*` and compose labels, with details redacted. Control requires a login.
- See [docs/fleet.md](docs/fleet.md).

## [0.1.0] - 2026-12-14

First public release. 🧬

Mr-DNA is a self-hosted Docker update manager: a safer replacement for Watchtower. It checks
your containers for new image versions, tells you about them with release notes, and applies
only what you allow, with an automatic rollback if the new container isn't healthy.

### Updates
- **Policies per container**, set with labels or in the web UI: `approve` (ask me, the default),
  `auto` (apply up to a level: digest, patch, minor or major; ask about bigger ones), `notify`
  and `ignore`.
- **Version matching by tag shape**: `1.27.0-alpine` only moves to `x.y.z-alpine`, linuxserver
  `-ls` builds stay `-ls`, and `latest`-style tags get rebuild (digest) updates.
  `mrdna.tag-pattern` keeps a container on one line, e.g. Postgres 16.
- On a major jump, the newest release of your current major is offered next to it.
- **Compose-aware**: edits the literal `image:` line in your compose file (quotes and comments
  kept) and runs `docker compose up -d --no-deps`. Plain `docker run` containers are recreated
  with the same settings.
- **Rollback** if the new container isn't healthy (or keeps restarting) within the timeout: the
  compose file and the old image are put back.

### Supply-chain safety
- **Cooldown** (7 days by default, per container with `mrdna.cooldown`): a new version must have
  been visible that long before it applies, approved or automatic. "Update now" overrides it for
  one update and is logged.
- **Digest pinning**: the exact image you approved is the one deployed, and a tag that is
  re-pushed during the cooldown is noticed.

### Discord and web UI
- Discord bot with buttons: Approve, Update now, Skip version, Approve + auto from now, and
  release notes. Only users in `DISCORD_ALLOWED_USERS` can press them.
- Failure alerts include the container's last log lines, with secrets redacted.
- Web UI: containers and their open updates, history, log, per-container settings and a
  setup check.

### Security
- Login with bcrypt passwords (`mr-dna hash-password`), several users with an audit trail,
  per-IP lockout, CSRF protection, strict security headers and optional HTTPS.
- Secrets can be read from files (`*_FILE`, for Docker secrets).
- Release notes are only fetched from allow-listed hosts.
- Hardened container: read-only filesystem, every capability dropped (one kept only when running
  as root), optional non-root user, optional socket proxy.
- Startup self-check (`mr-dna selfcheck`) that explains Docker access, compose file and
  permission problems with the fix.

### Platforms
- Images for linux/amd64 and linux/arm64. Works with rootful and rootless Docker, a local
  socket, a socket proxy or a remote daemon over TLS.
