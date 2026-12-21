package vpn

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gowebpki/jcs"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// OS names the unit accepts. "darwin" is read as macOS.
const (
	OSLinux  = "linux"
	OSMacOS  = "macos"
	osDarwin = "darwin"
)

// CapabilityRoutes is what the unit needs from the platform: the right to
// change the route table.
const CapabilityRoutes contract.Capability = "route-table"

// DefaultLargeChange is the number of added plus removed routes above which
// an apply needs a confirmation.
const DefaultLargeChange = 16

const (
	resolvedSchema = "wskit.vpn-resolved/1"
	resolvedPerm   = 0o600
	statusPerm     = 0o644
	planIDPrefix   = "vpn-"
	planIDLen      = 16
	// maxResolvedBytes bounds the resolved record, history included.
	maxResolvedBytes = 1 << 20
	// maxHistory is how many earlier records the resolved record keeps, so
	// a revert can return to the record before the apply it undoes.
	maxHistory = 8
	// maxApplied bounds the apply digests one record keeps.
	maxApplied = 32
)

// DefaultResolutionMaxAge is how old the resolved addresses may be before
// Status flags them as stale. An apply that resolves the same addresses
// after half this age rewrites the record to restart the clock.
const DefaultResolutionMaxAge = 24 * time.Hour

// rootOwner owns every file the unit writes.
var rootOwner = contract.Owner{UID: 0, GID: 0}

// Check names reported by Verify.
const (
	CheckNotSelected    contract.CheckName = "vpn-not-selected"
	CheckRoutesPresent  contract.CheckName = "vpn-routes-present"
	CheckNoExtraRoutes  contract.CheckName = "vpn-no-extra-routes"
	CheckStatusSchema   contract.CheckName = "vpn-status-published"
	CheckResolvedRecord contract.CheckName = "vpn-resolved-record"
)

// Paths are the files the unit owns on one OS.
type Paths struct {
	// Resolved is the root-only record of resolved destinations (0600).
	Resolved string
	// Status is the published, sanitised status (0644).
	Status string
}

// PathsFor returns the owned paths for an OS (ADR 0005 section 11).
func PathsFor(osName string) (Paths, error) {
	switch normaliseOS(osName) {
	case OSLinux:
		return Paths{
			Resolved: "/var/lib/agent-workstation-kit/vpn/resolved.json",
			Status:   "/var/lib/agent-workstation-kit/public/vpn-status.json",
		}, nil
	case OSMacOS:
		return Paths{
			Resolved: "/Library/Application Support/agent-workstation-kit/vpn/resolved.json",
			Status:   "/Library/Application Support/agent-workstation-kit/public/vpn-status.json",
		}, nil
	default:
		return Paths{}, fmt.Errorf("%w: %q", ErrUnsupportedPlatform, osName)
	}
}

func normaliseOS(osName string) string {
	if osName == osDarwin {
		return OSMacOS
	}
	return osName
}

// ChangeKind names what a dead-man guard protects.
type ChangeKind string

// ChangeVPNRoutes is the change kind for VPN route changes: verified by the
// route checks, a local confirmation and preserved mesh connectivity, never
// by an incoming-SSH proof.
const ChangeVPNRoutes ChangeKind = "vpn-routes"

// Guard describes the step the dead-man timer protects.
type Guard struct {
	Unit       contract.UnitID
	Change     ChangeKind
	PlanDigest contract.Digest
}

// DeadMan is the dead-man timer of ADR 0005 section 6, as this unit needs
// it. The timer owns whether remote access is selected: with it off, Arm
// and Rearm record the step and schedule nothing.
type DeadMan interface {
	// Arm records the guarded step and starts the full deadline. The unit
	// calls it before any route change.
	Arm(ctx context.Context, g Guard) error
	// Rearm resets the deadline to count from the end of the change.
	Rearm(ctx context.Context, g Guard) error
}

// ChangeSummary is what a confirmation shows: counts only.
type ChangeSummary struct {
	Add    int
	Remove int
	Total  int
}

// Confirmer asks the person on the controlling terminal to confirm a large
// route change.
type Confirmer interface {
	ConfirmLargeChange(ctx context.Context, s ChangeSummary) (bool, error)
}

// ProtectedLister lists the routes a destination must not overlap.
type ProtectedLister interface {
	Protected(ctx context.Context) (Protected, error)
}

// FileReader reads an owned file without following a final symlink. A
// missing file is fs.ErrNotExist.
type FileReader interface {
	ReadFile(ctx context.Context, path string) ([]byte, error)
}

// RootedReader reads files under Root (empty is the real root), the same
// test root the engine resolves declared paths under.
type RootedReader struct{ Root string }

// ReadFile reads path under the root with O_NOFOLLOW.
func (r RootedReader) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	full := path
	if r.Root != "" {
		full = filepath.Join(r.Root, path)
	}
	f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // path is one of the unit's declared owned paths under the engine root
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxResolvedBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return b, nil
}

// Options wire a Unit to its platform. Every field but OS may be nil in a
// preview: Plan only needs the config, and lists what is missing in
// BlockedBy.
type Options struct {
	// OS is "linux" or "macos"; empty is the running OS.
	OS string
	// Routes is the vpn-routes provider (see NewRouteProvider).
	Routes contract.StateProvider
	// Table lists protected routes; the same RouteTable the provider uses.
	Table ProtectedLister
	// Sources resolve destinations by kind; nil is DefaultSources().
	Sources map[Kind]Source
	// DeadMan arms the timer before any route change.
	DeadMan DeadMan
	// Confirm confirms a large change; nil refuses one.
	Confirm Confirmer
	// Files reads owned files; nil is RootedReader{}.
	Files FileReader
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Rand is the salt source; nil is crypto/rand.
	Rand io.Reader
	// LargeChange overrides DefaultLargeChange when positive.
	LargeChange int
}

