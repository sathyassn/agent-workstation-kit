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

type preLaunchHookContainment struct {
	*platformtest.Containment
	onNameFor func() error
	onPreGate func() error
	onEmpty   func() error
}

func (c preLaunchHookContainment) NameFor(id contract.RunID, seq int) (string, error) {
	if c.onNameFor != nil {
		if err := c.onNameFor(); err != nil {
			return "", err
		}
	}
	return c.Containment.NameFor(id, seq)
}

func (c preLaunchHookContainment) Run(ctx context.Context, spec platform.LaunchSpec, onSupervisor func(platform.LaunchAck) error) (contract.CommandResult, error) {
	if c.onPreGate != nil {
		return contract.CommandResult{}, c.onPreGate()
	}
	return c.Containment.Run(ctx, spec, onSupervisor)
}

func (c preLaunchHookContainment) Empty(ctx context.Context, name string, opts platform.EmptyOptions) error {
	if c.onEmpty != nil {
		if err := c.onEmpty(); err != nil {
			return err
		}
	}
	return c.Containment.Empty(ctx, name, opts)
}

func TestFix6_M1_PreLaunchErrorDoesNotAttributeConcurrentEdits(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                string
		editInNameFor       bool
		editInPreGateRun    bool
		editInStartedRun    bool
		failGateDirSyncOnce bool
		failEmptyCount      int
		wantBContent        string
		wantCExists         bool
		wantCContent        string
	}{
		{
			name:          "concurrent edit inside failing NameFor is not attributed to command",
			editInNameFor: true,
			wantBContent:  "operator-edit-during-namefor\n",
			wantCExists:   true,
			wantCContent:  "operator-created-during-namefor\n",
		},
		{
			name:             "concurrent edit inside pre-gate Containment.Run error is not attributed to command",
			editInPreGateRun: true,
			wantBContent:     "operator-edit-during-pregate\n",
			wantCExists:      true,
			wantCContent:     "operator-created-during-pregate\n",
		},
		{
			name:             "pre-gate Containment.Run error with failing Empty preserves restricted restore scope on restore-only resume",
			editInPreGateRun: true,
			failEmptyCount:   2,
			wantBContent:     "operator-edit-during-pregate\n",
			wantCExists:      true,
			wantCContent:     "operator-created-during-pregate\n",
		},
		{
			name:                "one-shot directory sync failure after gate rename with failing Empty preserves restricted restore scope on restore-only resume",
			failGateDirSyncOnce: true,
			failEmptyCount:      2,
			wantBContent:        "operator-edit-during-gate-sync\n",
			wantCExists:         true,
			wantCContent:        "operator-created-during-gate-sync\n",
		},
		{
			name:             "mutation by started command after gate opens is attributed and rolled back",
			editInStartedRun: true,
			wantBContent:     "orig-b\n",
			wantCExists:      false,
		},
		{
			name:             "started command with failing Empty still rolls back full manifest on restore-only resume",
			editInStartedRun: true,
			failEmptyCount:   1,
			wantBContent:     "orig-b\n",
			wantCExists:      false,
		},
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
			fileAHost := filepath.Join(fsRoot, "etc/a.conf")
			fileBHost := filepath.Join(fsRoot, "etc/b.conf")
			fileCHost := filepath.Join(fsRoot, "etc/c.conf")
			if err := os.WriteFile(fileAHost, []byte("orig-a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fileBHost, []byte("orig-b\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			table := platformtest.NewProcessTable("boot-m1-fix6")
			baseCont := platformtest.NewContainment(table)
			var emptyCalls int
			cont := preLaunchHookContainment{Containment: baseCont}
			if tc.failEmptyCount > 0 {
				cont.onEmpty = func() error {
					emptyCalls++
					if emptyCalls <= tc.failEmptyCount {
						return platform.ErrSupervisorState
					}
					return nil
				}
			}

			var toolRan bool
			switch {
			case tc.editInNameFor:
				cont.onNameFor = func() error {
					if err := os.WriteFile(fileBHost, []byte("operator-edit-during-namefor\n"), 0o600); err != nil {
						return err
					}
					if err := os.WriteFile(fileCHost, []byte("operator-created-during-namefor\n"), 0o600); err != nil {
						return err
					}
					return errors.New("simulated pre-launch NameFor error")
				}
			case tc.editInPreGateRun:
				cont.onPreGate = func() error {
					if err := os.WriteFile(fileBHost, []byte("operator-edit-during-pregate\n"), 0o600); err != nil {
						return err
					}
					if err := os.WriteFile(fileCHost, []byte("operator-created-during-pregate\n"), 0o600); err != nil {
						return err
					}
					return platform.ErrNoUserManager
				}
			case tc.failGateDirSyncOnce:
				baseCont.SetRun(func(_ context.Context, _ platform.LaunchSpec) (contract.CommandResult, error) {
					toolRan = true
					return contract.CommandResult{ExitCode: 0}, nil
				})
			case tc.editInStartedRun:
				baseCont.SetRun(func(_ context.Context, _ platform.LaunchSpec) (contract.CommandResult, error) {
					toolRan = true
					if err := os.WriteFile(fileBHost, []byte("command-wrote-b\n"), 0o600); err != nil {
						return contract.CommandResult{ExitCode: 1}, err
					}
					if err := os.WriteFile(fileCHost, []byte("command-created-c\n"), 0o600); err != nil {
						return contract.CommandResult{ExitCode: 1}, err
					}
					return contract.CommandResult{ExitCode: 1}, errors.New("simulated post-start command failure")
				})
			}

			journalDir := filepath.Join(tmp, "journal")
			errGateDirSync := errors.New("simulated post-rename journal dir sync failure")
			var injectedGateDirSync bool
			var syncDirHook func(dir, name string) error
			if tc.failGateDirSyncOnce {
				syncDirHook = func(dir, name string) error {
					if injectedGateDirSync || dir != journalDir || name != recordFile {
						return nil
					}
					var visible Record
					found, rerr := readJSON(filepath.Join(journalDir, recordFile), &visible)
					if rerr != nil || !found {
						return nil
					}
					if visible.Command == nil || !visible.Command.Supervisor.Valid() || visible.RestrictRestore {
						return nil
					}
					injectedGateDirSync = true
					if err := os.WriteFile(fileBHost, []byte("operator-edit-during-gate-sync\n"), 0o600); err != nil {
						return err
					}
					if err := os.WriteFile(fileCHost, []byte("operator-created-during-gate-sync\n"), 0o600); err != nil {
						return err
					}
					return errGateDirSync
				}
			}

			applyExec := table.Spawn()
			eng, err := New(Options{
				Root:        fsRoot,
				JournalDir:  journalDir,
				HostLock:    filepath.Join(tmp, "host.lock"),
				Scope:       contract.ScopeUser,
				Containment: cont,
				Inspector:   table.Inspector(applyExec),
				syncDirFn:   syncDirHook,
			})
			if err != nil {
				t.Fatal(err)
			}

			u := m1FailedCommandUnit{fileA: "/etc/a.conf", fileB: "/etc/b.conf", fileC: "/etc/c.conf"}
			applyErr := eng.Apply(t.Context(), u, contract.Plan{ID: "plan-m1-fix6", Unit: contract.UnitShell})
			if applyErr == nil {
				t.Fatal("expected Apply to fail on command error")
			}
			if tc.failGateDirSyncOnce {
				if !injectedGateDirSync {
					t.Fatal("expected one-shot post-rename gate directory sync failure to trigger")
				}
				if toolRan {
					t.Fatal("tool ran despite gate persistence failure")
				}
				if !errors.Is(applyErr, errGateDirSync) {
					t.Fatalf("Apply err = %v, want wrapped gate dir sync error %v", applyErr, errGateDirSync)
				}
				rec, rerr := eng.readRecord()
				if rerr != nil || rec == nil {
					t.Fatalf("read journal record after gate sync failure: rec=%v err=%v", rec, rerr)
				}
				if !rec.RestrictRestore {
					t.Fatalf("journal RestrictRestore = false after gate sync failure, want true")
				}
				if rec.Command == nil || rec.Command.Finished || !rec.Command.Supervisor.Valid() {
					t.Fatalf("journal Command = %+v, want unfinished command with supervisor", rec.Command)
				}
			}

			if tc.failEmptyCount > 0 {
				if !errors.Is(applyErr, ErrEmptinessUnknown) || ExitCode(applyErr) != contract.ExitRecoveryBlocks {
					t.Fatalf("Apply err = %v (exit %d), want ErrEmptinessUnknown (exit 4)", applyErr, ExitCode(applyErr))
				}
				if emptyCalls != 1 {
					t.Fatalf("Empty calls during Apply = %d, want 1", emptyCalls)
				}
				gotA, rerr := os.ReadFile(fileAHost) //nolint:gosec // test fixture
				if rerr != nil || string(gotA) != "new-a\n" {
					t.Fatalf("Apply restored a.conf before emptiness was proven: got=%q err=%v", string(gotA), rerr)
				}

				table.Kill(applyExec)
				engResume, err := New(Options{
					Root:        fsRoot,
					JournalDir:  filepath.Join(tmp, "journal"),
					HostLock:    filepath.Join(tmp, "host.lock"),
					Scope:       contract.ScopeUser,
					Containment: cont,
					Inspector:   table.Inspector(table.Spawn()),
				})
				if err != nil {
					t.Fatal(err)
				}

				// While Empty still fails, Resume must preserve the emptiness gate and block recovery.
				for attempt := 2; attempt <= tc.failEmptyCount; attempt++ {
					_, blockedErr := engResume.Resume(t.Context(), nil, ResumeOptions{RestoreOnly: true})
					if !errors.Is(blockedErr, ErrEmptinessUnknown) || ExitCode(blockedErr) != contract.ExitRecoveryBlocks {
						t.Fatalf("blocked Resume attempt %d err = %v (exit %d), want ErrEmptinessUnknown (exit 4)", attempt, blockedErr, ExitCode(blockedErr))
					}
					if emptyCalls != attempt {
						t.Fatalf("Empty calls after blocked Resume attempt %d = %d, want %d", attempt, emptyCalls, attempt)
					}
					gotA, rerr := os.ReadFile(fileAHost) //nolint:gosec // test fixture
					if rerr != nil || string(gotA) != "new-a\n" {
						t.Fatalf("blocked Resume restored a.conf before emptiness was proven: got=%q err=%v", string(gotA), rerr)
					}
				}

				// Once Empty succeeds, restore-only Resume runs the emptiness check and rolls back.
				res, resumeErr := engResume.Resume(t.Context(), nil, ResumeOptions{RestoreOnly: true})
				if resumeErr != nil {
					t.Fatalf("restore-only Resume failed: %v", resumeErr)
				}
				if res.Action != ResumeRestored {
					t.Fatalf("restore-only Resume action = %q, want %q", res.Action, ResumeRestored)
				}
				if emptyCalls != tc.failEmptyCount+1 {
					t.Fatalf("Empty calls after succeeding Resume = %d, want %d", emptyCalls, tc.failEmptyCount+1)
				}
			}

			gotA, rerr := os.ReadFile(fileAHost) //nolint:gosec // test fixture
			if rerr != nil || string(gotA) != "orig-a\n" {
				t.Fatalf("M1: touched a.conf = %q (err=%v), want orig-a restored", string(gotA), rerr)
			}
			gotB, rerr := os.ReadFile(fileBHost) //nolint:gosec // test fixture
			if rerr != nil || string(gotB) != tc.wantBContent {
				t.Fatalf("M1: b.conf = %q (err=%v), want %q", string(gotB), rerr, tc.wantBContent)
			}
			gotC, rerr := os.ReadFile(fileCHost) //nolint:gosec // test fixture
			if tc.wantCExists {
				if rerr != nil || string(gotC) != tc.wantCContent {
					t.Fatalf("M1: c.conf = %q (err=%v), want %q", string(gotC), rerr, tc.wantCContent)
				}
			} else if !errors.Is(rerr, fs.ErrNotExist) {
				t.Fatalf("M1: expected command-created c.conf removed on rollback, got=%q err=%v", string(gotC), rerr)
			}
		})
	}
}

