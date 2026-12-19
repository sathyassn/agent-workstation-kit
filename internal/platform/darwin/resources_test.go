package darwin_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

type funcRunner func(context.Context, platform.ExecSpec) (platform.ExecResult, error)

func (f funcRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

func newFakeLaunchctlRunner(maxfiles, maxproc string) platform.CommandRunner {
	var mu sync.Mutex
	mf := maxfiles
	mp := maxproc
	return funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(spec.Argv) < 2 || spec.Argv[1] != "limit" {
			return platform.ExecResult{ExitCode: 1, Stderr: "unexpected command"}, nil
		}
		if len(spec.Argv) == 3 {
			switch spec.Argv[2] {
			case "maxfiles":
				return platform.ExecResult{Stdout: "\tmaxfiles    " + strings.ReplaceAll(mf, " ", "          ") + "\n"}, nil
			case "maxproc":
				return platform.ExecResult{Stdout: "\tmaxproc     " + strings.ReplaceAll(mp, " ", "           ") + "\n"}, nil
			}
		}
		if len(spec.Argv) == 5 {
			switch spec.Argv[2] {
			case "maxfiles":
				mf = spec.Argv[3] + " " + spec.Argv[4]
				return platform.ExecResult{}, nil
			case "maxproc":
				mp = spec.Argv[3] + " " + spec.Argv[4]
				return platform.ExecResult{}, nil
			}
		}
		return platform.ExecResult{ExitCode: 1, Stderr: "unexpected args"}, nil
	})
}

func TestLaunchdLimitsProviderContractAndRoundTrip(t *testing.T) {
	t.Parallel()

	prov := &darwin.LaunchdLimitsProvider{
		Runner:    newFakeLaunchctlRunner("65536 524288", "2048 4096"),
		Launchctl: "/bin/launchctl",
	}
	if prov.Name() != contract.ProviderLaunchd {
		t.Fatalf("Name() = %q, want %q", prov.Name(), contract.ProviderLaunchd)
	}

	ctx := t.Context()
	for _, tc := range []struct {
		key    contract.StateKey
		before string
		after  string
	}{
		{key: darwin.LaunchdLimitKeyMaxFiles, before: "65536 524288", after: "131072 1048576"},
		{key: darwin.LaunchdLimitKeyMaxProc, before: "2048 4096", after: "3072 6144"},
	} {
		gotBefore, err := prov.Read(ctx, tc.key)
		if err != nil || gotBefore.Value != tc.before {
			t.Fatalf("Read(%s) before = (%q, %v), want %q", tc.key, gotBefore.Value, err, tc.before)
		}
		snap, err := prov.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot(%s): %v", tc.key, err)
		}
		if err := prov.Write(ctx, tc.key, contract.State{Value: tc.after}); err != nil {
			t.Fatalf("Write(%s): %v", tc.key, err)
		}
		gotAfter, err := prov.Read(ctx, tc.key)
		if err != nil || gotAfter.Value != tc.after {
			t.Fatalf("Read(%s) after = (%q, %v), want %q", tc.key, gotAfter.Value, err, tc.after)
		}
		if err := prov.Restore(ctx, snap); err != nil {
			t.Fatalf("Restore(%s): %v", tc.key, err)
		}
		gotRestored, err := prov.Read(ctx, tc.key)
		if err != nil || gotRestored.Value != tc.before {
			t.Fatalf("Read(%s) restored = (%q, %v), want %q", tc.key, gotRestored.Value, err, tc.before)
		}
	}
	// Reject unknown state key.
	if _, err := prov.Read(ctx, "launchd.limit.unknown"); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Fatalf("Read(unknown) = %v, want ErrStateKeyNotFound", err)
	}
	// Reject soft > hard.
	if err := prov.Write(ctx, darwin.LaunchdLimitKeyMaxProc, contract.State{Value: "8192 4096"}); !errors.Is(err, darwin.ErrInvalidResourceConfig) {
		t.Fatalf("Write(soft > hard) = %v, want ErrInvalidResourceConfig", err)
	}
	// Reject wrong snapshot provider.
	if err := prov.Restore(ctx, contract.Snapshot{Provider: contract.ProviderHostname, Data: []byte(`{}`)}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Fatalf("Restore(wrong provider) = %v, want ErrSnapshotProviderMismatch", err)
	}
	// Reject corrupt snapshot.
	if err := prov.Restore(ctx, contract.Snapshot{Provider: contract.ProviderLaunchd, Data: []byte(`{"version":99}`)}); !errors.Is(err, platform.ErrCorruptSnapshot) {
		t.Fatalf("Restore(bad version) = %v, want ErrCorruptSnapshot", err)
	}
}

