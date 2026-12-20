package agentsettings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Environment keys wired into the agent settings bundle for the capped
// resource runner (SPC-001 "Best-practice defaults", standard and full tiers).
const (
	EnvResourceRunner     = "WSKIT_RESOURCE_RUNNER"
	EnvAgentJobsInCeiling = "WSKIT_AGENT_JOBS_IN_CEILING"
	EnvMacOSAgentQoS      = "WSKIT_MACOS_AGENT_QOS"

	keyEnv = "env"

	tierMinimal  = "minimal"
	tierStandard = "standard"
	tierFull     = "full"

	defaultWskitBin = "wskit"

	// legacyRunnerSandboxExclusion is the overly broad sandbox exclusion that
	// earlier drafts wrote; MergeAgentSettingsBundle removes it so wrapped
	// payloads always keep sandbox restrictions intact.
	legacyRunnerSandboxExclusion = "wskit resource-limits run-job *"
)

// BundleOptions configures the rendered agent settings bundle for a tier.
type BundleOptions struct {
	// Tier is "minimal", "standard", or "full". Empty defaults to "standard".
	Tier string
	// AgentJobsInCeiling controls whether standard/full agent launch paths wire
	// the capped job runner. Nil defaults to true.
	AgentJobsInCeiling *bool
	// WskitBin is the binary name or staged path written into the runner entry.
	// Empty defaults to "wskit".
	WskitBin string
	// MacOSAgentQoS is optionally recorded for macOS agent job launches.
	MacOSAgentQoS string
}

// ResourceRunnerSpec describes the resource runner configuration decoded from
// an agent settings bundle.
type ResourceRunnerSpec struct {
	Enabled    bool
	ArgvPrefix []string
	MacOSQoS   string
}

// MergeBundleResult holds the rendered agent settings JSON alongside structural
// decisions taken during MergeAgentSettingsBundleWithResult.
type MergeBundleResult struct {
	Data                    []byte
	RemovedLegacyExclusions []string
}

// MergeAgentSettingsBundle wires the capped resource runner environment keys
// for standard and full tiers (or removes/opts out for minimal tier or
// AgentJobsInCeiling = false) into existing agent settings JSON while
// preserving every other key. It never injects unrelated sandbox exclusions
// (such as orca * or orca-seat-cli *) and never adds the arbitrary-command
// runner wrapper to sandbox.excludedCommands; if a legacy runner exclusion
// entry is already present in sandbox.excludedCommands, it removes only that
// entry so wrapped payloads keep sandbox restrictions intact.
func MergeAgentSettingsBundle(existing []byte, opts BundleOptions) ([]byte, error) {
	res, err := MergeAgentSettingsBundleWithResult(existing, opts)
	if err != nil {
		return nil, err
	}
	return res.Data, nil
}

