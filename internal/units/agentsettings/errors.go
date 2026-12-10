package agentsettings

import "errors"

// Sentinel errors returned by the agent-settings unit and doctor checks.
var (
	// ErrProjectScopeRefused reports an attempt to write a user-scope-only
	// Claude setting (such as instructionFiles) into a project-scope path.
	ErrProjectScopeRefused = errors.New("claude instructionFiles is user-scope only; project-scope path refused")

	// ErrSymlinkTarget reports a target file or config home that is a symbolic link.
	ErrSymlinkTarget = errors.New("refusing to read or modify symbolic link target")

	// ErrInvalidConfig reports an unsupported configuration value for agent-settings.
	ErrInvalidConfig = errors.New("invalid agent-settings configuration")

	// ErrInvalidSettingsJSON reports a Claude settings.json file that cannot be parsed as a JSON object.
	ErrInvalidSettingsJSON = errors.New("invalid claude settings JSON")

	// ErrInvalidSettingsShape reports a Claude settings.json file whose nested
	// pluginConfigs path contains a non-object value where an object is required.
	ErrInvalidSettingsShape = errors.New("unexpected non-object value along pluginConfigs path")

	// ErrBackupMissing reports a revert change whose pre-apply backup could not be found.
	ErrBackupMissing = errors.New("backup missing for revert target")

	// ErrBackupMismatch reports a backup whose SHA-256 digest does not match the receipt.
	ErrBackupMismatch = errors.New("backup digest does not match receipt before-digest")

	// ErrPlanDrift reports that a target file on disk changed between Plan and Apply.
	ErrPlanDrift = errors.New("live target changed since plan preview")

	// ErrPresetLoad reports a failure reading or decoding registry/presets.toml.
	ErrPresetLoad = errors.New("load presets registry")

	// ErrSourcesLoad reports a failure reading or decoding registry/sources.toml.
	ErrSourcesLoad = errors.New("load sources registry")
)
