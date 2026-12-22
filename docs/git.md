# Stacks from git (optional)

If your compose files live in a git repository (one checkout per host, changes made by commits or
Renovate PRs), Mr-DNA can keep each host's checkout up to date and deploy what changed:

1. Before each check, Mr-DNA runs **`git pull --ff-only`** in every git checkout that holds a
   compose file of a container it watches.
2. If a file now names another image than the one running (`traefik:v3.5` running, the file says
   `v3.6`), the check offers it as a **compose file update**. It applies like any other update:
   cooldown, your click (or `auto`), health check. See
   [Compose file changes](how-it-works.md#compose-file-changes).
3. A **push webhook** from your git host can start this right away instead of at the next
   scheduled check.

Mr-DNA never commits, merges, rebases or pushes, and never edits files in a checkout it pulls.
When the registry has a newer version tag than the file names, that update shows as **blocked**,
with a note to change the tag in the repository (by a commit, or by merging a Renovate PR). The
repository stays the one place that says what runs.

- [Set it up](#set-it-up) · [Deploy key](#1-a-read-only-deploy-key) · [Mount the checkout](#2-mount-the-whole-checkout-writable) · [Turn it on](#3-turn-it-on)
- [Push webhooks](#push-webhooks) · [What git may do](#what-git-may-do) · [What can go wrong](#what-can-go-wrong) · [Settings](#settings)

## Set it up

You need a checkout of the repository on the host, cloned the usual way, with its branch tracking
the remote (`git clone` does that). Mr-DNA pulls into that same checkout.

### 1. A read-only deploy key

Mr-DNA needs to fetch from the remote. A **deploy key** is an SSH key for one repository; give it
read access only.

```sh
mkdir -p ./data/git
ssh-keygen -t ed25519 -N '' -C mr-dna -f ./data/git/deploy_key
cat ./data/git/deploy_key.pub      # add this to the repository
```

Add the public key to the repository:

| Git host | Where |
|---|---|
| GitHub | repository → Settings → Deploy keys → Add deploy key (leave "Allow write access" off) |
| Gitea / Forgejo | repository → Settings → Deploy keys → Add key (leave "Enable write access" off) |
| GitLab | project → Settings → Repository → Deploy keys (leave "Grant write permissions" off) |

The key file must be readable by Mr-DNA's user. The first connection to each git server trusts and
saves its host key in `./data/git/known_hosts`. To pin it in advance, put the line from
`ssh-keyscan -p <port> <host>` in that file.

**HTTPS remotes** work too, if the remote URL carries a read-only token:
`https://oauth2:<token>@git.example.com/owner/stacks.git` (Gitea, Forgejo, GitLab) or
`https://x-access-token:<token>@github.com/owner/stacks.git`. Credential helpers set in the
checkout's `.git/config` are not used (see [What git may do](#what-git-may-do)). Mr-DNA keeps
tokens out of everything it shows.

### 2. Mount the whole checkout, writable

Mount the **top of the repository**, including `.git`, at the **same path** as on the host. For
example, if the checkout is `/srv/stacks` on the host, in `docker-compose.override.yml`:

```yaml
services:
  mr-dna:
    volumes:
      - /srv/stacks:/srv/stacks          # read-write: git pull writes here
      - ./data/git:/data/git:ro          # deploy key + known_hosts (if ./data isn't mounted already)
```

If `MRDNA_STACKS_DIR` already points at the checkout, nothing more is needed.

Mr-DNA's user must be able to write the checkout:

- **Rootful Docker, Mr-DNA as root** (the default): nothing to do.
- **`PUID` set**: that user must own the checkout, or be able to write it through a group.
- **Rootless Docker**: root in the container is the user running the Docker daemon, so files that
  belong to your login user are read-only to it. Give that user write access without changing
  the owner, with ACLs (`-d` keeps it for files git creates later):

  ```sh
  sudo setfacl -R -m u:<docker-user>:rwX -m d:u:<docker-user>:rwX -m d:u:$USER:rwX /srv/stacks
  ```

Files that git writes during a pull may then belong to the Docker daemon's user. The default ACL
keeps them editable by you.

### 3. Turn it on

In `.env`:

```sh
MRDNA_GIT_PULL=true
MRDNA_GIT_SSH_KEY=/data/git/deploy_key
```

Restart Mr-DNA. The **Setup** panel (and the log) lists each checkout it pulls, with its branch
and commit, or what's wrong.

## Push webhooks

A webhook makes Mr-DNA pull and check within seconds of a push, instead of at the next scheduled
check. Set a random secret:

```sh
MRDNA_WEBHOOK_SECRET=$(openssl rand -hex 32)    # in .env
```

Then add a webhook to the repository:

| Git host | Payload URL | Content type | Secret |
|---|---|---|---|
| GitHub | `https://<mr-dna>/hooks/git` | `application/json` | the secret; events: "Just the push event" |
| Gitea / Forgejo | `https://<mr-dna>/hooks/git` | `application/json` | the secret; trigger on push events |
| GitLab | `https://<mr-dna>/hooks/git` | – | the secret as "Secret token"; trigger: push events |

- **One host:** point the webhook at that host's Mr-DNA. Its UI port (or your reverse proxy in
  front of it) must be reachable from the git host.
- **Several hosts with [Mr-DNA Control](fleet.md):** point it at Control instead, with
  `MRDNA_WEBHOOK_SECRET` set on Control. Control asks every host that pulls the pushed
  repository to pull and check. Hosts need no open port for this, because they get it with their
  next check-in.

`/hooks/git` needs no UI login: each request must carry a valid signature (GitHub, Gitea, Forgejo
and Gogs sign the body with the secret; GitLab sends it as a token). Unsigned or badly signed
requests are refused, and repeated failures lock the sender out like bad logins. Pings are
answered, and other events are ignored. A push that arrives during a check gets a check of its
own right after.

Self-hosted git servers often refuse webhooks to private addresses. Gitea and Forgejo need the
address in `[webhook] ALLOWED_HOST_LIST`; GitLab needs "Allow requests to the local network".

## What git may do

A checkout can tell git to run programs: hooks in `.git/hooks`, and `.git/config` settings such
as `core.fsmonitor`, `credential.helper` or `core.askPass`. Mr-DNA usually isn't the user who
owns the checkout, and what it runs has Docker access, so on every git command it forces its own
values for these (they beat the checkout's config): hooks are off, no file monitor, credential
helper, askpass, proxy or gpg program is run, `ext::` remotes are refused, and a pull is a
fast-forward merge, never a rebase. The pull itself needs none of them.

One thing stays: git **filter drivers** (a `filter=<name>` attribute in `.gitattributes` plus a
`filter.<name>.smudge` program in the checkout's config, the way git-lfs works) run when files
are checked out. So keep the checkout owned by an account you trust with the host, which whoever
edits your compose files is already.

## What can go wrong

Every failed pull is shown on the Setup panel and in the log (and posted to Discord if it's set
up), with what to do. The check carries on with the files as they are.

| Message | Cause | Fix |
|---|---|---|
| `Not possible to fast-forward` | the checkout has commits the remote doesn't | push or drop them on the host; Mr-DNA only fast-forwards |
| `would be overwritten by merge` | files changed on the host clash with the pull | commit the change upstream, or `git checkout -- <file>` on the host |
| `Permission denied (publickey)` | the remote doesn't know the key | add `MRDNA_GIT_SSH_KEY`'s `.pub` as a deploy key |
| `no tracking information` | the branch has no upstream | `git branch --set-upstream-to=origin/<branch>` on the host |
| `Can't write to …/.git` | the checkout is read-only to Mr-DNA | mount it writable, see [step 2](#2-mount-the-whole-checkout-writable) |
| `no watched compose file is in a git checkout` | `.git` isn't visible inside Mr-DNA | mount the top of the repository, not a sub-folder |

Files on the host that aren't in git (a `.env` with secrets, say) don't block a pull. Keep them
in `.gitignore` so they never get committed by mistake.

## Settings

| Setting | Default | |
|---|---|---|
| `MRDNA_GIT_PULL` | `false` | pull the git checkouts holding watched compose files before each check |
| `MRDNA_GIT_SSH_KEY` | – | private key for ssh remotes (a read-only deploy key) |
| `MRDNA_GIT_KNOWN_HOSTS` | `known_hosts` in `git/` next to the database | ssh host keys; unknown hosts are added on first use |
| `MRDNA_WEBHOOK_SECRET` 🔑 | – | enables `POST /hooks/git` (on a host, or on Control) |
