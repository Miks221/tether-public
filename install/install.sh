#!/bin/sh
# Installs tether, then runs tether setup with the arguments given:
#   curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh | sh -s -- --relay wss://relay.example.com
# A relay of your own on a Linux server (asks for sudo):
#   curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh | sh -s -- relay --host relay.example.com
# The binary is checked against the sha256 in the release manifest before
# it is kept. TETHER_BASE replaces the download address; TETHER_NO_SETUP=1
# installs without running setup.
set -eu

BASE="${TETHER_RELEASE_URL:-https://github.com/Miks221/tether-public/releases/latest/download}"
if [ -n "${TETHER_BASE:-}" ]; then BASE="${TETHER_BASE%/}/releases"; fi
BASE=${BASE%/}
BIN_DIR="${TETHER_BIN_DIR:-$HOME/.local/bin}"
BUNDLE="${TETHER_BUNDLE_DIR:-}"

fail() {
	printf 'tether install: %s\n' "$*" >&2
	exit 1
}

case "${1:-}" in
-h | --help | help)
	printf '%s\n' 'Tether 安装与部署' \
		'  电脑：sh install.sh node --relay https://你的中继域名' \
		'  服务器：sh install.sh relay --host 你的中继域名' \
		'  自动登记：追加 --relay-ssh 用户@服务器（已有 SSH / sudo 权限）' \
		'  只安装程序：TETHER_NO_SETUP=1 sh install.sh' \
		'  检查现有安装：tether setup check；服务器加 --relay' \
		'  已有异版本：使用 tether update；明确重装可设置 TETHER_REPLACE=1' \
		'  新安装不含账号、配对或节点名单，需要指定自己的中继。'
	exit 0 ;;
esac
case "$BIN_DIR" in /*) ;; *) fail 'TETHER_BIN_DIR must be an absolute path' ;; esac
case "$BASE" in https://* | file://*) ;; *) fail 'TETHER_BASE must use HTTPS' ;; esac
if [ -n "$BUNDLE" ]; then
	case "$BUNDLE" in /*) ;; *) fail 'TETHER_BUNDLE_DIR must be an absolute path' ;; esac
fi

case "$(uname -s)" in
Darwin) os=darwin ;;
Linux) os=linux ;;
*) fail "no tether build for $(uname -s); on Windows run install.ps1 in PowerShell" ;;
esac
case "$(uname -m)" in
arm64 | aarch64) arch=arm64 ;;
x86_64 | amd64) arch=amd64 ;;
*) fail "no tether build for $(uname -m)" ;;
esac
platform="$os-$arch"

relay=no
if [ "${1:-}" = relay ]; then
	[ "$os" = linux ] || fail "a relay runs on Linux only"
	relay=yes
fi
if [ "$relay" = no ] && [ "$os" = linux ] && [ "$(id -u)" -eq 0 ] && [ "${TETHER_NO_SETUP:-}" != 1 ]; then
	fail 'install the computer node as your regular user without sudo; use relay for a server'
fi

if [ -z "$BUNDLE" ]; then command -v curl >/dev/null 2>&1 || fail "curl is required"; fi

fetch() {
	if [ -n "$BUNDLE" ]; then
		cat "$BUNDLE/releases/$1"
	else
		curl --proto '=https,file' --proto-redir '=https' -fsSL --retry 2 --connect-timeout 15 --max-time 180 -H 'Cache-Control: no-cache' "$BASE/$1"
	fi
}

manifest=$(fetch manifest.json) ||
	fail "cannot read $BASE/manifest.json"
# The manifest is one line of JSON:
# {"version":"…",…,"files":{"<os>-<arch>":{"name":"…","size":…,"sha256":"…"},…}}
entry=$(printf '%s' "$manifest" | sed -n "s/.*\"$platform\":{\([^}]*\)}.*/\1/p")
name=$(printf '%s' "$entry" | sed -n 's/.*"name":"\([^"]*\)".*/\1/p')
sum=$(printf '%s' "$entry" | sed -n 's/.*"sha256":"\([0-9a-f]*\)".*/\1/p')
size=$(printf '%s' "$entry" | sed -n 's/.*"size":\([0-9][0-9]*\).*/\1/p')
version=$(printf '%s' "$manifest" | sed -n 's/^{"[^}]*"version":"\([^"]*\)".*/\1/p')
case "$name" in
tether-"$platform") ;;
*) fail "the release manifest has no $platform build" ;;
esac
[ "${#sum}" -eq 64 ] || fail "the release manifest has no sha256 for $name"
[ -n "$size" ] && [ "$size" -gt 0 ] || fail "the release manifest has no size for $name"

