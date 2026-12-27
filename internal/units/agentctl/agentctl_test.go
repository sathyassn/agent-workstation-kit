package agentctl_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentctl"
)

const agent = "agent-01"

func write(t *testing.T, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("lab-ws-01\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// machine is an Ubuntu with the programs that agentctl needs. keys are made by the
// accounts provider.
func machine(t *testing.T, keys ...contract.StateKey) *platformtest.AccountTools {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools, err := platformtest.NewAccountTools(root, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"/usr/bin/sudo", "/usr/sbin/visudo", "/usr/bin/tmux", "/etc/hostname"} {
		write(t, filepath.Join(root, name))
	}
	for _, key := range keys {
		if err := linux.NewAccounts(tools.Host()).Write(t.Context(), key, contract.State{Value: platform.AccountPresent}); err != nil {
			t.Fatal(err)
		}
	}
	return tools
}

// ready is what the saved options of accounts want: the agent account, both groups, and alice,
// the only person, as a viewer. Nobody is an operator.
func ready() []contract.StateKey {
	return []contract.StateKey{
		platform.UserKey(agent), platform.GroupKey(accounts.OperatorsGroup(agent)), platform.GroupKey(accounts.ViewersGroup(agent)),
		platform.UserKey("alice"), platform.MemberKey(accounts.ViewersGroup(agent), "alice"),
	}
}

// saved are the options of the last apply of accounts.
func saved() (contract.Inputs, bool, error) {
	return contract.Inputs{Topology: contract.TopologySeparate, Config: map[contract.ConfigKey]string{
		accounts.ConfigKeyAgent: agent, accounts.ConfigKeyAdmin: "admin", accounts.ConfigKeyPeople: "alice", accounts.ConfigKeyViewers: "alice",
	}}, true, nil
}

func plan(t *testing.T, tools *platformtest.AccountTools, topology contract.Topology) (contract.Plan, string) {
	t.Helper()
	return planWith(t, tools, topology, saved)
}

// planWith is plan with other saved options of accounts.
func planWith(t *testing.T, tools *platformtest.AccountTools, topology contract.Topology, options func() (contract.Inputs, bool, error)) (contract.Plan, string) {
	t.Helper()
	u, err := agentctl.NewOn(agentctl.Machine{Host: tools.Host(), Dir: "/var/lib/lab", AccountsOptions: options})
	if err != nil {
		t.Fatal(err)
	}
	p, err := u.Plan(t.Context(), contract.Inputs{Topology: topology, Config: map[contract.ConfigKey]string{accounts.ConfigKeyAgent: agent}})
	if err != nil {
		t.Fatal(err)
	}
	notes, err := u.PlanNotes(p)
	if err != nil {
		t.Fatal(err)
	}
	return p, strings.Join(notes, "\n")
}

func TestOptions(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		agent, target string
		want          error
	}{
		"host name as target": {agent: agent},
		"a target":            {agent: agent, target: "acme-ws-001"},
		"a target for a shell": {
			agent: agent, target: "a'$(id)", want: agentctl.ErrInvalidConfig,
		},
		"no agent":    {want: accounts.ErrInvalidConfig},
		"root":        {agent: "root", want: accounts.ErrInvalidConfig},
		"a rule more": {agent: "a ALL", want: accounts.ErrInvalidConfig},
	} {
		in := contract.Inputs{Topology: contract.TopologySeparate, Config: map[contract.ConfigKey]string{
			accounts.ConfigKeyAgent: tc.agent, agentctl.ConfigKeyTarget: tc.target,
		}}
		if err := agentctl.CheckOptions(in); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if err := agentctl.CheckOptions(contract.Inputs{Topology: contract.TopologySingle}); err != nil {
		t.Errorf("one account for everything needs no options: %v", err)
	}
}

// The people get the account of the agents and nothing more, and that account gets
// no rule at all.
func TestTheRule(t *testing.T) {
	t.Parallel()
	data, err := agentctl.Rule(agent)
	if err != nil {
		t.Fatal(err)
	}
	var rules []string
	for line := range strings.Lines(string(data)) {
		if !strings.HasPrefix(line, "#") {
			rules = append(rules, strings.TrimSpace(line))
		}
	}
	want := []string{
		"Defaults>agent-01 use_pty",
		"%agent-01-operators ALL=(agent-01) NOPASSWD: /usr/local/libexec/agentctl-session, /usr/local/libexec/agentctl-observe",
		"%agent-01-viewers ALL=(agent-01) NOPASSWD: /usr/local/libexec/agentctl-observe",
	}
	if strings.Join(rules, "\n") != strings.Join(want, "\n") {
		t.Errorf("rules = %q, want %q", rules, want)
	}

	visudo, err := exec.LookPath("/usr/sbin/visudo")
	if err != nil {
		t.Skip("this machine has no visudo")
	}
	file := filepath.Join(t.TempDir(), "rule")
	if err := os.WriteFile(file, data, 0o400); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), visudo, "-c", "-f", file).CombinedOutput(); err != nil { //nolint:gosec // the tool of the system
		t.Errorf("visudo refuses the rule: %v, %s", err, out)
	}
}

