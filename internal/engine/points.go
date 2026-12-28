package engine

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	pointSchema        = "wskit.restore-point/1"
	pointExportSchema  = "wskit.restore-points/1"
	pointExportFile    = "restore-points.json"
	debIndexFile       = "index.json"
	debIndexSchema     = "wskit.deb-cache/1"
	debExt             = ".deb"
	maxPointIDLength   = 64
	pointIDFirstAlpha  = "abcdefghijklmnopqrstuvwxyz0123456789"
	defaultKitVersion  = "0.0.0-dev"
	shortDigestHexLen  = 12
	publicExportMode   = fs.FileMode(0o644)
	privateFilePerm    = fs.FileMode(0o600)
	maxDebFileSizeByte = 512 << 20
)

// PointID names a restore point. It uses lowercase ASCII letters, digits, '-'
// and '_', so it is always safe as a filename.
type PointID string

// Reserved restore point IDs and aliases (ADR 0005 Terms and section 5).
const (
	// PointBaseline is the immutable point taken before the first change.
	PointBaseline PointID = "baseline"
	// PointStable is an alias that resolves to the newest point tagged stable.
	PointStable PointID = "stable"
)

// Validate checks that id is a syntactically valid restore point identifier.
func (id PointID) Validate() error {
	s := string(id)
	if s == "" || len(s) > maxPointIDLength || !strings.ContainsRune(pointIDFirstAlpha, rune(s[0])) {
		return fmt.Errorf("%w: point ID %q", ErrInvalidPoint, id)
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return fmt.Errorf("%w: point ID %q", ErrInvalidPoint, id)
		}
	}
	return nil
}

// PointUnit records one unit's apply receipts in effect at a restore point,
// ordered oldest to newest.
type PointUnit struct {
	Unit     contract.UnitID  `json:"unit"`
	Receipts []contract.RunID `json:"receipts"`
	// Options are what the unit was applied with. Only the journal has them: a
	// name or an address of a person can be among them, so the public list leaves
	// them out. Nil means that the unit remembers none, and empty that it had none.
	Options map[contract.ConfigKey]string `json:"options,omitzero"`
}

// KeptDeb records one kept .deb package cached for Ubuntu package downgrades
// during revert (ADR 0005 section 5).
type KeptDeb struct {
	Package  string          `json:"package"`
	Version  string          `json:"version"`
	Arch     string          `json:"arch"`
	Filename string          `json:"filename"`
	Digest   contract.Digest `json:"digest"`
	RunID    contract.RunID  `json:"run_id,omitempty"`
	KeptAt   time.Time       `json:"kept_at"`
}

func (d KeptDeb) validate() error {
	switch {
	case strings.TrimSpace(d.Package) == "" || strings.ContainsAny(d.Package, "/ \t\r\n\x00"):
		return fmt.Errorf("%w: invalid kept deb package %q", ErrInvalidPoint, d.Package)
	case strings.TrimSpace(d.Version) == "" || strings.ContainsAny(d.Version, "/ \t\r\n\x00"):
		return fmt.Errorf("%w: invalid kept deb version %q", ErrInvalidPoint, d.Version)
	case strings.TrimSpace(d.Arch) == "" || strings.ContainsAny(d.Arch, "/ \t\r\n\x00"):
		return fmt.Errorf("%w: invalid kept deb arch %q", ErrInvalidPoint, d.Arch)
	case d.Filename == "" || filepath.Base(d.Filename) != d.Filename || !strings.HasSuffix(d.Filename, debExt) || strings.Contains(d.Filename, ".."):
		return fmt.Errorf("%w: invalid kept deb filename %q", ErrInvalidPoint, d.Filename)
	case !validDigest(d.Digest):
		return fmt.Errorf("%w: invalid kept deb digest %q", ErrInvalidPoint, d.Digest)
	case d.RunID != "" && platform.ValidateRunID(d.RunID) != nil:
		return fmt.Errorf("%w: invalid kept deb run_id %q", ErrInvalidPoint, d.RunID)
	default:
		return nil
	}
}

// KeepDebInput supplies a .deb package to cache durably for downgrades.
// Exactly one of SourcePath or Data must be provided.
type KeepDebInput struct {
	Package    string
	Version    string
	Arch       string
	RunID      contract.RunID
	SourcePath string
	Data       []byte
}

// CrossAccountRef links receipts and manifests from another participating
// account (for example the agent account or macOS package owner) to a
// cross-account restore point (ADR 0005 section 5).
type CrossAccountRef struct {
	Account    string           `json:"account"`
	Scope      contract.Scope   `json:"scope"`
	JournalDir string           `json:"journal_dir,omitempty"`
	Receipts   []contract.RunID `json:"receipts,omitempty"`
	Manifests  []contract.RunID `json:"manifests,omitempty"`
}

func (c CrossAccountRef) validate() error {
	if strings.TrimSpace(c.Account) == "" {
		return fmt.Errorf("%w: cross-account ref missing account", ErrInvalidPoint)
	}
	if !c.Scope.Valid() {
		return fmt.Errorf("%w: cross-account ref invalid scope %q", ErrInvalidPoint, c.Scope)
	}
	for _, r := range c.Receipts {
		if err := platform.ValidateRunID(r); err != nil {
			return fmt.Errorf("%w: cross-account receipt: %w", ErrInvalidPoint, err)
		}
	}
	for _, m := range c.Manifests {
		if err := platform.ValidateRunID(m); err != nil {
			return fmt.Errorf("%w: cross-account manifest: %w", ErrInvalidPoint, err)
		}
	}
	return nil
}

