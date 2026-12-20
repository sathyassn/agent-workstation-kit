package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func TestFix4_H1_RunJobSettingsAndEnvPrecedenceMatchBetweenPreviewAndApply(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	bundle, err := agentsettings.MergeAgentSettingsBundle(nil, agentsettings.BundleOptions{Tier: "standard"})
	if err != nil {
		t.Fatalf("MergeAgentSettingsBundle: %v", err)
	}
	if err := os.WriteFile(settingsPath, bundle, 0o600); err != nil {
		t.Fatal(err)
	}

	getenv := func(k string) string {
		if k == "WSKIT_RESOURCES_AGENT_JOBS_IN_CEILING" {
			return "false"
		}
		return ""
	}

	var appliedArgv []string
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
			return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
		}
		appliedArgv = slices.Clone(argv)
		return platform.ExecResult{Stdout: "hello\n"}, nil
	})

	var prevOut, prevErr bytes.Buffer
	err = Execute(context.Background(), []string{
		"resource-limits", "run-job", "--settings", settingsPath, "--", "echo", "hello",
	}, Options{
		Stdin:                strings.NewReader(""),
		Stdout:               &prevOut,
		Stderr:               &prevErr,
		Getenv:               getenv,
		Version:              testVersion,
		ResourceLimitsRunner: runner,
	})
	if err != nil {
		t.Fatalf("H1 preview failed: %v stderr=%q", err, prevErr.String())
	}

	var appOut, appErr bytes.Buffer
	err = Execute(context.Background(), []string{
		"resource-limits", "run-job", "--apply", "--settings", settingsPath, "--", "echo", "hello",
	}, Options{
		Stdin:                strings.NewReader(""),
		Stdout:               &appOut,
		Stderr:               &appErr,
		Getenv:               getenv,
		Version:              testVersion,
		ResourceLimitsRunner: runner,
	})
	if err != nil {
		t.Fatalf("H1 apply failed: %v stderr=%q", err, appErr.String())
	}

	wantPreviewLine := "PREVIEW run-job: " + strings.Join(appliedArgv, " ") + " (pass --apply to execute)"
	if strings.TrimSpace(prevOut.String()) != wantPreviewLine {
		t.Fatalf("H1 preview/apply mismatch:\npreview: %q\napplied: %v", strings.TrimSpace(prevOut.String()), appliedArgv)
	}
	if !slices.Equal(appliedArgv, []string{"echo", "hello"}) {
		t.Fatalf("H1: env WSKIT_RESOURCES_AGENT_JOBS_IN_CEILING=false must override settings file; applied=%v", appliedArgv)
	}
}

func TestFix4_H4_ValidateSuppliedAccountsAndRejectUIDZero(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	t.Run("accounts.agent = root rejected on macos cross-OS plan", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(dir, "root-acct.toml")
		if err := os.WriteFile(cfgPath, []byte("[accounts]\nagent = \"root\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := execute(t, "resource-limits", "plan", "--platform", "macos-26", "--config", cfgPath)
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Fatalf("H4: accounts.agent=\"root\" accepted: exit=%d err=%v stdout=%s", ExitCodeFor(r.err), r.err, r.stdout)
		}
		if strings.Contains(r.stdout, "Account: root") {
			t.Fatalf("H4: stdout printed Account: root:\n%s", r.stdout)
		}
	})

	t.Run("accounts.agent = 123 rejected instead of falling back to caller home", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(dir, "int-acct.toml")
		if err := os.WriteFile(cfgPath, []byte("[accounts]\nagent = 123\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := execute(t, "resource-limits", "plan", "--platform", "ubuntu-24.04", "--config", cfgPath)
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Fatalf("H4: accounts.agent=123 accepted: exit=%d err=%v stdout=%s", ExitCodeFor(r.err), r.err, r.stdout)
		}
	})

	t.Run("resolveTargetAccount rejects UID 0 both by name and fallback", func(t *testing.T) {
		t.Parallel()
		zeroUID := 0
		optsByName := Options{
			Getenv: func(string) string { return "" },
			RootRuntime: &RootRuntime{
				LookupUser: func(name string) (int, int, string, error) {
					return 0, 0, "/root", nil
				},
			},
		}
		if _, err := optsByName.resolveTargetAccount("agent-01"); ExitCodeFor(err) != contract.ExitRefused {
			t.Fatalf("H4: named account resolving to UID 0 accepted: err=%v (exit %d)", err, ExitCodeFor(err))
		}
		optsFallback := Options{
			Getenv: func(string) string { return "" },
			RootRuntime: &RootRuntime{
				TargetUID: &zeroUID,
				LookupUID: func(uid int) (string, int, string, error) {
					return "root", 0, "/root", nil
				},
			},
		}
		if _, err := optsFallback.resolveTargetAccount(""); ExitCodeFor(err) != contract.ExitRefused {
			t.Fatalf("H4: fallback UID 0 accepted: err=%v (exit %d)", err, ExitCodeFor(err))
		}
	})
}

