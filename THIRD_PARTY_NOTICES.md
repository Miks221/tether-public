# Third-party components

Go dependencies and exact versions are listed in `go.mod` and `go.sum`. Rust dependencies for the optional console are listed in `console/src-tauri/Cargo.toml` and `Cargo.lock`. Their upstream licenses apply independently of this repository's own source.

Bundled frontend assets preserve their upstream notices and license files under `web/app/vendor/`. Font author names and contact details in license texts are attribution, not application user data, and must be retained when redistributing those assets.

The host integration adapters use synthetic fixtures plus minimal compatibility anchors, protocol method names and build fingerprints. Full host implementations are not part of this distribution. Cursor, Codex, Kiro, DSH, Antigravity and Claude Code must be installed separately, with the respective providers' terms and permissions. Release packages include THIRD_PARTY_LICENSES.txt for compiled dependencies and bundled web assets.
