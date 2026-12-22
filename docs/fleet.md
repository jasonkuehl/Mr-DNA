# Mr-DNA Control: many hosts, one page (optional)

Mr-DNA runs on its own, one per Docker host. If you have several hosts, **Mr-DNA Control** gives
you one page for all of them: every host's containers, policies, open updates and history, with
the same **Check now · Approve · Update now · Skip** buttons.

Nothing about a host's own Mr-DNA changes. It still reads its labels, runs its schedule, keeps
its cooldowns, posts to its Discord and serves its own UI. It just also **reports in** to Control.

![Mr-DNA Control: each host's Mr-DNA reports to Control and picks up your clicks in the reply](img/fleet.svg)

- [How it works](#how-it-works)
- [Before you start](#before-you-start) · [1. Run Control](#1-run-control) · [2. Add a host](#2-add-a-host) · [3. Day to day](#3-day-to-day)
- [Discord: one bot for every host](#discord-one-bot-for-every-host) · [Push webhooks](git.md#push-webhooks)
- [Troubleshooting](#troubleshooting) · [Security](#security) · [Settings](#settings)

## How it works

1. **The host checks in.** Its Mr-DNA sends Control a report: containers, labels, policies, open
   updates, history and log.
2. **Control holds the check-in open** for up to 30 seconds. When nothing happens, it answers
   "nothing to do" and the host checks in again.
3. **You click.** Control puts the click in the host's queue and answers the held check-in
   straight away, so the host gets it in about a second.
4. **The host runs it** the same way its own button would. The next check-in carries the result
   and the new state. The button in Control shows the host's answer ("Updating now.").

Control **never connects to a host** and **has no Docker socket**: it only knows what hosts report.
Hosts only make outgoing connections, so no port is opened on them. Control can ask a host for
four things only: **check**, **approve**, **update now** and **skip**.

## Before you start

**1. Every host you want to see runs Mr-DNA itself.** That Mr-DNA is the "agent": it is the one
that reads Docker. A host without it shows up in Control as *waiting for first check-in* and
never lists any containers. If a host doesn't run Mr-DNA yet, follow [Setup](setup.md) on it
first. To only *watch* a host to begin with, set `MRDNA_DEFAULT_POLICY=notify` in its `.env`:
it then reports everything and applies nothing.

**2. Choose the address hosts will use to reach Control.** Each check-in carries the host's
token, so hosts only accept plain `http` to addresses that can't leave your network:

| Control is reached through | Address for the hosts | Notes |
|---|---|---|
| **a reverse proxy with HTTPS** (Traefik, Caddy, nginx…) | `https://control.example.com` | recommended. See [Behind a reverse proxy](#behind-a-reverse-proxy) |
| its own certificate | `https://control.example.com:8121` | set `MRDNA_TLS_CERT` and `MRDNA_TLS_KEY` |
| your LAN, plain http | `http://10.0.0.5:8121` or `http://control:8121` | a private IP, or a name **without dots**. `http://control.example.com` is **refused**, even if it resolves to a LAN address |
| the same compose project as the host's Mr-DNA | `http://mr-dna-control:8080` | the container name on the shared network; see [Control and a host on the same machine](#control-and-a-host-on-the-same-machine) |

## 1. Run Control

Once, on any machine the hosts can reach. One of your Docker hosts is fine.

1. Get the files (the same repository as Mr-DNA):

   ```bash
   git clone https://github.com/jasonkuehl/Mr-DNA.git && cd Mr-DNA
   cp control.env.example control.env && chmod 600 control.env
   ```

2. Make a password hash. Type the password twice; nothing is echoed:

   ```bash
   docker run --rm -it ghcr.io/jasonkuehl/mr-dna hash-password
   ```

3. Edit `control.env`:

   | Setting | Set it to |
   |---|---|
   | `MRDNA_UI_PASSWORD` | the hash, **in single quotes**. Required: Control won't start without a login |
   | `MRDNA_PUBLIC_URL` | the address from [the table above](#before-you-start). Control shows it in the lines you paste into hosts |
   | `MRDNA_TRUSTED_PROXIES` | only behind a reverse proxy: see [below](#behind-a-reverse-proxy) |
   | `MRDNA_CONTROL_PORT`, `MRDNA_BIND` | the port and address to publish (default `0.0.0.0:8121`) |

4. **Data folder.** Control keeps its database in `./control-data`. Let Docker create it on the
   first start. If you create it yourself, it must be writable by the container's user: root on
   rootful Docker, or **the user running the Docker daemon** on
   [rootless Docker](setup.md#rootless-docker), *not* your login user. Otherwise Control stops
   with `unable to open database file`.
5. Start it. `--env-file` is needed: it gives compose the port, address and image from
   `control.env` as well.

   ```bash
   docker compose -f docker-compose.control.yml --env-file control.env up -d
   docker logs mr-dna-control      # "Mr-DNA Control …: web UI :8080"
   ```

6. Open the address and sign in as `admin` (or the user from `MRDNA_UI_USERS`).

### Behind a reverse proxy

1. Send the proxy's traffic for your Control address to the container's port **8080**. If the
   proxy is a container, put Control on the proxy's network and use `http://mr-dna-control:8080`.
2. Remove the `ports:` section from `docker-compose.control.yml` (or set `MRDNA_BIND=127.0.0.1`
   when the proxy runs on the same machine), so Control is only reachable through HTTPS.
3. Set `MRDNA_TRUSTED_PROXIES` to the proxy's address or network, for example
   `MRDNA_TRUSTED_PROXIES=172.18.0.0/16` (`docker network inspect <proxy network>` shows it).
   **Without it, every visitor looks like the proxy**, so a few wrong passwords lock everyone out,
   hosts included.
4. Long check-ins: Control holds each one for up to 30 seconds, which every common proxy allows by
   default. If yours cuts requests sooner, raise its timeout to 60 seconds.

## 2. Add a host

1. In Control, open **Add host**, type the host's name and press **Add host and make its token**.
   Control shows three lines **once** (**New token** on the host's page makes another):

   ```dotenv
   MRDNA_CONTROL_URL=https://control.example.com
   MRDNA_CONTROL_TOKEN=mrdna_…
   MRDNA_HOST_NAME=docker-prod3
   ```

2. On that host, open **the `.env` its Mr-DNA already uses**: the one next to its
   `docker-compose.yml` from [Setup](setup.md). Add the three lines there, replacing the
   `MRDNA_HOST_NAME` line that is already in it. Don't start a new file: nothing reads it.
3. Restart that Mr-DNA so it reads the lines:

   ```bash
   docker compose up -d
   docker logs mr-dna 2>&1 | grep fleet     # "fleet: reporting to Mr-DNA Control at …"
   ```

4. In Control the host turns **● online** within seconds. Its containers appear after its first
   check, about 10 seconds after start (or press **Check now** on its page). The host's own
   dashboard now shows **Control: reported just now**.

Without these lines a host runs standalone, exactly as before. To take a host out of Control,
remove the lines and run `docker compose up -d`, then press **Remove host** in Control.

### Control and a host on the same machine

Run both in one compose project (or on one Docker network) and point the host at Control by
container name. That keeps the traffic on the machine, with no detour through your proxy:

```yaml
services:
  mr-dna-control:
    # … as in docker-compose.control.yml
  mr-dna:
    # … as in docker-compose.yml
    environment:
      MRDNA_CONTROL_URL: http://mr-dna-control:8080   # overrides the line in .env
```

## 3. Day to day

- **What Control shows, and when it changes:**
  - **every change on a host** (an update applied, an approval, a finished check) reaches
    Control within seconds;
  - **containers are re-read every 2 minutes** (from Docker only, without asking any registry):
    new containers, new labels, a manual update;
  - **new versions** are found at each full check: on the host's schedule (`MRDNA_SCHEDULE`,
    04:00 by default), or when you press **Check now**.
- **Changing a label:** edit the compose file, then run `docker compose up -d` for that stack.
  Labels are read from the running container, so they change only when it's recreated. Control
  shows the new policy within 2 minutes.
- **Cooldowns:** the 7 days count from each image's release, so a release that's already older
  than that is ready as soon as a host finds it; only new ones wait. Change it with
  `MRDNA_COOLDOWN` on the host, or per container with `mrdna.cooldown`.

## Discord: one bot for every host

Give Control a Discord bot, and every host's updates are posted in one channel:

- **one message per update**, naming the host, with **Update**, **⚡ Update now** and **Skip**
  buttons that act on that host (and a link to its page in Control, if `MRDNA_PUBLIC_URL` is set);
- the message **follows the update**: approved, updating, applied, failed (with a separate line,
  so it notifies you), blocked, skipped;
- a line for **every new error** a host logs, such as a failed check or a failed `git pull`.

Pressing a button sends the action to the host the same way a click in Control does. Only you see
the answer (the host's reply, or "queued" when it's offline). Messages are remembered across
restarts, so nothing is posted twice.

Set it up like a host's bot ([Discord bot](setup.md)), but put the settings in **Control's**
`control.env`:

```sh
DISCORD_BOT_TOKEN=...
DISCORD_CHANNEL_ID=...
DISCORD_ALLOWED_USERS=123456789012345678   # who may press buttons; set it
DISCORD_MENTION=<@123456789012345678>      # optional: in front of failures
```

**Leave Discord off on the hosts**, or each update shows up twice (Control logs a warning when
a host has its own bot too). Hosts need nothing else: the bot only connects out to Discord, and
the hosts get the clicks through their check-ins as usual.

## What you see in Control

| Page | Shows |
|---|---|
| **Fleet** | hosts online, containers tracked, open updates and check errors; a card per host; every open update on every host with its buttons; recent updates across hosts; Control's log |
| **Host** | the host's settings (schedule, default policy, cooldown, Discord), its setup check and Docker errors, its containers with their policy and where it comes from, their `mrdna.*` labels, open updates with buttons, history, the host's log, your clicks and their results |
| **Add host** | the form above, and every host's state |

Pages refresh themselves every 30 seconds. `GET /api/hosts` returns the same summary as JSON for
scripts and monitoring.

## What stays on the host

- **Labels and settings.** Policies come from container labels, or from the host's own UI.
  Control shows them; it does not change them.
- **Discord, if a host has its own.** Its bot and channel keep working. With
  [one bot on Control](#discord-one-bot-for-every-host) you don't need them.
- **Its own UI**, with its own login. It still works, and it's optional if you use Control.
- **Its schedule, auto updates and cooldowns.** These keep working if Control is down. Clicks you
  make while a host is offline wait in its queue, and **expire after an hour** so an old click
  doesn't fire when a host comes back much later.

## Troubleshooting

| What you see | Cause | Fix |
|---|---|---|
| Control restarts with `database …: unable to open database file` | its data folder isn't writable by the container's user | the log line says who owns the folder; see step 4 of [Run Control](#1-run-control) |
| Control exits with `needs a login` | no `MRDNA_UI_PASSWORD` / `MRDNA_UI_USERS` | set one in `control.env` |
| The host's Mr-DNA won't start: `MRDNA_CONTROL_URL uses plain http to …` | plain http to a name with dots | use https, a private IP, or a name without dots ([table](#before-you-start)) |
| Host stays *waiting for first check-in* | its Mr-DNA never read the lines, or can't reach Control | `docker logs mr-dna 2>&1 \| grep fleet` on the host. No `fleet:` lines: the lines aren't in the `.env` that Mr-DNA uses, or it wasn't restarted. `can't reach` / `no such host`: test the address from the host with `curl -sI <address>/healthz` |
| `Control refused this host's token (401)` | wrong or replaced token | **New token** on the host's page, paste it into the host's `.env`, `docker compose up -d` |
| Host is online but shows no containers | its first check hasn't run yet | press **Check now** on the host's page |
| Old labels or images after a change | the container wasn't recreated, or the 2-minute re-read hasn't run yet | `docker compose up -d` in that stack; wait 2 minutes or press **Check now** |
| Everyone gets `too many failed logins` behind the proxy | Control sees every visitor as the proxy | set `MRDNA_TRUSTED_PROXIES` ([reverse proxy](#behind-a-reverse-proxy)) |
| Every update shows ⏳ 7d on a new host | the cooldown starts when Mr-DNA first sees a build | expected for the first week ([Day to day](#3-day-to-day)) |
| Setup check on the host: `Stack "x": can't edit …` | that host's Mr-DNA can't write a compose file a version update would edit | [Troubleshooting → Self-check messages](troubleshooting.md#self-check-messages) |

## Security

| | |
|---|---|
| **Host tokens** | 32 random bytes per host, shown once. Control stores only a SHA-256 hash, so a copy of its database can't pose as a host. **New token** on the host page replaces it at once; **Remove host** revokes it. Wrong tokens count toward the same per-IP lockout as bad logins. |
| **What leaves a host** | the same things its own dashboard shows. Labels are filtered to `mrdna.*` and the compose project/service labels (no proxy rules, no app settings). Failure details and log lines are redacted first, as in Discord alerts. |
| **What Control can do** | queue check, approve, update now or skip. The host runs these through its normal code paths: cooldowns, digest pinning, health checks and rollback all still apply. "Update now" before a cooldown ends is still recorded as an override. |
| **Transport** | `MRDNA_CONTROL_URL` must be https, except to private or loopback IPs and names without dots. `MRDNA_CONTROL_INSECURE=true` allows plain http anywhere; don't. Custom CA: mount it and set `SSL_CERT_FILE`. |
| **Control itself** | no Docker socket, no capabilities, read-only root filesystem; a login is required; writes need the same `X-MrDNA` header as the host UI (CSRF). |

## Settings

On each host (its Mr-DNA `.env`):

| Setting | Meaning |
|---|---|
| `MRDNA_CONTROL_URL` | Control's address. Unset = standalone. |
| `MRDNA_CONTROL_TOKEN` / `MRDNA_CONTROL_TOKEN_FILE` | this host's token, from Control. |
| `MRDNA_CONTROL_INSECURE` | `true` allows plain http to a public address. Default `false`. |

For Control (`control.env`): the web settings (`MRDNA_UI_PASSWORD` or `MRDNA_UI_USERS`,
`MRDNA_PUBLIC_URL`, `MRDNA_TRUSTED_PROXIES`, `MRDNA_TLS_CERT`/`KEY`, login lockout settings), plus:

| Setting | Meaning |
|---|---|
| `MRDNA_CONTROL_DB` | Control's database file. Default `control.db` in the data folder (`/data`). A Control set up with 0.2.0 keeps using its `/data/mrdna.db`. |
| `MRDNA_WEBHOOK_SECRET` | enables `POST /hooks/git`: a push webhook from your git host makes every host that pulls that repository pull and check. See [Stacks from git](git.md#push-webhooks). |

## Not in this version

- Changing a container's policy from Control: use labels or the host's own UI.
- "One host first" rollouts across hosts.
