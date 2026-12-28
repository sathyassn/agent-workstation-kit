package platform_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// accountLab is a made-up machine of one system with its provider.
type accountLab struct {
	*platformtest.AccountTools
	accounts *platform.Accounts
	// home is the home of the account agent-01.
	home string
}

const agent = "agent-01"

func onBothSystems(t *testing.T, test func(t *testing.T, l accountLab)) {
	t.Helper()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			tools, err := platformtest.NewAccountTools(root, mac)
			if err != nil {
				t.Fatal(err)
			}
			l := accountLab{AccountTools: tools, accounts: linux.NewAccounts(tools.Host()), home: filepath.Join(root, "/home", agent)}
			if mac {
				l.accounts, l.home = darwin.NewAccounts(tools.Host()), filepath.Join(root, "/Users", agent)
			}
			test(t, l)
		})
	}
}

func (l accountLab) set(t *testing.T, key contract.StateKey, value string) {
	t.Helper()
	if err := l.accounts.Write(t.Context(), key, contract.State{Value: value}); err != nil {
		t.Fatalf("write %s: %v", key, err)
	}
}

// read returns "" for what is not there.
func (l accountLab) read(t *testing.T, key contract.StateKey) string {
	t.Helper()
	st, err := l.accounts.Read(t.Context(), key)
	if err != nil && !errors.Is(err, platform.ErrStateNotSet) {
		t.Fatalf("read %s: %v", key, err)
	}
	return st.Value
}

// files leaves out the number of a removed account and the folders that it made. It stays.
func (l accountLab) files(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(l.Root, func(path string, _ fs.DirEntry, err error) error {
		if name := strings.TrimPrefix(path, l.Root); !strings.HasPrefix(l.accounts.System.NumberFile(), name) {
			out = append(out, name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAccountsGroupsAndMembersComeAndGo(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		before, files := l.State(), l.files(t)
		const group = "agent-01-operators"
		keys := []contract.StateKey{
			platform.UserKey(agent), platform.GroupKey(group), platform.MemberKey(group, "admin"), platform.MemberKey(group, agent),
		}
		for _, key := range keys {
			if got := l.read(t, key); got != "" {
				t.Errorf("%s = %q before it was made", key, got)
			}
			l.set(t, key, platform.AccountPresent)
			changes := len(l.Changes())
			l.set(t, key, platform.AccountPresent)
			if got := l.read(t, key); got != platform.AccountPresent || len(l.Changes()) != changes {
				t.Errorf("%s = %q, and a second write made %d changes", key, got, len(l.Changes())-changes)
			}
		}
		account, found, err := l.accounts.Account(t.Context(), agent)
		main := map[bool]string{true: "staff", false: agent}[l.Mac]
		if err != nil || !found || !slices.Equal(account.Groups, []string{group, main}) || filepath.Join(l.Root, account.Home) != l.home || account.Shell != "/bin/zsh" {
			t.Errorf("account = %+v, %t, %v", account, found, err)
		}
		if g, found, err := l.accounts.Group(t.Context(), group); err != nil || !found || !slices.Equal(g.Members, []string{"admin", agent}) {
			t.Errorf("group = %+v, %t, %v", g, found, err)
		}
		if got := l.read(t, platform.HomeKey(agent)); got != platform.PrivateHome {
			t.Errorf("rights of the home = %q", got)
		}
		for _, key := range slices.Backward(keys) {
			if err := l.accounts.Unset(t.Context(), key); err != nil {
				t.Fatalf("unset %s: %v", key, err)
			}
			if err := l.accounts.Unset(t.Context(), key); err != nil {
				t.Errorf("unset %s again: %v", key, err)
			}
		}
		if got := l.State(); got != before {
			t.Errorf("the accounts are\n%s\nwant\n%s", got, before)
		}
		if got := l.files(t); !slices.Equal(got, files) {
			t.Errorf("files = %q, want %q", got, files)
		}
	})
}

// number is the number of an account that is there.
func (l accountLab) number(t *testing.T, name string) int {
	t.Helper()
	account, found, err := l.accounts.Account(t.Context(), name)
	if err != nil || !found {
		t.Fatalf("account %s: %t, %v", name, found, err)
	}
	return account.UID
}

// What is left of a removed account has only its number, so nobody gets that number
// again.
func TestTheNumberOfARemovedAccountIsNotUsedAgain(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		last := l.number(t, "admin")
		for _, name := range []string{"alice", "bob", "carol"} {
			l.set(t, platform.UserKey(name), platform.AccountPresent)
			if got := l.number(t, name); got != last+1 {
				t.Errorf("%s has the number %d, want %d", name, got, last+1)
			}
			last = l.number(t, name)
			if err := l.accounts.Unset(t.Context(), platform.UserKey(name)); err != nil {
				t.Fatal(err)
			}
		}
		// Without a number that can be read, nobody guesses one.
		if err := os.WriteFile(filepath.Join(l.Root, l.accounts.System.NumberFile()), []byte("many\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := l.State()
		if err := l.accounts.Write(t.Context(), platform.UserKey("dave"), contract.State{Value: platform.AccountPresent}); err == nil || !strings.Contains(err.Error(), l.accounts.System.NumberFile()) || l.State() != before {
			t.Errorf("write = %v, and the accounts are %s", err, l.State())
		}
	})
}

// The kit asks macOS for the mark of a sign-in that is off. Without it the account gets no
// number, and the record stays, because the kit is not certain that it made it alone.
func TestTheSignInOfANewAccountOnAMacIsOff(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		if !l.Mac {
			return
		}
		l.set(t, platform.UserKey(agent), platform.AccountPresent)
		if got, err := darwin.SignInOf(t.Context(), l.Host(), agent); err != nil || got != darwin.SignInOff {
			t.Errorf("the sign-in of a new account is %q, %v", got, err)
		}
		// Without the mark the account stays, and wskit writes nothing more: no password, no
		// group and no home folder.
		l.LoseMarks()
		before := len(l.Changes())
		err := l.accounts.Write(t.Context(), platform.UserKey("alice"), contract.State{Value: platform.AccountPresent})
		if !errors.Is(err, darwin.ErrSignInNotOff) || !strings.Contains(err.Error(), "The account alice stays with the number") {
			t.Errorf("write without the mark = %v", err)
		}
		if _, found, err := l.accounts.Account(t.Context(), "alice"); err != nil || !found {
			t.Errorf("alice is not there: %t, %v", found, err)
		}
		if changes := l.Changes()[before:]; len(changes) != 1 || !strings.HasPrefix(changes[0], "/usr/bin/osascript ") {
			t.Errorf("changes = %q", changes)
		}
	})
}

// A Mac makes an account in one call, which refuses a name that is there. wskit trusts only its
// own GeneratedUID, read back afterwards, and no word or status of the call. The answers are
// those of macOS 26.5.2 in a trial on 26 December 2026. The earlier tests missed each of them,
// because the made-up Mac made accounts with several dscl commands, which never refuse a name.
func TestAMacMakesAnAccountInOneCall(t *testing.T) {
	t.Parallel()
	const (
		call  = "/usr/bin/osascript -l JavaScript -e "
		other = "so it is another account. wskit writes nothing into it"
	)
	for name, tc := range map[string]struct {
		// taken: another administrator makes the account directly before the call.
		taken  bool
		answer *platformtest.OneStepAnswer
		want   error
		says   string
		// theirs: afterwards the account has the number 777 of the other administrator.
		theirs bool
	}{
		// The made-up Mac answered every creation with status 0 before.
		"created": {},
		// The made-up Mac never refused before, and so never crashed.
		"refused with 139": {taken: true, want: platform.ErrAccountTaken, says: other, theirs: true},
		// A word of a refusal was never given before.
		"refused with a plain answer": {taken: true, answer: &platformtest.OneStepAnswer{Status: 3, Words: "not created\n"}, want: platform.ErrAccountTaken, says: other, theirs: true},
		// Before, status 0 was taken as success without reading the GeneratedUID back.
		"status 0 without the value": {answer: &platformtest.OneStepAnswer{Words: "created\n", Makes: true, OtherID: true}, want: platform.ErrAccountTaken, says: other},
		// Before, a status that was not 0 always meant that nothing was made.
		"the value with a status that is not 0": {answer: &platformtest.OneStepAnswer{Status: 139, Makes: true}, want: platform.ErrProviderCommandFailed, says: "The account is wskit's own, and it stays"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onBothSystems(t, func(t *testing.T, l accountLab) {
				if !l.Mac {
					return // useradd refuses a name that is there
				}
				if tc.taken {
					l.TakeNameAt(call, false)
				}
				if tc.answer != nil {
					l.AnswerOneStep(*tc.answer)
				}
				err := l.accounts.Write(t.Context(), platform.UserKey(agent), contract.State{Value: platform.AccountPresent})
				if !errors.Is(err, tc.want) || (tc.want != nil && !strings.Contains(err.Error(), tc.says)) {
					t.Errorf("write = %v", err)
				}
				changes := l.Changes()
				if len(changes) == 0 || !strings.HasPrefix(changes[0], call) || (tc.want != nil && len(changes) != 1) {
					t.Errorf("changes = %q", changes)
				}
				account, found, err := l.accounts.Account(t.Context(), agent)
				if err != nil || !found || (account.UID == 777) != tc.theirs {
					t.Errorf("account = %+v, %t, %v", account, found, err)
				}
			})
		})
	}
}

