package engine

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	unitIndexFile   = "unit-index.json"
	unitIndexSchema = "wskit.unit-index/1"
	unitsTOMLPath   = "registry/units.toml"
	osLinux         = "linux"
	osMacOS         = "macos"
	osDarwin        = "darwin"
	dashPlaceholder = "-"
)

// StaleMark records why an applied unit is marked stale and must be
// re-verified before apply or resume continues (ADR 0005 section 5).
type StaleMark struct {
	Cause      contract.UnitID `json:"cause"`
	CauseRunID contract.RunID  `json:"cause_run_id,omitempty"`
	MarkedAt   time.Time       `json:"marked_at"`
	Reason     string          `json:"reason"`
}

// StaleUnit is a persisted stale-dependant record returned by StaleUnits.
type StaleUnit struct {
	Unit       contract.UnitID `json:"unit"`
	Cause      contract.UnitID `json:"cause"`
	CauseRunID contract.RunID  `json:"cause_run_id,omitempty"`
	MarkedAt   time.Time       `json:"marked_at"`
	Reason     string          `json:"reason"`
}

// AppliedUnitState is one applied unit's persisted state in the journal.
type AppliedUnitState struct {
	Unit      contract.UnitID   `json:"unit"`
	Stage     contract.Stage    `json:"stage,omitempty"`
	DependsOn []contract.UnitID `json:"depends_on,omitempty"`
	Receipts  []contract.RunID  `json:"receipts"`
	Stale     *StaleMark        `json:"stale,omitempty"`
}

// ReverifyResult reports the outcome of re-verifying one stale unit. Verified says that
// its mark is gone. The mark stays without a whole and good look, and while a unit that it
// depends on still has one.
type ReverifyResult struct {
	Unit      contract.UnitID `json:"unit"`
	Verified  bool            `json:"verified"`
	Reapplied bool            `json:"reapplied"`
}

type unitIndexEntry struct {
	Unit      contract.UnitID   `json:"unit"`
	Stage     contract.Stage    `json:"stage,omitempty"`
	DependsOn []contract.UnitID `json:"depends_on,omitempty"`
	Receipts  []contract.RunID  `json:"receipts,omitempty"`
	Stale     *StaleMark        `json:"stale,omitempty"`
	Unmanaged bool              `json:"unmanaged,omitempty"`
}

func (u *unitIndexEntry) applied() bool {
	return u != nil && !u.Unmanaged && len(u.Receipts) > 0
}

type unitIndex struct {
	Schema string           `json:"schema"`
	Units  []unitIndexEntry `json:"units"`
}

type catalogUnitMeta struct {
	stage   contract.Stage
	scope   contract.Scope
	depends []contract.UnitID
}

type rawUnitsRegistry struct {
	Units []struct {
		ID        string              `toml:"id"`
		Stage     map[string]string   `toml:"stage"`
		Privilege map[string]string   `toml:"privilege"`
		Depends   map[string][]string `toml:"depends"`
	} `toml:"unit"`
}

func normaliseOSName(osName string) string {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case osDarwin, osMacOS:
		return osMacOS
	case osLinux:
		return osLinux
	default:
		if runtime.GOOS == osDarwin {
			return osMacOS
		}
		return osLinux
	}
}

