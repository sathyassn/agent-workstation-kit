package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

const (
	flagAgentSettingsFile = "settings"
	envAgentSettingsPath  = "WSKIT_AGENT_SETTINGS"
	envClaudeConfigDir    = "CLAUDE_CONFIG_DIR"
)

type agentSettingsResponse struct {
	SchemaVersion           int      `json:"schema_version"`
	Path                    string   `json:"path"`
	Tier                    string   `json:"tier"`
	Applied                 bool     `json:"applied"`
	RunnerEnabled           bool     `json:"runner_enabled"`
	RunnerArgv              []string `json:"runner_argv,omitempty"`
	MacOSQoS                string   `json:"macos_agent_qos,omitempty"`
	RemovedLegacyExclusions []string `json:"removed_legacy_exclusions,omitempty"`
}

func resolveDefaultAgentSettingsPath(explicit string, getenv func(string) string) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		return p, nil
	}
	if p := strings.TrimSpace(getenv(envAgentSettingsPath)); p != "" {
		return p, nil
	}
	if dir := strings.TrimSpace(getenv(envClaudeConfigDir)); dir != "" {
		return filepath.Join(dir, "settings.json"), nil
	}
	home := strings.TrimSpace(getenv("HOME"))
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", errors.New("cannot resolve agent settings path: HOME is unset")
		}
	}
	return filepath.Join(home, ".claude", "settings.json"), nil
}

func loadAgentSettingsBundleOptions(configPath, tierOverride string, getenv func(string) string) (agentsettings.BundleOptions, error) {
	tier := strings.TrimSpace(tierOverride)
	var jobsPtr *bool
	var macQoS string

	if configPath != "" {
		rawBytes, err := os.ReadFile(configPath) //nolint:gosec // operator-supplied read-only config file
		if err != nil {
			return agentsettings.BundleOptions{}, fmt.Errorf("read config file: %w", err)
		}
		// Check planning config keys (tier, resources.*) when present.
		if pc, perr := planner.ReadConfig(rawBytes); perr == nil {
			if tier == "" && pc.Tier != "" {
				tier = string(pc.Tier)
			}
			if pc.Resources != nil {
				if pc.Resources.AgentJobsInCeiling != nil {
					v := *pc.Resources.AgentJobsInCeiling
					jobsPtr = &v
				}
				if pc.Resources.MacOSAgentQoS != "" {
					macQoS = pc.Resources.MacOSAgentQoS
				}
			}
		}
		cfgMap, err := loadResourceLimitsConfig(configPath, getenv)
		if err != nil {
			return agentsettings.BundleOptions{}, err
		}
		if raw, ok := cfgMap[resourcelimits.KeyAgentJobsInCeiling]; ok && jobsPtr == nil {
			if b, berr := strconv.ParseBool(strings.TrimSpace(raw)); berr == nil {
				jobsPtr = &b
			}
		}
		if raw, ok := cfgMap[resourcelimits.KeyMacOSAgentQoS]; ok && macQoS == "" {
			macQoS = raw
		}
	} else {
		// Respect environment overrides through schema resolution.
		res, err := schema.Resolve(schema.ResolveOptions{Getenv: getenv})
		if err != nil {
			return agentsettings.BundleOptions{}, mapSchemaError(err)
		}
		if v, ok := res.Get(schema.KeyResourcesAgentJobsInCeiling); ok {
			if b, ok := v.Value.(bool); ok {
				jobsPtr = &b
			}
		}
		if v, ok := res.Get(schema.KeyResourcesMacOSAgentQos); ok {
			if s, ok := v.Value.(string); ok {
				macQoS = s
			}
		}
	}

	if tier == "" {
		tier = "standard"
	}
	return agentsettings.BundleOptions{
		Tier:               tier,
		AgentJobsInCeiling: jobsPtr,
		MacOSAgentQoS:      macQoS,
	}, nil
}

