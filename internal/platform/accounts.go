package platform

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The keys of the accounts provider (contract.ProviderAccounts) hold a name, so
// make them with UserKey, GroupKey, MemberKey and HomeKey.
const (
	userKeyPrefix   = "accounts.user:"
	groupKeyPrefix  = "accounts.group:"
	memberKeyPrefix = "accounts.member:"
	homeKeyPrefix   = "accounts.home:"

	// AccountPresent is the value of an account, a group or a membership that is
	// there. Without one, the key has no value.
	AccountPresent = "present"
	// accountUnfinished is an account that the system has only a part of. It is
	// left when a run was cut off while it made the account.
	accountUnfinished = "unfinished"

	// PrivateHome is the value of HomeKey for a home that only its owner reads.
	PrivateHome = "0700"

	maxTemplateFile = 4 << 20
	psTool          = "/bin/ps"
)

// Errors of the accounts provider.
var (
	// ErrAccountInUse reports an account with running programs.
	ErrAccountInUse = errors.New("the account has running programs")
	// ErrHomeNotSeen reports a home folder with something in it that the system does not
	// let the kit look at. Nobody knows then whether files of a person are there.
	ErrHomeNotSeen = errors.New("wskit cannot look at everything in this home folder")
	// ErrAccountRefused reports an account that the system does not let the kit delete.
	ErrAccountRefused = errors.New("the system does not let wskit delete the account")
	// ErrAccountStays reports an account or a group that is not removed, because
	// something in it is not from the kit.
	ErrAccountStays = errors.New("it is not removed")
	// ErrAccountName reports a name that the kit does not give to a new account or
	// group.
	ErrAccountName = errors.New("a new name has 1 to 32 small letters, digits, _ and -, and starts with a letter or _")
	// ErrHomeInTheWay reports a home folder that was there before its account.
	ErrHomeInTheWay = errors.New("the home folder is there already, and the kit does not give somebody's files to a new account")
	// ErrHomeOwner reports a home folder that belongs to another account. Closing it
	// would shut its own account out.
	ErrHomeOwner = errors.New("the rights of this home folder stay as they are")
	// ErrAccountTaken reports an account that somebody else can have made under the same
	// name while wskit made it.
	ErrAccountTaken = errors.New("another account can have this name now")
)

var (
	newAccountName = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	// Names that a system or a person gave can have more in them.
	knownAccountName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)
)

// UserKey is the key of an account.
func UserKey(name string) contract.StateKey { return contract.StateKey(userKeyPrefix + name) }

// GroupKey is the key of a group.
func GroupKey(name string) contract.StateKey { return contract.StateKey(groupKeyPrefix + name) }

// MemberKey is the key of the membership of user in group. The main group of an
// account is not a membership.
func MemberKey(group, user string) contract.StateKey {
	return contract.StateKey(memberKeyPrefix + group + ":" + user)
}

// HomeKey is the key of the rights of a home folder, such as PrivateHome.
func HomeKey(user string) contract.StateKey { return contract.StateKey(homeKeyPrefix + user) }

// AccountSystem is what one operating system does with accounts and groups. The
// reading functions change nothing. No function takes or sets a password: an
// account that CreateAccount makes cannot sign in with one.
type AccountSystem interface {
	// Read lists the local accounts and groups, and the names of accounts that the
	// system has only a part of.
	Read(ctx context.Context, r HostReader) (accounts []contract.AccountEntry, groups []contract.GroupEntry, unfinished []string, err error)
	// Identity is what the system gives to one account only. An account that somebody
	// makes again under the same name has another one. "" means that the system has none.
	Identity(ctx context.Context, r HostReader, name string) (string, error)
	// Home is where a new account gets its home folder.
	Home(name string) string
	// Templates are the folders that a new home is copied from.
	Templates(r HostReader) ([]string, error)
	// Elsewhere are files that programs keep for an account outside its home, such
	// as its mail.
	Elsewhere(name string) []string
	// Numbers are the first and the last number for the account of a person.
	Numbers() (first, last int)
	// NumberFile keeps the highest number of an account that the kit removed.
	NumberFile() string
	// LetLook is what a person does so that the kit can look into every home folder.
	LetLook() string
	// CreateAccount deletes nothing when a step fails: the error names what stays. own is as
	// in DeleteAccount. identity is the Identity that it gave the account, or "" on a system
	// that gives none; it is set also with an error when the account is the one that it made.
	CreateAccount(ctx context.Context, r, own HostReader, name string, uid int) (identity string, err error)
	// MakeHome is the command that makes the home folder of an account in its usual
	// place, or nil when CreateAccount does that itself.
	MakeHome(name string) []string
	// DeleteAccount leaves the home folder alone. own runs a command as a child of this
	// program and not as a job of the transaction. Only the deletion itself uses it, on a
	// system that decides by the terminal of the person.
	DeleteAccount(ctx context.Context, r, own HostReader, name string, groups []string) error
	// Closed are folders of a home that the system closes to a terminal without the
	// access that LetLook names. Such a terminal cannot delete an account either.
	Closed() []string
	// MadeBySystem reports a name in a home that the system itself puts there when a
	// program runs as the account, and that no template has.
	MadeBySystem(name string, kind fs.FileMode) bool
	// SettingsOfSystem reports a settings file in a home in which each key and value is from
	// the system itself, although no template is the same. read returns a small file of the
	// home, and templates the file name of each template that has it.
	SettingsOfSystem(name string, read func(name string) ([]byte, error), templates func() ([][]byte, error)) (bool, error)
	// SignInIsOff reports that nobody can sign in with the account name: not with a password,
	// and not with a key for SSH where the system takes one all the same.
	SignInIsOff(ctx context.Context, r HostReader, name string) (bool, error)
	// TurnSignInOff begins with the command with which an administrator makes that so.
	TurnSignInOff(name string) string
	// RemoveByHand says how a person removes the account name without the kit. whole is
	// false when the system has only a part of it.
	RemoveByHand(name string, whole bool) string
	// KeptRunning reports a program that the system runs for an account that nobody uses.
	KeptRunning(program string) bool
	CreateGroup(ctx context.Context, r HostReader, name string) error
	DeleteGroup(ctx context.Context, r HostReader, name string) error
	AddMember(ctx context.Context, r HostReader, group, user string) error
	RemoveMember(ctx context.Context, r HostReader, group, user string) error
}

// Accounts is the provider of the local accounts, groups and memberships. Get one
// from linux.NewAccounts or darwin.NewAccounts.
//
// It never removes a file that the kit did not make. An account goes only when
// its home holds nothing but the unchanged files that every new home gets and those of
// AccountSystem.MadeBySystem. The account goes first. Only when the system no longer has
// it are the files removed, one by one, and the folder last. So a refused deletion leaves
// the home as it is, and an unknown file is never removed.
type Accounts struct {
	System AccountSystem
	// Host reads the machine. The commands of a change run inside the transaction.
	Host HostReader

	// left are sentences about homes that stayed after their account was gone.
	left []string
	// made holds the binding of each account that this provider made in this run. The home
	// folder and the groups of such an account are written only while it has that binding.
	made map[string]string
}

