#!/usr/bin/env bash
# End-to-end test: a floating tag that keeps getting new builds still updates.
# Run on a machine you own, from the repo root (needs the host's Docker socket,
# host networking and a free 127.0.0.1:5057 and 18096):
#
#   tests/builds-e2e.sh
#
# The container runs build R (20 days old). Build A (10 days old) is pushed as
# :latest, then build B (3 days old). With a 7-day cooldown, Mr-DNA must offer
# A (past its cooldown) rather than B, deploy exactly A although the tag now
# points at B, then offer B with its own clock (not restarted).
set -euo pipefail
cd "$(dirname "$0")/.."
REG=127.0.0.1:5057
APP=$REG/builds-app
P=mrdna-builds
PW=e2e-password-123
DIR=$(mktemp -d)
AG=http://127.0.0.1:18096
MRDNA=mrdna-builds-e2e:test

cleanup() {
  docker rm -f mrdna-builds-agent mrdna-builds-registry >/dev/null 2>&1 || true
  docker compose -p $P -f "$DIR/compose.yml" down -v -t 1 >/dev/null 2>&1 || true
  docker rmi -f $APP:latest builds-app-r builds-app-a builds-app-b $MRDNA >/dev/null 2>&1 || true
  rm -rf "$DIR"
}
trap cleanup EXIT
fail() { echo "FAIL: $*"; docker logs --tail 30 mrdna-builds-agent 2>&1 || true; exit 1; }

# build NAME DAYS_AGO: an image whose recorded build time is DAYS_AGO days back.
build() {
  printf 'FROM busybox:1.37\nLABEL build=%s\nCMD ["sleep","3600"]\n' "$1" |
    docker build -q --build-arg SOURCE_DATE_EPOCH=$(($(date +%s) - $2 * 86400)) -t "builds-app-$1" - >/dev/null
}
# push NAME: push it as :latest without changing what the local :latest is;
# prints the digest the registry stored.
push() {
  local cur out
  cur=$(docker image inspect -f '{{.Id}}' $APP:latest 2>/dev/null || true)
  docker tag "builds-app-$1" $APP:latest
  out=$(docker push $APP:latest)
  if [ -n "$cur" ]; then docker tag "$cur" $APP:latest; fi
  grep -o 'digest: sha256:[0-9a-f]*' <<<"$out" | cut -d' ' -f2
}

docker run -d --name mrdna-builds-registry -p $REG:5000 registry:2.8.3 >/dev/null
build r 20 && build a 10 && build b 3
docker tag builds-app-r $APP:latest && docker push -q $APP:latest >/dev/null
docker build -q -t $MRDNA . >/dev/null

cat >"$DIR/compose.yml" <<EOF
services:
  app:
    image: $APP:latest
EOF
docker compose -p $P -f "$DIR/compose.yml" up -d --quiet-pull >/dev/null 2>&1
mkdir -p "$DIR/data"
docker run -d --name mrdna-builds-agent --network host --label mrdna.policy=ignore \
  -e MRDNA_HOST_NAME=builds -e MRDNA_CHECK_ON_START=false -e MRDNA_DEFAULT_POLICY=approve \
  -e MRDNA_UI_PASSWORD=$PW -e MRDNA_LISTEN=127.0.0.1:18096 -e MRDNA_STABLE_FOR=3s \
  -v /var/run/docker.sock:/var/run/docker.sock -v "$DIR:$DIR:ro" -v "$DIR/data:/data" $MRDNA >/dev/null
for _ in $(seq 1 60); do curl -fsS --max-time 2 $AG/healthz >/dev/null 2>&1 && break; sleep 1; done
echo "ok: app runs build R (20 days old), Mr-DNA running"

sql() { python3 -I -c 'import sqlite3,sys; c=sqlite3.connect("file:"+sys.argv[1]+"?mode=ro",uri=True); [print("|".join(map(str,r))) for r in c.execute(sys.argv[2])]' "$DIR/data/mrdna.db" "$1"; }
post() { curl -fsS --max-time 30 -u admin:$PW -H 'X-MrDNA: 1' -X POST "$AG$1" >/dev/null; }
# check: start a check, waiting out one that's still running (409).
check() {
  local code=
  for _ in $(seq 1 60); do
    code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 30 -u admin:$PW -H 'X-MrDNA: 1' -X POST "$AG/api/check")
    [ "$code" = 409 ] || break
    sleep 1
  done
  [ "$code" = 200 ] || fail "check: HTTP $code"
}
# wait_row SQL: wait for the query to return a value, print it.
wait_row() {
  local v=
  for _ in $(seq 1 60); do v=$(sql "$1" 2>/dev/null || true); [ -n "$v" ] && break; sleep 1; done
  echo "$v"
}

A=$(push a)
check
id=$(wait_row "SELECT id FROM updates WHERE key='$P/app' AND status='pending' AND to_digest='$A'")
[ -n "$id" ] || fail "build A ($A) not offered: $(sql "SELECT id,key,kind,status,to_digest,detail FROM updates WHERE key LIKE '$P/%'") builds: $(sql "SELECT image,digest,released_at FROM builds")"
echo "ok: build A (10 days old) offered as #$id"

B=$(push b)
[ "$A" != "$B" ] || fail "A and B have the same digest"
check
sleep 3
open=$(sql "SELECT id||':'||to_digest FROM updates WHERE key='$P/app' AND status IN ('pending','approved','notify')")
[ "$open" = "$id:$A" ] || fail "after build B (3 days old) the offer should still be A, got: $open"
n=$(sql "SELECT count(*) FROM builds")
[ "$n" -ge 3 ] || fail "build history has $n builds, want R, A and B"
echo "ok: build B pushed; still offering A (past its cooldown), not B (4 days left)"

post "/api/updates/$id/approve"
st=
for _ in $(seq 1 90); do st=$(sql "SELECT status FROM updates WHERE id=$id" 2>/dev/null || true); [ "$st" = applied ] && break; sleep 2; done
[ "$st" = applied ] || fail "A not applied (status '$st': $(sql "SELECT detail FROM updates WHERE id=$id"))"
cid=$(docker compose -p $P -f "$DIR/compose.yml" ps -q app)
img=$(docker inspect -f '{{.Image}}' "$cid")
grep -q "$A" <<<"$(docker image inspect -f '{{join .RepoDigests " "}}' "$img")" || fail "app doesn't run build A ($(docker image inspect -f '{{.RepoDigests}}' "$img"))"
[ "$(docker inspect -f '{{index .Config.Labels "build"}}' "$cid")" = a ] || fail "app's build label isn't a"
echo "ok: approve applied right away (no override needed), app runs exactly build A"

# After the update Mr-DNA re-checks: B is next, with its own (unrestarted) clock.
nid=$(wait_row "SELECT id FROM updates WHERE key='$P/app' AND status='pending' AND to_digest='$B'")
[ -n "$nid" ] || fail "build B not offered after A ($(sql "SELECT id,status,to_digest FROM updates"))"
rel=$(sql "SELECT released_at FROM updates WHERE id=$nid")
python3 -I -c 'import sys,datetime as d; r=d.datetime.fromisoformat(sys.argv[1].replace("Z","+00:00")); age=(d.datetime.now(d.timezone.utc)-r).days; sys.exit(0 if 2<=age<=4 else 1)' "$rel" ||
  fail "B's clock should start at its build (3 days ago), released_at=$rel"
echo "ok: build B offered next as #$nid, released $rel (4 days of cooldown left)"
echo "PASS"
