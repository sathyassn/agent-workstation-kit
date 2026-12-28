package planner

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/gowebpki/jcs"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/catalog"
)

// SchemaVersion identifies the published workflow plan format.
const SchemaVersion = 1

// InputConfig is the key in Plan.InputDigests for the configuration file. It is
// there only when the plan was made with one.
const InputConfig = "config"

// GateID names a workflow gate.
type GateID string

// Gates in workflow order.
const (
	GateRecovery GateID = "recovery"
	GateAccess   GateID = "access"
	GateSession  GateID = "session"
	GateDisarm   GateID = "s5-disarm"
	GateSignIns  GateID = "sign-ins"
)

// Phase is an ordered stage or gate. A nil outcome means it is planned.
type Phase struct {
	Stage   *contract.Stage   `json:"stage"`
	Gate    *GateID           `json:"gate"`
	Units   []contract.UnitID `json:"units"`
	Outcome *contract.Outcome `json:"outcome"`
	Reason  string            `json:"reason,omitempty"`
}

// Unit describes a unit selected or skipped by the workflow.
type Unit struct {
	ID        contract.UnitID     `json:"id"`
	Stage     *contract.Stage     `json:"stage"`
	Privilege *contract.Privilege `json:"privilege"`
	Depends   []contract.UnitID   `json:"depends"`
	Outcome   *contract.Outcome   `json:"outcome"`
	Reason    string              `json:"reason,omitempty"`
}

// Gap describes a platform or topology limitation.
type Gap struct {
	Unit   contract.UnitID `json:"unit"`
	Reason string          `json:"reason"`
}

// Plan is the read-only workflow preview. Unit-level change details and the
// execution journal have their own contracts.
type Plan struct {
	SchemaVersion  int                        `json:"schema_version"`
	Digest         contract.Digest            `json:"digest,omitempty"`
	PreviewOnly    bool                       `json:"preview_only"`
	Target         platform.Target            `json:"platform"`
	Purpose        Purpose                    `json:"purpose"`
	Tier           Tier                       `json:"tier"`
	FormFactor     contract.FormFactor        `json:"form_factor"`
	Topology       contract.Topology          `json:"topology"`
	Settings       Settings                   `json:"settings"`
	AgentPlacement *AgentPlacementSettings    `json:"agent_placement,omitempty"`
	Accounts       Accounts                   `json:"accounts"`
	Units          []Unit                     `json:"units"`
	Phases         []Phase                    `json:"phases"`
	Gaps           []Gap                      `json:"capability_gaps"`
	Warnings       []string                   `json:"warnings"`
	InputDigests   map[string]contract.Digest `json:"input_digests"`
}

// Build resolves a workflow from the embedded registries and planning inputs.
func Build(ctx context.Context, c Config, s Selectors) (Plan, error) {
	reg, err := loadRegistries()
	if err != nil {
		return Plan{}, err
	}
	if c.Purpose == "" {
		c.Purpose = reg.presets.DefaultPurpose
	}
	if c.Tier == "" {
		c.Tier = reg.presets.DefaultTier
	}
	purpose := reg.presets.Purposes[string(c.Purpose)]
	if c.Topology == "" {
		c.Topology = purpose.Topology
	}
	if err := c.validate(s); err != nil {
		return Plan{}, err
	}
	target, err := reg.platforms.Resolve(ctx, s.Platform)
	if err != nil {
		return Plan{}, fmt.Errorf("resolve plan target: %w", err)
	}
	factor := s.FormFactor
	if factor == "" {
		factor = contract.FormFactorFixed
		if s.Platform == "" {
			factor = platform.DetectFormFactor(ctx)
		}
	}
	if err := ctx.Err(); err != nil {
		return Plan{}, fmt.Errorf("detect form factor: %w", err)
	}
	settings, err := c.settings(factor, reg.presets.Defaults.FormFactor[factor.String()], purpose)
	if err != nil {
		return Plan{}, err
	}
	tierUnits, all, err := reg.presets.tierUnits(c.Tier)
	if err != nil {
		return Plan{}, err
	}
	entries := catalog.Entries()
	seeds := append(tierUnits, purpose.Units...)
	seeds = append(seeds, c.Add...)
	if all {
		seeds = contract.AllUnitIDs()
	}
	if len(s.Units) != 0 {
		seeds = s.Units
	}
	g := newGraph(entries, target.OS, settings.RemoteAccess, c.Topology, c.Remove, reg.gaps)
	g.refusePower(settings.AlwaysOnServices, factor)
	p := Plan{
		SchemaVersion: SchemaVersion, Target: target, Purpose: c.Purpose, Tier: c.Tier,
		PreviewOnly: s.Platform != "" || s.FormFactor != "",
		FormFactor:  factor, Topology: c.Topology, Settings: settings,
		Warnings: warnings(c.Purpose, factor), Gaps: g.gaps, InputDigests: reg.hashes,
	}
	if c.digest != "" {
		p.InputDigests[InputConfig] = c.digest
	}
	for _, entry := range entries {
		id := entry.ID
		if !slices.Contains(seeds, id) {
			continue
		}
		if s.Stage != "" && g.meta[id].Stage != s.Stage {
			continue
		}
		if err := g.check(id); err != nil {
			return Plan{}, err
		}
		if g.refused[id] == "" {
			g.selectUnit(id)
		}
	}
	p.Units = g.planUnits(entries)
	if g.selected[contract.UnitAgentPlacement] || c.AgentPlacement.ShellHook != nil || len(c.AgentPlacement.Launchers) > 0 {
		p.AgentPlacement = c.AgentPlacement.resolve(c.Topology)
	}
	p.Accounts, err = c.Accounts.resolve(c.Topology, g.selected[contract.UnitSSH])
	if err != nil {
		return Plan{}, err
	}
	p.Phases = phases(g, p)
	p.Digest, err = p.digest()
	return p, err
}

