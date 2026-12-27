package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentctl"
)

const (
	sudoRule       = "/etc/sudoers.d/60-agentctl"
	agentctlTarget = "/etc/agentctl/target.conf"
	lingerFolder   = "/var/lib/systemd/linger/"
)

// agentctlJourney is an Ubuntu with agent-01 and its two groups, as accounts leaves
// it. change can be nil and gets the made-up tools.
func agentctlJourney(t *testing.T, visudo contract.CommandResult, change func(*platformtest.AccountTools)) journey {
	t.Helper()
	return journey{
		part: func(l *partsLab) managedPart {
			tools, err := platformtest.NewAccountTools(l.root, false)
			if err != nil {
				t.Fatal(err)
			}
			known := linux.NewAccounts(tools.Host())
			for _, key := range []contract.StateKey{
				platform.UserKey("agent-01"), platform.GroupKey("agent-01-operators"), platform.GroupKey("agent-01-viewers"),
				platform.MemberKey("agent-01-operators", "admin"),
			} {
				if err := known.Write(t.Context(), key, contract.State{Value: platform.AccountPresent}); err != nil {
					t.Fatal(err)
				}
			}
			if change != nil {
				change(tools)
			}
			l.command = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
				if spec.Argv[0] == "/usr/sbin/visudo" {
					return visudo, nil
				}
				return toolsOf(tools)(ctx, spec)
			}
			return managedPart{
				id: contract.UnitAgentctl, keys: agentctl.Keys(), accounts: true, check: agentctl.CheckOptions,
				sel: planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed},
				new: func() (*managed.Unit, error) {
					return agentctl.NewOn(agentctl.Machine{Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/agentctl", AccountsOptions: keptByAccounts})
				},
			}
		},
		before: map[string]string{
			"/etc/hostname": "lab-ws-01\n", "/etc/sudoers.d/README": "of the system\n", lingerFolder + "other": "",
			"/usr/bin/sudo": "a program\n", "/usr/sbin/visudo": "a program\n", "/usr/bin/tmux": "a program\n",
		},
		config: "topology = 'separate'\n[accounts]\nsetup = 'admin'\nagent = 'agent-01'\n",
	}
}

// keptByAccounts are the options that the last apply of accounts kept on the machine of
// agentctlJourney: the agent account agent-01, and admin as the administrator, the only person
// and the only operator. TestSeveralPartsAreCheckedInTheirOrder reads them from a real apply.
func keptByAccounts() (contract.Inputs, bool, error) {
	return contract.Inputs{Topology: contract.TopologySeparate, Config: map[contract.ConfigKey]string{
		accounts.ConfigKeyAgent: "agent-01", accounts.ConfigKeyAdmin: "admin", accounts.ConfigKeyPeople: "admin", accounts.ConfigKeyOperators: "admin",
	}}, true, nil
}

func TestAgentctlFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	j := agentctlJourney(t, contract.CommandResult{}, nil)
	j.after = map[string]string{
		agentctlTarget: "# Written by wskit (agentctl). The undo of agentctl puts back what was here.\n" +
			"AGENTCTL_TARGET='lab-ws-01'\nAGENTCTL_ACCOUNT='agent-01'\nAGENTCTL_OPERATOR_GROUP='agent-01-operators'\nAGENTCTL_VIEWER_GROUP='agent-01-viewers'\n",
	}
	j.undoSays = []string{sudoRule + " is removed; it did not exist before", "Programs of agent-01 run without a sign-in: now on, becomes no value"}
	j.run(t)
	j.runCutOff(t)
}

// The files of the setup before wskit come back, and its rule is never touched.
func TestAgentctlAfterAnEarlierSetup(t *testing.T) {
	t.Parallel()
	j := agentctlJourney(t, contract.CommandResult{}, nil)
	j.before[agentctlTarget] = "AGENTCTL_TARGET='old'\n"
	j.before["/usr/local/bin/agentctl"] = "an older program\n"
	j.before[lingerFolder+"agent-01"] = ""
	j.before[sudoRule+"-agent-01"] = "an earlier rule\n"
	j.undoSays = []string{agentctlTarget + " gets back the content from before", "/usr/local/bin/agentctl gets back the content from before"}
	lab, id := j.lab(t)
	notes := strings.Join(lab.preview(t, append([]string{id.String(), "apply"}, j.withConfig(t)...)...).Notes, "\n")
	for _, want := range []string{"admin can work as agent-01 without a password: agentctl shell lab-ws-01",
		sudoRule + "-agent-01 stays as it is, also after an undo. An administrator can look at what it allows"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the preview does not say %q:\n%s", want, notes)
		}
	}
	if strings.Contains(notes, "same access") || strings.Contains(notes, "earlier setup") {
		t.Errorf("the preview says more about the file than its name shows:\n%s", notes)
	}
	j.run(t)
}

// A rule that sudo does not accept does not stay on the machine.
func TestAgentctlTakesARefusedRuleBack(t *testing.T) {
	t.Parallel()
	j := agentctlJourney(t, contract.CommandResult{ExitCode: 1}, nil)
	lab, id := j.lab(t)
	before := j.machine(t, lab)
	apply := append([]string{id.String(), "apply"}, j.withConfig(t)...)
	code, shown := lab.run(t, id.String(), "apply", "--apply", "--approve-plan", lab.preview(t, apply...).ApprovalPhrase)
	if code != contract.ExitFailed || !strings.Contains(shown, "sudo accepts the rule: no, visudo ended with status 1") {
		t.Errorf("exit %d, %s", code, shown)
	}
	assertMachine(t, "after the refused rule", j.machine(t, lab), before)
}

// The undo would stop the sessions, so a person ends them first.
func TestTheUndoOfAgentctlWaitsForSessions(t *testing.T) {
	t.Parallel()
	var tools *platformtest.AccountTools
	j := agentctlJourney(t, contract.CommandResult{}, func(made *platformtest.AccountTools) { tools = made })
	lab, id := j.lab(t)
	apply := append([]string{id.String(), "apply"}, j.withConfig(t)...)
	lab.want(t, contract.ExitDone, "is applied and checked", id.String(), "apply", "--apply", "--approve-plan", lab.preview(t, apply...).ApprovalPhrase)
	tools.SetInUse("agent-01")
	lab.want(t, contract.ExitPersonMustAct, "The undo stops the sessions of agent-01. End them first", id.String(), "revert")
	if _, err := os.Stat(filepath.Join(lab.root, sudoRule)); err != nil {
		t.Errorf("the waiting undo changed something: %v", err)
	}
	tools.SetInUse()
	lab.want(t, contract.ExitDone, "is undone", id.String(), "revert", "--apply", "--approve-plan", lab.preview(t, id.String(), "revert").ApprovalPhrase)
}

func TestAgentctlRefusesABadTarget(t *testing.T) {
	t.Parallel()
	j := agentctlJourney(t, contract.CommandResult{}, nil)
	lab, id := j.lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, j.config+"[agentctl]\ntarget = \"a'; rm -r b\"\n")
	lab.want(t, contract.ExitRefused, "agentctl.target: ", id.String(), "apply", "--config", file)
}