// Unit is the vpn unit.
type Unit struct {
	opts  Options
	os    string
	paths Paths

	mu      sync.Mutex
	planned map[contract.PlanID]plannedEntry
}

// plannedEntry is a plan this unit produced and the config behind it.
type plannedEntry struct {
	cfg  Config
	plan contract.Plan
}

var _ contract.Unit = (*Unit)(nil)

// New returns a vpn unit for opts.
func New(opts Options) (*Unit, error) {
	osName := opts.OS
	if osName == "" {
		osName = runtime.GOOS
	}
	osName = normaliseOS(osName)
	paths, err := PathsFor(osName)
	if err != nil {
		return nil, err
	}
	if opts.Sources == nil {
		opts.Sources = DefaultSources()
	}
	if opts.Files == nil {
		opts.Files = RootedReader{}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Rand == nil {
		opts.Rand = rand.Reader
	}
	if opts.LargeChange <= 0 {
		opts.LargeChange = DefaultLargeChange
	}
	return &Unit{opts: opts, os: osName, paths: paths, planned: map[contract.PlanID]plannedEntry{}}, nil
}

// NewRouteProvider returns the vpn-routes provider over table. It reads the
// salt from the resolved file through files.
func NewRouteProvider(osName string, table RouteTable, files FileReader) (*RouteProvider, error) {
	paths, err := PathsFor(osName)
	if err != nil {
		return nil, err
	}
	if files == nil {
		files = RootedReader{}
	}
	return &RouteProvider{Table: table, Salt: func(ctx context.Context) (string, error) {
		doc, ok, err := readResolved(ctx, files, paths.Resolved)
		if err != nil || !ok {
			return "", err
		}
		return doc.Salt, nil
	}}, nil
}

// ID returns contract.UnitVPN.
func (u *Unit) ID() contract.UnitID { return contract.UnitVPN }

// Paths returns the files the unit owns on its OS.
func (u *Unit) Paths() Paths { return u.paths }

// Describe declares the two owned files and the one route state key.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe vpn: %w", err)
	}
	return contract.Description{
		Unit:           contract.UnitVPN,
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitPackages},
		Capabilities:   []contract.Capability{CapabilityRoutes},
		OwnedPaths:     []string{u.paths.Resolved, u.paths.Status},
		OwnedStateKeys: []contract.StateKey{StateKeyRoutes},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Plan validates the config and lists the targets. It reads no network and
// changes nothing; destinations are resolved only at Apply.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan vpn: %w", err)
	}
	if in.Platform.OS != "" && normaliseOS(in.Platform.OS) != u.os {
		return contract.Plan{}, fmt.Errorf("%w: unit built for %s, inputs for %s", ErrUnsupportedPlatform, u.os, in.Platform.OS)
	}
	cfg, err := ParseConfig(in.Config)
	if err != nil {
		return contract.Plan{}, err
	}
	p := contract.Plan{
		Unit: contract.UnitVPN, Changes: []contract.Change{}, NonDefaults: cfg.NonDefaults,
		BlockedBy: []string{}, CannotUndo: []string{},
	}
	if !cfg.Enabled {
		skipped := contract.OutcomeSkipped
		p.Outcome = &skipped
	} else {
		for _, d := range cfg.Destinations {
			if u.opts.Sources[d.Kind] == nil {
				return contract.Plan{}, sourceUnavailable(d)
			}
		}
		p.Changes = []contract.Change{
			{Target: string(ProviderRoutes) + ":" + string(StateKeyRoutes), Action: contract.ActionSet, Risk: contract.RiskHigh},
			{Target: u.paths.Resolved, Action: u.fileAction(ctx, u.paths.Resolved), Risk: contract.RiskLow},
			{Target: u.paths.Status, Action: u.fileAction(ctx, u.paths.Status), Risk: contract.RiskLow},
		}
		p.BlockedBy = u.blockers()
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan vpn: %w", err)
	}
	sum := sha256.Sum256(cfgJSON)
	p.ID = contract.PlanID(planIDPrefix + hex.EncodeToString(sum[:])[:planIDLen])
	if p.Digest, err = planDigest(p); err != nil {
		return contract.Plan{}, err
	}
	u.mu.Lock()
	u.planned[p.ID] = plannedEntry{cfg: cfg, plan: p}
	u.mu.Unlock()
	return p, nil
}

func sourceUnavailable(d Destination) error {
	return fmt.Errorf("%w: destination %q kind %s", ErrSourceUnavailable, d.Name, d.Kind)
}

func (u *Unit) blockers() []string {
	out := []string{}
	if u.opts.DeadMan == nil {
		out = append(out, "dead-man timer not available")
	}
	if u.opts.Routes == nil || u.opts.Table == nil {
		out = append(out, "vpn route table not available")
	}
	return out
}

func (u *Unit) fileAction(ctx context.Context, path string) contract.ChangeAction {
	if _, err := u.opts.Files.ReadFile(ctx, path); err == nil {
		return contract.ActionReplace
	}
	return contract.ActionCreate
}

