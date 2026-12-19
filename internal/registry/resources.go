package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	presetsRegistryPath = "registry/presets.toml"
	sourcesRegistryPath = "registry/sources.toml"
	registrySchemaVer   = 1
)

// Sentinel errors for resource registry loading and validation.
var (
	// ErrInvalidRegistry reports malformed or inconsistent registry TOML data.
	ErrInvalidRegistry = errors.New("invalid registry data")
	// ErrSettingNotFound reports an unknown resource default setting name.
	ErrSettingNotFound = errors.New("resource default setting not found")
)

// ResourceDefaults holds the best-practice default values for the
// resource-limits unit from registry/presets.toml.
type ResourceDefaults struct {
	Policy                      string `toml:"policy"`
	ReserveFixedDesktopGiB      int    `toml:"reserve_fixed_desktop_gib"`
	ReserveFixedHeadlessGiB     int    `toml:"reserve_fixed_headless_gib"`
	ReserveRAMPercent           int    `toml:"reserve_ram_percent"`
	MemoryHighHeadroomPercent   int    `toml:"memory_high_headroom_percent"`
	MemoryHighHeadroomCapGiB    int    `toml:"memory_high_headroom_cap_gib"`
	SwapDeviceSharePercent      int    `toml:"swap_device_share_percent"`
	SwapMaxCapGiB               int    `toml:"swap_max_cap_gib"`
	CPUWeight                   int    `toml:"cpu_weight"`
	CPUReservePercent           int    `toml:"cpu_reserve_percent"`
	CPUReserveMinCores          int    `toml:"cpu_reserve_min_cores"`
	CPUReserveMaxCores          int    `toml:"cpu_reserve_max_cores"`
	OOMDPressurePercent         int    `toml:"oomd_pressure_percent"`
	Swappiness                  string `toml:"swappiness"`
	ZramPercent                 int    `toml:"zram_percent"`
	Tmp                         string `toml:"tmp"`
	DiskFreeFloorPercent        int    `toml:"disk_free_floor_percent"`
	MacOSQoS                    string `toml:"macos_qos"`
	MacOSNice                   int    `toml:"macos_nice"`
	MacOSLaunchdProcessType     string `toml:"macos_launchd_process_type"`
	MacOSLaunchdMaxFilesSoft    int    `toml:"macos_launchd_maxfiles_soft"`
	MacOSLaunchdMaxFilesHard    int    `toml:"macos_launchd_maxfiles_hard"`
	MacOSLaunchdMaxProcSoft     int    `toml:"macos_launchd_maxproc_soft"`
	MacOSLaunchdMaxProcHard     int    `toml:"macos_launchd_maxproc_hard"`
	MacOSPressureWarnAction     string `toml:"macos_pressure_warn_action"`
	MacOSPressureCriticalAction string `toml:"macos_pressure_critical_action"`
}

// ResourceDefaultInfo holds the explanation metadata for one resource default
// entry in registry/presets.toml.
type ResourceDefaultInfo struct {
	Key              string   `toml:"key"`
	Setting          string   `toml:"setting"`
	What             string   `toml:"what"`
	Reason           string   `toml:"reason"`
	Options          []string `toml:"options"`
	HowToChange      string   `toml:"how_to_change"`
	Risk             string   `toml:"risk"`
	Undo             string   `toml:"undo"`
	ManualEquivalent string   `toml:"manual_equivalent"`
	VariesBy         []string `toml:"varies_by"`
	Sources          []string `toml:"sources"`
}

// ResourceDefaultEntry joins one resource default value with its metadata and
// resolved primary sources from registry/sources.toml.
type ResourceDefaultEntry struct {
	Info    ResourceDefaultInfo
	Default any
	Sources []SourceEntry
}

// ToExplain converts e into a contract.Explain document matching
// schema/json/explain.schema.json.
func (e ResourceDefaultEntry) ToExplain() (contract.Explain, error) {
	defJSON, err := json.Marshal(e.Default)
	if err != nil {
		return contract.Explain{}, fmt.Errorf("marshal default for %s: %w", e.Info.Setting, err)
	}
	sources := make([]contract.ExplainSource, 0, len(e.Sources))
	for _, s := range e.Sources {
		sources = append(sources, s.toExplainSource())
	}
	opts := slices.Clone(e.Info.Options)
	if opts == nil {
		opts = []string{}
	}
	return contract.Explain{
		SchemaVersion:    registrySchemaVer,
		Subject:          e.Info.Setting,
		What:             e.Info.What,
		Why:              e.Info.Reason,
		Options:          opts,
		Default:          json.RawMessage(defJSON),
		Risk:             e.Info.Risk,
		Undo:             e.Info.Undo,
		ManualEquivalent: e.Info.ManualEquivalent,
		Sources:          sources,
	}, nil
}

