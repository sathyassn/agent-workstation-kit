package cli

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentctl"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
	"github.com/sathyassn/agent-workstation-kit/internal/units/machineidentity"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
	"github.com/sathyassn/agent-workstation-kit/internal/units/ssh"
)

const (
	accountsSentence = " waits, because machine-identity was undone after accounts was applied. Check accounts first: " +
		"sudo /opt/agent-workstation-kit/bin/wskit accounts verify. Then start again."
	ownSentence = "accounts waits, because machine-identity was undone after it was applied. Check it first: " +
		"sudo /opt/agent-workstation-kit/bin/wskit accounts verify. Then start again."
	checkedAgain = "machine-identity was undone after accounts was applied. accounts was checked again and is in order"
	hostnameFile = "/etc/hostname"
)

// wholeLab is one machine with several real parts for an administrator, which depend on
// each other as the registry of the kit says.
type wholeLab struct {
	*partsLab
	config string
	tools  *platformtest.AccountTools
	// people is the machine of the part accounts, on which the test sets up the accounts by hand.
	people accounts.Machine
	// networkDown says that the private network is not up now.
	networkDown bool
}

func newWholeLab(t *testing.T, mac bool) *wholeLab {
	t.Helper()
	j, server := sshJourney(mac, sshOn())
	lab := newPartsLab(t)
	w := &wholeLab{partsLab: lab, config: filepath.Join(t.TempDir(), "config.toml")}
	const parts = "/var/lib/agent-workstation-kit/parts/"
	goos, sel := platform.Linux, planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
	if mac {
		goos, sel.Platform = platform.Darwin, "macos-26"
	}
	lab.system, lab.parts.OS = goos, goos
	var err error
	if w.tools, err = platformtest.NewAccountTools(lab.root, mac); err != nil {
		t.Fatal(err)
	}
	for path, text := range j.before {
		if !strings.HasPrefix(path, sshHomes) { // the accounts come first
			writeLabFile(t, filepath.Join(lab.root, path), text)
		}
	}
	for path, text := range map[string]string{
		"/etc/hosts": "127.0.0.1 localhost\n", hostnameFile: "earlier\n", "/etc/sudoers.d/README": "of the system\n", lingerFolder + "other": "",
		"/usr/bin/sudo": "a program\n", "/usr/sbin/visudo": "a program\n", "/usr/bin/tmux": "a program\n",
		polkitRules + "50-default.rules": "// of the system\n",
	} {
		writeLabFile(t, filepath.Join(lab.root, path), text)
	}
	writeLabFile(t, w.config, "remote_access = true\ntopology = 'separate'\n[machine]\nhostname = 'lab-ws-01'\npretty_name = 'Lab Workstation'\n"+
		"[accounts]\nsetup = 'admin'\nagent = 'agent-01'\npeople = ['lab']\n")

	j.part(lab) // makes the service manager of the SSH server
	names := platformtest.NewHostnameRunner(platformtest.HostnameState{Static: "earlier", Transient: "earlier", Pretty: "Earlier", LocalHostName: "Earlier"})
	mine := platformtest.NewAppFirewall(true)
	lab.command = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		switch filepath.Base(spec.Argv[0]) {
		case "hostnamectl", "scutil":
			return toolsOf(names)(ctx, spec)
		case "socketfilterfw":
			return toolsOf(mine)(ctx, spec)
		case "sh", "sshd", "systemctl", "launchctl", "env":
			return server.Run(ctx, spec)
		case "id", "visudo":
			return contract.CommandResult{}, nil
		}
		return toolsOf(w.tools)(ctx, spec)
	}

	host := labHost(lab)
	owned := host
	owned.Owner = w.tools.Owner
	identity := machineidentity.Machine{OS: machineidentity.OSLinux, Names: &linux.HostnameProvider{Runner: names}, Host: host, Dir: parts + "machine-identity"}
	people := accounts.Machine{OS: accounts.OSLinux, Accounts: linux.NewAccounts(owned), Host: owned, Dir: parts + "accounts"}
	if mac {
		identity.OS, identity.Names = machineidentity.OSMacOS, &darwin.HostnameProvider{Runner: names}
		people.OS, people.Accounts = accounts.OSMacOS, darwin.NewAccounts(owned)
	}
	w.people = people
	network := func(context.Context) (meshvpn.Network, error) {
		if w.networkDown {
			return meshvpn.Network{State: meshvpn.Disconnected}, nil
		}
		return meshvpn.Network{State: meshvpn.Up, Interface: "tailscale0"}, nil
	}
	all := []managedPart{
		{
			id: contract.UnitMachineIdentity, keys: machineidentity.Keys(), check: machineidentity.CheckOptions,
			new: func() (*managed.Unit, error) { return machineidentity.NewOn(identity) },
		},
		{
			id: contract.UnitAccounts, keys: accounts.Keys(), accounts: true, check: accounts.CheckOptions,
			new: func() (*managed.Unit, error) { return accounts.NewOn(people) },
		},
		newSSHPart(ssh.Options{
			Accounts: accountsOfLab{people.Accounts}, Guard: lab.guard, Host: host, OS: goos, Dir: parts + "ssh", PrivateNetwork: network,
			AddressesOf: func(string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("198.51.100.7")}, nil },
		}, sel),
	}
	if mac {
		all = append(all, firewallWith(firewall.Options{
			OS: goos, Host: host, Dir: parts + "firewall", Guard: lab.guard, PrivateNetwork: network,
			Login:       func(context.Context) (firewall.Login, error) { return firewall.Login{Way: guard.Console}, nil },
			InterfaceOf: func(netip.Addr) (string, error) { return "", nil },
		}))
	} else {
		all = append(all, managedPart{
			id: contract.UnitAgentctl, keys: agentctl.Keys(), accounts: true, check: agentctl.CheckOptions,
			new: func() (*managed.Unit, error) {
				return agentctl.NewOn(agentctl.Machine{Host: host, Dir: parts + "agentctl", AccountsOptions: func() (contract.Inputs, bool, error) {
					return accounts.Remembered(people)
				}})
			},
		})
	}
	for _, p := range all {
		p.sel = sel
		lab.parts.Parts[p.id] = p.connect()
	}
	lab.opts.MachineParts, lab.opts.StaleWait = lab.parts.Parts, lab.parts.StaleWait
	lab.opts.geteuid = func() int { return 0 }
	lab.opts.setup = &setupHooks{sel: sel}
	w.apply(t, contract.UnitBaseline)
	return w
}

