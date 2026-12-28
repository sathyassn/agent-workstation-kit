package cli

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing/searchprivacy"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packages"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits/limitstest"
)

// oneAccountLab is a whole machine and one account with Homebrew. On a Mac it also has
// the parts for an administrator that have nothing to do there: packages, resource-limits
// and indexing without a folder.
type oneAccountLab struct {
	*wholeLab
	admin   *setupLab
	home    *brewHome
	account string
	// units are the parts that setup is asked for: those of the account, and those of the
	// machine that can have nothing to do here.
	units string
	// skipped are the parts of the machine that have nothing to do here.
	skipped []string
}

func newOneAccountLab(t *testing.T, mac bool) *oneAccountLab {
	t.Helper()
	h := newBrewHome(t)
	w := newWholeLab(t, mac)
	l := &oneAccountLab{
		wholeLab: w, admin: &setupLab{partsLab: w.partsLab, config: w.config}, home: h, account: "lab",
		units: "shell,agent-placement,agentctl", skipped: []string{"accounts", "agentctl"},
	}
	if mac {
		l.units, l.skipped = "shell,agent-placement,resource-limits,indexing", []string{"accounts", "packages", "resource-limits", "indexing"}
		const parts = "/var/lib/agent-workstation-kit/parts/"
		sel, host := w.opts.setup.sel, labHost(w.partsLab)
		programs := packagesWith(packages.Options{Host: host, Dir: parts + "packages"})
		programs.sel = sel
		w.parts.Parts[contract.UnitPackages] = connectPackages(programs, host)
		m, err := limitstest.New(w.root)
		if err != nil {
			t.Fatal(err)
		}
		options, err := m.Options()
		if err != nil {
			t.Fatal(err)
		}
		options.Dir = parts + "resource-limits"
		limits := limitsPart(func() (*managed.Unit, error) { return resourcelimits.New(options) })
		limits.sel = sel
		// No sudo: the account that asks runs the agents.
		w.parts.Parts[contract.UnitResourceLimits] = withAgentAccount(limits.connect(), func(k string) string {
			return map[string]string{"USER": l.account}[k]
		})
		w.parts.Parts[contract.UnitIndexing] = newIndexingPart(searchprivacy.Options{
			Search: &darwin.SearchPrivacy{Runner: platformtest.NewSearchRunner(platformtest.SearchState{Lists: map[string][]string{darwin.DataVolume: {}}})},
			Root:   w.root, MountPoint: func(string) (string, error) { return darwin.DataVolume, nil },
		}, sel)
	}
	l.admin.answers(nil)
	return l
}

// machine is setup as an administrator, in plain words, so that the person reads the
// approval values.
func (l *oneAccountLab) machine(t *testing.T, config []string) (contract.ExitCode, string) {
	t.Helper()
	return l.admin.run(t, append([]string{"setup", "--unit", l.units, "--apply"}, config...)...)
}

// mine is setup as the account, with its answer. The person has tested the console
// recovery, as setup asks before the first part.
func (l *oneAccountLab) mine(t *testing.T, config []string, more ...string) (contract.ExitCode, setupDocument, string) {
	t.Helper()
	self := l.home.table.Spawn()
	defer l.home.table.Kill(self)
	opts := l.home.options(self)
	opts.MachineParts = l.parts.Parts
	opts.setup = &setupHooks{account: l.account, sel: l.opts.setup.sel}
	args := append(append([]string{"setup", "--unit", l.units, "--done", "recovery"}, config...), more...)
	r := runCLIWithOpts(opts, append(args, "--json")...)
	var doc setupDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("setup %v: %v\n%s%s", args, err, r.stdout, r.stderr)
	}
	// The preview after it shows every part, also those of others.
	shown := runCLIWithOpts(opts, append([]string{"setup", "--unit", l.units}, config...)...)
	return ExitCodeFor(r.err), doc, shown.stdout + shown.stderr
}

func partOf(doc setupDocument, id string) setupPart {
	for _, p := range doc.Parts {
		if p.Unit.String() == id {
			return p
		}
	}
	return setupPart{}
}

