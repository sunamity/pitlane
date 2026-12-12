#!/usr/bin/env bash
# Tests build-app.sh's signing choices and its handling of the signing secrets through
# `--sign-only <app> --dry-run`, which runs nothing: no Mac, certificate or Apple account needed
# (CI runs it on Linux and macOS). The secrets here are made up.
#
#   macos/build-app-test.sh
set -euo pipefail

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SUT=$HERE/build-app.sh
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
APP=$T/Pitlane.app
mkdir -p "$APP/Contents/MacOS" "$T/out"
: >"$APP/Contents/MacOS/Pitlane"
FAILED=0

P12=$(printf 'not really a p12' | base64)
P8=$(printf -- '-----BEGIN PRIVATE KEY-----\nnot really\n-----END PRIVATE KEY-----\n' | base64 | tr -d '\n')
PW='pa ss;word'
ALL=(CSC_LINK="$P12" CSC_KEY_PASSWORD="$PW" APPLE_TEAM_ID=ABCDE12345 APPLE_API_KEY_ID=KEY1234567
  APPLE_API_ISSUER=01234567-89ab-cdef-0123-456789abcdef APPLE_API_KEY_P8_BASE64="$P8")

# sut runs the script with only the given signing variables set (outside GitHub Actions); its
# output goes to $T/log.
sut() {
  env -u CSC_LINK -u CSC_KEY_PASSWORD -u APPLE_TEAM_ID -u APPLE_API_KEY_ID -u APPLE_API_ISSUER \
    -u APPLE_API_KEY_P8_BASE64 -u PITLANE_REQUIRE_SIGNING -u GITHUB_ACTIONS -u GITHUB_REF_TYPE \
    OUT_DIR="$T/out" "$@" "$SUT" --sign-only "$APP" --dry-run >"$T/log" 2>&1
}
bad() {
  echo "FAIL: $*"
  sed 's/^/    /' "$T/log"
  FAILED=1
}
ok() { echo "ok: $*"; }
has() { grep -qF -- "$1" "$T/log"; }
hasnt() { ! grep -qF -- "$1" "$T/log"; }
line() { grep -nF -- "$1" "$T/log" | head -n 1 | cut -d: -f1; }

# Nothing set: ad hoc, as before.
if sut && has 'sign (ad hoc: CSC_LINK is not set)' && has 'codesign --force --deep -s - ' &&
  hasnt notarytool && hasnt '--options runtime' && hasnt '::warning' &&
  has "ditto -c -k --keepParent $APP $T/out/pitlane-macos-app.zip"; then
  ok "nothing set: ad hoc"
else bad "nothing set: ad hoc"; fi

# A release (a tag in GitHub Actions) without the secrets warns that the app is not notarized.
if sut GITHUB_ACTIONS=true GITHUB_REF_TYPE=tag && has '::warning title=Pitlane.app is not notarized::' && has '-s -'; then
  ok "a release without CSC_LINK: ad hoc with a warning"
else bad "a release without CSC_LINK"; fi

# All six: a temporary keychain, Developer ID inside out without --deep, notarize, staple,
# Gatekeeper, and the final zip last.
if sut "${ALL[@]}" && has 'sign (Developer ID, then notarize)' &&
  has 'security create-keychain -p *** ' && has 'security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k *** ' &&
  has 'security list-keychains -d user -s ' && has 'security find-identity -v -p codesigning' &&
  [[ $(grep -c -- '^+ codesign --force --options runtime --timestamp --keychain .* --sign ' "$T/log") == 2 ]] &&
  grep -- '--options runtime' "$T/log" | head -n 1 | grep -qF 'Contents/MacOS/Pitlane' &&
  hasnt 'codesign --force --deep' && hasnt ' -s - ' &&
  has 'xcrun notarytool submit' && has '--wait --timeout 30m' && has '--key-id KEY1234567 --issuer 01234567-89ab-cdef-0123-456789abcdef' &&
  has 'xcrun notarytool log' && has 'xcrun stapler staple' && has 'xcrun stapler validate' &&
  has 'spctl --assess --type execute -vv' &&
  [[ $(line 'stapler staple') -lt $(line "keepParent $APP $T/out/pitlane-macos-app.zip") ]] &&
  [[ $(line 'security import') -lt $(line 'codesign --force') ]]; then
  ok "all six: keychain, Developer ID, notarize, staple, assess, then the zip"