// AgentPlacementConfig returns the planning overrides persisted in p, or the
// zero value when the plan has no agent-placement settings.
func (p Plan) AgentPlacementConfig() AgentPlacementConfig {
	if p.AgentPlacement == nil {
		return AgentPlacementConfig{}
	}
	var cfg AgentPlacementConfig
	if p.AgentPlacement.ShellHookExplicit {
		v := p.AgentPlacement.ShellHook
		cfg.ShellHook = &v
	}
	if len(p.AgentPlacement.Launchers) > 0 {
		cfg.Launchers = slices.Clone(p.AgentPlacement.Launchers)
	}
	return cfg
}

func (p Plan) digest() (contract.Digest, error) {
	p.Digest = ""
	canonical, err := p.canonicalJSON()
	if err != nil {
		return "", err
	}
	return hashBytes(canonical), nil
}

func (p Plan) canonicalJSON() ([]byte, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("encode plan for digest: %w", err)
	}
	canonical, err := jcs.Transform(raw)
	if err != nil {
		return nil, fmt.Errorf("canonicalise plan JSON: %w", err)
	}
	return canonical, nil
}

func warnings(p Purpose, factor contract.FormFactor) []string {
	if p == AgentHost && factor == contract.FormFactorPortable {
		return []string{"A portable agent host can sleep or change networks while agents are running."}
	}
	return []string{}
}

// Decode verifies the schema version and canonical digest of an exported plan.
func Decode(data []byte) (Plan, error) {
	// The canonicalizer rejects duplicate object keys, including escaped keys
	// that decode to the same name.
	wire, err := jcs.Transform(data)
	if err != nil {
		return Plan{}, fmt.Errorf("%w: invalid exported JSON: %w", ErrInput, err)
	}
	var p Plan
	d := json.NewDecoder(bytes.NewReader(wire))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return Plan{}, fmt.Errorf("%w: decode exported plan: %w", ErrInput, err)
	}
	typed, err := p.canonicalJSON()
	if err != nil {
		return Plan{}, err
	}
	if !bytes.Equal(wire, typed) {
		return Plan{}, fmt.Errorf("%w: exported fields do not match the workflow plan format", ErrInput)
	}
	digest, err := p.digest()
	if err != nil {
		return Plan{}, err
	}
	if p.SchemaVersion != SchemaVersion || p.Digest != digest {
		return Plan{}, fmt.Errorf("%w: exported plan version or digest does not match", ErrInput)
	}
	if err := p.validateExport(); err != nil {
		return Plan{}, err
	}
	return p, nil
}

// CheckHost verifies that an exported plan matches the current platform and
// form factor. The preview-only marker never grants execution authority.
func (p Plan) CheckHost(ctx context.Context) error {
	reg, err := loadRegistries()
	if err != nil {
		return err
	}
	host, err := reg.platforms.Resolve(ctx, "")
	if err != nil {
		return fmt.Errorf("detect plan host: %w", err)
	}
	if host != p.Target || platform.DetectFormFactor(ctx) != p.FormFactor {
		return fmt.Errorf("%w: the exported plan targets a different platform or form factor", platform.ErrUnsupported)
	}
	return nil
}

