# Workspace unit: agent workspace layout and repositories

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `workspace` unit (`EPC-021`, user/agent scope, depends on `tools` and
`git-identity`) sets up the agent workspace directory layout and configured Git
repositories from profile inputs on Linux and macOS.

## What `workspace` manages

- **Workspace root and subdirectories:** Creates `workspace.root` (default
  `~/workspace`) and `workspace.subdirs` (default `projects,scratch`) with mode
  `0700`. Every existing ancestor is checked without following symlinks;
  symlinks along managed paths are refused.
- **Configured Git repositories (`workspace.repos`):** Clones missing
  repositories using a trusted absolute `git` binary with isolated environment
  (`GIT_TERMINAL_PROMPT=0`, `GIT_CONFIG_NOSYSTEM=1`,
  `GIT_SSH_COMMAND="ssh -o BatchMode=yes"`, forwarding `HOME` and
  `SSH_AUTH_SOCK` when set for non-interactive SSH agent or user credential
  helper auth) and `--` argument separation. Disallowed protocols (`ext::`,
  plain `http://`), embedded credentials/passwords (plain `ssh://user@host/...`
  usernames are permitted), flag-injection prefixes, and overlapping repository
  paths are refused. Existing repositories are verified for matching `origin`
  URL and branch without clobbering user data.
- **Ownership manifest (`~/.config/wskit/workspace.toml`):** Records which
  directories and repositories were created by `wskit` so pre-existing user
  directories and repositories are never deleted on revert.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit workspace verify` to confirm the manifest, workspace directories, and
  configured repositories match the plan.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit workspace revert`. Before mutating anything, revert checks symlink
  ancestors, computes the receipt delta (removing only repos and directories
  created by that apply when reverting a replacement receipt), and verifies
  every target repository is provably clean (`git status --porcelain --ignored`,
  `git stash list`, and `git rev-list --branches --not --remotes` must all exit
  0 with empty output; any dirty state or git error fails closed with
  `ErrRepoDirty`). Clean repositories are renamed to a sibling tombstone before
  deletion (swept cleanly on interrupted-revert resume), non-empty directories
  are preserved with a warning, and the manifest is restored or removed last.
