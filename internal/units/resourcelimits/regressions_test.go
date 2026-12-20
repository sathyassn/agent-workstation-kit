package resourcelimits_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

// TestM3PlanReportCacheIsolationUnderConcurrentMutation verifies that mutating
// the PlanReport returned by PlanDetail cannot race with or alter Apply's
// cached hand-over text.
func TestM3PlanReportCacheIsolationUnderConcurrentMutation(t *testing.T) {
	t.Parallel()

	u := resourcelimits.New(resourcelimits.Options{
		OS:      platform.Darwin,
		UID:     501,
		Machine: "lab-mac",
		Account: "lab-agent",
	})
	plan, report, err := u.PlanDetail(context.Background(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
	})
	if err != nil {
		t.Fatalf("PlanDetail: %v", err)
	}
	if len(report.Handovers) == 0 || len(report.ManualSteps) == 0 || len(report.MacOSNotes) == 0 {
		t.Fatalf("expected non-empty macOS report: %+v", report)
	}
	origStep := report.Handovers[0].Step
	origNote := report.MacOSNotes[0]

	var wg sync.WaitGroup
	wg.Add(2)
	var applyEvents []contract.Event
	var applyErr error

	go func() {
		defer wg.Done()
		for range 50 {
			report.Handovers[0].Step = "CORRUPTED STEP"
			if len(report.Handovers[0].Verify.Argv) > 0 {
				report.Handovers[0].Verify.Argv[0] = "corrupted"
			}
			if report.Handovers[0].Undo != nil {
				*report.Handovers[0].Undo = "CORRUPTED UNDO"
			}
			report.ManualSteps[0].Title = "CORRUPTED TITLE"
			report.ManualSteps[0].Steps[0] = "CORRUPTED INSTRUCTION"
			report.MacOSNotes[0] = "CORRUPTED NOTE"
		}
	}()

	go func() {
		defer wg.Done()
		tx := newMemTx()
		applyErr = u.Apply(context.Background(), tx, plan)
		applyEvents = tx.events
	}()

	wg.Wait()
	if applyErr != nil {
		t.Fatalf("Apply: %v", applyErr)
	}
	var sawOrigNote bool
	var handoverJoined []string
	for _, ev := range applyEvents {
		if strings.Contains(ev.Text, "CORRUPTED") {
			t.Fatalf("Apply emitted mutated report text: %q", ev.Text)
		}
		if ev.Kind == contract.EventWarning && ev.Text == origNote {
			sawOrigNote = true
		}
		if ev.Kind == contract.EventHandover {
			handoverJoined = append(handoverJoined, ev.Text)
		}
	}
	if !sawOrigNote {
		t.Fatalf("Apply missing original macOS note %q in events: %+v", origNote, applyEvents)
	}
	if len(handoverJoined) == 0 {
		t.Fatalf("Apply emitted no handover events; expected original step %q", origStep)
	}
}

// hookFileTx wraps contract.Tx + contract.FileTx and triggers a late edit to a
// second file right after the first file operation completes.
type hookFileTx struct {
	*memTx
	onAfterFirstReplace func()
	replaceCount        int
}

func (h *hookFileTx) ReplaceFile(ctx context.Context, path string, before contract.Digest, data []byte) error {
	err := h.memTx.ReplaceFile(ctx, path, before, data)
	if err == nil {
		h.replaceCount++
		if h.replaceCount == 1 && h.onAfterFirstReplace != nil {
			h.onAfterFirstReplace()
		}
	}
	return err
}

