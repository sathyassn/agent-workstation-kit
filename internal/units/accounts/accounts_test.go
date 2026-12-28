package accounts_test

import (
	"errors"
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
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

type options map[contract.ConfigKey]string

func TestOptions(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		options options
		want    accounts.Config
	}{
		"the people are operators": {
			options{accounts.ConfigKeyAgent: "agent-01", accounts.ConfigKeyAdmin: "admin", accounts.ConfigKeyPeople: "admin,alice, bob,alice"},
			accounts.Config{Agent: "agent-01", Admin: "admin", People: []string{"alice", "bob"}, Operators: []string{"admin", "alice", "bob"}},
		},
		"a viewer is no operator": {
			options{accounts.ConfigKeyAgent: "agent-01", accounts.ConfigKeyAdmin: "admin", accounts.ConfigKeyPeople: "alice,bob", accounts.ConfigKeyViewers: "bob"},
			accounts.Config{Agent: "agent-01", Admin: "admin", People: []string{"alice", "bob"}, Operators: []string{"alice"}, Viewers: []string{"bob"}},
		},
		"nobody is an operator": {
			options{accounts.ConfigKeyAgent: "agent-01", accounts.ConfigKeyAdmin: "admin", accounts.ConfigKeyPeople: "alice", accounts.ConfigKeyOperators: ""},
			accounts.Config{Agent: "agent-01", Admin: "admin", People: []string{"alice"}},
		},
	} {
		got, err := accounts.ParseConfig(tc.options)
		if err != nil || got.Agent != tc.want.Agent || got.Admin != tc.want.Admin || !slices.Equal(got.People, tc.want.People) ||
			!slices.Equal(got.Operators, tc.want.Operators) || !slices.Equal(got.Viewers, tc.want.Viewers) {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, tc.want)
		}
	}
	for name, tc := range map[string]struct {
		change options
		key    contract.ConfigKey
	}{
		"no agent":                     {options{accounts.ConfigKeyAgent: ""}, accounts.ConfigKeyAgent},
		"root as agent":                {options{accounts.ConfigKeyAgent: "root"}, accounts.ConfigKeyAgent},
		"a long agent":                 {options{accounts.ConfigKeyAgent: "a23456789012345678901234"}, accounts.ConfigKeyAgent},
		"no administrator":             {options{accounts.ConfigKeyAdmin: ""}, accounts.ConfigKeyAdmin},
		"two administrators":           {options{accounts.ConfigKeyAdmin: "admin,alice"}, accounts.ConfigKeyAdmin},
		"the agent as administrator":   {options{accounts.ConfigKeyAdmin: "agent-01"}, accounts.ConfigKeyAdmin},
		"the agent as a person":        {options{accounts.ConfigKeyPeople: "alice,agent-01"}, accounts.ConfigKeyPeople},
		"an option instead of a name":  {options{accounts.ConfigKeyPeople: "--uid"}, accounts.ConfigKeyPeople},
		"a path instead of a name":     {options{accounts.ConfigKeyPeople: "../etc"}, accounts.ConfigKeyPeople},
		"the agent as its own viewer":  {options{accounts.ConfigKeyViewers: "agent-01"}, accounts.ConfigKeyViewers},
		"root as operator":             {options{accounts.ConfigKeyOperators: "root"}, accounts.ConfigKeyOperators},
		"operator and viewer together": {options{accounts.ConfigKeyOperators: "alice", accounts.ConfigKeyViewers: "alice"}, accounts.ConfigKeyViewers},
	} {
		config := options{accounts.ConfigKeyAgent: "agent-01", accounts.ConfigKeyAdmin: "admin", accounts.ConfigKeyPeople: "alice"}
		for key, value := range tc.change {
			config[key] = value
		}
		in := contract.Inputs{Topology: contract.TopologySeparate, Config: config}
		var bad *accounts.ValidationError
		if err := accounts.CheckOptions(in); !errors.As(err, &bad) || bad.Field != tc.key || !errors.Is(err, accounts.ErrInvalidConfig) {
			t.Errorf("%s: %v, want an error for %s", name, err, tc.key)
		}
	}
	if err := accounts.CheckOptions(contract.Inputs{Topology: contract.TopologySingle}); err != nil {
		t.Errorf("one account for everything needs no names: %v", err)
	}
}

// lab is a made-up machine with the accounts root and admin.
type lab struct {
	*platformtest.AccountTools
	accounts *platform.Accounts
	mac      bool
}

func onBothSystems(t *testing.T, test func(t *testing.T, l lab)) {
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
			l := lab{AccountTools: tools, accounts: linux.NewAccounts(tools.Host()), mac: mac}
			if mac {
				l.accounts = darwin.NewAccounts(tools.Host())
			}
			test(t, l)
		})
	}
}

