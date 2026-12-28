package mcp

import "errors"

// Sentinel errors returned by the mcp unit.
var (
	ErrInvalidConfig         = errors.New("mcp: invalid configuration")
	ErrUnknownServer         = errors.New("mcp: no server with this name in the list of the kit")
	ErrUnpinnedVersion       = errors.New("mcp: stdio server must be pinned to an exact version")
	ErrChatConnectorDisabled = errors.New("mcp: chat-account connectors are off by default in coding-agent sessions")
	ErrPlanUnknown           = errors.New("mcp: unknown plan id")
	ErrPlanBlocked           = errors.New("mcp: plan has unresolved blockers")
	ErrPlanDrifted           = errors.New("mcp: something changed since the preview")
	// ErrBroken reports a settings file that cannot be read as JSON or TOML.
	ErrBroken = errors.New("mcp: the settings file cannot be read")
	// ErrForm reports a settings file that holds the setting in a form that the kit
	// does not edit.
	ErrForm = errors.New("mcp: the settings file has a form that wskit does not change")
	// ErrJournalUndo says that the journal takes the changes back, not the unit.
	ErrJournalUndo = errors.New("mcp: `wskit mcp revert` takes the changes back from the journal")
)
