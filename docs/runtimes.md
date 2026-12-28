# Runtimes unit: pinned `mise` configuration and lockfile

[Documentation home](README.md) · [Development tooling](05-tooling.md)

The `runtimes` unit (`EPC-013`, agent scope, depends on `shell`) manages
pinned language runtimes through `mise`. Developer CLIs (`gh`, `glab`, `codex`,
`claude-code`, `herdr`) remain in the registry-driven `tools` unit (`EPC-011`).

## Commands

Run them as the account that gets the runtimes, not as root:

| Command | What it does |
|---|---|
| `wskit runtimes plan` | Shows the changes. It changes nothing. |
| `wskit runtimes apply` | Shows the same. With `--apply` it writes the two files, lets mise install Node.js and checks the result. |
| `wskit runtimes verify` | Checks the files and the installed version. |
| `wskit runtimes status` | Says whether the two files are in place and whether an undo is possible. It does not look at the installed version. |
| `wskit runtimes revert` | Shows the undo. With `--apply` and `--approve-plan` it does it. |
| `wskit runtimes explain` | Says what the part is for. |

Before the first apply:

- **mise:** `wskit` uses the one in `~/.local/bin/mise` or on `PATH`.
  - **On Ubuntu,** `apply` installs a missing mise first, into `~/.local/bin/mise`. The
    preview shows it as `mise:program` with the version. It is the version in
    `config/mise-bootstrap.toml`, and its SHA-256 is checked before it starts. If
    something stands in the way, such as a folder that other accounts may write into, the
    preview names it and the command that solves it. An undo leaves mise installed. By
    hand, in the folder of the kit: `python3 scripts/install-mise.py --baseline --apply`.
  - **On a Mac,** mise comes from Homebrew, with the part
    [`packages-user`](packages-user.md) or with `brew install mise`. Homebrew installs its
    newest version. `wskit` finds it also when Homebrew is not in the `PATH` of the account.
- **The folder:** `apply` makes `~/.config/mise` if it is missing, for this account alone
  (0700). An undo leaves the folder, and the preview says so. If `~/.config` or
  `~/.config/mise` is a link, the part stops and changes nothing.
- **Your own files:** If `config.toml` or `mise.lock` in that folder exists with
  other content and `wskit` did not write it, `apply` changes nothing and exits
  with status 2. Move the file away first.
- **On Ubuntu, sign in as the account:** `wskit` starts mise under the service manager of
  the account, and that runs only while the account is signed in, with ssh or at the
  machine. In a shell from `sudo -u` or `su`, the preview says that the apply is blocked,
  and `apply` changes nothing and exits with status 2.
- **On a Mac, sign in at the screen,** or through Screen Sharing: macOS starts the
  programs of an account only there. While the account is signed in, you can also run the
  command over SSH. Over SSH alone an apply that starts mise is blocked in the same way.
- **An apply that starts no program** needs no sign-in on either system, for example when
  everything is in place already.
- **The network:** `plan`, `apply` and `verify` read the checksum list of the
  pinned release from `https://nodejs.org/dist/`. Without it, or if it names
  another checksum, they stop and change nothing.

Only `apply --apply` lets mise install something. While mise answers a question of
`wskit`, its automatic install is off, and it writes into a private folder that `wskit`
deletes afterwards.

If the install fails, `apply` puts both files back as they were. Do not edit them
while it runs: `wskit` cannot tell your edit from a change by mise, so it puts the
file back all the same. It first saves what the file held when mise ended, and the
message and `wskit runtimes status` name the copy after `your edit is in`.

While mise works:

- **No progress for 10 seconds:** `wskit` says in one line that it sees none. It looks at
  the size of what mise downloads and installs, so mise can still be at work. mise goes
  on. If the install then fails, the message names the network when it can be the cause.
- **You stop it:** Ctrl-C, a closed terminal and a shutdown of the machine all end the
  install. `wskit` then puts both files back and exits with status 130. If you stop it
  earlier, it changes nothing and the status is the same.

In this version the commands take no options: `--config` is refused, so
`runtimes.pins_json` and `runtimes.repos` below have no effect yet. A shell finds
the installed Node.js only if it activates mise. The [shell part](shell.md) does
that for zsh.

## What `runtimes` manages

- **`~/.config/mise/config.toml`:** Sets `min_version`, `lockfile = true`,
  `minimum_release_age`, and exact `X.Y.Z` versions under `[tools]`.
- **`~/.config/mise/mise.lock`:** Written in Mise 2026.8.0 lockfile format
  (`lockfile_version = 1` with `[tools.<name>.platforms.<os-arch>]` entries
  pinning each artifact `url` and `checksum = "sha256:..."`). The built-in
  baseline pins Node.js `24.18.0` with digests from upstream `SHASUMS256.txt`;
  additional runtimes (`python`, `bun`, `pnpm`) are added via
  `runtimes.pins_json` with verified per-platform digests.
- **Beside [`tools`](tools.md):** For its install, this part shows mise only its own
  `config.toml`. The file of `tools` in `conf.d` names tools that `mise.lock` does not
  have, and `--locked` would stop at them. `config.toml` wins over `conf.d`, so the
  Node.js of this part stays the default.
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
<tool>@<version>` confirms it is installed. These queries change nothing. Only
these variables are set for them:

- `HOME` and `PATH`;
- `MISE_AUTO_INSTALL=false`, so mise installs nothing;
- `MISE_CACHE_DIR` and `MISE_STATE_DIR`, two folders in a private temporary
  folder that the unit removes afterwards;
- `MISE_OFFLINE=true`, so mise does not use the network.

`mise ls-remote` runs with the same variables except `MISE_OFFLINE`, because it
needs the network.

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

- **Verify:** `wskit runtimes verify` checks both files, and that mise starts
  the pinned version in the home folder. It reads the checksum list of Node.js
  too, so it needs the network.
- **Undo:** `wskit runtimes revert` shows what it would do and a `VALUE`.
  `wskit runtimes revert --apply --approve-plan VALUE` removes the two files
  that `apply` created. `wskit revert --to baseline` undoes this part too. mise, the
  versions of Node.js that it installed, and the folder `~/.config/mise` stay, and the
  preview says so.
- **After an edit:** If one of the two files is not exactly as `wskit` left it,
  `apply` and `revert` change nothing, name the file and exit with status 6. The
  preview of `apply` says "blocked" and names the file too. Take your change out first.
- **After an interruption:** Until the interrupted run is settled, `apply`,
  `revert` and `status` change nothing and exit with status 4. `wskit resume` names
  the files that the run left and the steps to go on by hand.
- **What stays:** The runtimes that mise downloaded stay in
  `~/.local/share/mise/installs`. `mise prune` removes those that nothing uses.