// lookup returns the config behind a plan this unit produced. The engine
// may append notes to CannotUndo about the unit's own paths and recompute
// the digest (Engine.Plan), so the plan is matched by ID and content: every
// field must equal the plan the unit made, extra CannotUndo notes must name
// one of the unit's owned paths, and the digest must be the canonical digest
// of what the plan holds.
func (u *Unit) lookup(p contract.Plan) (Config, error) {
	if p.Unit != contract.UnitVPN {
		return Config{}, fmt.Errorf("%w: plan for unit %q", ErrPlanUnknown, p.Unit)
	}
	u.mu.Lock()
	entry, ok := u.planned[p.ID]
	u.mu.Unlock()
	if !ok {
		return Config{}, fmt.Errorf("%w: plan %s", ErrPlanUnknown, p.ID)
	}
	if !u.samePlan(entry.plan, p) {
		return Config{}, fmt.Errorf("%w: plan %s differs from the plan this unit made", ErrPlanUnknown, p.ID)
	}
	if want, err := planDigest(p); err != nil || want != p.Digest {
		return Config{}, fmt.Errorf("%w: plan %s digest does not match its content", ErrPlanUnknown, p.ID)
	}
	return entry.cfg, nil
}

func (u *Unit) samePlan(made, got contract.Plan) bool {
	if !slices.Equal(made.Changes, got.Changes) || !slices.Equal(made.NonDefaults, got.NonDefaults) ||
		!slices.Equal(made.BlockedBy, got.BlockedBy) {
		return false
	}
	if (made.Outcome == nil) != (got.Outcome == nil) || (made.Outcome != nil && *made.Outcome != *got.Outcome) {
		return false
	}
	if len(got.CannotUndo) < len(made.CannotUndo) || !slices.Equal(made.CannotUndo, got.CannotUndo[:len(made.CannotUndo)]) {
		return false
	}
	for _, note := range got.CannotUndo[len(made.CannotUndo):] {
		if !u.ownedPathNote(note) {
			return false
		}
	}
	return true
}

// The one note the engine appends to a plan (Engine.Plan): replacing a
// declared file drops an OS-protected extended attribute.
const (
	droppedXattrNoteMid    = ": replacing drops OS-protected extended attribute "
	droppedXattrNoteSuffix = " (cannot be re-set)"
)

// ownedPathNote reports whether note is exactly the engine's dropped-xattr
// note for one of the unit's owned paths.
func (u *Unit) ownedPathNote(note string) bool {
	for _, path := range []string{u.paths.Resolved, u.paths.Status} {
		rest, ok := strings.CutPrefix(note, path+droppedXattrNoteMid)
		if !ok {
			continue
		}
		attr, ok := strings.CutSuffix(rest, droppedXattrNoteSuffix)
		if ok && validXattrName(attr) {
			return true
		}
	}
	return false
}

// validXattrName accepts the attribute names the engine reports, such as
// com.apple.macl: letters, digits, dots, dashes and underscores.
func validXattrName(s string) bool {
	if s == "" || len(s) > 255 {
		return false
	}
	for _, r := range s {
		ok := r == '.' || r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// Apply resolves, checks, arms the dead-man timer, then changes routes and
// writes the resolved record and the published status. A second Apply of
// the same plan on an unchanged host changes nothing and does not arm.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply vpn: %w", err)
	}
	cfg, err := u.lookup(p)
	if err != nil {
		return err
	}
	emit(tx, contract.StepApply, contract.EventStepStart, "vpn apply")
	if !cfg.Enabled {
		emit(tx, contract.StepApply, contract.EventStepEnd, "vpn not selected; nothing to change")
		return nil
	}
	if u.opts.Routes == nil || u.opts.Table == nil {
		return ErrRoutesUnavailable
	}
	if u.opts.DeadMan == nil {
		return ErrDeadManUnavailable
	}
	prot, err := u.opts.Table.Protected(ctx)
	if err != nil {
		return fmt.Errorf("apply vpn: %w", err)
	}
	byName, err := resolveAll(ctx, u.opts.Sources, cfg.Destinations, prot)
	if err != nil {
		return err
	}
	var all []netip.Prefix
	for _, d := range cfg.Destinations {
		all = append(all, byName[d.Name]...)
	}
	all = sortPrefixes(all)
	if len(all) > cfg.MaxRoutes {
		return fmt.Errorf("%w: %d routes, cap %d", ErrRouteCap, len(all), cfg.MaxRoutes)
	}

	curVal, err := u.opts.Routes.Read(ctx, StateKeyRoutes)
	if err != nil {
		return fmt.Errorf("apply vpn: %w", err)
	}
	cur, err := DecodeRouteState(curVal.Value)
	if err != nil {
		return err
	}
	doc, docBytes, haveDoc, err := readResolvedFile(ctx, u.opts.Files, u.paths.Resolved)
	if err != nil {
		return err
	}
	if !haveDoc && u.os == OSMacOS && len(cur.Prefixes) > 0 {
		// macOS has no route tag: with no record of its own, the unit cannot
		// tell these routes from someone else's, so it changes nothing.
		return fmt.Errorf("%w: %d routes", ErrForeignRoutes, len(cur.Prefixes))
	}
	salt := doc.Salt
	if salt == "" {
		if salt, err = newSalt(u.opts.Rand); err != nil {
			return err
		}
	}
	want := RouteState{Salt: salt, Prefixes: all}
	add, del := diffPrefixes(cur.Prefixes, all)
	if err := u.confirm(ctx, ChangeSummary{Add: len(add), Remove: len(del), Total: len(all)}); err != nil {
		return err
	}

	if want.Encode() != curVal.Value {
		if err := u.guarded(ctx, tx, p.Digest, want.Encode()); err != nil {
			return err
		}
		emit(tx, contract.StepApply, contract.EventChange,
			fmt.Sprintf("vpn routes: %d added, %d removed, %d total", len(add), len(del), len(all)))
	}

	newDoc := resolvedDoc{
		Schema: resolvedSchema, PlanID: p.ID, Salt: salt, Provider: cfg.Provider, Interface: cfg.Interface,
		ResolvedAt:   u.opts.Now().UTC(),
		Destinations: make([]resolvedDest, 0, len(cfg.Destinations)),
	}
	for _, d := range cfg.Destinations {
		newDoc.Destinations = append(newDoc.Destinations, resolvedDest{Name: d.Name, Kind: d.Kind, Prefixes: byName[d.Name]})
	}
	next, write := nextRecord(doc, docBytes, haveDoc, newDoc)
	if write {
		if err := tx.WriteFile(ctx, u.paths.Resolved, next.encode(), resolvedPerm, rootOwner); err != nil {
			return fmt.Errorf("apply vpn: %w", err)
		}
	}
	status, err := u.writeStatus(ctx, tx, next)
	if err != nil {
		return err
	}
	for _, d := range status.Destinations {
		emit(tx, contract.StepApply, contract.EventProgress,
			fmt.Sprintf("destination %s (%s): %d of %d routes", d.Name, d.Kind, d.Present, d.Routes))
	}
	emit(tx, contract.StepApply, contract.EventStepEnd,
		fmt.Sprintf("vpn %s: %d of %d routes", status.State, status.RoutesPresent, status.RoutesWanted))
	return nil
}

