package baseline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Configuration keys recognised by the baseline unit.
const (
	ConfigKeyAsFound contract.ConfigKey = "baseline.as_found"
)

// Check names reported by Verify.
const (
	CheckBaselineRecord contract.CheckName = "baseline.record"
	CheckStateDigest    contract.CheckName = "baseline.state_digest"
	CheckPublicReceipt  contract.CheckName = "baseline.public_receipt"
)

const (
	recordVersion           = 1
	privateFilePerm         = fs.FileMode(0o600)
	publicFilePerm          = fs.FileMode(0o644)
	maxCachedPlans          = 32
	irreversibleNote        = "baseline record is never overwritten; removed only by the documented uninstall"
	asFoundPreviewNotice    = "baseline is labelled as-found; it is not the pre-kit state"
	configTrueValue         = "true"
	publicReceiptDiffersMsg = "public receipt differs from planned export"
)

// FileState summarises one file read without following symlinks.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Data    []byte
}

// Collector gathers the machine's current state across the baseline providers
// and reports whether the host already carries kit-managed artefacts.
type Collector interface {
	Collect(ctx context.Context, in contract.Inputs) (contract.StateView, error)
	AlreadyManaged(ctx context.Context) (bool, []string, error)
}

// Host abstracts filesystem reads and file-owner lookup so tests can run
// without host mutation.
type Host interface {
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
}

// OSHost is the default Host backed by the local filesystem using O_NOFOLLOW
// directory walks relative to canonicalised ancestors (so macOS symlinked temp
// roots such as /var -> /private/var work cleanly).
type OSHost struct {
	root string
}

// NewOSHost constructs an OSHost. When root is non-empty, every declared path
// is resolved under root (for test roots).
func NewOSHost(root string) (*OSHost, error) {
	if root == "" {
		return &OSHost{}, nil
	}
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("%w: host root %q must be absolute", ErrConfig, root)
	}
	canon, err := canonicalOrAncestor(root)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve host root %q: %w", ErrConfig, root, err)
	}
	return &OSHost{root: canon}, nil
}