// MergeAgentSettingsBundleWithResult behaves identically to
// MergeAgentSettingsBundle and also reports any legacy sandbox exclusions
// removed from the decoded JSON settings.
func MergeAgentSettingsBundleWithResult(existing []byte, opts BundleOptions) (MergeBundleResult, error) {
	tier := strings.ToLower(strings.TrimSpace(opts.Tier))
	if tier == "" {
		tier = tierStandard
	}
	switch tier {
	case tierMinimal, tierStandard, tierFull:
	default:
		return MergeBundleResult{}, fmt.Errorf("unknown agent settings tier %q: %w", opts.Tier, ErrSettingsShape)
	}

	jobsEnabled := true
	if opts.AgentJobsInCeiling != nil {
		jobsEnabled = *opts.AgentJobsInCeiling
	}
	wireRunner := (tier == tierStandard || tier == tierFull) && jobsEnabled

	top := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) > 0 {
		var err error
		if top, err = decodeObject(existing); err != nil {
			return MergeBundleResult{}, fmt.Errorf("settings: %w", err)
		}
	}

	var err error
	var removedLegacy []string
	if rawSandbox, ok := top[keySandbox]; ok {
		sandbox, derr := decodeObject(rawSandbox)
		if derr != nil {
			return MergeBundleResult{}, fmt.Errorf("%s: %w", keySandbox, derr)
		}
		if rawCmds, hasCmds := sandbox[keyExcludedCommands]; hasCmds {
			commands, cerr := decodeStrings(rawCmds)
			if cerr != nil {
				return MergeBundleResult{}, fmt.Errorf("%s.%s: %w", keySandbox, keyExcludedCommands, cerr)
			}
			if slices.Contains(commands, legacyRunnerSandboxExclusion) {
				commands = slices.DeleteFunc(commands, func(s string) bool { return s == legacyRunnerSandboxExclusion })
				removedLegacy = append(removedLegacy, legacyRunnerSandboxExclusion)
				if sandbox[keyExcludedCommands], err = encode(commands); err != nil {
					return MergeBundleResult{}, err
				}
				if top[keySandbox], err = encode(sandbox); err != nil {
					return MergeBundleResult{}, err
				}
			}
		}
	}

	envObj := map[string]json.RawMessage{}
	hadEnv := false
	if raw, ok := top[keyEnv]; ok {
		hadEnv = true
		if envObj, err = decodeObject(raw); err != nil {
			return MergeBundleResult{}, fmt.Errorf("%s: %w", keyEnv, err)
		}
	}
	if wireRunner {
		bin := strings.TrimSpace(opts.WskitBin)
		if bin == "" {
			bin = defaultWskitBin
		}
		if envObj[EnvResourceRunner], err = encode(bin + " resource-limits run-job --apply --"); err != nil {
			return MergeBundleResult{}, err
		}
		if envObj[EnvAgentJobsInCeiling], err = encode("true"); err != nil {
			return MergeBundleResult{}, err
		}
		if qos := strings.TrimSpace(opts.MacOSAgentQoS); qos != "" {
			if envObj[EnvMacOSAgentQoS], err = encode(qos); err != nil {
				return MergeBundleResult{}, err
			}
		}
		if top[keyEnv], err = encode(envObj); err != nil {
			return MergeBundleResult{}, err
		}
	} else {
		delete(envObj, EnvResourceRunner)
		delete(envObj, EnvMacOSAgentQoS)
		if (tier == tierStandard || tier == tierFull) && !jobsEnabled {
			if envObj[EnvAgentJobsInCeiling], err = encode("false"); err != nil {
				return MergeBundleResult{}, err
			}
		} else {
			delete(envObj, EnvAgentJobsInCeiling)
		}
		if len(envObj) > 0 || hadEnv {
			if len(envObj) == 0 {
				delete(top, keyEnv)
			} else if top[keyEnv], err = encode(envObj); err != nil {
				return MergeBundleResult{}, err
			}
		}
	}

	out, err := encode(top)
	if err != nil {
		return MergeBundleResult{}, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, out, "", "  "); err != nil {
		return MergeBundleResult{}, fmt.Errorf("indent settings: %w", err)
	}
	pretty.WriteByte('\n')
	return MergeBundleResult{
		Data:                    pretty.Bytes(),
		RemovedLegacyExclusions: removedLegacy,
	}, nil
}

// ParseResourceRunner extracts the resource runner configuration from a
// rendered agent settings JSON bundle.
func ParseResourceRunner(settings []byte) (ResourceRunnerSpec, error) {
	if len(bytes.TrimSpace(settings)) == 0 {
		return ResourceRunnerSpec{}, nil
	}
	top, err := decodeObject(settings)
	if err != nil {
		return ResourceRunnerSpec{}, fmt.Errorf("settings: %w", err)
	}
	rawEnv, ok := top[keyEnv]
	if !ok {
		return ResourceRunnerSpec{}, nil
	}
	envObj, err := decodeObject(rawEnv)
	if err != nil {
		return ResourceRunnerSpec{}, fmt.Errorf("%s: %w", keyEnv, err)
	}
	decodeStr := func(key string) (string, bool, error) {
		raw, exists := envObj[key]
		if !exists {
			return "", false, nil
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false, fmt.Errorf("%s.%s: %w", keyEnv, key, ErrSettingsShape)
		}
		return s, true, nil
	}

	enabledStr, hasEnabled, err := decodeStr(EnvAgentJobsInCeiling)
	if err != nil {
		return ResourceRunnerSpec{}, err
	}
	runnerStr, hasRunner, err := decodeStr(EnvResourceRunner)
	if err != nil {
		return ResourceRunnerSpec{}, err
	}
	qosStr, _, err := decodeStr(EnvMacOSAgentQoS)
	if err != nil {
		return ResourceRunnerSpec{}, err
	}

	if hasEnabled && strings.EqualFold(strings.TrimSpace(enabledStr), "false") {
		return ResourceRunnerSpec{Enabled: false, MacOSQoS: qosStr}, nil
	}
	if !hasRunner || strings.TrimSpace(runnerStr) == "" {
		return ResourceRunnerSpec{Enabled: false, MacOSQoS: qosStr}, nil
	}
	return ResourceRunnerSpec{
		Enabled:    true,
		ArgvPrefix: strings.Fields(runnerStr),
		MacOSQoS:   qosStr,
	}, nil
}
