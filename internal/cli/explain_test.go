package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

type cliFuncRunner func(context.Context, platform.ExecSpec) (platform.ExecResult, error)

func (f cliFuncRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

func executeWithResources(t *testing.T, resOpts *ResourceCLIOptions, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	err := Execute(t.Context(), args, Options{
		Stdin:     strings.NewReader(""),
		Stdout:    &out,
		Stderr:    &errOut,
		Getenv:    func(string) string { return "" },
		Version:   testVersion,
		Resources: resOpts,
	})
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

// TestExplainResourceDefaultsGoldenAndJSON covers TSK-032 AC-2 with golden
// plain output and JSON schema conformance against explain.schema.json.
func TestExplainResourceDefaultsGoldenAndJSON(t *testing.T) {
	t.Parallel()

	explainSchema := compileSchema(t, "explain")

	goldenCases := []struct {
		name   string
		golden string
		args   []string
	}{
		{
			name:   "unit resource-limits",
			golden: "explain-resource-limits",
			args:   []string{"explain", "resource-limits"},
		},
		{
			name:   "unit resource-limits sources",
			golden: "explain-resource-limits-sources",
			args:   []string{"explain", "resource-limits", "--sources"},
		},
		{
			name:   "setting macos_qos",
			golden: "explain-macos-qos",
			args:   []string{"explain", "resources.macos_qos"},
		},
		{
			name:   "setting macos_launchd_process_type",
			golden: "explain-macos-launchd-process-type",
			args:   []string{"explain", "resources.macos_launchd_process_type"},
		},
		{
			name:   "setting reserve_fixed_desktop_gib",
			golden: "explain-reserve-fixed-desktop-gib",
			args:   []string{"explain", "resources.reserve_fixed_desktop_gib"},
		},
	}

	for _, tc := range goldenCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := execute(t, tc.args...)
			if r.err != nil || r.stderr != "" {
				t.Fatalf("wskit %v: err=%v stderr=%q", tc.args, r.err, r.stderr)
			}
			checkGolden(t, tc.golden, r.stdout)
		})
	}

	// JSON output validates against explain.schema.json for unit and settings.
	for _, subject := range []string{
		"resource-limits",
		"resources.macos_qos",
		"resources.macos_nice",
		"resources.macos_launchd_process_type",
		"resources.reserve_fixed_desktop_gib",
		"macos_qos",
	} {
		rj := execute(t, "explain", subject, "--json")
		if rj.err != nil || rj.stderr != "" {
			t.Fatalf("wskit explain %s --json: err=%v stderr=%q", subject, rj.err, rj.stderr)
		}
		validateJSON(t, explainSchema, []byte(rj.stdout))
		var exp contract.Explain
		if err := json.Unmarshal([]byte(rj.stdout), &exp); err != nil {
			t.Fatalf("unmarshal explain %s: %v", subject, err)
		}
		if len(exp.Sources) == 0 {
			t.Errorf("explain %s has no sources", subject)
		}
	}

	// Unit-scoped explain alias works identically.
	ru := execute(t, "resource-limits", "explain", "macos_qos")
	if ru.err != nil || !strings.Contains(ru.stdout, "resources.macos_qos") {
		t.Fatalf("wskit resource-limits explain macos_qos: err=%v stdout=%q", ru.err, ru.stdout)
	}

	// Unknown subject fails with usage error (exit 2).
	rBad := execute(t, "explain", "resources.nonexistent_knob")
	if ExitCodeFor(rBad.err) != contract.ExitRefused {
		t.Fatalf("unknown explain subject exit=%d, want 2", ExitCodeFor(rBad.err))
	}
}