// Owner returns the current process UID and GID.
func (*OSHost) Owner(ctx context.Context) (contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return contract.Owner{}, fmt.Errorf("baseline owner: %w", err)
	}
	u, err := user.Current()
	if err != nil {
		return contract.Owner{}, fmt.Errorf("current user: %w", err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return contract.Owner{}, fmt.Errorf("parse uid %q: %w", u.Uid, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return contract.Owner{}, fmt.Errorf("parse gid %q: %w", u.Gid, err)
	}
	return contract.Owner{UID: uid, GID: gid}, nil
}

// ReadFile inspects and reads path without following symlinks.
func (h *OSHost) ReadFile(ctx context.Context, path string) (FileState, error) {
	if err := ctx.Err(); err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	full := path
	if h.root != "" {
		full = filepath.Join(h.root, path)
	}
	resolvedDir, err := canonicalOrAncestor(filepath.Dir(full))
	if err != nil {
		return FileState{}, fmt.Errorf("resolve parent of %s: %w", path, err)
	}
	dir, err := platform.OpenDirNoFollow(resolvedDir)
	if errors.Is(err, fs.ErrNotExist) {
		return FileState{Exists: false}, nil
	}
	if err != nil {
		return FileState{}, fmt.Errorf("open parent of %s: %w", path, err)
	}
	defer func() { _ = dir.Close() }()

	base := filepath.Base(full)
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return FileState{Exists: false}, nil
		}
		return FileState{}, fmt.Errorf("stat %s: %w", path, err)
	}
	kind := st.Mode & unix.S_IFMT
	fsState := FileState{
		Exists:  true,
		Regular: kind == unix.S_IFREG,
		Symlink: kind == unix.S_IFLNK,
	}
	if !fsState.Regular {
		return fsState, nil
	}
	fd, err := unix.Openat(int(dir.Fd()), base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return FileState{Exists: false}, nil
		}
		return FileState{}, fmt.Errorf("open %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), full)
	defer func() { _ = f.Close() }()
	var fst unix.Stat_t
	if err := unix.Fstat(fd, &fst); err != nil {
		return FileState{}, fmt.Errorf("fstat %s: %w", path, err)
	}
	if fst.Dev != st.Dev || fst.Ino != st.Ino || (fst.Mode&unix.S_IFMT) != unix.S_IFREG {
		return FileState{}, fmt.Errorf("%w: %s changed during read", ErrPlanDrifted, path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	fsState.Data = data
	return fsState, nil
}

// Options configures a baseline Unit.
type Options struct {
	// Scope is contract.ScopeRoot (default) or contract.ScopeUser (for an
	// account-local baseline).
	Scope contract.Scope
	// BaselinePath is the clean absolute path where the immutable baseline
	// record is stored (for example /var/backups/agent-workstation-kit/baseline.json).
	BaselinePath string
	// PublicReceiptPath is the clean absolute path for the non-secret public
	// export receipt. Required when Scope is ScopeRoot; must be empty when
	// Scope is ScopeUser.
	PublicReceiptPath string
	// Collector reads the current host state across the baseline providers.
	Collector Collector
	// Host reads files and owner metadata; nil uses a default OSHost.
	Host Host
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// Journal says what the journal of the kit holds about the baseline. It is asked
	// only when one of the two files is missing. nil is JournalNothing.
	Journal func(ctx context.Context) (JournalState, error)
}

// JournalState is what the journal of the kit holds about the baseline.
type JournalState int

// Journal states.
const (
	// JournalNothing: no finished apply, or its undo is done.
	JournalNothing JournalState = iota
	// JournalOpen: a change of an administrator part was interrupted.
	JournalOpen
	// JournalApplied: an apply has finished.
	JournalApplied
)

type planBundle struct {
	createBaseline bool
	baselineData   []byte
	baselineDigest contract.Digest
	baselineBefore FileState

	writeReceipt  bool
	receiptData   []byte
	receiptDigest contract.Digest
	receiptBefore FileState

	record contract.BaselineRecord
}

// Unit implements contract.Unit (and engine.RootUnit via CheckPreconditions)
// for contract.UnitBaseline (EPC-005, TSK-019).
type Unit struct {
	scope             contract.Scope
	baselinePath      string
	publicReceiptPath string
	collector         Collector
	host              Host
	now               func() time.Time
	journal           func(context.Context) (JournalState, error)

	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
	undo  *approvedUndo
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a validated baseline Unit.
func New(opts Options) (*Unit, error) {
	scope := opts.Scope
	if scope == "" {
		scope = contract.ScopeRoot
	}
	if !scope.Valid() {
		return nil, fmt.Errorf("%w: scope %q", ErrConfig, scope)
	}
	if err := validateAbsCleanPath(opts.BaselinePath); err != nil {
		return nil, fmt.Errorf("%w: baseline path: %w", ErrConfig, err)
	}
	if scope == contract.ScopeRoot {
		if err := validateAbsCleanPath(opts.PublicReceiptPath); err != nil {
			return nil, fmt.Errorf("%w: public receipt path required for root baseline: %w", ErrConfig, err)
		}
		if opts.PublicReceiptPath == opts.BaselinePath {
			return nil, fmt.Errorf("%w: public receipt path must differ from baseline path", ErrConfig)
		}
	} else if opts.PublicReceiptPath != "" {
		return nil, fmt.Errorf("%w: user-scope baseline must not configure a public receipt path", ErrConfig)
	}
	if opts.Collector == nil {
		return nil, fmt.Errorf("%w: collector is required", ErrConfig)
	}
	host := opts.Host
	if host == nil {
		var err error
		host, err = NewOSHost("")
		if err != nil {
			return nil, err
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Unit{
		scope:             scope,
		baselinePath:      opts.BaselinePath,
		publicReceiptPath: opts.PublicReceiptPath,
		collector:         opts.Collector,
		host:              host,
		now:               nowFn,
		journal:           opts.Journal,
		plans:             make(map[contract.PlanID]planBundle),
	}, nil
}

// ID returns contract.UnitBaseline.
func (*Unit) ID() contract.UnitID { return contract.UnitBaseline }

// Describe declares the baseline unit's scope, owned paths and immutability.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	owned := []string{u.baselinePath}
	if u.publicReceiptPath != "" {
		owned = append(owned, u.publicReceiptPath)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          u.scope,
		DependsOn:      []contract.UnitID{},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     owned,
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   u.irreversible(),
		DeclaredEnv:    []string{},
	}, nil
}

// irreversible lists what undo cannot do. The baseline of an account has no
// undo; the administrator baseline has one.
func (u *Unit) irreversible() []string {
	if u.scope == contract.ScopeRoot {
		return []string{}
	}
	return []string{irreversibleNote}
}

// Plan inspects whether an immutable baseline already exists. If absent, it
// collects the host's state through Collector, labels it pre-kit or as-found,
// computes the canonical state digest, and plans creating the baseline record
// (and public receipt export for root baselines). An existing baseline is
// never overwritten.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	baseState, err := u.host.ReadFile(ctx, u.baselinePath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if baseState.Exists && (!baseState.Regular || baseState.Symlink) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrCorruptBaseline, u.baselinePath)
	}

	var recState FileState
	if u.publicReceiptPath != "" {
		recState, err = u.host.ReadFile(ctx, u.publicReceiptPath)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if recState.Exists && (!recState.Regular || recState.Symlink) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrCorruptBaseline, u.publicReceiptPath)
		}
	}

	var (
		record         contract.BaselineRecord
		baseBytes      []byte
		baseDigest     contract.Digest
		createBaseline bool
		nonDefaults    = []contract.ConfigKey{}
		cannotUndo     = u.irreversible()
	)

	if baseState.Exists {
		// Never overwrite an existing baseline; validate it strictly.
		record, err = decodeAndVerifyBaseline(baseState.Data)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		baseBytes = baseState.Data
		baseDigest = digestBytes(baseBytes)
		if record.Label == contract.BaselineLabelAsFound {
			cannotUndo = append(cannotUndo, asFoundPreviewNotice)
		}
	} else {
		if recState.Exists {
			if lone, err := u.LoneFile(ctx); err != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
			} else if lone != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), lone)
			}
			return contract.Plan{}, fmt.Errorf("plan %s: %w: the files changed during the plan", u.ID(), ErrPlanDrifted)
		}
		forceAsFound := in.Config[ConfigKeyAsFound] == configTrueValue
		if forceAsFound {
			nonDefaults = append(nonDefaults, ConfigKeyAsFound)
		}
		record, err = u.collectNewRecord(ctx, in, forceAsFound)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if record.Label == contract.BaselineLabelAsFound {
			cannotUndo = append(cannotUndo, asFoundPreviewNotice)
		}
		baseDigest, err = baselineContentDigest(record)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: baseline content digest: %w", u.ID(), err)
		}
		createBaseline = true
	}

	changes := []contract.Change{
		baselineFileChange(u.baselinePath, baseState, baseDigest, createBaseline),
	}

	var (
		writeReceipt bool
		receiptBytes []byte
		receiptDig   contract.Digest
	)
	if u.publicReceiptPath != "" {
		if createBaseline {
			receiptDig, err = receiptContentDigest(publicReceiptTemplate(record))
			if err != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: public receipt content digest: %w", u.ID(), err)
			}
			recChange := plannedReceiptCreateChange(u.publicReceiptPath, recState, receiptDig)
			writeReceipt = recChange.Action != contract.ActionNone
			changes = append(changes, recChange)
		} else {
			export := publicReceiptTemplate(record)
			export.CapturedAt = record.CapturedAt
			receiptBytes, err = encodeJSON(export)
			if err != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: encode public receipt: %w", u.ID(), err)
			}
			receiptDig = digestBytes(receiptBytes)
			recChange := fileChange(u.publicReceiptPath, recState, receiptBytes)
			writeReceipt = recChange.Action != contract.ActionNone
			changes = append(changes, recChange)
		}
	}

	b := planBundle{
		createBaseline: createBaseline,
		baselineData:   baseBytes,
		baselineDigest: baseDigest,
		baselineBefore: baseState,
		writeReceipt:   writeReceipt,
		receiptData:    receiptBytes,
		receiptDigest:  receiptDig,
		receiptBefore:  recState,
		record:         record,
	}
	planID, planDig := computePlanID(u.scope, u.baselinePath, u.publicReceiptPath, changes)
	u.cachePlan(planID, b)

	return contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDig,
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   []string{},
		CannotUndo:  cannotUndo,
	}, nil
}

