// Package packages installs the Ubuntu programs of the list config/packages.toml.
// An undo leaves them installed. On a Mac it does nothing, because Homebrew runs
// as the account that owns it, which is the part packages-user.
package packages

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	// KeyAdd is the option with more Ubuntu packages, with commas between them.
	KeyAdd contract.ConfigKey = "packages.add"
	// KeyRemoteAccess says whether the machine takes incoming access. It follows
	// from the plan of the machine and is no option of its own.
	KeyRemoteAccess contract.ConfigKey = "packages.remote_access"
	// KeyVPN says whether the plan of the machine has the part vpn. It is no option
	// of its own either.
	KeyVPN contract.ConfigKey = "packages.vpn"
)

const (
	yes = "true"

	listFile = "config/packages.toml"

	sshServer    = "openssh-server"
	sshProtector = "fail2ban"

	systemctlTool = "/usr/bin/systemctl"
	maskTimeout   = time.Minute

	checkProgram = "apt:" // and the name of the program

	applyCommand = "sudo /opt/agent-workstation-kit/bin/wskit packages apply"
	loadLists    = "sudo apt-get update"
	aptFailed    = "apt-get ends with status 100 for example when it cannot load the package lists, or when Ubuntu does not offer one of the programs. " +
		"Load the lists with `" + loadLists + "`, which also shows what is wrong with them. Then make the preview again: it names a program that Ubuntu does not offer"
	ifItFails = "If that fails, run `sudo apt-get --fix-broken install`, and read what it wants to remove before you agree."
)

// remoteOnly are the programs of the list that only a machine with incoming access
// gets.
func remoteOnly() []string { return []string{sshServer, sshProtector} }

// blocked is a program whose services Ubuntu starts as soon as it is installed. The
// kit blocks them first, and another part turns them on.
type blocked struct {
	program, services string
	// off is what stays off, by is the part that turns it on, and undo is why the
	// block stays after an undo. choose is how a plan gets the program.
	off, by, undo, choose string
}

func blockedServices() []blocked {
	return []blocked{
		{
			program: sshServer, services: "ssh.service ssh.socket", off: "Remote login",
			by: "The part ssh turns them on, after the firewall.", undo: "the undo does not open remote login",
			choose: "write remote_access = true into the file of the machine",
		},
		{
			program: "charon-systemd", services: "strongswan.service", off: "The VPN",
			by: "The part vpn turns it on.", undo: "the undo does not start the VPN",
			choose: "write add = [\"vpn\"] into the file of the machine",
		},
	}
}

// base is the name of a package without the type of the processor.
func base(name string) string {
	name, _, _ = strings.Cut(name, ":")
	return name
}

// StartsWhenFinished says for a person which half finished installations of s nobody
// may finish now, because Ubuntu then starts their services at once. install are the
// programs that the same change installs with their services blocked first.
func StartsWhenFinished(s linux.AptState, install ...string) []string {
	var out []string
	for _, b := range blockedServices() {
		is := func(name string) bool { return base(name) == b.program }
		i := slices.IndexFunc(s.Unfinished, is)
		if i < 0 || slices.ContainsFunc(install, is) {
			continue
		}
		name := s.Unfinished[i]
		out = append(out, "The installation of "+name+" is not finished. Finishing it here would start "+b.services+
			" at once, so nothing is installed. If you do not need it, run `sudo apt-get remove "+name+"`. If you do, "+b.choose+
			" and run `"+applyCommand+" --config FILE`, which blocks these services first")
	}
	return out
}

// List is the list of programs, config/packages.toml.
type List struct {
	Linux struct {
		Apt []string `toml:"apt"`
	} `toml:"linux"`
	// LinuxVPN are the programs that only a machine with the part vpn gets.
	LinuxVPN struct {
		Apt []string `toml:"apt"`
	} `toml:"linux_vpn"`
	MacOS struct {
		Formulae []string `toml:"formulae"`
		Casks    []string `toml:"casks"`
	} `toml:"macos"`
}

// ReadList reads the list that is built into wskit.
func ReadList() (List, error) {
	var l List
	data, err := fs.ReadFile(wskit.ConfigFS(), listFile)
	if err != nil {
		return l, fmt.Errorf("read the list of programs: %w", err)
	}
	if err := toml.Unmarshal(data, &l); err != nil {
		return l, fmt.Errorf("read the list of programs: %w", err)
	}
	return l, nil
}

// Options are for tests. The zero value is the real machine.
type Options struct {
	Host platform.HostReader
	Dir  string
}

