#!/usr/bin/env bash
# End-to-end test: stacks from git (MRDNA_GIT_PULL) and push webhooks.
# Run on a machine you own, from the repo root (needs the host's Docker
# socket, host networking, internet for apk, and a free 127.0.0.1:5058,
# 2223 and 18095):
#
#   tests/git-e2e.sh
#
# A throwaway ssh git server holds a stacks repository; the host's checkout
# of it runs an app at v1. A commit upstream moves it to v2 and a signed
# webhook tells Mr-DNA: it pulls over ssh with a deploy key, offers v2 as a
# compose file update, applies it, and leaves the checkout clean. A new v3
# tag in the registry then shows as blocked (change it in git, not here).
set -euo pipefail
cd "$(dirname "$0")/.."
REG=127.0.0.1:5058
APP=$REG/gitapp
P=mrdna-git
PW=e2e-password-123
SECRET=e2e-webhook-secret-0123456789
DIR=$(mktemp -d)
AG=http://127.0.0.1:18095
MRDNA=mrdna-git-e2e:test
GITSSH="ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -i $DIR/keys/id -p 2223"

cleanup() {
  docker rm -f mrdna-git-agent mrdna-git-registry mrdna-git-server >/dev/null 2>&1 || true
  docker compose -p $P -f "$DIR/stacks/compose.yml" down -v -t 1 >/dev/null 2>&1 || true
  docker rmi -f $APP:v1 $APP:v2 $APP:v3 $MRDNA >/dev/null 2>&1 || true
  # files the agent (root in its container) created in the checkout
  docker run --rm -v "$DIR:/d" alpine:3.24 rm -rf /d/stacks /d/data >/dev/null 2>&1 || true
  rm -rf "$DIR"
}
trap cleanup EXIT
fail() {
  echo "FAIL: $*"
  docker logs --tail 40 mrdna-git-agent 2>&1 || true
  sql "SELECT key, level, msg FROM events ORDER BY id DESC LIMIT 15" 2>/dev/null || true
  exit 1
}

# ---- registry with v1 and v2 of the app ----
docker run -d --name mrdna-git-registry -p $REG:5000 registry:2.8.3 >/dev/null
for v in v1 v2; do
  printf 'FROM busybox:1.37\nLABEL v=%s\nCMD ["sleep","3600"]\n' $v | docker build -q -t $APP:$v - >/dev/null
  docker push -q $APP:$v >/dev/null
done
docker rmi $APP:v2 >/dev/null

# ---- ssh git server with a bare repository, a deploy key for Mr-DNA ----
mkdir -p "$DIR/keys" "$DIR/srv"
ssh-keygen -q -t ed25519 -N '' -f "$DIR/keys/id"
cp "$DIR/keys/id.pub" "$DIR/srv/authorized_keys"
docker run -d --name mrdna-git-server --network host -v "$DIR/srv:/seed:ro" alpine:3.24 sh -c '
  apk add --no-cache -q openssh git >/dev/null &&
  adduser -D -s /usr/bin/git-shell git && passwd -u git >/dev/null 2>&1; echo "git:*" | chpasswd -e >/dev/null 2>&1;
  install -d -o git -m 700 /home/git/.ssh && install -o git -m 600 /seed/authorized_keys /home/git/.ssh/authorized_keys &&
  mkdir -p /srv/git && git init -q --bare -b main /srv/git/stacks.git && chown -R git /srv/git &&
  ssh-keygen -A >/dev/null && exec /usr/sbin/sshd -D -e -p 2223 -o ListenAddress=127.0.0.1 -o PasswordAuthentication=no' >/dev/null
for _ in $(seq 1 60); do GIT_SSH_COMMAND="$GITSSH" git ls-remote ssh://git@127.0.0.1:2223/srv/git/stacks.git >/dev/null 2>&1 && break; sleep 1; done
GIT_SSH_COMMAND="$GITSSH" git ls-remote ssh://git@127.0.0.1:2223/srv/git/stacks.git >/dev/null 2>&1 || fail "git server didn't come up"

g() { GIT_SSH_COMMAND="$GITSSH" git -c user.name=e2e -c user.email=e2e@example.com -c commit.gpgsign=false "$@"; }
g clone -q ssh://git@127.0.0.1:2223/srv/git/stacks.git "$DIR/upstream" 2>/dev/null
printf 'services:\n  app:\n    image: %s:v1\n' $APP >"$DIR/upstream/compose.yml"
g -C "$DIR/upstream" add compose.yml && g -C "$DIR/upstream" commit -qm "app v1" && g -C "$DIR/upstream" push -q origin HEAD:main 2>/dev/null
g clone -q ssh://git@127.0.0.1:2223/srv/git/stacks.git "$DIR/stacks" 2>/dev/null
docker compose -p $P -f "$DIR/stacks/compose.yml" up -d --quiet-pull >/dev/null 2>&1
echo "ok: git server, host checkout and app v1 running"

# ---- Mr-DNA with git pull and a webhook secret ----
docker build -q -t $MRDNA . >/dev/null
mkdir -p "$DIR/data"
docker run -d --name mrdna-git-agent --network host --label mrdna.policy=ignore \
  -e MRDNA_HOST_NAME=git -e MRDNA_CHECK_ON_START=false -e MRDNA_DEFAULT_POLICY=notify \
  -e MRDNA_UI_PASSWORD=$PW -e MRDNA_LISTEN=127.0.0.1:18095 -e MRDNA_STABLE_FOR=3s \
  -e MRDNA_GIT_PULL=true -e MRDNA_GIT_SSH_KEY=/keys/id -e MRDNA_WEBHOOK_SECRET=$SECRET \
  -v /var/run/docker.sock:/var/run/docker.sock -v "$DIR/stacks:$DIR/stacks" -v "$DIR/keys:/keys:ro" \
  -v "$DIR/data:/data" $MRDNA >/dev/null