// CheckPreconditions verifies live baseline immutability preconditions before
// root apply runs under locks (implements engine.RootUnit). It works in a
// fresh Unit instance without an in-memory plan cache by deriving and
// validating the plan deterministically from the persisted plan and staged
// inputs.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	b, err := u.resolveBundle(ctx, p)
	if err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	return u.checkBaselinePrecondition(ctx, b)
}

func (u *Unit) checkBaselinePrecondition(ctx context.Context, b planBundle) error {
	cur, err := u.host.ReadFile(ctx, u.baselinePath)
	if err != nil {
		return fmt.Errorf("read %s: %w", u.baselinePath, err)
	}
	if b.createBaseline {
		if cur.Exists {
			return fmt.Errorf("%w: %s already exists", ErrBaselineExists, u.baselinePath)
		}
		return nil
	}
	if !cur.Exists || !cur.Regular || cur.Symlink || digestBytes(cur.Data) != b.baselineDigest {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, u.baselinePath)
	}
	return nil
}

// Apply writes the immutable baseline record (only if absent) and the public
// export receipt (for root baselines) through tx. An existing baseline is
// never overwritten. Apply works in a fresh Unit instance with an empty plan
// cache by deriving the approved plan deterministically from p and its staged
// inputs.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.resolveBundle(ctx, p)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if err := u.checkBaselinePrecondition(ctx, b); err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}

	if b.createBaseline {
		now := u.now().UTC()
		rec := b.record
		rec.CapturedAt = now
		baseBytes, err := encodeJSON(rec)
		if err != nil {
			return fmt.Errorf("apply %s: encode baseline: %w", u.ID(), err)
		}
		b.record = rec
		b.baselineData = baseBytes
		if b.writeReceipt && u.publicReceiptPath != "" {
			export := publicReceiptTemplate(rec)
			export.CapturedAt = now
			receiptBytes, err := encodeJSON(export)
			if err != nil {
				return fmt.Errorf("apply %s: encode public receipt: %w", u.ID(), err)
			}
			b.receiptData = receiptBytes
		}
	}

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: owner: %w", u.ID(), err)
	}

	if b.createBaseline {
		if err := tx.WriteFile(ctx, u.baselinePath, b.baselineData, privateFilePerm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), u.baselinePath, err)
		}
	}
	if b.writeReceipt && u.publicReceiptPath != "" {
		if err := tx.WriteFile(ctx, u.publicReceiptPath, b.receiptData, publicFilePerm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), u.publicReceiptPath, err)
		}
	}

	tx.Emit(contract.Event{
		Kind: contract.EventProgress,
		Text: fmt.Sprintf("baseline %s (%s)", b.record.StateDigest, b.record.Label),
		Data: map[contract.DataKey]string{
			contract.DataPath:   u.baselinePath,
			contract.DataDigest: string(b.record.StateDigest),
		},
	})
	return nil
}

