### Added

- Workspace unit (`internal/units/workspace`, EPC-021): creates the user workspace root and subdirectories, clones configured Git repositories with URL, branch, and symlink guards, tracks non-file layout state through `StateProvider` for rollback and fresh-process `engine.Resume`, and fails closed before deleting a repository during revert or restore if it has uncommitted/ignored files, stashes, a detached `HEAD`, unpushed commits or tags, or linked worktrees.
  ([#76](https://github.com/sathyassn/agent-workstation-kit/pull/76))
