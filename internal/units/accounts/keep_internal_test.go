package accounts

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// Each way into the provider of the part leaves an account, its home folder with its rights,
// a group and a membership as they are, and says so without a command. The status names the
// account later without advice.
func TestTheProviderOfThePartDeletesNothing(t *testing.T) {
	t.Parallel()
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
			k := keeper{linux.NewAccounts(tools.Host())}
			home := "/home/alice"
			if mac {
				k, home = keeper{darwin.NewAccounts(tools.Host())}, "/Users/alice"
			}
			keys := []contract.StateKey{platform.UserKey("alice"), platform.GroupKey("lab"), platform.MemberKey("lab", "alice"), platform.GroupKey("empty")}
			// An administrator made them by hand.
			for _, key := range keys {
				if err := k.Accounts.Write(t.Context(), key, contract.State{Value: platform.AccountPresent}); err != nil {
					t.Fatal(err)
				}
			}
			before := tools.State()
			for _, key := range append(keys, platform.HomeKey("alice")) {
				stays, first, err := k.CanGo(t.Context(), key, []contract.StateKey{key})
				if err != nil || stays == "" || first != "" {
					t.Errorf("CanGo(%s) = %q, %q, %v", key, stays, first, err)
				}
				kept, err := k.Keeps(t.Context(), key, nil)
				if err != nil || kept.Stays == "" || kept.Instead != "" {
					t.Errorf("Keeps(%s) = %+v, %v", key, kept, err)
				}
				if err := k.Unset(t.Context(), key); !errors.Is(err, ErrByHand) {
					t.Errorf("Unset(%s) = %v", key, err)
				}
				for _, text := range []string{stays, kept.Stays} {
					if strings.Contains(text, "sudo") || strings.Contains(text, "-delete") || strings.Contains(text, "lock") {
						t.Errorf("%s: the text gives a command: %s", key, text)
					}
				}
			}
			if got := tools.State(); got != before {
				t.Errorf("the accounts are\n%s\nwant\n%s", got, before)
			}
			if _, err := os.Stat(filepath.Join(root, home)); err != nil {
				t.Errorf("the home of alice: %v", err)
			}
			for _, change := range tools.Changes() {
				for _, removal := range []string{"userdel", "groupdel", "-delete", "--delete", " -d alice ", "-o delete"} {
					if strings.Contains(change, removal) {
						t.Errorf("the provider ran %s", change)
					}
				}
			}

			said := []string{"The account alice stays.", "The group lab stays, with its members."}
			if err := k.Released(t.Context(), platform.LeftByUndo, []contract.StateKey{platform.UserKey("alice"), platform.GroupKey("lab")}, said); err != nil {
				t.Fatal(err)
			}
			if got, err := k.LastUndo(t.Context()); err != nil || !slices.Equal(got, said) {
				t.Errorf("last undo = %q, %v", got, err)
			}
			left, err := k.Remaining(t.Context())
			if err != nil || len(left) != 1 || !strings.HasPrefix(left[0], "An undo on ") ||
				!strings.HasSuffix(left[0], " left the account alice. An account with this name is there now. wskit cannot tell whether it is the same one. "+
					"This list has names only. A new login can have the same number and home folder. "+
					"If you do not know for certain that a login is the one that wskit made, leave it alone.") {
				t.Errorf("remaining = %q, %v", left, err)
			}
		})
	}
}

// The closing of an interrupted run left alice on a Mac without the mark of a sign-in that is
// off. The next preview gives it no home folder and no group, and says what to look at. When
// the mark is there, the preview goes on.
func TestALoginLeftByACutGetsNothingUntilItsSignInIsOff(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools, err := platformtest.NewAccountTools(root, true)
	if err != nil {
		t.Fatal(err)
	}
	m := Machine{OS: OSMacOS, Accounts: darwin.NewAccounts(tools.Host()), Host: tools.Host(), Dir: "/var/lib/agent-workstation-kit/parts/accounts"}
	tools.LoseMarks()
	if err := m.Accounts.Write(t.Context(), platform.UserKey("alice"), contract.State{Value: platform.AccountPresent}); !errors.Is(err, darwin.ErrSignInNotOff) {
		t.Fatalf("write without the mark = %v", err)
	}
	if err := (keeper{m.Accounts}).Released(t.Context(), platform.LeftByRollback, []contract.StateKey{platform.UserKey("alice")}, nil); err != nil {
		t.Fatal(err)
	}
	in := contract.Inputs{Config: map[contract.ConfigKey]string{ConfigKeyAdmin: "admin", ConfigKeyAgent: "agent-01", ConfigKeyPeople: "alice"}}
	none := func() ([]contract.StateKey, error) { return nil, nil }
	const open = "The account alice is left of an interrupted run, and macOS does not show that its sign-in is off. wskit gives it no home folder and no group until that is so."
	// A blocked preview saves no plan, so no apply writes anything.
	want, err := m.want(t.Context(), in, none)
	if err != nil || !strings.Contains(strings.Join(want.Blocked, "\n"), open) {
		t.Errorf("want = %q, %v", want.Blocked, err)
	}
	tools.SetPassword("alice", false) // the mark of a sign-in that is off, as an administrator sets it
	if want, err = m.want(t.Context(), in, none); err != nil || strings.Contains(strings.Join(want.Blocked, "\n"), "interrupted run") {
		t.Errorf("want with the mark = %q, %v", want.Blocked, err)
	}
}