func (u *Unit) confirm(ctx context.Context, s ChangeSummary) error {
	if s.Add+s.Remove <= u.opts.LargeChange {
		return nil
	}
	if u.opts.Confirm == nil {
		return fmt.Errorf("%w: %d added, %d removed", ErrConfirmationRequired, s.Add, s.Remove)
	}
	ok, err := u.opts.Confirm.ConfirmLargeChange(ctx, s)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrConfirmationRequired, err)
	}
	if !ok {
		return fmt.Errorf("%w: declined", ErrConfirmationRequired)
	}
	return nil
}

// guarded arms the dead-man timer, sets the route state, then re-arms. No
// route changes when the arm fails.
func (u *Unit) guarded(ctx context.Context, tx contract.Tx, digest contract.Digest, value string) error {
	if u.opts.DeadMan == nil {
		return ErrDeadManUnavailable
	}
	g := Guard{Unit: contract.UnitVPN, Change: ChangeVPNRoutes, PlanDigest: digest}
	if err := u.opts.DeadMan.Arm(ctx, g); err != nil {
		return fmt.Errorf("%w: %w", ErrDeadManArm, err)
	}
	emit(tx, stepOf(ctx), contract.EventProgress, "dead-man timer armed")
	if err := tx.SetState(ctx, u.opts.Routes, StateKeyRoutes, contract.State{Value: value}); err != nil {
		return fmt.Errorf("vpn routes: %w", err)
	}
	if err := u.opts.DeadMan.Rearm(ctx, g); err != nil {
		return fmt.Errorf("%w: rearm: %w", ErrDeadManArm, err)
	}
	return nil
}

type stepKey struct{}

func stepOf(ctx context.Context) contract.StepID {
	if s, ok := ctx.Value(stepKey{}).(contract.StepID); ok {
		return s
	}
	return contract.StepApply
}

// writeStatus publishes the status for doc. It leaves the file alone when
// only the time would change and the file is younger than half the age at
// which readers call it unknown, so a repeated apply changes nothing yet the
// file never goes stale while applies keep coming.
func (u *Unit) writeStatus(ctx context.Context, tx contract.Tx, doc resolvedDoc) (PublishedStatus, error) {
	status, err := u.publishedStatus(ctx, doc)
	if err != nil {
		return PublishedStatus{}, err
	}
	data, err := EncodeStatus(status)
	if err != nil {
		return PublishedStatus{}, err
	}
	old, err := u.opts.Files.ReadFile(ctx, u.paths.Status)
	switch {
	case err == nil && (bytes.Equal(old, data) || u.sameFreshStatus(old, status)):
		return status, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return PublishedStatus{}, fmt.Errorf("vpn status: %w", err)
	}
	if err := tx.WriteFile(ctx, u.paths.Status, data, statusPerm, rootOwner); err != nil {
		return PublishedStatus{}, fmt.Errorf("vpn status: %w", err)
	}
	return status, nil
}