// ResourceCatalog is the validated join of registry/presets.toml's resource
// defaults and registry/sources.toml's curated primary references.
type ResourceCatalog struct {
	Defaults ResourceDefaults
	Entries  []ResourceDefaultEntry
	Sources  Sources

	byKey     map[string]ResourceDefaultEntry
	bySetting map[string]ResourceDefaultEntry
	sourceMap map[string]SourceEntry
}

// LookupSetting finds a resource default by full setting name
// (for example "resources.macos_qos") or bare key ("macos_qos").
func (c *ResourceCatalog) LookupSetting(name string) (ResourceDefaultEntry, bool) {
	if c == nil {
		return ResourceDefaultEntry{}, false
	}
	trimmed := strings.TrimSpace(name)
	if e, ok := c.bySetting[trimmed]; ok {
		return e, true
	}
	if e, ok := c.byKey[trimmed]; ok {
		return e, true
	}
	return ResourceDefaultEntry{}, false
}

// SourcesForUnit returns all curated primary SourceEntry records tagged for unit.
func (c *ResourceCatalog) SourcesForUnit(unit contract.UnitID) []SourceEntry {
	if c == nil {
		return nil
	}
	target := unit.String()
	var out []SourceEntry
	for _, s := range c.Sources.Entries {
		if slices.Contains(s.Units, target) {
			out = append(out, s)
		}
	}
	return out
}

// SourceByID looks up a primary source entry by its registry ID.
func (c *ResourceCatalog) SourceByID(id string) (SourceEntry, bool) {
	if c == nil {
		return SourceEntry{}, false
	}
	s, ok := c.sourceMap[id]
	return s, ok
}

type presetsResourceDoc struct {
	SchemaVersion  int                       `toml:"schema_version"`
	DefaultPurpose string                    `toml:"default_purpose"`
	DefaultTier    string                    `toml:"default_tier"`
	Tier           map[string]map[string]any `toml:"tier"`
	Purpose        map[string]map[string]any `toml:"purpose"`
	Defaults       struct {
		Resources    ResourceDefaults          `toml:"resources"`
		ResourceInfo []ResourceDefaultInfo     `toml:"resource_info"`
		FormFactor   map[string]map[string]any `toml:"form_factor"`
		Indexing     map[string]any            `toml:"indexing"`
	} `toml:"defaults"`
}

// LoadEmbeddedResourceCatalog loads and validates the embedded
// registry/presets.toml and registry/sources.toml files.
func LoadEmbeddedResourceCatalog() (*ResourceCatalog, error) {
	presetsData, err := fs.ReadFile(wskit.RegistryFS(), presetsRegistryPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", presetsRegistryPath, err)
	}
	sourcesData, err := fs.ReadFile(wskit.RegistryFS(), sourcesRegistryPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", sourcesRegistryPath, err)
	}
	return ParseResourceCatalog(presetsData, sourcesData)
}

// ParseResourceCatalog decodes and cross-validates presets.toml and sources.toml.
func ParseResourceCatalog(presetsData, sourcesData []byte) (*ResourceCatalog, error) {
	srcDoc, srcErrs := ParseSources(sourcesData)
	if len(srcErrs) > 0 {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRegistry, errors.Join(srcErrs...))
	}

	var pDoc presetsResourceDoc
	md, err := toml.Decode(string(presetsData), &pDoc)
	if err != nil {
		return nil, fmt.Errorf("%w: decode presets: %w", ErrInvalidRegistry, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("%w: presets has unknown keys: %v", ErrInvalidRegistry, undecoded)
	}
	if pDoc.SchemaVersion != registrySchemaVer {
		return nil, fmt.Errorf("%w: presets schema_version = %d, want %d", ErrInvalidRegistry, pDoc.SchemaVersion, registrySchemaVer)
	}

	srcMap := make(map[string]SourceEntry, len(srcDoc.Entries))
	for _, s := range srcDoc.Entries {
		srcMap[s.ID] = s
	}

	valByKey := resourceDefaultValuesMap(pDoc.Defaults.Resources)
	if len(pDoc.Defaults.ResourceInfo) == 0 {
		return nil, fmt.Errorf("%w: presets has no [[defaults.resource_info]] entries", ErrInvalidRegistry)
	}

	cat := &ResourceCatalog{
		Defaults:  pDoc.Defaults.Resources,
		Entries:   make([]ResourceDefaultEntry, 0, len(pDoc.Defaults.ResourceInfo)),
		Sources:   srcDoc,
		byKey:     make(map[string]ResourceDefaultEntry, len(pDoc.Defaults.ResourceInfo)),
		bySetting: make(map[string]ResourceDefaultEntry, len(pDoc.Defaults.ResourceInfo)),
		sourceMap: srcMap,
	}

	seenKeys := make(map[string]bool, len(pDoc.Defaults.ResourceInfo))
	for i, info := range pDoc.Defaults.ResourceInfo {
		if err := validateResourceDefaultInfo(i, info, valByKey, seenKeys); err != nil {
			return nil, err
		}
		seenKeys[info.Key] = true

		resolvedSources := make([]SourceEntry, 0, len(info.Sources))
		for _, sid := range info.Sources {
			se, ok := srcMap[sid]
			if !ok {
				return nil, fmt.Errorf("%w: resource_info %q references unknown source %q", ErrInvalidRegistry, info.Setting, sid)
			}
			resolvedSources = append(resolvedSources, se)
		}

		entry := ResourceDefaultEntry{
			Info:    info,
			Default: valByKey[info.Key],
			Sources: resolvedSources,
		}
		cat.Entries = append(cat.Entries, entry)
		cat.byKey[info.Key] = entry
		cat.bySetting[info.Setting] = entry
	}

	for key := range valByKey {
		if !seenKeys[key] {
			return nil, fmt.Errorf("%w: defaults.resources.%s is missing a [[defaults.resource_info]] entry", ErrInvalidRegistry, key)
		}
	}
	return cat, nil
}

