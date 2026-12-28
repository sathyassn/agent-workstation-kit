package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// journey is the way of one administrator part from the preview to the undo, on
// a made-up machine. Every part of package managed runs it in its own
// part_NAME_test.go.
type journey struct {
	// part connects the part to the machine below l.root. Give the unit the host
	// reader of labHost.
	// It runs once for each lab, and the cut apply and the cut undo run at the same
	// time in two labs. So make what changes on the machine here, such as a made-up
	// service manager, and put its tools into l.command (toolsOf) and its state into
	// l.settings. They count instead of command and settings below.
	part func(l *partsLab) managedPart
	// before are the files of the machine before the kit.
	before map[string]string
	// config is the text of a file for --config. Without it the commands name
	// none.
	config string
	// after are files after the apply. An empty text means that the file is gone.
	after map[string]string
	// undoSays are lines of the preview of the undo.
	undoSays []string
	// stays are files that the page of the part says stay after an undo.
	stays []string
	// ways are the ways in that the part can block. The apply and the undo then
	// wait for a person, who confirms them in a new connection. Give the unit the
	// guard of the lab.
	ways []guard.Way
	// settings returns as text what neither the files nor the providers of the
	// part show, such as which services run. It can be nil.
	settings func() string
	// command answers the commands of the part. nil answers all with success.
	command platformtest.RunFunc
}

// labHost reads and runs below the made-up machine.
func labHost(l *partsLab) platform.HostReader {
	return platform.HostReader{Root: l.root, Runner: labRunner{l}, Owner: func(string) int { return 0 }, CheckTool: func(string) error { return nil }}
}

type labRunner struct{ lab *partsLab }

func (r labRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if r.lab.command == nil {
		return platform.ExecResult{}, nil
	}
	var stdout, stderr strings.Builder
	res, err := r.lab.command(ctx, platform.LaunchSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir, Output: &stdout, Stderr: &stderr})
	return platform.ExecResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: res.ExitCode}, err
}

// toolsOf lets a made-up set of tools, such as platformtest.AccountTools, answer
// the commands of a part.
func toolsOf(tools platform.CommandRunner) platformtest.RunFunc {
	return func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, err := tools.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if err != nil {
			return contract.CommandResult{}, err
		}
		if spec.Output != nil {
			if _, err := io.WriteString(spec.Output, res.Stdout); err != nil {
				return contract.CommandResult{}, err
			}
		}
		if spec.Stderr != nil {
			if _, err := io.WriteString(spec.Stderr, res.Stderr); err != nil {
				return contract.CommandResult{}, err
			}
		}
		return contract.CommandResult{ExitCode: res.ExitCode}, nil
	}
}

func (j journey) lab(t *testing.T) (*partsLab, contract.UnitID) {
	t.Helper()
	lab := newPartsLab(t)
	lab.command, lab.settings = j.command, j.settings
	part := j.part(lab)
	lab.part = part.id
	lab.parts.Parts[part.id] = part.connect()
	for path, text := range j.before {
		writeLabFile(t, filepath.Join(lab.root, path), text)
	}
	lab.want(t, contract.ExitDone, "applied and checked", "baseline", "apply", "--apply", "--approve-plan",
		lab.preview(t, "baseline", "apply").ApprovalPhrase)
	return lab, part.id
}