// Leftover is a provider that can leave something for a person after an undo.
type Leftover interface {
	// Left are whole sentences for that person.
	Left() []string
}

// Left names each home folder that stayed after its account was gone.
func (a *Accounts) Left() []string { return slices.Clone(a.left) }

var (
	_ contract.StateProvider = (*Accounts)(nil)
	_ Remover                = (*Accounts)(nil)
	_ Leftover               = (*Accounts)(nil)
)

// Name returns contract.ProviderAccounts.
func (*Accounts) Name() contract.StateProviderName { return contract.ProviderAccounts }

// accountsNow is one look at the machine.
type accountsNow struct {
	accounts   []contract.AccountEntry
	groups     []contract.GroupEntry
	unfinished []string
}

func (n accountsNow) user(name string) (contract.AccountEntry, bool) {
	i := slices.IndexFunc(n.accounts, func(a contract.AccountEntry) bool { return a.Name == name })
	if i < 0 {
		return contract.AccountEntry{}, false
	}
	return n.accounts[i], true
}

func (n accountsNow) group(name string) (contract.GroupEntry, bool) {
	i := slices.IndexFunc(n.groups, func(g contract.GroupEntry) bool { return g.Name == name })
	if i < 0 {
		return contract.GroupEntry{}, false
	}
	return n.groups[i], true
}

func (a *Accounts) now(ctx context.Context) (accountsNow, error) {
	var n accountsNow
	var err error
	if n.accounts, n.groups, n.unfinished, err = a.System.Read(ctx, a.Host); err != nil {
		return accountsNow{}, fmt.Errorf("read the accounts: %w", err)
	}
	return n, nil
}

// Account returns a local account with the groups that it is in. The main group is one
// of them here, because it gives the same rights as the others. The systems do not list
// the account in it, so Read and the baseline leave it out.
func (a *Accounts) Account(ctx context.Context, name string) (entry contract.AccountEntry, found bool, err error) {
	n, err := a.now(ctx)
	if err != nil {
		return contract.AccountEntry{}, false, err
	}
	if entry, found = n.user(name); !found {
		return entry, false, nil
	}
	entry.Groups = slices.Clone(entry.Groups)
	for _, g := range n.groups {
		if g.GID == entry.GID && !slices.Contains(entry.Groups, g.Name) {
			entry.Groups = append(entry.Groups, g.Name)
		}
	}
	return entry, true, nil
}

// Group returns a local group with its members.
func (a *Accounts) Group(ctx context.Context, name string) (entry contract.GroupEntry, found bool, err error) {
	n, err := a.now(ctx)
	if err != nil {
		return contract.GroupEntry{}, false, err
	}
	entry, found = n.group(name)
	return entry, found, nil
}

// groupAsker is a system where a group can hold other groups, so the members that it
// lists are not all. It then answers itself whether user is in group. known is false when
// it gives no clear answer.
type groupAsker interface {
	InGroup(ctx context.Context, r HostReader, group, user string) (in, known bool)
}

// InGroup reports whether the local account user is in group, also through its main group
// or through a group inside of another. known is false when the system does not say.
func (a *Accounts) InGroup(ctx context.Context, group, user string) (in, known bool, err error) {
	if asker, ok := a.System.(groupAsker); ok {
		in, known = asker.InGroup(ctx, a.Host, group, user)
		return in, known, nil
	}
	entry, found, err := a.Account(ctx, user)
	return found && slices.Contains(entry.Groups, group), found, err
}

// Members are the local accounts that are in group in effect, in the order of the alphabet:
// those that it lists and that are there now, those whose main group it is, and on a system
// where a group can hold other groups, those that the system says are in it. A listed name
// without a login does not count; ListedWithoutLogin names it. known is false when the system
// does not say it for one of the accounts, so that the list can be short. found is false
// without the group.
func (a *Accounts) Members(ctx context.Context, group string) (members []string, found, known bool, err error) {
	n, err := a.now(ctx)
	if err != nil {
		return nil, false, false, err
	}
	g, found := n.group(group)
	if !found {
		return nil, false, true, nil
	}
	members = slices.DeleteFunc(slices.Clone(g.Members), func(name string) bool {
		_, there := n.user(name)
		return !there
	})
	known = true
	asker, nested := a.System.(groupAsker)
	for _, account := range n.accounts {
		switch {
		case slices.Contains(members, account.Name):
		case account.GID == g.GID:
			members = append(members, account.Name)
		case nested:
			in, sure := asker.InGroup(ctx, a.Host, group, account.Name)
			if !sure {
				known = false
			} else if in {
				members = append(members, account.Name)
			}
		}
	}
	slices.Sort(members)
	return members, true, known, nil
}

// ListedWithoutLogin are the names that the list of group holds while no login has that name
// now, such as one that somebody deleted. A new login with the name would be in the group at
// once. It is empty without the group.
func (a *Accounts) ListedWithoutLogin(ctx context.Context, group string) ([]string, error) {
	n, err := a.now(ctx)
	if err != nil {
		return nil, err
	}
	g, _ := n.group(group)
	var out []string
	for _, name := range g.Members {
		if _, there := n.user(name); !there {
			out = append(out, name)
		}
	}
	return out, nil
}

// SameNumber are the other local logins that carry the number of the login name, in the order
// of the alphabet, with that number. Each of them owns the files of the others, also their home
// folders. It is empty without the login.
func (a *Accounts) SameNumber(ctx context.Context, name string) (uid int, others []string, err error) {
	n, err := a.now(ctx)
	if err != nil {
		return 0, nil, err
	}
	me, found := n.user(name)
	if !found {
		return 0, nil, nil
	}
	for _, account := range n.accounts {
		if account.Name != name && account.UID == me.UID {
			others = append(others, account.Name)
		}
	}
	slices.Sort(others)
	return me.UID, others, nil
}

// Names are the local accounts, in the order of the alphabet.
func (a *Accounts) Names(ctx context.Context) ([]string, error) {
	n, err := a.now(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(n.accounts))
	for _, account := range n.accounts {
		names = append(names, account.Name)
	}
	slices.Sort(names)
	return names, nil
}

// accountKey is a key in its parts. user is empty for a group, and group for an
// account.
type accountKey struct{ prefix, group, user string }

func parseAccountKey(key contract.StateKey) (accountKey, error) {
	text := string(key)
	bad := fmt.Errorf("%w: %q", ErrStateKeyNotFound, key)
	for _, prefix := range []string{userKeyPrefix, groupKeyPrefix, memberKeyPrefix, homeKeyPrefix} {
		rest, ok := strings.CutPrefix(text, prefix)
		if !ok {
			continue
		}
		k := accountKey{prefix: prefix, user: rest}
		names := []string{rest}
		switch prefix {
		case groupKeyPrefix:
			k.group, k.user = rest, ""
		case memberKeyPrefix:
			if k.group, k.user, ok = strings.Cut(rest, ":"); !ok {
				return accountKey{}, bad
			}
			names = []string{k.group, k.user}
		}
		for _, name := range names {
			if !knownAccountName.MatchString(name) {
				return accountKey{}, bad
			}
		}
		return k, nil
	}
	return accountKey{}, bad
}