func TestFix6_H5_ReadRootPlanInputsValidatesStagedContextDigest(t *testing.T) {
	t.Parallel()

	e, _, p := rootTestEngine(t)
	bundle, err := e.readRootBundle(p.Digest)
	if err != nil {
		t.Fatalf("read initial valid bundle: %v", err)
	}
	if bundle.Context.Inputs.Config == nil {
		bundle.Context.Inputs.Config = map[contract.ConfigKey]string{}
	}
	bundle.Context.Inputs.Config["accounts.agent"] = "agent-01"
	if err := e.writeJSON(e.rootPlanPath(p.Digest), bundle); err != nil {
		t.Fatalf("write mutated bundle: %v", err)
	}
	if _, err := e.ReadRootPlanInputs(p.Digest); !errors.Is(err, ErrRootInputsChanged) {
		t.Fatalf("H5: ReadRootPlanInputs accepted mutated staged context: err=%v, want ErrRootInputsChanged", err)
	}
}

func TestFix8_M1_GateRepairFailureSurfaced(t *testing.T) {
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

	table := platformtest.NewProcessTable("boot-m1-fix8")
	baseCont := platformtest.NewContainment(table)
	var toolRan bool
	baseCont.SetRun(func(_ context.Context, _ platform.LaunchSpec) (contract.CommandResult, error) {
		toolRan = true
		return contract.CommandResult{ExitCode: 0}, nil
	})
	cont := preLaunchHookContainment{
		Containment: baseCont,
		onEmpty: func() error {
			return platform.ErrSupervisorState
		},
	}

	journalDir := filepath.Join(tmp, "journal")
	errGateDirSync := errors.New("simulated gate record dir sync failure")
	errRepairDirSync := errors.New("simulated gate repair dir sync failure")
	var gateSyncCalls int
	eng, err := New(Options{
		Root:        fsRoot,
		JournalDir:  journalDir,
		HostLock:    filepath.Join(tmp, "host.lock"),
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   table.Inspector(table.Spawn()),
		syncDirFn: func(dir, name string) error {
			if dir != journalDir || name != recordFile {
				return nil
			}
			var visible Record
			found, rerr := readJSON(filepath.Join(journalDir, recordFile), &visible)
			if rerr != nil || !found || visible.Command == nil || !visible.Command.Supervisor.Valid() {
				return nil
			}
			gateSyncCalls++
			switch gateSyncCalls {
			case 1:
				if visible.RestrictRestore || visible.Command.Finished {
					t.Errorf("gate write record = (RestrictRestore=%v, Finished=%v), want (false, false)", visible.RestrictRestore, visible.Command.Finished)
				}
				return errGateDirSync
			case 2:
				if !visible.RestrictRestore || visible.Command.Finished {
					t.Errorf("repair write record = (RestrictRestore=%v, Finished=%v), want (true, false)", visible.RestrictRestore, visible.Command.Finished)
				}
				return errRepairDirSync
			default:
				return nil
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	u := m1FailedCommandUnit{fileA: "/etc/a.conf", fileB: "/etc/b.conf", fileC: "/etc/c.conf"}
	applyErr := eng.Apply(t.Context(), u, contract.Plan{ID: "plan-m1-fix8", Unit: contract.UnitShell})
	if toolRan {
		t.Fatal("tool ran despite gate persistence failure")
	}
	if gateSyncCalls != 2 {
		t.Fatalf("gate/repair dir sync calls = %d, want 2", gateSyncCalls)
	}
	if !errors.Is(applyErr, errGateDirSync) || !errors.Is(applyErr, errRepairDirSync) || !errors.Is(applyErr, ErrEmptinessUnknown) {
		t.Fatalf("Apply err = %v, want gate sync, repair sync, and ErrEmptinessUnknown", applyErr)
	}
}