func wireAgentSettingsCommands(unit *cobra.Command, opts Options, flags *sharedFlags) {
	handle := func(applyAllowed bool) func(cmd *cobra.Command, tierFlag, settingsFlag *string) error {
		return func(cmd *cobra.Command, tierFlag, settingsFlag *string) error {
			if !applyAllowed && flags.apply {
				return NewRefusal("plan-is-read-only", errors.New("agent-settings plan does not accept --apply"))
			}
			settingsPath, err := resolveDefaultAgentSettingsPath(*settingsFlag, opts.Getenv)
			if err != nil {
				return NewRefusal("agent-settings", err)
			}
			bundleOpts, err := loadAgentSettingsBundleOptions(flags.config, *tierFlag, opts.Getenv)
			if err != nil {
				return err
			}
			var existing []byte
			if raw, rerr := os.ReadFile(settingsPath); rerr == nil { //nolint:gosec // user agent settings path
				existing = raw
			} else if !errors.Is(rerr, fs.ErrNotExist) {
				return fmt.Errorf("read agent settings %s: %w", settingsPath, rerr)
			}

			mergeRes, err := agentsettings.MergeAgentSettingsBundleWithResult(existing, bundleOpts)
			if err != nil {
				return NewRefusal("agent-settings", err)
			}
			merged := mergeRes.Data
			spec, err := agentsettings.ParseResourceRunner(merged)
			if err != nil {
				return fmt.Errorf("parse rendered agent settings: %w", err)
			}

			applied := false
			if applyAllowed && flags.apply {
				if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
					return fmt.Errorf("prepare agent settings folder: %w", err)
				}
				if err := engine.ReplaceFilePreservingMetadata(settingsPath, merged, 0o600); err != nil {
					return fmt.Errorf("write agent settings %s: %w", settingsPath, err)
				}
				applied = true
			}

			removedLegacy := mergeRes.RemovedLegacyExclusions

			resp := agentSettingsResponse{
				SchemaVersion:           configJSONVersion,
				Path:                    settingsPath,
				Tier:                    bundleOpts.Tier,
				Applied:                 applied,
				RunnerEnabled:           spec.Enabled,
				RunnerArgv:              spec.ArgvPrefix,
				MacOSQoS:                spec.MacOSQoS,
				RemovedLegacyExclusions: removedLegacy,
			}
			var plain bytes.Buffer
			if applied {
				appendf(&plain, "APPLIED agent-settings (%s, tier=%s, runner_enabled=%t)", settingsPath, bundleOpts.Tier, spec.Enabled)
			} else {
				appendf(&plain, "PREVIEW agent-settings (%s, tier=%s, runner_enabled=%t)", settingsPath, bundleOpts.Tier, spec.Enabled)
			}
			if len(removedLegacy) > 0 {
				appendf(&plain, " [removes legacy sandbox exclusion: %s]", strings.Join(removedLegacy, ", "))
			}
			return writeConfigResult(configRenderer(cmd, flags.json), resp, plain.String())
		}
	}

	if cmd := findChild(unit, contract.VerbPlan.String()); cmd != nil {
		var tierFlag, settingsFlag string
		cmd.Args = cobra.NoArgs
		cmd.Flags().StringVar(&tierFlag, flagTier, "", "select minimal, standard or full")
		cmd.Flags().StringVar(&settingsFlag, flagAgentSettingsFile, "", "path to the agent settings.json file")
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			return handle(false)(cmd, &tierFlag, &settingsFlag)
		})
	}

	if cmd := findChild(unit, contract.VerbApply.String()); cmd != nil {
		var tierFlag, settingsFlag string
		cmd.Args = cobra.NoArgs
		cmd.Flags().StringVar(&tierFlag, flagTier, "", "select minimal, standard or full")
		cmd.Flags().StringVar(&settingsFlag, flagAgentSettingsFile, "", "path to the agent settings.json file")
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			return handle(true)(cmd, &tierFlag, &settingsFlag)
		})
	}
}
