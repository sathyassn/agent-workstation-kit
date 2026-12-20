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
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

func TestFix4_M1_ConcurrentEditsDuringDaemonReloadExcludedFromRollback(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		mutateTouched bool
	}{
		{name: "untouched declared file edited during reload preserved", mutateTouched: false},
		{name: "touched declared file edited during reload halts rollback exit 4", mutateTouched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private engine dir
				t.Fatal(err)
			}
			fsRoot := filepath.Join(tmp, "rootfs")
			journalDir := filepath.Join(tmp, "journal")
			procRoot := filepath.Join(tmp, "proc")
			cgRoot := filepath.Join(tmp, "cgroup")
			for _, d := range []string{
				filepath.Join(fsRoot, "etc/systemd/user"),
				filepath.Join(fsRoot, "srv/lab-user/.config/docker"),
				filepath.Join(fsRoot, "srv/lab-user/.config/containers/containers.conf.d"),
				procRoot,
				filepath.Join(cgRoot, "user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"),
			} {
				if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // synthetic fsRoot
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(cgRoot, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil { //nolint:gosec // synthetic fsRoot
				t.Fatal(err)
			}

			// Desktop ceilings ON, container jobs OFF so docker daemon.json is declared
			// (OwnedPaths) but UNTOUCHED by Apply, while wireplumber drop-in IS touched.
			dockerLogical := linux.RootlessDockerDaemonConfigPath("/srv/lab-user", "")
			dockerHost := filepath.Join(fsRoot, dockerLogical)
			if err := os.WriteFile(dockerHost, []byte("{\"log-driver\":\"json-file\"}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			wpLogical := filepath.Join(linux.DefaultUserUnitDir, "wireplumber.service.d", linux.DropInFileName)
			wpHost := filepath.Join(fsRoot, wpLogical)

			// Make Verify fail by reporting mismatched systemd limits after reload.
			sysRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
				if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
					unitName := argv[len(argv)-1]
					if unitName == linux.AgentWorkSlice {
						return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
					}
					return platform.ExecResult{
						Stdout: "LoadState=loaded\nActiveState=active\nMemoryCurrent=1048576\nCPUUsageNSec=1000\n" +
							"MemoryHigh=infinity\nMemoryMax=infinity\nCPUQuotaPerSecUSec=infinity\nRestart=no\nSlice=app.slice\n",
					}, nil
				}
				return platform.ExecResult{}, nil
			})

			table := platformtest.NewProcessTable("boot-m1-reload")
			cont := platformtest.NewContainment(table)
			cont.SetRun(func(_ context.Context, _ platform.LaunchSpec) (contract.CommandResult, error) {
				// Concurrent operator edits arriving WHILE systemctl --user daemon-reload is running!
				if err := os.WriteFile(dockerHost, []byte("{\"log-driver\":\"local\",\"concurrent\":\"during-reload\"}\n"), 0o600); err != nil {
					return contract.CommandResult{}, err
				}
				if tc.mutateTouched {
					if err := os.WriteFile(wpHost, []byte("# concurrent edit during daemon-reload\n"), 0o644); err != nil { //nolint:gosec // synthetic fsRoot
						return contract.CommandResult{}, err
					}
				}
				return contract.CommandResult{ExitCode: 0}, nil
			})

			u := resourcelimits.New(resourcelimits.Options{
				OS:               platform.Linux,
				Scope:            contract.ScopeRoot,
				UID:              1001,
				UserHome:         "/srv/lab-user",
				UserUnitDir:      linux.DefaultUserUnitDir,
				DockerConfigPath: dockerLogical,
				PodmanConfDir:    linux.RootlessPodmanConfDir("/srv/lab-user", ""),
				FSRoot:           fsRoot,
				Runner:           sysRunner,
				ProcRoot:         procRoot,
				CgroupRoot:       cgRoot,
			})

			eng, err := New(Options{
				Root:        fsRoot,
				JournalDir:  journalDir,
				HostLock:    filepath.Join(tmp, "host.lock"),
				Scope:       contract.ScopeRoot,
				Containment: cont,
				Inspector:   table.Inspector(table.Spawn()),
				OnChown:     func(string, contract.Owner) {},
				isRoot:      func() bool { return true },
			})
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}

			in := contract.Inputs{
				Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
				Config: map[contract.ConfigKey]string{
					resourcelimits.KeyDesktopServiceCeilings: "true",
					resourcelimits.KeyAgentJobsInCeiling:     "false",
				},
			}
			plan, err := eng.StageRootPlan(t.Context(), u, in, "commit-m1-reload")
			if err != nil {
				t.Fatalf("StageRootPlan: %v", err)
			}
			err = eng.ApplyRoot(t.Context(), u, plan, ApprovalPhrase(plan.Digest))
			if tc.mutateTouched {
				if !errors.Is(err, ErrRestoreFailed) || ExitCode(err) != contract.ExitRecoveryBlocks {
					t.Fatalf("M1 reload touched concurrent edit: err=%v (exit %d), want ErrRestoreFailed (exit 4)", err, ExitCode(err))
				}
				gotWP, rerr := os.ReadFile(wpHost) //nolint:gosec // synthetic fsRoot
				if rerr != nil || string(gotWP) != "# concurrent edit during daemon-reload\n" {
					t.Fatalf("M1 reload: concurrent edit on touched file clobbered: got=%q err=%v", string(gotWP), rerr)
				}
			} else {
				if !errors.Is(err, ErrVerifyFailed) {
					t.Fatalf("M1 reload untouched concurrent edit: err=%v, want ErrVerifyFailed", err)
				}
				if _, statErr := os.Stat(wpHost); !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("M1 reload: touched wireplumber drop-in not rolled back: statErr=%v", statErr)
				}
			}
			gotDocker, rerr := os.ReadFile(dockerHost) //nolint:gosec // synthetic fsRoot
			if rerr != nil || string(gotDocker) != "{\"log-driver\":\"local\",\"concurrent\":\"during-reload\"}\n" {
				t.Fatalf("M1 reload: untouched docker daemon.json edited during reload was clobbered: got=%q err=%v", string(gotDocker), rerr)
			}
		})
	}
}

