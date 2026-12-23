package indexing

import (
	"encoding/json"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

const explainSchemaVersion = 1

// Explain builds a schema-valid contract.Explain document (explain.schema.json)
// for the indexing unit or one of its settings, populated with curated links
// from registry/sources.toml.
func Explain(subject string) (contract.Explain, error) {
	presets, err := registry.LoadEmbeddedPresets()
	if err != nil {
		return contract.Explain{}, fmt.Errorf("load presets: %w", err)
	}
	sources, err := registry.LoadEmbeddedSources()
	if err != nil {
		return contract.Explain{}, fmt.Errorf("load sources: %w", err)
	}
	unitSources := registry.SourcesForUnit(sources, contract.UnitIndexing)

	switch subject {
	case "", string(contract.UnitIndexing):
		defJSON, err := json.Marshal(presets.Defaults.Indexing.MacOSDevelopmentVolumes)
		if err != nil {
			return contract.Explain{}, fmt.Errorf("encode default: %w", err)
		}
		return contract.Explain{
			SchemaVersion: explainSchemaVersion,
			Subject:       string(contract.UnitIndexing),
			What:          "Exclude a dedicated macOS APFS development volume from Spotlight indexing, the FSEvents on-disk log and Time Machine backups.",
			Why:           "Heavy file churn in repositories, worktrees and node_modules causes Spotlight and fseventsd to consume CPU and memory for days. On by default for developer and agent-host at every tier (registry/presets.toml).",
			Options: []string{
				"indexing.macos_development_volumes=off (default): disable Spotlight, remove .Spotlight-V100 via mdutil -X, write .fseventsd/no_log, exclude the volume from Time Machine with tmutil addexclusion -v when a destination exists and restart fseventsd once on the dedicated APFS dev volume",
				"indexing.macos_development_volumes=on: opt out of future applies and leave volume indexing unchanged (use `wskit indexing revert --apply` to undo changes already applied)",
				"indexing.keep_spotlight=true: keep Spotlight enabled and turn off only the FSEvents on-disk log (.fseventsd/no_log)",
				"no dedicated APFS volume: no volume-level changes; emit a System Settings Spotlight Privacy hand-over verified by `wskit indexing verify --workspace <dir>` and place .noindex only inside known kit-owned cache/build roots",
			},
			Default:          defJSON,
			Risk:             "Refuses the system volume and any volume holding File Provider cloud storage (.CloudStorage, Library/CloudStorage, or fileproviderctl dump domains). Removing .Spotlight-V100 via mdutil -X cannot be undone because macOS rebuilds the index when Spotlight is re-enabled.",
			Undo:             "Run `wskit indexing revert --apply` to restore managed Spotlight, .fseventsd/no_log and Time Machine exclusion settings to the state before the first apply; the first-apply receipt is preserved across re-applies.",
			ManualEquivalent: "mdutil -i off /Volumes/Dev && mdutil -X /Volumes/Dev && touch /Volumes/Dev/.fseventsd/no_log && tmutil addexclusion -v /Volumes/Dev && launchctl kickstart -k system/com.apple.fseventsd",
			Sources:          unitSources,
		}, nil

	case string(KeyMacOSDevelopmentVolumes):
		defJSON, err := json.Marshal(presets.Defaults.Indexing.MacOSDevelopmentVolumes)
		if err != nil {
			return contract.Explain{}, fmt.Errorf("encode default: %w", err)
		}
		return contract.Explain{
			SchemaVersion: explainSchemaVersion,
			Subject:       string(KeyMacOSDevelopmentVolumes),
			What:          "Controls whether volume-level indexing is turned off on a dedicated macOS APFS development volume.",
			Why:           "Prevents Spotlight and fseventsd CPU and memory churn on development volumes; enabled by default for developer and agent-host at every tier (registry/presets.toml).",
			Options: []string{
				"off (default): turn off Spotlight and FSEvents on-disk logging on the dedicated APFS development volume",
				"on: opt out and skip volume-level indexing suppression",
			},
			Default:          defJSON,
			Risk:             "Turning indexing off removes Spotlight search on that development volume; live file watching keeps working.",
			Undo:             "Run `wskit indexing revert --apply` to undo changes already applied and restore the pre-first-apply state; set indexing.macos_development_volumes=on to opt out of future applies.",
			ManualEquivalent: "mdutil -i off /Volumes/Dev and touch /Volumes/Dev/.fseventsd/no_log",
			Sources:          unitSources,
		}, nil

	case string(KeyKeepSpotlight):
		defJSON, err := json.Marshal(presets.Defaults.Indexing.KeepSpotlight)
		if err != nil {
			return contract.Explain{}, fmt.Errorf("encode default: %w", err)
		}
		return contract.Explain{
			SchemaVersion: explainSchemaVersion,
			Subject:       string(KeyKeepSpotlight),
			What:          "Keeps Spotlight indexing enabled on the dedicated APFS development volume and disables only the FSEvents on-disk log.",
			Why:           "Allows operators who rely on Spotlight search on their development volume to stop FSEvents disk-log churn without disabling Spotlight.",
			Options: []string{
				"false (default): turn off Spotlight, erase .Spotlight-V100, disable FSEvents on-disk log and add Time Machine exclusion",
				"true: write .fseventsd/no_log and restart fseventsd once while leaving Spotlight and Time Machine untouched",
			},
			Default:          defJSON,
			Risk:             "Spotlight continues indexing file churn on the development volume when true.",
			Undo:             "Run `wskit indexing revert --apply` to restore .fseventsd/no_log to its pre-first-apply state.",
			ManualEquivalent: "touch /Volumes/Dev/.fseventsd/no_log && launchctl kickstart -k system/com.apple.fseventsd",
			Sources:          registry.SourcesForTopic(sources, "fsevents"),
		}, nil

	default:
		return contract.Explain{}, fmt.Errorf("%w: unknown explain subject %q", ErrInvalidConfig, subject)
	}
}
