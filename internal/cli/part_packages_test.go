package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packages"
)

// ubuntuPrograms is a made-up Ubuntu that offers every program of the list, and
// ripgrep.
type ubuntuPrograms struct {
	*platformtest.Apt

	// blocked are the services that systemctl blocked, and early those that were
	// not blocked when their package came.
	blocked []string
	early   bool
	// root is the folder of a lab with the part ssh too. A mask then puts its link and
	// its record there. Without it the masks are only in blocked, so that the journey of
	// the part, which compares the files of the machine, does not see them.
	root string
}

// kitMasks is the folder of the record of the masks of the part packages.
const kitMasks = "/var/lib/agent-workstation-kit/masks"

func newUbuntuPrograms(t *testing.T, state platformtest.AptState) *ubuntuPrograms {
	t.Helper()
	list, err := packages.ReadList()
	if err != nil {
		t.Fatal(err)
	}
	state.Offered = map[string][]string{"ripgrep": {"15.1.0-1"}, "apt": {"3.1.12"}}
	for _, name := range slices.Concat(list.Linux.Apt, list.LinuxVPN.Apt) {
		state.Offered[name] = []string{"1.0-1"}
	}
	return &ubuntuPrograms{Apt: platformtest.NewApt(state)}
}

func (u *ubuntuPrograms) change(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	argv := spec.Argv
	switch {
	case u.Handles(argv):
		res, err := u.Change(ctx, spec)
		u.early = u.early || (strings.Contains(u.Installed(), "openssh-server") && len(u.blocked) == 0)
		return res, err //nolint:wrapcheck // the stand-in is part of this test
	case len(argv) > 6 && argv[0] == "/bin/sh" && argv[4] == "/usr/bin/apt-get" && argv[6] == "--":
		return u.check(ctx, strings.Fields(argv[5]), argv[7:])
	case len(argv) > 5 && argv[0] == "/bin/sh" && argv[4] == "/usr/bin/dpkg-query":
		return u.look(ctx, spec)
	case len(argv) > 7 && argv[0] == "/bin/sh" && argv[4] == "/usr/bin/systemctl" && argv[5] == kitMasks:
		return contract.CommandResult{}, u.mask(argv[8:])
	}
	return contract.CommandResult{}, fmt.Errorf("the part should not run %q", argv)
}

// check does what the shell line of the part does after the package lists are loaded:
// it passes on the status of apt, and ends with 3 when a refused program comes new. The
// real shell runs that line in the package packages.
func (u *ubuntuPrograms) check(ctx context.Context, refuse, install []string) (contract.CommandResult, error) {
	res, err := u.Run(ctx, platform.ExecSpec{Argv: append([]string{"/usr/bin/apt-get", "--simulate", "install", "--"}, install...)})
	if err != nil || res.ExitCode != 0 {
		return contract.CommandResult{ExitCode: res.ExitCode}, err //nolint:wrapcheck // the stand-in is part of this test
	}
	for line := range strings.Lines(res.Stdout) {
		if f := strings.Fields(line); len(f) > 2 && f[0] == "Inst" && !strings.HasPrefix(f[2], "[") && slices.Contains(refuse, f[1]) {
			return contract.CommandResult{ExitCode: 3}, nil
		}
	}
	return contract.CommandResult{}, nil
}

// look runs the installation inside the shell line of the look, as the part does. It
// fails when a refused program that was not there before is there afterwards, and keeps
// the status of a failed installation. The real shell runs that line in the package
// packages.
func (u *ubuntuPrograms) look(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	i := slices.Index(spec.Argv, "--")
	if i < 0 {
		return contract.CommandResult{}, fmt.Errorf("no -- in %q", spec.Argv)
	}
	there := func(program string) bool { return strings.Contains(u.Installed(), program+" ") }
	var before []string
	for _, rule := range spec.Argv[6:i] {
		if program, _, _ := strings.Cut(rule, "="); there(program) {
			before = append(before, program)
		}
	}
	install := spec
	install.Argv = spec.Argv[i+1:]
	res, err := u.change(ctx, install)
	if err != nil || res.ExitCode != 0 {
		return res, err
	}
	for _, rule := range spec.Argv[6:i] {
		if program, _, _ := strings.Cut(rule, "="); there(program) && !slices.Contains(before, program) {
			return contract.CommandResult{ExitCode: 1}, nil
		}
	}
	return contract.CommandResult{}, nil
}