// RestorePoint is an advertised restore point the machine can revert to: the
// apply receipts in effect when it was recorded, kept .deb files for Ubuntu
// downgrades, cross-account references, the staged release binary that wrote
// it, and the state digest (ADR 0005 section 5).
type RestorePoint struct {
	Schema        string                 `json:"schema"`
	ID            PointID                `json:"id"`
	Time          time.Time              `json:"time"`
	Stage         contract.Stage         `json:"stage,omitempty"`
	Stable        bool                   `json:"stable"`
	KitVersion    string                 `json:"kit_version"`
	ReleaseBinary string                 `json:"release_binary,omitempty"`
	StateDigest   contract.Digest        `json:"state_digest"`
	BaselineLabel contract.BaselineLabel `json:"baseline_label,omitempty"`
	Units         []PointUnit            `json:"units"`
	KeptDebs      []KeptDeb              `json:"kept_debs,omitempty"`
	AccountRefs   []CrossAccountRef      `json:"account_refs,omitempty"`
	// Machine tells the machine of the point from another one. It is a checksum.
	Machine contract.Digest `json:"machine,omitempty"`
}

// Runs returns every receipt RunID referenced by p in this journal.
func (p RestorePoint) Runs() []contract.RunID {
	var out []contract.RunID
	for _, u := range p.Units {
		out = append(out, u.Receipts...)
	}
	return out
}

func (p RestorePoint) receiptsOf(id contract.UnitID) []contract.RunID {
	for _, u := range p.Units {
		if u.Unit == id {
			return u.Receipts
		}
	}
	return nil
}

func (p RestorePoint) validate() error {
	if p.Schema != pointSchema || p.Time.IsZero() || p.Units == nil || p.KitVersion == "" || !validDigest(p.StateDigest) {
		return fmt.Errorf("%w: point %q is incomplete", ErrInvalidPoint, p.ID)
	}
	if err := p.ID.Validate(); err != nil {
		return err
	}
	if p.Machine != "" && !validDigest(p.Machine) {
		return fmt.Errorf("%w: point %q has invalid machine %q", ErrInvalidPoint, p.ID, p.Machine)
	}
	if p.ID == PointStable {
		return fmt.Errorf("%w: %q is a reserved alias", ErrInvalidPoint, p.ID)
	}
	if p.Stage != "" && !p.Stage.Valid() {
		return fmt.Errorf("%w: point %q has invalid stage %q", ErrInvalidPoint, p.ID, p.Stage)
	}
	if p.BaselineLabel != "" && !p.BaselineLabel.Valid() {
		return fmt.Errorf("%w: point %q has invalid baseline label %q", ErrInvalidPoint, p.ID, p.BaselineLabel)
	}
	if p.ID == PointBaseline && len(p.Units) != 0 {
		return fmt.Errorf("%w: baseline point references no apply receipts", ErrInvalidPoint)
	}
	seen := make(map[contract.UnitID]bool, len(p.Units))
	for _, u := range p.Units {
		if u.Unit == "" || seen[u.Unit] || len(u.Receipts) == 0 {
			return fmt.Errorf("%w: point %q unit %q", ErrInvalidPoint, p.ID, u.Unit)
		}
		seen[u.Unit] = true
		for _, r := range u.Receipts {
			if err := platform.ValidateRunID(r); err != nil {
				return fmt.Errorf("%w: point %q: %w", ErrInvalidPoint, p.ID, err)
			}
		}
	}
	for _, d := range p.KeptDebs {
		if err := d.validate(); err != nil {
			return err
		}
	}
	for _, ref := range p.AccountRefs {
		if err := ref.validate(); err != nil {
			return err
		}
	}
	return nil
}

// RestorePointsExport is the non-secret public export of advertised restore
// points (ADR 0005 section 5 and section 11).
type RestorePointsExport struct {
	Schema string         `json:"schema"`
	Stable PointID        `json:"stable,omitempty"`
	Points []RestorePoint `json:"points"`
}

// BaselinePointSpec configures RecordBaselinePoint.
type BaselinePointSpec struct {
	// Record is an optional BaselineRecord to write if JournalDir/baseline.json
	// does not already exist. If nil, JournalDir/baseline.json (or BaselinePath)
	// must already exist.
	Record        *contract.BaselineRecord
	BaselinePath  string
	KitVersion    string
	ReleaseBinary string
}

// PointSpec configures RecordPoint.
type PointSpec struct {
	// ID is the concrete point ID (for example "sp-agent-deadbeef"). If empty,
	// one is generated as "sp-<stage>-<8 hex chars>".
	ID            PointID
	Stage         contract.Stage
	Stable        bool
	KitVersion    string
	ReleaseBinary string
	// StateDigest is the normalised state digest at this point. If empty and
	// State is non-nil, it is computed via StateDigest(*State).
	StateDigest contract.Digest
	State       *contract.StateView
	// KeptDebs optionally names additional kept deb filenames to bind to this
	// point. Any kept deb whose RunID is part of the point's applied receipts
	// is bound automatically.
	KeptDebs    []string
	AccountRefs []CrossAccountRef
	Machine     contract.Digest
	// Options are the options of the units that the point names.
	Options map[contract.UnitID]map[contract.ConfigKey]string
	// Prepare, when set, runs while the host lock keeps every other change out, so
	// what it finds still holds when the point is written. It first asks whether a
	// change is open, because it knows the way on. It can fill State, AccountRefs,
	// Machine and Options. With an error nothing is recorded.
	Prepare func(ctx context.Context, spec *PointSpec) error
}

// PruneOptions configure Engine.Prune.
type PruneOptions struct {
	// DryRun previews retention and removals without modifying disk.
	DryRun bool
	// StagedReleasesDir optionally names the folder holding staged release
	// versions (for example /opt/agent-workstation-kit/releases). When set,
	// every release binary referenced by an advertised point (and
	// CurrentReleaseBinary) is reported as kept and never pruned.
	StagedReleasesDir string
	// CurrentReleaseBinary is the currently active release binary path, always
	// retained in addition to binaries referenced by advertised points.
	CurrentReleaseBinary string
	// PruneReleases allows removing unreferenced release directories under
	// StagedReleasesDir when DryRun is false.
	PruneReleases bool
}

