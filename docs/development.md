# Development

```bash
go test ./...                    # unit tests (versions, compose rewrite, auth, self-check, ...)
docker build -t mr-dna:dev .     # go vet and the tests also run inside the build
tests/smoke.sh mr-dna:dev        # what CI runs against the built image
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

There is no Docker SDK dependency: `docker.go` talks to the Engine API directly. The other modules
are go-containerregistry, discordgo, robfig/cron, modernc sqlite and golang.org/x/crypto.

## CI

Gitea Actions (`.gitea/workflows/ci.yml`) on every push and pull request, plus a weekly rebuild:

```mermaid
flowchart LR
  A["hadolint<br/>shellcheck"] --> B["compose files<br/>validate"] --> C["docker build<br/>(go vet + tests)"] --> D["smoke test<br/>(10+ checks)"]
  D -->|"main only"| E["buildx<br/>amd64 + arm64"] --> F["push :latest + :sha"] --> G["arm64 image<br/>runs check"]
```

The smoke test starts the image without Docker access and checks the health endpoint, the UI,
read-only mode, the self-check, login, lockout and `hash-password`. Images go to the author's
Gitea registry and to `ghcr.io/jasonkuehl/mr-dna` (when the `GHCR_TOKEN` secret is set).

The base images are pinned by digest. To refresh them:

```bash
docker buildx imagetools inspect golang:1.27-alpine | grep -m1 Digest
docker buildx imagetools inspect alpine:3.24 | grep -m1 Digest
```

## Before a pull request

```bash
gofmt -l . && go vet ./... && go test ./...
go run honnef.co/go/tools/cmd/staticcheck@latest ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```
