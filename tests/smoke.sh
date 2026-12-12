#!/usr/bin/env bash
# Smoke-test a built Mr-DNA image: start it against the host's Docker socket in
# read-only mode with no Discord, then check the health endpoint and that the
# UI lists containers. Reaches the app through a curl sidecar sharing its
# network namespace, so no ports are published on the (shared) CI host.
set -euo pipefail
IMAGE="${1:?usage: smoke.sh <image>}"
NAME="mrdna-smoke-$$"
SOCK="${DOCKER_SOCK:-/var/run/docker.sock}"

cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT

docker run -d --name "$NAME" \
  -e MRDNA_HOST_NAME=smoke -e MRDNA_CHECK_ON_START=false \
  -e MRDNA_DEFAULT_POLICY=notify \
  -v "$SOCK:/var/run/docker.sock" \
  "$IMAGE" >/dev/null

curl_in() { docker run --rm --network "container:$NAME" curlimages/curl:8.11.1 -fsS --max-time 5 "$@"; }

for i in $(seq 1 30); do
  if curl_in http://127.0.0.1:8080/healthz >/dev/null 2>&1; then break; fi
  if [ "$i" = 30 ]; then echo "FAIL: /healthz never came up"; docker logs "$NAME"; exit 1; fi
  sleep 1
done
echo "ok: /healthz"

sleep 2
html=$(curl_in http://127.0.0.1:8080/)
grep -q "Mr-DNA" <<<"$html" || { echo "FAIL: UI did not render"; docker logs "$NAME"; exit 1; }
grep -q "$NAME" <<<"$html" || { echo "FAIL: UI does not list its own container"; docker logs "$NAME"; exit 1; }
echo "ok: UI renders and lists containers"

code=$(docker run --rm --network "container:$NAME" curlimages/curl:8.11.1 -s -o /dev/null -w '%{http_code}' \
  -X POST -H 'X-MrDNA: 1' http://127.0.0.1:8080/api/check)
[ "$code" = 403 ] || { echo "FAIL: read-only UI accepted a write (HTTP $code)"; exit 1; }
echo "ok: read-only UI refuses writes"

state=$(docker inspect -f '{{.State.Health.Status}}' "$NAME")
echo "container health: $state"
echo "SMOKE PASS"
