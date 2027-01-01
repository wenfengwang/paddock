#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only

set -eu

die() {
  printf 'paddock install: %s\n' "$*" >&2
  exit 1
}

base="${PADDOCK_INSTALL_URL:-https://dl.paddockai.dev}"
base="${base%/}"

kernel="$(uname -s)"
machine="$(uname -m)"
case "$kernel" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) die "unsupported operating system $kernel; paddock runs on macOS and Linux" ;;
esac
case "$machine" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) die "unsupported architecture $machine; paddock runs on amd64 and arm64" ;;
esac

command -v curl >/dev/null 2>&1 || die "curl is required"
if command -v sha256sum >/dev/null 2>&1; then
  sha256() { sha256sum "$1" | awk '{ print $1 }'; }
elif command -v shasum >/dev/null 2>&1; then
  sha256() { shasum -a 256 "$1" | awk '{ print $1 }'; }
else
  die "sha256sum or shasum is required"
fi

version="${PADDOCK_VERSION:-}"
if [ -z "$version" ]; then
  latest="$(curl -fsSL "$base/paddock/latest.json")" ||
    die "cannot read the latest version from $base/paddock/latest.json"
  version="$(printf '%s' "$latest" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
  [ -n "$version" ] || die "$base/paddock/latest.json names no version"
fi
version="${version#v}"
case "$version" in
  "" | *[!0-9A-Za-z.+-]*) die "invalid version '$version'" ;;
esac
release="v$version"
url="$base/paddock/$release"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT INT TERM

echo "Downloading paddock $version and paddockd for $os/$arch"
curl -fsSL -o "$tmp/SHA256SUMS" "$url/SHA256SUMS" ||
  die "cannot download $url/SHA256SUMS; is $release published?"
for bin in paddock paddockd; do
  name="$bin-$os-$arch"
  curl -fsSL -o "$tmp/$name" "$url/$name" || die "cannot download $url/$name"
  want="$(awk -v n="$name" '$2 == n || $2 == "*" n { print $1 }' "$tmp/SHA256SUMS")"
  [ -n "$want" ] || die "SHA256SUMS of $release lists no $name"
  got="$(sha256 "$tmp/$name")"
  [ "$got" = "$want" ] || die "checksum mismatch for $name: got $got, want $want; nothing installed"
  chmod 0755 "$tmp/$name"
done
echo "Checksum verified: SHA-256 matches SHA256SUMS"

dir="${PADDOCK_INSTALL_DIR:-}"
if [ -z "$dir" ]; then
  if [ -d /usr/local/bin ] && [ -w /usr/local/bin ]; then
    dir=/usr/local/bin
  else
    dir="$HOME/.local/bin"
  fi
fi
mkdir -p "$dir" || die "cannot create $dir"
mv "$tmp/paddock-$os-$arch" "$dir/paddock" || die "cannot install into $dir"
mv "$tmp/paddockd-$os-$arch" "$dir/paddockd" || die "cannot install into $dir"

echo "Installed paddock $version to $dir/paddock and $dir/paddockd"
case ":$PATH:" in
  *":$dir:"*) ;;
  *)
    echo
    echo "$dir is not on your PATH. Add it with:"
    echo "  export PATH=\"$dir:\$PATH\""
    ;;
esac
echo
echo "Next, start a local server:"
echo "  paddock server start"
echo "or log in to a deployment, at its login URL:"
echo "  paddock auth login --url URL"