// wskit writes the home folder and the groups of an account that it made only while the account
// has the identity that wskit read back after it made it: the GeneratedUID and the number on a
// Mac, the number and the home folder on Ubuntu. It reads it before each write and once more
// after it. Another account with the same name stops it.
func TestAnotherAccountWithTheNameGetsNoHomeAndNoGroup(t *testing.T) {
	t.Parallel()
	const taken = "is no longer the one that wskit made in this run. wskit writes nothing more"
	present := contract.State{Value: platform.AccountPresent}
	onBothSystems(t, func(t *testing.T, l accountLab) {
		member := "/usr/bin/gpasswd"
		if l.Mac {
			member = "/usr/sbin/dseditgroup -o edit"
		}
		l.set(t, platform.GroupKey("lab"), platform.AccountPresent)
		l.set(t, platform.GroupKey("team"), platform.AccountPresent)
		l.set(t, platform.UserKey(agent), platform.AccountPresent)

		// Directly after the write into a group, another account takes the name.
		l.TakeNameAt(member, true)
		err := l.accounts.Write(t.Context(), platform.MemberKey("lab", agent), present)
		if !errors.Is(err, platform.ErrAccountTaken) || !strings.Contains(err.Error(), "After wskit added it to the group lab, the account "+agent+" "+taken) {
			t.Errorf("write into the group = %v", err)
		}

		// Before the next writes, wskit sees the other account and writes nothing.
		before := len(l.Changes())
		err = l.accounts.Write(t.Context(), platform.MemberKey("team", agent), present)
		if !errors.Is(err, platform.ErrAccountTaken) || !strings.Contains(err.Error(), "Before wskit adds it to the group team, the account "+agent+" "+taken) {
			t.Errorf("write into the second group = %v", err)
		}
		err = l.accounts.Write(t.Context(), platform.HomeKey(agent), contract.State{Value: "0750"})
		if !errors.Is(err, platform.ErrAccountTaken) || !strings.Contains(err.Error(), "Before wskit sets the rights of the home folder") {
			t.Errorf("write of the rights = %v", err)
		}
		if changes := l.Changes()[before:]; len(changes) != 0 {
			t.Errorf("wskit wrote %q", changes)
		}
		if got := l.read(t, platform.HomeKey(agent)); got != platform.PrivateHome {
			t.Errorf("rights of the home = %q", got)
		}
	})
}

// On a Mac, another account can take the name while macOS makes the home folder. wskit sees it
// afterwards and does not set the rights of that folder.
func TestAnotherAccountDuringTheHomeGetsNoRights(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		if !l.Mac {
			return // useradd makes the home in the same step
		}
		l.TakeNameAt("/usr/sbin/createhomedir", true)
		err := l.accounts.Write(t.Context(), platform.UserKey(agent), contract.State{Value: platform.AccountPresent})
		if !errors.Is(err, platform.ErrAccountTaken) || !strings.Contains(err.Error(), "After wskit made its home folder, the account "+agent+" is no longer the one") {
			t.Errorf("write = %v", err)
		}
		info, err := os.Stat(l.home)
		if err != nil || info.Mode().Perm() == 0o700 {
			t.Errorf("the home folder = %v, %v", info, err)
		}
	})
}

// Over SSH without full disk access, dscl of macOS 26.5.2 ended with 40 and
// "eDSPermissionError". The account keeps its groups, and the error names the setting.
func TestAnAccountThatMacOSDoesNotDeleteKeepsItsGroups(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		if !l.Mac {
			return
		}
		l.set(t, platform.GroupKey("viewers"), platform.AccountPresent)
		l.set(t, platform.UserKey(agent), platform.AccountPresent)
		l.set(t, platform.MemberKey("viewers", agent), platform.AccountPresent)
		before, files := l.State(), l.files(t)
		l.RefuseDeletes(true)
		err := l.accounts.Unset(t.Context(), platform.UserKey(agent))
		if !errors.Is(err, platform.ErrAccountRefused) || !strings.Contains(err.Error(), "Allow full disk access for remote users") {
			t.Errorf("the refused deletion = %v", err)
		}
		if l.State() != before {
			t.Errorf("after the refused deletion the accounts are\n%s, want\n%s", l.State(), before)
		}
		// The home is untouched. Only the note about the used number is new.
		if got := slices.DeleteFunc(l.files(t), func(name string) bool { return strings.HasSuffix(name, "/removed-account-number") }); !slices.Equal(got, files) {
			t.Errorf("after the refused deletion the files are %q, want %q", got, files)
		}
		if got := l.read(t, platform.UserKey(agent)); got != platform.AccountPresent {
			t.Errorf("the account = %q", got)
		}
		l.RefuseDeletes(false)
		if err := l.accounts.Unset(t.Context(), platform.UserKey(agent)); err != nil || l.read(t, platform.UserKey(agent)) != "" {
			t.Errorf("the second deletion = %v", err)
		}
	})
}

// commands runs commands on the made-up machine and calls after for each one.
type commands struct {
	tools platform.CommandRunner
	after func(argv []string)
}

func (c commands) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	res, err := c.tools.Run(ctx, spec)
	c.after(spec.Argv)
	return res, err //nolint:wrapcheck // the machine names itself
}

// deletes reports the command that deletes an account.
func deletes(argv []string) bool {
	line := strings.Join(argv, " ")
	return line == "/usr/bin/dscl . -delete /Users/"+agent || line == "/usr/sbin/userdel "+agent
}

// macOS decides about the deletion of an account by the terminal of the person, so on a Mac
// this one command is a child of wskit. All others run inside the transaction. The home is
// still whole when the account goes.
func TestTheAccountGoesBeforeItsHome(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		l.set(t, platform.GroupKey("viewers"), platform.AccountPresent)
		l.set(t, platform.UserKey(agent), platform.AccountPresent)
		l.set(t, platform.MemberKey("viewers", agent), platform.AccountPresent)
		whole := l.files(t)
		var own, inside []string
		look := func(into *[]string) platform.CommandRunner {
			return commands{l.AccountTools, func(argv []string) {
				if deletes(argv) {
					*into = append(*into, argv[0])
					left := slices.DeleteFunc(l.files(t), func(name string) bool { return strings.Contains(name, "removing-") })
					if !slices.Equal(left, whole) {
						t.Errorf("when the account goes, the files are %q, want %q", left, whole)
					}
				}
			}}
		}
		l.accounts.Host.Runner = look(&own)
		if err := l.accounts.Unset(platform.WithCommandRunner(t.Context(), look(&inside)), platform.UserKey(agent)); err != nil {
			t.Fatal(err)
		}
		if len(own)+len(inside) != 1 || (len(own) == 1) != l.Mac {
			t.Errorf("deleted by a child of wskit: %q, inside the transaction: %q", own, inside)
		}
		if _, err := os.Lstat(l.home); !errors.Is(err, fs.ErrNotExist) || len(l.accounts.Left()) != 0 {
			t.Errorf("the home is still there: %v, %q", err, l.accounts.Left())
		}
	})
}