func writeLabFile(t *testing.T, name, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// machine is every file and folder with its mode and owner, and every setting of
// the part as its provider reads it. The journal of the kit is not part of it, and
// everything else of the kit is.
func (j journey) machine(t *testing.T, lab *partsLab) map[string]string {
	t.Helper()
	out := effective(t, lab.parts.Parts[lab.part])
	if lab.settings != nil {
		out["settings"] = lab.settings()
	}
	err := filepath.WalkDir(lab.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		name, text := strings.TrimPrefix(path, lab.root), info.Mode().String()
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			text += fmt.Sprintf(" %d:%d", st.Uid, st.Gid)
		}
		if d.IsDir() {
			out[name+"/"] = text
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
		out[name] = text + " " + string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range j.stays {
		delete(out, name)
	}
	return out
}

// effective reads each setting of the part from its provider. A test cannot leave
// one out.
func effective(t *testing.T, part RootPart) map[string]string {
	t.Helper()
	unit, err := part.New()
	if err != nil {
		t.Fatal(err)
	}
	u, ok := unit.(*managed.Unit)
	if !ok {
		t.Fatalf("%T is not a managed unit", unit)
	}
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range u.Providers() {
		for _, key := range desc.OwnedStateKeys {
			if p.Name() == contract.ProviderFiles || filepath.IsAbs(string(key)) {
				continue
			}
			st, err := p.Read(t.Context(), key)
			switch {
			case errors.Is(err, managed.ErrPart): // the key of another provider
			case errors.Is(err, platform.ErrStateNotSet):
				out["setting "+string(key)] = "not set"
			case err != nil:
				t.Fatal(err)
			default:
				out["setting "+string(key)] = "set to " + st.Value
			}
		}
	}
	return out
}

// assertMachine leaves out folders that are new, because folders that the kit made
// stay. Their files do not.
func assertMachine(t *testing.T, when string, got, want map[string]string) {
	t.Helper()
	maps.DeleteFunc(got, func(name, _ string) bool {
		_, before := want[name]
		return strings.HasSuffix(name, "/") && !before
	})
	if !maps.Equal(got, want) {
		t.Errorf("%s the machine is\n%v\nwant\n%v", when, got, want)
	}
}

// withConfig are the arguments that name the options of the journey.
func (j journey) withConfig(t *testing.T) []string {
	t.Helper()
	if j.config == "" {
		return nil
	}
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, j.config)
	return []string{"--config", file}
}

func (j journey) run(t *testing.T) {
	t.Helper()
	lab, id := j.lab(t)
	unit := id.String()
	config := j.withConfig(t)
	command := func(verb string, more ...string) []string { return append([]string{unit, verb}, more...) }
	before := j.machine(t, lab)

	lab.want(t, contract.ExitDone, "is not applied", command("status")...)
	lab.want(t, contract.ExitDone, "The plan was not saved.", command("plan", config...)...)
	doc := lab.preview(t, command("apply", config...)...)
	if !doc.Saved || len(doc.BlockedBy) != 0 {
		t.Fatalf("preview = %+v", doc)
	}
	lab.want(t, contract.ExitPersonMustAct, "needs --approve-plan", command("apply", "--apply")...)
	assertMachine(t, "after the preview", j.machine(t, lab), before)

	lab.approved(t, j.ways, "is applied and checked", command("apply", "--apply", "--approve-plan", doc.ApprovalPhrase)...)
	for path, text := range j.after {
		data, err := os.ReadFile(filepath.Join(lab.root, path)) //nolint:gosec // below the test's own folder
		if (err != nil && !errors.Is(err, fs.ErrNotExist)) || string(data) != text {
			t.Errorf("%s = %q, %v, want %q", path, data, err, text)
		}
	}

	// Nobody repeats the options: the part remembers them.
	applied := j.machine(t, lab)
	lab.want(t, contract.ExitDone, "Nothing to change.", command("apply")...)
	lab.want(t, contract.ExitDone, "verified", command("verify")...)
	lab.want(t, contract.ExitDone, "is applied", command("status")...)
	undo := lab.preview(t, command("revert")...)
	for _, line := range j.undoSays {
		if !strings.Contains(strings.Join(undo.Notes, "\n"), line) {
			t.Errorf("the preview of the undo does not say %q: %q", line, undo.Notes)
		}
	}
	lab.want(t, contract.ExitPersonMustAct, "needs --approve-plan", command("revert", "--apply")...)
	assertMachine(t, "after the preview of the undo", j.machine(t, lab), applied)

	lab.approved(t, j.ways, "is undone", command("revert", "--apply", "--approve-plan", undo.ApprovalPhrase)...)
	assertMachine(t, "after the undo", j.machine(t, lab), before)
	lab.want(t, contract.ExitDone, "is not applied", command("status")...)
}

// mostCuts is more than the changes of any part.
const mostCuts = 60

// runCutOff cuts the apply off after its first change, its second, and so on, with
// the options of the journey. The next command puts everything back, and then the
// part can be applied. It does the same with the undo, which goes on instead.
func (j journey) runCutOff(t *testing.T) {
	t.Helper()
	t.Run("apply", func(t *testing.T) { t.Parallel(); j.cutApply(t) })
	t.Run("undo", func(t *testing.T) { t.Parallel(); j.cutUndo(t) })
}

func (j journey) cutApply(t *testing.T) {
	t.Helper()
	lab, id := j.lab(t)
	before := j.machine(t, lab)
	apply := append([]string{id.String(), "apply"}, j.withConfig(t)...)
	approved := func() []string {
		return []string{id.String(), "apply", "--apply", "--approve-plan", lab.preview(t, apply...).ApprovalPhrase}
	}
	for changes := 1; changes < mostCuts; changes++ {
		cut := lab.tryCutOff(t, changes, approved()...)
		if !cut && changes == 1 {
			t.Error("the apply changes nothing")
		}
		if len(j.ways) > 0 {
			// The job of the safety timer does it. Without a cut the machine started
			// again before anybody confirmed, so the change goes back too.
			lab.check(t)
			assertMachine(t, fmt.Sprintf("after cut %d", changes), j.machine(t, lab), before)
			if !cut {
				return
			}
			continue
		}
		if !cut {
			lab.want(t, contract.ExitDone, "verified", id.String(), "verify")
			return
		}
		lab.want(t, contract.ExitDone, "was interrupted", apply...)
		lab.want(t, contract.ExitDone, "is closed", approved()...)
		assertMachine(t, fmt.Sprintf("after cut %d", changes), j.machine(t, lab), before)
	}
	t.Errorf("the apply has %d changes or more", mostCuts)
}

func (j journey) cutUndo(t *testing.T) {
	t.Helper()
	lab, id := j.lab(t)
	before := j.machine(t, lab)
	apply := append([]string{id.String(), "apply"}, j.withConfig(t)...)
	if len(j.ways) > 0 {
		lab.approved(t, j.ways, "", id.String(), "apply", "--apply", "--approve-plan", lab.preview(t, apply...).ApprovalPhrase)
		j.cutGuardedUndo(t, lab, id)
		return
	}
	for changes := 1; changes < mostCuts; changes++ {
		lab.want(t, contract.ExitDone, "is applied and checked", id.String(), "apply", "--apply", "--approve-plan", lab.preview(t, apply...).ApprovalPhrase)
		revert := []string{id.String(), "revert", "--apply", "--approve-plan", lab.preview(t, id.String(), "revert").ApprovalPhrase}
		if !lab.tryCutOff(t, changes, revert...) {
			if changes == 1 {
				t.Error("the undo changes nothing")
			}
			return
		}
		lab.want(t, contract.ExitDone, "is undone", revert...)
		assertMachine(t, fmt.Sprintf("after the undo with cut %d", changes), j.machine(t, lab), before)
	}
	t.Errorf("the undo has %d changes or more", mostCuts)
}

// cutGuardedUndo cuts the undo of a part that can shut a person out. Nobody finishes
// such an undo later: the safety timer takes it back, and the part stays applied.
func (j journey) cutGuardedUndo(t *testing.T, lab *partsLab, id contract.UnitID) {
	t.Helper()
	applied := j.machine(t, lab)
	for changes := 1; changes < mostCuts; changes++ {
		cut := lab.tryCutOff(t, changes, id.String(), "revert", "--apply", "--approve-plan", lab.preview(t, id.String(), "revert").ApprovalPhrase)
		lab.check(t)
		assertMachine(t, fmt.Sprintf("after the undo with cut %d", changes), j.machine(t, lab), applied)
		if cut {
			continue
		}
		if changes == 1 {
			t.Error("the undo changes nothing")
		}
		return
	}
	t.Errorf("the undo has %d changes or more", mostCuts)
}

// tryCutOff is cutOff for a command that may have fewer changes. The machine starts
// again after it in any case.
func (l *partsLab) tryCutOff(t *testing.T, changes int, args ...string) (cut bool) {
	t.Helper()
	l.changes, l.cutAt = 0, changes
	defer func() {
		// A name of its own, so the safety timer sees each start.
		l.restart(fmt.Sprintf("after-cut-%d", changes))
		switch r := recover(); r { //nolint:errorlint // the exact value this test panics with
		case nil:
		case errRecoveryCrash:
			cut = true
		default:
			panic(r)
		}
	}()
	l.run(t, args...)
	return false
}

// demoPart stands for a part: a file of its own, a file of the system that it
// replaces, a block in a file that others write too, and three settings. One had a
// value before, one an empty value and one none.
func demoPart(l *partsLab) managedPart {
	const key = contract.ConfigKey("machine.hostname")
	const value, empty, none = contract.StateKey("sysctl.a"), contract.StateKey("sysctl.b"), contract.StateKey("sysctl.c")
	settings := platformtest.NewSettings(contract.ProviderSysctl, map[contract.StateKey]string{value: "60", empty: ""}, value, empty, none)
	return managedPart{
		id: contract.UnitMachineIdentity, keys: []contract.ConfigKey{key},
		settings: func(s planner.Settings) map[contract.ConfigKey]string {
			return map[contract.ConfigKey]string{"network.remote_access": map[bool]string{true: "yes", false: "no"}[s.RemoteAccess]}
		},
		check: func(in contract.Inputs) error {
			if strings.Contains(in.Config[key], " ") {
				return errors.New("machine.hostname has a space")
			}
			return nil
		},
		sel: planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed},
		new: func() (*managed.Unit, error) {
			return managed.New(managed.Options{
				Unit: contract.UnitMachineIdentity, Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/machine-identity",
				Paths:     []string{"/etc/demo.d/kit.conf", "/etc/demo.conf", "/etc/hosts"},
				Providers: []contract.StateProvider{settings}, Keys: []contract.StateKey{value, empty, none},
				CheckFiles: [][]string{{"/usr/sbin/demo", "-t"}}, Reload: [][]string{{"/usr/sbin/demo", "reload"}},
				Want: func(_ context.Context, in contract.Inputs) (managed.Want, error) {
					name := in.Config[key]
					if name == "" {
						name = "none"
					}
					return managed.Want{Files: []managed.File{
						{Path: "/etc/demo.d/kit.conf", Data: []byte("name " + name + "\nremote " + in.Config["network.remote_access"] + "\n")},
						{Path: "/etc/demo.conf", Data: []byte("kit\n"), Shared: true},
						{Path: "/etc/hosts", Block: &contract.ManagedBlock{ID: "wskit-demo", Begin: "# begin wskit-demo", End: "# end wskit-demo", Body: name}},
					}, Settings: []managed.Setting{
						{Provider: settings, Key: value, Value: "10"}, {Provider: settings, Key: empty, Value: name}, {Provider: settings, Key: none, Value: ""},
					}}, nil
				},
			})
		},
	}
}

func TestAPartOfFilesFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	j := journey{
		part:   demoPart,
		before: map[string]string{"/etc/demo.conf": "system\n", "/etc/hosts": "mine\n", "/usr/sbin/demo": "a program\n"},
		config: "remote_access = true\n[machine]\nhostname = 'lab-1'\n",
		after: map[string]string{
			"/etc/demo.d/kit.conf": "name lab-1\nremote yes\n", "/etc/demo.conf": "kit\n",
			"/etc/hosts": "mine\n# begin wskit-demo\nlab-1\n# end wskit-demo\n",
		},
		undoSays: []string{"/etc/demo.d/kit.conf is removed; it did not exist before", "/etc/demo.conf gets back the content from before"},
	}
	t.Run("whole way", func(t *testing.T) { t.Parallel(); j.run(t) })
	t.Run("cut off", func(t *testing.T) { t.Parallel(); j.runCutOff(t) })
}

// The journey sees a changed mode and a setting that did not come back. Without
// that, a part could leave them behind and pass.
// The name of an account comes from the options, so its keys are not fixed.
func TestAPartWithAnAccountFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	const key = contract.ConfigKey("machine.hostname")
	j := journey{
		part: func(l *partsLab) managedPart {
			tools, err := platformtest.NewAccountTools(l.root, false)
			if err != nil {
				t.Fatal(err)
			}
			l.command = toolsOf(tools)
			host := labHost(l)
			host.Owner = tools.Owner
			accounts := linux.NewAccounts(host)
			return managedPart{
				id: contract.UnitMachineIdentity, keys: []contract.ConfigKey{key},
				sel: planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed},
				new: func() (*managed.Unit, error) {
					return managed.New(managed.Options{
						Unit: contract.UnitMachineIdentity, Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/machine-identity",
						Providers: []contract.StateProvider{accounts}, OwnsKey: platform.IsAccountKey,
						Want: func(_ context.Context, in contract.Inputs) (managed.Want, error) {
							name := in.Config[key]
							return managed.Want{Settings: []managed.Setting{
								{Provider: accounts, Key: platform.UserKey(name), Value: platform.AccountPresent, Label: "Account " + name},
								{Provider: accounts, Key: platform.GroupKey("operators"), Value: platform.AccountPresent, Label: "Group operators"},
								{Provider: accounts, Key: platform.MemberKey("operators", name), Value: platform.AccountPresent, Label: name + " in operators"},
							}}, nil
						},
					})
				},
			}
		},
		config:   "[machine]\nhostname = 'agent-01'\n",
		undoSays: []string{"Account agent-01"},
		stays:    []string{linux.NewAccounts(platform.HostReader{}).System.NumberFile()},
	}
	j.run(t)
	j.runCutOff(t)
}