// IsAccountKey reports whether key is one of this provider.
func IsAccountKey(key contract.StateKey) bool {
	_, err := parseAccountKey(key)
	return err == nil
}

// Read returns AccountPresent for what is there, or the rights of a home folder.
func (a *Accounts) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	k, err := parseAccountKey(key)
	if err != nil {
		return contract.State{}, err
	}
	n, err := a.now(ctx)
	if err != nil {
		return contract.State{}, err
	}
	value, err := a.value(ctx, k, n)
	if err != nil {
		return contract.State{}, err
	}
	if value == "" {
		return contract.State{}, fmt.Errorf("%s: %w", key, ErrStateNotSet)
	}
	return contract.State{Value: value}, nil
}

// value is "" for what is not there. It is ErrAccountStays for an account whose removal was
// cut off, when nobody can say any more what of it is from the kit.
func (a *Accounts) value(ctx context.Context, k accountKey, n accountsNow) (string, error) {
	there := false
	switch k.prefix {
	case userKeyPrefix:
		cut, err := a.cutOff(ctx, k.user, n)
		if err != nil {
			return "", err
		}
		if cut.taken != "" {
			return "", fmt.Errorf("%w: %s", ErrAccountStays, cut.taken)
		}
		if slices.Contains(n.unfinished, k.user) {
			return accountUnfinished, nil
		}
		// While its home is still to go, the undo is not finished.
		_, there = n.user(k.user)
		there = there || cut.homeOnly
	case groupKeyPrefix:
		_, there = n.group(k.group)
	case memberKeyPrefix:
		g, _ := n.group(k.group)
		there = slices.Contains(g.Members, k.user)
	case homeKeyPrefix:
		return a.homeMode(k.user, n)
	}
	if there {
		return AccountPresent, nil
	}
	return "", nil
}

func (a *Accounts) homeMode(user string, n accountsNow) (string, error) {
	account, ok := n.user(user)
	if !ok || account.Home == "" {
		return "", nil
	}
	dir, err := a.openHome(account.Home)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat()
	if err != nil {
		return "", fmt.Errorf("read the home of %s: %w", user, err)
	}
	return rightsText(info.Mode()), nil
}

// specialRights are the bits above the nine of the owner, the group and others.
func specialRights() map[fs.FileMode]uint32 {
	return map[fs.FileMode]uint32{fs.ModeSetuid: 0o4000, fs.ModeSetgid: 0o2000, fs.ModeSticky: 0o1000}
}

// rightsText writes rights as chmod does, such as 0750.
func rightsText(mode fs.FileMode) string {
	bits := uint32(mode.Perm())
	for flag, bit := range specialRights() {
		if mode&flag != 0 {
			bits |= bit
		}
	}
	return fmt.Sprintf("%04o", bits)
}

func parseRights(text string) (fs.FileMode, error) {
	bits, err := strconv.ParseUint(text, 8, 12)
	if err != nil || len(text) != len(PrivateHome) {
		return 0, fmt.Errorf("%w: the rights of a home are four digits, such as %s", ErrInvalidStateValue, PrivateHome)
	}
	mode := fs.FileMode(bits) & fs.ModePerm
	for flag, bit := range specialRights() {
		if uint32(bits)&bit != 0 {
			mode |= flag
		}
	}
	return mode, nil
}

func (a *Accounts) openHome(home string) (*os.File, error) {
	dir, err := OpenDirNoFollow(filepath.Clean(a.Host.Path(home)))
	if err != nil {
		return nil, fmt.Errorf("open the home folder %s: %w", home, err)
	}
	return dir, nil
}

// changing is the reader for the commands of a change. They run inside the
// transaction, so nothing of them outlives a run that was cut off.
func (a *Accounts) changing(ctx context.Context) HostReader {
	r := a.Host
	if inside := CommandRunnerFromContext(ctx); inside != nil {
		r.Runner = inside
	}
	return r
}

// Write makes what is not there, or sets the rights of a home folder.
func (a *Accounts) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	k, err := parseAccountKey(key)
	if err != nil {
		return err
	}
	if k.prefix == homeKeyPrefix {
		return a.setHomeMode(ctx, k.user, want.Value)
	}
	if want.Value != AccountPresent {
		return fmt.Errorf("%w: %s is %s or has no value", ErrInvalidStateValue, key, AccountPresent)
	}
	n, err := a.now(ctx)
	if err != nil {
		return err
	}
	if v, err := a.value(ctx, k, n); err != nil || v == AccountPresent {
		return err
	}
	r := a.changing(ctx)
	switch k.prefix {
	case userKeyPrefix:
		err = a.create(ctx, r, k.user, n)
	case groupKeyPrefix:
		if !newAccountName.MatchString(k.group) {
			return fmt.Errorf("%w: %q", ErrAccountName, k.group)
		}
		err = a.System.CreateGroup(ctx, r, k.group)
	case memberKeyPrefix:
		err = a.stillMade(ctx, k.user, "adds it to the group "+k.group, false)
		if err == nil {
			err = a.System.AddMember(ctx, r, k.group, k.user)
		}
		if err == nil {
			err = a.stillMade(ctx, k.user, "added it to the group "+k.group, true)
		}
	}
	if err != nil {
		return fmt.Errorf("make %s: %w", key, err)
	}
	return a.confirm(ctx, key, AccountPresent)
}

// confirm reads a key after a change. Some of the tools end without an error when
// they did nothing.
func (a *Accounts) confirm(ctx context.Context, key contract.StateKey, want string) error {
	st, err := a.Read(ctx, key)
	if err != nil && !errors.Is(err, ErrStateNotSet) {
		return err
	}
	if st.Value != want {
		return fmt.Errorf("%w: %s did not change", ErrProviderCommandFailed, key)
	}
	return nil
}

