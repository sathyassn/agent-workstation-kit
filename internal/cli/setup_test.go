package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/snapshots/snapshotstest"
)

const (
	approvalLine = "Approval value: "
	// rootInPlace is how setup ends in the lab, which has only three parts of the
	// machine. It names the others.
	rootInPlace = "Every part of root that fits this machine is in place. Not on this machine: "
)

// setupLab is a machine with three parts for an administrator: the baseline, one
// with files and settings, and snapshots.
type setupLab struct {
	*partsLab
	disk   *snapshotstest.Machine
	config string
	// questions are those that the terminal showed.
	questions []string
}

func newSetupLab(t *testing.T) *setupLab {
	t.Helper()
	return newSetupLabOn(t, "btrfs")
}

// newSetupLabOn is newSetupLab with another file system.
func newSetupLabOn(t *testing.T, fsType string) *setupLab {
	t.Helper()
	lab := newPartsLab(t)
	j, disk := snapshotJourney(t, fsType)
	parts := []managedPart{j.part(lab), demoPart(lab)}
	l := &setupLab{partsLab: lab, disk: disk(), config: filepath.Join(t.TempDir(), "config.toml")}
	tools := toolsOf(l.disk)
	lab.command = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if spec.Argv[0] == "/usr/sbin/demo" {
			return contract.CommandResult{}, nil
		}
		return tools(ctx, spec)
	}
	for _, part := range parts {
		lab.parts.Parts[part.id] = part.connect()
	}
	lab.part = contract.UnitMachineIdentity
	writeLabFile(t, l.config, "add = ['snapshots']\n")
	writeLabFile(t, filepath.Join(lab.root, "/etc/demo.conf"), "system\n")
	lab.opts.MachineParts = lab.parts.Parts
	lab.opts.geteuid = func() int { return 0 }
	lab.opts.setup = &setupHooks{
		sel: planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed},
	}
	return l
}

// answers makes a terminal at which a person reads the approval value and types
// it. other answers a question instead when it is not nil.
func (l *setupLab) answers(other func(question string) (string, bool)) {
	l.opts.setup.ask = func(question string) (string, error) {
		l.questions = append(l.questions, question)
		if other != nil {
			if answer, ok := other(question); ok {
				return answer, nil
			}
		}
		if !strings.Contains(question, "approval value") {
			return "yes\n", nil
		}
		shown := l.out.String()
		value, _, _ := strings.Cut(shown[strings.LastIndex(shown, approvalLine)+len(approvalLine):], "\n")
		return value + "\n", nil
	}
}

func (l *setupLab) setup(more ...string) []string {
	return append([]string{"setup", "--config", l.config}, more...)
}

func (l *setupLab) files(t *testing.T) map[string]string {
	t.Helper()
	return journey{}.machine(t, l.partsLab)
}

func TestSetupOfTheMachine(t *testing.T) {
	t.Parallel()
	l := newSetupLab(t)
	before := l.files(t)
	l.answers(nil)
	text := l.want(t, contract.ExitDone, "Nothing was changed.", l.setup()...)
	for _, want := range []string{
		"A person does this first: Confirm that console recovery", "baseline: not applied", "machine-identity: not applied", "snapshots: not applied",
		"shell: belongs to the account", "tools: belongs to the account", "Next, as root: sudo " + stagedExecutable + " setup --config",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the preview does not say %q:\n%s", want, text)
		}
	}
	assertMachine(t, "after the preview", l.files(t), before)
	if len(l.questions) != 0 {
		t.Errorf("the preview asked %q", l.questions)
	}

	text = l.want(t, contract.ExitDone, rootInPlace, l.setup("--apply")...)
	if !strings.Contains(text, "Next, as setup-user: wskit setup --config") {
		t.Errorf("the way to the other half is missing:\n%s", text)
	}
	if len(l.questions) != 4 { // the recovery and three parts
		t.Errorf("questions = %q", l.questions)
	}
	if !slices.Equal(l.disk.Taken(), []string{btrfsFirst}) {
		t.Errorf("snapshots = %q", l.disk.Taken())
	}

	// The second time there is nothing to ask and nothing to do.
	after := l.files(t)
	l.questions = nil
	l.want(t, contract.ExitDone, rootInPlace, l.setup("--apply")...)
	if len(l.questions) != 0 {
		t.Errorf("the second run asked %q", l.questions)
	}
	assertMachine(t, "after the second run", l.files(t), after)
}