func TestRenderLaunchdPlistsAndAgentWorkWrapper(t *testing.T) {
	t.Parallel()

	limitsPlist, err := darwin.RenderLaunchdLimitsPlist(
		darwin.DefaultResourceLimitsLabel,
		darwin.ResourceLimit{Soft: 65536, Hard: 524288},
		darwin.ResourceLimit{Soft: 2048, Hard: 4096},
	)
	if err != nil {
		t.Fatalf("RenderLaunchdLimitsPlist: %v", err)
	}
	for _, want := range []string{darwin.DefaultResourceLimitsLabel, "/bin/launchctl", "maxfiles 65536 524288", "maxproc 2048 4096", "<key>RunAtLoad</key><true/>"} {
		if !strings.Contains(string(limitsPlist), want) {
			t.Errorf("limits plist missing %q", want)
		}
	}

	svcPlist, err := darwin.RenderAgentServicePolicyPlist(
		darwin.DefaultAgentServicePolicyLabel,
		darwin.ProcessTypeBackground,
		5,
		darwin.ResourceLimit{Soft: 65536, Hard: 524288},
		darwin.ResourceLimit{Soft: 2048, Hard: 4096},
	)
	if err != nil {
		t.Fatalf("RenderAgentServicePolicyPlist: %v", err)
	}
	for _, want := range []string{"<key>ProcessType</key><string>Background</string>", "<key>Nice</key><integer>5</integer>", "<key>NumberOfFiles</key><integer>65536</integer>"} {
		if !strings.Contains(string(svcPlist), want) {
			t.Errorf("service policy plist missing %q", want)
		}
	}

	wrapper, err := darwin.RenderAgentWorkWrapper(darwin.QoSUtility, 5)
	if err != nil {
		t.Fatalf("RenderAgentWorkWrapper: %v", err)
	}
	for _, want := range []string{"/usr/sbin/taskpolicy", "-c utility", "/usr/bin/nice", "-n 5", "AGENT_WORK_WRAPPED"} {
		if !strings.Contains(string(wrapper), want) {
			t.Errorf("wrapper missing %q", want)
		}
	}

	wrapperNoNice, err := darwin.RenderAgentWorkWrapper(darwin.QoSBackground, 0)
	if err != nil {
		t.Fatalf("RenderAgentWorkWrapper(nice=0): %v", err)
	}
	if strings.Contains(string(wrapperNoNice), "/usr/bin/nice") {
		t.Errorf("wrapper with nice=0 should not invoke nice:\n%s", string(wrapperNoNice))
	}
}

