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
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

func TestFix6_H5_IncompleteStagedInputsDeferInsteadOfFallingBackTo8GiB(t *testing.T) {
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

	probeRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		switch argv[0] {
		case "docker":
			return platform.ExecResult{Stdout: "Docker Desktop\t" + strconv.FormatUint(8<<30, 10) + "\n"}, nil
		case "orb":
			return platform.ExecResult{Stdout: "8192\n"}, nil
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

	// Omit ONLY resources.macos_container_vm_memory_gib from the staged inputs
	// while retaining accounts.agent so the config map stays non-empty.
	stagedDir := filepath.Join(journalDir, "root-plans")
	entries, err := os.ReadDir(stagedDir)
	if err != nil {
		t.Fatalf("read root-plans dir: %v", err)
	}
	var bundlePath string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			bundlePath = filepath.Join(stagedDir, e.Name())
			break
		}
	}
	if bundlePath == "" {
		t.Fatal("expected staged plan bundle in root-plans")
	}
	raw, err := os.ReadFile(bundlePath) //nolint:gosec // synthetic test dir
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	ctxObj := doc["context"].(map[string]any)
	inObj := ctxObj["inputs"].(map[string]any)
	cfgObj := inObj["config"].(map[string]any)
	delete(cfgObj, string(resourcelimits.KeyMacOSContainerVMMemoryGiB))
	if _, hasAccount := cfgObj[string(cfgKeyTargetAccount)]; !hasAccount {
		t.Fatal("expected accounts.agent to remain present in staged config")
	}
	mutated, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundlePath, mutated, 0o600); err != nil {
		t.Fatal(err)
	}

	// Privileged verify MUST detect the staged-context digest mismatch and defer (exit 3),
	// NEVER fall back to the default 8 GiB and pass!
	incompleteRes := runRoot("resource-limits", "verify", "--json")
	if ExitCodeFor(incompleteRes.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: verify with incomplete staged inputs (omitted VM cap) exited %d (%v), want exit 3 deferred; stdout=%s",
			ExitCodeFor(incompleteRes.err), incompleteRes.err, incompleteRes.stdout)
	}

	// Missing staged plan bundle MUST also defer (exit 3) instead of falling back to 8 GiB.
	if err := os.Remove(bundlePath); err != nil {
		t.Fatal(err)
	}
	missingRes := runRoot("resource-limits", "verify", "--json")
	if ExitCodeFor(missingRes.err) != contract.ExitPersonMustAct {
		t.Fatalf("H5: verify with missing staged bundle exited %d (%v), want exit 3 deferred; stdout=%s",
			ExitCodeFor(missingRes.err), missingRes.err, missingRes.stdout)
	}
}

