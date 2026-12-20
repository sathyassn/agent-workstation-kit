package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

// canAccessAsOtherUID checks whether a distinct non-root consuming UID (not
// the file owner and not in the file's group) can traverse every directory from
// root down to path and read path itself.
func canAccessAsOtherUID(t *testing.T, root, path string) (bool, string) {
	t.Helper()
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false, err.Error()
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := root
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Stat(cur)
		if err != nil {
			return false, err.Error()
		}
		perm := info.Mode().Perm()
		if i < len(parts)-1 {
			if perm&0o005 != 0o005 {
				return false, cur + " mode " + perm.String() + " not traversable/readable by other UID"
			}
		} else if perm&0o004 != 0o004 {
			return false, cur + " mode " + perm.String() + " not readable by other UID"
		}
	}
	return true, ""
}

func TestFix2_B3_RootCreatedDropInsReadableByDistinctUID(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // engine private dir
		t.Fatal(err)
	}
	fsRoot := filepath.Join(tmp, "rootfs")
	journalDir := filepath.Join(tmp, "journal")
	procRoot := filepath.Join(tmp, "proc")
	cgRoot := filepath.Join(tmp, "cgroup")
	for _, d := range []string{
		filepath.Join(fsRoot, "etc", "systemd", "user"),
		filepath.Join(fsRoot, "home", "agent"),
		procRoot,
		filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service", "agent.slice", "agent-work.slice"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // test fixture root
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cgRoot, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}

	unitDir := linux.DefaultUserUnitDir
	// Pre-create one existing file with custom 0640 mode to confirm metadata preservation.
	existingDocker := filepath.Join(fsRoot, "srv", "lab-user", ".config", "docker", "daemon.json")
	if err := os.MkdirAll(filepath.Dir(existingDocker), 0o755); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.WriteFile(existingDocker, []byte("{\"log-driver\":\"json-file\"}\n"), 0o640); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.Chmod(existingDocker, 0o640); err != nil { //nolint:gosec // explicit mode
		t.Fatal(err)
	}

	// Switch to restrictive umask 077 before wskit runs to prove fresh shared
	// drop-ins and newly created parent directories still get 0644/0755 while
	// journal files stay private (0700/0600).
	oldMask := unix.Umask(0o077)
	t.Cleanup(func() { unix.Umask(oldMask) })

	runner := newRootResourceSystemdRunner(unitDir, fsRoot)
	u := resourcelimits.New(resourcelimits.Options{
		OS:               platform.Linux,
		Scope:            contract.ScopeRoot,
		UID:              1001,
		UserUnitDir:      unitDir,
		DockerConfigPath: linux.RootlessDockerDaemonConfigPath("/srv/lab-user", ""),
		PodmanConfDir:    linux.RootlessPodmanConfDir("/srv/lab-user", ""),
		FSRoot:           fsRoot,
		Runner:           runner,
		ProcRoot:         procRoot,
		CgroupRoot:       cgRoot,
	})

	table := platformtest.NewProcessTable("boot-b3")
	cont := platformtest.NewContainment(table)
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
		Files:    map[string][]byte{"profile.toml": []byte("schema_version = 3\n")},
	}
	plan, err := eng.StageRootPlan(t.Context(), u, in, "commit-b3")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), u, plan, ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}

	wpDropIn := filepath.Join(fsRoot, unitDir, "wireplumber.service.d", linux.DropInFileName)
	if ok, reason := canAccessAsOtherUID(t, fsRoot, wpDropIn); !ok {
		t.Fatalf("B3: fresh drop-in not readable by distinct consuming UID: %s", reason)
	}
	// Existing file keeps its 0640 mode intact.
	dkInfo, err := os.Stat(existingDocker)
	if err != nil {
		t.Fatal(err)
	}
	if dkInfo.Mode().Perm() != 0o640 {
		t.Fatalf("B3: existing daemon.json mode = %v, want 0640 preserved", dkInfo.Mode().Perm())
	}
	// Journal stays private (0700 dir, 0600 record).
	jInfo, err := os.Stat(journalDir)
	if err != nil || jInfo.Mode().Perm() != 0o700 {
		t.Fatalf("B3: journalDir mode = %v err=%v, want 0700", jInfo.Mode().Perm(), err)
	}
	recInfo, err := os.Stat(filepath.Join(journalDir, recordFile))
	if err != nil || recInfo.Mode().Perm() != 0o600 {
		t.Fatalf("B3: record.json mode = %v err=%v, want 0600", recInfo.Mode().Perm(), err)
	}
}

