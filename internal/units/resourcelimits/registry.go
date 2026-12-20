package resourcelimits

import (
	"fmt"
	"io/fs"
	"strings"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

// Configuration keys for TSK-044 desktop-service ceilings and agent job placement.
const (
	KeyDesktopServiceCeilings    contract.ConfigKey = "resources.desktop_service_ceilings"
	KeyAgentJobsInCeiling        contract.ConfigKey = "resources.agent_jobs_in_ceiling"
	KeyMacOSAgentQoS             contract.ConfigKey = "resources.macos_agent_qos"
	KeyMacOSContainerVMMemoryGiB contract.ConfigKey = "resources.macos_container_vm_memory_gib"
	KeyDesktopServicePrefix      string             = "resources.desktop_services."
)

// DesktopServiceDefault describes one registry entry for a leak-prone desktop service.
type DesktopServiceDefault struct {
	Unit        string `toml:"unit"`
	DisplayName string `toml:"display_name"`
	MemoryHigh  string `toml:"memory_high"`
	MemoryMax   string `toml:"memory_max"`
	CPUQuota    string `toml:"cpu_quota"`
	Restart     string `toml:"restart"`
	RestartSafe bool   `toml:"restart_safe"`
	Reason      string `toml:"reason"`
	SourceID    string `toml:"source_id"`
}

// ContainerServiceDefault describes one rootless container service placed in agent-work.slice.
type ContainerServiceDefault struct {
	Unit     string `toml:"unit"`
	Runtime  string `toml:"runtime"`
	Slice    string `toml:"slice"`
	Reason   string `toml:"reason"`
	SourceID string `toml:"source_id"`
}

// MacOSAgentDefault describes one restart-safe macOS user launchd agent.
type MacOSAgentDefault struct {
	Label       string `toml:"label"`
	DisplayName string `toml:"display_name"`
	Reason      string `toml:"reason"`
	SourceID    string `toml:"source_id"`
}

// Defaults holds the TSK-044 defaults loaded from registry/presets.toml and registry/sources.toml.
type Defaults struct {
	DesktopServiceCeilings    bool
	AgentJobsInCeiling        bool
	MacOSAgentQoS             string
	MacOSContainerVMMemoryGiB int
	DesktopServices           []DesktopServiceDefault
	ContainerServices         []ContainerServiceDefault
	MacOSRestartAllowlist     []MacOSAgentDefault
	Sources                   map[string]contract.ExplainSource
}

type presetsEnvelope struct {
	Defaults struct {
		Resources struct {
			DesktopServiceCeilings    bool                      `toml:"desktop_service_ceilings"`
			AgentJobsInCeiling        bool                      `toml:"agent_jobs_in_ceiling"`
			MacOSAgentQoS             string                    `toml:"macos_agent_qos"`
			MacOSContainerVMMemoryGiB int                       `toml:"macos_container_vm_memory_gib"`
			DesktopServices           []DesktopServiceDefault   `toml:"desktop_services"`
			ContainerServices         []ContainerServiceDefault `toml:"container_services"`
			MacOSRestartAllowlist     []MacOSAgentDefault       `toml:"macos_restart_allowlist"`
		} `toml:"resources"`
	} `toml:"defaults"`
}

// LoadDefaults loads and validates TSK-044 defaults from the embedded registries.
func LoadDefaults() (Defaults, error) {
	raw, err := fs.ReadFile(wskit.RegistryFS(), "registry/presets.toml")
	if err != nil {
		return Defaults{}, fmt.Errorf("read embedded registry/presets.toml: %w", err)
	}
	var env presetsEnvelope
	if _, err := toml.Decode(string(raw), &env); err != nil {
		return Defaults{}, fmt.Errorf("decode registry/presets.toml: %w", err)
	}
	srcDoc, err := registry.LoadEmbeddedSources()
	if err != nil {
		return Defaults{}, fmt.Errorf("load embedded registry/sources.toml: %w", err)
	}
	sources := make(map[string]contract.ExplainSource, len(srcDoc.Entries))
	for _, entry := range srcDoc.Entries {
		sources[entry.ID] = contract.ExplainSource{
			URL:          entry.URL,
			Purpose:      entry.Purpose,
			LastVerified: entry.LastVerified,
		}
	}

	res := env.Defaults.Resources
	if len(res.DesktopServices) == 0 {
		return Defaults{}, fmt.Errorf("%w: registry/presets.toml has no desktop_services entries", ErrInvalidConfig)
	}
	if len(res.ContainerServices) == 0 {
		return Defaults{}, fmt.Errorf("%w: registry/presets.toml has no container_services entries", ErrInvalidConfig)
	}
	for _, svc := range res.DesktopServices {
		if strings.TrimSpace(svc.SourceID) == "" {
			return Defaults{}, fmt.Errorf("%w: desktop service %q has empty source_id", ErrInvalidConfig, svc.Unit)
		}
		if _, ok := sources[svc.SourceID]; !ok {
			return Defaults{}, fmt.Errorf("%w: desktop service %q references unknown source %q", ErrInvalidConfig, svc.Unit, svc.SourceID)
		}
	}
	for _, svc := range res.ContainerServices {
		if strings.TrimSpace(svc.SourceID) == "" {
			return Defaults{}, fmt.Errorf("%w: container service %q has empty source_id", ErrInvalidConfig, svc.Unit)
		}
		if _, ok := sources[svc.SourceID]; !ok {
			return Defaults{}, fmt.Errorf("%w: container service %q references unknown source %q", ErrInvalidConfig, svc.Unit, svc.SourceID)
		}
	}
	for _, ag := range res.MacOSRestartAllowlist {
		if strings.TrimSpace(ag.SourceID) == "" {
			return Defaults{}, fmt.Errorf("%w: macOS agent %q has empty source_id", ErrInvalidConfig, ag.Label)
		}
		if _, ok := sources[ag.SourceID]; !ok {
			return Defaults{}, fmt.Errorf("%w: macOS agent %q references unknown source %q", ErrInvalidConfig, ag.Label, ag.SourceID)
		}
	}

	return Defaults{
		DesktopServiceCeilings:    res.DesktopServiceCeilings,
		AgentJobsInCeiling:        res.AgentJobsInCeiling,
		MacOSAgentQoS:             res.MacOSAgentQoS,
		MacOSContainerVMMemoryGiB: res.MacOSContainerVMMemoryGiB,
		DesktopServices:           res.DesktopServices,
		ContainerServices:         res.ContainerServices,
		MacOSRestartAllowlist:     res.MacOSRestartAllowlist,
		Sources:                   sources,
	}, nil
}