// TestM1LateEditToSecondFileNotOverwrittenAndMetadataPreserved verifies that
// Apply uses FileTx.ReplaceFile so a late edit to a second file between writes
// fails instead of overwriting, and existing file modes are preserved.
func TestM1LateEditToSecondFileNotOverwrittenAndMetadataPreserved(t *testing.T) {
	t.Parallel()

	t.Run("late edit between first and second write is rejected", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		unitDir := filepath.Join(tmp, "systemd-user")
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")
		if err := os.MkdirAll(procRoot, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(cgRoot, "user.slice", "user-1001.slice"), 0o750); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpu memory pids\n")

		sysd := newFakeSystemd(unitDir, "")
		u := resourcelimits.New(resourcelimits.Options{
			OS:               platform.Linux,
			UID:              1001,
			UserUnitDir:      unitDir,
			DockerConfigPath: filepath.Join(tmp, "docker", "daemon.json"),
			PodmanConfDir:    filepath.Join(tmp, "containers.conf.d"),
			Runner:           sysd,
			ProcRoot:         procRoot,
			CgroupRoot:       cgRoot,
			Owner:            &contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
		})
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if len(plan.Changes) < 2 {
			t.Fatalf("expected at least 2 planned drop-ins, got %d", len(plan.Changes))
		}
		secondTarget := plan.Changes[1].Target
		lateContent := "# operator late edit\n[Service]\nMemoryMax=999M\n"

		tx := &hookFileTx{
			memTx: newMemTx(),
			onAfterFirstReplace: func() {
				writeTestFile(t, secondTarget, lateContent)
			},
		}
		err = u.Apply(context.Background(), tx, plan)
		if err == nil {
			t.Fatal("Apply succeeded despite late edit to second file between operations; expected error")
		}
		if tx.replaceCount == 0 {
			t.Fatal("Apply did not use FileTx.ReplaceFile")
		}
		got, readErr := os.ReadFile(secondTarget) //nolint:gosec // test temp dir
		if readErr != nil || string(got) != lateContent {
			t.Fatalf("second file was overwritten: got %q (err=%v), want preserved late edit %q", string(got), readErr, lateContent)
		}
	})

	t.Run("real engine preserves existing file mode via FileTx.ReplaceFile", func(t *testing.T) {
		t.Parallel()
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // engine private dir
			t.Fatal(err)
		}
		fsRoot := filepath.Join(tmp, "rootfs")
		stateDir := filepath.Join(tmp, "state")
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")
		for _, d := range []string{
			fsRoot, stateDir, procRoot,
			filepath.Join(cgRoot, "user.slice", "user-1001.slice"),
		} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		unitDir := linux.DefaultUserUnitDir
		existing := filepath.Join(fsRoot, unitDir, "pipewire.service.d", linux.DropInFileName)
		writeTestFile(t, existing, "[Service]\nMemoryHigh=128M\n")
		if err := os.Chmod(existing, 0o640); err != nil { //nolint:gosec // intentional custom mode to verify preservation
			t.Fatal(err)
		}
		sysd := newFakeSystemd(unitDir, fsRoot)
		u := resourcelimits.New(resourcelimits.Options{
			OS:          platform.Linux,
			Scope:       contract.ScopeUser,
			UID:         1001,
			UserUnitDir: unitDir,
			FSRoot:      fsRoot,
			Runner:      sysd,
			ProcRoot:    procRoot,
			CgroupRoot:  cgRoot,
			Owner:       &contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
		})
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
			Config: map[contract.ConfigKey]string{
				resourcelimits.KeyAgentJobsInCeiling: "false",
			},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		table := platformtest.NewProcessTable("boot-m1")
		eng, err := engine.New(engine.Options{
			Root:        fsRoot,
			JournalDir:  stateDir,
			HostLock:    filepath.Join(tmp, "host.lock"),
			Scope:       contract.ScopeUser,
			Containment: platformtest.NewContainment(table),
			Inspector:   table.Inspector(table.Spawn()),
			LookupEnv: func(k string) (string, bool) {
				if k == "XDG_RUNTIME_DIR" {
					return "/run/user/1001", true
				}
				if k == "DBUS_SESSION_BUS_ADDRESS" {
					return "unix:path=/run/user/1001/bus", true
				}
				return "", false
			},
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		if err := eng.Apply(context.Background(), u, plan); err != nil {
			t.Fatalf("engine.Apply: %v", err)
		}
		info, err := os.Stat(existing)
		if err != nil {
			t.Fatalf("stat existing: %v", err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("existing file mode = %o, want preserved 0640", info.Mode().Perm())
		}
		// Non-FileTx transaction must be refused.
		if err := u.Apply(context.Background(), &bareTx{}, plan); !errors.Is(err, resourcelimits.ErrFileTxRequired) {
			t.Fatalf("bareTx Apply err = %v, want ErrFileTxRequired", err)
		}
	})
}

// bareTx implements contract.Tx without implementing contract.FileTx.
type bareTx struct{}

func (*bareTx) WriteFile(context.Context, string, []byte, os.FileMode, contract.Owner) error {
	return nil
}
func (*bareTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, os.FileMode, contract.Owner) error {
	return nil
}
func (*bareTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error { return nil }
func (*bareTx) RemoveBlock(context.Context, string, contract.BlockID) error      { return nil }
func (*bareTx) Remove(context.Context, string) error                             { return nil }
func (*bareTx) Package(context.Context, contract.PackageState) error             { return nil }
func (*bareTx) Service(context.Context, contract.ServiceState) error             { return nil }
func (*bareTx) UserGroup(context.Context, contract.UserGroupState) error         { return nil }
func (*bareTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{OK: true}, nil
}
func (*bareTx) Emit(contract.Event) {}
func (*bareTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return nil
}
func (*bareTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, nil
}

// TestH1UnitRunAgentJobRoutesThroughResolvedSettings exercises default,
// absent slice, override and opt-out through Run with a recording launcher on
// both Linux and macOS.
func TestH1UnitRunAgentJobRoutesThroughResolvedSettings(t *testing.T) {
	t.Parallel()

	t.Run("linux default, absent slice and opt-out", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			sliceLoaded bool
			cfg         map[contract.ConfigKey]string
			wantSlice   bool
			wantDirect  bool
		}{
			{name: "default with slice", sliceLoaded: true, wantSlice: true},
			{name: "absent slice omits --slice", sliceLoaded: false, wantSlice: false},
			{name: "opt-out runs directly", sliceLoaded: true, cfg: map[contract.ConfigKey]string{resourcelimits.KeyAgentJobsInCeiling: "false"}, wantDirect: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
					if len(argv) >= 3 && argv[2] == "show" {
						if tc.sliceLoaded {
							return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
						}
						return platform.ExecResult{Stdout: "LoadState=not-found\n"}, nil
					}
					return platform.ExecResult{Stdout: "ran"}, nil
				})
				u := resourcelimits.New(resourcelimits.Options{
					OS:     platform.Linux,
					UID:    1001,
					Runner: runner,
				})
				res, err := u.RunAgentJob(context.Background(), contract.Inputs{
					Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
					Config:   tc.cfg,
				}, resourcelimits.JobRequest{
					ScopeName: "wskit-job-h1.scope",
					Command:   []string{"/usr/bin/env", "true"},
				})
				if err != nil {
					t.Fatalf("RunAgentJob: %v", err)
				}
				if res.InSlice != tc.wantSlice {
					t.Fatalf("InSlice = %t, want %t", res.InSlice, tc.wantSlice)
				}
				calls := runner.Calls()
				if len(calls) == 0 {
					t.Fatal("expected recording launcher to be called")
				}
				last := calls[len(calls)-1]
				if tc.wantDirect {
					if last[0] != "/usr/bin/env" {
						t.Fatalf("opt-out argv = %v, want direct /usr/bin/env", last)
					}
					return
				}
				if last[0] != "/usr/bin/systemd-run" {
					t.Fatalf("argv = %v, want systemd-run", last)
				}
				hasSlice := strings.Contains(strings.Join(last, " "), "--slice=agent-work.slice")
				if hasSlice != tc.wantSlice {
					t.Fatalf("argv = %v, hasSlice=%t want=%t", last, hasSlice, tc.wantSlice)
				}
			})
		}
	})

	t.Run("macos default utility, background override, default scheduling and opt-out", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name     string
			cfg      map[contract.ConfigKey]string
			wantArgv []string
		}{
			{
				name:     "default utility",
				wantArgv: []string{"/usr/sbin/taskpolicy", "-c", "utility", "--", "/usr/bin/make", "test"},
			},
			{
				name:     "override background",
				cfg:      map[contract.ConfigKey]string{resourcelimits.KeyMacOSAgentQoS: "background"},
				wantArgv: []string{"/usr/sbin/taskpolicy", "-c", "background", "--", "/usr/bin/make", "test"},
			},
			{
				name:     "override default avoids invalid taskpolicy -c default",
				cfg:      map[contract.ConfigKey]string{resourcelimits.KeyMacOSAgentQoS: "default"},
				wantArgv: []string{"/usr/bin/make", "test"},
			},
			{
				name:     "opt-out runs directly",
				cfg:      map[contract.ConfigKey]string{resourcelimits.KeyAgentJobsInCeiling: "false"},
				wantArgv: []string{"/usr/bin/make", "test"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
					return platform.ExecResult{Stdout: "ran"}, nil
				})
				u := resourcelimits.New(resourcelimits.Options{
					OS:     platform.Darwin,
					UID:    501,
					Runner: runner,
				})
				if _, err := u.RunAgentJob(context.Background(), contract.Inputs{
					Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
					Config:   tc.cfg,
				}, resourcelimits.JobRequest{
					Command: []string{"/usr/bin/make", "test"},
				}); err != nil {
					t.Fatalf("RunAgentJob: %v", err)
				}
				calls := runner.Calls()
				if len(calls) != 1 || strings.Join(calls[0], " ") != strings.Join(tc.wantArgv, " ") {
					t.Fatalf("calls = %v, want [%v]", calls, tc.wantArgv)
				}
			})
		}
	})
}

