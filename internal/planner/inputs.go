package planner

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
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

// AgentPlacementConfig holds optional agent-placement settings in a planning
// configuration file.
type AgentPlacementConfig struct {
	ShellHook *bool    `toml:"shell_hook"`
	Launchers []string `toml:"launchers"`
}

// PowerConfig holds what a person confirms about power on this workstation.
type PowerConfig struct {
	// ColdStartConfirmed is the date, as YYYY-MM-DD, on which a person saw
	// this Mac come back after its power was cut. Only a person writes it.
	ColdStartConfirmed string `toml:"cold_start_confirmed"`
}

// Validate refuses a value that is not a date. It never fills in a date.
func (c PowerConfig) Validate() error {
	if c.ColdStartConfirmed == "" {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, c.ColdStartConfirmed); err != nil {
		return fmt.Errorf("%w: power.cold_start_confirmed must be a date such as 2026-01-31", ErrInput)
	}
	return nil
}

// GitConfig holds who Git names in the commits of the account.
type GitConfig struct {
	Name  string `toml:"name"`
	Email string `toml:"email"`
}

// WorkspaceConfig names the project folders of the account. Without Subdirs the
// default ones are meant, and an empty list means none.
type WorkspaceConfig struct {
	Root    string   `toml:"root"`
	Subdirs []string `toml:"subdirs"`
}

// AgentPlacementSettings holds the resolved agent-placement settings persisted
// in a workflow plan so exported plans display and apply identically.
type AgentPlacementSettings struct {
	ShellHook         bool     `json:"shell_hook"`
	ShellHookExplicit bool     `json:"shell_hook_explicit,omitempty"`
	Launchers         []string `json:"launchers,omitempty"`
}

// RunawayWatchConfig holds optional runaway-watch limits in a planning
// configuration file, in GiB. The unit checks the values.
type RunawayWatchConfig struct {
	Role               string   `toml:"role"`
	ProgramMemoryGiB   *float64 `toml:"program_memory_gib"`
	FreeMemoryFloorGiB *float64 `toml:"free_memory_floor_gib"`
	FreeDiskFloorGiB   *float64 `toml:"free_disk_floor_gib"`
}

func (c AgentPlacementConfig) resolve(topology contract.Topology) *AgentPlacementSettings {
	s := &AgentPlacementSettings{
		ShellHook: topology == contract.TopologySeparate,
	}
	if c.ShellHook != nil {
		s.ShellHook = *c.ShellHook
		s.ShellHookExplicit = true
	}
	if len(c.Launchers) > 0 {
		s.Launchers = slices.Clone(c.Launchers)
	}
	return s
}

// OrcaConfig holds the settings of the orca unit in a planning configuration
// file. An exported plan does not carry them; `wskit orca` reads the file.
type OrcaConfig struct {
	Version      string `toml:"version"`
	SHA256       string `toml:"sha256"`
	StartAtLogin *bool  `toml:"start_at_login"`
}

// AgentSettingsConfig holds the settings of the agent-settings unit in a
// planning configuration file. An exported plan does not carry them;
// `wskit agent-settings` reads the file and checks the value.
type AgentSettingsConfig struct {
	// LoginUsedBy says who uses the login: "agents-only" or "person".
	LoginUsedBy string `toml:"login_used_by"`
}

// Config contains the planning inputs used before the layered profile loader
// is available. An unset value takes its default from the presets.
type Config struct {
	Purpose           Purpose
	Tier              Tier
	Topology          contract.Topology
	Add               []contract.UnitID
	Remove            []contract.UnitID
	AlwaysOnServices  *bool                `toml:"always_on_services"`
	RoamingFirewall   *bool                `toml:"roaming_firewall"`
	RemoteAccess      *bool                `toml:"remote_access"`
	DiskEncryption    EncryptionPolicy     `toml:"disk_encryption"`
	SleepAwareBackups *bool                `toml:"sleep_aware_backups"`
	AgentPlacement    AgentPlacementConfig `toml:"agent_placement"`
	Power             PowerConfig          `toml:"power"`
	RunawayWatch      RunawayWatchConfig   `toml:"runaway_watch"`
	Orca              OrcaConfig           `toml:"orca"`
	AgentSettings     AgentSettingsConfig  `toml:"agent_settings"`
	Git               GitConfig            `toml:"git"`
	Workspace         WorkspaceConfig      `toml:"workspace"`
	Accounts          AccountNames
	digest            contract.Digest
	// Options are the options of the parts, from ReadConfigWith.
	Options map[contract.ConfigKey]string `toml:"-"`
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
	if err := c.Power.Validate(); err != nil {
		return err
	}
	seenLaunchers := make(map[string]bool, len(c.AgentPlacement.Launchers))
	for _, launcher := range c.AgentPlacement.Launchers {
		if !printableReason(launcher) || seenLaunchers[launcher] {
			return fmt.Errorf("%w: invalid or duplicate agent-placement launcher %q", ErrInput, launcher)
		}
		seenLaunchers[launcher] = true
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

// DefaultSetupAccount is the name of the setup account when the inputs name none.
const DefaultSetupAccount = "setup-user"

func (n AccountNames) resolve(topology contract.Topology, ssh bool) (Accounts, error) {
	if n.Setup == "" {
		n.Setup = DefaultSetupAccount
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
