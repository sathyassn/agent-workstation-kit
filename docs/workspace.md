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
  (`GIT_TERMINAL_PROMPT=0`, `GIT_CONFIG_NOSYSTEM=1`) and `--` argument
  separation. Disallowed protocols (`ext::`, plain `http://`), embedded
  credentials, flag-injection prefixes, and overlapping repository paths are
  refused. Existing repositories are verified for matching `origin` URL and
  branch without clobbering user data.
- **Ownership manifest (`~/.config/wskit/workspace.toml`):** Records which
  directories and repositories were created by `wskit` so pre-existing user
  directories and repositories are never deleted on revert.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit workspace verify` to confirm the manifest, workspace directories, and
  configured repositories match the plan.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit workspace revert`. Before mutating anything, revert checks every
  kit-created repository for uncommitted or untracked changes and refuses if any
  repository is dirty. Clean kit-created repositories are removed first, empty
  kit-created directories deepest-first, and the manifest last so an interrupted
  revert resumes cleanly.
