#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
set -eu

files=
for f in "$@"; do
	[ -f "$f" ] && files="$files $f"
done
[ -n "$files" ] || exit 0

for f in $files; do
	sed -i \
		-e '/PS1=/s/\\w/$PWD/g' \
		-e 's/if \[ -f ~\/\.bashrc \]; then source /if [ -n "$BASH_VERSION" ] \&\& [ -f ~\/.bashrc ]; then . /' \
		-e 's/\<source /. /g' \
		"$f"
done

code() {
	grep -Hn "$@" $files | grep -v '^[^:]*:[0-9]*:[[:space:]]*#'
}

if code -e '\<source ' -e 'PS1=.*\\[a-zA-Z]' -e '\[\[' -e '\<shopt\>' ||
	code '~/\.bashrc' | grep -v 'BASH_VERSION'; then
	echo "posix-profile: bash-only lines are left in$files" >&2
	exit 1
fi
