#!/bin/sh
set -eu
output=${1:?usage: build.sh OUTPUT_DIRECTORY}
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
cd "$root"
: "${VERSION:?VERSION is required}"
: "${SERIAL:?SERIAL is required}"
case "$VERSION" in *[!A-Za-z0-9._-]* | '') echo 'invalid VERSION' >&2; exit 1 ;; esac
case "$SERIAL" in *[!0-9]* | '') echo 'invalid SERIAL' >&2; exit 1 ;; esac
[ -z "$(git status --porcelain)" ] || { echo 'source tree must be clean' >&2; exit 1; }
SOURCE_COMMIT=$(git rev-parse HEAD); export SOURCE_COMMIT
python3 - "$root" "$output" <<'PY'
import base64, json, os, pathlib, sys
root = pathlib.Path(sys.argv[1]).resolve()
output = pathlib.Path(sys.argv[2]).resolve()
if root == output or root in output.parents:
    raise SystemExit("build output must be outside the source tree")
if int(os.environ["SERIAL"]) > 0:
    release = json.loads((root / "RELEASE.json").read_text())
    if release["version"] != os.environ["VERSION"] or release["serial"] != int(os.environ["SERIAL"]):
        raise SystemExit("release version or serial mismatch")
    if len(base64.b64decode(os.environ.get("PUBLISHER_KEYS", ""), validate=True)) != 32:
        raise SystemExit("formal release requires a publisher public key")
PY
[ ! -e "$output" ] || { echo 'output already exists' >&2; exit 1; }
mkdir -p "$output"
output=$(CDPATH='' cd -- "$output" && pwd)
snapshot=$(mktemp -d "${TMPDIR:-/tmp}/tether-release-source.XXXXXX")
trap 'rm -rf "$snapshot"' EXIT
git archive --format=tar "$SOURCE_COMMIT" > "$snapshot/source.tar"
mkdir "$snapshot/tree"
tar -xf "$snapshot/source.tar" -C "$snapshot/tree"
cd "$snapshot/tree"
module=$(go list -m)
url=${UPDATE_URL:-https://github.com/Miks221/tether-public/releases/latest/download/}
keys=${PUBLISHER_KEYS:-}
flags="-s -w -X $module/internal/update.publisherKeys=$keys -X $module/internal/update.Serial=$SERIAL -X $module/internal/update.defaultURL=$url -X main.version=$VERSION"
export GOWORK=off CGO_ENABLED=0
for target in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64 windows/amd64; do
    system=${target%/*}
    architecture=${target#*/}
    extension=''
    [ "$system" != windows ] || extension='.exe'
    GOOS="$system" GOARCH="$architecture" go build -buildvcs=false -trimpath -ldflags "$flags" -o "$output/tether-$system-$architecture$extension" ./cmd/tether
    printf 'built %s\n' "$target"
done
python3 release/licenses.py "$output/THIRD_PARTY_LICENSES.txt"
if [ -n "${MACOS_SIGN_IDENTITY:-}" ]; then
    [ "$(uname -s)" = Darwin ] || { echo 'macOS signing requires macOS' >&2; exit 1; }
    for architecture in arm64 amd64; do
        codesign --force --sign "$MACOS_SIGN_IDENTITY" "$output/tether-darwin-$architecture"
        codesign --verify --strict "$output/tether-darwin-$architecture"
    done
fi
python3 - "$output" <<'PY'
import json, os, pathlib, subprocess, sys
output = pathlib.Path(sys.argv[1])
metadata = {
    "version": os.environ["VERSION"],
    "serial": int(os.environ["SERIAL"]),
    "source_commit": os.environ["SOURCE_COMMIT"],
    "go_version": subprocess.check_output(["go", "version"], text=True).strip(),
    "publisher_keys": os.environ.get("PUBLISHER_KEYS", ""),
    "update_url": os.environ.get("UPDATE_URL", "https://github.com/Miks221/tether-public/releases/latest/download/"),
    "macos_notarized": False,
    "windows_authenticode": False,
}
(output / "build-info.json").write_text(json.dumps(metadata, indent=2) + "\n")
PY
[ "$(git -C "$root" rev-parse HEAD)" = "$SOURCE_COMMIT" ] && [ -z "$(git -C "$root" status --porcelain)" ] || { echo 'source changed during build; do not publish' >&2; exit 1; }
