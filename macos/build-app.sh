#!/usr/bin/env bash
# Builds Pitlane.app, the menu bar app, as a universal (arm64 + x86_64) bundle, signs it and zips
# it as pitlane-macos-app.zip, the release file the installer installs.
#
#   macos/build-app.sh                  # into macos/dist/
#   PITLANE_VERSION=v0.8.0 OUT_DIR=dist macos/build-app.sh
#   macos/build-app.sh --sign-only dist/Pitlane.app [--dry-run]
#
# Version: PITLANE_VERSION, else the tag at HEAD, else dev. Needs Xcode (or its command line
# tools) on macOS 13 or later.
#
# Signing. Without CSC_LINK the app is signed ad hoc (development, CI). With CSC_LINK it gets a
# Developer ID signature (hardened runtime, secure timestamp) and is notarized and stapled, so
# Gatekeeper opens it however it was downloaded. That needs all six (the release's repository
# secrets, docs/macos-app.md, For maintainers):
#
#   CSC_LINK                 base64 of a .p12: the "Developer ID Application" certificate and key
#   CSC_KEY_PASSWORD         the .p12's password
#   APPLE_TEAM_ID            the team ID, the one in the certificate's name
#   APPLE_API_KEY_ID         an App Store Connect API key, for notarytool: its key ID,
#   APPLE_API_ISSUER         its issuer ID,
#   APPLE_API_KEY_P8_BASE64  and base64 of its AuthKey_<id>.p8 file
#
# The .p12 goes into a temporary keychain and the .p8 into a 0600 file in a temporary folder;
# both are removed on exit. Secret values are never printed (in GitHub Actions the values
# derived from them are masked). PITLANE_REQUIRE_SIGNING=1 makes a missing secret an error
# naming it, instead of the ad hoc fallback (the manual signing workflow sets it).
#
# --sign-only APP signs, notarizes and zips an already built Pitlane.app (into OUT_DIR); with
# --dry-run it only checks the environment and prints the commands, running none and printing no
# secret (build-app-test.sh, which runs anywhere).
set -euo pipefail

usage() {
  echo "usage: $0 [--sign-only <Pitlane.app> [--dry-run]]" >&2
  exit 2
}
die() {
  echo "build-app: $*" >&2
  if [[ ${GITHUB_ACTIONS:-} == true ]]; then echo "::error::$*"; fi
  exit 1
}
# mask hides a value derived from a secret in the GitHub Actions log (and prints nothing elsewhere).
mask() {
  if [[ ${GITHUB_ACTIONS:-} == true && -n $1 ]]; then echo "::add-mask::$1"; fi
}
# trim strips surrounding whitespace (a secret pasted with a trailing newline).
trim() {
  local s=$1
  s=${s#"${s%%[![:space:]]*}"}
  s=${s%"${s##*[![:space:]]}"}
  printf '%s' "$s"
}

DRY=0
SIGN_ONLY=""
while [[ $# -gt 0 ]]; do
  case $1 in
  --dry-run) DRY=1 ;;
  --sign-only)
    [[ $# -ge 2 ]] || usage
    SIGN_ONLY=${2%/}
    shift
    ;;
  *) usage ;;
  esac
  shift
done
[[ $DRY == 0 || -n $SIGN_ONLY ]] || die "--dry-run needs --sign-only <Pitlane.app>"

# ---- what signing to do: checked first, before a long build ----

SECRETS="CSC_LINK CSC_KEY_PASSWORD APPLE_TEAM_ID APPLE_API_KEY_ID APPLE_API_ISSUER APPLE_API_KEY_P8_BASE64"
REQUIRE=${PITLANE_REQUIRE_SIGNING:-0}
case $REQUIRE in 0 | 1) ;; *) die "PITLANE_REQUIRE_SIGNING must be 0 or 1" ;; esac
missing=""
for name in $SECRETS; do
  [[ -n ${!name:-} ]] || missing+=" $name"
done
if [[ -n ${CSC_LINK:-} ]]; then
  [[ -z $missing ]] || die "CSC_LINK is set, so the app is to be signed with a Developer ID and notarized, which needs these too:$missing"
  SIGNING=developer-id
  TEAM=$(trim "$APPLE_TEAM_ID")
  KEY_ID=$(trim "$APPLE_API_KEY_ID")
  ISSUER=$(trim "$APPLE_API_ISSUER")
  # The trimmed values are not the stored secrets, which GitHub masks on its own.
  mask "$TEAM"
  mask "$KEY_ID"
  mask "$ISSUER"
  [[ $TEAM =~ ^[A-Z0-9]{10}$ ]] || die "APPLE_TEAM_ID is not a team ID (10 capital letters and digits)"
  [[ $KEY_ID =~ ^[A-Za-z0-9]+$ ]] || die "APPLE_API_KEY_ID is not an API key ID (letters and digits)"
  [[ $ISSUER =~ ^[0-9A-Fa-f-]{36}$ ]] || die "APPLE_API_ISSUER is not an issuer ID (a UUID)"