// Nobody may believe in a snapshot that this machine cannot take.
func TestSetupNamesAPartThatDoesNotFit(t *testing.T) {
	t.Parallel()
	l := newSetupLabOn(t, "ext4")
	l.answers(nil)
	const missing = "is in place. Not on this machine: snapshots. The lines above say why."
	text := l.want(t, contract.ExitDone, "Every part of root that fits this machine "+missing, l.setup("--apply", "--unit", "baseline,snapshots")...)
	if !strings.Contains(text, "snapshots: not available\n    ") || !strings.Contains(text, "file system ext4, which has no snapshots") {
		t.Errorf("the reason is missing:\n%s", text)
	}
	if got := l.disk.Taken(); len(got) != 0 {
		t.Errorf("snapshots = %q", got)
	}
	// When every part fits, the sentence has no exception.
	l = newSetupLab(t)
	l.answers(nil)
	l.want(t, contract.ExitDone, "Every part of root is in place.", l.setup("--apply", "--unit", "baseline,snapshots")...)
}

// The same command goes on after every cut.
func TestSetupGoesOnAfterACut(t *testing.T) {
	t.Parallel()
	whole := newSetupLab(t)
	whole.answers(nil)
	whole.want(t, contract.ExitDone, "is in place", whole.setup("--apply")...)
	names := func(files map[string]string) []string {
		var out []string
		for name := range files {
			if !strings.HasSuffix(name, "/") {
				out = append(out, name)
			}
		}
		slices.Sort(out)
		return out
	}
	want := names(whole.files(t))
	total := whole.changes
	if total < 10 {
		t.Fatalf("setup made only %d changes", total)
	}
	for cut := 1; cut <= total; cut++ {
		t.Run(fmt.Sprint(cut), func(t *testing.T) {
			t.Parallel()
			l := newSetupLab(t)
			l.answers(nil)
			if !l.tryCutOff(t, cut, l.setup("--apply")...) {
				t.Fatal("nothing was cut")
			}
			l.want(t, contract.ExitDone, rootInPlace, l.setup("--apply")...)
			if got := names(l.files(t)); !slices.Equal(got, want) {
				t.Errorf("files = %q, want %q", got, want)
			}
			if got := l.disk.Taken(); !slices.Equal(got, []string{btrfsFirst}) {
				t.Errorf("snapshots = %q", got)
			}
		})
	}
}

// A failed snapshot is reported, and the other parts go on.
func TestSetupGoesOnAfterAFailedPart(t *testing.T) {
	t.Parallel()
	l := newSetupLab(t)
	l.answers(nil)
	l.disk.Fill()
	text := l.want(t, contract.ExitFailed, "snapshots: failing", l.setup("--apply")...)
	if !strings.Contains(text, "machine-identity: in place") || !strings.Contains(text, "ended with status 1") {
		t.Errorf("setup says\n%s", text)
	}
}

