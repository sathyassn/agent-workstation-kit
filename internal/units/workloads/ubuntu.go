// Package workloads gives the coding agents containers and a browser. On Ubuntu an
// administrator installs Podman, which needs no administrator rights to run a
// container (New). On a Mac the account of the agents starts Colima at its sign-in
// (NewOnMac).
package workloads

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packages"
)

const (
	userRanges  = "/etc/subuid"
	groupRanges = "/etc/subgid"
	// Ubuntu gives each account 65536 numbers and begins at 100000.
	rangeSize  = 65536
	firstRange = 100000

	dockerGroup = "docker"
	// dockerCommand is the package with a command docker that starts Podman.
	dockerCommand = "podman-docker"
)

// programs are the Ubuntu packages of the part.
func programs() []string {
	return []string{
		"podman", dockerCommand, "podman-compose", "uidmap", "fuse-overlayfs", "slirp4netns",
		"chromium-browser", "xvfb",
	}
}

// otherDockers are packages with a command docker of their own. dockerCommand cannot
// be installed beside them.
func otherDockers() []string {
	return []string{"docker.io", "docker-cli", "docker-ce", "docker-ce-cli"}
}

// Machine is where the part for Ubuntu runs.
type Machine struct {
	// Host is the zero value on the real machine.
	Host platform.HostReader
	// Dir is the folder of the record. Empty is the folder for administrators.
	Dir string
}

// CheckOptions reports an account name that is missing or not valid.
func CheckOptions(in contract.Inputs) error {
	if in.Platform.OS != platform.Linux || in.Topology == contract.TopologySingle {
		return nil
	}
	_, err := accounts.ParseAgent(in.Config)
	return err //nolint:wrapcheck // it names the option
}

// New returns the part for Ubuntu.
func New(m Machine) (*managed.Unit, error) {
	p := &ubuntu{apt: linux.Apt{Host: m.Host}, host: m.Host}
	u, err := managed.New(managed.Options{
		Unit: contract.UnitWorkloads, DependsOn: []contract.UnitID{contract.UnitAgentctl},
		Irreversible: []string{"installed programs"},
		Want:         p.want, Check: p.check, Host: m.Host, Dir: m.Dir,
	})
	if err != nil {
		return nil, fmt.Errorf("workloads: %w", err)
	}
	p.remembered = u.Remembered
	return u, nil
}

type ubuntu struct {
	apt        linux.Apt
	host       platform.HostReader
	remembered func() (contract.Inputs, bool, error)
}

func (u *ubuntu) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	if in.Platform.OS != platform.Linux {
		return managed.Want{Skip: "On a Mac this is a part of the account that the agents run in. Run `wskit workloads apply` as that account, not as an administrator."}, nil
	}
	// The first entry never needs work. With it the part keeps its record also on a
	// machine that has every program already.
	w := managed.Want{Work: []managed.Work{{Target: "apt:containers and a browser"}}}
	if err := u.install(ctx, &w); err != nil {
		return managed.Want{}, err
	}
	if err := u.account(ctx, &w, in); err != nil {
		return managed.Want{}, err
	}
	return w, nil
}

// wanted are the packages for a machine in state s.
func wanted(s linux.AptState) (want []linux.AptPackage, other string) {
	for _, name := range otherDockers() {
		if s.Version(name) != "" {
			other = name
		}
	}
	for _, name := range programs() {
		if name != dockerCommand || other == "" {
			want = append(want, linux.AptPackage{Name: name})
		}
	}
	return want, other
}

func (u *ubuntu) install(ctx context.Context, w *managed.Want) error {
	s, err := u.apt.State(ctx)
	if err != nil {
		return fmt.Errorf("look at the installed programs: %w", err)
	}
	want, other := wanted(s)
	if other != "" {
		w.Notes = append(w.Notes, "  "+other+" is installed and has a command docker, so "+dockerCommand+" is left out. "+
			"The agents use the command podman. That docker needs administrator rights, so do not give it to them.")
	} else {
		w.Notes = append(w.Notes, "  The command docker starts Podman.")
	}
	commands, err := s.InstallCommands(want...)
	if err != nil {
		return fmt.Errorf("plan the installation: %w", err)
	}
	missing, _ := s.Missing(want...)
	if len(missing) == 0 {
		return nil
	}
	if stop := packages.StartsWhenFinished(s); len(stop) > 0 {
		w.Blocked = append(w.Blocked, stop...)
		return nil
	}
	names := make([]string, 0, len(missing))
	for _, p := range missing {
		names = append(names, p.Name)
	}
	if len(s.Unfinished) > 0 {
		w.Notes = append(w.Notes, "  Earlier installations are not finished: "+strings.Join(s.Unfinished, ", ")+
			". They are finished first. If that fails, run `sudo apt-get --fix-broken install`, and read what it wants to remove before you agree.")
	}
	w.Work = append(w.Work, managed.Work{
		Target: "apt:install " + strings.Join(names, " "), Needed: true, Commands: commands,
		Stays: "An undo removes no program and no container. The kit installed these: " + strings.Join(names, ", ") +
			". An administrator can remove one with `sudo apt-get remove NAME`.",
	})
	return nil
}

