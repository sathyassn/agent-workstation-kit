package orcaseat_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/orcaseat"
)

// mkdirs creates dir and its parents with mode 0755 whatever the umask.
func mkdirs(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // test temp dir needs the install mode
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // test temp dir needs the install mode
		t.Fatal(err)
	}
}

// writeExec writes an executable file with mode.
func writeExec(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	mkdirs(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func home(t *testing.T) string {
	t.Helper()
	h, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A safe home whatever the umask: the unit checks folder modes.
	if err := os.Chmod(h, 0o755); err != nil { //nolint:gosec // test temp home needs a safe mode
		t.Fatal(err)
	}
	return h
}

func resolveFor(t *testing.T, goos, h string) (string, error) {
	t.Helper()
	layout, err := orcaseat.LayoutFor(goos, h)
	if err != nil {
		t.Fatal(err)
	}
	return orcaseat.Resolve(layout, os.Getuid())
}

func TestResolveLinuxShim(t *testing.T) {
	h := home(t)
	shim := filepath.Join(h, ".config/orca/linux-orca-cli-shim/orca")
	writeExec(t, shim, 0o755)
	got, err := resolveFor(t, "linux", h)
	if err != nil || got != shim {
		t.Fatalf("Resolve = %q, %v; want %q", got, err, shim)
	}
}

func TestResolveLinuxLauncherLink(t *testing.T) {
	h := home(t)
	launcher := filepath.Join(h, ".cache/orca/appimage/launcher/orca-ide")
	writeExec(t, launcher, 0o755)
	link := filepath.Join(h, ".local/bin/orca-ide")
	mkdirs(t, filepath.Dir(link))
	if err := os.Symlink(launcher, link); err != nil {
		t.Fatal(err)
	}
	got, err := resolveFor(t, "linux", h)
	if err != nil || got != launcher {
		t.Fatalf("Resolve = %q, %v; want the launcher %q", got, err, launcher)
	}
}

func TestResolveSkipsUntrustedShimForLauncher(t *testing.T) {
	h := home(t)
	shim := filepath.Join(h, ".config/orca/linux-orca-cli-shim/orca")
	writeExec(t, shim, 0o755)
	if err := os.Chmod(filepath.Dir(shim), 0o775); err != nil { //nolint:gosec // test temp dir made group-writable on purpose
		t.Fatal(err)
	}
	launcher := filepath.Join(h, ".cache/orca/appimage/launcher/orca-ide")
	writeExec(t, launcher, 0o755)
	if err := os.MkdirAll(filepath.Join(h, ".local/bin"), 0o755); err != nil { //nolint:gosec // test temp dir
		t.Fatal(err)
	}
	if err := os.Symlink(launcher, filepath.Join(h, ".local/bin/orca-ide")); err != nil {
		t.Fatal(err)
	}
	got, err := resolveFor(t, "linux", h)
	if err != nil || got != launcher {
		t.Fatalf("Resolve = %q, %v; want the launcher", got, err)
	}
}

func TestResolveRefusesUntrustedTargets(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, h string)
	}{
		{"nothing installed", func(*testing.T, string) {}},
		{"group-writable file", func(t *testing.T, h string) {
			writeExec(t, filepath.Join(h, ".config/orca/linux-orca-cli-shim/orca"), 0o775)
		}},
		{"world-writable file", func(t *testing.T, h string) {
			writeExec(t, filepath.Join(h, ".config/orca/linux-orca-cli-shim/orca"), 0o757)
		}},
		{"world-writable folder", func(t *testing.T, h string) {
			p := filepath.Join(h, ".config/orca/linux-orca-cli-shim/orca")
			writeExec(t, p, 0o755)
			if err := os.Chmod(filepath.Dir(p), 0o777); err != nil { //nolint:gosec // test temp dir made unsafe on purpose
				t.Fatal(err)
			}
		}},
		{"not executable", func(t *testing.T, h string) {
			writeExec(t, filepath.Join(h, ".config/orca/linux-orca-cli-shim/orca"), 0o644)
		}},
		{"a folder, not a file", func(t *testing.T, h string) {
			mkdirs(t, filepath.Join(h, ".config/orca/linux-orca-cli-shim/orca"))
		}},
		{"link out of the trusted folders", func(t *testing.T, h string) {
			evil := filepath.Join(h, "workspace/orca")
			writeExec(t, evil, 0o755)
			mkdirs(t, filepath.Join(h, ".local/bin"))
			if err := os.Symlink(evil, filepath.Join(h, ".local/bin/orca-ide")); err != nil {
				t.Fatal(err)
			}
		}},
		{"shim link out of the trusted folders", func(t *testing.T, h string) {
			evil := filepath.Join(h, "workspace/orca")
			writeExec(t, evil, 0o755)
			mkdirs(t, filepath.Join(h, ".config/orca/linux-orca-cli-shim"))
			if err := os.Symlink(evil, filepath.Join(h, ".config/orca/linux-orca-cli-shim/orca")); err != nil {
				t.Fatal(err)
			}
		}},
		{"trusted folder replaced by a link", func(t *testing.T, h string) {
			elsewhere := filepath.Join(h, "workspace/shim")
			writeExec(t, filepath.Join(elsewhere, "orca"), 0o755)
			mkdirs(t, filepath.Join(h, ".config/orca"))
			if err := os.Symlink(elsewhere, filepath.Join(h, ".config/orca/linux-orca-cli-shim")); err != nil {
				t.Fatal(err)
			}
		}},
		{"nested below a trusted folder", func(t *testing.T, h string) {
			deep := filepath.Join(h, ".cache/orca/appimage/launcher/sub/orca-ide")
			writeExec(t, deep, 0o755)
			mkdirs(t, filepath.Join(h, ".local/bin"))
			if err := os.Symlink(deep, filepath.Join(h, ".local/bin/orca-ide")); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := home(t)
			tc.setup(t, h)
			got, err := resolveFor(t, "linux", h)
			if !errors.Is(err, orcaseat.ErrNoTrustedCLI) {
				t.Fatalf("Resolve = %q, %v; want ErrNoTrustedCLI", got, err)
			}
		})
	}
}

