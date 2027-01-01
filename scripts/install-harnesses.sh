#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

claude_version="$(node -p "require('./harness-versions.json').claude")"
codex_version="$(node -p "require('./harness-versions.json').codex")"
pi_version="$(node -p "require('./harness-versions.json').pi")"

mkdir -p .tools
pnpm add --dir .tools "@anthropic-ai/claude-code@${claude_version}" "@openai/codex@${codex_version}" "@earendil-works/pi-coding-agent@${pi_version}"
(cd .tools && node node_modules/@anthropic-ai/claude-code/install.cjs)

bin="$root/.tools/node_modules/.bin"
check() {
  local name="$1" want="$2" out
  out="$(PI_OFFLINE=1 PI_SKIP_VERSION_CHECK=1 "$bin/$name" --version)"
  if ! printf '%s\n' "$out" | tr -s '[:space:]' '\n' | grep -qx -- "$want"; then
    echo "install-harnesses: $name --version reported '$out', want $want" >&2
    exit 1
  fi
  echo "$name $want installed at $bin/$name"
}
check claude "$claude_version"
check codex "$codex_version"
check pi "$pi_version"