// noCircle runs each next step that doc names. The step changes something or says why
// it cannot.
func (l *oneAccountLab) noCircle(t *testing.T, side string, doc setupDocument, config []string) {
	t.Helper()
	for _, next := range doc.Next {
		if !strings.Contains(next.Command, " setup --unit "+l.units) {
			t.Errorf("%s names %q", side, next.Command)
			continue
		}
		if next.Account == contract.PrivilegeRoot.String() {
			code, text := l.machine(t, config)
			said := strings.Contains(text, "is applied") || strings.Contains(text, "A person does this") || code != contract.ExitDone
			if !said {
				t.Errorf("%s sends the person to the administrator, who finds nothing to do:\n%s", side, text)
			}
			continue
		}
		code, again, _ := l.mine(t, config, "--apply")
		reason := again.Applied || len(again.Steps) > 0 || code != contract.ExitDone
		if !reason {
			t.Errorf("%s sends the person to %s, which finds nothing to do: %+v", side, next.Account, again)
		}
	}
}

// With one account for everything, a part of the machine that has nothing to do here
// holds no part of the account up, also not by what it needs itself.
func TestSetupWithOneAccount(t *testing.T) {
	t.Parallel()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		for written, config := range map[string]string{"no file": "", "single in the file": "topology = 'single'\n"} {
			t.Run(name+", "+written, func(t *testing.T) {
				l := newOneAccountLab(t, mac)
				var args []string
				file := filepath.Join(t.TempDir(), "single.toml") // l.config stays for the name of the machine below
				if config != "" {
					writeLabFile(t, file, config)
					args = []string{"--config", file}
				}
				// The administrator first. The name of the machine stays open, because
				// nothing names it.
				_, text := l.machine(t, args)
				for _, id := range l.skipped {
					if !strings.Contains(text, "  "+id+": not available") {
						t.Errorf("the administrator does not say that %s has nothing to do:\n%s", id, text)
					}
				}
				// Then the account. Its parts come into place, and no part of the machine
				// that has nothing to do sends the person back.
				code, doc, text := l.mine(t, args, "--apply")
				for _, id := range []string{"shell", "agent-placement"} {
					if got := partOf(doc, id); code != contract.ExitDone || got.State != health.InPlace {
						t.Errorf("%s = %s, setup = %d:\n%s", id, got.State, code, text)
					}
				}
				for _, id := range l.skipped {
					if got := partOf(doc, id); got.State != health.NotAvailable || got.Open || len(got.Findings) == 0 {
						t.Errorf("the account sees %s as %+v:\n%s", id, got, text)
					}
				}
				for _, p := range doc.Parts {
					if p.Open && p.Unit != contract.UnitMachineIdentity {
						t.Errorf("%s is open for the account: %+v", p.Unit, p)
					}
				}
				l.noCircle(t, "the account", doc, args)

				// After the name of the machine, nothing is left on either side. A file
				// that the person gives names it too.
				l.apply(t, contract.UnitMachineIdentity)
				if config != "" {
					writeLabFile(t, file, config+"[machine]\nhostname = 'lab-ws-01'\npretty_name = 'Lab Workstation'\n")
				}
				if code, text := l.machine(t, args); code != contract.ExitDone || strings.Contains(text, "Next, as root") {
					t.Errorf("the administrator after the name = %d:\n%s", code, text)
				}
				code, doc, text = l.mine(t, args, "--apply")
				if code != contract.ExitDone || !doc.Done || len(doc.Next) > 0 || strings.Contains(text, "belongs to the administrator") {
					t.Errorf("the account after the name = %d, next %q:\n%s", code, doc.Next, text)
				}
			})
		}
	}
}

// A part that the person chose and the plan leaves out is not in place. Setup names it with
// the reason of the plan, and does not end as if everything were done.
func TestSetupNamesAChosenPartThatThePlanLeavesOut(t *testing.T) {
	t.Parallel()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) {
			l := newOneAccountLab(t, mac)
			l.units = "tools,workspace"
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, "remove = ['runtimes']\n")
			args := []string{"--config", file}
			code, doc, text := l.mine(t, args, "--apply")
			const said = "Left out by the plan, so setup did nothing for tools: Requires runtimes, which is skipped. Removed in the planning configuration."
			if code != contract.ExitRefused || doc.Done || !strings.Contains(text, said) || strings.Contains(text, "is in place.") {
				t.Errorf("setup = %d, done %t:\n%s", code, doc.Done, text)
			}
			for _, id := range []string{"tools", "workspace"} {
				if got := partOf(doc, id); !got.Open || len(got.Findings) == 0 {
					t.Errorf("--json says about %s: %+v", id, got)
				}
			}
			if len(doc.Next) > 0 {
				t.Errorf("setup sends the person to %q, which leaves the parts out again", doc.Next)
			}
			// Every way to choose the parts: one part, a list, a stage, and no choice.
			const why = "Requires runtimes, which is skipped. Removed in the planning configuration."
			for _, choice := range [][]string{{"--unit", "tools"}, {"--unit", "tools,workspace"}, {"--stage", "agent"}, nil} {
				self := l.home.table.Spawn()
				opts := l.home.options(self)
				opts.MachineParts = l.parts.Parts
				opts.setup = &setupHooks{account: l.account, sel: l.opts.setup.sel}
				r := runCLIWithOpts(opts, append(append([]string{"setup", "--done", "recovery"}, choice...), args...)...)
				l.home.table.Kill(self)
				text := r.stdout + r.stderr
				if ExitCodeFor(r.err) != contract.ExitRefused || !strings.Contains(text, "tools") || !strings.Contains(text, why) || strings.Contains(text, "is in place.") {
					t.Errorf("setup %q = %d:\n%s", choice, ExitCodeFor(r.err), text)
				}
			}
		})
	}
}

