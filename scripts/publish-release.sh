#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
immutable="public, max-age=31536000, immutable"
short="public, max-age=60"

die() {
  echo "publish-release: $*" >&2
  exit 1
}

usage() {
  echo "usage: publish-release.sh cli VERSION DIR" >&2
  echo "       publish-release.sh go VERSION TIME MODULE=DIR..." >&2
  exit 2
}

[[ -n "${R2_ENDPOINT:-}" && -n "${R2_BUCKET:-}" ]] || die "R2_ENDPOINT and R2_BUCKET are required"
[[ $# -ge 2 ]] || usage
mode="$1"
version="$2"
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "invalid version '$version'; want X.Y.Z"
shift 2

s3() { aws --endpoint-url "$R2_ENDPOINT" "$@"; }
exists() { s3 s3api head-object --bucket "$R2_BUCKET" --key "$1" >/dev/null 2>&1; }
put() { s3 s3 cp --cache-control "$3" --content-type "$4" --only-show-errors "$1" "s3://$R2_BUCKET/$2"; }

if command -v sha256sum >/dev/null 2>&1; then
  check_sums() { sha256sum --check --quiet SHA256SUMS; }
else
  check_sums() { shasum -a 256 --check --quiet SHA256SUMS; }
fi

publish_cli() {
  [[ $# -eq 1 && -d "$1" ]] || usage
  local dir="$1" prefix="paddock/v$version" tmp current newest f
  exists "$prefix/SHA256SUMS" && die "$prefix is already published; released versions are immutable"
  (cd "$dir" && check_sums) || die "$dir does not match its SHA256SUMS"
  for f in "$dir"/paddock-* "$dir"/paddockd-*; do
    put "$f" "$prefix/${f##*/}" "$immutable" application/octet-stream
  done
  put "$dir/SHA256SUMS" "$prefix/SHA256SUMS" "$immutable" "text/plain; charset=utf-8"

  current="$(s3 s3 cp "s3://$R2_BUCKET/paddock/latest.json" - 2>/dev/null |
    sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' || true)"
  newest="$(printf '%s\n%s\n' "$version" "$current" | sed '/^$/d' | sort -V | tail -n 1)"
  if [[ "$newest" != "$version" ]]; then
    echo "publish-release: paddock $version published; latest stays $current"
    return
  fi
  tmp="$(mktemp -d)"
  printf '{"version":"%s"}\n' "$version" >"$tmp/latest.json"
  put "$root/scripts/install.sh" install.sh "$short" "text/x-shellscript; charset=utf-8"
  put "$tmp/latest.json" paddock/latest.json "$short" application/json
  rm -rf "$tmp"
  echo "publish-release: paddock $version published and latest"
}

publish_go() {
  [[ $# -ge 2 ]] || usage
  local at="$1" out spec path dir args=() ext type
  shift
  out="$(mktemp -d)"
  for spec in "$@"; do
    path="${spec%%=*}"
    dir="${spec#*=}"
    [[ -n "$path" && -n "$dir" && "$spec" == *=* ]] || usage
    exists "go/$path/@v/v$version.zip" && die "go/$path@v$version is already published; released versions are immutable"
    mkdir -p "$out/$path/@v"
    s3 s3 cp --only-show-errors "s3://$R2_BUCKET/go/$path/@v/list" "$out/$path/@v/list" >/dev/null 2>&1 || true
    args+=("$path=$(cd "$dir" && pwd)")
  done
  (cd "$root/tools" && go run ./modproxy -version "v$version" -time "$at" -out "$out" "${args[@]}")
  for spec in "$@"; do
    path="${spec%%=*}"
    for ext in info mod zip; do
      case "$ext" in
        info) type=application/json ;;
        mod) type="text/plain; charset=utf-8" ;;
        zip) type=application/zip ;;
      esac
      put "$out/$path/@v/v$version.$ext" "go/$path/@v/v$version.$ext" "$immutable" "$type"
    done
  done
  for spec in "$@"; do
    path="${spec%%=*}"
    put "$out/$path/@v/list" "go/$path/@v/list" "$short" "text/plain; charset=utf-8"
  done
  rm -rf "$out"
  echo "publish-release: Go modules at v$version published"
}

case "$mode" in
  cli) publish_cli "$@" ;;
  go) publish_go "$@" ;;
  *) usage ;;
esac