func TestOneAccountForEverything(t *testing.T) {
	t.Parallel()
	p, _ := plan(t, machine(t), contract.TopologySingle)
	if p.Outcome == nil || *p.Outcome != contract.OutcomeSkipped || len(p.Changes) != 0 {
		t.Errorf("plan = %+v", p)
	}
}

func TestWhatAPersonSettlesFirst(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		made   []contract.StateKey
		before func(t *testing.T, root string)
		want   string
	}{
		"no account": {want: "There is no account agent-01. An administrator makes it in the settings of the system, as docs/accounts.md says"},
		"no groups":  {made: ready()[:1], want: "There is no group agent-01-operators. An administrator makes it in the settings of the system, as docs/accounts.md says"},
		"no tmux": {
			made: ready(), want: "/usr/bin/tmux is missing, and agentctl needs it. Apply packages first",
			before: func(t *testing.T, root string) {
				if err := os.Remove(filepath.Join(root, "/usr/bin/tmux")); err != nil {
					t.Fatal(err)
				}
			},
		},
		"no host name": {
			made: ready(), want: "Set agentctl.target",
			before: func(t *testing.T, root string) {
				if err := os.Remove(filepath.Join(root, "/etc/hostname")); err != nil {
					t.Fatal(err)
				}
			},
		},
		"somebody's rule": {
			made: ready(), want: "/etc/sudoers.d/60-agentctl exists and wskit did not write it",
			before: func(t *testing.T, root string) { write(t, filepath.Join(root, "/etc/sudoers.d/60-agentctl")) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tools := machine(t, tc.made...)
			if tc.before != nil {
				tc.before(t, tools.Root)
			}
			p, _ := plan(t, tools, contract.TopologySeparate)
			if !strings.Contains(strings.Join(p.BlockedBy, "\n"), tc.want) {
				t.Errorf("blocked = %q, want %q", p.BlockedBy, tc.want)
			}
		})
	}
}

