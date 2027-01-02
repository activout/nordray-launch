#!/usr/bin/env bash
# The steps of action.yml. Source: action/ in github.com/activout/nordray-launch.
set -euo pipefail
url=${INPUT_URL%/}
# Only an origin, so that curl cannot be made to read a file or another path, or send the token to several hosts: it
# expands [0-9] and {a,b}. Over http, others on the network could replace the release. The value is not printed: it could
# hold workflow commands.
if ! [[ $url =~ ^https://([A-Za-z0-9._-]+|\[[0-9A-Fa-f:.]+\])(:[0-9]+)?$ || $url =~ ^http://(localhost|127\.0\.0\.1)(:[0-9]+)?$ ]]; then
  echo "::error::url must be https://<host>, without a path (http only for localhost)"
  exit 1
fi
protocol="=${url%%:*}"

check() {
  local base="" hash version kind=image
  if [ -n "$INPUT_BASE_IMAGE" ]; then
    base=$(docker buildx imagetools inspect "$INPUT_BASE_IMAGE" --format '{{.Manifest.Digest}}')
  fi
  local -a files
  read -r -d '' -a files <<< "$INPUT_FILES" || true
  # sha256sum fails when a file is missing, and names each file next to its own hash.
  hash=$(sha256sum -- "${files[@]}")
  hash=$(printf '%s\n%s\n' "$base" "$hash" | sha256sum | cut -c1-16)
  version=$(curl -fsS --proto "$protocol" -m 10 --retry 2 "$url/_launch/version" || true)
  # Compared as text: with no input, older versions of jq -e report success.
  if [ "$(jq -r --arg hash "$hash" '.hash == $hash and .volume' <<< "$version" 2> /dev/null)" = true ]; then
    kind=release
    if [ "$(jq -r .room <<< "$version")" = false ]; then
      kind=image
      echo "::warning::The volume is too full for a release, so an image is deployed, with downtime. Extend the volume."
    fi
  fi
  echo "Running: ${version:-no answer}"
  echo "This commit: $hash, so deploy: $kind"
  { echo "hash=$hash"; echo "kind=$kind"; } >> "$GITHUB_OUTPUT"
}

get_token() {
  if [ -z "${ACTIONS_ID_TOKEN_REQUEST_URL:-}" ]; then
    echo "::error::No OIDC token. GitHub: permissions: id-token: write. Forgejo: enable-openid-connect: true."
    exit 1
  fi
  token=$(curl -fsS -G --data-urlencode "audience=$url" -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
    "$ACTIONS_ID_TOKEN_REQUEST_URL" | jq -r .value)
  echo "::add-mask::$token"
}

# The tokens go through a file descriptor rather than the arguments, which other processes can read.
call() { # token, other curl options. Prints the answer and then, on a line of its own, the status.
  curl -sS --proto "$protocol" -H @<(printf 'Authorization: Bearer %s\n' "$1") -w '\n%{http_code}' "${@:2}"
}

# The launcher answers at once with a token for this deploy, since a proxy may not wait for a slow start. The outcome is
# then asked for until it is known. The launcher limits the time that a deploy takes; here, only the time without an answer
# is limited.
deploy() { # path, other curl options
  local answer status error deploy silent
  answer=$(call "$token" -m 300 -X POST -H 'Prefer: respond-async' "${@:2}" "$url/_launch/$1") || answer+=$'\nno connection'
  status=${answer##*$'\n'}
  if [ "$status" != 202 ]; then
    echo "${answer%$'\n'*}"
    echo "::error::The launcher did not accept it (HTTP $status)"
    return 1
  fi
  deploy=$(jq -r .token <<< "${answer%$'\n'*}")
  echo "::add-mask::$deploy"
  echo "Accepted. Waiting for the app to start."
  silent=$SECONDS
  while [ $((SECONDS - silent)) -lt "${WAIT_SECONDS:-120}" ]; do
    answer=$(call "$deploy" -m 10 "$url/_launch/status" 2> /dev/null) || true
    status=${answer##*$'\n'}
    answer=${answer%$'\n'*}
    if [ "$status" = 404 ]; then
      echo "::error::The container restarted during the deploy, so the outcome is unknown. Run the job again."
      return 1
    fi
    case $status:$(jq -r .done <<< "$answer" 2> /dev/null) in
      200:true)
        echo "$answer"
        [ "$(jq -r .ok <<< "$answer")" = true ] && return
        error=$(jq -r .error <<< "$answer" | tr '\r\n' '  ')
        echo "::error::It failed: $error"
        return 1
        ;;
      200:false) silent=$SECONDS ;;
    esac
    sleep 1
  done
  echo "::error::The launcher has stopped answering (HTTP ${status:-none}), so the outcome is unknown. Run the job again when it answers."
  return 1
}

case $INPUT_STEP in
  check) check ;;
  upload)
    archive=$(mktemp)
    trap 'rm -f "$archive"' EXIT
    tar -C "$INPUT_PATH" -czf "$archive" .
    get_token
    deploy release -H 'Content-Type: application/gzip' --data-binary "@$archive"
    ;;
  restart)
    get_token
    deploy restart
    ;;
  *) echo "::error::step must be check, upload or restart"; exit 1 ;;
esac
