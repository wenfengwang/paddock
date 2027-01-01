#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# e2e-harnesses.sh
#
# Installs the harness CLIs pinned in harness-versions.json into a directory
# laid out as a paddock server home's harnesses, checks that each reports its
# pinned version, and prints the directory. The end-to-end scripts link their
# server's home to it, so the server runs the pinned CLIs and none on PATH.
# PADDOCK_E2E_HARNESSES picks the directory.

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

dir="${PADDOCK_E2E_HARNESSES:-${XDG_CACHE_HOME:-$HOME/.cache}/paddock/e2e-harnesses}"

reported() {
  PI_OFFLINE=1 PI_SKIP_VERSION_CHECK=1 "$1" --version 2>&1 | tr -s '[:space:]' ' ' || true
}

install() {
  local cli="$1" package="$2" version prefix bin got
  version="$(node -p "require('./harness-versions.json')['$cli']")"
  prefix="$dir/$cli@$version"
  bin="$prefix/node_modules/.bin/$cli"
  if [[ " $(reported "$bin") " != *" $version "* ]]; then
    rm -rf "$prefix"
    mkdir -p "$prefix"
    npm install --prefix "$prefix" --no-save --no-audit --no-fund "$package@$version" >&2
    if [[ -f "$prefix/node_modules/$package/install.cjs" ]]; then
      (cd "$prefix" && node "node_modules/$package/install.cjs") >&2
    fi
    got="$(reported "$bin")"
    if [[ " $got " != *" $version "* ]]; then
      echo "e2e-harnesses: $cli --version reported '$got', want $version" >&2
      exit 1
    fi
  fi
  echo "e2e-harnesses: $cli $version at $bin" >&2
}

install claude @anthropic-ai/claude-code
install codex @openai/codex
install pi @earendil-works/pi-coding-agent
echo "$dir"
