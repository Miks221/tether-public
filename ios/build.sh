#!/bin/bash
# Builds the signed Tether.ipa with the settings in Local.xcconfig:
#   ios/build.sh [output-dir]      (default ios/build/out)
# Needs Xcode, xcodegen, and the signing identity and profile named there.
# Checks the exported .ipa itself: signature, host, bundle id, app-bound
# domains, embedded profile and entitlements.
set -euo pipefail
cd "$(dirname "$0")"

fail() {
  echo "build.sh: $*" >&2
  exit 1
}

local_config=Local.xcconfig
[ -f "$local_config" ] || fail "copy Local.xcconfig.example to Local.xcconfig and fill it in"
setting() {
  sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*//p" "$local_config" | tail -n 1 | sed 's/[[:space:]]*$//'
}
host=$(setting TETHER_RELAY_HOST)
bundle=$(setting PRODUCT_BUNDLE_IDENTIFIER)
team=$(setting DEVELOPMENT_TEAM)
profile=$(setting PROVISIONING_PROFILE_SPECIFIER)
method=$(setting TETHER_EXPORT_METHOD)
method=${method:-debugging}

case "$host $bundle $team $profile" in
  *example* | *ABCDE12345* | *profile-name*) fail "$local_config still has the example values" ;;
esac
[[ "$host" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$ ]] || fail "TETHER_RELAY_HOST must be a lower-case host name"
[[ "$bundle" =~ ^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$ ]] || fail "PRODUCT_BUNDLE_IDENTIFIER is not a bundle id"
[[ "$team" =~ ^[A-Z0-9]{10}$ ]] || fail "DEVELOPMENT_TEAM is not a team id"
[[ -n "$profile" && "$profile" != *[\<\>\&]* ]] || fail "PROVISIONING_PROFILE_SPECIFIER is missing or has <, > or &"
case "$method" in
  debugging | release-testing) ;;
  *) fail "TETHER_EXPORT_METHOD must be debugging or release-testing" ;;
esac

out=${1:-build/out}
archive=build/Tether.xcarchive
mkdir -p build "$out"
rm -rf "$archive" build/check
rm -f "$out/Tether.ipa" "$out/ExportOptions.plist" "$out/DistributionSummary.plist" "$out/Packaging.log"

xcodegen generate --quiet
xcodebuild -project Tether.xcodeproj -scheme Tether -configuration Release \
  -destination generic/platform=iOS -archivePath "$archive" archive -quiet

cat >build/ExportOptions.plist <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>method</key><string>$method</string>
  <key>teamID</key><string>$team</string>
  <key>signingStyle</key><string>manual</string>
  <key>provisioningProfiles</key>
  <dict><key>$bundle</key><string>$profile</string></dict>
  <key>thinning</key><string>&lt;none&gt;</string>
</dict>
</plist>
EOF
xcodebuild -exportArchive -archivePath "$archive" -exportOptionsPlist build/ExportOptions.plist \
  -exportPath "$out" -quiet

mkdir -p build/check
unzip -q "$out/Tether.ipa" -d build/check
app=build/check/Payload/Tether.app
codesign --verify --deep --strict "$app"
info() { plutil -extract "$1" raw "$app/Info.plist"; }
[ "$(info TetherRelayHost)" = "$host" ] || fail "the ipa's TetherRelayHost differs from $local_config"
[ "$(info CFBundleIdentifier)" = "$bundle" ] || fail "the ipa's bundle id differs from $local_config"
[ "$(plutil -extract WKAppBoundDomains json -o - "$app/Info.plist")" = "[\"$host\"]" ] || fail "WKAppBoundDomains is not exactly [$host]"
security cms -D -i "$app/embedded.mobileprovision" >build/check/profile.plist
[ "$(plutil -extract Name raw build/check/profile.plist)" = "$profile" ] || fail "the embedded profile is not $profile"
[ "$(plutil -extract TeamIdentifier.0 raw build/check/profile.plist)" = "$team" ] || fail "the embedded profile is not for team $team"
codesign -d --entitlements :- "$app" 2>/dev/null >build/check/entitlements.plist
[ "$(plutil -extract application-identifier raw build/check/entitlements.plist)" = "$team.$bundle" ] || fail "application-identifier is not $team.$bundle"
if strings "$app/Tether" | grep -q TetherScanned; then
  fail "the Release binary still has the simulator scan hook"
fi

echo "version $(info CFBundleShortVersionString) ($(info CFBundleVersion))"
echo "profile $(plutil -extract UUID raw build/check/profile.plist), expires $(plutil -extract ExpirationDate raw build/check/profile.plist)"
shasum -a 256 "$out/Tether.ipa"
