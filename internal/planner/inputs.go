package planner

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// ErrInput reports an invalid planning setting or document.
var ErrInput = errors.New("invalid planning input")

// EncryptionPolicy states whether encryption is enforced or recommended.
type EncryptionPolicy string

// Disk encryption policies.
const (
	EncryptionRequired EncryptionPolicy = "required"
	EncryptionWarn     EncryptionPolicy = "warn"
)

// ResourceConfig holds optional resource-limits overrides in a planning file.
type ResourceConfig struct {
	DesktopServiceCeilings    *bool             `toml:"desktop_service_ceilings"`
	AgentJobsInCeiling        *bool             `toml:"agent_jobs_in_ceiling"`
	MacOSAgentQoS             string            `toml:"macos_agent_qos"`
	MacOSContainerVMMemoryGiB *int              `toml:"macos_container_vm_memory_gib"`
	DesktopServiceOverrides   map[string]string `toml:"desktop_service_overrides"`
}

// ResourceSettings holds the resolved and validated resource-limits settings
// bound to a workflow plan so JSON and text inspection stay consistent across
// export and --plan-file round trips.
type ResourceSettings struct {
	DesktopServiceCeilings    bool              `json:"desktop_service_ceilings"`
	AgentJobsInCeiling        bool              `json:"agent_jobs_in_ceiling"`
	MacOSAgentQoS             string            `json:"macos_agent_qos"`
	MacOSContainerVMMemoryGiB int               `json:"macos_container_vm_memory_gib"`
	DesktopServiceOverrides   map[string]string `json:"desktop_service_overrides,omitempty"`
}

func (c Config) resolveResources(defs resourceDefaults) (ResourceSettings, error) {
	r := ResourceSettings{
		DesktopServiceCeilings:    defs.DesktopServiceCeilings,
		AgentJobsInCeiling:        defs.AgentJobsInCeiling,
		MacOSAgentQoS:             defs.MacOSAgentQoS,
		MacOSContainerVMMemoryGiB: defs.MacOSContainerVMMemoryGiB,
	}
	if c.Resources != nil {
		if c.Resources.DesktopServiceCeilings != nil {
			r.DesktopServiceCeilings = *c.Resources.DesktopServiceCeilings
		}
		if c.Resources.AgentJobsInCeiling != nil {
			r.AgentJobsInCeiling = *c.Resources.AgentJobsInCeiling
		}
		if c.Resources.MacOSAgentQoS != "" {
			r.MacOSAgentQoS = c.Resources.MacOSAgentQoS
		}
		if c.Resources.MacOSContainerVMMemoryGiB != nil {
			r.MacOSContainerVMMemoryGiB = *c.Resources.MacOSContainerVMMemoryGiB
		}
		if len(c.Resources.DesktopServiceOverrides) > 0 {
			r.DesktopServiceOverrides = maps.Clone(c.Resources.DesktopServiceOverrides)
		}
	}
	if err := validateResourceSettings(r, defs); err != nil {
		return ResourceSettings{}, err
	}
	return r, nil
}

