package accounts

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// keeper is the accounts provider of the part. It deletes no account, no home folder and no
// group, takes back no membership and changes no rights of a home folder: the undo, the
// rollback of an interrupted apply and an apply without a name leave each one as it is, and
// say so. An account, a group or a membership goes by its name, and wskit cannot tell for
// certain that what has the name now is still what it made. A later version of wskit brings
// the removal back.
//
// The removal in platform.Accounts stays for that version, and nothing of the part reaches
// it: TestNoWayOfThePartDeletesAnAccount.
type keeper struct{ *platform.Accounts }

var (
	_ platform.Keeper   = keeper{}
	_ platform.Leftover = keeper{}
	_ platform.Releaser = keeper{}
)

const (
	keptUser = "user"
	dateForm = "2006-01-02"

	removesNone = "This version of wskit removes no account, home folder, group or membership."
)

// errLinked is a list of the kit that is a link. wskit writes nothing through it.
var errLinked = errors.New("it is a link")

// ErrByHand refuses every write to a login, a home folder, a group or a membership. This version
// of wskit only looks at them; an administrator sets them up in the settings of the system.
var ErrByHand = errors.New("wskit makes and changes no login, home folder, group or membership; an administrator does that in the settings of the system, as docs/accounts.md says")

// Write refuses every write. Each way of the part, apply, rollback, undo and the closing of an
// interrupted run, comes through here.
func (keeper) Write(_ context.Context, key contract.StateKey, _ contract.State) error {
	return fmt.Errorf("%w: %s", ErrByHand, key)
}

// Read refuses an account for which a removal was interrupted. Only a person can say what of
// it may go.
func (k keeper) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if name, ok := strings.CutPrefix(string(key), string(platform.UserKey(""))); ok {
		text, err := k.OldRemoval(name)
		if err != nil {
			return contract.State{}, fmt.Errorf("accounts: %w", err)
		}
		if text != "" {
			return contract.State{}, fmt.Errorf("%w: %s", platform.ErrAccountStays, text)
		}
	}
	return k.Accounts.Read(ctx, key) //nolint:wrapcheck // it names the key
}

// CanGo says for every account, home folder, group and membership that it stays as it is.
// For a home folder that holds also for its rights. Nothing that is gone is made again.
func (k keeper) CanGo(ctx context.Context, key contract.StateKey, _ []contract.StateKey) (stays, first string, err error) {
	stays, err = k.stays(ctx, key)
	if err == nil && stays == "" {
		stays = k.gone(key)
	}
	return stays, "", err
}

// Unset refuses every removal, as Write refuses every write.
func (keeper) Unset(_ context.Context, key contract.StateKey) error {
	return fmt.Errorf("%w: %s", ErrByHand, key)
}

// Keeps lets everything of an interrupted run stay, so that a person can close the run. It
// asks nobody to lock or change an account: wskit cannot tell whether the account with the
// name of today is the one that the run made.
func (k keeper) Keeps(ctx context.Context, key contract.StateKey, _ error) (platform.Kept, error) {
	name, ok := strings.CutPrefix(string(key), string(platform.UserKey("")))
	if !ok {
		stays, _, err := k.CanGo(ctx, key, nil)
		return platform.Kept{Stays: stays}, err
	}
	_, whole, err := k.Account(ctx, name)
	if err != nil {
		return platform.Kept{}, fmt.Errorf("accounts: %w", err)
	}
	about := "The interrupted run was about the account " + name + ". "
	if whole {
		return platform.Kept{Stays: about + "An account with this name is there now. wskit cannot tell whether it is the same one, so it changes nothing about it. " +
			"wskit does not remove it later."}, nil
	}
	part, err := k.OnlyAPart(ctx, name)
	if err != nil {
		return platform.Kept{}, err //nolint:wrapcheck // it names the account
	}
	if part == "" {
		return platform.Kept{Stays: about + k.gone(key)}, nil
	}
	return platform.Kept{Stays: about + "The system has a part of an account with this name, and wskit changes nothing about it. " + part}, nil
}

// gone is the sentence about an account, a home folder, a group or a membership that is not
// there now. wskit makes none of them again.
func (k keeper) gone(key contract.StateKey) string {
	if group, user, ok := platform.MemberOf(key); ok {
		return user + " is not in the group " + group + " now, and wskit does not add it."
	}
	if group, ok := strings.CutPrefix(string(key), string(platform.GroupKey(""))); ok {
		return "There is no group " + group + " now, and wskit makes none."
	}
	if name, ok := strings.CutPrefix(string(key), string(platform.HomeKey(""))); ok {
		return "wskit sees no home folder of " + name + " now and makes none."
	}
	name, ok := strings.CutPrefix(string(key), string(platform.UserKey("")))
	if !ok {
		return ""
	}
	home := k.System.Home(name)
	return "There is no account " + name + " now, and wskit makes none. " + k.seen("The folder "+home, home)
}

// seen says whether wskit sees the folder, named as what. When the look fails, it says so.
func (k keeper) seen(what, folder string) string {
	_, err := os.Lstat(k.Host.Path(folder))
	switch {
	case err == nil:
		return what + " is there, and it stays as it is."
	case errors.Is(err, fs.ErrNotExist):
		return what + " is not there."
	}
	return what + " stays as it is. wskit could not look at it: " + err.Error() + "."
}