// set makes an account or a group.
func (l lab) set(t *testing.T, key contract.StateKey) {
	t.Helper()
	if err := l.accounts.Write(t.Context(), key, contract.State{Value: platform.AccountPresent}); err != nil {
		t.Fatal(err)
	}
}

// admins is the group of the administrators.
func (l lab) admins() string { return map[bool]string{true: "admin", false: "sudo"}[l.mac] }

// mainGroup makes the account name with this main group.
func (l lab) mainGroup(t *testing.T, name, group string) {
	t.Helper()
	l.set(t, platform.UserKey(name))
	if err := l.SetMainGroup(name, group); err != nil {
		t.Fatal(err)
	}
}

// dscl changes a record as a person on a Mac does.
func (l lab) dscl(t *testing.T, record string, attribute ...string) {
	t.Helper()
	argv := append([]string{"/usr/bin/dscl", ".", "-create", record}, attribute...)
	if res, err := l.Run(t.Context(), platform.ExecSpec{Argv: argv}); err != nil || res.ExitCode != 0 {
		t.Fatal(res, err)
	}
}

// A power cut, or a program that made only the account, can leave one without a home. wskit
// makes none: the preview names it.
func TestAMissingHomeBlocksThePreview(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l lab) {
		if !l.mac {
			return // there the preview stops at the home itself
		}
		l.set(t, platform.UserKey("alice"))
		if err := os.RemoveAll(filepath.Join(l.Root, "/Users", "alice")); err != nil {
			t.Fatal(err)
		}
		plan, _ := l.preview(t, contract.TopologySeparate, nil)
		if !strings.Contains(strings.Join(plan.BlockedBy, "\n"), "The account alice has no home folder.") {
			t.Errorf("blocked = %q", plan.BlockedBy)
		}
	})
}

// preview is what a person reads before an apply.
func (l lab) preview(t *testing.T, topology contract.Topology, change options) (plan contract.Plan, notes string) {
	t.Helper()
	m := accounts.Machine{OS: accounts.OSLinux, Accounts: l.accounts, Host: l.Host(), Dir: "/var/lib/lab"}
	if l.mac {
		m.OS = accounts.OSMacOS
	}
	unit, err := accounts.NewOn(m)
	if err != nil {
		t.Fatal(err)
	}
	config := options{accounts.ConfigKeyAgent: "agent-01", accounts.ConfigKeyAdmin: "admin", accounts.ConfigKeyPeople: "alice"}
	for key, value := range change {
		config[key] = value
	}
	plan, err = unit.Plan(t.Context(), contract.Inputs{Topology: topology, Config: config})
	if err != nil {
		t.Fatal(err)
	}
	lines, err := unit.PlanNotes(plan)
	if err != nil {
		t.Fatal(err)
	}
	return plan, strings.Join(lines, "\n")
}

func TestWhatThePreviewSays(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l lab) {
		// wskit makes nothing of it: the preview names in one list what an administrator sets up.
		plan, notes := l.preview(t, contract.TopologySeparate, nil)
		blocked := strings.Join(plan.BlockedBy, "\n")
		for _, want := range []string{
			"This is missing or different: The home folder of admin has the rights 0755, and only its owner may open it (0700). There is no account agent-01. ",
			"There is no account alice. There is no group agent-01-operators. alice is not in the group agent-01-operators. There is no group agent-01-viewers. ",
			"An administrator sets it up in the settings of the system, as docs/accounts.md says.",
		} {
			if !strings.Contains(blocked, want) {
				t.Errorf("blocked = %q, want %q", plan.BlockedBy, want)
			}
		}
		var says []string
		if !l.mac {
			says = append(says, "After agentctl is applied, who is in agent-01-operators can run commands as agent-01 through it.", "polkit is not installed")
		} else if strings.Contains(notes, "agentctl") || strings.Contains(notes, "can run") {
			// agentctl does not exist on a Mac, so the group gives nothing there.
			t.Errorf("the preview of a Mac promises what agentctl gives:\n%s", notes)
		}
		if strings.Contains(notes+blocked, "sudo") {
			t.Errorf("the preview shows a command:\n%s", notes)
		}
		for _, want := range says {
			if !strings.Contains(notes, want) {
				t.Errorf("the preview does not say %q:\n%s", want, notes)
			}
		}
		if len(l.Changes()) != 0 {
			t.Errorf("the preview ran %q", l.Changes())
		}
	})
}

// The system gives the rights of an administrator also to an account that has their
// group as its main group.
func TestAnAdministratorByTheMainGroup(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l lab) {
		l.mainGroup(t, "carol", l.admins())
		// Only the list of what is missing blocks it; carol counts as an administrator.
		if plan, _ := l.preview(t, contract.TopologySeparate, options{accounts.ConfigKeyAdmin: "carol"}); len(plan.BlockedBy) != 1 || strings.Contains(plan.BlockedBy[0], "carol") {
			t.Errorf("blocked = %q", plan.BlockedBy)
		}
	})
}