// mask masks each unit that is not masked yet, with its link and its record in the lab.
// The record holds the inode of the link.
func (u *ubuntuPrograms) mask(units []string) error {
	for _, unit := range units {
		if slices.Contains(u.blocked, unit) {
			continue
		}
		u.blocked = append(u.blocked, unit)
		if u.root == "" {
			continue
		}
		link := filepath.Join(u.root, linux.UnitFolder, unit)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil { //nolint:gosec // the mode of the systemd folder that the stand-in models
			return err //nolint:wrapcheck // the stand-in is part of this test
		}
		if err := os.Symlink("/dev/null", link); err != nil && !errors.Is(err, fs.ErrExist) {
			return err //nolint:wrapcheck // the stand-in is part of this test
		}
		if err := writeMaskRecord(u.root, unit); err != nil {
			return err
		}
	}
	return nil
}

// writeMaskRecord gives the mask link of unit under root its record, which holds the
// inode and the change time of the link, as the mask line of the part packages writes it.
func writeMaskRecord(root, unit string) error {
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(root, linux.UnitFolder, unit), &st); err != nil {
		return err //nolint:wrapcheck // the stand-in is part of this test
	}
	record := filepath.Join(root, kitMasks, unit)
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		return err //nolint:wrapcheck // the stand-in is part of this test
	}
	text := fmt.Sprintf("%d\n%s\n", st.Ino, time.Unix(st.Ctim.Unix()).Format(linux.MaskTimeLayout))
	return os.WriteFile(record, []byte(text), 0o600) //nolint:wrapcheck // the stand-in is part of this test
}

func (u *ubuntuPrograms) host(l *partsLab) platform.HostReader {
	return platform.HostReader{Root: l.root, Runner: u, CheckTool: func(string) error { return nil }}
}

// lab is a machine with the part as wskit connects it.
func (u *ubuntuPrograms) lab(t *testing.T) *partsLab {
	t.Helper()
	j := packagesJourney(u, "")
	lab, id := j.lab(t)
	lab.parts.Parts[id] = connectPackages(j.part(lab), u.host(lab))
	return lab
}

// allPrograms are the programs of the list as installed ones.
func allPrograms(t *testing.T) map[string]string {
	t.Helper()
	list, err := packages.ReadList()
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]string{}
	for _, name := range list.Linux.Apt {
		all[name] = "0.9-1"
	}
	return all
}

// packagesJourney is the way of the part. The programs are not in the machine
// that the journey compares, because an undo leaves them.
func packagesJourney(u *ubuntuPrograms, config string, says ...string) journey {
	return journey{
		part: func(l *partsLab) managedPart {
			p := packagesWith(packages.Options{Host: u.host(l), Dir: "/var/lib/agent-workstation-kit/parts/packages"})
			p.sel = planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
			return p
		},
		config: config, undoSays: says, command: u.change,
	}
}

func TestPackagesFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	const there = "git"
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1", there: "2.53-1"}})
	packagesJourney(u, "remote_access = true\n[packages]\nadd = ['ripgrep']\n",
		"An undo removes no program. These stay installed: ", "openssh-server", "ripgrep", "Still blocked, so the undo does not open remote login: ssh.service ssh.socket").run(t)

	installed := u.Installed()
	list, err := packages.ReadList()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append(list.Linux.Apt, "ripgrep") {
		if !strings.Contains(installed, name+" ") {
			t.Errorf("%s is not installed", name)
		}
	}
	if !strings.Contains(installed, there+" 2.53-1") {
		t.Errorf("the kit changed a program that was there:\n%s", installed)
	}
	if u.early || !slices.Equal(u.blocked, []string{"ssh.service", "ssh.socket"}) {
		t.Errorf("remote login could start: blocked = %q, before the installation = %t", u.blocked, !u.early)
	}
	if changes := u.Changes(); len(changes) != 2 {
		t.Errorf("a second apply or the undo ran apt again: %q", changes)
	}
}