func TestSetupLeavesOpenWhatAPersonLeavesOpen(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		word, answer string
		wants        []string
	}{
		"the recovery is not confirmed": {"Is this done?", "no\n", []string{"baseline: waits for person", "machine-identity: not applied\n    waits for baseline"}},
		"no approval":                   {"baseline", "\n", []string{"baseline: waits for person", "snapshots: not applied\n    waits for baseline"}},
		"another value":                 {"baseline", "000000000000\n", []string{"Preview it again with", "snapshots: not applied\n    waits for baseline"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newSetupLab(t)
			before := l.files(t)
			l.answers(func(question string) (string, bool) { return tc.answer, strings.Contains(question, tc.word) })
			if strings.HasPrefix(name, "the recovery") {
				// Nothing else is asked for a part that nobody may start.
				l.answers(func(string) (string, bool) { return tc.answer, true })
			}
			text := l.want(t, contract.ExitPersonMustAct, "Next, as root:", l.setup("--apply", "--unit", "baseline,snapshots,machine-identity")...)
			for _, want := range tc.wants {
				if !strings.Contains(text, want) {
					t.Errorf("setup does not say %q:\n%s", want, text)
				}
			}
			assertMachine(t, "after "+name, l.files(t), before)
		})
	}
}

// Nothing else goes on over an interrupted run, so setup closes it or stops.
func TestSetupStopsAtAnInterruptedRun(t *testing.T) {
	t.Parallel()
	l := newSetupLab(t)
	l.answers(nil)
	l.cutOff(t, 6, l.setup("--apply")...)
	l.want(t, contract.ExitRecoveryBlocks, "The apply of machine-identity was interrupted", l.setup()...)
	l.answers(func(string) (string, bool) { return "\n", true })
	l.questions = nil
	l.want(t, contract.ExitRecoveryBlocks, "Next, as root: sudo "+stagedExecutable+" setup", l.setup("--apply")...)
	// This approval puts something back, so the question does not speak of an apply.
	if want := []string{"Type the approval value to do what this preview of machine-identity shows, or press Enter to leave it open: "}; !slices.Equal(l.questions, want) {
		t.Errorf("questions = %q, want %q", l.questions, want)
	}
	// The part need not be one of those that the person chose.
	l.answers(nil)
	l.want(t, contract.ExitDone, "The interrupted apply of machine-identity is closed", l.setup("--apply", "--unit", "baseline,snapshots")...)
}

// Without a terminal nobody answers, so setup stops and prints the command.
func TestSetupWithoutATerminal(t *testing.T) {
	t.Parallel()
	l := newSetupLab(t)
	before := l.files(t)
	read := func(code contract.ExitCode, args ...string) setupDocument {
		t.Helper()
		got, shown := l.run(t, l.setup(append(args, "--json")...)...)
		var doc setupDocument
		if err := json.Unmarshal([]byte(shown), &doc); err != nil || got != code {
			t.Fatalf("setup %v = %d, want %d: %v\n%s", args, got, code, err, shown)
		}
		return doc
	}
	if doc := read(contract.ExitDone); doc.Applied || doc.Done || len(doc.Parts) == 0 {
		t.Errorf("preview = %+v", doc)
	}
	doc := read(contract.ExitPersonMustAct, "--apply")
	if doc.Applied || doc.Done || len(doc.Next) != 1 || !strings.HasSuffix(doc.Next[0].Command, "--done recovery --apply") {
		t.Errorf("at the recovery: %+v", doc)
	}
	assertMachine(t, "at the first question", l.files(t), before)

	// Each time a person approves the part that setup names.
	for _, unit := range []string{"baseline", "machine-identity", "snapshots"} {
		doc = read(contract.ExitPersonMustAct, "--apply", "--done", "recovery")
		if len(doc.Next) != 2 || !strings.Contains(doc.Next[0].Command, " "+unit+" apply --apply --approve-plan ") || !strings.Contains(doc.Next[1].Command, " setup ") {
			t.Fatalf("at %s: %+v", unit, doc.Next)
		}
		l.want(t, contract.ExitDone, "applied and checked", strings.Fields(doc.Next[0].Command)[2:]...)
	}
	if doc = read(contract.ExitDone, "--apply"); !doc.Done || len(doc.Next) != 1 || doc.Next[0].Account != "setup-user" {
		t.Errorf("at the end: %+v", doc)
	}
}

