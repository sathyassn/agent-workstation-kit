package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}

type cliFakeLookup func(ctx context.Context, pid int) (darwin.ProcessIdentity, bool, error)

func (f cliFakeLookup) Lookup(ctx context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
	return f(ctx, pid)
}

type cliFakeRunner func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error)

func (f cliFakeRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

type cliFakePressureSource struct {
	level darwin.MemoryPressureLevel
}

func (f cliFakePressureSource) Level(context.Context) (darwin.MemoryPressureLevel, error) {
	return f.level, nil
}

// TestFix3_M2CrossAccountDoctorAndConsumingPlanWithRootBoundary proves TSK-045 M2:
//  1. An operator (UID 1000) running `wskit doctor --config <separate>` resolves
//     the configured agent account (UID 1001) and subtracts UID 1001's agent.slice
//     (7.00 GiB, NOT 11.00 GiB).
//  2. The shipped CLI `wskit resource-limits plan --config <separate>` constructs
//     resourcelimits.Unit with OSHost and consumes that baseline (10.5 GiB fixed reserve).
//  3. Across the root boundary (euid == 0): root `wskit resource-limits plan`
//     ignores an unprivileged operator's XDG baseline store, and consumes ONLY
//     the trusted root-owned system baseline store written by root `wskit doctor`
//     (which non-root `wskit resource-limits plan` can also read).
func TestFix3_M2CrossAccountDoctorAndConsumingPlanWithRootBoundary(t *testing.T) {
	stateHome := realTempDir(t)
	sysStore := filepath.Join(realTempDir(t), "var-lib", "memory-baseline.jsonl")
	cfgPath := filepath.Join(realTempDir(t), "machine.toml")
	cfgTOML := `
topology = "separate"

[accounts]
setup = "ops-user"
admin = "ops-user"
agent = "agent-01"
`
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	cgroupRoot := realTempDir(t)
	for rel, body := range map[string]string{
		"system.slice": "anon 2147483648\nfile 10737418240\nkernel 536870912\n", // 2.5 GiB
		"user.slice":   "anon 8589934592\nfile 10737418240\nkernel 536870912\n", // 8.5 GiB
		"user.slice/user-1001.slice/user@1001.service/agent.slice": "anon 3758096384\nfile 4294967296\nkernel 536870912\n", // 4.0 GiB agent -> 7.0 GiB non-agent
	} {
		dir := filepath.Join(cgroupRoot, rel)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	lookupUID := func(name string) (int, error) {
		switch name {
		case "agent-01":
			return 1001, nil
		case "ops-user":
			return 1000, nil
		default:
			return -1, os.ErrNotExist
		}
	}
	metricsFn := func(ctx context.Context, agentUser string, agentUID int) (resourcelimits.HostMetrics, error) {
		return resourcelimits.HostMetrics{
			AgentUser:     agentUser,
			AgentUID:      agentUID,
			TotalRAMBytes: 64 * 1024 * 1024 * 1024,
			CPUCores:      16,
			Role:          resourcelimits.RoleDesktop,
		}, nil
	}
	getenv := func(k string) string {
		if k == "XDG_STATE_HOME" {
			return stateHome
		}
		return ""
	}

	// 1. Operator UID 1000 runs `wskit doctor --apply --config <separate>`: must resolve
	//    agent-01 (UID 1001) and record 7.00 GiB (NOT 11.00 GiB!).
	opUID := 1000
	var out1, err1 bytes.Buffer
	if err := Execute(t.Context(), []string{"doctor", "--apply", "--plain", "--config", cfgPath}, Options{
		Stdout:          &out1,
		Stderr:          &err1,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		Doctor: &DoctorOptions{
			OS:              "linux",
			CgroupRoot:      cgroupRoot,
			InvokerUID:      &opUID,
			EffectiveUID:    &opUID,
			SystemStorePath: sysStore,
			LookupUID:       lookupUID,
		},
	}); err != nil {
		t.Fatalf("operator wskit doctor failed: %v (stderr=%q)", err, err1.String())
	}
	if !strings.Contains(out1.String(), "7.00 GiB") {
		t.Fatalf("operator doctor stdout = %q, want 7.00 GiB (must subtract agent UID 1001, not operator UID 1000)", out1.String())
	}

	// 2. Operator UID 1000 runs `wskit resource-limits plan --config <separate>`:
	//    must consume the 7.00 GiB baseline -> 10.5 GiB fixed reserve.
	var out2, err2 bytes.Buffer
	if err := Execute(t.Context(), []string{"resource-limits", "plan", "--plain", "--config", cfgPath}, Options{
		Stdout:          &out2,
		Stderr:          &err2,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:              "linux",
			CgroupRoot:      cgroupRoot,
			EffectiveUID:    &opUID,
			SystemStorePath: sysStore,
			LookupUID:       lookupUID,
			MetricsReader:   metricsFn,
		},
	}); err != nil {
		t.Fatalf("operator wskit resource-limits plan failed: %v (stderr=%q)", err, err2.String())
	}
	if !strings.Contains(out2.String(), "10.5 GiB") || !strings.Contains(out2.String(), "measured non-reclaimable p95 = 7.0 GiB") {
		t.Fatalf("operator resource-limits plan did not consume doctor baseline:\n%s", out2.String())
	}

	// 3. Root boundary (euid == 0): root `wskit resource-limits plan` MUST NOT
	//    trust or read the unprivileged operator's XDG baseline store!
	rootUID := 0
	curUID := os.Geteuid()
	var outRootNoSys, errRootNoSys bytes.Buffer
	if err := Execute(t.Context(), []string{"resource-limits", "plan", "--plain", "--config", cfgPath}, Options{
		Stdout:          &outRootNoSys,
		Stderr:          &errRootNoSys,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:               "linux",
			CgroupRoot:       cgroupRoot,
			EffectiveUID:     &rootUID,
			SystemStorePath:  sysStore,
			SystemStoreOwner: &curUID,
			LookupUID:        lookupUID,
			MetricsReader:    metricsFn,
		},
	}); err != nil {
		t.Fatalf("root wskit resource-limits plan (no system store) failed: %v (stderr=%q)", err, errRootNoSys.String())
	}
	if !strings.Contains(outRootNoSys.String(), "no baseline yet") {
		t.Fatalf("root plan unexpectedly consumed unprivileged user XDG baseline:\n%s", outRootNoSys.String())
	}

	// 4. Root runs `wskit doctor --apply --config <separate>` -> writes trusted system store
	//    (0644), which BOTH root `plan` and non-root operator `plan` consume.
	var outRootDoc, errRootDoc bytes.Buffer
	if err := Execute(t.Context(), []string{"doctor", "--apply", "--plain", "--config", cfgPath}, Options{
		Stdout:          &outRootDoc,
		Stderr:          &errRootDoc,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		Doctor: &DoctorOptions{
			OS:              "linux",
			CgroupRoot:      cgroupRoot,
			InvokerUID:      &rootUID,
			EffectiveUID:    &rootUID,
			SystemStorePath: sysStore,
			LookupUID:       lookupUID,
		},
	}); err != nil {
		t.Fatalf("root wskit doctor failed: %v (stderr=%q)", err, errRootDoc.String())
	}
	var outRootPlan, errRootPlan bytes.Buffer
	if err := Execute(t.Context(), []string{"resource-limits", "plan", "--plain", "--config", cfgPath}, Options{
		Stdout:          &outRootPlan,
		Stderr:          &errRootPlan,
		Getenv:          func(string) string { return "" },
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:               "linux",
			CgroupRoot:       cgroupRoot,
			EffectiveUID:     &rootUID,
			SystemStorePath:  sysStore,
			SystemStoreOwner: &curUID,
			LookupUID:        lookupUID,
			MetricsReader:    metricsFn,
		},
	}); err != nil {
		t.Fatalf("root wskit resource-limits plan (with system store) failed: %v (stderr=%q)", err, errRootPlan.String())
	}
	if !strings.Contains(outRootPlan.String(), "10.5 GiB") {
		t.Fatalf("root plan did not consume trusted system baseline:\n%s", outRootPlan.String())
	}

	// 5. Repeat non-root operator `plan` with NO operator XDG state: must read
	//    the trusted system baseline store written by root `doctor --apply`.
	emptyUserState := realTempDir(t)
	var outOpSysPlan, errOpSysPlan bytes.Buffer
	if err := Execute(t.Context(), []string{"resource-limits", "plan", "--plain", "--config", cfgPath}, Options{
		Stdout: &outOpSysPlan,
		Stderr: &errOpSysPlan,
		Getenv: func(k string) string {
			if k == "XDG_STATE_HOME" {
				return emptyUserState
			}
			return ""
		},
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:               "linux",
			CgroupRoot:       cgroupRoot,
			EffectiveUID:     &opUID,
			SystemStorePath:  sysStore,
			SystemStoreOwner: &curUID,
			LookupUID:        lookupUID,
			MetricsReader:    metricsFn,
		},
	}); err != nil {
		t.Fatalf("non-root plan after root system doctor failed: %v (stderr=%q)", err, errOpSysPlan.String())
	}
	if !strings.Contains(outOpSysPlan.String(), "10.5 GiB") || !strings.Contains(outOpSysPlan.String(), "measured non-reclaimable p95 = 7.0 GiB") {
		t.Fatalf("non-root plan did not consume root-written system baseline:\n%s", outOpSysPlan.String())
	}
}

