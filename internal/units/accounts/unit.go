package accounts

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	rulesDir = "/etc/polkit-1/rules.d"
	// rulePath is the rule of the kit about the agent account.
	rulePath = rulesDir + "/10-wskit-agent.rules"

	wheelGroup = "wheel"

	firstLinuxUID = 1000
	firstMacUID   = 501
)

// leadsToRights says whether the members of group can get administrator rights, also
// without a password.
func leadsToRights(group string) bool {
	switch group {
	case rootName, linuxAdmins, macAdmins, wheelGroup, "adm", "shadow", "disk", "docker", "podman", "lxd", "incus", "libvirt":
		return true
	}
	return false
}

// powerfulOnAMac are the groups of leadsToRights that macOS has itself.
func powerfulOnAMac() []string { return []string{macAdmins, wheelGroup} }

// Machine is where the part runs.
type Machine struct {
	// OS is OSLinux or OSMacOS.
	OS       string
	Accounts *platform.Accounts
	// Host is the zero value on the real machine.
	Host platform.HostReader
	// Dir is the folder of the record. Empty is the folder for administrators.
	Dir string
	// Administrator says whether this program runs as the administrator of the system.
	// Nil asks the system.
	Administrator func() bool
}

func (m Machine) administrator() bool {
	if m.Administrator != nil {
		return m.Administrator()
	}
	return os.Geteuid() == 0
}

// New returns the part for this machine.
func New() (*managed.Unit, error) {
	if runtime.GOOS == platform.Darwin {
		return NewOn(Machine{OS: OSMacOS, Accounts: darwin.NewAccounts(platform.HostReader{})})
	}
	return NewOn(Machine{OS: OSLinux, Accounts: linux.NewAccounts(platform.HostReader{})})
}

// NewOn returns the part for m.
func NewOn(m Machine) (*managed.Unit, error) {
	var u *managed.Unit
	o := managed.Options{
		Unit: contract.UnitAccounts, DependsOn: []contract.UnitID{contract.UnitMachineIdentity},
		Providers: []contract.StateProvider{keeper{m.Accounts}}, OwnsKey: platform.IsAccountKey,
		Want: func(ctx context.Context, in contract.Inputs) (managed.Want, error) { return m.want(ctx, in, u.Made) },
		// verify, status and the check after an apply look again at everything that the preview
		// looks at, with its own check, because the part makes none of it and a person can
		// change it any time.
		BlockedFails: true,
		Host:         m.Host, Dir: m.Dir,
	}
	if m.OS == OSLinux {
		o.Paths = []string{rulePath}
		o.FileStays = m.ruleStays
	} else {
		o.Check = func(ctx context.Context) ([]contract.CheckResult, error) {
			made, err := u.Made()
			if err != nil {
				return nil, fmt.Errorf("accounts: %w", err)
			}
			return m.signIns(ctx, made)
		}
	}
	u, err := managed.New(o)
	if err != nil {
		return nil, fmt.Errorf("accounts: %w", err)
	}
	return u, nil
}

// ruleStays leaves the rule for polkit that an earlier version of wskit wrote, after an undo
// and after the rollback of an interrupted apply. wskit no longer writes or removes the rule:
// it holds the name of a login, and that name can go to another login between a look and a write.
func (m Machine) ruleStays(_ context.Context, path string) (string, error) {
	if path != rulePath {
		return "", nil
	}
	agent := "of the agents"
	if name := m.ruleAgent(); name != "" {
		agent = name
	}
	return "The file " + rulePath + " stays. An earlier version of wskit wrote it, and wskit no longer writes or removes it. " +
		"It limits what the account " + agent + " may do through polkit. An administrator removes it by hand, as docs/accounts.md says.", nil
}

// ruleUser is the line of PolkitRule that names the account of the agents.
var ruleUser = regexp.MustCompile(`subject\.user !== "([^"]+)"`)

// ruleAgent is the account that the rule of the kit names now, or "".
func (m Machine) ruleAgent() string {
	text, err := m.Host.Text(rulePath)
	if err != nil {
		return ""
	}
	found := ruleUser.FindStringSubmatch(text)
	if found == nil {
		return ""
	}
	return found[1]
}