// stays is the sentence about an account, a home folder, a group or a membership that is
// there, or "".
func (k keeper) stays(ctx context.Context, key contract.StateKey) (string, error) {
	if group, user, ok := platform.MemberOf(key); ok {
		g, found, err := k.Group(ctx, group)
		if err != nil || !found || !slices.Contains(g.Members, user) {
			return "", err //nolint:wrapcheck // it names the group
		}
		return "The membership of " + user + " in the group " + group + " stays. " + removesNone, nil
	}
	if group, ok := strings.CutPrefix(string(key), string(platform.GroupKey(""))); ok {
		_, found, err := k.Group(ctx, group)
		if err != nil || !found {
			return "", err //nolint:wrapcheck // it names the group
		}
		return "The group " + group + " stays, with its members. " + removesNone, nil
	}
	if name, ok := strings.CutPrefix(string(key), string(platform.UserKey(""))); ok {
		account, found, err := k.Account(ctx, name)
		if err != nil {
			return "", fmt.Errorf("accounts: %w", err)
		}
		if found {
			home := "The system names no home folder for it."
			if account.Home != "" {
				home = k.seen("Its home folder "+account.Home, account.Home)
			}
			return "The account " + name + " stays. The account keeps its access. An account with this name is there now. " +
				"wskit cannot tell whether it is the same one. " + home + " " + removesNone, nil
		}
		part, err := k.OnlyAPart(ctx, name)
		if err != nil || part == "" {
			return "", err //nolint:wrapcheck // it names the account
		}
		return "The account " + name + ", which is only half made, stays. " + part, nil
	}
	if name, ok := strings.CutPrefix(string(key), string(platform.HomeKey(""))); ok {
		account, found, err := k.Account(ctx, name)
		if err != nil || !found || account.Home == "" {
			return "", err //nolint:wrapcheck // it names the account
		}
		_, err = os.Lstat(k.Host.Path(account.Home))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return "", nil
		case err != nil:
			return "The home folder " + account.Home + " of " + name + " stays as it is, with its rights. wskit could not look at it: " + err.Error() + ". " + removesNone, nil
		}
		return "The home folder " + account.Home + " of " + name + " stays as it is, with its rights. " + removesNone, nil
	}
	return "", nil
}

// lastUndo holds the sentences of the last undo, one on each line.
func (k keeper) lastUndo() string { return path.Join(path.Dir(k.KeptFile()), "last-undo") }

// LastUndo are the sentences of the last undo about what stays.
func (k keeper) LastUndo(_ context.Context) ([]string, error) {
	text, err := k.Host.Text(k.lastUndo())
	if err != nil {
		return nil, fmt.Errorf("wskit could not read %s: %w", k.lastUndo(), err)
	}
	var out []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// Released keeps said of an undo in lastUndo. It adds the accounts among keys to the list of
// KeptFile, with the date and by what they were left. Each line is "user NAME DATE BY". When
// one of the two files cannot be written, it still writes the other one.
func (k keeper) Released(_ context.Context, by platform.LeftBy, keys []contract.StateKey, said []string) error {
	var last error
	if by == platform.LeftByUndo {
		if err := k.Remember(k.lastUndo(), strings.Join(said, "\n")+"\n"); err != nil {
			last = fmt.Errorf("wskit could not write %s: %w", k.lastUndo(), err)
		}
	}
	return errors.Join(last, k.keep(by, keys))
}

// keep adds the accounts among keys to the list of KeptFile.
func (k keeper) keep(by platform.LeftBy, keys []contract.StateKey) error {
	file := k.KeptFile()
	if info, err := os.Lstat(k.Host.Path(file)); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("wskit could not write %s: %w", file, errLinked)
	}
	text, err := k.Host.Text(file)
	if err != nil {
		return fmt.Errorf("wskit could not read %s: %w", file, err)
	}
	var lines []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	added := false
	for _, key := range keys {
		name, ok := strings.CutPrefix(string(key), string(platform.UserKey("")))
		if !ok || slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, keptUser+" "+name+" ") }) {
			continue
		}
		lines, added = append(lines, keptUser+" "+name+" "+time.Now().Format(dateForm)+" "+string(by)), true
	}
	if !added {
		return nil
	}
	return k.Remember(file, strings.Join(lines, "\n")+"\n") //nolint:wrapcheck // it names the file
}

// Remaining names each account of KeptFile while an account with its name is there. It gives
// no advice: wskit cannot tell whether it is the same account.
func (k keeper) Remaining(ctx context.Context) ([]string, error) {
	text, err := k.Host.Text(k.KeptFile())
	if err != nil {
		return nil, fmt.Errorf("accounts: %w", err)
	}
	var out []string
	for line := range strings.Lines(text) {
		words := strings.Fields(line)
		if len(words) != 4 || words[0] != keptUser {
			continue
		}
		_, found, err := k.Account(ctx, words[1])
		if err != nil {
			return nil, fmt.Errorf("accounts: %w", err)
		}
		if found {
			out = append(out, platform.LeftBy(words[3]).Noun()+" on "+words[2]+" left the account "+words[1]+
				". An account with this name is there now. wskit cannot tell whether it is the same one. "+
				"This list has names only. A new login can have the same number and home folder. "+
				"If you do not know for certain that a login is the one that wskit made, leave it alone.")
			continue
		}
		// The account is gone. Its home folder can still be there, and belong to somebody else.
		left, err := k.HomeWithoutAccount(ctx, words[1])
		if err != nil {
			return nil, fmt.Errorf("accounts: %w", err)
		}
		if left != "" {
			out = append(out, left+".")
		}
	}
	return out, nil
}