// accountsOfLab are the accounts of the made-up machine, with the owner that the files of
// the test have.
type accountsOfLab struct{ ssh.Accounts }

func (a accountsOfLab) Account(ctx context.Context, name string) (contract.AccountEntry, bool, error) {
	entry, found, err := a.Accounts.Account(ctx, name)
	entry.UID, entry.Home = os.Getuid(), sshHomes+name
	return entry, found, err
}

func (w *wholeLab) apply(t *testing.T, id contract.UnitID, ways ...guard.Way) {
	t.Helper()
	args := []string{id.String(), "apply"}
	if id != contract.UnitBaseline {
		args = append(args, "--config", w.config)
	}
	if id == contract.UnitAccounts {
		// The part only looks, so an administrator sets up the accounts of w.config by hand.
		setUpByHand(t, w.people, "agent-01", []string{"lab"}, nil, "admin", "lab")
	}
	doc := w.preview(t, args...)
	if len(doc.BlockedBy) > 0 || doc.ApprovalPhrase == "" {
		t.Fatalf("the preview of %s = %+v", id, doc)
	}
	w.approved(t, ways, "is applied and checked", id.String(), "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	switch id {
	case contract.UnitAccounts: // the person brings a key
		for _, name := range []string{"lab", "admin"} {
			writeLabFile(t, filepath.Join(w.root, sshHomes, name, sshKeys), sshPublicKey())
		}
	case contract.UnitMachineIdentity:
		w.named(t, "lab-ws-01")
	}
}

