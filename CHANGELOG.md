# Changelog

All notable changes to Mr-DNA. Versions follow [semantic versioning](https://semver.org/);
before 1.0, a minor version may change settings or behaviour.

**From 0.2.1 on, every merged pull request is its own release** (a patch version unless the
PR title says `#minor` or `#major`). Its notes are on the
[releases page](https://github.com/jasonkuehl/Mr-DNA/releases): the PR's description, or a
section here when a PR adds one for its version.

## [0.10.0] - 2026-12-22

### Added

- **Trusted registries.** `MRDNA_TRUSTED_REGISTRIES` names registry hosts you run yourself; their
  images wait `MRDNA_TRUSTED_COOLDOWN` (default `0`) instead of `MRDNA_COOLDOWN`. A
  `mrdna.cooldown` label or a Settings value still wins; the Settings panel shows the source as
  *trusted registry*.
- **Security lane** (`MRDNA_SECURITY_LANE=true`). A release whose notes contain one of
  `MRDNA_SECURITY_MARKERS` (default `[security],CVE-,GHSA-`) is marked 🛡️ everywhere, waits
  `MRDNA_SECURITY_COOLDOWN` (default `0`, never longer than the container's own cooldown) and, up
  to `MRDNA_SECURITY_AUTO_LEVEL` (default `patch`), applies by itself once that wait is over, for
  `approve` containers too. `notify` and `ignore` are left alone. Both lanes are off until set.
  Control shows the mark too (new `security` field in the host report).

## [0.3.0] - 2026-12-21

### Changed

- **The cooldown counts from the version's release**, the build time recorded in the image, not
  from when Mr-DNA first saw it. A version released 10 days ago applies as soon as it's found;
  one built an hour ago still waits the full cooldown. A build time later than "first seen", or
  a placeholder like 1970, falls back to first seen. `MRDNA_COOLDOWN_FROM=seen` keeps the old
  behaviour. Updates already open pick up their release time at the next check.
- **`notify` no longer means "no buttons"**: it still never applies anything by itself, but
  **Update** (or Approve) in the web UI, Control and Discord now applies it when you press it.

### Added

- **Mr-DNA updates itself.** Its own container no longer has to be `notify`: a short-lived helper
  container from the new image does the swap, health check and rollback, and the new Mr-DNA
  records the result when it starts. `tests/self-update-e2e.sh` tests it against real Docker.

### Fixed

- Updating Control (or anything sharing Mr-DNA's image in the same compose project) recreated
  the Mr-DNA agent too, from inside the agent: compose was killed halfway and left the agent
  stopped, as a `<id>_mr-dna` container in "Created" state. That now goes through the helper.
- A half-made `<id>_name` container left by an interrupted compose run no longer makes the next
  update of that service wait for it and fail.

## [0.2.1] - 2026-12-21

### Changed
- **Containers are re-read every 2 minutes** between checks (from Docker only, no registry calls),
  so new labels, manual updates and new containers show up in the UI and in Control without
  pressing Check now.
- **Setup check:** a stack only has to be writable when one of its `auto`/`approve` containers can
  get a new version tag. Rebuild (digest) updates, such as `:latest`, don't edit compose files, so
  read-only stacks no longer show an error for them. The message names the containers affected and
  explains read-only mounts and rootless Docker.
- **"unable to open database file"** now says who owns the data folder and who Mr-DNA runs as.

### Added
- **Automatic releases:** every merged pull request is tagged with the next version and released.

### Fixed
- **Updates for removed containers are closed.** When a container is deleted (or stops being
  watched), its open updates now close within a few minutes instead of staying in Open updates
  (and in Control) forever. Stopped containers keep theirs.
- **Control's database is `control.db`**, as documented (`MRDNA_CONTROL_DB` to choose another). In
  0.2.0 it was `mrdna.db`; a Control that already has hosts there keeps using it.
- **Docs:** rootless Docker needs **no** `PUID`/`PGID` (the old advice made Mr-DNA unable to reach
  the socket). The Control guide is now complete step-by-step: choosing an address hosts accept,
  where the host lines go, reverse proxies and `MRDNA_TRUSTED_PROXIES`, the first-week cooldown,
  and a troubleshooting table.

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