// A power cut right after the deletion leaves a home without an account. The next undo
// finds it and finishes.
func TestAnUndoThatWasCutOffFinishesTheHome(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		before, files, key := l.State(), l.files(t), platform.UserKey(agent)
		l.cutUndo(t)
		if _, err := os.Lstat(l.home); err != nil || l.State() != before {
			t.Errorf("after the cut: the home %v, the accounts\n%s", err, l.State())
		}
		if got := l.read(t, key); got != platform.AccountPresent {
			t.Errorf("after the cut the account = %q, so nobody finishes it", got)
		}
		if stays, first, err := l.accounts.CanGo(t.Context(), key, nil); stays != "" || first != "" || err != nil {
			t.Errorf("can go = %q, %q, %v", stays, first, err)
		}
		if err := l.accounts.Unset(t.Context(), key); err != nil {
			t.Errorf("the next undo = %v", err)
		}
		if got := l.files(t); !slices.Equal(got, files) || l.read(t, key) != "" {
			t.Errorf("files = %q, want %q", got, files)
		}
	})
}

// cutUndo makes the account agent-01 and cuts its removal off right after the deletion. It
// returns the number that the account had.
func (l accountLab) cutUndo(t *testing.T) int {
	t.Helper()
	key := platform.UserKey(agent)
	l.set(t, key, platform.AccountPresent)
	account, _, err := l.accounts.Account(t.Context(), agent)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cut := context.WithCancel(t.Context())
	defer cut()
	l.accounts.Host.Runner = commands{l.AccountTools, func(argv []string) {
		if deletes(argv) {
			cut()
		}
	}}
	defer func() { l.accounts.Host.Runner = l.AccountTools }()
	if err := l.accounts.Unset(ctx, key); err == nil {
		t.Fatal("the cut ended without an error")
	}
	return account.UID
}

// makeAccount makes an account as a person can, with a home from the template.
func (l accountLab) makeAccount(t *testing.T, name string, uid int) {
	t.Helper()
	host := l.Host()
	if _, err := l.accounts.System.CreateAccount(t.Context(), host, host, name, uid); err != nil {
		t.Fatal(err)
	}
	if argv := l.accounts.System.MakeHome(name); argv != nil {
		if _, err := host.Tool(t.Context(), argv...); err != nil {
			t.Fatal(err)
		}
	}
}

// staysAsItIs checks that the check, the preview and the undo of agent-01 all say why it
// stays, and that nothing changes.
func (l accountLab) staysAsItIs(t *testing.T, why string) {
	t.Helper()
	key := platform.UserKey(agent)
	before, files := l.State(), l.files(t)
	_, readErr := l.accounts.Read(t.Context(), key)
	stays, first, err := l.accounts.CanGo(t.Context(), key, nil)
	if err != nil || first != "" || !strings.Contains(stays, why) {
		t.Errorf("can go = %q, %q, %v, want %q", stays, first, err, why)
	}
	for what, err := range map[string]error{"the check": readErr, "the undo": l.accounts.Unset(t.Context(), key)} {
		if !errors.Is(err, platform.ErrAccountStays) || !strings.Contains(err.Error(), why) {
			t.Errorf("%s = %v, want %q", what, err, why)
		}
	}
	if l.State() != before {
		t.Errorf("the accounts are\n%s, want\n%s", l.State(), before)
	}
	if got := l.files(t); !slices.Equal(got, files) || len(l.accounts.Left()) != 0 {
		t.Errorf("files = %q, want %q; left = %q", got, files, l.accounts.Left())
	}
}

// Between the cut and the next undo a person can make the account again, or give its
// number or its home to another one. The systems give free names and numbers out again.
func TestAnUndoThatWasCutOffTakesNothingOfAPerson(t *testing.T) {
	t.Parallel()
	const carol = "carol"
	homeOf := func(l accountLab) string { return strings.TrimPrefix(l.home, l.Root) }
	for name, tc := range map[string]struct {
		do  func(t *testing.T, l accountLab, uid int)
		why string
	}{
		"the account made again, with a home from the template": {func(t *testing.T, l accountLab, uid int) {
			if err := os.RemoveAll(l.home); err != nil {
				t.Fatal(err)
			}
			l.makeAccount(t, agent, uid)
		}, "there is an account with this name"},
		"its number for another name": {func(t *testing.T, l accountLab, uid int) {
			l.makeAccount(t, carol, uid)
		}, "the account carol has its number"},
		"its home for another account": {func(t *testing.T, l accountLab, uid int) {
			l.makeAccount(t, carol, uid+1)
			if err := l.SetHome(carol, homeOf(l)); err != nil {
				t.Fatal(err)
			}
		}, "the account carol has its home"},
		"its home under another name": {func(t *testing.T, l accountLab, uid int) {
			l.makeAccount(t, carol, uid+1)
			if err := os.Symlink(agent, filepath.Join(filepath.Dir(l.home), "Agent")); err != nil {
				t.Fatal(err)
			}
			if err := l.SetHome(carol, path.Join(path.Dir(homeOf(l)), "Agent")); err != nil {
				t.Fatal(err)
			}
		}, "the account carol has its home"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onBothSystems(t, func(t *testing.T, l accountLab) {
				tc.do(t, l, l.cutUndo(t))
				l.staysAsItIs(t, tc.why)
			})
		})
	}
}

// Without a cut, too, a home that another account uses stays.
func TestAHomeOfTwoAccountsStays(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		key := platform.UserKey(agent)
		l.set(t, key, platform.AccountPresent)
		if err := l.SetHome("admin", strings.TrimPrefix(l.home, l.Root)); err != nil {
			t.Fatal(err)
		}
		before, files := l.State(), l.files(t)
		if err := l.accounts.Unset(t.Context(), key); !errors.Is(err, platform.ErrAccountStays) || !strings.Contains(err.Error(), "the account admin has its home") {
			t.Errorf("unset = %v", err)
		}
		if got := l.files(t); !slices.Equal(got, files) || l.State() != before {
			t.Errorf("files = %q, want %q; the accounts are\n%s", got, files, l.State())
		}
	})
}

// A power cut before the deletion leaves the account and the note about its removal. On a
// Mac the account shows that it is still the same one, so the next undo goes on. Ubuntu
// has nothing that could show it, so a person decides.
func TestAnUndoThatWasCutOffBeforeTheDeletion(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		files, key := l.files(t), platform.UserKey(agent)
		l.set(t, key, platform.AccountPresent)
		powerCut := errors.New("the power is gone")
		func() {
			defer func() {
				if got := recover(); got != powerCut { //nolint:errorlint // the exact value of this test
					t.Errorf("recovered %v", got)
				}
			}()
			l.accounts.Host.Runner = cutBefore{l.AccountTools, powerCut}
			_ = l.accounts.Unset(t.Context(), key)
		}()
		l.accounts.Host.Runner = l.AccountTools
		if !l.Mac {
			l.staysAsItIs(t, "there is an account with this name")
			return
		}
		if got := l.read(t, key); got != platform.AccountPresent {
			t.Errorf("after the cut the account = %q", got)
		}
		if err := l.accounts.Unset(t.Context(), key); err != nil || l.read(t, key) != "" {
			t.Errorf("the next undo = %v", err)
		}
		if got := l.files(t); !slices.Equal(got, files) {
			t.Errorf("files = %q, want %q", got, files)
		}
	})
}

// cutBefore panics with cut instead of the deletion of the account.
type cutBefore struct {
	tools platform.CommandRunner
	cut   error
}

func (c cutBefore) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if deletes(spec.Argv) {
		panic(c.cut)
	}
	return c.tools.Run(ctx, spec) //nolint:wrapcheck // the machine names itself
}

