// Package workspace implements the agent workspace setup unit (EPC-021,
// contract.UnitWorkspace, user/agent scope).
//
// It manages the agent workspace directory layout, ~/.config/wskit/workspace.toml
// manifest, and configured Git repository checkouts on Linux and macOS.
// Revert fails closed whenever cleanliness cannot be proven (including ignored
// files, stashes, unpushed commits, or git command errors), removes only the
// receipt delta via sibling tombstone renames, checks symlink ancestors, and
// preserves non-empty directories.
//
// The commands use FolderUnit instead of Unit. It makes only the folders, one
// journal entry each, so a later command can take them back.
package workspace
