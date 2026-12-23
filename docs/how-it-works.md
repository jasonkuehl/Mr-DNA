# How it works

- [The check](#the-check)
- [How versions are compared](#how-versions-are-compared)
- [Policies](#policies)
- [The life of an update](#the-life-of-an-update)
- [Cooldown and digest pinning](#cooldown-and-digest-pinning)
- [Compose file changes](#compose-file-changes)
- [Applying an update](#applying-an-update)
- [Rollback](#rollback)
- [Release notes](#release-notes)
- [Notifications](#notifications)

## The check

A check runs on the schedule (`MRDNA_SCHEDULE`, default `0 4 * * *`), about 10 seconds after
start-up, and when you press **Check now**. A separate ticker every 15 minutes applies queued
updates whose cooldown has ended, so they don't wait for the next nightly check.

1. List the running containers. Containers with the `ignore` policy are skipped.
2. Ask each image's registry for the current tag's digest, and for newer tags of the same shape.
3. Record each new version as an offer: the version, the digest the registry served (pinned),
   when that image was released (built), *first seen = now*, and the release notes.
4. Post it to Discord and the web UI.
5. Then, by policy: `notify` tells you and applies only if you press Update; `approve` waits for
   your click; `auto` (within its level) queues it to apply by itself when the cooldown ends.

A compose service counts once, however many replicas it has. Mr-DNA updates itself like any
other container, through a helper container ([Updating Mr-DNA itself](#updating-mr-dna-itself)).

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

**`.env` defaults → container labels → web UI Settings panel** (saved in `./data`)

| Policy | What happens |
|---|---|
| `approve` (default) | every update is posted and waits for your click |
| `auto` | updates up to `auto-level` apply by themselves (after the cooldown); bigger ones still ask |
| `notify` | posted, never applied by itself; **Update** applies it when you press it |
| `ignore` | not checked at all |

Auto levels, smallest to largest: `digest` < `patch` < `minor` < `major`.
**Approve + auto from now** (Discord and web UI) approves this update and switches the container
to `auto` up to this update's level, so the next ones of that size apply by themselves. It isn't
offered for major updates.

![Policy at a glance: approve asks about everything; auto applies updates up to its level and asks about bigger ones; notify only tells you; ignore isn't checked](img/policies.svg)

[Compose examples](examples.md) shows each policy on a real compose file.

## The life of an update

Every offer is a row in Mr-DNA's database. The drawing shows the usual path; the table lists every status.

![The life of an update: found, cooldown, tag checked again, deployed, health check, applied; with branches to skipped, retired and rolled back](img/lifecycle.svg)

| Status | Meaning |
|---|---|
| `pending` | found; waiting for your decision (or, for `auto`, for its cooldown) |
| `approved` | you approved it during the cooldown; it applies when the cooldown ends |
| `applying` | being deployed right now |
| `applied` | deployed and healthy |
| `rolled_back` | was unhealthy, so the old version was restored. **Retry** is available |
| `failed` | an error stopped the update; the reason is shown. **Retry** is available |
| `notify` | policy `notify`: nothing happens unless you press **Update** (or Approve) |
| `blocked` | can't be applied on this host until something changes, for example the compose file is read-only or sets the tag with a variable. The reason is shown, there's no Update button, and it becomes clickable by itself once the reason is gone |
| `skipped` | you skipped this version |
| `superseded` | replaced by a newer version, or retired because its tag was re-pushed |

**Skip version** remembers that exact version, so it is never offered again, even after a restart.
A newer version is offered normally.

## Cooldown and digest pinning

Most poisoned images and hijacked releases are found and pulled within days. So by default, a new
version waits **7 days** before it can apply (`MRDNA_COOLDOWN`, per container with
`mrdna.cooldown` or the Settings panel, `0` turns it off).

The ⏳ pill on an update shows how long it still waits. **Approve** queues it for then; **⚡ Update
now** skips what's left of the wait for that one update, and is recorded as an override with your
name. A container that should never wait gets `mrdna.cooldown: "0"`.

![Cooldown timeline: on day 0 the version appears and its digest is pinned; on day 2 you approve; on day 7 Mr-DNA checks the tag still points to the pinned digest, then deploys it, or retires it with a warning if the tag was re-pushed](img/cooldown.svg)

The clock starts when the version was **released**: the build time recorded in the image
(`created`). A version that came out 10 days ago can apply as soon as Mr-DNA finds it; one built an
hour ago waits 7 days. The update page shows both dates.

That build time is written by whoever built the image, so it is only trusted to make the wait
*shorter* than "since Mr-DNA first saw it", never longer: a time in the future, or a placeholder
like 1970 (reproducible builds), falls back to *first seen*. Someone who can push to the image's
repository could back-date a poisoned build to skip the wait. If you'd rather not trust it at all,
set `MRDNA_COOLDOWN_FROM=seen` to count from when Mr-DNA first saw the version.

### Tags that keep getting new builds

A floating tag such as `latest`, `v3` or `1.27-alpine` may get a new build every day. If each new
build started the 7 days again, an image that rebuilds that often would never be ready. So
Mr-DNA remembers every build of the tag it has seen (its digest and release time) and offers:

- the **newest build that has finished its cooldown**, even if the tag has moved on since, or
- while none has, the build whose cooldown **ends first**.

No build's clock ever restarts, and whatever gets deployed has had its full wait. The update says
so when newer builds exist. Mr-DNA deploys that exact build by digest, so it needs the registry to
still have it. If the registry has deleted it, Mr-DNA marks it gone and offers the next one.
Builds older than the one you run are never offered, and the history is kept for 120 days.

- **⚡ Update now** is the override: it applies immediately, still deploying the pinned digest, and
  is recorded on the update and in the log as `COOLDOWN OVERRIDE`, with who pressed it.
- **Auto** updates also wait out the cooldown. They're announced when found, so you can Skip them.
- A re-pushed **version** tag (`1.27.3` pointing at new bits) is caught at every check during the
  cooldown, not only at apply time. Floating tags are expected to move (see above).

### Shorter lanes: your own registry, and security fixes

Both are off until you turn them on, and neither touches `notify` or `ignore` containers.

**Trusted registries.** The cooldown guards against a poisoned upstream release. An image your own
CI built and pushed to your own registry doesn't need that wait, so `MRDNA_TRUSTED_REGISTRIES`
(registry hosts, comma-separated; `docker.io` means Docker Hub) gives those images
`MRDNA_TRUSTED_COOLDOWN` (default `0`) instead. The Settings panel shows the cooldown as
*trusted registry*; a `mrdna.cooldown` label or a saved Settings value still wins. Trust here means
you trust who can push to that registry: anyone who can is already able to change what you run.

**Security lane.** With `MRDNA_SECURITY_LANE=true`, a release whose notes contain one of
`MRDNA_SECURITY_MARKERS` (default `[security],CVE-,GHSA-`, case ignored) is marked 🛡️ in Discord,
the web UI and Control, waits `MRDNA_SECURITY_COOLDOWN` (default `0`; never longer than the
container's own cooldown), and up to `MRDNA_SECURITY_AUTO_LEVEL` (default `patch`) applies by itself
once that wait is over, for `approve` containers too. Bigger security releases are posted as
usual and wait for your click. The Discord message says so, and **Skip** still works while it
waits. The lane reads the notes Mr-DNA fetched: an image with no release notes, or notes that
don't mention the fix, takes the ordinary path.

## Applying an update

Mr-DNA never pulls "whatever the tag is now". It pulls the digest you reviewed, tags it locally,
and tells compose not to pull:

1. *Queued and auto updates only:* check that the tag still points to the pinned digest. If it
   doesn't, the update is retired with a warning instead.
2. Pull `image@<pinned digest>` and tag it locally as the new version.
3. Rewrite the literal `image:` line in the compose file (the old bytes are kept in memory).
4. Run `docker compose up -d --no-deps --pull never`.
5. Wait until the container is healthy, then confirm it runs the pinned digest.
6. **Healthy and correct:** applied. `MRDNA_CLEANUP=true` also removes the old image.
   **Otherwise:** the original file is restored, `docker compose up -d --pull never` brings back
   the old image, and Discord gets an alert with 20 redacted log lines.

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


## Compose file changes

If a compose file names a different image than the one running, for example after a `git pull`
or a merged Renovate PR that nobody deployed (`traefik:v3.5` running, the file says `v3.6`), the
check offers that as an update of kind **file**: `v3.5 → v3.6 (compose file)`.

- Applying it changes nothing in the file. Mr-DNA pulls the pinned digest of the image the file
  names, then runs `docker compose up -d --no-deps --pull never`, so it works even when the
  stacks are mounted read-only.
- The cooldown counts from that image's release, like any other update.
- It replaces any registry update of the old tag: deploying the file comes first.
- If Mr-DNA can't change a compose file (mounted read-only, for example when the files come from
  git), a new version tag is shown as `blocked` with the reason. Change the tag where the file
  comes from (a commit, or a Renovate PR); once the file is updated on the host, Mr-DNA offers it
  as a compose file update.
- No rollback: the file itself names the new image, so an unhealthy result is reported as failed,
  with the fix (revert the file, then `docker compose up -d`).
- Containers that share its network (`network_mode: service:x`) are recreated with it.

Mr-DNA reads the files with `docker compose config`, so variables, env files and includes count.
If the files live in git, Mr-DNA can also pull them before each check: see [Stacks from git](git.md).

## Updating Mr-DNA itself

A container can't replace itself: stopping it kills the process doing the update halfway. So for
its own update (or one that moves it along, like Control in the same compose project with the
same image), Mr-DNA:

1. pulls the pinned digest and tags it, as for any update;
2. starts a short-lived helper container `mr-dna-self-update-<id>` from that **new** image, with
   the same Docker access, mounts and user, no ports, and no restart;
3. the helper runs the same steps as any update (compose up or recreate, health check, digest
   check, rollback) and prints its result;
4. the new Mr-DNA (or the old one, after a rollback) reads that result when it starts, records it
   on the update, and removes the helper.

While that runs, the update shows as *applying*. If the helper is gone before Mr-DNA can read it,
the update is marked applied if Mr-DNA now runs the pinned digest, and failed otherwise.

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
