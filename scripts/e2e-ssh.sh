#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
admin_user=e2eadmin
login_user=paddock

machine() {
  for var in PADDOCK_E2E_SSH_DIR PADDOCK_E2E_SSH_HOST PADDOCK_E2E_SSH_HOST_KEY; do
    [[ -n "${!var:-}" ]] || {
      echo "e2e-ssh: set $var" >&2
      exit 1
    }
  done
  local dir="$PADDOCK_E2E_SSH_DIR" host="$PADDOCK_E2E_SSH_HOST"
  printf '%s %s\n' "$host" "$PADDOCK_E2E_SSH_HOST_KEY" >"$dir/known_hosts"
  local ssh_opts=(-o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=10
    -o "UserKnownHostsFile=$dir/known_hosts" -i "$dir/admin")
  admin() { ssh "${ssh_opts[@]}" "$admin_user@$host" "$@"; }

  local i
  for i in $(seq 60); do
    admin true 2>/dev/null && break
    [[ $i -lt 60 ]] || {
      echo "e2e-ssh: $host does not accept $admin_user" >&2
      exit 1
    }
    sleep 5
  done

  local goarch
  case "$(admin dpkg --print-architecture)" in
    amd64) goarch=amd64 ;;
    arm64) goarch=arm64 ;;
    *) echo "e2e-ssh: the machine's architecture is not amd64 or arm64" >&2 && exit 1 ;;
  esac
  CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go build -o "$dir/paddockd" ./cmd/paddockd
  ssh-keygen -q -t ed25519 -N '' -C paddock-runtime -f "$dir/runtime"

  local remote
  remote="$(admin mktemp -d)"
  scp -q "${ssh_opts[@]}" deploy/ssh/setup-machine.sh harness-versions.json "$dir/paddockd" "$admin_user@$host:$remote/"
  admin sudo -n bash "$remote/setup-machine.sh" "$remote/harness-versions.json" "$remote/paddockd" "$login_user" \
    "'$(cat "$dir/runtime.pub")'"
  admin rm -rf "$remote"

  PADDOCK_E2E_SSH_USER="$login_user" PADDOCK_E2E_SSH_KEY="$dir/runtime" PADDOCK_E2E_SSH_PADDOCKD="$dir/paddockd" \
    go test -tags e2e -count=1 -v -timeout 30m -run Machine ./internal/runtimesvc/ssh/ "$@"
}

if [[ "${1:-}" == machine ]]; then
  shift
  machine "$@"
  exit
fi

project="${PADDOCK_E2E_GCP_PROJECT:?set it to the GCP project of the throwaway VM}"
zone="${PADDOCK_E2E_GCP_ZONE:-us-west1-b}"
address="${PADDOCK_E2E_SSH_ADDRESS:-external}"
read -r -a runner <<<"${PADDOCK_E2E_SSH_RUNNER:-bash -c}"
[[ $project != *prod* ]] || {
  echo "e2e-ssh: $project looks like a production project" >&2
  exit 1
}
case "$address" in
  external) ip_field='networkInterfaces[0].accessConfigs[0].natIP' ;;
  internal) ip_field='networkInterfaces[0].networkIP' ;;
  *) echo "e2e-ssh: PADDOCK_E2E_SSH_ADDRESS is external or internal" >&2 && exit 1 ;;
esac
gc() { gcloud --project "$project" --quiet "$@"; }

vm="paddock-e2e-ssh-$(date +%s)"
dir="$("${runner[@]}" 'd="$(mktemp -d)" && ssh-keygen -q -t ed25519 -N "" -C e2eadmin -f "$d/admin" && echo "$d"')"
admin_pub="$("${runner[@]}" "cat '$dir/admin.pub'")"
cleanup() {
  gc compute instances delete "$vm" --zone "$zone" >/dev/null 2>&1 || echo "e2e-ssh: delete $vm in $project by hand" >&2
  "${runner[@]}" "rm -rf '$dir'" || true
}
trap cleanup EXIT

gc compute instances create "$vm" --zone "$zone" --machine-type e2-standard-2 \
  --image-family debian-12 --image-project debian-cloud --boot-disk-size 20GB \
  --labels purpose=paddock-e2e-ssh \
  --metadata "^;^enable-oslogin=FALSE;block-project-ssh-keys=TRUE;enable-guest-attributes=TRUE;ssh-keys=$admin_user:$admin_pub" \
  >/dev/null
host="$(gc compute instances describe "$vm" --zone "$zone" --format "value($ip_field)")"
host_key=""
for i in $(seq 60); do
  host_key="$(gc compute instances get-guest-attributes "$vm" --zone "$zone" \
    --query-path hostkeys/ssh-ed25519 --format 'value(value)' 2>/dev/null || true)"
  [[ -z $host_key ]] || break
  [[ $i -lt 60 ]] || {
    echo "e2e-ssh: $vm published no host key" >&2
    exit 1
  }
  sleep 5
done

args=""
for a in "$@"; do args+=" $(printf '%q' "$a")"; done
"${runner[@]}" "PADDOCK_E2E_SSH_DIR='$dir' PADDOCK_E2E_SSH_HOST='$host' PADDOCK_E2E_SSH_HOST_KEY='ssh-ed25519 $host_key' scripts/e2e-ssh.sh machine$args"