// named writes the file in which Ubuntu keeps the name of the machine.
func (w *wholeLab) named(t *testing.T, name string) {
	t.Helper()
	writeLabFile(t, filepath.Join(w.root, hostnameFile), name+"\n")
}

func (w *wholeLab) undo(t *testing.T, id contract.UnitID, ways ...guard.Way) {
	t.Helper()
	doc := w.preview(t, id.String(), "revert")
	w.approved(t, ways, "is undone", id.String(), "revert", "--apply", "--approve-plan", doc.ApprovalPhrase)
	if id == contract.UnitMachineIdentity {
		w.named(t, "earlier")
	}
}

// waitsNow is the sentence of the preview of a part that waits. The preview then gives no
// value.
func (w *wholeLab) waitsNow(t *testing.T, id contract.UnitID) string {
	t.Helper()
	doc := w.preview(t, id.String(), "apply", "--config", w.config)
	if doc.Saved || doc.ApprovalPhrase != "" || doc.ApplyCommand != "" || len(doc.BlockedBy) == 0 {
		t.Fatalf("the preview of %s lets a person approve it: %+v", id, doc)
	}
	return doc.BlockedBy[0]
}

func onBothSystems(t *testing.T, do func(t *testing.T, mac bool)) {
	t.Helper()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		t.Run(name, func(t *testing.T) { t.Parallel(); do(t, mac) })
	}
}

// The whole way that a person walks: apply, undo of a part below, check, next apply.
func TestAfterAnUndoAPersonGoesOnWithACheck(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, mac bool) {
		w := newWholeLab(t, mac)
		w.apply(t, contract.UnitMachineIdentity)
		w.apply(t, contract.UnitAccounts)
		early := w.preview(t, "ssh", "apply", "--config", w.config).ApprovalPhrase
		w.undo(t, contract.UnitMachineIdentity)

		// The part that comes next names the block and the command, and so does its apply
		// with a value from before the undo.
		if got := w.waitsNow(t, contract.UnitSSH); got != "ssh"+accountsSentence {
			t.Errorf("the preview of ssh says %q", got)
		}
		w.want(t, contract.ExitDone, "Blocked: ssh"+accountsSentence, "ssh", "plan", "--config", w.config)
		refused := w.want(t, contract.ExitPersonMustAct, "ssh"+accountsSentence, "ssh", "apply", "--apply", "--approve-plan", early)
		if strings.Contains(refused, "stale") {
			t.Errorf("the refusal has another text besides: %q", refused)
		}

		// Everybody who asks sees the mark.
		if got := w.waitsNow(t, contract.UnitAccounts); got != ownSentence {
			t.Errorf("the preview of accounts says %q", got)
		}
		w.want(t, contract.ExitPersonMustAct, "accounts is applied.\n"+ownSentence, "accounts", "status")
		w.want(t, contract.ExitDone, "ssh is not applied.", "ssh", "status")
		opts := doctorLab(t, w.system)
		opts.MachineParts, opts.StaleWait = w.opts.MachineParts, w.opts.StaleWait
		doc, text, code := doctorAnswer(t, opts)
		if code != contract.ExitPersonMustAct || stateOf(t, doc, contract.UnitAccounts) != health.WaitsForCheck ||
			!strings.Contains(text, ownSentence) || !strings.Contains(text, "Next: Check it: `sudo /opt/agent-workstation-kit/bin/wskit accounts verify`.") {
			t.Errorf("doctor = %d:\n%s", code, text)
		}

		// Without the rights nothing changes, and the command is there.
		w.admin = false
		w.want(t, contract.ExitPersonMustAct, "sudo /opt/agent-workstation-kit/bin/wskit accounts verify", "accounts", "verify")
		w.admin = true
		w.waitsNow(t, contract.UnitSSH)

		w.want(t, contract.ExitDone, "PASS after_an_undo: "+checkedAgain, "accounts", "verify")
		if again := w.want(t, contract.ExitDone, "accounts verified", "accounts", "verify"); strings.Contains(again, "after_an_undo") {
			t.Errorf("the mark is still there: %s", again)
		}
		w.want(t, contract.ExitDone, "accounts is applied.", "accounts", "status")
		if doc, text, _ = doctorAnswer(t, opts); stateOf(t, doc, contract.UnitAccounts) != health.InPlace {
			t.Errorf("doctor after the check:\n%s", text)
		}
		w.apply(t, contract.UnitSSH, guard.PrivateNetworkSSH)
	})
}

