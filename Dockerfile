# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web ./web
ARG VERSION=dev
RUN go vet ./... && go test ./... && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /mr-dna .

FROM alpine:3.24
# docker CLI + compose plugin: compose-managed services are updated with
# `docker compose pull/up`, exactly like you would by hand.
RUN apk add --no-cache docker-cli docker-cli-compose ca-certificates tzdata && mkdir -p /data
COPY --from=build /mr-dna /usr/local/bin/mr-dna
# Runs as root by default: it needs the Docker socket (root-equivalent anyway)
# and must be able to edit compose files. On rootless-docker hosts set
# `user: "3010:3010"` in compose so file ownership stays docker-runner's.
VOLUME ["/data"]
EXPOSE 8080
ENV MRDNA_DB=/data/mrdna.db MRDNA_LISTEN=:8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 CMD ["mr-dna", "healthcheck"]
ENTRYPOINT ["mr-dna"]
