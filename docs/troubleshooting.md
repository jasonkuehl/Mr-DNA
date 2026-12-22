# Troubleshooting

**Start here:** `docker exec mr-dna mr-dna selfcheck`. It prints one line per check, and every
✖ or ! line includes the fix. The same lines are in the dashboard's **Setup check** box and the
log (`docker logs mr-dna | grep self-check`).

- [Self-check messages](#self-check-messages)
- [Updates](#updates)
- [Discord](#discord)
- [Release notes](#release-notes)
- [Web UI](#web-ui)

## Self-check messages

| Message starts with | Cause | Fix |
|---|---|---|
| ✖ `Can't reach Docker ... Nothing at /var/run/docker.sock` | socket not mounted | check `DOCKER_SOCK` in `.env` (rootless: `/run/user/<uid>/docker.sock`) |
| ✖ `... Permission denied for uid N` | running as `PUID` without the socket's group | set `DOCKER_GID` to `stat -c %g /var/run/docker.sock`, or leave `PUID` unset |
| ✖ `... The socket exists but nothing answers` | Docker daemon stopped | start Docker on the host |
| ✖ `... Can't resolve "socket-proxy"` / `Nothing answered at tcp://...` | socket proxy not running or not on the same network | `docker compose ps`; check `COMPOSE_FILE` includes the proxy file |
| ✖ `The socket proxy at ... blocks IMAGES, ...` | proxy missing permissions | set the named variables to `1` on the proxy (and `POST=1`) |
| ✖ `Docker X (API Y) is too old` | Docker older than 25 | upgrade Docker |
| ✖ `docker compose doesn't run inside Mr-DNA` | broken image or very old build | `docker compose pull && docker compose up -d` |
| ✖ `Stack "x": ... isn't visible inside Mr-DNA` | the stack's folder isn't mounted at its host path | move it under `MRDNA_STACKS_DIR`, or add `- /its/path:/its/path` in `docker-compose.override.yml` |
| ✖ `Stack "x": can't edit ..., so version updates of a, b will fail` | those containers can get a new version tag, which means editing the `image:` line, and Mr-DNA can't write the file | rootful: leave `PUID` unset (root + `DAC_OVERRIDE`), or set `PUID` to the file's owner. Rootless (owner shown as uid 65534): make the file writable for the Docker daemon's user. Read-only mount: mount it read-write. Or give those containers `mrdna.policy: notify`. Rebuild (digest) updates work either way |
| ✖ `Stack "x": can't read ...` / `can't read env file` | docker compose couldn't load the stack | same owners as above, but only read access is needed |
| ✖ `Can't write to /data` | `./data` owned by someone else | rootful: `sudo chown -R $PUID:$PGID data`. Rootless: owned by the Docker daemon's user |
| ✖ `database /data/...: unable to open database file` (in the log, at start) | the data folder isn't writable, so Mr-DNA (or Control) stops | the message says who owns the folder and who Mr-DNA runs as; fix as for `/data` above |
| ! `No web UI login configured` | UI is published (host ports or host network) with no login: read-only and open to anyone who can reach it | set a hashed `MRDNA_UI_PASSWORD` |
| ✔ `Web UI has no login, but it isn't published` | fine for an agent behind Control: only containers on its Docker networks can reach it | set a login before you publish it or route a proxy to it |
| ! `... password is stored in plain text` | password not hashed | `docker exec -it mr-dna mr-dna hash-password`, paste the hash in single quotes |
| ! `... short password` | under 12 characters | use a longer one |
| ! `DISCORD_ALLOWED_USERS is empty` | anyone in the channel can approve | add your Discord user ID |
| ! `The UI is served over plain HTTP` | passwords cross the network readable | HTTPS: `MRDNA_TLS_CERT`/`MRDNA_TLS_KEY`, or a reverse proxy |

Only stacks whose policy can change them (`auto`, `approve`) are checked: they must be readable,
and writable only if one of their containers can get a new version tag. `notify` stacks, and
containers that only get rebuilds of the same tag (`:latest`, `mrdna.track: digest`), never need
an editable file.

## Updates

**"no literal `image:` line ... (set via a variable?)"**
The image is set through a variable (`image: app:${TAG}`), which Mr-DNA won't rewrite. Update the
variable by hand, or write the tag directly in the compose file.

**Update shows `approved` but nothing happens.**
It's waiting for its cooldown; the web UI and Discord show when it ends. Queued updates are
checked every 15 minutes. **⚡ Update now** applies it immediately.

**"⚠️ tag re-pushed" warning.**
The version's tag started pointing to different content during the cooldown. The queued update
was retired and the new content got its own cooldown. Read the project's release page before
approving again: a re-pushed tag can be harmless (a rebuilt image) or a sign of tampering.

**"tag not found in the registry (local build?)"**
The image was built locally and isn't in any registry, so there's nothing to compare. Set
`mrdna.policy: ignore` on it to hide it.

**Registry errors with 401 / unauthorized.**
The image is in a private registry. Mount your `docker login` credentials
([Setup → Private registries](setup.md#private-registries)).

**Rolled back.**
The Discord alert and the update's page show the reason and the last log lines. The old version
is running again. Fix the cause (often a changed setting the new version needs), then press
**Retry**.

**ROLLBACK ALSO FAILED.**
The new version probably migrated its data, and the old one can't read it. Look at the logs in the
alert, then either restore the volume from backup and start the old version, or fix forward on
the new version by hand.

## Discord

**"🚫 You're not on this Mr-DNA's DISCORD_ALLOWED_USERS list."** Add your user ID to
`DISCORD_ALLOWED_USERS` on that host. (The **Notes** button works for everyone; it changes nothing.)

**Buttons do nothing.** Check `docker logs mr-dna` on the host named in the message. Each host
only acts on its own buttons, so two hosts with the same `MRDNA_HOST_NAME` will clash.

**No messages at all.** Check that both `DISCORD_BOT_TOKEN` and `DISCORD_CHANNEL_ID` are set, that
the bot was invited with the four permissions in [Setup](setup.md#3-create-the-discord-bot-once),
and look for `discord` in the log.

## Release notes

**"No release notes found".** Point Mr-DNA at the project with
`mrdna.release-repo: owner/repo` (or a full GitHub/Gitea URL).

**"Release notes from X aren't fetched".** X isn't in `MRDNA_FORGE_HOSTS`; add it if you trust it.

**Notes stop appearing after a while.** GitHub allows 60 requests an hour without a token. Set
`GITHUB_TOKEN` (no scopes needed).

## Web UI

**HTTP 429 Too Many Requests.** Too many failed logins from your IP: wait 15 minutes (or
`MRDNA_LOGIN_LOCKOUT`). Behind a reverse proxy, set `MRDNA_TRUSTED_PROXIES`, or every user shares
the proxy's IP and one bad password locks everyone out.

**Buttons missing.** No login is configured, so the UI is read-only.

**Login fails with the right password after switching to a hash.** The hash must be in single
quotes in `.env` (`MRDNA_UI_PASSWORD='$2a$12$...'`); without them compose eats the `$` parts.