// sameFreshStatus reports whether old says what want says, apart from the
// time, and is younger than half of DefaultStatusMaxAge.
func (u *Unit) sameFreshStatus(old []byte, want PublishedStatus) bool {
	got, err := DecodeStatus(old)
	if err != nil || u.opts.Now().Sub(got.Updated) >= DefaultStatusMaxAge/2 {
		return false
	}
	got.Updated, want.Updated = time.Time{}, time.Time{}
	ja, errA := json.Marshal(got)
	jb, errB := json.Marshal(want)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// statusFresh reports whether b meets the schema and is no older than
// DefaultStatusMaxAge, the test every unprivileged reader applies.
func (u *Unit) statusFresh(b []byte) (schemaOK, fresh bool) {
	s, err := DecodeStatus(b)
	if err != nil {
		return false, false
	}
	return true, s.State == StateUnknown || u.opts.Now().Sub(s.Updated) <= DefaultStatusMaxAge
}

func (u *Unit) publishedStatus(ctx context.Context, doc resolvedDoc) (PublishedStatus, error) {
	liveVal, err := u.opts.Routes.Read(ctx, StateKeyRoutes)
	if err != nil {
		return PublishedStatus{}, fmt.Errorf("vpn status: %w", err)
	}
	live, err := DecodeRouteState(liveVal.Value)
	if err != nil {
		return PublishedStatus{}, err
	}
	have := make(map[netip.Prefix]bool, len(live.Prefixes))
	for _, p := range live.Prefixes {
		have[p] = true
	}
	st := PublishedStatus{
		Schema: StatusSchema, Updated: u.opts.Now().UTC(), Provider: doc.Provider,
		Destinations: make([]DestinationStatus, 0, len(doc.Destinations)),
	}
	var all []netip.Prefix
	for _, d := range doc.Destinations {
		ds := DestinationStatus{Name: d.Name, Kind: d.Kind, Routes: len(d.Prefixes)}
		for _, p := range d.Prefixes {
			if have[p] {
				ds.Present++
			}
		}
		st.Destinations = append(st.Destinations, ds)
		all = append(all, d.Prefixes...)
	}
	all = sortPrefixes(all)
	st.RoutesWanted = len(all)
	for _, p := range all {
		if have[p] {
			st.RoutesPresent++
		}
	}
	switch {
	case st.RoutesWanted > 0 && st.RoutesPresent == st.RoutesWanted:
		st.State = StateUp
	case st.RoutesPresent > 0:
		st.State = StateDegraded
	default:
		st.State = StateDown
	}
	return st, nil
}

// Verify checks that every resolved route is present, that no extra route
// sits on the tunnel interface, and that the status file meets the schema.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify vpn: %w", err)
	}
	cfg, err := u.lookup(p)
	if err != nil {
		return contract.Result{}, err
	}
	res := contract.Result{Unit: contract.UnitVPN, Outcome: contract.OutcomeVerified}
	if !cfg.Enabled {
		res.Checks = []contract.CheckResult{{Name: CheckNotSelected, OK: true, Detail: "vpn not selected"}}
		return res, nil
	}
	if u.opts.Routes == nil {
		return contract.Result{}, ErrRoutesUnavailable
	}
	missing, extra, doc, ok, err := u.compare(ctx)
	if err != nil {
		return contract.Result{}, err
	}
	current := ok && doc.matches(p.ID, cfg)
	res.Checks = append(res.Checks, contract.CheckResult{Name: CheckResolvedRecord, OK: current, Detail: resolvedDetail(ok, current)})
	res.Checks = append(res.Checks,
		contract.CheckResult{Name: CheckRoutesPresent, OK: current && len(missing) == 0, Detail: missingDetail(missing, doc)},
		contract.CheckResult{Name: CheckNoExtraRoutes, OK: extra == 0, Detail: fmt.Sprintf("%d extra routes", extra)},
	)
	statusOK := false
	if b, err := u.opts.Files.ReadFile(ctx, u.paths.Status); err == nil {
		schemaOK, fresh := u.statusFresh(b)
		statusOK = schemaOK && fresh
	}
	res.Checks = append(res.Checks, contract.CheckResult{Name: CheckStatusSchema, OK: statusOK, Detail: okDetail(statusOK, "status file meets the schema and is current", "status file missing, malformed or stale")})
	for _, c := range res.Checks {
		if !c.OK {
			res.Outcome = contract.OutcomeFailed
		}
	}
	return res, nil
}

func resolvedDetail(present, current bool) string {
	switch {
	case !present:
		return "resolved record missing"
	case !current:
		return "resolved record is from another plan"
	default:
		return "resolved record matches this plan"
	}
}

func okDetail(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

func missingDetail(missing map[string]int, doc resolvedDoc) string {
	if len(missing) == 0 {
		return fmt.Sprintf("%d destinations routed", len(doc.Destinations))
	}
	names := make([]string, 0, len(missing))
	for n := range missing {
		names = append(names, n)
	}
	slices.Sort(names)
	return fmt.Sprintf("routes missing for: %v", names)
}

// compare reads the resolved record and the live table. missing counts the
// absent routes per destination name; extra counts managed routes that no
// destination wants.
func (u *Unit) compare(ctx context.Context) (missing map[string]int, extra int, doc resolvedDoc, ok bool, err error) {
	doc, ok, err = readResolved(ctx, u.opts.Files, u.paths.Resolved)
	if err != nil {
		return nil, 0, doc, false, err
	}
	liveVal, err := u.opts.Routes.Read(ctx, StateKeyRoutes)
	if err != nil {
		return nil, 0, doc, ok, fmt.Errorf("vpn compare: %w", err)
	}
	live, err := DecodeRouteState(liveVal.Value)
	if err != nil {
		return nil, 0, doc, ok, err
	}
	have := make(map[netip.Prefix]bool, len(live.Prefixes))
	for _, p := range live.Prefixes {
		have[p] = true
	}
	wanted := map[netip.Prefix]bool{}
	missing = map[string]int{}
	for _, d := range doc.Destinations {
		for _, p := range d.Prefixes {
			wanted[p] = true
			if !have[p] {
				missing[d.Name]++
			}
		}
	}
	for _, p := range live.Prefixes {
		if !wanted[p] {
			extra++
		}
	}
	return missing, extra, doc, ok, nil
}

// Revert returns the unit to where it was before the apply that wrote r:
// the previous resolved record, its routes and its status, or no routes and
// no files when that apply was the unit's first. The receipt is matched to
// the current record by the digest the apply wrote, so a receipt that did
// not write the current record is refused rather than guessed at. The
// dead-man timer is armed before routes change. Each step checks the live
// state first and the record is written last, so an interrupted revert
// resumes to the same target and a repeated one changes nothing.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert vpn: %w", err)
	}
	if r.Unit != contract.UnitVPN {
		return fmt.Errorf("%w: receipt for %q", ErrReceiptMismatch, r.Unit)
	}
	emit(tx, contract.StepRevert, contract.EventStepStart, "vpn revert")
	cur, curBytes, ok, err := readResolvedFile(ctx, u.opts.Files, u.paths.Resolved)
	if err != nil {
		return err
	}
	target, rewrite, err := revertTarget(cur, curBytes, ok, r, u.paths.Resolved)
	if err != nil {
		return err
	}
	if err := u.revertRoutes(ctx, tx, r, target, rewrite, ok); err != nil {
		return err
	}
	if target == nil {
		// The resolved record goes last: while it exists, the unit still
		// counts as applied, so a revert stopped before this point resumes.
		for _, path := range []string{u.paths.Status, u.paths.Resolved} {
			if err := u.removeIfPresent(ctx, tx, path); err != nil {
				return err
			}
		}
		emit(tx, contract.StepRevert, contract.EventStepEnd, "vpn reverted to no routes")
		return nil
	}
	if u.opts.Routes != nil {
		if _, err := u.writeStatus(ctx, tx, *target); err != nil {
			return err
		}
	}
	if rewrite {
		if err := tx.WriteFile(ctx, u.paths.Resolved, target.encode(), resolvedPerm, rootOwner); err != nil {
			return fmt.Errorf("revert vpn: %w", err)
		}
	}
	emit(tx, contract.StepRevert, contract.EventStepEnd,
		fmt.Sprintf("vpn reverted to %d destinations, %d routes", len(target.Destinations), len(target.prefixes())))
	return nil
}