// PruneReport describes what Prune retained and what it removed (or would
// remove in DryRun mode).
type PruneReport struct {
	DryRun          bool             `json:"dry_run"`
	KeptRuns        []contract.RunID `json:"kept_runs"`
	RemovedRuns     []contract.RunID `json:"removed_runs"`
	KeptDebs        []string         `json:"kept_debs"`
	RemovedDebs     []string         `json:"removed_debs"`
	KeptReleases    []string         `json:"kept_releases,omitempty"`
	RemovedReleases []string         `json:"removed_releases,omitempty"`
}

type debIndex struct {
	Schema string    `json:"schema"`
	Debs   []KeptDeb `json:"debs"`
}

func (e *Engine) pointPath(id PointID) string {
	return filepath.Join(e.opts.JournalDir, pointsDir, string(id)+jsonExt)
}

func (e *Engine) debIndexPath() string {
	return filepath.Join(e.opts.JournalDir, debsDir, debIndexFile)
}

func (e *Engine) debFilePath(filename string) string {
	return filepath.Join(e.opts.JournalDir, debsDir, filename)
}

func (e *Engine) readPoint(id PointID) (*RestorePoint, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	return readPointAt(e.pointPath(id))
}

func readPointAt(path string) (*RestorePoint, error) {
	var p RestorePoint
	found, err := readJSON(path, &p)
	if err != nil || !found {
		return nil, err
	}
	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
	}
	return &p, nil
}

func (e *Engine) readPointsLocked() ([]RestorePoint, error) {
	return readPointsFromDir(filepath.Join(e.opts.JournalDir, pointsDir))
}

func readPointsFromDir(dirPath string) ([]RestorePoint, error) {
	dir, err := openDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return []RestorePoint{}, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := listDir(dir)
	_ = dir.Close()
	if err != nil {
		return nil, err
	}
	points := make([]RestorePoint, 0, len(names))
	for _, n := range names {
		if !strings.HasSuffix(n, jsonExt) || strings.Contains(n, tempMarker) {
			continue
		}
		p, err := readPointAt(filepath.Join(dirPath, n))
		if err != nil {
			return nil, err
		}
		if p != nil {
			points = append(points, *p)
		}
	}
	sortRestorePoints(points)
	return points, nil
}

