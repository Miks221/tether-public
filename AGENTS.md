# Tether public releases

This repository contains reviewed release snapshots and user documentation. Planning and review records are maintained separately.

## Development

- Go version and toolchain are pinned in go.mod. Build with `go build ./cmd/tether`; test with `go test ./...`.
- Tests use synthetic fixtures. Do not start, patch, message, restart, or change accounts in a real desktop application during tests.
- Node, daemon, relay and client are explicit roles of the same executable. A fresh installation creates its own identity and requires explicit pairing.
- Keep signed-update verification, capability checks and loopback-only administration intact. Never log message bodies, credentials or private keys.
- Classic and Tone share application behavior but have isolated styling. Preserve bundled third-party attribution and licenses.

## Publication

- Main contains one reviewed snapshot commit per release; never merge private development history.
- Publish only tracked, sanitized source. Never add account stores, device lists, pairing links, user databases or local configuration.
- Build release binaries from the public commit using `release/build.sh`. CI artifacts are test builds; formal releases are signed separately.
- All release assets and installation instructions must agree with RELEASE.json. Maintainer signing keys stay outside this repository and CI.
