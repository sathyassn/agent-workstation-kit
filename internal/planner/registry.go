package planner

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Purpose describes what the workstation is for.
type Purpose string

// Tier sets the extent of the preset.
type Tier string

// Supported purposes and tiers.
const (
	Developer Purpose = "developer"
	AgentHost Purpose = "agent-host"

	Minimal  Tier = "minimal"
	Standard Tier = "standard"
	Full     Tier = "full"
)

func (p Purpose) valid() bool { return p == Developer || p == AgentHost }
func (t Tier) valid() bool    { return t == Minimal || t == Standard || t == Full }

type tierPreset struct {
	Extends     Tier
	AllFeasible bool `toml:"all_feasible"`
	Units       []contract.UnitID
}

type purposePreset struct {
	Topology     contract.Topology
	RemoteAccess bool `toml:"remote_access"`
	Units        []contract.UnitID
}

type factorDefaults struct {
	ZramPercent       *int             `toml:"zram_percent"`
	AlwaysOnServices  *bool            `toml:"always_on_services"`
	RoamingFirewall   *bool            `toml:"roaming_firewall"`
	RemoteAccess      *bool            `toml:"remote_access"`
	DiskEncryption    EncryptionPolicy `toml:"disk_encryption"`
	SleepAwareBackups *bool            `toml:"sleep_aware_backups"`
}

type resourceDefaults struct {
	MemoryHighPercent         int                       `toml:"memory_high_percent"`
	MemoryMaxPercent          int                       `toml:"memory_max_percent"`
	SwapMaxPercent            int                       `toml:"swap_max_percent"`
	MemoryReservePercent      int                       `toml:"memory_reserve_percent"`
	OOMDPressurePercent       int                       `toml:"oomd_pressure_percent"`
	Swappiness                any                       `toml:"swappiness"`
	ZramPercent               int                       `toml:"zram_percent"`
	Tmp                       string                    `toml:"tmp"`
	DiskFreeFloorPercent      int                       `toml:"disk_free_floor_percent"`
	DesktopServiceCeilings    bool                      `toml:"desktop_service_ceilings"`
	AgentJobsInCeiling        bool                      `toml:"agent_jobs_in_ceiling"`
	MacOSAgentQoS             string                    `toml:"macos_agent_qos"`
	MacOSContainerVMMemoryGiB int                       `toml:"macos_container_vm_memory_gib"`
	DesktopServices           []desktopServiceDefault   `toml:"desktop_services"`
	ContainerServices         []containerServiceDefault `toml:"container_services"`
	MacOSRestartAllowlist     []macOSAgentDefault       `toml:"macos_restart_allowlist"`
}

