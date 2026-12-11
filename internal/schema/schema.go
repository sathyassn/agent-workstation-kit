package schema

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// SchemaVersion is the Schema 4 configuration version (EPC-025).
const SchemaVersion = 4

// Layer names the source that supplied an effective configuration value (AC-1).
type Layer string

// Ordered precedence layers from lowest to highest.
const (
	LayerDefault Layer = "default"
	LayerDerived Layer = "derived"
	LayerPreset  Layer = "preset"
	LayerFile    Layer = "file"
	LayerCLI     Layer = "cli"
)

// Canonical Schema 4 configuration keys.
const (
	KeyPurpose           = "purpose"
	KeyTier              = "tier"
	KeyTopology          = "topology"
	KeyMachineName       = "machine.name"
	KeyAdminAccount      = "accounts.admin"
	KeyAgentAccount      = "accounts.agent"
	KeyMeshHostname      = "mesh_vpn.hostname"
	KeyMeshTags          = "mesh_vpn.tags"
	KeyMeshAuthMethod    = "mesh_vpn.auth_method"
	KeyMeshAcceptRoutes  = "mesh_vpn.accept_routes"
	KeyMeshUseExitNode   = "mesh_vpn.use_exit_node"
	KeyRemoteDesktopMode = "remote_desktop.mode"
	KeyTimezone          = "system.timezone"
	KeyLocale            = "system.locale"
	KeyGitName           = "git.name"
	KeyGitEmail          = "git.email"
	KeyTools             = "tools.enabled"
	KeyMCP               = "mcp.enabled"
)

const (
	valPurposeDeveloper = "developer"
	valPurposeLab       = "lab"
	valTierStandard     = "standard"
	valTierHardened     = "hardened"
	valTopologySeparate = "separate"
	valTopologySingle   = "single"
	valAuthInteractive  = "interactive"
	valAuthKey          = "authkey"
	valRDNone           = "none"
	valRDNoMachine      = "nomachine"
	valRDScreenSharing  = "screen-sharing"
	valBoolFalse        = "false"
	valBoolTrue         = "true"

	typeString = "string"
	typeBool   = "bool"
	typeList   = "list"

	riskLow    = "low"
	riskMedium = "medium"
	riskHigh   = "high"
)

var (
	machineNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)
	accountNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	secretKeyPattern   = regexp.MustCompile(`(?i)(password|passwd|secret|token|api_key|apikey|private_key)`)
	secretValPattern   = regexp.MustCompile(`(?i)(bearer\s+\S+|github_pat_[A-Za-z0-9_]+|gh[pousr]_[A-Za-z0-9_]+|glpat-[A-Za-z0-9_-]+|tskey-[A-Za-z0-9_-]+|\bsk-[A-Za-z0-9_-]+|AKIA[0-9A-Z]{16}|-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----)`)
)

// FieldSpec defines one Schema 4 configuration field with its default, why,
// and risk metadata (AC-2, AC-6).
type FieldSpec struct {
	Key            string
	Type           string
	Default        string
	Derived        bool
	RequiresPrompt bool
	AllowedValues  []string
	Why            string
	Risk           string
}

