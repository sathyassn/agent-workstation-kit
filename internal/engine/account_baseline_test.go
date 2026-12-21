package engine_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// ownedPathsUnit is a no-op unit that declares the given owned paths.
type ownedPathsUnit struct {
	noopScopedUnit
	owned []string
}

func (u ownedPathsUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: u.id, Scope: u.scope, OwnedPaths: u.owned}, nil
}

// freshAccountEngine returns an engine for an account that has no baseline
// and no public export, as a first CLI run sees it.
func freshAccountEngine(t *testing.T, w *world, now time.Time) *engine.Engine {
	t.Helper()
	e, _ := w.engine(t, func(o *engine.Options) {
		o.JournalDir = filepath.Join(w.dir, "account-journal")
		o.PublicExportDir = ""
		o.Now = func() time.Time { return now }
	})
	return e
}

func TestRecordAccountBaselineAdmitsFreshUserApply(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t)
	captured := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	e := freshAccountEngine(t, w, captured)

	present := "/etc/wskit-test/present.conf"
	if err := os.WriteFile(filepath.Join(w.root, present), []byte("person setting\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	link := "/etc/wskit-test/link.conf"
	if err := os.Symlink("present.conf", filepath.Join(w.root, link)); err != nil {
		t.Fatal(err)
	}
	absent := "/etc/wskit-test/absent.conf"
	u := ownedPathsUnit{
		noopScopedUnit: noopScopedUnit{id: contract.UnitShell, scope: contract.ScopeUser},
		owned:          []string{present, link, absent},
	}
	p, err := e.Plan(ctx, u, contract.Inputs{})
	if err != nil {
		t.Fatal(err)
	}

	// Without the account baseline the gate refuses the first apply.
	if err := e.Apply(ctx, u, p); !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("Apply before RecordAccountBaseline = %v, want ErrBaselineRequired", err)
	}

	if err := e.RecordAccountBaseline(ctx, u); err != nil {
		t.Fatalf("RecordAccountBaseline: %v", err)
	}
	rec, err := e.ReadAccountBaselineRecord()
	if err != nil || rec == nil {
		t.Fatalf("ReadAccountBaselineRecord = %+v, %v", rec, err)
	}
	if rec.Label != contract.BaselineLabelPreKit || rec.Scope != contract.ScopeUser || !rec.CapturedAt.Equal(captured) {
		t.Fatalf("record label/scope/time = %q/%q/%v, want pre-kit/user/%v", rec.Label, rec.Scope, rec.CapturedAt, captured)
	}
	sum := sha256.Sum256([]byte("person setting\n"))
	fi, err := os.Lstat(filepath.Join(w.root, present))
	if err != nil {
		t.Fatal(err)
	}
	owner, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("stat of %s has no owner information", present)
	}
	want := []contract.FileEntry{
		{Path: link, Kind: contract.StateFileSymlink, Link: "present.conf"},
		{
			Path: present, Kind: contract.StateFileRegular, Mode: 0o400,
			UID: int(owner.Uid), GID: int(owner.Gid), Digest: contract.Digest(hex.EncodeToString(sum[:])),
		},
	}
	if len(rec.State.Files) != len(want) {
		t.Fatalf("captured files = %+v, want %+v", rec.State.Files, want)
	}
	for i := range want {
		got := rec.State.Files[i]
		if got.Path != want[i].Path || got.Kind != want[i].Kind || got.Link != want[i].Link ||
			got.Mode != want[i].Mode || got.UID != want[i].UID || got.GID != want[i].GID ||
			got.Digest != want[i].Digest {
			t.Fatalf("captured file %d = %+v, want %+v", i, got, want[i])
		}
	}

	// The engine refuses link targets on apply, so the follow-up apply
	// declares the regular and absent paths only.
	applied := ownedPathsUnit{noopScopedUnit: u.noopScopedUnit, owned: []string{present, absent}}
	ap, err := e.Plan(ctx, applied, contract.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Apply(ctx, applied, ap); err != nil {
		t.Fatalf("Apply after RecordAccountBaseline: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(w.root, present)) //nolint:gosec // fixture under the test directory
	if err != nil || string(data) != "person setting\n" {
		t.Fatalf("recording the baseline changed a declared file: %q, %v", data, err)
	}
}

func TestRecordAccountBaselineNeverReplacesARecord(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t)
	e := freshAccountEngine(t, w, time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC))
	u := ownedPathsUnit{noopScopedUnit: noopScopedUnit{id: contract.UnitShell, scope: contract.ScopeUser}}
	if err := e.RecordAccountBaseline(ctx, u); err != nil {
		t.Fatal(err)
	}
	path := e.AccountBaselinePath()
	first, err := os.ReadFile(path) //nolint:gosec // fixture under the test directory
	if err != nil {
		t.Fatal(err)
	}

	later := freshAccountEngine(t, w, time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC))
	if err := later.RecordAccountBaseline(ctx, u); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(path) //nolint:gosec // fixture under the test directory
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("second RecordAccountBaseline rewrote the record (err %v)", err)
	}

	// A corrupt record is refused and left as it is.
	corrupt := []byte("{\"version\": 1}\n")
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := later.RecordAccountBaseline(ctx, u); !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("RecordAccountBaseline over a corrupt record = %v, want ErrBaselineRequired", err)
	}
	after, err := os.ReadFile(path) //nolint:gosec // fixture under the test directory
	if err != nil || !bytes.Equal(after, corrupt) {
		t.Fatalf("corrupt record was replaced (err %v)", err)
	}
}

