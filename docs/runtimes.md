# Runtimes unit: pinned `mise` configuration and lockfile

[Documentation home](README.md) · [Development tooling](05-tooling.md)

The `runtimes` unit (`EPC-013`, agent scope, depends on `shell`) manages
pinned language runtimes through `mise`. Developer CLIs (`gh`, `glab`, `codex`,
`claude-code`, `herdr`) remain in the registry-driven `tools` unit (`EPC-011`).

## What `runtimes` manages

- **`~/.config/mise/config.toml`:** Sets `min_version`, `lockfile = true`,
  `minimum_release_age`, and exact `X.Y.Z` versions under `[tools]`.
- **`~/.config/mise/mise.lock`:** Written in Mise 2026.8.0 lockfile format
  (`lockfile_version = 1` with `[tools.<name>.platforms.<os-arch>]` entries
  pinning each artifact `url` and `checksum = "sha256:..."`). The built-in
  baseline pins Node.js `22.16.0` with digests from upstream `SHASUMS256.txt`;
  additional runtimes (`python`, `bun`, `pnpm`) are added via
  `runtimes.pins_json` with verified per-platform digests.
- **Fresh homes:** `Plan` checks that `~/.config/mise` exists as a real
  directory (required by the transaction engine's pre-apply backup walk) and
  surfaces a blocker if it is absent; create it with `mkdir -p -m 0700 ~/.config/mise`
  before applying.
- **Locked install:** Runs `mise install --locked` inside the engine's
  transaction containment when config, lockfile, or installed runtime versions
  differ from the approved plan (surfaced explicitly as `mise:install` in the
  plan and bound into `Plan.ID`).

## Fail-closed pin policy

Moving tags (`latest`, `lts`), partial versions (`3.13`), `v`-prefixed strings,
leading zeroes, malformed SHA-256 digests, and non-HTTPS/userinfo URLs are
rejected before any file changes.

Before both `Plan` and `Apply`, the unit verifies that every configured source
still serves its exact pinned artifact and matching SHA-256 digest. If an
upstream source withdraws an artifact (`ErrPinUnavailable`) or serves a
mismatched digest (`ErrChecksumMismatch`), the unit stops immediately before
writing files or invoking `mise`.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit verify runtimes` to check `~/.config/mise/config.toml`,
  `~/.config/mise/mise.lock`, and every pinned runtime version.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit revert runtimes`. Revert verifies each backup's SHA-256 against the
  receipt's `Before` digest before mutating any file, restores any pre-existing
  `~/.config/mise/config.toml` or `~/.config/mise/mise.lock` byte-for-byte, and
  removes any file that `apply` newly created. Revert is retry-safe if
  interrupted mid-way. Downloaded runtime binaries under
  `~/.local/share/mise/installs` remain on disk until you prune them manually
  (for example with `mise prune`).
