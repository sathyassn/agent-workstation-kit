package darwin

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	dseditgroupTool   = "/usr/sbin/dseditgroup"
	createHomeDirTool = "/usr/sbin/createhomedir"

	homeTemplates = "/Library/User Template"
	macLoginShell = "/bin/zsh"
	// staffGroup is the main group that macOS gives to every person.
	staffGroup = "20"
	// lastPersonUID is far below the numbers of accounts from a directory of an
	// organisation.
	lastPersonUID = 59999

	// signInAttribute lists the kinds of sign-in of an account.
	signInAttribute    = "AuthenticationAuthority"
	signInOffMark      = ";DisabledUser;"
	signInPasswordMark = ";ShadowHash;"
)

// ErrSignInNotOff reports a new account without the mark of a sign-in that is off. The
// account stays without a password, a group and a home folder.
var ErrSignInNotOff = errors.New("macOS does not show that the sign-in of the new account is turned off")

// accountSystem works with the local accounts of a Mac.
type accountSystem struct{}

// NewAccounts returns the provider of the local accounts and groups. The zero
// HostReader is the real machine.
func NewAccounts(r platform.HostReader) *platform.Accounts {
	return &platform.Accounts{System: accountSystem{}, Host: r}
}

// Read lists the local records. A record without a number is an account that a
// run left unfinished: CreateAccount sets the number last.
func (accountSystem) Read(ctx context.Context, r platform.HostReader) ([]contract.AccountEntry, []contract.GroupEntry, []string, error) {
	accounts, groups, err := readAccounts(ctx, r)
	if err != nil {
		return nil, nil, nil, err
	}
	out, err := r.Tool(ctx, dsclTool, ".", "-list", usersNode)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list the accounts: %w", err)
	}
	var unfinished []string
	for _, name := range strings.Fields(out) {
		if !slices.ContainsFunc(accounts, func(a contract.AccountEntry) bool { return a.Name == name }) {
			unfinished = append(unfinished, name)
		}
	}
	return accounts, groups, unfinished, nil
}

const generatedUID = "GeneratedUID"

// Identity is the GeneratedUID. macOS 26.5.2 gave each account of the kit one of its own,
// also when only its name was set.
func (accountSystem) Identity(ctx context.Context, r platform.HostReader, name string) (string, error) {
	res, err := r.RunTool(ctx, dsclTool, ".", "-read", usersNode+"/"+name, generatedUID)
	if err != nil {
		return "", fmt.Errorf("read the %s of %s: %w", generatedUID, name, err)
	}
	id, found := strings.CutPrefix(strings.TrimSpace(res.Stdout), generatedUID+": ")
	if res.ExitCode != 0 || !found || strings.ContainsFunc(id, unicode.IsSpace) {
		return "", nil // then the kit is not certain, and changes nothing
	}
	return id, nil
}

func (accountSystem) Home(name string) string { return usersNode + "/" + name }

// Templates are the folder for all languages and one for each language.
func (accountSystem) Templates(r platform.HostReader) ([]string, error) {
	entries, err := os.ReadDir(r.Path(homeTemplates))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", homeTemplates, err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(homeTemplates, e.Name()))
		}
	}
	return out, nil
}

func (accountSystem) Elsewhere(name string) []string {
	return []string{"/private/var/mail/" + name, "/private/var/at/tabs/" + name}
}

// Numbers begin where macOS begins with new accounts.
func (accountSystem) Numbers() (first, last int) { return firstPersonUID + 1, lastPersonUID }

func (accountSystem) NumberFile() string {
	return "/private/var/db/agent-workstation-kit/removed-account-number"
}

// LetLook names the settings of macOS 26 and later.
func (accountSystem) LetLook() string {
	return "Over SSH, open System Settings, General, Sharing, the (i) at Remote Login, and turn on Allow full disk access for remote users. " +
		"At the Mac itself, open System Settings, Privacy & Security, Full Disk Access, and turn on the terminal program. " +
		"Sign in again or start that program again."
}

