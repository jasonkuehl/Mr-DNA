<p align="center"><img src="web/logo.svg" width="140" alt="Mr-DNA mascot: a smiling double helix with a wrench, standing on a shipping container"></p>

<h1 align="center">Mr-DNA</h1>

<p align="center"><b>A self-hosted Docker image updater that asks before it changes anything.</b><br>
Watchtower-style updates, with Discord approval buttons, release notes, a supply-chain cooldown<br>
and automatic rollback.</p>

---

Mr-DNA runs as one small container on each Docker host. Every night it checks your running
containers for new images. When it finds one, it posts it to Discord and the web UI, with the
release notes and **Approve / Skip / Update now** buttons. Approved updates go through
`docker compose`. If the new container isn't healthy, Mr-DNA rolls it back and tells you why.

## What it does

| | |
|---|---|
| 🔍 **Finds** | rebuilt images under the same tag (new digest) **and** newer version tags: `1.26.1` → `1.26.3` (patch), `1.27.0` (minor), `2.0.0` (major) |
| 💬 **Asks** | one Discord message per update: Approve · Skip version · Approve + auto from now · Notes |
| 📜 **Explains** | release notes from GitHub or Gitea, covering every release between your version and the new one |
| ⏳ **Waits** | new releases sit in a 7-day cooldown before they can apply, even once approved. **⚡ Update now** overrides it; opt-in shorter lanes for your own registry and for security fixes |
| 📌 **Pins** | deploys the exact digest you reviewed; a tag that is re-pushed in the meantime is caught and flagged |
| 🛠️ **Applies** | compose services: edits the `image:` line, then `docker compose up -d`. Plain containers: recreated with the same settings |
| 🛟 **Protects** | waits for the new container to be healthy; if it isn't, restores the old version and alerts Discord with redacted logs |
| 🖥️ **Shows** | a web UI per host: containers, open updates, per-container settings, history, a setup check |
| 🛰️ **Gathers** *(optional)* | **Mr-DNA Control**: one page for many hosts. Each host's Mr-DNA reports in and picks up your clicks; Control never connects to the hosts |

## How it works

![How Mr-DNA fits together: you use Discord and the web UI; Mr-DNA on each host checks the registries, reads release notes, and deploys through Docker](docs/img/overview.svg)

1. **Check:** on a schedule (default 04:00), Mr-DNA lists the running containers and asks each
   image's registry for newer builds and versions.
2. **Offer:** each new version is recorded with the digest the registry served, posted to Discord
   and the web UI, and starts its cooldown.
3. **Decide:** you approve, skip, or let an `auto` policy handle it. Approvals queue until the
   cooldown ends, unless you press **Update now**.
4. **Apply:** Mr-DNA deploys the pinned digest, waits for health, and keeps it or rolls it back.

[How it works](docs/how-it-works.md) has the full diagrams: update lifecycle, apply and rollback,
and the cooldown timeline.

## Quick start

You need Docker 25 or newer with the compose plugin, on linux/amd64 or linux/arm64.

```bash
git clone https://github.com/jasonkuehl/Mr-DNA.git && cd Mr-DNA
cp .env.example .env && chmod 600 .env
docker run --rm -it ghcr.io/jasonkuehl/mr-dna hash-password    # then paste the hash into .env
$EDITOR .env      # MRDNA_HOST_NAME, MRDNA_STACKS_DIR, MRDNA_UI_PASSWORD='<hash>', Discord
docker compose up -d
docker exec mr-dna mr-dna selfcheck                              # ✔ everywhere? you're done
```

Open `http://<host>:8120`. [Setup](docs/setup.md) walks through every step, including the
Discord bot, rootless Docker and the socket-proxy option.

## Documentation

| Guide | Read it for |
|---|---|
| [Setup](docs/setup.md) | install, host layouts, Discord bot, first run, backups, upgrades |
| [Compose examples](docs/examples.md) | copy-paste labels and `.env` setups, each with a table of what happens |
| [How it works](docs/how-it-works.md) | checks, version matching, policies, cooldown, apply and rollback, with diagrams |
| [Security](docs/security.md) | what Mr-DNA can do, how it's locked down, and the checklist for your setup |
| [Configuration](docs/configuration.md) | every `.env` setting and container label |
| [Mr-DNA Control](docs/fleet.md) | optional: one page for many hosts, set up in two steps |
| [Stacks from git](docs/git.md) | optional: pull your compose repository and deploy what changed, with push webhooks |
| [Troubleshooting](docs/troubleshooting.md) | self-check messages and common problems, with fixes |
| [Development](docs/development.md) | building, tests, CI, releasing and the code layout |
| [Changelog](CHANGELOG.md) | what changed in each version |

## Security in one minute

Mr-DNA controls Docker, which is the same as root on the host. Treat its UI like SSH:

- **Log in with a hashed password** (`mr-dna hash-password`). Without one, the UI is read-only.
- **Set `DISCORD_ALLOWED_USERS`**, so only you can press Approve.
- **Keep the UI on your LAN or VPN.** Never publish port 8120 to the internet.

The dashboard's **Setup check** box lists anything that isn't set up safely. Full details are in
[docs/security.md](docs/security.md). Report vulnerabilities privately: see [SECURITY.md](SECURITY.md).

---

The mascot is original artwork: a smiling double helix with a wrench, standing on a shipping
container.

*Mr-DNA is a fan-named hobby project with a Jurassic Park theme. It is not affiliated with, endorsed
by, or sponsored by Universal Pictures, Amblin Entertainment or the Jurassic Park franchise; their
names and characters are their trademarks. No artwork, audio or text from the films is used.*

**License:** [MIT](LICENSE). The mascot artwork (`web/logo.svg`) is included under the same license.