// The command that setup prints reaches no part that the person did not choose.
func TestSetupKeepsTheChoiceInTheNextCommand(t *testing.T) {
	t.Parallel()
	for name, choice := range map[string][]string{
		"parts": {"--unit", "baseline,snapshots"},
		"stage": {"--stage", "resources"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newSetupLab(t)
			read := func(args ...string) setupDocument {
				t.Helper()
				code, shown := l.run(t, append(args, "--json")...)
				var doc setupDocument
				if err := json.Unmarshal([]byte(shown), &doc); err != nil || code != contract.ExitPersonMustAct || len(doc.Next) == 0 {
					t.Fatalf("wskit %v = %d, %v\n%s", args, code, err, shown)
				}
				return doc
			}
			first := read(append([]string{"setup", "--apply", "--config", l.config}, choice...)...)
			next := first.Next[len(first.Next)-1].Command
			for range 2 { // the first one is about the recovery, the second about an approval
				if want := " setup " + strings.Join(choice, " ") + " --config '" + l.config + "' --done recovery --apply"; !strings.HasSuffix(next, want) {
					t.Fatalf("setup says %q, want the end %q", next, want)
				}
				doc := read(strings.Fields(strings.ReplaceAll(next, "'", ""))[2:]...)
				if name == "parts" && slices.ContainsFunc(doc.Parts, func(p setupPart) bool { return p.Unit != contract.UnitBaseline && p.Unit != contract.UnitSnapshots }) {
					t.Errorf("%q reaches other parts: %+v", next, doc.Parts)
				}
				next = doc.Next[len(doc.Next)-1].Command
			}
		})
	}
}

func TestSetupOptionsThatAreRefused(t *testing.T) {
	t.Parallel()
	l := newSetupLab(t)
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"--plan-file works only", []string{"--plan-file", "plan.json"}},
		{"--approve-plan belongs to one part", []string{"--apply", "--approve-plan", "000000000000"}},
		{"want one of recovery", []string{"--done", "everything"}},
	} {
		l.want(t, contract.ExitRefused, tc.want, append([]string{"setup"}, tc.args...)...)
	}
}

// accountSetup is one process of an account on a machine with one part for an
// administrator, which the parts of the account need.
func accountSetup(t *testing.T, lab *setupLab, h *recoveryHome, ask func(string) (string, error), args ...string) (contract.ExitCode, string) {
	t.Helper()
	self := h.table.Spawn()
	defer h.table.Kill(self)
	opts := h.options(self)
	opts.MachineParts = lab.parts.Parts
	opts.setup = &setupHooks{ask: ask, account: "lab", sel: lab.opts.setup.sel}
	r := runCLIWithOpts(opts, append([]string{"setup", "--unit", "shell,runtimes"}, args...)...)
	return ExitCodeFor(r.err), r.stdout + r.stderr
}

// needed is a part of the machine that only an administrator can read.
func needed(l *setupLab, readable *bool) RootPart {
	part := managedPart{id: contract.UnitAccounts, new: func() (*managed.Unit, error) {
		return managed.New(managed.Options{
			Unit: contract.UnitAccounts, Host: labHost(l.partsLab), Dir: "/var/lib/agent-workstation-kit/parts/accounts",
			Want: func(context.Context, contract.Inputs) (managed.Want, error) { return managed.Want{}, nil },
		})
	}}.connect()
	connect := part.New
	part.New = func() (engine.RootUnit, error) {
		if !*readable {
			return nil, managed.ErrNeedsAdministrator
		}
		return connect()
	}
	return part
}