func TestFix2_H4_ContainedReloadTargetsVerifiedUIDUnderAbsentAndMismatchedEnv(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		lookupEnv func(string) (string, bool)
	}{
		{
			name:      "absent caller env",
			lookupEnv: func(string) (string, bool) { return "", false },
		},
		{
			name: "mismatched root bus env",
			lookupEnv: func(k string) (string, bool) {
				switch k {
				case "XDG_RUNTIME_DIR":
					return "/run/user/0", true
				case "DBUS_SESSION_BUS_ADDRESS":
					return "unix:path=/run/user/0/bus", true
				default:
					return "", false
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // engine private dir
				t.Fatal(err)
			}
			fsRoot := filepath.Join(tmp, "rootfs")
			journalDir := filepath.Join(tmp, "journal")
			procRoot := filepath.Join(tmp, "proc")
			cgRoot := filepath.Join(tmp, "cgroup")
			for _, d := range []string{
				fsRoot,
				procRoot,
				filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service", "agent.slice", "agent-work.slice"),
			} {
				if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // test fixture
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(cgRoot, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil { //nolint:gosec // test fixture
				t.Fatal(err)
			}

			var capturedEnv []string
			table := platformtest.NewProcessTable("boot-h4")
			cont := platformtest.NewContainment(table)
			cont.SetRun(func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
				capturedEnv = slices.Clone(spec.Env)
				return contract.CommandResult{ExitCode: 0}, nil
			})

			unitDir := linux.DefaultUserUnitDir
			runner := newRootResourceSystemdRunner(unitDir, fsRoot)
			u := resourcelimits.New(resourcelimits.Options{
				OS:               platform.Linux,
				Scope:            contract.ScopeRoot,
				UID:              1001,
				RunUserRoot:      "/run/user",
				UserUnitDir:      unitDir,
				DockerConfigPath: linux.RootlessDockerDaemonConfigPath("/srv/lab-user", ""),
				PodmanConfDir:    linux.RootlessPodmanConfDir("/srv/lab-user", ""),
				FSRoot:           fsRoot,
				Runner:           runner,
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
				LookupEnv:   tc.lookupEnv,
				OnChown:     func(string, contract.Owner) {},
				isRoot:      func() bool { return true },
			})
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}

			in := contract.Inputs{
				Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
				Files:    map[string][]byte{"profile.toml": []byte("schema_version = 3\n")},
			}
			plan, err := eng.StageRootPlan(t.Context(), u, in, "commit-h4")
			if err != nil {
				t.Fatalf("StageRootPlan: %v", err)
			}
			if err := eng.ApplyRoot(t.Context(), u, plan, ApprovalPhrase(plan.Digest)); err != nil {
				t.Fatalf("ApplyRoot: %v", err)
			}
			if !slices.Contains(capturedEnv, "XDG_RUNTIME_DIR=/run/user/1001") {
				t.Fatalf("H4: contained reload env missing target XDG_RUNTIME_DIR=/run/user/1001; got %v", capturedEnv)
			}
			if !slices.Contains(capturedEnv, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus") {
				t.Fatalf("H4: contained reload env missing target DBUS_SESSION_BUS_ADDRESS; got %v", capturedEnv)
			}
		})
	}
}

type deferredVerifyUnit struct {
	filePath string
	wantData []byte
}

func (deferredVerifyUnit) ID() contract.UnitID { return contract.UnitResourceLimits }

func (u deferredVerifyUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       contract.UnitResourceLimits,
		Scope:      contract.ScopeUser,
		OwnedPaths: []string{u.filePath},
	}, nil
}

func (u deferredVerifyUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "plan-deferred", Unit: contract.UnitResourceLimits}, nil
}

func (u deferredVerifyUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return tx.(contract.FileTx).ReplaceFile(ctx, u.filePath, "", u.wantData)
}

func (u deferredVerifyUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{
		Unit:    contract.UnitResourceLimits,
		Outcome: contract.OutcomeDeferred,
		Checks:  []contract.CheckResult{{Name: "pending", OK: false, Detail: "awaiting person transition"}},
	}, nil
}

func (deferredVerifyUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }
func (deferredVerifyUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: contract.UnitResourceLimits}, nil
}