func (a *Accounts) create(ctx context.Context, r HostReader, name string, n accountsNow) error {
	if !newAccountName.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrAccountName, name)
	}
	home := a.System.Home(name)
	// What is left of an unfinished account can have its home already.
	_, err := os.Lstat(a.Host.Path(home))
	if err == nil && !slices.Contains(n.unfinished, name) {
		return fmt.Errorf("%w: %s", ErrHomeInTheWay, home)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("look at %s: %w", home, err)
	}
	uid, err := a.freeNumber(n)
	if err != nil {
		return err
	}
	// The name is looked at again directly before the account is made. useradd and the call on
	// a Mac also refuse a name that is there.
	again, err := a.now(ctx)
	if err != nil {
		return err
	}
	if _, taken := again.user(name); taken || slices.Contains(again.unfinished, name) != slices.Contains(n.unfinished, name) {
		return fmt.Errorf("%w: %s appeared while wskit prepared it, so wskit sets nothing", ErrAccountTaken, name)
	}
	id, err := a.System.CreateAccount(ctx, r, a.Host, name, uid)
	if err != nil {
		return err //nolint:wrapcheck // Write adds the key
	}
	// Before anything else is set: the account must have the number that wskit gave it.
	made, err := a.now(ctx)
	if err != nil {
		return err
	}
	if account, found := made.user(name); !found || account.UID != uid {
		return fmt.Errorf("%w: wskit gave %s the number %d, and the system does not show that number for it. "+
			"So wskit sets nothing more and does not touch the account", ErrAccountTaken, name, uid)
	}
	bound, err := a.binding(ctx, name)
	if err != nil {
		return err
	}
	if id != "" && !strings.HasPrefix(bound, id+" ") {
		return fmt.Errorf("%w: %s no longer has the identity that wskit gave it, so wskit sets nothing more", ErrAccountTaken, name)
	}
	if a.made == nil {
		a.made = map[string]string{}
	}
	a.made[name] = bound
	err = a.makeHome(ctx, r, name)
	if err == nil {
		err = a.stillMade(ctx, name, "made its home folder", true)
	}
	if errors.Is(err, ErrAccountTaken) {
		return err
	}
	if err != nil {
		seen := "Its home folder " + home + " is there, as wskit saw it afterwards."
		if _, statErr := os.Lstat(a.Host.Path(home)); errors.Is(statErr, fs.ErrNotExist) {
			seen = "Its home folder " + home + " is not there, as wskit saw it afterwards."
		} else if statErr != nil {
			seen = "Afterwards, wskit could not look at its home folder " + home + ": " + statErr.Error() + "."
		}
		return fmt.Errorf("%w. The account %s stays, and wskit does not remove it. %s %s",
			err, name, seen, a.System.RemoveByHand(name, true))
	}
	return a.setHomeMode(ctx, name, PrivateHome)
}

// binding tells the account name apart from another account with the same name: its Identity
// and its number, or, on a system without an Identity, its number and the identity of its home
// folder. "" means that there is no account name.
func (a *Accounts) binding(ctx context.Context, name string) (string, error) {
	n, err := a.now(ctx)
	if err != nil {
		return "", err
	}
	account, found := n.user(name)
	if !found {
		return "", nil
	}
	id, err := a.System.Identity(ctx, a.Host, name)
	if err != nil {
		return "", fmt.Errorf("ask which account %s is: %w", name, err)
	}
	if id != "" {
		return id + " " + strconv.Itoa(account.UID), nil
	}
	home := "-"
	if info, err := os.Lstat(a.Host.Path(account.Home)); err == nil && account.Home != "" {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			home = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
		}
	}
	return strconv.Itoa(account.UID) + " " + home, nil
}

// Made returns the binding of each account that this provider made in this run, by its name.
// A provider of a later run has none.
func (a *Accounts) Made() map[string]string { return maps.Clone(a.made) }

// stillMade reports ErrAccountTaken when name no longer has the binding of the account that
// wskit made in this run. step says what wskit does, or with done what it did just before. An
// account that wskit did not make in this run has nothing to compare with.
func (a *Accounts) stillMade(ctx context.Context, name, step string, done bool) error {
	want, ok := a.made[name]
	if !ok {
		return nil
	}
	now, err := a.binding(ctx, name)
	if err != nil {
		return err
	}
	if now == want {
		return nil
	}
	when := "Before wskit " + step
	if done {
		when = "After wskit " + step
	}
	return fmt.Errorf("%w: %s, the account %s is no longer the one that wskit made in this run. wskit writes nothing more",
		ErrAccountTaken, when, name)
}

// makeHome makes the home folder of an account, on a system that has a command for it.
func (a *Accounts) makeHome(ctx context.Context, r HostReader, name string) error {
	argv := a.System.MakeHome(name)
	if argv == nil {
		return nil
	}
	if _, err := r.Tool(ctx, argv...); err != nil {
		return fmt.Errorf("make the home folder of %s: %w", name, err)
	}
	return nil
}

// homeMissing says why the kit does not make the missing home folder of an account, or "".
// It makes one only in the usual place: another place can be a disk that is not there now.
func (a *Accounts) homeMissing(account contract.AccountEntry) string {
	if a.System.MakeHome(account.Name) != nil && account.Home == a.System.Home(account.Name) {
		return ""
	}
	return fmt.Sprintf("The home folder %[1]s of %[2]s is not there, and wskit does not make it. If it is on another disk, connect that disk first. "+
		"Otherwise make a folder there that belongs to %[2]s", account.Home, account.Name)
}

// freeNumber is the number after the highest one that a person has, or had until the kit
// removed the account. A file or a program that is left of a removed account has only
// its number, so with the same number it would belong to the new account.
func (a *Accounts) freeNumber(n accountsNow) (int, error) {
	first, last := a.System.Numbers()
	uid, err := a.removedNumber()
	if err != nil {
		return 0, err
	}
	uid = max(uid, first-1)
	for _, account := range n.accounts {
		if account.UID <= last {
			uid = max(uid, account.UID)
		}
	}
	if uid++; uid > last {
		return 0, fmt.Errorf("%w: no free number for an account", ErrProviderCommandFailed)
	}
	return uid, nil
}

// removedNumber is the highest number of an account that the kit removed, or 0.
func (a *Accounts) removedNumber() (int, error) {
	name := a.System.NumberFile()
	text, err := a.Host.Text(name)
	if err != nil || text == "" {
		return 0, err
	}
	uid, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil {
		return 0, fmt.Errorf("%s must hold the highest number of an account that wskit removed: %w", name, err)
	}
	return uid, nil
}

// keepNumber remembers the number of an account before the kit removes it. The file
// stays after an undo.
func (a *Accounts) keepNumber(uid int) error {
	first, last := a.System.Numbers()
	kept, err := a.removedNumber()
	if err != nil || uid < first || uid > last || uid <= kept {
		return err
	}
	if err := a.remember(a.System.NumberFile(), strconv.Itoa(uid)+"\n"); err != nil {
		return fmt.Errorf("remember the number %d: %w", uid, err)
	}
	return nil
}

// remember writes a small file of the kit. It gets its name at the end, so there is never
// half a file.
func (a *Accounts) remember(file, text string) error {
	name := a.Host.Path(file)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil { //nolint:gosec // like the other folders of the kit there
		return err //nolint:wrapcheck // the caller says what it remembers
	}
	if err := CheckTrustedAncestors(filepath.Dir(name)); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(name), ".number-")
	if err != nil {
		return err //nolint:wrapcheck // as above
	}
	_, err = f.WriteString(text)
	// The check of the part also runs without an administrator.
	if err = errors.Join(err, f.Chmod(0o644), f.Sync(), f.Close()); err == nil {
		err = os.Rename(f.Name(), name)
	}
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

// goingFile says that the account name is being removed. It is there from before the
// deletion until its home is done, so an undo that was cut off in between is found and
// finished.
func (a *Accounts) goingFile(name string) string {
	return path.Join(path.Dir(a.System.NumberFile()), "removing-"+name)
}

// noIdentity stands in goingFile when the system gives an account none.
const noIdentity = "-"

// cutRemoval is what is left of a removal that was cut off. With neither homeOnly nor
// taken, there is none, or the account itself is still there and its removal can begin
// again.
type cutRemoval struct {
	account contract.AccountEntry
	// homeOnly: the account is gone, and nobody else has its name, number or home.
	homeOnly bool
	// taken says in whole sentences why nobody can tell what of it is from the kit, and
	// what a person does then.
	taken string
}

