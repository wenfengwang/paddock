#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

for var in ANTHROPIC_API_KEY OPENAI_API_KEY; do
  [[ -n "${!var:-}" ]] || {
    echo "e2e-local: set $var" >&2
    exit 1
  }
done
{ read -r claude && read -r gpt; } <e2e/release-models.txt

work="$(mktemp -d)"
server=""
cleanup() {
  if [[ -n "$server" ]]; then
    kill "$server" 2>/dev/null || true
    wait "$server" 2>/dev/null || true
  fi
  if [[ -n "${PADDOCK_E2E_KEEP:-}" ]]; then
    mkdir -p "$PADDOCK_E2E_KEEP"
    cp -r "$work/home/logs" "$PADDOCK_E2E_KEEP/" 2>/dev/null || true
  fi
  pkill -f -- "$work/home/agents/" 2>/dev/null || true
  rm -rf "$work" || true
}
trap cleanup EXIT

CGO_ENABLED=0 go build -o "$work/bin/paddock" ./cmd/paddock
CGO_ENABLED=0 go build -o "$work/bin/paddockd" ./cmd/paddockd
harnesses="$(scripts/e2e-harnesses.sh)"
mkdir -p "$work/home"
ln -s "$harnesses" "$work/home/harnesses"

port="${PADDOCK_E2E_PORT:-18680}"
grpc_port="${PADDOCK_E2E_GRPC_PORT:-19680}"
config="$work/home/paddock-server.yaml"
PADDOCK_ANTHROPIC_MODELS="$claude, paddock-missing-anthropic, paddock-unknown" PADDOCK_OPENAI_MODELS="$gpt, paddock-missing-openai" \
  scripts/server-config.sh "$config" "$port" "$grpc_port" "${PADDOCK_E2E_POSTGRES_PORT:-15432}"
unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_BASE_URL ANTHROPIC_CUSTOM_HEADERS OPENAI_API_KEY OPENAI_BASE_URL
PADDOCK_DAEMON_BIN="$work/bin/paddockd" \
  "$work/bin/paddock" server run --home "$work/home" >"$work/server.out" 2>&1 &
server=$!
for _ in $(seq 120); do
  curl -fs -o /dev/null "http://127.0.0.1:$port/healthz" && break
  kill -0 "$server" 2>/dev/null || {
    cat "$work/server.out" >&2
    exit 1
  }
  sleep 1
done
key="$(sed -n 's/.*deployment_secret: "\([^"]*\)".*/\1/p' "$config")"

status=0
PADDOCK_E2E=1 PADDOCK_INGRESS_URL="http://127.0.0.1:$port" PADDOCK_CREDENTIAL="$key" \
  PADDOCK_E2E_LOCAL_ANTHROPIC_MODEL="$claude" PADDOCK_E2E_LOCAL_OPENAI_MODEL="$gpt" \
  go test -tags e2e -count=1 -v -timeout 45m ./e2e/ "$@" || status=$?
if [[ "$status" -ne 0 ]]; then
  echo "== the server's log" >&2
  tail -n 200 "$work/home/logs/server.log" >&2 || true
fi
exit "$status"