// machineOf is a made-up machine of one system with the part on it.
func machineOf(t *testing.T, mac bool) (*platformtest.AccountTools, Machine) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools, err := platformtest.NewAccountTools(root, mac)
	if err != nil {
		t.Fatal(err)
	}
	m := Machine{OS: OSLinux, Accounts: linux.NewAccounts(tools.Host()), Host: tools.Host(), Dir: "/var/lib/agent-workstation-kit/parts/accounts"}
	if mac {
		m.OS, m.Accounts = OSMacOS, darwin.NewAccounts(tools.Host())
	}
	return tools, m
}

// Every write of the accounts provider of the part is refused, on both systems: apply,
// rollback, undo, the undo that goes on after a cut, and the closing of an interrupted run of an
// earlier version all come through it. Nothing on the machine changes.
func TestEveryWriteOfThePartIsRefused(t *testing.T) {
	t.Parallel()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tools, m := machineOf(t, mac)
			k := keeper{m.Accounts}
			// An administrator made alice and the group lab by hand.
			for _, key := range []contract.StateKey{platform.UserKey("alice"), platform.GroupKey("lab"), platform.MemberKey("lab", "alice")} {
				if err := m.Accounts.Write(t.Context(), key, contract.State{Value: platform.AccountPresent}); err != nil {
					t.Fatal(err)
				}
			}
			before, made := tools.State(), len(tools.Changes())
			for _, tc := range []struct {
				key   contract.StateKey
				value string
			}{
				{platform.UserKey("bob"), platform.AccountPresent},
				{platform.UserKey("alice"), platform.AccountPresent},
				{platform.GroupKey("team"), platform.AccountPresent},
				{platform.MemberKey("lab", "admin"), platform.AccountPresent},
				{platform.HomeKey("alice"), "0755"},
				{platform.HomeKey("alice"), platform.PrivateHome},
			} {
				if err := k.Write(t.Context(), tc.key, contract.State{Value: tc.value}); !errors.Is(err, ErrByHand) {
					t.Errorf("write %s = %v", tc.key, err)
				}
				if err := k.Unset(t.Context(), tc.key); !errors.Is(err, ErrByHand) {
					t.Errorf("unset %s = %v", tc.key, err)
				}
			}
			// The rollback of an apply of an earlier version that made alice and her group.
			u, err := NewOn(m)
			if err != nil {
				t.Fatal(err)
			}
			p, ok := u.Providers()[1].(interface {
				contract.StateProvider
				Restore(ctx context.Context, from contract.Snapshot) error
			})
			if !ok {
				t.Fatal("the provider of the accounts cannot restore")
			}
			data := fmt.Sprintf(`{"keys":[{"key":%q,"before":null,"writes":[""]},{"key":%q,"before":null,"writes":[""]},{"key":%q,"before":"0755","writes":[""]}]}`,
				platform.UserKey("alice"), platform.MemberKey("lab", "alice"), platform.HomeKey("alice"))
			if err := p.Restore(t.Context(), contract.Snapshot{Provider: p.Name(), Data: []byte(data)}); err != nil && !errors.As(err, new(*platform.KeptError)) {
				t.Errorf("rollback = %v", err)
			}
			if got := tools.State(); got != before || len(tools.Changes()) != made {
				t.Errorf("the part changed the accounts: %q", tools.Changes()[made:])
			}
		})
	}
}

