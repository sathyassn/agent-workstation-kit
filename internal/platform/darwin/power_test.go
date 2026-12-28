package darwin_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func deskMac() platformtest.PowerState { return platformtest.PowerState{Sleep: "10", Restart: "0"} }

func textRunner(capText, customText string) *platformtest.Runner {
	return platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if slices.Contains(argv, "cap") {
			return platform.ExecResult{Stdout: capText}, nil
		}
		return platform.ExecResult{Stdout: customText}, nil
	})
}

func TestPowerSettingsReadsWallPowerOnly(t *testing.T) {
	t.Parallel()
	state := deskMac()
	state.Battery, state.UPS = true, true
	p := &darwin.PowerProvider{Runner: platformtest.NewPowerRunner(state)}
	got, err := p.Settings(t.Context())
	if err != nil {
		t.Fatalf("Settings: %v", err)
	}
	want := darwin.PowerSettings{
		Battery: true,
		UPS:     true,
		Sleep:   darwin.PowerValue{Known: true, Value: "10"},
		Restart: darwin.PowerValue{Known: true, Value: "0"},
	}
	if got != want {
		t.Fatalf("Settings = %+v, want %+v", got, want)
	}
}

// A setting must be offered by the hardware and shown with a valid value.
func TestPowerSettingIsNotKnownWithoutBothProofs(t *testing.T) {
	t.Parallel()
	const capBoth = "Capabilities for AC Power:\n sleep\n autorestart\n"
	for name, tc := range map[string]struct{ capText, customText string }{
		"not offered":     {"Capabilities for AC Power:\n sleep\n", "AC Power:\n sleep 1\n autorestart 1\n"},
		"not shown":       {capBoth, "AC Power:\n sleep 1\n"},
		"not a number":    {capBoth, "AC Power:\n sleep 1\n autorestart yes\n"},
		"another number":  {capBoth, "AC Power:\n sleep 1\n autorestart 2\n"},
		"battery offers":  {"Capabilities for AC Power:\n sleep\nCapabilities for Battery Power:\n autorestart\n", "AC Power:\n sleep 1\n autorestart 1\n"},
		"remark in value": {"Capabilities for AC Power:\n sleep\n", "AC Power:\n sleep 1 (sleep prevented by a program)\n"},
	} {
		p := &darwin.PowerProvider{Runner: textRunner(tc.capText, tc.customText)}
		got, err := p.Settings(t.Context())
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got.Restart.Known || got.Restart.Value != "" {
			t.Errorf("%s: autorestart = %+v, want not known", name, got.Restart)
		}
		if got.Sleep != (darwin.PowerValue{Known: true, Value: "1"}) {
			t.Errorf("%s: sleep = %+v, want 1", name, got.Sleep)
		}
		if _, err := p.Read(t.Context(), platform.PowerKeyACAutoRestart); !errors.Is(err, darwin.ErrPowerSettingNotKnown) {
			t.Errorf("%s: Read = %v, want ErrPowerSettingNotKnown", name, err)
		}
	}
}

func TestPowerSettingsRefusesUnexpectedOutput(t *testing.T) {
	t.Parallel()
	const capText = "Capabilities for AC Power:\n sleep\n"
	for name, tc := range map[string]struct{ capText, customText string }{
		"empty":                  {"", ""},
		"other text":             {"something else\n", "something else\n"},
		"no wall power":          {capText, "Battery Power:\n sleep 1\n"},
		"setting before heading": {capText, " sleep 1\nAC Power:\n"},
		"heading twice":          {capText, "AC Power:\n sleep 1\nAC Power:\n sleep 2\n"},
		"setting twice":          {capText, "AC Power:\n sleep 1\n sleep 2\n"},
		"unknown heading":        {capText, "AC Power:\n sleep 1\nSolar Power:\n sleep 2\n"},
	} {
		p := &darwin.PowerProvider{Runner: textRunner(tc.capText, tc.customText)}
		if _, err := p.Settings(t.Context()); !errors.Is(err, darwin.ErrPowerOutput) {
			t.Errorf("%s: Settings = %v, want ErrPowerOutput", name, err)
		}
	}
}

func TestPowerWriteChecksTheValueAndTheResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	runner := platformtest.NewPowerRunner(deskMac())
	p := &darwin.PowerProvider{Runner: runner}
	if err := p.Write(ctx, platform.PowerKeyACSleep, contract.State{Value: "0"}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	// A second write of the same value does not call pmset again.
	if err := p.Write(ctx, platform.PowerKeyACSleep, contract.State{Value: "0"}); err != nil {
		t.Fatalf("Write again: %v", err)
	}
	if got := runner.Writes(); !slices.Equal(got, []string{"-c sleep 0"}) {
		t.Fatalf("writes = %v, want one for wall power", got)
	}

	for _, bad := range []struct {
		key   contract.StateKey
		value string
	}{
		{platform.PowerKeyACSleep, "-1"},
		{platform.PowerKeyACSleep, "0 displaysleep 0"},
		{platform.PowerKeyACSleep, ""},
		{platform.PowerKeyACAutoRestart, "2"},
	} {
		if err := p.Write(ctx, bad.key, contract.State{Value: bad.value}); !errors.Is(err, platform.ErrInvalidStateValue) {
			t.Errorf("Write %s %q = %v, want ErrInvalidStateValue", bad.key, bad.value, err)
		}
	}
	if err := p.Write(ctx, "power.ac.other", contract.State{Value: "0"}); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Fatalf("Write unknown key = %v, want ErrStateKeyNotFound", err)
	}

	refused := deskMac()
	refused.Refuse = true
	p = &darwin.PowerProvider{Runner: platformtest.NewPowerRunner(refused)}
	if err := p.Write(ctx, platform.PowerKeyACSleep, contract.State{Value: "0"}); !errors.Is(err, platform.ErrProviderCommandFailed) {
		t.Fatalf("refused Write = %v, want ErrProviderCommandFailed", err)
	}

	ignored := deskMac()
	ignored.Ignore = true
	p = &darwin.PowerProvider{Runner: platformtest.NewPowerRunner(ignored)}
	if err := p.Write(ctx, platform.PowerKeyACSleep, contract.State{Value: "0"}); !errors.Is(err, darwin.ErrPowerNotChanged) {
		t.Fatalf("ignored Write = %v, want ErrPowerNotChanged", err)
	}

	noRestart := platformtest.NewPowerRunner(platformtest.PowerState{Sleep: "10"})
	p = &darwin.PowerProvider{Runner: noRestart}
	if err := p.Write(ctx, platform.PowerKeyACAutoRestart, contract.State{Value: "1"}); !errors.Is(err, darwin.ErrPowerSettingNotKnown) {
		t.Fatalf("Write of a missing setting = %v, want ErrPowerSettingNotKnown", err)
	}
	if got := noRestart.Writes(); len(got) != 0 {
		t.Fatalf("a missing setting was written: %v", got)
	}
}

func TestPowerCallsEndAfterTheTimeLimit(t *testing.T) {
	t.Parallel()
	state := deskMac()
	state.Hang = true
	p := &darwin.PowerProvider{Runner: platformtest.NewPowerRunner(state), Timeout: 20 * time.Millisecond}
	if _, err := p.Settings(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Settings = %v, want DeadlineExceeded", err)
	}
}

func TestPowerSnapshotAndRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	runner := platformtest.NewPowerRunner(deskMac())
	first := &darwin.PowerProvider{Runner: runner}
	snap, err := first.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := string(snap.Data); got != `{"version":1,"ac_sleep":"10","ac_autorestart":"0"}` {
		t.Fatalf("snapshot = %s", got)
	}
	if err := first.Write(ctx, platform.PowerKeyACSleep, contract.State{Value: platform.PowerValueNeverSleep}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Another process restores after an interruption: only the changed
	// setting is written.
	second := &darwin.PowerProvider{Runner: runner}
	if err := second.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := runner.Writes(); !slices.Equal(got, []string{"-c sleep 0", "-c sleep 10"}) {
		t.Fatalf("writes = %v", got)
	}
	again, err := second.Snapshot(ctx)
	if err != nil || string(again.Data) != string(snap.Data) {
		t.Fatalf("snapshot after Restore = %s, %v", again.Data, err)
	}
}

func TestPowerRestoreLeavesAChangeBySomebodyElse(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	runner := platformtest.NewPowerRunner(deskMac())
	p := &darwin.PowerProvider{Runner: runner}
	snap, err := p.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	for _, key := range []contract.StateKey{platform.PowerKeyACSleep, platform.PowerKeyACAutoRestart} {
		value := platform.PowerValueNeverSleep
		if key == platform.PowerKeyACAutoRestart {
			value = platform.PowerValueStartAfterFailure
		}
		if err := p.Write(ctx, key, contract.State{Value: value}); err != nil {
			t.Fatalf("Write %s: %v", key, err)
		}
	}
	runner.Change(func(s *platformtest.PowerState) { s.Sleep = "45" })
	before := runner.Writes()
	err = p.Restore(ctx, snap)
	if !errors.Is(err, darwin.ErrPowerChangedByOthers) {
		t.Fatalf("Restore = %v, want ErrPowerChangedByOthers", err)
	}
	if !strings.Contains(err.Error(), "sudo /usr/bin/pmset -c sleep 10") {
		t.Fatalf("the refusal does not say how to go on: %v", err)
	}
	if got := runner.Writes(); !slices.Equal(got, before) {
		t.Fatalf("Restore wrote %v before it refused", got[len(before):])
	}
}

func TestPowerRestoreRefusesBadSnapshots(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	p := &darwin.PowerProvider{Runner: platformtest.NewPowerRunner(deskMac())}
	if err := p.Restore(ctx, contract.Snapshot{Provider: contract.ProviderHostname, Data: []byte(`{}`)}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Fatalf("Restore of another provider = %v", err)
	}
	for _, bad := range []string{`{`, `{"version":2}`, `{"version":1,"extra":true}`, `{"version":1,"ac_sleep":"soon"}`, `{"version":1,"ac_autorestart":"7"}`} {
		if err := p.Restore(ctx, contract.Snapshot{Provider: contract.ProviderPower, Data: []byte(bad)}); !errors.Is(err, platform.ErrCorruptSnapshot) {
			t.Errorf("Restore %s = %v, want ErrCorruptSnapshot", bad, err)
		}
	}
}

func TestPowerCommand(t *testing.T) {
	t.Parallel()
	got, err := darwin.PowerCommand(platform.PowerKeyACAutoRestart, platform.PowerValueStartAfterFailure)
	if err != nil || got != "sudo /usr/bin/pmset -c autorestart 1" {
		t.Fatalf("PowerCommand = %q, %v", got, err)
	}
	if _, err := darwin.PowerCommand(platform.PowerKeyACAutoRestart, "1; true"); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Fatalf("PowerCommand with a bad value = %v", err)
	}
}
