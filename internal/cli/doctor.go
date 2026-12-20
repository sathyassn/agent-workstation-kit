package cli

import (
	"fmt"
	"os"
	"os/user"
	"runtime"
	"strconv"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

// DoctorOptions configures test overrides for the doctor memory-baseline check.
type DoctorOptions struct {
	OS              string
	StorePath       string
	SystemStorePath string
	CgroupRoot      string
	AgentUID        int
	InvokerUID      *int
	EffectiveUID    *int
	LookupUID       func(name string) (int, error)
	Runner          platform.CommandRunner
}

type accountConfigTOML struct {
	Topology string `toml:"topology"`
	Accounts struct {
		Setup string `toml:"setup"`
		Agent string `toml:"agent"`
	} `toml:"accounts"`
	Resources map[string]any `toml:"resources"`
}

func readAccountConfigTOML(path string) (accountConfigTOML, error) {
	if path == "" {
		return accountConfigTOML{}, nil
	}
	// #nosec G304 -- operator-supplied read-only configuration file path.
	raw, err := os.ReadFile(path)
	if err != nil {
		return accountConfigTOML{}, fmt.Errorf("read config %q: %w", path, err)
	}
	var cfg accountConfigTOML
	if err := toml.Unmarshal(raw, &cfg); err != nil {
		return accountConfigTOML{}, fmt.Errorf("parse config %q: %w", path, err)
	}
	return cfg, nil
}

func defaultLookupUID(name string) (int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, fmt.Errorf("lookup account %q: %w", name, err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, fmt.Errorf("parse uid %q for %q: %w", u.Uid, name, err)
	}
	return uid, nil
}

func resolveConfiguredAgentAccount(cfgPath string, invokerUID int, lookupUID func(string) (int, error)) (string, int, contract.Topology, map[contract.ConfigKey]string, bool, error) {
	if lookupUID == nil {
		lookupUID = defaultLookupUID
	}
	cfg, err := readAccountConfigTOML(cfgPath)
	if err != nil {
		return "", 0, "", nil, false, err
	}
	topo := contract.Topology(cfg.Topology)
	agentName := cfg.Accounts.Agent
	if agentName == "" && topo == contract.TopologySingle {
		agentName = cfg.Accounts.Setup
	}
	agentUID := invokerUID
	if agentName != "" {
		uid, err := lookupUID(agentName)
		if err != nil {
			return "", 0, "", nil, false, fmt.Errorf("resolve configured agent account %q: %w", agentName, err)
		}
		agentUID = uid
	}
	dedicatedAgent := topo != contract.TopologySingle &&
		cfg.Accounts.Agent != "" &&
		((cfg.Accounts.Setup != "" && cfg.Accounts.Agent != cfg.Accounts.Setup) ||
			(cfg.Accounts.Setup == "" && agentUID != invokerUID))
	resCfg := make(map[contract.ConfigKey]string, len(cfg.Resources))
	for k, v := range cfg.Resources {
		resCfg[contract.ConfigKey("resources."+k)] = fmt.Sprint(v)
	}
	return agentName, agentUID, topo, resCfg, dedicatedAgent, nil
}

func newDoctorCommand(opts Options, flags *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbDoctor.String(),
		Short: "Check the machine's health",
		Long:  "Measure non-agent memory baseline and check machine health. Previews without writing unless --apply is given.",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if err := refuseJSON(flags, cmd); err != nil {
				return err
			}
			invokerUID := os.Getuid()
			effectiveUID := os.Geteuid()
			var lookupUID func(string) (int, error)
			var sysStorePath string

			dOpts := resourcelimits.DoctorBaselineOptions{
				OS:          runtime.GOOS,
				MeasureOnly: !flags.apply,
			}
			if opts.Doctor != nil {
				if opts.Doctor.OS != "" {
					dOpts.OS = opts.Doctor.OS
				}
				dOpts.StorePath = opts.Doctor.StorePath
				sysStorePath = opts.Doctor.SystemStorePath
				dOpts.CgroupRoot = opts.Doctor.CgroupRoot
				dOpts.Runner = opts.Doctor.Runner
				lookupUID = opts.Doctor.LookupUID
				if opts.Doctor.InvokerUID != nil {
					invokerUID = *opts.Doctor.InvokerUID
				}
				if opts.Doctor.EffectiveUID != nil {
					effectiveUID = *opts.Doctor.EffectiveUID
				}
			}

			dedicatedAgent := false
			if opts.Doctor != nil && opts.Doctor.AgentUID > 0 {
				dOpts.AgentUID = opts.Doctor.AgentUID
				dedicatedAgent = opts.Doctor.AgentUID != invokerUID
			} else if flags.config != "" {
				_, uid, _, _, dedicated, err := resolveConfiguredAgentAccount(flags.config, invokerUID, lookupUID)
				if err != nil {
					return err
				}
				dOpts.AgentUID = uid
				dedicatedAgent = dedicated
			} else {
				dOpts.AgentUID = invokerUID
			}
			// On macOS, only exclude an entire Unix UID when the configured agent
			// runs under a dedicated separate account; on a shared account,
			// ParseNonAgentPSRSSBytes excludes agent CLI trees while keeping
			// desktop applications (TSK-045 M2).
			if dedicatedAgent {
				uidCopy := dOpts.AgentUID
				dOpts.DarwinFilter.AgentUID = &uidCopy
			}

			if dOpts.StorePath == "" {
				if effectiveUID == 0 {
					if sysStorePath != "" {
						dOpts.StorePath = sysStorePath
					} else {
						dOpts.StorePath = resourcelimits.DefaultBaselineStoreRelPath
					}
					dOpts.SystemMode = true
				} else if p := resourcelimits.DefaultUserBaselinePath(opts.Getenv("XDG_STATE_HOME"), opts.Getenv("HOME")); p != "" {
					dOpts.StorePath = p
				} else {
					dOpts.StorePath = resourcelimits.DefaultBaselineStoreRelPath
				}
			}
			sample, err := resourcelimits.SampleDoctorBaseline(cmd.Context(), dOpts)
			if err != nil {
				return fmt.Errorf("doctor memory baseline: %w", err)
			}
			gib := float64(sample.Bytes) / float64(1024*1024*1024)
			approx := ""
			if sample.Source.IsApproximate() {
				approx = " (approximate)"
			}
			if !flags.apply {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Memory baseline sample (preview): %.2f GiB (%s)%s; rerun with --apply to record to %s\n", gib, sample.Source, approx, dOpts.StorePath); err != nil { //nolint:forbidigo // writes to cobra stdout
					return fmt.Errorf("write doctor output: %w", err)
				}
				return nil
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Memory baseline sample recorded: %.2f GiB (%s)%s\n", gib, sample.Source, approx); err != nil { //nolint:forbidigo // writes to cobra stdout
				return fmt.Errorf("write doctor output: %w", err)
			}
			return nil
		}),
	}
}
