// Package workspace implements the agent workspace setup unit (EPC-021,
// contract.UnitWorkspace, user/agent scope).
//
// It manages the agent workspace directory layout, ~/.config/wskit/workspace.toml
// manifest, and configured Git repository checkouts on Linux and macOS.
// Existing user directories and repositories with uncommitted work are never
// deleted on revert.
package workspace