func TestTheJourneySeesRightsAndSettings(t *testing.T) {
	t.Parallel()
	j := journey{part: demoPart, before: map[string]string{"/etc/hosts": "mine\n"}}
	lab, id := j.lab(t)
	before := j.machine(t, lab)
	if before["setting sysctl.a"] != "set to =60" || before["setting sysctl.b"] != "set to =" || before["setting sysctl.c"] != "not set" {
		t.Errorf("settings = %q", before)
	}
	lab.want(t, contract.ExitDone, "is applied and checked", id.String(), "apply", "--apply", "--approve-plan", lab.preview(t, id.String(), "apply").ApprovalPhrase)
	applied := j.machine(t, lab)
	if err := os.Chmod(filepath.Join(lab.root, "/etc/hosts"), 0o640); err != nil { //nolint:gosec // the mode is what the test is about
		t.Fatal(err)
	}
	if after := j.machine(t, lab); after["/etc/hosts"] == applied["/etc/hosts"] || applied["setting sysctl.c"] != "set to =" {
		t.Errorf("the journey does not see a mode or a setting: %q", after)
	}
}

// After a cut, a person edits a file that the run already wrote. The next command
// leaves the edit alone, says which file it is, and goes on when the person has
// moved it away.
func TestAnEditAfterACutStays(t *testing.T) {
	t.Parallel()
	j := journey{part: demoPart, before: map[string]string{"/etc/demo.conf": "system\n", "/etc/hosts": "mine\n", "/usr/sbin/demo": "a program\n"}}
	lab, id := j.lab(t)
	before := j.machine(t, lab)
	apply := []string{id.String(), "apply"}
	approved := func() []string {
		return append(slices.Clone(apply), "--apply", "--approve-plan", lab.preview(t, apply...).ApprovalPhrase)
	}
	// The record, two copies, the own file, and then /etc/demo.conf.
	if !lab.tryCutOff(t, 5, approved()...) {
		t.Fatal("the apply has fewer changes")
	}
	name := filepath.Join(lab.root, "/etc/demo.conf")
	if data, err := os.ReadFile(name); err != nil || string(data) != "kit\n" { //nolint:gosec // below the test's own folder
		t.Fatalf("the cut is at another place: %q, %v", data, err)
	}
	writeLabFile(t, name, "mine now\n")
	lab.want(t, contract.ExitRecoveryBlocks, "/etc/demo.conf. Keep what you need from it", approved()...)
	if data, err := os.ReadFile(name); err != nil || string(data) != "mine now\n" { //nolint:gosec // below the test's own folder
		t.Errorf("the edit is gone: %q, %v", data, err)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	lab.want(t, contract.ExitDone, "is closed", approved()...)
	assertMachine(t, "after the person moved the file", j.machine(t, lab), before)
}

// A check that refuses the files takes them back, and says what to do.
func TestAPartWhoseCheckFails(t *testing.T) {
	t.Parallel()
	j := journey{part: demoPart, before: map[string]string{"/etc/demo.conf": "system\n", "/etc/hosts": "mine\n", "/usr/sbin/demo": "a program\n"}}
	lab, id := j.lab(t)
	before := j.machine(t, lab)
	phrase := lab.preview(t, id.String(), "apply").ApprovalPhrase
	refuse := true
	lab.command = func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if refuse && spec.Argv[len(spec.Argv)-1] == "-t" {
			refuse = false // the files from before are fine again
			return contract.CommandResult{ExitCode: 1}, nil
		}
		return contract.CommandResult{}, nil
	}
	lab.want(t, contract.ExitFailed, "/usr/sbin/demo -t ended with status 1", id.String(), "apply", "--apply", "--approve-plan", phrase)
	assertMachine(t, "after the failed check", j.machine(t, lab), before)
}