// The preview only looks. When the accounts of the plan are there, with their homes, rights,
// groups and memberships, there is nothing to block. A missing account or a home that others
// may open blocks it with one list, and no command.
func TestThePreviewOnlyLooks(t *testing.T) {
	t.Parallel()
	in := contract.Inputs{Config: map[contract.ConfigKey]string{ConfigKeyAdmin: "admin", ConfigKeyAgent: "agent-01", ConfigKeyPeople: "alice"}}
	none := func() ([]contract.StateKey, error) { return nil, nil }
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tools, m := machineOf(t, mac)
			want, err := m.want(t.Context(), in, none)
			if err != nil {
				t.Fatal(err)
			}
			blocked := strings.Join(want.Blocked, "\n")
			if !strings.Contains(blocked, "This is missing or different: ") || !strings.Contains(blocked, "There is no account alice.") ||
				!strings.Contains(blocked, "An administrator sets it up in the settings of the system, as docs/accounts.md says.") {
				t.Errorf("blocked = %s", blocked)
			}
			if text := blocked + strings.Join(want.Notes, "\n"); strings.Contains(text, "sudo") || strings.Contains(text, "dscl ") || strings.Contains(text, "useradd") {
				t.Errorf("the preview shows a command: %s", text)
			}
			// An administrator sets up everything of the plan by hand: accounts first, then
			// groups, memberships and the rights of the homes.
			for _, kind := range []string{"user", "group", "member", "home"} {
				for _, s := range want.Settings {
					_, _, member := platform.MemberOf(s.Key)
					is := map[string]bool{
						"user":   strings.HasPrefix(string(s.Key), string(platform.UserKey(""))),
						"group":  strings.HasPrefix(string(s.Key), string(platform.GroupKey(""))),
						"member": member,
						"home":   strings.HasPrefix(string(s.Key), string(platform.HomeKey(""))),
					}[kind]
					if is {
						if err := m.Accounts.Write(t.Context(), s.Key, contract.State{Value: s.Value}); err != nil {
							t.Fatal(s.Key, err)
						}
					}
				}
			}
			if want, err = m.want(t.Context(), in, none); err != nil || len(want.Blocked) != 0 {
				t.Errorf("all is there, and the preview is blocked: %q, %v", want.Blocked, err)
			}
			home := filepath.Join(tools.Root, m.Accounts.System.Home("alice"))
			if err := os.Chmod(home, 0o755); err != nil { //nolint:gosec // a home folder that others may open
				t.Fatal(err)
			}
			if want, err = m.want(t.Context(), in, none); err != nil || !strings.Contains(strings.Join(want.Blocked, "\n"), "The home folder of alice has the rights 0755, and only its owner may open it (0700).") {
				t.Errorf("a home that others may open: %q, %v", want.Blocked, err)
			}
		})
	}
}

// The list of the last undo cannot be written. The undo still writes the list of KeptFile and
// says what failed, so that it can close with a warning.
func TestAnUndoListThatCannotBeWrittenKeepsTheOtherList(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools, err := platformtest.NewAccountTools(root, false)
	if err != nil {
		t.Fatal(err)
	}
	k := keeper{linux.NewAccounts(tools.Host())}
	if err := k.Accounts.Write(t.Context(), platform.UserKey("alice"), contract.State{Value: platform.AccountPresent}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, k.lastUndo()), 0o700); err != nil {
		t.Fatal(err)
	}
	err = k.Released(t.Context(), platform.LeftByUndo, []contract.StateKey{platform.UserKey("alice")}, []string{"The account alice stays."})
	if err == nil || !strings.Contains(err.Error(), "wskit could not write "+k.lastUndo()) {
		t.Errorf("released = %v", err)
	}
	if left, err := k.Remaining(t.Context()); err != nil || len(left) != 1 {
		t.Errorf("remaining = %q, %v", left, err)
	}
}

// An interrupted run of an earlier version took the account alice away, and its home folder
// stayed without an owner. The rollback makes no account again: the run is closed, and the
// folder stays and is named.
func TestTheRollbackMakesNoAccountAgain(t *testing.T) {
	t.Parallel()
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
			m := Machine{OS: OSLinux, Accounts: linux.NewAccounts(tools.Host()), Host: tools.Host(), Dir: "/var/lib/agent-workstation-kit/parts/accounts"}
			home, removal := "/home/alice", []string{"/usr/sbin/userdel", "alice"}
			if mac {
				m.OS, m.Accounts = OSMacOS, darwin.NewAccounts(tools.Host())
				home, removal = "/Users/alice", []string{"/usr/bin/dscl", ".", "-delete", "/Users/alice"}
			}
			if err := m.Accounts.Write(t.Context(), platform.UserKey("alice"), contract.State{Value: platform.AccountPresent}); err != nil {
				t.Fatal(err)
			}
			if res, err := tools.Run(t.Context(), platform.ExecSpec{Argv: removal}); err != nil || res.ExitCode != 0 {
				t.Fatal(res, err)
			}
			u, err := NewOn(m)
			if err != nil {
				t.Fatal(err)
			}
			p, ok := u.Providers()[1].(interface {
				contract.StateProvider
				Restore(ctx context.Context, from contract.Snapshot) error
			})
			if !ok {
				t.Fatal("the provider of the accounts cannot restore")
			}
			before, made := tools.State(), len(tools.Changes())
			data := fmt.Sprintf(`{"keys":[{"key":%q,"before":%q,"writes":[""]}]}`, platform.UserKey("alice"), platform.AccountPresent)
			err = p.Restore(t.Context(), contract.Snapshot{Provider: p.Name(), Data: []byte(data)})
			var kept *platform.KeptError
			if !errors.As(err, &kept) || !strings.Contains(strings.Join(kept.Kept, "\n"),
				"There is no account alice now, and wskit makes none. The folder "+home+" is there, and it stays as it is.") {
				t.Errorf("restore = %v", err)
			}
			if got := tools.State(); got != before || len(tools.Changes()) != made {
				t.Errorf("the rollback changed the accounts: %q", tools.Changes()[made:])
			}
			if _, err := os.Stat(filepath.Join(root, home)); err != nil {
				t.Errorf("the home of alice: %v", err)
			}
		})
	}
}

