#!/usr/bin/env bash
# Fleet smoke test for a built Mr-DNA image: start Mr-DNA Control, add a host
# through its API, start an agent (a normal Mr-DNA with MRDNA_CONTROL_URL and
# the token; no Docker socket, like tests/smoke.sh), and check the agent
# reports in and runs a "Check now" clicked in Control. Everything talks over
# a throwaway Docker network; no ports are published on the CI host.
set -euo pipefail
IMAGE="${1:?usage: fleet-smoke.sh <image>}"
ID="mrdna-fleet-$$"
NET="$ID-net"
CTL="$ID-control"
AGENT="$ID-agent"
CURL=curlimages/curl:8.11.1
PW=fleet-smoke-password

cleanup() { docker rm -f "$CTL" "$AGENT" "$CTL-open" >/dev/null 2>&1 || true; docker network rm "$NET" >/dev/null 2>&1 || true; }
trap cleanup EXIT
fail() { echo "FAIL: $*"; echo "--- control logs"; docker logs "$CTL" 2>&1 | tail -20; echo "--- agent logs"; docker logs "$AGENT" 2>&1 | tail -20; exit 1; }

docker network create "$NET" >/dev/null

# Control without a login must refuse to start.
if docker run --name "$CTL-open" "$IMAGE" control >/dev/null 2>&1; then fail "Control started without a login"; fi
grep -q "needs a login" <<<"$(docker logs "$CTL-open" 2>&1)" || fail "Control without a login gave no reason"
echo "ok: Control refuses to run without a login"

docker run -d --name "$CTL" --network "$NET" --network-alias control \
  --read-only --tmpfs /tmp --cap-drop ALL -e MRDNA_UI_PASSWORD="$PW" "$IMAGE" control >/dev/null

api() { docker run --rm --network "container:$CTL" "$CURL" -sS --max-time 15 -u "admin:$PW" "$@"; }
for i in $(seq 1 30); do
  if docker run --rm --network "container:$CTL" "$CURL" -fsS --max-time 3 http://127.0.0.1:8080/healthz >/dev/null 2>&1; then break; fi
  [ "$i" = 30 ] && fail "Control /healthz never came up"
  sleep 1
done
echo "ok: Control is up (read-only root, no capabilities, no Docker socket)"

[ "$(docker run --rm --network "container:$CTL" "$CURL" -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/)" = 401 ] \
  || fail "Control's fleet page is served without a login"
echo "ok: Control needs a login"

out=$(api -X POST -H 'X-MrDNA: 1' -H 'Content-Type: application/json' -d '{"Name":"smoke-agent"}' http://127.0.0.1:8080/api/hosts)
TOKEN=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' <<<"$out")
[[ "$TOKEN" == mrdna_* ]] || fail "no token from POST /api/hosts: $out"
echo "ok: host added, token issued"

code=$(docker run --rm --network "$NET" "$CURL" -s -o /dev/null -w '%{http_code}' -X POST \
  -H 'Authorization: Bearer mrdna_not-a-real-token' -d '{}' http://control:8080/agent/v1/checkin)
[ "$code" = 401 ] || fail "check-in with a wrong token got HTTP $code"
echo "ok: a wrong token is refused"

docker run -d --name "$AGENT" --network "$NET" \
  -e MRDNA_HOST_NAME=smoke-agent -e MRDNA_CHECK_ON_START=false \
  -e MRDNA_DOCKER_SOCK=/nonexistent/docker.sock \
  -e MRDNA_CONTROL_URL=http://control:8080 -e MRDNA_CONTROL_TOKEN="$TOKEN" \
  "$IMAGE" >/dev/null

for i in $(seq 1 30); do
  hosts=$(api http://127.0.0.1:8080/api/hosts)
  if grep -q '"online":true' <<<"$hosts"; then break; fi
  [ "$i" = 30 ] && fail "agent never checked in: $hosts"
  sleep 1
done
grep -q '"docker_error":"can' <<<"$hosts" || fail "agent's report lacks its Docker error: $hosts"
echo "ok: agent checked in and reported (including its missing Docker socket)"

html=$(api http://127.0.0.1:8080/host/smoke-agent)
grep -q "Docker unreachable on smoke-agent" <<<"$html" || fail "host page doesn't show the agent's report"
echo "ok: host page shows the agent's report"

out=$(api -X POST -H 'X-MrDNA: 1' http://127.0.0.1:8080/api/hosts/smoke-agent/check)
grep -q '"ok":"smoke-agent: Check started.' <<<"$out" || fail "Check now didn't come back from the agent: $out"
grep -q "check started (control:admin)" <<<"$(docker logs "$AGENT" 2>&1)" || fail "agent didn't run the check"
echo "ok: Check now in Control ran on the agent and its answer came back"

html=$(docker run --rm --network "container:$AGENT" "$CURL" -fsS --max-time 5 http://127.0.0.1:8080/)
grep -q "Control: reported" <<<"$html" || fail "agent's own dashboard doesn't show its Control link"
echo "ok: the agent's own dashboard still works and shows it reports to Control"

out=$(api -X POST -H 'X-MrDNA: 1' http://127.0.0.1:8080/api/hosts/smoke-agent/token)
grep -q '"token":"mrdna_' <<<"$out" || fail "token rotate: $out"
sleep 2
for i in $(seq 1 45); do
  if grep -q "refused this host's token" <<<"$(docker logs "$AGENT" 2>&1)"; then break; fi
  [ "$i" = 45 ] && fail "agent kept working with its old token"
  sleep 1
done
echo "ok: a new token locks the old one out"

echo "FLEET SMOKE PASS"
