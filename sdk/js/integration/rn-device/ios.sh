#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# ios.sh boot|install APP|collect DIR
#
# Drives the iOS simulator of the React Native device tests: boot creates an
# iPhone on the newest iOS runtime and boots it, retrying a boot that does not
# finish; install installs the app, retrying; collect writes the diagnostics to
# DIR. DIAG names the directory the simulator's log goes to.

set -euo pipefail

process=PaddockDevice
diag="${DIAG:-$PWD/rn-device-diagnostics}"

log() { echo "ios.sh: $*" >&2; }

with_timeout() {
  local secs="$1" pid watcher rc=0
  shift
  "$@" &
  pid=$!
  (sleep "$secs" && kill -9 "$pid" 2>/dev/null) &
  watcher=$!
  wait "$pid" || rc=$?
  kill "$watcher" 2>/dev/null || true
  wait "$watcher" 2>/dev/null || true
  return "$rc"
}

udid() { cat "$diag/udid"; }

pick() {
  xcrun simctl list -j runtimes devicetypes | node -e '
    const d = JSON.parse(require("fs").readFileSync(0, "utf8"));
    const ios = d.runtimes.filter((r) => r.isAvailable && r.platform === "iOS");
    ios.sort((a, b) => a.version.localeCompare(b.version, undefined, { numeric: true }));
    const rt = ios.at(-1);
    if (!rt) throw new Error("no iOS runtime");
    const types = rt.supportedDeviceTypes.filter((t) => t.productFamily === "iPhone").map((t) => t.identifier);
    const type = types.find((t) => t.endsWith(".iPhone-17")) ?? types.at(-1);
    console.log(`${type} ${rt.identifier}`);
  '
}

boot() {
  mkdir -p "$diag"
  local type runtime attempt
  read -r type runtime < <(pick)
  log "creating an $type on $runtime"
  xcrun simctl create rn-device "$type" "$runtime" >"$diag/udid"
  for attempt in 1 2 3; do
    log "booting the simulator $(udid), attempt $attempt"
    xcrun simctl boot "$(udid)" 2>/dev/null || true
    if with_timeout 300 xcrun simctl bootstatus "$(udid)" -b; then
      nohup xcrun simctl spawn "$(udid)" log stream --style compact --level debug \
        --predicate "process == \"$process\"" >"$diag/simulator.log" 2>&1 &
      log "the simulator booted on attempt $attempt"
      return 0
    fi
    xcrun simctl shutdown "$(udid)" 2>/dev/null || true
    xcrun simctl erase "$(udid)" 2>/dev/null || true
  done
  log "the simulator did not boot in 3 attempts"
  exit 1
}

install() {
  local app="$1" attempt
  for attempt in 1 2 3; do
    if with_timeout 180 xcrun simctl install "$(udid)" "$app"; then
      return 0
    fi
    log "install attempt $attempt failed"
    sleep 10
  done
  exit 1
}

collect() {
  local out="$1"
  mkdir -p "$out"
  [[ -f "$diag/udid" ]] || return 0
  with_timeout 60 xcrun simctl io "$(udid)" screenshot "$out/screen.png" >/dev/null 2>&1 || true
  with_timeout 120 xcrun simctl spawn "$(udid)" log show --last 60m --style compact \
    --predicate "process == \"$process\"" >"$out/simulator-log-show.txt" 2>&1 || true
  cp ~/Library/Logs/DiagnosticReports/"$process"* "$out/" 2>/dev/null || true
  xcrun simctl list devices >"$out/devices.txt" 2>&1 || true
}

case "${1:-}" in
boot) boot ;;
install) install "${2:?install needs the app}" ;;
collect) collect "${2:?collect needs a directory}" ;;
*)
  echo "usage: ios.sh boot|install APP|collect DIR" >&2
  exit 2
  ;;
esac
