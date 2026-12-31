package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gowebpki/jcs"
	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Containment is what the engine needs from an OS containment adapter
// (platform/linux, platform/darwin).
type Containment interface {
	NameFor(runID contract.RunID, seq int) (string, error)
	// Run holds the supervisor at a gate until onSupervisor has returned
	// nil, so its identity is durable before anything runs.
	Run(ctx context.Context, spec platform.LaunchSpec, onSupervisor func(platform.LaunchAck) error) (contract.CommandResult, error)
	Empty(ctx context.Context, name string, opts platform.EmptyOptions) error
}

// ProcessInspector tells a live process from a dead one by its identity.
type ProcessInspector interface {
	Self(ctx context.Context) (platform.ProcessIdentity, error)
	Alive(ctx context.Context, id platform.ProcessIdentity) (bool, error)
}

// RestoreValidator checks host configuration after a restore replays the
// manifest (for example sshd -t, visudo -c or ufw status). A non-nil error
// fails the restore closed with exit 4, leaving the intent unfinished.
type RestoreValidator interface {
	Name() string
	Validate(ctx context.Context) error
}

type validatorFunc struct {
	name string
	fn   func(ctx context.Context) error
}

func (v validatorFunc) Name() string                       { return v.name }
func (v validatorFunc) Validate(ctx context.Context) error { return v.fn(ctx) }

// NewValidator adapts a named function into a RestoreValidator.
func NewValidator(name string, fn func(ctx context.Context) error) RestoreValidator {
	return validatorFunc{name: name, fn: fn}
}

// Defaults for the bounds in Options.
const (
	DefaultGrace               = 10 * time.Second
	DefaultKillWait            = 10 * time.Second
	DefaultClaimTTL            = 5 * time.Minute
	DefaultClaimRenew          = time.Minute
	DefaultLockPoll            = 50 * time.Millisecond
	DefaultCallTimeout         = 10 * time.Second
	DefaultStateRestoreTimeout = 30 * time.Second
)

// Options configure an Engine. JournalDir, an execution lock location,
// Containment and Inspector are required.
type Options struct {
	// JournalDir is this journal's private folder: the record, receipts and
	// backups.
	JournalDir string
	// HostLock is the explicit execution lock file. For a root journal it
	// is the shared host lock.
	HostLock string
	// UnderLock, when set, runs each time the engine has taken the execution
	// lock, before it reads or writes anything else. Its error ends the operation
	// with nothing changed.
	UnderLock func(context.Context) error
	// BeforeChange, when set, runs in every apply, and in every approved undo of an
	// administrator part, after the backup is on disk and before the run is
	// recorded as begun. Its error ends the run with nothing changed. The safety
	// timer starts here, because only now does the run have both a number and a way
	// back. The run then also counts as one with a safety timer: TakeBack can
	// return a file that it was cut off while writing.
	BeforeChange func(context.Context, StartingRun) error
	// Around, when set, carries every approved apply and undo of an administrator
	// part. It runs after the approval is checked and before a lock is taken, and
	// must call change with its context once. The safety timer needs it to know
	// when the change is finished. Closing an interrupted run is not carried.
	Around func(ctx context.Context, change func(context.Context) error) error
	// LockHeld, when set, runs when another process has the execution lock, so
	// this one waits. What this one planned can be out of date after that.
	LockHeld func()
	// Applied, when set, runs after an apply has ended and its receipt is written,
	// while this process still has the execution lock. The apply counts whatever
	// happens here.
	Applied func(contract.RunID)
	// AccountRunDir selects account-setup.lock for user-scoped transactions.
	// Use the same run directory for client and planned work on the account.
	AccountRunDir string
	// Root is the test root: every declared path is resolved under it. Empty
	// means the real filesystem root.
	Root string
	// PublicExportDir is the public export folder holding the exported root
	// baseline receipt (ADR 0005 section 11). Machine-changing root units and
	// macOS packages-user fail closed when PublicExportDir is empty or lacks a
	// verified root baseline receipt.
	PublicExportDir string
	// BaselineRecord is the baseline record of the machine, which only an
	// administrator reads. With it, a unit that needs the root baseline needs the
	// record as well as its receipt: an interrupted baseline can leave the receipt
	// alone. Empty means that only the receipt is looked at.
	BaselineRecord string
	// Scope is the journal's scope; it selects the service manager.
	Scope       contract.Scope
	Containment Containment
	Inspector   ProcessInspector
	// Providers maps each StateProviderName to its StateProvider for
	// pre-apply snapshots, declarative operations (Package, Service,
	// UserGroup) and cross-process recovery restores.
	Providers map[contract.StateProviderName]contract.StateProvider
	// Blocks are the managed blocks that the unit of this journal keeps in the
	// files of a person, by file name. An undo takes such a block out of a file
	// that changed since. Without them it returns only unchanged files.
	Blocks map[string]contract.ManagedBlock
	// Answer is the file with the answer of the unit of this journal, if it has one.
	Answer *AnswerFile
	// Validators run after a restore replays and verifies the manifest
	// (ADR 0005 section 5). Any failure leaves the intent unfinished (exit 4).
	Validators []RestoreValidator
	// Sink receives events. If it also has an Err method that reports a
	// failed write, the step fails closed on that error.
	Sink contract.Sink
	// ToolLog optionally mirrors redacted tool output from the private step log.
	// Tool output never goes through the event sink.
	ToolLog io.Writer
	// LookupEnv reads a declared environment variable; nil is os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// UnitStage optionally resolves the stage for a unit ID when overriding
	// or extending the embedded unit catalog (for example in unit tests).
	UnitStage func(contract.UnitID) contract.Stage
	// CatalogOS is the system whose dependencies of the unit catalog count, as in
	// runtime.GOOS. Empty is this one.
	CatalogOS string
	// Grace is how long a step may run on after a cancel request.
	Grace time.Duration
	// KillWait bounds terminate-then-kill when a containment is emptied.
	KillWait time.Duration
	// ClaimTTL and ClaimRenew are the recovery claim's lifetime and renewal
	// interval.
	ClaimTTL   time.Duration
	ClaimRenew time.Duration
	// LockPoll is how often a blocked lock is retried.
	LockPoll time.Duration
	// CallTimeout bounds each supervisor inspection and signal.
	CallTimeout time.Duration
	// StateRestoreTimeout bounds the provider Restore call SetState runs
	// after a failed Write, under an uncancelled context.
	StateRestoreTimeout time.Duration
	// traceFn, set only by tests in this package, sees every folder entry
	// and folder fsync for the durability model.
	traceFn func(op, dir, name string)
	// failSync, set only by tests in this package, makes the sync of a folder
	// fail.
	failSync func(dir string) error
	// metaOps, set only by tests in this package, overrides OS metadata
	// capture and application (for example to simulate ENOTSUP).
	metaOps metadataOps
	// statCtime, set only by tests in this package, overrides StatCtime
	// (for example to simulate a system that gives no ctime).
	statCtime func(unix.Stat_t) (int64, int64, bool)
	// extraPackageDBPaths, set only by tests in this package, adds real
	// directories whose (dev, ino) identities are treated as package-DB roots.
	extraPackageDBPaths []string
	// maxPackageDBDirs, set only by tests in this package, overrides the
	// startup package-DB walk cap (default maxPackageDBWalkDirs).
	maxPackageDBDirs int
	// openPackageDBDir, set only by tests in this package, overrides
	// platform.OpenDirNoFollow during the startup package-DB walk (for example
	// to inject EMFILE).
	openPackageDBDir func(string) (*os.File, error)
	// isRoot, set only by tests in this package, overrides the effective-root
	// check (default os.Geteuid() == 0) during startup package-DB scanning.
	isRoot func() bool
	// hostPackageDBPrefixes, set only by tests in this package, replaces the
	// host package-DB roots walked when Root is empty, so a test never scans
	// the real /var/lib/apt or /var/lib/dpkg. A non-nil empty slice walks none.
	hostPackageDBPrefixes []string
	// EffectiveUID overrides os.Geteuid() strictly when Root != "" (test-root
	// harnesses in cross-package CLI tests). Setting EffectiveUID with an empty
	// Root is refused with ErrInvalidOptions.
	EffectiveUID func() int
	// afterLstat, set only by tests in this package, runs between lstat and
	// open in backupOne to exercise the TOCTOU window deterministically.
	afterLstat func(path string)
	// Fault is a test callback in faultinject builds. Nil selects the
	// environment-driven hook in those builds.
	Fault FaultFunc
	// clientHome is set by NewClient and resolved under Root, when present.
	clientHome string
}