func TestProcessPolicyInspectorPressureAndBaseline(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	inspector := &darwin.ProcessPolicyInspector{
		Taskinfo: "/usr/bin/taskinfo",
		PS:       "/bin/ps",
		Runner: funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			switch spec.Argv[0] {
			case "/usr/bin/taskinfo":
				if spec.Argv[len(spec.Argv)-1] == "101" {
					return platform.ExecResult{Stdout: "effective policy:\n\tqos clamp: utility\n"}, nil
				}
				return platform.ExecResult{Stdout: "effective policy:\n\tqos clamp: none\n"}, nil
			case "/bin/ps":
				if spec.Argv[len(spec.Argv)-1] == "101" {
					return platform.ExecResult{Stdout: "  5\n"}, nil
				}
				return platform.ExecResult{Stdout: "  0\n"}, nil
			}
			return platform.ExecResult{ExitCode: 1}, nil
		}),
	}

	good, err := inspector.InspectPID(ctx, 101)
	if err != nil {
		t.Fatalf("InspectPID(101): %v", err)
	}
	if !good.MeetsCeiling(darwin.QoSUtility, 5) {
		t.Fatalf("PID 101 policy %+v should satisfy utility + nice 5", good)
	}

	unset, err := inspector.InspectPID(ctx, 202)
	if err != nil {
		t.Fatalf("InspectPID(202): %v", err)
	}
	if unset.MeetsCeiling(darwin.QoSUtility, 5) {
		t.Fatalf("PID 202 policy %+v should NOT satisfy utility + nice 5", unset)
	}

	for _, tc := range []struct {
		name           string
		raw            string
		exitCode       int
		wantLevel      darwin.PressureLevel
		wantAdmitHeavy bool
		wantAdmitLight bool
		wantStop       bool
	}{
		{name: "normal", raw: "1\n", wantLevel: darwin.PressureNormal, wantAdmitHeavy: true, wantAdmitLight: true, wantStop: false},
		{name: "warn", raw: "2\n", wantLevel: darwin.PressureWarn, wantAdmitHeavy: false, wantAdmitLight: true, wantStop: false},
		{name: "critical", raw: "4\n", wantLevel: darwin.PressureCritical, wantAdmitHeavy: false, wantAdmitLight: false, wantStop: true},
		{name: "unreadable", exitCode: 1, wantLevel: darwin.PressureUnknown, wantAdmitHeavy: false, wantAdmitLight: true, wantStop: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader := &darwin.MemoryPressureReader{
				Sysctl: "/usr/sbin/sysctl",
				Runner: funcRunner(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
					return platform.ExecResult{Stdout: tc.raw, ExitCode: tc.exitCode}, nil
				}),
			}
			level := reader.ReadLevel(ctx)
			if level != tc.wantLevel {
				t.Fatalf("ReadLevel() = %q, want %q", level, tc.wantLevel)
			}
			dec := darwin.EvaluatePressure(level, darwin.PressureWarnDeferHeavy, darwin.PressureCriticalStopNewest)
			if dec.AdmitHeavy != tc.wantAdmitHeavy || dec.AdmitLight != tc.wantAdmitLight || dec.StopNewestHeavy != tc.wantStop {
				t.Fatalf("EvaluatePressure(%s) = %+v", level, dec)
			}
		})
	}

	hwReader := &darwin.HostHardwareReader{
		Sysctl:    "/usr/sbin/sysctl",
		Footprint: "/usr/bin/footprint",
		PS:        "/bin/ps",
		Runner: funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			switch spec.Argv[0] {
			case "/usr/sbin/sysctl":
				if spec.Argv[len(spec.Argv)-1] == "hw.memsize" {
					return platform.ExecResult{Stdout: "68719476736\n"}, nil
				}
				return platform.ExecResult{Stdout: "12\n"}, nil
			case "/usr/bin/footprint":
				return platform.ExecResult{Stdout: "Total phys_footprint: 6442450944\n"}, nil
			case "/bin/ps":
				return platform.ExecResult{Stdout: "root 1048576\nalice 2097152\nagent-01 4194304\n"}, nil
			}
			return platform.ExecResult{ExitCode: 1}, nil
		}),
	}
	hw, err := hwReader.ReadHardware(ctx)
	if err != nil || hw.TotalRAMBytes != 68719476736 || hw.LogicalCPUs != 12 {
		t.Fatalf("ReadHardware = (%+v, %v)", hw, err)
	}
	rootBase, err := hwReader.ReadBaselineEstimate(ctx, true)
	if err != nil || !rootBase.Approximate || !rootBase.Informational || rootBase.Bytes != 6442450944 || !strings.Contains(rootBase.Source, "footprint") {
		t.Fatalf("ReadBaselineEstimate(root) = (%+v, %v)", rootBase, err)
	}
	userBase, err := hwReader.ReadBaselineEstimateExcluding(ctx, false, "agent-01")
	if err != nil || !userBase.Approximate || !userBase.Informational || userBase.Bytes != (1048576+2097152)*1024 || !strings.Contains(userBase.Source, "excluding agent-01") {
		t.Fatalf("ReadBaselineEstimateExcluding(user) = (%+v, %v)", userBase, err)
	}
	allBase, err := hwReader.ReadBaselineEstimate(ctx, false)
	if err != nil || !allBase.Approximate || !allBase.Informational || allBase.Bytes != (1048576+2097152+4194304)*1024 || !strings.Contains(allBase.Source, "ps RSS") {
		t.Fatalf("ReadBaselineEstimate(user all) = (%+v, %v)", allBase, err)
	}
}

