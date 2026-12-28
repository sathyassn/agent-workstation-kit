package linux_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	aptOptions = "/usr/bin/apt-get -q -o DPkg::Lock::Timeout=300 -o Dpkg::Use-Pty=0 "
	aptUpdate  = aptOptions + "update"
	aptInstall = aptOptions + "install --yes --no-remove -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold -- "
	dpkgRepair = "/usr/bin/dpkg --force-confdef --force-confold --configure -a"
)

func madeUpApt(state platformtest.AptState) (linux.Apt, *platformtest.Apt) {
	fake := platformtest.NewApt(state)
	host := platform.HostReader{Runner: fake, CheckTool: func(string) error { return nil }}
	return linux.Apt{Host: host}, fake
}

// runAll runs commands on the made-up machine until one fails.
func runAll(t *testing.T, fake *platformtest.Apt, commands []contract.Command) (status int) {
	t.Helper()
	for _, c := range commands {
		if !c.PackageTransaction && c.Timeout == 0 {
			t.Errorf("%v has no time limit", c.Argv)
		}
		res, err := fake.Change(t.Context(), platform.LaunchSpec{Argv: c.Argv})
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != 0 {
			return res.ExitCode
		}
	}
	return 0
}

func aptPackages(t *testing.T, specs ...string) []linux.AptPackage {
	t.Helper()
	var out []linux.AptPackage
	for _, spec := range specs {
		p, err := linux.ParseAptPackage(spec)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestAptInstallsOnlyWhatIsMissing(t *testing.T) {
	t.Parallel()
	offered := map[string][]string{"curl": {"8.18.0-1", "8.17.0-1"}, "jq": {"1.8.1-3"}, "tmux": {"3.6-1"}}
	base := map[string]string{"bash": "5.3-1", "curl": "8.17.0-1"}
	for name, tc := range map[string]struct {
		state     platformtest.AptState
		want      []string
		changes   []string
		installed string
		status    int
		err       error
		says      string
	}{
		"missing ones, in one run": {
			state: platformtest.AptState{Installed: base, Offered: offered}, want: []string{"curl", "jq", "tmux"},
			changes: []string{aptUpdate, aptInstall + "jq tmux"}, installed: "bash 5.3-1\ncurl 8.17.0-1\njq 1.8.1-3\ntmux 3.6-1",
		},
		"an exact version": {
			state: platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}, Offered: offered}, want: []string{"curl=8.17.0-1"},
			changes: []string{aptUpdate, aptInstall + "curl=8.17.0-1"}, installed: "bash 5.3-1\ncurl 8.17.0-1",
		},
		"nothing missing": {
			state: platformtest.AptState{Installed: base, Offered: offered}, want: []string{"curl", "bash=5.3-1"},
			installed: "bash 5.3-1\ncurl 8.17.0-1",
		},
		"another version is there": {
			state: platformtest.AptState{Installed: base, Offered: offered}, want: []string{"jq", "curl=8.18.0-1"},
			installed: "bash 5.3-1\ncurl 8.17.0-1", err: linux.ErrAptOtherVersion, says: "curl is installed in version 8.17.0-1, not 8.18.0-1",
		},
		"a version that is no longer offered": {
			state: platformtest.AptState{Installed: base, Offered: offered}, want: []string{"tmux", "jq=1.7.1-1"},
			changes: []string{aptUpdate, aptInstall + "tmux jq=1.7.1-1"}, installed: "bash 5.3-1\ncurl 8.17.0-1", status: 100,
		},
		"a package that nobody offers": {
			state: platformtest.AptState{Installed: base, Offered: offered}, want: []string{"tmux", "no-such-thing"},
			changes: []string{aptUpdate, aptInstall + "tmux no-such-thing"}, installed: "bash 5.3-1\ncurl 8.17.0-1", status: 100,
		},
		"a half finished one is finished first": {
			state: platformtest.AptState{Installed: base, Offered: offered, Unfinished: map[string]string{"zsh": "5.9-8"}}, want: []string{"jq", "zsh"},
			changes: []string{dpkgRepair, aptUpdate, aptInstall + "jq zsh"}, installed: "bash 5.3-1\ncurl 8.17.0-1\njq 1.8.1-3\nzsh 5.9-8",
		},
		"one that cannot be finished": {
			state: platformtest.AptState{Installed: base, Offered: offered, Unfinished: map[string]string{"broken": "1"}, Stuck: true}, want: []string{"jq"},
			changes: []string{dpkgRepair}, installed: "bash 5.3-1\ncurl 8.17.0-1", status: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			apt, fake := madeUpApt(tc.state)
			commands := func() ([]contract.Command, error) {
				s, err := apt.State(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				return s.InstallCommands(aptPackages(t, tc.want...)...)
			}
			run, err := commands()
			if !errors.Is(err, tc.err) || (tc.says != "" && !strings.Contains(err.Error(), tc.says)) {
				t.Errorf("error = %v, want %v with %q", err, tc.err, tc.says)
			}
			if status := runAll(t, fake, run); status != tc.status {
				t.Errorf("the commands end with %d, want %d", status, tc.status)
			}
			if got := fake.Changes(); !slices.Equal(got, tc.changes) {
				t.Errorf("commands =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.changes, "\n"))
			}
			if got := fake.Installed(); got != tc.installed {
				t.Errorf("installed =\n%s\nwant\n%s", got, tc.installed)
			}
			if again, err := commands(); tc.err == nil && tc.status == 0 && (err != nil || len(again) != 0) {
				t.Errorf("a second time: %v, %v", again, err)
			}
		})
	}
}

// The engine never kills a package transaction, so a cut leaves no half package.
func TestAptMarksWhatMustNotBeKilled(t *testing.T) {
	t.Parallel()
	apt, _ := madeUpApt(platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}, Unfinished: map[string]string{"zsh": "5.9-8"}})
	s, err := apt.State(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	commands, err := s.InstallCommands(aptPackages(t, "jq")...)
	if err != nil {
		t.Fatal(err)
	}
	var got []bool
	for _, c := range commands {
		got = append(got, c.PackageTransaction)
	}
	if !slices.Equal(got, []bool{true, false, true}) {
		t.Errorf("package transactions = %v, want the repair and the installation", got)
	}
}