// revertTarget decides where a revert of r goes from the current record:
// nil is no routes and no files; rewrite says the record must be replaced
// by the returned one.
func revertTarget(cur resolvedDoc, curBytes []byte, ok bool, r contract.Receipt, path string) (*resolvedDoc, bool, error) {
	after := lastWrite(r, path)
	switch {
	case !ok:
		// No record: the unit holds nothing, or a revert to nothing got as
		// far as its last step. Finish it.
		return nil, false, nil
	case after == "", after == cur.RevertedFrom:
		// The receipt wrote no record, so it left the record as it is; or a
		// revert of this receipt already wrote the record it restored.
		return &cur, false, nil
	}
	writes := cur.applyWrites(curBytes)
	switch {
	case after == writes[0]:
		if cur.Previous == nil {
			if cur.HistoryCut {
				return nil, false, fmt.Errorf("%w: keeps %d records", ErrRevertHistory, maxHistory)
			}
			return nil, false, nil
		}
		prev := *cur.Previous
		prev.RevertedFrom = after
		return &prev, true, nil
	case slices.Contains(writes[1:], after):
		// The receipt only refreshed the resolution time of the same
		// addresses; there is nothing else to undo.
		return &cur, false, nil
	default:
		return nil, false, fmt.Errorf("%w: the receipt did not write the current resolved record", ErrReceiptMismatch)
	}
}

// revertRoutes sets the live routes to target's (none for nil), arming the
// dead-man timer first, and only when they differ.
func (u *Unit) revertRoutes(ctx context.Context, tx contract.Tx, r contract.Receipt, target *resolvedDoc, rewrite, haveRecord bool) error {
	if u.opts.Routes == nil {
		if receiptTouchesRoutes(r) || rewrite {
			return ErrRoutesUnavailable
		}
		return nil
	}
	curVal, err := u.opts.Routes.Read(ctx, StateKeyRoutes)
	if err != nil {
		return fmt.Errorf("revert vpn: %w", err)
	}
	want := ""
	if target != nil {
		want = target.routeState().Encode()
	}
	if curVal.Value == want {
		return nil
	}
	if !haveRecord && u.os == OSMacOS {
		// With no record the unit routes nothing; on macOS any host route
		// left on the interface may be someone else's.
		return fmt.Errorf("%w: refusing to remove them", ErrForeignRoutes)
	}
	live, err := DecodeRouteState(curVal.Value)
	if err != nil {
		return err
	}
	wantPrefixes := []netip.Prefix{}
	if target != nil {
		wantPrefixes = target.prefixes()
	}
	add, del := diffPrefixes(live.Prefixes, wantPrefixes)
	rctx := context.WithValue(ctx, stepKey{}, contract.StepRevert)
	if err := u.guarded(rctx, tx, r.PlanDigest, want); err != nil {
		return err
	}
	emit(tx, contract.StepRevert, contract.EventChange,
		fmt.Sprintf("vpn routes: %d added, %d removed, %d total", len(add), len(del), len(wantPrefixes)))
	return nil
}

func (u *Unit) removeIfPresent(ctx context.Context, tx contract.Tx, path string) error {
	if _, err := u.opts.Files.ReadFile(ctx, path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("revert vpn: %w", err)
	}
	if err := tx.Remove(ctx, path); err != nil {
		return fmt.Errorf("revert vpn: %w", err)
	}
	return nil
}

// lastWrite returns the digest r's last write of path left, or "".
func lastWrite(r contract.Receipt, path string) contract.Digest {
	var after contract.Digest
	for _, c := range r.Changes {
		if c.Target == path && (c.Action == contract.ActionCreate || c.Action == contract.ActionReplace) {
			after = c.After
		}
	}
	return after
}

func receiptTouchesRoutes(r contract.Receipt) bool {
	target := string(ProviderRoutes) + ":" + string(StateKeyRoutes)
	for _, c := range r.Changes {
		if c.Target == target {
			return true
		}
	}
	return false
}