type m1CrashResumeUnit struct {
	fileA, fileB, fileC string
}

func (m1CrashResumeUnit) ID() contract.UnitID { return contract.UnitShell }

func (u m1CrashResumeUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       contract.UnitShell,
		Scope:      contract.ScopeUser,
		OwnedPaths: []string{u.fileA, u.fileB, u.fileC},
	}, nil
}

func (m1CrashResumeUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "plan-m1-crash", Unit: contract.UnitShell}, nil
}

func (u m1CrashResumeUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	ftx := tx.(contract.FileTx)
	return ftx.ReplaceFile(ctx, u.fileA, digest([]byte("orig-a\n")), []byte("new-a\n"))
}

func (m1CrashResumeUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: contract.UnitShell, Outcome: contract.OutcomeVerified}, nil
}

func (m1CrashResumeUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }
func (m1CrashResumeUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: contract.UnitShell}, nil
}

func TestFix4_M1_CrashBeforeResumePreservesConcurrentEdits(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		mutateTouched bool
	}{
		{name: "untouched concurrent edit and creation survive crash and Resume", mutateTouched: false},
		{name: "touched concurrent edit before Resume halts recovery exit 4", mutateTouched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/a.conf"), []byte("orig-a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/b.conf"), []byte("orig-b\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			table := platformtest.NewProcessTable("boot-m1-crash")
			deadExec := table.Spawn()
			var crashed bool
			engCrash, err := New(Options{
				Root:        fsRoot,
				JournalDir:  filepath.Join(tmp, "journal"),
				HostLock:    filepath.Join(tmp, "host.lock"),
				Scope:       contract.ScopeUser,
				Containment: platformtest.NewContainment(table),
				Inspector:   table.Inspector(deadExec),
				Fault: func(pt Point) {
					if pt == PointApplied {
						crashed = true
						panic("simulated crash before verify")
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			u := m1CrashResumeUnit{fileA: "/etc/a.conf", fileB: "/etc/b.conf", fileC: "/etc/c.conf"}
			func() {
				defer func() { _ = recover() }()
				_ = engCrash.Apply(t.Context(), u, contract.Plan{ID: "plan-m1-crash", Unit: contract.UnitShell})
			}()
			if !crashed {
				t.Fatal("expected simulated crash at PointApplied")
			}
			table.Kill(deadExec)

			// Concurrent operator edits arrive after crash and BEFORE Resume runs.
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/b.conf"), []byte("concurrent-b-before-resume\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fsRoot, "etc/c.conf"), []byte("concurrent-c-before-resume\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.mutateTouched {
				if err := os.WriteFile(filepath.Join(fsRoot, "etc/a.conf"), []byte("concurrent-a-before-resume\n"), 0o600); err != nil {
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
			if tc.mutateTouched {
				if !errors.Is(resumeErr, ErrRestoreFailed) || ExitCode(resumeErr) != contract.ExitRecoveryBlocks {
					t.Fatalf("M1 crash+resume touched edit: err=%v (exit %d), want ErrRestoreFailed (exit 4)", resumeErr, ExitCode(resumeErr))
				}
				gotA, _ := os.ReadFile(filepath.Join(fsRoot, "etc/a.conf")) //nolint:gosec // test fixture
				if string(gotA) != "concurrent-a-before-resume\n" {
					t.Fatalf("M1 crash+resume: concurrent edit on touched fileA clobbered: got %q", string(gotA))
				}
			} else {
				if resumeErr != nil {
					t.Fatalf("M1 crash+resume untouched edit: Resume failed: %v", resumeErr)
				}
				gotA, _ := os.ReadFile(filepath.Join(fsRoot, "etc/a.conf")) //nolint:gosec // test fixture
				if string(gotA) != "orig-a\n" {
					t.Fatalf("M1 crash+resume: touched fileA = %q, want orig-a restored", string(gotA))
				}
			}
			gotB, _ := os.ReadFile(filepath.Join(fsRoot, "etc/b.conf")) //nolint:gosec // test fixture
			if string(gotB) != "concurrent-b-before-resume\n" {
				t.Fatalf("M1 crash+resume: untouched fileB overwritten: got %q", string(gotB))
			}
			gotC, rerr := os.ReadFile(filepath.Join(fsRoot, "etc/c.conf")) //nolint:gosec // test fixture
			if errors.Is(rerr, fs.ErrNotExist) || string(gotC) != "concurrent-c-before-resume\n" {
				t.Fatalf("M1 crash+resume: untouched fileC unlinked/altered: got=%q err=%v", string(gotC), rerr)
			}
		})
	}
}