func TestAptReadsWhatDpkgAndAptPrint(t *testing.T) {
	t.Parallel()
	answers := map[string]string{
		"/usr/bin/dpkg --print-architecture": "amd64\n",
		packagesCommand: "installed\tcurl\tamd64\t8.18.0-1ubuntu2\n" + "installed\ttzdata\tall\t2026b-1\n" + "installed\tlibc6\ti386\t2.43-1\n" +
			"config-files\told\tamd64\t1.0\n" + "not-installed\tghost\tamd64\t\n" + "triggers-pending\tman-db\tamd64\t2.13-1\n" + "half-installed\tbad\tamd64\t3\n",
		"/usr/bin/apt-cache madison git": "       git | 1:2.53.0-1ubuntu1.2 | http://archive.ubuntu.com/ubuntu resolute-updates/main amd64 Packages\n" +
			"       git | 1:2.53.0-1ubuntu1.2 | http://security.ubuntu.com/ubuntu resolute-security/main amd64 Packages\n" +
			"       git | 1:2.53.0-1ubuntu1 | http://archive.ubuntu.com/ubuntu resolute/main amd64 Packages\n",
		"/usr/bin/apt-cache madison ghost": "",
	}
	apt := linux.Apt{Host: madeUpUbuntu(t, answers)}
	s, err := apt.State(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"curl": "8.18.0-1ubuntu2", "tzdata": "2026b-1", "libc6:i386": "2.43-1", "libc6": "", "old": "", "ghost": "",
		// The type of this machine, or of all, is the same package.
		"curl:amd64": "8.18.0-1ubuntu2", "tzdata:all": "2026b-1", "libc6:amd64": "", "curl:arm64": "",
	} {
		if got := s.Version(name); got != want {
			t.Errorf("version of %s = %q, want %q", name, got, want)
		}
	}
	if missing, _ := s.Missing(aptPackages(t, "curl:amd64", "tzdata:all", "curl:arm64")...); len(missing) != 1 || missing[0].Name != "curl:arm64" {
		t.Errorf("missing = %v, want only curl:arm64", missing)
	}
	if want := []string{"bad", "man-db"}; !slices.Equal(s.Unfinished, want) {
		t.Errorf("unfinished = %v, want %v", s.Unfinished, want)
	}
	for name, want := range map[string][]string{"git": {"1:2.53.0-1ubuntu1.2", "1:2.53.0-1ubuntu1"}, "ghost": nil} {
		if got, err := apt.Offered(t.Context(), name); err != nil || !slices.Equal(got, want) {
			t.Errorf("offered of %s = %q, %v, want %q", name, got, err, want)
		}
	}
}