func TestResourceLimitsCLIMacOSPlanSetupAndVerifyTerminal(t *testing.T) {
	t.Parallel()

	fakeRunner := cliFuncRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		switch spec.Argv[0] {
		case "/bin/launchctl":
			if len(spec.Argv) == 3 && spec.Argv[1] == "limit" {
				if spec.Argv[2] == "maxfiles" {
					return platform.ExecResult{Stdout: "\tmaxfiles    256            unlimited\n"}, nil
				}
				if spec.Argv[2] == "maxproc" {
					return platform.ExecResult{Stdout: "\tmaxproc     2666           4000\n"}, nil
				}
			}
		case "/usr/sbin/sysctl":
			switch spec.Argv[len(spec.Argv)-1] {
			case "hw.memsize":
				return platform.ExecResult{Stdout: "68719476736\n"}, nil
			case "hw.logicalcpu":
				return platform.ExecResult{Stdout: "12\n"}, nil
			case "kern.memorystatus_vm_pressure_level":
				return platform.ExecResult{Stdout: "2\n"}, nil
			}
		case "/usr/bin/taskinfo":
			if spec.Argv[len(spec.Argv)-1] == "7001" {
				return platform.ExecResult{Stdout: "effective policy:\n\tqos clamp: utility\n"}, nil
			}
			return platform.ExecResult{Stdout: "effective policy:\n\tqos clamp: none\n"}, nil
		case "/bin/ps":
			if spec.Argv[len(spec.Argv)-1] == "7001" {
				return platform.ExecResult{Stdout: " 5\n"}, nil
			}
			return platform.ExecResult{Stdout: " 0\n"}, nil
		}
		return platform.ExecResult{ExitCode: 1}, nil
	})

	resOpts := &ResourceCLIOptions{
		OS:       "darwin",
		Root:     t.TempDir(),
		Runner:   fakeRunner,
		Taskinfo: "/usr/bin/taskinfo",
		PS:       "/bin/ps",
	}

	// AC-1: macOS plan shows applied limits and recorded capability gap.
	rp := executeWithResources(t, resOpts, "resource-limits", "plan", "--platform", "darwin")
	if rp.err != nil {
		t.Fatalf("resource-limits plan --platform darwin: err=%v stderr=%q", rp.err, rp.stderr)
	}
	for _, want := range []string{"launchd.limit.maxfiles", "65536 soft / 524288 hard", "no per-group memory ceiling", "HAND-OVER", resourcelimits.MacOSWrapperPath} {
		if !strings.Contains(rp.stdout, want) {
			t.Errorf("macOS plan stdout missing %q:\n%s", want, rp.stdout)
		}
	}

	// AC-3: setup --stage resources prints the hand-over on macOS and Linux.
	rsMac := executeWithResources(t, resOpts, "setup", "--stage", "resources")
	if rsMac.err != nil || !strings.Contains(rsMac.stdout, resourcelimits.MacOSWrapperPath) || !strings.Contains(rsMac.stdout, "HAND-OVER") {
		t.Fatalf("setup --stage resources (darwin): err=%v stdout=%q", rsMac.err, rsMac.stdout)
	}
	rsLinux := executeWithResources(t, &ResourceCLIOptions{OS: "linux"}, "setup", "--stage", "resources")
	if rsLinux.err != nil || !strings.Contains(rsLinux.stdout, resourcelimits.LinuxWrapperPath) || !strings.Contains(rsLinux.stdout, "HAND-OVER") {
		t.Fatalf("setup --stage resources (linux): err=%v stdout=%q", rsLinux.err, rsLinux.stdout)
	}

	// AC-3: verify-terminal passes on set terminal and fails on unset terminal (macOS).
	vMacOK := executeWithResources(t, resOpts, "resource-limits", "verify-terminal", "--os", "darwin", "--pid", "7001")
	if vMacOK.err != nil || !strings.Contains(vMacOK.stdout, "PASS darwin:") {
		t.Fatalf("verify-terminal darwin good: err=%v stdout=%q", vMacOK.err, vMacOK.stdout)
	}
	vMacBad := executeWithResources(t, resOpts, "resource-limits", "verify-terminal", "--os", "darwin", "--pid", "7002")
	if ExitCodeFor(vMacBad.err) != contract.ExitFailed || !strings.Contains(vMacBad.stdout, "FAIL darwin:") {
		t.Fatalf("verify-terminal darwin unset: err=%v stdout=%q", vMacBad.err, vMacBad.stdout)
	}

	// AC-3: verify-terminal passes on agent-work.slice and fails on unset slice (Linux).
	tmp := t.TempDir()
	goodCG := filepath.Join(tmp, "good")
	badCG := filepath.Join(tmp, "bad")
	if err := os.WriteFile(goodCG, []byte("0::/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/a.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badCG, []byte("0::/user.slice/user-1001.slice/user@1001.service/orca_ptys_1.slice/a.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vLinOK := executeWithResources(t, resOpts, "resource-limits", "verify-terminal", "--os", "linux", "--cgroup-file", goodCG)
	if vLinOK.err != nil || !strings.Contains(vLinOK.stdout, "PASS linux:") {
		t.Fatalf("verify-terminal linux good: err=%v stdout=%q", vLinOK.err, vLinOK.stdout)
	}
	vLinBad := executeWithResources(t, resOpts, "resource-limits", "verify-terminal", "--os", "linux", "--cgroup-file", badCG)
	if ExitCodeFor(vLinBad.err) != contract.ExitFailed || !strings.Contains(vLinBad.stdout, "FAIL linux:") {
		t.Fatalf("verify-terminal linux unset: err=%v stdout=%q", vLinBad.err, vLinBad.stdout)
	}

	// check-pressure returns structured warn decision from fake sysctl (code 2).
	cp := executeWithResources(t, resOpts, "resource-limits", "check-pressure", "--json")
	if cp.err != nil {
		t.Fatalf("check-pressure --json: err=%v stderr=%q", cp.err, cp.stderr)
	}
	var dec darwin.PressureDecision
	if err := json.Unmarshal([]byte(cp.stdout), &dec); err != nil {
		t.Fatalf("unmarshal check-pressure: %v", err)
	}
	if dec.Level != darwin.PressureWarn || dec.AdmitHeavy || !dec.AdmitLight || dec.StopNewestHeavy {
		t.Fatalf("unexpected pressure decision: %+v", dec)
	}
}

func TestResourceLimitsPlanDarwinOffHostCLI(t *testing.T) {
	t.Parallel()

	// M1: running `wskit resource-limits plan --os darwin` without fake runners on
	// a non-Mac host must succeed cleanly instead of failing on /bin/launchctl.
	r := execute(t, "resource-limits", "plan", "--os", "darwin")
	if r.err != nil {
		t.Fatalf("resource-limits plan --os darwin failed off-host: err=%v stderr=%q", r.err, r.stderr)
	}
	for _, want := range []string{"launchd.limit.maxfiles", "no per-group memory ceiling", "HAND-OVER", resourcelimits.MacOSWrapperPath} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("off-host darwin plan stdout missing %q:\n%s", want, r.stdout)
		}
	}
}