// Verify re-reads the baseline record (and public receipt for root scope),
// checks digests against the approved plan, and verifies the embedded
// StateDigest against the stored StateView. Verify works in a fresh Unit
// instance with an empty plan cache.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	baseChange, recChange, err := u.validatePlan(p)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var checks []contract.CheckResult
	allOK := true

	baseState, err := u.host.ReadFile(ctx, u.baselinePath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	recOK := false
	recDetail := "ok"
	var decoded contract.BaselineRecord
	if !baseState.Exists || !baseState.Regular || baseState.Symlink {
		recDetail = u.baselinePath + " missing or not a regular file"
	} else if decoded, err = decodeAndVerifyBaseline(baseState.Data); err != nil {
		recDetail = err.Error()
	} else if decoded.Scope != u.scope {
		recDetail = fmt.Sprintf("%s scope = %q, want %q", u.baselinePath, decoded.Scope, u.scope)
	} else if baseChange.Action == contract.ActionCreate {
		gotDig, derr := baselineContentDigest(decoded)
		if derr != nil {
			recDetail = derr.Error()
		} else if gotDig != baseChange.After {
			recDetail = u.baselinePath + " differs from planned baseline"
		} else {
			recOK = true
		}
	} else if digestBytes(baseState.Data) != baseChange.After {
		recDetail = u.baselinePath + " differs from planned baseline"
	} else {
		recOK = true
	}
	if !recOK {
		allOK = false
	}
	checks = append(checks, contract.CheckResult{Name: CheckBaselineRecord, OK: recOK, Detail: recDetail})

	digestOK := recOK && decoded.StateDigest != ""
	digestDetail := "ok"
	if !digestOK {
		allOK = false
		digestDetail = "baseline state digest verification failed"
	}
	checks = append(checks, contract.CheckResult{Name: CheckStateDigest, OK: digestOK, Detail: digestDetail})

	if recChange != nil {
		pubState, err := u.host.ReadFile(ctx, u.publicReceiptPath)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		pubOK := false
		pubDetail := "ok"
		if !pubState.Exists || !pubState.Regular || pubState.Symlink {
			pubDetail = u.publicReceiptPath + " missing or not a regular file"
		} else {
			pub, err := decodePublicReceipt(pubState.Data)
			switch {
			case err != nil:
				pubDetail = err.Error()
			case !recOK || pub.StateDigest != decoded.StateDigest || pub.Label != decoded.Label || pub.Outcome != contract.OutcomeVerified || !pub.CapturedAt.Equal(decoded.CapturedAt):
				pubDetail = "public receipt does not match baseline record"
			case baseChange.Action == contract.ActionCreate:
				gotDig, derr := receiptContentDigest(pub)
				if derr != nil {
					pubDetail = derr.Error()
				} else if gotDig != recChange.After {
					pubDetail = publicReceiptDiffersMsg
				} else {
					pubOK = true
				}
			case digestBytes(pubState.Data) != recChange.After:
				pubDetail = publicReceiptDiffersMsg
			default:
				pubOK = true
			}
		}
		if !pubOK {
			allOK = false
		}
		checks = append(checks, contract.CheckResult{Name: CheckPublicReceipt, OK: pubOK, Detail: pubDetail})
	}

	outcome := contract.OutcomeVerified
	if !allOK {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert removes the root baseline and its public receipt, but only for an undo
// that CheckRevertPreconditions admitted under the engine's locks. Every other
// call is refused.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, _ contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	return u.removeApproved(ctx, tx)
}

// Status reports whether a valid baseline record (and matching public receipt
// for root scope) is present on disk.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if lone, err := u.LoneFile(ctx); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	} else if lone != nil {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{lone.Advice}}, nil
	}
	baseState, err := u.host.ReadFile(ctx, u.baselinePath)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if !baseState.Exists {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	if !baseState.Regular || baseState.Symlink {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{u.baselinePath + " is not a regular file"}}, nil
	}
	rec, err := decodeAndVerifyBaseline(baseState.Data)
	if err != nil {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{err.Error()}}, nil
	}
	drift := []string{}
	if u.publicReceiptPath != "" {
		pubState, err := u.host.ReadFile(ctx, u.publicReceiptPath)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		if !pubState.Exists {
			drift = append(drift, u.publicReceiptPath+" missing")
		} else if pub, err := decodePublicReceipt(pubState.Data); err != nil {
			drift = append(drift, err.Error())
		} else if pub.StateDigest != rec.StateDigest || pub.Label != rec.Label || pub.Outcome != contract.OutcomeVerified {
			drift = append(drift, u.publicReceiptPath+" does not match baseline record")
		}
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: len(drift) == 0,
		Drift:   drift,
	}, nil
}

