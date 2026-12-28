package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

const polkitRules = "/etc/polkit-1/rules.d/"

// handMade is the made-up machine of an accounts journey, once its lab is built.
type handMade struct {
	tools *platformtest.AccountTools
	on    accounts.Machine
}

// setUp makes by hand, as an administrator does in the settings of the system, what the part
// wants for the options of the journey: accounts first, then groups, memberships and the rights
// of the homes. It goes past the part, which writes none of them, and writes only what differs.
func (h *handMade) setUp(t *testing.T) {
	t.Helper()
	// The options of accountsJourney: bob in the group of viewers, and the other people in
	// the group of operators.
	setUpByHand(t, h.on, "agent-01", []string{"admin", "alice"}, []string{"bob"}, "admin", "alice", "bob")
}

// setUpByHand makes on the machine on what an administrator sets up by hand for the agent
// account agent and the people: their accounts, the two groups with operators and viewers,
// and homes that only their owners open. It writes only what differs.
func setUpByHand(t *testing.T, on accounts.Machine, agent string, operators, viewers []string, people ...string) { //nolint:unparam // each call names its agent account, as an administrator would
	t.Helper()
	var users, homes, members []contract.StateKey
	for _, name := range append([]string{agent}, people...) {
		users, homes = append(users, platform.UserKey(name)), append(homes, platform.HomeKey(name))
	}
	groups := []contract.StateKey{platform.GroupKey(accounts.OperatorsGroup(agent)), platform.GroupKey(accounts.ViewersGroup(agent))}
	for _, name := range operators {
		members = append(members, platform.MemberKey(accounts.OperatorsGroup(agent), name))
	}
	for _, name := range viewers {
		members = append(members, platform.MemberKey(accounts.ViewersGroup(agent), name))
	}
	// The part looks at the home of each login with only a role too, when the login is there.
	for _, name := range slices.Concat(operators, viewers) {
		home := platform.HomeKey(name)
		if slices.Contains(homes, home) {
			continue
		}
		if now, err := on.Accounts.Read(t.Context(), platform.UserKey(name)); err == nil && now.Value == platform.AccountPresent {
			homes = append(homes, home)
		}
	}
	for _, keys := range [][]contract.StateKey{users, groups, members, homes} {
		for _, key := range keys {
			value := platform.AccountPresent
			if slices.Contains(homes, key) {
				value = platform.PrivateHome
			}
			if now, err := on.Accounts.Read(t.Context(), key); err == nil && now.Value == value {
				continue
			}
			if err := on.Accounts.Write(t.Context(), key, contract.State{Value: value}); err != nil {
				t.Fatal(key, err)
			}
		}
	}
	if on.OS == accounts.OSLinux {
		// The rule for polkit, with the text of docs/accounts.md.
		writeLabFile(t, on.Host.Path(polkitRules+"10-wskit-agent.rules"), string(accounts.PolkitRule(agent)))
	}
}

// accountsJourney is a machine with one administrator before the kit. earlier are
// commands that somebody ran on it.
func accountsJourney(t *testing.T, mac bool, earlier ...[]string) journey {
	t.Helper()
	j, _ := accountsJourneyBy(t, mac, false, earlier...)
	return j
}

// accountsJourneyBy is accountsJourney, and the made-up machine. With byHand, an administrator
// has set up by hand everything that the options of the journey name, before the kit.
func accountsJourneyBy(t *testing.T, mac, byHand bool, earlier ...[]string) (journey, *handMade) {
	t.Helper()
	made := &handMade{}
	j := journey{
		part: func(l *partsLab) managedPart {
			tools, err := platformtest.NewAccountTools(l.root, mac)
			if err != nil {
				t.Fatal(err)
			}
			for _, argv := range earlier {
				if res, err := tools.Run(t.Context(), platform.ExecSpec{Argv: argv}); err != nil || res.ExitCode != 0 {
					t.Fatal(res, err)
				}
			}
			answer := toolsOf(tools)
			l.settings = tools.State
			l.command = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
				tools.HideMarks(!l.admin)
				return answer(ctx, spec)
			}
			host := labHost(l)
			host.Owner = tools.Owner
			on := accounts.Machine{
				OS: accounts.OSLinux, Accounts: linux.NewAccounts(host),
				Host: host, Dir: "/var/lib/agent-workstation-kit/parts/accounts",
				Administrator: func() bool { return l.admin },
			}
			sel := planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
			if mac {
				on.OS, on.Accounts = accounts.OSMacOS, darwin.NewAccounts(host)
				sel.Platform = "macos-26"
			}
			made.tools, made.on = tools, on
			if byHand {
				// Each start of the machine comes here again. setUp then finds everything in
				// place and writes nothing.
				made.setUp(t)
			}
			return managedPart{
				id: contract.UnitAccounts, keys: accounts.Keys(), accounts: true, check: accounts.CheckOptions, sel: sel,
				new: func() (*managed.Unit, error) { return accounts.NewOn(on) },
			}
		},
		config: "topology = 'separate'\n[accounts]\nsetup = 'admin'\nagent = 'agent-01'\npeople = ['admin', 'alice', 'bob']\nviewers = ['bob']\n",
	}
	j.stays = []string{darwin.NewAccounts(platform.HostReader{}).System.NumberFile()}
	if !mac {
		j.before = map[string]string{polkitRules + "50-default.rules": "// of the system\n"}
		j.stays = []string{linux.NewAccounts(platform.HostReader{}).System.NumberFile()}
	}
	return j, made
}