// Status reports whether the unit is applied and, by destination name, what
// drifted. It changes nothing.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status vpn: %w", err)
	}
	st := contract.Status{Unit: contract.UnitVPN, Drift: []string{}}
	doc, ok, err := readResolved(ctx, u.opts.Files, u.paths.Resolved)
	if err != nil {
		return contract.Status{}, err
	}
	st.Applied = ok
	if u.opts.Routes == nil {
		return st, nil
	}
	missing, extra, _, _, err := u.compare(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	for _, d := range doc.Destinations {
		if n := missing[d.Name]; n > 0 {
			st.Drift = append(st.Drift, fmt.Sprintf("destination %s: %d of %d routes missing", d.Name, n, len(d.Prefixes)))
		}
	}
	if extra > 0 {
		st.Drift = append(st.Drift, fmt.Sprintf("%d unexpected routes on the tunnel interface", extra))
	}
	if ok {
		b, err := u.opts.Files.ReadFile(ctx, u.paths.Status)
		if err != nil {
			st.Drift = append(st.Drift, "status file missing")
		} else if schemaOK, fresh := u.statusFresh(b); !schemaOK {
			st.Drift = append(st.Drift, "status file breaks the schema")
		} else if !fresh {
			st.Drift = append(st.Drift, fmt.Sprintf("status file older than %s; readers report unknown", DefaultStatusMaxAge))
		}
		if u.opts.Now().Sub(doc.ResolvedAt) > DefaultResolutionMaxAge {
			st.Drift = append(st.Drift, fmt.Sprintf("destinations last resolved more than %s ago", DefaultResolutionMaxAge))
		}
	}
	return st, nil
}

func emit(tx contract.Tx, step contract.StepID, kind contract.EventKind, text string) {
	tx.Emit(contract.Event{Unit: contract.UnitVPN, Step: step, Kind: kind, Text: text})
}

// resolvedDoc is the root-only record of what the destinations resolved to.
// It also keeps the records before it, so a revert can put the previous one
// back, and the digests that tie it to the receipts that wrote it.
type resolvedDoc struct {
	Schema       string          `json:"schema"`
	PlanID       contract.PlanID `json:"plan_id"`
	Salt         string          `json:"salt"`
	Provider     Provider        `json:"provider"`
	Interface    string          `json:"interface"`
	ResolvedAt   time.Time       `json:"resolved_at"`
	Destinations []resolvedDest  `json:"destinations"`
	// Applied holds the digests of earlier files an apply wrote for these
	// same addresses, the first one being the apply that set them. The
	// file an apply has just written is not listed: its digest is its own.
	Applied []contract.Digest `json:"applied,omitempty"`
	// RevertedFrom is set on a record a revert restored: the digest of the
	// record that revert undid.
	RevertedFrom contract.Digest `json:"reverted_from,omitempty"`
	// Previous is the record before the apply that set these addresses;
	// nil when that apply was the first, or when HistoryCut dropped it.
	Previous *resolvedDoc `json:"previous,omitempty"`
	// HistoryCut says Previous was dropped to keep maxHistory records.
	HistoryCut bool `json:"history_cut,omitempty"`
}

type resolvedDest struct {
	Name     string         `json:"name"`
	Kind     Kind           `json:"kind"`
	Prefixes []netip.Prefix `json:"prefixes"`
}

func (d resolvedDoc) encode() []byte {
	b, err := json.Marshal(d)
	if err != nil {
		// Every field is a string, a typed string, a time, a bool, a
		// netip.Prefix or a record of the same, which always marshal.
		panic(fmt.Sprintf("vpn resolved record: %v", err))
	}
	return append(b, '\n')
}

// prefixes returns every destination's prefixes, sorted.
func (d resolvedDoc) prefixes() []netip.Prefix {
	var all []netip.Prefix
	for _, dest := range d.Destinations {
		all = append(all, dest.Prefixes...)
	}
	return sortPrefixes(all)
}

func (d resolvedDoc) routeState() RouteState {
	return RouteState{Salt: d.Salt, Prefixes: d.prefixes()}
}

// sameAddresses reports whether a and b route the same destinations to the
// same addresses under the same plan, whatever their history and time.
func sameAddresses(a, b resolvedDoc) bool {
	if a.PlanID != b.PlanID || a.Salt != b.Salt || a.Provider != b.Provider || a.Interface != b.Interface ||
		len(a.Destinations) != len(b.Destinations) {
		return false
	}
	for i := range a.Destinations {
		x, y := a.Destinations[i], b.Destinations[i]
		if x.Name != y.Name || x.Kind != y.Kind || !slices.Equal(x.Prefixes, y.Prefixes) {
			return false
		}
	}
	return true
}

// applyWrites lists the digests of every file an apply wrote for this
// record's addresses, oldest first. raw is the record's file as read.
func (d resolvedDoc) applyWrites(raw []byte) []contract.Digest {
	out := slices.Clone(d.Applied)
	if d.RevertedFrom == "" {
		out = append(out, fileDigest(raw))
	}
	return out
}