tmp=$(mktemp "${TMPDIR:-/tmp}/tether.XXXXXX")
staged=""
trap 'rm -f "$tmp"; if [ -n "$staged" ]; then rm -f "$staged"; fi' EXIT
trap 'exit 130' INT TERM

printf 'downloading tether %s (%s)\n' "${version:-?}" "$platform"
fetch "$name" >"$tmp" || fail "cannot download $BASE/$name"
[ "$(wc -c <"$tmp" | tr -d ' ')" = "$size" ] || fail "$name does not match the manifest (size); nothing was installed"
if command -v sha256sum >/dev/null 2>&1; then
	got=$(sha256sum "$tmp" | cut -d' ' -f1)
else
	got=$(shasum -a 256 "$tmp" | cut -d' ' -f1)
fi
[ "$got" = "$sum" ] || fail "$name does not match the manifest (sha256 $got, expected $sum); nothing was installed"
chmod 755 "$tmp"
if [ "$os" = darwin ]; then
	xattr -d com.apple.quarantine "$tmp" 2>/dev/null || true
fi

# setup asks questions: read the answers from the terminal, not from the
# pipe that delivered this script.
has_tty() { (: </dev/tty) 2>/dev/null; }

if [ "$relay" = yes ]; then
	# setup relay copies the binary to /opt/tether and links /usr/local/bin/tether.
	[ "${TETHER_NO_SETUP:-}" = 1 ] && fail "TETHER_NO_SETUP does not apply to a relay"
	sudo_cmd=""
	[ "$(id -u)" -eq 0 ] || sudo_cmd=sudo
	if has_tty; then
		$sudo_cmd "$tmp" setup "$@" --install-cloudflared </dev/tty
	else
		$sudo_cmd "$tmp" setup "$@" --install-cloudflared
	fi
	exit $?
fi

mkdir -p "$BIN_DIR"
[ ! -L "$BIN_DIR/tether" ] || fail 'the target is a symlink; choose a separate TETHER_BIN_DIR'
if [ -e "$BIN_DIR/tether" ] && ! cmp -s "$tmp" "$BIN_DIR/tether"; then
	[ -f "$BIN_DIR/tether" ] || fail 'the target is not a regular file'
	[ "${TETHER_REPLACE:-}" = 1 ] || fail 'another version is installed; use tether update, or set TETHER_REPLACE=1 to reinstall explicitly'
fi
if ! cmp -s "$tmp" "$BIN_DIR/tether"; then
	staged=$(mktemp "$BIN_DIR/.tether-install.XXXXXX")
	cp "$tmp" "$staged"
	chmod 755 "$staged"
	mv -f "$staged" "$BIN_DIR/tether"
	staged=""
fi
printf 'installed %s\n' "$BIN_DIR/tether"
case ":$PATH:" in
*":$BIN_DIR:"*) ;;
*) # shellcheck disable=SC2016
	printf 'add %s to your PATH (for example in ~/.zshrc or ~/.profile):\n  export PATH="%s:$PATH"\n' "$BIN_DIR" "$BIN_DIR" ;;
esac

[ "${TETHER_NO_SETUP:-}" = 1 ] && exit 0
rm -f "$tmp"
trap - EXIT
if has_tty; then
	exec "$BIN_DIR/tether" setup "$@" </dev/tty
fi
exec "$BIN_DIR/tether" setup "$@"