func (p Plan) validateExport() error {
	reg, err := loadRegistries()
	if err != nil {
		return err
	}
	target, err := reg.platforms.Resolve(context.Background(), p.Target.ID+"/"+p.Target.Arch)
	if err != nil || target != p.Target || !p.Purpose.valid() || !p.Tier.valid() ||
		!p.FormFactor.Valid() || !p.Topology.Valid() {
		return fmt.Errorf("%w: invalid exported target or preset", ErrInput)
	}
	if (p.Settings.DiskEncryption != EncryptionRequired && p.Settings.DiskEncryption != EncryptionWarn) ||
		(p.FormFactor == contract.FormFactorPortable && p.Settings.DiskEncryption != EncryptionRequired) {
		return fmt.Errorf("%w: invalid exported disk encryption policy", ErrInput)
	}
	for path, hash := range reg.hashes {
		if p.InputDigests[path] != hash {
			return fmt.Errorf("%w: %s has changed since export", ErrInput, path)
		}
	}
	if hash, ok := p.InputDigests[InputConfig]; ok {
		raw, err := hex.DecodeString(string(hash))
		if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != string(hash) {
			return fmt.Errorf("%w: invalid exported configuration digest", ErrInput)
		}
	}
	for path := range p.InputDigests {
		if _, ok := reg.hashes[path]; !ok && path != InputConfig {
			return fmt.Errorf("%w: unknown exported input", ErrInput)
		}
	}
	for _, key := range []Setting{SettingPower, SettingRoaming, SettingRemote, SettingEncryption, SettingBackups} {
		if len(p.Settings.Reasons) != 5 || !printableReason(p.Settings.Reasons[key]) {
			return fmt.Errorf("%w: invalid exported setting explanation", ErrInput)
		}
	}
	if p.AgentPlacement != nil {
		if !p.AgentPlacement.ShellHookExplicit && p.AgentPlacement.ShellHook != (p.Topology == contract.TopologySeparate) {
			return fmt.Errorf("%w: exported agent-placement shell_hook does not match topology default", ErrInput)
		}
		seenLaunchers := make(map[string]bool, len(p.AgentPlacement.Launchers))
		for _, l := range p.AgentPlacement.Launchers {
			if !printableReason(l) || seenLaunchers[l] {
				return fmt.Errorf("%w: invalid exported agent-placement launcher", ErrInput)
			}
			seenLaunchers[l] = true
		}
	}
	entries := catalog.Entries()
	g := newGraph(entries, target.OS, p.Settings.RemoteAccess, p.Topology, nil, reg.gaps)
	g.refusePower(p.Settings.AlwaysOnServices, p.FormFactor)
	if !reflect.DeepEqual(p.Gaps, g.gaps) || !reflect.DeepEqual(p.Warnings, warnings(p.Purpose, p.FormFactor)) {
		return fmt.Errorf("%w: exported capability gaps or warnings do not match the plan", ErrInput)
	}
	if len(p.Units) != len(entries) {
		return fmt.Errorf("%w: exported plan is missing catalog units", ErrInput)
	}
	seen := make(map[contract.UnitID]bool, len(entries))
	for _, u := range p.Units {
		m, ok := g.meta[u.ID]
		if !ok || seen[u.ID] || u.Depends == nil || !slices.Equal(u.Depends, g.deps[u.ID]) ||
			(m.Supported && (u.Stage == nil || *u.Stage != m.Stage || u.Privilege == nil || *u.Privilege != m.Privilege)) ||
			(!m.Supported && (u.Stage != nil || u.Privilege != nil)) {
			return fmt.Errorf("%w: unit metadata does not match the catalog", ErrInput)
		}
		seen[u.ID] = true
		if u.Outcome != nil {
			if *u.Outcome != contract.OutcomeSkipped || !printableReason(u.Reason) {
				return fmt.Errorf("%w: invalid skipped unit", ErrInput)
			}
			continue
		}
		if g.refused[u.ID] != "" || u.Reason != selectedUnitReason(u.ID) {
			return fmt.Errorf("%w: unsupported unit selected", ErrInput)
		}
		for _, dep := range u.Depends {
			if !g.selected[dep] {
				return fmt.Errorf("%w: selected unit has a missing or unordered dependency", ErrInput)
			}
		}
		g.selected[u.ID] = true
		g.order = append(g.order, u.ID)
	}
	n := AccountNames{Setup: p.Accounts.ConductorBefore, Admin: p.Accounts.Admin,
		People: p.Accounts.People, Agent: p.Accounts.Agent, PackageOwner: p.Accounts.PackageOwner}
	accounts, err := n.resolve(p.Topology, g.selected[contract.UnitSSH])
	if err != nil || !reflect.DeepEqual(accounts, p.Accounts) {
		return fmt.Errorf("%w: inconsistent exported account roles", ErrInput)
	}
	if !reflect.DeepEqual(phases(g, p), p.Phases) {
		return fmt.Errorf("%w: exported stages or gates do not match the selected units", ErrInput)
	}
	return nil
}

func printableReason(reason string) bool {
	return strings.TrimSpace(reason) != "" && !strings.ContainsFunc(reason, func(r rune) bool {
		return !unicode.IsPrint(r)
	})
}