// byHandInputs are the options of the tests below: the agent account, the administrator, and
// alice, who is an operator because no option names the operators.
func byHandInputs() contract.Inputs {
	return contract.Inputs{Config: map[contract.ConfigKey]string{ConfigKeyAdmin: "admin", ConfigKeyAgent: "agent-01", ConfigKeyPeople: "alice"}}
}

func noneMade() ([]contract.StateKey, error) { return nil, nil }

// setUpWanted sets up by hand every account, group, membership and home that the part wants,
// as an administrator does: accounts first, then groups, memberships and the rights of homes.
func setUpWanted(t *testing.T, m Machine, in contract.Inputs) {
	t.Helper()
	want, err := m.want(t.Context(), in, noneMade)
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []contract.StateKey{platform.UserKey(""), platform.GroupKey(""), platform.MemberKey("", ""), platform.HomeKey("")} {
		for _, s := range want.Settings {
			_, _, member := platform.MemberOf(s.Key)
			is := strings.HasPrefix(string(s.Key), string(prefix)) && !member
			if prefix == platform.MemberKey("", "") {
				is = member
			}
			if is {
				if err := m.Accounts.Write(t.Context(), s.Key, contract.State{Value: s.Value}); err != nil {
					t.Fatal(s.Key, err)
				}
			}
		}
	}
}

// blockedBy is what blocks the preview now, in one text.
func blockedBy(t *testing.T, m Machine, in contract.Inputs) (string, []string) {
	t.Helper()
	want, err := m.want(t.Context(), in, noneMade)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, f := range want.Files {
		files = append(files, f.Path+"="+string(f.Data))
	}
	return strings.Join(want.Blocked, "\n"), files
}