func TestResolveMacOSUserApplications(t *testing.T) {
	skipIfSystemOrca(t)
	h := home(t)
	cli := filepath.Join(h, "Applications/Orca.app/Contents/Resources/bin/orca")
	writeExec(t, cli, 0o755)
	got, err := resolveFor(t, "darwin", h)
	if err != nil || got != cli {
		t.Fatalf("Resolve = %q, %v; want %q", got, err, cli)
	}
}

// skipIfSystemOrca skips a macOS layout test on a Mac with Orca installed in
// /Applications, which the layout tries first.
func skipIfSystemOrca(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat("/Applications/Orca.app"); err == nil {
		t.Skip("/Applications/Orca.app exists on this host")
	}
}

func TestResolveMacOSUnsafeBundleThroughLink(t *testing.T) {
	skipIfSystemOrca(t)
	h := home(t)
	cli := filepath.Join(h, "Applications/Orca.app/Contents/Resources/bin/orca")
	writeExec(t, cli, 0o755)
	mkdirs(t, filepath.Join(h, ".local/bin"))
	if err := os.Symlink(cli, filepath.Join(h, ".local/bin/orca")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cli, 0o775); err != nil { //nolint:gosec // test temp file made unsafe on purpose
		t.Fatal(err)
	}
	if got, err := resolveFor(t, "darwin", h); !errors.Is(err, orcaseat.ErrNoTrustedCLI) {
		t.Fatalf("Resolve = %q, %v; want ErrNoTrustedCLI for a group-writable bundle CLI", got, err)
	}
}

func TestResolveMacOSRefusesLinkOutsideBundle(t *testing.T) {
	skipIfSystemOrca(t)
	h := home(t)
	evil := filepath.Join(h, "workspace/orca")
	writeExec(t, evil, 0o755)
	mkdirs(t, filepath.Join(h, ".local/bin"))
	if err := os.Symlink(evil, filepath.Join(h, ".local/bin/orca")); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveFor(t, "darwin", h); !errors.Is(err, orcaseat.ErrNoTrustedCLI) {
		t.Fatalf("Resolve = %q, %v; want ErrNoTrustedCLI", got, err)
	}
}

func TestLayoutNeverUsesEnvironment(t *testing.T) {
	h := home(t)
	t.Setenv("HOME", "/tmp/evil-home")
	t.Setenv("ORCA_CLI_COMMAND", "/tmp/evil")
	t.Setenv("PATH", "/tmp/evil-bin")
	for _, goos := range []string{"linux", "darwin"} {
		layout, err := orcaseat.LayoutFor(goos, h)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range append(layout.Candidates, layout.TrustedDirs...) {
			if !filepath.IsAbs(p) || strings.HasPrefix(p, "/tmp/evil") {
				t.Errorf("%s layout path %q is not fixed", goos, p)
			}
		}
	}
}

func TestLayoutForRefuses(t *testing.T) {
	if _, err := orcaseat.LayoutFor("windows", home(t)); !errors.Is(err, orcaseat.ErrUnsupportedOS) {
		t.Errorf("windows: %v, want ErrUnsupportedOS", err)
	}
	if _, err := orcaseat.LayoutFor("linux", "relative/home"); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("relative home: %v, want fs.ErrInvalid", err)
	}
}

func TestAccountHomeIgnoresHOME(t *testing.T) {
	t.Setenv("HOME", "/tmp/evil-home")
	got, err := orcaseat.AccountHome(os.Getuid())
	if err != nil {
		t.Skipf("no password database entry for this account: %v", err)
	}
	if got == "/tmp/evil-home" {
		t.Fatal("AccountHome followed $HOME")
	}
}