func fileDigest(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// capApplied keeps the first digest and the newest ones, maxApplied in all.
func capApplied(ds []contract.Digest) []contract.Digest {
	if len(ds) <= maxApplied {
		return ds
	}
	return append([]contract.Digest{ds[0]}, ds[len(ds)-maxApplied+1:]...)
}

// nextRecord returns the record an apply leaves and whether it must be
// written. The same addresses with a recent resolution time leave the
// current record as it is; the same addresses resolved long ago get a new
// time and keep their history; new addresses push the current record onto
// the history.
func nextRecord(cur resolvedDoc, curBytes []byte, haveCur bool, want resolvedDoc) (resolvedDoc, bool) {
	if !haveCur {
		return want, true
	}
	if sameAddresses(cur, want) {
		if want.ResolvedAt.Sub(cur.ResolvedAt) < DefaultResolutionMaxAge/2 {
			return cur, false
		}
		want.Applied = capApplied(cur.applyWrites(curBytes))
		want.Previous, want.HistoryCut = cur.Previous, cur.HistoryCut
		return want, true
	}
	prev := cur
	prev.Applied = capApplied(cur.applyWrites(curBytes))
	prev.RevertedFrom = ""
	want.Previous = &prev
	trimHistory(&want)
	return want, true
}

// trimHistory drops records beyond maxHistory and marks the cut.
func trimHistory(d *resolvedDoc) {
	node := d
	for depth := 0; node.Previous != nil; depth++ {
		if depth == maxHistory {
			node.Previous, node.HistoryCut = nil, true
			return
		}
		next := *node.Previous
		node.Previous = &next
		node = node.Previous
	}
}

// matches reports whether the record was written by the plan with this ID
// for this config.
func (d resolvedDoc) matches(id contract.PlanID, cfg Config) bool {
	if d.PlanID != id || d.Provider != cfg.Provider || d.Interface != cfg.Interface || len(d.Destinations) != len(cfg.Destinations) {
		return false
	}
	for i, dest := range cfg.Destinations {
		if d.Destinations[i].Name != dest.Name || d.Destinations[i].Kind != dest.Kind {
			return false
		}
	}
	return true
}

func readResolved(ctx context.Context, files FileReader, path string) (resolvedDoc, bool, error) {
	doc, _, ok, err := readResolvedFile(ctx, files, path)
	return doc, ok, err
}

// readResolvedFile reads and checks the resolved record and returns its raw
// bytes too, which tie it to the receipt that wrote it.
func readResolvedFile(ctx context.Context, files FileReader, path string) (resolvedDoc, []byte, bool, error) {
	b, err := files.ReadFile(ctx, path)
	if errors.Is(err, fs.ErrNotExist) {
		return resolvedDoc{}, nil, false, nil
	}
	if err != nil {
		return resolvedDoc{}, nil, false, fmt.Errorf("%w: %w", ErrResolvedFile, err)
	}
	if len(b) > maxResolvedBytes {
		return resolvedDoc{}, nil, false, fmt.Errorf("%w: too large", ErrResolvedFile)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var doc resolvedDoc
	if err := dec.Decode(&doc); err != nil {
		return resolvedDoc{}, nil, false, fmt.Errorf("%w: malformed", ErrResolvedFile)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return resolvedDoc{}, nil, false, fmt.Errorf("%w: trailing data", ErrResolvedFile)
	}
	if err := doc.check(0); err != nil {
		return resolvedDoc{}, nil, false, err
	}
	return doc, b, true, nil
}

// check validates one record and, recursively, its history. depth is 0 for
// the current record.
func (d resolvedDoc) check(depth int) error {
	if depth > maxHistory {
		return fmt.Errorf("%w: history too long", ErrResolvedFile)
	}
	if d.Schema != resolvedSchema || !validSalt(d.Salt) || !validPlanID(d.PlanID) || !d.Provider.Valid() ||
		d.ResolvedAt.IsZero() {
		return fmt.Errorf("%w: malformed", ErrResolvedFile)
	}
	if len(d.Applied) > maxApplied || (d.RevertedFrom != "" && len(d.Applied) == 0) {
		return fmt.Errorf("%w: bad apply digests", ErrResolvedFile)
	}
	if depth > 0 && (len(d.Applied) == 0 || d.RevertedFrom != "") {
		// A record in the history was written by an apply and carries that
		// apply's digest.
		return fmt.Errorf("%w: bad history entry", ErrResolvedFile)
	}
	for _, dg := range append(slices.Clone(d.Applied), d.RevertedFrom) {
		if dg != "" && !validDigest(dg) {
			return fmt.Errorf("%w: bad digest", ErrResolvedFile)
		}
	}
	if d.HistoryCut && d.Previous != nil {
		return fmt.Errorf("%w: cut history still has a record", ErrResolvedFile)
	}
	for _, dest := range d.Destinations {
		if ValidateName(dest.Name) != nil || !dest.Kind.Valid() {
			return fmt.Errorf("%w: bad destination", ErrResolvedFile)
		}
		for _, p := range dest.Prefixes {
			if !p.IsSingleIP() {
				return fmt.Errorf("%w: bad prefix", ErrResolvedFile)
			}
		}
	}
	if d.Previous != nil {
		return d.Previous.check(depth + 1)
	}
	return nil
}

// validPlanID accepts exactly what Plan makes: the prefix and planIDLen
// lowercase hex digits.
func validPlanID(id contract.PlanID) bool {
	rest, ok := strings.CutPrefix(string(id), planIDPrefix)
	return ok && len(rest) == planIDLen && isLowerHex(rest)
}

func validDigest(d contract.Digest) bool {
	return len(d) == 2*sha256.Size && isLowerHex(string(d))
}

func isLowerHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// planDigest is the SHA-256 of the plan's RFC 8785 canonical JSON without
// the digest field, the same form the engine checks (SPC-001 "Plans and
// approvals").
func planDigest(p contract.Plan) (contract.Digest, error) {
	raw, err := json.Marshal(struct {
		ID          contract.PlanID      `json:"id"`
		Unit        contract.UnitID      `json:"unit"`
		Changes     []contract.Change    `json:"changes"`
		NonDefaults []contract.ConfigKey `json:"non_defaults"`
		BlockedBy   []string             `json:"blocked_by"`
		CannotUndo  []string             `json:"cannot_undo"`
		Outcome     *contract.Outcome    `json:"outcome"`
	}{p.ID, p.Unit, p.Changes, p.NonDefaults, p.BlockedBy, p.CannotUndo, p.Outcome})
	if err != nil {
		return "", fmt.Errorf("plan vpn digest: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("plan vpn digest: %w", err)
	}
	sum := sha256.Sum256(canon)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}
