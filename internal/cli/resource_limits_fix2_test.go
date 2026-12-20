package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func TestFix2_B2_CLIApplyAndRevertPreviewNotStub(t *testing.T) {
	t.Parallel()

	for _, verb := range []string{"apply", "revert"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()
			r := execute(t, "resource-limits", verb)
			if errors.Is(r.err, ErrNotImplemented) {
				t.Fatalf("B2: wskit resource-limits %s is still a stub: err=%v stderr=%q", verb, r.err, r.stderr)
			}
			if r.err != nil {
				t.Fatalf("B2: wskit resource-limits %s preview failed: err=%v stderr=%q", verb, r.err, r.stderr)
			}
		})
	}
}

func TestFix2_H7_RunJobPreviewsByDefaultWithZeroLaunches(t *testing.T) {
	t.Parallel()

	payloadLaunched := false
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) > 0 && filepath.Base(argv[0]) == "systemctl" {
			return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
		}
		payloadLaunched = true
		return platform.ExecResult{Stdout: "should-not-run\n"}, nil
	})
	var out, errOut bytes.Buffer
	err := Execute(context.Background(), []string{
		"resource-limits", "run-job", "--scope-name", "wskit-preview-job.scope", "--", "echo", "hello",
	}, Options{
		Stdin:                strings.NewReader(""),
		Stdout:               &out,
		Stderr:               &errOut,
		Getenv:               func(string) string { return "" },
		Version:              testVersion,
		ResourceLimitsRunner: runner,
	})
	if err != nil {
		t.Fatalf("H7: run-job preview failed: %v stderr=%q", err, errOut.String())
	}
	if payloadLaunched {
		t.Fatalf("H7: run-job preview executed payload without --apply; calls=%v", runner.Calls())
	}
	if !strings.Contains(out.String(), "PREVIEW") || !strings.Contains(out.String(), "--apply") {
		t.Fatalf("H7: run-job preview output missing preview notice:\n%s", out.String())
	}
}

func TestFix2_H8_WorkflowPlanValidatesAndPreservesResources(t *testing.T) {
	t.Parallel()

	t.Run("plan --json rejects invalid macos_agent_qos", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "bad-qos.toml")
		if err := os.WriteFile(cfgPath, []byte("[resources]\nmacos_agent_qos = \"turbo\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := execute(t, "plan", "--unit", "resource-limits", "--platform", "macos-26", "--config", cfgPath, "--json")
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Fatalf("H8: plan --json accepted invalid macos_agent_qos=turbo: exit=%d err=%v stdout=%s", ExitCodeFor(r.err), r.err, r.stdout)
		}
	})

	t.Run("exported plan preserves resource opt-out on --plan-file inspection", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // private plan export dir
			t.Fatal(err)
		}
		cfgPath := filepath.Join(dir, "optout.toml")
		if err := os.WriteFile(cfgPath, []byte("[resources]\nagent_jobs_in_ceiling = false\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		exportPath := filepath.Join(dir, "exported.json")
		r1 := execute(t, "plan", "--unit", "resource-limits", "--platform", "ubuntu-24.04", "--config", cfgPath, "--export-plan", exportPath, "--json")
		if r1.err != nil {
			t.Fatalf("export plan: %v stderr=%q", r1.err, r1.stderr)
		}
		// Inspect exported plan in text mode WITHOUT --config.
		r2 := execute(t, "plan", "--plan-file", exportPath)
		if r2.err != nil {
			t.Fatalf("inspect exported plan: %v stderr=%q", r2.err, r2.stderr)
		}
		if !strings.Contains(r2.stdout, "agent_jobs_in_ceiling = false") {
			t.Fatalf("H8: --plan-file inspection lost saved opt-out:\n%s", r2.stdout)
		}
	})
}

func TestFix2_M4_MacOSAllowlistAndTaskpolicyExecutable(t *testing.T) {
	t.Parallel()

	if err := validateRestartAllowlistTarget(platform.Darwin, "com.apple.Dock.agent"); err != nil {
		t.Fatalf("M4: registered macOS agent com.apple.Dock.agent refused: %v", err)
	}
	if err := validateRestartAllowlistTarget(platform.Darwin, "com.apple.Spotlight"); err == nil {
		t.Fatalf("M4: unregistered com.apple.Spotlight should be refused")
	}
	jr := &darwin.QoSJobRunner{QoS: darwin.QoSUtility}
	argv, err := jr.BuildArgv([]string{"/usr/bin/true"})
	if err != nil {
		t.Fatalf("BuildArgv: %v", err)
	}
	if !slices.Contains(argv, darwin.TaskpolicyBin) {
		t.Fatalf("M4: argv = %v, want %s", argv, darwin.TaskpolicyBin)
	}
}