func TestAgentWorkWrapperPreventsSelfExecLoop(t *testing.T) {
	t.Parallel()

	wrapperData, err := darwin.RenderAgentWorkWrapper(darwin.QoSUtility, 5)
	if err != nil {
		t.Fatalf("RenderAgentWorkWrapper: %v", err)
	}
	tmp := t.TempDir()
	wrapperPath := filepath.Join(tmp, "agent-work-shell")
	if err := os.WriteFile(wrapperPath, wrapperData, 0o755); err != nil { //nolint:gosec // executable test wrapper script
		t.Fatal(err)
	}
	linkPath := filepath.Join(tmp, "login-shell")
	if err := os.Symlink(wrapperPath, linkPath); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		shellEnv string
		dir      string
		cmdPath  string
		argv0    string
	}{
		{
			name:     "relative invocation with SHELL set to wrapper path",
			shellEnv: wrapperPath,
			dir:      tmp,
			cmdPath:  "./agent-work-shell",
			argv0:    "./agent-work-shell",
		},
		{
			name:     "symlink invocation with SHELL set to wrapper path",
			shellEnv: wrapperPath,
			dir:      tmp,
			cmdPath:  linkPath,
			argv0:    linkPath,
		},
		{
			name:     "SHELL symlink pointing to wrapper path",
			shellEnv: linkPath,
			dir:      tmp,
			cmdPath:  wrapperPath,
			argv0:    wrapperPath,
		},
		{
			name:     "login argv0 with leading dash and SHELL set to wrapper",
			shellEnv: wrapperPath,
			dir:      tmp,
			cmdPath:  wrapperPath,
			argv0:    "-agent-work-shell",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, tc.cmdPath, "-c", "printf escaped") //nolint:gosec // test temp wrapper
			cmd.Args[0] = tc.argv0
			cmd.Dir = tc.dir
			cmd.WaitDelay = 200 * time.Millisecond
			cmd.Env = []string{
				"PATH=/usr/bin:/bin",
				"SHELL=" + tc.shellEnv,
				"AGENT_WORK_WRAPPED=1",
			}
			out, runErr := cmd.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("wrapper entered self-exec loop (timed out): err=%v out=%q", runErr, string(out))
			}
			if runErr != nil {
				t.Fatalf("wrapper failed to fall back cleanly: err=%v out=%q", runErr, string(out))
			}
			if strings.TrimSpace(string(out)) != "escaped" {
				t.Fatalf("wrapper output = %q, want %q", string(out), "escaped")
			}
		})
	}
}