// A disk that somebody connected in the home, or as the home, has files of a person, also
// when they look like those of the template.
func TestADiskInAHomeStays(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		home, key := strings.TrimPrefix(l.home, l.Root), platform.UserKey(agent)
		inside := home + "/" + map[bool]string{true: "Library", false: ".profile"}[l.Mac]
		l.set(t, key, platform.AccountPresent)
		before, files := l.State(), l.files(t)
		for _, at := range []string{inside, home} {
			l.Connect(at)
			if stays, _, err := l.accounts.CanGo(t.Context(), key, nil); err != nil || !strings.Contains(stays, "files that wskit did not make") {
				t.Errorf("with a disk at %s: can go = %q, %v", at, stays, err)
			}
			if err := l.accounts.Unset(t.Context(), key); !errors.Is(err, platform.ErrAccountStays) {
				t.Errorf("with a disk at %s: unset = %v", at, err)
			}
			if got := l.files(t); !slices.Equal(got, files) || l.State() != before {
				t.Errorf("with a disk at %s: files = %q, want %q", at, got, files)
			}
		}
		l.Connect("")
		l.cutUndo(t)
		l.Connect(inside)
		whole := slices.DeleteFunc(l.files(t), func(name string) bool { return strings.HasSuffix(name, "/removing-"+agent) })
		if err := l.accounts.Unset(t.Context(), key); err != nil || len(l.accounts.Left()) != 1 {
			t.Errorf("after a cut: unset = %v, left = %q", err, l.accounts.Left())
		}
		if got := l.files(t); !slices.Equal(got, whole) {
			t.Errorf("after a cut: files = %q, want %q", got, whole)
		}
	})
}

// macOS keeps the names of removed accounts in its groups, so the kit takes the account out
// of them first. When a later step fails, for any reason, it gets them back.
func TestAnAccountThatStaysKeepsItsGroups(t *testing.T) {
	t.Parallel()
	for name, fails := range map[string]string{
		"another group":            "/usr/sbin/dseditgroup -o edit -n . -d " + agent + " -t user writers",
		"the deletion, for others": "/usr/bin/dscl . -delete /Users/" + agent,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onBothSystems(t, func(t *testing.T, l accountLab) {
				if !l.Mac {
					return
				}
				l.set(t, platform.UserKey(agent), platform.AccountPresent)
				for _, group := range []string{"viewers", "writers"} {
					l.set(t, platform.GroupKey(group), platform.AccountPresent)
					l.set(t, platform.MemberKey(group, agent), platform.AccountPresent)
				}
				before := l.State()
				l.FailAt(fails)
				if err := l.accounts.Unset(t.Context(), platform.UserKey(agent)); err == nil {
					t.Error("the failed step is no error")
				}
				if l.State() != before {
					t.Errorf("the accounts are\n%s, want\n%s", l.State(), before)
				}
			})
		})
	}
}

// Between the cut and the next undo somebody can put a file into the home. Then nothing
// in the home goes.
func TestAnUndoThatWasCutOffKeepsAUsedHome(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		key := platform.UserKey(agent)
		l.cutUndo(t)
		if err := os.WriteFile(filepath.Join(l.home, "letter.txt"), []byte("mine\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		used := slices.DeleteFunc(l.files(t), func(name string) bool { return strings.HasSuffix(name, "/removing-"+agent) })
		if err := l.accounts.Unset(t.Context(), key); err != nil || l.read(t, key) != "" {
			t.Errorf("the next undo = %v", err)
		}
		if got := l.files(t); !slices.Equal(got, used) || len(l.accounts.Left()) != 1 {
			t.Errorf("files = %q, want %q; left = %q", got, used, l.accounts.Left())
		}
	})
}

// What the system does not let the kit remove stays, and a person hears where it is.
func TestAHomeThatCannotGoIsNamed(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("an administrator can remove every file of the test")
	}
	onBothSystems(t, func(t *testing.T, l accountLab) {
		key := platform.UserKey(agent)
		l.set(t, key, platform.AccountPresent)
		if err := os.Chmod(l.home, 0o500); err != nil { //nolint:gosec // nobody can remove a file in it
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(l.home, 0o700) }) //nolint:gosec // for the end of the test
		if err := l.accounts.Unset(t.Context(), key); err != nil || l.read(t, key) != "" {
			t.Errorf("unset = %v", err)
		}
		home := strings.TrimPrefix(l.home, l.Root)
		if left := l.accounts.Left(); len(left) != 1 || !strings.Contains(left[0], "The home folder "+home+" is still there") || !strings.Contains(left[0], "A person can") {
			t.Errorf("left = %q", left)
		}
	})
}

