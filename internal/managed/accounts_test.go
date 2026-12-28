package managed_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const nameKey = contract.ConfigKey("lab.account")

// newAccountLab is a machine whose part wants an account, a group and a
// membership. Their names come from the options.
func newAccountLab(t *testing.T, mac bool) (l *lab, tools *platformtest.AccountTools) {
	t.Helper()
	l = newLab(t)
	tools, err := platformtest.NewAccountTools(l.root, mac)
	if err != nil {
		t.Fatal(err)
	}
	accounts := linux.NewAccounts(tools.Host())
	if mac {
		accounts = darwin.NewAccounts(tools.Host())
	}
	l.tools, l.accounts = tools, accounts
	l.want = func(in contract.Inputs) managed.Want {
		name := in.Config[nameKey]
		present := func(key contract.StateKey, label string) managed.Setting {
			return managed.Setting{Provider: accounts, Key: key, Value: platform.AccountPresent, Label: label}
		}
		return managed.Want{Settings: []managed.Setting{
			present(platform.UserKey(name), "Account "+name),
			present(platform.GroupKey(name+"-operators"), "Group "+name+"-operators"),
			present(platform.MemberKey(name+"-operators", "admin"), "admin in "+name+"-operators"),
			present(platform.MemberKey(name+"-operators", name), name+" in "+name+"-operators"),
		}}
	}
	return l, tools
}

func named(name string) contract.Inputs {
	in := inputs("")
	in.Config = map[contract.ConfigKey]string{nameKey: name}
	return in
}

func TestAccountsFromTheOptions(t *testing.T) {
	t.Parallel()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, tools := newAccountLab(t, mac)
			before, accounts := l.state(t), tools.State()
			l.mustApply(t, named("agent-01"))
			if again := l.changedTargets(t, named("agent-01")); len(again) != 0 {
				t.Errorf("a second apply changes %q", again)
			}
			// Another name takes the first account back.
			l.mustApply(t, named("agent-02"))
			if s := tools.State(); strings.Contains(s, "agent-01") || !strings.Contains(s, "agent-02") {
				t.Errorf("accounts = %s", s)
			}
			if err := l.undo(t); err != nil {
				t.Fatalf("undo: %v", err)
			}
			assertSame(t, l.state(t), before)
			if got := tools.State(); got != accounts {
				t.Errorf("accounts = %s, want %s", got, accounts)
			}
		})
	}
}

// An undo keeps an account with files of somebody and says so. Everything else
// goes.
func TestTheUndoKeepsAnAccountWithFiles(t *testing.T) {
	t.Parallel()
	l, tools := newAccountLab(t, false)
	const agent = "agent-01"
	const home = "/home/" + agent
	l.mustApply(t, named(agent))
	work := filepath.Join(l.root, home, "work.txt")
	if err := os.WriteFile(work, []byte("hours of work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const stays = "  The account agent-01 and its home " + home + " stay, because its home holds files that wskit did not make, such as work.txt."
	notes, err := l.unit(t).UndoNotes(t.Context())
	if err != nil || !slices.Contains(notes, stays) || strings.Contains(strings.Join(notes, "\n"), "Account agent-01: now") {
		t.Errorf("notes = %q, %v", notes, err)
	}
	// Another reason with the same changes is another plan, with its own text.
	u, r := l.unit(t), contract.Receipt{Unit: contract.UnitFirewall}
	first, _, err := u.PlanRevert(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.root, home, "earlier.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	second, _, err := u.PlanRevert(t.Context(), r)
	if err != nil || !slices.Equal(first.Changes, second.Changes) || first.ID == second.ID {
		t.Errorf("undo plans %s and %s, %v, want the same changes and other IDs", first.ID, second.ID, err)
	}
	if notes, err := u.UndoPlanNotes(first); err != nil || !slices.Contains(notes, stays) {
		t.Errorf("notes of the first undo = %q, %v", notes, err)
	}
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if data, err := os.ReadFile(work); err != nil || string(data) != "hours of work\n" { //nolint:gosec // below the test's own folder
		t.Errorf("the work is gone: %q, %v", data, err)
	}
	if s := tools.State(); !strings.Contains(s, "user agent-01") || strings.Contains(s, "operators") {
		t.Errorf("accounts = %s", s)
	}
}

func TestTheUndoWaitsForAnAccountInUse(t *testing.T) {
	t.Parallel()
	l, tools := newAccountLab(t, false)
	before := l.state(t)
	l.mustApply(t, named("agent-01"))
	now := l.state(t)
	tools.SetInUse("agent-01")
	if step, err := l.unit(t).UndoStep(t.Context()); err != nil || !strings.Contains(step, "Sign agent-01 out") {
		t.Errorf("step = %q, %v", step, err)
	}
	// A preview can still show what the undo does after the step.
	u := l.unit(t)
	plan, _, err := u.PlanRevert(t.Context(), contract.Receipt{Unit: contract.UnitFirewall})
	if err != nil {
		t.Fatalf("plan the undo before the step: %v", err)
	}
	if notes, err := u.UndoPlanNotes(plan); err != nil || !strings.Contains(strings.Join(notes, "\n"), "Account agent-01: now present") {
		t.Errorf("notes = %q, %v", notes, err)
	}
	if err := l.undo(t); !errors.Is(err, managed.ErrPersonFirst) {
		t.Errorf("undo = %v, want %v", err, managed.ErrPersonFirst)
	}
	assertSame(t, l.state(t), now)
	tools.SetInUse()
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	assertSame(t, l.state(t), before)
}

// When a later step fails, the new account goes again.
func TestAFailedApplyLeavesNoAccount(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mac  bool
		fail string
	}{
		"Ubuntu": {false, "/usr/bin/gpasswd --add agent-01"}, "Mac": {true, "/usr/sbin/dseditgroup -o edit -n . -a agent-01"},
		"Mac, no home": {true, "/usr/sbin/createhomedir"},
	} {
		l, tools := newAccountLab(t, tc.mac)
		before, accounts := l.state(t), tools.State()
		tools.FailAt(tc.fail)
		if err := l.apply(t, named("agent-01")); !errors.Is(err, platform.ErrProviderCommandFailed) {
			t.Errorf("%s: apply = %v", name, err)
		}
		assertSame(t, l.state(t), before)
		if got := tools.State(); got != accounts {
			t.Errorf("%s: accounts = %s, want %s", name, got, accounts)
		}
	}
}