// loadCatalogGraph reads immutable unit stage and dependency metadata from
// the embedded registry/units.toml for osName ("linux" or "macos"/"darwin").
func loadCatalogGraph(osName string) map[contract.UnitID]catalogUnitMeta {
	key := normaliseOSName(osName)
	data, err := fs.ReadFile(wskit.RegistryFS(), unitsTOMLPath)
	if err != nil {
		return nil
	}
	var reg rawUnitsRegistry
	if err := toml.Unmarshal(data, &reg); err != nil {
		return nil
	}
	out := make(map[contract.UnitID]catalogUnitMeta, len(reg.Units))
	for _, u := range reg.Units {
		id := contract.UnitID(u.ID)
		st := strings.TrimSpace(u.Stage[key])
		if st == "" || st == dashPlaceholder {
			// Fall back to the other OS only to know a unit's canonical stage
			// when a fixture tests Linux units on macOS or vice versa.
			other := osLinux
			if key == osLinux {
				other = osMacOS
			}
			st = strings.TrimSpace(u.Stage[other])
		}
		var stage contract.Stage
		if st != "" && st != dashPlaceholder {
			stage = contract.Stage(st)
		}
		priv := strings.TrimSpace(u.Privilege[key])
		if priv == "" || priv == dashPlaceholder {
			other := osLinux
			if key == osLinux {
				other = osMacOS
			}
			priv = strings.TrimSpace(u.Privilege[other])
		}
		var scope contract.Scope
		if priv != "" && priv != dashPlaceholder {
			scope = contract.Privilege(priv).Scope()
		}
		rawDeps := u.Depends[key]
		if len(rawDeps) == 0 {
			other := osLinux
			if key == osLinux {
				other = osMacOS
			}
			rawDeps = u.Depends[other]
		}
		deps := make([]contract.UnitID, 0, len(rawDeps))
		for _, d := range rawDeps {
			if d != "" {
				deps = append(deps, contract.UnitID(d))
			}
		}
		out[id] = catalogUnitMeta{stage: stage, scope: scope, depends: deps}
	}
	return out
}

// stageOrder returns the forward setup rank of stage (ADR 0005 section 2).
// Higher rank stages are reverted first in reverse stage order.
func stageOrder(stage contract.Stage) int {
	switch stage {
	case contract.StageBaseline:
		return 1
	case contract.StagePackagesUser:
		return 2
	case contract.StagePackages:
		return 3
	case contract.StageIdentity:
		return 4
	case contract.StageServices:
		return 5
	case contract.StageRemote:
		return 6
	case contract.StageAgent:
		return 7
	case contract.StageResources:
		return 8
	case contract.StageAudit:
		return 9
	case contract.StageAuditAgent:
		return 10
	default:
		return 0
	}
}

func (e *Engine) unitIndexPath() string {
	return filepath.Join(e.opts.JournalDir, unitIndexFile)
}

func (e *Engine) readUnitIndex() (*unitIndex, error) {
	return readUnitIndexAt(e.unitIndexPath())
}

func readUnitIndexAt(path string) (*unitIndex, error) {
	var idx unitIndex
	found, err := readJSON(path, &idx)
	if err != nil {
		return nil, err
	}
	if !found {
		return &unitIndex{Schema: unitIndexSchema, Units: []unitIndexEntry{}}, nil
	}
	if idx.Schema != unitIndexSchema {
		return nil, fmt.Errorf("%w: unsupported unit index schema %q", ErrCorruptRecord, idx.Schema)
	}
	seen := make(map[contract.UnitID]bool, len(idx.Units))
	for _, u := range idx.Units {
		if u.Unit == "" || seen[u.Unit] {
			return nil, fmt.Errorf("%w: invalid or duplicate unit index entry %q", ErrCorruptRecord, u.Unit)
		}
		seen[u.Unit] = true
		for _, r := range u.Receipts {
			if err := platform.ValidateRunID(r); err != nil {
				return nil, fmt.Errorf("%w: unit %q receipt: %w", ErrCorruptRecord, u.Unit, err)
			}
		}
	}
	return &idx, nil
}

func (e *Engine) writeUnitIndex(idx *unitIndex) error {
	idx.Schema = unitIndexSchema
	if idx.Units == nil {
		idx.Units = []unitIndexEntry{}
	}
	slices.SortFunc(idx.Units, func(a, b unitIndexEntry) int {
		return cmp.Compare(a.Unit, b.Unit)
	})
	return e.writeJSON(e.unitIndexPath(), idx)
}