// "Blocked" is something that a person can settle. A part that does not fit the
// machine needs nobody.
func TestThePreviewTellsBlockedFromNotFitting(t *testing.T) {
	t.Parallel()
	skipped := contract.OutcomeSkipped
	for want, outcome := range map[string]*contract.Outcome{"Blocked: why\n": nil, "Not on this machine: why\n": &skipped} {
		r := changeReport(contract.Plan{Unit: contract.UnitSnapshots, BlockedBy: []string{"why"}, Outcome: outcome}, engine.OpApply, nil, true)
		if r.Err != nil || !strings.HasSuffix(r.Text, "not changed.\n"+want) {
			t.Errorf("the preview = %q, %v, want %q at the end", r.Text, r.Err, want)
		}
	}
}

// waitingUnit is a part that leaves a step to a person.
type waitingUnit struct{ *managed.Unit }

func (u waitingUnit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p, err := u.Unit.Plan(ctx, in)
	waits := contract.OutcomeDeferred
	p.Outcome = &waits
	return p, err
}

func (u waitingUnit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	res, err := u.Unit.Verify(ctx, p)
	if err == nil && res.Outcome == contract.OutcomeVerified {
		res.Outcome = contract.OutcomeDeferred
	}
	return res, err
}

func TestAnApplyNamesTheStepThatItLeaves(t *testing.T) {
	t.Parallel()
	lab, id := journey{part: demoPart}.lab(t)
	const words = "Open System Settings and add the folder."
	step := words
	part := lab.parts.Parts[id]
	build := part.New
	part.New = func() (engine.RootUnit, error) {
		u, err := build()
		if err != nil {
			return nil, err
		}
		return waitingUnit{u.(*managed.Unit)}, nil
	}
	part.Notes, part.UndoNotes, part.Ways, part.UndoWays = nil, nil, nil, nil
	part.PersonStep = func(context.Context, engine.RootUnit) (string, error) { return step, nil }
	lab.parts.Parts[id] = part
	unit := id.String()
	shown := lab.want(t, contract.ExitPersonMustAct, "is applied and waits for one step of a person: "+words,
		unit, "apply", "--apply", "--approve-plan", lab.preview(t, unit, "apply").ApprovalPhrase)
	if check := rootCommand(id, contract.VerbVerify); !strings.Contains(shown, check) {
		t.Errorf("the end of the apply does not show %q:\n%s", check, shown)
	}
}