// Setup names the same step, and never ends with the status of an engine that is stuck.
func TestSetupAfterAnUndoNamesTheCheck(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, mac bool) {
		w := newWholeLab(t, mac)
		l := &setupLab{partsLab: w.partsLab, config: w.config}
		w.apply(t, contract.UnitMachineIdentity)
		w.apply(t, contract.UnitAccounts)
		w.undo(t, contract.UnitMachineIdentity)
		l.want(t, contract.ExitDone, ownSentence, l.setup()...)
		l.answers(func(question string) (string, bool) {
			return "\n", strings.Contains(question, "preview of firewall") // it would hold up everything after it
		})
		text := l.want(t, contract.ExitPersonMustAct, ownSentence, l.setup("--unit", "accounts,ssh", "--apply")...)
		if !strings.Contains(text, "ssh"+accountsSentence+"\n    waits for accounts") || strings.Contains(text, "stale") {
			t.Errorf("setup says:\n%s", text)
		}
		w.want(t, contract.ExitDone, checkedAgain, "accounts", "verify")
		if text = l.want(t, contract.ExitDone, "accounts: in place", l.setup()...); strings.Contains(text, "was undone after") {
			t.Errorf("setup after the check says:\n%s", text)
		}
	})
}

// A check that finds a difference leaves the mark. wskit writes no home, so an administrator
// closes the folder again by hand. With nothing to write, the preview names the check, and only
// that check takes the mark away.
func TestADifferenceLeavesTheMark(t *testing.T) {
	t.Parallel()
	onBothSystems(t, func(t *testing.T, mac bool) {
		w := newWholeLab(t, mac)
		w.apply(t, contract.UnitMachineIdentity)
		w.apply(t, contract.UnitAccounts)
		w.undo(t, contract.UnitMachineIdentity)
		home := filepath.Join(w.root, "home", "agent-01")
		if mac {
			home = filepath.Join(w.root, "Users", "agent-01")
		}
		if err := os.Chmod(home, 0o755); err != nil { //nolint:gosec // somebody opened the folder
			t.Fatal(err)
		}
		w.want(t, contract.ExitFailed, "accounts waits until this check finds everything in order", "accounts", "verify")
		if got := w.waitsNow(t, contract.UnitSSH); got != "ssh"+accountsSentence {
			t.Errorf("after a check with a difference ssh says %q", got)
		}
		// The open home blocks the plan. Then no apply can follow, so the preview promises no
		// check by an apply, gives no value and leaves the folder as it is.
		doc := w.preview(t, "accounts", "apply")
		blocked, notes := strings.Join(doc.BlockedBy, "\n"), strings.Join(doc.Notes, "\n")
		if doc.ApprovalPhrase != "" || !strings.Contains(blocked, "The home folder of agent-01 has the rights 0755, and only its owner may open it (0700).") ||
			strings.Contains(notes, "This apply also checks the whole part again.") {
			t.Errorf("the preview with the open home: blocked %q, notes %q, value %q", blocked, notes, doc.ApprovalPhrase)
		}
		if info, err := os.Stat(home); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("the preview changed the open home: %v, %v", info, err)
		}
		setUpByHand(t, w.people, "agent-01", []string{"lab"}, nil, "admin", "lab")
		if got := w.waitsNow(t, contract.UnitAccounts); got != ownSentence {
			t.Errorf("with nothing to write the preview of accounts says %q", got)
		}
		w.want(t, contract.ExitDone, "PASS after_an_undo: "+checkedAgain, "accounts", "verify")
		w.want(t, contract.ExitDone, "accounts is applied.", "accounts", "status")
		if got := w.preview(t, "ssh", "apply", "--config", w.config); got.ApprovalPhrase == "" {
			t.Errorf("ssh still waits: %+v", got)
		}
	})
}