elif [[ $REQUIRE == 1 ]]; then
  die "PITLANE_REQUIRE_SIGNING=1, but these are not set:$missing"
else
  SIGNING=adhoc
fi

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# OUT_DIR is relative to where the script was run from.
OUT=${OUT_DIR:-$HERE/dist}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
if [[ -n $SIGN_ONLY ]]; then
  [[ -d $SIGN_ONLY && -f $SIGN_ONLY/Contents/MacOS/Pitlane ]] || die "$SIGN_ONLY is not an app bundle with Contents/MacOS/Pitlane"
  APP=$(cd "$SIGN_ONLY" && pwd)
fi
cd "$HERE"
ZIP=$OUT/pitlane-macos-app.zip

# run prints the command in a dry run and runs it otherwise. runs does the same but prints its
# first argument, the command with its secrets left out.
run() {
  if [[ $DRY == 1 ]]; then
    printf '+'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}
quiet() { "$@" >/dev/null; }
runs() {
  local shown=$1
  shift
  if [[ $DRY == 1 ]]; then printf '+ %s\n' "$shown"; else "$@"; fi
}

# ---- build and assemble ----

if [[ -z $SIGN_ONLY ]]; then
  VERSION=${PITLANE_VERSION:-$(git describe --tags --exact-match 2>/dev/null || echo dev)}
  case $VERSION in
  *[!A-Za-z0-9._+-]* | '')
    die "bad version: $VERSION"
    ;;
  esac
  APP=$OUT/Pitlane.app

  # CFBundleShortVersionString takes numbers only: v1.2.3-rc.1 gives 1.2.3, dev gives 0.0.0.
  SHORT=$(printf '%s\n' "${VERSION#v}" | sed -n 's/^\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\).*/\1/p')
  SHORT=${SHORT:-0.0.0}

  echo "==> swift build (universal, release) $VERSION"
  ARCHS=(--arch arm64 --arch x86_64)
  swift build -c release "${ARCHS[@]}" --product Pitlane
  BIN=$(swift build -c release "${ARCHS[@]}" --show-bin-path)/Pitlane
  [[ -x $BIN ]] || die "no binary at $BIN"
  lipo "$BIN" -verify_arch arm64 x86_64

  echo "==> assemble $APP"
  rm -rf "$APP" "$ZIP"
  mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
  cp "$BIN" "$APP/Contents/MacOS/Pitlane"
  # Info.plist (with App Transport Security's exception for *.ts.net) from the template.
  sed -e "s/@SHORT_VERSION@/$SHORT/g" -e "s/@VERSION@/$VERSION/g" "$HERE/Info.plist" >"$APP/Contents/Info.plist"
  plutil -lint "$APP/Contents/Info.plist"
  if grep -q '@[A-Z_]*@' "$APP/Contents/Info.plist"; then
    die "Info.plist: a placeholder was left unfilled"
  fi

  # The icon, if it can be drawn here (best effort: the app works without one).
  ICONSET=$(mktemp -d)/AppIcon.iconset
  if swift "$HERE/make-icon.swift" "$ICONSET" && iconutil -c icns "$ICONSET" -o "$APP/Contents/Resources/AppIcon.icns"; then
    echo "icon: AppIcon.icns"
  else
    echo "icon: skipped (could not draw it)"
  fi
  rm -rf "$(dirname "$ICONSET")"
fi

# ---- sign ----

