package darwin_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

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
				return platform.ExecResult{Stdout: "1048576\n2097152\n"}, nil
			}
			return platform.ExecResult{ExitCode: 1}, nil
		}),
	}
	hw, err := hwReader.ReadHardware(ctx)
	if err != nil || hw.TotalRAMBytes != 68719476736 || hw.LogicalCPUs != 12 {
		t.Fatalf("ReadHardware = (%+v, %v)", hw, err)
	}
	rootBase, err := hwReader.ReadBaselineEstimate(ctx, true)
	if err != nil || !rootBase.Approximate || rootBase.Bytes != 6442450944 || !strings.Contains(rootBase.Source, "footprint") {
		t.Fatalf("ReadBaselineEstimate(root) = (%+v, %v)", rootBase, err)
	}
	userBase, err := hwReader.ReadBaselineEstimate(ctx, false)
	if err != nil || !userBase.Approximate || userBase.Bytes != (1048576+2097152)*1024 || !strings.Contains(userBase.Source, "ps RSS") {
		t.Fatalf("ReadBaselineEstimate(user) = (%+v, %v)", userBase, err)
	}
}
