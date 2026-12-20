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
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestFix5_H4_RejectsSystemAndBlankAccountsBeforeFallback(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cases := []struct {
		name string
		toml string
	}{
		{name: "system account daemon", toml: "[accounts]\nagent = \"daemon\"\n"},
		{name: "empty agent string", toml: "[accounts]\nagent = \"\"\n"},
		{name: "whitespace agent string", toml: "[accounts]\nagent = \"   \"\n"},
		{name: "system account nobody", toml: "[accounts]\nagent = \"nobody\"\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfgPath := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".toml")
			if err := os.WriteFile(cfgPath, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, plat := range []string{"macos-26", "ubuntu-24.04"} {
				r := execute(t, "resource-limits", "plan", "--platform", plat, "--config", cfgPath)
				if ExitCodeFor(r.err) != contract.ExitRefused {
					t.Fatalf("H4 (%s, %s): accepted invalid accounts.agent: exit=%d err=%v stdout=%s",
						tc.name, plat, ExitCodeFor(r.err), r.err, r.stdout)
				}
				if strings.Contains(r.stdout, "Account: daemon") {
					t.Fatalf("H4 (%s, %s): stdout selected system account:\n%s", tc.name, plat, r.stdout)
				}
			}
		})
	}

	t.Run("env WSKIT_ACCOUNTS_AGENT=daemon rejected before fallback", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), []string{
			"resource-limits", "plan", "--platform", "macos-26",
		}, Options{
			Stdin:  strings.NewReader(""),
			Stdout: &out,
			Stderr: &errOut,
			Getenv: func(k string) string {
				if k == "WSKIT_ACCOUNTS_AGENT" {
					return "daemon"
				}
				return ""
			},
			Version: testVersion,
		})
		if ExitCodeFor(err) != contract.ExitRefused {
			t.Fatalf("H4 env daemon: exit=%d err=%v stdout=%s", ExitCodeFor(err), err, out.String())
		}
	})
}

