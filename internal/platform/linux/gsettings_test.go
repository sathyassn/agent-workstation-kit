package linux_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
			// The command that a person is shown sets the same key.
			argv := strings.Fields(p.SetCommand(key, before))
			if len(argv) == 0 || argv[0] != "gsettings" {
				t.Fatalf("SetCommand = %q", argv)
			}
			argv[0] = linux.DefaultGSettingsBin
			if res, err := runner.Run(ctx, platform.ExecSpec{Argv: argv, Env: []string{"PATH=/usr/bin", "LANG=C"}}); err != nil || res.ExitCode != 0 {
				t.Fatalf("%q = %+v, %v", argv, res, err)
			}
			if now, err := p.Read(ctx, key); err != nil || now != before {
				t.Fatalf("Read after the shown command = %+v, %v; want %+v", now, err, before)
			}
			if err := p.Write(ctx, key, contract.State{Value: "false"}); err != nil {
				t.Fatalf("Write false again: %v", err)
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

// fixedAnswer is a program that gives the same answer to every command.
type fixedAnswer platform.ExecResult

func (a fixedAnswer) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult(a), nil
}

// Ubuntu without a desktop has gsettings and no schemas. Every other failure of a
// gsettings that is there stays an error.
func TestLinuxGSettingsProviderWithoutAnySchema(t *testing.T) {
	t.Parallel()
	for stderr, missing := range map[string]bool{
		"No schemas installed\n": true,
		"":                       false,
		"made-up failure\n":      false,
		"made-up failure\nNo schemas installed, maybe\n": false,
	} {
		p := &linux.GSettingsProvider{
			Runner:       fixedAnswer{ExitCode: 1, Stderr: stderr},
			CheckBinary:  func(string) error { return nil },
			CheckSession: func(context.Context) (bool, string, error) { return true, "", nil },
		}
		there, reason, err := p.Available(t.Context())
		if there || (err == nil) != missing || (reason != "") != missing {
			t.Errorf("with the answer %q: %t, %q, %v", stderr, there, reason, err)
		}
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

func makeStaleBusSocket(t *testing.T, dir string) string {
	t.Helper()
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // private test runtime directory
		t.Fatalf("chmod runtime dir: %v", err)
	}
	sockPath := filepath.Join(dir, "bus")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	if uln, ok := ln.(*net.UnixListener); ok {
		uln.SetUnlinkOnClose(false)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("close unix listener %s: %v", sockPath, err)
	}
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
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		entry := fmt.Sprintf("%s:%s:mode=%o", rel, d.Type().String(), info.Mode().Perm())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path) //nolint:gosec // test fixture under temp dir
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			entry = fmt.Sprintf("%s:size=%d:mtime=%d:sha256=%s",
				entry, info.Size(), info.ModTime().UnixNano(), hex.EncodeToString(sum[:]))
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	slices.Sort(entries)
	return entries
}

const (
	glibCompileSchemasBin = "/usr/bin/glib-compile-schemas"
	// syntheticNotificationSchemas declares only the GNOME notification
	// schemas and keys GSettingsProvider reads, with upstream defaults, so the
	// real gsettings backend runs on headless hosts (such as hosted CI
	// runners) that ship gsettings without the GNOME desktop schemas.
	syntheticNotificationSchemas = `<?xml version="1.0" encoding="UTF-8"?>
<schemalist>
  <schema id="org.gnome.desktop.notifications" path="/org/gnome/desktop/notifications/">
    <key name="show-banners" type="b"><default>true</default></key>
    <key name="show-in-lock-screen" type="b"><default>true</default></key>
  </schema>
  <schema id="org.gnome.desktop.notifications.application">
    <key name="enable" type="b"><default>true</default></key>
  </schema>
</schemalist>
`
)

// schemaIsolatedRunner runs real commands through platform.OSCommandRunner
// with GSETTINGS_SCHEMA_DIR set to synthetic compiled schemas and
// XDG_DATA_DIRS set to an empty directory, so gsettings sees exactly the
// synthetic schemas and never the host's installed ones.
type schemaIsolatedRunner struct {
	schemaDir string
	dataDir   string
}