// Engine runs unit transactions against one journal.
type Engine struct {
	opts            Options
	executionLock   string
	provMu          sync.RWMutex
	pkgDBIDs        map[platform.FileID]string
	clientJournalID platform.FileID
	clientRunDirID  platform.FileID
	emitMu          sync.Mutex
	seqMu           sync.Mutex
	seq             uint64
	// afterApply is the check of CheckAfterApply.
	afterApply func(ctx context.Context, mark StaleUnit, partial bool) bool
}

// sequencedSink is an optional interface implemented by events.Sink so Seq
// assignment happens atomically with registering the event in the sink's
// ordering state before releasing the sink lock for any blocking log write.
type sequencedSink interface {
	DeliverSequenced(ev contract.Event, assign func(*contract.Event)) contract.Event
}

// deliver assigns the next sequence number and delivers ev to e.opts.Sink.
// When e.opts.Sink implements sequencedSink (such as events.Sink), non-progress
// deliveries are serialised under emitMu while progress events enter
// DeliverSequenced without waiting on emitMu so a slow non-progress log write
// never stalls progress delivery (SPC-001 "Events"). For plain contract.Sink
// implementations without DeliverSequenced, every event (including progress)
// assigns Seq and calls Deliver under emitMu so concurrent emitters always
// arrive in strictly increasing Seq order.
func (e *Engine) deliver(ev contract.Event) contract.Event {
	ev = redactEvent(ev)
	assign := func(target *contract.Event) {
		e.seqMu.Lock()
		e.seq++
		target.Seq = e.seq
		e.seqMu.Unlock()
	}
	if ss, ok := e.opts.Sink.(sequencedSink); ok {
		progress := ev.Kind == contract.EventProgress || ev.Kind == contract.EventCoalesced
		if !progress {
			e.emitMu.Lock()
			defer e.emitMu.Unlock()
		}
		return ss.DeliverSequenced(ev, assign)
	}
	e.emitMu.Lock()
	defer e.emitMu.Unlock()
	assign(&ev)
	if e.opts.Sink != nil {
		e.opts.Sink.Deliver(ev)
	}
	return ev
}

func (e *Engine) lookupProvider(name contract.StateProviderName) (contract.StateProvider, bool) {
	e.provMu.RLock()
	defer e.provMu.RUnlock()
	p, ok := e.opts.Providers[name]
	return p, ok
}

// New checks opts and fills in defaults.
func New(opts Options) (*Engine, error) {
	switch {
	case opts.JournalDir == "" || !filepath.IsAbs(opts.JournalDir):
		return nil, fmt.Errorf("%w: JournalDir must be absolute", ErrInvalidOptions)
	case opts.AccountRunDir == "" && !filepath.IsAbs(opts.HostLock):
		return nil, fmt.Errorf("%w: HostLock must be absolute", ErrInvalidOptions)
	case opts.AccountRunDir != "" && (opts.HostLock != "" || opts.Scope != contract.ScopeUser || !filepath.IsAbs(opts.AccountRunDir)):
		return nil, fmt.Errorf("%w: AccountRunDir must be absolute and selects the lock for user scope", ErrInvalidOptions)
	case opts.Root != "" && !filepath.IsAbs(opts.Root):
		return nil, fmt.Errorf("%w: Root must be absolute", ErrInvalidOptions)
	case opts.PublicExportDir != "" && !filepath.IsAbs(opts.PublicExportDir):
		return nil, fmt.Errorf("%w: PublicExportDir must be absolute", ErrInvalidOptions)
	case opts.BaselineRecord != "" && !filepath.IsAbs(opts.BaselineRecord):
		return nil, fmt.Errorf("%w: BaselineRecord must be absolute", ErrInvalidOptions)
	case opts.Containment == nil || opts.Inspector == nil:
		return nil, fmt.Errorf("%w: Containment and Inspector are required", ErrInvalidOptions)
	case !opts.Scope.Valid():
		return nil, fmt.Errorf("%w: scope %q", ErrInvalidOptions, opts.Scope)
	}
	if len(opts.Providers) > 0 {
		copied := make(map[contract.StateProviderName]contract.StateProvider, len(opts.Providers))
		for name, p := range opts.Providers {
			if p == nil || name == "" || p.Name() != name {
				return nil, fmt.Errorf("%w: invalid state provider entry %q", ErrInvalidOptions, name)
			}
			copied[name] = p
		}
		opts.Providers = copied
	}
	if len(opts.Validators) > 0 {
		copied := make([]RestoreValidator, len(opts.Validators))
		for i, v := range opts.Validators {
			if v == nil || v.Name() == "" {
				return nil, fmt.Errorf("%w: validator %d must be non-nil with a name", ErrInvalidOptions, i)
			}
			copied[i] = v
		}
		opts.Validators = copied
	}
	var err error
	if opts.Root != "" {
		if opts.Root, err = canonical(opts.Root); err != nil {
			return nil, err
		}
	}
	if opts.clientHome != "" {
		opts.clientHome = (&Engine{opts: opts}).real(opts.clientHome)
		if err := checkClientHome(opts.clientHome); err != nil {
			return nil, err
		}
	}
	if err := checkExistingAncestors(opts.JournalDir); err != nil {
		return nil, fmt.Errorf("journal folder: %w", err)
	}
	if err := (&Engine{opts: opts}).mkdirAllDurable(opts.JournalDir); err != nil {
		return nil, fmt.Errorf("create journal folder: %w", err)
	}
	if err := platform.CheckPrivateDir(opts.JournalDir); err != nil {
		return nil, fmt.Errorf("journal folder: %w", err)
	}
	// Resolve the configured paths once; every later operation walks these
	// canonical paths without following links.
	if opts.JournalDir, err = canonical(opts.JournalDir); err != nil {
		return nil, err
	}
	var journalID, runDirID platform.FileID
	var executionLock string
	if opts.AccountRunDir != "" {
		runDir, err := prepareAccountRunDir(opts)
		if err != nil {
			return nil, err
		}
		executionLock = filepath.Join(runDir, accountSetupLock)
		if opts.clientHome != "" {
			if runDirID, err = clientPrivateDirID(runDir, opts.clientHome); err != nil {
				return nil, err
			}
		}
	} else {
		lockDir, err := canonical(filepath.Dir(opts.HostLock))
		if err != nil {
			return nil, err
		}
		executionLock = filepath.Join(lockDir, filepath.Base(opts.HostLock))
		if err := platform.CheckTrustedAncestors(lockDir); err != nil {
			return nil, fmt.Errorf("host lock folder: %w", err)
		}
	}
	if opts.clientHome != "" {
		if journalID, err = clientPrivateDirID(opts.JournalDir, opts.clientHome); err != nil {
			return nil, err
		}
	}
	if opts.PublicExportDir != "" {
		if opts.PublicExportDir, err = canonicalPathOrAncestor(opts.PublicExportDir); err != nil {
			return nil, fmt.Errorf("public export folder: %w", err)
		}
	}
	setDefault(&opts.Grace, DefaultGrace)
	setDefault(&opts.KillWait, DefaultKillWait)
	setDefault(&opts.ClaimTTL, DefaultClaimTTL)
	setDefault(&opts.ClaimRenew, DefaultClaimRenew)
	setDefault(&opts.LockPoll, DefaultLockPoll)
	setDefault(&opts.CallTimeout, DefaultCallTimeout)
	setDefault(&opts.StateRestoreTimeout, DefaultStateRestoreTimeout)
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.LookupEnv == nil {
		opts.LookupEnv = os.LookupEnv
	}
	if opts.metaOps == nil {
		opts.metaOps = osMetadataOps{}
	}
	configureFault(&opts)
	if opts.EffectiveUID != nil && opts.Root == "" {
		return nil, fmt.Errorf("%w: EffectiveUID is only allowed with a non-empty test Root", ErrInvalidOptions)
	}
	if opts.isRoot == nil {
		if opts.EffectiveUID != nil {
			euidFn := opts.EffectiveUID
			opts.isRoot = func() bool { return euidFn() == 0 }
		} else {
			opts.isRoot = func() bool { return os.Geteuid() == 0 }
		}
	}
	var walkRoots, statOnlyRoots []string
	if opts.Root == "" {
		hostPrefixes := packageDBPrefixes()
		if opts.hostPackageDBPrefixes != nil {
			hostPrefixes = opts.hostPackageDBPrefixes
		}
		walkRoots = append(hostPrefixes, opts.extraPackageDBPaths...)
	} else {
		for _, pref := range packageDBPrefixes() {
			walkRoots = append(walkRoots, filepath.Join(opts.Root, pref))
		}
		walkRoots = append(walkRoots, opts.extraPackageDBPaths...)
		statOnlyRoots = packageDBPrefixes()
	}
	pkgIDs, err := resolvePackageDBIDs(walkRoots, statOnlyRoots, opts.maxPackageDBDirs, opts.openPackageDBDir, opts.isRoot())
	if err != nil {
		return nil, err
	}
	return &Engine{
		opts: opts, executionLock: executionLock, pkgDBIDs: pkgIDs,
		clientJournalID: journalID, clientRunDirID: runDirID,
	}, nil
}

