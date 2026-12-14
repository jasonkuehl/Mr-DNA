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
- [ ] Use the [socket proxy](setup.md#2-pick-your-host-layout), or `PUID` so Mr-DNA runs without capabilities
- [ ] Back up stateful volumes before approving major updates ([why](how-it-works.md#rollback))

## What Mr-DNA can and can't do

```mermaid
flowchart LR
  subgraph you["People"]
    W(("Web UI users")):::p
    DU(("Allowed<br/>Discord users")):::p
  end
  subgraph md["Mr-DNA container (read-only, no capabilities but one)"]
    UI["Web UI<br/>bcrypt login · lockout<br/>CSRF header · CSP"]
    BOT["Discord bot<br/>user + channel allowlist"]
    CORE["Update engine<br/>cooldown · digest pinning<br/>health check · rollback"]
  end
  W -->|"LAN / VPN / HTTPS"| UI --> CORE
  DU -->|"buttons"| BOT --> CORE
  CORE ==>|"root-equivalent"| DOCK[("Docker socket<br/>or socket proxy")]
  CORE -->|"read-only lookups"| REG[("Registries")]
  CORE -->|"allowlisted hosts only"| FORGE[("GitHub / Gitea")]
  PUB(("Image publishers")) -.->|"new versions<br/>(untrusted until cooled down)"| REG
  classDef p fill:#1f3d2b,stroke:#7bc47f,color:#fff
```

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
| **Cooldown** (7 days by default), counted from when Mr-DNA first saw the version | poisoned releases and hijacked accounts, which are usually found and pulled within days |
| **Digest pinning**: the reviewed digest is deployed, never "the tag now" | a tag being swapped after you approved it |
| **Re-push detection**: the tag is re-checked at every check and right before unattended applies | quiet replacement of a version during its cooldown (⚠️ alert, fresh cooldown) |
| **Deployed-digest check** after the update | compose pulling something other than what was approved; rolls back |
| **Overrides are recorded**: who pressed Update now, and when | unaccountable early updates |

Mr-DNA's own image: Alpine and Go base images pinned by digest, Go toolchain pinned, rebuilt
weekly for security fixes, published for linux/amd64 and linux/arm64. CI runs `go vet`, the tests,
a smoke test and Dockerfile and shell linters on every build.

## Release notes fetching

Image labels are set by whoever built the image, so they could point Mr-DNA at an internal URL.
To stop that:

- notes are only fetched from hosts in `MRDNA_FORGE_HOSTS` (default `github.com`), and redirects to
  other hosts are refused. Add your own Gitea with `MRDNA_FORGE_HOSTS=github.com,git.example.com`;
- responses are capped at 8 MB, and the stored notes at 30,000 characters;
- notes are shown as text in the web UI, never as HTML.

## Network exposure

```mermaid
flowchart TD
  Q{"Where do you open<br/>the web UI from?"} -->|"home LAN only"| A["Default is fine:<br/>MRDNA_BIND=0.0.0.0, port 8120"]
  Q -->|"away from home"| B{"Have a VPN<br/>(WireGuard, Tailscale)?"}
  B -->|yes| C["Use it. Keep 8120 LAN-only"]
  B -->|no| D["Reverse proxy with HTTPS + its own login<br/>MRDNA_BIND=127.0.0.1<br/>MRDNA_TRUSTED_PROXIES=proxy IP"]
  Q -->|"same host as a reverse proxy"| D
  A --> T["Add HTTPS when you can:<br/>MRDNA_TLS_CERT / MRDNA_TLS_KEY"]
```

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
