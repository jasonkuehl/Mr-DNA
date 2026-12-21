#!/usr/bin/env bash
# End-to-end test of Mr-DNA updating ITSELF, against a real Docker daemon.
# Run it on a machine you own (it needs the host's Docker socket, host
# networking and a free 127.0.0.1:5055, 18098 and 18099), from the repo root:
#
#   tests/self-update-e2e.sh
#
# 1. Pushes build A of this repo to a throwaway local registry and starts a
#    compose project with two services on that image: the Mr-DNA agent
#    (policy notify) and a Control next to it (like a real Control host).
# 2. Pushes build B, runs a check: both get a notify update, released just now,
#    so in their cooldown.
# 3. Presses ⚡ Update now on the agent's own update: a helper container must
#    replace both services with build B, and the new agent must record
#    "applied" and remove the helper.
# 4. Pushes build C, which never turns healthy, and updates again: the helper
#    must roll back to B, and the restored agent must record "rolled back".
set -euo pipefail
cd "$(dirname "$0")/.."
REG=127.0.0.1:5055
IMG=$REG/mrdna-e2e
P=mrdna-e2e
PW=e2e-password-123
DIR=$(mktemp -d)
AG=http://127.0.0.1:18099

cleanup() {
  docker compose -p $P -f "$DIR/compose.yml" down -v >/dev/null 2>&1 || true
  docker ps -aq --filter label=mrdna.helper=self-update | xargs -r docker rm -f >/dev/null
  docker rm -f mrdna-e2e-registry >/dev/null 2>&1 || true
  docker rmi -f $IMG:latest e2e-mrdna-b e2e-mrdna-c >/dev/null 2>&1 || true
  rm -rf "$DIR"
}
trap cleanup EXIT
names() { docker ps -a --format '{{.Names}}'; }
fail() { echo "FAIL: $*"; docker compose -p $P -f "$DIR/compose.yml" logs --tail 40 2>&1 || true; exit 1; }

docker run -d --name mrdna-e2e-registry -p $REG:5000 registry:2.8.3 >/dev/null
docker build -q -t $IMG:latest --build-arg VERSION=e2e-a . >/dev/null
docker push -q $IMG:latest >/dev/null
echo "ok: build A pushed"

mkdir -p "$DIR/agent" "$DIR/control"
cat >"$DIR/compose.yml" <<EOF
services:
  control:
    image: $IMG:latest
    command: ["control"]
    network_mode: host
    environment:
      MRDNA_UI_PASSWORD: $PW
      MRDNA_LISTEN: 127.0.0.1:18098
    volumes: ["$DIR/control:/data"]
  agent:
    image: $IMG:latest
    network_mode: host
    depends_on: [control]
    environment:
      MRDNA_HOST_NAME: e2e
      MRDNA_CHECK_ON_START: "false"
      MRDNA_DEFAULT_POLICY: notify
      MRDNA_UI_PASSWORD: $PW
      MRDNA_LISTEN: 127.0.0.1:18099
      MRDNA_HEALTH_TIMEOUT: 60s
      MRDNA_STABLE_FOR: 5s
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - $DIR:$DIR:ro
      - $DIR/agent:/data
EOF
docker compose -p $P -f "$DIR/compose.yml" up -d --quiet-pull >/dev/null 2>&1
wait_up() { for _ in $(seq 1 60); do curl -fsS --max-time 2 $AG/healthz >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }
wait_up || fail "agent never came up"
echo "ok: agent + control running build A"

sql() { python3 -I -c 'import sqlite3,sys; c=sqlite3.connect("file:"+sys.argv[1]+"?mode=ro",uri=True); [print("|".join(map(str,r))) for r in c.execute(sys.argv[2])]' "$DIR/agent/mrdna.db" "$1"; }
post() { curl -fsS --max-time 10 -u admin:$PW -H 'X-MrDNA: 1' -X POST "$AG$1" >/dev/null; }
check() { post /api/check; for _ in $(seq 1 60); do [ -n "$(sql "$1")" ] && return 0; sleep 1; done; return 1; }