func (e *Engine) meta() metadataOps {
	if e.opts.metaOps != nil {
		return e.opts.metaOps
	}
	return osMetadataOps{}
}

func setDefault(d *time.Duration, v time.Duration) {
	if *d <= 0 {
		*d = v
	}
}

func (e *Engine) real(path string) string {
	if e.opts.Root == "" {
		return path
	}
	return filepath.Join(e.opts.Root, path)
}

// empty proves a command's containment empty within its bound: wait for
// grace, terminate, kill. A package transaction is only waited for, for the
// grace period plus the kill wait, and never signalled. The whole call has
// a deadline, and each inspection and signal its own.
func (e *Engine) empty(ctx context.Context, name string, sup platform.ProcessIdentity, pkg bool, grace time.Duration) error {
	opts := platform.EmptyOptions{
		Scope: e.opts.Scope, Grace: grace, KillWait: e.opts.KillWait, PackageTransaction: pkg,
		Supervisor: sup, CallTimeout: e.opts.CallTimeout,
	}
	if pkg {
		opts.Grace = e.opts.Grace
	}
	bound := opts.Grace + opts.KillWait + 4*e.opts.CallTimeout
	cctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	if err := e.opts.Containment.Empty(cctx, name, opts); err != nil {
		return fmt.Errorf("empty %s: %w", name, err)
	}
	return nil
}

type droppedWarning struct {
	path  string
	attrs []string
}

