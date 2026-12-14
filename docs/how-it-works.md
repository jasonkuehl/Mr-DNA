# How it works

- [The check](#the-check)
- [How versions are compared](#how-versions-are-compared)
- [Policies](#policies)
- [The life of an update](#the-life-of-an-update)
- [Cooldown and digest pinning](#cooldown-and-digest-pinning)
- [Applying an update](#applying-an-update)
- [Rollback](#rollback)
- [Release notes](#release-notes)
- [Notifications](#notifications)

## The check

A check runs on the schedule (`MRDNA_SCHEDULE`, default `0 4 * * *`), about 10 seconds after
start-up, and when you press **Check now**. A separate ticker every 15 minutes applies queued
updates whose cooldown has ended, so they don't wait for the next nightly check.

```mermaid
flowchart TD
  T(["Schedule · Check now · start-up"]) --> L["List running containers"]
  L --> P{"Policy?"}
  P -->|ignore| X["not checked"]
  P -->|"auto · approve · notify"| Q["Ask the registry:<br/>digest of the current tag,<br/>newer tags of the same shape"]
  Q --> N{"Anything new?"}
  N -->|no| U["up to date"]
  N -->|yes| O["Record an offer:<br/>version, pinned digest,<br/>first seen = now, release notes"]
  O --> D["Post to Discord and the web UI"]
  D --> W{"Policy?"}
  W -->|notify| I["tell only"]
  W -->|approve| A["wait for Approve, Update now or Skip"]
  W -->|"auto, within its level"| C["queued: applies when the cooldown ends"]
```

A compose service counts once, however many replicas it has. Mr-DNA never offers to replace
itself; its own container is always `notify`.

## How versions are compared

Mr-DNA looks for two kinds of update:

| Kind | Example | Found by |
|---|---|---|
| **digest** | `nginx:1.27` rebuilt with security fixes | the tag now points to different content |
| **patch / minor / major** | `1.27.0` → `1.27.3` / `1.28.0` / `2.0.0` | a newer tag of the same shape exists |

A tag only counts as a newer version if it has the **same shape** as the running one: the same
prefix, the same number of numeric parts, and the same suffix (digits ignored). That keeps
variants apart:

| Running | Can move to | Won't move to |
|---|---|---|
| `1.27.0-alpine` | `1.27.4-alpine`, `1.28.0-alpine` | `1.28.0`, `1.28.0-bookworm` |
| `v2.3` | `v2.4` | `2.4`, `v2.4.1` |
| `4.2.1-ls45` (linuxserver) | `4.2.1-ls46`, `4.3.0-ls12` | `4.3.0` |
| `latest`, `stable` | (digest updates only) | |

For a **major** jump, the newest release of your current major is offered next to it, so you can
take the safe update first. `mrdna.tag-pattern` narrows candidates further (e.g. `'^16\.'` keeps
PostgreSQL on 16), and `mrdna.track` limits a container to `digest` or `tags` updates.

## Policies

Each container's settings come from three places. Later ones win:

```mermaid
flowchart LR
  E[".env defaults<br/>MRDNA_DEFAULT_POLICY"] --> L["Container labels<br/>mrdna.policy, ..."] --> W["Web UI Settings panel<br/>(saved in ./data)"]
```

| Policy | What happens |
|---|---|
| `approve` (default) | every update is posted and waits for your click |
| `auto` | updates up to `auto-level` apply by themselves (after the cooldown); bigger ones still ask |
| `notify` | posted, never applied |
| `ignore` | not checked at all |

Auto levels, smallest to largest: `digest` < `patch` < `minor` < `major`.
**Approve + auto from now** (Discord and web UI) approves this update and switches the container
to `auto` up to this update's level, so the next ones of that size apply by themselves. It isn't
offered for major updates.

## The life of an update

Every offer is a row in Mr-DNA's database. These are its states:

```mermaid
stateDiagram-v2
  [*] --> pending: new version found
  [*] --> notify: policy is notify
  pending --> approved: Approve, cooldown still running
  pending --> applying: Approve after the cooldown, Update now, or auto when the cooldown ends
  approved --> applying: cooldown ends, or Update now
  pending --> skipped: Skip version
  approved --> skipped: Skip version
  notify --> skipped: Skip version
  pending --> superseded: newer version, or tag re-pushed
  approved --> superseded: tag re-pushed
  applying --> applied: healthy, right digest
  applying --> rolled_back: unhealthy, old version restored
  applying --> failed: error, nothing changed
  rolled_back --> applying: Retry
  failed --> applying: Retry
  applied --> [*]
```

**Skip version** remembers that exact version, so it is never offered again, even after a restart.
A newer version is offered normally.

## Cooldown and digest pinning

Most poisoned images and hijacked releases are found and pulled within days. So by default, a new
version waits **7 days** before it can apply (`MRDNA_COOLDOWN`, per container with
`mrdna.cooldown` or the Settings panel, `0` turns it off).

```text
Day 0   1.27.0 appears. Mr-DNA pins its digest (sha256:abc...) and starts the clock.
        The clock starts when Mr-DNA first sees it: registry timestamps are set by whoever
        pushed, so they aren't trusted.
Day 2   You press Approve. Status: approved (queued). Nothing changes yet.
Day 7   Cooldown over. Before applying, Mr-DNA asks the registry again:
          tag still points to sha256:abc...  → apply exactly that digest
          tag now points elsewhere           → ⚠️ "tag re-pushed" warning, the queued update is
                                               retired, the new content gets a fresh 7 days
```

- **⚡ Update now** is the override: it applies immediately, still deploying the pinned digest, and
  is recorded on the update and in the log as `COOLDOWN OVERRIDE`, with who pressed it.
- **Auto** updates also wait out the cooldown. They're announced when found, so you can Skip them.
- A re-pushed tag is also caught at every check during the cooldown, not only at apply time.

## Applying an update

Mr-DNA never pulls "whatever the tag is now". It pulls the digest you reviewed, tags it locally,
and tells compose not to pull:

```mermaid
sequenceDiagram
  participant M as Mr-DNA
  participant R as Registry
  participant F as compose file
  participant D as Docker
  Note over M,R: queued and auto updates only
  M->>R: does the tag still point to the pinned digest?
  M->>D: pull image@pinned-digest, tag it as the new version
  M->>F: rewrite the literal image: line (old bytes kept)
  M->>D: docker compose up -d --no-deps --pull never
  M->>D: wait until healthy
  M->>D: is the running container on the pinned digest?
  alt healthy and correct
    M-->>M: applied (MRDNA_CLEANUP=true also removes the old image)
  else unhealthy or wrong digest
    M->>F: restore the original file bytes
    M->>D: docker compose up -d --pull never (old image)
    M-->>M: rolled back, Discord alert with 20 redacted log lines
  end
```

Details per kind of container:

| Container | Update | Rollback |
|---|---|---|
| **Compose, new tag** | edits the literal `image:` line (quotes and comments kept), then `up -d --no-deps` for every service in the project on that image | original file bytes restored, `up -d --pull never` |
| **Compose, digest** | re-tags the pinned digest, `up -d` | old image ID re-tagged, `up -d --pull never` |
| **Plain container** | old one stopped and parked as `<name>-mrdna-old`, new one created with the same config, networks, ports and volumes (settings that only came from the old image are dropped so the new image's defaults apply) | new one removed, the parked one renamed back and started |

Images set through a variable (`image: app:${TAG}`) can't be edited safely; Mr-DNA refuses them
with a clear message, and you update those by hand. If your compose folder is a git repository,
the edit shows up as an uncommitted change.

**Healthy** means the container's healthcheck reports `healthy` within `MRDNA_HEALTH_TIMEOUT`
(default 3 minutes). Without a healthcheck: it stays running without restarts for
`MRDNA_STABLE_FOR` (default 20 seconds).

## Rollback

Rollback restores the **image and compose file**, not your data.

> ⚠️ If the new version migrates its data (a newer database file format, for example) and then
> fails, the old version may not start on the migrated data. Mr-DNA reports this as
> **ROLLBACK ALSO FAILED**, with logs. Back up stateful volumes before approving major updates.

Failed and rolled-back updates stay open with a **Retry** button.

## Release notes

For each offer Mr-DNA finds the image's source repository, then collects every release between
your version and the new one (capped at 30,000 characters):

1. the `mrdna.release-repo` label or Settings value, if set;
2. the image's `org.opencontainers.image.source` (or older `label-schema`) label;
3. a built-in list for popular official images (nginx, redis, traefik, caddy, mongo, nextcloud, ...);
4. otherwise, a link to the image's registry page.

Notes are read from GitHub releases or a self-hosted Gitea, and only from hosts listed in
`MRDNA_FORGE_HOSTS` (see [Security](security.md#release-notes-fetching)). Set `GITHUB_TOKEN` (a
token with no scopes) to raise GitHub's limit from 60 to 5,000 requests an hour.

## Notifications

| Event | Discord | Web UI |
|---|---|---|
| New version found | message with buttons (one per update) | *Open updates* column of the Containers table |
| Approved / skipped / overridden | the message is edited in place | status, who and when |
| Applied | ✅ result | History table |
| Rolled back / failed | 🔴 alert with the reason and 20 redacted log lines; `DISCORD_MENTION` pings you | History + Log |
| Tag re-pushed during cooldown | ⚠️ supply-chain warning | Log |
| Check error (registry down, Docker unreachable) | once per new error, not every check | banner + Log |

The **Notes** button in Discord shows the release notes privately to whoever pressed it. The full
notes are on the update's page in the web UI (`/update/<id>`).