func sortRestorePoints(points []RestorePoint) {
	slices.SortFunc(points, func(a, b RestorePoint) int {
		if a.ID == PointBaseline && b.ID != PointBaseline {
			return -1
		}
		if b.ID == PointBaseline && a.ID != PointBaseline {
			return 1
		}
		if c := a.Time.Compare(b.Time); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func resolvePointFromList(points []RestorePoint, id PointID) (*RestorePoint, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	if id == PointStable {
		var newest *RestorePoint
		for i := range points {
			p := &points[i]
			if !p.Stable {
				continue
			}
			if newest == nil || p.Time.After(newest.Time) || (p.Time.Equal(newest.Time) && p.ID > newest.ID) {
				newest = p
			}
		}
		if newest == nil {
			return nil, fmt.Errorf("%w: no point tagged %q", ErrPointNotFound, PointStable)
		}
		cp := *newest
		return &cp, nil
	}
	for i := range points {
		if points[i].ID == id {
			cp := points[i]
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrPointNotFound, id)
}

// ReadRestorePointsDir reads all advertised restore points from journalDir
// without mutating disk (used by read-only CLI commands).
func ReadRestorePointsDir(journalDir string) (RestorePointsExport, error) {
	if journalDir == "" || !filepath.IsAbs(journalDir) {
		return RestorePointsExport{}, fmt.Errorf("%w: journal directory %q must be absolute", ErrInvalidOptions, journalDir)
	}
	resolved, err := canonicalPathOrAncestor(journalDir)
	if err != nil {
		return RestorePointsExport{}, err
	}
	points, err := readPointsFromDir(filepath.Join(resolved, pointsDir))
	if err != nil {
		return RestorePointsExport{}, err
	}
	exp := RestorePointsExport{
		Schema: pointExportSchema,
		Points: points,
	}
	if st, err := resolvePointFromList(points, PointStable); err == nil && st != nil {
		exp.Stable = st.ID
	}
	return exp, nil
}

// ReadRestorePointsExport reads the list that an administrator's journal leaves in
// publicDir for every account. found is false when there is none.
func ReadRestorePointsExport(publicDir string) (exp RestorePointsExport, found bool, err error) {
	path := filepath.Join(publicDir, pointExportFile)
	if found, err = readJSON(path, &exp); err != nil || !found {
		return RestorePointsExport{}, false, err
	}
	if exp.Schema != pointExportSchema {
		return RestorePointsExport{}, false, fmt.Errorf("%w: %q has the schema %q", ErrCorruptRecord, path, exp.Schema)
	}
	for _, p := range exp.Points {
		if err := p.validate(); err != nil {
			return RestorePointsExport{}, false, fmt.Errorf("%w: %q: %w", ErrCorruptRecord, path, err)
		}
	}
	return exp, true, nil
}

// RestorePoints reads and returns every advertised restore point from disk in
// deterministic order (baseline first, then chronological).
func (e *Engine) RestorePoints(ctx context.Context) ([]RestorePoint, error) {
	l := &locks{e: e}
	var points []RestorePoint
	err := l.withJournal(ctx, func() error {
		var rerr error
		points, rerr = e.readPointsLocked()
		return rerr
	})
	return points, err
}

// ResolvePoint resolves baseline, stable (newest stable-tagged point) or a
// concrete point ID directly from disk.
func (e *Engine) ResolvePoint(ctx context.Context, id PointID) (*RestorePoint, error) {
	points, err := e.RestorePoints(ctx)
	if err != nil {
		return nil, err
	}
	return resolvePointFromList(points, id)
}

// PublishPoints writes the public list again when it differs from the points of the
// journal. A command that was cut off between the two leaves them like that.
func (e *Engine) PublishPoints(ctx context.Context) error {
	if e.opts.PublicExportDir == "" {
		return nil
	}
	l := &locks{e: e}
	return l.withJournal(ctx, func() error {
		data, points, err := e.pointsPublicExportLocked()
		if err != nil {
			return err
		}
		// A list that cannot be read is written again like one that differs.
		now, err := readFileAt(filepath.Join(e.opts.PublicExportDir, pointExportFile))
		if (err == nil && bytes.Equal(now, data)) || (errors.Is(err, fs.ErrNotExist) && points == 0) {
			return nil
		}
		if err := e.writePointsPublicExportLocked(); err != nil {
			return fmt.Errorf("write the list of points for every account: %w", err)
		}
		return nil
	})
}

func (e *Engine) writePointsPublicExportLocked() error {
	if e.opts.PublicExportDir == "" {
		return nil
	}
	data, _, err := e.pointsPublicExportLocked()
	if err != nil {
		return err
	}
	if err := e.mkdirAllDurable(e.opts.PublicExportDir); err != nil {
		return err
	}
	return e.atomicWrite(filepath.Join(e.opts.PublicExportDir, pointExportFile), fileSpec{data: data, perm: publicExportMode})
}

// pointsPublicExportLocked returns the text of the public list and how many points it
// has. The options of the units are not in it.
func (e *Engine) pointsPublicExportLocked() (data []byte, count int, err error) {
	points, err := e.readPointsLocked()
	if err != nil {
		return nil, 0, err
	}
	for _, p := range points {
		for i := range p.Units {
			p.Units[i].Options = nil // points were just read, so nobody else has them
		}
	}
	exp := RestorePointsExport{
		Schema: pointExportSchema,
		Points: points,
	}
	if st, err := resolvePointFromList(points, PointStable); err == nil && st != nil {
		exp.Stable = st.ID
	}
	data, err = marshalIndentedJSON(exp)
	return data, len(points), err
}

func marshalIndentedJSON(v any) ([]byte, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode JSON: %w", err)
	}
	return append(raw, '\n'), nil
}

// RecordBaselinePoint records the immutable baseline restore point. If
// spec.Record is supplied and JournalDir/baseline.json does not exist yet, it
// writes the baseline record atomically first. Overwriting an existing
// baseline point is refused with ErrBaselineExists.
func (e *Engine) RecordBaselinePoint(ctx context.Context, spec BaselinePointSpec) (RestorePoint, error) {
	if spec.KitVersion == "" {
		spec.KitVersion = defaultKitVersion
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return RestorePoint{}, err
	}
	defer l.releaseHost()

	var out RestorePoint
	err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		rec, err := e.readRecord()
		if err != nil {
			return err
		}
		if rec.unfinished() {
			return e.blockedBy(ctx, rec)
		}
		if existing, err := e.readPoint(PointBaseline); err != nil {
			return err
		} else if existing != nil {
			return fmt.Errorf("%w: baseline point already recorded at %s", ErrBaselineExists, existing.Time.Format(time.RFC3339))
		}

		basePath := spec.BaselinePath
		if basePath == "" {
			basePath = filepath.Join(e.opts.JournalDir, BaselineRecordFile)
		}
		var baseRec *contract.BaselineRecord
		if spec.Record != nil {
			if _, statErr := os.Lstat(basePath); statErr == nil {
				return fmt.Errorf("%w: %s already exists", ErrBaselineExists, basePath)
			}
			norm, err := NormaliseStateView(spec.Record.State)
			if err != nil {
				return err
			}
			dig, err := StateDigest(norm)
			if err != nil {
				return err
			}
			cp := *spec.Record
			cp.Version = BaselineRecordVersion
			if cp.Label == "" {
				cp.Label = contract.BaselineLabelPreKit
			}
			if cp.Scope == "" {
				cp.Scope = e.opts.Scope
			}
			if cp.CapturedAt.IsZero() {
				cp.CapturedAt = e.opts.Now().UTC()
			}
			if len(cp.Coverage) == 0 {
				cp.Coverage = contract.BaselineCoverage()
			}
			cp.State = norm
			cp.StateDigest = dig
			if err := validateBaselineRecord(&cp); err != nil {
				return fmt.Errorf("%w: %w", ErrInvalidPoint, err)
			}
			if err := e.writeJSON(basePath, cp); err != nil {
				return err
			}
			baseRec = &cp
		} else {
			var rerr error
			baseRec, rerr = ReadBaselineRecord(basePath)
			if rerr != nil {
				return fmt.Errorf("%w: load baseline record: %w", ErrPointNotFound, rerr)
			}
		}

		pt := RestorePoint{
			Schema:        pointSchema,
			ID:            PointBaseline,
			Time:          baseRec.CapturedAt.UTC(),
			Stage:         contract.StageBaseline,
			Stable:        false,
			KitVersion:    spec.KitVersion,
			ReleaseBinary: spec.ReleaseBinary,
			StateDigest:   baseRec.StateDigest,
			BaselineLabel: baseRec.Label,
			Units:         []PointUnit{},
		}
		if err := pt.validate(); err != nil {
			return err
		}
		if err := e.writeJSON(e.pointPath(PointBaseline), pt); err != nil {
			return err
		}
		if err := e.writePointsPublicExportLocked(); err != nil {
			return err
		}
		out = pt
		return nil
	})
	return out, err
}

// refuseUnfinished returns an error while a run of this journal is open. The caller
// holds the journal lock.
func (e *Engine) refuseUnfinished(ctx context.Context) error {
	rec, err := e.readRecord()
	if err != nil {
		return err
	}
	if rec.unfinished() {
		return e.blockedBy(ctx, rec)
	}
	return nil
}

// RecordPoint records a restore point referencing all currently applied units'
// receipts, their kept .deb packages, any cross-account references, the kit
// release binary and the normalised state digest.
func (e *Engine) RecordPoint(ctx context.Context, spec PointSpec) (RestorePoint, error) {
	if spec.KitVersion == "" {
		spec.KitVersion = defaultKitVersion
	}
	if spec.ID == PointBaseline || spec.ID == PointStable {
		return RestorePoint{}, fmt.Errorf("%w: cannot use reserved point ID %q", ErrInvalidPoint, spec.ID)
	}
	if spec.ID == "" {
		runID, err := newRunID()
		if err != nil {
			return RestorePoint{}, err
		}
		stageTag := string(spec.Stage)
		if stageTag == "" {
			stageTag = "point"
		}
		short := string(runID)
		if len(short) > 8 {
			short = short[:8]
		}
		spec.ID = PointID("sp-" + stageTag + "-" + short)
	}
	if err := spec.ID.Validate(); err != nil {
		return RestorePoint{}, err
	}
	if spec.Stage != "" && !spec.Stage.Valid() {
		return RestorePoint{}, fmt.Errorf("%w: invalid stage %q", ErrInvalidPoint, spec.Stage)
	}

	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return RestorePoint{}, err
	}
	defer l.releaseHost()

	if spec.Prepare != nil {
		if err := spec.Prepare(ctx, &spec); err != nil {
			return RestorePoint{}, err
		}
	}

	dig := spec.StateDigest
	if dig == "" {
		if spec.State != nil {
			var err error
			dig, err = StateDigest(*spec.State)
			if err != nil {
				return RestorePoint{}, err
			}
		} else {
			var err error
			dig, err = StateDigest(contract.StateView{})
			if err != nil {
				return RestorePoint{}, err
			}
		}
	}
	if !validDigest(dig) {
		return RestorePoint{}, fmt.Errorf("%w: invalid state digest %q", ErrInvalidPoint, dig)
	}

	var out RestorePoint
	err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		if err := e.refuseUnfinished(ctx); err != nil {
			return err
		}
		if existing, err := e.readPoint(spec.ID); err != nil {
			return err
		} else if existing != nil {
			return fmt.Errorf("%w: %q", ErrPointExists, spec.ID)
		}

		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		units := make([]PointUnit, 0, len(idx.Units))
		runSet := make(map[contract.RunID]bool)
		for _, en := range idx.Units {
			if !en.applied() {
				continue
			}
			for _, r := range en.Receipts {
				rcpt, err := e.readReceipt(r)
				if err != nil {
					return err
				}
				if rcpt == nil || (rcpt.Outcome != contract.OutcomeVerified && rcpt.Outcome != contract.OutcomeDeferred) {
					return fmt.Errorf("%w: receipt %s for unit %s missing or unverified", ErrCorruptRecord, r, en.Unit)
				}
				runSet[r] = true
			}
			units = append(units, PointUnit{
				Unit:     en.Unit,
				Receipts: slices.Clone(en.Receipts),
				Options:  maps.Clone(spec.Options[en.Unit]),
			})
		}

		debs, err := e.collectPointDebsLocked(runSet, spec.KeptDebs)
		if err != nil {
			return err
		}

		pt := RestorePoint{
			Schema:        pointSchema,
			ID:            spec.ID,
			Time:          e.opts.Now().UTC(),
			Stage:         spec.Stage,
			Stable:        spec.Stable,
			KitVersion:    spec.KitVersion,
			ReleaseBinary: spec.ReleaseBinary,
			StateDigest:   dig,
			Units:         units,
			KeptDebs:      debs,
			AccountRefs:   slices.Clone(spec.AccountRefs),
			Machine:       spec.Machine,
		}
		if err := pt.validate(); err != nil {
			return err
		}
		err = e.writeJSON(e.pointPath(pt.ID), pt)
		if err == nil {
			err = e.writePointsPublicExportLocked()
		}
		if err != nil {
			return e.takePointBackLocked(pt.ID, err)
		}
		out = pt
		return nil
	})
	return out, err
}