// Point 1 of the outside read: the part writes the rule for polkit no longer. A missing rule
// blocks, another text blocks, and the text of an earlier version counts. The part then wants
// the file exactly as it is, so the engine never writes it. The page shows the whole text.
func TestTheRuleForPolkitIsPutInPlaceByHand(t *testing.T) {
	t.Parallel()
	tools, m := machineOf(t, false)
	in := byHandInputs()
	rule := filepath.Join(tools.Root, rulePath)
	if err := os.MkdirAll(filepath.Dir(rule), 0o755); err != nil { //nolint:gosec // as polkit has it
		t.Fatal(err)
	}
	setUpWanted(t, m, in)
	if blocked, files := blockedBy(t, m, in); !strings.Contains(blocked, "The file /etc/polkit-1/rules.d/10-wskit-agent.rules is missing.") || len(files) != 0 {
		t.Errorf("without the rule: blocked = %q, files = %q", blocked, files)
	}
	earlier := strings.Replace(string(PolkitRule("agent-01")), "// An administrator puts this file in place by hand. wskit only checks it.",
		"// wskit wrote this file. An undo leaves it.", 1)
	first := strings.Replace(string(PolkitRule("agent-01")), "// An administrator puts this file in place by hand. wskit only checks it.",
		"// Written by wskit (accounts). The undo of accounts removes it.", 1)
	for name, tc := range map[string]struct{ text, blocks string }{
		"the text of the page":           {string(PolkitRule("agent-01")), ""},
		"the text of an earlier version": {earlier, ""},
		"the text of the first version":  {first, ""},
		// Only the exact texts pass, byte for byte. wskit reads no comment and no line.
		"another comment above":                {"// mine\n" + string(PolkitRule("agent-01")), "is not the rule for agent-01"},
		"an earlier text with another comment": {strings.Replace(earlier, "An undo leaves it.", "Keep it.", 1), "is not the rule for agent-01"},
		"one more empty line":                  {string(PolkitRule("agent-01")) + "\n", "is not the rule for agent-01"},
		"spaces changed inside":                {strings.Replace(string(PolkitRule("agent-01")), "  var denied", "    var denied", 1), "is not the rule for agent-01"},
		"another account":                      {string(PolkitRule("agent-02")), "is not the rule for agent-01 that docs/accounts.md shows"},
		"another rule":                         {"polkit.addRule(function () { return polkit.Result.YES; });\n", "is not the rule for agent-01"},
		"code before the rule":                 {"polkit.addRule(function () { return polkit.Result.YES; });\n" + string(PolkitRule("agent-01")), "is not the rule for agent-01"},
	} {
		if err := os.WriteFile(rule, []byte(tc.text), 0o644); err != nil { //nolint:gosec // as polkit reads it
			t.Fatal(err)
		}
		blocked, files := blockedBy(t, m, in)
		// The part never wants the file, so the engine has nothing to write.
		switch {
		case len(files) != 0:
			t.Errorf("%s: the part wants the files %q", name, files)
		case tc.blocks == "" && blocked != "":
			t.Errorf("%s: blocked = %q", name, blocked)
		case tc.blocks != "" && !strings.Contains(blocked, tc.blocks):
			t.Errorf("%s: blocked = %q, want %q", name, blocked, tc.blocks)
		}
	}
	// The right text counts only in a file that belongs to root and that nobody else may write.
	if err := os.WriteFile(rule, PolkitRule("agent-01"), 0o644); err != nil { //nolint:gosec // as polkit reads it
		t.Fatal(err)
	}
	if err := os.Chmod(rule, 0o664); err != nil { //nolint:gosec // a rule that the group may write
		t.Fatal(err)
	}
	if blocked, files := blockedBy(t, m, in); !strings.Contains(blocked, rulePath+" belongs to the number 0 and has the rights 0664. It must belong to root, and nobody else may write it.") || len(files) != 0 {
		t.Errorf("a rule that others may write: blocked = %q, files = %q", blocked, files)
	}
	if err := os.Chmod(rule, 0o644); err != nil { //nolint:gosec // as polkit reads it
		t.Fatal(err)
	}
	tools.SetOwner(rulePath, 1001)
	if blocked, files := blockedBy(t, m, in); !strings.Contains(blocked, rulePath+" belongs to the number 1001 and has the rights 0644.") || len(files) != 0 {
		t.Errorf("a rule of another account: blocked = %q, files = %q", blocked, files)
	}
	// A folder above the rule that is a link blocks: polkit could read another file.
	linked, lm := machineOf(t, false)
	elsewhere := filepath.Join(linked.Root, "/etc/polkit-1/elsewhere")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil { //nolint:gosec // as polkit has it
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(linked.Root, rulesDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, filepath.Base(rulePath)), PolkitRule("agent-01"), 0o644); err != nil { //nolint:gosec // as polkit reads it
		t.Fatal(err)
	}
	setUpWanted(t, lm, in)
	if blocked, _ := blockedBy(t, lm, in); !strings.Contains(blocked, rulesDir+" is a link, so wskit cannot tell which file polkit reads") {
		t.Errorf("a link above the rule: blocked = %q", blocked)
	}
	// Each folder above the rule belongs to root, and nobody else may write in it.
	tools.SetOwner(rulePath, 0)
	parent := filepath.Join(tools.Root, "/etc/polkit-1")
	if err := os.Chmod(parent, 0o775); err != nil { //nolint:gosec // a folder that the group may write
		t.Fatal(err)
	}
	if blocked, _ := blockedBy(t, m, in); !strings.Contains(blocked, "The folder /etc/polkit-1 belongs to the number 0 and has the rights 0775") {
		t.Errorf("a folder above the rule that others may write: blocked = %q", blocked)
	}
	if err := os.Chmod(parent, 0o755); err != nil { //nolint:gosec // as polkit has it
		t.Fatal(err)
	}
	tools.SetOwner("/etc/polkit-1", 1001)
	if blocked, _ := blockedBy(t, m, in); !strings.Contains(blocked, "The folder /etc/polkit-1 belongs to the number 1001") {
		t.Errorf("a folder above the rule of another account: blocked = %q", blocked)
	}
	page, err := os.ReadFile("../../../docs/accounts.md")
	if err != nil || !strings.Contains(string(page), string(PolkitRule("AGENT"))) {
		t.Errorf("docs/accounts.md does not show the whole rule: %v", err)
	}
}