// What a part needs from the one that was undone is looked at again, over several levels
// and in the right order. An undo itself never waits.
func TestSeveralPartsAreCheckedInTheirOrder(t *testing.T) {
	t.Parallel()
	w := newWholeLab(t, false)
	for _, id := range []contract.UnitID{contract.UnitMachineIdentity, contract.UnitAccounts, contract.UnitAgentctl} {
		w.apply(t, id)
	}
	w.apply(t, contract.UnitSSH, guard.PrivateNetworkSSH)
	w.undo(t, contract.UnitMachineIdentity)

	const command = "sudo /opt/agent-workstation-kit/bin/wskit "
	const both = "agentctl waits, because machine-identity was undone after accounts was applied, and machine-identity was undone after agentctl was applied. " +
		"Check these parts first, in this order: " + command + "accounts verify; " + command + "agentctl verify. Then start again."
	if got := w.waitsNow(t, contract.UnitAgentctl); got != both {
		t.Errorf("the preview of agentctl says %q", got)
	}
	// Its own check is good and does not count yet.
	w.want(t, contract.ExitPersonMustAct, "agentctl stale", "agentctl", "verify")
	w.want(t, contract.ExitPersonMustAct, both, "agentctl", "status")
	w.want(t, contract.ExitDone, checkedAgain, "accounts", "verify")

	// The commands of agentctl still have the name that the machine had before the undo.
	// The files of the part are as it left them, so only a second look finds that.
	shown := w.want(t, contract.ExitFailed, "FAIL after_an_undo: the part would now set this in another way: replace files:"+agentctlTarget, "agentctl", "verify")
	if strings.Contains(shown, "record.json") {
		t.Errorf("the check names the record of the kit:\n%s", shown)
	}
	w.apply(t, contract.UnitAgentctl)
	if data, err := os.ReadFile(filepath.Join(w.root, agentctlTarget)); err != nil || !strings.Contains(string(data), "AGENTCTL_TARGET='earlier'") { //nolint:gosec // below the test's own folder
		t.Errorf("%s = %q, %v", agentctlTarget, data, err)
	}
	w.want(t, contract.ExitDone, "PASS after_an_undo", "ssh", "verify")

	// accounts goes while it has a mark. Its undo keeps the account, but the options that
	// agentctl compares the groups with are gone.
	w.apply(t, contract.UnitMachineIdentity)
	w.undo(t, contract.UnitMachineIdentity)
	w.undo(t, contract.UnitAccounts)
	w.want(t, contract.ExitFailed, "FAIL after_an_undo: The part accounts has kept no options here, so wskit cannot tell who may be in the groups of agent-01. Apply accounts first",
		"agentctl", "verify")
	if got := w.waitsNow(t, contract.UnitAgentctl); !strings.Contains(got, "agentctl waits, because accounts was undone after it was applied.") {
		t.Errorf("without the account agentctl says %q", got)
	}
	w.undo(t, contract.UnitAgentctl)
	w.want(t, contract.ExitDone, "agentctl is not applied.", "agentctl", "status")
}