type fix2StubContainment struct {
	onRun func(spec platform.LaunchSpec) (contract.CommandResult, error)
}

func (c *fix2StubContainment) NameFor(runID contract.RunID, seq int) (string, error) {
	return fmt.Sprintf("wskit-fix2-%s-%d", runID, seq), nil
}

func (c *fix2StubContainment) Run(_ context.Context, spec platform.LaunchSpec, onSupervisor func(platform.LaunchAck) error) (contract.CommandResult, error) {
	if onSupervisor != nil {
		if err := onSupervisor(platform.LaunchAck{
			Supervisor: platform.ProcessIdentity{BootID: "test-boot", PID: os.Getpid(), StartTime: "1"},
		}); err != nil {
			return contract.CommandResult{}, err
		}
	}
	if c.onRun != nil {
		return c.onRun(spec)
	}
	return contract.CommandResult{ExitCode: 0}, nil
}

func (c *fix2StubContainment) Empty(_ context.Context, _ string, _ platform.EmptyOptions) error {
	return nil
}

type fix2StubInspector struct{}

func (fix2StubInspector) Self(_ context.Context) (platform.ProcessIdentity, error) {
	return platform.ProcessIdentity{BootID: "test-boot", PID: os.Getpid(), StartTime: "1"}, nil
}

func (fix2StubInspector) Alive(_ context.Context, _ platform.ProcessIdentity) (bool, error) {
	return false, nil
}