// Whether polkit is installed is asked of polkit itself. Installed without its folder of rules,
// or with a file in its place, the preview stops and names the folder.
func TestPolkitWithoutItsFolderOfRulesBlocks(t *testing.T) {
	t.Parallel()
	in := byHandInputs()
	for name, tc := range map[string]struct {
		program, service bool
		folder           string // "", "folder" or "file"
		// unit is a service file that an administrator put in place, and that is a link.
		unit         string
		blocks, note string
	}{
		"an administrator's unit file, no folder": {unit: "/etc/systemd/system/polkit.service", blocks: "The folder /etc/polkit-1/rules.d is missing. polkit is installed"},
		"no polkit":                          {note: "polkit is not installed, so it needs no rule about agent-01."},
		"the program, no folder":             {program: true, blocks: "The folder /etc/polkit-1/rules.d is missing. polkit is installed"},
		"the service file, no folder":        {service: true, blocks: "The folder /etc/polkit-1/rules.d is missing. polkit is installed"},
		"the program, a file for the folder": {program: true, folder: "file", blocks: "/etc/polkit-1/rules.d is not a folder. polkit is installed"},
		"the program and the folder":         {program: true, folder: "folder", blocks: "The file /etc/polkit-1/rules.d/10-wskit-agent.rules is missing."},
	} {
		tools, m := machineOf(t, false)
		put := func(path string) {
			full := filepath.Join(tools.Root, path)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil { //nolint:gosec // as the system has it
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("#\n"), 0o644); err != nil { //nolint:gosec // as the system has it
				t.Fatal(err)
			}
		}
		if tc.program {
			put("/usr/lib/polkit-1/polkitd")
		}
		if tc.service {
			put("/usr/lib/systemd/system/polkit.service")
		}
		if tc.unit != "" {
			// The program stands at another path, which wskit does not know.
			put("/opt/polkit/polkitd")
			full := filepath.Join(tools.Root, tc.unit)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil { //nolint:gosec // as the system has it
				t.Fatal(err)
			}
			if err := os.Symlink("/opt/polkit/polkit.service", full); err != nil {
				t.Fatal(err)
			}
		}
		switch tc.folder {
		case "folder":
			if err := os.MkdirAll(filepath.Join(tools.Root, rulesDir), 0o755); err != nil { //nolint:gosec // as polkit has it
				t.Fatal(err)
			}
		case "file":
			put(rulesDir)
		}
		setUpWanted(t, m, in)
		blocked, _ := blockedBy(t, m, in)
		switch {
		case tc.blocks == "" && blocked != "":
			t.Errorf("%s: blocked = %q", name, blocked)
		case !strings.Contains(blocked, tc.blocks):
			t.Errorf("%s: blocked = %q, want %q", name, blocked, tc.blocks)
		}
		if tc.note != "" {
			want, err := m.want(t.Context(), in, noneMade)
			if err != nil || !strings.Contains(strings.Join(want.Notes, "\n"), tc.note) {
				t.Errorf("%s: notes %q, %v", name, want.Notes, err)
			}
		}
	}
}

// Point 2 of the outside read: both groups hold exactly the wanted members, counted in effect.
// One more blocks and is named; a list that the system does not give in full blocks too.
func TestTheGroupsHoldOnlyTheWantedMembers(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mac    bool
		change func(t *testing.T, tools *platformtest.AccountTools, m Machine)
		blocks string
	}{
		"Ubuntu, nobody more": {},
		"Mac, nobody more":    {mac: true},
		"Ubuntu, a member on the list": {
			change: func(t *testing.T, _ *platformtest.AccountTools, m Machine) {
				write(t, m, platform.MemberKey(ViewersGroup("agent-01"), "alice"))
			},
			blocks: "alice is in the group agent-01-viewers, and the options do not name it there.",
		},
		"Ubuntu, a member by the main group": {
			change: func(t *testing.T, tools *platformtest.AccountTools, m Machine) {
				write(t, m, platform.UserKey("mallory"))
				if err := tools.SetMainGroup("mallory", OperatorsGroup("agent-01")); err != nil {
					t.Fatal(err)
				}
			},
			blocks: "mallory is in the group agent-01-operators, and the options do not name it there.",
		},
		"Mac, a member through a group inside": {
			mac: true,
			change: func(t *testing.T, tools *platformtest.AccountTools, m Machine) {
				write(t, m, platform.UserKey("mallory"))
				write(t, m, platform.GroupKey("lab-ops"))
				write(t, m, platform.MemberKey("lab-ops", "mallory"))
				tools.PutInside(ViewersGroup("agent-01"), "lab-ops")
			},
			blocks: "mallory is in the group agent-01-viewers, and the options do not name it there.",
		},
		"Ubuntu, a name without a login": {
			change: func(t *testing.T, tools *platformtest.AccountTools, _ Machine) {
				// Somebody deleted the login ghost, and its name stayed in the list of the group.
				if err := tools.ListWithoutLogin(ViewersGroup("agent-01"), "ghost"); err != nil {
					t.Fatal(err)
				}
			},
			blocks: "The group agent-01-viewers lists ghost, and there is no such login.",
		},
		"Mac, a name without a login": {
			mac: true,
			change: func(t *testing.T, tools *platformtest.AccountTools, _ Machine) {
				if err := tools.ListWithoutLogin(OperatorsGroup("agent-01"), "ghost"); err != nil {
					t.Fatal(err)
				}
			},
			blocks: "The group agent-01-operators lists ghost, and there is no such login.",
		},
		"Mac, no clear answer": {
			mac:    true,
			change: func(_ *testing.T, tools *platformtest.AccountTools, _ Machine) { tools.BlurGroups() },
			blocks: "The system does not say for every login whether it is in the group agent-01-operators",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tools, m := machineOf(t, tc.mac)
			in := byHandInputs()
			setUpWanted(t, m, in)
			if tc.change != nil {
				tc.change(t, tools, m)
			}
			blocked, _ := blockedBy(t, m, in)
			if (tc.blocks == "" && blocked != "") || !strings.Contains(blocked, tc.blocks) {
				t.Errorf("blocked = %q, want %q", blocked, tc.blocks)
			}
		})
	}
}