// macOS puts files of its own into the home of an account when a program runs as it. The
// names are from the home of alice on macOS 26.5.2.
func TestTheFilesOfMacOSDoNotKeepAnAccount(t *testing.T) {
	t.Parallel()
	const id, program = "FDE5CD21-0B78-5B32-BF1E-6FF540C2B431", "com.apple.PDFKit.PDFImporter"
	const data = "Library/Containers/" + program + "/Data/"
	onBothSystems(t, func(t *testing.T, l accountLab) {
		if !l.Mac {
			return
		}
		// The template of macOS has these two, so they are in every new home.
		for _, folder := range []string{"Caches", "Preferences"} {
			if err := os.MkdirAll(filepath.Join(l.Root, "/Library/User Template/Non_localized/Library", folder), 0o700); err != nil { //nolint:misspell // the name on a Mac
				t.Fatal(err)
			}
		}
		before, files, key := l.State(), l.files(t), platform.UserKey(agent)
		l.set(t, key, platform.AccountPresent)
		for _, folder := range []string{
			"Library/Mail", "Library/ContainerManager", "Library/Caches/com.apple.containermanagerd", "Library/Preferences/com.apple.LaunchServices",
			"Library/Application Scripts/" + program, data + "Documents", data + "Library/Images/People", data + "Library/Application Scripts/" + program,
		} {
			if err := os.MkdirAll(filepath.Join(l.home, folder), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		put := func(name string) {
			t.Helper()
			file := filepath.Join(l.home, name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte("x"), 0o600)); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{
			"Library/Keychains/" + id + "/keychain-2.db", "Library/Keychains/" + id + "/keychain-2.db-shm", "Library/Keychains/" + id + "/keychain-2.db-wal",
			"Library/Containers/" + program + "/.com.apple.containermanagerd.metadata.plist", data + ".CFUserTextEncoding",
			data + "Library/Preferences/com.apple.security.plist", data + "Library/Preferences/com.apple.security_common.plist",
		} {
			put(name)
		}
		if err := os.Symlink("../../../../Desktop", filepath.Join(l.home, data+"Desktop")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"Library/Keychains/login.keychain-db", data + "Documents/letter.txt", "Library/Mail/letter.txt", "Library/Containers/com.example.app/Data",
			"Library/Preferences/com.apple.other.plist", "Library/Keychains/" + id + "/other.db",
		} {
			put(name)
			stays, first, err := l.accounts.CanGo(t.Context(), key, nil)
			if err != nil || first != "" || !strings.Contains(stays, "stay, because its home holds files that wskit did not make") {
				t.Errorf("with %s: can go = %q, %q, %v", name, stays, first, err)
			}
			if err := os.Remove(filepath.Join(l.home, name)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(filepath.Join(l.home, "Library/Containers/com.example.app")); err != nil {
			t.Fatal(err)
		}
		l.SetKept(agent)
		if stays, first, err := l.accounts.CanGo(t.Context(), key, nil); stays != "" || first != "" || err != nil {
			t.Errorf("can go = %q, %q, %v", stays, first, err)
		}
		if err := l.accounts.Unset(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if got := l.files(t); !slices.Equal(got, files) || l.State() != before || len(l.accounts.Left()) != 0 {
			t.Errorf("files = %q, want %q; left = %q", got, files, l.accounts.Left())
		}
	})
}

// Only two obstacles let a new account stay when its run is put back. Every other one is an
// error or is left to Unset, and then the run stays open.
func TestWhatLetsANewAccountStay(t *testing.T) {
	t.Parallel()
	refused := platform.ErrAccountRefused
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, l accountLab)
		refused error
		stays   string
		err     error
	}{
		"nothing":           {},
		"another error":     {refused: platform.ErrProviderCommandFailed},
		"the system":        {refused: refused, stays: "does not let wskit delete an account from here"},
		"a file":            {prepare: func(t *testing.T, l accountLab) { t.Helper(); l.letter(t) }, stays: "such as letter.txt."},
		"a program":         {prepare: func(t *testing.T, l accountLab) { t.Helper(); l.letter(t); l.SetInUse(agent) }, err: platform.ErrAccountInUse},
		"a password":        {prepare: func(t *testing.T, l accountLab) { t.Helper(); l.letter(t); l.SetPassword(agent, true) }, err: platform.ErrSignInOn},
		"its own home only": {prepare: func(t *testing.T, l accountLab) { t.Helper(); l.SetInUse(agent) }},
		"the home of two": {prepare: func(t *testing.T, l accountLab) {
			t.Helper()
			l.letter(t)
			if err := l.SetHome("admin", strings.TrimPrefix(l.home, l.Root)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			onBothSystems(t, func(t *testing.T, l accountLab) {
				l.set(t, platform.UserKey(agent), platform.AccountPresent)
				if tc.prepare != nil {
					tc.prepare(t, l)
				}
				before, files := l.State(), l.files(t)
				kept, err := l.accounts.Keeps(t.Context(), platform.UserKey(agent), tc.refused)
				if !errors.Is(err, tc.err) || (kept.Stays == "") != (tc.stays == "") || !strings.Contains(kept.Stays, tc.stays) || (kept.Instead == "") != (tc.stays == "") {
					t.Errorf("keeps = %+v, %v; want %q, %v", kept, err, tc.stays, tc.err)
				}
				if got := l.files(t); l.State() != before || !slices.Equal(got, files) {
					t.Errorf("the question changed the machine: %q", got)
				}
			})
		})
	}
}

// With a key for SSH in its home, an account without a password lets somebody in on Ubuntu. On
// macOS 26.5.2 it did not, while its sign-in was off (step 31, 25 December 2026).
func TestAKeyForSSHIsASignInOnUbuntu(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		l.set(t, platform.UserKey(agent), platform.AccountPresent)
		keys := filepath.Join(l.home, ".ssh/authorized_keys")
		if err := errors.Join(os.Mkdir(filepath.Dir(keys), 0o700), os.WriteFile(keys, []byte("ssh-ed25519 AAAA\n"), 0o600)); err != nil {
			t.Fatal(err)
		}
		kept, err := l.accounts.Keeps(t.Context(), platform.UserKey(agent), nil)
		if l.Mac && (err != nil || !strings.Contains(kept.Stays, "such as .ssh")) {
			t.Errorf("keeps = %+v, %v", kept, err)
		}
		if !l.Mac && (!errors.Is(err, platform.ErrSignInOn) || !strings.Contains(err.Error(), "a folder .ssh in its home, move it away")) {
			t.Errorf("keeps = %+v, %v", kept, err)
		}
	})
}

func (l accountLab) letter(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(l.home, "letter.txt"), []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	macPreferences = "Library/Preferences/"
	macGlobal      = macPreferences + ".GlobalPreferences.plist"
	macRegion      = macPreferences + ".GlobalPreferences_m.plist"

	macSmooth = "AppleAntiAliasingThreshold"
	macDouble = "AppleMiniaturizeOnDoubleClick"
	macLocale = "AppleLocale"
	macSetBy  = "Sig_AppleLocale"

	macAmerican = "en_US"
	macGerman   = "de_DE"
	macProgram  = "DirectoryTools(12): "
	macDate     = "2026-12-25 09:04:17 (EST)"

	macTextBegin = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>`
	macTextKeys  = "<key>AppleAntiAliasingThreshold</key><integer>4</integer>"
	macTextNote  = "<key>AppleLocale</key><string>en_US</string><key>Sig_AppleLocale</key><string>" + macProgram + macDate + "</string>"
	macTextEnd   = "</dict></plist>"
)

// macNote is the file with the region that the program by set.
func macNote(region, by string) map[string]any {
	return map[string]any{macLocale: region, macSetBy: by}
}

// binarySettings writes settings in the binary form, as macOS does.
func binarySettings(settings map[string]any) string {
	var values []string
	var add func(v any) byte
	add = func(v any) byte {
		at := len(values)
		values = append(values, "")
		var text string
		long := func(kind byte, count int) string {
			return string(binary.BigEndian.AppendUint32([]byte{kind | 0xF, 0x12}, uint32(count))) //nolint:gosec // a small file of a test
		}
		switch v := v.(type) {
		case bool:
			text = map[bool]string{false: "\x08", true: "\x09"}[v]
		case int:
			text = string(binary.BigEndian.AppendUint32([]byte{0x12}, uint32(v))) //nolint:gosec // as above
		case string:
			text = long(0x50, len(v)) + v
		case []any:
			text = long(0xA0, len(v))
			for _, one := range v {
				text += string([]byte{add(one)})
			}
		case map[string]any:
			var keys, inside string
			for _, key := range slices.Sorted(maps.Keys(v)) {
				keys += string([]byte{add(key)})
				inside += string([]byte{add(v[key])})
			}
			text = long(0xD0, len(v)) + keys + inside
		}
		values[at] = text
		return byte(at) //nolint:gosec // as above
	}
	add(settings)

	out, table := []byte("bplist00"), []byte(nil)
	for _, v := range values {
		table = binary.BigEndian.AppendUint32(table, uint32(len(out))) //nolint:gosec // as above
		out = append(out, v...)
	}
	end := []byte{0, 0, 0, 0, 0, 0, 4, 1}
	for _, n := range []int{len(values), 0, len(out)} {
		end = binary.BigEndian.AppendUint64(end, uint64(n)) //nolint:gosec // as above
	}
	return string(out) + string(table) + string(end)
}

// hostile is a file in the binary form with the key k. Its value is said to be at the place at,
// and it really is at 13. The reader has its own tests with more of them.
func hostile(value string, at byte) string {
	body := "bplist00\xd1\x01\x02\x51k" + value
	numbers := func(n ...byte) (out string) {
		for _, b := range n {
			out += strings.Repeat("\x00", 7) + string([]byte{b})
		}
		return out
	}
	return body + string([]byte{8, 11, at}) + strings.Repeat("\x00", 6) + "\x01\x01" + numbers(3, 0, byte(len(body))) //nolint:gosec // a small file of a test
}

// Step 42 in a virtual Mac, 25 December 2026: an account that nobody had used stayed
// because of .GlobalPreferences.plist. The made-up machine has the exact bytes of that home.
// The earlier tests did not see it, because their createhomedir only copied one template.
func TestTheSettingsOfANewHomeDoNotKeepAnAccount(t *testing.T) {
	t.Parallel()
	const input, byHost = macPreferences + "com.apple.HIToolbox.plist", macPreferences + "ByHost/com.apple.HIToolbox.FDE5CD21-0B78-5B32-BF1E-6FF540C2B431.plist"
	const access, managedClient = macPreferences + "com.apple.universalaccess.plist", macPreferences + "ByHost/com.apple.ManagedClient.FDE5CD21-0B78-5B32-BF1E-6FF540C2B431.plist"
	type settings = map[string]any
	shortcut := func(number, modifier int, on bool) any {
		return settings{"enabled": on, "key": 49, "modifier": modifier, "sybmolichotkey": number}
	}
	shortcuts := func(last bool) settings {
		const command, option = 1048576, 1572864
		return settings{"UserAssignableHotKeys": []any{shortcut(60, command, false), shortcut(64, command, true), shortcut(61, option, false), shortcut(65, option, last)}}
	}
	roman, smooth, right := settings{"smRoman": 0}, settings{macSmooth: 4}, macProgram+macDate
	deep := settings{}
	for range 100 {
		deep = settings{"k": deep}
	}
	// changed is a home whose note of the region is another one. The other file does not need it.
	changed := func(note any) settings { return settings{macGlobal: smooth, macRegion: note} }
	for name, tc := range map[string]struct {
		files settings // the settings in a file; a text is the bytes of any other file, and nil removes it
		stays string
	}{
		"as macOS made it":  {},
		"written again":     {files: settings{macGlobal: settings{macDouble: false, macSmooth: 4, macLocale: macAmerican}, macRegion: macNote(macAmerican, right)}},
		"another region":    {files: settings{macGlobal: settings{macSmooth: 4, macLocale: macGerman}, macRegion: macNote(macGerman, right)}},
		"another time zone": {files: changed(macNote(macAmerican, "DirectoryTools(2571): 2026-07-01 09:04:17 (GMT+5:30)"))},
		"the programs of macOS": {files: settings{
			input:         settings{"AppleDateResID": roman, "AppleNumberResID": roman, "AppleTimeResID": roman},
			byHost:        settings{"AppleDateResID": roman, "AppleNumberResID": roman, "AppleTimeResID": roman},
			access:        shortcuts(true),
			managedClient: settings{"MigratedShareKitPayloads": true},
		}},

		"one more key":                {files: settings{macGlobal: settings{macDouble: false, macSmooth: 4, macLocale: macAmerican, "AppleInterfaceStyle": "Dark"}}, stays: macGlobal},
		"a language that they chose":  {files: settings{macGlobal: settings{macSmooth: 4, macLocale: macAmerican, "AppleLanguages": []any{"de-US"}}}, stays: macGlobal},
		"another value":               {files: settings{macGlobal: settings{macDouble: true}}, stays: macGlobal},
		"another region in one file":  {files: settings{macGlobal: settings{macSmooth: 4, macLocale: macGerman}}, stays: macGlobal},
		"a region that they chose":    {files: settings{macGlobal: settings{macLocale: macGerman}, macRegion: macNote(macGerman, "System Settings(12): "+macDate)}, stays: macGlobal + " and 1 more"},
		"a region without its note":   {files: settings{macRegion: nil}, stays: macGlobal},
		"one more key in the note":    {files: changed(settings{macLocale: macAmerican, macSetBy: right, "mine": true}), stays: macRegion},
		"a region of another form":    {files: changed(macNote("my notes", right)), stays: macRegion},
		"no settings file":            {files: settings{macGlobal: "my notes\n"}, stays: macGlobal},
		"nothing in it":               {files: settings{macGlobal: ""}, stays: macGlobal},
		"a file that is cut off":      {files: settings{macGlobal: "bplist00\xd1\x01\x02\x51k\x08"}, stays: macGlobal},
		"a wrong place in the file":   {files: settings{macGlobal: hostile("\x08", 0xfe)}, stays: macGlobal},
		"a wrong length":              {files: settings{macGlobal: hostile("\x5f\x13\xff\xff\xff\xff\xff\xff\xff\xff", 13)}, stays: macGlobal},
		"a list in itself":            {files: settings{macGlobal: hostile("\xa3\x02\x02\x02", 13)}, stays: macGlobal},
		"a very deep file":            {files: settings{macGlobal: deep}, stays: macGlobal},
		"a very large file":           {files: settings{macGlobal: settings{macSmooth: 4, "mine": strings.Repeat("x", 1<<20)}}, stays: macGlobal},
		"a note that is cut off":      {files: changed("bplist00"), stays: macRegion},
		"an input source of a person": {files: settings{input: settings{"AppleDateResID": roman, "AppleNumberResID": roman, "AppleTimeResID": roman, "AppleEnabledInputSources": []any{}}}, stays: input},
		"a shortcut of a person":      {files: settings{access: shortcuts(false)}, stays: access},

		// Somebody can write a text of their own after the name of the program.
		"a text for the date":   {files: changed(macNote(macAmerican, macProgram+"my notes")), stays: macRegion},
		"a text after the date": {files: changed(macNote(macAmerican, right+" my notes")), stays: macRegion},
		"a line after the date": {files: changed(macNote(macAmerican, right+"\nmy notes")), stays: macRegion},
		"an empty line":         {files: changed(macNote(macAmerican, right+"\n")), stays: macRegion},
		"a very long number":    {files: changed(macNote(macAmerican, "DirectoryTools("+strings.Repeat("1", 1000)+"): "+macDate)), stays: macRegion},
		"a very long time zone": {files: changed(macNote(macAmerican, macProgram+"2026-12-25 09:04:17 ("+strings.Repeat("A", 1000)+")")), stays: macRegion},
		"another form of date":  {files: changed(macNote(macAmerican, macProgram+"25.12.2026")), stays: macRegion},

		// The text form can hold more than its keys and values. macOS does not write it here.
		"a text":                     {files: settings{macGlobal: macTextBegin + macTextKeys + macTextEnd}, stays: macGlobal},
		"a comment in a text":        {files: settings{macGlobal: macTextBegin + "<!-- my notes -->" + macTextKeys + macTextEnd}, stays: macGlobal},
		"a key twice in a text":      {files: settings{macGlobal: macTextBegin + "<key>AppleAntiAliasingThreshold</key><string>my notes</string>" + macTextKeys + macTextEnd}, stays: macGlobal},
		"a document type in a text":  {files: settings{macGlobal: `<!DOCTYPE plist [<!ENTITY mine "my notes">]><plist version="1.0"><dict>` + macTextKeys + macTextEnd}, stays: macGlobal},
		"a comment in a note":        {files: changed(macTextBegin + "<!-- my notes -->" + macTextNote + macTextEnd), stays: macRegion},
		"a comment about a shortcut": {files: settings{managedClient: macTextBegin + "<!-- my notes --><key>MigratedShareKitPayloads</key><true/>" + macTextEnd}, stays: managedClient},
	} {
		t.Run(name, func(t *testing.T) {
			onBothSystems(t, func(t *testing.T, l accountLab) {
				if !l.Mac {
					return
				}
				before, files, key := l.State(), l.files(t), platform.UserKey(agent)
				l.set(t, key, platform.AccountPresent)
				for file, inside := range tc.files {
					path := filepath.Join(l.home, file)
					var text string
					switch v := inside.(type) {
					case nil:
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
						continue
					case string:
						text = v
					case settings:
						text = binarySettings(v)
					}
					if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(text), 0o600)); err != nil {
						t.Fatal(err)
					}
				}
				held := l.files(t)
				stays, first, err := l.accounts.CanGo(t.Context(), key, nil)
				if err != nil || first != "" || (stays == "") != (tc.stays == "") || !strings.Contains(stays, tc.stays) {
					t.Fatalf("can go = %q, %q, %v; want %q", stays, first, err, tc.stays)
				}
				err = l.accounts.Unset(t.Context(), key)
				if tc.stays != "" {
					if got := l.files(t); !errors.Is(err, platform.ErrAccountStays) || !slices.Equal(got, held) {
						t.Errorf("unset = %v; files = %q, want %q", err, got, held)
					}
					return
				}
				if got := l.files(t); err != nil || !slices.Equal(got, files) || l.State() != before || len(l.accounts.Left()) != 0 {
					t.Errorf("unset = %v; files = %q, want %q; left = %q", err, got, files, l.accounts.Left())
				}
			})
		})
	}
}

// Without the access, macOS 26.5.2 closed Desktop in every home and refused every
// deletion. So a closed folder anywhere says it before the first step.
func TestNoDeletionFromATerminalWithoutAccess(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("an administrator can open every folder of the test")
	}
	onBothSystems(t, func(t *testing.T, l accountLab) {
		if !l.Mac {
			return
		}
		key := platform.UserKey(agent)
		l.set(t, key, platform.AccountPresent)
		desktop := filepath.Join(l.Root, "/Users", "admin", "Desktop")
		if err := os.Mkdir(desktop, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(desktop, 0o700) }) //nolint:gosec // for the end of the test
		before, changes := l.State(), len(l.Changes())
		stays, first, err := l.accounts.CanGo(t.Context(), key, nil)
		if err != nil || stays != "" || !strings.Contains(first, filepath.Join("/Users", "admin", "Desktop")+" closed. wskit removes nothing") || !strings.Contains(first, "Allow full disk access for remote users") {
			t.Errorf("can go = %q, %q, %v", stays, first, err)
		}
		if err := l.accounts.Unset(t.Context(), key); !errors.Is(err, platform.ErrAccountRefused) || l.State() != before || len(l.Changes()) != changes {
			t.Errorf("unset = %v", err)
		}
	})
}

// No command names a password, and on a Mac the sign-in is off no later than the account
// has a number. The one call that makes it gives both.
func TestANewAccountHasNoPassword(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		l.set(t, platform.UserKey(agent), platform.AccountPresent)
		number, off := -1, -1
		for i, line := range l.Changes() {
			lower := strings.ToLower(strings.ReplaceAll(line, " Password * ", " "))
			if strings.Contains(lower, "passw") {
				t.Errorf("a command names a password: %s", line)
			}
			if strings.Contains(line, ";DisabledUser;") {
				off = i
			}
			if strings.Contains(line, " UniqueID ") {
				number = i
			}
		}
		if l.Mac && (off < 0 || number < off) {
			t.Errorf("the sign-in goes off at %d and the number comes at %d: %q", off, number, l.Changes())
		}
	})
}

func TestAnAccountWithFilesOfSomebodyStays(t *testing.T) {
	t.Parallel()
	template := map[bool]string{true: "Library/lab.plist", false: ".profile"}
	for name, put := range map[string]func(l accountLab) error{
		"a file":          func(l accountLab) error { return os.WriteFile(filepath.Join(l.home, "work.txt"), []byte("x"), 0o600) },
		"an empty folder": func(l accountLab) error { return os.Mkdir(filepath.Join(l.home, "work"), 0o700) },
		"a link":          func(l accountLab) error { return os.Symlink("/etc", filepath.Join(l.home, "work")) },
		"a longer file": func(l accountLab) error {
			return os.WriteFile(filepath.Join(l.home, template[l.Mac]), []byte("from the system and me\n"), 0o600)
		},
		"the same size": func(l accountLab) error {
			return os.WriteFile(filepath.Join(l.home, template[l.Mac]), []byte("from the someb.\n"), 0o600)
		},
		"a file as a link": func(l accountLab) error {
			n := filepath.Join(l.home, template[l.Mac])
			return errors.Join(os.Remove(n), os.Symlink("/etc/passwd", n))
		},
		"the home as a link": func(l accountLab) error {
			return errors.Join(os.Rename(l.home, l.home+".moved"), os.Symlink(l.home+".moved", l.home))
		},
		"mail": func(l accountLab) error {
			dir := filepath.Join(l.Root, map[bool]string{true: "/private/var/mail", false: "/var/mail"}[l.Mac])
			return errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, agent), []byte("x"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onBothSystems(t, func(t *testing.T, l accountLab) {
				key := platform.UserKey(agent)
				l.set(t, key, platform.AccountPresent)
				if stays, first, err := l.accounts.CanGo(t.Context(), key, nil); err != nil || stays != "" || first != "" {
					t.Fatalf("a new account cannot go: %q, %q, %v", stays, first, err)
				}
				if err := put(l); err != nil {
					t.Fatal(err)
				}
				before, files := l.State(), l.files(t)
				stays, first, err := l.accounts.CanGo(t.Context(), key, nil)
				if err != nil || first != "" || !strings.HasPrefix(stays, "The account agent-01 and its home /") {
					t.Errorf("can go = %q, %q, %v", stays, first, err)
				}
				if err := l.accounts.Unset(t.Context(), key); !errors.Is(err, platform.ErrAccountStays) {
					t.Errorf("unset = %v, want %v", err, platform.ErrAccountStays)
				}
				if l.State() != before || !slices.Equal(l.files(t), files) {
					t.Errorf("something is gone: %s %q", l.State(), l.files(t))
				}
			})
		})
	}
}

// The system can keep a folder or a file of a home also from an administrator. Then the
// account waits, unless a file of a person is found elsewhere in it.
func TestAnAccountWithSomethingUnseenWaits(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("an administrator can look at every file of the test")
	}
	onBothSystems(t, func(t *testing.T, l accountLab) {
		key := platform.UserKey(agent)
		l.set(t, key, platform.AccountPresent)
		name := map[bool]string{true: "Library", false: ".profile"}[l.Mac]
		unseen := filepath.Join(l.home, name)
		info, err := os.Stat(unseen)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unseen, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unseen, info.Mode()) })
		l.SetInUse(agent)
		stays, first, err := l.accounts.CanGo(t.Context(), key, nil)
		if err != nil || stays != "" || !strings.Contains(first, "does not let wskit look at "+name+" in /") || !strings.Contains(first, "Sign agent-01 out") {
			t.Errorf("can go = %q, %q, %v", stays, first, err)
		}
		before := l.State()
		if err := l.accounts.Unset(t.Context(), key); !errors.Is(err, platform.ErrHomeNotSeen) || l.State() != before {
			t.Errorf("unset = %v", err)
		}
		// Such as the key of a person in .ssh.
		if err := os.Mkdir(filepath.Join(l.home, ".ssh"), 0o700); err != nil {
			t.Fatal(err)
		}
		if stays, first, err := l.accounts.CanGo(t.Context(), key, nil); err != nil || !strings.Contains(stays, "such as .ssh") || first != "" {
			t.Errorf("can go with a key = %q, %q, %v", stays, first, err)
		}
	})
}

func TestAnAccountInUseWaitsForAPerson(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		key := platform.UserKey(agent)
		l.set(t, key, platform.AccountPresent)
		l.SetInUse(agent)
		if stays, first, err := l.accounts.CanGo(t.Context(), key, nil); err != nil || stays != "" || !strings.Contains(first, "Sign agent-01 out") {
			t.Errorf("can go = %q, %q, %v", stays, first, err)
		}
		if err := l.accounts.Unset(t.Context(), key); !errors.Is(err, platform.ErrAccountInUse) {
			t.Errorf("unset = %v", err)
		}
		// An account that stays because of its files can go on working.
		work := filepath.Join(l.home, "work.txt")
		if err := os.WriteFile(work, []byte("mine\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if stays, first, err := l.accounts.CanGo(t.Context(), key, nil); err != nil || !strings.Contains(stays, "work.txt") || first != "" {
			t.Errorf("can go with files = %q, %q, %v", stays, first, err)
		}
		if err := os.Remove(work); err != nil {
			t.Fatal(err)
		}
		l.SetInUse()
		if err := l.accounts.Unset(t.Context(), key); err != nil {
			t.Errorf("unset = %v", err)
		}
	})
}

func TestAGroupThatOthersUseStays(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		const group = "viewers"
		l.set(t, platform.GroupKey(group), platform.AccountPresent)
		l.set(t, platform.MemberKey(group, "admin"), platform.AccountPresent)
		if stays, _, err := l.accounts.CanGo(t.Context(), platform.GroupKey(group), nil); err != nil || !strings.Contains(stays, "admin is in it") {
			t.Errorf("can go = %q, %v", stays, err)
		}
		if err := l.accounts.Unset(t.Context(), platform.GroupKey(group)); !errors.Is(err, platform.ErrAccountStays) {
			t.Errorf("unset = %v", err)
		}
		for _, going := range []contract.StateKey{platform.MemberKey(group, "admin"), platform.UserKey("admin")} {
			if stays, _, err := l.accounts.CanGo(t.Context(), platform.GroupKey(group), []contract.StateKey{going}); err != nil || stays != "" {
				t.Errorf("with %s going too: %q, %v", going, stays, err)
			}
		}
		main := map[bool]string{true: "staff", false: "admin"}[l.Mac]
		if stays, _, err := l.accounts.CanGo(t.Context(), platform.GroupKey(main), nil); err != nil || !strings.Contains(stays, "main group of admin") {
			t.Errorf("main group: %q, %v", stays, err)
		}
	})
}

func TestTheHomeOfSomebodyIsNotGivenAway(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		if err := os.Mkdir(l.home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := l.accounts.Write(t.Context(), platform.UserKey(agent), contract.State{Value: platform.AccountPresent}); !errors.Is(err, platform.ErrHomeInTheWay) {
			t.Errorf("write = %v, want %v", err, platform.ErrHomeInTheWay)
		}
		if len(l.Changes()) != 0 {
			t.Errorf("it ran %q", l.Changes())
		}
	})
}

// Each command of a new account can fail. What was made goes again with Unset,
// which the restore of a failed run calls.
func TestAnAccountThatCouldNotBeMadeLeavesNothing(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		before, files := l.State(), l.files(t)
		steps := []string{"/usr/sbin/useradd"}
		if l.Mac {
			steps = []string{"/usr/bin/osascript", "/usr/sbin/createhomedir"}
		}
		for _, step := range steps {
			l.FailAt(step)
			if err := l.accounts.Write(t.Context(), platform.UserKey(agent), contract.State{Value: platform.AccountPresent}); !errors.Is(err, platform.ErrProviderCommandFailed) {
				t.Errorf("%s fails: %v", step, err)
			}
			l.FailAt("")
			if err := l.accounts.Unset(t.Context(), platform.UserKey(agent)); err != nil {
				t.Errorf("%s fails, and the rest stays: %v", step, err)
			}
			if l.State() != before || !slices.Equal(l.files(t), files) {
				t.Fatalf("%s fails and leaves %s %q", step, l.State(), l.files(t))
			}
		}
	})
}

// A record without a number is not a finished account. wskit makes no such record, because a
// Mac makes the account in one call. The call refuses the name of a record that somebody only
// began, and wskit writes nothing into it.
func TestARecordThatSomebodyBeganStays(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		if !l.Mac {
			return // useradd leaves no half account
		}
		record := []string{"/usr/bin/dscl", ".", "-create", "/Users/" + agent}
		if res, err := l.Run(t.Context(), platform.ExecSpec{Argv: record}); err != nil || res.ExitCode != 0 {
			t.Fatal(res, err)
		}
		if got := l.read(t, platform.UserKey(agent)); got == "" || got == platform.AccountPresent {
			t.Errorf("half an account is %q", got)
		}
		before := l.State()
		err := l.accounts.Write(t.Context(), platform.UserKey(agent), contract.State{Value: platform.AccountPresent})
		if !errors.Is(err, platform.ErrAccountTaken) || l.State() != before {
			t.Errorf("write over a begun record = %v, and the record is %s", err, l.State())
		}
	})
}

// A Mac makes the home after the account has its number. When that fails, the account
// stays, because the kit is not certain that it made it alone, and the error says so. The
// rights of the home then make the folder, as for any account without one.
func TestAnAccountWhoseHomeCouldNotBeMadeStays(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		if !l.Mac {
			return // useradd makes both
		}
		for name, tc := range map[string]struct {
			user string
			stop func(string)
		}{"before": {agent, l.FailAt}, "after": {"alice", l.BreakAt}} {
			tc.stop("/usr/sbin/createhomedir")
			err := l.accounts.Write(t.Context(), platform.UserKey(tc.user), contract.State{Value: platform.AccountPresent})
			tc.stop("")
			if !errors.Is(err, platform.ErrProviderCommandFailed) || !strings.Contains(err.Error(), "The account "+tc.user+" stays, and wskit does not remove it. Its home folder") ||
				!strings.Contains(err.Error(), "System Settings, Users & Groups") {
				t.Errorf("%s the folder is there: %v", name, err)
			}
			if _, found, err := l.accounts.Account(t.Context(), tc.user); err != nil || !found {
				t.Errorf("%s the folder is there, the account is gone: %t, %v", name, found, err)
			}
			l.set(t, platform.HomeKey(tc.user), platform.PrivateHome)
			if got := l.read(t, platform.HomeKey(tc.user)); got != platform.PrivateHome {
				t.Errorf("%s the folder is there, the rights of the home = %q", name, got)
			}
		}
		for _, change := range l.Changes() {
			if strings.HasPrefix(change, "/usr/bin/dscl . -delete") {
				t.Errorf("the kit ran %s", change)
			}
		}
	})
}

// A power cut can leave an account with a number and without its home. On a Mac closing
// the home makes it, and taking that back removes it, but no file of a person.
func TestAMissingHomeIsMade(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		key := platform.HomeKey(agent)
		l.set(t, platform.UserKey(agent), platform.AccountPresent)
		if err := os.RemoveAll(l.home); err != nil {
			t.Fatal(err)
		}
		before, files := l.State(), l.files(t)
		trouble, err := l.accounts.HomeTrouble(t.Context(), agent)
		if err != nil {
			t.Fatal(err)
		}
		if !l.Mac {
			if !strings.Contains(trouble, "The home folder /home/"+agent+" of agent-01 is not there") {
				t.Errorf("trouble = %q", trouble)
			}
			if err := l.accounts.Write(t.Context(), key, contract.State{Value: platform.PrivateHome}); !errors.Is(err, platform.ErrHomeOwner) || !slices.Equal(l.files(t), files) {
				t.Errorf("write = %v, files = %q", err, l.files(t))
			}
			return
		}
		if trouble != "" {
			t.Errorf("trouble = %q", trouble)
		}
		l.set(t, key, platform.PrivateHome)
		if got := l.read(t, key); got != platform.PrivateHome {
			t.Errorf("rights of the home = %q", got)
		}
		work := filepath.Join(l.home, "work.txt")
		if err := os.WriteFile(work, []byte("mine\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if stays, _, err := l.accounts.CanGo(t.Context(), key, nil); err != nil || !strings.Contains(stays, "such as work.txt") {
			t.Errorf("can go = %q, %v", stays, err)
		}
		if err := l.accounts.Unset(t.Context(), key); !errors.Is(err, platform.ErrAccountStays) {
			t.Errorf("unset = %v", err)
		}
		if err := os.Remove(work); err != nil {
			t.Fatal(err)
		}
		l.SetInUse(agent)
		if err := l.accounts.Unset(t.Context(), key); !errors.Is(err, platform.ErrAccountInUse) {
			t.Errorf("unset = %v", err)
		}
		l.SetInUse()
		if err := l.accounts.Unset(t.Context(), key); err != nil {
			t.Errorf("unset = %v", err)
		}
		if l.State() != before || !slices.Equal(l.files(t), files) {
			t.Errorf("it leaves %s %q", l.State(), l.files(t))
		}
	})
}

func TestTheRightsOfAHome(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		key := platform.HomeKey("admin")
		if got := l.read(t, key); got != "0755" {
			t.Errorf("rights = %q", got)
		}
		// Not the set-group bit: a sandbox drops it without an error.
		for _, want := range []string{platform.PrivateHome, "1750", "0755"} {
			l.set(t, key, want)
			if got := l.read(t, key); got != want {
				t.Errorf("rights = %q, want %q", got, want)
			}
		}
		for _, bad := range []string{"", "700", "rwx", "77777", "0800"} {
			if err := l.accounts.Write(t.Context(), key, contract.State{Value: bad}); !errors.Is(err, platform.ErrInvalidStateValue) {
				t.Errorf("rights %q: %v", bad, err)
			}
		}
		if got := l.read(t, platform.HomeKey("nobody-here")); got != "" {
			t.Errorf("rights without an account = %q", got)
		}
	})
}

// With the rights 0700 only the owner of a folder gets in. An undo can always open it.
func TestAHomeOfSomebodyElseIsNotClosed(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		key, home := platform.HomeKey("admin"), l.accounts.System.Home("admin")
		for uid, owner := range map[int]string{0: "belongs to root and not to admin", 4242: "belongs to the number 4242 and not to admin"} {
			l.SetOwner(home, uid)
			if err := l.accounts.Write(t.Context(), key, contract.State{Value: platform.PrivateHome}); !errors.Is(err, platform.ErrHomeOwner) || !strings.Contains(err.Error(), owner) {
				t.Errorf("write = %v, want %q", err, owner)
			}
			if got := l.read(t, key); got != "0755" {
				t.Errorf("rights = %q", got)
			}
		}
		l.SetOwner(home, map[bool]int{true: 501, false: 1000}[l.Mac])
		l.set(t, key, platform.PrivateHome)
		l.SetOwner(home, 0)
		l.set(t, key, "0755")
	})
}

func TestNamesThatTheProviderRefuses(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l accountLab) {
		for _, key := range []contract.StateKey{
			"accounts.user:", "accounts.user:-r", "accounts.user:a/../b", "accounts.user:a b", "accounts.member:a", "accounts.member:a:", "accounts.other:a", "hostname.static",
		} {
			if _, err := l.accounts.Read(t.Context(), key); !errors.Is(err, platform.ErrStateKeyNotFound) || errors.Is(err, platform.ErrStateNotSet) || platform.IsAccountKey(key) {
				t.Errorf("read %q = %v", key, err)
			}
		}
		for _, key := range []contract.StateKey{platform.UserKey("Upper"), platform.UserKey("with.dot"), platform.GroupKey("Upper")} {
			if err := l.accounts.Write(t.Context(), key, contract.State{Value: platform.AccountPresent}); !errors.Is(err, platform.ErrAccountName) {
				t.Errorf("write %q = %v", key, err)
			}
		}
		if len(l.Changes()) != 0 {
			t.Errorf("it ran %q", l.Changes())
		}
	})
}
