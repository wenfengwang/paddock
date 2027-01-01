#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# android.sh sdk APP|boot|install APK|collect DIR
#
# Drives the Android emulator of the React Native device tests: sdk installs the
# system image, the emulator and the NDK the app's React Native builds with;
# boot creates the AVD and boots it headless with KVM, retrying a boot that does
# not finish; install installs the app, retrying; collect writes the
# diagnostics to DIR. DIAG names the directory the emulator's own log and the
# logcat go to.

set -euo pipefail

api="${ANDROID_API:-34}"
image="system-images;android-$api;google_apis;x86_64"
avd=rn-device
diag="${DIAG:-$PWD/rn-device-diagnostics}"
sdk="${ANDROID_HOME:?ANDROID_HOME is not set}"
export ANDROID_AVD_HOME="${ANDROID_AVD_HOME:-$HOME/.android/avd}"
export PATH="$sdk/emulator:$sdk/platform-tools:$sdk/cmdline-tools/latest/bin:$PATH"

log() { echo "android.sh: $*" >&2; }

booted() {
  [[ "$(timeout 10 adb shell getprop sys.boot_completed 2>/dev/null | tr -d '\r')" == 1 ]] &&
    timeout 30 adb shell pm path android >/dev/null 2>&1 &&
    timeout 30 adb shell cmd package list packages >/dev/null 2>&1
}

wait_boot() {
  local start=$SECONDS
  while ((SECONDS - start < $1)); do
    if ! kill -0 "$(cat "$diag/emulator.pid")" 2>/dev/null; then
      log "the emulator exited"
      return 1
    fi
    if booted; then
      log "booted in $((SECONDS - start)) s"
      return 0
    fi
    if (((SECONDS - start) % 30 < 5)); then
      log "$((SECONDS - start)) s: boot_completed=$(timeout 10 adb shell getprop sys.boot_completed 2>&1 | tr -d '\r')"
    fi
    sleep 5
  done
  log "the emulator did not boot in $1 s"
  return 1
}

stop_emulator() {
  adb emu kill >/dev/null 2>&1 || true
  local pid
  pid="$(cat "$diag/emulator.pid" 2>/dev/null || true)"
  if [[ -n "$pid" ]]; then
    for _ in $(seq 1 20); do
      kill -0 "$pid" 2>/dev/null || break
      sleep 1
    done
    kill -9 "$pid" 2>/dev/null || true
  fi
  adb kill-server >/dev/null 2>&1 || true
}

sdk() {
  local ndk
  ndk="$(sed -n 's/^ndkVersion = "\(.*\)"$/\1/p' "$1/node_modules/react-native/gradle/libs.versions.toml")"
  [[ -n "$ndk" ]] || { log "no ndkVersion in React Native's version catalog"; exit 1; }
  yes | sdkmanager --licenses >/dev/null 2>&1 || true
  sdkmanager --install "$image" emulator platform-tools "ndk;$ndk" >/dev/null
}

boot() {
  mkdir -p "$diag"
  test -w /dev/kvm || { log "/dev/kvm is not writable: the emulator needs KVM"; exit 1; }
  mkdir -p "$ANDROID_AVD_HOME"
  df -h "$ANDROID_AVD_HOME" >&2
  echo no | avdmanager create avd --force -n "$avd" -k "$image" -d pixel_6 >/dev/null
  local wipe=() attempt
  for attempt in 1 2 3; do
    log "booting the emulator, attempt $attempt"
    adb start-server >/dev/null 2>&1 || true
    emulator -avd "$avd" -no-window -no-audio -no-boot-anim -no-snapshot -gpu swiftshader_indirect \
      -camera-back none -camera-front none -memory 3072 -cores 2 -partition-size 4096 "${wipe[@]}" \
      >"$diag/emulator-$attempt.log" 2>&1 &
    echo $! >"$diag/emulator.pid"
    if timeout 120 adb wait-for-device && wait_boot 480; then
      local setting
      for setting in window_animation_scale transition_animation_scale animator_duration_scale; do
        timeout 30 adb shell settings put global "$setting" 0 || true
      done
      timeout 30 adb shell svc power stayon true || true
      timeout 30 adb shell input keyevent 82 || true
      timeout 30 adb logcat -G 16M || true
      timeout 30 adb logcat -c || true
      nohup adb logcat -v threadtime >"$diag/logcat.txt" 2>&1 &
      log "the emulator booted on attempt $attempt"
      return 0
    fi
    timeout 60 adb logcat -d >"$diag/boot-$attempt-logcat.txt" 2>&1 || true
    tail -40 "$diag/emulator-$attempt.log" >&2 || true
    stop_emulator
    wipe=(-wipe-data)
  done
  log "the emulator did not boot in 3 attempts"
  exit 1
}

install() {
  local apk="$1" attempt
  for attempt in 1 2 3; do
    if timeout 300 adb install -r -g "$apk"; then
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
  timeout 30 adb exec-out screencap -p >"$out/screen.png" 2>/dev/null || true
  timeout 60 adb logcat -d -v threadtime >"$out/logcat-dump.txt" 2>&1 || true
  timeout 30 adb shell dumpsys activity activities >"$out/activities.txt" 2>&1 || true
  timeout 30 adb shell getprop >"$out/getprop.txt" 2>&1 || true
  timeout 30 adb shell dumpsys meminfo >"$out/meminfo.txt" 2>&1 || true
}

case "${1:-}" in
sdk) sdk "${2:?sdk needs the app directory}" ;;
boot) boot ;;
install) install "${2:?install needs the APK}" ;;
collect) collect "${2:?collect needs a directory}" ;;
*)
  echo "usage: android.sh sdk APP|boot|install APK|collect DIR" >&2
  exit 2
  ;;
esac