// cutOff reads goingFile. An account with the same name counts as the one of the kit only
// when it has the same identity. Name, number and home are not enough, because the
// system gives all of them to a new account again.
func (a *Accounts) cutOff(ctx context.Context, name string, n accountsNow) (cutRemoval, error) {
	file := a.goingFile(name)
	text, err := a.Host.Text(file)
	if err != nil || text == "" {
		return cutRemoval{}, err //nolint:wrapcheck // it names the file
	}
	parts := strings.SplitN(strings.TrimSuffix(text, "\n"), " ", 3)
	if len(parts) != 3 || !filepath.IsAbs(parts[2]) {
		return cutRemoval{}, fmt.Errorf("%w: %s does not name the home of a removed account", ErrInvalidStateValue, file)
	}
	uid, err := strconv.Atoi(parts[0])
	if err != nil {
		return cutRemoval{}, fmt.Errorf("%w: %s has no number of an account: %w", ErrInvalidStateValue, file, err)
	}
	out := cutRemoval{account: contract.AccountEntry{Name: name, UID: uid, Home: parts[2]}}
	begin := "wskit was interrupted while it removed the account " + name + ". Now "
	if _, there := n.user(name); there || slices.Contains(n.unfinished, name) {
		identity, err := a.identity(ctx, name)
		if err != nil {
			return cutRemoval{}, err
		}
		if identity == noIdentity || identity != parts[1] {
			out.taken = begin + "there is an account with this name, and wskit cannot tell that it is the one that it made. So it changes nothing. " +
				"If this account can go, delete the file " + file + ". If it must stay, put a file of your own into its home first, and then delete " + file +
				". Then run the same command again."
		}
		return out, nil
	}
	if other := a.sharer(out.account, n); other != "" {
		out.taken = begin + other + ". So it changes nothing. Look into the home folder " + out.account.Home +
			", and remove it yourself if nobody needs it. Then delete the file " + file + " and run the same command again."
		return out, nil
	}
	out.homeOnly = true
	return out, nil
}

// identity is what goingFile says about the account name.
func (a *Accounts) identity(ctx context.Context, name string) (string, error) {
	id, err := a.System.Identity(ctx, a.Host, name)
	if err != nil {
		return "", fmt.Errorf("ask which account %s is: %w", name, err)
	}
	return cmp.Or(id, noIdentity), nil
}

// sharer says which other account has the number or the home of account, or "".
func (a *Accounts) sharer(account contract.AccountEntry, n accountsNow) string {
	for _, e := range n.accounts {
		switch {
		case e.Name == account.Name:
		case account.UID >= 0 && e.UID == account.UID:
			return "the account " + e.Name + " has its number"
		case a.sameFolder(e.Home, account.Home):
			return "the account " + e.Name + " has its home"
		}
	}
	return ""
}

// sameFolder compares two folders and not only their names: a link or, on a Mac, a name
// in other letters can lead to the same one.
func (a *Accounts) sameFolder(one, other string) bool {
	if one == "" || other == "" {
		return false
	}
	if path.Clean(one) == path.Clean(other) {
		return true
	}
	first, err := os.Stat(a.Host.Path(one))
	if err != nil {
		return false
	}
	second, err := os.Stat(a.Host.Path(other))
	return err == nil && os.SameFile(first, second)
}

func (a *Accounts) setHomeMode(ctx context.Context, user, value string) error {
	mode, err := parseRights(value)
	if err != nil {
		return err
	}
	n, err := a.now(ctx)
	if err != nil {
		return err
	}
	account, found := n.user(user)
	if !found || account.Home == "" {
		return fmt.Errorf("%w: %s has no home folder", ErrInvalidStateValue, user)
	}
	dir, err := a.openHome(account.Home)
	// A run that was cut off, or somebody else, can have left an account without a home.
	if errors.Is(err, fs.ErrNotExist) && value == PrivateHome {
		if trouble := a.homeMissing(account); trouble != "" {
			return fmt.Errorf("%w: %s", ErrHomeOwner, trouble)
		}
		if err := a.makeHome(ctx, a.changing(ctx), user); err != nil {
			return err
		}
		dir, err = a.openHome(account.Home)
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	// Only for closing: an undo must always be able to open a home again.
	if value == PrivateHome {
		trouble, err := a.notOwned(dir, account, n)
		if err != nil {
			return err
		}
		if trouble != "" {
			return fmt.Errorf("%w: %s", ErrHomeOwner, trouble)
		}
	}
	if err := a.stillMade(ctx, user, "sets the rights of the home folder "+account.Home, false); err != nil {
		return err
	}
	if err := dir.Chmod(mode); err != nil {
		return fmt.Errorf("set the rights of %s: %w", account.Home, err)
	}
	return a.stillMade(ctx, user, "set the rights of the home folder "+account.Home, true)
}

// HomeTrouble says for a preview why the home folder of an account cannot be closed to
// others. "" means that it can.
func (a *Accounts) HomeTrouble(ctx context.Context, user string) (string, error) {
	n, err := a.now(ctx)
	if err != nil {
		return "", err
	}
	account, found := n.user(user)
	switch {
	case !found:
		return "", nil
	case account.Home == "":
		return "The account " + user + " names no home folder. Give it one first", nil
	}
	dir, err := a.openHome(account.Home)
	if errors.Is(err, fs.ErrNotExist) {
		return a.homeMissing(account), nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = dir.Close() }()
	trouble, err := a.notOwned(dir, account, n)
	if err != nil || trouble != "" {
		return trouble, err
	}
	return a.letsOthersIn(ctx, account), nil
}

// accessLister is a system on which a folder can have an access list beside its rights, as
// on a Mac. An entry there can let another login in although the rights are 0700. It names the
// entries that it does not accept.
type accessLister interface {
	OthersAllowed(ctx context.Context, r HostReader, folder, user string) (entries []string, known bool)
}

// letsOthersIn says why the access list of the home folder of account lets somebody else in,
// or that the system does not show it. "" means that it lets nobody else in.
func (a *Accounts) letsOthersIn(ctx context.Context, account contract.AccountEntry) string {
	lister, ok := a.System.(accessLister)
	if !ok {
		return ""
	}
	entries, known := lister.OthersAllowed(ctx, a.Host, account.Home, account.Name)
	switch {
	case !known:
		return "The system does not show the access list of the home folder " + account.Home + " of " + account.Name +
			", so wskit cannot tell who else may open it. An administrator looks at it, as docs/accounts.md says"
	case len(entries) > 0:
		return "The home folder " + account.Home + " of " + account.Name + " has an access list with entries that wskit does not accept: " + strings.Join(entries, "; ") +
			". Only an empty list, or the one entry group:everyone deny delete alone, passes. An administrator takes these entries out, as docs/accounts.md says"
	}
	return ""
}

// HomeWithoutAccount says for a preview whether a folder stands where the system puts the home
// of a new account user, while there is no account user. Such a folder belongs to nobody that
// has the name, and it can hold the files of a person. "" means that no folder is there.
func (a *Accounts) HomeWithoutAccount(ctx context.Context, user string) (string, error) {
	n, err := a.now(ctx)
	if err != nil {
		return "", err
	}
	if _, found := n.user(user); found {
		return "", nil
	}
	home := a.System.Home(user)
	info, err := os.Lstat(a.Host.Path(home))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("look at %s: %w", home, err)
	}
	uid, err := a.Host.OwnerOf(home, info)
	if err != nil {
		return "", err //nolint:wrapcheck // it names the folder
	}
	owner := "the number " + strconv.Itoa(uid) + ", which no account has"
	if i := slices.IndexFunc(n.accounts, func(e contract.AccountEntry) bool { return e.UID == uid }); i >= 0 {
		owner = "the account " + n.accounts[i].Name
	}
	return fmt.Sprintf("There is no account %[1]s, but the folder %[2]s is there, where its home folder would be, and it belongs to %[3]s. "+
		"Look first whose home folder it is. Use it again or remove it only after you checked its owner number and what is in it, as docs/accounts.md says",
		user, home, owner), nil
}