// takePointBackLocked removes the new point id, because a point and the public list
// belong together, and returns why. A write can fail after its file is in place, so the
// list is written once more without the point. PublishPoints repairs what stays wrong.
func (e *Engine) takePointBackLocked(id PointID, why error) error {
	if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, pointsDir), string(id)+jsonExt); err != nil {
		return fmt.Errorf("the point %s was not finished (%w) and could not be taken back: %w", id, why, err)
	}
	_ = e.writePointsPublicExportLocked()
	return fmt.Errorf("the point %s was taken back, because it could not be written whole: %w", id, why)
}

func (e *Engine) readDebIndexLocked() (*debIndex, error) {
	var idx debIndex
	found, err := readJSON(e.debIndexPath(), &idx)
	if err != nil {
		return nil, err
	}
	if !found {
		return &debIndex{Schema: debIndexSchema, Debs: []KeptDeb{}}, nil
	}
	if idx.Schema != debIndexSchema {
		return nil, fmt.Errorf("%w: unsupported deb index schema %q", ErrCorruptRecord, idx.Schema)
	}
	for _, d := range idx.Debs {
		if err := d.validate(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorruptRecord, err)
		}
	}
	return &idx, nil
}

func (e *Engine) writeDebIndexLocked(idx *debIndex) error {
	idx.Schema = debIndexSchema
	if idx.Debs == nil {
		idx.Debs = []KeptDeb{}
	}
	slices.SortFunc(idx.Debs, func(a, b KeptDeb) int {
		return cmp.Compare(a.Filename, b.Filename)
	})
	return e.writeJSON(e.debIndexPath(), idx)
}