func TestPackagesCutOff(t *testing.T) {
	t.Parallel()
	// Each way has its own Ubuntu. The two run at the same time, and what one installs
	// would change the plan of the other.
	for name, way := range map[string]func(journey, *testing.T){"apply": journey.cutApply, "undo": journey.cutUndo} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			way(packagesJourney(newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}}), ""), t)
		})
	}
}

func applyPackages(t *testing.T, lab *partsLab, config ...string) string {
	t.Helper()
	doc := lab.preview(t, append([]string{"packages", "apply"}, config...)...)
	lab.want(t, contract.ExitDone, "is applied and checked", "packages", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	return strings.Join(doc.Notes, "\n")
}

func TestPackagesWithoutIncomingAccess(t *testing.T) {
	t.Parallel()
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}, Unfinished: map[string]string{"zsh": "5.9-8"}})
	lab, _ := packagesJourney(u, "").lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "remote_access = false\n")
	notes := applyPackages(t, lab, "--config", file)
	for _, want := range []string{"They follow Ubuntu's own updates", "Left out, because this machine takes no incoming access: openssh-server, fail2ban", "Earlier installations are not finished: zsh"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the preview does not say %q:\n%s", want, notes)
		}
	}
	if got := u.Installed(); strings.Contains(got, "openssh-server") || strings.Contains(got, "fail2ban") || !strings.Contains(got, "zsh") || len(u.blocked) != 0 {
		t.Errorf("installed =\n%s\nblocked = %q", got, u.blocked)
	}
}

// TestPackagesDependencyOpenSSH: a program under add can need the SSH server, which
// Ubuntu starts with password login as soon as it is there, or strongSwan. The preview
// refuses that program and says how to name the server. With lists that the preview
// could not read, the apply asks apt again after it loads them, and installs nothing. No
// unit gets a mask for a program that only comes as a dependency.
func TestPackagesDependencyOpenSSH(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		dep, config, says string
	}{
		"the SSH server": {"openssh-server", "remote_access = false\n", "brings the SSH server (openssh-server) with it: "},
		"strongSwan":     {"charon-systemd", "remote_access = true\n", "brings strongSwan (charon-systemd) with it: "},
	} {
		t.Run(name+", the preview stops", func(t *testing.T) {
			t.Parallel()
			u := newUbuntuPrograms(t, platformtest.AptState{
				Installed: map[string]string{"bash": "5.3-1"}, Deps: map[string][]string{"ripgrep": {tc.dep}}, Known: true,
			})
			lab := u.lab(t)
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, tc.config+"[packages]\nadd = ['ripgrep']\n")
			doc := lab.preview(t, "packages", "apply", "--config", file)
			blocked := strings.Join(doc.BlockedBy, "\n")
			if !strings.Contains(blocked, tc.says) || !strings.Contains(blocked, "ripgrep") || !strings.Contains(blocked, "Name "+tc.dep+" yourself under `add` in `[packages]`") || doc.ApprovalPhrase != "" {
				t.Errorf("the preview does not stop: %+v", doc)
			}
			if len(u.Changes()) != 0 || len(u.blocked) != 0 {
				t.Errorf("the preview changed %q, blocked %q", u.Changes(), u.blocked)
			}
		})
	}
	t.Run("the apply asks again after the lists", func(t *testing.T) {
		t.Parallel()
		u := newUbuntuPrograms(t, platformtest.AptState{
			Installed: map[string]string{"bash": "5.3-1"}, Deps: map[string][]string{"ripgrep": {"openssh-server"}},
		})
		lab := u.lab(t)
		file := filepath.Join(t.TempDir(), "config.toml")
		writeLabFile(t, file, "remote_access = false\n[packages]\nadd = ['ripgrep']\n")
		doc := lab.preview(t, "packages", "apply", "--config", file)
		if notes := strings.Join(doc.Notes, "\n"); !strings.Contains(notes, "installs nothing if one of them would bring the SSH server or strongSwan with it") {
			t.Errorf("the preview does not say it:\n%s", notes)
		}
		lab.want(t, contract.ExitFailed, "ended with status 3", "packages", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
		if got := u.Installed(); strings.Contains(got, "openssh-server") || strings.Contains(got, "ripgrep") || len(u.blocked) != 0 {
			t.Errorf("blocked = %q, installed =\n%s", u.blocked, got)
		}
	})
}