func TestFix2_B2_CLIEndToEndApplyVerifyRevertAndInterruptedRevertRecovery(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux systemd root-flow journey test")
	}

	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test root
		t.Fatal(err)
	}
	fsRoot := filepath.Join(base, "root")
	journalDir := filepath.Join(base, "journal")
	hostLock := filepath.Join(base, "lock", "host.lock")
	userHome := "/srv/lab-user"
	targetUID := 1001

	// Pre-create fixture cgroup v2 hierarchy, /proc, /run/user/1001/bus, /etc/systemd/user,
	// and a pre-existing rootless Docker daemon.json with custom keys and 0640 mode.
	for _, dir := range []string{
		filepath.Join(fsRoot, "etc/systemd/user"),
		filepath.Join(fsRoot, "run/user", strconv.Itoa(targetUID)),
		filepath.Join(fsRoot, "sys/fs/cgroup/user.slice/user-1001.slice/user@1001.service"),
		filepath.Join(fsRoot, "proc"),
		filepath.Join(fsRoot, "srv/lab-user/.config/docker"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // synthetic fsRoot
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(fsRoot, "sys/fs/cgroup/cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil { //nolint:gosec // synthetic fsRoot
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fsRoot, "run/user", strconv.Itoa(targetUID), "bus"), nil, 0o600); err != nil { //nolint:gosec // synthetic fsRoot
		t.Fatal(err)
	}
	origDaemon := []byte("{\n  \"log-driver\": \"json-file\"\n}\n")
	dockerRel := "srv/lab-user/.config/docker/daemon.json"
	dockerHostPath := filepath.Join(fsRoot, dockerRel)
	if err := os.WriteFile(dockerHostPath, origDaemon, 0o640); err != nil { //nolint:gosec // synthetic fsRoot
		t.Fatal(err)
	}
	if err := os.Chmod(dockerHostPath, 0o640); err != nil { //nolint:gosec // exact pre-existing mode
		t.Fatal(err)
	}

	// Runner that reads real drop-ins under fsRoot and enforces world/other readability.
	sysRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
			unitName := argv[len(argv)-1]
			if unitName == linux.AgentWorkSlice {
				return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
			}
			dropIn := filepath.Join(fsRoot, "etc/systemd/user", unitName+".d", linux.DropInFileName)
			memHigh, memMax, cpuQuota, restart, slice := "infinity", "infinity", "infinity", "no", "app.slice"
			if dInfo, derr := os.Stat(filepath.Dir(dropIn)); derr == nil && dInfo.Mode().Perm()&0o005 == 0o005 {
				if fInfo, ferr := os.Stat(dropIn); ferr == nil && fInfo.Mode().Perm()&0o004 == 0o004 {
					raw, _ := os.ReadFile(dropIn) //nolint:gosec // synthetic fsRoot
					for _, line := range strings.Split(string(raw), "\n") {
						k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
						if !ok {
							continue
						}
						switch k {
						case "MemoryHigh":
							if b, perr := linux.ParseSystemdSize(v); perr == nil {
								memHigh = strconv.FormatUint(b, 10)
							}
						case "MemoryMax":
							if b, perr := linux.ParseSystemdSize(v); perr == nil {
								memMax = strconv.FormatUint(b, 10)
							}
						case "CPUQuota":
							if pct, perr := linux.ParseCPUQuotaPercent(v); perr == nil {
								cpuQuota = strconv.Itoa(pct*10) + "ms"
							}
						case "Restart":
							restart = v
						case "Slice":
							slice = v
						}
					}
				}
			}
			return platform.ExecResult{
				Stdout: "LoadState=loaded\nActiveState=active\nMemoryCurrent=33554432\nCPUUsageNSec=100000000\n" +
					"MemoryHigh=" + memHigh + "\nMemoryMax=" + memMax + "\nCPUQuotaPerSecUSec=" + cpuQuota +
					"\nRestart=" + restart + "\nSlice=" + slice + "\n",
			}, nil
		}
		return platform.ExecResult{}, nil
	})

	wantBusAddr := "unix:path=" + filepath.Join(fsRoot, "run/user", strconv.Itoa(targetUID), "bus")
	cont := &fix2StubContainment{
		onRun: func(spec platform.LaunchSpec) (contract.CommandResult, error) {
			if len(spec.Argv) > 0 && filepath.Base(spec.Argv[0]) == "systemctl" && slices.Contains(spec.Argv, "daemon-reload") {
				if !slices.Contains(spec.Env, "DBUS_SESSION_BUS_ADDRESS="+wantBusAddr) {
					return contract.CommandResult{ExitCode: 1}, fmt.Errorf("missing target bus env %q in %v", wantBusAddr, spec.Env)
				}
			}
			return contract.CommandResult{ExitCode: 0}, nil
		},
	}

	makeOpts := func(fault engine.FaultFunc) Options {
		uid := targetUID
		return Options{
			Stdin:                strings.NewReader(""),
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: sysRunner,
			// ResolveRootStep is deliberately NIL so defaultResolveRootStep runs!
			RootRuntime: &RootRuntime{
				OS:           platform.Linux,
				FSRoot:       fsRoot,
				JournalDir:   journalDir,
				HostLock:     hostLock,
				TargetUID:    &uid,
				UserHome:     userHome,
				ProcRoot:     filepath.Join(fsRoot, "proc"),
				CgroupRoot:   filepath.Join(fsRoot, "sys/fs/cgroup"),
				RunUserRoot:  filepath.Join(fsRoot, "run/user"),
				SimulateRoot: true,
				Containment:  cont,
				Inspector:    fix2StubInspector{},
				Fault:        fault,
			},
		}
	}

	runCLI := func(fault engine.FaultFunc, args ...string) result {
		var out, errOut bytes.Buffer
		opts := makeOpts(fault)
		opts.Stdout = &out
		opts.Stderr = &errOut
		err := Execute(context.Background(), args, opts)
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	// 1. Unapproved apply must exit 3 and mutate nothing.
	unapproved := runCLI(nil, "resource-limits", "apply", "--apply")
	if ExitCodeFor(unapproved.err) != contract.ExitPersonMustAct {
		t.Fatalf("unapproved apply exit = %d (%v), want 3", ExitCodeFor(unapproved.err), unapproved.err)
	}
	dropInPath := filepath.Join(fsRoot, "etc/systemd/user/wireplumber.service.d/50-agent-workstation-kit.conf")
	if _, err := os.Stat(dropInPath); !os.IsNotExist(err) {
		t.Fatalf("unapproved apply wrote drop-in %s", dropInPath)
	}

	// 2. Preview + stage root plan in instance 1.
	prev := runCLI(nil, "resource-limits", "apply", "--json")
	if prev.err != nil {
		t.Fatalf("apply preview/stage failed: %v stderr=%q", prev.err, prev.stderr)
	}
	var applyPrev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(prev.stdout), &applyPrev); err != nil {
		t.Fatalf("decode apply preview JSON: %v\n%s", err, prev.stdout)
	}
	if !applyPrev.Staged || len(applyPrev.ApprovalPhrase) != 12 {
		t.Fatalf("expected staged 12-char phrase, got staged=%t phrase=%q", applyPrev.Staged, applyPrev.ApprovalPhrase)
	}

	// 3. Approved root apply in separate instance 2.
	applied := runCLI(nil, "resource-limits", "apply", "--apply", "--approve-plan", applyPrev.ApprovalPhrase, "--json")
	if applied.err != nil {
		t.Fatalf("approved apply failed: %v stderr=%q stdout=%q", applied.err, applied.stderr, applied.stdout)
	}
	// Check B3 readability on newly created drop-in and parent directory.
	fi, err := os.Stat(dropInPath)
	if err != nil {
		t.Fatalf("stat applied drop-in: %v", err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("drop-in mode = %04o, want 0644", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Dir(dropInPath))
	if err != nil {
		t.Fatalf("stat drop-in dir: %v", err)
	}
	if di.Mode().Perm() != 0o755 {
		t.Fatalf("drop-in dir mode = %04o, want 0755", di.Mode().Perm())
	}
	// Pre-existing daemon.json preserves 0640 mode and custom key while adding cgroup-parent.
	dfi, err := os.Stat(dockerHostPath)
	if err != nil {
		t.Fatalf("stat daemon.json: %v", err)
	}
	if dfi.Mode().Perm() != 0o640 {
		t.Fatalf("pre-existing daemon.json mode = %04o, want preserved 0640", dfi.Mode().Perm())
	}
	afterDaemon, err := os.ReadFile(dockerHostPath) //nolint:gosec // synthetic fsRoot
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterDaemon), `"cgroup-parent": "agent-work.slice"`) || !strings.Contains(string(afterDaemon), `"log-driver": "json-file"`) {
		t.Fatalf("daemon.json missing expected keys:\n%s", afterDaemon)
	}

	// 4. Verify in instance 3.
	verified := runCLI(nil, "resource-limits", "verify", "--json")
	if verified.err != nil {
		t.Fatalf("verify after apply failed: %v stderr=%q stdout=%q", verified.err, verified.stderr, verified.stdout)
	}

	// 5. Preview + stage receipt-backed revert in instance 4.
	revPrev := runCLI(nil, "resource-limits", "revert", "--json")
	if revPrev.err != nil {
		t.Fatalf("revert preview/stage failed: %v stderr=%q", revPrev.err, revPrev.stderr)
	}
	var revResp resourceLimitsRevertPreviewResponse
	if err := json.Unmarshal([]byte(revPrev.stdout), &revResp); err != nil {
		t.Fatalf("decode revert preview JSON: %v\n%s", err, revPrev.stdout)
	}
	if !revResp.Staged || !revResp.HasReceipt || len(revResp.ApprovalPhrase) != 12 {
		t.Fatalf("expected staged receipt-backed revert, got %+v", revResp)
	}

	// 6. Interrupt approved revert mid-flight at PointApplied in instance 5.
	type crashSentinel struct{}
	var crashed bool
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(crashSentinel); ok {
					crashed = true
					return
				}
				panic(r)
			}
		}()
		_ = runCLI(func(pt engine.Point) {
			if pt == engine.PointApplied {
				panic(crashSentinel{})
			}
		}, "resource-limits", "revert", "--apply", "--approve-plan", revResp.ApprovalPhrase)
	}()
	if !crashed {
		t.Fatal("expected simulated crash at PointApplied during root revert")
	}

	// 7. Subsequent apply is blocked by unfinished OpRevert (exit 4).
	blocked := runCLI(nil, "resource-limits", "apply", "--apply", "--approve-plan", applyPrev.ApprovalPhrase)
	if ExitCodeFor(blocked.err) != contract.ExitRecoveryBlocks {
		t.Fatalf("post-crash apply exit = %d (%v), want exit 4", ExitCodeFor(blocked.err), blocked.err)
	}

	// 8. Resume recovers the interrupted revert to completion cleanly.
	opts := makeOpts(nil)
	eng, err := opts.newRootEngine()
	if err != nil {
		t.Fatalf("newRootEngine for resume: %v", err)
	}
	u := opts.newResourceLimitsUnit(platform.Linux, false)
	rec, err := eng.Resume(context.Background(), nil, engine.ResumeOptions{
		ResolveRootUnit: func(_ context.Context, id contract.UnitID) (engine.RootUnit, error) {
			if id != u.ID() {
				return nil, fmt.Errorf("unexpected unit %s", id)
			}
			return u, nil
		},
	})
	if err != nil {
		t.Fatalf("Resume interrupted revert failed: %v", err)
	}
	if rec.Action != engine.ResumeReapplied {
		t.Fatalf("Resume action = %s, want %s", rec.Action, engine.ResumeReapplied)
	}
	if _, err := os.Stat(dropInPath); !os.IsNotExist(err) {
		t.Fatalf("drop-in %s still present after resumed revert", dropInPath)
	}
	restoredDaemon, err := os.ReadFile(dockerHostPath) //nolint:gosec // synthetic fsRoot
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restoredDaemon, origDaemon) {
		t.Fatalf("daemon.json not restored byte-for-byte:\ngot:\n%s\nwant:\n%s", restoredDaemon, origDaemon)
	}

	// 9. Verify `wskit setup --unit resource-limits --apply --approve-plan` also resolves via defaultResolveRootStep.
	prev2 := runCLI(nil, "resource-limits", "apply", "--json")
	if prev2.err != nil {
		t.Fatalf("re-stage apply failed: %v", prev2.err)
	}
	var applyPrev2 resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(prev2.stdout), &applyPrev2); err != nil {
		t.Fatal(err)
	}
	setupRes := runCLI(nil, "setup", "--unit", "resource-limits", "--apply", "--approve-plan", applyPrev2.ApprovalPhrase)
	if setupRes.err != nil {
		t.Fatalf("wskit setup --unit resource-limits --apply failed: %v stderr=%q", setupRes.err, setupRes.stderr)
	}
}