func TestFix6_LinuxRegression_UnprivilegedVerifyRunsLiveAncestryCheck(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux unprivileged verify test")
	}

	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test dir
		t.Fatal(err)
	}
	fsRoot := filepath.Join(base, "root")
	procRoot := filepath.Join(base, "proc")
	cgroupRoot := filepath.Join(base, "cgroup")
	homeDir := "/home/agent-01"
	uid := 1001

	// Stage the expected default files on disk by running apply through a privileged root runtime first.
	journalDir := filepath.Join(base, "journal")
	hostLock := filepath.Join(base, "lock", "host.lock")
	if err := os.MkdirAll(filepath.Join(fsRoot, "home", "agent-01"), 0o755); err != nil { //nolint:gosec // synthetic fsRoot
		t.Fatal(err)
	}

	// Write synthetic cgroup v2 hierarchy: agent-work.slice exists with finite memory.max,
	// AND an escaped podman container (PID 4242) is running OUTSIDE agent-work.slice.
	sliceDir := filepath.Join(cgroupRoot, "user.slice", "user-1001.slice", "user@1001.service", "agent.slice", "agent-work.slice")
	if err := os.MkdirAll(sliceDir, 0o755); err != nil { //nolint:gosec // synthetic cgroup
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgroupRoot, "cgroup.controllers"), []byte("cpu io memory pids\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sliceDir, "memory.max"), []byte("12884901888\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sliceDir, "memory.current"), []byte("67108864\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sliceDir, "cgroup.controllers"), []byte("cpu io memory pids\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapedDir := filepath.Join(cgroupRoot, "user.slice", "user-1001.slice", "user@1001.service", "app.slice", "libpod-escaped99.scope")
	if err := os.MkdirAll(escapedDir, 0o755); err != nil { //nolint:gosec // synthetic cgroup
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(escapedDir, "cgroup.procs"), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pidDir := filepath.Join(procRoot, "4242")
	if err := os.MkdirAll(pidDir, 0o755); err != nil { //nolint:gosec // synthetic proc
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "status"), []byte("Name:\tconmon\nUid:\t1001\t1001\t1001\t1001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "cmdline"), []byte("conmon\x00--cid\x00escaped99\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "cgroup"), []byte("0::/user.slice/user-1001.slice/user@1001.service/app.slice/libpod-escaped99.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sysdRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
			return platform.ExecResult{Stdout: "LoadState=not-found\nActiveState=inactive\n"}, nil
		}
		return platform.ExecResult{}, nil
	})
	lookupUser := func(name string) (int, int, string, error) {
		if name == "agent-01" {
			return uid, uid, homeDir, nil
		}
		return 0, 0, "", errors.New("unknown user")
	}
	lookupUID := func(id int) (string, int, string, error) {
		if id == uid {
			return "agent-01", uid, homeDir, nil
		}
		return "", 0, "", errors.New("unknown uid")
	}

	// Apply defaults as root so drop-ins exist on disk.
	runRoot := func(args ...string) result {
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), args, Options{
			Stdin:                strings.NewReader(""),
			Stdout:               &out,
			Stderr:               &errOut,
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: sysdRunner,
			RootRuntime: &RootRuntime{
				OS:           platform.Linux,
				FSRoot:       fsRoot,
				ProcRoot:     procRoot,
				CgroupRoot:   cgroupRoot,
				JournalDir:   journalDir,
				HostLock:     hostLock,
				SimulateRoot: true,
				TargetUID:    &uid,
				Containment:  &fix2StubContainment{},
				Inspector:    fix2StubInspector{},
				LookupUser:   lookupUser,
				LookupUID:    lookupUID,
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}
	stageRes := runRoot("resource-limits", "apply", "--json")
	if stageRes.err != nil {
		t.Fatalf("stage Linux apply: %v stderr=%q", stageRes.err, stageRes.stderr)
	}
	var prev resourceLimitsApplyPreviewResponse
	if err := json.Unmarshal([]byte(stageRes.stdout), &prev); err != nil {
		t.Fatal(err)
	}
	applyRes := runRoot("resource-limits", "apply", "--apply", "--approve-plan", prev.ApprovalPhrase)
	if ExitCodeFor(applyRes.err) != contract.ExitPersonMustAct {
		t.Fatalf("Linux apply with escaped container: exit=%d err=%v, want exit 3 deferred", ExitCodeFor(applyRes.err), applyRes.err)
	}

	// Now run the documented unprivileged command `wskit resource-limits verify`
	// as an ordinary Linux user (no root, no --config).
	runUnprivileged := func(args ...string) result {
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), args, Options{
			Stdin:                strings.NewReader(""),
			Stdout:               &out,
			Stderr:               &errOut,
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: sysdRunner,
			RootRuntime: &RootRuntime{
				OS:         platform.Linux,
				FSRoot:     fsRoot,
				ProcRoot:   procRoot,
				CgroupRoot: cgroupRoot,
				TargetUID:  &uid,
				LookupUser: lookupUser,
				LookupUID:  lookupUID,
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	// 1. With escaped container running, unprivileged verify MUST execute live ancestry
	// check and report libpod-escaped99.scope under CheckContainerCgroupVerify (NOT root journal warning).
	escapedVerify := runUnprivileged("resource-limits", "verify", "--json")
	if ExitCodeFor(escapedVerify.err) != contract.ExitPersonMustAct {
		t.Fatalf("Linux unprivileged verify with escaped workload: exit=%d err=%v, want exit 3 deferred; stdout=%s",
			ExitCodeFor(escapedVerify.err), escapedVerify.err, escapedVerify.stdout)
	}
	var res contract.Result
	if err := json.NewDecoder(strings.NewReader(escapedVerify.stdout)).Decode(&res); err != nil {
		t.Fatalf("decode verify JSON: %v\n%s", err, escapedVerify.stdout)
	}
	var sawAncestry, sawIntended bool
	for _, ch := range res.Checks {
		switch ch.Name {
		case resourcelimits.CheckContainerCgroupVerify:
			sawAncestry = true
			if ch.OK {
				t.Fatalf("expected CheckContainerCgroupVerify to fail for escaped container, got OK: %+v", ch)
			}
			if !strings.Contains(ch.Detail, "libpod-escaped99.scope") {
				t.Fatalf("CheckContainerCgroupVerify did not run live ancestry check for libpod-escaped99.scope: %q", ch.Detail)
			}
			if strings.Contains(ch.Detail, "root journal") {
				t.Fatalf("CheckContainerCgroupVerify conflated root journal warning into ancestry check: %q", ch.Detail)
			}
		case resourcelimits.CheckIntendedConfig:
			sawIntended = true
			if !strings.Contains(ch.Detail, "root journal") {
				t.Fatalf("expected CheckIntendedConfig to note root journal uncertainty, got: %q", ch.Detail)
			}
		}
	}
	if !sawAncestry {
		t.Fatalf("missing CheckContainerCgroupVerify in unprivileged Linux verify result: %+v", res.Checks)
	}
	if !sawIntended {
		t.Fatalf("missing separate CheckIntendedConfig note in unprivileged Linux verify result: %+v", res.Checks)
	}

	// 2. Move the container inside agent-work.slice -> documented command succeeds (exit 0)
	// with live ancestry PASS and separate CheckIntendedConfig note.
	if err := os.Remove(filepath.Join(escapedDir, "cgroup.procs")); err != nil {
		t.Fatal(err)
	}
	inSliceDir := filepath.Join(sliceDir, "libpod-escaped99.scope")
	if err := os.MkdirAll(inSliceDir, 0o755); err != nil { //nolint:gosec // synthetic cgroup
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inSliceDir, "cgroup.procs"), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inSliceDir, "memory.current"), []byte("33554432\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "cgroup"), []byte("0::/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/libpod-escaped99.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixedVerify := runUnprivileged("resource-limits", "verify", "--json")
	if fixedVerify.err != nil {
		t.Fatalf("Linux unprivileged verify after moving container into slice failed: err=%v stdout=%s stderr=%q",
			fixedVerify.err, fixedVerify.stdout, fixedVerify.stderr)
	}
	var fixedRes contract.Result
	if err := json.NewDecoder(strings.NewReader(fixedVerify.stdout)).Decode(&fixedRes); err != nil {
		t.Fatalf("decode fixed verify JSON: %v\n%s", err, fixedVerify.stdout)
	}
	if fixedRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("expected OutcomeVerified after transition, got %+v", fixedRes)
	}

	// 3. Privileged Linux verify with a missing/incomplete staged bundle still runs
	// live ancestry checks, reports root-journal uncertainty separately under
	// resources.intended_config (OK: false), and defers (exit 3) instead of passing.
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
	corruptRootVerify := runRoot("resource-limits", "verify", "--json")
	if ExitCodeFor(corruptRootVerify.err) != contract.ExitPersonMustAct {
		t.Fatalf("Linux privileged verify with missing staged bundle: exit=%d err=%v, want exit 3 deferred; stdout=%s",
			ExitCodeFor(corruptRootVerify.err), corruptRootVerify.err, corruptRootVerify.stdout)
	}
	var corruptRes contract.Result
	if err := json.NewDecoder(strings.NewReader(corruptRootVerify.stdout)).Decode(&corruptRes); err != nil {
		t.Fatalf("decode corrupt verify JSON: %v\n%s", err, corruptRootVerify.stdout)
	}
	var sawAncestryPass, sawIntendedFail bool
	for _, ch := range corruptRes.Checks {
		if ch.Name == resourcelimits.CheckContainerCgroupVerify && ch.OK {
			sawAncestryPass = true
		}
		if ch.Name == resourcelimits.CheckIntendedConfig && !ch.OK {
			sawIntendedFail = true
		}
	}
	if !sawAncestryPass || !sawIntendedFail {
		t.Fatalf("expected live ancestry PASS and separate resources.intended_config FAIL, got %+v", corruptRes.Checks)
	}
}

func TestFix6_H2_CLIRunJobPreviewOptionsAfterSeparator(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Linux {
		t.Skip("Linux run-job preview test")
	}

	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
			return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
		}
		return platform.ExecResult{}, nil
	})
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "docker -- -D run",
			args: []string{"resource-limits", "run-job", "--", "docker", "--", "-D", "run", "example"},
			want: "run --cgroup-parent=" + linux.AgentWorkSlice + " example",
		},
		{
			name: "docker -- -D create",
			args: []string{"resource-limits", "run-job", "--", "docker", "--", "-D", "create", "example"},
			want: "create --cgroup-parent=" + linux.AgentWorkSlice + " example",
		},
		{
			name: "docker -- --context default run",
			args: []string{"resource-limits", "run-job", "--", "docker", "--", "--context", "default", "run", "example"},
			want: "run --cgroup-parent=" + linux.AgentWorkSlice + " example",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			err := Execute(context.Background(), tc.args, Options{
				Stdin:                strings.NewReader(""),
				Stdout:               &out,
				Stderr:               &errOut,
				Getenv:               func(string) string { return "" },
				Version:              testVersion,
				ResourceLimitsRunner: runner,
			})
			if err != nil {
				t.Fatalf("run-job preview %v failed: %v stderr=%q", tc.args, err, errOut.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("H2 CLI preview %v = %q, want substring %q", tc.args, out.String(), tc.want)
			}
		})
	}
}