func TestFix5_H5_UnprivilegedAndErrorVerifyCannotPass4GiBTargetAt8GiB(t *testing.T) {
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

	lookupUser := func(name string) (int, int, string, error) {
		if name == "agent-01" {
			return 502, 20, "/Users/agent-01", nil
		}
		return 0, 0, "", errors.New("unknown user")
	}
	lookupUID := func(uid int) (string, int, string, error) {
		if uid == 502 {
			return "agent-01", 20, "/Users/agent-01", nil
		}
		return "", 0, "", errors.New("unknown uid")
	}

	runRoot := func(args ...string) result {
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
				LookupUser:   lookupUser,
				LookupUID:    lookupUID,
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	runUnprivileged := func(args ...string) result {
		uid := 502
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), args, Options{
			Stdin:                strings.NewReader(""),
			Stdout:               &out,
			Stderr:               &errOut,
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: probeRunner,
			RootRuntime: &RootRuntime{
				OS:         platform.Darwin,
				FSRoot:     fsRoot,
				TargetUID:  &uid,
				LookupUser: lookupUser,
				LookupUID:  lookupUID,
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	// 1. Stage and apply 4 GiB cap as root.
	stageRes := runRoot("resource-limits", "apply", "--config", cfgPath, "--json")
	if stageRes.err != nil {
		t.Fatalf("H5 stage failed: %v stderr=%q", stageRes.err, stageRes.stderr)
	}
	var prev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(stageRes.stdout), &prev); err != nil {
		t.Fatalf("parse stage response: %v", err)
	}
	applyRes := runRoot("resource-limits", "apply", "--apply", "--approve-plan", prev.ApprovalPhrase)
	if ExitCodeFor(applyRes.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5 apply at 8 GiB: exit=%d err=%v, want exit 3", ExitCodeFor(applyRes.err), applyRes.err)
	}

	// 2. Unprivileged follow-up verify WITHOUT --config while VMs are still at 8 GiB
	// MUST defer (exit 3), NEVER fall back to default 8 GiB and pass!
	unprivNoCfg := runUnprivileged("resource-limits", "verify", "--json")
	if ExitCodeFor(unprivNoCfg.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: unprivileged verify without --config passed/failed with exit=%d err=%v at 8 GiB (want exit 3 deferred); stdout=%s",
			ExitCodeFor(unprivNoCfg.err), unprivNoCfg.err, unprivNoCfg.stdout)
	}

	// 3. Unprivileged follow-up WITH --config cap-4gib.toml while VMs are at 8 GiB stays deferred (exit 3).
	unprivCfg8 := runUnprivileged("resource-limits", "verify", "--config", cfgPath, "--json")
	if ExitCodeFor(unprivCfg8.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: unprivileged verify with --config at 8 GiB: exit=%d err=%v, want exit 3", ExitCodeFor(unprivCfg8.err), unprivCfg8.err)
	}

	// 4. Operator sets both VMs to 4 GiB -> unprivileged verify WITH --config passes (exit 0)!
	dockerBytes = 4 << 30
	orbMiB = 4096
	unprivCfg4 := runUnprivileged("resource-limits", "verify", "--config", cfgPath, "--json")
	if unprivCfg4.err != nil {
		t.Fatalf("H5: unprivileged verify with --config at 4 GiB failed: %v stdout=%s stderr=%q",
			unprivCfg4.err, unprivCfg4.stdout, unprivCfg4.stderr)
	}

	// 5. Reset VMs to 8 GiB, corrupt/remove staged plan inputs in the root journal ->
	// privileged verify WITHOUT --config MUST defer (exit 3), NEVER fall through to default 8 GiB!
	dockerBytes = 8 << 30
	orbMiB = 8192
	stagedDir := filepath.Join(journalDir, "root-plans")
	entries, err := os.ReadDir(stagedDir)
	if err != nil {
		t.Fatalf("read root-plans dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			if err := os.Remove(filepath.Join(stagedDir, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	corruptVerify := runRoot("resource-limits", "verify", "--json")
	if ExitCodeFor(corruptVerify.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: verify with unreadable/missing staged inputs fell through to defaults: exit=%d err=%v stdout=%s",
			ExitCodeFor(corruptVerify.err), corruptVerify.err, corruptVerify.stdout)
	}
}

func TestFix5_M5_OptOutRestoresPriorNonKitDockerCgroupParentPreservingEdits(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux root-flow test")
	}

	for _, tc := range []struct {
		name             string
		initialJSON      string
		editAfterEnable  string // optional live file content before opt-out
		wantParentAfter  string
		wantExact        string // non-empty means exact byte equality
		wantPreservedKey string
	}{
		{
			name:             "prior other.slice restored while preserving unrelated edit",
			initialJSON:      `{"cgroup-parent":"other.slice","log-driver":"json-file"}`,
			editAfterEnable:  "{\n  \"cgroup-parent\": \"agent-work.slice\",\n  \"log-driver\": \"json-file\",\n  \"storage-driver\": \"overlay2\"\n}\n",
			wantParentAfter:  "other.slice",
			wantPreservedKey: "overlay2",
		},
		{
			name:             "operator custom edit to cgroup-parent after enable is not overwritten on opt-out",
			initialJSON:      `{"cgroup-parent":"other.slice","log-driver":"json-file"}`,
			editAfterEnable:  "{\n  \"cgroup-parent\": \"custom.slice\",\n  \"log-driver\": \"json-file\"\n}\n",
			wantParentAfter:  "custom.slice",
			wantPreservedKey: "json-file",
		},
		{
			name:        "matching compact JSON survives enable and opt-out unchanged",
			initialJSON: `{"cgroup-parent":"agent-work.slice","log-driver":"json-file"}`,
			wantExact:   `{"cgroup-parent":"agent-work.slice","log-driver":"json-file"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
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
			dockerHostPath := filepath.Join(fsRoot, "srv/lab-user/.config/docker/daemon.json")
			if err := os.WriteFile(dockerHostPath, []byte(tc.initialJSON), 0o600); err != nil {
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

			// 1. Enable resource-limits.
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

			// 2. Apply optional post-enable operator edit.
			if tc.editAfterEnable != "" {
				if err := os.WriteFile(dockerHostPath, []byte(tc.editAfterEnable), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// 3. Opt out (agent_jobs_in_ceiling = false).
			disStage := runCLI("resource-limits", "apply", "--config", optOutCfg, "--json")
			if disStage.err != nil {
				t.Fatalf("M5 opt-out stage: %v stderr=%q", disStage.err, disStage.stderr)
			}
			var disPrev resourceLimitsApplyPreviewResponse
			if err := json.Unmarshal([]byte(disStage.stdout), &disPrev); err != nil {
				t.Fatalf("parse opt-out stage: %v", err)
			}
			if disApply := runCLI("resource-limits", "apply", "--apply", "--approve-plan", disPrev.ApprovalPhrase); disApply.err != nil {
				t.Fatalf("M5 opt-out apply: %v stderr=%q", disApply.err, disApply.stderr)
			}

			after, err := os.ReadFile(dockerHostPath) //nolint:gosec // test fixture
			if err != nil {
				t.Fatalf("read daemon.json after opt-out: %v", err)
			}
			if tc.wantExact != "" {
				if string(after) != tc.wantExact {
					t.Fatalf("M5: daemon.json = %q, want exact %q", string(after), tc.wantExact)
				}
				return
			}
			var doc map[string]string
			if err := json.Unmarshal(after, &doc); err != nil {
				t.Fatalf("parse daemon.json after opt-out: %v\n%s", err, after)
			}
			if doc["cgroup-parent"] != tc.wantParentAfter {
				t.Fatalf("M5: cgroup-parent after opt-out = %q, want %q\nfull:\n%s", doc["cgroup-parent"], tc.wantParentAfter, after)
			}
			if tc.wantPreservedKey != "" && !strings.Contains(string(after), tc.wantPreservedKey) {
				t.Fatalf("M5: unrelated edit %q was lost on opt-out:\n%s", tc.wantPreservedKey, after)
			}
		})
	}
}

func TestFix5_M_AgentSettingsLegacyExclusionPreviewUsesDecodedMergeDecision(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	// JSON unicode-escaped asterisk (\u002a) decodes to "*".
	input := `{"sandbox":{"excludedCommands":["wskit resource-limits run-job \u002a","keep-me *"]}}` + "\n"
	if err := os.WriteFile(settingsPath, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, verb := range []string{"plan", "apply"} {
		t.Run(verb+" json preview reports removed_legacy_exclusions", func(t *testing.T) {
			t.Parallel()
			r := execute(t, "agent-settings", verb, "--settings", settingsPath, "--json")
			if r.err != nil {
				t.Fatalf("agent-settings %s --json failed: %v stderr=%q", verb, r.err, r.stderr)
			}
			var resp agentSettingsResponse
			if err := json.Unmarshal([]byte(r.stdout), &resp); err != nil {
				t.Fatalf("decode JSON: %v\n%s", err, r.stdout)
			}
			if len(resp.RemovedLegacyExclusions) != 1 || resp.RemovedLegacyExclusions[0] != "wskit resource-limits run-job *" {
				t.Fatalf("agent-settings %s --json omitted removed_legacy_exclusions for \\u002a input: got %+v", verb, resp.RemovedLegacyExclusions)
			}
		})

		t.Run(verb+" plain preview reports legacy exclusion removal", func(t *testing.T) {
			t.Parallel()
			r := execute(t, "agent-settings", verb, "--settings", settingsPath)
			if r.err != nil {
				t.Fatalf("agent-settings %s plain failed: %v stderr=%q", verb, r.err, r.stderr)
			}
			if !strings.Contains(r.stdout, "removes legacy sandbox exclusion: wskit resource-limits run-job *") {
				t.Fatalf("agent-settings %s plain preview omitted legacy exclusion notice:\n%s", verb, r.stdout)
			}
		})
	}
}
