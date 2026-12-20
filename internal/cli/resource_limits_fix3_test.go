package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestFix3_H8_DuplicateOverrideAliasesRejectedBeforeExportInJSONAndText(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // private plan export dir
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "dup-overrides.toml")
	cfgContent := `
[resources.desktop_service_overrides]
"wireplumber.memory_max" = "1M"
"wireplumber.service.memory_max" = "768M"
`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	exportPath := filepath.Join(dir, "should-not-exist.json")

	rJSON := execute(t, "plan", "--unit", "resource-limits", "--platform", "ubuntu-24.04", "--config", cfgPath, "--export-plan", exportPath, "--json")
	if ExitCodeFor(rJSON.err) != contract.ExitRefused {
		t.Fatalf("H8: plan --json accepted duplicate alias overrides: exit=%d err=%v stdout=%s", ExitCodeFor(rJSON.err), rJSON.err, rJSON.stdout)
	}
	if _, err := os.Stat(exportPath); !os.IsNotExist(err) {
		t.Fatalf("H8: export file %s was created despite duplicate alias overrides", exportPath)
	}

	rText := execute(t, "plan", "--unit", "resource-limits", "--platform", "ubuntu-24.04", "--config", cfgPath)
	if ExitCodeFor(rText.err) != contract.ExitRefused {
		t.Fatalf("H8: plan text accepted duplicate alias overrides: exit=%d err=%v stdout=%s", ExitCodeFor(rText.err), rText.err, rText.stdout)
	}

	rUnit := execute(t, "resource-limits", "plan", "--platform", "ubuntu-24.04", "--config", cfgPath, "--json")
	if ExitCodeFor(rUnit.err) != contract.ExitRefused {
		t.Fatalf("H8: resource-limits plan accepted duplicate alias overrides: exit=%d err=%v stdout=%s", ExitCodeFor(rUnit.err), rUnit.err, rUnit.stdout)
	}
}