// Point 4 of the outside read: on a Mac, only an empty access list of a home folder, or exactly
// the usual entry alone, passes. wskit does not interpret entries: every other one blocks and is
// shown, also one for the owner, a deny entry beside the usual one, and a name with a space. A
// list that macOS does not show blocks too.
func TestAnAccessListOnAMacHomeBlocks(t *testing.T) {
	t.Parallel()
	const accepts = "The home folder /Users/alice of alice has an access list with entries that wskit does not accept: "
	for name, tc := range map[string]struct {
		entries []string
		hidden  bool
		blocks  string
	}{
		"none":                {},
		"the usual entry":     {entries: []string{"group:everyone deny delete"}},
		"the owner":           {entries: []string{"user:alice allow list,add_file,search"}, blocks: accepts + "0: user:alice allow list,add_file,search."},
		"somebody else":       {entries: []string{"group:everyone deny delete", "user:bob inherited allow list,search"}, blocks: accepts + "0: group:everyone deny delete; 1: user:bob inherited allow list,search."},
		"another deny":        {entries: []string{"group:staff deny read"}, blocks: accepts + "0: group:staff deny read."},
		"a name with a space": {entries: []string{"group:lab team allow read"}, blocks: accepts + "0: group:lab team allow read."},
		"not shown at all":    {hidden: true, blocks: "The system does not show the access list of the home folder /Users/alice of alice"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tools, m := machineOf(t, true)
			in := byHandInputs()
			setUpWanted(t, m, in)
			tools.SetAccess("/Users/alice", tc.entries...)
			if tc.hidden {
				tools.HideAccess()
			}
			blocked, _ := blockedBy(t, m, in)
			if (tc.blocks == "" && blocked != "") || !strings.Contains(blocked, tc.blocks) {
				t.Errorf("blocked = %q, want %q", blocked, tc.blocks)
			}
		})
	}
}

// Point 6 of the outside read: when the account is missing and a folder stands where its
// home would be, the preview names whose folder it is and blocks, on both systems.
func TestAHomeWithoutItsAccountBlocks(t *testing.T) {
	t.Parallel()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tools, m := machineOf(t, mac)
			home := m.Accounts.System.Home("alice")
			if err := os.MkdirAll(filepath.Join(tools.Root, home), 0o700); err != nil {
				t.Fatal(err)
			}
			tools.SetOwner(home, 4242)
			blocked, _ := blockedBy(t, m, byHandInputs())
			if want := "There is no account alice, but the folder " + home + " is there, where its home folder would be, and it belongs to the number 4242, which no account has. " +
				"Look first whose home folder it is."; !strings.Contains(blocked, want) {
				t.Errorf("blocked = %q, want %q", blocked, want)
			}
			// The same for the administrator and for a login that has only a role in a group.
			in := contract.Inputs{Config: map[contract.ConfigKey]string{
				ConfigKeyAdmin: "carol", ConfigKeyAgent: "agent-01", ConfigKeyPeople: "alice", ConfigKeyViewers: "dave",
			}}
			for _, name := range []string{"carol", "dave"} {
				folder := m.Accounts.System.Home(name)
				if err := os.MkdirAll(filepath.Join(tools.Root, folder), 0o700); err != nil {
					t.Fatal(err)
				}
				tools.SetOwner(folder, 4243)
			}
			blocked, _ = blockedBy(t, m, in)
			for _, name := range []string{"carol", "dave"} {
				if want := "There is no account " + name + ", but the folder " + m.Accounts.System.Home(name) + " is there"; !strings.Contains(blocked, want) {
					t.Errorf("blocked = %q, want %q", blocked, want)
				}
			}
		})
	}
}

