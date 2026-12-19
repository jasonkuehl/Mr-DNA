#!/usr/bin/env bash
# Smoke-test a built Mr-DNA image: start it with NO Docker socket (CI runners
# can't hand their host socket to a sibling container reliably), then check it
# stays up, serves /healthz and the UI, reports the missing Docker connection,
# and that the read-only UI refuses writes. The app is reached through a curl
# sidecar sharing its network namespace, so no ports are published on the
# shared CI host. Also checks `mr-dna selfcheck` and the Setup check box.
# Docker integration itself is covered by the e2e runs.
set -euo pipefail
IMAGE="${1:?usage: smoke.sh <image>}"
NAME="mrdna-smoke-$$"
CURL=curlimages/curl:8.11.1

cleanup() { docker rm -f "$NAME" "$NAME-auth" >/dev/null 2>&1 || true; }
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

set +e
sc=$(docker exec "$NAME" mr-dna selfcheck 2>&1); rc=$?
set -e
[ "$rc" = 1 ] || { echo "FAIL: selfcheck should exit 1 without Docker (got $rc)"; echo "$sc"; exit 1; }
grep -q "mount the host's Docker socket" <<<"$sc" || { echo "FAIL: selfcheck gave no fix for the missing socket"; echo "$sc"; exit 1; }
grep -q "No web UI login" <<<"$sc" || { echo "FAIL: selfcheck missed the missing login"; echo "$sc"; exit 1; }
echo "ok: selfcheck explains the missing socket and login (exit 1)"
html=$(curl_in http://127.0.0.1:8080/)
grep -q "Setup check" <<<"$html" || { echo "FAIL: dashboard has no Setup check box"; exit 1; }
grep -q "mount the host" <<<"$html" || { echo "FAIL: dashboard Docker alert has no hint"; exit 1; }
echo "ok: dashboard shows the setup check and the socket hint"

docker logs "$NAME" 2>&1 | tail -3

# ---- second run: login enabled, short password, lockout after 2 bad tries ----
A="$NAME-auth"
docker run -d --name "$A" \
  -e MRDNA_HOST_NAME=smoke -e MRDNA_CHECK_ON_START=false \
  -e MRDNA_DOCKER_SOCK=/nonexistent/docker.sock \
  -e MRDNA_UI_PASSWORD=shortpw -e MRDNA_LOGIN_MAX_FAILS=2 \
  "$IMAGE" >/dev/null
code_a() { docker run --rm --network "container:$A" "$CURL" -s -o /dev/null -w '%{http_code}' --max-time 5 "$@"; }
for i in $(seq 1 30); do
  if [ "$(code_a http://127.0.0.1:8080/healthz)" = 200 ]; then break; fi
  if [ "$i" = 30 ]; then echo "FAIL: auth instance never came up"; docker logs "$A"; exit 1; fi
  sleep 1
done
[ "$(code_a http://127.0.0.1:8080/)" = 401 ] || { echo "FAIL: UI served without login"; exit 1; }
echo "ok: UI needs a login when a password is set"
html=$(docker run --rm --network "container:$A" "$CURL" -fsS --max-time 5 -u admin:shortpw http://127.0.0.1:8080/)
grep -q "under 12 characters" <<<"$html" || { echo "FAIL: no warning for a short password"; exit 1; }
echo "ok: good login works and the dashboard warns about the short password"
code_a -u admin:wrong http://127.0.0.1:8080/ >/dev/null
code_a -u admin:wrong http://127.0.0.1:8080/ >/dev/null
c=$(code_a -u admin:shortpw http://127.0.0.1:8080/)
[ "$c" = 429 ] || { echo "FAIL: expected lockout (429) after bad logins, got $c"; docker logs "$A"; exit 1; }
echo "ok: bad logins lock the client out (429), even with the right password"
grep -q "locked out" <<<"$(docker logs "$A" 2>&1)" || { echo "FAIL: lockout not logged"; docker logs "$A"; exit 1; }
echo "ok: lockout is logged"

h=$(printf 'a-long-test-password\n' | docker run --rm -i "$IMAGE" hash-password 2>/dev/null)
# shellcheck disable=SC2016 # the $ signs are literal: a bcrypt prefix
[[ "$h" == '$2a$12$'* ]] || { echo "FAIL: hash-password printed no bcrypt hash: $h"; exit 1; }
echo "ok: hash-password prints a bcrypt hash"

echo "SMOKE PASS"
