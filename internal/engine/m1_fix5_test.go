package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

type m1RenameCrashUnit struct {
	target      string
	untouchedB  string
	untouchedC  string
	beforeBytes []byte
	afterBytes  []byte
}

func (u m1RenameCrashUnit) ID() contract.UnitID { return contract.UnitShell }
func (u m1RenameCrashUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       contract.UnitShell,
		Scope:      contract.ScopeUser,
		OwnedPaths: []string{u.target, u.untouchedB, u.untouchedC},
	}, nil
}
func (u m1RenameCrashUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "plan-m1-rename", Unit: contract.UnitShell}, nil
}
func (u m1RenameCrashUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	ftx := tx.(contract.FileTx)
	var beforeDigest contract.Digest
	if u.beforeBytes != nil {
		beforeDigest = digest(u.beforeBytes)
	}
	return ftx.ReplaceFile(ctx, u.target, beforeDigest, u.afterBytes)
}
func (m1RenameCrashUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: contract.UnitShell, Outcome: contract.OutcomeVerified}, nil
}
func (m1RenameCrashUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }
func (m1RenameCrashUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: contract.UnitShell}, nil
}

func TestFix5_M1_CrashAtTargetPointAtomicRenamedProtectsSubsequentEdits(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		initialContent []byte // nil means absent before transaction
		editAfterCrash bool
	}{
		{name: "replace existing file crashes at PointAtomicRenamed then operator edits", initialContent: []byte("orig-a\n"), editAfterCrash: true},
		{name: "replace existing file crashes at PointAtomicRenamed with no edit restores cleanly", initialContent: []byte("orig-a\n"), editAfterCrash: false},
		{name: "create absent file crashes at PointAtomicRenamed then operator edits", initialContent: nil, editAfterCrash: true},
		{name: "create absent file crashes at PointAtomicRenamed with no edit removes cleanly", initialContent: nil, editAfterCrash: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test dir
				t.Fatal(err)
			}
			fsRoot := filepath.Join(tmp, "rootfs")
			if err := os.MkdirAll(filepath.Join(fsRoot, "etc"), 0o755); err != nil { //nolint:gosec // test fixture
				t.Fatal(err)
			}
			targetHost := filepath.Join(fsRoot, "etc/a.conf")
			if tc.initialContent != nil {
				if err := os.WriteFile(targetHost, tc.initialContent, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/b.conf"), []byte("orig-b\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			table := platformtest.NewProcessTable("boot-m1-renamed")
			deadExec := table.Spawn()
			var crashedAtTargetRename bool
			engCrash, err := New(Options{
				Root:        fsRoot,
				JournalDir:  filepath.Join(tmp, "journal"),
				HostLock:    filepath.Join(tmp, "host.lock"),
				Scope:       contract.ScopeUser,
				Containment: platformtest.NewContainment(table),
				Inspector:   table.Inspector(deadExec),
				Fault: func(pt Point) {
					if pt == PointAtomicRenamed {
						if cur, rerr := os.ReadFile(targetHost); rerr == nil && string(cur) == "new-a\n" { //nolint:gosec // test fixture
							crashedAtTargetRename = true
							panic("simulated crash at target PointAtomicRenamed")
						}
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			u := m1RenameCrashUnit{
				target:      "/etc/a.conf",
				untouchedB:  "/etc/b.conf",
				untouchedC:  "/etc/c.conf",
				beforeBytes: tc.initialContent,
				afterBytes:  []byte("new-a\n"),
			}
			func() {
				defer func() { _ = recover() }()
				_ = engCrash.Apply(t.Context(), u, contract.Plan{ID: "plan-m1-rename", Unit: contract.UnitShell})
			}()
			if !crashedAtTargetRename {
				t.Fatal("expected simulated crash at target PointAtomicRenamed")
			}
			table.Kill(deadExec)

			// Concurrent edit to untouched b.conf and newly created c.conf.
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/b.conf"), []byte("late-b\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/c.conf"), []byte("late-c\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.editAfterCrash {
				if err := os.WriteFile(targetHost, []byte("operator-edit-after-rename\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			engResume, err := New(Options{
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

			_, resumeErr := engResume.Resume(t.Context(), nil, ResumeOptions{RestoreOnly: true})
			if tc.editAfterCrash {
				if !errors.Is(resumeErr, ErrRestoreFailed) || ExitCode(resumeErr) != contract.ExitRecoveryBlocks {
					t.Fatalf("M1 PointAtomicRenamed + subsequent edit: Resume err=%v (exit %d), want ErrRestoreFailed (exit 4)", resumeErr, ExitCode(resumeErr))
				}
				gotA, rerr := os.ReadFile(targetHost) //nolint:gosec // test fixture
				if rerr != nil || string(gotA) != "operator-edit-after-rename\n" {
					t.Fatalf("M1 PointAtomicRenamed: subsequent edit clobbered: got=%q err=%v", string(gotA), rerr)
				}
			} else {
				if resumeErr != nil {
					t.Fatalf("M1 PointAtomicRenamed clean resume failed: %v", resumeErr)
				}
				gotA, rerr := os.ReadFile(targetHost) //nolint:gosec // test fixture
				if tc.initialContent == nil {
					if !errors.Is(rerr, fs.ErrNotExist) {
						t.Fatalf("M1 PointAtomicRenamed clean resume: expected absent file removed, got=%q err=%v", string(gotA), rerr)
					}
				} else if rerr != nil || string(gotA) != string(tc.initialContent) {
					t.Fatalf("M1 PointAtomicRenamed clean resume: got=%q err=%v, want %q", string(gotA), rerr, string(tc.initialContent))
				}
			}
			gotB, _ := os.ReadFile(filepath.Join(fsRoot, "etc/b.conf")) //nolint:gosec // test fixture
			if string(gotB) != "late-b\n" {
				t.Fatalf("M1 PointAtomicRenamed: untouched b.conf clobbered: got %q", string(gotB))
			}
			gotC, rerr := os.ReadFile(filepath.Join(fsRoot, "etc/c.conf")) //nolint:gosec // test fixture
			if errors.Is(rerr, fs.ErrNotExist) || string(gotC) != "late-c\n" {
				t.Fatalf("M1 PointAtomicRenamed: untouched c.conf clobbered: got=%q err=%v", string(gotC), rerr)
			}
		})
	}
}

type m1FailedCommandUnit struct {
	fileA string
	fileB string
	fileC string
}

func (u m1FailedCommandUnit) ID() contract.UnitID { return contract.UnitShell }
func (u m1FailedCommandUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       contract.UnitShell,
		Scope:      contract.ScopeUser,
		OwnedPaths: []string{u.fileA, u.fileB, u.fileC},
	}, nil
}
func (u m1FailedCommandUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "plan-m1-cmdfail", Unit: contract.UnitShell}, nil
}
func (u m1FailedCommandUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	ftx := tx.(contract.FileTx)
	if err := ftx.ReplaceFile(ctx, u.fileA, digest([]byte("orig-a\n")), []byte("new-a\n")); err != nil {
		return err
	}
	// Deliberately NOT NoFileMutation: ordinary command whose launch/execution fails.
	_, err := tx.Run(ctx, contract.Command{Argv: []string{"/usr/bin/false"}})
	return err
}
func (m1FailedCommandUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: contract.UnitShell, Outcome: contract.OutcomeVerified}, nil
}
func (m1FailedCommandUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }
func (m1FailedCommandUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: contract.UnitShell}, nil
}

type failingNameContainment struct {
	*platformtest.Containment
	nameErr error
}

func (f failingNameContainment) NameFor(id contract.RunID, seq int) (string, error) {
	if f.nameErr != nil {
		return "", f.nameErr
	}
	return f.Containment.NameFor(id, seq)
}

func TestFix5_M1_FailedCommandLaunchRestoresRestrictRestoreFilter(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		nameErr    error
		runErr     error
		wantFilter bool
	}{
		{name: "failed launch via Containment.Run restores filter", runErr: errors.New("simulated exec failure"), wantFilter: true},
		{name: "failed pre-launch via NameFor restores filter", nameErr: errors.New("simulated name error"), wantFilter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test dir
				t.Fatal(err)
			}
			fsRoot := filepath.Join(tmp, "rootfs")
			if err := os.MkdirAll(filepath.Join(fsRoot, "etc"), 0o755); err != nil { //nolint:gosec // test fixture
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/a.conf"), []byte("orig-a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/b.conf"), []byte("orig-b\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			table := platformtest.NewProcessTable("boot-m1-cmdfail")
			baseCont := platformtest.NewContainment(table)
			if tc.runErr != nil {
				baseCont.SetRun(func(_ context.Context, _ platform.LaunchSpec) (contract.CommandResult, error) {
					return contract.CommandResult{ExitCode: 1}, tc.runErr
				})
			}
			cont := failingNameContainment{Containment: baseCont, nameErr: tc.nameErr}

			// Mutate untouched b.conf and create untouched c.conf right before tx.Run fails
			// (using PointAtomicRenamed after a.conf is written, simulating a concurrent edit).
			var injectedConcurrent bool
			eng, err := New(Options{
				Root:        fsRoot,
				JournalDir:  filepath.Join(tmp, "journal"),
				HostLock:    filepath.Join(tmp, "host.lock"),
				Scope:       contract.ScopeUser,
				Containment: cont,
				Inspector:   table.Inspector(table.Spawn()),
				Fault: func(pt Point) {
					if !injectedConcurrent && pt == PointAtomicRenamed {
						if cur, rerr := os.ReadFile(filepath.Join(fsRoot, "etc/a.conf")); rerr == nil && string(cur) == "new-a\n" { //nolint:gosec // test fixture
							injectedConcurrent = true
							_ = os.WriteFile(filepath.Join(fsRoot, "etc/b.conf"), []byte("concurrent-untouched-b\n"), 0o600)
							_ = os.WriteFile(filepath.Join(fsRoot, "etc/c.conf"), []byte("concurrent-untouched-c\n"), 0o600)
						}
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			u := m1FailedCommandUnit{fileA: "/etc/a.conf", fileB: "/etc/b.conf", fileC: "/etc/c.conf"}
			applyErr := eng.Apply(t.Context(), u, contract.Plan{ID: "plan-m1-cmdfail", Unit: contract.UnitShell})
			if applyErr == nil {
				t.Fatal("expected Apply to fail on command error")
			}

			// Touched fileA MUST be restored back to orig-a.
			gotA, rerr := os.ReadFile(filepath.Join(fsRoot, "etc/a.conf")) //nolint:gosec // test fixture
			if rerr != nil || string(gotA) != "orig-a\n" {
				t.Fatalf("M1: touched a.conf = %q (err=%v), want orig-a restored", string(gotA), rerr)
			}
			// Untouched fileB and fileC MUST keep their concurrent edits instead of being clobbered!
			gotB, rerr := os.ReadFile(filepath.Join(fsRoot, "etc/b.conf")) //nolint:gosec // test fixture
			if rerr != nil || string(gotB) != "concurrent-untouched-b\n" {
				t.Fatalf("M1: untouched b.conf clobbered after failed command launch: got=%q err=%v", string(gotB), rerr)
			}
			gotC, rerr := os.ReadFile(filepath.Join(fsRoot, "etc/c.conf")) //nolint:gosec // test fixture
			if errors.Is(rerr, fs.ErrNotExist) || string(gotC) != "concurrent-untouched-c\n" {
				t.Fatalf("M1: untouched c.conf clobbered after failed command launch: got=%q err=%v", string(gotC), rerr)
			}
		})
	}
}
