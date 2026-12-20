package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

type m1MissingParentRaceUnit struct {
	fileA, fileD string
	fsRoot       string
	eng          *Engine
}

func (m1MissingParentRaceUnit) ID() contract.UnitID { return contract.UnitShell }

func (u m1MissingParentRaceUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       contract.UnitShell,
		Scope:      contract.ScopeUser,
		OwnedPaths: []string{u.fileA, u.fileD},
	}, nil
}

func (m1MissingParentRaceUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "plan-m1-win1", Unit: contract.UnitShell}, nil
}

func (u m1MissingParentRaceUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	ftx := tx.(contract.GuardedCreateTx)
	if err := ftx.ReplaceFileWithMode(ctx, u.fileA, digest([]byte("orig-a\n")), []byte("new-a\n"), contract.FileCreateMode{FilePerm: 0o644, DirPerm: 0o755}); err != nil {
		return err
	}
	// Inject a competing file creation immediately after the missing parent dir is created,
	// before ReplaceFileWithMode inspects the newly visible target.
	parentDir := filepath.Dir(filepath.Join(u.fsRoot, u.fileD))
	targetHost := filepath.Join(u.fsRoot, u.fileD)
	u.eng.opts.traceFn = func(op, dir, name string) {
		if op == traceEntry && filepath.Join(dir, name) == parentDir {
			_ = os.WriteFile(targetHost, []byte("competing-created\n"), 0o600)
		}
	}
	defer func() { u.eng.opts.traceFn = nil }()
	return ftx.ReplaceFileWithMode(ctx, u.fileD, "", []byte("new-d\n"), contract.FileCreateMode{FilePerm: 0o644, DirPerm: 0o755})
}

func (m1MissingParentRaceUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: contract.UnitShell, Outcome: contract.OutcomeVerified}, nil
}

func (m1MissingParentRaceUnit) Revert(context.Context, contract.Tx, contract.Receipt) error {
	return nil
}

func (m1MissingParentRaceUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: contract.UnitShell}, nil
}

func TestFix3_M1_Window1_MissingParentCompetingCreationNotUnlinkedOnRollback(t *testing.T) {
	t.Parallel()

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private engine dir
		t.Fatal(err)
	}
	fsRoot := filepath.Join(tmp, "rootfs")
	if err := os.MkdirAll(filepath.Join(fsRoot, "etc"), 0o755); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fsRoot, "etc", "a.conf"), []byte("orig-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	table := platformtest.NewProcessTable("boot-m1-win1")
	eng, err := New(Options{
		Root:        fsRoot,
		JournalDir:  filepath.Join(tmp, "journal"),
		HostLock:    filepath.Join(tmp, "host.lock"),
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(table),
		Inspector:   table.Inspector(table.Spawn()),
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	u := m1MissingParentRaceUnit{
		fileA:  "/etc/a.conf",
		fileD:  "/etc/newsub/d.conf",
		fsRoot: fsRoot,
		eng:    eng,
	}
	err = eng.Apply(t.Context(), u, contract.Plan{ID: "plan-m1-win1", Unit: contract.UnitShell})
	if !errors.Is(err, ErrApplyFailed) || !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("M1 window 1: Apply err = %v, want ErrApplyFailed wrapping ErrTargetChanged", err)
	}

	gotA, err := os.ReadFile(filepath.Join(fsRoot, "etc", "a.conf")) //nolint:gosec // test fixture
	if err != nil || string(gotA) != "orig-a\n" {
		t.Fatalf("M1 window 1: fileA = %q err=%v, want orig-a rolled back", string(gotA), err)
	}
	gotD, err := os.ReadFile(filepath.Join(fsRoot, "etc", "newsub", "d.conf")) //nolint:gosec // test fixture
	if errors.Is(err, fs.ErrNotExist) || string(gotD) != "competing-created\n" {
		t.Fatalf("M1 window 1: competing creation at fileD was unlinked or altered: got=%q err=%v", string(gotD), err)
	}
}

type m1PostReloadUnit struct {
	fileA, fileB, fileC string
	fsRoot              string
	mutateTouched       bool
}

func (m1PostReloadUnit) ID() contract.UnitID { return contract.UnitShell }

func (u m1PostReloadUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       contract.UnitShell,
		Scope:      contract.ScopeUser,
		OwnedPaths: []string{u.fileA, u.fileB, u.fileC},
	}, nil
}

func (m1PostReloadUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "plan-m1-win2", Unit: contract.UnitShell}, nil
}

