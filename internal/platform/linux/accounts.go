package linux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	useraddTool  = "/usr/sbin/useradd"
	userdelTool  = "/usr/sbin/userdel"
	groupaddTool = "/usr/sbin/groupadd"
	groupdelTool = "/usr/sbin/groupdel"
	memberTool   = "/usr/bin/gpasswd"
	passwdTool   = "/usr/bin/passwd" //nolint:gosec // the path of a program

	homesDir     = "/home"
	homeTemplate = "/etc/skel"

	// lastPersonUID is UID_MAX of Ubuntu. Above it are numbers of systemd and nobody.
	lastPersonUID = 60000
)

// accountSystem works with the local accounts of Ubuntu.
type accountSystem struct{}

// NewAccounts returns the provider of the local accounts and groups. The zero
// HostReader is the real machine.
func NewAccounts(r platform.HostReader) *platform.Accounts {
	return &platform.Accounts{System: accountSystem{}, Host: r}
}

// Read lists what is in /etc/passwd and /etc/group. An account is there as a whole
// or not at all, because useradd writes these files at the end.
func (accountSystem) Read(_ context.Context, r platform.HostReader) ([]contract.AccountEntry, []contract.GroupEntry, []string, error) {
	accounts, groups, err := readAccounts(r)
	return accounts, groups, nil, err
}

// Identity is empty: Ubuntu knows an account only by its name and its number.
func (accountSystem) Identity(context.Context, platform.HostReader, string) (string, error) {
	return "", nil
}

func (accountSystem) Home(name string) string { return homesDir + "/" + name }

func (accountSystem) Templates(platform.HostReader) ([]string, error) {
	return []string{homeTemplate}, nil
}

func (accountSystem) Elsewhere(name string) []string {
	return []string{"/var/mail/" + name, "/var/spool/cron/crontabs/" + name}
}

// loginShell is zsh when it is installed. The packages come before the accounts,
// so on a new machine it is.
func loginShell(r platform.HostReader) (string, error) {
	for _, shell := range []string{"/bin/zsh", "/bin/bash"} {
		if _, ok, err := r.File(shell); err != nil {
			return "", fmt.Errorf("look for the shell: %w", err)
		} else if ok {
			return shell, nil
		}
	}
	return "", fmt.Errorf("%w: neither zsh nor bash is in /bin", platform.ErrProviderCommandFailed)
}

// CreateAccount makes an account that nobody can sign in to with a password:
// useradd leaves the password locked, and no option names one.
func (accountSystem) CreateAccount(ctx context.Context, r, _ platform.HostReader, name string, uid int) (string, error) {
	shell, err := loginShell(r)
	if err != nil {
		return "", err
	}
	return "", change(ctx, r, useraddTool, "--create-home", "--key", "HOME_MODE=0700", "--shell", shell, "--uid", strconv.Itoa(uid), name)
}

// SignInIsOff asks passwd, whose second word is L for a password that is locked.
func (accountSystem) SignInIsOff(ctx context.Context, r platform.HostReader, name string) (bool, error) {
	out, err := r.Tool(ctx, passwdTool, "--status", name)
	if err != nil {
		return false, err //nolint:wrapcheck // the caller says what it asked for
	}
	if words := strings.Fields(out); len(words) < 2 || words[0] != name || words[1] != "L" {
		return false, nil
	}
	// The SSH server of Ubuntu takes a key also for an account with a locked password.
	for _, keys := range []string{"authorized_keys", "authorized_keys2"} {
		if _, err := os.Lstat(r.Path(homesDir + "/" + name + "/.ssh/" + keys)); !errors.Is(err, fs.ErrNotExist) {
			return false, err //nolint:wrapcheck // as above
		}
	}
	return true, nil
}

// TurnSignInOff locks the password, as useradd leaves it, and names the place of the keys.
func (accountSystem) TurnSignInOff(name string) string {
	return "sudo passwd --lock " + name + ". If there is a folder .ssh in its home, move it away too."
}

// RemoveByHand names the place and gives no command, because files of a person can be in the
// home folder.
func (accountSystem) RemoveByHand(string, bool) string {
	return "A person can remove it in the list of users in Settings, Users. Without a desktop, an administrator removes the account with the tools of Ubuntu."
}

// MakeHome is nil: useradd makes the home folder together with the account.
func (accountSystem) MakeHome(string) []string { return nil }

func (accountSystem) Numbers() (first, last int) { return firstPersonUID, lastPersonUID }

func (accountSystem) NumberFile() string {
	return "/var/lib/agent-workstation-kit/removed-account-number"
}

// Closed is empty: the system closes no folder to an administrator.
func (accountSystem) Closed() []string { return nil }

// MadeBySystem knows nothing: a new home has only what is in /etc/skel.
func (accountSystem) MadeBySystem(string, fs.FileMode) bool { return false }

// SettingsOfSystem knows nothing, for the same reason.
func (accountSystem) SettingsOfSystem(string, func(string) ([]byte, error), func() ([][]byte, error)) (bool, error) {
	return false, nil
}

// KeptRunning knows nothing: the programs of an account end with its last session.
func (accountSystem) KeptRunning(string) bool { return false }

// LetLook is about a disk of another machine. An administrator can read all others.
func (accountSystem) LetLook() string {
	return "If the home folder is on a disk of another machine, allow this administrator to read it there."
}

// DeleteAccount removes the account and its own group. Without --remove, userdel
// leaves every file alone.
func (accountSystem) DeleteAccount(ctx context.Context, r, _ platform.HostReader, name string, _ []string) error {
	return change(ctx, r, userdelTool, name)
}

func (accountSystem) CreateGroup(ctx context.Context, r platform.HostReader, name string) error {
	return change(ctx, r, groupaddTool, "--system", name)
}

func (accountSystem) DeleteGroup(ctx context.Context, r platform.HostReader, name string) error {
	return change(ctx, r, groupdelTool, name)
}

func (accountSystem) AddMember(ctx context.Context, r platform.HostReader, group, user string) error {
	return change(ctx, r, memberTool, "--add", user, group)
}

func (accountSystem) RemoveMember(ctx context.Context, r platform.HostReader, group, user string) error {
	return change(ctx, r, memberTool, "--delete", user, group)
}

func change(ctx context.Context, r platform.HostReader, argv ...string) error {
	if _, err := r.Tool(ctx, argv...); err != nil {
		return fmt.Errorf("change the accounts: %w", err)
	}
	return nil
}