// notOwned looks whether dir, the home folder of account, belongs to it. It can also be a
// folder of the system. With the rights 0700 only the owner of the folder gets in.
func (a *Accounts) notOwned(dir *os.File, account contract.AccountEntry, n accountsNow) (string, error) {
	info, err := dir.Stat()
	if err != nil {
		return "", fmt.Errorf("read the home of %s: %w", account.Name, err)
	}
	uid, err := a.Host.OwnerOf(account.Home, info)
	if err != nil || uid == account.UID {
		return "", err //nolint:wrapcheck // it names the folder
	}
	owner := "the number " + strconv.Itoa(uid)
	if i := slices.IndexFunc(n.accounts, func(e contract.AccountEntry) bool { return e.UID == uid }); i >= 0 {
		owner = n.accounts[i].Name
	}
	return fmt.Sprintf("The home folder %[1]s of %[2]s belongs to %[3]s and not to %[2]s. With the rights %[4]s, %[2]s could not open it any more. "+
		"Give %[2]s a home folder of its own first", account.Home, account.Name, owner, PrivateHome), nil
}

// Unset removes an account, a group or a membership. It refuses what CanGo does
// not allow.
func (a *Accounts) Unset(ctx context.Context, key contract.StateKey) error {
	k, err := parseAccountKey(key)
	if err != nil {
		return err
	}
	n, err := a.now(ctx)
	if err != nil {
		return err
	}
	if v, err := a.value(ctx, k, n); err != nil || v == "" {
		return err
	}
	stays, first, err := a.canGo(ctx, k, n, nil)
	switch {
	case err != nil:
		return err
	case strings.HasPrefix(first, notSeenBegin):
		return fmt.Errorf("%w: %s", ErrHomeNotSeen, first)
	case strings.HasPrefix(first, noDeleteBegin):
		return fmt.Errorf("%w: %s", ErrAccountRefused, first)
	case first != "":
		return fmt.Errorf("%w: %s", ErrAccountInUse, first)
	case stays != "":
		return fmt.Errorf("%w: %s", ErrAccountStays, stays)
	}
	r := a.changing(ctx)
	switch k.prefix {
	case userKeyPrefix:
		err = a.remove(ctx, r, k.user, n)
	case groupKeyPrefix:
		err = a.System.DeleteGroup(ctx, r, k.group)
	case memberKeyPrefix:
		err = a.System.RemoveMember(ctx, r, k.group, k.user)
	case homeKeyPrefix:
		// Rights had no value only when the kit made the folder of an account without one.
		account, _ := n.user(k.user)
		err = a.emptyHome(ctx, account.Home)
	}
	if err != nil {
		return fmt.Errorf("remove %s: %w", key, err)
	}
	return a.confirm(ctx, key, "")
}

// CanGo says for the preview of an undo whether key can be removed. stays is the
// reason why it is left as it is. first is what a person must do before the undo.
// going are the other keys that the same undo removes: a member that goes too
// does not hold a group.
func (a *Accounts) CanGo(ctx context.Context, key contract.StateKey, going []contract.StateKey) (stays, first string, err error) {
	k, err := parseAccountKey(key)
	if err != nil {
		return "", "", err
	}
	n, err := a.now(ctx)
	if err != nil {
		return "", "", err
	}
	return a.canGo(ctx, k, n, going)
}

func (a *Accounts) canGo(ctx context.Context, k accountKey, n accountsNow, going []contract.StateKey) (stays, first string, err error) {
	switch k.prefix {
	case groupKeyPrefix:
		return groupHeld(k.group, n, going), "", nil
	case userKeyPrefix:
		cut, err := a.cutOff(ctx, k.user, n)
		if err != nil || cut.taken != "" {
			return cut.taken, "", err
		}
		account, ok := n.user(k.user)
		if !ok {
			return "", "", nil // only a part of it is there
		}
		return a.accountHeld(ctx, account, n)
	case homeKeyPrefix:
		account, ok := n.user(k.user)
		if !ok || account.Home == "" {
			return "", "", nil
		}
		foreign, unseen, err := a.foreign(account.Home)
		if err != nil {
			return "", "", err
		}
		if foreign != "" {
			return fmt.Sprintf("The home folder %s of %s stays, because it holds files that wskit did not make, such as %s.", account.Home, account.Name, foreign), "", nil
		}
		first, err := a.beforeItGoes(ctx, account, unseen)
		return "", first, err
	default:
		return "", "", nil
	}
}

// These begin the step of a person about a home that the kit cannot look through, and
// about a terminal that cannot delete an account.
const (
	notSeenBegin  = "The system does not let wskit look at "
	noDeleteBegin = "The system does not let wskit delete an account from here. "
)

// beforeItGoes is what a person does before the home of account can go, or "". unseen
// are the names in it that the system does not let the kit look at.
func (a *Accounts) beforeItGoes(ctx context.Context, account contract.AccountEntry, unseen []string) (string, error) {
	out, err := a.signOutFirst(ctx, account)
	if err != nil || len(unseen) == 0 {
		return out, err
	}
	what := unseen[0]
	if more := len(unseen) - 1; more > 0 {
		what += " and " + strconv.Itoa(more) + " more"
	}
	text := notSeenBegin + what + " in " + account.Home + ". Files of a person can be there, so wskit removes nothing. " +
		a.System.LetLook() + " Then run the same command again."
	return strings.TrimSpace(text + " " + out), nil
}

// signOutFirst is what a person does while programs of the account run, or "".
func (a *Accounts) signOutFirst(ctx context.Context, account contract.AccountEntry) (string, error) {
	inUse, err := a.inUse(ctx, account.UID)
	if err != nil || !inUse {
		return "", err
	}
	return fmt.Sprintf("Sign %s out and stop its programs. Then run the same command again.", account.Name), nil
}

func groupHeld(name string, n accountsNow, going []contract.StateKey) string {
	group, _ := n.group(name)
	for _, m := range group.Members {
		if !slices.Contains(going, MemberKey(name, m)) && !slices.Contains(going, UserKey(m)) {
			return fmt.Sprintf("The group %s stays, because %s is in it.", name, m)
		}
	}
	for _, account := range n.accounts {
		if account.GID == group.GID && !slices.Contains(going, UserKey(account.Name)) {
			return fmt.Sprintf("The group %s stays, because it is the main group of %s.", name, account.Name)
		}
	}
	return ""
}

