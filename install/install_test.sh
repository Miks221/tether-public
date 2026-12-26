#!/bin/sh
# Tests install.sh against a release directory on disk (TETHER_BASE=file://…):
#   sh install/install_test.sh
# check's conditions are evaluated later, so they are single-quoted.
# shellcheck disable=SC2016,SC2034
set -eu

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/tether-install-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
if ! command -v curl >/dev/null 2>&1; then export TETHER_BUNDLE_DIR="$work/base"; fi

case "$(uname -s)" in Darwin) os=darwin ;; Linux) os=linux ;; *) echo "skip: $(uname -s)"; exit 0 ;; esac
case "$(uname -m)" in arm64 | aarch64) arch=arm64 ;; *) arch=amd64 ;; esac
platform="$os-$arch"

sha() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# release: a stand-in binary that records how setup was called
release() {
	rm -rf "$work/base" && mkdir -p "$work/base/releases"
	cat >"$work/base/releases/tether-$platform" <<EOF
#!/bin/sh
printf '%s\n' "\$*" >"$work/called"
EOF
	sum=${1:-$(sha "$work/base/releases/tether-$platform")}
	size=$(wc -c <"$work/base/releases/tether-$platform" | tr -d ' ')
	printf '{"schema":1,"product":"tether","version":"abc1234","serial":1,"files":{"%s":{"name":"tether-%s","size":%s,"sha256":"%s"}}}' \
		"$platform" "$platform" "$size" "$sum" >"$work/base/releases/manifest.json"
}

failures=0
check() {
	if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; failures=$((failures + 1)); fi
}

run_install() {
	rm -f "$work/called"
	HOME="$work/home" TETHER_BASE="file://$work/base" TETHER_BIN_DIR="$work/home/bin" \
		sh "$here/install.sh" "$@" </dev/null >"$work/out" 2>&1
}

# installs and runs setup with the arguments
release
mkdir -p "$work/home"
run_install --relay wss://relay.example.com && status=0 || status=$?
check "install exits 0" '[ "$status" -eq 0 ]'
check "binary installed" '[ -x "$work/home/bin/tether" ]'
check "setup gets the arguments" '[ "$(cat "$work/called" 2>/dev/null)" = "setup --relay wss://relay.example.com" ]'
run_install node --relay https://relay.example.com && status=0 || status=$?
check "repeat install resumes setup" '[ "$status" -eq 0 ] && [ "$(cat "$work/called" 2>/dev/null)" = "setup node --relay https://relay.example.com" ]'
printf 'existing version' >"$work/home/bin/tether"
run_install && status=0 || status=$?
check "existing version needs explicit replacement" '[ "$status" -ne 0 ] && [ "$(cat "$work/home/bin/tether")" = "existing version" ] && [ ! -e "$work/called" ]'
TETHER_REPLACE=1 run_install --no-pair && status=0 || status=$?
check "explicit reinstall works" '[ "$status" -eq 0 ] && [ "$(cat "$work/called")" = "setup --no-pair" ]'
TETHER_BUNDLE_DIR="$work/base" run_install --no-pair && status=0 || status=$?
check "offline install works" '[ "$status" -eq 0 ]'

# a checksum mismatch keeps nothing and leaves the installed binary alone
release 0000000000000000000000000000000000000000000000000000000000000000
printf 'previous' >"$work/home/bin/tether"
run_install && status=0 || status=$?
check "mismatch exits non-zero" '[ "$status" -ne 0 ]'
check "mismatch is explained" 'grep -q "does not match the manifest" "$work/out"'
check "mismatch keeps the old binary" '[ "$(cat "$work/home/bin/tether")" = previous ]'
check "mismatch runs no setup" '[ ! -e "$work/called" ]'
check "mismatch leaves no temp file" '[ -z "$(find "${TMPDIR:-/tmp}" -maxdepth 1 -name "tether.??????" -newer "$work/base/releases/manifest.json" 2>/dev/null)" ]'

# a manifest without this platform
release
sed "s/$platform/plan9-mips/g" "$work/base/releases/manifest.json" >"$work/m" && mv "$work/m" "$work/base/releases/manifest.json"
run_install && status=0 || status=$?
check "missing platform exits non-zero" '[ "$status" -ne 0 ] && grep -q "has no $platform build" "$work/out"'

release
rm -f "$work/called"
TETHER_BASE=http://invalid.example sh "$here/install.sh" --help >"$work/out" 2>&1 && status=0 || status=$?
check "help does not install" '[ "$status" -eq 0 ] && [ ! -e "$work/called" ]'
TETHER_BASE=http://invalid.example sh "$here/install.sh" >"$work/out" 2>&1 && status=0 || status=$?
check "insecure download source rejected" '[ "$status" -ne 0 ] && grep -q "must use HTTPS" "$work/out"'
TETHER_BIN_DIR=relative sh "$here/install.sh" >"$work/out" 2>&1 && status=0 || status=$?
check "relative installation path rejected" '[ "$status" -ne 0 ] && grep -q "must be an absolute path" "$work/out"'
rm -f "$work/home/bin/tether"
ln -s "$work/protected" "$work/home/bin/tether"
run_install && status=0 || status=$?
check "symlink target preserved" '[ "$status" -ne 0 ] && [ -L "$work/home/bin/tether" ] && [ ! -e "$work/protected" ]'
rm "$work/home/bin/tether"
TETHER_NO_SETUP=1 run_install && status=0 || status=$?
check "copy only installs without setup" '[ "$status" -eq 0 ] && [ -x "$work/home/bin/tether" ] && [ ! -e "$work/called" ]'

[ "$failures" -eq 0 ] || { echo "$failures failed"; cat "$work/out"; exit 1; }
echo "all passed"