func TestFix4_H5_FollowUpVerifyUsesStagedNonDefaultMacOSCapWithoutConfig(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test dir
		t.Fatal(err)
	}
	fsRoot := filepath.Join(base, "root")
	journalDir := filepath.Join(base, "journal")
	hostLock := filepath.Join(base, "lock", "host.lock")
	for _, dir := range []string{
		filepath.Join(fsRoot, "Applications", "Docker.app"),
		filepath.Join(fsRoot, "Applications", "OrbStack.app"),
		filepath.Join(fsRoot, "Users", "agent-01"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // synthetic fsRoot
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(base, "cap-4gib.toml")
	if err := os.WriteFile(cfgPath, []byte("[accounts]\nagent = \"agent-01\"\n[resources]\nmacos_container_vm_memory_gib = 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var dockerBytes uint64 = 8 << 30
	orbMiB := 8192
	probeRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		switch argv[0] {
		case "docker":
			return platform.ExecResult{Stdout: "Docker Desktop\t" + strconv.FormatUint(dockerBytes, 10) + "\n"}, nil
		case "orb":
			return platform.ExecResult{Stdout: strconv.Itoa(orbMiB) + "\n"}, nil
		default:
			return platform.ExecResult{}, exec.ErrNotFound
		}
	})

	runCLI := func(args ...string) result {
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), args, Options{
			Stdin:                strings.NewReader(""),
			Stdout:               &out,
			Stderr:               &errOut,
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: probeRunner,
			RootRuntime: &RootRuntime{
				OS:           platform.Darwin,
				FSRoot:       fsRoot,
				JournalDir:   journalDir,
				HostLock:     hostLock,
				SimulateRoot: true,
				Containment:  &fix2StubContainment{},
				Inspector:    fix2StubInspector{},
				LookupUser: func(name string) (int, int, string, error) {
					if name == "agent-01" {
						return 502, 20, "/Users/agent-01", nil
					}
					return 0, 0, "", errors.New("unknown user")
				},
				LookupUID: func(uid int) (string, int, string, error) {
					if uid == 502 {
						return "agent-01", 20, "/Users/agent-01", nil
					}
					return "", 0, "", errors.New("unknown uid")
				},
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	// 1. Stage and apply with non-default 4 GiB cap.
	stageRes := runCLI("resource-limits", "apply", "--config", cfgPath, "--json")
	if stageRes.err != nil {
		t.Fatalf("H5 stage failed: %v stderr=%q", stageRes.err, stageRes.stderr)
	}
	var prev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(stageRes.stdout), &prev); err != nil {
		t.Fatalf("parse stage response: %v", err)
	}
	applyRes := runCLI("resource-limits", "apply", "--apply", "--approve-plan", prev.ApprovalPhrase)
	if ExitCodeFor(applyRes.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5 apply while at 8 GiB: exit=%d err=%v, want exit 3 (deferred)", ExitCodeFor(applyRes.err), applyRes.err)
	}

	// 2. Follow-up verify WITHOUT --config while VMs are still at 8 GiB MUST stay deferred (exit 3)!
	verifyStill8 := runCLI("resource-limits", "verify", "--json")
	if ExitCodeFor(verifyStill8.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: follow-up verify without --config reported exit=%d err=%v at 8 GiB when staged cap was 4 GiB! stdout=%s",
			ExitCodeFor(verifyStill8.err), verifyStill8.err, verifyStill8.stdout)
	}

	// 3. Operator sets both VMs to 4 GiB (4096 MiB) -> follow-up verify WITHOUT --config MUST pass!
	dockerBytes = 4 << 30
	orbMiB = 4096
	verifyAt4 := runCLI("resource-limits", "verify", "--json")
	if verifyAt4.err != nil {
		t.Fatalf("H5: follow-up verify without --config failed after setting 4 GiB: %v stdout=%s stderr=%q",
			verifyAt4.err, verifyAt4.stdout, verifyAt4.stderr)
	}
}

func TestFix4_H10_AgentSettingsApplyFromEmptyObjectDoesNotAddSandboxExclusions(t *testing.T) {
	t.Parallel()

	for _, tier := range []string{"standard", "minimal"} {
		t.Run(tier, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			settingsPath := filepath.Join(dir, "settings.json")
			if err := os.WriteFile(settingsPath, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			rPrev := execute(t, "agent-settings", "apply", "--tier", tier, "--settings", settingsPath, "--json")
			if rPrev.err != nil {
				t.Fatalf("H10 preview (%s): %v stderr=%q", tier, rPrev.err, rPrev.stderr)
			}
			rApply := execute(t, "agent-settings", "apply", "--apply", "--tier", tier, "--settings", settingsPath, "--json")
			if rApply.err != nil {
				t.Fatalf("H10 apply (%s): %v stderr=%q", tier, rApply.err, rApply.stderr)
			}
			raw, err := os.ReadFile(settingsPath) //nolint:gosec // test file
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("unmarshal settings: %v\n%s", err, raw)
			}
			if _, hasSandbox := doc["sandbox"]; hasSandbox {
				t.Fatalf("H10: agent-settings apply (%s) injected undisclosed sandbox exceptions:\n%s", tier, raw)
			}
		})
	}
}