func decodeAndVerifyBaseline(data []byte) (contract.BaselineRecord, error) {
	var rec contract.BaselineRecord
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return contract.BaselineRecord{}, fmt.Errorf("%w: %w", ErrCorruptBaseline, err)
	}
	if rec.Version != recordVersion || !rec.Label.Valid() || !rec.Scope.Valid() || rec.CapturedAt.IsZero() || len(rec.Coverage) == 0 {
		return contract.BaselineRecord{}, fmt.Errorf("%w: invalid baseline header", ErrCorruptBaseline)
	}
	gotDigest, err := StateDigest(rec.State)
	if err != nil {
		return contract.BaselineRecord{}, fmt.Errorf("%w: %w", ErrCorruptBaseline, err)
	}
	if gotDigest != rec.StateDigest {
		return contract.BaselineRecord{}, fmt.Errorf("%w: state digest mismatch (recorded %s, computed %s)", ErrCorruptBaseline, rec.StateDigest, gotDigest)
	}
	return rec, nil
}

func decodePublicReceipt(data []byte) (contract.BaselineReceiptExport, error) {
	var rec contract.BaselineReceiptExport
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return contract.BaselineReceiptExport{}, fmt.Errorf("%w: public receipt: %w", ErrCorruptBaseline, err)
	}
	if rec.Version != recordVersion || rec.Unit != contract.UnitBaseline || !rec.Label.Valid() || !rec.Outcome.Valid() || rec.CapturedAt.IsZero() {
		return contract.BaselineReceiptExport{}, fmt.Errorf("%w: invalid public receipt header", ErrCorruptBaseline)
	}
	return rec, nil
}

func encodeJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode json: %w", err)
	}
	return append(data, '\n'), nil
}

func (u *Unit) collectNewRecord(ctx context.Context, in contract.Inputs, forceAsFound bool) (contract.BaselineRecord, error) {
	rawView, err := u.collector.Collect(ctx, in)
	if err != nil {
		return contract.BaselineRecord{}, fmt.Errorf("collect state: %w", err)
	}
	normView, err := NormaliseStateView(rawView)
	if err != nil {
		return contract.BaselineRecord{}, fmt.Errorf("normalise state: %w", err)
	}
	stateDig, err := StateDigest(normView)
	if err != nil {
		return contract.BaselineRecord{}, fmt.Errorf("state digest: %w", err)
	}

	label := contract.BaselineLabelPreKit
	alreadyManaged, reasons, err := u.collector.AlreadyManaged(ctx)
	if err != nil {
		return contract.BaselineRecord{}, fmt.Errorf("detect existing kit state: %w", err)
	}
	if forceAsFound {
		alreadyManaged = true
		reasons = append(reasons, "explicitly configured via baseline.as_found=true")
	}
	if alreadyManaged {
		label = contract.BaselineLabelAsFound
		reasons = sortUnique(reasons)
		if len(reasons) == 0 {
			reasons = []string{"existing kit artefacts detected on host"}
		}
	} else {
		reasons = nil
	}

	return contract.BaselineRecord{
		Version:        recordVersion,
		Label:          label,
		AsFoundReasons: reasons,
		Scope:          u.scope,
		Platform:       in.Platform,
		Coverage:       contract.BaselineCoverage(),
		StateDigest:    stateDig,
		State:          normView,
	}, nil
}

func publicReceiptTemplate(rec contract.BaselineRecord) contract.BaselineReceiptExport {
	return contract.BaselineReceiptExport{
		Version:     recordVersion,
		Unit:        contract.UnitBaseline,
		Label:       rec.Label,
		StateDigest: rec.StateDigest,
		Outcome:     contract.OutcomeVerified,
	}
}

func baselineContentDigest(rec contract.BaselineRecord) (contract.Digest, error) {
	return canonicalJSONDigest(struct {
		Version        int                    `json:"version"`
		Label          contract.BaselineLabel `json:"label"`
		AsFoundReasons []string               `json:"as_found_reasons,omitempty"`
		Scope          contract.Scope         `json:"scope"`
		Platform       contract.PlatformFacts `json:"platform"`
		Coverage       []string               `json:"coverage"`
		StateDigest    contract.Digest        `json:"state_digest"`
		State          contract.StateView     `json:"state"`
	}{
		Version:        rec.Version,
		Label:          rec.Label,
		AsFoundReasons: rec.AsFoundReasons,
		Scope:          rec.Scope,
		Platform:       rec.Platform,
		Coverage:       rec.Coverage,
		StateDigest:    rec.StateDigest,
		State:          rec.State,
	})
}

