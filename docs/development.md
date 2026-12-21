# Development

```bash
go test ./...                    # unit tests (versions, compose rewrite, auth, self-check, ...)
docker build -t mr-dna:dev .     # go vet and the tests also run inside the build
tests/smoke.sh mr-dna:dev        # what CI runs against the built image
tests/fleet-smoke.sh mr-dna:dev  # Mr-DNA Control + an agent, also in CI
```

You need Go 1.27 (the exact toolchain is pinned in `go.mod`) and Docker with buildx.

## Code layout

| File | What's in it |
|---|---|
| `main.go` | start-up, schedule, HTTP server, subcommands |
| `config.go` | `.env` settings, labels, policies |
| `app.go` | discovery, checks, offers, cooldown, approvals, settings |
| `versions.go` | tag shapes, candidate versions, update levels |
| `registry.go` | registry lookups (go-containerregistry) |
| `updater.go` | apply, compose rewrite, recreate, health wait, rollback |
| `docker.go` | a small Docker Engine API client (unix or tcp, API v1.44) |
| `discord.go` | the bot: messages, buttons, allowlist |
| `releasenotes.go` | source-repo detection and GitHub/Gitea release fetching |
| `web.go`, `web/` | the web UI (Go templates, no JavaScript framework) |
| `auth.go` | users, bcrypt, lockout, client IPs, `hash-password` |
| `selfcheck.go` | the setup check |
| `redact.go` | secret redaction for alert logs |
| `store.go` | SQLite (pure Go, no CGO) and the settings file |
| `fleet.go` | Mr-DNA Control wire format (check-in, report, actions) and the URL rules |
| `agent.go` | the optional check-in loop on each host, its report and actions |
| `control.go`, `controlstore.go`, `web/control.html` | `mr-dna control`: the fleet pages, check-ins, tokens and the action queue ([design](design/fleet-control.md)) |

There is no Docker SDK dependency: `docker.go` talks to the Engine API directly. The other modules
are go-containerregistry, discordgo, robfig/cron, modernc sqlite and golang.org/x/crypto.

## CI

Gitea Actions (`.gitea/workflows/ci.yml`) on every push and pull request, plus a weekly rebuild:

1. hadolint (Dockerfile) and shellcheck (scripts)
2. validate the compose files
3. `docker build`, which runs `go vet` and the tests
4. smoke tests against the built image: standalone, then Control with an agent
5. *main only:* buildx builds linux/amd64 + linux/arm64 and pushes `:latest` and `:<sha>`
6. *main only:* checks that the arm64 image runs

The smoke test starts the image without Docker access and checks the health endpoint, the UI,
read-only mode, the self-check, login, lockout and `hash-password`. The fleet smoke test runs
Control and an agent on a throwaway network: login required, tokens, check-in, a "Check now"
round trip and token rotation. Images go to the author's
Gitea registry. A daily sync job copies `latest` and the version tags from there to
`ghcr.io/jasonkuehl/mr-dna`, byte for byte, after its own vulnerability and secret scan.

The base images are pinned by digest. To refresh them:

```bash
docker buildx imagetools inspect golang:1.27-alpine | grep -m1 Digest
docker buildx imagetools inspect alpine:3.24 | grep -m1 Digest
```

## Releasing

Every pull request merged into `main` is released; nobody tags by hand.

1. On merge, [auto-tag.yml](../.gitea/workflows/auto-tag.yml) tags the merge commit with the next
   version: patch by default, minor with `#minor` in the PR title, major with `#major`. Direct
   pushes to `main` aren't tagged. It uses a fork of
   [RueLaLa/auto-tagger](https://github.com/RueLaLa/auto-tagger) that also runs on Gitea.
2. The tag runs CI, which publishes the images `:X.Y.Z` and `:X.Y` (not `:latest`, which follows
   `main`) and creates the release. Its notes are the `## [X.Y.Z]` section of
   [CHANGELOG.md](../CHANGELOG.md) if the PR added one, otherwise the PR's title and description.
   So write the PR description for people reading the release.
3. Gitea is the source of truth; a daily sync job copies the tag and the release to GitHub after a
   secret scan, and the images to GHCR after a vulnerability and secret scan.

The tag is pushed with a personal access token (Actions secret `TAG_TOKEN`, repository write):
Gitea doesn't start workflows for pushes made with the job token, so CI would never see the tag.

## Before a pull request

```bash
gofmt -l . && go vet ./... && go test ./...
go run honnef.co/go/tools/cmd/staticcheck@latest ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

## Diagrams

The drawings in `docs/img/` are generated, with every box placed by hand so nothing overlaps.
Edit `docs/img/diagrams.py`, then:

```bash
python3 docs/img/diagrams.py     # rewrites the .svg files; fails if any text won't fit its box
```