// Only lists that have been read say that a name is wrong.
func TestAptNamesWhatNobodyOffers(t *testing.T) {
	t.Parallel()
	offered := map[string][]string{"apt": {"3.1.12"}, "jq": {"1.8.1-3"}}
	for name, tc := range map[string]struct {
		offered map[string][]string
		read    bool
		want    []string
		known   bool
	}{
		"lists read":     {offered: offered, read: true, want: []string{"jp", "g++-1"}, known: true},
		"lists not read": {offered: offered},
		"no Ubuntu list": {offered: map[string][]string{"jq": {"1.8.1-3"}}, read: true},
	} {
		apt, _ := madeUpApt(platformtest.AptState{Offered: tc.offered, Known: tc.read})
		got, known, err := apt.NotOffered(t.Context(), aptPackages(t, "jq", "jp", "g++-1", "libc6:i386")...)
		if err != nil || known != tc.known || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, %t, %v, want %q, %t", name, got, known, err, tc.want, tc.known)
		}
	}
	apt, _ := madeUpApt(platformtest.AptState{Offered: offered, Known: true})
	if _, _, err := apt.NotOffered(t.Context(), linux.AptPackage{Name: "--purge"}); !errors.Is(err, linux.ErrAptName) {
		t.Errorf("an option as a name: %v", err)
	}
}

// TestAptSaysWhatComesTooAndKeepsOut: the simulation names the packages that a package
// needs, and no upgrade. dpkg says whether a half done package was configured before.
func TestAptSaysWhatComesToo(t *testing.T) {
	t.Parallel()
	state := platformtest.AptState{
		Installed: map[string]string{"bash": "5.3-1", "curl": "8.18.0-1"},
		Offered:   map[string][]string{"ssh": {"1:9.9-1"}, "openssh-server": {"1:9.9-1"}, "jq": {"1.8.1-3"}},
		Deps:      map[string][]string{"ssh": {"openssh-server"}}, Known: true,
		Configured: map[string]string{"openssh-server": "1:9.6-1"},
	}
	apt, _ := madeUpApt(state)
	got, known, err := apt.WouldInstall(t.Context(), aptPackages(t, "ssh", "jq")...)
	if err != nil || !known || !slices.Equal(got, []string{"jq", "openssh-server", "ssh"}) {
		t.Errorf("would install %q, %t, %v", got, known, err)
	}
	for name, want := range map[string]bool{"openssh-server": true, "jq": false} {
		if got, err := apt.ConfiguredBefore(t.Context(), name); err != nil || got != want {
			t.Errorf("%s configured before = %t, %v, want %t", name, got, err, want)
		}
	}
	// An upgrade is no new installation.
	upgrade := linux.Apt{Host: madeUpUbuntu(t, map[string]string{
		aptOptions + "install --simulate --no-remove -- ripgrep": "NOTE: This is only a simulation!\n" +
			"Inst openssh-server [1:9.6p1-3ubuntu13] (1:9.6p1-3ubuntu13.5 Ubuntu:24.04/noble-updates [amd64])\n" +
			"Inst ripgrep (14.1.0-1 Ubuntu:24.04/noble [amd64])\nConf ripgrep (14.1.0-1 Ubuntu:24.04/noble [amd64])\n",
	})}
	if got, known, err := upgrade.WouldInstall(t.Context(), aptPackages(t, "ripgrep")...); err != nil || !known || !slices.Equal(got, []string{"ripgrep"}) {
		t.Errorf("with an upgrade: %q, %t, %v, want only ripgrep", got, known, err)
	}
	// Before the first `apt-get update` apt cannot say it.
	apt, _ = madeUpApt(platformtest.AptState{Offered: state.Offered})
	if got, known, err := apt.WouldInstall(t.Context(), aptPackages(t, "ssh")...); err != nil || known || len(got) != 0 {
		t.Errorf("without lists: %q, %t, %v", got, known, err)
	}
}

func TestAptRefusesWhatIsNoPackage(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"", "-y", "--allow-downgrades", "Curl", "curl=", "curl=latest", "curl=*", "curl jq", "curl;reboot", "../x.deb", "/tmp/x.deb", "curl/noble"} {
		if p, err := linux.ParseAptPackage(text); !errors.Is(err, linux.ErrAptName) {
			t.Errorf("%q gives %v, %v", text, p, err)
		}
	}
	if commands, err := (linux.AptState{}).InstallCommands(linux.AptPackage{Name: "--purge"}); !errors.Is(err, linux.ErrAptName) || len(commands) != 0 {
		t.Errorf("an option as a name: %v, %v", err, commands)
	}
	apt, _ := madeUpApt(platformtest.AptState{})
	if _, err := apt.Offered(t.Context(), "--purge"); !errors.Is(err, linux.ErrAptName) {
		t.Errorf("an option as a name to look up: %v", err)
	}
}

