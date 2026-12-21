// Package workspace implements the agent workspace setup unit (EPC-021,
// contract.UnitWorkspace, user/agent scope).
//
// It manages the agent workspace directory layout, ~/.config/wskit/workspace.toml
// manifest, and configured Git repository checkouts on Linux and macOS.
// Revert fails closed whenever cleanliness cannot be proven (including ignored
// files, stashes, unpushed commits, or git command errors), removes only the
// receipt delta via sibling tombstone renames, checks symlink ancestors, and
// preserves non-empty directories.
package workspace
