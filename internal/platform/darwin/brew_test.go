package darwin_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const brewCommand = "/usr/bin/env HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_UPGRADE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 " +
	"HOMEBREW_NO_AUTOREMOVE=1 HOMEBREW_NO_ENV_HINTS=1 NONINTERACTIVE=1 /opt/homebrew/bin/brew install "

// brewTx is a transaction that only runs commands, on a made-up Mac.
type brewTx struct {
	contract.Tx
	brew     *platformtest.Brew
	commands []contract.Command
}

func (x *brewTx) Run(ctx context.Context, c contract.Command) (contract.CommandResult, error) {
	x.commands = append(x.commands, c)
	return x.brew.Change(ctx, platform.LaunchSpec{Argv: c.Argv})
}

func TestBrewInstallsOnlyWhatIsMissing(t *testing.T) {
	t.Parallel()
	want := []darwin.BrewPackage{{Name: "git"}, {Name: "python@3.13"}, {Name: "viewer", Cask: true}, {Name: "browser", Cask: true, App: "Browser.app"}}
	offers := []string{"git", "python@3.13", "cask/viewer", "cask/browser"}
	for name, tc := range map[string]struct {
		before  []string
		app     string
		offers  []string
		status  int
		changes []string
		after   []string
		err     error
		says    string
	}{
		"everything": {
			before: []string{"other"}, offers: offers,
			changes: []string{brewCommand + "--formula git python@3.13", brewCommand + "--cask viewer browser"},
			after:   []string{"cask/browser", "cask/viewer", "git", "other", "python@3.13"},
		},
		"a browser that Homebrew did not install stays": {
			before: []string{"git", "cask/viewer"}, app: "Browser.app", offers: offers,
			changes: []string{brewCommand + "--formula python@3.13"}, after: []string{"cask/viewer", "git", "python@3.13"},
		},
		"nothing": {before: []string{"git", "python@3.13", "cask/viewer", "cask/browser"}, after: []string{"cask/browser", "cask/viewer", "git", "python@3.13"}},
		"a program that is not offered": {
			offers: []string{"git", "cask/viewer", "cask/browser"}, changes: []string{brewCommand + "--formula git python@3.13", brewCommand + "--cask viewer browser"},
			after: []string{"cask/browser", "cask/viewer"}, err: darwin.ErrBrewInstall, says: "python@3.13 is missing",
		},
		"brew ends with an error although all are there": {
			offers: offers, status: 1, changes: []string{brewCommand + "--formula git python@3.13", brewCommand + "--cask viewer browser"},
			after: []string{"cask/browser", "cask/viewer", "git", "python@3.13"}, err: darwin.ErrBrewInstall, says: "ended with 1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := &platformtest.Brew{Root: t.TempDir(), Offers: tc.offers, Apps: map[string]string{"browser": "Browser.app"}, Status: tc.status}
			if err := fake.Setup(tc.before...); err != nil {
				t.Fatal(err)
			}
			if tc.app != "" {
				plist := filepath.Join(fake.Root, "Applications", tc.app, "Contents", "Info.plist")
				if err := os.MkdirAll(filepath.Dir(plist), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(plist, []byte("<plist/>\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			brew, tx := darwin.Brew{Host: platform.HostReader{Root: fake.Root}}, &brewTx{brew: fake}
			err := brew.Install(t.Context(), tx, want...)
			if !errors.Is(err, tc.err) || (tc.says != "" && !strings.Contains(err.Error(), tc.says)) {
				t.Errorf("error = %v, want %v with %q", err, tc.err, tc.says)
			}
			if got := fake.Changes(); !slices.Equal(got, tc.changes) {
				t.Errorf("commands =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.changes, "\n"))
			}
			if got, err := fake.Installed(); err != nil || !slices.Equal(got, tc.after) {
				t.Errorf("installed = %v, %v, want %v", got, err, tc.after)
			}
			for _, c := range tx.commands {
				if !c.PackageTransaction {
					t.Errorf("%v could be killed in the middle", c.Argv)
				}
			}
			if tc.err == nil {
				before := len(tx.commands)
				if err := brew.Install(t.Context(), tx, want...); err != nil || len(tx.commands) != before {
					t.Errorf("a second call: %v, %d more commands", err, len(tx.commands)-before)
				}
			}
		})
	}
}

func TestBrewNeedsHomebrewAndItsOwner(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	brew, tx := darwin.Brew{Host: platform.HostReader{Root: root}}, &brewTx{brew: &platformtest.Brew{Root: root}}
	if err := brew.Install(t.Context(), tx, darwin.BrewPackage{Name: "git"}); !errors.Is(err, darwin.ErrBrewMissing) || len(tx.commands) != 0 {
		t.Errorf("without Homebrew: %v, %v", err, tx.commands)
	}
	// The programs of the computer that runs the test belong to root.
	if os.Geteuid() == 0 {
		t.Skip("root owns everything here")
	}
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, "opt/homebrew/bin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/ls", filepath.Join(other, "opt/homebrew/bin/brew")); err != nil {
		t.Fatal(err)
	}
	if err := (darwin.Brew{Host: platform.HostReader{Root: other}}).Ready(); !errors.Is(err, darwin.ErrBrewOwner) {
		t.Errorf("Homebrew of another account: %v", err)
	}
}

func TestBrewRefusesWhatIsNoName(t *testing.T) {
	t.Parallel()
	brew := darwin.Brew{Host: platform.HostReader{Root: t.TempDir()}}
	for _, p := range []darwin.BrewPackage{
		{Name: ""}, {Name: "--force"}, {Name: "someone/tap/tool"}, {Name: "https://example.com/tool.rb"}, {Name: "git jq"}, {Name: "../git"},
		{Name: "git", App: "Git.app"}, {Name: "viewer", Cask: true, App: "../Viewer.app"}, {Name: "viewer", Cask: true, App: "Viewer"},
	} {
		if _, err := brew.Missing(t.Context(), p); !errors.Is(err, darwin.ErrBrewName) {
			t.Errorf("%+v gives %v", p, err)
		}
	}
}

func TestMissingCaskWithRemovedApp(t *testing.T) {
	t.Parallel()
	pkg := darwin.BrewPackage{Name: "browser", Cask: true, App: "Browser.app"}
	const reinstallCommand = "/usr/bin/env HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_UPGRADE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 " +
		"HOMEBREW_NO_AUTOREMOVE=1 HOMEBREW_NO_ENV_HINTS=1 NONINTERACTIVE=1 /opt/homebrew/bin/brew reinstall --cask browser"

	for name, setupApp := range map[string]func(t *testing.T, root string){
		"absent": func(t *testing.T, root string) {
			t.Helper()
			if err := os.RemoveAll(filepath.Join(root, "Applications", "Browser.app")); err != nil {
				t.Fatal(err)
			}
		},
		"dangling symlink": func(t *testing.T, root string) {
			t.Helper()
			app := filepath.Join(root, "Applications", "Browser.app")
			if err := os.RemoveAll(app); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "nowhere"), app); err != nil {
				t.Fatal(err)
			}
		},
		"empty directory": func(t *testing.T, root string) {
			t.Helper()
			app := filepath.Join(root, "Applications", "Browser.app")
			if err := os.RemoveAll(app); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(app, 0o750); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := &platformtest.Brew{Root: t.TempDir(), Offers: []string{"cask/browser"}, Apps: map[string]string{"browser": "Browser.app"}}
			if err := fake.Setup("cask/browser"); err != nil {
				t.Fatal(err)
			}
			setupApp(t, fake.Root)
			brew := darwin.Brew{Host: platform.HostReader{Root: fake.Root}}
			missing, err := brew.Missing(t.Context(), pkg)
			if err != nil || !slices.Equal(missing, []darwin.BrewPackage{pkg}) {
				t.Fatalf("Missing = (%v, %v), want [%v]", missing, err, pkg)
			}
			if name == "absent" {
				tx := &brewTx{brew: fake}
				if err := brew.Install(t.Context(), tx, pkg); err != nil {
					t.Fatalf("Install reinstall: %v", err)
				}
				if got := fake.Changes(); !slices.Equal(got, []string{reinstallCommand}) {
					t.Fatalf("commands = %q, want [%q]", got, reinstallCommand)
				}
				if missing, err := brew.Missing(t.Context(), pkg); err != nil || len(missing) != 0 {
					t.Fatalf("Missing after reinstall = (%v, %v)", missing, err)
				}
			}
		})
	}

	// Symlink to a real bundle with Contents/Info.plist counts as installed.
	t.Run("symlink to real bundle", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		realApp := filepath.Join(root, "RealBrowser.app", "Contents", "Info.plist")
		if err := os.MkdirAll(filepath.Dir(realApp), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(realApp, []byte("<plist/>\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "Applications"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "RealBrowser.app"), filepath.Join(root, "Applications", "Browser.app")); err != nil {
			t.Fatal(err)
		}
		brew := darwin.Brew{Host: platform.HostReader{Root: root}}
		if missing, err := brew.Missing(t.Context(), pkg); err != nil || len(missing) != 0 {
			t.Fatalf("Missing for symlinked real bundle = (%v, %v)", missing, err)
		}
	})
}
