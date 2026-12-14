#!/bin/sh
# Walks the app through its self-test (selftest_e2e.go) on an iPhone
# simulator: the one whose UDID is given, or a new one, deleted after.
# The report and screenshots go to selftest/ios/.
set -eu
cd "$(dirname "$0")/.."

out=$PWD/selftest/ios
rm -rf "$out"
mkdir -p "$out"
GOFLAGS=-tags=e2e go tool mygo build -platform ios/simulator -debug -o "$out/build"
app=$(echo "$out"/build/ios-simulator/*.app)
id=$(plutil -extract CFBundleIdentifier raw "$app/Info.plist")

udid=${1:-}
if [ -z "$udid" ]; then
	type=$(xcrun simctl list devicetypes | grep -o 'com.apple.CoreSimulator.SimDeviceType.iPhone-[0-9]*\b' | sort -V | tail -1)
	udid=$(xcrun simctl create kaixinguo-selftest "$type")
	trap 'xcrun simctl delete "$udid"' EXIT
fi
xcrun simctl bootstatus "$udid" -b >/dev/null
xcrun simctl install "$udid" "$app"
# --console waits for the app, which quits once it is done. macOS has no
# timeout(1).
SIMCTL_CHILD_KX_SELFTEST=$out perl -e 'alarm 420; exec @ARGV' \
	xcrun simctl launch --console --terminate-running-process "$udid" "$id" >"$out/app.log" 2>&1 || true
grep selftest "$out/app.log" || tail -50 "$out/app.log"
grep -q '"ok": true' "$out/report.json"