// Keys are the options that a person can set.
func Keys() []contract.ConfigKey { return []contract.ConfigKey{KeyAdd} }

// New returns the part.
func New(o Options) (*managed.Unit, error) {
	p := &part{apt: linux.Apt{Host: o.Host}}
	u, err := managed.New(managed.Options{
		Unit: contract.UnitPackages, DependsOn: []contract.UnitID{contract.UnitBaseline},
		Irreversible: []string{"installed programs"},
		Want:         p.want, Check: p.check, Host: o.Host, Dir: o.Dir,
	})
	if err != nil {
		return nil, fmt.Errorf("set up packages: %w", err)
	}
	p.remembered = u.Remembered
	return u, nil
}

type part struct {
	apt        linux.Apt
	remembered func() (contract.Inputs, bool, error)
}

// wanted are the packages for in. problem is text for a person about an option.
func wanted(in contract.Inputs) (want []linux.AptPackage, problem string, err error) {
	list, err := ReadList()
	if err != nil {
		return nil, "", err
	}
	access, err := managed.TakesAccess(in.Config, KeyRemoteAccess)
	if err != nil {
		return nil, "wskit cannot say whether the SSH server belongs here, because " + err.Error(), nil
	}
	names := slices.Clone(list.Linux.Apt)
	if !access {
		names = slices.DeleteFunc(names, func(name string) bool { return slices.Contains(remoteOnly(), name) })
	}
	if in.Config[KeyVPN] == yes {
		names = append(names, list.LinuxVPN.Apt...)
	}
	if more := in.Config[KeyAdd]; more != "" {
		names = append(names, strings.Split(more, ",")...)
	}
	for _, name := range names {
		p, err := linux.ParseAptPackage(name)
		if err != nil || p.Version != "" {
			return nil, fmt.Sprintf("%q in %s is not the name of an Ubuntu package. Give names without a version, such as [\"ripgrep\"]", name, KeyAdd), nil
		}
		if !slices.Contains(want, p) {
			want = append(want, p)
		}
	}
	return want, "", nil
}

func (p *part) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	if in.Platform.OS != platform.Linux {
		return managed.Want{Skip: "On a Mac the programs come from Homebrew. The account that owns Homebrew installs them with `wskit packages-user apply`."}, nil
	}
	want, problem, err := wanted(in)
	if err != nil || problem != "" {
		return managed.Want{Blocked: nonEmpty(problem)}, err
	}
	s, err := p.apt.State(ctx)
	if err != nil {
		return managed.Want{}, fmt.Errorf("look at the installed programs: %w", err)
	}
	commands, err := s.InstallCommands(want...)
	if err != nil {
		return managed.Want{}, fmt.Errorf("plan the installation: %w", err)
	}
	missing, _ := s.Missing(want...)
	// The first entry never needs work. With it the part keeps its record and its
	// options also on a machine that has every program already.
	w := managed.Want{
		Work:  []managed.Work{{Target: "apt:the list of programs"}},
		Notes: []string{"  The programs have no fixed version. They follow Ubuntu's own updates."},
	}
	var there []string
	for _, one := range want {
		if !slices.Contains(missing, one) {
			there = append(there, one.Name)
		}
	}
	if len(there) > 0 {
		w.Notes = append(w.Notes, "  Installed already, and not changed: "+strings.Join(there, ", "))
	}
	if access, _ := managed.TakesAccess(in.Config, KeyRemoteAccess); !access { // wanted refused an error
		w.Notes = append(w.Notes, "  Left out, because this machine takes no incoming access: "+strings.Join(remoteOnly(), ", "))
	}
	names := make([]string, 0, len(missing))
	for _, one := range missing {
		names = append(names, one.Name)
	}
	if w.Blocked = StartsWhenFinished(s, names...); len(w.Blocked) > 0 {
		return w, nil
	}
	if len(s.Unfinished) > 0 {
		w.Notes = append(w.Notes, "  Earlier installations are not finished: "+strings.Join(s.Unfinished, ", ")+". They are finished first. "+ifItFails)
	}
	if len(missing) == 0 {
		if len(s.Unfinished) > 0 {
			w.Work = append(w.Work, managed.Work{
				Target: "apt:finish " + strings.Join(s.Unfinished, " "), Needed: true, Commands: s.FinishCommands(),
			})
		}
		return w, nil
	}
	none, known, err := p.apt.NotOffered(ctx, missing...)
	if err != nil {
		return managed.Want{}, fmt.Errorf("plan the installation: %w", err)
	}
	failed := aptFailed
	if !known {
		w.Notes = append(w.Notes, "  This machine has no package lists yet, so nobody checked whether Ubuntu offers each program. The apply loads the lists first. "+
			"To check the names before that, run `"+loadLists+"` and this preview again.")
		failed = "The package lists were empty at the preview, so it could not check the names. " + failed
	}
	if len(none) > 0 {
		w.Blocked = append(w.Blocked, "Ubuntu offers no program with this name here: "+strings.Join(none, ", ")+
			". Check the name under `add` in `[packages]`, or whether the section of Ubuntu that has it, such as universe, is on. After you turn one on, run `sudo apt-get update`.")
	}
	stays := "An undo removes no program. These stay installed: " + strings.Join(names, ", ") + ". An administrator can remove one with `sudo apt-get remove NAME`."
	var units []string
	for _, b := range blockedServices() {
		if !slices.ContainsFunc(names, func(name string) bool { return base(name) == b.program }) {
			continue
		}
		units = append(units, strings.Fields(b.services)...)
		w.Notes = append(w.Notes, "  "+b.off+" stays off, because this is blocked before "+b.program+" is installed: "+b.services+". "+b.by)
		stays += " Still blocked, so " + b.undo + ": " + b.services + ". To allow it by hand: `sudo systemctl unmask " + b.services + "`."
	}
	if len(units) > 0 {
		commands = slices.Insert(commands, 0, contract.Command{
			Argv: append([]string{systemctlTool, "mask"}, units...), Dir: "/", EnvKeys: []string{}, Timeout: maskTimeout,
		})
	}
	w.Work = append(w.Work, managed.Work{
		Target: "apt:install " + strings.Join(names, " "), Needed: true, Commands: commands, Stays: stays, IfItFails: failed,
	})
	return w, nil
}