func validateResourceSettings(r ResourceSettings, defs resourceDefaults) error {
	if !darwin.QoSClass(r.MacOSAgentQoS).Valid() {
		return fmt.Errorf("%w: invalid resources.macos_agent_qos %q", ErrInput, r.MacOSAgentQoS)
	}
	if r.MacOSContainerVMMemoryGiB < 1 || r.MacOSContainerVMMemoryGiB > 256 {
		return fmt.Errorf("%w: resources.macos_container_vm_memory_gib %d must be from 1 through 256", ErrInput, r.MacOSContainerVMMemoryGiB)
	}
	if len(r.DesktopServiceOverrides) == 0 {
		return nil
	}
	byName := make(map[string]desktopServiceDefault, len(defs.DesktopServices)*2)
	effHigh := make(map[string]string, len(defs.DesktopServices))
	effMax := make(map[string]string, len(defs.DesktopServices))
	for _, svc := range defs.DesktopServices {
		byName[svc.Unit] = svc
		byName[strings.TrimSuffix(svc.Unit, ".service")] = svc
		effHigh[svc.Unit] = svc.MemoryHigh
		effMax[svc.Unit] = svc.MemoryMax
	}
	keys := make([]string, 0, len(r.DesktopServiceOverrides))
	for k := range r.DesktopServiceOverrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	seen := make(map[string]string, len(keys))
	for _, ovKey := range keys {
		ovVal := r.DesktopServiceOverrides[ovKey]
		if strings.TrimSpace(ovKey) == "" || strings.TrimSpace(ovVal) == "" {
			return fmt.Errorf("%w: empty resources.desktop_service_overrides entry %q", ErrInput, ovKey)
		}
		dot := strings.LastIndexByte(ovKey, '.')
		if dot <= 0 || dot >= len(ovKey)-1 {
			return fmt.Errorf("%w: invalid resources.desktop_service_overrides key %q", ErrInput, ovKey)
		}
		svcName, field := ovKey[:dot], ovKey[dot+1:]
		svc, ok := byName[svcName]
		if !ok {
			return fmt.Errorf("%w: unknown desktop service %q in resources.desktop_service_overrides", ErrInput, svcName)
		}
		canonKey := svc.Unit + "." + field
		if prevKey, dup := seen[canonKey]; dup {
			return fmt.Errorf("%w: duplicate resources.desktop_service_overrides for %s (%q and %q)", ErrInput, canonKey, prevKey, ovKey)
		}
		seen[canonKey] = ovKey
		switch field {
		case "memory_high":
			if _, err := linux.ParseSystemdSize(ovVal); err != nil {
				return fmt.Errorf("%w: %s: %w", ErrInput, ovKey, err)
			}
			effHigh[svc.Unit] = ovVal
		case "memory_max":
			if _, err := linux.ParseSystemdSize(ovVal); err != nil {
				return fmt.Errorf("%w: %s: %w", ErrInput, ovKey, err)
			}
			effMax[svc.Unit] = ovVal
		case "cpu_quota":
			if _, err := linux.ParseCPUQuotaPercent(ovVal); err != nil {
				return fmt.Errorf("%w: %s: %w", ErrInput, ovKey, err)
			}
		default:
			return fmt.Errorf("%w: unknown override field %q in %q", ErrInput, field, ovKey)
		}
	}
	for _, svc := range defs.DesktopServices {
		highB, herr := linux.ParseSystemdSize(effHigh[svc.Unit])
		maxB, merr := linux.ParseSystemdSize(effMax[svc.Unit])
		if herr == nil && merr == nil && highB > maxB {
			return fmt.Errorf("%w: %s memory_high (%s) exceeds memory_max (%s)", ErrInput, svc.Unit, effHigh[svc.Unit], effMax[svc.Unit])
		}
	}
	return nil
}

// Config contains the planning inputs used before the layered profile loader
// is available. An unset value takes its default from the presets.
type Config struct {
	Purpose           Purpose
	Tier              Tier
	Topology          contract.Topology
	Add               []contract.UnitID
	Remove            []contract.UnitID
	AlwaysOnServices  *bool            `toml:"always_on_services"`
	RoamingFirewall   *bool            `toml:"roaming_firewall"`
	RemoteAccess      *bool            `toml:"remote_access"`
	DiskEncryption    EncryptionPolicy `toml:"disk_encryption"`
	SleepAwareBackups *bool            `toml:"sleep_aware_backups"`
	Accounts          AccountNames
	Resources         *ResourceConfig `toml:"resources"`
	digest            contract.Digest
}

// AccountNames supplies the account names for the selected topology.
type AccountNames struct {
	Setup        string
	Admin        string
	People       []string
	Agent        string
	PackageOwner string `toml:"package_owner"`
}

// Selectors narrow a plan or simulate a target platform.
type Selectors struct {
	Platform   string
	FormFactor contract.FormFactor
	Stage      contract.Stage
	Units      []contract.UnitID
}

// Settings holds the five defaults affected by form factor.
type Settings struct {
	AlwaysOnServices  bool               `json:"always_on_services"`
	RoamingFirewall   bool               `json:"roaming_firewall"`
	RemoteAccess      bool               `json:"remote_access"`
	DiskEncryption    EncryptionPolicy   `json:"disk_encryption"`
	SleepAwareBackups bool               `json:"sleep_aware_backups"`
	Reasons           map[Setting]string `json:"reasons"`
}

// Setting identifies a form-factor default and its explanation.
type Setting string