func TestAptInstallsOnlyTheApprovedFile(t *testing.T) {
	t.Parallel()
	const name, version = "viewer", "9.1.2-3"
	content := []byte("a made-up package file")
	sum := sha256.Sum256(content)
	digest := contract.Digest(hex.EncodeToString(sum[:]))
	for title, tc := range map[string]struct {
		change func(t *testing.T, file string, f *linux.AptFile)
		prints string // the version inside the file
		err    error
	}{
		"the approved one":     {prints: version},
		"another content":      {prints: version, err: linux.ErrAptFile, change: func(_ *testing.T, _ string, f *linux.AptFile) { f.SHA256 = strings64("0") }},
		"no checksum":          {prints: version, err: linux.ErrAptFile, change: func(_ *testing.T, _ string, f *linux.AptFile) { f.SHA256 = "" }},
		"another version":      {prints: "9.0", err: linux.ErrAptFile},
		"no version":           {prints: version, err: linux.ErrAptFile, change: func(_ *testing.T, _ string, f *linux.AptFile) { f.Version = "" }},
		"a path with a detour": {prints: version, err: linux.ErrAptFile, change: func(_ *testing.T, _ string, f *linux.AptFile) { f.Path = "/a/../viewer.deb" }},
		"others can change it": {prints: version, err: linux.ErrAptFile, change: func(t *testing.T, file string, _ *linux.AptFile) {
			if err := os.Chmod(file, 0o666); err != nil { //nolint:gosec // the test wants an unsafe mode
				t.Fatal(err)
			}
		}},
		"a link": {prints: version, err: linux.ErrAptFile, change: func(t *testing.T, file string, _ *linux.AptFile) {
			if err := errors.Join(os.Rename(file, file+".real"), os.Symlink(file+".real", file)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			f := linux.AptFile{AptPackage: linux.AptPackage{Name: name, Version: version}, Path: "/viewer.deb", SHA256: digest}
			apt, fake := madeUpApt(platformtest.AptState{Installed: map[string]string{"bash": "1"}, Files: map[string]platform.ExecResult{
				f.Path + " Package": {Stdout: name + "\n"}, f.Path + " Version": {Stdout: tc.prints + "\n"},
			}})
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			apt.Host.Root = root
			writeFile(t, root+f.Path, string(content))
			if tc.change != nil {
				tc.change(t, root+f.Path, &f)
			}
			commands := func() ([]contract.Command, error) {
				s, err := apt.State(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				return apt.InstallFileCommands(t.Context(), s, f)
			}
			run, err := commands()
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
			want := []string{aptInstall + "/viewer.deb"}
			if tc.err != nil {
				want = nil
			}
			runAll(t, fake, run)
			if got := fake.Changes(); !slices.Equal(got, want) {
				t.Errorf("commands = %q, want %q", got, want)
			}
			if again, err := commands(); tc.err == nil && (err != nil || len(again) != 0) {
				t.Errorf("a second time: %v, %v", again, err)
			}
		})
	}
}

func strings64(digit string) contract.Digest { return contract.Digest(strings.Repeat(digit, 64)) }

func TestAptPinsHoldOnlyFixedVersions(t *testing.T) {
	t.Parallel()
	got, err := linux.AptPins(aptPackages(t, "jq", "viewer=9.1.2-3")...)
	want := "# Written by wskit. These packages stay at one version.\n\nPackage: viewer\nPin: version 9.1.2-3\nPin-Priority: 1000\n"
	if err != nil || string(got) != want {
		t.Errorf("pins = %q, %v, want %q", got, err, want)
	}
	if got, err := linux.AptPins(aptPackages(t, "jq")...); got != nil || err != nil {
		t.Errorf("pins without a version = %q, %v", got, err)
	}
	if got := linux.AptPinPath(contract.UnitMeshVPN); got != "/etc/apt/preferences.d/90-agent-workstation-kit-mesh-vpn" {
		t.Errorf("path = %s", got)
	}
	if _, err := linux.AptPins(linux.AptPackage{Name: "a\nPin", Version: "1"}); !errors.Is(err, linux.ErrAptName) {
		t.Errorf("a name with a second line: %v", err)
	}
}

func FuzzAptState(f *testing.F) {
	f.Add("installed\tcurl\tamd64\t8.18.0-1\n")
	f.Add("half-configured\tcurl\tall\t\n\n")
	f.Fuzz(func(t *testing.T, text string) {
		apt := linux.Apt{Host: madeUpUbuntu(t, map[string]string{"/usr/bin/dpkg --print-architecture": "amd64\n", packagesCommand: text, "/usr/bin/apt-cache madison curl": text})}
		if s, err := apt.State(t.Context()); err == nil {
			if missing, other := s.Missing(linux.AptPackage{Name: "curl"}); len(missing)+len(other) > 1 {
				t.Errorf("one package gives %v and %v", missing, other)
			}
		}
		if _, err := apt.Offered(t.Context(), "curl"); err != nil {
			t.Error(err)
		}
	})
}
