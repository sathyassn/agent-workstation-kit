# Runtimes unit: pinned `mise` configuration and lockfile

[Documentation home](README.md) · [Development tooling](05-tooling.md)

The `runtimes` unit (`EPC-013`, agent scope, depends on `shell`) manages the
pinned language runtimes (`bun`, `node`, `pnpm`, `python`) through `mise`.
Developer CLIs (`gh`, `glab`, `codex`, `claude-code`, `herdr`) remain in the
registry-driven `tools` unit (`EPC-011`).

## What `runtimes` manages

- **`~/.config/mise/config.toml`:** Sets `min_version`, `lockfile = true`,
  `minimum_release_age`, and exact `X.Y.Z` versions under `[tools]`.
- **`~/.config/mise/mise.lock`:** Records the exact pinned version and
  `sha256:...` digest for every managed runtime.
- **Locked install:** Runs `mise install --locked` inside the engine's
  transaction containment when config, lockfile, or installed runtime versions
  differ from the approved plan.

## Fail-closed pin policy

Moving tags (`latest`, `lts`), partial versions (`3.13`), `v`-prefixed strings,
leading zeroes, malformed SHA-256 digests, and non-HTTPS source URLs are
rejected before any file changes.

Before both `Plan` and `Apply`, the unit verifies that every configured source
still serves its exact pinned version. If an upstream source drops or withdraws
a pin, the unit stops immediately with `ErrPinUnavailable` without modifying
`~/.config/mise/config.toml` or `~/.config/mise/mise.lock` or invoking `mise`.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit verify runtimes` to check `~/.config/mise/config.toml`,
  `~/.config/mise/mise.lock`, and every pinned runtime version.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit revert runtimes` to restore `~/.config/mise/config.toml` byte-for-byte
  from its pre-apply backup and remove `~/.config/mise/mise.lock` if `apply`
  created it. Revert is retry-safe if interrupted mid-way.