// TestH4LinuxManagerQueriesErrorsAndContainedReload verifies that Linux never
// skips manager queries when Runner is nil, propagates errors/cancellation,
// rejects malformed output and stale limits, distinguishes absent optional
// services from unknown states, and runs daemon-reload through tx.Run.
func TestH4LinuxManagerQueriesErrorsAndContainedReload(t *testing.T) {
	t.Parallel()

	t.Run("unavailable bus fails plan instead of reporting not running", func(t *testing.T) {
		t.Parallel()
		busErr := errors.New("failed to connect to bus: No such file or directory")
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{ExitCode: 1}, busErr
		})
		u := resourcelimits.New(resourcelimits.Options{
			OS:          platform.Linux,
			UID:         1001,
			UserUnitDir: t.TempDir(),
			Runner:      runner,
		})
		if _, _, err := u.PlanDetail(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		}); !errors.Is(err, busErr) {
			t.Fatalf("PlanDetail err = %v, want bus error %v", err, busErr)
		}
	})

	t.Run("cancelled context propagates from probe", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			cancel()
			return platform.ExecResult{}, context.Canceled
		})
		u := resourcelimits.New(resourcelimits.Options{
			OS:          platform.Linux,
			UID:         1001,
			UserUnitDir: t.TempDir(),
			Runner:      runner,
		})
		if _, _, err := u.PlanDetail(ctx, contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("PlanDetail err = %v, want context.Canceled", err)
		}
	})

	t.Run("malformed systemctl output fails plan and verify", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{Stdout: "garbage-without-loadstate\n"}, nil
		})
		u := resourcelimits.New(resourcelimits.Options{
			OS:          platform.Linux,
			UID:         1001,
			UserUnitDir: t.TempDir(),
			Runner:      runner,
		})
		if _, _, err := u.PlanDetail(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		}); !errors.Is(err, linux.ErrSystemctlFailed) {
			t.Fatalf("PlanDetail malformed output err = %v, want ErrSystemctlFailed", err)
		}
	})

	t.Run("verify distinguishes not-found optional service from unknown state and catches stale limits", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		unitDir := filepath.Join(tmp, "systemd-user")
		procRoot, cgRoot := filepath.Join(tmp, "proc"), filepath.Join(tmp, "cgroup")
		if err := os.MkdirAll(procRoot, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(cgRoot, "user.slice", "user-1001.slice"), 0o750); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpu memory pids\n")
		sysd := newFakeSystemd(unitDir, "")
		sysd.loadStates["ibus-daemon.service"] = "not-found"
		u := resourcelimits.New(resourcelimits.Options{
			OS:               platform.Linux,
			UID:              1001,
			UserUnitDir:      unitDir,
			DockerConfigPath: filepath.Join(tmp, "docker", "daemon.json"),
			PodmanConfDir:    filepath.Join(tmp, "containers.conf.d"),
			Runner:           sysd,
			ProcRoot:         procRoot,
			CgroupRoot:       cgRoot,
		})
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		tx := newMemTx()
		if err := u.Apply(context.Background(), tx, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		// Daemon reload must have gone through tx.Run under containment!
		var sawReload bool
		for _, c := range tx.ranCommands {
			if strings.Contains(strings.Join(c.Argv, " "), "daemon-reload") {
				sawReload = true
			}
		}
		if !sawReload {
			t.Fatalf("Apply did not execute daemon-reload via tx.Run containment; ranCommands=%+v", tx.ranCommands)
		}

		// With optional ibus-daemon not-found, verify passes.
		res, err := u.Verify(context.Background(), plan)
		if err != nil || res.Outcome != contract.OutcomeVerified {
			t.Fatalf("Verify with optional not-found service = (%+v, %v), want verified", res, err)
		}

		// Unknown LoadState must fail verify (never silently pass).
		sysd.mu.Lock()
		sysd.loadStates["ibus-daemon.service"] = "stub"
		sysd.mu.Unlock()
		res, err = u.Verify(context.Background(), plan)
		if err == nil && res.Outcome == contract.OutcomeVerified {
			t.Fatalf("Verify with unknown LoadState=stub unexpectedly passed: %+v", res)
		}

		// Stale MemoryMax reported by systemd must fail verify even when drop-in file on disk matches.
		sysd.mu.Lock()
		sysd.loadStates["ibus-daemon.service"] = "not-found"
		sysd.overrideShow["wireplumber.service"] = "LoadState=loaded\nActiveState=active\nMemoryHigh=268435456\nMemoryMax=infinity\nCPUQuotaPerSecUSec=500ms\nRestart=on-failure\nSlice=app.slice\n"
		sysd.mu.Unlock()
		res, err = u.Verify(context.Background(), plan)
		if err != nil {
			t.Fatalf("Verify(stale limits): %v", err)
		}
		if res.Outcome != contract.OutcomeFailed {
			t.Fatalf("Verify with stale MemoryMax=infinity returned %s, want failed (%+v)", res.Outcome, res.Checks)
		}
	})

	t.Run("nil Runner uses default runner instead of silently skipping", func(t *testing.T) {
		t.Parallel()
		u := resourcelimits.New(resourcelimits.Options{
			OS:          platform.Linux,
			UID:         1001,
			UserUnitDir: t.TempDir(),
			Bin:         linux.Binaries{Systemctl: "/nonexistent/systemctl"},
		})
		if _, _, err := u.PlanDetail(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		}); err == nil {
			t.Fatal("PlanDetail with nil Runner and nonexistent systemctl unexpectedly succeeded")
		}
	})
}