else bad "all six"; fi

# No secret value reaches the output.
if sut "${ALL[@]}" && hasnt "$PW" && hasnt "$P12" && hasnt "$P8" && hasnt 'BEGIN PRIVATE KEY'; then
  ok "no secret printed"
else bad "a secret was printed"; fi

# In GitHub Actions the values derived from the secrets are masked.
if sut GITHUB_ACTIONS=true "${ALL[@]}" && has '::add-mask::ABCDE12345' && has '::add-mask::KEY1234567'; then
  ok "derived values masked in GitHub Actions"
else bad "derived values masked"; fi
if sut "${ALL[@]}" && hasnt '::add-mask::'; then
  ok "no mask commands outside GitHub Actions"
else bad "mask commands outside GitHub Actions"; fi

# Mistakes fail before any build, naming what is missing.
if ! sut CSC_LINK="$P12" APPLE_TEAM_ID=ABCDE12345 &&
  has 'needs these too: CSC_KEY_PASSWORD APPLE_API_KEY_ID APPLE_API_ISSUER APPLE_API_KEY_P8_BASE64' && hasnt codesign; then
  ok "CSC_LINK without the others fails, naming them"
else bad "CSC_LINK without the others"; fi
if ! sut PITLANE_REQUIRE_SIGNING=1 APPLE_TEAM_ID=ABCDE12345 &&
  has 'PITLANE_REQUIRE_SIGNING=1, but these are not set: CSC_LINK CSC_KEY_PASSWORD APPLE_API_KEY_ID APPLE_API_ISSUER APPLE_API_KEY_P8_BASE64'; then
  ok "required signing without secrets fails, naming them"
else bad "required signing without secrets"; fi
if sut PITLANE_REQUIRE_SIGNING=1 "${ALL[@]}" && has 'xcrun notarytool submit'; then
  ok "required signing with the secrets signs"
else bad "required signing with the secrets"; fi
if ! sut "${ALL[@]}" APPLE_TEAM_ID=nope && has 'APPLE_TEAM_ID is not a team ID'; then
  ok "a malformed team ID fails"
else bad "a malformed team ID"; fi
if sut "${ALL[@]}" APPLE_TEAM_ID=$'ABCDE12345\n' && has '--sign'; then
  ok "a trailing newline in a secret is trimmed"
else bad "a trailing newline"; fi
if ! sut "${ALL[@]}" APPLE_API_ISSUER=x && has 'APPLE_API_ISSUER is not an issuer ID'; then
  ok "a malformed issuer fails"
else bad "a malformed issuer"; fi
if ! sut "${ALL[@]}" CSC_LINK='%%%' && has 'CSC_LINK is not base64'; then
  ok "a CSC_LINK that is not base64 fails"
else bad "a CSC_LINK that is not base64"; fi
if ! sut PITLANE_REQUIRE_SIGNING=yes && has 'must be 0 or 1'; then
  ok "a bad PITLANE_REQUIRE_SIGNING fails"
else bad "a bad PITLANE_REQUIRE_SIGNING"; fi
if ! env OUT_DIR="$T/out" "$SUT" --sign-only "$T/missing.app" --dry-run >"$T/log" 2>&1 && has 'is not an app bundle'; then
  ok "a missing bundle fails"
else bad "a missing bundle"; fi
if ! env "$SUT" --dry-run >"$T/log" 2>&1 && has '--dry-run needs --sign-only'; then
  ok "--dry-run alone fails"
else bad "--dry-run alone"; fi
if ! env "$SUT" --bogus >"$T/log" 2>&1 && has 'usage:'; then
  ok "an unknown flag prints the usage"
else bad "an unknown flag"; fi

if [[ ! -e $T/out/pitlane-macos-app.zip ]]; then ok "dry runs wrote no zip"; else
  echo "FAIL: a dry run wrote the zip"
  FAILED=1
fi

if [[ $FAILED == 0 ]]; then echo "build-app.sh: all signing tests passed"; fi
exit "$FAILED"