// systems runs test once for a Mac and once for Ubuntu.
func systems(t *testing.T, test func(t *testing.T, mac bool)) {
	t.Helper()
	for name, mac := range map[string]bool{"Mac": true, "Ubuntu": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, mac)
		})
	}
}

// logins is what the part never changes: every account and group, every home folder with
// its rights, and the rules for polkit.
func logins(t *testing.T, j journey, lab *partsLab) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, text := range j.machine(t, lab) {
		for _, prefix := range []string{"settings", "/home/", "/Users/", "/etc/passwd", "/etc/group", "/etc/shadow", "/etc/gshadow", polkitRules} {
			if strings.HasPrefix(name, prefix) {
				out[name] = text
			}
		}
	}
	return out
}

// The preview lists what is missing, in words, and changes nothing. It shows no command that
// changes a login, and nobody can apply it.
func TestThePreviewOfAccountsListsWhatIsMissing(t *testing.T) {
	t.Parallel()
	systems(t, func(t *testing.T, mac bool) {
		j := accountsJourney(t, mac)
		lab, id := j.lab(t)
		apply := append([]string{id.String(), "apply"}, j.withConfig(t)...)
		before := j.machine(t, lab)
		text := lab.want(t, contract.ExitDone, "Blocked: This is missing or different: ", apply...)
		says(t, text, "There is no account agent-01.", "There is no account alice.", "There is no group "+accounts.ViewersGroup("agent-01")+".",
			"An administrator sets it up in the settings of the system, as docs/accounts.md says.")
		for _, command := range []string{"sudo", "dscl", "useradd", "adduser", "usermod", "gpasswd", "dseditgroup", "chmod", "passwd"} {
			if strings.Contains(text, command) {
				t.Errorf("the preview shows the command %s:\n%s", command, text)
			}
		}
		if doc := lab.preview(t, apply...); len(doc.BlockedBy) == 0 || doc.ApprovalPhrase != "" {
			t.Errorf("preview = %+v", doc)
		}
		assertMachine(t, "after the preview", j.machine(t, lab), before)
	})
}

// A home folder that others may open blocks the preview too, and the part leaves its rights.
func TestThePreviewOfAccountsNamesAnOpenHome(t *testing.T) {
	t.Parallel()
	systems(t, func(t *testing.T, mac bool) {
		j, made := accountsJourneyBy(t, mac, true)
		lab, id := j.lab(t)
		home := filepath.Join(lab.root, made.on.Accounts.System.Home("alice"))
		if err := os.Chmod(home, 0o755); err != nil { //nolint:gosec // a home folder that others may open
			t.Fatal(err)
		}
		before := logins(t, j, lab)
		lab.want(t, contract.ExitDone, "Blocked: This is missing or different: The home folder of alice has the rights 0755, and only its owner may open it (0700).",
			append([]string{id.String(), "apply"}, j.withConfig(t)...)...)
		assertMachine(t, "after the preview", logins(t, j, lab), before)
	})
}