// The look at the home runs for a login that has only a role in a group too, and two live logins
// with the same number block, with both names.
func TestEveryLoginOfTheOptionsHasItsHomeLookedAt(t *testing.T) {
	t.Parallel()
	in := contract.Inputs{Config: map[contract.ConfigKey]string{
		ConfigKeyAdmin: "admin", ConfigKeyAgent: "agent-01", ConfigKeyPeople: "alice", ConfigKeyViewers: "dave",
	}}
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tools, m := machineOf(t, mac)
			if err := m.Accounts.Write(t.Context(), platform.UserKey("dave"), contract.State{Value: platform.AccountPresent}); err != nil {
				t.Fatal(err)
			}
			setUpWanted(t, m, in)
			if blocked, _ := blockedBy(t, m, in); blocked != "" {
				t.Fatalf("all in place: blocked = %q", blocked)
			}
			// dave has only a role, and somebody opened its home.
			dave, _, err := m.Accounts.Account(t.Context(), "dave")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(tools.Root, dave.Home), 0o755); err != nil { //nolint:gosec // a home that others may open
				t.Fatal(err)
			}
			if blocked, _ := blockedBy(t, m, in); !strings.Contains(blocked, "The home folder of dave has the rights 0755, and only its owner may open it (0700).") {
				t.Errorf("an open home of a login with only a role: blocked = %q", blocked)
			}
			if err := os.Chmod(filepath.Join(tools.Root, dave.Home), 0o700); err != nil { //nolint:gosec // a home that only its owner opens, as the check wants
				t.Fatal(err)
			}
			// mallory gets the number of alice.
			alice, _, err := m.Accounts.Account(t.Context(), "alice")
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Accounts.Write(t.Context(), platform.UserKey("mallory"), contract.State{Value: platform.AccountPresent}); err != nil {
				t.Fatal(err)
			}
			if err := tools.SetNumber("mallory", alice.UID); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("The logins alice and mallory have the same number %d", alice.UID)
			if blocked, _ := blockedBy(t, m, in); !strings.Contains(blocked, want) {
				t.Errorf("two logins with one number: blocked = %q, want %q", blocked, want)
			}
		})
	}
}

// The undo of an earlier version on a Mac was cut off while it put back the rights 0755 of the
// home of alice, which that version had closed. The undo that goes on replays the step through
// the provider of the part, and the closing of the run puts back what the run changed. Neither
// writes the rights of the home.
func TestAResumedMacUndoOfAnEarlierVersionLeavesTheHome(t *testing.T) {
	t.Parallel()
	tools, m := machineOf(t, true)
	setUpWanted(t, m, byHandInputs())
	u, err := NewOn(m)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := u.Providers()[1].(interface {
		contract.StateProvider
		Restore(ctx context.Context, from contract.Snapshot) error
	})
	if !ok {
		t.Fatal("the provider of the accounts cannot restore")
	}
	home := filepath.Join(tools.Root, m.Accounts.System.Home("alice"))
	before, made := tools.State(), len(tools.Changes())
	if err := p.Write(t.Context(), platform.HomeKey("alice"), contract.State{Value: "0755"}); err == nil {
		t.Error("the undo that goes on wrote the rights of the home")
	}
	data := fmt.Sprintf(`{"keys":[{"key":%q,"before":"0700","writes":[""]}]}`, platform.HomeKey("alice"))
	if err := p.Restore(t.Context(), contract.Snapshot{Provider: p.Name(), Data: []byte(data)}); err != nil && !errors.As(err, new(*platform.KeptError)) {
		t.Errorf("closing = %v", err)
	}
	info, err := os.Stat(home)
	if err != nil || info.Mode().Perm() != 0o700 || tools.State() != before || len(tools.Changes()) != made {
		t.Errorf("the home of alice: %v, %v; changes %q", info, err, tools.Changes()[made:])
	}
}

// write sets key by hand, as an administrator does.
func write(t *testing.T, m Machine, key contract.StateKey) {
	t.Helper()
	if err := m.Accounts.Write(t.Context(), key, contract.State{Value: platform.AccountPresent}); err != nil {
		t.Fatal(key, err)
	}
}