func TestAnUndoCanWaitForAPerson(t *testing.T) {
	t.Parallel()
	lab, id := journey{part: demoPart}.lab(t)
	const words = "Open System Settings and take the folder out."
	step := words
	part := lab.parts.Parts[id]
	part.UndoStep = func(context.Context, engine.RootUnit) (string, error) { return step, nil }
	lab.parts.Parts[id] = part
	unit := id.String()
	lab.want(t, contract.ExitDone, "is applied and checked", unit, "apply", "--apply", "--approve-plan", lab.preview(t, unit, "apply").ApprovalPhrase)

	shown := lab.want(t, contract.ExitPersonMustAct, "A person does this first: "+words, unit, "revert")
	if strings.Contains(shown, "Approval value") {
		t.Errorf("the undo can be approved before the step:\n%s", shown)
	}
	lab.want(t, contract.ExitPersonMustAct, `"person_step":"`+words+`"`, unit, "revert", "--json")
	step = ""
	lab.want(t, contract.ExitDone, "is undone", unit, "revert", "--apply", "--approve-plan", lab.preview(t, unit, "revert").ApprovalPhrase)
}

// heldSettings is a provider whose values go only after a step of a person.
type heldSettings struct {
	*platformtest.Settings

	first *string
}

func (s heldSettings) CanGo(context.Context, contract.StateKey, []contract.StateKey) (stays, first string, err error) {
	return "", *s.first, nil
}