func (idx *unitIndex) find(id contract.UnitID) *unitIndexEntry {
	for i := range idx.Units {
		if idx.Units[i].Unit == id {
			return &idx.Units[i]
		}
	}
	return nil
}

func (idx *unitIndex) ensure(id contract.UnitID) *unitIndexEntry {
	if en := idx.find(id); en != nil {
		return en
	}
	idx.Units = append(idx.Units, unitIndexEntry{Unit: id})
	return &idx.Units[len(idx.Units)-1]
}

func (idx *unitIndex) addReceipt(id contract.UnitID, stage contract.Stage, deps []contract.UnitID, run contract.RunID) {
	en := idx.ensure(id)
	if stage != "" {
		en.Stage = stage
	}
	en.DependsOn = uniqueUnitIDs(deps)
	if !slices.Contains(en.Receipts, run) {
		en.Receipts = append(en.Receipts, run)
	}
	// A stale mark stays: only a check that saw everything takes it away.
	// Active membership for an unmanaged unit is restored only via Adopt.
}

func (idx *unitIndex) addAdoptedReceipt(id contract.UnitID, stage contract.Stage, deps []contract.UnitID, run contract.RunID) {
	idx.addReceipt(id, stage, deps, run)
	if en := idx.find(id); en != nil {
		en.Unmanaged = false
	}
}

func (idx *unitIndex) markUnmanaged(id contract.UnitID) {
	en := idx.find(id)
	if en == nil {
		return
	}
	en.Unmanaged = true
	en.Stale = nil
}

func (idx *unitIndex) dropReceipt(id contract.UnitID, run contract.RunID) {
	en := idx.find(id)
	if en == nil {
		return
	}
	filtered := make([]contract.RunID, 0, len(en.Receipts))
	for _, r := range en.Receipts {
		if r != run {
			filtered = append(filtered, r)
		}
	}
	en.Receipts = filtered
	if len(en.Receipts) == 0 {
		en.Stale = nil
	}
}

func (idx *unitIndex) effectiveDeps(id contract.UnitID, catalog map[contract.UnitID]catalogUnitMeta) []contract.UnitID {
	var deps []contract.UnitID
	if en := idx.find(id); en != nil && len(en.DependsOn) > 0 {
		deps = append(deps, en.DependsOn...)
	}
	if meta, ok := catalog[id]; ok {
		deps = append(deps, meta.depends...)
	}
	return uniqueUnitIDs(deps)
}

func (idx *unitIndex) effectiveStage(id contract.UnitID, catalog map[contract.UnitID]catalogUnitMeta) contract.Stage {
	if en := idx.find(id); en != nil && en.Stage != "" {
		return en.Stage
	}
	if meta, ok := catalog[id]; ok {
		return meta.stage
	}
	return ""
}

func effectiveCatalogScope(id contract.UnitID, catalog map[contract.UnitID]catalogUnitMeta, fallback contract.Scope) contract.Scope {
	if meta, ok := catalog[id]; ok && meta.scope.Valid() {
		return meta.scope
	}
	if fallback.Valid() {
		return fallback
	}
	return contract.ScopeUser
}