type desktopServiceDefault struct {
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

type containerServiceDefault struct {
	Unit     string `toml:"unit"`
	Runtime  string `toml:"runtime"`
	Slice    string `toml:"slice"`
	Reason   string `toml:"reason"`
	SourceID string `toml:"source_id"`
}

type macOSAgentDefault struct {
	Label       string `toml:"label"`
	DisplayName string `toml:"display_name"`
	Reason      string `toml:"reason"`
	SourceID    string `toml:"source_id"`
}

type presets struct {
	SchemaVersion  int                      `toml:"schema_version"`
	DefaultPurpose Purpose                  `toml:"default_purpose"`
	DefaultTier    Tier                     `toml:"default_tier"`
	Tiers          map[string]tierPreset    `toml:"tier"`
	Purposes       map[string]purposePreset `toml:"purpose"`
	Defaults       struct {
		FormFactor map[string]factorDefaults `toml:"form_factor"`
		Resources  resourceDefaults          `toml:"resources"`
		Indexing   map[string]any
	}
}

type gapRule struct {
	Unit     contract.UnitID
	OS       string
	Topology contract.Topology
	Skip     bool
	Reason   string
}

type capabilityRegistry struct {
	SchemaVersion int       `toml:"schema_version"`
	Gaps          []gapRule `toml:"gap"`
}

type registries struct {
	platforms platform.Registry
	presets   presets
	gaps      []gapRule
	hashes    map[string]contract.Digest
}

func loadRegistries() (registries, error) {
	r := registries{hashes: make(map[string]contract.Digest)}
	read := func(path string) ([]byte, error) {
		data, err := fs.ReadFile(wskit.RegistryFS(), path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		r.hashes[path] = hashBytes(data)
		return data, nil
	}
	data, err := read("registry/platforms.toml")
	if err != nil {
		return registries{}, err
	}
	r.platforms, err = platform.ReadRegistry(data)
	if err != nil {
		return registries{}, fmt.Errorf("read platforms: %w", err)
	}
	if _, err := read("registry/units.toml"); err != nil {
		return registries{}, err
	}
	data, err = read("registry/presets.toml")
	if err != nil {
		return registries{}, err
	}
	if err := decodeTOML(data, &r.presets); err != nil {
		return registries{}, fmt.Errorf("read presets: %w", err)
	}
	if err := r.presets.validate(); err != nil {
		return registries{}, err
	}
	data, err = read("registry/capabilities.toml")
	if err != nil {
		return registries{}, err
	}
	var caps capabilityRegistry
	if err := decodeTOML(data, &caps); err != nil {
		return registries{}, fmt.Errorf("read capabilities: %w", err)
	}
	if caps.SchemaVersion != 1 {
		return registries{}, errors.New("invalid capability registry version")
	}
	for _, gap := range caps.Gaps {
		if !gap.Unit.Valid() || gap.Reason == "" ||
			(gap.OS != "" && gap.OS != platform.Linux && gap.OS != platform.Darwin) {
			return registries{}, errors.New("invalid capability gap")
		}
	}
	r.gaps = caps.Gaps
	return r, nil
}

func (p presets) validate() error {
	if p.SchemaVersion != 1 || !p.DefaultPurpose.valid() || !p.DefaultTier.valid() ||
		len(p.Purposes) != 2 || len(p.Tiers) != 3 ||
		len(p.Defaults.FormFactor) != len(contract.AllFormFactors()) {
		return errors.New("invalid presets registry")
	}
	for _, purpose := range []Purpose{Developer, AgentHost} {
		if !p.Purposes[string(purpose)].Topology.Valid() {
			return fmt.Errorf("preset %s needs an account topology", purpose)
		}
	}
	for _, tier := range []Tier{Minimal, Standard, Full} {
		if _, _, err := p.tierUnits(tier); err != nil {
			return err
		}
	}
	for _, factor := range contract.AllFormFactors() {
		row := p.Defaults.FormFactor[factor.String()]
		if row.AlwaysOnServices == nil || row.RoamingFirewall == nil || row.SleepAwareBackups == nil ||
			(row.DiskEncryption != EncryptionRequired && row.DiskEncryption != EncryptionWarn) {
			return fmt.Errorf("incomplete defaults for %s", factor)
		}
	}
	if p.Defaults.FormFactor[contract.FormFactorPortable.String()].DiskEncryption != EncryptionRequired {
		return errors.New("portable defaults must require disk encryption")
	}
	return nil
}

func (p presets) tierUnits(tier Tier) ([]contract.UnitID, bool, error) {
	var units []contract.UnitID
	all := false
	seen := make(map[Tier]bool)
	for tier != "" {
		row, ok := p.Tiers[string(tier)]
		if !ok || !tier.valid() || seen[tier] {
			return nil, false, fmt.Errorf("invalid tier inheritance at %s", tier)
		}
		seen[tier] = true
		units = append(units, row.Units...)
		all = all || row.AllFeasible
		tier = row.Extends
	}
	return units, all, nil
}

func decodeTOML(data []byte, dst any) error {
	meta, err := toml.Decode(string(data), dst)
	if err != nil {
		return fmt.Errorf("decode TOML: %w", err)
	}
	if len(meta.Undecoded()) != 0 {
		return fmt.Errorf("unknown TOML keys %v", meta.Undecoded())
	}
	return nil
}

func hashBytes(data []byte) contract.Digest {
	return contract.Digest(fmt.Sprintf("%x", sha256.Sum256(data)))
}