func (e *Engine) collectPointDebsLocked(runSet map[contract.RunID]bool, explicit []string) ([]KeptDeb, error) {
	idx, err := e.readDebIndexLocked()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]KeptDeb, len(idx.Debs))
	for _, d := range idx.Debs {
		byName[d.Filename] = d
	}
	selected := make(map[string]KeptDeb)
	for _, d := range idx.Debs {
		if d.RunID != "" && runSet[d.RunID] {
			selected[d.Filename] = d
		}
	}
	for _, name := range explicit {
		d, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrDebNotFound, name)
		}
		selected[d.Filename] = d
	}
	out := make([]KeptDeb, 0, len(selected))
	for _, d := range selected {
		if _, err := e.verifyKeptDebFile(d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b KeptDeb) int {
		return cmp.Compare(a.Filename, b.Filename)
	})
	return out, nil
}

// KeepDeb stores a .deb package file durably in the journal's deb cache with
// its SHA-256 digest so advertised points can retain it for Ubuntu downgrades.
func (e *Engine) KeepDeb(ctx context.Context, in KeepDebInput) (KeptDeb, error) {
	if (in.SourcePath == "" && len(in.Data) == 0) || (in.SourcePath != "" && len(in.Data) > 0) {
		return KeptDeb{}, fmt.Errorf("%w: exactly one of SourcePath or Data is required", ErrInvalidOptions)
	}
	var data []byte
	if in.SourcePath != "" {
		if !filepath.IsAbs(in.SourcePath) {
			return KeptDeb{}, fmt.Errorf("%w: deb SourcePath %q must be absolute", ErrInvalidOptions, in.SourcePath)
		}
		resolved, err := canonicalPathOrAncestor(in.SourcePath)
		if err != nil {
			return KeptDeb{}, err
		}
		raw, err := readFileCapped(resolved, maxDebFileSizeByte)
		if err != nil {
			return KeptDeb{}, fmt.Errorf("read deb %q: %w", in.SourcePath, err)
		}
		data = raw
	} else {
		data = slices.Clone(in.Data)
	}
	sum := sha256.Sum256(data)
	dig := contract.Digest(hex.EncodeToString(sum[:]))
	short := string(dig[:shortDigestHexLen])
	filename := fmt.Sprintf("%s_%s_%s_%s%s", sanitizeDebToken(in.Package), sanitizeDebToken(in.Version), sanitizeDebToken(in.Arch), short, debExt)

	entry := KeptDeb{
		Package:  strings.TrimSpace(in.Package),
		Version:  strings.TrimSpace(in.Version),
		Arch:     strings.TrimSpace(in.Arch),
		Filename: filename,
		Digest:   dig,
		RunID:    in.RunID,
		KeptAt:   e.opts.Now().UTC(),
	}
	if err := entry.validate(); err != nil {
		return KeptDeb{}, err
	}

	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return KeptDeb{}, err
	}
	defer l.releaseHost()

	err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		if err := e.atomicWrite(e.debFilePath(entry.Filename), fileSpec{data: data, perm: privateFilePerm}); err != nil {
			return err
		}
		idx, err := e.readDebIndexLocked()
		if err != nil {
			return err
		}
		replaced := false
		for i := range idx.Debs {
			if idx.Debs[i].Filename == entry.Filename {
				idx.Debs[i] = entry
				replaced = true
				break
			}
		}
		if !replaced {
			idx.Debs = append(idx.Debs, entry)
		}
		return e.writeDebIndexLocked(idx)
	})
	if err != nil {
		return KeptDeb{}, err
	}
	return entry, nil
}

// KeptDebs reads and returns every kept .deb currently in the journal's cache.
func (e *Engine) KeptDebs(ctx context.Context) ([]KeptDeb, error) {
	l := &locks{e: e}
	var out []KeptDeb
	err := l.withJournal(ctx, func() error {
		idx, err := e.readDebIndexLocked()
		if err != nil {
			return err
		}
		out = slices.Clone(idx.Debs)
		return nil
	})
	return out, err
}

// VerifyKeptDeb checks that d exists in the journal's deb cache without
// following symlinks and that its SHA-256 matches d.Digest, returning its
// canonical path.
func (e *Engine) VerifyKeptDeb(ctx context.Context, d KeptDeb) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("verify kept deb %q: %w", d.Filename, err)
	}
	return e.verifyKeptDebFile(d)
}

func (e *Engine) verifyKeptDebFile(d KeptDeb) (string, error) {
	if err := d.validate(); err != nil {
		return "", err
	}
	path := e.debFilePath(d.Filename)
	data, err := readFileAt(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: %s (%s %s)", ErrDebNotFound, d.Filename, d.Package, d.Version)
	}
	if err != nil {
		return "", fmt.Errorf("read kept deb %q: %w", d.Filename, err)
	}
	if got := digest(data); got != d.Digest {
		return "", fmt.Errorf("%w: %s digest %s, want %s", ErrDebMismatch, d.Filename, got, d.Digest)
	}
	return path, nil
}

func readFileCapped(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // canonicalised absolute path verified by caller
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: %q exceeds maximum deb size", ErrInvalidOptions, path)
	}
	return data, nil
}

