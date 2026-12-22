#!/usr/bin/env bash
# End-to-end test: updating a container that others share the network of
# (gluetun + `network_mode: service:gluetun`). Run on a machine you own, from
# the repo root (needs the host's Docker socket, host networking and a free
# 127.0.0.1:5056 and 18097):
#
#   tests/netns-e2e.sh
#
# A "vpn" service from a throwaway local registry, a compose service "app"
# with network_mode: service:vpn, and a plain container started with
# --network container:<vpn>. After Mr-DNA updates vpn, both must be recreated
# onto the new vpn container (with a network, not just loopback).
set -euo pipefail
cd "$(dirname "$0")/.."
REG=127.0.0.1:5056
VPN=$REG/netns-vpn
P=mrdna-netns
PW=e2e-password-123
DIR=$(mktemp -d)
AG=http://127.0.0.1:18097
MRDNA=mrdna-netns-e2e:test

cleanup() {
  docker rm -f mrdna-netns-plain mrdna-netns-agent mrdna-netns-registry >/dev/null 2>&1 || true
  docker compose -p $P -f "$DIR/compose.yml" down -v -t 1 >/dev/null 2>&1 || true
  docker rmi -f $VPN:latest $VPN:v2 netns-vpn-b netns-vpn-c netns-vpn-d $MRDNA >/dev/null 2>&1 || true
  rm -rf "$DIR"
}
trap cleanup EXIT
fail() { echo "FAIL: $*"; docker logs --tail 30 mrdna-netns-agent 2>&1 || true; exit 1; }

docker run -d --name mrdna-netns-registry -p $REG:5000 registry:2.8.3 >/dev/null
printf 'FROM busybox:1.37\nLABEL build=a\nCMD ["sleep","3600"]\n' | docker build -q -t $VPN:latest - >/dev/null
docker push -q $VPN:latest >/dev/null
docker build -q -t $MRDNA . >/dev/null

cat >"$DIR/compose.yml" <<EOF
services:
  vpn:
    image: $VPN:latest
  app:
    image: busybox:1.37
    command: ["sleep", "3600"]
    network_mode: service:vpn
    labels: { mrdna.policy: ignore }
EOF
docker compose -p $P -f "$DIR/compose.yml" up -d --quiet-pull >/dev/null 2>&1
docker run -d --name mrdna-netns-plain --label mrdna.policy=ignore \
  --network "container:$(docker compose -p $P -f "$DIR/compose.yml" ps -q vpn)" busybox:1.37 sleep 3600 >/dev/null
mkdir -p "$DIR/data"
docker run -d --name mrdna-netns-agent --network host --label mrdna.policy=ignore \
  -e MRDNA_HOST_NAME=netns -e MRDNA_CHECK_ON_START=false -e MRDNA_DEFAULT_POLICY=approve \
  -e MRDNA_UI_PASSWORD=$PW -e MRDNA_LISTEN=127.0.0.1:18097 -e MRDNA_STABLE_FOR=3s \
  -v /var/run/docker.sock:/var/run/docker.sock -v "$DIR:$DIR:ro" -v "$DIR/data:/data" $MRDNA >/dev/null
for _ in $(seq 1 60); do curl -fsS --max-time 2 $AG/healthz >/dev/null 2>&1 && break; sleep 1; done
echo "ok: vpn + app (service:vpn) + plain (container:vpn) + Mr-DNA running"

has_net() { grep -q eth0 <<<"$(docker exec "$1" ip -o link 2>&1)"; }
if ! has_net ${P}-app-1 || ! has_net mrdna-netns-plain; then fail "dependents have no network before the update"; fi

printf 'FROM busybox:1.37\nLABEL build=b\nCMD ["sleep","3600"]\n' | docker build -q -t netns-vpn-b - >/dev/null
cur=$(docker image inspect -f '{{.Id}}' $VPN:latest)
docker tag netns-vpn-b $VPN:latest && docker push -q $VPN:latest >/dev/null && docker tag "$cur" $VPN:latest