// signIns checks on a Mac that nobody can sign in with an account that the kit made,
// until somebody gives it a password.
func (m Machine) signIns(ctx context.Context, made []contract.StateKey) ([]contract.CheckResult, error) {
	var out []contract.CheckResult
	for _, key := range made {
		name, isUser := strings.CutPrefix(string(key), string(platform.UserKey("")))
		if !isUser {
			continue
		}
		_, found, err := m.Accounts.Account(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("accounts: %w", err)
		}
		if !found {
			continue // the check of the account itself says so
		}
		now, err := darwin.SignInOf(ctx, m.Host, name)
		if err != nil {
			return nil, fmt.Errorf("accounts: %w", err)
		}
		if now == darwin.SignInUnmarked && !m.administrator() {
			// macOS hides the mark from everybody else and says that there is none.
			return nil, fmt.Errorf("accounts: the sign-in of %s: %w", name, managed.ErrNeedsAdministrator)
		}
		check := contract.CheckResult{Name: contract.CheckName("sign-in of " + name), OK: true}
		switch now {
		case darwin.SignInOff:
			check.Detail = "turned off"
		case darwin.SignInPassword:
			check.Detail = "somebody set a password"
		default:
			check.OK = false
			check.Detail = "macOS does not show that it is turned off, so the sign-in can be on"
		}
		out = append(out, check)
	}
	return out, nil
}

// wish collects what the part wants.
type wish struct {
	Machine
	managed.Want
	config Config
	// made are the keys that the kit made in earlier applies.
	made []contract.StateKey
}

func (m Machine) want(ctx context.Context, in contract.Inputs, made func() ([]contract.StateKey, error)) (managed.Want, error) {
	if in.Topology == contract.TopologySingle {
		return managed.Want{Skip: "This machine has one account for everything, so the part checks no account."}, nil
	}
	c, err := ParseConfig(in.Config)
	if err != nil {
		return managed.Want{}, err
	}
	w := &wish{Machine: m, config: c}
	if w.made, err = made(); err != nil {
		return managed.Want{}, fmt.Errorf("accounts: %w", err)
	}
	if err := w.admin(ctx); err != nil {
		return managed.Want{}, err
	}
	for _, name := range append([]string{c.Agent}, c.People...) {
		if err := w.account(ctx, name); err != nil {
			return managed.Want{}, err
		}
	}
	if err := w.groups(ctx); err != nil {
		return managed.Want{}, err
	}
	if err := w.roles(ctx); err != nil {
		return managed.Want{}, err
	}
	if err := w.byHand(ctx); err != nil {
		return managed.Want{}, err
	}
	if err := w.rule(ctx); err != nil {
		return managed.Want{}, err
	}
	return w.Want, nil
}