func (a *Accounts) accountHeld(ctx context.Context, account contract.AccountEntry, n accountsNow) (stays, first string, err error) {
	because, err := a.elsewhere(account, n)
	if err != nil {
		return "", "", err
	}
	var unseen []string
	if because == "" && account.Home != "" {
		var foreign string
		if foreign, unseen, err = a.foreign(account.Home); err != nil {
			return "", "", err
		}
		if foreign != "" {
			because = "its home holds files that wskit did not make, such as " + foreign
		}
	}
	if because != "" {
		return fmt.Sprintf("The account %s and its home %s stay, because %s.", account.Name, account.Home, because), "", nil
	}
	// Only an account that goes must not be in use, and be looked through.
	first, err = a.beforeItGoes(ctx, account, unseen)
	if err != nil || len(unseen) > 0 {
		return "", first, err
	}
	closed, err := a.closed(n)
	if err != nil || closed == "" {
		return "", first, err
	}
	text := noDeleteBegin + "It also keeps " + closed + " closed. wskit removes nothing. " +
		a.System.LetLook() + " Then run the same command again."
	return "", strings.TrimSpace(text + " " + first), nil
}

// closed returns a folder of a home that the system closes to this terminal, or "". To
// open such a folder changes nothing. The system answers by the same access as for the
// deletion of an account, so the answer is known before the first step.
func (a *Accounts) closed(n accountsNow) (string, error) {
	for _, account := range n.accounts {
		if account.Home == "" || account.Home != a.System.Home(account.Name) {
			continue
		}
		root, err := a.openRoot(account.Home)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrPathLink) {
			continue
		}
		if err != nil {
			return "", err
		}
		for _, name := range a.System.Closed() {
			dir, err := root.Open(name)
			if err == nil {
				_, err = dir.ReadDir(1)
				_ = dir.Close()
			}
			if errors.Is(err, fs.ErrPermission) {
				_ = root.Close()
				return path.Join(account.Home, name), nil
			}
		}
		_ = root.Close()
	}
	return "", nil
}

// inUse looks for a program of the account that a person or an agent started.
func (a *Accounts) inUse(ctx context.Context, uid int) (bool, error) {
	out, err := a.Host.Tool(ctx, psTool, "-A", "-o", "uid=", "-o", "comm=")
	if err != nil {
		return false, fmt.Errorf("look for running programs: %w", err)
	}
	for line := range strings.Lines(out) {
		number, program, _ := strings.Cut(strings.TrimSpace(line), " ")
		if number == strconv.Itoa(uid) && !a.System.KeptRunning(strings.TrimSpace(program)) {
			return true, nil
		}
	}
	return false, nil
}

// openRoot opens a home for reading and removing. Nothing below it leads out of
// it, also when its owner puts a link there in the meantime.
func (a *Accounts) openRoot(home string) (*os.Root, error) {
	dir, err := a.openHome(home)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	root, err := os.OpenRoot(a.Host.Path(home))
	if err != nil {
		return nil, fmt.Errorf("open the home folder %s: %w", home, err)
	}
	opened, err := root.Stat(".")
	checked, checkedErr := dir.Stat()
	if err := errors.Join(err, checkedErr); err != nil || !os.SameFile(opened, checked) {
		_ = root.Close()
		return nil, errors.Join(fmt.Errorf("%w: %s changed", ErrPathLink, home), err)
	}
	return root, nil
}

// foreign returns the first name below home that a new home does not have, or that
// differs from it, and how many more there are. A folder counts as one, with all that is
// in it. "" means that everything is from the template or the system, or that there is no
// home. unseen are the names that the system does not let the kit look at:
// macOS keeps Desktop, Documents and others also from an administrator. What is
// in them is not known, so found can be "" although files of a person are there.
func (a *Accounts) foreign(home string) (found string, unseen []string, err error) {
	root, err := a.openRoot(home)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil, nil
	case errors.Is(err, ErrPathLink):
		return home, nil, nil
	case err != nil:
		return "", nil, err
	}
	defer func() { _ = root.Close() }()
	templates, err := a.System.Templates(a.Host)
	if err != nil {
		return "", nil, fmt.Errorf("find the files of a new home: %w", err)
	}
	more := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		same := false
		if err == nil {
			same, err = a.ofNewHome(root, home, name, d, templates)
		}
		switch {
		case errors.Is(err, fs.ErrPermission):
			unseen = append(unseen, name)
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		case err != nil || same:
			return err
		case name == ".":
			found = home
			return fs.SkipAll
		case found == "":
			found = name
		default:
			more++
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return "", nil, fmt.Errorf("look through %s: %w", home, err)
	}
	if more > 0 {
		found += " and " + strconv.Itoa(more) + " more"
	}
	return found, unseen, nil
}

// fromTemplate reports whether name is as in one of the templates.
func (a *Accounts) fromTemplate(root *os.Root, name string, d fs.DirEntry, templates []string) (bool, error) {
	for _, template := range templates {
		origin := filepath.Join(a.Host.Path(template), filepath.FromSlash(name))
		info, err := os.Lstat(origin)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("look at %s: %w", origin, err)
		}
		if info.Mode().Type() != d.Type() {
			continue
		}
		switch {
		case info.IsDir():
			return true, nil
		case info.Mode()&fs.ModeSymlink != 0:
			want, wantErr := os.Readlink(origin)
			got, gotErr := root.Readlink(name)
			if err := errors.Join(wantErr, gotErr); err != nil {
				return false, err
			}
			if got == want {
				return true, nil
			}
		case info.Mode().IsRegular():
			mine, err := d.Info()
			if err != nil {
				return false, err //nolint:wrapcheck // foreign adds the home
			}
			if mine.Size() != info.Size() || info.Size() > maxTemplateFile {
				continue
			}
			want, wantErr := os.ReadFile(origin) //nolint:gosec // below a template of the system
			got, gotErr := root.ReadFile(name)
			if err := errors.Join(wantErr, gotErr); err != nil {
				return false, err
			}
			if bytes.Equal(got, want) {
				return true, nil
			}
		}
	}
	return false, nil
}

// remove deletes the account and then its home. When the system refuses the deletion,
// nothing has changed. When it is cut off, the account or the file goingFile is still
// there, and the same call goes on.
func (a *Accounts) remove(ctx context.Context, r HostReader, name string, n accountsNow) error {
	cut, err := a.cutOff(ctx, name, n)
	switch {
	case err != nil:
		return err
	case cut.taken != "":
		return fmt.Errorf("%w: %s", ErrAccountStays, cut.taken)
	case cut.homeOnly:
		return a.homeGoes(ctx, cut.account)
	}
	account, whole := n.user(name)
	if !whole {
		account = contract.AccountEntry{Name: name, UID: -1} // it never got a number
	}
	if account.Home == "" {
		account.Home = a.System.Home(name)
	}
	var groups []string
	for _, g := range n.groups {
		if slices.Contains(g.Members, name) {
			groups = append(groups, g.Name)
		}
	}
	if err := a.keepNumber(account.UID); err != nil {
		return err
	}
	return a.deleteAccount(ctx, r, account, groups)
}