const osascriptTool = "/usr/bin/osascript"

// oneStep makes a local account with all its values in one call of the directory interface of
// macOS. The call refuses a name that is there, also a record that somebody only began. Its
// arguments are the name, then pairs of attribute and value. It passes no place for an error,
// because osascript crashed with status 139 on each refusal in a trial on macOS 26.5.2.
const oneStep = `ObjC.import('Foundation');
ObjC.import('OpenDirectory');
function nothing(o) { return !o || (typeof o.isNil === 'function' && o.isNil()); }
function run(argv) {
	var node = $.ODNode.nodeWithSessionNameError($.ODSession.defaultSession, $('/Local/Default'), null);
	if (nothing(node)) { return 'no directory node'; }
	var values = $.NSMutableDictionary.alloc.init;
	for (var i = 1; i + 1 < argv.length; i += 2) {
		values.setObjectForKey($.NSArray.arrayWithObject($(argv[i + 1])), $('dsAttrTypeStandard:' + argv[i]));
	}
	var made = node.createRecordWithRecordTypeNameAttributesError($('dsRecTypeStandard:Users'), $(argv[0]), values, null);
	return nothing(made) ? 'not created' : 'created';
}`

// CreateAccount makes an account whose sign-in is off, so it has no password that anybody
// could use or read. One call gives the record every value: a GeneratedUID that wskit chose by
// chance, the mark of a sign-in that is off, the number, the name, the shell, the home folder
// and the main group. Then wskit reads back the GeneratedUID and the mark. A record without that
// GeneratedUID is not wskit's own, whatever the call answered, and wskit writes nothing into it.
func (s accountSystem) CreateAccount(ctx context.Context, r, _ platform.HostReader, name string, uid int) (string, error) {
	mark := strings.ToUpper(uuid())
	if err := s.createOnce(ctx, r, name, uid, mark); err != nil {
		if own, _ := s.Identity(ctx, r, name); own == mark {
			return mark, err
		}
		return "", err
	}
	return mark, nil
}