sql() { python3 -I -c 'import sqlite3,sys; c=sqlite3.connect("file:"+sys.argv[1]+"?mode=ro",uri=True); [print("|".join(map(str,r))) for r in c.execute(sys.argv[2])]' "$DIR/data/mrdna.db" "$1"; }
post() { curl -fsS --max-time 10 -u admin:$PW -H 'X-MrDNA: 1' -X POST "$AG$1" >/dev/null; }
post /api/check
id=
for _ in $(seq 1 60); do id=$(sql "SELECT id FROM updates WHERE key='$P/vpn' AND status='pending'" 2>/dev/null || true); [ -n "$id" ] && break; sleep 1; done
[ -n "$id" ] || fail "no update found for vpn"
post "/api/updates/$id/now"
st=
for _ in $(seq 1 90); do st=$(sql "SELECT status FROM updates WHERE id=$id" 2>/dev/null || true); [ "$st" = applied ] && break; sleep 2; done
[ "$st" = applied ] || fail "vpn update not applied (status '$st': $(sql "SELECT detail FROM updates WHERE id=$id"))"
detail=$(sql "SELECT detail FROM updates WHERE id=$id")
[ -z "$detail" ] || fail "applied with a warning: $detail"
echo "ok: vpn updated"

new=$(docker compose -p $P -f "$DIR/compose.yml" ps -q vpn)
for c in ${P}-app-1 mrdna-netns-plain; do
  mode=$(docker inspect -f '{{.HostConfig.NetworkMode}}' "$c")
  [[ "$mode" == "container:$new"* ]] || fail "$c still on the old namespace ($mode)"
  has_net "$c" || fail "$c has no network after the update"
done
echo "ok: app (compose) and plain container recreated onto the new vpn, both have a network"

# ---- the compose file now names another tag (a git pull nobody deployed) ----
printf 'FROM busybox:1.37\nLABEL build=c\nCMD ["sleep","3600"]\n' | docker build -q -t netns-vpn-c - >/dev/null
docker tag netns-vpn-c $VPN:v2 && docker push -q $VPN:v2 >/dev/null && docker rmi $VPN:v2 >/dev/null
sed -i "s|image: $VPN:latest|image: $VPN:v2|" "$DIR/compose.yml" # Mr-DNA sees it read-only
post /api/check
id=
for _ in $(seq 1 60); do id=$(sql "SELECT id FROM updates WHERE key='$P/vpn' AND kind='file' AND status='pending'" 2>/dev/null || true); [ -n "$id" ] && break; sleep 1; done
[ -n "$id" ] || fail "compose file change not offered ($(sql "SELECT kind,status,to_tag FROM updates WHERE key='$P/vpn'"))"
rel=$(sql "SELECT released_at FROM updates WHERE id=$id")
[ -n "$rel" ] || fail "file update has no release time"
echo "ok: compose file change offered as update #$id (latest → v2, released $rel)"
post "/api/updates/$id/now"
st=
for _ in $(seq 1 90); do st=$(sql "SELECT status FROM updates WHERE id=$id" 2>/dev/null || true); [ "$st" = applied ] && break; sleep 2; done
[ "$st" = applied ] || fail "file update not applied (status '$st': $(sql "SELECT detail FROM updates WHERE id=$id"))"
new=$(docker compose -p $P -f "$DIR/compose.yml" ps -q vpn)
[ "$(docker inspect -f '{{.Config.Image}}' "$new")" = "$VPN:v2" ] || fail "vpn doesn't run $VPN:v2"
for c in ${P}-app-1 mrdna-netns-plain; do
  has_net "$c" || fail "$c has no network after the file update"
done
echo "ok: vpn runs v2 as the file says, dependents still have a network"

# ---- a new version tag, but the compose file is read-only: blocked, not failed ----
printf 'FROM busybox:1.37\nLABEL build=d\nCMD ["sleep","3600"]\n' | docker build -q -t netns-vpn-d - >/dev/null
docker tag netns-vpn-d $VPN:v3 && docker push -q $VPN:v3 >/dev/null && docker rmi $VPN:v3 >/dev/null
post /api/check
id=
for _ in $(seq 1 60); do id=$(sql "SELECT id FROM updates WHERE key='$P/vpn' AND to_tag='v3' AND status='blocked'" 2>/dev/null || true); [ -n "$id" ] && break; sleep 1; done
[ -n "$id" ] || fail "v2 → v3 with a read-only compose file not blocked ($(sql "SELECT kind,status,to_tag,detail FROM updates WHERE key='$P/vpn'"))"
grep -q "read-only to Mr-DNA" <<<"$(sql "SELECT detail FROM updates WHERE id=$id")" || fail "blocked without the read-only reason: $(sql "SELECT detail FROM updates WHERE id=$id")"
if curl -fsS --max-time 10 -u admin:$PW -H 'X-MrDNA: 1' -X POST "$AG/api/updates/$id/now" >/dev/null 2>&1; then fail "Update now on a blocked update was accepted"; fi
echo "ok: v2 → v3 shown as blocked (read-only compose file), Update refused"
echo "PASS"