// agentOf is the account that the agents run in. On a machine with one account for
// everything, the options may leave it out.
func agentOf(in contract.Inputs) string { return strings.TrimSpace(in.Config[accounts.ConfigKeyAgent]) }

// account looks whether the account can run containers.
func (u *ubuntu) account(ctx context.Context, w *managed.Want, in contract.Inputs) error {
	agent := agentOf(in)
	if agent == "" {
		w.Notes = append(w.Notes, fmt.Sprintf("  No account is named, so nobody checked whether it can run containers. Name it in %s.", accounts.ConfigKeyAgent))
		return nil
	}
	known := linux.NewAccounts(u.host)
	account, found, err := known.Account(ctx, agent)
	switch {
	case err != nil:
		return fmt.Errorf("workloads: %w", err)
	case !found:
		w.Blocked = append(w.Blocked, "There is no account "+agent+". An administrator makes it in the settings of the system, as docs/accounts.md says")
		return nil
	case slices.Contains(account.Groups, dockerGroup):
		docker, _, err := known.Group(ctx, dockerGroup)
		if err != nil {
			return fmt.Errorf("workloads: %w", err)
		}
		first := fmt.Sprintf("Take it out first: sudo gpasswd --delete %s %s", agent, dockerGroup)
		if docker.GID == account.GID {
			first = fmt.Sprintf("It is the main group of %[1]s, so give %[1]s another one first: sudo usermod --gid GROUP %[1]s", agent)
		}
		w.Blocked = append(w.Blocked, fmt.Sprintf("%s is in the group %s, and that leads to administrator rights. %s", agent, dockerGroup, first))
	}
	has, err := u.ranges(ctx, account)
	if err != nil {
		return err
	}
	w.Blocked = append(w.Blocked, has.shared...)
	// wskit gives the account no numbers: an administrator does, as for the account itself.
	var lacking []string
	if !has.users {
		lacking = append(lacking, userRanges)
	}
	if !has.groups {
		lacking = append(lacking, groupRanges)
	}
	if len(lacking) > 0 {
		w.Blocked = append(w.Blocked, fmt.Sprintf("%s has no range of %d numbers for its containers in %s. adduser usually gives one when it makes the account. "+
			"An administrator sets it by hand, as docs/workloads.md says. wskit gives no account numbers", agent, rangeSize, strings.Join(lacking, " and ")))
	}
	// The part checks the ranges and the group docker in the account files, and the first two
	// sentences say only that. The trial holds only after an apply, so a blocked preview leaves
	// it out (managed.ReadyNote).
	if len(w.Blocked) == 0 {
		w.Notes = append(w.Notes, fmt.Sprintf("  A fitting range for %s is in %s and in %s.", agent, userRanges, groupRanges),
			fmt.Sprintf("  The account files of this machine show no %s membership for %s.", dockerGroup, agent),
			managed.ReadyNote+"try it as "+agent+": podman run --rm quay.io/podman/hello")
	}
	return nil
}

// containerRanges are the numbers that an account has for its containers.
type containerRanges struct {
	// users and groups say whether there is a range that is large enough.
	users, groups bool
	// shared names each range with numbers that belong to the machine or to another row of
	// the file, each range outside the limits, and each row that cannot be read. In such a
	// container a program can work as another account, also as root.
	shared []string
}

// lastRangeNumber is the highest number that a range may hold. The next one means "none".
const lastRangeNumber = 1<<32 - 2

// rangeRow is one row of /etc/subuid or /etc/subgid.
type rangeRow struct {
	owner        string
	first, count int
	line         string
}

func (r rangeRow) overlaps(o rangeRow) bool {
	return r.count > 0 && o.count > 0 && r.first < o.first+o.count && o.first < r.first+r.count
}

