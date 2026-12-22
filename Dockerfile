# syntax=docker/dockerfile:1
# Base images pinned by digest (tag kept for readability). Refresh with:
#   docker buildx imagetools inspect golang:1.27-alpine | grep -m1 Digest
# The build stage always runs on the build machine's own architecture and
# cross-compiles (pure Go, CGO off), so multi-arch builds only emulate the
# small runtime stage.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web ./web
ARG VERSION=dev
RUN go vet ./... && go test ./... && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /mr-dna .

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
ARG VERSION=dev
# source = the GitHub repo: GHCR links the package to it, and Mr-DNA (and
# other updaters) read release notes from it.
LABEL org.opencontainers.image.title="Mr-DNA" \
      org.opencontainers.image.description="Self-hosted Docker image updater: Discord approvals, supply-chain cooldown, compose-aware updates with rollback" \
      org.opencontainers.image.source="https://github.com/jasonkuehl/Mr-DNA" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.licenses="MIT"
# docker CLI + compose plugin: compose-managed services are updated with
# `docker compose pull/up`, exactly like you would by hand.
# apk upgrade: the pinned base still gets this week's Alpine security fixes
# (CI rebuilds weekly).
RUN apk upgrade --no-cache && apk add --no-cache docker-cli docker-cli-compose ca-certificates tzdata git openssh-client && mkdir -p /data /config/docker
COPY --from=build /mr-dna /usr/local/bin/mr-dna
# Runs as root by default: it needs the Docker socket (root-equivalent anyway)
# and must be able to edit compose files. docker-compose.yml drops every
# capability but DAC_OVERRIDE and makes the root filesystem read-only; set
# PUID/PGID there to run as the stacks' owner instead.
VOLUME ["/data"]
EXPOSE 8080
# DOCKER_CONFIG: registry logins (mount config.json here read-only) and the
# Docker CLI's scratch space (a tmpfs in docker-compose.yml).
ENV MRDNA_DB=/data/mrdna.db MRDNA_LISTEN=:8080 DOCKER_CONFIG=/config/docker
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 CMD ["mr-dna", "healthcheck"]
ENTRYPOINT ["mr-dna"]
