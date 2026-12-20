package linux_test

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
				Runner:       runner,
				CheckBinary:  func(string) error { return tc.binErr },
				CheckSession: func(context.Context) (bool, string, error) { return true, "", nil },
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

func makeShortRuntimeDir(t *testing.T) string {
	t.Helper()
	// Unix domain socket paths are limited to 108 bytes on Linux, so use a
	// short directory under /tmp rather than a long test-name TempDir.
	dir, err := os.MkdirTemp("/tmp", "wskit-rt-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // private test runtime directory
		_ = os.RemoveAll(dir)
		t.Fatalf("chmod runtime dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func makeTestBusSocket(t *testing.T, dir string) string {
	t.Helper()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // private test runtime directory
		t.Fatalf("chmod runtime dir: %v", err)
	}
	sockPath := filepath.Join(dir, "bus")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return sockPath
}

func snapshotDirTree(t *testing.T, root string) []string {
	t.Helper()
	var entries []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entries = append(entries, rel+":"+d.Type().String())
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	slices.Sort(entries)
	return entries
}

func TestLinuxGSettingsProviderHeadlessSessionsUnavailable(t *testing.T) {
	t.Parallel()

	t.Run("installed schemas with busless runtime dir", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		runDir := t.TempDir()
		if err := os.Chmod(runDir, 0o700); err != nil { //nolint:gosec // private test runtime directory
			t.Fatalf("chmod: %v", err)
		}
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
					return home, true
				case "XDG_RUNTIME_DIR":
					return runDir, true
				default:
					return "", false
				}
			},
		}
		avail, reason, err := p.Available(context.Background())
		if err != nil {
			t.Fatalf("Available() error = %v, want nil", err)
		}
		if avail {
			t.Fatalf("Available() = true, want false for busless headless session")
		}
		if reason == "" {
			t.Fatal("Available() returned empty skip reason")
		}
	})

	t.Run("installed schemas with headless user manager and no desktop", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		runDir := makeShortRuntimeDir(t)
		sock := makeTestBusSocket(t, runDir)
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
					return home, true
				case "XDG_RUNTIME_DIR":
					return runDir, true
				case "DBUS_SESSION_BUS_ADDRESS":
					return "unix:path=" + sock, true
				default:
					return "", false
				}
			},
		}
		avail, reason, err := p.Available(context.Background())
		if err != nil {
			t.Fatalf("Available() error = %v, want nil", err)
		}
		if avail {
			t.Fatalf("Available() = true, want false for headless user manager without desktop session")
		}
		if reason == "" {
			t.Fatal("Available() returned empty skip reason")
		}
	})
}

func TestLinuxGSettingsRealBackendPreviewSideEffectFreeAndRejectsBackendError(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("real gsettings probe runs only on Linux")
	}
	if _, err := os.Stat(linux.DefaultGSettingsBin); err != nil {
		t.Skipf("%s unavailable: %v", linux.DefaultGSettingsBin, err)
	}

	t.Run("fresh isolated runtime creates zero dconf state", func(t *testing.T) {
		t.Parallel()
		root := makeShortRuntimeDir(t)
		home := filepath.Join(root, "home")
		cfg := filepath.Join(home, ".config")
		runDir := filepath.Join(root, "run")
		for _, d := range []string{cfg, runDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		sock := makeTestBusSocket(t, runDir)
		before := snapshotDirTree(t, root)

		p := linux.NewGSettingsProvider()
		p.LookupEnv = func(k string) (string, bool) {
			switch k {
			case "HOME":
				return home, true
			case "XDG_CONFIG_HOME":
				return cfg, true
			case "XDG_RUNTIME_DIR":
				return runDir, true
			case "DBUS_SESSION_BUS_ADDRESS":
				return "unix:path=" + sock, true
			case "XDG_CURRENT_DESKTOP":
				return "ubuntu:GNOME", true
			case "DISPLAY":
				return ":0", true
			default:
				return "", false
			}
		}
		avail, _, err := p.Available(context.Background())
		if err != nil {
			t.Fatalf("Available() error = %v", err)
		}
		if avail {
			// If Available reports true on a fresh runtime dir, Read must still not create any dir/file.
			if _, err := p.Read(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen); err != nil {
				t.Fatalf("Read: %v", err)
			}
		}
		after := snapshotDirTree(t, root)
		if !slices.Equal(before, after) {
			t.Fatalf("real backend preview mutated isolated directories:\nbefore=%v\nafter =%v", before, after)
		}
	})

	t.Run("initialised dconf runtime reads real backend with zero side effects", func(t *testing.T) {
		t.Parallel()
		root := makeShortRuntimeDir(t)
		home := filepath.Join(root, "home")
		cfg := filepath.Join(home, ".config")
		runDir := filepath.Join(root, "run")
		dconfDir := filepath.Join(runDir, "dconf")
		for _, d := range []string{cfg, dconfDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		if err := os.WriteFile(filepath.Join(dconfDir, "user"), []byte{0, 0}, 0o600); err != nil {
			t.Fatalf("write dconf shm: %v", err)
		}
		sock := makeTestBusSocket(t, runDir)
		before := snapshotDirTree(t, root)

		p := linux.NewGSettingsProvider()
		p.LookupEnv = func(k string) (string, bool) {
			switch k {
			case "HOME":
				return home, true
			case "XDG_CONFIG_HOME":
				return cfg, true
			case "XDG_RUNTIME_DIR":
				return runDir, true
			case "DBUS_SESSION_BUS_ADDRESS":
				return "unix:path=" + sock, true
			case "XDG_CURRENT_DESKTOP":
				return "ubuntu:GNOME", true
			case "DISPLAY":
				return ":0", true
			default:
				return "", false
			}
		}
		avail, reason, err := p.Available(context.Background())
		if err != nil {
			t.Fatalf("Available() error = %v", err)
		}
		if avail {
			if _, err := p.Read(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen); err != nil {
				t.Fatalf("Read lock screen: %v", err)
			}
			if _, err := p.Read(context.Background(), platform.GSettingsKeyNotificationsSettingsDaemonEnable); err != nil {
				t.Fatalf("Read gsd enable: %v", err)
			}
			if _, err := p.Writable(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen); err != nil {
				t.Fatalf("Writable lock screen: %v", err)
			}
		} else if reason == "" {
			t.Fatal("Available() = false with empty reason")
		}
		after := snapshotDirTree(t, root)
		if !slices.Equal(before, after) {
			t.Fatalf("initialised runtime preview mutated directories:\nbefore=%v\nafter =%v", before, after)
		}
	})

	t.Run("backend failure on unwritable runtime rejected instead of default true", func(t *testing.T) {
		t.Parallel()
		p := linux.NewGSettingsProvider()
		p.LookupEnv = func(k string) (string, bool) {
			switch k {
			case "HOME":
				return "/proc/self", true
			case "XDG_RUNTIME_DIR":
				return "/proc/self", true
			default:
				return "", false
			}
		}
		st, err := p.Read(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen)
		if err == nil {
			t.Fatalf("Read with unwritable /proc/self runtime returned %+v, nil; want error rejecting backend diagnostic", st)
		}
		if !errors.Is(err, platform.ErrProviderCommandFailed) {
			t.Fatalf("Read error = %v, want ErrProviderCommandFailed", err)
		}
	})
}