func nonEmpty(text string) []string {
	if text == "" {
		return nil
	}
	return []string{text}
}

// Problems says what is not finished: programs of the last apply that are missing, and
// packages that dpkg has not configured, also before the first apply. u is the part
// for host. A machine without dpkg has none.
func Problems(ctx context.Context, u *managed.Unit, host platform.HostReader) ([]string, error) {
	p := part{apt: linux.Apt{Host: host}, remembered: u.Remembered}
	s, err := p.apt.State(ctx)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look at the installed programs: %w", err)
	}
	checks, err := p.checkState(s)
	if err != nil {
		return nil, err
	}
	var out, missing []string
	for _, c := range checks {
		if name, program := strings.CutPrefix(string(c.Name), checkProgram); program && !c.OK {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		out = append(out, "Not installed any more: "+strings.Join(missing, ", ")+". To install them again: "+applyCommand)
	}
	if text := unfinished(s); text != "" {
		out = append(out, text)
	}
	return out, nil
}

// unfinished names the packages that dpkg has not configured, or is empty.
func unfinished(s linux.AptState) string {
	if len(s.Unfinished) == 0 {
		return ""
	}
	return "Ubuntu has not finished the installation of " + strings.Join(s.Unfinished, ", ") + ". To finish it: " + applyCommand + ". " + ifItFails
}

// check looks whether every program of the last apply is installed.
func (p *part) check(ctx context.Context) ([]contract.CheckResult, error) {
	if _, applied, err := p.remembered(); err != nil || !applied {
		return nil, err
	}
	s, err := p.apt.State(ctx)
	if err != nil {
		return nil, fmt.Errorf("look at the installed programs: %w", err)
	}
	return p.checkState(s)
}

func (p *part) checkState(s linux.AptState) ([]contract.CheckResult, error) {
	in, applied, err := p.remembered()
	if err != nil || !applied {
		return nil, err
	}
	want, problem, err := wanted(in)
	if err != nil {
		return nil, err
	}
	if problem != "" {
		return []contract.CheckResult{{Name: "options", Detail: problem}}, nil
	}
	checks := make([]contract.CheckResult, 0, len(want)+1)
	for _, one := range want {
		c := contract.CheckResult{Name: contract.CheckName(checkProgram + one.Name), OK: true, Detail: "installed"}
		if s.Version(one.Name) == "" {
			c.OK, c.Detail = false, "not installed"
		}
		checks = append(checks, c)
	}
	if text := unfinished(s); text != "" {
		checks = append(checks, contract.CheckResult{Name: "unfinished", Detail: text})
	}
	return checks, nil
}
