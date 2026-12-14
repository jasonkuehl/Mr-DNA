# syntax=docker/dockerfile:1
# Base images pinned by digest (tag kept for readability). Refresh with:
#   docker buildx imagetools inspect golang:1.27-alpine | grep -m1 Digest
FROM golang:1.27-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web ./web
ARG VERSION=dev
RUN go vet ./... && go test ./... && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /mr-dna .

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
# docker CLI + compose plugin: compose-managed services are updated with
# `docker compose pull/up`, exactly like you would by hand.
# apk upgrade: the pinned base still gets this week's Alpine security fixes
# (CI rebuilds weekly).
RUN apk upgrade --no-cache && apk add --no-cache docker-cli docker-cli-compose ca-certificates tzdata && mkdir -p /data
COPY --from=build /mr-dna /usr/local/bin/mr-dna
# Runs as root by default: it needs the Docker socket (root-equivalent anyway)
# and must be able to edit compose files. On rootless-docker hosts set
# `user: "3010:3010"` in compose so file ownership stays docker-runner's.
VOLUME ["/data"]
EXPOSE 8080
ENV MRDNA_DB=/data/mrdna.db MRDNA_LISTEN=:8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 CMD ["mr-dna", "healthcheck"]
ENTRYPOINT ["mr-dna"]