for _ in $(seq 1 60); do curl -fsS --max-time 2 $AG/healthz >/dev/null 2>&1 && break; sleep 1; done

sql() { python3 -I -c 'import sqlite3,sys; c=sqlite3.connect("file:"+sys.argv[1]+"?mode=ro",uri=True); [print("|".join(map(str,r))) for r in c.execute(sys.argv[2])]' "$DIR/data/mrdna.db" "$1"; }
post() { curl -fsS --max-time 30 -u admin:$PW -H 'X-MrDNA: 1' -X POST "$AG$1" >/dev/null; }
hook() { # hook BODY [SECRET]: a GitHub-style signed push; prints the HTTP status
  local sig
  sig=$(printf '%s' "$1" | openssl dgst -sha256 -hmac "${2:-$SECRET}" -r | cut -d' ' -f1)
  curl -s -o /dev/null -w '%{http_code}' --max-time 10 -X POST -H 'X-GitHub-Event: push' \
    -H "X-Hub-Signature-256: sha256=$sig" --data-binary "$1" $AG/hooks/git
}
wait_row() {
  local v=
  for _ in $(seq 1 60); do v=$(sql "$1" 2>/dev/null || true); [ -n "$v" ] && break; sleep 1; done
  echo "$v"
}
post /api/check
for _ in $(seq 1 60); do grep -q 'check finished' <<<"$(docker logs mrdna-git-agent 2>&1)" && break; sleep 1; done
grep -q '^\[127.0.0.1\]:2223 ' <<<"$(docker exec mrdna-git-agent cat /data/git/known_hosts 2>/dev/null)" || fail "ssh never reached the git server (no known_hosts entry)"
errs=$(sql "SELECT msg FROM events WHERE key LIKE 'git:%' AND level='error'")
[ -z "$errs" ] || fail "git pull failed: $errs"
echo "ok: Mr-DNA pulled $DIR/stacks over ssh with the deploy key (host key saved, no errors)"

# ---- a bad signature is refused ----
BODY='{"repository":{"full_name":"git/stacks"}}'
[ "$(hook "$BODY" wrong-secret-0123456789)" = 401 ] || fail "badly signed webhook not refused"
echo "ok: badly signed webhook refused (401)"

# ---- upstream moves to v2; the webhook makes Mr-DNA pull, then offer and apply it ----
sed -i "s|$APP:v1|$APP:v2|" "$DIR/upstream/compose.yml"
g -C "$DIR/upstream" commit -qam "app v2" && g -C "$DIR/upstream" push -q origin HEAD:main 2>/dev/null
[ "$(hook "$BODY")" = 202 ] || fail "signed webhook not accepted"
id=$(wait_row "SELECT id FROM updates WHERE key='$P/app' AND kind='file' AND status='notify'")
[ -n "$id" ] || fail "v2 from git not offered ($(sql "SELECT kind,status,to_tag,detail FROM updates WHERE key='$P/app'"))"
[ "$(git -C "$DIR/stacks" rev-parse HEAD)" = "$(git -C "$DIR/upstream" rev-parse HEAD)" ] || fail "checkout not pulled"
echo "ok: webhook → pulled the commit → compose file update #$id (v1 → v2)"
post "/api/updates/$id/now"
st=
for _ in $(seq 1 90); do st=$(sql "SELECT status FROM updates WHERE id=$id" 2>/dev/null || true); [ "$st" = applied ] && break; sleep 2; done
[ "$st" = applied ] || fail "v2 not applied (status '$st': $(sql "SELECT detail FROM updates WHERE id=$id"))"
cid=$(docker compose -p $P -f "$DIR/stacks/compose.yml" ps -q app)
[ "$(docker inspect -f '{{.Config.Image}}' "$cid")" = "$APP:v2" ] || fail "app doesn't run v2"
[ -z "$(git -C "$DIR/stacks" status --porcelain)" ] || fail "Mr-DNA left changes in the checkout: $(git -C "$DIR/stacks" status --porcelain)"
echo "ok: app runs v2, checkout clean (nothing edited)"

# ---- a v3 tag appears in the registry: blocked, the change belongs in git ----
printf 'FROM busybox:1.37\nLABEL v=v3\nCMD ["sleep","3600"]\n' | docker build -q -t $APP:v3 - >/dev/null
docker push -q $APP:v3 >/dev/null
post /api/check
bid=$(wait_row "SELECT id FROM updates WHERE key='$P/app' AND to_tag='v3' AND status='blocked'")
[ -n "$bid" ] || fail "v3 not blocked ($(sql "SELECT kind,status,to_tag,detail FROM updates WHERE key='$P/app'"))"
grep -q "which Mr-DNA pulls" <<<"$(sql "SELECT detail FROM updates WHERE id=$bid")" || fail "blocked without the git reason"
[ -z "$(git -C "$DIR/stacks" status --porcelain)" ] || fail "checkout changed"
echo "ok: v3 shown as blocked (the tag lives in git), checkout untouched"
echo "PASS"
