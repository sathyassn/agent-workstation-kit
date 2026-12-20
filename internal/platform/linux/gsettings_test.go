package linux_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestLinuxGSettingsProviderStateProviderLifecycle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	})
	p := &linux.GSettingsProvider{
		Runner:      runner,
		CheckBinary: func(string) error { return nil },
	}
	if p.Name() != contract.ProviderGSettings {
		t.Fatalf("Name() = %q, want %q", p.Name(), contract.ProviderGSettings)
	}

	for _, key := range []contract.StateKey{
		platform.GSettingsKeyNotificationsShowInLockScreen,
		platform.GSettingsKeyNotificationsSettingsDaemonEnable,
	} {
		t.Run(string(key), func(t *testing.T) {
			before, err := p.Read(ctx, key)
			if err != nil || before.Value != "true" {
				t.Fatalf("Read before = %+v, %v; want true", before, err)
			}
			snap, err := p.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if snap.Provider != contract.ProviderGSettings {
				t.Fatalf("Snapshot.Provider = %q, want %q", snap.Provider, contract.ProviderGSettings)
			}
			if err := p.Write(ctx, key, contract.State{Value: "false"}); err != nil {
				t.Fatalf("Write false: %v", err)
			}
			after, err := p.Read(ctx, key)
			if err != nil || after.Value != "false" {
				t.Fatalf("Read after Write = %+v, %v; want false", after, err)
			}
			if err := p.Restore(ctx, snap); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			restored, err := p.Read(ctx, key)
			if err != nil || restored != before {
				t.Fatalf("Read after Restore = %+v, %v; want %+v", restored, err, before)
			}
		})
	}
}

func TestLinuxGSettingsProviderAvailableDetection(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		binErr    error
		base      bool
		app       bool
		wantAvail bool
	}{
		{name: "desktop GNOME available", base: true, app: true, wantAvail: true},
		{name: "missing gsettings binary", binErr: errors.New("not found"), base: true, app: true, wantAvail: false},
		{name: "missing base notifications schema", base: false, app: true, wantAvail: false},
		{name: "missing relocatable application schema", base: true, app: false, wantAvail: false},
		{name: "headless with no GNOME schemas", base: false, app: false, wantAvail: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
				ShowInLockScreen:     "true",
				SettingsDaemonEnable: "true",
				HasBaseSchema:        tc.base,
				HasAppSchema:         tc.app,
			})
			p := &linux.GSettingsProvider{
				Runner:      runner,
				CheckBinary: func(string) error { return tc.binErr },
			}
			avail, reason, err := p.Available(context.Background())
			if err != nil {
				t.Fatalf("Available() error = %v, want nil", err)
			}
			if avail != tc.wantAvail {
				t.Fatalf("Available() = %v (reason %q), want %v", avail, reason, tc.wantAvail)
			}
			if !avail && reason == "" {
				t.Error("Available() returned false with empty reason")
			}
		})
	}
}

func TestLinuxGSettingsProviderExactSchemasAndValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	})
	p := &linux.GSettingsProvider{
		Runner:      runner,
		CheckBinary: func(string) error { return nil },
		LookupEnv: func(k string) (string, bool) {
			switch k {
			case "HOME":
				return "/tmp/agent-home", true
			case "DBUS_SESSION_BUS_ADDRESS":
				return "unix:path=/run/user/1000/bus", true
			default:
				return "", false
			}
		},
	}

	if err := p.Write(ctx, platform.GSettingsKeyNotificationsShowInLockScreen, contract.State{Value: "false"}); err != nil {
		t.Fatalf("Write show-in-lock-screen: %v", err)
	}
	if err := p.Write(ctx, platform.GSettingsKeyNotificationsSettingsDaemonEnable, contract.State{Value: "false"}); err != nil {
		t.Fatalf("Write gnome-settings-daemon enable: %v", err)
	}

	got1, err := p.Read(ctx, platform.GSettingsKeyNotificationsShowInLockScreen)
	if err != nil || got1.Value != "false" {
		t.Fatalf("Read show-in-lock-screen = %+v, %v; want false", got1, err)
	}
	got2, err := p.Read(ctx, platform.GSettingsKeyNotificationsSettingsDaemonEnable)
	if err != nil || got2.Value != "false" {
		t.Fatalf("Read gnome-settings-daemon enable = %+v, %v; want false", got2, err)
	}

	if _, err := p.Read(ctx, contract.StateKey("gnome.notifications.unknown")); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Fatalf("Read unknown key = %v, want ErrStateKeyNotFound", err)
	}
	for _, bad := range []string{"", "yes", "0", "1", "TRUE", "-flag"} {
		if err := p.Write(ctx, platform.GSettingsKeyNotificationsShowInLockScreen, contract.State{Value: bad}); !errors.Is(err, platform.ErrInvalidStateValue) {
			t.Errorf("Write invalid bool %q = %v, want ErrInvalidStateValue", bad, err)
		}
	}
	if err := p.Restore(ctx, contract.Snapshot{Provider: contract.ProviderHostname, Data: []byte(`{}`)}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Fatalf("Restore wrong provider = %v, want ErrSnapshotProviderMismatch", err)
	}
	for _, badJSON := range []string{
		`not json`,
		`{"version":99}`,
		`{"version":1,"show_in_lock_screen":"true","settings_daemon_enable":"true","extra":1}`,
		`{"version":1,"show_in_lock_screen":"maybe","settings_daemon_enable":"true"}`,
	} {
		if err := p.Restore(ctx, contract.Snapshot{Provider: contract.ProviderGSettings, Data: []byte(badJSON)}); !errors.Is(err, platform.ErrCorruptSnapshot) {
			t.Errorf("Restore %s = %v, want ErrCorruptSnapshot", badJSON, err)
		}
	}
}
