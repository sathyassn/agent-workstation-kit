package platform

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ErrSignInOn reports a new account that somebody can sign in with, although the kit makes
// each one without that.
var ErrSignInOn = errors.New("the sign-in of the new account is not turned off")

var _ Keeper = (*Accounts)(nil)

// HalfMade knows the account of a CreateAccount that was cut off.
func (*Accounts) HalfMade(value string) bool { return value == accountUnfinished }

// OnlyAPart says how a person removes the account name, when the system has only a part of it.
// Otherwise it is "".
func (a *Accounts) OnlyAPart(ctx context.Context, name string) (string, error) {
	n, err := a.now(ctx)
	if err != nil || !slices.Contains(n.unfinished, name) {
		return "", err
	}
	return a.System.RemoveByHand(name, false), nil
}

// Keeps lets an account of an interrupted run stay for two reasons only. Its home holds a
// file that is not from a new home. Or the system does not let the kit look into the home or
// delete the account. The same holds for the home that the run made for an account that was
// there before.
//
// The account must then be harmless: no program of it runs, and nobody can sign in with it.
// The memberships and the groups of the run are gone before, because they came later.
func (a *Accounts) Keeps(ctx context.Context, key contract.StateKey, refused error) (Kept, error) {
	k, err := parseAccountKey(key)
	if err != nil {
		return Kept{}, err
	}
	n, err := a.now(ctx)
	if err != nil {
		return Kept{}, err
	}
	switch k.prefix {
	case homeKeyPrefix:
		account, found := n.user(k.user)
		if !found || account.Home == "" {
			return Kept{}, nil
		}
		reason, instead, err := a.keptHome(account.Home)
		if err != nil || reason == "" {
			return Kept{}, err
		}
		return Kept{Stays: fmt.Sprintf("The new home folder %s of %s stays, because %s. wskit does not remove it later.", account.Home, k.user, reason), Instead: instead}, nil
	case userKeyPrefix:
		return a.keepsAccount(ctx, k.user, n, errors.Is(refused, ErrAccountRefused))
	}
	return Kept{}, nil
}

func (a *Accounts) keepsAccount(ctx context.Context, name string, n accountsNow, refused bool) (Kept, error) {
	if cut, err := a.cutOff(ctx, name, n); err != nil || cut.taken != "" || cut.homeOnly {
		return Kept{}, err
	}
	const noDelete = "the system does not let wskit delete an account from here"
	what, reason, instead := "The account "+name+", which is only half made, stays", "", ""
	account, whole := n.user(name)
	if whole {
		if other, err := a.elsewhere(account, n); err != nil || other != "" {
			return Kept{}, err
		}
		var err error
		if reason, instead, err = a.keptHome(account.Home); err != nil {
			return Kept{}, err
		}
		what = "The new account " + name + " and its home " + account.Home + " stay"
	}
	if reason == "" {
		closed, err := a.closed(n)
		if err != nil {
			return Kept{}, err
		}
		if !refused && closed == "" {
			return Kept{}, nil
		}
		reason, instead = noDelete, a.System.LetLook()
	}
	if whole {
		first, err := a.signOutFirst(ctx, account)
		if err != nil {
			return Kept{}, err
		}
		if first != "" {
			return Kept{}, fmt.Errorf("%w: %s", ErrAccountInUse, first)
		}
	}
	off, err := a.System.SignInIsOff(ctx, a.Host, name)
	if err != nil {
		return Kept{}, fmt.Errorf("ask about the sign-in of %s: %w", name, err)
	}
	if !off {
		return Kept{}, fmt.Errorf("%w: %s stays, because %s. First an administrator turns the sign-in off: %s", ErrSignInOn, name, reason, a.System.TurnSignInOff(name))
	}
	return Kept{
		Stays: what + ", because " + reason + ". Nobody can sign in with it, it is in no group of wskit, and it has no right from wskit. " +
			"wskit does not remove it later. " + a.System.RemoveByHand(name, whole),
		Instead: instead,
	}, nil
}

// MemberOf returns the group and the account of a key of MemberKey. ok is false for every
// other key.
func MemberOf(key contract.StateKey) (group, user string, ok bool) {
	k, err := parseAccountKey(key)
	if err != nil || k.prefix != memberKeyPrefix {
		return "", "", false
	}
	return k.group, k.user, true
}

// SignOutFirst is what a person does while programs of account run, or "".
func (a *Accounts) SignOutFirst(ctx context.Context, account contract.AccountEntry) (string, error) {
	return a.signOutFirst(ctx, account)
}

// KeptFile lists the accounts and the home folders that an undo of wskit left for a person.
// Each line is "user NAME" or "home NAME".
func (a *Accounts) KeptFile() string {
	return path.Join(path.Dir(a.System.NumberFile()), "kept-accounts")
}

// LeftByCut reports that the closing of an interrupted run left the account name, as the list
// of KeptFile says.
func (a *Accounts) LeftByCut(name string) (bool, error) {
	text, err := a.Host.Text(a.KeptFile())
	if err != nil {
		return false, fmt.Errorf("read %s: %w", a.KeptFile(), err)
	}
	for line := range strings.Lines(text) {
		if words := strings.Fields(line); len(words) == 4 && words[0] == "user" && words[1] == name && words[3] == string(LeftByRollback) {
			return true, nil
		}
	}
	return false, nil
}

// Remember writes the small file name of the kit. It gets its name at the end, so there is
// never half a file.
func (a *Accounts) Remember(name, text string) error {
	if err := a.remember(name, text); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// OldRemoval names the file of a removal of the account name that was interrupted, and says
// what a person does about it. It is "" when there is no such file. Its content is not read:
// an empty, damaged or linked file gets the same answer as a whole one. This version writes no
// such file.
func (a *Accounts) OldRemoval(name string) (string, error) {
	file := a.goingFile(name)
	if _, err := os.Lstat(a.Host.Path(file)); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("look at %s: %w", file, err)
	}
	return "A removal by wskit was interrupted, and the file " + file + " is left of it. wskit changes nothing while that file is there. " +
		"A person looks at the file, decides what to do, and then deletes it. Then run the same command again.", nil
}

// keptHome says why the home folder home cannot go, and what a person can do about it.
func (a *Accounts) keptHome(home string) (reason, instead string, err error) {
	if home == "" {
		return "", "", nil
	}
	foreign, unseen, err := a.foreign(home)
	switch {
	case err != nil:
		return "", "", err
	case foreign != "":
		return "the home holds files that wskit did not make, such as " + foreign, "Move these files to another place.", nil
	case len(unseen) > 0:
		what := unseen[0]
		if more := len(unseen) - 1; more > 0 {
			what += " and " + strconv.Itoa(more) + " more"
		}
		return "the system does not let wskit look at " + what + " in it, and files of a person can be there", a.System.LetLook(), nil
	}
	return "", "", nil
}

// elsewhere says what outside of its home belongs to account, or whose number or home it
// has. "" is nothing.
func (a *Accounts) elsewhere(account contract.AccountEntry, n accountsNow) (string, error) {
	because := a.sharer(account, n)
	for _, name := range a.System.Elsewhere(account.Name) {
		info, err := os.Lstat(a.Host.Path(name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("look at %s: %w", name, err)
		}
		if err == nil && info.Size() > 0 {
			because = name + " belongs to it"
		}
	}
	return because, nil
}