// ranges reads the numbers that account has for its containers.
func (u *ubuntu) ranges(ctx context.Context, account contract.AccountEntry) (containerRanges, error) {
	var out containerRanges
	people, groups, _, err := linux.NewAccounts(u.host).System.Read(ctx, u.host)
	if err != nil {
		return out, fmt.Errorf("workloads: %w", err)
	}
	userOf, groupOf := map[int]string{}, map[int]string{}
	for _, a := range people {
		userOf[a.UID] = "the account " + a.Name
	}
	for _, g := range groups {
		groupOf[g.GID] = "the group " + g.Name
	}
	for _, file := range []struct {
		path  string
		has   *bool
		taken map[int]string
	}{{userRanges, &out.users, userOf}, {groupRanges, &out.groups, groupOf}} {
		text, err := u.host.Text(file.path)
		if err != nil {
			return out, fmt.Errorf("workloads: %w", err)
		}
		var rows []rangeRow
		for line := range strings.Lines(text) {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			f := strings.Split(line, ":")
			var first, count int
			var parseErr error
			if len(f) == 3 {
				var countErr error
				first, parseErr = strconv.Atoi(f[1])
				count, countErr = strconv.Atoi(f[2])
				parseErr = errors.Join(parseErr, countErr)
			}
			if len(f) != 3 || parseErr != nil || first < 0 || count < 0 {
				// A row that wskit cannot read could hold numbers of the account too.
				out.shared = append(out.shared, fmt.Sprintf("%s has the line %q, which wskit cannot read, so it cannot tell whose numbers the containers of %s use. "+
					"An administrator corrects the line first, as docs/workloads.md says", file.path, line, account.Name))
				continue
			}
			// The limits are checked before first and count are added anywhere, so the sum
			// cannot wrap. Such a row could hold numbers of the account too.
			if first > lastRangeNumber || count > lastRangeNumber-first+1 {
				out.shared = append(out.shared, fmt.Sprintf("%s has the line %q with numbers above %d, which the system does not allow, so wskit cannot tell whose numbers the containers of %s use. "+
					"An administrator corrects the line first, as docs/workloads.md says", file.path, line, lastRangeNumber, account.Name))
				continue
			}
			rows = append(rows, rangeRow{owner: f[0], first: first, count: count, line: line})
		}
		mine := func(r rangeRow) bool { return r.owner == account.Name || r.owner == strconv.Itoa(account.UID) }
		for i, r := range rows {
			if !mine(r) || r.count == 0 {
				continue
			}
			if owner := ownerIn(r.first, r.count, file.taken); owner != "" {
				out.shared = append(out.shared, fmt.Sprintf("%s gives %s numbers of %s for its containers, so a container could get rights on this machine. Take the line %s out of that file first",
					file.path, account.Name, owner, r.line))
				continue
			}
			// Every other row counts: a row of another account shares the numbers with its
			// containers, and a second row of the account, by name or by number, gives the
			// same numbers twice.
			j := otherOverlap(rows, i)
			if j >= 0 && !mine(rows[j]) {
				out.shared = append(out.shared, fmt.Sprintf("%s gives %s numbers in the line %s that the line %s gives to another account too, so their containers could reach each other's files. "+
					"An administrator gives each account a range of its own first", file.path, account.Name, r.line, rows[j].line))
				continue
			}
			if j >= 0 {
				out.shared = append(out.shared, fmt.Sprintf("%s gives %s numbers in the line %s and again in the line %s, so wskit cannot tell which range its containers use. "+
					"An administrator keeps one range for the account first, as docs/workloads.md says", file.path, account.Name, r.line, rows[j].line))
				continue
			}
			*file.has = *file.has || r.count >= rangeSize
		}
	}
	return out, nil
}

// otherOverlap is the index of the first row other than rows[i] that shares a number with it,
// or -1.
func otherOverlap(rows []rangeRow, i int) int {
	for j, o := range rows {
		if j != i && rows[i].overlaps(o) {
			return j
		}
	}
	return -1
}

// ownerIn says who on the machine has one of the count numbers from first on, or "".
func ownerIn(first, count int, taken map[int]string) string {
	if count <= 0 {
		return ""
	}
	for _, id := range slices.Sorted(maps.Keys(taken)) {
		if id >= first && id-first < count {
			return taken[id]
		}
	}
	if first < firstRange {
		return "the machine (all below " + strconv.Itoa(firstRange) + ")"
	}
	return ""
}

// check looks whether the programs of the last apply are installed, and whether the
// account has its numbers.
func (u *ubuntu) check(ctx context.Context) ([]contract.CheckResult, error) {
	in, applied, err := u.remembered()
	if err != nil || !applied {
		return nil, err
	}
	s, err := u.apt.State(ctx)
	if err != nil {
		return nil, fmt.Errorf("look at the installed programs: %w", err)
	}
	var checks []contract.CheckResult
	add := func(name string, ok bool, yes, no string) {
		c := contract.CheckResult{Name: contract.CheckName(name), OK: ok, Detail: yes}
		if !ok {
			c.Detail = no
		}
		checks = append(checks, c)
	}
	want, _ := wanted(s)
	for _, p := range want {
		add("apt:"+p.Name, s.Version(p.Name) != "", "installed", "not installed")
	}
	agent := agentOf(in)
	if agent == "" {
		return checks, nil
	}
	account, found, err := linux.NewAccounts(u.host).Account(ctx, agent)
	if err != nil {
		return nil, fmt.Errorf("workloads: %w", err)
	}
	add("account "+agent, found, "there", "there is no such account")
	if !found {
		return checks, nil
	}
	has, err := u.ranges(ctx, account)
	if err != nil {
		return nil, err
	}
	add("numbers for the containers of "+agent, has.users && has.groups, "there", "missing in "+userRanges+" or "+groupRanges)
	add("rights of the containers of "+agent, len(has.shared) == 0, "no numbers of the machine", strings.Join(has.shared, "; "))
	add("rights of "+agent, !slices.Contains(account.Groups, dockerGroup), "not in the group "+dockerGroup,
		"in the group "+dockerGroup+", which leads to administrator rights")
	return checks, nil
}