// TestPackagesRecordsItsMasks: the apply asks apt after it loads the lists, masks the SSH
// server that it installs new, and keeps a record that the part ssh reads, so that the
// part ssh takes the mask away without a question (TestSSHTakesAwayTheMasksOfPackages).
// A server that was installed before gets no mask.
func TestPackagesRecordsItsMasks(t *testing.T) {
	t.Parallel()
	for name, installed := range map[string]map[string]string{
		"installed new": {"bash": "5.3-1"},
		"there before":  {"bash": "5.3-1", "openssh-server": "0.9-1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUbuntuPrograms(t, platformtest.AptState{Installed: installed})
			lab := u.lab(t)
			u.root = lab.root
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, "remote_access = true\n")
			applyPackages(t, lab, "--config", file)
			host := u.host(lab)
			for _, unit := range []string{"ssh.service", "ssh.socket"} {
				if got, want := linux.KitMasked(host, unit), installed["openssh-server"] == ""; got != want {
					t.Errorf("%s is masked by the kit: %t, want %t (blocked %q)", unit, got, want, u.blocked)
				}
			}
			if u.early && installed["openssh-server"] == "" {
				t.Error("the server came before its mask")
			}
		})
	}
}

// TestNativeArchSuffixIsInstalled: "openssh-server:amd64" on an amd64 machine with the SSH
// server is installed already, so the part neither masks SSH nor installs anything.
func TestNativeArchSuffixIsInstalled(t *testing.T) {
	t.Parallel()
	installed := allPrograms(t)
	installed["bash"] = "5.3-1"
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: installed})
	lab := u.lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "remote_access = true\n[packages]\nadd = ['openssh-server:amd64']\n")
	doc := lab.preview(t, "packages", "apply", "--config", file)
	if notes := strings.Join(doc.Notes, "\n"); !strings.Contains(notes, "Installed already, and not changed: ") || !strings.Contains(notes, "openssh-server:amd64") {
		t.Errorf("the preview does not say that it is there:\n%s", notes)
	}
	if doc.ApprovalPhrase != "" {
		lab.run(t, "packages", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	}
	if len(u.blocked) != 0 || len(u.Changes()) != 0 {
		t.Errorf("blocked = %q, changes = %q, want neither", u.blocked, u.Changes())
	}
}

// To finish the installation of an SSH server or of strongSwan starts its service. A
// plan without the program does not block that service first, so nothing runs.
func TestPackagesDoesNotFinishAServerThatThePlanLeavesOut(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		program, starts string
		full            bool // every program of the list is there
	}{
		"an SSH server, and programs are missing": {"openssh-server", "ssh.service ssh.socket", false},
		"an SSH server, and nothing is missing":   {"openssh-server", "ssh.service ssh.socket", true},
		"an SSH server for another processor":     {"openssh-server:arm64", "ssh.service ssh.socket", true},
		"strongSwan, and programs are missing":    {"charon-systemd", "strongswan.service", false},
		"strongSwan, and nothing is missing":      {"charon-systemd", "strongswan.service", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			installed := map[string]string{"bash": "5.3-1"}
			if tc.full {
				installed = allPrograms(t)
				delete(installed, "openssh-server")
			}
			u := newUbuntuPrograms(t, platformtest.AptState{Installed: installed, Unfinished: map[string]string{tc.program: "1.0-1"}})
			lab := u.lab(t)
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, "remote_access = false\n")
			doc := lab.preview(t, "packages", "apply", "--config", file)
			blocked := strings.Join(doc.BlockedBy, "\n")
			if doc.ApprovalPhrase != "" || !strings.Contains(blocked, "The installation of "+tc.program+" is not finished") || !strings.Contains(blocked, tc.starts) {
				t.Errorf("the preview does not stop: %+v", doc)
			}
			if len(u.Changes()) != 0 {
				t.Errorf("changes = %q", u.Changes())
			}
		})
	}
}