// Catalog returns the immutable, ordered Schema 4 field catalog.
func Catalog() []FieldSpec {
	return []FieldSpec{
		{Key: KeyPurpose, Type: typeString, Default: valPurposeDeveloper, AllowedValues: []string{valPurposeDeveloper, valPurposeLab}, Why: "Selects workstation role defaults and preset unit set.", Risk: riskLow},
		{Key: KeyTier, Type: typeString, Default: valTierStandard, AllowedValues: []string{valTierStandard, valTierHardened}, Why: "Selects security hardening tier.", Risk: riskMedium},
		{Key: KeyTopology, Type: typeString, Default: valTopologySeparate, AllowedValues: []string{valTopologySeparate, valTopologySingle}, Why: "Separates human admin and agent accounts by default.", Risk: riskHigh},
		{Key: KeyMachineName, Type: typeString, Derived: true, Why: "Technical hostname derived from purpose and tier.", Risk: riskLow},
		{Key: KeyAdminAccount, Type: typeString, Derived: true, Why: "Human administrator account name.", Risk: riskHigh},
		{Key: KeyAgentAccount, Type: typeString, Derived: true, Why: "Dedicated non-root agent execution account.", Risk: riskHigh},
		{Key: KeyMeshHostname, Type: typeString, Derived: true, Why: "Mesh-VPN node name derived from machine.name.", Risk: riskLow},
		{Key: KeyMeshTags, Type: typeList, Derived: true, Why: "Mesh-VPN ACL tags derived from purpose and tier.", Risk: riskMedium},
		{Key: KeyMeshAuthMethod, Type: typeString, Default: valAuthInteractive, AllowedValues: []string{valAuthInteractive, valAuthKey}, Why: "Interactive sign-in avoids storing reusable auth keys.", Risk: riskMedium},
		{Key: KeyMeshAcceptRoutes, Type: typeBool, Default: valBoolFalse, AllowedValues: []string{valBoolFalse, valBoolTrue}, Why: "Keep subnet route acceptance off unless required.", Risk: riskMedium},
		{Key: KeyMeshUseExitNode, Type: typeBool, Default: valBoolFalse, AllowedValues: []string{valBoolFalse, valBoolTrue}, Why: "Keep exit-node routing off by default.", Risk: riskMedium},
		{Key: KeyRemoteDesktopMode, Type: typeString, Default: valRDNone, AllowedValues: []string{valRDNone, valRDNoMachine, valRDScreenSharing}, Why: "Remote desktop remains off unless explicitly chosen.", Risk: riskMedium},
		{Key: KeyTimezone, Type: typeString, Derived: true, Why: "Host timezone derived from the OS.", Risk: riskLow},
		{Key: KeyLocale, Type: typeString, Derived: true, Why: "Host locale derived from the OS.", Risk: riskLow},
		{Key: KeyGitName, Type: typeString, RequiresPrompt: true, Why: "Commit author name; never guessed by the kit.", Risk: riskLow},
		{Key: KeyGitEmail, Type: typeString, RequiresPrompt: true, Why: "Commit author email; never guessed by the kit.", Risk: riskLow},
		{Key: KeyTools, Type: typeList, Default: "", Why: "Optional agent CLI tools enabled for this machine.", Risk: riskLow},
		{Key: KeyMCP, Type: typeList, Default: "", Why: "Optional MCP servers enabled for this machine.", Risk: riskMedium},
	}
}

func catalogByKey() map[string]FieldSpec {
	cat := Catalog()
	m := make(map[string]FieldSpec, len(cat))
	for _, f := range cat {
		m[f.Key] = f
	}
	return m
}

// OSDefaults supplies host-derived timezone and locale values (AC-6).
type OSDefaults struct {
	Timezone string
	Locale   string
}

// LayerInput holds raw string key/value pairs supplied at one precedence layer.
type LayerInput struct {
	Layer  Layer
	Values map[string]string
}

// ExplainRow describes one effective configuration value and its provenance (AC-1).
type ExplainRow struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	Layer Layer  `json:"layer"`
	Why   string `json:"why"`
	Risk  string `json:"risk"`
}

// EffectiveConfig is a validated, fully resolved Schema 4 configuration.
type EffectiveConfig struct {
	SchemaVersion int                 `json:"schema_version"`
	Values        map[string]string   `json:"values"`
	Lists         map[string][]string `json:"lists"`
	Explain       []ExplainRow        `json:"explain"`
}