// TestH5MacOSCompleteHandoverOnApplyAndVMVerification verifies that Apply on
// macOS delivers the complete numbered hand-over text (golden-tested for both
// default 8 GiB and custom 16 GiB caps) and Verify keeps applicable VM steps
// pending (OutcomeDeferred) until confirmed.
func TestH5MacOSCompleteHandoverOnApplyAndVMVerification(t *testing.T) {
	t.Parallel()

	t.Run("apply emits complete numbered handover matching default and custom goldens", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name   string
			cfg    map[contract.ConfigKey]string
			golden string
		}{
			{
				name:   "default 8 GiB",
				golden: "macos-container-handovers.golden",
			},
			{
				name: "custom 16 GiB",
				cfg: map[contract.ConfigKey]string{
					resourcelimits.KeyMacOSContainerVMMemoryGiB: "16",
				},
				golden: "macos-container-handovers-custom-16gib.golden",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				u := resourcelimits.New(resourcelimits.Options{
					OS:      platform.Darwin,
					UID:     501,
					Machine: "lab-mac",
					Account: "lab-agent",
				})
				plan, err := u.Plan(context.Background(), contract.Inputs{
					Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
					Config:   tc.cfg,
				})
				if err != nil {
					t.Fatalf("Plan: %v", err)
				}
				tx := newMemTx()
				if err := u.Apply(context.Background(), tx, plan); err != nil {
					t.Fatalf("Apply: %v", err)
				}
				var lines []string
				for _, ev := range tx.events {
					if ev.Kind == contract.EventHandover {
						if strings.ContainsAny(ev.Text, "\r\n") {
							t.Fatalf("EventHandover text must be single-line per event.schema.json: %q", ev.Text)
						}
						lines = append(lines, ev.Text)
					}
				}
				got := strings.Join(lines, "\n") + "\n"
				wantBytes, err := os.ReadFile(filepath.Join("testdata", tc.golden))
				if err != nil {
					t.Fatalf("read golden %s: %v", tc.golden, err)
				}
				if got != string(wantBytes) {
					t.Fatalf("Apply handover output differs from %s:\n--- GOT ---\n%s\n--- WANT ---\n%s", tc.golden, got, string(wantBytes))
				}
			})
		}
	})

	t.Run("verify keeps applicable macOS VM steps pending until confirmed", func(t *testing.T) {
		t.Parallel()
		appsRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(appsRoot, "Applications", "Docker.app"), 0o755); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(appsRoot, "Applications", "OrbStack.app"), 0o755); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		// 1) Docker Desktop reports 16 GiB while cap is 8 GiB -> deferred (pending).
		unconfirmedRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
			if len(argv) > 0 && filepath.Base(argv[0]) == "docker" {
				return platform.ExecResult{Stdout: "Docker Desktop\t17179869184\n"}, nil // 16 GiB != 8 GiB
			}
			if len(argv) > 0 && filepath.Base(argv[0]) == "orb" {
				return platform.ExecResult{Stdout: "8192\n"}, nil
			}
			return platform.ExecResult{}, nil
		})
		u := resourcelimits.New(resourcelimits.Options{
			OS:      platform.Darwin,
			UID:     501,
			Machine: "lab-mac",
			Account: "lab-agent",
			FSRoot:  appsRoot,
			Runner:  unconfirmedRunner,
		})
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		res, err := u.Verify(context.Background(), plan)
		if err != nil {
			t.Fatalf("Verify(unconfirmed): %v", err)
		}
		if res.Outcome != contract.OutcomeDeferred {
			t.Fatalf("Verify with unconfirmed Docker VM cap returned %s, want deferred (%+v)", res.Outcome, res.Checks)
		}

		// 2) Both Docker Desktop (verified desktop-linux context + ~8 GiB) and OrbStack (8192 MiB) confirm 8 GiB -> verified.
		confirmedRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
			if len(argv) > 0 && filepath.Base(argv[0]) == "docker" {
				if !slices.Contains(argv, "--context") || !slices.Contains(argv, "desktop-linux") {
					t.Errorf("docker verify did not target desktop-linux context: %v", argv)
				}
				return platform.ExecResult{Stdout: "Docker Desktop\t8360000000\n"}, nil
			}
			if len(argv) > 0 && filepath.Base(argv[0]) == "orb" {
				return platform.ExecResult{Stdout: "8192\n"}, nil
			}
			return platform.ExecResult{}, nil
		})
		uConfirmed := resourcelimits.New(resourcelimits.Options{
			OS:      platform.Darwin,
			UID:     501,
			Machine: "lab-mac",
			Account: "lab-agent",
			FSRoot:  appsRoot,
			Runner:  confirmedRunner,
		})
		plan2, err := uConfirmed.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
		})
		if err != nil {
			t.Fatalf("Plan2: %v", err)
		}
		res2, err := uConfirmed.Verify(context.Background(), plan2)
		if err != nil {
			t.Fatalf("Verify(confirmed): %v", err)
		}
		if res2.Outcome != contract.OutcomeVerified {
			t.Fatalf("Verify with confirmed VM caps returned %s, want verified (%+v)", res2.Outcome, res2.Checks)
		}
	})
}