// TestFix3_H3ShippedCLICallersRunJobAndPressureCheck proves TSK-045 H3:
// shipped `wskit resource-limits run-job --apply` (Linux) and `wskit resource-limits
// pressure-check --apply` (macOS) start both kill reporters, cover kernel-oom,
// systemd-oomd, runner, and macos-critical-memory-pressure sources, keep plain
// exit 137 clean, and still surface warnings on log write errors.
func TestFix3_H3ShippedCLICallersRunJobAndPressureCheck(t *testing.T) {
	stateHome := realTempDir(t)
	getenv := func(k string) string {
		if k == "XDG_STATE_HOME" {
			return stateHome
		}
		return ""
	}
	uidStr := strconv.Itoa(os.Getuid())

	// 1. Linux `wskit resource-limits run-job --apply` with systemd-oomd journal kill.
	var outOOMD, errOOMD bytes.Buffer
	var oomdKillTS string
	runErr := Execute(t.Context(), []string{
		"resource-limits", "run-job", "--apply", "--plain",
		"--unit-name", "agent-job-cli-oomd.scope",
		"--target", "agent-01",
		"--session", "sess-cli-1",
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "go", "test", "./...",
	}, Options{
		Stdout:          &outOOMD,
		Stderr:          &errOOMD,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS: "linux",
			CommandRunner: cliFakeRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
						return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=before1\n"}, nil
					}
					return platform.ExecResult{
						ExitCode: 0,
						Stdout:   oomdKillTS + " host systemd-oomd[42]: Killed /user.slice/user-" + uidStr + ".slice/user@" + uidStr + ".service/agent.slice/agent-work.slice/agent-work-jobs.slice/agent-job-cli-oomd.scope due to memory pressure being 70% > 60%\n",
					}, nil
				}
				oomdKillTS = time.Now().UTC().Format(time.RFC3339Nano)
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		},
	})
	if runErr == nil {
		t.Fatalf("run-job exited 0 on killed job, want non-zero failure")
	}
	if !strings.Contains(errOOMD.String(), "systemd-oomd") || !strings.Contains(errOOMD.String(), "agentctl attach agent-01 sess-cli-1") {
		t.Fatalf("run-job stderr missing oomd warning/resume: %q", errOOMD.String())
	}
	defaultLog := filepath.Join(stateHome, "agent-workstation-kit", "memory-kills.jsonl")
	records, err := resourcelimits.NewKillLogger(defaultLog).ReadAll(t.Context())
	if err != nil || len(records) != 1 || records[0].Source != resourcelimits.KillSourceOOMD {
		t.Fatalf("run-job kill log = %+v (%v), want 1 systemd-oomd record", records, err)
	}

	// 1b. Linux `wskit resource-limits run-job --apply` with kernel OOM journal kill.
	kernLog := filepath.Join(realTempDir(t), "kern.jsonl")
	var outKern, errKern bytes.Buffer
	var kernKillTS string
	kernErr := Execute(t.Context(), []string{
		"resource-limits", "run-job", "--apply", "--plain",
		"--unit-name", "agent-job-cli-kern.scope",
		"--target", "agent-01",
		"--session", "sess-cli-kern",
		"--log-path", kernLog,
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "cargo", "test",
	}, Options{
		Stdout:          &outKern,
		Stderr:          &errKern,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS: "linux",
			CommandRunner: cliFakeRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
						return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=before2\n"}, nil
					}
					return platform.ExecResult{
						ExitCode: 0,
						Stdout:   kernKillTS + " host systemd[4523]: agent-job-cli-kern.scope: Failed with result 'oom-kill'.\n",
					}, nil
				}
				kernKillTS = time.Now().UTC().Format(time.RFC3339Nano)
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		},
	})
	if kernErr == nil {
		t.Fatalf("run-job exited 0 on kernel-oom job, want non-zero")
	}
	if !strings.Contains(errKern.String(), string(resourcelimits.KillSourceKernelOOM)) || !strings.Contains(errKern.String(), "agentctl attach agent-01 sess-cli-kern") {
		t.Fatalf("run-job stderr missing kernel-oom warning/resume: %q", errKern.String())
	}
	kernRecs, err := resourcelimits.NewKillLogger(kernLog).ReadAll(t.Context())
	if err != nil || len(kernRecs) != 1 || kernRecs[0].Source != resourcelimits.KillSourceKernelOOM {
		t.Fatalf("kernel-oom kill log = %+v (%v), want 1 kernel-oom record", kernRecs, err)
	}
	_ = linux.AgentJobsSliceName

	// 2. Linux `wskit resource-limits run-job --apply` with plain external exit 137 (no
	//    cgroup OOM, no journal OOM/oomd, no runner stop) MUST NOT log a false kill.
	plainLog := filepath.Join(realTempDir(t), "plain.jsonl")
	var outPlain, errPlain bytes.Buffer
	_ = Execute(t.Context(), []string{
		"resource-limits", "run-job", "--apply", "--plain",
		"--unit-name", "agent-job-cli-plain.scope",
		"--target", "agent-01",
		"--session", "sess-cli-2",
		"--log-path", plainLog,
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "sleep", "10",
	}, Options{
		Stdout:          &outPlain,
		Stderr:          &errPlain,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS: "linux",
			CommandRunner: cliFakeRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: ""}, nil
				}
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		},
	})
	if recs, err := resourcelimits.NewKillLogger(plainLog).ReadAll(t.Context()); err != nil || len(recs) != 0 {
		t.Fatalf("plain external exit 137 logged false kill records: %+v (%v)", recs, err)
	}

	// 3. macOS `wskit resource-limits pressure-check --apply --approve-plan` at critical pressure stops
	//    newest verified job, writes private user kill log, and surfaces warning with resume command.
	macLog := filepath.Join(realTempDir(t), "mac-kills.jsonl")
	var sigs []unix.Signal
	var outMac, errMac bytes.Buffer
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	aliveNew := true
	approveNew := darwin.JobIdentityDigest(darwin.TrackedJob{
		JobID:     "job-new",
		PID:       2222,
		StartedAt: t0.Add(time.Minute),
		Command:   "cargo build",
	})
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", approveNew, "--plain",
		"--log-path", macLog,
		"--job", "job-old|1111|" + t0.Format(time.RFC3339) + "|sess-mac|orca resume sess-mac|go test",
		"--job", "job-new|2222|" + t0.Add(time.Minute).Format(time.RFC3339) + "|sess-mac|orca resume sess-mac|cargo build",
	}, Options{
		Stdout:          &outMac,
		Stderr:          &errMac,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					if pid == 2222 && aliveNew {
						return darwin.ProcessIdentity{PID: 2222, StartedAt: t0.Add(time.Minute), Command: "cargo build"}, true, nil
					}
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					sigs = append(sigs, sig)
					if sig == unix.SIGTERM {
						aliveNew = false
					}
					return nil
				},
			},
		},
	}); err != nil {
		t.Fatalf("pressure-check failed: %v (stderr=%q)", err, errMac.String())
	}
	if len(sigs) == 0 || sigs[0] != unix.SIGTERM {
		t.Fatalf("pressure-check did not send SIGTERM: %v", sigs)
	}
	if !strings.Contains(errMac.String(), "macos-critical-memory-pressure") || !strings.Contains(errMac.String(), "orca resume sess-mac") {
		t.Fatalf("pressure-check stderr missing stop warning/resume: %q", errMac.String())
	}
	macRecs, err := resourcelimits.NewKillLogger(macLog).ReadAll(t.Context())
	if err != nil || len(macRecs) != 1 || macRecs[0].Scope != "job-new" || macRecs[0].Source != resourcelimits.KillSourceDarwinCriticalPressure {
		t.Fatalf("mac kill log = %+v (%v), want 1 job-new record", macRecs, err)
	}

	// 4. Log write failure in `pressure-check --apply` STILL surfaces warning on stderr!
	badDir := realTempDir(t)
	badLog := filepath.Join(badDir, "bad-link.jsonl")
	if err := os.Symlink(filepath.Join(badDir, "target.jsonl"), badLog); err != nil {
		t.Fatal(err)
	}
	var outBad, errBad bytes.Buffer
	aliveBad := true
	approveBad := darwin.JobIdentityDigest(darwin.TrackedJob{
		JobID:     "job-bad",
		PID:       3333,
		StartedAt: t0,
		Command:   "cargo test",
	})
	badErr := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", approveBad, "--plain",
		"--log-path", badLog,
		"--job", "job-bad|3333|" + t0.Format(time.RFC3339) + "|sess-bad|orca resume sess-bad|cargo test",
	}, Options{
		Stdout:          &outBad,
		Stderr:          &errBad,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					if pid == 3333 && aliveBad {
						return darwin.ProcessIdentity{PID: 3333, StartedAt: t0, Command: "cargo test"}, true, nil
					}
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					if sig == unix.SIGTERM {
						aliveBad = false
					}
					return nil
				},
			},
		},
	})
	if badErr == nil {
		t.Fatalf("pressure-check with symlink log succeeded, want error")
	}
	if !strings.Contains(errBad.String(), "orca resume sess-bad") {
		t.Fatalf("log error suppressed pressure-check warning on stderr: %q", errBad.String())
	}
}