// Plan runs u.Plan, inspects existing declared target files (read-only) for
// OS-protected extended attributes that inode replacement cannot preserve (such
// as macOS com.apple.macl), and checks live unit drift through Status. Any
// dropped-attribute loss is appended to Plan.CannotUndo, the canonical RFC 8785
// SHA-256 plan digest is recomputed over the finalised plan (SPC-001 "Plans and
// approvals"), and StepPlan warning events are emitted with a valid non-empty
// RunID before approval. Plan fails closed if u.Status returns an error so a
// caller never approves a plan whose drift could not be inspected.
func (e *Engine) Plan(ctx context.Context, u contract.Unit, in contract.Inputs) (_ contract.Plan, err error) {
	defer redactReturnedError(&err)
	desc, err := u.Describe(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	if desc.Unit != u.ID() {
		return contract.Plan{}, fmt.Errorf("%w: unit %q, description %q", ErrUnitMismatch, u.ID(), desc.Unit)
	}
	if err := e.checkClientDescription(desc); err != nil {
		return contract.Plan{}, err
	}
	p, err := u.Plan(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() {
		return contract.Plan{}, fmt.Errorf("%w: unit %q, plan %q", ErrUnitMismatch, u.ID(), p.Unit)
	}
	runID := contract.RunID(p.ID)
	if runID == "" {
		runID, err = newRunID()
		if err != nil {
			return contract.Plan{}, err
		}
	}
	p, warnings, err := e.finalisePlan(ctx, desc, p)
	if err != nil {
		return contract.Plan{}, err
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0 {
		return p, nil
	}
	status, err := e.Status(ctx, u)
	if err != nil {
		return contract.Plan{}, err
	}
	if e.opts.Sink != nil {
		if len(status.Drift) > 0 {
			_ = e.deliver(contract.Event{
				Time: e.opts.Now().UTC(), RunID: runID, Unit: u.ID(),
				Step: contract.StepPlan, Kind: contract.EventWarning,
				Text: (&DriftError{Unit: u.ID(), Details: status.Drift}).Error(),
			})
		}
		for _, w := range warnings {
			_ = e.deliver(contract.Event{
				Time:  e.opts.Now().UTC(),
				RunID: runID,
				Unit:  u.ID(),
				Step:  contract.StepPlan,
				Kind:  contract.EventWarning,
				Text:  fmt.Sprintf("replacing %s will drop OS-protected extended attribute %s (cannot be re-set)", w.path, strings.Join(w.attrs, ", ")),
				Data: map[contract.DataKey]string{
					contract.DataPath: w.path,
				},
			})
		}
	}
	return p, nil
}

const (
	droppedXattrNoteMid    = ": replacing drops OS-protected extended attribute "
	droppedXattrNoteSuffix = " (cannot be re-set)"
)

func droppedXattrNote(path, attr string) string {
	return path + droppedXattrNoteMid + attr + droppedXattrNoteSuffix
}

func isDroppedXattrNote(note string) bool {
	idx := strings.Index(note, droppedXattrNoteMid)
	return idx > 0 && strings.HasSuffix(note, droppedXattrNoteSuffix) && idx+len(droppedXattrNoteMid) < len(note)-len(droppedXattrNoteSuffix)
}

func extractDroppedXattrNotes(cannotUndo []string) []string {
	var out []string
	for _, note := range cannotUndo {
		if isDroppedXattrNote(note) {
			out = append(out, note)
		}
	}
	return out
}

// mergePlanDroppedNotes restores the engine's plan-time dropped-xattr
// CannotUndo notes in their original order before finalisePlan inspects disk
// for any newly appearing dropped xattrs.
func mergePlanDroppedNotes(cannotUndo, recorded []string) []string {
	if len(recorded) == 0 {
		return cannotUndo
	}
	out := make([]string, 0, len(cannotUndo)+len(recorded))
	for _, note := range cannotUndo {
		if !slices.Contains(recorded, note) {
			out = append(out, note)
		}
	}
	return append(out, recorded...)
}

// hasUnrecordedDroppedXattr reports whether target inspection found any
// OS-protected extended attribute (such as com.apple.macl) that was not
// already recorded in plan-time PlanDroppedNotes.
func hasUnrecordedDroppedXattr(warnings []droppedWarning, recorded []string) bool {
	for _, w := range warnings {
		for _, attr := range w.attrs {
			if !slices.Contains(recorded, droppedXattrNote(w.path, attr)) {
				return true
			}
		}
	}
	return false
}

// finalisePlan annotates p.CannotUndo with any OS-protected extended attributes
// that inode replacement would drop on declared target files and computes the
// canonical RFC 8785 SHA-256 plan digest (SPC-001 "Plans and approvals"). Both
// Engine.Plan and Engine.Resume use finalisePlan so plan digests are compared
// on the exact same canonical basis.
func (e *Engine) finalisePlan(ctx context.Context, desc contract.Description, p contract.Plan) (contract.Plan, []droppedWarning, error) {
	if len(p.CannotUndo) > 0 {
		p.CannotUndo = append([]string(nil), p.CannotUndo...)
	}

	var warnings []droppedWarning
	for _, path := range planTargets(desc, p) {
		if err := ctx.Err(); err != nil {
			return contract.Plan{}, nil, fmt.Errorf("plan %s: %w", desc.Unit, err)
		}
		dropped := e.inspectTargetDroppedXattrs(path)
		if len(dropped) == 0 {
			continue
		}
		for _, attr := range dropped {
			note := droppedXattrNote(path, attr)
			if !slices.Contains(p.CannotUndo, note) {
				p.CannotUndo = append(p.CannotUndo, note)
			}
		}
		warnings = append(warnings, droppedWarning{path: path, attrs: dropped})
	}
	digest, err := planDigest(p)
	if err != nil {
		return contract.Plan{}, nil, fmt.Errorf("plan digest %s: %w", desc.Unit, err)
	}
	p.Digest = digest
	return p, warnings, nil
}

func planTargets(desc contract.Description, p contract.Plan) []string {
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped {
		return nil
	}
	paths := slices.Clone(desc.OwnedPaths)
	for _, ch := range p.Changes {
		if strings.HasPrefix(ch.Target, "/") {
			paths = append(paths, ch.Target)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// planDigest computes the SHA-256 hex digest of p in RFC 8785 canonical JSON
// without the digest field (SPC-001 "Plans and approvals").
func planDigest(p contract.Plan) (contract.Digest, error) {
	changes := p.Changes
	if changes == nil {
		changes = []contract.Change{}
	}
	nonDefaults := p.NonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	blockedBy := p.BlockedBy
	if blockedBy == nil {
		blockedBy = []string{}
	}
	cannotUndo := p.CannotUndo
	if cannotUndo == nil {
		cannotUndo = []string{}
	}
	raw, err := json.Marshal(struct {
		ID           contract.PlanID            `json:"id"`
		Unit         contract.UnitID            `json:"unit"`
		Changes      []contract.Change          `json:"changes"`
		NonDefaults  []contract.ConfigKey       `json:"non_defaults"`
		BlockedBy    []string                   `json:"blocked_by"`
		CannotUndo   []string                   `json:"cannot_undo"`
		Outcome      *contract.Outcome          `json:"outcome"`
		InputHashes  map[string]contract.Digest `json:"input_hashes,omitempty"`
		InputsDigest contract.Digest            `json:"inputs_digest,omitempty"`
	}{
		ID:           p.ID,
		Unit:         p.Unit,
		Changes:      changes,
		NonDefaults:  nonDefaults,
		BlockedBy:    blockedBy,
		CannotUndo:   cannotUndo,
		Outcome:      p.Outcome,
		InputHashes:  p.InputHashes,
		InputsDigest: p.InputsDigest,
	})
	if err != nil {
		return "", fmt.Errorf("marshal plan for digest: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise plan JSON: %w", err)
	}
	sum := sha256.Sum256(canon)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}

// inspectTargetDroppedXattrs inspects an existing regular file at path without
// modifying disk or journal state, returning any non-preservable OS-protected
// extended attributes (such as macOS com.apple.macl) that replacement will drop.
func (e *Engine) inspectTargetDroppedXattrs(path string) []string {
	clean, err := cleanPath(path)
	if err != nil || isPackageDBPath(clean) {
		return nil
	}
	p, err := e.openParent(e.real(clean))
	if err != nil {
		return nil
	}
	defer p.close()
	st, err := p.lstat()
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil
	}
	f, _, err := p.openChecked(st)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	meta, err := e.meta().Read(f)
	if err != nil {
		return nil
	}
	return meta.DroppedXattrs
}

// Apply runs one unit's apply as a transaction: back up every declared path
// and matching state provider, write the intent record, apply, verify, write
// the receipt. A failure restores the backup and writes a failed receipt.
// Apply holds the host lock throughout and the journal lock only while it
// touches the journal.
//
// If ctx ends, the step runs on for the grace period; if it has not finished
// by then, its context is cancelled, the record is left for the next start,
// and Apply returns ErrCancelled. A package-manager transaction is never
// cancelled.
func (e *Engine) Apply(ctx context.Context, u contract.Unit, p contract.Plan) error {
	return e.ApplyWithDrift(ctx, u, p, "")
}

// ApplyWithDrift applies a unit after checking its live drift. When drift is
// reported, re-apply authorises reconciliation, ignore records the finding and
// skips the unit, and adopt returns ErrAdoptPending so the caller can update
// the configuration. When no drift is reported, the unit is applied normally.
// ApplyWithDrift fails closed without mutating host targets or recording an
// intent, receipt, or accepted-drift entry if u.Status returns an error
// (journal folders and orphan backups may already be prepared before the
// drift check).
func (e *Engine) ApplyWithDrift(ctx context.Context, u contract.Unit, p contract.Plan, choice DriftChoice) (err error) {
	defer redactReturnedError(&err)
	if err := validateDriftChoice(choice); err != nil {
		return err
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		return fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	p = e.clientPlan(u.ID(), p)
	if desc.Unit != u.ID() || p.Unit != u.ID() {
		return fmt.Errorf("%w: unit %q, description %q, plan %q", ErrUnitMismatch, u.ID(), desc.Unit, p.Unit)
	}
	if err := e.checkClientDescription(desc); err != nil {
		return err
	}
	if err := e.rootAdmissionError(desc.Scope); err != nil {
		return err
	}
	if err := e.CheckBaselineGate(u.ID(), desc.Scope); err != nil {
		return err
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0 {
		return nil
	}
	return e.apply(ctx, u, desc, p, nil, choice)
}

func (e *Engine) apply(ctx context.Context, u contract.Unit, desc contract.Description, p contract.Plan, approval *rootApproval, choice DriftChoice) error {
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return fmt.Errorf("own identity: %w", err)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return err
	}
	defer l.releaseHost()
	var rec *Record
	if err := l.withJournal(ctx, func() error {
		if rec, err = e.readRecord(); err != nil || rec.unfinished() {
			return err
		}
		if err := e.CheckBaselineGate(u.ID(), desc.Scope); err != nil {
			return err
		}
		if err := e.checkUnmanagedApplyLocked(desc.Unit); err != nil {
			return err
		}
		if err := e.checkStaleBlockersLocked(desc.Unit, desc.DependsOn); err != nil {
			return err
		}
		if approval != nil {
			staged, err := e.readRootBundle(p.Digest)
			if err != nil {
				return err
			}
			p, err = e.checkRootInputs(ctx, u, desc, p, staged, approval)
			if err != nil {
				return err
			}
			desc, err = u.Describe(ctx)
			if err != nil {
				return fmt.Errorf("describe %s after preconditions: %w", u.ID(), err)
			}
			if desc.Unit != u.ID() || desc.Scope != contract.ScopeRoot {
				return ErrRootInputsChanged
			}
		}
		if err := e.prepareJournal(); err != nil {
			return err
		}
		return e.removeOrphanBackups(rec)
	}); err != nil {
		return err
	}
	if rec.unfinished() {
		return e.blockedBy(ctx, rec)
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0 {
		return nil
	}
	apply, err := e.driftDecision(ctx, u, choice)
	if err != nil || !apply {
		return err
	}
	return e.runApply(ctx, l, self, u, desc, p, approval)
}

func (e *Engine) revertRoot(ctx context.Context, u RootRevertUnit, desc contract.Description, p contract.Plan, approval *rootApproval) error {
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return fmt.Errorf("own identity: %w", err)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return err
	}
	defer l.releaseHost()
	var rec *Record
	var targetReceipt contract.Receipt
	if err := l.withJournal(ctx, func() error {
		if rec, err = e.readRecord(); err != nil || rec.unfinished() {
			return err
		}
		staged, err := e.readRootBundle(p.Digest)
		if err != nil {
			return err
		}
		p, targetReceipt, err = e.checkRootRevertInputs(ctx, u, desc, p, staged, approval, false, nil)
		if err != nil {
			return err
		}
		desc, err = u.Describe(ctx)
		if err != nil {
			return fmt.Errorf("describe %s after revert preconditions: %w", u.ID(), err)
		}
		if desc.Unit != u.ID() || desc.Scope != contract.ScopeRoot {
			return ErrRootInputsChanged
		}
		if err := e.prepareJournal(); err != nil {
			return err
		}
		return e.removeOrphanBackups(rec)
	}); err != nil {
		return err
	}
	if rec.unfinished() {
		return e.blockedBy(ctx, rec)
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0 {
		return nil
	}
	return e.runRevert(ctx, l, self, u, desc, p, targetReceipt, approval)
}

// runRevert executes an approved root revert as a resumable journaled
// transaction. The caller holds the host lock. An interrupted revert stays in
// StatusReverting and resumes toward its target; it never reapplies.
func (e *Engine) runRevert(
	ctx context.Context,
	l *locks,
	self platform.ProcessIdentity,
	u contract.Unit,
	desc contract.Description,
	p contract.Plan,
	targetReceipt contract.Receipt,
	approval *rootApproval,
) error {
	runID, err := newRunID()
	if err != nil {
		return err
	}
	rec := &Record{
		Op: OpRevert, Status: StatusReverting, RunID: runID, Unit: desc.Unit,
		PlanID: p.ID, PlanDigest: p.Digest, PlanDigestKind: PlanDigestCanonical,
		Scope: e.opts.Scope, Executor: self,
		RootApproval: approval,
	}
	return e.executeRevert(ctx, l, self, rec, u, desc, p, targetReceipt, approval, true)
}

func (e *Engine) executeRevert(
	ctx context.Context,
	l *locks,
	self platform.ProcessIdentity,
	rec *Record,
	u contract.Unit,
	desc contract.Description,
	p contract.Plan,
	targetReceipt contract.Receipt,
	approval *rootApproval,
	writeApproval bool,
) error {
	bk := context.WithoutCancel(ctx)
	var stagedFiles map[string][]byte
	if p.StagedInputs != nil {
		stagedFiles = p.StagedInputs.Files
	}
	m, err := e.prepareRevertManifest(rec.RunID, desc, stagedFiles)
	if err != nil {
		return err
	}
	if hook := e.opts.BeforeChange; hook != nil {
		if err := hook(ctx, StartingRun{RunID: rec.RunID, Unit: desc.Unit, Executor: self}); err != nil {
			return fmt.Errorf("revert %s: nothing was changed: %w", u.ID(), err)
		}
	}
	rec.Op = OpRevert
	rec.Status = StatusReverting
	rec.Executor = self
	rec.Command = nil
	if err := l.withJournal(bk, func() error {
		if writeApproval && approval != nil {
			if err := e.writeRootApproval(rec.RunID, approval); err != nil {
				return err
			}
		}
		return e.writeRecord(rec)
	}); err != nil {
		return err
	}
	e.fault(PointIntent)

	t := newTx(e, l, rec, desc, m)
	t.staged = true
	if e.opts.BeforeChange != nil {
		if t.after, err = e.readAfter(m); err != nil {
			return err
		}
	}
	step, stop := e.withGrace(ctx)
	defer stop()
	stepErr := e.withRetriedStepLog(rec.RunID, contract.StepRevert, func(log io.Writer) error {
		t.log = log
		revertCtx := platform.WithCommandRunner(step, t.containedRunner(false))
		err := u.Revert(revertCtx, t, targetReceipt)
		e.fault(PointApplied)
		if err != nil {
			return fmt.Errorf("unit revert step: %w", err)
		}
		return nil
	})
	if errors.Is(stepErr, ErrEmptinessUnknown) {
		return fmt.Errorf("revert %s: %w", u.ID(), stepErr)
	}
	if stepErr != nil && errors.Is(context.Cause(step), ErrCancelled) {
		return fmt.Errorf("%w: revert run %s stopped after the grace period: %w", ErrCancelled, rec.RunID, stepErr)
	}
	if err := errors.Join(stepErr, t.sinkErr()); err != nil {
		// Leave the journal in StatusReverting so Resume finishes the revert
		// without ever reapplying (SPC-001 lines 192-199).
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if err := e.writeReceipt(contract.Receipt{
		RunID: rec.RunID, Unit: desc.Unit, PlanDigest: p.Digest, Changes: t.Changes(),
		Time: e.opts.Now().UTC(), Outcome: contract.OutcomeVerified,
	}); err != nil {
		return e.notRecorded(rec, err)
	}
	e.fault(PointReceipt)
	if err := l.withJournal(bk, func() error {
		if err := e.recordRootUnitRevertedLocked(rec); err != nil {
			return err
		}
		rec.Status = StatusIdle
		rec.Claim = nil
		return e.writeRecord(rec)
	}); err != nil {
		return e.notRecorded(rec, err)
	}
	e.fault(PointIdle)
	return nil
}

// Revert undoes one receipt of a unit as a transaction: it takes the host and
// journal locks, refuses while recovery is pending, backs up the declared
// paths and state providers, writes a RestoreOnly revert intent, runs u.Revert
// and writes a verified revert receipt. A failure after preflight restores the
// state before the revert and writes a failed receipt, or leaves the record
// StatusRestoring (exit 4) if that restore fails.
//
// RevertUnit and RevertTo instead replay the apply's own backup and resume
// toward their target.
func (e *Engine) Revert(ctx context.Context, u contract.Unit, r contract.Receipt) (err error) {
	defer redactReturnedError(&err)
	desc, err := u.Describe(ctx)
	if err != nil {
		return fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	if desc.Unit != u.ID() || (r.Unit != "" && r.Unit != u.ID()) {
		return fmt.Errorf("%w: unit %q, description %q, receipt %q", ErrUnitMismatch, u.ID(), desc.Unit, r.Unit)
	}
	if err := e.rootAdmissionError(desc.Scope); err != nil {
		return err
	}
	if err := e.checkClientDescription(desc); err != nil {
		return err
	}
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return fmt.Errorf("own identity: %w", err)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return err
	}
	defer l.releaseHost()
	var rec *Record
	if err := l.withJournal(ctx, func() error {
		if rec, err = e.readRecord(); err != nil || rec.unfinished() {
			return err
		}
		if err := e.prepareJournal(); err != nil {
			return err
		}
		return e.removeOrphanBackups(rec)
	}); err != nil {
		return err
	}
	if rec.unfinished() {
		return e.blockedBy(ctx, rec)
	}
	if len(r.Changes) == 0 {
		return nil
	}
	if err := platform.ValidateRunID(r.RunID); err != nil {
		return fmt.Errorf("%w: revert %s: %w", ErrInvalidOptions, u.ID(), err)
	}
	return e.runReceiptRevert(ctx, l, self, u, desc, r)
}

func (e *Engine) runReceiptRevert(ctx context.Context, l *locks, self platform.ProcessIdentity, u contract.Unit, desc contract.Description, r contract.Receipt) error {
	bk := context.WithoutCancel(ctx)
	id, err := newRunID()
	if err != nil {
		return err
	}
	runID := revertRunIDPrefix + id
	rec := &Record{
		Op: OpRevert, Status: StatusApplying, RunID: runID, Unit: desc.Unit, Scope: e.opts.Scope,
		Executor: self, Client: e.isClient(), Step: contract.StepRevert,
		RestoreOnly: true, RevertedRun: r.RunID,
	}
	if !rec.Client {
		rec.PlanDigest = r.PlanDigest
	}
	m, err := e.backup(bk, runID, desc)
	if err != nil {
		return e.failStep(rec, contract.StepBackup, err, false)
	}
	e.emitBackupWarnings(runID, desc.Unit, m)
	if err := l.withJournal(bk, func() error { return e.writeRecord(rec) }); err != nil {
		return e.failStep(rec, contract.StepIntent, err, true)
	}
	e.fault(PointIntent)

	t := newTx(e, l, rec, desc, m)
	step, stop := e.withGrace(ctx)
	defer stop()
	preflight := false
	stepErr := e.withStepLog(runID, contract.StepRevert, func(log io.Writer) error {
		t.log = log
		err := u.Revert(step, t, r)
		preflight = errors.Is(err, contract.ErrApplyPreflight)
		e.fault(PointApplied)
		return errors.Join(err, t.sinkErr())
	})
	if stepErr != nil {
		stepErr = fmt.Errorf("revert %s: %w", u.ID(), stepErr)
		if errors.Is(context.Cause(step), ErrCancelled) && !errors.Is(stepErr, ErrEmptinessUnknown) {
			stepErr = fmt.Errorf("%w: run %s stopped after the grace period: %w", ErrCancelled, runID, stepErr)
		}
		if preflight && rec.CmdSeq == 0 && len(t.Changes()) == 0 &&
			!errors.Is(stepErr, ErrEmptinessUnknown) && !errors.Is(stepErr, ErrCancelled) {
			return e.closePreflight(bk, l, rec, stepErr)
		}
		return e.failRun(bk, l, rec, m, t.after, stepErr)
	}
	if err := e.writeReceipt(contract.Receipt{
		RunID: runID, Unit: desc.Unit, PlanDigest: rec.PlanDigest, Changes: t.Changes(),
		Time: e.opts.Now().UTC(), Outcome: contract.OutcomeVerified,
	}); err != nil {
		return e.failStep(rec, contract.StepReceipt, e.notRecorded(rec, err), true)
	}
	e.fault(PointReceipt)
	if err := l.withJournal(bk, func() error {
		if err := e.recordReceiptRevertedLocked(rec); err != nil {
			return err
		}
		rec.Status = StatusIdle
		return e.writeRecord(rec)
	}); err != nil {
		return e.failStep(rec, contract.StepReceipt, e.notRecorded(rec, err), true)
	}
	e.fault(PointIdle)
	return nil
}

// notRecorded reports work of a run that is done and could not be noted. The run
// stays open.
func (e *Engine) notRecorded(rec *Record, err error) error {
	return fmt.Errorf("%w: run %s is still open, because its work could not be noted: %w", ErrJournalWrite, rec.RunID, err)
}

// closePreflight closes a run that its unit refused before it changed
// anything: there is nothing to restore.
func (e *Engine) closePreflight(ctx context.Context, l *locks, rec *Record, cause error) error {
	logErr, recordErr := e.recordFailure(rec, rec.Step, cause, true)
	rec.Status = StatusIdle
	recErr := l.withJournal(ctx, func() error { return e.writeRecord(rec) })
	rcptErr := e.writeReceipt(contract.Receipt{
		RunID: rec.RunID, Unit: rec.Unit, PlanDigest: rec.PlanDigest,
		Time: e.opts.Now().UTC(), Outcome: contract.OutcomeFailed,
	})
	return errors.Join(cause, logErr, recordErr, recErr, rcptErr)
}

func (e *Engine) prepareRevertManifest(runID contract.RunID, desc contract.Description, stagedFiles map[string][]byte) (*Manifest, error) {
	dir := e.backupDir(runID)
	if err := e.mkdirDurable(dir); err != nil {
		return nil, err
	}
	m := &Manifest{Version: manifestVersion, RunID: runID, Unit: desc.Unit}
	seen := make(map[string]bool, len(desc.OwnedPaths))
	for _, raw := range desc.OwnedPaths {
		norm := filepath.Clean(raw)
		if seen[norm] {
			continue
		}
		seen[norm] = true
		en := ManifestEntry{Path: norm, Kind: KindFile}
		if data, ok := stagedFiles[norm]; ok {
			en.Digest = digest(data)
		}
		m.Entries = append(m.Entries, en)
	}
	if e.opts.BeforeChange != nil {
		if err := e.prepareGuardedRevert(m, desc); err != nil {
			return nil, err
		}
	}
	if err := e.writeJSON(filepath.Join(dir, manifestFile), m); err != nil {
		return nil, err
	}
	return m, nil
}

// prepareGuardedRevert writes the record of changes of an undo with a safety
// timer, before its manifest, as backup does for an apply. It names the runs that
// the undo returns, because they count again when it is taken back.
func (e *Engine) prepareGuardedRevert(m *Manifest, desc contract.Description) error {
	if len(m.Entries) > 0 {
		// The undo of a file keeps no copy of what is there now.
		return fmt.Errorf("%w: a take-back cannot return the file %s after an undo", ErrUndoNotAvailable, m.Entries[0].Path)
	}
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	after := e.newAfter(m)
	after.rec.DependsOn, after.rec.Guarded = desc.DependsOn, true
	if en := idx.find(m.Unit); en != nil {
		after.rec.Undoes = slices.Clone(en.Receipts)
	}
	return after.write(after.rec)
}

// blockedBy says why an unfinished record blocks a new apply.
func (e *Engine) blockedBy(ctx context.Context, rec *Record) error {
	alive, err := e.opts.Inspector.Alive(ctx, rec.Executor)
	if err != nil {
		return fmt.Errorf("%w: cannot inspect executor of run %s: %w", ErrActiveExecutor, rec.RunID, err)
	}
	if alive {
		return fmt.Errorf("%w: run %s", ErrActiveExecutor, rec.RunID)
	}
	return fmt.Errorf("%w: run %s is %s", ErrRecoveryPending, rec.RunID, rec.Status)
}

// runApply is the transaction. The caller holds the host lock.
func (e *Engine) runApply(ctx context.Context, l *locks, self platform.ProcessIdentity, u contract.Unit, desc contract.Description, p contract.Plan, approval *rootApproval) error {
	// Durable bookkeeping runs on even after a cancel request; only the
	// unit's step is cancelled, and only at the end of the grace period.
	bk := context.WithoutCancel(ctx)
	runID, err := newRunID()
	if err != nil {
		return err
	}
	rec := &Record{
		Status: StatusApplying, RunID: runID, Unit: desc.Unit, Scope: e.opts.Scope,
		Executor: self, Client: e.isClient(), Step: contract.StepApply,
		PlanDroppedNotes: extractDroppedXattrNotes(p.CannotUndo), RootApproval: approval,
	}
	if !rec.Client {
		rec.PlanID, rec.PlanDigest = p.ID, p.Digest
		rec.PlanDigestKind = PlanDigestVerbatim
		if approval != nil {
			rec.PlanDigestKind = PlanDigestCanonical
		} else if canon, derr := planDigest(p); derr == nil && p.Digest == canon {
			rec.PlanDigestKind = PlanDigestCanonical
		}
	}
	m, err := e.backup(bk, runID, desc)
	if err != nil {
		return e.failStep(rec, contract.StepBackup, err, false)
	}
	e.emitBackupWarnings(runID, desc.Unit, m)
	if hook := e.opts.BeforeChange; hook != nil {
		for _, st := range m.States {
			// TakeBack returns settings one key at a time.
			if p, ok := e.lookupProvider(st.Provider); !ok || !e.byKey(p, true) {
				err := fmt.Errorf("%w: a take-back cannot return the settings of %q", ErrUndoNotAvailable, st.Provider)
				return e.failStep(rec, contract.StepBackup, fmt.Errorf("nothing was changed: %w", err), false)
			}
		}
		if err := hook(ctx, StartingRun{RunID: runID, Unit: desc.Unit, Executor: self}); err != nil {
			return e.failStep(rec, contract.StepBackup, fmt.Errorf("nothing was changed: %w", err), false)
		}
	}
	if err := l.withJournal(bk, func() error {
		if approval != nil {
			if err := e.writeRootApproval(runID, approval); err != nil {
				return err
			}
		}
		return e.writeRecord(rec)
	}); err != nil {
		return e.failStep(rec, contract.StepIntent, err, true)
	}
	e.fault(PointIntent)

	t := newTx(e, l, rec, desc, m)
	t.after.rec.Guarded = e.opts.BeforeChange != nil // as backup wrote it
	step, stop := e.withGrace(ctx)
	defer stop()
	preflight, receiptOutcome, stepErr := e.step(step, t, u, p)
	if stepErr != nil {
		if errors.Is(context.Cause(step), ErrCancelled) && !errors.Is(stepErr, ErrEmptinessUnknown) {
			stepErr = fmt.Errorf("%w: run %s stopped after the grace period: %w", ErrCancelled, runID, stepErr)
		}
		if preflight && rec.CmdSeq == 0 && len(t.Changes()) == 0 &&
			!errors.Is(stepErr, ErrEmptinessUnknown) && !errors.Is(stepErr, ErrCancelled) {
			return e.closePreflight(bk, l, rec, stepErr)
		}
		return e.failRun(bk, l, rec, m, t.after, stepErr)
	}
	if err := e.advanceStep(bk, l, rec, contract.StepReceipt); err != nil {
		return e.failRun(bk, l, rec, m, t.after, err)
	}
	if err := e.writeReceipt(contract.Receipt{
		RunID: runID, Unit: desc.Unit, PlanDigest: rec.PlanDigest, Changes: t.Changes(),
		Time: e.opts.Now().UTC(), Outcome: receiptOutcome,
	}); err != nil {
		// The receipt rename may already have happened. Resume checks it
		// before deciding whether to restore.
		return e.failStep(rec, contract.StepReceipt, e.notRecorded(rec, err), true)
	}
	e.fault(PointReceipt)
	if err := l.withJournal(bk, func() error {
		// A deferred run made its kit-side changes too, so the index lists it
		// and a revert to a restore point can undo it.
		if err := e.recordAppliedUnitLocked(desc, runID); err != nil {
			return err
		}
		if receiptOutcome == contract.OutcomeDeferred {
			if err := e.recordRunHandover(runID, contract.HandoverOpen, desc.Unit, rec.PlanDigest, reasonHandoverPending); err != nil {
				return err
			}
		}
		rec.Status = StatusIdle
		return e.writeRecord(rec)
	}); err != nil {
		if receiptOutcome == contract.OutcomeDeferred {
			err = fmt.Errorf("%w: %s (cannot record hand-over: %w)", ErrHandoverPending, u.ID(), err)
		} else {
			err = e.notRecorded(rec, err)
		}
		return e.failStep(rec, contract.StepReceipt, err, true)
	}
	e.fault(PointIdle)
	if receiptOutcome == contract.OutcomeDeferred {
		return fmt.Errorf("%w: %s hand-over awaits operator action and verification", ErrHandoverPending, u.ID())
	}
	if err := e.checkOwnMark(ctx, l, desc.Unit, t.partial); err != nil {
		return err
	}
	if e.opts.Applied != nil {
		e.opts.Applied(runID)
	}
	return nil
}

// step runs the unit's Apply and Verify under their own private logs. The
// outcome is deferred only when the plan itself was: the kit-side work is done
// and a person's hand-over is still open.
func (e *Engine) step(ctx context.Context, t *tx, u contract.Unit, p contract.Plan) (preflight bool, outcome contract.Outcome, err error) {
	outcome = contract.OutcomeVerified
	if err := e.withStepLog(t.rec.RunID, contract.StepApply, func(log io.Writer) error {
		t.log = log
		err := u.Apply(ctx, t, p)
		preflight = errors.Is(err, contract.ErrApplyPreflight)
		e.fault(PointApplied)
		// A unit error must never hide a containment or a log failure.
		return errors.Join(err, t.sinkErr())
	}); err != nil {
		return preflight, "", fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := e.advanceStep(context.WithoutCancel(ctx), t.l, t.rec, contract.StepVerify); err != nil {
		return false, "", err
	}
	err = e.withStepLog(t.rec.RunID, contract.StepVerify, func(log io.Writer) error {
		t.log = log
		runner := t.containedRunner(false)
		runner.lock = &t.opMu
		res, err := u.Verify(platform.WithCommandRunner(ctx, runner), p)
		t.partial = isPartial(res)
		e.fault(PointVerified)
		switch {
		case err != nil || res.Outcome == contract.OutcomeVerified:
		case res.Outcome == contract.OutcomeDeferred && p.Outcome != nil && *p.Outcome == contract.OutcomeDeferred:
			outcome = contract.OutcomeDeferred
		default:
			err = fmt.Errorf("%w: %s reported %q", ErrVerifyFailed, u.ID(), res.Outcome)
		}
		if err = errors.Join(err, t.sinkErr()); err != nil {
			return fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		return nil
	})
	if err != nil {
		return false, "", err
	}
	return false, outcome, nil
}

func (e *Engine) advanceStep(ctx context.Context, l *locks, rec *Record, step contract.StepID) error {
	rec.Step = step
	return l.withJournal(ctx, func() error { return e.writeRecord(rec) })
}

// failRun records the problem before restoring. Diagnostic failures are
// joined to the returned error and never prevent restoring the host.
func (e *Engine) failRun(ctx context.Context, l *locks, rec *Record, m *Manifest, after *afterLog, cause error) error {
	logErr, recordErr := e.recordFailure(rec, rec.Step, cause, true)
	err := errors.Join(cause, logErr, recordErr)
	if errors.Is(cause, ErrEmptinessUnknown) || errors.Is(cause, ErrCancelled) {
		return err
	}
	left, restoreLogErr, restoreErr := e.restoreRun(ctx, l, rec, m, after, StatusIdle)
	err = errors.Join(err, restoreLogErr, e.keptAfterRestore(after))
	if restoreErr != nil {
		return errors.Join(err, e.failStep(rec, contract.StepRevert, restoreErr, true))
	}
	if leftErr := left.orNil(); leftErr != nil {
		// Not ErrApplyFailed: its text says that the run was restored. The
		// failure record keeps the names after the command has ended.
		return errors.Join(err, e.failStep(rec, contract.StepRevert, leftErr, true))
	}
	return fmt.Errorf("%w: %w", ErrApplyFailed, err)
}

// emitBackupWarnings surfaces non-preservable OS-protected attributes (such as
// macOS com.apple.macl) detected on declared targets before apply begins,
// sharing the engine's monotonic sequence counter with Plan and tx.Emit so
// events.Sink never drops overlapping events.
func (e *Engine) emitBackupWarnings(runID contract.RunID, unit contract.UnitID, m *Manifest) {
	if e.opts.Sink == nil || m == nil {
		return
	}
	for _, en := range m.Entries {
		if len(en.DroppedXattrs) == 0 {
			continue
		}
		_ = e.deliver(contract.Event{
			Time:  e.opts.Now().UTC(),
			RunID: runID,
			Unit:  unit,
			Step:  contract.StepBackup,
			Kind:  contract.EventWarning,
			Text:  fmt.Sprintf("replacing %s will drop OS-protected extended attribute %s (cannot be re-set)", en.Path, strings.Join(en.DroppedXattrs, ", ")),
			Data: map[contract.DataKey]string{
				contract.DataPath: en.Path,
			},
		})
	}
}

// restoreRun marks the record restoring, restores and validates the manifest,
// writes a failed receipt for the run and moves the record to next. Any
// revert-log failure is returned in logErr without obscuring whether the
// restore itself succeeded.
//
// When the restore left files alone, the record is closed whatever next is. A
// later start is then neither blocked by these files nor does it restore or
// reapply over them. The caller reports left. after is as for restore.
func (e *Engine) restoreRun(ctx context.Context, l *locks, rec *Record, m *Manifest, after *afterLog, next Status) (left *FilesLeftError, logErr, err error) {
	rec.Status, rec.Step = StatusRestoring, contract.StepRevert
	if err := l.withJournal(ctx, func() error { return e.writeRecord(rec) }); err != nil {
		return nil, nil, fmt.Errorf("%w: nothing was put back: %w", ErrRestoreFailed, err)
	}
	notClosed := func(err error) error {
		return fmt.Errorf("%w: the files are put back, but the run could not be closed: %w", ErrRestoreFailed, err)
	}
	e.fault(PointRestoreStart)
	var output io.Writer
	f, openErr := e.openStepLog(rec.RunID, rec.Step, true)
	if openErr == nil {
		diagnostics := &recoveryLog{dst: f}
		output = diagnostics
		defer func() {
			if closeErr := errors.Join(diagnostics.err, f.Sync(), f.Close()); closeErr != nil {
				logErr = fmt.Errorf("%w: %w", ErrToolLog, closeErr)
			}
		}()
	} else {
		logErr = fmt.Errorf("%w: %w", ErrToolLog, openErr)
	}
	left, err = e.restore(ctx, l, rec, m, after, output)
	left.forScope(e.opts.Scope)
	if err != nil {
		return left, logErr, err
	}
	if err := e.writeReceipt(contract.Receipt{
		RunID: rec.RunID, Unit: rec.Unit, PlanDigest: rec.PlanDigest,
		Time: e.opts.Now().UTC(), Outcome: contract.OutcomeFailed,
	}); err != nil {
		return left, logErr, notClosed(err)
	}
	e.fault(PointRestored)
	if left.orNil() != nil {
		next = StatusIdle
	}
	rec.Status = next
	if err := l.withJournal(ctx, func() error {
		if err := e.markDependantsStaleLocked(rec.Unit, rec.RunID, staleReasonRestore); err != nil {
			return err
		}
		return e.writeRecord(rec)
	}); err != nil {
		return left, logErr, notClosed(err)
	}
	return left, logErr, nil
}

// withGrace returns the step's context. It ignores ctx's end until the
// grace period after it has passed, then is cancelled with ErrCancelled.
func (e *Engine) withGrace(ctx context.Context) (context.Context, func()) {
	step, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		t := time.NewTimer(e.opts.Grace)
		defer t.Stop()
		select {
		case <-t.C:
			cancel(ErrCancelled)
		case <-step.Done():
		}
	})
	return step, func() {
		stop()
		cancel(nil)
	}
}

func newRunID() (contract.RunID, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("random run ID: %w", err)
	}
	return contract.RunID("r" + hex.EncodeToString(b[:])), nil
}
