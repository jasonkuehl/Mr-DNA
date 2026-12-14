#!/usr/bin/env bash
# Smoke-test a built Mr-DNA image: start it with NO Docker socket (CI runners
# can't hand their host socket to a sibling container reliably), then check it
# stays up, serves /healthz and the UI, reports the missing Docker connection,
# and that the read-only UI refuses writes. The app is reached through a curl
# sidecar sharing its network namespace, so no ports are published on the
# shared CI host. Docker integration itself is covered by the e2e runs.
set -euo pipefail
IMAGE="${1:?usage: smoke.sh <image>}"
NAME="mrdna-smoke-$$"
CURL=curlimages/curl:8.11.1

cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT

docker run -d --name "$NAME" \
  -e MRDNA_HOST_NAME=smoke -e MRDNA_CHECK_ON_START=false \
  -e MRDNA_DOCKER_SOCK=/nonexistent/docker.sock \
  "$IMAGE" >/dev/null

curl_in() { docker run --rm --network "container:$NAME" "$CURL" -fsS --max-time 5 "$@"; }

for i in $(seq 1 30); do
  if curl_in http://127.0.0.1:8080/healthz >/dev/null 2>&1; then break; fi
  if [ "$i" = 30 ]; then echo "FAIL: /healthz never came up"; docker logs "$NAME"; exit 1; fi
  sleep 1
done
echo "ok: /healthz"

html=$(curl_in http://127.0.0.1:8080/)
grep -q "Mr-DNA" <<<"$html" || { echo "FAIL: UI did not render"; docker logs "$NAME"; exit 1; }
echo "ok: UI renders"
grep -q "Docker unreachable" <<<"$html" || { echo "FAIL: UI does not report the missing Docker socket"; docker logs "$NAME"; exit 1; }
echo "ok: UI reports Docker unreachable (and the app kept running)"

code=$(docker run --rm --network "container:$NAME" "$CURL" -s -o /dev/null -w '%{http_code}' \
  -X POST -H 'X-MrDNA: 1' http://127.0.0.1:8080/api/check)
[ "$code" = 403 ] || { echo "FAIL: read-only UI accepted a write (HTTP $code)"; exit 1; }
echo "ok: read-only UI refuses writes"

docker logs "$NAME" 2>&1 | tail -3
echo "SMOKE PASS"
