#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# e2e-matrix.sh [go test flags]
#
# Runs the cross-protocol smoke matrix of design/spec/811 section 10.3 against
# a paddock server it starts, with the pinned harness CLIs and the real
# vendors. Every model call goes through the server's model endpoint and the
# matrix's relay in the test process: the harnesses reach the endpoint through
# it and the endpoint reaches each vendor through it, so the matrix records
# both legs and injects the vendors' errors.

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

for var in ANTHROPIC_API_KEY OPENAI_API_KEY GEMINI_API_KEY; do
  [[ -n "${!var:-}" ]] || {
    echo "e2e-matrix: set $var" >&2
    exit 1
  }
done

cache="${XDG_CACHE_HOME:-$HOME/.cache}/paddock"
mkdir -p "$cache"
out="${PADDOCK_E2E_MATRIX_OUT:-$(mktemp -d -p "$cache" e2e-matrix-out.XXXXXX)}"
mkdir -p "$out"
# Not under the system temporary directory: Codex creates no helper binaries
# there, and on its fallback metadata it calls apply_patch through them.
work="$(mktemp -d -p "$cache" e2e-matrix.XXXXXX)"
server=""
cleanup() {
  if [[ -n "$server" ]]; then
    kill "$server" 2>/dev/null || true
    wait "$server" 2>/dev/null || true
  fi
  pkill -f -- "$work/home/agents/" 2>/dev/null || true
  cp -r "$work/home/logs" "$out/server-logs" 2>/dev/null || true
  rm -rf "$work" || true
  echo "e2e-matrix: evidence in $out" >&2
}
trap cleanup EXIT

CGO_ENABLED=0 go build -o "$work/bin/paddock" ./cmd/paddock
CGO_ENABLED=0 go build -o "$work/bin/paddockd" ./cmd/paddockd

harnesses="$(scripts/e2e-harnesses.sh)"
mkdir -p "$work/home"
ln -s "$harnesses" "$work/home/harnesses"

port="${PADDOCK_E2E_PORT:-18680}"
grpc_port="${PADDOCK_E2E_GRPC_PORT:-19680}"
relay="127.0.0.1:${PADDOCK_E2E_RELAY_PORT:-18695}"
config="$work/home/paddock-server.yaml"
PADDOCK_ANTHROPIC_MODELS="${PADDOCK_E2E_MATRIX_ANTHROPIC_MODELS:-claude-sonnet-5-5, claude-opus-5-5}" \
  PADDOCK_OPENAI_MODELS="${PADDOCK_E2E_MATRIX_OPENAI_MODELS:-gpt-5.5}" \
  PADDOCK_GEMINI_MODELS="${PADDOCK_E2E_MATRIX_GEMINI_MODELS:-gemini-4-hydrogen, gemini-4-carbon}" \
  ANTHROPIC_BASE_URL="http://$relay/vendor/anthropic" OPENAI_BASE_URL="http://$relay/vendor/openai" \
  GEMINI_BASE_URL="http://$relay/vendor/gemini" PADDOCK_MODELS_PUBLIC_URL="http://$relay/harness" \
  scripts/server-config.sh "$config" "$port" "$grpc_port" "${PADDOCK_E2E_POSTGRES_PORT:-15432}"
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

env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u GEMINI_API_KEY -u ANTHROPIC_AUTH_TOKEN \
  PADDOCK_E2E=1 PADDOCK_E2E_MATRIX=1 PADDOCK_INGRESS_URL="http://127.0.0.1:$port" PADDOCK_CREDENTIAL="$key" \
  PADDOCK_E2E_MATRIX_RELAY="$relay" PADDOCK_E2E_MATRIX_ENDPOINT="http://127.0.0.1:$port/models" \
  PADDOCK_E2E_MATRIX_ANTHROPIC_URL="${ANTHROPIC_BASE_URL:-https://api.anthropic.com}" \
  PADDOCK_E2E_MATRIX_OPENAI_URL="${OPENAI_BASE_URL:-https://api.openai.com}" \
  PADDOCK_E2E_MATRIX_GEMINI_URL="${GEMINI_BASE_URL:-https://generativelanguage.googleapis.com}" \
  PADDOCK_E2E_MATRIX_OUT="$out" \
  go test -tags e2e -count=1 -v -timeout 4h -run '^TestCrossProtocol' ./e2e/ "$@"