// With incoming access the services are blocked before the installation is finished.
func TestPackagesFinishesAnSSHServerThatThePlanWants(t *testing.T) {
	t.Parallel()
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}, Unfinished: map[string]string{"openssh-server": "1.0-1"}})
	lab := u.lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "remote_access = true\n")
	applyPackages(t, lab, "--config", file)
	if u.early || !slices.Equal(u.blocked, []string{"ssh.service", "ssh.socket"}) || !strings.Contains(u.Installed(), "openssh-server") {
		t.Errorf("blocked = %q, before the installation = %t", u.blocked, !u.early)
	}
}

// Only a machine with the part vpn gets strongSwan, and its service cannot start
// before that part. Afterwards nobody repeats the choice.
func TestPackagesForTheVPN(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		config string
		vpn    bool
	}{
		"chosen":     {config: "add = ['vpn']\n", vpn: true},
		"not chosen": {config: "remote_access = true\n"},
		"left out":   {config: "tier = 'full'\nremove = ['vpn']\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}})
			lab := u.lab(t)
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, c.config)
			notes := applyPackages(t, lab, "--config", file)
			for _, program := range []string{"charon-systemd ", "strongswan-swanctl ", "libcharon-extauth-plugins ", "libcharon-extra-plugins "} {
				if got := strings.Contains(u.Installed(), program); got != c.vpn {
					t.Errorf("%sinstalled = %t, want %t", program, got, c.vpn)
				}
			}
			if got := slices.Contains(u.blocked, "strongswan.service"); got != c.vpn {
				t.Errorf("the service is blocked = %t, want %t", got, c.vpn)
			}
			if got := strings.Contains(notes, "The VPN stays off"); got != c.vpn {
				t.Errorf("the preview names the VPN = %t, want %t:\n%s", got, c.vpn, notes)
			}
			lab.want(t, contract.ExitDone, "Nothing to change.", "packages", "apply")
			undo := strings.Join(lab.preview(t, "packages", "revert").Notes, "\n")
			if got := strings.Contains(undo, "sudo systemctl unmask strongswan.service"); got != c.vpn {
				t.Errorf("the preview of the undo names the service = %t, want %t:\n%s", got, c.vpn, undo)
			}
		})
	}
}

// On a machine that has everything, the part changes no program and says that it
// installed none.
func TestPackagesOnAFullMachine(t *testing.T) {
	t.Parallel()
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: allPrograms(t)})
	j := packagesJourney(u, "remote_access = true\n")
	j.run(t)
	lab, _ := j.lab(t)
	if notes := applyPackages(t, lab); !strings.Contains(notes, "Installed already, and not changed: ") {
		t.Errorf("the preview does not name the programs:\n%s", notes)
	}
	if undo := lab.preview(t, "packages", "revert"); strings.Contains(strings.Join(undo.Notes, "\n"), "These stay installed") {
		t.Errorf("the undo names programs that were there before: %q", undo.Notes)
	}
	if len(u.Changes()) != 0 || len(u.blocked) != 0 {
		t.Errorf("changes = %q, blocked = %q", u.Changes(), u.blocked)
	}
}

func TestPackagesWhenAptFails(t *testing.T) {
	t.Parallel()
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}, FailInstall: 100})
	j := packagesJourney(u, "")
	lab, _ := j.lab(t)
	before := j.machine(t, lab)
	phrase := lab.preview(t, "packages", "apply").ApprovalPhrase
	lab.want(t, contract.ExitFailed, "ended with status 100", "packages", "apply", "--apply", "--approve-plan", phrase)
	assertMachine(t, "after the failed installation", j.machine(t, lab), before)
	if notes := strings.Join(lab.preview(t, "packages", "apply").Notes, "\n"); !strings.Contains(notes, "Installed already, and not changed: apt-transport-https") {
		t.Errorf("the next preview does not go on with the rest:\n%s", notes)
	}
}

func TestPackagesNoticesARemovedProgram(t *testing.T) {
	t.Parallel()
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}})
	lab, _ := packagesJourney(u, "").lab(t)
	applyPackages(t, lab)
	u.Remove("jq")
	lab.want(t, contract.ExitFailed, "not installed", "packages", "verify")
	applyPackages(t, lab)
	lab.want(t, contract.ExitDone, "verified", "packages", "verify")
}

