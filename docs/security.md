# Security

Mr-DNA controls Docker, and controlling Docker is the same as being root on the host. This page
explains who can make Mr-DNA do things, how each way in is protected, and what's left for you to
set. To report a vulnerability, see [SECURITY.md](../SECURITY.md).

- [Checklist](#checklist)
- [What Mr-DNA can and can't do](#what-mr-dna-can-and-cant-do)
- [Web UI](#web-ui) · [Discord](#discord) · [Secrets](#secrets) · [Docker access](#docker-access)
- [Supply chain](#supply-chain) · [Release notes fetching](#release-notes-fetching) · [Network exposure](#network-exposure)
- [Limits: what Mr-DNA doesn't protect against](#limits)

## Checklist

The dashboard's **Setup check** box and `docker exec mr-dna mr-dna selfcheck` flag every item
marked 🔎.

**Do these:**

- [ ] 🔎 Web UI login set, with a **bcrypt hash**, not a plain password: `mr-dna hash-password`
- [ ] 🔎 `DISCORD_ALLOWED_USERS` set to your own Discord user ID(s)
- [ ] `.env` is `chmod 600`, or the secrets are in files (`*_FILE`)
- [ ] Port 8120 is reachable from your LAN or VPN only, never from the internet

**Worth doing:**

- [ ] 🔎 HTTPS: `MRDNA_TLS_CERT`/`MRDNA_TLS_KEY`, or a reverse proxy with `MRDNA_TRUSTED_PROXIES`
- [ ] Keep the 7-day cooldown on, and read the release notes before approving
- [ ] Use the [socket proxy](setup.md#2-pick-your-host-layout), or (rootful Docker) `PUID` so Mr-DNA runs without capabilities; rootless Docker is already unprivileged
- [ ] Back up stateful volumes before approving major updates ([why](how-it-works.md#rollback))

## What Mr-DNA can and can't do

![Who can steer Mr-DNA: web UI users pass the login, Discord users pass the allowlist, and image publishers pass the cooldown and digest pinning, before reaching the hardened Mr-DNA container, which controls Docker (root on the host) and reads registries and allowlisted release-note sites](img/security.svg)

**What people can do through Mr-DNA.** Web UI users and allowed Discord users can:
- accept or refuse **versions Mr-DNA offered**, all from the repositories of images you already run;
- apply an update before its cooldown ends (**Update now**, recorded with their name);
- change a container's policy settings (policy, auto level, tag filter, cooldown, release-notes repo).

They **can't** point a container at a different image, run commands, or start new containers.
Everything they do is recorded with their name (`web:<user>` or the Discord user).

**What Mr-DNA itself can do:** anything Docker can, because it holds the Docker socket (or a
proxy to it). The protections below limit who can steer it, and what reaches it.

## Web UI

| Protection | Detail |
|---|---|
| Login | HTTP basic auth on everything except `/healthz`. Several users with `MRDNA_UI_USERS` |
| Hashed passwords | bcrypt hashes (`mr-dna hash-password`). Plain passwords still work, but are compared in constant time and flagged by the setup check |
| No login = read-only | without any user set, the UI shows state but refuses every change |
| Lockout | 10 failed logins from one IP within 15 minutes lock that IP out for 15 minutes (HTTP 429), even with the right password. All three numbers are settings |
| Real client IPs | `X-Forwarded-For` is only believed from `MRDNA_TRUSTED_PROXIES`, so lockouts can't be dodged by faking it |
| CSRF | every change needs a custom `X-MrDNA` header, which other sites can't send |
| Browser hardening | strict Content-Security-Policy, no framing, `nosniff`; HSTS when served over HTTPS |
| No cached copies | `Cache-Control: no-store` on every page and API answer behind the login, so a shared browser keeps nothing |
| HTTPS | `MRDNA_TLS_CERT` + `MRDNA_TLS_KEY` (TLS 1.2+), or terminate TLS at a reverse proxy |
| Server limits | header, read, write and idle timeouts; 64 KB header cap |

Basic auth sends the password with every request. Over plain HTTP anyone on the network path can
read it, which is why the setup check asks for HTTPS. For two-factor login, put an SSO proxy
(Authelia, Authentik, ...) in front; Mr-DNA's own login still applies behind it.

## Discord

| Protection | Detail |
|---|---|
| Outbound only | the bot connects out to Discord's gateway; no port is opened, no webhook URL exists |
| User allowlist | `DISCORD_ALLOWED_USERS`: only these user IDs can press buttons that change something. **Empty means anyone who can see the channel**: Mr-DNA warns at start-up and on the dashboard. **Notes** is open to everyone; it only shows text |
| Channel check | button presses from any channel except `DISCORD_CHANNEL_ID` are refused and logged |
| Host routing | each button names its host; other hosts ignore it |
| Minimal bot | no privileged intents; needs only View Channel, Send Messages, Embed Links, Read Message History |
| Redacted alerts | failure alerts include the last 20 log lines with secrets removed (passwords, tokens, keys, URL credentials, private keys). `MRDNA_DISCORD_LOGS=false` sends no log lines at all |
| No pings from text | message text carries container names, image labels, log lines and release notes written by others, so an `@everyone` in there stays text. Only `DISCORD_MENTION` pings, on failure alerts |

Treat the allowed Discord accounts like admin accounts: turn on two-factor login for them.

## Secrets

Mr-DNA's secrets are the Discord bot token, the web UI password(s) and the optional GitHub token.

- **Hash the UI password.** `mr-dna hash-password` prints a bcrypt hash; put it in `.env` in single
  quotes. Then `.env` never holds a usable password.
- **Lock down `.env`:** `chmod 600 .env`.
- **Or use files.** Each secret has a `_FILE` variant (`DISCORD_BOT_TOKEN_FILE`, `GITHUB_TOKEN_FILE`,
  `MRDNA_UI_PASSWORD_FILE`, `MRDNA_UI_USERS_FILE`) that reads it from a file, for Docker or compose
  secrets. Setting both a variable and its `_FILE` is an error.
- **`GITHUB_TOKEN` needs no scopes.** It only raises the API rate limit for public release notes.
- **Never in git:** `.env` and `data/` are in `.gitignore`.

## Docker access

| Setting | Effect |
|---|---|
| Default | root inside the container, but **every Linux capability dropped except `DAC_OVERRIDE`** (to edit compose files owned by other users) |
| `PUID`/`PGID` | runs as your stacks' owner with **no capabilities at all** |
| Always on | read-only root filesystem, `no-new-privileges`, process limit, rotated logs; writable only `./data` and two small tmpfs mounts |
| Socket proxy | `docker-compose.socket-proxy.yml`: Mr-DNA reaches Docker through [linuxserver/socket-proxy](https://github.com/linuxserver/docker-socket-proxy) and never sees the socket. Only container, image, network, volume and info calls get through; exec, build, swarm, secrets, plugins and system calls are refused |

Be clear about what the socket proxy buys: it shrinks the API Mr-DNA can reach, but creating
containers is still allowed, so a fully compromised Mr-DNA could still gain root. It's defence in
depth, not a sandbox. The login and Discord allowlist remain the main protection.

## Supply chain

New image versions are the main risk an updater adds. Mr-DNA's defences:

| Defence | Protects against |
|---|---|
| **Cooldown** (7 days by default), counted from the image's release (build time), or with `MRDNA_COOLDOWN_FROM=seen` from when Mr-DNA first saw it | poisoned releases and hijacked accounts, which are usually found and pulled within days |
| **Digest pinning**: the reviewed digest is deployed, never "the tag now" | a tag being swapped after you approved it |
| **Re-push detection**: the tag is re-checked at every check and right before unattended applies | quiet replacement of a version during its cooldown (⚠️ alert, fresh cooldown) |
| **Deployed-digest check** after the update | compose pulling something other than what was approved; rolls back |
| **Overrides are recorded**: who pressed Update now, and when | unaccountable early updates |
| **Shorter lanes are opt-in** (`MRDNA_TRUSTED_REGISTRIES`, `MRDNA_SECURITY_LANE`): images from registries you run, and releases whose notes name a security fix, can wait less and apply by themselves | the other risk: days of exposure to a published vulnerability while its fix sits in the cooldown. A security release is never made to wait *longer*, and `notify` containers are left alone |

Mr-DNA's own image: Alpine and Go base images pinned by digest, Go toolchain pinned, rebuilt
weekly for security fixes, published for linux/amd64 and linux/arm64. CI runs `go vet`, the tests,
`govulncheck` (known vulnerabilities in the Go dependencies, which fails the build), a smoke test
and Dockerfile and shell linters on every build.

## Stacks from git

With `MRDNA_GIT_PULL` (off by default, see [Stacks from git](git.md)):

- Mr-DNA only ever runs `git pull --ff-only`. It never commits, merges, rebases or pushes, so
  **give its key read access only** (a deploy key without write access).
- Mr-DNA doesn't edit files in a checkout it pulls; a newer version tag shows as blocked until the
  repository changes. Whoever can push to that branch decides what the host runs, which is the
  point, so protect the branch the way you protect your servers. The cooldown and digest pinning
  still apply to every image a commit names.
- git and ssh run with a minimal environment: none of Mr-DNA's secrets are passed to them.
  Remote URLs are shown without passwords or tokens.
- The checkout's own hooks and `.git/config` can't make git run programs as Mr-DNA: it forces
  `core.hooksPath`, `core.fsmonitor`, `credential.helper`, `core.askPass`, `core.gitProxy`,
  `core.alternateRefsCommand`, `protocol.ext.allow`, `merge.verifySignatures`,
  `log.showSignature` and `pull.rebase` on every git command. git filter drivers are the
  exception, so the checkout should belong to an account you trust with the host
  ([details](git.md#what-git-may-do)).
- `POST /hooks/git` exists only when `MRDNA_WEBHOOK_SECRET` is set. Every request must be signed
  with it (HMAC-SHA256 of the body, or GitLab's token), and failures count toward the same lockout
  as bad logins. A valid push can only start a pull and a check, never apply anything.

## Release notes fetching

Image labels are set by whoever built the image, so they could point Mr-DNA at an internal URL.
To stop that:

- notes are only fetched from hosts in `MRDNA_FORGE_HOSTS` (default `github.com`), and redirects to
  other hosts are refused. Add your own Gitea with `MRDNA_FORGE_HOSTS=github.com,git.example.com`;
- responses are capped at 8 MB, and the stored notes at 30,000 characters;
- notes are shown as text in the web UI, never as HTML.

## Network exposure

| You open the UI from | Do this |
|---|---|
| your home LAN only | the defaults are fine (port 8120) |
| away from home, and you have a VPN (WireGuard, Tailscale) | use the VPN, and keep 8120 LAN-only |
| away from home, without a VPN | a reverse proxy with HTTPS and its own login; `MRDNA_BIND=127.0.0.1`, `MRDNA_TRUSTED_PROXIES=<proxy IP>` |
| a reverse proxy on the same host | the same: `MRDNA_BIND=127.0.0.1` and `MRDNA_TRUSTED_PROXIES` |

Add HTTPS when you can (`MRDNA_TLS_CERT` / `MRDNA_TLS_KEY`, or at the proxy).

**Never forward port 8120 from your router.** Discord needs no inbound access at all.

## Limits

Being honest about what Mr-DNA does **not** do:

- **A clever attack that outlasts the cooldown still gets through** once approved. The cooldown
  reduces the risk; it doesn't remove it. Image signatures (cosign) are not verified.
- **Rollback doesn't restore data.** A version that migrates its database and then fails can leave
  the old version unable to start. Back up first.
- **Anyone with Docker access on the host** can do anything, with or without Mr-DNA.
- **No built-in two-factor login.** Use an SSO reverse proxy if you need it.
- **Compromised allowed Discord accounts** can approve and override updates (but only of versions
  Mr-DNA offered from images you already run).