// The provider asks for the person, and the part has no words of its own.
func TestAnUndoWaitsForTheStepThatAProviderNames(t *testing.T) {
	t.Parallel()
	const key, words = contract.StateKey("sysctl.a"), "Sign the machine out first."
	first := words
	lab, id := journey{part: func(l *partsLab) managedPart {
		settings := heldSettings{platformtest.NewSettings(contract.ProviderSysctl, nil, key), &first}
		return managedPart{
			id: contract.UnitMachineIdentity, sel: planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed},
			new: func() (*managed.Unit, error) {
				return managed.New(managed.Options{
					Unit: contract.UnitMachineIdentity, Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/machine-identity",
					Providers: []contract.StateProvider{settings}, Keys: []contract.StateKey{key},
					Want: func(context.Context, contract.Inputs) (managed.Want, error) {
						return managed.Want{Settings: []managed.Setting{{Provider: settings, Key: key, Value: "1", Label: "the sign-in"}}}, nil
					},
				})
			},
		}
	}}.lab(t)
	unit := id.String()
	lab.want(t, contract.ExitDone, "is applied and checked", unit, "apply", "--apply", "--approve-plan", lab.preview(t, unit, "apply").ApprovalPhrase)
	shown := lab.want(t, contract.ExitPersonMustAct, "A person does this first: "+words, unit, "revert")
	if strings.Contains(shown, "Approval value") || !strings.Contains(shown, "the sign-in: now 1, becomes no value") {
		t.Errorf("the preview before the step:\n%s", shown)
	}
	first = ""
	lab.want(t, contract.ExitDone, "is undone", unit, "revert", "--apply", "--approve-plan", lab.preview(t, unit, "revert").ApprovalPhrase)
}

func TestAPartNeedsAnAdministratorAndItsOwnOptions(t *testing.T) {
	t.Parallel()
	lab, id := journey{part: demoPart}.lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "[machine]\nhostnam = 'typo'\n")
	lab.want(t, contract.ExitRefused, "unknown TOML keys", id.String(), "apply", "--config", file)
	writeLabFile(t, file, "[machine]\nhostname = 'two words'\n")
	lab.want(t, contract.ExitRefused, "machine.hostname has a space", id.String(), "apply", "--config", file)
	lab.admin = false
	lab.want(t, contract.ExitPersonMustAct, "this needs an administrator", id.String(), "apply")
	if parts := MachineParts(nil); parts[contract.UnitFirewall].New != nil || parts[contract.UnitPower].New == nil {
		t.Errorf("connected parts = %v", parts)
	}
}