func (u m1PostReloadUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	ftx := tx.(contract.FileTx)
	if err := ftx.ReplaceFile(ctx, u.fileA, digest([]byte("orig-a\n")), []byte("new-a\n")); err != nil {
		return err
	}
	if _, err := tx.Run(ctx, contract.Command{Argv: []string{"/usr/bin/true"}}); err != nil {
		return err
	}
	// Late competing edits arriving after reload (CmdSeq > 0), before Verify fails.
	if err := os.WriteFile(filepath.Join(u.fsRoot, u.fileB), []byte("late-b-after-reload\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(u.fsRoot, u.fileC), []byte("late-c-after-reload\n"), 0o600); err != nil {
		return err
	}
	if u.mutateTouched {
		if err := os.WriteFile(filepath.Join(u.fsRoot, u.fileA), []byte("competing-edit-on-a\n"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (m1PostReloadUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{
		Unit:    contract.UnitShell,
		Outcome: contract.OutcomeFailed,
		Checks:  []contract.CheckResult{{Name: "post-reload", OK: false, Detail: "simulated verify fail"}},
	}, nil
}

func (m1PostReloadUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }
func (m1PostReloadUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: contract.UnitShell}, nil
}

func TestFix3_M1_Window2_PostReloadRollbackTracksMutationsAndStopsOnConflictingEdits(t *testing.T) {
	t.Parallel()

	t.Run("preserves untouched late edits after reload", func(t *testing.T) {
		t.Parallel()
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private engine dir
			t.Fatal(err)
		}
		fsRoot := filepath.Join(tmp, "rootfs")
		if err := os.MkdirAll(filepath.Join(fsRoot, "etc"), 0o755); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fsRoot, "etc", "a.conf"), []byte("orig-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fsRoot, "etc", "b.conf"), []byte("orig-b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		table := platformtest.NewProcessTable("boot-m1-win2a")
		eng, err := New(Options{
			Root:        fsRoot,
			JournalDir:  filepath.Join(tmp, "journal"),
			HostLock:    filepath.Join(tmp, "host.lock"),
			Scope:       contract.ScopeUser,
			Containment: platformtest.NewContainment(table),
			Inspector:   table.Inspector(table.Spawn()),
		})
		if err != nil {
			t.Fatal(err)
		}
		u := m1PostReloadUnit{fileA: "/etc/a.conf", fileB: "/etc/b.conf", fileC: "/etc/c.conf", fsRoot: fsRoot}
		err = eng.Apply(t.Context(), u, contract.Plan{ID: "plan-m1-win2", Unit: contract.UnitShell})
		if !errors.Is(err, ErrVerifyFailed) {
			t.Fatalf("Apply err = %v, want ErrVerifyFailed", err)
		}
		gotA, _ := os.ReadFile(filepath.Join(fsRoot, "etc", "a.conf")) //nolint:gosec // test fixture
		if string(gotA) != "orig-a\n" {
			t.Fatalf("M1 window 2: touched fileA = %q, want orig-a rolled back", string(gotA))
		}
		gotB, _ := os.ReadFile(filepath.Join(fsRoot, "etc", "b.conf")) //nolint:gosec // test fixture
		if string(gotB) != "late-b-after-reload\n" {
			t.Fatalf("M1 window 2: untouched fileB overwritten after reload: got %q", string(gotB))
		}
		gotC, err := os.ReadFile(filepath.Join(fsRoot, "etc", "c.conf")) //nolint:gosec // test fixture
		if errors.Is(err, fs.ErrNotExist) || string(gotC) != "late-c-after-reload\n" {
			t.Fatalf("M1 window 2: untouched fileC unlinked/altered after reload: got=%q err=%v", string(gotC), err)
		}
	})

	t.Run("stops on conflicting edit to touched file without clobbering it", func(t *testing.T) {
		t.Parallel()
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private engine dir
			t.Fatal(err)
		}
		fsRoot := filepath.Join(tmp, "rootfs")
		if err := os.MkdirAll(filepath.Join(fsRoot, "etc"), 0o755); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fsRoot, "etc", "a.conf"), []byte("orig-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fsRoot, "etc", "b.conf"), []byte("orig-b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		table := platformtest.NewProcessTable("boot-m1-win2b")
		eng, err := New(Options{
			Root:        fsRoot,
			JournalDir:  filepath.Join(tmp, "journal"),
			HostLock:    filepath.Join(tmp, "host.lock"),
			Scope:       contract.ScopeUser,
			Containment: platformtest.NewContainment(table),
			Inspector:   table.Inspector(table.Spawn()),
		})
		if err != nil {
			t.Fatal(err)
		}
		u := m1PostReloadUnit{fileA: "/etc/a.conf", fileB: "/etc/b.conf", fileC: "/etc/c.conf", fsRoot: fsRoot, mutateTouched: true}
		err = eng.Apply(t.Context(), u, contract.Plan{ID: "plan-m1-win2", Unit: contract.UnitShell})
		if !errors.Is(err, ErrRestoreFailed) || ExitCode(err) != contract.ExitRecoveryBlocks {
			t.Fatalf("M1 window 2b: Apply err = %v (exit %d), want ErrRestoreFailed (exit 4)", err, ExitCode(err))
		}
		gotA, _ := os.ReadFile(filepath.Join(fsRoot, "etc", "a.conf")) //nolint:gosec // test fixture
		if string(gotA) != "competing-edit-on-a\n" {
			t.Fatalf("M1 window 2b: conflicting edit on touched fileA was overwritten: got %q", string(gotA))
		}
	})
}