func sanitizeDebToken(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '+' || r == '~' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// RetirePoint removes id from the advertised restore points list BEFORE any
// pruning may remove its referenced receipts, backups, .deb files or staged
// release binaries (ADR 0005 section 5). Retiring baseline or the stable alias
// directly is refused.
func (e *Engine) RetirePoint(ctx context.Context, id PointID) error {
	if err := id.Validate(); err != nil {
		return err
	}
	if id == PointBaseline {
		return fmt.Errorf("%w: baseline point cannot be retired", ErrBaselineImmutable)
	}
	if id == PointStable {
		return fmt.Errorf("%w: retire requires a concrete point ID, not the %q alias", ErrInvalidPoint, PointStable)
	}

	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return err
	}
	defer l.releaseHost()

	return l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		rec, err := e.readRecord()
		if err != nil {
			return err
		}
		if rec.unfinished() {
			if rec.Op == OpRevert && rec.Revert != nil && rec.Revert.Target == id {
				return fmt.Errorf("%w: point %q is targeted by unfinished revert %s", ErrPointInUse, id, rec.RunID)
			}
			return e.blockedBy(ctx, rec)
		}
		existing, err := e.readPoint(id)
		if err != nil {
			return err
		}
		if existing == nil {
			return fmt.Errorf("%w: %q", ErrPointNotFound, id)
		}
		if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, pointsDir), string(id)+jsonExt); err != nil {
			return err
		}
		return e.writePointsPublicExportLocked()
	})
}

// Prune removes unreferenced receipts, backup directories, kept .deb files
// and (optionally) unreferenced staged release directories. Nothing referenced
// by any advertised restore point, any currently applied unit, or the active
// journal record is EVER pruned (EPC-005 AC-4, ADR 0005 section 5).
func (e *Engine) Prune(ctx context.Context, o PruneOptions) (PruneReport, error) {
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return PruneReport{}, err
	}
	defer l.releaseHost()

	rep := PruneReport{
		DryRun:      o.DryRun,
		KeptRuns:    []contract.RunID{},
		RemovedRuns: []contract.RunID{},
		KeptDebs:    []string{},
		RemovedDebs: []string{},
	}
	err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		rec, err := e.readRecord()
		if err != nil {
			return err
		}
		if rec.unfinished() {
			return e.blockedBy(ctx, rec)
		}
		retainedRuns, retainedDebs, retainedReleases, err := e.retentionSetsLocked(rec, o.CurrentReleaseBinary)
		if err != nil {
			return err
		}

		// Collect all known run IDs from receipts/ and backups/.
		allRuns, err := e.listRunIDsLocked()
		if err != nil {
			return err
		}
		for _, id := range allRuns {
			if retainedRuns[id] {
				rep.KeptRuns = append(rep.KeptRuns, id)
				continue
			}
			rep.RemovedRuns = append(rep.RemovedRuns, id)
			if !o.DryRun {
				if err := e.removeRunArtifactsLocked(id); err != nil {
					return err
				}
			}
		}

		// Prune unreferenced kept .deb files.
		dIdx, err := e.readDebIndexLocked()
		if err != nil {
			return err
		}
		keptIdx := make([]KeptDeb, 0, len(dIdx.Debs))
		for _, d := range dIdx.Debs {
			if retainedDebs[d.Filename] {
				rep.KeptDebs = append(rep.KeptDebs, d.Filename)
				keptIdx = append(keptIdx, d)
				continue
			}
			rep.RemovedDebs = append(rep.RemovedDebs, d.Filename)
			if !o.DryRun {
				if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, debsDir), d.Filename); err != nil {
					return err
				}
			}
		}
		// Also remove any orphan .deb file in debs/ not in retainedDebs.
		if err := e.pruneOrphanDebFilesLocked(retainedDebs, &rep, o.DryRun); err != nil {
			return err
		}
		if !o.DryRun && len(keptIdx) != len(dIdx.Debs) {
			dIdx.Debs = keptIdx
			if err := e.writeDebIndexLocked(dIdx); err != nil {
				return err
			}
		}

		// Inspect/prune staged release binaries if StagedReleasesDir is given.
		if o.StagedReleasesDir != "" {
			if err := e.pruneReleasesLocked(o, retainedReleases, &rep); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return PruneReport{}, err
	}
	slices.Sort(rep.KeptRuns)
	slices.Sort(rep.RemovedRuns)
	slices.Sort(rep.KeptDebs)
	slices.Sort(rep.RemovedDebs)
	slices.Sort(rep.KeptReleases)
	slices.Sort(rep.RemovedReleases)
	return rep, nil
}

// retentionSetsLocked returns the exact sets of runs, deb filenames and
// release binaries that MUST NOT be pruned.
func (e *Engine) retentionSetsLocked(rec *Record, currentRelease string) (map[contract.RunID]bool, map[string]bool, map[string]bool, error) {
	runs := make(map[contract.RunID]bool)
	debs := make(map[string]bool)
	releases := make(map[string]bool)

	if rec != nil && rec.unfinished() {
		if rec.RunID != "" {
			runs[rec.RunID] = true
		}
		if rec.Revert != nil {
			for _, st := range rec.Revert.Steps {
				if st.Receipt != "" {
					runs[st.Receipt] = true
				}
				if st.Run != "" {
					runs[st.Run] = true
				}
				for _, d := range st.KeptDebs {
					debs[d.Filename] = true
				}
			}
		}
	}

	idx, err := e.readUnitIndex()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, en := range idx.Units {
		for _, r := range en.Receipts {
			runs[r] = true
		}
	}

	tombstones, err := e.readTombstonesLocked()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, tb := range tombstones {
		for _, r := range tb.Receipts {
			runs[r] = true
		}
	}

	// A root unit revert is checked against the runs it undid, so neither may
	// go without the other. Without the receipt of an Engine.Revert, the run
	// it undid would look applied again.
	ids, err := e.listRunIDsLocked()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, id := range ids {
		if IsRevertRunID(id) {
			runs[id] = true
			continue
		}
		r, err := e.readReceipt(id)
		if err != nil {
			return nil, nil, nil, err
		}
		if r == nil {
			continue
		}
		for _, run := range e.rootRevertRuns(*r) {
			runs[run] = true
		}
	}

	points, err := e.readPointsLocked()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, p := range points {
		for _, r := range p.Runs() {
			runs[r] = true
		}
		for _, ref := range p.AccountRefs {
			for _, r := range ref.Receipts {
				runs[r] = true
			}
			for _, m := range ref.Manifests {
				runs[m] = true
			}
		}
		for _, d := range p.KeptDebs {
			debs[d.Filename] = true
		}
		if p.ReleaseBinary != "" {
			releases[filepath.Clean(p.ReleaseBinary)] = true
		}
	}

	// Without its undo receipt, a retained run would look applied again.
	undone, err := e.undoneRuns()
	if err != nil {
		return nil, nil, nil, err
	}
	for run, undo := range undone {
		if runs[run] {
			runs[undo] = true
		}
	}

	// Retain any kept deb belonging to a retained run.
	dIdx, err := e.readDebIndexLocked()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, d := range dIdx.Debs {
		if d.RunID != "" && runs[d.RunID] {
			debs[d.Filename] = true
		}
	}

	if currentRelease != "" {
		releases[filepath.Clean(currentRelease)] = true
	}
	return runs, debs, releases, nil
}