func TestTaskinfoAndFootprintHardenedParsers(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// H1: Effective policy "none" must override an earlier Requested policy clamp,
	// and THREAD_QOS_* tokens / parenthetical suffixes must parse cleanly.
	taskinfoCases := []struct {
		name      string
		stdout    string
		wantClamp bool
		wantQoS   darwin.QoSClass
		wantErr   bool
	}{
		{
			name:      "requested utility overridden by effective none",
			stdout:    "Requested policy:\n\tqos clamp: utility\nEffective policy:\n\tqos clamp: none\n",
			wantClamp: false,
		},
		{
			name:      "THREAD_QOS_UTILITY token with numeric suffix",
			stdout:    "Effective policy:\n\tqos clamp: THREAD_QOS_UTILITY (2)\n",
			wantClamp: true,
			wantQoS:   darwin.QoSUtility,
		},
		{
			name:      "THREAD_QOS_BACKGROUND token with underscore key",
			stdout:    "Effective policy:\n\tqos_clamp: THREAD_QOS_BACKGROUND\n",
			wantClamp: true,
			wantQoS:   darwin.QoSBackground,
		},
		{
			name:      "following section does not bleed into effective policy",
			stdout:    "Effective policy:\n\trole: default\nSuppressed:\n\tqos clamp: background\n",
			wantClamp: false,
		},
		{
			name:    "requested utility with live none rejected without effective section",
			stdout:  "Requested policy:\n  qos clamp: utility\nLive policy:\n  qos clamp: none\n",
			wantErr: true,
		},
		{
			name:    "requested-only utility clamp rejected",
			stdout:  "Requested policy:\n  qos clamp: utility\n",
			wantErr: true,
		},
		{
			name:      "indented requested utility with indented effective none is unclamped",
			stdout:    "  Requested policy:\n    qos clamp: utility\n  Effective policy:\n    qos clamp: none\n",
			wantClamp: false,
		},
		{
			name:      "indented requested none with indented effective utility parses utility",
			stdout:    "  Requested policy:\n    qos clamp: none\n  Effective policy:\n    qos clamp: utility\n",
			wantClamp: true,
			wantQoS:   darwin.QoSUtility,
		},
		{
			name:    "unrelated section only rejected",
			stdout:  "Suppressed:\n  qos clamp: utility\n",
			wantErr: true,
		},
		{
			name:    "sectionless qos clamp rejected as ambiguous",
			stdout:  "qos clamp: utility\n",
			wantErr: true,
		},
		{
			name:    "duplicate effective policy sections rejected as ambiguous",
			stdout:  "Effective policy:\n\tqos clamp: utility\nEffective policy:\n\tqos clamp: none\n",
			wantErr: true,
		},
		{
			name:    "unrecognised effective clamp token rejected",
			stdout:  "Effective policy:\n\tqos clamp: mystery_tier\n",
			wantErr: true,
		},
		{
			name:    "conflicting clamp lines inside effective section rejected",
			stdout:  "Effective policy:\n\tqos clamp: utility\n\tqos clamp: none\n",
			wantErr: true,
		},
		{
			name:      "nested subheader inside effective section does not bleed",
			stdout:    "Effective policy:\n\trole: default\n\tsuppressed:\n\t\tqos clamp: background\n",
			wantClamp: false,
		},
		{
			name:      "unindented clamp line after effective section does not bleed",
			stdout:    "Effective policy:\n\trole: default\nqos clamp: utility\n",
			wantClamp: false,
		},
		{
			name:    "empty unrecognisable output fails closed",
			stdout:  "unexpected garbage output\n",
			wantErr: true,
		},
	}

	for _, tc := range taskinfoCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			insp := &darwin.ProcessPolicyInspector{
				Taskinfo: "/usr/bin/taskinfo",
				PS:       "/bin/ps",
				Runner: funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if spec.Argv[0] == "/usr/bin/taskinfo" {
						return platform.ExecResult{Stdout: tc.stdout}, nil
					}
					return platform.ExecResult{Stdout: " 5\n"}, nil
				}),
			}
			pol, err := insp.InspectPID(ctx, 4242)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("InspectPID() succeeded (%+v), want error", pol)
				}
				return
			}
			if err != nil {
				t.Fatalf("InspectPID(): %v", err)
			}
			if pol.HasQoSClamp != tc.wantClamp || (tc.wantClamp && pol.QoSClamp != tc.wantQoS) {
				t.Fatalf("InspectPID() = (HasQoSClamp=%v, QoSClamp=%q), want (%v, %q)",
					pol.HasQoSClamp, pol.QoSClamp, tc.wantClamp, tc.wantQoS)
			}
		})
	}

	// H1: footprint must pass -f bytes (not --bytes), ignore "Total processes: N",
	// and handle unit-suffixed grand totals and per-process footprints.
	var sawFootprintArgs []string
	fpReader := &darwin.HostHardwareReader{
		Footprint: "/usr/bin/footprint",
		Runner: funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			sawFootprintArgs = append([]string(nil), spec.Argv...)
			return platform.ExecResult{Stdout: strings.Join([]string{
				"Total processes: 312",
				"ProcessA [101]: 64-bit    Footprint: 128 MB (16384 bytes per page)",
				"TOTAL    128 MB    0 B    0 B    42",
				"Grand Total Footprint: 6.00 GB",
			}, "\n") + "\n"}, nil
		}),
	}
	est, err := fpReader.ReadBaselineEstimate(ctx, true)
	if err != nil {
		t.Fatalf("ReadBaselineEstimate(root): %v", err)
	}
	wantBytes := int64(6) * 1024 * 1024 * 1024
	if est.Bytes != wantBytes {
		t.Fatalf("footprint parsed %d bytes, want %d (must ignore Total processes and per-process TOTAL)", est.Bytes, wantBytes)
	}
	if strings.Contains(strings.Join(sawFootprintArgs, " "), "--bytes") {
		t.Fatalf("footprint args %v must not use unconfirmed --bytes flag", sawFootprintArgs)
	}
	if strings.Join(sawFootprintArgs, " ") != "/usr/bin/footprint -a -f bytes" {
		t.Fatalf("footprint args = %v, want [/usr/bin/footprint -a -f bytes]", sawFootprintArgs)
	}

	// H1: per-process Footprint headers sum cleanly when no grand-total line appears,
	// and Total processes alone must fail parsing.
	fpSumReader := &darwin.HostHardwareReader{
		Footprint: "/usr/bin/footprint",
		Runner: funcRunner(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
			return platform.ExecResult{Stdout: strings.Join([]string{
				"ProcessA [101]: 64-bit    Footprint: 128 MB (16384 bytes per page)",
				"ProcessB [102]: 64-bit    Footprint: 256 MB (16384 bytes per page)",
			}, "\n") + "\n"}, nil
		}),
	}
	sumEst, err := fpSumReader.ReadBaselineEstimate(ctx, true)
	if err != nil || sumEst.Bytes != int64(384)*1024*1024 {
		t.Fatalf("per-process footprint sum = (%+v, %v), want 384 MiB", sumEst, err)
	}

	fpBadReader := &darwin.HostHardwareReader{
		Footprint: "/usr/bin/footprint",
		Runner: funcRunner(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
			return platform.ExecResult{Stdout: "Total processes: 312\n"}, nil
		}),
	}
	if badEst, err := fpBadReader.ReadBaselineEstimate(ctx, true); err == nil {
		t.Fatalf("Total processes alone must fail parse, got %+v", badEst)
	}
}

