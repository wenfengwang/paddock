#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

jobs=(license go gen images sdk-js race scripts)
# The packages that run many goroutines, which the race shard tests.
race_packages=(
  internal/daemon
  internal/gatewaysvc/eventstore
  internal/gatewaysvc/projection
  internal/gatewaysvc/link
  agentsdk/internal/adaptercore
  agentsdk/internal/claudeadapter
  agentsdk/internal/codexadapter
  agentsdk/internal/nativeadapter
  agentsdk/internal/piadapter
  harness
)

mark() {
  printf -v "run_${1//-/_}" true
}

everything() {
  local job
  for job in "${jobs[@]}"; do
    mark "$job"
  done
}

select_for() {
  local f="$1" p
  case "$f" in
  .github/* | scripts/ci-changes.sh)
    everything
    return
    ;;
  esac
  mark license
  case "$f" in
  design/spec/261-core-model.md | design/spec/264-api-and-sdk.md | design/spec/351-agent-directory.md) mark go ;;
  docs/* | design/*) ;;
  *) mark go ;;
  esac
  case "$f" in
  deploy/* | api/* | cmd/* | internal/* | agentsdk/* | harness/* | sdk/go/* | go.mod | go.sum | harness-versions.json | .dockerignore)
    mark images
    ;;
  esac
  if [[ "$f" != */* && "$f" == *.go ]]; then
    mark images
  fi
  case "$f" in
  api/* | tools/* | sdk/* | harness/* | scripts/gen.sh | docs/api-reference/* | agentsdk/proto/* | internal/proto/* | internal/agentdir/primitives/* | go.mod | go.sum) mark gen ;;
  esac
  case "$f" in
  sdk/js/* | api/* | design/spec/261-core-model.md | design/spec/351-agent-directory.md | internal/* | cmd/paddock/* | cmd/paddockd/* | agentsdk/* | harness/* | go.mod | go.sum) mark sdk-js ;;
  esac
  for p in "${race_packages[@]}"; do
    if [[ "$f" == "$p"/* ]]; then
      mark race
    fi
  done
  case "$f" in
  scripts/*) mark scripts ;;
  esac
}

case "${1:-}" in
--race-packages)
  printf '%s\n' "${race_packages[@]}"
  exit
  ;;
--all)
  everything
  ;;
*)
  any=false
  while IFS= read -r f; do
    [[ -n "$f" ]] || continue
    any=true
    select_for "$f"
  done
  [[ "$any" == true ]] || everything
  ;;
esac

for job in "${jobs[@]}"; do
  var="run_${job//-/_}"
  echo "$job=${!var:-false}"
done