func TestSetupOfAnAccount(t *testing.T) {
	h, l := newRuntimesHome(t).recoveryHome, newSetupLab(t)
	readable := true
	l.parts.Parts[contract.UnitAccounts] = needed(l, &readable)
	no := func(string) (string, error) { return "", errors.New("a question that nothing needs") }

	// The account sees that the part of the machine is not applied.
	code, text := accountSetup(t, l, h, no, "--apply")
	if code != contract.ExitPersonMustAct || !strings.Contains(text, "shell: not applied\n    waits for accounts") || !strings.Contains(text, "Next, as root: sudo "+stagedExecutable+" setup --unit shell,runtimes --apply") {
		t.Fatalf("setup = %d\n%s", code, text)
	}
	// It cannot see it, so a person says it.
	readable = false
	code, text = accountSetup(t, l, h, nil, "--apply")
	if code != contract.ExitPersonMustAct || !strings.Contains(text, "wskit setup --unit shell,runtimes --done other-accounts --apply") {
		t.Fatalf("without a terminal: setup = %d\n%s", code, text)
	}
	if got := h.read(t, ".zshrc"); got != recoveryZshrc {
		t.Errorf(".zshrc = %q before anybody said yes", got)
	}
	code, text = accountSetup(t, l, h, nil, "--apply", "--done", stepOtherAccounts)
	if code != contract.ExitDone || !strings.Contains(text, "shell: in place") || !strings.Contains(text, "runtimes: in place") {
		t.Fatalf("setup = %d\n%s", code, text)
	}
	after := h.read(t, ".zshrc")
	code, text = accountSetup(t, l, h, no, "--apply")
	if code != contract.ExitDone || h.read(t, ".zshrc") != after {
		t.Errorf("a second setup = %d\n%s", code, text)
	}
}

// With --json, "applied" tells a program whether this run changed something.
func TestSetupSaysWhetherItApplied(t *testing.T) {
	h, l := newRuntimesHome(t).recoveryHome, newSetupLab(t)
	readable := false
	l.parts.Parts[contract.UnitAccounts] = needed(l, &readable)
	for _, tc := range []struct {
		name          string
		code          contract.ExitCode
		applied, done bool
		more          []string
	}{
		{"at a question", contract.ExitPersonMustAct, false, false, nil},
		{"after the answer", contract.ExitDone, true, true, []string{"--done", stepOtherAccounts}},
		{"with nothing left", contract.ExitDone, false, true, []string{"--done", stepOtherAccounts}},
	} {
		code, text := accountSetup(t, l, h, nil, append([]string{"--apply", "--json"}, tc.more...)...)
		var doc setupDocument
		if err := json.Unmarshal([]byte(text), &doc); err != nil || code != tc.code || doc.Applied != tc.applied || doc.Done != tc.done {
			t.Errorf("%s: %d, %v, applied %t, done %t\n%s", tc.name, code, err, doc.Applied, doc.Done, text)
		}
	}
}

// A file that the person wrote stays as it is on the disk in every run of setup. In
// the first run nothing is applied. In a later run the journal knows of an apply of
// the part, but not of this file: the person had put the same text there before.
func TestSetupNeverReplacesAFileOfThePerson(t *testing.T) {
	h, l := newToolsHome(t), newSetupLab(t)
	h.ok(t, applyTools...)
	wanted := h.read(t, toolsFile)
	for _, name := range []string{toolsFile, ".local/state"} { // from here on no run is recorded
		if err := os.RemoveAll(h.path(name)); err != nil {
			t.Fatal(err)
		}
	}
	h.withGit(t) // so that an apply has a second file to change
	h.answersRuntimesToo(t)
	readable := false
	l.parts.Parts[contract.UnitAccounts] = needed(l, &readable)
	setup := func(code contract.ExitCode, want string) {
		t.Helper()
		got, text := accountSetup(t, l, h.recoveryHome, nil, "--unit", "tools", "--apply", "--done", stepOtherAccounts)
		if got != code || !strings.Contains(text, want) {
			t.Errorf("setup = %d, want %d and %q\n%s", got, code, want, text)
		}
	}
	const other = "# somebody else wrote this\n"
	mine := func() {
		t.Helper()
		h.write(t, toolsFile, other)
		for range 2 { // the same command again changes nothing either
			setup(contract.ExitPersonMustAct, h.path(toolsFile)+" exists and wskit did not write it")
			if got := h.read(t, toolsFile); got != other {
				t.Fatalf("%s = %q, want the text of the person", toolsFile, got)
			}
		}
	}
	mine() // the first run
	h.write(t, toolsFile, wanted)
	setup(contract.ExitDone, "tools: in place")
	if !strings.Contains(h.read(t, ".gitconfig"), "lfs") {
		t.Fatal("the apply changed nothing, so the next run is no later run")
	}
	mine() // a later run
	// The way that the message names works.
	if err := os.Rename(h.path(toolsFile), h.path("mine")); err != nil {
		t.Fatal(err)
	}
	setup(contract.ExitDone, "tools: in place")
	if h.read(t, "mine") != other || h.read(t, toolsFile) != wanted {
		t.Errorf("after the move: %q and %q", h.read(t, "mine"), h.read(t, toolsFile))
	}
}

