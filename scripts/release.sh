#!/bin/sh
# Builds the app for macOS, Windows and Linux. The macOS one is universal
# and signed with a Developer ID; Apple notarizes its disk image, and the
# ticket is stapled to the image and the app. The Windows installers need
# makensis (brew install makensis) and are not signed.
#
#   MACOS_SIGNING_IDENTITY="Developer ID Application: Name (TEAMID)" scripts/release.sh
#
# The notary credentials come from the keychain profile NOTARY_PROFILE
# ("notary" unless set), stored once with:
#
#   xcrun notarytool store-credentials notary
#
# Notarizing lives here rather than in mygo.json, so that builds from source
# without a Developer ID keep working.
#
# The build also signs the updates that installed apps download, with the key
# in MYGO_UPDATE_KEY_FILE (by default where docs/releasing.md keeps it), or
# in MYGO_UPDATER_PRIVATE_KEY itself. The macOS update's archive holds the app
# before stapling, which is fine: the updater downloads it without the
# quarantine that would have Gatekeeper look for the ticket.
set -eu
cd "$(dirname "$0")/.."

identity=${MACOS_SIGNING_IDENTITY:?set MACOS_SIGNING_IDENTITY to "Developer ID Application: Name (TEAMID)"}
profile=${NOTARY_PROFILE:-notary}
version=$(sed -n 's/.*"version": *"\([^"]*\)".*/\1/p' mygo.json)
out=build/darwin-universal
dmg=$out/kai-xin-guo-$version.dmg
manifest=$out/update-darwin-universal.json
others="windows/amd64 windows/arm64 linux/amd64 linux/arm64"

if [ "${SKIP_BUILD:-}" = "" ]; then
	if [ "${MYGO_UPDATER_PRIVATE_KEY:-}" = "" ]; then
		key=${MYGO_UPDATE_KEY_FILE:-"$HOME/Library/Application Support/mygo/update-keys/kaixinguo/mygo-update.key"}
		if [ ! -r "$key" ]; then
			echo "no update signing key at $key: set MYGO_UPDATE_KEY_FILE (see docs/releasing.md)" >&2
			exit 1
		fi
		MYGO_UPDATER_PRIVATE_KEY=$(cat "$key")
		export MYGO_UPDATER_PRIVATE_KEY
	fi
	if ! command -v makensis >/dev/null; then
		echo "no makensis, which makes the Windows installers: brew install makensis" >&2
		exit 1
	fi
	go tool mygo build -platform "darwin/universal,$(echo $others | tr ' ' ,)" -sign "$identity"
fi
for p in darwin/universal $others; do
	dir=$(echo "$p" | tr / -)
	if [ ! -f "build/$dir/update-$dir.json" ]; then
		echo "no build/$dir/update-$dir.json: installed apps could not update to this build" >&2
		exit 1
	fi
done

echo "Notarizing $dmg (usually a few minutes)…"
result=$(xcrun notarytool submit "$dmg" --keychain-profile "$profile" --wait --output-format json)
echo "$result"
case $result in
*'"status":"Accepted"'*) ;;
*)
	echo "notarization failed; see: xcrun notarytool log <id> --keychain-profile $profile" >&2
	exit 1
	;;
esac

xcrun stapler staple "$dmg"
xcrun stapler staple "$out/开心果.app"
(cd "$out" && shasum -a 256 "$(basename "$dmg")" >"$(basename "$dmg").sha256")

# Gatekeeper's verdict on the image as a download.
spctl -a -vv -t open --context context:primary-signature "$dmg"

# What the GitHub release holds: the installers, and for each system the
# update, its deltas from earlier versions and the manifest that installed
# apps read, listed in upload.txt for gh release create.
uploads=$out/upload.txt
: >"$uploads"
add() {
	for f in "$@"; do
		if [ -f "$f" ]; then
			echo "$f" >>"$uploads"
		fi
	done
}
add "$dmg" "$dmg.sha256"
for p in darwin/universal $others; do
	dir=build/$(echo "$p" | tr / -)
	add "$dir"/*-setup-"$version"-*.exe "$dir"/*_"$version"_*.deb "$dir"/*-"$version"-*.rpm
	add "$dir"/*-"$version"-*.tar.gz "$dir"/*-to-"$version"-*.delta "$dir"/update-*.json
done
# One of each is enough: they find the machine's own build.
add build/linux-amd64/install.sh build/windows-amd64/install.ps1
# install.ps1 checks the installer it downloads against these. The build's
# own are of the disk image before stapling.
sums=$out/SHA256SUMS
: >"$sums"
while read -r f; do
	(cd "$(dirname "$f")" && shasum -a 256 "$(basename "$f")") >>"$sums"
done <"$uploads"
echo "$sums" >>"$uploads"
echo "Ready to upload ($uploads):"
sed 's/^/  /' "$uploads"
