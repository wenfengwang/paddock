#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# setup-machine.sh gives a machine with Debian 12 or Ubuntu 22.04, or newer,
# what paddock's base image, deploy/sandbox/Dockerfile, gives a hosted
# sandbox, and the account the runtime logs in with
# (design/spec/395-sandbox.md section 7.4). Run it as root on the machine,
# once, and again to upgrade:
#
#   setup-machine.sh <harness-versions.json> <paddockd> <login-user> <authorized-key>
#
# <paddockd> is the paddockd binary of the release the runtime serves, built
# for the machine's architecture. <authorized-key> is the runtime's public
# key in authorized_keys form. A run again keeps the agent's home. The
# script prints the machine's host key, the hostKey of the instance's
# configuration.

set -euo pipefail

node_version=22.22.0
die() {
  echo "setup-machine: $*" >&2
  exit 1
}

[[ $# -eq 4 ]] || die "usage: setup-machine.sh <harness-versions.json> <paddockd> <login-user> <authorized-key>"
versions="$1" paddockd="$2" login="$3" key="$4"
[[ $EUID -eq 0 ]] || die "run as root"
[[ -f $versions && -f $paddockd ]] || die "$versions and $paddockd must be files"
[[ $login =~ ^[a-z_][a-z0-9_-]{0,31}$ && $login != root && $login != user ]] || die "login user $login: use a new account name"
[[ $key =~ ^(ssh-ed25519|ecdsa-sha2-nistp[0-9]+|ssh-rsa)\ [A-Za-z0-9+/=]+ ]] || die "the authorized key is not a public key line"
. /etc/os-release
[[ " ${ID:-} ${ID_LIKE:-} " == *" debian "* ]] || die "the machine runs ${ID:-an unknown system}, not Debian or Ubuntu"
git_version() { LC_ALL=C apt-cache policy git | sed -n 's/^ *Candidate: //p'; }
[[ "$(git_version)" == [0-9]* ]] || apt-get update -q
dpkg --compare-versions "$(git_version)" ge 1:2.34 ||
  die "this machine gets git $(git_version), and paddock needs 2.34 or newer: use Debian 12 or Ubuntu 22.04, or newer"

export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get install -y -q --no-install-recommends \
  bash bubblewrap ca-certificates curl gh git jq less openssh-client openssh-server procps python3 ripgrep socat \
  sudo unzip xz-utils zip

case "$(dpkg --print-architecture)" in
  amd64) node_arch=x64 ;;
  arm64) node_arch=arm64 ;;
  *) die "no Node.js build for $(dpkg --print-architecture)" ;;
esac
if [[ "$(/usr/local/bin/node --version 2>/dev/null)" != "v$node_version" ]]; then
  curl -fsSL "https://nodejs.org/dist/v$node_version/node-v$node_version-linux-$node_arch.tar.xz" |
    tar -xJ -C /usr/local --strip-components=1 --exclude CHANGELOG.md --exclude LICENSE --exclude README.md
fi
[[ "$(/usr/local/bin/node --version)" == "v$node_version" ]] || die "node $node_version did not install"
export PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin

if getent passwd user >/dev/null; then
  [[ "$(getent passwd user | cut -d: -f6)" == /home/user ]] || die "the account user exists with a home other than /home/user"
else
  useradd -m -s /bin/bash user
fi
sudoers() {
  printf '%s ALL=(ALL) NOPASSWD: ALL\n' "$1" >"/etc/sudoers.d/.$2.new"
  chmod 0440 "/etc/sudoers.d/.$2.new"
  visudo -cqf "/etc/sudoers.d/.$2.new" || die "the sudoers line of $1 does not check"
  mv -f "/etc/sudoers.d/.$2.new" "/etc/sudoers.d/$2"
}
sudoers user paddock-user

mkdir -p /opt/paddock
install -m 0644 "$versions" /opt/paddock/harness-versions.json
claude="$(node -p "require('/opt/paddock/harness-versions.json').claude")"
codex="$(node -p "require('/opt/paddock/harness-versions.json').codex")"
pi="$(node -p "require('/opt/paddock/harness-versions.json').pi")"
installed() {
  claude --version 2>/dev/null | grep -qw -- "$claude" &&
    codex --version 2>/dev/null | grep -qw -- "$codex" &&
    PI_OFFLINE=1 PI_SKIP_VERSION_CHECK=1 pi --version 2>/dev/null | grep -qw -- "$pi"
}
if ! installed; then
  npm install -g --no-fund --no-audit "@anthropic-ai/claude-code@$claude" "@openai/codex@$codex" "@earendil-works/pi-coding-agent@$pi"
  npm cache clean --force
  installed || die "the harnesses did not install at the pinned versions"
fi

version="$("$paddockd" version)"
[[ $version =~ ^[0-9A-Za-z.+-]+$ && $version != . && $version != .. ]] || die "paddockd reports version $version"
mkdir -p "/opt/paddock/bin/$version"
install -m 0755 "$paddockd" "/opt/paddock/bin/$version/.paddockd.new"
mv -f "/opt/paddock/bin/$version/.paddockd.new" "/opt/paddock/bin/$version/paddockd"
ln -sfn "$version" /opt/paddock/bin/current.new
mv -T /opt/paddock/bin/current.new /opt/paddock/bin/current
mkdir -p /home/user/workspace /home/user/.paddock/sessions \
  /var/lib/paddock/log /var/lib/paddock/run /etc/paddock
chown -R root:root /opt/paddock /etc/paddock
chmod -R go-w /opt/paddock /etc/paddock
chown root:root /var/lib/paddock /var/lib/paddock/log /var/lib/paddock/run
chmod go-w /var/lib/paddock /var/lib/paddock/log /var/lib/paddock/run
chown user:user /home/user /home/user/workspace /home/user/.paddock /home/user/.paddock/sessions
/opt/paddock/bin/current/paddockd version >/dev/null

if id -u "$login" >/dev/null 2>&1; then
  grep -qxF "$login ALL=(ALL) NOPASSWD: ALL" /etc/sudoers.d/paddock-login 2>/dev/null || die "login user $login: use a new account name"
else
  useradd -m -s /bin/bash "$login"
fi
home="$(getent passwd "$login" | cut -d: -f6)"
install -d -m 0700 -o "$login" -g "$login" "$home/.ssh"
printf '%s\n' "$key" >"$home/.ssh/authorized_keys.new"
chmod 0600 "$home/.ssh/authorized_keys.new"
chown "$login:$login" "$home/.ssh/authorized_keys.new"
mv -f "$home/.ssh/authorized_keys.new" "$home/.ssh/authorized_keys"
sudoers "$login" paddock-login

systemctl enable --now ssh >/dev/null 2>&1 || systemctl enable --now sshd >/dev/null 2>&1 || true
echo "setup-machine: ready; paddockd $version, login $login"
for f in /etc/ssh/ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ecdsa_key.pub /etc/ssh/ssh_host_rsa_key.pub; do
  if [[ -f $f ]]; then
    echo "hostKey: $(cut -d' ' -f1,2 "$f")"
    exit 0
  fi
done
die "the machine has no SSH host key in /etc/ssh"