func validateResourceDefaultInfo(idx int, info ResourceDefaultInfo, valByKey map[string]any, seenKeys map[string]bool) error {
	if strings.TrimSpace(info.Key) == "" {
		return fmt.Errorf("%w: resource_info[%d] missing key", ErrInvalidRegistry, idx)
	}
	if _, ok := valByKey[info.Key]; !ok {
		return fmt.Errorf("%w: resource_info key %q has no matching value in [defaults.resources]", ErrInvalidRegistry, info.Key)
	}
	if seenKeys[info.Key] {
		return fmt.Errorf("%w: duplicate resource_info key %q", ErrInvalidRegistry, info.Key)
	}
	wantSetting := "resources." + info.Key
	if info.Setting != wantSetting {
		return fmt.Errorf("%w: resource_info %q setting = %q, want %q", ErrInvalidRegistry, info.Key, info.Setting, wantSetting)
	}
	for _, req := range []struct {
		field string
		val   string
	}{
		{"what", info.What},
		{"reason", info.Reason},
		{"how_to_change", info.HowToChange},
		{"risk", info.Risk},
		{"undo", info.Undo},
		{"manual_equivalent", info.ManualEquivalent},
	} {
		if strings.TrimSpace(req.val) == "" {
			return fmt.Errorf("%w: resource_info %q missing %s", ErrInvalidRegistry, info.Setting, req.field)
		}
	}
	if len(info.Sources) == 0 {
		return fmt.Errorf("%w: resource_info %q must reference at least one source", ErrInvalidRegistry, info.Setting)
	}
	return nil
}

func resourceDefaultValuesMap(d ResourceDefaults) map[string]any {
	return map[string]any{
		"policy":                         d.Policy,
		"reserve_fixed_desktop_gib":      d.ReserveFixedDesktopGiB,
		"reserve_fixed_headless_gib":     d.ReserveFixedHeadlessGiB,
		"reserve_ram_percent":            d.ReserveRAMPercent,
		"memory_high_headroom_percent":   d.MemoryHighHeadroomPercent,
		"memory_high_headroom_cap_gib":   d.MemoryHighHeadroomCapGiB,
		"swap_device_share_percent":      d.SwapDeviceSharePercent,
		"swap_max_cap_gib":               d.SwapMaxCapGiB,
		"cpu_weight":                     d.CPUWeight,
		"cpu_reserve_percent":            d.CPUReservePercent,
		"cpu_reserve_min_cores":          d.CPUReserveMinCores,
		"cpu_reserve_max_cores":          d.CPUReserveMaxCores,
		"oomd_pressure_percent":          d.OOMDPressurePercent,
		"swappiness":                     d.Swappiness,
		"zram_percent":                   d.ZramPercent,
		"tmp":                            d.Tmp,
		"disk_free_floor_percent":        d.DiskFreeFloorPercent,
		"macos_qos":                      d.MacOSQoS,
		"macos_nice":                     d.MacOSNice,
		"macos_launchd_process_type":     d.MacOSLaunchdProcessType,
		"macos_launchd_maxfiles_soft":    d.MacOSLaunchdMaxFilesSoft,
		"macos_launchd_maxfiles_hard":    d.MacOSLaunchdMaxFilesHard,
		"macos_launchd_maxproc_soft":     d.MacOSLaunchdMaxProcSoft,
		"macos_launchd_maxproc_hard":     d.MacOSLaunchdMaxProcHard,
		"macos_pressure_warn_action":     d.MacOSPressureWarnAction,
		"macos_pressure_critical_action": d.MacOSPressureCriticalAction,
	}
}