func (r schemaIsolatedRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	spec.Env = append(slices.Clone(spec.Env),
		"GSETTINGS_SCHEMA_DIR="+r.schemaDir,
		"XDG_DATA_DIRS="+r.dataDir,
	)
	return platform.OSCommandRunner{}.Run(ctx, spec)
}

// newSchemaIsolatedRunner compiles the synthetic notification schemas into a
// private directory and returns a runner that exposes only them to gsettings.
// It skips when glib-compile-schemas is missing, and when gsettings falls back
// to its memory backend because the dconf GSettings backend is not installed,
// since the real-backend assertions then have nothing to read.
func newSchemaIsolatedRunner(t *testing.T) schemaIsolatedRunner {
	t.Helper()
	if _, err := os.Stat(glibCompileSchemasBin); err != nil {
		t.Skipf("%s unavailable: %v", glibCompileSchemasBin, err)
	}
	r := schemaIsolatedRunner{schemaDir: t.TempDir(), dataDir: t.TempDir()}
	src := filepath.Join(r.schemaDir, "org.gnome.desktop.notifications.gschema.xml")
	if err := os.WriteFile(src, []byte(syntheticNotificationSchemas), 0o600); err != nil {
		t.Fatalf("write synthetic schema: %v", err)
	}
	if out, err := exec.CommandContext(context.Background(), glibCompileSchemasBin, "--strict", r.schemaDir).CombinedOutput(); err != nil { //nolint:gosec // fixed system binary compiling a test fixture under temp dir
		t.Fatalf("glib-compile-schemas: %v (%s)", err, out)
	}

	// Probe the backend once in a throwaway home and runtime dir.
	probeHome := t.TempDir()
	res, err := r.Run(context.Background(), platform.ExecSpec{
		Argv: []string{linux.DefaultGSettingsBin, "get", linux.GSettingsSchemaNotifications, linux.GSettingsKeyShowInLockScreen},
		Env:  []string{"PATH=/usr/bin:/bin", "LANG=C", "HOME=" + probeHome, "XDG_CONFIG_HOME=" + filepath.Join(probeHome, ".config"), "XDG_RUNTIME_DIR=" + t.TempDir()},
	})
	if err != nil {
		t.Fatalf("probe gsettings with synthetic schemas: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("probe gsettings with synthetic schemas exited %d: %s", res.ExitCode, res.Stderr)
	}
	if strings.Contains(res.Stderr, "memory") {
		t.Skipf("dconf GSettings backend not installed; gsettings fell back to the memory backend: %s", strings.TrimSpace(res.Stderr))
	}
	return r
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

	t.Run("stale bus socket with complete desktop metadata is unavailable", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		runRoot := makeShortRuntimeDir(t)
		runDir := filepath.Join(runRoot, strconv.Itoa(os.Geteuid()))
		dconfDir := filepath.Join(runDir, "dconf")
		if err := os.MkdirAll(dconfDir, 0o700); err != nil {
			t.Fatalf("mkdir dconf: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dconfDir, "user"), []byte{0, 0}, 0o600); err != nil {
			t.Fatalf("write dconf user: %v", err)
		}
		sock := makeStaleBusSocket(t, runDir)
		runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
			ShowInLockScreen:     "true",
			SettingsDaemonEnable: "true",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		})
		p := &linux.GSettingsProvider{
			Runner:      runner,
			CheckBinary: func(string) error { return nil },
			RunUserRoot: runRoot,
			LookupEnv: func(k string) (string, bool) {
				switch k {
				case "HOME":
					return home, true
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
			},
		}
		avail, reason, err := p.Available(context.Background())
		if err != nil {
			t.Fatalf("Available() error = %v, want nil", err)
		}
		if avail {
			t.Fatalf("Available() = true, want false for stale bus socket")
		}
		if reason == "" {
			t.Fatal("Available() returned empty skip reason")
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("stale bus socket should not invoke gsettings, got %v", runner.Calls())
		}
	})

	t.Run("mismatched runtime dir or bus address vs containment canonical bus is unavailable", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		runRoot := makeShortRuntimeDir(t)
		canonDir := filepath.Join(runRoot, strconv.Itoa(os.Geteuid()))
		otherDir := makeShortRuntimeDir(t)
		for _, base := range []string{canonDir, otherDir} {
			dconfDir := filepath.Join(base, "dconf")
			if err := os.MkdirAll(dconfDir, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", dconfDir, err)
			}
			if err := os.WriteFile(filepath.Join(dconfDir, "user"), []byte{0, 0}, 0o600); err != nil {
				t.Fatalf("write dconf user: %v", err)
			}
		}
		_ = makeTestBusSocket(t, canonDir)
		otherSock := makeTestBusSocket(t, otherDir)

		for _, tc := range []struct {
			name    string
			runDir  string
			busAddr string
		}{
			{
				name:    "different XDG_RUNTIME_DIR",
				runDir:  otherDir,
				busAddr: "unix:path=" + otherSock,
			},
			{
				name:    "different DBUS_SESSION_BUS_ADDRESS",
				runDir:  canonDir,
				busAddr: "unix:path=" + otherSock,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
					ShowInLockScreen:     "true",
					SettingsDaemonEnable: "true",
					HasBaseSchema:        true,
					HasAppSchema:         true,
				})
				p := &linux.GSettingsProvider{
					Runner:      runner,
					CheckBinary: func(string) error { return nil },
					RunUserRoot: runRoot,
					LookupEnv: func(k string) (string, bool) {
						switch k {
						case "HOME":
							return home, true
						case "XDG_RUNTIME_DIR":
							return tc.runDir, true
						case "DBUS_SESSION_BUS_ADDRESS":
							return tc.busAddr, true
						case "XDG_CURRENT_DESKTOP":
							return "ubuntu:GNOME", true
						case "DISPLAY":
							return ":0", true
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
					t.Fatalf("Available() = true, want false for %s", tc.name)
				}
				if reason == "" {
					t.Fatal("Available() returned empty skip reason")
				}
				if len(runner.Calls()) != 0 {
					t.Fatalf("mismatched session should not invoke gsettings, got %v", runner.Calls())
				}
			})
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
	// Hosted runners ship gsettings without the GNOME desktop schemas, so
	// every real-backend subtest reads synthetic compiled schemas instead of
	// whatever the host has installed.
	schemaRunner := newSchemaIsolatedRunner(t)

	t.Run("fresh isolated runtime creates zero dconf state", func(t *testing.T) {
		t.Parallel()
		root := makeShortRuntimeDir(t)
		home := filepath.Join(root, "home")
		cfg := filepath.Join(home, ".config")
		runRoot := filepath.Join(root, "run")
		runDir := filepath.Join(runRoot, strconv.Itoa(os.Geteuid()))
		for _, d := range []string{cfg, runDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		sock := makeTestBusSocket(t, runDir)
		before := snapshotDirTree(t, root)

		p := linux.NewGSettingsProvider()
		p.Runner = schemaRunner
		p.RunUserRoot = runRoot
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

	for _, shmCase := range []struct {
		name string
		data []byte
	}{
		{name: "empty zero-byte dconf runtime file", data: []byte{}},
		{name: "two-zero-byte dconf runtime file", data: []byte{0, 0}},
	} {
		t.Run("initialised dconf runtime reads real backend with zero side effects/"+shmCase.name, func(t *testing.T) {
			t.Parallel()
			root := makeShortRuntimeDir(t)
			home := filepath.Join(root, "home")
			cfg := filepath.Join(home, ".config")
			dconfCfg := filepath.Join(cfg, "dconf")
			runRoot := filepath.Join(root, "run")
			runDir := filepath.Join(runRoot, strconv.Itoa(os.Geteuid()))
			dconfDir := filepath.Join(runDir, "dconf")
			for _, d := range []string{dconfCfg, dconfDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", d, err)
				}
			}
			// Compile a real dconf GVDB user database with non-default false values
			// so the test proves the real backend read the actual user settings.
			wantVal := "true"
			if _, err := os.Stat("/usr/bin/dconf"); err == nil {
				keyDir := t.TempDir()
				keyFile := filepath.Join(keyDir, "00-test")
				content := "[org/gnome/desktop/notifications]\nshow-in-lock-screen=false\n\n[org/gnome/desktop/notifications/application/gnome-settings-daemon]\nenable=false\n"
				if err := os.WriteFile(keyFile, []byte(content), 0o600); err != nil {
					t.Fatalf("write keyfile: %v", err)
				}
				dbPath := filepath.Join(dconfCfg, "user")
				if out, err := exec.CommandContext(context.Background(), "/usr/bin/dconf", "compile", dbPath, keyDir).CombinedOutput(); err != nil { //nolint:gosec // fixed /usr/bin/dconf compiling test fixture under temp dir
					t.Fatalf("dconf compile: %v (%s)", err, out)
				}
				oldTime := time.Unix(1700000000, 0)
				if err := os.Chtimes(dbPath, oldTime, oldTime); err != nil {
					t.Fatalf("chtimes db: %v", err)
				}
				wantVal = "false"
			}
			shmPath := filepath.Join(dconfDir, "user")
			if err := os.WriteFile(shmPath, shmCase.data, 0o600); err != nil {
				t.Fatalf("write dconf shm: %v", err)
			}
			oldTime := time.Unix(1700000000, 0)
			if err := os.Chtimes(shmPath, oldTime, oldTime); err != nil {
				t.Fatalf("chtimes shm: %v", err)
			}
			sock := makeTestBusSocket(t, runDir)
			before := snapshotDirTree(t, root)

			p := linux.NewGSettingsProvider()
			p.Runner = schemaRunner
			p.RunUserRoot = runRoot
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
			if !avail {
				t.Fatalf("Available() = false (reason=%q), want true on initialised fixture", reason)
			}
			gotLock, err := p.Read(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen)
			if err != nil {
				t.Fatalf("Read lock screen: %v", err)
			}
			if gotLock.Value != wantVal {
				t.Fatalf("Read lock screen = %q, want %q", gotLock.Value, wantVal)
			}
			gotGSD, err := p.Read(context.Background(), platform.GSettingsKeyNotificationsSettingsDaemonEnable)
			if err != nil {
				t.Fatalf("Read gsd enable: %v", err)
			}
			if gotGSD.Value != wantVal {
				t.Fatalf("Read gsd enable = %q, want %q", gotGSD.Value, wantVal)
			}
			if _, err := p.Writable(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen); err != nil {
				t.Fatalf("Writable lock screen: %v", err)
			}
			after := snapshotDirTree(t, root)
			if !slices.Equal(before, after) {
				t.Fatalf("initialised runtime preview mutated fixture (bytes, size, mtime, or tree):\nbefore=%v\nafter =%v", before, after)
			}
		})
	}

	t.Run("backend failure on unwritable scratch or stderr diagnostic rejected instead of default true", func(t *testing.T) {
		t.Parallel()
		p := linux.NewGSettingsProvider()
		p.TempDir = "/proc/self"
		st, err := p.Read(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen)
		if err == nil {
			t.Fatalf("Read with unwritable scratch TempDir returned %+v, nil; want error", st)
		}

		diagRunner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{
				ExitCode: 0,
				Stdout:   "true\n",
				Stderr:   "(process:1): dconf-CRITICAL **: unable to create directory '/run/dconf': Permission denied\n",
			}, nil
		})
		dp := &linux.GSettingsProvider{
			Runner:      diagRunner,
			CheckBinary: func(string) error { return nil },
		}
		if got, rerr := dp.Read(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen); !errors.Is(rerr, platform.ErrProviderCommandFailed) {
			t.Fatalf("Read with backend stderr = %+v, %v; want ErrProviderCommandFailed", got, rerr)
		}
		if got, werr := dp.Writable(context.Background(), platform.GSettingsKeyNotificationsShowInLockScreen); !errors.Is(werr, platform.ErrProviderCommandFailed) {
			t.Fatalf("Writable with backend stderr = %v, %v; want ErrProviderCommandFailed", got, werr)
		}
	})
}
