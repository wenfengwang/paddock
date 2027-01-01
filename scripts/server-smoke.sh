#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

work="$(mktemp -d)"
smoke_env=()
follow=""
cleanup() {
  [[ -n "$follow" ]] && kill "$follow" 2>/dev/null || true
  if [[ -x "$work/bin/paddock" ]]; then
    env "${smoke_env[@]}" "$work/bin/paddock" server stop --home "$work/paddock" --yes >/dev/null 2>&1 || true
  fi
  if [[ -n "${PADDOCK_SMOKE_KEEP:-}" ]]; then
    mkdir -p "$PADDOCK_SMOKE_KEEP"
    cp -r "$work/paddock/logs" "$work"/events-*.log "$PADDOCK_SMOKE_KEEP/" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

mkdir -p "$work/bin" "$work/home" "$work/config" "$work/paddock"
tags=fakeharness
if [[ "${PADDOCK_SMOKE_REAL:-}" == 1 ]]; then
  tags=""
fi
CGO_ENABLED=0 go build -o "$work/bin/paddock" ./cmd/paddock
CGO_ENABLED=0 go build -tags "$tags" -o "$work/bin/paddockd" ./cmd/paddockd

mkdir "$work/tools"
tools=(sh bash git ps cat env kill sleep ls mkdir mv rm tar xz gzip uname id)
if [[ "${PADDOCK_SMOKE_REAL:-}" == 1 ]]; then
  tools+=(claude)
fi
for tool in "${tools[@]}"; do
  if p="$(command -v "$tool")"; then
    ln -s "$p" "$work/tools/$tool"
  fi
done
path="$work/bin:$work/tools"

port="${PADDOCK_SMOKE_PORT:-18580}"
grpc_port="${PADDOCK_SMOKE_GRPC_PORT:-19580}"
smoke_env=(
  "PATH=$path"
  "HOME=$work/home"
  "XDG_CONFIG_HOME=$work/config"
  "PADDOCK_DAEMON_BIN=$work/bin/paddockd"
)
for var in TMPDIR; do
  if [[ -n "${!var:-}" ]]; then
    smoke_env+=("$var=${!var}")
  fi
done
paddock() { env "${smoke_env[@]}" "$work/bin/paddock" "$@"; }
scripts/server-config.sh "$work/paddock/paddock-server.yaml" "$port" "$grpc_port"

prompt="${PADDOCK_SMOKE_PROMPT:-hello}"

wait_turn() {
  local agent="$1" after="$2"
  local log="$work/events-$after.log"
  env "${smoke_env[@]}" "$work/bin/paddock" events stream "$agent" --json --local >"$log" 2>&1 &
  follow=$!
  for _ in $(seq 1 "${PADDOCK_SMOKE_WAIT:-120}"); do
    if [[ "$(grep -c '"session.turn.ended"' "$log" || true)" -gt "$after" ]]; then
      kill "$follow" 2>/dev/null || true
      wait "$follow" 2>/dev/null || true
      follow=""
      grep '"session.turn.ended"' "$log" | tail -1
      return 0
    fi
    if ! kill -0 "$follow" 2>/dev/null; then
      echo "paddock events stream exited:" >&2
      cat "$log" >&2
      return 1
    fi
    sleep 1
  done
  echo "no session.turn.ended in time:" >&2
  cat "$log" >&2
  return 1
}

echo "== server start"
paddock server start --home "$work/paddock"
echo "== a request without a credential is refused"
base="http://127.0.0.1:$port/v1"
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$base/sessions/ses_01h455vb4pex5vsknk084sn02q/messages" \
  -H 'Origin: https://example.com' -H 'Content-Type: application/json' -d '{"message":{"content":"hi"}}')"
if [[ "$code" != 401 ]]; then
  echo "a POST without Authorization answered $code, want 401" >&2
  exit 1
fi
key="$(jq -r .credential "$work/config/paddock/server/credentials")"
project="$(jq -r .project "$work/config/paddock/server/credentials")"
code="$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $key" "$base/projects/$project/agents?limit=1")"
if [[ "$code" != 200 ]]; then
  echo "a GET with the saved key answered $code, want 200" >&2
  exit 1
fi
echo "== the runtime's instances: local is the default"
instances="$(curl -s -H "Authorization: Bearer $key" "$base/projects/$project/sandbox-providers" | jq -c '[.data[] | {id, scope, default}]')"
if [[ "$instances" != '[{"id":"local","scope":"deployment","default":true}]' ]]; then
  echo "the sandbox providers are $instances, want only the local default" >&2
  exit 1
fi
echo "== templates create examples/hello"
paddock templates create examples/hello --local
echo "== agents create --template hello@1"
agent="$(paddock agents create --template hello@1 --json --local | jq -r .id)"
echo "agent $agent"
echo "== sessions create with its first message"
session="$(paddock sessions create "$agent" --message "$prompt" --json --local | jq -r .session.id)"
echo "session $session"
echo "== events stream until session.turn.ended"
wait_turn "$agent" 0 | grep -q '"completed"'
echo "== exec"
paddock exec "$agent" --local -- sh -c 'echo smoke-exec' | grep -q smoke-exec
echo "== server stop"
paddock server stop --home "$work/paddock" --yes
echo "== server start"
paddock server start --home "$work/paddock"
echo "== sessions send"
paddock sessions send "$session" "$prompt" --local >/dev/null
wait_turn "$agent" 1 | grep -q '"completed"'
echo "== server stop"
paddock server stop --home "$work/paddock" --yes
if [[ -n "$(ls "$work/paddock/agents" 2>/dev/null)" ]] && pgrep -f "$work/paddock/agents" >/dev/null; then
  echo "a sandbox process outlived the server" >&2
  exit 1
fi
echo "server smoke passed"