func TestFix3_B2_CLIResumeRecoversBothInterruptedRevertWindows(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux systemd root-flow test")
	}

	setupFixture := func(t *testing.T) (
		fsRoot, journalDir, dropInPath, dockerHostPath string,
		origDaemon []byte,
		runCLI func(fault engine.FaultFunc, args ...string) result,
	) {
		t.Helper()
		base := t.TempDir()
		if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test dir
			t.Fatal(err)
		}
		fsRoot = filepath.Join(base, "root")
		journalDir = filepath.Join(base, "journal")
		hostLock := filepath.Join(base, "lock", "host.lock")
		targetUID := 1001
		userHome := "/srv/lab-user"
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
		origDaemon = []byte("{\n  \"log-driver\": \"json-file\"\n}\n")
		dockerHostPath = filepath.Join(fsRoot, "srv/lab-user/.config/docker/daemon.json")
		if err := os.WriteFile(dockerHostPath, origDaemon, 0o600); err != nil {
			t.Fatal(err)
		}
		dropInPath = filepath.Join(fsRoot, "etc/systemd/user/wireplumber.service.d", linux.DropInFileName)

		sysRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
			if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
				unitName := argv[len(argv)-1]
				if unitName == linux.AgentWorkSlice {
					return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
				}
				dropIn := filepath.Join(fsRoot, "etc/systemd/user", unitName+".d", linux.DropInFileName)
				memHigh, memMax, cpuQuota, restart, slice := "infinity", "infinity", "infinity", "no", "app.slice"
				if raw, err := os.ReadFile(dropIn); err == nil { //nolint:gosec // synthetic fsRoot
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
				return platform.ExecResult{
					Stdout: "LoadState=loaded\nActiveState=active\nMemoryCurrent=33554432\nCPUUsageNSec=100000000\n" +
						"MemoryHigh=" + memHigh + "\nMemoryMax=" + memMax + "\nCPUQuotaPerSecUSec=" + cpuQuota +
						"\nRestart=" + restart + "\nSlice=" + slice + "\n",
				}, nil
			}
			return platform.ExecResult{}, nil
		})

		runCLI = func(fault engine.FaultFunc, args ...string) result {
			uid := targetUID
			var out, errOut bytes.Buffer
			err := Execute(context.Background(), args, Options{
				Stdin:                strings.NewReader(""),
				Stdout:               &out,
				Stderr:               &errOut,
				Getenv:               func(string) string { return "" },
				Version:              testVersion,
				ResourceLimitsRunner: sysRunner,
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
					Containment:  &fix2StubContainment{},
					Inspector:    fix2StubInspector{},
					Fault:        fault,
				},
			})
			return result{err: err, stdout: out.String(), stderr: errOut.String()}
		}
		return fsRoot, journalDir, dropInPath, dockerHostPath, origDaemon, runCLI
	}

	for _, tc := range []struct {
		name       string
		crashPoint engine.Point
	}{
		{name: "crash at PointApplied", crashPoint: engine.PointApplied},
		{name: "crash between verified receipt and revert marker at PointReceipt", crashPoint: engine.PointReceipt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, dropInPath, dockerHostPath, origDaemon, runCLI := setupFixture(t)

			// Stage and apply via CLI.
			prev := runCLI(nil, "resource-limits", "apply", "--json")
			if prev.err != nil {
				t.Fatalf("apply preview: %v stderr=%q", prev.err, prev.stderr)
			}
			var applyPrev resourceLimitsApplyPreviewResponse
			if err := json.Unmarshal([]byte(prev.stdout), &applyPrev); err != nil {
				t.Fatal(err)
			}
			if res := runCLI(nil, "resource-limits", "apply", "--apply", "--approve-plan", applyPrev.ApprovalPhrase); res.err != nil {
				t.Fatalf("apply: %v stderr=%q", res.err, res.stderr)
			}

			// Stage revert via CLI.
			revPrev := runCLI(nil, "resource-limits", "revert", "--json")
			if revPrev.err != nil {
				t.Fatalf("revert preview: %v stderr=%q", revPrev.err, revPrev.stderr)
			}
			var revResp resourceLimitsRevertPreviewResponse
			if err := json.Unmarshal([]byte(revPrev.stdout), &revResp); err != nil {
				t.Fatal(err)
			}

			// Crash revert at tc.crashPoint.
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
					if pt == tc.crashPoint {
						panic(crashSentinel{})
					}
				}, "resource-limits", "revert", "--apply", "--approve-plan", revResp.ApprovalPhrase)
			}()
			if !crashed {
				t.Fatalf("expected crash at %s", tc.crashPoint)
			}

			// Subsequent apply must be blocked with exit 4.
			blocked := runCLI(nil, "resource-limits", "apply", "--apply", "--approve-plan", applyPrev.ApprovalPhrase)
			if ExitCodeFor(blocked.err) != contract.ExitRecoveryBlocks {
				t.Fatalf("post-crash apply exit = %d (%v), want 4", ExitCodeFor(blocked.err), blocked.err)
			}

			// Recover via separate CLI `wskit resume --apply`!
			resumed := runCLI(nil, "resume", "--apply", "--json")
			if resumed.err != nil {
				t.Fatalf("B2: wskit resume --apply failed: %v stderr=%q stdout=%q", resumed.err, resumed.stderr, resumed.stdout)
			}
			if _, err := os.Stat(dropInPath); !os.IsNotExist(err) {
				t.Fatalf("B2: drop-in %s still present after CLI resume", dropInPath)
			}
			gotDaemon, err := os.ReadFile(dockerHostPath) //nolint:gosec // synthetic fsRoot
			if err != nil || !bytes.Equal(gotDaemon, origDaemon) {
				t.Fatalf("B2: daemon.json not restored after CLI resume: got=%q err=%v", gotDaemon, err)
			}

			// After resume completes, `wskit resource-limits revert` MUST NOT offer the revert itself as an apply!
			revAfter := runCLI(nil, "resource-limits", "revert", "--json")
			if revAfter.err != nil {
				t.Fatalf("revert preview after resume: %v stderr=%q", revAfter.err, revAfter.stderr)
			}
			var revAfterResp resourceLimitsRevertPreviewResponse
			if err := json.Unmarshal([]byte(revAfter.stdout), &revAfterResp); err != nil {
				t.Fatal(err)
			}
			if revAfterResp.HasReceipt {
				t.Fatalf("B2: revert offered a receipt (%s) after revert already completed and resumed", revAfterResp.ReceiptRunID)
			}
		})
	}
}

