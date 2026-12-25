#!/usr/bin/env bash
# The steps of action.yml.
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

post() {
  if [ -z "${ACTIONS_ID_TOKEN_REQUEST_URL:-}" ]; then
    echo "::error::No OIDC token. GitHub: permissions: id-token: write. Forgejo: enable-openid-connect: true."
    exit 1
  fi
  local token
  token=$(curl -fsS -G --data-urlencode "audience=$url" -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
    "$ACTIONS_ID_TOKEN_REQUEST_URL" | jq -r .value)
  echo "::add-mask::$token"
  # The token goes through a file descriptor rather than the arguments, which other processes can read.
  curl -sS --proto "$protocol" --fail-with-body -m 300 -X POST -H @<(printf 'Authorization: Bearer %s\n' "$token") "$@"
}

case $INPUT_STEP in
  check) check ;;
  upload)
    archive=$(mktemp)
    trap 'rm -f "$archive"' EXIT
    tar -C "$INPUT_PATH" -czf "$archive" .
    post -H 'Content-Type: application/gzip' --data-binary "@$archive" "$url/_launch/release"
    ;;
  restart) post "$url/_launch/restart" ;;
  *) echo "::error::step must be check, upload or restart"; exit 1 ;;
esac