func TestQoSClassesAlignWithTaskpolicyAndDefaultOmitsFlag(t *testing.T) {
	t.Parallel()

	// M2: user-initiated is not a valid taskpolicy -c clamp class.
	if darwin.QoSClass("user-initiated").Valid() {
		t.Fatal("user-initiated must not be a valid macOS QoS class")
	}
	if _, err := darwin.RenderAgentWorkWrapper(darwin.QoSClass("user-initiated"), 5); err == nil {
		t.Fatal("RenderAgentWorkWrapper(user-initiated) must fail")
	}

	// M2: maintenance is a valid taskpolicy -c clamp class and strictest tier.
	if !darwin.QoSMaintenance.Valid() || !darwin.QoSMaintenance.IsTaskpolicyClamp() {
		t.Fatal("maintenance must be a valid taskpolicy -c clamp tier")
	}
	if !darwin.QoSMaintenance.AtLeastAsConstrained(darwin.QoSBackground) {
		t.Fatal("maintenance must be at least as constrained as background")
	}
	maintWrapper, err := darwin.RenderAgentWorkWrapper(darwin.QoSMaintenance, 5)
	if err != nil {
		t.Fatalf("RenderAgentWorkWrapper(maintenance, 5): %v", err)
	}
	if !strings.Contains(string(maintWrapper), "-c maintenance") {
		t.Fatalf("maintenance wrapper missing -c maintenance:\n%s", string(maintWrapper))
	}

	// M2: default opts out of taskpolicy -c while keeping nice.
	wrapper, err := darwin.RenderAgentWorkWrapper(darwin.QoSDefault, 5)
	if err != nil {
		t.Fatalf("RenderAgentWorkWrapper(default, 5): %v", err)
	}
	s := string(wrapper)
	if strings.Contains(s, "taskpolicy") || strings.Contains(s, "-c default") {
		t.Fatalf("default QoS wrapper must omit taskpolicy -c:\n%s", s)
	}
	if !strings.Contains(s, "/usr/bin/nice") || !strings.Contains(s, "-n 5") {
		t.Fatalf("default QoS wrapper with nice=5 must preserve nice:\n%s", s)
	}

	// M2: default with nice=0 omits both taskpolicy and nice.
	plainWrapper, err := darwin.RenderAgentWorkWrapper(darwin.QoSDefault, 0)
	if err != nil {
		t.Fatalf("RenderAgentWorkWrapper(default, 0): %v", err)
	}
	ps := string(plainWrapper)
	if strings.Contains(ps, "taskpolicy") || strings.Contains(ps, "/usr/bin/nice") {
		t.Fatalf("default QoS with nice=0 must omit taskpolicy and nice:\n%s", ps)
	}
}