WORK=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/pitlane-sign.XXXXXX")
KC=$WORK/pitlane-signing.keychain-db
P12=$WORK/developer-id.p12
P8=$WORK/AuthKey.p8
cleanup() {
  if [[ $DRY == 0 && -e $KC ]]; then
    # Also takes it out of the keychain search list.
    security delete-keychain "$KC" || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

# find_identity prints the SHA-1 of the first valid Developer ID Application identity of the
# team in the temporary keychain, a tab, and its name.
find_identity() {
  security find-identity -v -p codesigning "$KC" |
    awk -v team="($TEAM)\"" 'index($0, "\"Developer ID Application: ") && index($0, team) {
      name = $0; sub(/^[^"]*"/, "", name); sub(/"$/, "", name); print $2 "\t" name; exit }'
}

# unbase64 decodes the base64 in the variable named $1 (line breaks allowed) into the file $2,
# readable by the owner only. It fails on anything that is not base64.
unbase64() {
  local b64
  b64=$(printf '%s' "${!1}" | tr -d ' \t\r\n')
  [[ $b64 =~ ^[A-Za-z0-9+/]+=*$ ]] || return 1
  (umask 077 && printf '%s' "$b64" | base64 --decode >"$2" 2>/dev/null)
}

# keychain imports CSC_LINK into a temporary keychain, first in the search list, and sets
# IDENTITY; it writes the API key to $P8.
keychain() {
  local pw line kcs=() found
  echo "==> temporary keychain for the Developer ID certificate"
  unbase64 CSC_LINK "$P12" || die "CSC_LINK is not base64 of a .p12 (base64 -i Certificates.p12)"
  [[ $DRY == 1 || -s $P12 ]] || die "CSC_LINK decodes to nothing"
  pw=dry-run
  if [[ $DRY == 0 ]]; then
    pw=$(openssl rand -hex 24)
    mask "$pw"
  fi
  runs "security create-keychain -p *** $KC" security create-keychain -p "$pw" "$KC"
  run security set-keychain-settings -lut 21600 "$KC"
  runs "security unlock-keychain -p *** $KC" security unlock-keychain -p "$pw" "$KC"
  runs "security import <CSC_LINK> -k $KC -f pkcs12 -P *** -T /usr/bin/codesign -T /usr/bin/security" \
    quiet security import "$P12" -k "$KC" -f pkcs12 -P "$CSC_KEY_PASSWORD" -T /usr/bin/codesign -T /usr/bin/security ||
    die "could not import CSC_LINK: a wrong CSC_KEY_PASSWORD, or not a .p12 with the certificate and its private key"
  rm -f "$P12"
  # Lets codesign use the key without a prompt that nobody could answer.
  runs "security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k *** $KC" \
    quiet security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$pw" "$KC"
  # First in the user's search list, keeping the others (delete-keychain takes it out again).
  if [[ $DRY == 0 ]]; then
    while IFS= read -r line; do
      line=$(trim "$line")
      line=${line#\"}
      line=${line%\"}
      [[ -z $line || $line == "$KC" ]] || kcs+=("$line")
    done < <(security list-keychains -d user)
  fi
  run security list-keychains -d user -s "$KC" ${kcs[@]+"${kcs[@]}"}

  if [[ $DRY == 1 ]]; then
    IDENTITY="<Developer ID Application: … (APPLE_TEAM_ID) from security find-identity -v -p codesigning>"
    run security find-identity -v -p codesigning "$KC"
  else
    found=$(find_identity)
    if [[ -z $found ]]; then
      # Not valid can mean this Mac lacks the intermediate certificate: add Apple's Developer
      # ID CAs (they chain to Apple's root, which macOS trusts) and look again.
      echo "no valid Developer ID Application identity yet; adding Apple's Developer ID intermediate certificates"
      for ca in DeveloperIDG2CA DeveloperIDCA; do
        if curl -fsSL --retry 3 -o "$WORK/$ca.cer" "https://www.apple.com/certificateauthority/$ca.cer"; then
          security import "$WORK/$ca.cer" -k "$KC" >/dev/null 2>&1 || true
        fi
      done
      found=$(find_identity)
    fi
    if [[ -z $found ]]; then
      security find-identity -p codesigning "$KC" || true
      die "CSC_LINK holds no valid \"Developer ID Application: … (APPLE_TEAM_ID)\" identity (above: what it holds)"
    fi
    IDENTITY=${found%%$'\t'*}
    echo "signing identity: ${found#*$'\t'} (SHA-1 $IDENTITY)"
  fi

  echo "==> App Store Connect API key for notarytool"
  unbase64 APPLE_API_KEY_P8_BASE64 "$P8" || die "APPLE_API_KEY_P8_BASE64 is not base64 (base64 -i AuthKey_<id>.p8)"
  chmod 0600 "$P8"
  [[ $DRY == 1 ]] || grep -q -- '-----BEGIN PRIVATE KEY-----' "$P8" ||
    die "APPLE_API_KEY_P8_BASE64 does not decode to an AuthKey_<id>.p8 file (-----BEGIN PRIVATE KEY----- …)"
}

notary() {
  # --key is the file: the key itself never reaches a command line or the log.
  run xcrun notarytool "$@" --key "$P8" --key-id "$KEY_ID" --issuer "$ISSUER"
}

notarize() {
  local upload=$WORK/Pitlane-notarize.zip rc=0 id status verdict
  echo "==> notarize"
  run ditto -c -k --keepParent "$APP" "$upload"
  if [[ $DRY == 1 ]]; then
    notary submit "$upload" --wait --timeout 30m --output-format json
    echo "# unless the submission is Accepted:"
    notary log '<submission id>'
    run xcrun stapler staple "$APP"
    run xcrun stapler validate "$APP"
    run spctl --assess --type execute -vv "$APP"
    return
  fi
  notary submit "$upload" --wait --timeout 30m --output-format json >"$WORK/submit.json" || rc=$?
  # notarytool's JSON, one line: {"id":"…","status":"Accepted","message":"…",…}.
  id=$(sed -n 's/.*"id" *: *"\([^"]*\)".*/\1/p' "$WORK/submit.json" | head -n 1)
  status=$(sed -n 's/.*"status" *: *"\([^"]*\)".*/\1/p' "$WORK/submit.json" | head -n 1)
  echo "notarytool: exit $rc, submission ${id:-(none)}, status ${status:-(none)}"
  if [[ $rc != 0 || $status != Accepted ]]; then
    cat "$WORK/submit.json" >&2 || true
    if [[ -n $id ]]; then
      echo "==> notarytool log $id" >&2
      notary log "$id" >&2 || true
    fi
    die "notarization failed (status ${status:-unknown}); the log above says why"
  fi
  rm -f "$upload"
  xcrun stapler staple "$APP"
  xcrun stapler validate "$APP"
  # Gatekeeper's verdict. Where assessments are off (spctl --global-disable), spctl accepts
  # anything with "override=security disabled"; then syspolicy_check (macOS 14+), which checks
  # the distribution requirements and the ticket, has the say.
  verdict=$(spctl --assess --type execute -vv "$APP" 2>&1) || {
    printf '%s\n' "$verdict" >&2
    die "Gatekeeper rejects $APP"
  }
  printf '%s\n' "$verdict"
  if ! grep -q 'source=Notarized Developer ID' <<<"$verdict"; then
    if grep -q 'override=security disabled' <<<"$verdict" && command -v syspolicy_check >/dev/null; then
      echo "spctl: Gatekeeper assessments are off on this Mac; asking syspolicy_check instead"
      syspolicy_check distribution "$APP" || die "syspolicy_check rejects $APP"
    else
      die "Gatekeeper does not see $APP as notarized (no source=Notarized Developer ID)"
    fi
  fi
}

if [[ $SIGNING == adhoc ]]; then
  if [[ ${GITHUB_ACTIONS:-} == true && ${GITHUB_REF_TYPE:-} == tag ]]; then
    echo "::warning title=Pitlane.app is not notarized::CSC_LINK is not set, so this release's Pitlane.app is signed ad hoc only, not with a Developer ID, and not notarized: a browser's download of it meets Gatekeeper. Set the signing secrets (docs/macos-app.md, For maintainers)."
  fi
  echo "==> sign (ad hoc: CSC_LINK is not set) and zip"
  run codesign --force --deep -s - "$APP"
  run codesign --verify --deep --strict --verbose=2 "$APP"
else
  echo "==> sign (Developer ID, then notarize) and zip"
  keychain
  # Inside out: the executable, then the bundle, which seals the Info.plist and resources. No
  # --deep: it would sign nested code with the bundle's options. No entitlements: the app is
  # not sandboxed, and the network, the Keychain, notifications and SMAppService need none
  # under the hardened runtime (get-task-allow must not be there, or notarization refuses).
  for target in "$APP/Contents/MacOS/Pitlane" "$APP"; do
    run codesign --force --options runtime --timestamp --keychain "$KC" --sign "$IDENTITY" "$target"
  done
  run codesign --verify --deep --strict --verbose=2 "$APP"
  if [[ $DRY == 1 ]]; then
    run codesign -dv --verbose=4 "$APP"
  else
    info=$(codesign -dv --verbose=4 "$APP" 2>&1)
    printf '%s\n' "$info"
    grep -q '^Authority=Developer ID Application: ' <<<"$info" || die "$APP is not signed with a Developer ID Application certificate"
    grep -Eq '^CodeDirectory .*flags=0x[0-9a-f]*\(.*runtime' <<<"$info" || die "$APP is not signed with the hardened runtime"
    grep -q '^Timestamp=' <<<"$info" || die "$APP has no secure timestamp"
    if codesign -d --entitlements - "$APP" 2>/dev/null | grep -q 'get-task-allow'; then
      die "$APP carries the get-task-allow entitlement, which notarization refuses"
    fi
  fi
  notarize
fi

# The final zip, from the signed (and stapled) app; ditto keeps the signature intact.
[[ $DRY == 1 ]] || rm -f "$ZIP"
run ditto -c -k --keepParent "$APP" "$ZIP"
if [[ $DRY == 0 ]]; then
  if [[ $SIGNING == developer-id ]]; then
    # What a user unpacks verifies too, and still carries the ticket.
    ditto -x -k "$ZIP" "$WORK/unpacked"
    codesign --verify --deep --strict "$WORK/unpacked/Pitlane.app"
    xcrun stapler validate "$WORK/unpacked/Pitlane.app"
  fi
  ls -l "$ZIP"
  shasum -a 256 "$ZIP"
fi
echo "signed ($SIGNING): $ZIP"