// sshd does not know whether a firewall stands before it, and it cannot say what happens on
// a network that is not up.
func TestSSHAfterTheUndoOfTheFirewall(t *testing.T) {
	t.Parallel()
	w := newWholeLab(t, true)
	w.apply(t, contract.UnitAccounts)
	w.apply(t, contract.UnitFirewall, guard.Console)
	w.apply(t, contract.UnitSSH, guard.PrivateNetworkSSH)
	w.want(t, contract.ExitDone, "ssh verified", "ssh", "verify")
	w.undo(t, contract.UnitFirewall, guard.Console)

	const gone = "ssh needs firewall, and that was undone. Apply it first: sudo /opt/agent-workstation-kit/bin/wskit firewall apply"
	w.want(t, contract.ExitFailed, "FAIL after_an_undo: "+gone, "ssh", "verify")
	if got := w.waitsNow(t, contract.UnitSSH); got != gone {
		t.Errorf("the preview of ssh says %q", got)
	}
	w.apply(t, contract.UnitFirewall, guard.PrivateNetworkSSH)
	w.networkDown = true
	w.want(t, contract.ExitPersonMustAct, "ssh still waits: this check could not look at everything (sshd for admin)", "ssh", "verify")
	w.networkDown = false
	w.want(t, contract.ExitDone, "PASS after_an_undo: firewall was undone after ssh was applied.", "ssh", "verify")
}

// A check that somebody cuts off proves nothing.
func TestACheckThatIsCutOffLeavesTheMark(t *testing.T) {
	t.Parallel()
	w := newWholeLab(t, false)
	w.apply(t, contract.UnitMachineIdentity)
	w.apply(t, contract.UnitAccounts)
	w.undo(t, contract.UnitMachineIdentity)
	whole := w.parts.Parts[contract.UnitAccounts]
	cut := whole
	ctx, cancel := context.WithCancel(t.Context())
	cut.Verify = func(ctx context.Context, u engine.RootUnit) (contract.Result, error) {
		res, err := whole.Verify(ctx, u)
		cancel()
		return res, err
	}
	w.parts.Parts[contract.UnitAccounts] = cut
	if err := Execute(ctx, []string{"accounts", "verify"}, w.opts); ExitCodeFor(err) != contract.ExitCancelled {
		t.Errorf("a cut check ends with %v", err)
	}
	w.parts.Parts[contract.UnitAccounts] = whole
	if got := w.waitsNow(t, contract.UnitSSH); got != "ssh"+accountsSentence {
		t.Errorf("after a cut check ssh says %q", got)
	}
}