func (s accountSystem) createOnce(ctx context.Context, r platform.HostReader, name string, uid int, mark string) error {
	argv := []string{osascriptTool, "-l", "JavaScript", "-e", oneStep, name}
	for _, value := range [][2]string{
		{generatedUID, mark},
		{signInAttribute, signInOffMark},
		{"Password", "*"},
		{"RealName", name},
		{userShell, macLoginShell},
		{homeFolder, s.Home(name)},
		{primaryGroupID, staffGroup},
		{uniqueID, strconv.Itoa(uid)},
	} {
		argv = append(argv, value[0], value[1])
	}
	res, err := r.RunTool(ctx, argv...)
	if err != nil {
		return fmt.Errorf("make the account %s: %w", name, err)
	}
	id, err := s.Identity(ctx, r, name)
	switch {
	case err != nil:
		return err
	case id == "":
		return fmt.Errorf("%w: macOS made no account %s. %s ended with %d, and wskit sees no record with this name",
			platform.ErrProviderCommandFailed, name, osascriptTool, res.ExitCode)
	case id != mark:
		return fmt.Errorf("%w: the record %s/%s does not have the GeneratedUID that wskit gave it, so it is another account. "+
			"wskit writes nothing into it, and the record stays as it is", platform.ErrAccountTaken, usersNode, name)
	}
	off, err := SignInOf(ctx, r, name)
	if err != nil {
		return fmt.Errorf("%w. The account %s stays, and wskit writes nothing more into it", err, name)
	}
	if off != SignInOff {
		return fmt.Errorf("%w: %s. The account %s stays with the number %d, and wskit gives it no password, no group and no home folder",
			ErrSignInNotOff, name, name, uid)
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "created" {
		return fmt.Errorf("%w: macOS made the account %s with the values of wskit, but %s ended with %d. "+
			"The account is wskit's own, and it stays", platform.ErrProviderCommandFailed, name, osascriptTool, res.ExitCode)
	}
	return nil
}

// uuid is a random UUID of version 4.
func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // it never fails
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// SignIn is what macOS says about the sign-in of a local account.
type SignIn string

const (
	// SignInOff is an account that nobody can sign in with.
	SignInOff SignIn = "off"
	// SignInPassword is an account that somebody gave a password.
	SignInPassword SignIn = "password"
	// SignInUnmarked is an account with neither, or a question that was not asked as an
	// administrator.
	SignInUnmarked SignIn = "unmarked"
)

// SignInOf asks macOS about the sign-in of the local account name. It reads which kinds
// of sign-in there are and no password. macOS 26.5.2 shows them only to an
// administrator. To everybody else it says "No such key", with status 0.
func SignInOf(ctx context.Context, r platform.HostReader, name string) (SignIn, error) {
	res, err := r.RunTool(ctx, dsclTool, ".", "-read", usersNode+"/"+name, signInAttribute)
	switch {
	case err != nil:
		return "", fmt.Errorf("read the sign-in of %s: %w", name, err)
	case strings.Contains(res.Stdout+res.Stderr, "No such key"):
		return SignInUnmarked, nil
	case res.ExitCode != 0:
		return "", fmt.Errorf("read the sign-in of %s: %w: %s ended with %d: %s", name, platform.ErrProviderCommandFailed, dsclTool, res.ExitCode, strings.TrimSpace(res.Stderr))
	case strings.Contains(res.Stdout, signInOffMark):
		return SignInOff, nil
	case strings.Contains(res.Stdout, signInPasswordMark):
		return SignInPassword, nil
	}
	return SignInUnmarked, nil
}

// SignInIsOff asks for the mark of SignInOff.
func (accountSystem) SignInIsOff(ctx context.Context, r platform.HostReader, name string) (bool, error) {
	now, err := SignInOf(ctx, r, name)
	return now == SignInOff, err
}

// TurnSignInOff sets the mark that CreateAccount sets.
func (accountSystem) TurnSignInOff(name string) string {
	return "sudo dscl . -create " + usersNode + "/" + name + " " + signInAttribute + " '" + signInOffMark + "'"
}

// RemoveByHand names the settings of macOS 26 and later and gives no command. A record without
// a number can belong to somebody else by now, so a person can also choose another name.
func (accountSystem) RemoveByHand(name string, whole bool) string {
	if !whole {
		return "The record " + usersNode + "/" + name + " stays. Somebody else can own it by now. A person looks at it in System Settings, Users & Groups, or chooses another name."
	}
	return "A person can remove it in System Settings, Users & Groups."
}

func (accountSystem) MakeHome(name string) []string {
	return []string{createHomeDirTool, "-c", "-u", name}
}

// DeleteAccount takes the account out of its groups first, because macOS keeps
// the name of a removed account there. When a step fails and the account is still there, it
// gets its groups back.
func (s accountSystem) DeleteAccount(ctx context.Context, r, own platform.HostReader, name string, groups []string) error {
	var out []string
	err := func() error {
		for _, group := range groups {
			out = append(out, group) // a step that failed can have done its work
			if err := s.RemoveMember(ctx, r, group, name); err != nil {
				return err
			}
		}
		return s.deleteRecord(ctx, own, name)
	}()
	if err == nil {
		return nil
	}
	// Also a run that a person stops puts them back.
	ctx = context.WithoutCancel(ctx)
	if res, asked := own.RunTool(ctx, dsclTool, ".", "-read", usersNode+"/"+name, generatedUID); asked != nil || res.ExitCode != 0 {
		return errors.Join(err, asked) // macOS keeps the names of accounts that are gone
	}
	for _, group := range out {
		err = errors.Join(err, s.AddMember(ctx, r, group, name))
	}
	return err
}

// deleteRefused is what dscl of macOS 26.5.2 said over SSH, with status 40, when an
// administrator without full disk access deleted an account.
const deleteRefused = "eDSPermissionError"

// deleteRecord runs dscl as a child of this program. macOS then decides by the access
// that a person gave to their terminal. A job of launchd has no such access, and macOS
// 26.5.2 refused it always.
func (s accountSystem) deleteRecord(ctx context.Context, own platform.HostReader, name string) error {
	err := change(ctx, own, dsclTool, ".", "-delete", usersNode+"/"+name)
	if err != nil && strings.Contains(err.Error(), deleteRefused) {
		return fmt.Errorf("%w: %s. %s Then run the same command again: %w", platform.ErrAccountRefused, name, s.LetLook(), err)
	}
	return err
}

func (accountSystem) CreateGroup(ctx context.Context, r platform.HostReader, name string) error {
	return change(ctx, r, dseditgroupTool, "-o", "create", "-q", "-n", ".", name)
}

func (accountSystem) DeleteGroup(ctx context.Context, r platform.HostReader, name string) error {
	return change(ctx, r, dseditgroupTool, "-o", "delete", "-q", "-n", ".", name)
}

func (accountSystem) AddMember(ctx context.Context, r platform.HostReader, group, user string) error {
	return change(ctx, r, dseditgroupTool, "-o", "edit", "-n", ".", "-a", user, "-t", "user", group)
}

func (accountSystem) RemoveMember(ctx context.Context, r platform.HostReader, group, user string) error {
	return change(ctx, r, dseditgroupTool, "-o", "edit", "-n", ".", "-d", user, "-t", "user", group)
}

// notInGroup is the status of dseditgroup for somebody who is not in the group.
const notInGroup = 67

// InGroup asks macOS, because a group can hold other groups. On macOS 26.5.2
// com.apple.access_ssh has no members of its own and holds the group admin.
func (accountSystem) InGroup(ctx context.Context, r platform.HostReader, group, user string) (in, known bool) {
	res, err := r.RunTool(ctx, dseditgroupTool, "-o", "checkmember", "-m", user, "-n", ".", group)
	switch {
	case err != nil:
		return false, false
	case res.ExitCode == 0 && strings.HasPrefix(res.Stdout, "yes "+user+" is a member of "+group):
		return true, true
	case res.ExitCode == notInGroup && strings.HasPrefix(res.Stdout, "no "+user+" is NOT a member of "+group):
		return false, true
	}
	return false, false
}

// lsTool shows the access list of a folder with -led. It only reads.
const lsTool = "/bin/ls"

// usualAccess is the one entry that macOS gives a home folder itself. It takes something away
// and gives nobody anything.
const usualAccess = "group:everyone deny delete"

// OthersAllowed names each entry of the access list of folder that wskit does not accept. It
// does not interpret entries: only an empty list, or exactly the usual entry alone, passes.
// Every other entry is named as ls shows it, also one for the owner. known is false when macOS
// does not show the list.
func (accountSystem) OthersAllowed(ctx context.Context, r platform.HostReader, folder, _ string) (entries []string, known bool) {
	res, err := r.RunTool(ctx, lsTool, "-led", folder)
	if err != nil || res.ExitCode != 0 {
		return nil, false
	}
	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return nil, false
	}
	for i, line := range lines[1:] {
		entry := strings.TrimSpace(line)
		// Such as "0: group:everyone deny delete".
		if _, rest, ok := strings.Cut(entry, ": "); ok && i == 0 && len(lines) == 2 && rest == usualAccess {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, true
}

func change(ctx context.Context, r platform.HostReader, argv ...string) error {
	if _, err := r.Tool(ctx, argv...); err != nil {
		return fmt.Errorf("change the accounts: %w", err)
	}
	return nil
}
