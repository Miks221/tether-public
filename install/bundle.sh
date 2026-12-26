#!/bin/sh
set -eu
source=${1:?usage: bundle.sh SIGNED_RELEASE_DIRECTORY OUTPUT_DIRECTORY}
output=${2:?usage: bundle.sh SIGNED_RELEASE_DIRECTORY OUTPUT_DIRECTORY}
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
source=$(CDPATH='' cd -- "$source" && pwd)
mkdir -p "$output"
output=$(CDPATH='' cd -- "$output" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/tether-bundle.XXXXXX")
trap 'rm -rf "$work"' EXIT
manifest=$(cat "$source/manifest.json")
sha() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}
for system in darwin linux windows; do
	package="$work/tether-$system"
	mkdir -p "$package/releases"
	architectures='arm64 amd64'
	extension=''
	if [ "$system" = windows ]; then architectures=amd64; extension=.exe; fi
	for arch in $architectures; do
		file="$source/tether-$system-$arch$extension"
		[ -f "$file" ] && [ ! -L "$file" ] || { echo "missing binary: $file" >&2; exit 1; }
		entry=$(printf '%s' "$manifest" | sed -n "s/.*\"$system-$arch\":{\([^}]*\)}.*/\1/p")
		sum=$(printf '%s' "$entry" | sed -n 's/.*"sha256":"\([0-9a-f]*\)".*/\1/p')
		size=$(printf '%s' "$entry" | sed -n 's/.*"size":\([0-9][0-9]*\).*/\1/p')
		[ "${#sum}" -eq 64 ] && [ "$(sha "$file")" = "$sum" ] && [ "$(wc -c <"$file" | tr -d ' ')" = "$size" ] || { echo "release mismatch: $system-$arch" >&2; exit 1; }
		cp "$file" "$package/releases/"
	done
	cp "$source/manifest.json" "$source/manifest.json.sig" "$package/releases/"
	cp "$source/THIRD_PARTY_LICENSES.txt" "$package/"
	cp "$here/install.sh" "$here/install.command" "$here/install.ps1" "$here/README.md" "$package/"
	chmod 755 "$package/install.command" "$package/install.sh"
	if [ "$system" = darwin ]; then
		[ ! -e "$output/tether-macos.zip" ] || { echo 'macOS bundle already exists' >&2; exit 1; }
		(cd "$work"; zip -Xqr "$output/tether-macos.zip" "tether-$system")
	elif [ "$system" = windows ]; then
		[ ! -e "$output/tether-windows.zip" ] || { echo 'Windows bundle already exists' >&2; exit 1; }
		(cd "$work"; zip -Xqr "$output/tether-windows.zip" "tether-$system")
	else
		[ ! -e "$output/tether-linux.tar.gz" ] || { echo 'Linux bundle already exists' >&2; exit 1; }
		case "$(tar --version)" in
		*bsdtar*) COPYFILE_DISABLE=1 tar --uid 0 --gid 0 --uname root --gname root -C "$work" -czf "$output/tether-linux.tar.gz" "tether-$system" ;;
		*) tar --owner=0 --group=0 --numeric-owner -C "$work" -czf "$output/tether-linux.tar.gz" "tether-$system" ;;
		esac
	fi
done
printf '%s\n' "$output/tether-macos.zip" "$output/tether-linux.tar.gz" "$output/tether-windows.zip"