func receiptContentDigest(rec contract.BaselineReceiptExport) (contract.Digest, error) {
	return canonicalJSONDigest(struct {
		Version     int                    `json:"version"`
		Unit        contract.UnitID        `json:"unit"`
		Label       contract.BaselineLabel `json:"label"`
		StateDigest contract.Digest        `json:"state_digest"`
		Outcome     contract.Outcome       `json:"outcome"`
	}{
		Version:     rec.Version,
		Unit:        rec.Unit,
		Label:       rec.Label,
		StateDigest: rec.StateDigest,
		Outcome:     rec.Outcome,
	})
}

func baselineFileChange(path string, before FileState, after contract.Digest, create bool) contract.Change {
	if create {
		return contract.Change{Target: path, Action: contract.ActionCreate, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: path, Action: contract.ActionNone, Before: digestBytes(before.Data), After: after, Risk: contract.RiskLow}
}

func plannedReceiptCreateChange(path string, before FileState, after contract.Digest) contract.Change {
	if !before.Exists {
		return contract.Change{Target: path, Action: contract.ActionCreate, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: path, Action: contract.ActionReplace, Before: digestBytes(before.Data), After: after, Risk: contract.RiskLow}
}

func fileChange(path string, before FileState, want []byte) contract.Change {
	after := digestBytes(want)
	if !before.Exists {
		return contract.Change{Target: path, Action: contract.ActionCreate, After: after, Risk: contract.RiskLow}
	}
	beforeDig := digestBytes(before.Data)
	if beforeDig == after {
		return contract.Change{Target: path, Action: contract.ActionNone, Before: beforeDig, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: path, Action: contract.ActionReplace, Before: beforeDig, After: after, Risk: contract.RiskLow}
}

func computePlanID(scope contract.Scope, basePath, pubPath string, changes []contract.Change) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(string(scope) + "\x00" + basePath + "\x00" + pubPath + "\x00"))
	for _, ch := range changes {
		_, _ = h.Write([]byte(ch.Target + "\x00" + string(ch.Action) + "\x00" + string(ch.Before) + "\x00" + string(ch.After) + "\x00" + string(ch.Risk) + "\x00"))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("baseline-" + sum[:16]), contract.Digest(sum)
}

func (u *Unit) validatePlan(p contract.Plan) (contract.Change, *contract.Change, error) {
	if p.Unit != u.ID() {
		return contract.Change{}, nil, fmt.Errorf("%w: plan belongs to %q", ErrConfig, p.Unit)
	}
	wantChanges := 1
	if u.publicReceiptPath != "" {
		wantChanges = 2
	}
	if len(p.Changes) != wantChanges {
		return contract.Change{}, nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
	}
	baseChange := p.Changes[0]
	if baseChange.Target != u.baselinePath || baseChange.After == "" {
		return contract.Change{}, nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
	}
	switch baseChange.Action {
	case contract.ActionCreate:
		if baseChange.Before != "" {
			return contract.Change{}, nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
		}
	case contract.ActionNone:
		if baseChange.Before == "" || baseChange.Before != baseChange.After {
			return contract.Change{}, nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
		}
	default:
		return contract.Change{}, nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
	}

	var recChange *contract.Change
	if u.publicReceiptPath != "" {
		rc := p.Changes[1]
		if rc.Target != u.publicReceiptPath || rc.After == "" {
			return contract.Change{}, nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
		}
		switch rc.Action {
		case contract.ActionCreate, contract.ActionReplace, contract.ActionNone:
		default:
			return contract.Change{}, nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
		}
		recChange = &rc
	}

	wantID, _ := computePlanID(u.scope, u.baselinePath, u.publicReceiptPath, p.Changes)
	if p.ID != wantID {
		return contract.Change{}, nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
	}
	return baseChange, recChange, nil
}

func (u *Unit) resolveBundle(ctx context.Context, p contract.Plan) (planBundle, error) {
	baseChange, recChange, err := u.validatePlan(p)
	if err != nil {
		return planBundle{}, err
	}
	if b, ok := u.cachedPlan(p.ID); ok {
		return b, nil
	}

	baseState, err := u.host.ReadFile(ctx, u.baselinePath)
	if err != nil {
		return planBundle{}, fmt.Errorf("read %s: %w", u.baselinePath, err)
	}
	if baseChange.Action == contract.ActionNone {
		if !baseState.Exists || !baseState.Regular || baseState.Symlink || digestBytes(baseState.Data) != baseChange.Before {
			return planBundle{}, fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, u.baselinePath)
		}
		record, err := decodeAndVerifyBaseline(baseState.Data)
		if err != nil {
			return planBundle{}, err
		}
		b := planBundle{
			createBaseline: false,
			baselineData:   baseState.Data,
			baselineDigest: digestBytes(baseState.Data),
			baselineBefore: baseState,
			record:         record,
		}
		if recChange != nil {
			recState, err := u.host.ReadFile(ctx, u.publicReceiptPath)
			if err != nil {
				return planBundle{}, fmt.Errorf("read %s: %w", u.publicReceiptPath, err)
			}
			if recState.Exists && (!recState.Regular || recState.Symlink) {
				return planBundle{}, fmt.Errorf("%w: %s is not a regular file", ErrCorruptBaseline, u.publicReceiptPath)
			}
			export := publicReceiptTemplate(record)
			export.CapturedAt = record.CapturedAt
			receiptBytes, err := encodeJSON(export)
			if err != nil {
				return planBundle{}, fmt.Errorf("encode public receipt: %w", err)
			}
			if digestBytes(receiptBytes) != recChange.After {
				return planBundle{}, fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, u.publicReceiptPath)
			}
			b.receiptData = receiptBytes
			b.receiptDigest = digestBytes(receiptBytes)
			b.receiptBefore = recState
			b.writeReceipt = recChange.Action != contract.ActionNone
		}
		return b, nil
	}

	if baseState.Exists {
		return planBundle{}, fmt.Errorf("%w: %s already exists", ErrBaselineExists, u.baselinePath)
	}
	var in contract.Inputs
	if p.StagedInputs != nil {
		in = *p.StagedInputs
	}
	forceAsFound := in.Config[ConfigKeyAsFound] == configTrueValue || slices.Contains(p.NonDefaults, ConfigKeyAsFound)
	record, err := u.collectNewRecord(ctx, in, forceAsFound)
	if err != nil {
		return planBundle{}, err
	}
	baseDig, err := baselineContentDigest(record)
	if err != nil {
		return planBundle{}, fmt.Errorf("baseline content digest: %w", err)
	}
	if baseDig != baseChange.After {
		return planBundle{}, fmt.Errorf("%w: host state changed since plan", ErrPlanDrifted)
	}
	b := planBundle{
		createBaseline: true,
		baselineDigest: baseDig,
		baselineBefore: baseState,
		record:         record,
	}
	if recChange != nil {
		recDig, err := receiptContentDigest(publicReceiptTemplate(record))
		if err != nil {
			return planBundle{}, fmt.Errorf("public receipt content digest: %w", err)
		}
		if recDig != recChange.After {
			return planBundle{}, fmt.Errorf("%w: public receipt plan drifted", ErrPlanDrifted)
		}
		b.receiptDigest = recDig
		b.writeReceipt = recChange.Action != contract.ActionNone
	}
	return b, nil
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func (u *Unit) cachePlan(id contract.PlanID, b planBundle) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, exists := u.plans[id]; !exists {
		if len(u.order) >= maxCachedPlans {
			delete(u.plans, u.order[0])
			u.order = u.order[1:]
		}
		u.order = append(u.order, id)
	}
	u.plans[id] = b
}

func (u *Unit) cachedPlan(id contract.PlanID) (planBundle, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	return b, ok
}

func canonicalOrAncestor(path string) (string, error) {
	clean := filepath.Clean(path)
	var tail []string
	cur := clean
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || cur == "/" {
			return "", fmt.Errorf("stat %q: %w", cur, err)
		}
		tail = append(tail, filepath.Base(cur))
		cur = filepath.Dir(cur)
	}
	base, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", cur, err)
	}
	for _, seg := range slices.Backward(tail) {
		base = filepath.Join(base, seg)
	}
	return base, nil
}