// The rule for sudo gives its rights to the whole group. So agentctl compares both groups with
// the options that the last apply of accounts saved, with the check of accounts, and not with
// who is in them now. One login too many blocks, also through the main group, and so do no
// saved options. A wanted login counts also through its main group.
func TestTheGroupsMatchTheOptionsOfAccounts(t *testing.T) {
	t.Parallel()
	none := func() (contract.Inputs, bool, error) { return contract.Inputs{}, false, nil }
	for name, tc := range map[string]struct {
		made    []contract.StateKey
		change  func(t *testing.T, tools *platformtest.AccountTools)
		options func() (contract.Inputs, bool, error)
		blocks  string
	}{
		"as saved": {},
		"somebody added after the apply of accounts": {
			change: func(t *testing.T, tools *platformtest.AccountTools) {
				set(t, tools, platform.UserKey("mallory"), platform.MemberKey(accounts.OperatorsGroup(agent), "mallory"))
			},
			blocks: "mallory is in the group agent-01-operators, and the options do not name it there.",
		},
		"somebody through the main group": {
			change: func(t *testing.T, tools *platformtest.AccountTools) {
				set(t, tools, platform.UserKey("mallory"))
				if err := tools.SetMainGroup("mallory", accounts.OperatorsGroup(agent)); err != nil {
					t.Fatal(err)
				}
			},
			blocks: "mallory is in the group agent-01-operators, and the options do not name it there.",
		},
		"no saved options": {options: none, blocks: "The part accounts has kept no options here"},
		"a viewer who is not in the group": {
			made:   ready()[:4],
			blocks: "alice is not in the group agent-01-viewers, which the options of accounts name",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			made := tc.made
			if made == nil {
				made = ready()
			}
			tools := machine(t, made...)
			if tc.change != nil {
				tc.change(t, tools)
			}
			options := tc.options
			if options == nil {
				options = saved
			}
			p, _ := planWith(t, tools, contract.TopologySeparate, options)
			blocked := strings.Join(p.BlockedBy, "\n")
			if (tc.blocks == "" && blocked != "") || !strings.Contains(blocked, tc.blocks) {
				t.Errorf("blocked = %q, want %q", blocked, tc.blocks)
			}
		})
	}
}

// A wanted login whose main group is the group of viewers counts as a member.
func TestAViewerThroughTheMainGroupCounts(t *testing.T) {
	t.Parallel()
	tools := machine(t, ready()[:4]...)
	if err := tools.SetMainGroup("alice", accounts.ViewersGroup(agent)); err != nil {
		t.Fatal(err)
	}
	if p, _ := plan(t, tools, contract.TopologySeparate); len(p.BlockedBy) != 0 {
		t.Errorf("blocked = %q", p.BlockedBy)
	}
}

// verify compares the groups with the saved options of accounts, as the preview does. A login
// that somebody adds to a group after the preview fails it, with the name.
func TestVerifyComparesTheGroupsWithTheOptions(t *testing.T) {
	t.Parallel()
	tools := machine(t, ready()...)
	u, err := agentctl.NewOn(agentctl.Machine{Host: tools.Host(), Dir: "/var/lib/lab", AccountsOptions: saved})
	if err != nil {
		t.Fatal(err)
	}
	p, err := u.Plan(t.Context(), contract.Inputs{Topology: contract.TopologySeparate, Config: map[contract.ConfigKey]string{accounts.ConfigKeyAgent: agent}})
	if err != nil || len(p.BlockedBy) != 0 {
		t.Fatalf("plan: %v, blocked by %q", err, p.BlockedBy)
	}
	set(t, tools, platform.UserKey("mallory"), platform.MemberKey(accounts.OperatorsGroup(agent), "mallory"))
	res, err := u.Verify(t.Context(), p)
	const named = "mallory is in the group agent-01-operators, and the options do not name it there."
	found := false
	for _, c := range res.Checks {
		found = found || (!c.OK && strings.Contains(c.Detail, named))
	}
	if !found || err == nil || !strings.Contains(err.Error(), named) || res.Outcome != contract.OutcomeFailed {
		t.Errorf("verify with a login too many: %v, checks %+v", err, res.Checks)
	}
}

// set makes keys by hand, as an administrator does.
func set(t *testing.T, tools *platformtest.AccountTools, keys ...contract.StateKey) {
	t.Helper()
	for _, key := range keys {
		if err := linux.NewAccounts(tools.Host()).Write(t.Context(), key, contract.State{Value: platform.AccountPresent}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNobodyIsAnOperator(t *testing.T) {
	t.Parallel()
	p, notes := plan(t, machine(t, ready()...), contract.TopologySeparate)
	if len(p.BlockedBy) != 0 || !strings.Contains(notes, "Nobody is in agent-01-operators, so nobody can work as agent-01. An administrator adds people to the group in the settings of the system") {
		t.Errorf("blocked = %q, notes:\n%s", p.BlockedBy, notes)
	}
}