func TestFix4_M5_CompactOperatorDaemonJSONPreservedAcrossEnableThenDisable(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux root-flow test")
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

	// Compact single-line operator daemon.json already targeting agent-work.slice.
	dockerHostPath := filepath.Join(fsRoot, "srv/lab-user/.config/docker/daemon.json")
	compactOperator := []byte(`{"cgroup-parent":"agent-work.slice"}`)
	if err := os.WriteFile(dockerHostPath, compactOperator, 0o600); err != nil {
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

	// 1. Enable resource-limits -> compact operator daemon.json MUST NOT be reformatted or replaced.
	enStage := runCLI("resource-limits", "apply", "--json")
	if enStage.err != nil {
		t.Fatalf("M5 enable stage: %v stderr=%q", enStage.err, enStage.stderr)
	}
	var enPrev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(enStage.stdout), &enPrev); err != nil {
		t.Fatalf("parse enable stage: %v", err)
	}
	if enApply := runCLI("resource-limits", "apply", "--apply", "--approve-plan", enPrev.ApprovalPhrase); enApply.err != nil {
		t.Fatalf("M5 enable apply: %v stderr=%q", enApply.err, enApply.stderr)
	}
	afterEnable, err := os.ReadFile(dockerHostPath) //nolint:gosec // test fixture
	if err != nil || string(afterEnable) != string(compactOperator) {
		t.Fatalf("M5: compact daemon.json altered on enable: got=%q want=%q err=%v", string(afterEnable), string(compactOperator), err)
	}

	// 2. Disable (opt-out) -> MUST NOT strip operator's pre-existing cgroup-parent!
	disStage := runCLI("resource-limits", "apply", "--config", optOutCfg, "--json")
	if disStage.err != nil {
		t.Fatalf("M5 disable stage: %v stderr=%q", disStage.err, disStage.stderr)
	}
	var disPrev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(disStage.stdout), &disPrev); err != nil {
		t.Fatalf("parse disable stage: %v", err)
	}
	if disApply := runCLI("resource-limits", "apply", "--apply", "--approve-plan", disPrev.ApprovalPhrase); disApply.err != nil {
		t.Fatalf("M5 disable apply: %v stderr=%q", disApply.err, disApply.stderr)
	}
	afterDisable, err := os.ReadFile(dockerHostPath) //nolint:gosec // test fixture
	if err != nil || string(afterDisable) != string(compactOperator) {
		t.Fatalf("M5: compact operator daemon.json stripped or altered on disable: got=%q want=%q err=%v", string(afterDisable), string(compactOperator), err)
	}
}

func TestFix4_M7_XDGConfigHomeBoundForSameAccountNotLeakedAcrossAccounts(t *testing.T) {
	t.Parallel()

	t.Run("Ubuntu preview honours XDG_CONFIG_HOME for invoking account", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), []string{
			"resource-limits", "plan", "--platform", "ubuntu-24.04",
		}, Options{
			Stdin:   strings.NewReader(""),
			Stdout:  &out,
			Stderr:  &errOut,
			Version: testVersion,
			Getenv: func(k string) string {
				if k == "XDG_CONFIG_HOME" {
					return "/tmp/lab-xdg"
				}
				return ""
			},
		})
		if err != nil {
			t.Fatalf("M7 preview: %v stderr=%q", err, errOut.String())
		}
		got := out.String()
		for _, want := range []string{
			"/tmp/lab-xdg/docker/daemon.json",
			"/tmp/lab-xdg/containers/containers.conf.d/50-agent-workstation-kit.conf",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("M7: Ubuntu preview ignored XDG_CONFIG_HOME; missing %q in:\n%s", want, got)
			}
		}
	})

	t.Run("separate target account does not inherit admin XDG_CONFIG_HOME", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "agent.toml")
		if err := os.WriteFile(cfgPath, []byte("[accounts]\nagent = \"agent-01\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), []string{
			"resource-limits", "plan", "--platform", "ubuntu-24.04", "--config", cfgPath,
		}, Options{
			Stdin:   strings.NewReader(""),
			Stdout:  &out,
			Stderr:  &errOut,
			Version: testVersion,
			Getenv: func(k string) string {
				switch k {
				case "XDG_CONFIG_HOME":
					return "/tmp/admin-xdg"
				case "SUDO_UID":
					return "1000"
				default:
					return ""
				}
			},
			RootRuntime: &RootRuntime{
				LookupUser: func(name string) (int, int, string, error) {
					if name == "agent-01" {
						return 1001, 1001, "/srv/lab-agent", nil
					}
					return 0, 0, "", errors.New("unknown")
				},
			},
		})
		if err != nil {
			t.Fatalf("M7 separate-account preview: %v stderr=%q", err, errOut.String())
		}
		got := out.String()
		if strings.Contains(got, "/tmp/admin-xdg") {
			t.Fatalf("M7: separate target account inherited admin XDG_CONFIG_HOME:\n%s", got)
		}
		if !strings.Contains(got, "/srv/lab-agent/.config/docker/daemon.json") {
			t.Fatalf("M7: expected target account home config path in:\n%s", got)
		}
	})
}