// dependants returns the sorted transitive closure of currently applied units
// that depend on cause (directly or transitively), using both the persisted
// unit index and the catalog dependency graph.
func (idx *unitIndex) dependants(cause contract.UnitID, catalog map[contract.UnitID]catalogUnitMeta) []contract.UnitID {
	rev := make(map[contract.UnitID][]contract.UnitID)
	applied := make(map[contract.UnitID]bool)
	for i := range idx.Units {
		en := &idx.Units[i]
		if !en.applied() {
			continue
		}
		applied[en.Unit] = true
		for _, dep := range idx.effectiveDeps(en.Unit, catalog) {
			rev[dep] = append(rev[dep], en.Unit)
		}
	}
	visited := make(map[contract.UnitID]bool)
	queue := []contract.UnitID{cause}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range rev[cur] {
			if next == cause || visited[next] || !applied[next] {
				continue
			}
			visited[next] = true
			queue = append(queue, next)
		}
	}
	out := make([]contract.UnitID, 0, len(visited))
	for id := range visited {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// markStale marks every currently applied transitive dependant of cause as
// stale and returns the sorted list of marked units.
func (idx *unitIndex) markStale(cause contract.UnitID, causeRun contract.RunID, reason string, now time.Time, catalog map[contract.UnitID]catalogUnitMeta) []contract.UnitID {
	deps := idx.dependants(cause, catalog)
	for _, id := range deps {
		en := idx.find(id)
		if en == nil || !en.applied() {
			continue
		}
		en.Stale = &StaleMark{
			Cause:      cause,
			CauseRunID: causeRun,
			MarkedAt:   now.UTC(),
			Reason:     reason,
		}
	}
	return deps
}

// staleBlockers returns any stale unit blocking unit's apply: unit itself if
// stale, plus any direct or transitive dependency of unit that is currently
// marked stale.
func (idx *unitIndex) staleBlockers(unit contract.UnitID, explicitDeps []contract.UnitID, catalog map[contract.UnitID]catalogUnitMeta) []contract.UnitID {
	var blockers []contract.UnitID
	if en := idx.find(unit); en != nil && en.applied() && en.Stale != nil {
		blockers = append(blockers, unit)
	}
	visited := map[contract.UnitID]bool{unit: true}
	queue := append(uniqueUnitIDs(explicitDeps), idx.effectiveDeps(unit, catalog)...)
	for len(queue) > 0 {
		dep := queue[0]
		queue = queue[1:]
		if visited[dep] {
			continue
		}
		visited[dep] = true
		if en := idx.find(dep); en != nil && en.applied() && en.Stale != nil {
			blockers = append(blockers, dep)
		}
		queue = append(queue, idx.effectiveDeps(dep, catalog)...)
	}
	return uniqueUnitIDs(blockers)
}

// dependencyOrder returns ids ordered so every dependency appears before its
// dependants. Ties are broken by stage rank ascending, then unit ID ascending.
func dependencyOrder(idx *unitIndex, ids []contract.UnitID, catalog map[contract.UnitID]catalogUnitMeta) ([]contract.UnitID, error) {
	set := make(map[contract.UnitID]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	inDeg := make(map[contract.UnitID]int, len(set))
	edges := make(map[contract.UnitID][]contract.UnitID, len(set))
	for id := range set {
		inDeg[id] = 0
	}
	for id := range set {
		for _, dep := range idx.effectiveDeps(id, catalog) {
			if !set[dep] || dep == id {
				continue
			}
			edges[dep] = append(edges[dep], id)
			inDeg[id]++
		}
	}
	var ready []contract.UnitID
	for id, deg := range inDeg {
		if deg == 0 {
			ready = append(ready, id)
		}
	}
	sortReady := func(s []contract.UnitID) {
		slices.SortFunc(s, func(a, b contract.UnitID) int {
			if c := cmp.Compare(stageOrder(idx.effectiveStage(a, catalog)), stageOrder(idx.effectiveStage(b, catalog))); c != 0 {
				return c
			}
			return cmp.Compare(a, b)
		})
	}
	sortReady(ready)
	out := make([]contract.UnitID, 0, len(set))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		out = append(out, cur)
		for _, next := range edges[cur] {
			inDeg[next]--
			if inDeg[next] == 0 {
				ready = append(ready, next)
			}
		}
		sortReady(ready)
	}
	if len(out) != len(set) {
		return nil, fmt.Errorf("%w: dependency cycle among stale units", ErrCorruptRecord)
	}
	return out, nil
}

func (e *Engine) catalogGraph(osName string) map[contract.UnitID]catalogUnitMeta {
	if osName == "" {
		osName = e.opts.CatalogOS
	}
	if osName == "" {
		osName = runtime.GOOS
	}
	return loadCatalogGraph(osName)
}

func (e *Engine) recordAppliedUnitLocked(desc contract.Description, runID contract.RunID) error {
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	catalog := e.catalogGraph("")
	stage := idx.effectiveStage(desc.Unit, catalog)
	if e.opts.UnitStage != nil {
		if s := e.opts.UnitStage(desc.Unit); s != "" {
			stage = s
		}
	}
	idx.addReceipt(desc.Unit, stage, desc.DependsOn, runID)
	return e.writeUnitIndex(idx)
}

func (e *Engine) markDependantsStaleLocked(cause contract.UnitID, causeRun contract.RunID, reason string) error {
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	if len(idx.markStale(cause, causeRun, reason, e.opts.Now(), e.catalogGraph(""))) == 0 {
		return nil
	}
	return e.writeUnitIndex(idx)
}

// checkStaleBlockersLocked refuses an apply of unit while a unit that it depends on has a
// stale mark. The mark of unit itself keeps no apply out, because nobody could repair a
// unit whose check found a difference otherwise. It stays until checkOwnMark or CheckStale
// sees everything in order.
func (e *Engine) checkStaleBlockersLocked(unit contract.UnitID, descDeps []contract.UnitID) error {
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	blockers, err := e.staleInOrder(idx, unit, descDeps)
	if err != nil {
		return err
	}
	if len(blockers) == 0 || (len(blockers) == 1 && blockers[0].Unit == unit) {
		return nil
	}
	names := make([]string, len(blockers))
	for i, s := range blockers {
		names[i] = string(s.Unit)
	}
	return fmt.Errorf("%w: %s blocked by stale unit(s): %s", ErrStaleDependant, unit, strings.Join(names, ", "))
}

// StaleUnits reads the persisted unit index and returns every currently stale
// applied unit in sorted order.
func (e *Engine) StaleUnits(ctx context.Context) ([]StaleUnit, error) {
	l := &locks{e: e}
	var out []StaleUnit
	err := l.withJournal(ctx, func() error {
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		for _, en := range idx.Units {
			if en.applied() && en.Stale != nil {
				out = append(out, StaleUnit{
					Unit:       en.Unit,
					Cause:      en.Stale.Cause,
					CauseRunID: en.Stale.CauseRunID,
					MarkedAt:   en.Stale.MarkedAt,
					Reason:     en.Stale.Reason,
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b StaleUnit) int { return cmp.Compare(a.Unit, b.Unit) })
	return out, nil
}

// AppliedUnits reads the persisted unit index and returns every currently
// applied unit in sorted order.
func (e *Engine) AppliedUnits(ctx context.Context) ([]AppliedUnitState, error) {
	l := &locks{e: e}
	var out []AppliedUnitState
	err := l.withJournal(ctx, func() error {
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		for _, en := range idx.Units {
			if !en.applied() {
				continue
			}
			var staleCopy *StaleMark
			if en.Stale != nil {
				sc := *en.Stale
				staleCopy = &sc
			}
			out = append(out, AppliedUnitState{
				Unit:      en.Unit,
				Stage:     en.Stage,
				DependsOn: slices.Clone(en.DependsOn),
				Receipts:  slices.Clone(en.Receipts),
				Stale:     staleCopy,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReverifyStale walks every stale unit in topological dependency order
// (dependencies before dependants), re-verifies each via resolve, clears its
// stale mark when Verify and the whole look of CheckAfterApply are good, and
// reapplies the unit through the engine when Verify does not pass (ADR 0005
// section 5). Without that look every mark stays.
func (e *Engine) ReverifyStale(ctx context.Context, resolve Resolver) ([]ReverifyResult, error) {
	if resolve == nil {
		return nil, fmt.Errorf("%w: resolver is required to re-verify stale units", ErrInvalidOptions)
	}
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return nil, fmt.Errorf("own identity: %w", err)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return nil, err
	}
	defer l.releaseHost()

	var rec *Record
	var idx *unitIndex
	if err := l.withJournal(ctx, func() error {
		var rerr error
		if rec, rerr = e.readRecord(); rerr != nil || rec.unfinished() {
			return rerr
		}
		idx, rerr = e.readUnitIndex()
		return rerr
	}); err != nil {
		return nil, err
	}
	if rec.unfinished() {
		return nil, e.blockedBy(ctx, rec)
	}
	var staleIDs []contract.UnitID
	for i := range idx.Units {
		if idx.Units[i].applied() && idx.Units[i].Stale != nil {
			staleIDs = append(staleIDs, idx.Units[i].Unit)
		}
	}
	if len(staleIDs) == 0 {
		return nil, nil
	}
	return e.reverifyUnitsLocked(ctx, l, self, idx, staleIDs, resolve)
}

// reverifyUnitsLocked verifies and, if needed, reapplies ids in dependency
// order. The caller holds the host lock.
func (e *Engine) reverifyUnitsLocked(
	ctx context.Context,
	l *locks,
	self platform.ProcessIdentity,
	idx *unitIndex,
	ids []contract.UnitID,
	resolve Resolver,
) ([]ReverifyResult, error) {
	catalog := e.catalogGraph("")
	ordered, err := dependencyOrder(idx, ids, catalog)
	if err != nil {
		return nil, err
	}
	results := make([]ReverifyResult, 0, len(ordered))
	for _, id := range ordered {
		if err := ctx.Err(); err != nil {
			return results, fmt.Errorf("reverify %s: %w", id, err)
		}
		u, p, err := resolve(ctx, id)
		if err != nil {
			return results, fmt.Errorf("resolve stale unit %s: %w", id, err)
		}
		desc, err := u.Describe(ctx)
		if err != nil {
			return results, fmt.Errorf("describe stale unit %s: %w", id, err)
		}
		if u.ID() != id || desc.Unit != id || p.Unit != id {
			return results, fmt.Errorf("%w: resolver returned %q for %q", ErrUnitMismatch, u.ID(), id)
		}
		waiting, err := e.staleBefore(ctx, l, desc)
		if err != nil {
			return results, err
		}
		if len(waiting) == 0 {
			continue // it does not wait any more
		}
		if len(waiting) > 1 { // a unit that comes first still waits, so this check would not count
			results = append(results, ReverifyResult{Unit: id})
			continue
		}
		res, verifyErr := u.Verify(ctx, p)
		if verifyErr == nil && res.Outcome == contract.OutcomeVerified {
			cleared := false
			if e.wholeLook(ctx, waiting[0], isPartial(res)) {
				if cleared, err = e.clearMark(ctx, l, waiting[0]); err != nil {
					return results, err
				}
			}
			results = append(results, ReverifyResult{Unit: id, Verified: cleared})
			continue
		}
		// Verify failed or reported non-verified: reapply through the engine.
		if err := e.rootAdmissionError(desc.Scope); err != nil {
			return results, err
		}
		if err := e.CheckBaselineGate(u.ID(), desc.Scope); err != nil {
			return results, err
		}
		if err := l.withJournal(ctx, func() error {
			return e.checkUnmanagedApplyLocked(id)
		}); err != nil {
			return results, err
		}
		if err := e.runApply(ctx, l, self, u, desc, p, nil); err != nil {
			return results, fmt.Errorf("reapply stale unit %s: %w", id, err)
		}
		// The apply takes the mark away itself when the whole look at its end is good.
		if waiting, err = e.staleBefore(ctx, l, desc); err != nil {
			return results, err
		}
		results = append(results, ReverifyResult{Unit: id, Verified: len(waiting) == 0, Reapplied: true})
	}
	return results, nil
}

func uniqueUnitIDs(in []contract.UnitID) []contract.UnitID {
	if len(in) == 0 {
		return nil
	}
	out := make([]contract.UnitID, 0, len(in))
	for _, id := range in {
		if id != "" {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
