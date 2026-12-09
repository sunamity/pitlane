#!/usr/bin/env bash
# Builds Pitlane.app, the menu bar app, as a universal (arm64 + x86_64) bundle, signs it ad hoc
# and zips it as pitlane-macos-app.zip, the release file the installer installs.
#
#   macos/build-app.sh                  # into macos/dist/
#   PITLANE_VERSION=v0.8.0 OUT_DIR=dist macos/build-app.sh
#
# Version: PITLANE_VERSION, else the tag at HEAD, else dev. Needs Xcode (or its command line
# tools) on macOS 13 or later.
set -euo pipefail

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# OUT_DIR is relative to where the script was run from.
OUT=${OUT_DIR:-$HERE/dist}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
cd "$HERE"
VERSION=${PITLANE_VERSION:-$(git describe --tags --exact-match 2>/dev/null || echo dev)}
case $VERSION in
*[!A-Za-z0-9._+-]* | '')
  echo "bad version: $VERSION" >&2
  exit 1
  ;;
esac
APP=$OUT/Pitlane.app
ZIP=$OUT/pitlane-macos-app.zip

# CFBundleShortVersionString takes numbers only: v1.2.3-rc.1 gives 1.2.3, dev gives 0.0.0.
SHORT=$(printf '%s\n' "${VERSION#v}" | sed -n 's/^\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\).*/\1/p')
SHORT=${SHORT:-0.0.0}

echo "==> swift build (universal, release) $VERSION"
ARCHS=(--arch arm64 --arch x86_64)
swift build -c release "${ARCHS[@]}" --product Pitlane
BIN=$(swift build -c release "${ARCHS[@]}" --show-bin-path)/Pitlane
[[ -x $BIN ]] || {
  echo "no binary at $BIN" >&2
  exit 1
}
lipo "$BIN" -verify_arch arm64 x86_64

echo "==> assemble $APP"
rm -rf "$APP" "$ZIP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
cp "$BIN" "$APP/Contents/MacOS/Pitlane"
# Info.plist (with App Transport Security's exception for *.ts.net) from the template.
sed -e "s/@SHORT_VERSION@/$SHORT/g" -e "s/@VERSION@/$VERSION/g" "$HERE/Info.plist" >"$APP/Contents/Info.plist"
plutil -lint "$APP/Contents/Info.plist"
if grep -q '@[A-Z_]*@' "$APP/Contents/Info.plist"; then
  echo "Info.plist: a placeholder was left unfilled" >&2
  exit 1
fi

# The icon, if it can be drawn here (best effort: the app works without one).
ICONSET=$(mktemp -d)/AppIcon.iconset
if swift "$HERE/make-icon.swift" "$ICONSET" && iconutil -c icns "$ICONSET" -o "$APP/Contents/Resources/AppIcon.icns"; then
  echo "icon: AppIcon.icns"
else
  echo "icon: skipped (could not draw it)"
fi
rm -rf "$(dirname "$ICONSET")"

echo "==> sign (ad hoc) and zip"
codesign --force --deep -s - "$APP"
codesign --verify --deep --strict "$APP"
ditto -c -k --keepParent "$APP" "$ZIP"
ls -l "$ZIP"
shasum -a 256 "$ZIP"