func TestFix2_H1_AgentSettingsBundleEndToEndLaunch(t *testing.T) {
	t.Parallel()

	boolPtr := func(v bool) *bool { return &v }
	for _, tc := range []struct {
		name       string
		tier       string
		optIn      *bool
		targetOS   string
		macQoS     string
		wantWrap   string
		wantDirect bool
	}{
		{
			name:     "standard tier linux enters agent-work.slice",
			tier:     "standard",
			targetOS: platform.Linux,
			wantWrap: "--slice=agent-work.slice",
		},
		{
			name:     "full tier linux enters agent-work.slice",
			tier:     "full",
			targetOS: platform.Linux,
			wantWrap: "--slice=agent-work.slice",
		},
		{
			name:     "standard tier macos uses configured taskpolicy QoS",
			tier:     "standard",
			targetOS: platform.Darwin,
			macQoS:   "background",
			wantWrap: darwin.TaskpolicyBin,
		},
		{
			name:       "standard tier opted out launches directly without ceiling",
			tier:       "standard",
			optIn:      boolPtr(false),
			targetOS:   platform.Linux,
			wantDirect: true,
		},
		{
			name:       "minimal tier launches directly without ceiling",
			tier:       "minimal",
			targetOS:   platform.Linux,
			wantDirect: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bundle, err := agentsettings.MergeAgentSettingsBundle([]byte(`{"theme":"dark"}`), agentsettings.BundleOptions{
				Tier:               tc.tier,
				AgentJobsInCeiling: tc.optIn,
				MacOSAgentQoS:      tc.macQoS,
			})
			if err != nil {
				t.Fatalf("MergeAgentSettingsBundle: %v", err)
			}
			runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
				if len(argv) > 0 && filepath.Base(argv[0]) == "systemctl" {
					return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
				}
				return platform.ExecResult{Stdout: "ran\n"}, nil
			})
			var out, errOut bytes.Buffer
			err = LaunchAgentJobFromSettings(context.Background(), Options{
				Stdin:                strings.NewReader(""),
				Stdout:               &out,
				Stderr:               &errOut,
				Getenv:               func(string) string { return "" },
				Version:              testVersion,
				ResourceLimitsRunner: runner,
				RootRuntime:          &RootRuntime{OS: tc.targetOS},
			}, bundle, "wskit-h1-test.scope", []string{"go", "test", "./..."})
			if err != nil {
				t.Fatalf("LaunchAgentJobFromSettings failed: %v stderr=%q", err, errOut.String())
			}
			calls := runner.Calls()
			if len(calls) == 0 {
				t.Fatal("expected payload execution")
			}
			last := calls[len(calls)-1]
			if tc.wantDirect {
				if slices.Contains(last, "--slice=agent-work.slice") || slices.Contains(last, darwin.TaskpolicyBin) {
					t.Fatalf("opted-out/minimal launch unexpectedly wrapped payload: %v", last)
				}
				if !slices.Equal(last, []string{"go", "test", "./..."}) {
					t.Fatalf("direct call = %v, want [go test ./...]", last)
				}
				return
			}
			if !slices.Contains(last, tc.wantWrap) {
				t.Fatalf("wrapped call = %v, want %q", last, tc.wantWrap)
			}
			if tc.macQoS != "" && !slices.Contains(last, tc.macQoS) {
				t.Fatalf("macOS wrapped call = %v, want QoS %q", last, tc.macQoS)
			}
		})
	}
}

