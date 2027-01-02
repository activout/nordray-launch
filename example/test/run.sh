#!/usr/bin/env bash
# Runs the example in Docker as it would run in production: nordray-launch as process 1, with a volume.
set -euo pipefail
cd "$(dirname "$0")/../.."
id=nordray-launch-test-$$
work=$(mktemp -d)
cleanup() {
  docker rm -f "$id" "$id-issuer" > /dev/null 2>&1 || true
  docker volume rm "$id" > /dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
fail() { echo "FAILED: $*"; docker logs "$id" 2>&1 | tail -20; exit 1; }
expect() { [[ "$2" == *"$3"* ]] || fail "$1: expected $3, got $2"; echo "ok: $1"; }

docker build -q -t nordray-launch:test . > /dev/null
docker build -q --build-arg LAUNCH=nordray-launch:test --build-arg SOURCE_VERSION=image -t "$id" example > /dev/null
# The app shares the issuer's network, since an issuer without https must be on localhost.
docker run -d --name "$id-issuer" -p 127.0.0.1::8080 -p 127.0.0.1::8082 -p 127.0.0.1::9000 -v "$PWD/example/test/issuer.mjs:/issuer.mjs:ro" \
  node:26-alpine node /issuer.mjs > /dev/null

mkdir -m 755 "$work/vault" && cp example/test/one.kdbx "$work/vault/app.kdbx" && chmod 644 "$work/vault/app.kdbx"

start() { # The rest are options to docker run.
  docker rm -f "$id" > /dev/null 2>&1 || true
  docker run -d --name "$id" --network "container:$id-issuer" -e LAUNCH_ISSUER=http://localhost:9000 \
    -e LAUNCH_AUDIENCE=http://app:8080 -e LAUNCH_REPOSITORY=example/app -e 'LAUNCH_REF=refs/tags/v*' \
    -v "$work/vault:/vault:ro" -e NORDRAY_VAULT_FILE=/vault/app.kdbx \
    -e "NORDRAY_VAULT_KEYFILE=$(base64 < example/test/test.keyx | tr -d '\n')" \
    -e 'LAUNCH_CHECK=nordray-vault -- nordray-launch noop' "$@" "$id" > /dev/null
  locate
}
locate() {
  app=http://$(docker port "$id-issuer" 8080 | head -1)
  for _ in $(seq 50); do curl -fs -m 5 "$app/healthz" > /dev/null && return; sleep 0.2; done
  fail "the app does not answer"
}
post() { # path, commit, other curl options. Prints the launcher's answer, or the outcome when it accepts.
  local token answer deploy
  token=$(docker exec "$id-issuer" wget -qO- "http://localhost:9000/token?ref=refs/tags/v1&sha=$2")
  answer=$(curl -sS -X POST -H "Authorization: Bearer $token" -H 'Prefer: respond-async' "${@:3}" "$app/_launch/$1")
  deploy=$(jq -r '.token // empty' <<< "$answer" 2> /dev/null || true)
  while [ "$deploy" ]; do
    answer=$(curl -sS -H "Authorization: Bearer $deploy" "$app/_launch/status")
    [[ $answer != *'"done":false'* ]] && break
    sleep 0.1
  done
  echo "$answer"
}
upload() { tar -C "$2" -czf "$work/release.tgz" . && post release "$1" --data-binary "@$work/release.tgz"; }

check() { # The action's answer for the running container.
  : > "$work/output"
  GITHUB_OUTPUT="$work/output" INPUT_STEP=check INPUT_URL=$1 INPUT_FILES=example/Dockerfile INPUT_BASE_IMAGE="" \
    action/action.sh > /dev/null 2>&1 || fail "the action's check failed"
  grep "^$2=" "$work/output"
}

action_upload() { # commit, directory: the action's upload step, through a proxy that does not wait for a slow start.
  ACTIONS_ID_TOKEN_REQUEST_URL="http://$(docker port "$id-issuer" 9000 | head -1)/token?json=1&ref=refs/tags/v1&sha=$1" \
    ACTIONS_ID_TOKEN_REQUEST_TOKEN=x INPUT_STEP=upload INPUT_URL="http://$(docker port "$id-issuer" 8082 | head -1)" \
    INPUT_PATH=$2 WAIT_SECONDS=${WAIT_SECONDS:-20} action/action.sh 2>&1 && echo "exit 0"
}

for url in "file://$PWD/LICENSE#" http://app.example.com https://user@app.example.com https://app.example.com/path \
  'https://app.example.com?' 'https://app.example.com#' $'https://app.example.com\nx' -K/dev/null "" \
  'https://app[0-9].example.com' 'https://app.example.com:[8000-8002]' 'https://[1-3]' 'https://{a,b}.example.com'; do
  if INPUT_STEP=check INPUT_URL=$url INPUT_FILES=LICENSE INPUT_BASE_IMAGE="" GITHUB_OUTPUT=/dev/null action/action.sh > "$work/output" 2>&1 ||
    ! grep -q '^::error::url must be' "$work/output"; then fail "the action accepts the URL $url"; fi
done
echo "ok: refuses other URLs than an app's"

a=$(printf 'a%.0s' {1..40}) b=$(printf 'b%.0s' {1..40})
start -v "$id:/data"
expect "needs an image when nothing answers" "$(check http://127.0.0.1:1 kind)" kind=image
expect "needs an image when another one runs" "$(check "$app" kind)" kind=image
start -v "$id:/data" -e "LAUNCH_HASH=$(check "$app" hash | cut -d= -f2)"
expect "needs no image when the hash is the same" "$(check "$app" kind)" kind=release
expect "starts the app in the image" "$(curl -s "$app/")" '"release":"image","visits":1'
expect "sees the volume" "$(curl -s "$app/_launch/version")" '"volume":true'

# One request after the other from here to the end of the swaps. None may fail.
touch "$work/probe"
( while [ -e "$work/probe" ]; do curl -s -o /dev/null -m 20 -w '%{http_code} %{time_total}\n' "$app/healthz"; done > "$work/codes" ) &
probe=$!
curl -sN "$app/stream" > "$work/stream" & stream=$!
expect "swaps in a release" "$(upload "$a" example/app)" '"ok":true'
expect "runs it with the data kept" "$(curl -s "$app/")" "\"release\":\"$a\",\"visits\":2"
mkdir "$work/bad" && echo 'process.exit(1)' > "$work/bad/server.mjs"
expect "refuses a broken release" "$(upload "$b" "$work/bad")" '"ok":false'
expect "runs the one before" "$(curl -s "$app/healthz")" "ok $a"
expect "has the secret" "$(curl -s "$app/")" '"secret":5'
cat example/test/two.kdbx > "$work/vault/app.kdbx"
expect "restarts" "$(post restart "$a")" '"ok":true'
expect "has the changed secret" "$(curl -s "$app/")" '"secret":12'
echo damaged > "$work/vault/app.kdbx"
expect "does not restart with a damaged vault" "$(post restart "$a")" 'LAUNCH_CHECK failed'
cat example/test/two.kdbx > "$work/vault/app.kdbx"
rm "$work/probe"; wait "$probe"; kill "$stream" 2> /dev/null || true
if grep -v '^200 ' "$work/codes"; then fail "requests failed"; fi
echo "ok: none of $(wc -l < "$work/codes" | tr -d ' ') requests failed, the slowest took $(sort -k2 -n "$work/codes" | tail -1 | cut -d' ' -f2) s"
[ -s "$work/stream" ] || fail "nothing was streamed"

mkdir "$work/slow" "$work/slowbad"
{ echo 'await new Promise((done) => setTimeout(done, 4000));'; cat example/app/server.mjs; } > "$work/slow/server.mjs"
echo 'setTimeout(() => process.exit(1), 4000)' > "$work/slowbad/server.mjs"
fails() { # what, result, error
  expect "$1" "$2" "::error::$3"
  if [[ $2 == *"exit 0"* ]]; then fail "$1: the action reports success"; fi
}
c=$(printf 'c%.0s' {1..40}) d=$(printf 'd%.0s' {1..40})
expect "the action waits for a slow release longer than a proxy does" "$(action_upload "$c" "$work/slow" || true)" "exit 0"
expect "it runs" "$(curl -s "$app/healthz")" "ok $c"
fails "the action tells why a slow release failed" "$(action_upload "$b" "$work/slowbad" || true)" "It failed: the app ended: exit status 1"
expect "the one before runs" "$(curl -s "$app/healthz")" "ok $c"
fails "the action passes on a refusal" "$(mkdir "$work/none" && action_upload "$b" "$work/none" || true)" "The launcher did not accept it (HTTP 500)"

action_upload "$d" "$work/slow" > "$work/killed" & action=$!
for _ in $(seq 50); do grep -q Accepted "$work/killed" && break; sleep 0.1; done
docker kill "$id" > /dev/null && docker start "$id" > /dev/null
wait "$action" || true
fails "the action fails when the container restarts meanwhile" "$(cat "$work/killed")" "The container restarted during the deploy"
locate
expect "the one before the restart runs" "$(curl -s "$app/healthz")" "ok $c"
WAIT_SECONDS=3 action_upload "$d" "$work/slow" > "$work/killed" & action=$!
for _ in $(seq 50); do grep -q Accepted "$work/killed" && break; sleep 0.1; done
docker kill "$id" > /dev/null
wait "$action" || true
fails "the action fails when the container does not come back" "$(cat "$work/killed")" "The launcher has stopped answering"
docker start "$id" > /dev/null
locate
expect "the action deploys a quick release" "$(action_upload "$a" example/app)" "exit 0"
mkdir "$work/bin"
printf '#!/usr/bin/env bash\n[[ $* != */_launch/release* ]] || sleep 4\nexec %s "$@"\n' "$(command -v curl)" > "$work/bin/curl"
chmod +x "$work/bin/curl"
expect "the time that an upload takes is not counted as silence" \
  "$(PATH=$work/bin:$PATH WAIT_SECONDS=3 action_upload "$d" example/app || true)" "exit 0"

started=$(docker logs "$id" 2>&1 | grep -c 'running release')
began=$SECONDS
docker restart -t 30 "$id" > /dev/null
locate
expect "keeps the release when the container restarts" "$(curl -s "$app/healthz")" "ok $d"
[ $((SECONDS - began)) -lt 15 ] || fail "stopping took too long"
[ "$(docker logs "$id" 2>&1 | grep -c 'running release')" = $((started + 1)) ] || fail "did not restart once"

docker exec "$id" sh -c '(sh -c "sleep 1 & exec sleep 0.1" &)'; sleep 12
expect "leaves no dead processes" "zombies: $(docker exec "$id" ps -o stat | grep -c '^Z')" "zombies: 0"

start -e "LAUNCH_HASH=$(check "$app" hash | cut -d= -f2)"
expect "sees that there is no volume" "$(curl -s "$app/_launch/version")" '"volume":false'
expect "needs an image without a volume" "$(check "$app" kind)" kind=image
expect "refuses uploads without one" "$(upload "$a" example/app)" "deploy an image"

# 110 MB, of which 100 are kept for the app: the example fits, 20 MB more does not.
start --tmpfs /data:size=110m,mode=1777 -e "LAUNCH_HASH=$(check "$app" hash | cut -d= -f2)"
expect "uploads to a small volume" "$(upload "$a" example/app)" '"ok":true'
cp -R example/app "$work/large" && head -c 20000000 /dev/urandom > "$work/large/large"
expect "refuses a release that would fill it" "$(upload "$b" "$work/large")" "the volume is too full"
expect "leaves nothing of it" "$(docker exec "$id" ls /data/releases | tr '\n' ' ')" "$a current "
expect "needs no image while there is room" "$(check "$app" kind)" kind=release
docker exec "$id" sh -c 'head -c 20000000 /dev/zero > /data/fill'
expect "needs an image when there is none" "$(check "$app" kind)" kind=image
docker exec "$id" sh -c 'cat /dev/zero > /data/fill' 2> /dev/null || true
expect "answers on a full volume" "$(curl -s "$app/healthz")" "ok $a"
expect "restarts on a full volume" "$(post restart "$a")" '"ok":true'
