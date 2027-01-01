#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

langs=("$@")
if [[ ${#langs[@]} -eq 0 ]]; then
  langs=(go cli)
fi

work="$(mktemp -d)"
server=""
cleanup() {
  if [[ -n "$server" ]]; then
    exec 3>&-
    wait "$server" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

go test -c -o "$work/sdkserver.test" ./internal/apitest/sdkserver
mkdir "$work/tmp"
mkfifo "$work/stdin"
(cd internal/apitest/sdkserver &&
  PADDOCK_SDK_SERVER="$work/server.json" TMPDIR="$work/tmp" \
    exec "$work/sdkserver.test" -test.run '^TestServe$' -test.timeout 0 <"$work/stdin") &
server=$!
exec 3>"$work/stdin"
for _ in $(seq 1 600); do
  [[ -s "$work/server.json" ]] && break
  if ! kill -0 "$server" 2>/dev/null; then
    echo "the SDK test server exited" >&2
    exit 1
  fi
  sleep 0.5
done
PADDOCK_INTEGRATION_URL="$(jq -r .baseUrl "$work/server.json")"
PADDOCK_INTEGRATION_CREDENTIAL="$(jq -r .credential "$work/server.json")"
PADDOCK_INTEGRATION_PROJECT="$(jq -r .project "$work/server.json")"
export PADDOCK_INTEGRATION_URL PADDOCK_INTEGRATION_CREDENTIAL PADDOCK_INTEGRATION_PROJECT

for lang in "${langs[@]}"; do
  case "$lang" in
  go) (cd sdk/go/paddock && go test -tags integration -count=1 -v -run Integration ./...) ;;
  cli) go test -tags integration -count=1 -v -run Integration ./cmd/paddock ;;
  *)
    echo "usage: scripts/sdk-integration.sh [go] [cli]" >&2
    exit 2
    ;;
  esac
done