func TestFix2_H5_MacOSDeferredApplyAndVerifyConfirmation(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test root
		t.Fatal(err)
	}
	fsRoot := filepath.Join(base, "root")
	appsDir := filepath.Join(fsRoot, "Applications")
	dockerApp := filepath.Join(appsDir, "Docker.app")
	if err := os.MkdirAll(dockerApp, 0o755); err != nil { //nolint:gosec // synthetic app bundle
		t.Fatal(err)
	}

	memBytes := strconv.FormatInt(16*1024*1024*1024, 10)
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && filepath.Base(argv[0]) == "docker" && argv[1] == "--context" && argv[2] == "desktop-linux" {
			return platform.ExecResult{Stdout: "Docker Desktop\t" + memBytes + "\n"}, nil
		}
		return platform.ExecResult{}, exec.ErrNotFound
	})
	runCLI := func(args ...string) result {
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), args, Options{
			Stdin:                strings.NewReader(""),
			Stdout:               &out,
			Stderr:               &errOut,
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: runner,
			RootRuntime: &RootRuntime{
				OS:                   platform.Darwin,
				FSRoot:               fsRoot,
				JournalDir:           filepath.Join(base, "journal"),
				HostLock:             filepath.Join(base, "lock", "host.lock"),
				DockerDesktopAppPath: dockerApp,
				OrbStackAppPath:      filepath.Join(appsDir, "OrbStack.app"),
				SimulateRoot:         true,
				Containment:          &fix2StubContainment{},
				Inspector:            fix2StubInspector{},
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	prev := runCLI("resource-limits", "apply", "--json")
	if prev.err != nil {
		t.Fatalf("macOS preview/stage failed: %v stderr=%q", prev.err, prev.stderr)
	}
	var applyPrev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(prev.stdout), &applyPrev); err != nil {
		t.Fatalf("decode macOS preview JSON: %v", err)
	}

	// Apply while Docker Desktop is still at 16 GiB (> 8 GiB cap): deferred exit 3, NOT failure!
	applied := runCLI("resource-limits", "apply", "--apply", "--approve-plan", applyPrev.ApprovalPhrase)
	if ExitCodeFor(applied.err) != contract.ExitPersonMustAct {
		t.Fatalf("macOS deferred apply exit = %d (%v), want exit 3", ExitCodeFor(applied.err), applied.err)
	}

	// Operator updates Docker Desktop cap to 8 GiB -> verify now confirms!
	memBytes = strconv.FormatInt(8*1024*1024*1024, 10)
	verified := runCLI("resource-limits", "verify", "--json")
	if verified.err != nil {
		t.Fatalf("macOS verify after cap update failed: %v stderr=%q stdout=%q", verified.err, verified.stderr, verified.stdout)
	}
	if !strings.Contains(verified.stdout, `"outcome":"verified"`) {
		t.Fatalf("expected verified outcome JSON, got:\n%s", verified.stdout)
	}
}

func TestFix2_H8_LocalWorkflowPlanMeasuresLiveHostNotPreviewOnly(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux local measurement test")
	}
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" && argv[len(argv)-1] == "wireplumber.service" {
			return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\nMemoryCurrent=41943040\n"}, nil
		}
		return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\nMemoryCurrent=0\n"}, nil
	})
	var out, errOut bytes.Buffer
	err := Execute(context.Background(), []string{"plan", "--unit", "resource-limits"}, Options{
		Stdin:                strings.NewReader(""),
		Stdout:               &out,
		Stderr:               &errOut,
		Getenv:               func(string) string { return "" },
		Version:              testVersion,
		ResourceLimitsRunner: runner,
	})
	if err != nil {
		t.Fatalf("local plan failed: %v stderr=%q", err, errOut.String())
	}
	if strings.Contains(out.String(), "preview only (target host not queried)") {
		t.Fatalf("H8: local workflow plan skipped measurement:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "40 MiB") {
		t.Fatalf("H8: local workflow plan missing measured wireplumber usage:\n%s", out.String())
	}
}