func TestFix2_H5_EnginePreservesDeferredOutcomeWithoutRollback(t *testing.T) {
	t.Parallel()

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // engine private dir
		t.Fatal(err)
	}
	fsRoot := filepath.Join(tmp, "rootfs")
	if err := os.MkdirAll(filepath.Join(fsRoot, "etc"), 0o755); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	table := platformtest.NewProcessTable("boot-h5")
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
	u := deferredVerifyUnit{filePath: "/etc/deferred.conf", wantData: []byte("kept=1\n")}
	err = eng.Apply(t.Context(), u, contract.Plan{ID: "plan-deferred", Unit: contract.UnitResourceLimits})
	if ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: Apply with deferred Verify exit = %d (err=%v), want exit 3 (ExitPersonMustAct)", ExitCode(err), err)
	}
	got, rerr := os.ReadFile(filepath.Join(fsRoot, "etc", "deferred.conf")) //nolint:gosec // test fixture
	if rerr != nil || string(got) != "kept=1\n" {
		t.Fatalf("H5: deferred apply rolled back file; got %q err=%v", string(got), rerr)
	}
}

type lateEditUnit struct {
	fileA, fileB, fileC string
	fsRoot              string
}

func (lateEditUnit) ID() contract.UnitID { return contract.UnitShell }

func (u lateEditUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       contract.UnitShell,
		Scope:      contract.ScopeUser,
		OwnedPaths: []string{u.fileA, u.fileB, u.fileC},
	}, nil
}

func (u lateEditUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "plan-m1", Unit: contract.UnitShell}, nil
}

func (u lateEditUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	ftx := tx.(contract.FileTx)
	if err := ftx.ReplaceFile(ctx, u.fileA, digest([]byte("orig-a\n")), []byte("new-a\n")); err != nil {
		return err
	}
	// Simulate concurrent operator edit on untouched fileB and late creation of untouched fileC.
	if err := os.WriteFile(filepath.Join(u.fsRoot, u.fileB), []byte("late-operator-edit\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(u.fsRoot, u.fileC), []byte("late-operator-created\n"), 0o600); err != nil {
		return err
	}
	// Guarded ReplaceFile on fileB detects the late edit and aborts without writing fileB.
	return ftx.ReplaceFile(ctx, u.fileB, digest([]byte("orig-b\n")), []byte("new-b\n"))
}

func (lateEditUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: contract.UnitShell, Outcome: contract.OutcomeVerified}, nil
}

func (lateEditUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }
func (lateEditUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: contract.UnitShell}, nil
}

func TestFix2_M1_RollbackPreservesUntouchedLateEditAndLateCreation(t *testing.T) {
	t.Parallel()

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // engine private dir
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

	table := platformtest.NewProcessTable("boot-m1")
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

	u := lateEditUnit{fileA: "/etc/a.conf", fileB: "/etc/b.conf", fileC: "/etc/c.conf", fsRoot: fsRoot}
	err = eng.Apply(t.Context(), u, contract.Plan{ID: "plan-m1", Unit: contract.UnitShell})
	if !errors.Is(err, ErrApplyFailed) || !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("M1: Apply err = %v, want ErrApplyFailed wrapping ErrTargetChanged", err)
	}

	// Touched fileA MUST be rolled back to orig-a.
	gotA, err := os.ReadFile(filepath.Join(fsRoot, "etc", "a.conf")) //nolint:gosec // test fixture
	if err != nil || string(gotA) != "orig-a\n" {
		t.Fatalf("M1: fileA = %q err=%v, want orig-a", string(gotA), err)
	}
	// Untouched fileB MUST preserve late-operator-edit.
	gotB, err := os.ReadFile(filepath.Join(fsRoot, "etc", "b.conf")) //nolint:gosec // test fixture
	if err != nil || string(gotB) != "late-operator-edit\n" {
		t.Fatalf("M1: fileB = %q err=%v, want late-operator-edit preserved", string(gotB), err)
	}
	// Untouched fileC MUST still exist with late-operator-created.
	gotC, err := os.ReadFile(filepath.Join(fsRoot, "etc", "c.conf")) //nolint:gosec // test fixture
	if errors.Is(err, fs.ErrNotExist) || string(gotC) != "late-operator-created\n" {
		t.Fatalf("M1: fileC = %q err=%v, want late-operator-created preserved", string(gotC), err)
	}
}