// Settings affected by form factor.
const (
	SettingPower      Setting = "always_on_services"
	SettingRoaming    Setting = "roaming_firewall"
	SettingRemote     Setting = "remote_access"
	SettingEncryption Setting = "disk_encryption"
	SettingBackups    Setting = "sleep_aware_backups"
)

// ReadConfig decodes the TOML settings and records the source hash.
func ReadConfig(data []byte) (Config, error) {
	var c Config
	if err := decodeTOML(data, &c); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInput, err)
	}
	c.digest = hashBytes(data)
	return c, nil
}

func (c Config) validate(s Selectors) error {
	switch {
	case !c.Purpose.valid():
		return fmt.Errorf("%w: unknown purpose %q", ErrInput, c.Purpose)
	case !c.Tier.valid():
		return fmt.Errorf("%w: unknown tier %q", ErrInput, c.Tier)
	case !c.Topology.Valid():
		return fmt.Errorf("%w: unknown account topology %q", ErrInput, c.Topology)
	case s.FormFactor != "" && !s.FormFactor.Valid():
		return fmt.Errorf("%w: unknown form factor %q", ErrInput, s.FormFactor)
	case s.Stage != "" && !s.Stage.Valid():
		return fmt.Errorf("%w: unknown stage %q", ErrInput, s.Stage)
	case s.Stage != "" && len(s.Units) > 0:
		return fmt.Errorf("%w: select a stage or individual units", ErrInput)
	case c.DiskEncryption != "" && c.DiskEncryption != EncryptionRequired && c.DiskEncryption != EncryptionWarn:
		return fmt.Errorf("%w: unknown disk encryption policy", ErrInput)
	}
	for _, list := range [][]contract.UnitID{c.Add, c.Remove, s.Units} {
		for _, id := range list {
			if !id.Valid() {
				return fmt.Errorf("%w: unknown unit %q", ErrInput, id)
			}
		}
	}
	return nil
}

const explicitSettingReason = "Explicit planning configuration."

func (c Config) settings(factor contract.FormFactor, f factorDefaults, purpose purposePreset) (Settings, error) {
	s := Settings{
		AlwaysOnServices:  *f.AlwaysOnServices,
		RoamingFirewall:   *f.RoamingFirewall,
		RemoteAccess:      purpose.RemoteAccess,
		DiskEncryption:    f.DiskEncryption,
		SleepAwareBackups: *f.SleepAwareBackups,
		Reasons: map[Setting]string{
			SettingPower:      "Fixed workstations can run services while unattended.",
			SettingRoaming:    "Fixed workstations use the standard network defaults.",
			SettingRemote:     "The purpose determines the default for incoming access.",
			SettingEncryption: "Disk encryption is recommended on fixed workstations.",
			SettingBackups:    "Fixed workstations use the standard backup timing.",
		},
	}
	// The form factor may lower incoming access only for a purpose that does
	// not require it; an agent-host keeps it on a portable workstation.
	switch {
	case f.RemoteAccess == nil:
	case purpose.RemoteAccess && !*f.RemoteAccess:
		s.Reasons[SettingRemote] = fmt.Sprintf("The %s purpose keeps incoming access on %s workstations.", c.Purpose, factor)
	default:
		s.RemoteAccess = *f.RemoteAccess
		s.Reasons[SettingRemote] = "Incoming access defaults to off on portable workstations."
	}
	if factor == contract.FormFactorPortable {
		s.Reasons[SettingPower] = "Portable workstations use battery-aware budgets and can sleep."
		s.Reasons[SettingRoaming] = "Portable workstations may roam onto untrusted networks."
		s.Reasons[SettingEncryption] = "Portable workstations require disk encryption."
		s.Reasons[SettingBackups] = "Portable workstations use backup timing that accounts for sleep."
		if c.DiskEncryption == EncryptionWarn {
			return Settings{}, fmt.Errorf("%w: portable workstations require disk encryption", ErrInput)
		}
	}
	for _, value := range []struct {
		key      Setting
		target   *bool
		override *bool
	}{
		{SettingPower, &s.AlwaysOnServices, c.AlwaysOnServices},
		{SettingRoaming, &s.RoamingFirewall, c.RoamingFirewall},
		{SettingRemote, &s.RemoteAccess, c.RemoteAccess},
		{SettingBackups, &s.SleepAwareBackups, c.SleepAwareBackups},
	} {
		if value.override != nil {
			*value.target = *value.override
			s.Reasons[value.key] = explicitSettingReason
		}
	}
	if c.DiskEncryption != "" {
		s.DiskEncryption = c.DiskEncryption
		s.Reasons[SettingEncryption] = explicitSettingReason
	}
	return s, nil
}