// A group of a Mac can hold another group. Its members have the same rights, and macOS
// does not list them as members of the first one.
func TestAdministratorsThroughAnotherGroup(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l lab) {
		if !l.mac {
			return
		}
		for _, key := range []contract.StateKey{platform.GroupKey("lab-ops"), platform.UserKey("carol"), platform.UserKey("agent-01"),
			platform.MemberKey("lab-ops", "carol"), platform.MemberKey("lab-ops", "agent-01")} {
			l.set(t, key)
		}
		carol := options{accounts.ConfigKeyAdmin: "carol"}
		if plan, _ := l.preview(t, contract.TopologySeparate, carol); !strings.Contains(strings.Join(plan.BlockedBy, "|"), "carol is not an administrator") {
			t.Errorf("blocked before = %q", plan.BlockedBy)
		}
		l.PutInside("admin", "lab-ops")
		plan, _ := l.preview(t, contract.TopologySeparate, carol)
		// Besides the list of what is missing, only that.
		if want := "agent-01 is in admin through another group, and that leads to administrator rights"; len(plan.BlockedBy) != 2 || !strings.Contains(plan.BlockedBy[0], want) {
			t.Errorf("blocked = %q, want only %q and the list", plan.BlockedBy, want)
		}
		l.BlurGroups()
		plan, _ = l.preview(t, contract.TopologySeparate, nil)
		if want := "macOS does not say whether agent-01 is in the group admin"; !strings.Contains(strings.Join(plan.BlockedBy, "|"), want) {
			t.Errorf("blocked without an answer = %q, want %q", plan.BlockedBy, want)
		}
	})
}

func TestOneAccountForEverything(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, l lab) {
		plan, _ := l.preview(t, contract.TopologySingle, nil)
		if plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped || len(plan.Changes) != 0 {
			t.Errorf("plan = %+v", plan)
		}
	})
}

func TestWhatAPersonSettlesFirst(t *testing.T) {
	t.Parallel()
	home := func(l lab, name string) string { return filepath.Join(l.Root, l.accounts.System.Home(name)) }
	for name, tc := range map[string]struct {
		before func(t *testing.T, l lab)
		change options
		want   string
	}{
		"no such administrator": {change: options{accounts.ConfigKeyAdmin: "carol"}, want: "The administrator carol has no account here"},
		"no administrator rights": {
			before: func(t *testing.T, l lab) { l.set(t, platform.UserKey("carol")) },
			change: options{accounts.ConfigKeyAdmin: "carol"}, want: "carol is not an administrator",
		},
		"an agent with rights": {change: options{accounts.ConfigKeyAgent: "admin", accounts.ConfigKeyAdmin: "carol"}, want: "that leads to administrator rights"},
		"an agent with the rights of its main group": {
			before: func(t *testing.T, l lab) { l.mainGroup(t, "agent-01", l.admins()) },
			want:   "is its main group, so give it another main group first",
		},
		"an agent with the main group docker": {
			before: func(t *testing.T, l lab) {
				l.set(t, platform.GroupKey("docker"))
				l.mainGroup(t, "agent-01", "docker")
			},
			want: "agent-01 is in docker, and that leads to administrator rights",
		},
		"an administrator with a home of the system": {
			before: func(_ *testing.T, l lab) { l.SetOwner(l.accounts.System.Home("admin"), 0) },
			want:   "of admin belongs to root and not to admin. With the rights 0700, admin could not open it any more",
		},
		"a person with the home of somebody": {
			before: func(t *testing.T, l lab) {
				l.set(t, platform.UserKey("alice"))
				l.SetOwner(l.accounts.System.Home("alice"), l.Owner(l.accounts.System.Home("admin")))
			},
			want: "of alice belongs to admin and not to alice",
		},
		"a home on a disk that is not there": {
			before: func(t *testing.T, l lab) {
				l.set(t, platform.UserKey("alice"))
				if err := os.RemoveAll(home(l, "alice")); err != nil {
					t.Fatal(err)
				}
				if l.mac {
					l.dscl(t, "/Users/"+"alice", "NFSHomeDirectory", "/Volumes/lab/alice")
				}
			},
			want: "of alice is not there, and wskit does not make it",
		},
		"an unknown operator": {change: options{accounts.ConfigKeyOperators: "alice,dave"}, want: "dave should be in agent-01-operators and has no account here"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onBothSystems(t, func(t *testing.T, l lab) {
				if tc.before != nil {
					tc.before(t, l)
				}
				plan, _ := l.preview(t, contract.TopologySeparate, tc.change)
				if !strings.Contains(strings.Join(plan.BlockedBy, "\n"), tc.want) {
					t.Errorf("blocked = %q, want %q", plan.BlockedBy, tc.want)
				}
			})
		})
	}
}