func TestFix3_H5_MacOSApplyEmitsNumberedStepsAndUserAppStaysPending(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test dir
		t.Fatal(err)
	}
	fsRoot := filepath.Join(base, "root")
	// /Applications exists (empty), while Docker.app is ONLY in user's ~/Applications!
	if err := os.MkdirAll(filepath.Join(fsRoot, "Applications"), 0o755); err != nil { //nolint:gosec // synthetic fsRoot
		t.Fatal(err)
	}
	// Create user-only ~/Applications/Docker.app under the current user's real home mirrored in fsRoot.
	curHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	userDockerApp := filepath.Join(fsRoot, strings.TrimPrefix(curHome, "/"), "Applications", "Docker.app")
	if err := os.MkdirAll(userDockerApp, 0o755); err != nil { //nolint:gosec // synthetic fsRoot
		t.Fatal(err)
	}

	// Both docker and orb CLIs are missing.
	runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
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
				OS:           platform.Darwin,
				FSRoot:       fsRoot,
				JournalDir:   filepath.Join(base, "journal"),
				HostLock:     filepath.Join(base, "lock", "host.lock"),
				SimulateRoot: true,
				Containment:  &fix2StubContainment{},
				Inspector:    fix2StubInspector{},
				// Deliberately leave UserHome, DockerDesktopAppPath, OrbStackAppPath UNSET (production shape)!
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	// 1. Verify MUST stay deferred (exit 3) when user-only ~/Applications/Docker.app exists and CLIs are missing.
	v := runCLI("resource-limits", "verify")
	if ExitCodeFor(v.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: macOS verify with user-only ~/Applications/Docker.app and missing CLIs exited %d (%v), want exit 3; stdout=%q",
			ExitCodeFor(v.err), v.err, v.stdout)
	}

	// 2. Approved apply MUST emit the numbered manual hand-over steps to CLI output!
	prev := runCLI("resource-limits", "apply", "--json")
	if prev.err != nil {
		t.Fatalf("macOS preview: %v stderr=%q", prev.err, prev.stderr)
	}
	var applyPrev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(prev.stdout), &applyPrev); err != nil {
		t.Fatal(err)
	}
	applied := runCLI("resource-limits", "apply", "--apply", "--approve-plan", applyPrev.ApprovalPhrase)
	if ExitCodeFor(applied.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: macOS deferred apply exit = %d (%v), want exit 3", ExitCodeFor(applied.err), applied.err)
	}
	combined := applied.stdout + "\n" + applied.stderr
	for _, want := range []string{"1. ", "2. ", "8 GiB", "Docker Desktop"} {
		if !strings.Contains(combined, want) {
			t.Fatalf("H5: approved macOS apply CLI output missing %q:\nstdout=%s\nstderr=%s", want, applied.stdout, applied.stderr)
		}
	}

	// 3. Unknown/missing user home with /Applications present and missing CLIs MUST stay deferred (exit 3).
	unknownFS := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(filepath.Join(unknownFS, "Applications"), 0o755); err != nil { //nolint:gosec // synthetic fsRoot
		t.Fatal(err)
	}
	var uOut, uErr bytes.Buffer
	uRunErr := Execute(context.Background(), []string{"resource-limits", "verify"}, Options{
		Stdin:                strings.NewReader(""),
		Stdout:               &uOut,
		Stderr:               &uErr,
		Getenv:               func(string) string { return "" },
		Version:              testVersion,
		ResourceLimitsRunner: runner,
		RootRuntime: &RootRuntime{
			OS:     platform.Darwin,
			FSRoot: unknownFS, // target home does not exist inside unknownFS -> unknown user Applications!
		},
	})
	if ExitCodeFor(uRunErr) != contract.ExitPersonMustAct {
		t.Fatalf("H5: macOS verify with unknown target home exited %d (%v), want exit 3; stdout=%q",
			ExitCodeFor(uRunErr), uRunErr, uOut.String())
	}

	// 4. Once operator configures Docker Desktop cap to 8 GiB, verify confirms (exit 0)
	// when given the root journal (or an explicit --config); an unprivileged verify
	// without --config stays deferred (exit 3) because it cannot read the staged cap.
	confirmRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && filepath.Base(argv[0]) == "docker" && argv[1] == "--context" && argv[2] == "desktop-linux" {
			return platform.ExecResult{Stdout: "Docker Desktop\t8589934592\n"}, nil
		}
		return platform.ExecResult{}, exec.ErrNotFound
	})
	var unprivOut, unprivErr bytes.Buffer
	unprivRunErr := Execute(context.Background(), []string{"resource-limits", "verify", "--json"}, Options{
		Stdin:                strings.NewReader(""),
		Stdout:               &unprivOut,
		Stderr:               &unprivErr,
		Getenv:               func(string) string { return "" },
		Version:              testVersion,
		ResourceLimitsRunner: confirmRunner,
		RootRuntime: &RootRuntime{
			OS:     platform.Darwin,
			FSRoot: fsRoot,
		},
	})
	if ExitCodeFor(unprivRunErr) != contract.ExitPersonMustAct {
		t.Fatalf("H5: unprivileged macOS verify without --config exited %d (%v), want exit 3 deferred; stdout=%q",
			ExitCodeFor(unprivRunErr), unprivRunErr, unprivOut.String())
	}
	var cOut, cErr bytes.Buffer
	cRunErr := Execute(context.Background(), []string{"resource-limits", "verify", "--json"}, Options{
		Stdin:                strings.NewReader(""),
		Stdout:               &cOut,
		Stderr:               &cErr,
		Getenv:               func(string) string { return "" },
		Version:              testVersion,
		ResourceLimitsRunner: confirmRunner,
		RootRuntime: &RootRuntime{
			OS:           platform.Darwin,
			FSRoot:       fsRoot,
			JournalDir:   filepath.Join(base, "journal"),
			HostLock:     filepath.Join(base, "lock", "host.lock"),
			SimulateRoot: true,
			Containment:  &fix2StubContainment{},
			Inspector:    fix2StubInspector{},
		},
	})
	if cRunErr != nil || !strings.Contains(cOut.String(), `"outcome":"verified"`) {
		t.Fatalf("H5: macOS verify after confirmation failed: err=%v stdout=%q stderr=%q", cRunErr, cOut.String(), cErr.String())
	}
}