func TestRecordAccountBaselineLabelsAsFoundAfterKitReceipts(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t)
	journal := filepath.Join(w.dir, "account-journal")
	u := ownedPathsUnit{noopScopedUnit: noopScopedUnit{id: contract.UnitShell, scope: contract.ScopeUser}}

	// An earlier run, admitted by the public receipt, left a receipt.
	admitted, _ := w.engine(t, func(o *engine.Options) { o.JournalDir = journal })
	p, err := admitted.Plan(ctx, u, contract.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := admitted.Apply(ctx, u, p); err != nil {
		t.Fatalf("admitted Apply: %v", err)
	}

	e := freshAccountEngine(t, w, time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC))
	if err := e.RecordAccountBaseline(ctx, u); err != nil {
		t.Fatal(err)
	}
	rec, err := e.ReadAccountBaselineRecord()
	if err != nil || rec == nil {
		t.Fatalf("ReadAccountBaselineRecord = %+v, %v", rec, err)
	}
	if rec.Label != contract.BaselineLabelAsFound || len(rec.AsFoundReasons) == 0 {
		t.Fatalf("record label = %q reasons %v, want as-found with a reason", rec.Label, rec.AsFoundReasons)
	}
}

func TestRecordAccountBaselineLeavesOtherScopesAlone(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t)
	e := freshAccountEngine(t, w, time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC))
	for _, u := range []contract.Unit{
		noopScopedUnit{id: contract.UnitPackages, scope: contract.ScopeRoot},
		noopScopedUnit{id: contract.UnitPackagesUser, scope: contract.ScopeUser},
		noopScopedUnit{id: contract.UnitAuditAgent, scope: contract.ScopeUser},
	} {
		if err := e.RecordAccountBaseline(ctx, u); err != nil {
			t.Fatalf("RecordAccountBaseline(%s) = %v", u.ID(), err)
		}
	}
	if _, err := os.Stat(e.AccountBaselinePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a unit that needs no account baseline recorded one (stat err %v)", err)
	}
}

func TestRecordAccountBaselineRunsAdmissionFirst(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t)
	// A root-scoped engine refuses a user-scope apply at admission, so it
	// must not record an account baseline either.
	e, _ := w.engine(t, func(o *engine.Options) {
		o.Scope = contract.ScopeRoot
		o.JournalDir = filepath.Join(w.dir, "account-journal")
		o.PublicExportDir = ""
	})
	u := ownedPathsUnit{noopScopedUnit: noopScopedUnit{id: contract.UnitShell, scope: contract.ScopeUser}}
	p, err := e.Plan(ctx, u, contract.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	applyErr := e.Apply(ctx, u, p)
	if !errors.Is(applyErr, engine.ErrRootApprovalRequired) {
		t.Fatalf("Apply on a root-scoped engine = %v, want ErrRootApprovalRequired", applyErr)
	}
	if err := e.RecordAccountBaseline(ctx, u); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("RecordAccountBaseline on a root-scoped engine = %v, want ErrRootApprovalRequired", err)
	}
	if _, err := os.Lstat(e.AccountBaselinePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused run recorded an account baseline (stat err %v)", err)
	}
}

func TestRecordAccountBaselineRefusesALinkAtTheRecordPath(t *testing.T) {
	ctx := t.Context()
	w := newWorld(t)
	e := freshAccountEngine(t, w, time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC))
	u := ownedPathsUnit{noopScopedUnit: noopScopedUnit{id: contract.UnitShell, scope: contract.ScopeUser}}
	path := e.AccountBaselinePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(w.dir, "elsewhere", "baseline.json")
	if err := os.Symlink(missing, path); err != nil {
		t.Fatal(err)
	}

	if _, err := e.ReadAccountBaselineRecord(); !errors.Is(err, engine.ErrCorruptRecord) {
		t.Fatalf("ReadAccountBaselineRecord with a dangling link = %v, want ErrCorruptRecord", err)
	}
	if err := e.RecordAccountBaseline(ctx, u); !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("RecordAccountBaseline with a dangling link = %v, want ErrBaselineRequired", err)
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link at the record path was replaced (mode %v, err %v)", fi, err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a record was written through the link (stat err %v)", err)
	}
}