// Digest returns a deterministic SHA-256 hex digest of the effective values
// and lists (AC-4 parity between interview and CLI mutations).
func (c EffectiveConfig) Digest() string {
	type canonical struct {
		SchemaVersion int                 `json:"schema_version"`
		Values        map[string]string   `json:"values"`
		Lists         map[string][]string `json:"lists"`
	}
	raw, _ := json.Marshal(canonical{
		SchemaVersion: c.SchemaVersion,
		Values:        c.Values,
		Lists:         c.Lists,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Resolve merges ordered configuration layers (preset -> file -> cli) over
// defaults and derived defaults, failing closed on unknown keys, secret keys
// or secret-like values, or invalid field values.
func Resolve(osDef OSDefaults, layers ...LayerInput) (EffectiveConfig, error) {
	specs := catalogByKey()
	vals := make(map[string]string, len(specs))
	src := make(map[string]Layer, len(specs))

	for _, f := range Catalog() {
		if !f.Derived && !f.RequiresPrompt {
			vals[f.Key] = f.Default
			src[f.Key] = LayerDefault
		} else {
			vals[f.Key] = ""
			src[f.Key] = LayerDefault
		}
	}

	// Apply explicit layers in order.
	explicit := make(map[string]bool)
	for _, li := range layers {
		if err := validateLayer(li.Layer); err != nil {
			return EffectiveConfig{}, err
		}
		for k, v := range li.Values {
			if err := ValidateNoSecrets(k, v); err != nil {
				return EffectiveConfig{}, err
			}
			spec, ok := specs[k]
			if !ok {
				return EffectiveConfig{}, fmt.Errorf("%w: %q", ErrUnknownKey, k)
			}
			norm, err := validateValue(spec, v)
			if err != nil {
				return EffectiveConfig{}, err
			}
			vals[k] = norm
			src[k] = li.Layer
			explicit[k] = true
		}
	}

	// Compute derived defaults for any derived field not explicitly set (AC-6).
	applyDerivedDefaults(vals, src, explicit, osDef)

	// Final validation pass over all effective values.
	lists := make(map[string][]string)
	explain := make([]ExplainRow, 0, len(specs))
	for _, f := range Catalog() {
		v := vals[f.Key]
		if v != "" {
			norm, err := validateValue(f, v)
			if err != nil {
				return EffectiveConfig{}, err
			}
			vals[f.Key] = norm
			v = norm
		}
		if f.Type == typeList {
			lists[f.Key] = parseList(v)
		}
		explain = append(explain, ExplainRow{
			Key:   f.Key,
			Value: v,
			Layer: src[f.Key],
			Why:   f.Why,
			Risk:  f.Risk,
		})
	}

	return EffectiveConfig{
		SchemaVersion: SchemaVersion,
		Values:        vals,
		Lists:         lists,
		Explain:       explain,
	}, nil
}

func applyDerivedDefaults(vals map[string]string, src map[string]Layer, explicit map[string]bool, osDef OSDefaults) {
	purpose := vals[KeyPurpose]
	tier := vals[KeyTier]
	topo := vals[KeyTopology]

	setDerived := func(k, v string) {
		if !explicit[k] {
			vals[k] = v
			src[k] = LayerDerived
		}
	}

	setDerived(KeyMachineName, purpose+"-"+tier+"-01")
	setDerived(KeyAdminAccount, "admin")
	if topo == valTopologySingle {
		setDerived(KeyAgentAccount, vals[KeyAdminAccount])
	} else {
		setDerived(KeyAgentAccount, "agent")
	}
	setDerived(KeyMeshHostname, vals[KeyMachineName])
	setDerived(KeyMeshTags, fmt.Sprintf("tag:%s,tag:%s", purpose, tier))

	tz := strings.TrimSpace(osDef.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	setDerived(KeyTimezone, tz)

	loc := strings.TrimSpace(osDef.Locale)
	if loc == "" {
		loc = "en_US.UTF-8"
	}
	setDerived(KeyLocale, loc)
}

// ValidateNoSecrets rejects any secret key name or token/private-key value (AC-6).
func ValidateNoSecrets(key, value string) error {
	if secretKeyPattern.MatchString(key) {
		return fmt.Errorf("%w: key %q is a secret", ErrSecretForbidden, key)
	}
	if secretValPattern.MatchString(value) {
		return fmt.Errorf("%w: value for %q contains a secret token or private key", ErrSecretForbidden, key)
	}
	return nil
}

func validateLayer(l Layer) error {
	switch l {
	case LayerPreset, LayerFile, LayerCLI:
		return nil
	case LayerDefault, LayerDerived:
		return fmt.Errorf("%w: %q is reserved for internal resolution", ErrUnsupportedLayer, l)
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedLayer, l)
	}
}

func validateValue(spec FieldSpec, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if spec.Type == typeList {
		items := parseList(trimmed)
		return strings.Join(items, ","), nil
	}
	if spec.Type == typeBool {
		b, err := strconv.ParseBool(strings.ToLower(trimmed))
		if err != nil {
			return "", fmt.Errorf("%w: %s=%q must be true or false", ErrInvalidConfig, spec.Key, raw)
		}
		return strconv.FormatBool(b), nil
	}
	if len(spec.AllowedValues) > 0 && !slices.Contains(spec.AllowedValues, trimmed) {
		return "", fmt.Errorf("%w: %s=%q must be one of %v", ErrInvalidConfig, spec.Key, raw, spec.AllowedValues)
	}
	switch spec.Key {
	case KeyMachineName, KeyMeshHostname:
		if trimmed != "" && !machineNamePattern.MatchString(trimmed) {
			return "", fmt.Errorf("%w: %s=%q does not match naming pattern", ErrInvalidConfig, spec.Key, raw)
		}
	case KeyAdminAccount, KeyAgentAccount:
		if trimmed != "" && (strings.EqualFold(trimmed, "root") || !accountNamePattern.MatchString(trimmed)) {
			return "", fmt.Errorf("%w: invalid account name %s=%q", ErrInvalidConfig, spec.Key, raw)
		}
	}
	return trimmed, nil
}

func parseList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}
	}
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(trimmed, ",") {
		item := strings.TrimSpace(part)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	slices.Sort(out)
	return out
}
