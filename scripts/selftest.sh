#!/bin/sh
# Walks the app through its self-test (selftest_e2e.go) on Linux, in an X
# server of its own, twice: as the system plays the video, and with the
# picture decoded by the app (KX_SOFT), as where there is no HEVC decoder.
# Reports, logs and screenshots go to selftest/.
#
# Needs xvfb, openbox, dbus-x11 and imagemagick.
set -eu
cd "$(dirname "$0")/.."

out=$PWD/selftest
rm -rf "$out"
mkdir -p "$out"
go build -tags e2e -o "$out/kaixinguo" .

run() { # name, then variables for the app
	name=$1
	shift
	mkdir -p "$out/$name"
	env "$@" KX_SELFTEST="$out/$name" NAME="$name" OUT="$out" \
		xvfb-run -a -s "-screen 0 1280x900x24" dbus-run-session -- sh -c '
			openbox >/dev/null 2>&1 &
			sleep 1
			(while sleep 4; do import -window root "$OUT/$NAME/screen-$(date +%s).png"; done) &
			code=0
			timeout 300 "$OUT/kaixinguo" >"$OUT/$NAME/app.log" 2>&1 || code=$?
			kill $(jobs -p) 2>/dev/null || true
			exit $code' || status=$?
	echo "== $name: ${status:-0}"
	grep selftest "$out/$name/app.log" || tail -50 "$out/$name/app.log"
	[ "${status:-0}" = 0 ] || failed=1
	status=0
}

failed=0
run system KX_SOFT=
run soft KX_SOFT=1
exit $failed