// While the safety timer guards a change, a check still answers and leaves the mark.
func TestACheckBesideAGuardedChangeLeavesTheMark(t *testing.T) {
	t.Parallel()
	w := newWholeLab(t, true)
	w.apply(t, contract.UnitMachineIdentity)
	w.apply(t, contract.UnitAccounts)
	doc := w.preview(t, "firewall", "apply", "--config", w.config)
	w.undo(t, contract.UnitMachineIdentity)
	w.want(t, contract.ExitPersonMustAct, "waits for you", "firewall", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	shown := w.want(t, contract.ExitPersonMustAct, "accounts stale", "accounts", "verify")
	if !strings.Contains(shown, "Nothing else changes until a person confirms that change") {
		t.Errorf("the check says:\n%s", shown)
	}
	w.confirm(t)
	w.want(t, contract.ExitDone, checkedAgain, "accounts", "verify")
}

// An apply takes its own mark away only when the check at its end saw everything and found
// nothing to do. Otherwise what it wrote stays, the mark stays, and the same verify command
// takes it away later.
func TestAnApplyWithoutAWholeGoodCheckLeavesTheMark(t *testing.T) {
	t.Parallel()
	const differs = "the part would now set this in another way: replace files:/etc/demo.conf"
	again := func(found []string, err error) func(*RootPart) {
		return func(p *RootPart) {
			p.Again = func(context.Context, engine.RootUnit) ([]string, error) { return found, err }
		}
	}
	for name, tc := range map[string]struct {
		change func(*RootPart)
		why    string
	}{
		"a check that is only partial": {func(p *RootPart) {
			whole := p.Verify
			p.Verify = func(ctx context.Context, u engine.RootUnit) (contract.Result, error) {
				res, err := whole(ctx, u)
				res.Checks = append(slices.Clone(res.Checks), contract.CheckResult{Name: "the private network", OK: true, Partial: true, Detail: "it is not up"})
				return res, err
			}
		}, "this check could not look at everything (the private network)"},
		"a plan that still differs":    {again([]string{differs}, nil), differs},
		"a check that does not finish": {again(nil, errors.New("no such disk")), "the check did not finish: no such disk"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWholeLab(t, false)
			w.apply(t, contract.UnitMachineIdentity)
			w.apply(t, contract.UnitAccounts)
			w.undo(t, contract.UnitMachineIdentity)
			// wskit writes no home, so here the apply has only its record to write: the options
			// name admin as an operator too, and the administrator added it to the group by hand.
			writeLabFile(t, w.config, "remote_access = true\ntopology = 'separate'\n[machine]\nhostname = 'lab-ws-01'\npretty_name = 'Lab Workstation'\n"+
				"[accounts]\nsetup = 'admin'\nagent = 'agent-01'\npeople = ['lab']\noperators = ['lab', 'admin']\n")
			setUpByHand(t, w.people, "agent-01", []string{"lab", "admin"}, nil, "admin", "lab")
			home := filepath.Join(w.root, "home", "agent-01")
			rights := func() os.FileMode {
				info, err := os.Stat(home)
				if err != nil {
					t.Fatal(err)
				}
				return info.Mode().Perm()
			}
			before := rights()
			doc := w.preview(t, "accounts", "apply", "--config", w.config)
			// Among the changes that the plan lists, only the record may do something.
			const record = "files:/var/lib/agent-workstation-kit/parts/accounts/record.json"
			written := 0
			for _, c := range doc.Changes {
				switch {
				case string(c.Action) == string(contract.ActionNone):
				case string(c.Target) == record:
					written++
				default:
					t.Errorf("the apply would change %s (%s); only the record may change", c.Target, c.Action)
				}
			}
			if written != 1 || doc.ApprovalPhrase == "" || !strings.Contains(strings.Join(doc.Notes, "\n"), "This apply also checks the whole part again.") {
				t.Errorf("the preview with only the record to write: %+v", doc)
			}
			whole := w.parts.Parts[contract.UnitAccounts]
			changed := whole
			tc.change(&changed)
			w.parts.Parts[contract.UnitAccounts] = changed
			shown := w.want(t, contract.ExitPersonMustAct, "accounts is applied, and what it wrote stays in place.\naccounts still waits, because machine-identity was undone after it was applied",
				"accounts", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
			for _, text := range []string{tc.why, "Check it again after that: sudo /opt/agent-workstation-kit/bin/wskit accounts verify"} {
				if !strings.Contains(shown, text) {
					t.Errorf("the apply does not say %q:\n%s", text, shown)
				}
			}
			if got := rights(); got != before {
				t.Errorf("the apply left the folder with %v, want %v", got, before)
			}
			w.want(t, contract.ExitPersonMustAct, "accounts is applied.\n"+ownSentence, "accounts", "status")
			if got := w.waitsNow(t, contract.UnitSSH); got != "ssh"+accountsSentence {
				t.Errorf("ssh says %q", got)
			}
			w.parts.Parts[contract.UnitAccounts] = whole
			w.want(t, contract.ExitDone, "PASS after_an_undo: "+checkedAgain, "accounts", "verify")
		})
	}
}

// The safety timer can still take a change back, so the apply of ssh leaves its mark. After
// the person confirmed, only a check with the private network takes it away.
func TestAnApplyUnderTheSafetyTimerLeavesTheMark(t *testing.T) {
	t.Parallel()
	w := newWholeLab(t, false)
	w.apply(t, contract.UnitMachineIdentity)
	w.apply(t, contract.UnitAccounts)
	w.apply(t, contract.UnitSSH, guard.PrivateNetworkSSH)
	w.undo(t, contract.UnitMachineIdentity)
	w.want(t, contract.ExitDone, checkedAgain, "accounts", "verify")
	const why = "machine-identity was undone after it was applied"
	again := func() {
		t.Helper()
		if err := os.Chmod(filepath.Join(w.root, sshOwnUbuntu), 0o644); err != nil { //nolint:gosec // somebody opened the file
			t.Fatal(err)
		}
		doc := w.preview(t, "ssh", "apply", "--config", w.config)
		if notes := strings.Join(doc.Notes, "\n"); !strings.Contains(notes, "After you confirm this change, check ssh once more: sudo /opt/agent-workstation-kit/bin/wskit ssh verify.") {
			t.Errorf("the preview says %q", notes)
		}
		w.want(t, contract.ExitPersonMustAct, "Machine-identity was undone after ssh was applied. After you confirm this change, check ssh: sudo /opt/agent-workstation-kit/bin/wskit ssh verify",
			"ssh", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	}

	again()
	w.timer.now += safetytimer.DefaultConfirmTime
	if r := w.check(t); r == nil || r.Outcome != safetytimer.OutcomeTakenBack {
		t.Fatalf("after the deadline: %+v", r)
	}
	w.want(t, contract.ExitDriftFound, why, "ssh", "status")

	w.networkDown = true
	again()
	w.confirm(t)
	w.want(t, contract.ExitPersonMustAct, why, "ssh", "status")
	w.want(t, contract.ExitPersonMustAct, "ssh still waits: this check could not look at everything (sshd for admin)", "ssh", "verify")
	w.networkDown = false
	w.want(t, contract.ExitDone, "PASS after_an_undo", "ssh", "verify")
	w.want(t, contract.ExitDone, "ssh is applied.", "ssh", "status")
}

// Another person can be faster with the same check. Then nothing is left to do.
func TestACheckAfterTheMarkIsGoneIsDone(t *testing.T) {
	t.Parallel()
	w := newWholeLab(t, false)
	w.apply(t, contract.UnitMachineIdentity)
	w.apply(t, contract.UnitAccounts)
	w.undo(t, contract.UnitMachineIdentity)
	open := w.parts.Open
	// The check has read that accounts waits, and has no lock yet.
	w.parts.Open = func(ctx context.Context, u engine.RootUnit) (*engine.Engine, error) {
		w.parts.Open = open
		w.want(t, contract.ExitDone, checkedAgain, "accounts", "verify")
		return open(ctx, u)
	}
	w.want(t, contract.ExitDone, "PASS after_an_undo: nothing waits any more", "accounts", "verify")
	w.want(t, contract.ExitDone, "accounts is applied.", "accounts", "status")
}

// Every part of an account has a journal of its own. Neither a mark on accounts, which they
// all depend on, nor the undo of another part of the account holds one of them.
func TestAnUndoOfAnAccountPartHoldsNoOtherPart(t *testing.T) {
	w := newWholeLab(t, runtime.GOOS == platform.Darwin)
	w.apply(t, contract.UnitMachineIdentity)
	w.apply(t, contract.UnitAccounts)
	w.undo(t, contract.UnitMachineIdentity)
	marked := func() {
		t.Helper()
		if got := w.waitsNow(t, contract.UnitAccounts); got != ownSentence {
			t.Errorf("the preview of accounts says %q", got)
		}
	}
	marked()
	defer marked()

	h := newRuntimesHome(t)
	h.public = filepath.Dir(filepath.Join(w.root, labReceiptPath))
	h.ok(t, "shell", "apply", "--apply")
	h.ok(t, applyRuntimes...)
	h.ok(t, h.approved(t, []string{"shell", "revert"})...)
	says(t, h.ok(t, "runtimes", "verify"), "runtimes: verified")
	says(t, h.ok(t, applyRuntimes...), "no file changes needed")
	h.ok(t, h.approved(t, revertRuntimes)...)
	says(t, h.ok(t, applyRuntimes...), "Applied runtimes")
}
