# Mr-DNA Control: many hosts, one page (optional)

Mr-DNA runs on its own, one per Docker host. If you have several hosts, **Mr-DNA Control** gives
you one page for all of them: every host's containers, policies, open updates and history, with
the same **Check now · Approve · Update now · Skip** buttons.

Nothing about a host's own Mr-DNA changes. It still reads its labels, runs its schedule, keeps
its cooldowns, posts to its Discord and serves its own UI. It just also **reports in** to Control.

![Mr-DNA Control: each host's Mr-DNA reports to Control and picks up your clicks in the reply](img/fleet.svg)

## How it works

1. **The host checks in.** Its Mr-DNA sends Control a report over HTTPS: containers, labels,
   policies, open updates, history and log.
2. **Control holds the check-in open** for up to 30 seconds. When nothing happens, it answers
   "nothing to do" and the host checks in again.
3. **You click.** Control puts the click in the host's queue and answers the held check-in
   straight away, so the host gets it in about a second.
4. **The host runs it** the same way its own button would. The next check-in carries the result
   and the new state. The button in Control shows the host's answer ("Updating now.").

Control **never connects to a host** and **has no Docker socket**. The host only opens outgoing
HTTPS, so there are no ports to open on it. Control can ask a host for four things only:
**check**, **approve**, **update now** and **skip**. A host ignores anything else.

## Set it up

### 1. Run Control (once)

On any machine your hosts can reach (one of the Docker hosts is fine):

```bash
cp control.env.example control.env && chmod 600 control.env
$EDITOR control.env     # MRDNA_UI_PASSWORD (required), MRDNA_PUBLIC_URL
docker compose -f docker-compose.control.yml up -d
```

Open `http://<that machine>:8121` and sign in as `admin`. Control refuses to start without a
login, because it hands out host tokens and sends update clicks.

Put Control behind HTTPS (your reverse proxy, or `MRDNA_TLS_CERT`/`MRDNA_TLS_KEY`) when hosts reach
it across networks. Each check-in carries that host's token.

### 2. Add each host

In Control, open **Add host**, type the host's name and press **Add host and make its token**.
Control shows three lines **once**:

```dotenv
MRDNA_CONTROL_URL=https://control.example.com
MRDNA_CONTROL_TOKEN=mrdna_…
MRDNA_HOST_NAME=docker-prod3
```

Add them to that host's Mr-DNA `.env` (next to its `docker-compose.yml`), then:

```bash
docker compose up -d
```

The host shows up as **● online** within a few seconds. Its own dashboard shows
**Control: reported just now**.

### Standalone stays the default

Without `MRDNA_CONTROL_URL` a host runs exactly as before. To take a host out of Control, remove
those lines (or press **Remove host** in Control) and restart it.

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
- **Discord.** Each host keeps its own bot and channel, if it has one. Buttons there still work.
- **Its own UI.** Still on port 8120, with its own login.
- **Its schedule, auto updates and cooldowns.** These keep working if Control is down. Clicks you
  make while a host is offline wait in its queue, and **expire after an hour** so an old click
  doesn't fire when a host comes back much later.

## Security

| | |
|---|---|
| **Host tokens** | 32 random bytes per host, shown once. Control stores only a SHA-256 hash, so a copy of its database can't pose as a host. **New token** on the host page replaces it at once; **Remove host** revokes it. Wrong tokens count toward the same per-IP lockout as bad logins. |
| **What leaves a host** | the same things its own dashboard shows. Labels are filtered to `mrdna.*` and the compose project/service labels (no Traefik rules, no app settings). Failure details and log lines are redacted first, as in Discord alerts. |
| **What Control can do** | queue check, approve, update now or skip. The host runs these through its normal code paths: cooldowns, digest pinning, health checks and rollback all still apply. "Update now" before a cooldown ends is still recorded as an override. |
| **Transport** | `MRDNA_CONTROL_URL` must be https, except to private or loopback IPs and single-label names (`http://control:8121` on your LAN). `MRDNA_CONTROL_INSECURE=true` allows plain http anywhere; don't. Custom CA: mount it and set `SSL_CERT_FILE`. |
| **Control itself** | no Docker socket, no capabilities, read-only root filesystem; a login is required; writes need the same `X-MrDNA` header as the host UI (CSRF). |

## Settings

On each host (`.env`):

| Setting | Meaning |
|---|---|
| `MRDNA_CONTROL_URL` | Control's address. Unset = standalone. |
| `MRDNA_CONTROL_TOKEN` / `MRDNA_CONTROL_TOKEN_FILE` | this host's token, from Control. |
| `MRDNA_CONTROL_INSECURE` | `true` allows plain http to a public address. Default `false`. |

For Control (`control.env`): the usual web settings (`MRDNA_UI_PASSWORD` or `MRDNA_UI_USERS`,
`MRDNA_PUBLIC_URL`, `MRDNA_TRUSTED_PROXIES`, `MRDNA_TLS_CERT`/`KEY`, login lockout settings).
Its database defaults to `/data/control.db`.

## Not in this version

- Changing a container's policy from Control: use labels or the host's own UI.
- One Discord bot for the whole fleet, and "one host first" rollouts across hosts.