func (e *Engine) listRunIDsLocked() ([]contract.RunID, error) {
	seen := make(map[contract.RunID]bool)
	// Receipts
	rDir, err := openDir(filepath.Join(e.opts.JournalDir, receiptsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if rDir != nil {
		names, rerr := listDir(rDir)
		_ = rDir.Close()
		if rerr != nil {
			return nil, rerr
		}
		for _, n := range names {
			if strings.HasSuffix(n, jsonExt) && !strings.Contains(n, tempMarker) {
				id := contract.RunID(strings.TrimSuffix(n, jsonExt))
				if platform.ValidateRunID(id) == nil {
					seen[id] = true
				}
			}
		}
	}
	// Backups
	bDir, err := openDir(filepath.Join(e.opts.JournalDir, backupsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if bDir != nil {
		names, berr := listDir(bDir)
		_ = bDir.Close()
		if berr != nil {
			return nil, berr
		}
		for _, n := range names {
			id := contract.RunID(n)
			if platform.ValidateRunID(id) == nil {
				seen[id] = true
			}
		}
	}
	out := make([]contract.RunID, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

func (e *Engine) removeRunArtifactsLocked(id contract.RunID) error {
	if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, receiptsDir), string(id)+jsonExt); err != nil {
		return err
	}
	if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, undoDir), string(id)+jsonExt); err != nil {
		return err
	}
	bDir, err := openDir(filepath.Join(e.opts.JournalDir, backupsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = bDir.Close() }()
	var st unix.Stat_t
	if err := unix.Fstatat(int(bDir.Fd()), string(id), &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat backup %q: %w", id, err)
	}
	if err := removeFlatDir(bDir, string(id)); err != nil {
		return err
	}
	if err := bDir.Sync(); err != nil {
		return fmt.Errorf("fsync backup folder: %w", err)
	}
	return nil
}

func (e *Engine) pruneOrphanDebFilesLocked(retainedDebs map[string]bool, rep *PruneReport, dryRun bool) error {
	dirPath := filepath.Join(e.opts.JournalDir, debsDir)
	dir, err := openDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	names, err := listDir(dir)
	_ = dir.Close()
	if err != nil {
		return err
	}
	for _, n := range names {
		if !strings.HasSuffix(n, debExt) || strings.Contains(n, tempMarker) {
			continue
		}
		if retainedDebs[n] {
			if !slices.Contains(rep.KeptDebs, n) {
				rep.KeptDebs = append(rep.KeptDebs, n)
			}
			continue
		}
		if !slices.Contains(rep.RemovedDebs, n) {
			rep.RemovedDebs = append(rep.RemovedDebs, n)
		}
		if !dryRun {
			if err := e.removeJournalFile(dirPath, n); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) pruneReleasesLocked(o PruneOptions, retainedReleases map[string]bool, rep *PruneReport) error {
	if !filepath.IsAbs(o.StagedReleasesDir) {
		return fmt.Errorf("%w: StagedReleasesDir %q must be absolute", ErrInvalidOptions, o.StagedReleasesDir)
	}
	resolvedDir, err := canonicalPathOrAncestor(o.StagedReleasesDir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(resolvedDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read staged releases dir %q: %w", resolvedDir, err)
	}
	// Resolve any retained release paths through canonicalPathOrAncestor so
	// macOS /var -> /private/var symlinked temp dirs match cleanly.
	canonRetained := make(map[string]bool, len(retainedReleases))
	for rel := range retainedReleases {
		canonRetained[rel] = true
		if c, cerr := canonicalPathOrAncestor(rel); cerr == nil {
			canonRetained[c] = true
		}
	}
	for _, en := range entries {
		entryPath := filepath.Join(resolvedDir, en.Name())
		kept := false
		for rel := range canonRetained {
			if rel == entryPath || strings.HasPrefix(rel, entryPath+string(filepath.Separator)) {
				kept = true
				break
			}
		}
		if kept {
			rep.KeptReleases = append(rep.KeptReleases, entryPath)
			continue
		}
		rep.RemovedReleases = append(rep.RemovedReleases, entryPath)
		if !o.DryRun && o.PruneReleases {
			if err := os.RemoveAll(entryPath); err != nil {
				return fmt.Errorf("remove unreferenced staged release %q: %w", entryPath, err)
			}
		}
	}
	return nil
}

func (e *Engine) removeJournalFile(dirPath, name string) error {
	dir, err := openDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove %q in %q: %w", name, dirPath, err)
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("fsync folder %q: %w", dirPath, err)
	}
	return nil
}
