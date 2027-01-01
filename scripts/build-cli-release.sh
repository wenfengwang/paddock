#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out="${PADDOCK_CLI_RELEASE_DIR:-$root/bin/cli-release}"

die() {
  echo "build-cli-release: $*" >&2
  exit 1
}

version="0.0.0-dev.$(date -u +%Y%m%d%H%M%S)"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      [[ $# -ge 2 && -n "$2" ]] || die "$1 needs a value"
      version="$2"
      shift 2
      ;;
    -h | --help)
      sed -n '2,/^set -euo/p' "${BASH_SOURCE[0]}" | sed '$d; s/^# \{0,1\}//'
      exit 0
      ;;
    *) die "unknown argument $1" ;;
  esac
done
[[ "$version" =~ ^[0-9A-Za-z.+-]+$ && "$version" != "." && "$version" != ".." && "$version" != latest ]] ||
  die "invalid version '$version'"

if command -v sha256sum >/dev/null 2>&1; then
  sha256() { sha256sum "$@"; }
elif command -v shasum >/dev/null 2>&1; then
  sha256() { shasum -a 256 "$@"; }
else
  die "sha256sum or shasum is required"
fi

dir="$out/$version"
mkdir -p "$dir"
cp "$root/internal/modelcatalog/paddock-models.yaml" "$dir/"
names=(paddock-models.yaml)
for target in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
  os="${target%/*}"
  arch="${target#*/}"
  for bin in paddock paddockd paddock-admin; do
    echo "build-cli-release: building $bin $version for $os/$arch"
    (cd "$root" && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
      -ldflags "-s -w -X main.version=$version" -o "$dir/$bin-$os-$arch" "./cmd/$bin")
    chmod 0755 "$dir/$bin-$os-$arch"
    names+=("$bin-$os-$arch")
  done
done
(cd "$dir" && sha256 "${names[@]}" >SHA256SUMS)

echo "build-cli-release: paddock, paddockd and paddock-admin $version in ${dir#"$root"/}"