// deleteAccount deletes the account, asks the system whether it is gone, and only then
// removes its home.
func (a *Accounts) deleteAccount(ctx context.Context, r HostReader, account contract.AccountEntry, groups []string) error {
	name := account.Name
	identity, err := a.identity(ctx, name)
	if err != nil {
		return err
	}
	if err := a.remember(a.goingFile(name), strconv.Itoa(account.UID)+" "+identity+" "+account.Home+"\n"); err != nil {
		return fmt.Errorf("remember that %s is being removed: %w", name, err)
	}
	refused := a.System.DeleteAccount(ctx, r, a.Host, name, groups)
	// Also a run that a person stops must know whether the account is gone.
	now, err := a.now(context.WithoutCancel(ctx))
	if err != nil {
		return errors.Join(refused, err)
	}
	if _, there := now.user(name); there || slices.Contains(now.unfinished, name) {
		if refused == nil {
			refused = fmt.Errorf("%w: the system still has the account %s", ErrProviderCommandFailed, name)
		}
		return errors.Join(refused, a.forget(name))
	}
	if refused != nil {
		return refused //nolint:wrapcheck // Unset adds the key
	}
	if other := a.sharer(account, now); other != "" {
		return fmt.Errorf("%w: the home folder %s stays, because %s", ErrAccountStays, account.Home, other)
	}
	return a.homeGoes(ctx, account)
}

func (a *Accounts) forget(name string) error {
	if err := os.Remove(a.Host.Path(a.goingFile(name))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("forget that %s was being removed: %w", name, err)
	}
	return nil
}

// homeGoes removes the home of an account that is gone. A home that got a file in the
// meantime, or that the system keeps, stays, and Left names it.
func (a *Accounts) homeGoes(ctx context.Context, account contract.AccountEntry) error {
	foreign, unseen, err := a.foreign(account.Home)
	stays := foreign != "" || len(unseen) > 0
	if err == nil && !stays {
		err = a.emptyHome(ctx, account.Home)
	}
	// A folder where another disk is connected is busy.
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrAccountStays) || errors.Is(err, ErrPathLink) ||
		errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EBUSY) {
		stays, err = true, nil
	}
	if err != nil {
		return err
	}
	if stays {
		a.left = append(a.left, fmt.Sprintf("The home folder %s is still there, because wskit cannot remove all of it. Its account is gone. A person can look into it and remove it.", account.Home))
	}
	return a.forget(account.Name)
}

// emptyHome takes the files of a new home away one by one, and then the folder. It never
// removes a tree. It stops at the first thing that cannot go.
func (a *Accounts) emptyHome(ctx context.Context, home string) error {
	root, err := a.openRoot(home)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	templates, err := a.System.Templates(a.Host)
	if err != nil {
		return fmt.Errorf("find the files of a new home: %w", err)
	}
	type item struct {
		name  string
		entry fs.DirEntry
	}
	var items []item
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && name != "." {
			items = append(items, item{name, d})
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("look through %s: %w", home, err)
	}
	// What is in a folder goes before the folder. In one folder the order stays as it is: a
	// settings file goes before the note of macOS about it, which shows that it can go.
	slices.SortStableFunc(items, func(one, other item) int {
		return strings.Count(other.name, "/") - strings.Count(one.name, "/")
	})
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("empty %s: %w", home, err)
		}
		ours, err := a.ofNewHome(root, home, it.name, it.entry, templates)
		if err != nil {
			return err
		}
		if !ours {
			return fmt.Errorf("%w: %s holds %s, which wskit did not make", ErrAccountStays, home, path.Base(it.name))
		}
		if err := root.Remove(it.name); err != nil {
			return fmt.Errorf("empty %s: %w", home, err)
		}
	}
	// This fails when something new is in it.
	if err := os.Remove(a.Host.Path(home)); err != nil {
		return fmt.Errorf("remove the empty folder %s: %w", home, err)
	}
	return nil
}

// ofNewHome reports whether name is from a template or from the system itself. The home
// folder itself, ".", is always one of its own. A disk that somebody connected there is
// never from a new home.
func (a *Accounts) ofNewHome(root *os.Root, home, name string, d fs.DirEntry, templates []string) (bool, error) {
	above := "."
	if name == "." {
		above = ".."
	}
	other, err := a.otherDisk(home, above, name, d)
	switch {
	case err != nil || other:
		return false, err
	case name == "." || a.System.MadeBySystem(name, d.Type()):
		return true, nil
	}
	same, err := a.fromTemplate(root, name, d, templates)
	if err != nil || same || !d.Type().IsRegular() {
		return same, err
	}
	ours, err := a.System.SettingsOfSystem(name, func(name string) ([]byte, error) { return smallFile(root, name) }, func() ([][]byte, error) {
		var out [][]byte
		for _, template := range templates {
			data, err := smallFileBelow(a.Host.Path(template), name)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if err == nil {
				out = append(out, data)
			}
		}
		return out, nil
	})
	if err != nil {
		return false, fmt.Errorf("read the settings in %s: %w", name, err)
	}
	return ours, nil
}

// maxSettingsFile is far more than a settings file of a new home has.
const maxSettingsFile = 64 << 10

// smallFile returns the settings file name below root. What is no file, or a larger one,
// comes back empty, which no settings file is.
func smallFile(root *os.Root, name string) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSettingsFile {
		return nil, err //nolint:wrapcheck // ofNewHome says which file it is
	}
	return root.ReadFile(name) //nolint:wrapcheck // as above
}

func smallFileBelow(folder, name string) ([]byte, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err //nolint:wrapcheck // ofNewHome says which file it is
	}
	defer func() { _ = root.Close() }()
	return smallFile(root, name)
}

// otherDisk reports whether name is on another disk than above. Both paths start at home,
// and above can be the folder that holds it.
func (a *Accounts) otherDisk(home, above, name string, d fs.DirEntry) (bool, error) {
	mine, err := d.Info()
	if err != nil {
		return false, err //nolint:wrapcheck // the caller adds the home
	}
	top := path.Join(home, above)
	info, err := os.Lstat(a.Host.Path(top))
	if err != nil {
		return false, err //nolint:wrapcheck // as above
	}
	one, err := a.Host.DeviceOf(path.Join(home, name), mine)
	if err != nil {
		return false, err
	}
	two, err := a.Host.DeviceOf(top, info)
	return one != two, err
}

// errOneByOne answers the two methods that would take the whole machine back.
var errOneByOne = errors.New("accounts are put back one by one, which package managed does")

// Snapshot is not offered. A list of all accounts of a machine, put back as a
// whole, would remove those that somebody made in the meantime.
func (*Accounts) Snapshot(context.Context) (contract.Snapshot, error) {
	return contract.Snapshot{}, errOneByOne
}

// Restore is not offered, for the same reason.
func (*Accounts) Restore(context.Context, contract.Snapshot) error { return errOneByOne }
