#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
config="${PADDOCK_CONFIG_DIR:-$root/config}"
releases="${PADDOCK_RELEASE_DIR:-$root/bin/releases}"
e2b_cli="@e2b/cli@2.24.0"
instabox_cli="instabox@0.8.443"

die() {
  echo "build-sandbox-image: $*" >&2
  exit 1
}

name="paddock-sandbox"
version="0.1.$(date -u +%Y%m%d%H%M%S)"
provider="e2b"
image_ref=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --name | --version | --provider | --image-ref)
      [[ $# -ge 2 && -n "$2" ]] || die "$1 needs a value"
      case "$1" in
        --name) name="$2" ;;
        --version) version="$2" ;;
        --provider) provider="$2" ;;
        --image-ref) image_ref="$2" ;;
      esac
      shift 2
      ;;
    -h | --help)
      sed -n '2,/^set -euo/p' "${BASH_SOURCE[0]}" | sed '$d; s/^# \{0,1\}//'
      exit 0
      ;;
    *) die "unknown argument $1" ;;
  esac
done
[[ "$name" =~ ^[a-z0-9_-]+$ ]] || die "template name '$name' must hold only lowercase letters, digits, dashes, and underscores"
[[ "$version" =~ ^[0-9A-Za-z.+-]+$ && "$version" != "." && "$version" != ".." ]] || die "invalid version '$version'"

case "$provider" in
  e2b)
    [[ -z "$image_ref" ]] || die "--image-ref is for --provider instabox"
    keyfile="$config/e2bapikey"
    [[ -s "$keyfile" ]] || die "$keyfile is missing or empty"
    E2B_API_KEY="$(head -n 1 "$keyfile" | tr -d '\r\n')"
    [[ -n "$E2B_API_KEY" ]] || die "$keyfile is missing or empty"
    export E2B_API_KEY
    ;;
  instabox)
    [[ -n "$image_ref" ]] || die "--provider instabox needs --image-ref, the registry reference to push the image to"
    command -v docker >/dev/null || die "--provider instabox needs docker to build and push the image"
    if [[ -z "${INSTABOX_API_KEY:-}" ]]; then
      keyfile="$config/instaboxapikey"
      [[ -s "$keyfile" ]] || die "set INSTABOX_API_KEY or write $keyfile"
      INSTABOX_API_KEY="$(head -n 1 "$keyfile" | tr -d '\r\n')"
    fi
    [[ -n "$INSTABOX_API_KEY" ]] || die "INSTABOX_API_KEY is empty"
    export INSTABOX_API_KEY
    ;;
  *) die "--provider must be e2b or instabox, not $provider" ;;
esac

ctx="$(mktemp -d)"
trap 'rm -rf "$ctx"' EXIT
cp "$root/deploy/sandbox/Dockerfile" "$root/deploy/sandbox/posix-profile.sh" "$root/harness-versions.json" "$ctx/"
echo "build-sandbox-image: building paddockd $version for linux/amd64"
(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-X main.version=$version" -o "$ctx/paddockd" ./cmd/paddockd)

if [[ "$provider" == instabox ]]; then
  echo "build-sandbox-image: building and pushing $image_ref"
  docker build --platform linux/amd64 -t "$image_ref" -f "$ctx/Dockerfile" "$ctx"
  docker push "$image_ref"
  snapshot="$name-${version//+/-}"
  echo "build-sandbox-image: importing $image_ref as the InstaBox snapshot $snapshot"
  out="$(npx --yes "$instabox_cli" snapshot import "$image_ref" --name "$snapshot" --no-entrypoint --json)"
  id="$(printf '%s' "$out" | node -e '
let s = "";
process.stdin.on("data", (d) => (s += d)).on("end", () => {
  const r = JSON.parse(s);
  const v = r.snapshot && typeof r.snapshot === "object" ? r.snapshot.id : r.snapshot;
  if (typeof v === "string") console.log(v);
});')"
  [[ "$id" == sn_* || "$id" == im_* ]] || die "the import named no snapshot: $out"
  record="instabox-sandbox-image"
else
echo "build-sandbox-image: building E2B template $name"
npx --yes "$e2b_cli" template create "$name" --path "$ctx" --dockerfile Dockerfile \
  --cpu-count 2 --memory-mb 4096

id="$(npx --yes "$e2b_cli" template list --format json | NAME="$name" node -e '
let s = "";
process.stdin.on("data", (d) => (s += d)).on("end", () => {
  const name = process.env.NAME;
  const t = JSON.parse(s).find((t) =>
    (t.names || []).some((n) => n === name || n.endsWith("/" + name)));
  if (t && t.templateId) console.log(t.templateId);
});')"
[[ -n "$id" ]] || die "template $name is not in the E2B template list after the build"
record="sandbox-image"
fi

mkdir -p "$releases/paddockd/$version"
cp "$ctx/paddockd" "$releases/paddockd/$version/paddockd"
chmod 0755 "$releases/paddockd/$version/paddockd"

umask 077
mkdir -p "$config"
printf '%s\n' "$id" >"$config/$record"
printf '%s\n' "$version" >"$config/daemon-release-version"
if [[ "$provider" == instabox ]]; then
  printf '%s\n' "$image_ref" >"$config/instabox-image-ref"
fi
echo "build-sandbox-image: $provider image $name ($id) with paddockd $version; recorded in ${config}/$record and daemon-release-version"