// The notice comes before the first change, and only on a portable Mac.
func TestSetupNoticeOnAPortableMac(t *testing.T) {
	// The programs of this account come first, so the Mac has a baseline and Homebrew.
	h, units := newBrewHome(t), "shell,git-identity"
	h.write(t, optionsFile, gitOptions)
	run := func(system string, factor contract.FormFactor, args ...string) result {
		self := h.table.Spawn()
		defer h.table.Kill(self)
		opts := h.options(self)
		opts.setup = &setupHooks{account: "lab", sel: planner.Selectors{Platform: system, FormFactor: factor}}
		return runCLIWithOpts(opts, append([]string{"setup", "--unit", units, "--config", h.path(optionsFile)}, args...)...)
	}
	const mac = "macos-26"
	for _, args := range [][]string{{}, {"--apply", "--done", "recovery", "--done", stepOtherAccounts}} {
		r := run(mac, contract.FormFactorPortable, args...)
		if r.err != nil || !strings.HasPrefix(r.stdout, portableMacNotice+"\n") {
			t.Errorf("setup %v: %v\n%s%s", args, r.err, r.stdout, r.stderr)
		}
		r = run(mac, contract.FormFactorPortable, append(args, "--json")...)
		var doc setupDocument
		if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || r.err != nil || !slices.Equal(doc.Notices, []string{portableMacNotice}) {
			t.Errorf("setup %v --json: %v, %v\n%s", args, r.err, err, r.stdout)
		}
		var first setupNotice
		if err := json.Unmarshal([]byte(r.stderr), &first); len(args) > 0 && (err != nil || !slices.Equal(first.Notices, doc.Notices)) {
			t.Errorf("setup %v --json says first %q (%v)", args, r.stderr, err)
		}
	}
	for _, other := range []result{run(mac, contract.FormFactorFixed), run("ubuntu-26.04", contract.FormFactorPortable)} {
		if other.err != nil || strings.Contains(other.stdout+other.stderr, "portable Mac") {
			t.Errorf("another machine: %v\n%s", other.err, other.stdout)
		}
	}
	// With a single part the answer is the one of the part, and the notice comes first
	// on standard error.
	units = "shell"
	for flag, want := range map[string]string{"--plain": portableMacNotice + "\n", "--json": `{"schema_version":1,"notices":[`} {
		r := run(mac, contract.FormFactorPortable, flag)
		alone := run(mac, contract.FormFactorFixed, flag)
		if r.err != nil || !strings.HasPrefix(r.stderr, want) || r.stdout != alone.stdout || strings.Contains(alone.stderr, "portable Mac") {
			t.Errorf("one part with %s: %v\n%s\n%s", flag, r.err, r.stdout, r.stderr)
		}
	}
}