type graph struct {
	meta     map[contract.UnitID]catalog.PlatformMeta
	deps     map[contract.UnitID][]contract.UnitID
	waits    map[contract.UnitID]bool
	refused  map[contract.UnitID]string
	visiting map[contract.UnitID]bool
	checked  map[contract.UnitID]bool
	selected map[contract.UnitID]bool
	order    []contract.UnitID
	gaps     []Gap
}

func newGraph(entries []catalog.Entry, os string, remote bool, topology contract.Topology, removed []contract.UnitID, rules []gapRule) *graph {
	g := &graph{
		meta: make(map[contract.UnitID]catalog.PlatformMeta), deps: make(map[contract.UnitID][]contract.UnitID),
		waits: make(map[contract.UnitID]bool), refused: make(map[contract.UnitID]string),
		visiting: make(map[contract.UnitID]bool), checked: make(map[contract.UnitID]bool), selected: make(map[contract.UnitID]bool),
		gaps: []Gap{},
	}
	for _, entry := range entries {
		m := entry.Linux
		if os == platform.Darwin {
			m = entry.MacOS
		}
		g.meta[entry.ID] = m
		g.deps[entry.ID] = append([]contract.UnitID{}, m.Depends...)
		for _, d := range m.DependsIf {
			if d.Condition == catalog.ConditionRemoteAccess && remote {
				g.deps[entry.ID] = append(g.deps[entry.ID], d.Units...)
			}
		}
		g.waits[entry.ID] = slices.Contains(entry.WaitsFor, catalog.BarrierS5Disarm)
	}
	for _, r := range rules {
		if (r.OS == "" || r.OS == os) && (r.Topology == "" || r.Topology == topology) {
			g.gaps = append(g.gaps, Gap{Unit: r.Unit, Reason: r.Reason})
			if r.Skip {
				g.refused[r.Unit] = r.Reason
			}
		}
	}
	for _, entry := range entries {
		if !g.meta[entry.ID].Supported && g.refused[entry.ID] == "" {
			const reason = "This unit is unavailable on the target OS."
			g.gaps = append(g.gaps, Gap{Unit: entry.ID, Reason: reason})
			g.refused[entry.ID] = reason
		}
	}
	for _, id := range removed {
		g.refused[id] = ReasonRemoved
	}
	return g
}

// refusePower skips the power unit unless the workstation stands in one place
// and runs services all the time.
func (g *graph) refusePower(alwaysOn bool, factor contract.FormFactor) {
	switch {
	case g.refused[contract.UnitPower] != "":
	case factor != contract.FormFactorFixed:
		g.refused[contract.UnitPower] = "This Mac is portable. The kit changes power settings only on a Mac that stands in one place."
	case !alwaysOn:
		g.refused[contract.UnitPower] = "The setting always_on_services is off, so this Mac may sleep."
	}
}

func (g *graph) check(id contract.UnitID) error {
	if g.checked[id] || g.refused[id] != "" {
		return nil
	}
	if _, ok := g.meta[id]; !ok || g.visiting[id] {
		return fmt.Errorf("invalid catalog dependency at %s", id)
	}
	g.visiting[id] = true
	for _, dep := range g.deps[id] {
		if err := g.check(dep); err != nil {
			return err
		}
		if reason := g.refused[dep]; reason != "" {
			g.refused[id] = fmt.Sprintf("Requires %s, which is skipped. %s", dep, reason)
			break
		}
	}
	delete(g.visiting, id)
	g.checked[id] = true
	return nil
}

func (g *graph) selectUnit(id contract.UnitID) {
	if g.selected[id] {
		return
	}
	for _, dep := range g.deps[id] {
		g.selectUnit(dep)
	}
	g.selected[id] = true
	g.order = append(g.order, id)
}

// ReasonRemoved is why the plan leaves out a part that the file removes. A part that
// needs it is left out with a reason that ends with this one.
const ReasonRemoved = "Removed in the planning configuration."

func selectedUnitReason(id contract.UnitID) string {
	if id != contract.UnitIndexing {
		return ""
	}
	return "Leaves the folders with projects out of the search of macOS. A person adds them in System Settings."
}

func (g *graph) planUnits(entries []catalog.Entry) []Unit {
	units := make([]Unit, 0, len(entries))
	add := func(id contract.UnitID, outcome *contract.Outcome, reason string) {
		u := Unit{ID: id, Depends: g.deps[id], Outcome: outcome, Reason: reason}
		if m := g.meta[id]; m.Supported {
			u.Stage, u.Privilege = &m.Stage, &m.Privilege
		}
		units = append(units, u)
	}
	for _, id := range g.order {
		add(id, nil, selectedUnitReason(id))
	}
	skipped := contract.OutcomeSkipped
	for _, entry := range entries {
		if g.selected[entry.ID] {
			continue
		}
		reason := g.refused[entry.ID]
		if reason == "" {
			reason = "Outside the selected preset or scope."
		}
		add(entry.ID, &skipped, reason)
	}
	return units
}
