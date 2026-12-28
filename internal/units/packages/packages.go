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
	aptGetTool    = "/usr/bin/apt-get"
	dpkgQueryTool = "/usr/bin/dpkg-query"
	shellTool     = "/bin/sh"
	maskTimeout   = time.Minute
	// checkTimeout is for the simulation of apt.
	checkTimeout = 5 * time.Minute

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
	// what is the program in words for a person.
	what string
}

// refusal says that one of names brings b with it, and what a person can do.
func (b blocked) refusal(names []string) string {
	return "One of these programs brings " + b.what + " (" + b.program + ") with it: " + strings.Join(names, ", ") +
		". Its service would start at once, so nothing is installed. Name " + b.program +
		" yourself under `add` in `[packages]`, or leave the program out."
}

func blockedServices() []blocked {
	return []blocked{
		{
			program: sshServer, services: "ssh.service ssh.socket", off: "Remote login",
			by: "The part ssh turns them on, after the firewall.", undo: "the undo does not open remote login",
			choose: "write remote_access = true into the file of the machine", what: "the SSH server",
		},
		{
			program: "charon-systemd", services: "strongswan.service", off: "The VPN",
			by: "The part vpn turns it on.", undo: "the undo does not start the VPN",
			choose: "write add = [\"vpn\"] into the file of the machine", what: "strongSwan",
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
	// A program can need another one, which apt then installs too, such as the SSH server
	// for the package ssh. Its services start as soon as it is there.
	var pulled []string
	if known && len(none) == 0 {
		var sure bool
		if pulled, sure, err = p.apt.WouldInstall(ctx, missing...); err != nil {
			return managed.Want{}, fmt.Errorf("plan the installation: %w", err)
		} else if !sure {
			known = false
		}
	}
	stays := "An undo removes no program. These stay installed: " + strings.Join(names, ", ") + ". An administrator can remove one with `sudo apt-get remove NAME`."
	var masks []string
	var refused []blocked // must not come as a program that another one needs
	for _, b := range blockedServices() {
		is := func(name string) bool { return base(name) == b.program }
		switch {
		case s.Version(b.program) != "":
			continue // installed: an update touches no unit
		case slices.ContainsFunc(names, is) && slices.ContainsFunc(s.Unfinished, is):
			// An update that was cut off brings back what ran before; a new installation
			// that was cut off would start the service at once.
			update, err := p.apt.ConfiguredBefore(ctx, b.program)
			if err != nil {
				w.Blocked = append(w.Blocked, "dpkg does not say whether the half done "+b.program+" is an update or a new installation, so wskit does not finish it: "+err.Error())
				continue
			}
			if update {
				w.Notes = append(w.Notes, "  The update of "+b.program+" was cut off. Finishing it touches none of its services: "+b.services+".")
				continue
			}
		case slices.ContainsFunc(names, is):
		default:
			refused = append(refused, b)
			if slices.ContainsFunc(pulled, is) {
				w.Blocked = append(w.Blocked, b.refusal(names))
			}
			continue
		}
		masks = append(masks, strings.Fields(b.services)...)
		w.Notes = append(w.Notes, "  "+b.off+" stays off, because this is blocked before "+b.program+" is installed: "+b.services+". "+b.by)
		stays += " Still blocked, so " + b.undo + ": " + b.services + ". To allow it by hand: `sudo systemctl unmask " + b.services + "`."
	}
	if len(refused) > 0 {
		if !known {
			w.Notes = append(w.Notes, "  Nobody checked yet which other programs these need. After it loads the package lists the apply asks apt again, "+
				"and installs nothing if one of them would bring the SSH server or strongSwan with it.")
		}
		commands = withLook(commands, checkCommand(refused, missing), refused)
	}
	if len(masks) > 0 {
		argv := append([]string{shellTool, "-c", maskScript, "sh", systemctlTool, linux.KitMaskDir, linux.UnitFolder, linux.RuntimeUnitFolder}, masks...)
		commands = slices.Insert(commands, 0, contract.Command{Argv: argv, Dir: "/", EnvKeys: []string{}, Timeout: maskTimeout})
	}
	w.Work = append(w.Work, managed.Work{
		Target: "apt:install " + strings.Join(names, " "), Needed: true, Commands: commands, Stays: stays, IfItFails: failed,
	})
	return w, nil
}

// checkScript runs after `apt-get update` and before the installation. It asks apt what
// the installation installs new, now that the lists are loaded. $1 is apt-get, $2 the
// programs that must not come as a program that another one needs, with spaces between
// them, and after "--" come the packages to install. Such a program stops it before
// anything is installed. An update of an installed program ("Inst NAME [OLD] ...") does
// not count. When apt fails, its status is the status of the script: 100 when Ubuntu
// does not offer a program. Every tool is named by its full path, because it runs as root.
const checkScript = `aptget=$1 refuse=$2
shift 2
[ "$1" = -- ] && shift
said=$("$aptget" -q -o Dpkg::Use-Pty=0 --simulate install --no-remove -- "$@")
status=$?
if [ "$status" -ne 0 ]; then echo "apt-get cannot say what it would install" >&2; exit "$status"; fi
new=$(printf '%s\n' "$said" | /usr/bin/awk '$1 == "Inst" && $3 !~ /^\[/ { sub(/:.*/, "", $2); print $2 }')
for program in $refuse; do
	if printf '%s\n' "$new" | /usr/bin/grep -qx -- "$program"; then
		echo "one of the programs brings $program with it, whose service would start at once. Name $program yourself under add in [packages], or leave the program out. Nothing is installed" >&2
		exit 3
	fi
done`

// lookScript runs the installation and then looks once, also when the installation
// failed. It asks dpkg about each program that must not come, and systemd about each of
// its services, before and after. A program that is installed afterwards but was not
// directly before, or a service that runs afterwards but did not directly before, ends it
// with an error that names it: the service also when its package was there before or is
// not fully installed, such as a package that the installation only configured. wskit
// stops and changes nothing there: it does not know who brought it. $1 is dpkg-query, $2
// systemctl, then come rules PROGRAM=UNIT,UNIT, then "--" and the command of the
// installation. Its status stays the status of the script when it failed.
const lookScript = `dpkgq=$1 ctl=$2
shift 2
rules=
while [ "$#" -gt 0 ] && [ "$1" != -- ]; do rules="$rules $1"; shift; done
[ "$1" = -- ] && shift
there() { [ "$("$dpkgq" -W -f='${db:Status-Status}' "$1" 2>/dev/null)" = installed ]; }
units() { printf '%s' "${1#*=}" | /usr/bin/tr , ' '; }
before= ran=
for rule in $rules; do
	program=${rule%%=*}
	if there "$program"; then before="$before $program "; fi
	for unit in $(units "$rule"); do
		if "$ctl" is-active --quiet "$unit"; then ran="$ran $unit "; fi
	done
done
"$@"
status=$?
came=
for rule in $rules; do
	program=${rule%%=*}
	running= started=
	for unit in $(units "$rule"); do
		"$ctl" is-active --quiet "$unit" || continue
		running="$running $unit"
		case "$ran" in *" $unit "*) ;; *) started="$started $unit" ;; esac
	done
	case "$before" in *" $program "*) new= ;; *) if there "$program"; then new=yes; else new=; fi ;; esac
	if [ -n "$new" ] && [ -n "$running" ]; then
		echo "$program is installed now and was not before the installation. Its service runs now:$running. wskit does not know who brought it and changed nothing there" >&2
	elif [ -n "$new" ]; then
		echo "$program is installed now and was not before the installation. Its services do not run now. wskit does not know who brought it and changed nothing there" >&2
	elif [ -n "$started" ]; then
		echo "A service of $program runs now and did not run before the installation:$started. wskit does not know who started it and changed nothing there" >&2
	else
		continue
	fi
	came=yes
done
if [ "$status" -ne 0 ]; then exit "$status"; fi
[ -z "$came" ]`

// maskScript blocks units with a mask, a link to /dev/null in $3, as `systemctl mask`
// does. $1 is systemctl, $2 the folder of the record and $4 the folder of masks that last
// until the next start of the machine (/run/systemd/system).
//
// The record of a unit names its link by its inode number (first line) and its change
// time to the nanosecond, as `stat -c %z` gives it (second line). The inode alone is on
// the disk (sync of the file and the folder) before the link takes its place. The rename
// changes the change time of the link, so the second line comes afterwards. A record
// without both lines proves nothing (linux.KitMasked), and the script never completes an
// old one: that mask then counts as a person's.
//
// A unit that is masked already, in either folder, gets no mask and no new record. Anything
// else at the place of the link stops it.
const maskScript = `ctl=$1 marks=$2 units=$3 runtime=$4
shift 4
ismask() { [ -L "$1" ] && [ "$(/usr/bin/readlink "$1")" = /dev/null ]; }
record() {
	{ /usr/bin/stat -c %i "$1" && if [ "$2" = full ]; then /usr/bin/stat -c %z "$1"; fi; } > "$marks/.$unit.next" &&
	/bin/sync "$marks/.$unit.next" &&
	/bin/mv -f "$marks/.$unit.next" "$marks/$unit" &&
	/bin/sync "$marks"
}
/bin/mkdir -p -m 0700 "$marks" && /bin/sync "${marks%/*}" || exit 1
for unit; do
	link="$units/$unit"
	next="$units/.$unit.wskit-mask"
	if ismask "$link" || ismask "$runtime/$unit"; then continue; fi
	if [ -e "$link" ] || [ -L "$link" ]; then echo "$link is there and is no mask, so wskit cannot block $unit" >&2; exit 1; fi
	/bin/rm -f "$next" && /bin/ln -s /dev/null "$next" || exit 1
	record "$next" inode || exit 1
	/bin/mv -n -T "$next" "$link"
	if [ -e "$next" ] || [ -L "$next" ]; then /bin/rm -f "$next" "$marks/$unit"; echo "$link came meanwhile, so wskit cannot block $unit" >&2; exit 1; fi
	record "$link" full || exit 1
done
exec "$ctl" daemon-reload`

// checkCommand is checkScript for the programs of refused and the packages to install.
func checkCommand(refused []blocked, install []linux.AptPackage) contract.Command {
	programs := make([]string, 0, len(refused))
	for _, b := range refused {
		programs = append(programs, b.program)
	}
	argv := []string{shellTool, "-c", checkScript, "sh", aptGetTool, strings.Join(programs, " "), "--"}
	for _, p := range install {
		argv = append(argv, p.String())
	}
	return contract.Command{Argv: argv, Dir: "/", EnvKeys: []string{}, Timeout: checkTimeout}
}

// withLook puts check directly before the installation of commands, after the package
// lists are loaded, and runs the installation inside lookScript for the programs of
// refused. The installation keeps its other fields, so it stays a package transaction.
func withLook(commands []contract.Command, check contract.Command, refused []blocked) []contract.Command {
	i := slices.IndexFunc(commands, func(c contract.Command) bool { return c.PackageTransaction && slices.Contains(c.Argv, "install") })
	if i < 0 {
		return commands
	}
	out := slices.Clone(commands)
	install := out[i]
	argv := []string{shellTool, "-c", lookScript, "sh", dpkgQueryTool, systemctlTool}
	for _, b := range refused {
		argv = append(argv, b.program+"="+strings.Join(strings.Fields(b.services), ","))
	}
	install.Argv = append(append(argv, "--"), install.Argv...)
	out[i] = install
	return slices.Insert(out, i, check)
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