// Each account gets its own parts and nobody those of another.
func TestSetupWithSeparateAccounts(t *testing.T) {
	h, l := newRecoveryHome(t), newSetupLab(t)
	opts := h.options(h.table.Spawn())
	opts.MachineParts = l.parts.Parts
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "topology = 'separate'\n")
	for account, want := range map[string]string{"agent": "shell: not applied", "ada": "shell: belongs to the account agent"} {
		opts.setup = &setupHooks{account: account, sel: l.opts.setup.sel}
		if r := runCLIWithOpts(opts, "setup", "--config", file); r.err != nil || !strings.Contains(r.stdout, want) {
			t.Errorf("as %s: %v, want %q\n%s%s", account, r.err, want, r.stdout, r.stderr)
		}
	}
}

func TestSetupNamesOnlyKnownStates(t *testing.T) {
	t.Parallel()
	for _, state := range health.AllStates() {
		p := setupPart{Report: health.Report{Unit: contract.UnitShell, State: state, Findings: []string{"why"}}, Account: "agent"}
		if line := p.line(); !strings.HasPrefix(line, "  shell: ") || !strings.HasSuffix(line, "\n    why") || strings.Contains(strings.TrimPrefix(line, "  shell"), "-") {
			t.Errorf("%s = %q", state, line)
		}
	}
}

// Without --unit, setup checks HOME only when the built plan holds work for
// this account: a stage with no account work goes on with another HOME, while
// a plan with account work is refused before anything is written.
func TestSetupWithoutUnitChecksHOMEByPlannedWork(t *testing.T) {
	h, l := newRecoveryHome(t), newSetupLab(t)
	otherHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self := h.table.Spawn()
	t.Cleanup(func() { h.table.Kill(self) })
	opts := h.options(self)
	opts.MachineParts = l.parts.Parts
	opts.setup = &setupHooks{account: "lab", sel: l.opts.setup.sel}
	baseEnv := opts.Getenv
	opts.Getenv = func(k string) string {
		if k == homeEnv {
			return otherHome
		}
		return baseEnv(k)
	}

	// (a) No --unit, a stage without account work, other HOME: goes on and writes
	// nothing for the account. On Ubuntu, stage resources selects root-only
	// resource-limits and its baseline dependency.
	h.unchanged(t, func() {
		r := runCLIWithOpts(opts, "setup", "--stage", "resources", "--apply")
		if r.err != nil {
			t.Fatalf("setup --stage resources --apply with other HOME: %v (stderr=%q)", r.err, r.stderr)
		}
		if !strings.Contains(r.stdout, "Next, as root: sudo "+stagedExecutable+" setup --stage resources --apply") {
			t.Fatalf("setup --stage resources --apply output = %q", r.stdout)
		}
		if r.stderr != "" {
			t.Fatalf("setup --stage resources --apply unexpected stderr: %q", r.stderr)
		}
	})
	if entries, err := os.ReadDir(otherHome); err != nil || len(entries) != 0 {
		t.Fatalf("setup --stage resources wrote into other HOME: %v (%v)", entries, err)
	}

	// (b) No --unit, with account work, other HOME: refused and nothing written.
	wantMismatch := "HOME points to " + otherHome + ", but the home of this account is " + h.home + ". Start the command again with HOME set to " + h.home + "."
	h.unchanged(t, func() {
		for _, args := range [][]string{
			{"setup", "--stage", "agent", "--apply", "--done", "recovery", "--done", stepOtherAccounts},
			{"setup", "--apply", "--done", "recovery", "--done", stepOtherAccounts},
		} {
			r := runCLIWithOpts(opts, args...)
			if ExitCodeFor(r.err) != contract.ExitRefused {
				t.Fatalf("%v with other HOME exit = %d (%v), want %d", args, ExitCodeFor(r.err), r.err, contract.ExitRefused)
			}
			if !strings.Contains(r.stderr, wantMismatch) {
				t.Fatalf("%v with other HOME stderr = %q, want %q", args, r.stderr, wantMismatch)
			}
		}
	})
	entries, err := os.ReadDir(otherHome)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("refused setup wrote into other HOME: %v", entries)
	}
}