// When an administrator has set up everything by hand, the part goes on. Its apply and its
// undo write to no account, group, membership or home folder, and not to the rule for polkit,
// which the administrator put in place too. After the apply, verify and status look again
// (point 3 of the outside read): a home that somebody opened makes both fail with the sentence.
func TestThePartOfAccountsWritesNoLogin(t *testing.T) {
	t.Parallel()
	systems(t, func(t *testing.T, mac bool) {
		j, made := accountsJourneyBy(t, mac, true)
		lab, id := j.lab(t)
		unit := id.String()
		apply := append([]string{unit, "apply"}, j.withConfig(t)...)
		before := logins(t, j, lab)
		if _, ok := before[polkitRules+"10-wskit-agent.rules"]; !mac && !ok {
			t.Fatal("the administrator put no rule for polkit in place")
		}
		doc := lab.preview(t, apply...)
		// The apply writes the record of wskit, so it needs an approval value also when nothing
		// is missing.
		if len(doc.BlockedBy) != 0 || doc.ApprovalPhrase == "" {
			t.Fatalf("preview = %+v", doc)
		}
		lab.want(t, contract.ExitDone, "is applied and checked", unit, "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
		assertMachine(t, "after the apply", logins(t, j, lab), before)

		home := filepath.Join(lab.root, made.on.Accounts.System.Home("alice"))
		if err := os.Chmod(home, 0o755); err != nil { //nolint:gosec // a home folder that others may open
			t.Fatal(err)
		}
		const opened = "The home folder of alice has the rights 0755, and only its owner may open it (0700)."
		if code, text := lab.run(t, unit, "verify"); code == contract.ExitDone || !strings.Contains(text, opened) {
			t.Errorf("verify after somebody opened a home = %d %q", code, text)
		}
		if _, text := lab.run(t, unit, "status"); !strings.Contains(text, opened) {
			t.Errorf("status after somebody opened a home = %q", text)
		}
		if err := os.Chmod(home, 0o700); err != nil { //nolint:gosec // a home folder that only its owner opens, as the check wants
			t.Fatal(err)
		}

		undo := lab.preview(t, unit, "revert")
		lab.want(t, contract.ExitDone, "is undone", unit, "revert", "--apply", "--approve-plan", undo.ApprovalPhrase)
		assertMachine(t, "after the undo", logins(t, j, lab), before)
	})
}

// An apply or an undo that was cut off is closed, and the closing writes to no account, group,
// membership or home folder either.
func TestAClosedRunOfAccountsWritesNoLogin(t *testing.T) {
	t.Parallel()
	j, _ := accountsJourneyBy(t, false, true)
	lab, id := j.lab(t)
	unit := id.String()
	apply := append([]string{unit, "apply"}, j.withConfig(t)...)
	approved := func() []string {
		return []string{unit, "apply", "--apply", "--approve-plan", lab.preview(t, apply...).ApprovalPhrase}
	}
	before := logins(t, j, lab)
	for changes := 1; changes < mostCuts; changes++ {
		if !lab.tryCutOff(t, changes, approved()...) {
			break
		}
		code, text := lab.run(t, approved()...)
		closed := code == contract.ExitDone && strings.Contains(text, "is closed")
		closedWithRest := code == contract.ExitFailed && strings.Contains(text, "the run is closed, but this stays:")
		if !closed && !closedWithRest {
			t.Fatalf("after cut %d the closing = %d %q", changes, code, text)
		}
		assertMachine(t, fmt.Sprintf("after cut %d of the apply", changes), logins(t, j, lab), before)
	}
	// The last apply was not cut off, so the part is applied.
	for changes := 1; changes < mostCuts; changes++ {
		revert := []string{unit, "revert", "--apply", "--approve-plan", lab.preview(t, unit, "revert").ApprovalPhrase}
		if !lab.tryCutOff(t, changes, revert...) {
			break
		}
		lab.want(t, contract.ExitDone, "is undone", revert...)
		assertMachine(t, fmt.Sprintf("after cut %d of the undo", changes), logins(t, j, lab), before)
		lab.want(t, contract.ExitDone, "is applied and checked", approved()...)
	}
	assertMachine(t, "at the end", logins(t, j, lab), before)
}

func TestAccountsNeedTheirNames(t *testing.T) {
	t.Parallel()
	lab, id := accountsJourney(t, false).lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	for _, tc := range []struct{ options, want string }{
		{"agent = 'agent-01'\n", "accounts.admin: name the account of the administrator"},
		{"setup = 'admin'\nagent = 'agent-01'\nviewers = ['agent-01']\n", "accounts.viewers: agent-01 is the account of the agents"},
		{"viewer = ['alice']\n", "unknown TOML keys"},
	} {
		writeLabFile(t, file, "topology = 'separate'\n[accounts]\n"+tc.options)
		lab.want(t, contract.ExitRefused, tc.want, id.String(), "apply", "--config", file)
	}
}
