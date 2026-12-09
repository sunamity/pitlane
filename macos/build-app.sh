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
cat >"$APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleIdentifier</key><string>dev.pitlane.menubar</string>
  <key>CFBundleName</key><string>Pitlane</string>
  <key>CFBundleDisplayName</key><string>Pitlane</string>
  <key>CFBundleExecutable</key><string>Pitlane</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
  <key>CFBundleShortVersionString</key><string>$SHORT</string>
  <key>CFBundleVersion</key><string>$VERSION</string>
  <key>CFBundleIconFile</key><string>AppIcon</string>
  <key>LSMinimumSystemVersion</key><string>13.0</string>
  <key>LSUIElement</key><true/>
  <key>LSApplicationCategoryType</key><string>public.app-category.developer-tools</string>
  <key>NSHighResolutionCapable</key><true/>
  <key>NSHumanReadableCopyright</key><string>Pitlane $VERSION</string>
</dict>
</plist>
PLIST
plutil -lint "$APP/Contents/Info.plist"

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