// byHand blocks the preview with one list of what is missing or different. wskit makes and
// changes no login, home folder, group or membership: an administrator does that.
func (w *wish) byHand(ctx context.Context) error {
	var missing []string
	for _, s := range w.Settings {
		st, err := w.Accounts.Read(ctx, s.Key)
		if err != nil && !errors.Is(err, platform.ErrStateNotSet) {
			return fmt.Errorf("accounts: %w", err)
		}
		if st.Value != s.Value {
			missing = append(missing, w.lack(s.Key, st.Value))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	w.block("This is missing or different: %s An administrator sets it up in the settings of the system, as docs/accounts.md says. wskit makes and changes no login, home folder, group or membership",
		strings.Join(missing, " "))
	return nil
}

// lack is the sentence about the key that does not have the value of the plan. now is its value.
func (w *wish) lack(key contract.StateKey, now string) string {
	if group, user, ok := platform.MemberOf(key); ok {
		return user + " is not in the group " + group + "."
	}
	if group, ok := strings.CutPrefix(string(key), string(platform.GroupKey(""))); ok {
		return "There is no group " + group + "."
	}
	if name, ok := strings.CutPrefix(string(key), string(platform.HomeKey(""))); ok {
		if now == "" {
			return "The account " + name + " has no home folder."
		}
		return "The home folder of " + name + " has the rights " + now + ", and only its owner may open it (" + platform.PrivateHome + ")."
	}
	name, _ := strings.CutPrefix(string(key), string(platform.UserKey("")))
	if now != "" {
		return "There is only a part of the account " + name + "."
	}
	return "There is no account " + name + "."
}

func (w *wish) block(format string, values ...any) {
	w.Blocked = append(w.Blocked, fmt.Sprintf(format, values...))
}

func (w *wish) note(format string, values ...any) {
	w.Notes = append(w.Notes, "  "+fmt.Sprintf(format, values...))
}

func (w *wish) present(key contract.StateKey, label string) {
	w.Settings = append(w.Settings, managed.Setting{Provider: w.Accounts, Key: key, Value: platform.AccountPresent, Label: label})
}

func (w *wish) lookUp(ctx context.Context, name string) (contract.AccountEntry, bool, error) {
	account, found, err := w.Accounts.Account(ctx, name)
	if err != nil {
		return account, false, fmt.Errorf("accounts: %w", err)
	}
	return account, found, nil
}

// admin checks the administrator. The kit gives nobody administrator rights.
func (w *wish) admin(ctx context.Context) error {
	group := linuxAdmins
	if w.OS == OSMacOS {
		group = macAdmins
	}
	name := w.config.Admin
	account, found, err := w.lookUp(ctx, name)
	if err != nil {
		return err
	}
	in := slices.Contains(account.Groups, group)
	if found && !in {
		if in, _, err = w.Accounts.InGroup(ctx, group, name); err != nil {
			return fmt.Errorf("accounts: %w", err)
		}
	}
	switch {
	case !found:
		w.block("The administrator %s has no account here. Make it in the settings of the system first, because wskit gives nobody administrator rights", name)
		return w.homeLeft(ctx, name)
	case !in:
		w.block("%s is not an administrator: it is not in the group %s. Change that first, or name another account in %s", name, group, ConfigKeyAdmin)
	default:
		return w.closeHome(ctx, name)
	}
	return nil
}

// closeHome looks at the home of name: owner, rights and, on a Mac, the access list. It runs for
// every login of the options that is there. A second login with the same number owns the same
// files, so that blocks too.
func (w *wish) closeHome(ctx context.Context, name string) error {
	uid, others, err := w.Accounts.SameNumber(ctx, name)
	if err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	if len(others) > 0 {
		w.block("The logins %s and %s have the same number %d, so each of them owns the files of the others, also the home folder. "+
			"An administrator gives each login a number of its own first, as docs/accounts.md says", name, strings.Join(others, ", "), uid)
		return nil
	}
	trouble, err := w.Accounts.HomeTrouble(ctx, name)
	if err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	if trouble != "" {
		w.block("%s", trouble)
		return nil
	}
	w.Settings = append(w.Settings, managed.Setting{
		Provider: w.Accounts, Key: platform.HomeKey(name), Value: platform.PrivateHome, Label: "Rights of the home folder of " + name,
	})
	return nil
}

// roles looks at the home of each login that has only a role in a group, as at the homes of the
// people. A missing one is named by groups.
func (w *wish) roles(ctx context.Context) error {
	seen := map[string]bool{w.config.Admin: true, w.config.Agent: true}
	for _, person := range w.config.People {
		seen[person] = true
	}
	for _, g := range w.wantedGroups() {
		for _, member := range g.members {
			if seen[member] {
				continue
			}
			seen[member] = true
			_, found, err := w.lookUp(ctx, member)
			if err != nil {
				return err
			}
			if found {
				if err := w.closeHome(ctx, member); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// account wants the account name with a home that only its owner reads.
func (w *wish) account(ctx context.Context, name string) error {
	account, found, err := w.lookUp(ctx, name)
	if err != nil {
		return err
	}
	w.present(platform.UserKey(name), "Account "+name)
	if !found {
		return w.homeLeft(ctx, name) // byHand names the account in its list
	}
	if open, err := w.leftOpen(ctx, name); err != nil || open {
		return err
	}
	if err := w.closeHome(ctx, name); err != nil {
		return err
	}
	return w.reused(ctx, account)
}

// homeLeft blocks the preview when the account name is missing and a folder stands at the place
// of its home: it is somebody's, and a new account there would get its files. It runs for every
// login that the options name: the administrator, the agent account, the people, and logins
// that have only a role in a group.
func (w *wish) homeLeft(ctx context.Context, name string) error {
	left, err := w.Accounts.HomeWithoutAccount(ctx, name)
	if err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	if left != "" {
		w.block("%s", left)
	}
	return nil
}

// leftOpen blocks the preview for an account on a Mac that the closing of an interrupted run
// left, while macOS does not show that its sign-in is off or that a person gave it a password.
// The run can have ended before wskit looked at the mark. Then wskit gives the account no home
// folder and no group. useradd on Ubuntu makes a locked account in one step.
func (w *wish) leftOpen(ctx context.Context, name string) (bool, error) {
	if w.OS != OSMacOS {
		return false, nil
	}
	cut, err := w.Accounts.LeftByCut(name)
	if err != nil {
		return false, fmt.Errorf("accounts: %w", err)
	}
	if !cut {
		return false, nil
	}
	now, err := darwin.SignInOf(ctx, w.Host, name)
	if err != nil {
		return false, fmt.Errorf("accounts: %w", err)
	}
	if now == darwin.SignInOff || now == darwin.SignInPassword {
		return false, nil
	}
	w.block("The account %s is left of an interrupted run, and macOS does not show that its sign-in is off. "+
		"wskit gives it no home folder and no group until that is so. An administrator looks at it with "+
		"`dscl . -read /Users/%s AuthenticationAuthority`: it shows ;DisabledUser; when nobody can sign in", name, name)
	return true, nil
}

// reused checks an account that is there already.
func (w *wish) reused(ctx context.Context, account contract.AccountEntry) error {
	lowest := firstLinuxUID
	if w.OS == OSMacOS {
		lowest = firstMacUID
	}
	if account.UID < lowest {
		w.block("%s is an account of the system. Choose another name", account.Name)
	}
	if account.Name != w.config.Agent {
		return nil
	}
	var powerful []string
	first := "Take it out first"
	for _, name := range account.Groups {
		if !leadsToRights(name) {
			continue
		}
		powerful = append(powerful, name)
		group, _, err := w.Accounts.Group(ctx, name)
		if err != nil {
			return fmt.Errorf("accounts: %w", err)
		}
		if group.GID == account.GID {
			first = name + " is its main group, so give it another main group first"
		}
	}
	if len(powerful) > 0 {
		w.block("%s is in %s, and that leads to administrator rights. The account of the agents must not have them. %s",
			account.Name, strings.Join(powerful, ", "), first)
	}
	return w.through(ctx, account)
}

// through blocks an account of the agents that is in a group with administrator rights
// only through another group. A group of a Mac can hold others, so macOS answers.
func (w *wish) through(ctx context.Context, account contract.AccountEntry) error {
	if w.OS != OSMacOS {
		return nil
	}
	for _, group := range powerfulOnAMac() {
		if slices.Contains(account.Groups, group) {
			continue // reused has named it
		}
		if _, there, err := w.Accounts.Group(ctx, group); err != nil {
			return fmt.Errorf("accounts: %w", err)
		} else if !there {
			continue
		}
		in, known, err := w.Accounts.InGroup(ctx, group, account.Name)
		switch {
		case err != nil:
			return fmt.Errorf("accounts: %w", err)
		case !known:
			w.block("macOS does not say whether %s is in the group %s, and that leads to administrator rights. The account of the agents must not have them", account.Name, group)
		case in:
			w.block("%s is in %s through another group, and that leads to administrator rights. The account of the agents must not have them. Take it out first", account.Name, group)
		}
	}
	return nil
}

// wantedGroup is one of the two groups of the agent account with the members of the options.
type wantedGroup struct {
	name    string
	members []string
}

func (w *wish) wantedGroups() []wantedGroup {
	return []wantedGroup{
		{OperatorsGroup(w.config.Agent), w.config.Operators},
		{ViewersGroup(w.config.Agent), w.config.Viewers},
	}
}

// Remembered returns the options of the last apply of accounts on m. found is false when the
// part kept none.
func Remembered(m Machine) (in contract.Inputs, found bool, err error) {
	u, err := NewOn(m)
	if err != nil {
		return contract.Inputs{}, false, err
	}
	return u.Remembered() //nolint:wrapcheck // it names the part
}

// GroupsAsOptions checks the two groups of the agent account against in, the options of the
// last apply of accounts, with the same check as the preview of accounts: each wanted login is
// in the group in effect, and nobody else is. agentctl asks it before it writes its rule for
// sudo, which gives the whole group its rights. found is false when accounts kept no options;
// that blocks too. It returns whole sentences.
func GroupsAsOptions(ctx context.Context, m Machine, agent string, in contract.Inputs, found bool) ([]string, error) {
	if !found {
		return []string{"The part accounts has kept no options here, so wskit cannot tell who may be in the groups of " + agent +
			". Apply accounts first, after an administrator set up the accounts by hand, as docs/accounts.md says"}, nil
	}
	c, err := ParseConfig(in.Config)
	if err != nil {
		return nil, err
	}
	if c.Agent != agent {
		return []string{fmt.Sprintf("The last apply of accounts was for the account %s, not for %s. Apply accounts with the same options first", c.Agent, agent)}, nil
	}
	w := &wish{Machine: m, config: c}
	for _, g := range w.wantedGroups() {
		effective, there, _, err := m.Accounts.Members(ctx, g.name)
		if err != nil {
			return nil, fmt.Errorf("accounts: %w", err)
		}
		if !there {
			continue // the caller names a missing group
		}
		for _, member := range g.members {
			if !slices.Contains(effective, member) {
				w.block("%s is not in the group %s, which the options of accounts name", member, g.name)
			}
		}
		if err := w.onlyThese(ctx, g.name, g.members); err != nil {
			return nil, err
		}
	}
	return w.Blocked, nil
}

// groups wants the two groups that agentctl asks about, with their members.
func (w *wish) groups(ctx context.Context) error {
	for _, g := range w.wantedGroups() {
		w.present(platform.GroupKey(g.name), "Group "+g.name)
		// A wanted login counts as a member also through its main group or, on a Mac, through a
		// group inside, as the system counts it.
		effective, there, _, err := w.Accounts.Members(ctx, g.name)
		if err != nil {
			return fmt.Errorf("accounts: %w", err)
		}
		for _, member := range g.members {
			if there && slices.Contains(effective, member) {
				continue
			}
			if !slices.Contains(w.config.People, member) {
				_, found, err := w.lookUp(ctx, member)
				if err != nil {
					return err
				}
				if !found {
					w.block("%s should be in %s and has no account here. Name it in %s too, or an administrator makes the account in the settings of the system first", member, g.name, ConfigKeyPeople)
					if err := w.homeLeft(ctx, member); err != nil {
						return err
					}
					continue
				}
			}
			w.present(platform.MemberKey(g.name, member), member+" in "+g.name)
		}
		if err := w.onlyThese(ctx, g.name, g.members); err != nil {
			return err
		}
	}
	if len(w.config.Operators) > 0 {
		if w.OS == OSLinux {
			// The group gives this only through the rule of agentctl, which exists on Ubuntu alone.
			w.note("After agentctl is applied, who is in %s can run commands as %s through it.", OperatorsGroup(w.config.Agent), w.config.Agent)
		}
	}
	return nil
}

// onlyThese blocks the preview when somebody else is in group in effect: through the list of
// the group, through the main group, or on a Mac through a group inside of it. Each such login
// could work as the agent account or watch it. A list that the system does not give in full
// blocks too.
func (w *wish) onlyThese(ctx context.Context, group string, wanted []string) error {
	ghosts, err := w.Accounts.ListedWithoutLogin(ctx, group)
	if err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	for _, name := range ghosts {
		w.block("The group %s lists %s, and there is no such login. A new login with that name would be in the group at once. "+
			"An administrator takes the name out of the group in the settings of the system", group, name)
	}
	extra, found, known, err := ExtraMembers(ctx, w.Accounts, group, wanted)
	switch {
	case err != nil:
		return fmt.Errorf("accounts: %w", err)
	case !found:
		return nil // byHand names the missing group
	case !known:
		w.block("The system does not say for every login whether it is in the group %s, so wskit cannot tell who can use the account %s. "+
			"An administrator checks the group in the settings of the system", group, w.config.Agent)
	case len(extra) > 0:
		w.block("%s in the group %s, and the options do not name it there. An administrator takes it out of the group in the settings of the system, "+
			"or you name it in %s", nameList(extra), group, groupOption(group, w.config.Agent))
	}
	return nil
}

// ExtraMembers are those in group in effect who are not in wanted. found is false without the
// group, and known is false when the system does not give the whole list.
func ExtraMembers(ctx context.Context, a *platform.Accounts, group string, wanted []string) (extra []string, found, known bool, err error) {
	members, found, known, err := a.Members(ctx, group)
	if err != nil || !found {
		return nil, found, known, err //nolint:wrapcheck // the callers name the part
	}
	for _, name := range members {
		if !slices.Contains(wanted, name) {
			extra = append(extra, name)
		}
	}
	return extra, true, known, nil
}

// nameList is "alice is" or "alice, bob are".
func nameList(names []string) string {
	if len(names) == 1 {
		return names[0] + " is"
	}
	return strings.Join(names, ", ") + " are"
}

// groupOption is the option that names the members of group.
func groupOption(group, agent string) contract.ConfigKey {
	if group == ViewersGroup(agent) {
		return ConfigKeyViewers
	}
	return ConfigKeyOperators
}

// rule checks the rule of polkit on Ubuntu, which an administrator puts in place by hand.
// wskit writes it no longer: the rule holds the name of a login, and that name can go to another
// login between a look and a write.
func (w *wish) rule(ctx context.Context) error {
	if w.OS != OSLinux {
		return nil
	}
	installed, err := w.polkitInstalled()
	if err != nil {
		return err
	}
	if !installed {
		w.note("polkit is not installed, so it needs no rule about %s.", w.config.Agent)
		return nil
	}
	// polkit reads its rules from this folder. Without it, the rule cannot be in place.
	info, err := os.Lstat(w.Host.Path(rulesDir))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		w.block("The folder %s is missing. polkit is installed and reads its rules there, so the rule that limits what the account %s may do is not in place. "+
			"An administrator makes the folder and puts the rule in it by hand, as docs/accounts.md says", rulesDir, w.config.Agent)
		return nil
	case err != nil:
		w.block("wskit cannot look at the folder %s (%v), so it cannot tell whether the rule for polkit is in place. An administrator checks it, as docs/accounts.md says", rulesDir, err)
		return nil
	case info.Mode()&fs.ModeSymlink == 0 && !info.IsDir():
		w.block("%s is not a folder. polkit is installed and reads its rules there, so the rule that limits what the account %s may do is not in place. "+
			"An administrator makes it a folder and puts the rule in it by hand, as docs/accounts.md says", rulesDir, w.config.Agent)
		return nil
	}
	unsafe, err := w.unsafeOnTheWay()
	if err != nil {
		return err
	}
	if unsafe != "" {
		w.block("%s", unsafe)
		return nil
	}
	// Text reads a missing file as empty, so the file itself is asked first.
	file, err := os.Lstat(w.Host.Path(rulePath))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		w.block("The file %s is missing. polkit is installed, and the file limits what the account %s may do through it. "+
			"An administrator puts it in place by hand, with the text in docs/accounts.md", rulePath, w.config.Agent)
		return nil
	case err != nil:
		w.block("wskit cannot look at the file %s (%v), so it cannot tell who may change the rule. An administrator checks it, as docs/accounts.md says", rulePath, err)
		return nil
	case !file.Mode().IsRegular():
		w.block("%s is not a plain file, for example a link. An administrator puts the rule in place as a plain file, as docs/accounts.md says", rulePath)
		return nil
	}
	// Whoever can change the rule can give the account of the agents back what it refuses.
	owner, err := w.Host.OwnerOf(rulePath, file)
	switch {
	case err != nil:
		w.block("wskit cannot read the owner of %s (%v), so it cannot tell who may change the rule. An administrator checks it, as docs/accounts.md says", rulePath, err)
		return nil
	case owner != 0 || file.Mode().Perm()&0o022 != 0:
		w.block("%s belongs to the number %d and has the rights %04o. It must belong to root, and nobody else may write it. An administrator sets that, as docs/accounts.md says",
			rulePath, owner, uint32(file.Mode().Perm()))
		return nil
	}
	text, err := w.Host.Text(rulePath)
	if err != nil {
		return fmt.Errorf("accounts: read %s: %w", rulePath, err)
	}
	if old := w.ruleAgent(); old != "" && old != w.config.Agent {
		_, found, err := w.lookUp(ctx, old)
		if err != nil {
			return err
		}
		if found {
			w.block("The file %s limits the account %s, which is still there, so wskit does not change the account of the agents to %s", rulePath, old, w.config.Agent)
			return nil
		}
	}
	if !SameRule(text, w.config.Agent) || !utf8.ValidString(text) {
		w.block("The file %s is not the rule for %s that docs/accounts.md shows. An administrator puts that text in place by hand", rulePath, w.config.Agent)
	}
	// The part wants no file, so the engine has nothing to write. A file that an earlier
	// version wrote stays through ruleStays, also in an apply.
	return nil
}

// polkitPaths are the program of polkit on Ubuntu, older and newer places, and its service file
// in each folder where systemd looks for a unit file, also those for a file of an administrator.
func polkitPaths() []string {
	return []string{
		"/usr/lib/polkit-1/polkitd", "/usr/libexec/polkitd",
		"/etc/systemd/system/polkit.service", "/run/systemd/system/polkit.service",
		"/usr/local/lib/systemd/system/polkit.service",
		"/usr/lib/systemd/system/polkit.service", "/lib/systemd/system/polkit.service",
	}
}

// polkitInstalled asks polkit itself: its program or its service file. It looks at the files and
// starts no systemctl. A link counts as there. The folder of the rules counts too, so that a
// polkit in another place is not missed.
func (w *wish) polkitInstalled() (bool, error) {
	for _, path := range append(polkitPaths(), rulesDir) {
		_, err := os.Lstat(w.Host.Path(path))
		switch {
		case err == nil:
			return true, nil
		case !errors.Is(err, fs.ErrNotExist):
			return false, fmt.Errorf("accounts: look at %s: %w", path, err)
		}
	}
	return false, nil
}

// unsafeOnTheWay says why a folder above the rule for polkit is not safe, or "". Each must be a
// folder and not a link, belong to root, and let nobody else write in it. Otherwise another
// account could put another rule in place, or lead the check to another file than polkit reads.
func (w *wish) unsafeOnTheWay() (string, error) {
	for _, dir := range []string{"/", "/etc", "/etc/polkit-1", rulesDir} {
		info, err := os.Lstat(w.Host.Path(dir))
		if err != nil {
			return "", fmt.Errorf("accounts: look at %s: %w", dir, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Sprintf("%s is a link, so wskit cannot tell which file polkit reads as %s. An administrator makes it a folder, as docs/accounts.md says", dir, rulePath), nil
		}
		owner, err := w.Host.OwnerOf(dir, info)
		if err != nil {
			return fmt.Sprintf("wskit cannot read the owner of %s (%v), so it cannot tell who may change the rule %s. An administrator checks it, as docs/accounts.md says", dir, err, rulePath), nil
		}
		if owner != 0 || info.Mode().Perm()&0o022 != 0 {
			return fmt.Sprintf("The folder %s belongs to the number %d and has the rights %04o, so somebody other than root could change the rule %s. "+
				"It must belong to root, and nobody else may write in it. An administrator sets that, as docs/accounts.md says", dir, owner, uint32(info.Mode().Perm()), rulePath), nil
		}
	}
	return "", nil
}

// The first lines that the rule has had: now, and in the earlier versions of wskit that wrote
// the file. The rest of the text is the same in all of them.
const (
	ruleHead      = "// An administrator puts this file in place by hand. wskit only checks it.\n"
	firstRuleHead = "// Written by wskit (accounts). The undo of accounts removes it.\n"
	laterRuleHead = "// wskit wrote this file. An undo leaves it.\n"
)

// SameRule says whether text is the rule for agent, byte for byte: the text of PolkitRule, or the
// text that an earlier version of wskit wrote. wskit reads no comment and no line of it.
func SameRule(text, agent string) bool {
	for _, head := range []string{ruleHead, firstRuleHead, laterRuleHead} {
		if text == string(ruleWith(head, agent)) {
			return true
		}
	}
	return false
}

// PolkitRule refuses to agent what polkit could allow without sudo. An administrator puts it
// in place by hand, as docs/accounts.md shows.
func PolkitRule(agent string) []byte { return ruleWith(ruleHead, agent) }

// ruleWith is the rule for agent below the first line head.
func ruleWith(head, agent string) []byte {
	return []byte(head + `//
// The account ` + agent + ` cannot change the network, DNS, services, packages, accounts,
// disks, power or time through polkit. All other accounts keep the rules of the system.
polkit.addRule(function (action, subject) {
  if (subject.user !== "` + agent + `") {
    return polkit.Result.NOT_HANDLED;
  }
  var denied = [
    "org.freedesktop.NetworkManager.",
    "org.freedesktop.network1.",
    "org.freedesktop.resolve1.",
    "org.freedesktop.systemd1.",
    "org.freedesktop.packagekit.",
    "io.snapcraft.",
    "org.freedesktop.accounts.",
    "org.freedesktop.udisks2.",
    "org.freedesktop.login1.",
    "org.freedesktop.timedate1."
  ];
  for (var i = 0; i < denied.length; i++) {
    if (action.id.indexOf(denied[i]) === 0) {
      return polkit.Result.NO;
    }
  }
  return polkit.Result.NOT_HANDLED;
});
`)
}