func TestFix3_H1_AgentSettingsProductionCLIWiresRunnerAndOptOut(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		tier       string
		optOut     bool
		targetOS   string
		macQoS     string
		wantWrap   string
		wantDirect bool
	}{
		{name: "standard linux", tier: "standard", targetOS: platform.Linux, wantWrap: "--slice=agent-work.slice"},
		{name: "full linux", tier: "full", targetOS: platform.Linux, wantWrap: "--slice=agent-work.slice"},
		{name: "standard macos qos", tier: "standard", targetOS: platform.Darwin, macQoS: "background", wantWrap: darwin.TaskpolicyBin},
		{name: "standard opt-out", tier: "standard", optOut: true, targetOS: platform.Linux, wantDirect: true},
		{name: "minimal direct", tier: "minimal", targetOS: platform.Linux, wantDirect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			settingsPath := filepath.Join(home, ".claude", "settings.json")
			var cfgPath string
			if tc.optOut || tc.macQoS != "" {
				var cfg strings.Builder
				cfg.WriteString("[resources]\n")
				if tc.optOut {
					cfg.WriteString("agent_jobs_in_ceiling = false\n")
				}
				if tc.macQoS != "" {
					cfg.WriteString("macos_agent_qos = \"" + tc.macQoS + "\"\n")
				}
				cfgPath = filepath.Join(home, "cfg.toml")
				if err := os.WriteFile(cfgPath, []byte(cfg.String()), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			applyArgs := []string{"agent-settings", "apply", "--apply", "--tier", tc.tier}
			if cfgPath != "" {
				applyArgs = append(applyArgs, "--config", cfgPath)
			}
			var out, errOut bytes.Buffer
			err := Execute(context.Background(), applyArgs, Options{
				Stdin:  strings.NewReader(""),
				Stdout: &out,
				Stderr: &errOut,
				Getenv: func(k string) string {
					if k == "HOME" {
						return home
					}
					return ""
				},
				Version: testVersion,
			})
			if err != nil {
				t.Fatalf("H1: wskit %v failed: %v stderr=%q", applyArgs, err, errOut.String())
			}
			rawSettings, err := os.ReadFile(settingsPath) //nolint:gosec // test temp dir
			if err != nil {
				t.Fatalf("H1: read rendered settings %s: %v", settingsPath, err)
			}
			// H9: verify arbitrary wrapper is NEVER excluded from Claude sandbox.
			if strings.Contains(string(rawSettings), `"wskit resource-limits run-job *"`) {
				t.Fatalf("H9: rendered settings excluded arbitrary command wrapper from sandbox:\n%s", rawSettings)
			}

			// Launch via production CLI `wskit resource-limits run-job --apply --settings <settingsPath>`.
			runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
				if len(argv) > 0 && filepath.Base(argv[0]) == "systemctl" {
					return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
				}
				return platform.ExecResult{Stdout: "ok\n"}, nil
			})
			var runOut, runErr bytes.Buffer
			err = Execute(context.Background(), []string{
				"resource-limits", "run-job", "--apply", "--settings", settingsPath, "--scope-name", "wskit-h1.scope", "--", "go", "test", "./...",
			}, Options{
				Stdin:  strings.NewReader(""),
				Stdout: &runOut,
				Stderr: &runErr,
				Getenv: func(k string) string {
					if k == "HOME" {
						return home
					}
					return ""
				},
				Version:              testVersion,
				ResourceLimitsRunner: runner,
				RootRuntime:          &RootRuntime{OS: tc.targetOS},
			})
			if err != nil {
				t.Fatalf("H1: run-job --apply failed: %v stderr=%q", err, runErr.String())
			}
			calls := runner.Calls()
			if len(calls) == 0 {
				t.Fatal("H1: expected payload execution")
			}
			last := calls[len(calls)-1]
			if tc.wantDirect {
				if !slices.Equal(last, []string{"go", "test", "./..."}) {
					t.Fatalf("H1: direct launch = %v, want [go test ./...]", last)
				}
				return
			}
			if !slices.Contains(last, tc.wantWrap) {
				t.Fatalf("H1: wrapped launch = %v, want %q", last, tc.wantWrap)
			}
			if tc.macQoS != "" && !slices.Contains(last, tc.macQoS) {
				t.Fatalf("H1: macOS launch = %v, want QoS %q", last, tc.macQoS)
			}
		})
	}
}