// Parts that the person names and Ubuntu does not have are named as not available, and
// setup does not say that everything is in place.
func TestSetupNamesChosenPartsThatThisSystemLacks(t *testing.T) {
	l := newOneAccountLab(t, false)
	l.units = "indexing,orca"
	for _, apply := range [][]string{nil, {"--apply"}} {
		code, doc, text := l.mine(t, nil, apply...)
		for _, id := range []string{"indexing", "orca"} {
			if !strings.Contains(text, "Not available on this machine, so setup did nothing for "+id+": ") || partOf(doc, id).State != health.NotAvailable {
				t.Errorf("setup %q does not name %s:\n%s", apply, id, text)
			}
		}
		if code != contract.ExitDone || strings.Contains(text, "is in place.") || !strings.Contains(text, "None of these parts is on this machine") {
			t.Errorf("setup %q = %d:\n%s", apply, code, text)
		}
	}
	// baseline is on this machine and belongs to the administrator, so not every named
	// part is missing here.
	l.units = "baseline,indexing"
	_, _, text := l.mine(t, nil)
	if !strings.Contains(text, "Not available on this machine, so setup did nothing for indexing: ") || strings.Contains(text, "None of these parts is on this machine") {
		t.Errorf("setup --unit baseline,indexing:\n%s", text)
	}
}

// agent-placement and agent-settings alone take their own way through setup. A file
// that removes one of them still refuses it, before anything changes.
func TestSetupRefusesARemovedPartThatRunsAlone(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"agent-placement", "agent-settings"} {
		t.Run(id, func(t *testing.T) {
			l := newOneAccountLab(t, true)
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, "remove = ['"+id+"']\n")
			self := l.home.table.Spawn()
			opts := l.home.options(self)
			opts.MachineParts = l.parts.Parts
			opts.setup = &setupHooks{account: l.account, sel: l.opts.setup.sel}
			r := runCLIWithOpts(opts, "setup", "--unit", id, "--apply", "--config", file)
			l.home.table.Kill(self)
			text := r.stdout + r.stderr
			if ExitCodeFor(r.err) != contract.ExitRefused || !strings.Contains(text, "the plan leaves out "+id) {
				t.Errorf("setup --unit %s --apply = %d:\n%s", id, ExitCodeFor(r.err), text)
			}
		})
	}
}

// With separate accounts the account of the agents waits for accounts until an
// administrator has applied it. Then it goes on.
func TestSetupWithSeparateAccountsWaitsForAccounts(t *testing.T) {
	t.Parallel()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) {
			l := newOneAccountLab(t, mac)
			l.account, l.units = "agent-01", "shell,agent-placement" // one part alone runs its own command
			// The person has opened the session of the agent account.
			args := []string{"--config", l.config, "--done", "session"}
			l.apply(t, contract.UnitMachineIdentity)
			code, doc, text := l.mine(t, args, "--apply")
			if got := partOf(doc, "shell"); code != contract.ExitPersonMustAct || got.State != health.NotApplied || !slices.Contains(got.Findings, "waits for accounts") {
				t.Fatalf("shell before accounts = %+v, setup = %d:\n%s", got, code, text)
			}
			if !strings.Contains(text, "Next, as root: sudo "+stagedExecutable+" setup --unit "+l.units) {
				t.Errorf("the account does not name the administrator:\n%s", text)
			}
			l.noCircle(t, "the account", doc, args)
			l.apply(t, contract.UnitAccounts)
			// On a Mac packages-user of the admin account is still open, so setup names it.
			code, doc, text = l.mine(t, args, "--apply")
			if got := partOf(doc, "shell"); code != contract.ExitDone || got.State != health.InPlace || strings.Contains(text, "Next, as root") {
				t.Errorf("shell after accounts = %+v, setup = %d:\n%s", got, code, text)
			}
		})
	}
}