// ResourceBoundary identifies how agent workload limits are scoped.
type ResourceBoundary string

// AccountRemoval states which accounts may be removed during revert.
type AccountRemoval string

// Resource boundaries and account removal policies.
const (
	AgentAccountSlice ResourceBoundary = "agent-account-slice"
	AgentWorkSlice    ResourceBoundary = "agent-work-slice"

	RemoveNone       AccountRemoval = "none"
	RemoveKitCreated AccountRemoval = "kit-created-only"
)

// Accounts declares roles and the removal policy. An execution receipt must
// prove that the kit created an account before any separate account is removed.
type Accounts struct {
	Admin            string           `json:"admin"`
	People           []string         `json:"people"`
	Agent            string           `json:"agent"`
	PackageOwner     string           `json:"package_owner"`
	SSH              []string         `json:"ssh"`
	ConductorBefore  string           `json:"conductor_before"`
	ConductorAfter   string           `json:"conductor_after"`
	ResourceBoundary ResourceBoundary `json:"resource_boundary"`
	Removal          AccountRemoval   `json:"removal"`
	Protected        []string         `json:"protected"`
}

func (n AccountNames) resolve(topology contract.Topology, ssh bool) (Accounts, error) {
	if n.Setup == "" {
		n.Setup = "setup-user"
	}
	a := Accounts{
		Admin: n.Setup, People: []string{n.Setup}, Agent: n.Setup, PackageOwner: n.Setup,
		SSH: []string{}, ConductorBefore: n.Setup, ConductorAfter: n.Setup,
		ResourceBoundary: AgentWorkSlice, Removal: RemoveNone, Protected: []string{n.Setup},
	}
	if topology == contract.TopologySingle {
		if (n.Admin != "" && n.Admin != n.Setup) || (n.Agent != "" && n.Agent != n.Setup) ||
			(n.PackageOwner != "" && n.PackageOwner != n.Setup) ||
			(len(n.People) != 0 && !slices.Equal(n.People, a.People)) {
			return Accounts{}, fmt.Errorf("%w: single topology requires one account for all roles", ErrInput)
		}
	} else {
		if n.Admin != "" {
			a.Admin = n.Admin
		}
		if n.Agent == "" {
			n.Agent = "agent"
		}
		if len(n.People) != 0 {
			a.People = slices.Clone(n.People)
		}
		if n.PackageOwner != "" {
			a.PackageOwner = n.PackageOwner
		}
		if n.Agent == n.Setup || n.Agent == a.Admin || n.Agent == a.PackageOwner || slices.Contains(a.People, n.Agent) {
			return Accounts{}, fmt.Errorf("%w: the agent account must be separate from the human accounts", ErrInput)
		}
		a.Agent, a.ConductorAfter = n.Agent, n.Agent
		a.ResourceBoundary, a.Removal = AgentAccountSlice, RemoveKitCreated
		for _, person := range a.People {
			if !slices.Contains(a.Protected, person) {
				a.Protected = append(a.Protected, person)
			}
		}
	}
	for _, account := range append([]string{a.Admin, a.Agent, a.PackageOwner}, a.People...) {
		if !validAccount(account) {
			return Accounts{}, fmt.Errorf("%w: invalid account name in planning configuration", ErrInput)
		}
	}
	if ssh {
		a.SSH = slices.Clone(a.People)
	}
	return a, nil
}

func validAccount(name string) bool {
	if len(name) == 0 || len(name) > 64 || name[0] == '-' || name == "root" || name == "." || name == ".." {
		return false
	}
	for _, c := range name {
		allowed := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
		if !allowed {
			return false
		}
	}
	return true
}

// Owner resolves the account that runs units at the privilege.
func (a Accounts) Owner(p contract.Privilege) string {
	switch p {
	case contract.PrivilegeRoot:
		return p.String()
	case contract.PrivilegePackageOwner:
		return a.PackageOwner
	case contract.PrivilegeAgent:
		return a.Agent
	default:
		return a.ConductorAfter
	}
}