const packagesApply = "sudo /opt/agent-workstation-kit/bin/wskit packages apply"

// Every program of the list is there, and dpkg has not finished another one.
func TestPackagesFinishesWhatDpkgLeftOpen(t *testing.T) {
	t.Parallel()
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: allPrograms(t), Unfinished: map[string]string{"libc-bin": "2.43-1"}})
	lab := u.lab(t)
	named := func(code contract.ExitCode, verb string) {
		t.Helper()
		if shown := lab.want(t, code, "libc-bin", "packages", verb); !strings.Contains(shown, packagesApply) {
			t.Errorf("%s does not name the way on:\n%s", verb, shown)
		}
	}
	named(contract.ExitDriftFound, "status")
	if notes := applyPackages(t, lab); !strings.Contains(notes, "Earlier installations are not finished: libc-bin") {
		t.Errorf("the preview does not name the package:\n%s", notes)
	}
	if !strings.Contains(u.Installed(), "libc-bin 2.43-1") || len(u.Changes()) != 1 {
		t.Errorf("changes = %q, installed =\n%s", u.Changes(), u.Installed())
	}
	lab.want(t, contract.ExitDone, "packages is applied", "packages", "status")
	lab.want(t, contract.ExitDone, "verified", "packages", "verify")

	u.Interrupt("libc-bin")
	named(contract.ExitDriftFound, "status")
	named(contract.ExitFailed, "verify")
	applyPackages(t, lab)
	u.Remove("jq")
	if shown := lab.want(t, contract.ExitDriftFound, "jq", "packages", "status"); !strings.Contains(shown, packagesApply) {
		t.Errorf("the status does not name the way on for a missing program:\n%s", shown)
	}
}

// apt says only that it ended with status 100, so the preview looks up each name.
func TestPackagesNamesAProgramThatNobodyOffers(t *testing.T) {
	t.Parallel()
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}})
	lab := u.lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "[packages]\nadd = ['ripgrep', 'ripgerp', 'libc6:i386']\n")
	apply := []string{"packages", "apply", "--config", file}

	// On a new machine the lists are empty. The apply reads them first.
	doc := lab.preview(t, apply...)
	if doc.ApprovalPhrase == "" || len(doc.BlockedBy) != 0 {
		t.Fatalf("with empty lists: %+v", doc)
	}
	if notes := strings.Join(doc.Notes, "\n"); !strings.Contains(notes, "This machine has no package lists yet") || !strings.Contains(notes, "sudo apt-get update") {
		t.Errorf("the preview does not say that it could not check the names:\n%s", notes)
	}
	shown := lab.want(t, contract.ExitFailed, "ended with status 100", "packages", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	for _, want := range []string{"The package lists were empty at the preview", "sudo apt-get update", "it names a program that Ubuntu does not offer"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the failed apply does not say %q:\n%s", want, shown)
		}
	}

	doc = lab.preview(t, apply...)
	if blocked := strings.Join(doc.BlockedBy, "\n"); doc.ApprovalPhrase != "" || !strings.Contains(blocked, "ripgerp") ||
		strings.Contains(blocked, "ripgrep") || strings.Contains(blocked, "libc6") || !strings.Contains(blocked, "sudo apt-get update") {
		t.Errorf("the preview does not name the wrong name: %+v", doc)
	}
	if notes := strings.Join(doc.Notes, "\n"); strings.Contains(notes, "no package lists yet") {
		t.Errorf("the lists are there, and the preview says that they are not:\n%s", notes)
	}
}

func TestPackagesRefusesWhatIsNoName(t *testing.T) {
	t.Parallel()
	for _, add := range []string{"--purge", "jq=1.7", "Jq", "/tmp/x.deb"} {
		u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}})
		lab, _ := packagesJourney(u, "").lab(t)
		file := filepath.Join(t.TempDir(), "config.toml")
		writeLabFile(t, file, "[packages]\nadd = ['"+add+"']\n")
		doc := lab.preview(t, "packages", "apply", "--config", file)
		if !strings.Contains(strings.Join(doc.BlockedBy, "\n"), "is not the name of an Ubuntu package") || doc.ApprovalPhrase != "" {
			t.Errorf("%s: %+v", add, doc)
		}
	}
}
