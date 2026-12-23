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

## Toolchains pinned by managed repositories

Set `runtimes.repos` to a JSON array of absolute repository paths. For each
repository, `Plan` reads these pin files and changes nothing:

| File | What it pins |
|---|---|
| `go.mod` | Go: the `toolchain goX.Y.Z` line, else the `go X.Y.Z` line |
| `rust-toolchain`, `rust-toolchain.toml` | Rust: the channel, which must be `X.Y.Z` |
| `.nvmrc`, `.node-version` | Node.js (a leading `v` is accepted) |
| `.tool-versions` | Go (`golang`), Node.js (`nodejs`), Rust, Python; every version on a line is checked and must be the same |
| `mise.toml`, `.mise.toml` | The same tools under `[tools]`; every entry of a version list is checked and must be the same |

A pin file larger than 1 MiB is refused from its size, before it is read.

The plan lists one `mise:install:<tool>@<version>` change for each distinct
pinned version. It is `set` when that version is not yet active in every
repository that pins it, and `none` otherwise, so a repeat apply changes nothing.

`Apply` runs `mise install <tool>@<version>` in `~/.config/mise`, never inside
the repository, so mise does not read or trust the repository's own config
while installing. mise keeps its checksum checks and the `minimum_release_age`
policy. To activate the pinned version inside the repository, the managed
`config.toml` sets `idiomatic_version_file_enable_tools` for tools pinned
through `go.mod`, `rust-toolchain`, `.nvmrc` or `.node-version`. mise reads
`go.mod` from version 2026.7.13, and the kit already requires 2026.8.0.
Repository files are never changed. A repository `mise.toml` still needs the
operator's own `mise trust` before mise reads it.

`Plan` and `Apply` check each pinned version upstream with
`mise ls-remote <tool> <version>`: the exact version must be listed. The
install itself relies on mise's checksum checks.

`Verify` adds the `runtimes.repo_pins` check: the version mise activates in
each repository must equal the pin. The unit reads it with `mise current
<tool>` inside the repository, and counts it only when `mise where
<tool>@<version>` confirms it is installed. These queries change nothing and
run with only `HOME` and `PATH` set.

The unit refuses, before any change, and names the repository, pin file and
version when:

- a pin cannot be parsed or is not an exact `X.Y.Z` version (`go 1.26`,
  `lts/*`, `stable`, `latest`, `system`), or has a malformed prerelease
  suffix (`1.2.3-..`, `1.2.3-rc..1`, `1.2.3-01`);
- a pin file is larger than 1 MiB;
- a tool is not Go, Node.js, Rust or Python (`ErrRepoPinUnsupported`);
- two pin files in one repository, two lines of one file, or a fallback list
  on one line name different versions of a tool, or a `go.mod` toolchain is
  older than its `go` line (`ErrRepoPinConflict`);
- the upstream source does not list the version, mise is missing, or the
  upstream query fails (`ErrPinUnavailable`, `ErrChecksumMismatch`);
- the pins changed between `Plan` and `Apply` (`ErrPlanDrifted`).

It never falls back to the host's version.

## Fail-closed pin policy

Moving tags (`latest`, `lts`), partial versions (`3.13`), `v`-prefixed strings,
leading zeroes, malformed prerelease suffixes (`1.2.3-..`), malformed SHA-256 digests, and non-HTTPS/userinfo URLs are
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