func TestFix3_H4_SeparateAdminAndAgentUIDsBindStagingExecutionAndOwnership(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux separate-account root flow test")
	}

	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test dir
		t.Fatal(err)
	}
	fsRoot := filepath.Join(base, "root")
	journalDir := filepath.Join(base, "journal")
	hostLock := filepath.Join(base, "lock", "host.lock")
	for _, dir := range []string{
		filepath.Join(fsRoot, "etc/systemd/user"),
		filepath.Join(fsRoot, "run/user/1000"),
		filepath.Join(fsRoot, "run/user/1001"),
		filepath.Join(fsRoot, "sys/fs/cgroup/user.slice/user-1001.slice/user@1001.service"),
		filepath.Join(fsRoot, "proc"),
		filepath.Join(fsRoot, "srv/lab-admin"),
		filepath.Join(fsRoot, "srv/lab-agent"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // synthetic fsRoot
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(fsRoot, "sys/fs/cgroup/cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil { //nolint:gosec // synthetic fsRoot
		t.Fatal(err)
	}

	cfgPath := filepath.Join(base, "separate-accounts.toml")
	if err := os.WriteFile(cfgPath, []byte("[accounts]\nagent = \"agent-01\"\n[resources]\ndesktop_service_ceilings = true\nagent_jobs_in_ceiling = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherCfgPath := filepath.Join(base, "other-agent.toml")
	if err := os.WriteFile(otherCfgPath, []byte("[accounts]\nagent = \"agent-02\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var probeEnvs [][]string
	var reloadEnvs [][]string
	chownLog := map[string]contract.Owner{}

	sysRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
			unitName := argv[len(argv)-1]
			if unitName == linux.AgentWorkSlice {
				return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
			}
			dropIn := filepath.Join(fsRoot, "etc/systemd/user", unitName+".d", linux.DropInFileName)
			memHigh, memMax, cpuQuota, restart, slice := "infinity", "infinity", "infinity", "no", "app.slice"
			if raw, err := os.ReadFile(dropIn); err == nil { //nolint:gosec // synthetic fsRoot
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
			return platform.ExecResult{
				Stdout: "LoadState=loaded\nActiveState=active\nMemoryCurrent=1048576\nCPUUsageNSec=1000\n" +
					"MemoryHigh=" + memHigh + "\nMemoryMax=" + memMax + "\nCPUQuotaPerSecUSec=" + cpuQuota +
					"\nRestart=" + restart + "\nSlice=" + slice + "\n",
			}, nil
		}
		return platform.ExecResult{}, nil
	})
	envCapturingRunner := &envCaptureRunner{inner: sysRunner, onEnv: func(env []string) {
		mu.Lock()
		probeEnvs = append(probeEnvs, slices.Clone(env))
		mu.Unlock()
	}}

	cont := &fix2StubContainment{
		onRun: func(spec platform.LaunchSpec) (contract.CommandResult, error) {
			mu.Lock()
			reloadEnvs = append(reloadEnvs, slices.Clone(spec.Env))
			mu.Unlock()
			return contract.CommandResult{ExitCode: 0}, nil
		},
	}

	lookupUser := func(name string) (int, int, string, error) {
		switch name {
		case "admin":
			return 1000, 1000, "/srv/lab-admin", nil
		case "agent-01":
			return 1001, 1001, "/srv/lab-agent", nil
		case "agent-02":
			return 1002, 1002, "/srv/lab-agent-2", nil
		default:
			return 0, 0, "", os.ErrNotExist
		}
	}
	lookupUID := func(uid int) (string, int, string, error) {
		switch uid {
		case 1000:
			return "admin", 1000, "/srv/lab-admin", nil
		case 1001:
			return "agent-01", 1001, "/srv/lab-agent", nil
		default:
			return "", 0, "", os.ErrNotExist
		}
	}

	runAsAdminSudo := func(args ...string) result {
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), args, Options{
			Stdin:  strings.NewReader(""),
			Stdout: &out,
			Stderr: &errOut,
			Getenv: func(k string) string {
				if k == "SUDO_UID" {
					return "1000"
				}
				return ""
			},
			Version:              testVersion,
			ResourceLimitsRunner: envCapturingRunner,
			RootRuntime: &RootRuntime{
				OS:           platform.Linux,
				FSRoot:       fsRoot,
				JournalDir:   journalDir,
				HostLock:     hostLock,
				ProcRoot:     filepath.Join(fsRoot, "proc"),
				CgroupRoot:   filepath.Join(fsRoot, "sys/fs/cgroup"),
				RunUserRoot:  filepath.Join(fsRoot, "run/user"),
				SimulateRoot: true,
				Containment:  cont,
				Inspector:    fix2StubInspector{},
				LookupUser:   lookupUser,
				LookupUID:    lookupUID,
				OnChown: func(path string, owner contract.Owner) {
					mu.Lock()
					chownLog[path] = owner
					mu.Unlock()
				},
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	// 1. Stage with admin SUDO_UID=1000 and config naming accounts.agent = "agent-01" (UID 1001).
	prev := runAsAdminSudo("resource-limits", "apply", "--config", cfgPath, "--json")
	if prev.err != nil {
		t.Fatalf("H4: stage failed: %v stderr=%q", prev.err, prev.stderr)
	}
	var applyPrev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(prev.stdout), &applyPrev); err != nil {
		t.Fatal(err)
	}

	// 2. Passing a mismatched agent account config at apply time must be refused (exit 2).
	mismatch := runAsAdminSudo("resource-limits", "apply", "--apply", "--approve-plan", applyPrev.ApprovalPhrase, "--config", otherCfgPath)
	if ExitCodeFor(mismatch.err) != contract.ExitRefused {
		t.Fatalf("H4: mismatched agent config on apply exited %d (%v), want exit 2", ExitCodeFor(mismatch.err), mismatch.err)
	}

	// 3. Approved apply WITHOUT --config (still under admin SUDO_UID=1000) MUST use bound agent-01 (UID 1001)!
	applied := runAsAdminSudo("resource-limits", "apply", "--apply", "--approve-plan", applyPrev.ApprovalPhrase)
	if applied.err != nil {
		t.Fatalf("H4: approved apply failed: %v stderr=%q", applied.err, applied.stderr)
	}

	wantBus := "DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(fsRoot, "run/user/1001/bus")
	adminBus := "DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(fsRoot, "run/user/1000/bus")
	if len(reloadEnvs) == 0 || !slices.Contains(reloadEnvs[len(reloadEnvs)-1], wantBus) {
		t.Fatalf("H4: daemon-reload env = %v, want %q (agent UID 1001)", reloadEnvs, wantBus)
	}
	for _, env := range probeEnvs {
		if slices.Contains(env, adminBus) {
			t.Fatalf("H4: probe targeted admin bus UID 1000 instead of agent UID 1001: %v", env)
		}
	}

	// Config files must land under /srv/lab-agent/.config, NEVER /srv/lab-admin/.config.
	agentDocker := filepath.Join(fsRoot, "srv/lab-agent/.config/docker/daemon.json")
	agentPodman := filepath.Join(fsRoot, "srv/lab-agent/.config/containers/containers.conf.d", linux.DropInFileName)
	for _, p := range []string{agentDocker, agentPodman} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("H4: expected agent config file %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(fsRoot, "srv/lab-admin/.config/docker/daemon.json")); !os.IsNotExist(err) {
		t.Fatalf("H4: docker daemon.json was mistakenly written to admin home!")
	}

	// Fresh user config directories and files must request Owner{UID: 1001, GID: 1001} so agent-01 has write access.
	for _, expectedPath := range []string{
		filepath.Join(fsRoot, "srv/lab-agent/.config"),
		filepath.Join(fsRoot, "srv/lab-agent/.config/docker"),
		agentDocker,
		filepath.Join(fsRoot, "srv/lab-agent/.config/containers"),
		filepath.Join(fsRoot, "srv/lab-agent/.config/containers/containers.conf.d"),
		agentPodman,
	} {
		owner, ok := chownLog[expectedPath]
		if !ok || owner.UID != 1001 || owner.GID != 1001 {
			t.Fatalf("H4: path %s owner=%+v (recorded=%t), want UID=1001 GID=1001 (all=%v)", expectedPath, owner, ok, chownLog)
		}
	}
}

type envCaptureRunner struct {
	inner platform.CommandRunner
	onEnv func([]string)
}

func (r *envCaptureRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if r.onEnv != nil {
		r.onEnv(spec.Env)
	}
	return r.inner.Run(ctx, spec)
}

func TestFix3_M5_OptOutOwnershipEvidenceMetadataRevertAndTextPreview(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux opt-out and revert metadata test")
	}

	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test dir
		t.Fatal(err)
	}
	fsRoot := filepath.Join(base, "root")
	journalDir := filepath.Join(base, "journal")
	hostLock := filepath.Join(base, "lock", "host.lock")
	targetUID := 1001
	userHome := "/srv/lab-user"
	for _, dir := range []string{
		filepath.Join(fsRoot, "etc/systemd/user"),
		filepath.Join(fsRoot, "run/user/1001"),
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
	// Pre-existing private 0600 operator daemon.json with matching cgroup-parent ONLY.
	dockerHostPath := filepath.Join(fsRoot, "srv/lab-user/.config/docker/daemon.json")
	origPrivateDaemon := []byte("{\n  \"cgroup-parent\": \"agent-work.slice\"\n}\n")
	if err := os.WriteFile(dockerHostPath, origPrivateDaemon, 0o600); err != nil {
		t.Fatal(err)
	}

	optOutCfg := filepath.Join(base, "optout.toml")
	if err := os.WriteFile(optOutCfg, []byte("[resources]\ndesktop_service_ceilings = false\nagent_jobs_in_ceiling = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sysRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
			unitName := argv[len(argv)-1]
			if unitName == linux.AgentWorkSlice {
				return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
			}
			dropIn := filepath.Join(fsRoot, "etc/systemd/user", unitName+".d", linux.DropInFileName)
			memHigh, memMax, cpuQuota, restart, slice := "infinity", "infinity", "infinity", "no", "app.slice"
			if raw, err := os.ReadFile(dropIn); err == nil { //nolint:gosec // synthetic fsRoot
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
			return platform.ExecResult{
				Stdout: "LoadState=loaded\nActiveState=active\nMemoryCurrent=1048576\nCPUUsageNSec=1000\n" +
					"MemoryHigh=" + memHigh + "\nMemoryMax=" + memMax + "\nCPUQuotaPerSecUSec=" + cpuQuota +
					"\nRestart=" + restart + "\nSlice=" + slice + "\n",
			}, nil
		}
		return platform.ExecResult{}, nil
	})

	runCLI := func(args ...string) result {
		uid := targetUID
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), args, Options{
			Stdin:                strings.NewReader(""),
			Stdout:               &out,
			Stderr:               &errOut,
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: sysRunner,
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
				Containment:  &fix2StubContainment{},
				Inspector:    fix2StubInspector{},
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	// 1. First-run opt-out (no kit receipt) MUST leave pre-existing 0600 operator daemon.json untouched!
	firstOptOut := runCLI("resource-limits", "apply", "--config", optOutCfg, "--json")
	if firstOptOut.err != nil {
		t.Fatalf("M5: first-run opt-out stage failed: %v stderr=%q", firstOptOut.err, firstOptOut.stderr)
	}
	var firstPrev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(firstOptOut.stdout), &firstPrev); err != nil {
		t.Fatal(err)
	}
	if res := runCLI("resource-limits", "apply", "--apply", "--approve-plan", firstPrev.ApprovalPhrase); res.err != nil {
		t.Fatalf("M5: first-run opt-out apply failed: %v stderr=%q", res.err, res.stderr)
	}
	gotData, err := os.ReadFile(dockerHostPath) //nolint:gosec // synthetic fsRoot
	if err != nil || !bytes.Equal(gotData, origPrivateDaemon) {
		t.Fatalf("M5: first-run opt-out modified/deleted operator daemon.json: got=%q err=%v", gotData, err)
	}
	fi, err := os.Stat(dockerHostPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("M5: operator daemon.json mode = %v err=%v, want 0600", fi.Mode().Perm(), err)
	}

	// 2. Apply with defaults enabled, tighten a kit drop-in to 0600, then preview opt-out in TEXT mode.
	enPrev := runCLI("resource-limits", "apply", "--json")
	if enPrev.err != nil {
		t.Fatalf("M5: enable stage failed: %v", enPrev.err)
	}
	var enResp resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(enPrev.stdout), &enResp); err != nil {
		t.Fatal(err)
	}
	if res := runCLI("resource-limits", "apply", "--apply", "--approve-plan", enResp.ApprovalPhrase); res.err != nil {
		t.Fatalf("M5: enable apply failed: %v stderr=%q", res.err, res.stderr)
	}
	wpDropIn := filepath.Join(fsRoot, "etc/systemd/user/wireplumber.service.d", linux.DropInFileName)
	if err := os.Chmod(wpDropIn, 0o600); err != nil { //nolint:gosec // explicit private mode for revert metadata test
		t.Fatal(err)
	}

	// Text preview of opt-out MUST show the planned removals!
	textPrev := runCLI("resource-limits", "plan", "--config", optOutCfg)
	if textPrev.err != nil {
		t.Fatalf("M5: opt-out text plan failed: %v stderr=%q", textPrev.err, textPrev.stderr)
	}
	if !strings.Contains(textPrev.stdout, "remove /etc/systemd/user/wireplumber.service.d/"+linux.DropInFileName) {
		t.Fatalf("M5: opt-out text preview omitted planned removals:\n%s", textPrev.stdout)
	}

	// Apply opt-out (removes wireplumber drop-in), then REVERT the opt-out -> wireplumber drop-in MUST come back as 0600 (NOT 0644)!
	optStage := runCLI("resource-limits", "apply", "--config", optOutCfg, "--json")
	if optStage.err != nil {
		t.Fatalf("M5: post-apply opt-out stage failed: %v", optStage.err)
	}
	var optResp resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(optStage.stdout), &optResp); err != nil {
		t.Fatal(err)
	}
	if res := runCLI("resource-limits", "apply", "--apply", "--approve-plan", optResp.ApprovalPhrase); res.err != nil {
		t.Fatalf("M5: post-apply opt-out apply failed: %v stderr=%q", res.err, res.stderr)
	}
	if _, err := os.Stat(wpDropIn); !os.IsNotExist(err) {
		t.Fatalf("M5: wireplumber drop-in still present after opt-out")
	}

	revStage := runCLI("resource-limits", "revert", "--json")
	if revStage.err != nil {
		t.Fatalf("M5: revert opt-out stage failed: %v", revStage.err)
	}
	var revResp resourceLimitsRevertPreviewResponse
	if err := json.Unmarshal([]byte(revStage.stdout), &revResp); err != nil {
		t.Fatal(err)
	}
	if res := runCLI("resource-limits", "revert", "--apply", "--approve-plan", revResp.ApprovalPhrase); res.err != nil {
		t.Fatalf("M5: revert opt-out apply failed: %v stderr=%q", res.err, res.stderr)
	}
	restoredInfo, err := os.Stat(wpDropIn)
	if err != nil {
		t.Fatalf("M5: wireplumber drop-in not recreated by revert: %v", err)
	}
	if restoredInfo.Mode().Perm() != 0o600 {
		t.Fatalf("M5: reverted removed file mode = %04o, want preserved original 0600 (not hardcoded 0644)", restoredInfo.Mode().Perm())
	}
}