push_build() { # name version [Dockerfile-suffix]
  if [ -n "${3:-}" ]; then
    printf 'FROM %s\n%s\n' "$IMG:latest" "$3" | docker build -q -t "$1" - >/dev/null
  else
    docker build -q -t "$1" --build-arg VERSION="$2" . >/dev/null
  fi
  local cur; cur=$(docker image inspect -f '{{.Id}}' $IMG:latest)
  docker tag "$1" $IMG:latest && docker push -q $IMG:latest >/dev/null
  docker tag "$cur" $IMG:latest # the host keeps running what it ran
}

# ---- B: a good update, applied through the helper ----
push_build e2e-mrdna-b e2e-b
B_ID=$(docker image inspect -f '{{.Id}}' e2e-mrdna-b)
check "SELECT id FROM updates WHERE key='$P/agent' AND status='notify'" || fail "no notify update for the agent"
row=$(sql "SELECT id, released_at FROM updates WHERE key='$P/agent' AND status='notify'")
id=${row%%|*}; rel=${row#*|}
[ -n "$rel" ] && [ "${rel:0:4}" -ge 2026 ] || fail "release time not recorded: '$rel'"
echo "ok: notify update #$id found, released $rel (in its cooldown)"

post "/api/updates/$id/now"
for _ in $(seq 1 20); do grep -q "mr-dna-self-update-$id" <<<"$(names)" && break; sleep 1; done
grep -q "mr-dna-self-update-$id" <<<"$(names)" || fail "no helper container started"
echo "ok: Update now on a notify row started helper mr-dna-self-update-$id"

for _ in $(seq 1 150); do
  st=$(sql "SELECT status FROM updates WHERE id=$id" 2>/dev/null || true)
  [ "$st" = applied ] && break; sleep 2
done
[ "$st" = applied ] || fail "self-update not recorded as applied (status '$st')"
for s in agent control; do
  [ "$(docker inspect -f '{{.Image}}' "$(docker compose -p $P -f "$DIR/compose.yml" ps -q $s)")" = "$B_ID" ] || fail "$s doesn't run build B"
done
for _ in $(seq 1 10); do grep -q mr-dna-self-update- <<<"$(names)" || break; sleep 1; done
grep -q mr-dna-self-update- <<<"$(names)" && fail "helper not removed"
[ -z "$(docker ps -a --filter name=_agent --format '{{.Names}}' | grep -E '^[0-9a-f]{12}_' || true)" ] || fail "compose leftover container"
echo "ok: both services run build B, update recorded applied, helper removed"
sql "SELECT msg FROM events WHERE msg LIKE '%self-update%' ORDER BY id DESC LIMIT 1"

# ---- C: a broken build, rolled back by the helper ----
push_build e2e-mrdna-c e2e-c 'HEALTHCHECK --interval=2s --timeout=2s --start-period=1s --retries=1 CMD ["false"]'
check "SELECT id FROM updates WHERE key='$P/agent' AND status='notify'" || fail "no update for build C"
id=$(sql "SELECT id FROM updates WHERE key='$P/agent' AND status='notify'")
post "/api/updates/$id/now"
for _ in $(seq 1 150); do
  st=$(sql "SELECT status FROM updates WHERE id=$id" 2>/dev/null || true)
  [ "$st" = rolled_back ] && break; sleep 2
done
[ "$st" = rolled_back ] || fail "broken self-update not recorded as rolled back (status '$st')"
wait_up || fail "agent not back after the rollback"
[ "$(docker inspect -f '{{.Image}}' "$(docker compose -p $P -f "$DIR/compose.yml" ps -q agent)")" = "$B_ID" ] || fail "agent not back on build B"
echo "ok: broken build C rolled back to B, recorded as rolled back"
sql "SELECT detail FROM updates WHERE id=$id"
echo "PASS"
