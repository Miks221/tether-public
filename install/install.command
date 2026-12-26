#!/bin/sh
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
TETHER_BUNDLE_DIR="$root"; export TETHER_BUNDLE_DIR
exec sh "$root/install.sh" "$@"
