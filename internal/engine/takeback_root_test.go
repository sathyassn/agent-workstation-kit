package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	partOwnFile    = "/etc/lab.d/10-kit.conf"
	partSystemFile = "/etc/lab.conf"
	partSwap       = contract.StateKey("sysctl.lab.swap")
	partNew        = contract.StateKey("sysctl.lab.new")
	partPort       = contract.ConfigKey("lab.port")
)

var errPartCut = errors.New("power cut")

// partSettings is a provider with its values in memory. A write can be the last
// thing that a program does.
type partSettings struct {
	values map[contract.StateKey]string
	// writes counts the writes. At cutAt the program ends, before the change or
	// after it.
	writes, cutAt int
	cutAfter      bool
	// byCommand makes each write run a command first, as `ufw enable` does.
	byCommand bool
	// held makes every read fail, as while a command of UFW holds its lock.
	held bool
}

var errPartHeld = errors.New("another command holds the setting")

func (*partSettings) Name() contract.StateProviderName { return contract.ProviderSysctl }

func (s *partSettings) Read(_ context.Context, key contract.StateKey) (contract.State, error) {
	if s.held {
		return contract.State{}, errPartHeld
	}
	v, ok := s.values[key]
	if !ok {
		return contract.State{}, platform.ErrStateNotSet
	}
	return contract.State{Value: v}, nil
}

func (s *partSettings) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if s.byCommand {
		if _, err := platform.CommandRunnerFromContext(ctx).Run(ctx, platform.ExecSpec{Argv: []string{"/usr/bin/lab", "set"}, Dir: "/"}); err != nil {
			return err
		}
	}
	return s.change(func() { s.values[key] = want.Value })
}

func (s *partSettings) Unset(_ context.Context, key contract.StateKey) error {
	return s.change(func() { delete(s.values, key) })
}

func (s *partSettings) change(do func()) error {
	s.writes++
	if s.writes == s.cutAt && !s.cutAfter {
		panic(errPartCut)
	}
	do()
	if s.writes == s.cutAt {
		panic(errPartCut)
	}
	return nil
}

func (s *partSettings) Snapshot(context.Context) (contract.Snapshot, error) {
	data, err := json.Marshal(s.values)
	return contract.Snapshot{Provider: contract.ProviderSysctl, Data: data}, err
}

func (s *partSettings) Restore(_ context.Context, snap contract.Snapshot) error {
	s.values = map[contract.StateKey]string{}
	return json.Unmarshal(snap.Data, &s.values)
}

// partLab is a made-up machine with one administrator part: a file of its own, a
// file of the system that it replaces, a setting with a value and one without.
type partLab struct {
	base, root, export string
	table              *platformtest.ProcessTable
	settings           *partSettings
	checkStatus        int
	run                engine.StartingRun
	// refuse is what the timer answers when a change starts.
	refuse error
	// begin runs when the part begins a change that the timer guards, before its
	// first write. It can be nil.
	begin func() error
	// around carries the approved changes.
	around func(context.Context, func(context.Context) error) error
	// changes counts the changes of the engine. At cutAt the program ends.
	changes, cutAt int
	// tool, when set, is every command of the next program.
	tool platformtest.RunFunc
	// leftBehind, when set, prepares the containment of the next program, as one
	// that a program before it left.
	leftBehind func(*platformtest.Containment)
}

func newPartLab(t *testing.T) *partLab {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &partLab{
		base: base, root: filepath.Join(base, "root"), export: enginetest.SeedPublicBaselineReceipt(t, base),
		table:    platformtest.NewProcessTable("boot"),
		settings: &partSettings{values: map[contract.StateKey]string{partSwap: "60"}},
	}
	l.write(t, partSystemFile, "from the system\n")
	l.write(t, "/usr/bin/lab", "a program\n")
	return l
}

func (l *partLab) Deliver(ev contract.Event) {
	if ev.Kind != contract.EventChange {
		return
	}
	if l.changes++; l.changes == l.cutAt {
		panic(errPartCut)
	}
}

func (l *partLab) write(t *testing.T, path, text string) {
	t.Helper()
	name := filepath.Join(l.root, path)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// state is every file with its mode, also those of the kit, and every setting.
func (l *partLab) state(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for key, v := range l.settings.values {
		out["setting "+string(key)] = v
	}
	err := filepath.WalkDir(l.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
		out[strings.TrimPrefix(path, l.root)] = info.Mode().String() + " " + string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// program runs do with an engine of its own, as one program does. It reports
// whether the program was cut off.
func (l *partLab) program(t *testing.T, guarded bool, do func(*managed.Unit, *engine.Engine)) (cut bool) {
	t.Helper()
	host := platform.HostReader{Root: l.root, CheckTool: func(string) error { return nil }, Runner: platformtest.NewRunner(
		func([]string) (platform.ExecResult, error) { return platform.ExecResult{}, nil })}
	u, err := managed.New(managed.Options{
		Unit: contract.UnitFirewall, Host: host, Dir: "/var/lib/agent-workstation-kit/parts/firewall",
		Paths:     []string{partOwnFile, partSystemFile},
		Providers: []contract.StateProvider{l.settings}, Keys: []contract.StateKey{partSwap, partNew},
		CheckFiles: [][]string{{"/usr/bin/lab", "-t"}},
		Want: func(_ context.Context, in contract.Inputs) (managed.Want, error) {
			if l.begin != nil && l.run.RunID != "" {
				if err := l.begin(); err != nil {
					return managed.Want{}, err
				}
			}
			port := in.Config[partPort]
			return managed.Want{
				Files: []managed.File{
					{Path: partOwnFile, Data: []byte("port " + port + "\n")},
					{Path: partSystemFile, Data: []byte("shared " + port + "\n"), Shared: true},
				},
				Settings: []managed.Setting{
					{Provider: l.settings, Key: partSwap, Value: "1" + port},
					{Provider: l.settings, Key: partNew, Value: port},
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cont := platformtest.NewContainment(l.table)
	cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		return contract.CommandResult{ExitCode: l.checkStatus}, nil
	})
	if l.tool != nil {
		cont.SetRun(l.tool)
	}
	if l.leftBehind != nil {
		l.leftBehind(cont)
	}
	self := l.table.Spawn()
	defer l.table.Kill(self)
	opts := engine.Options{
		JournalDir: filepath.Join(l.base, "journal"), HostLock: filepath.Join(l.base, "host.lock"),
		Root: l.root, PublicExportDir: l.export, Scope: contract.ScopeRoot, Sink: l,
		Containment: cont, Inspector: l.table.Inspector(self), Around: l.around,
		Providers: map[contract.StateProviderName]contract.StateProvider{},
	}
	for _, p := range u.Providers() {
		opts.Providers[p.Name()] = p
	}
	if guarded {
		opts.BeforeChange = func(_ context.Context, r engine.StartingRun) error { l.run = r; return l.refuse }
	}
	e, err := enginetest.NewRootEngine(t, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		switch r := recover(); r { //nolint:errorlint // the exact value this test panics with
		case nil:
		case errPartCut:
			cut = true
		default:
			panic(r)
		}
	}()
	do(u, e)
	return false
}

// apply previews and applies the part with a port.
func (l *partLab) apply(t *testing.T, guarded bool, port string) (cut bool, err error) {
	t.Helper()
	cut = l.program(t, guarded, func(u *managed.Unit, e *engine.Engine) {
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "26.04"},
			Config:   map[contract.ConfigKey]string{partPort: port},
		}
		plan, planErr := e.StageRootPlan(t.Context(), u, in, "test")
		if planErr != nil {
			t.Fatal(planErr)
		}
		phrase := engine.ApprovalPhrase(plan.Digest)
		staged, ok, findErr := e.FindStagedRootPlanByPhrase(contract.UnitFirewall, engine.OpApply, phrase)
		if findErr != nil || !ok {
			t.Fatalf("find the saved plan: %t, %v", ok, findErr)
		}
		err = e.ApplyRootWithDrift(t.Context(), u, staged, phrase, engine.DriftReapply)
	})
	return cut, err
}

func (l *partLab) mustApply(t *testing.T, guarded bool, port string) {
	t.Helper()
	if cut, err := l.apply(t, guarded, port); cut || err != nil {
		t.Fatalf("apply = %t, %v", cut, err)
	}
}

func (l *partLab) undo(t *testing.T, guarded bool) (cut bool, err error) {
	t.Helper()
	cut = l.program(t, guarded, func(u *managed.Unit, e *engine.Engine) {
		receipt, ok, findErr := e.LatestVerifiedReceipt(contract.UnitFirewall)
		if findErr != nil || !ok {
			t.Fatalf("latest receipt: %t, %v", ok, findErr)
		}
		plan, planErr := e.StageRootRevert(t.Context(), u, receipt, "test")
		if planErr != nil {
			t.Fatal(planErr)
		}
		err = e.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest))
	})
	return cut, err
}

func (l *partLab) takeBack(t *testing.T) (res engine.TakenBack, cut bool, err error) {
	t.Helper()
	cut = l.program(t, false, func(_ *managed.Unit, e *engine.Engine) { res, err = e.TakeBack(t.Context(), l.run.RunID) })
	return res, cut, err
}

func (l *partLab) assertState(t *testing.T, when string, want map[string]string) {
	t.Helper()
	if got := l.state(t); !maps.Equal(got, want) {
		t.Errorf("%s the machine is\n%v\nwant\n%v", when, got, want)
	}
}

// partChange is one guarded change of the part, and what comes before it.
type partChange struct {
	before func(*testing.T, *partLab)
	change func(*testing.T, *partLab) (cut bool, err error)
	// after shows that the part works on after a take-back.
	after func(*testing.T, *partLab)
}

func partChanges(original func(*testing.T, *partLab)) map[string]partChange {
	undoAll := func(t *testing.T, l *partLab) {
		t.Helper()
		if cut, err := l.undo(t, false); cut || err != nil {
			t.Fatalf("the undo after the take-back = %t, %v", cut, err)
		}
		original(t, l)
	}
	return map[string]partChange{
		"first apply": {
			before: func(*testing.T, *partLab) {},
			change: func(t *testing.T, l *partLab) (bool, error) { t.Helper(); return l.apply(t, true, "22") },
			after:  func(t *testing.T, l *partLab) { t.Helper(); l.mustApply(t, false, "22"); undoAll(t, l) },
		},
		"second apply": {
			before: func(t *testing.T, l *partLab) { t.Helper(); l.mustApply(t, false, "22") },
			change: func(t *testing.T, l *partLab) (bool, error) { t.Helper(); return l.apply(t, true, "23") },
			after:  undoAll,
		},
		"undo of two applies": {
			before: func(t *testing.T, l *partLab) {
				t.Helper()
				l.mustApply(t, false, "22")
				l.mustApply(t, false, "23")
			},
			change: func(t *testing.T, l *partLab) (bool, error) { t.Helper(); return l.undo(t, true) },
			after:  func(t *testing.T, l *partLab) { t.Helper(); l.mustApply(t, false, "24"); undoAll(t, l) },
		},
	}
}

// A guarded change of an administrator part goes back, whether it had finished or
// was cut off after any of its changes. The part can be changed and undone after
// that, down to the state before the first apply.
func TestTakeBackOfAnAdministratorPart(t *testing.T) {
	t.Parallel()
	first := newPartLab(t).state(t)
	original := func(t *testing.T, l *partLab) {
		t.Helper()
		l.assertState(t, "after the last undo", first)
	}
	const most = 30
	for name, c := range partChanges(original) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for cutAt := 1; cutAt < most; cutAt++ {
				l := newPartLab(t)
				c.before(t, l)
				before := l.state(t)
				l.changes, l.cutAt = 0, cutAt
				cut, err := c.change(t, l)
				if !cut && err != nil {
					t.Fatal(err)
				}
				l.cutAt = 0
				l.program(t, false, func(_ *managed.Unit, e *engine.Engine) {
					open, err := e.OpenGuardedRun(t.Context())
					if err != nil || (open == l.run.RunID) != cut {
						t.Errorf("cut %d: open run = %q, %v, want one after a cut only", cutAt, open, err)
					}
				})
				for range 2 { // the second one finds everything done
					res, _, err := l.takeBack(t)
					if err != nil || res.Unchanged || len(res.Left) != 0 || res.Unit != contract.UnitFirewall {
						t.Fatalf("cut %d: TakeBack = %+v, %v", cutAt, res, err)
					}
					l.assertState(t, "after the take-back", before)
				}
				if !cut || cutAt == 3 { // each one takes a while
					c.after(t, l)
				}
				if !cut {
					if cutAt < 5 {
						t.Errorf("the change has only %d steps", cutAt-1)
					}
					return
				}
			}
			t.Errorf("the change has %d steps or more", most)
		})
	}
}

// The take-back itself is cut off, before or after it writes a setting, and goes
// on from there.
func TestTakeBackOfAnAdministratorPartCutOff(t *testing.T) {
	t.Parallel()
	for name, c := range partChanges(func(*testing.T, *partLab) {}) {
		for _, after := range []bool{false, true} {
			for cutAt := 1; cutAt <= 2; cutAt++ {
				l := newPartLab(t)
				c.before(t, l)
				before := l.state(t)
				if cut, err := c.change(t, l); cut || err != nil {
					t.Fatalf("%s: %t, %v", name, cut, err)
				}
				l.settings.writes, l.settings.cutAt, l.settings.cutAfter = 0, cutAt, after
				if _, cut, _ := l.takeBack(t); !cut {
					t.Fatalf("%s: the take-back was not cut off", name)
				}
				if _, err := l.apply(t, false, "25"); err == nil {
					t.Errorf("%s: another change starts during the take-back", name)
				}
				res, _, err := l.takeBack(t)
				if err != nil || len(res.Left) != 0 {
					t.Fatalf("%s: TakeBack = %+v, %v", name, res, err)
				}
				l.assertState(t, name+", after the second take-back", before)
				c.after(t, l)
			}
		}
	}
}

func TestTakeBackOfAnAdministratorPartLeavesWhatSomebodyChanged(t *testing.T) {
	t.Parallel()
	l := newPartLab(t)
	before := l.state(t)
	l.mustApply(t, true, "22")
	l.settings.values[partNew] = "a person"
	l.write(t, partOwnFile, "a person\n")
	edited := l.state(t)[partOwnFile]
	res, _, err := l.takeBack(t)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, target := range res.Left {
		left = append(left, target.Target)
	}
	if got := strings.Join(left, " "); got != "files:"+partOwnFile+" sysctl:"+string(partNew) {
		t.Errorf("left = %q", got)
	}
	before["setting "+string(partNew)], before[partOwnFile] = "a person", edited
	l.assertState(t, "after the take-back", before)
}

func TestTakeBackOfAnAdministratorPartRefusals(t *testing.T) {
	t.Parallel()
	l := newPartLab(t)
	// A run without a safety timer notes no setting by itself.
	l.mustApply(t, false, "22")
	applied := l.state(t)
	l.program(t, false, func(_ *managed.Unit, e *engine.Engine) {
		receipt, _, err := e.LatestVerifiedReceipt(contract.UnitFirewall)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.TakeBack(t.Context(), receipt.RunID); !errors.Is(err, engine.ErrNotForRoot) {
			t.Errorf("TakeBack without a timer = %v, want ErrNotForRoot", err)
		}
	})
	l.assertState(t, "after a refusal", applied)

	// A confirmed undo stays, and an undo that is not the last change too.
	if _, err := l.undo(t, true); err != nil {
		t.Fatal(err)
	}
	undone, undo := l.state(t), l.run
	l.mustApply(t, true, "22")
	last := l.run
	l.run = undo
	if _, _, err := l.takeBack(t); !errors.Is(err, engine.ErrRecoveryPending) {
		t.Errorf("TakeBack of an undo before an apply = %v, want ErrRecoveryPending", err)
	}
	l.assertState(t, "after a refusal", applied)
	l.run = last
	if _, _, err := l.takeBack(t); err != nil {
		t.Fatal(err)
	}
	l.assertState(t, "after the take-back", undone)
	l.program(t, false, func(_ *managed.Unit, e *engine.Engine) {
		if err := e.ConfirmRun(t.Context(), undo.RunID); err != nil {
			t.Fatal(err)
		}
	})
	l.run = undo
	if _, _, err := l.takeBack(t); !errors.Is(err, engine.ErrRunConfirmed) {
		t.Errorf("TakeBack of a confirmed undo = %v, want ErrRunConfirmed", err)
	}
	l.assertState(t, "after a refusal", undone)
}

// An undo with a safety timer that was cut off is never finished: in doubt the
// way into the machine stays as it was.
func TestAGuardedUndoIsNotFinishedLater(t *testing.T) {
	t.Parallel()
	l := newPartLab(t)
	l.mustApply(t, false, "22")
	applied := l.state(t)
	l.changes, l.cutAt = 0, 2
	if cut, _ := l.undo(t, true); !cut {
		t.Fatal("the undo was not cut off")
	}
	l.program(t, false, func(u *managed.Unit, e *engine.Engine) {
		unit, digest, err := e.UnfinishedRootRevert()
		if err != nil || unit != contract.UnitFirewall {
			t.Fatalf("unfinished undo = %q, %v", unit, err)
		}
		plan, ok, err := e.FindStagedRootPlanByPhrase(unit, engine.OpRevert, engine.ApprovalPhrase(digest))
		if err != nil || !ok {
			t.Fatalf("saved undo: %t, %v", ok, err)
		}
		if err := e.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(digest)); !errors.Is(err, engine.ErrRecoveryPending) {
			t.Errorf("RevertRoot = %v, want ErrRecoveryPending", err)
		}
	})
	if _, _, err := l.takeBack(t); err != nil {
		t.Fatal(err)
	}
	l.assertState(t, "after the take-back", applied)
}

// A program that ends while it writes a file leaves the new file under another
// name. The take-back removes it, and nothing that only looks like it.
func TestTakeBackRemovesWhatACutWriteLeft(t *testing.T) {
	t.Parallel()
	l := newPartLab(t)
	l.write(t, "/etc/.lab.conf.wskit-0000000000000000", "a person\n")
	before := l.state(t)
	l.cutAt = 2
	if cut, err := l.apply(t, true, "22"); !cut {
		t.Fatalf("the apply was not cut off: %v", err)
	}
	l.cutAt = 0
	l.write(t, "/etc/.lab.conf.wskit-"+l.token(t), "half a fi")
	if res, _, err := l.takeBack(t); err != nil || len(res.Left) != 0 {
		t.Fatalf("TakeBack = %+v, %v", res, err)
	}
	l.assertState(t, "after the take-back", before)
}

// token is the one in the names of the new files of the last run.
func (l *partLab) token(t *testing.T) (token string) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join(l.base, "journal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.Contains(path, string(l.run.RunID)) {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
		var snap struct {
			Token string `json:"token"`
		}
		if json.Unmarshal(data, &snap) == nil && snap.Token != "" {
			token = snap.Token
		}
		return err
	})
	if err != nil || token == "" {
		t.Fatalf("the run saved no token: %v", err)
	}
	return token
}

// The engine itself takes a guarded apply back that fails, and the timer then
// finds nothing left.
func TestAGuardedApplyThatFails(t *testing.T) {
	t.Parallel()
	l := newPartLab(t)
	before := l.state(t)
	l.checkStatus = 1
	if _, err := l.apply(t, true, "22"); !errors.Is(err, managed.ErrCommand) {
		t.Fatalf("apply = %v, want ErrCommand", err)
	}
	l.assertState(t, "after the failure", before)
	if res, _, err := l.takeBack(t); err != nil || len(res.Left) != 0 {
		t.Errorf("TakeBack = %+v, %v", res, err)
	}
}

// The apply fails, or its program ends, after the timer started and before the first
// write. Nothing was changed, so the take-back names nothing. This provider cannot
// read its own snapshot, as most of those for administrators.
func TestAGuardedApplyThatEndsBeforeItsFirstWrite(t *testing.T) {
	t.Parallel()
	refused := errors.New("the part refuses")
	for name, begin := range map[string]func() error{
		"it fails":          func() error { return refused },
		"its program ended": func() error { panic(errPartCut) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newPartLab(t)
			before := l.state(t)
			l.begin = begin
			if cut, err := l.apply(t, true, "22"); !cut && !errors.Is(err, refused) {
				t.Fatalf("apply = %v", err)
			}
			if res, _, err := l.takeBack(t); err != nil || len(res.Left) != 0 {
				t.Errorf("TakeBack = %+v, %v", res, err)
			}
			l.assertState(t, "after the take-back", before)
			l.begin = nil
			l.mustApply(t, true, "22") // the journal is free
		})
	}
}

// A hook that refuses ends an undo before its first change.
func TestAnUndoWaitsForTheTimer(t *testing.T) {
	t.Parallel()
	l := newPartLab(t)
	l.mustApply(t, false, "22")
	applied := l.state(t)
	refused := errors.New("the timer did not start")
	if _, err := l.undo(t, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.takeBack(t); err != nil {
		t.Fatal(err)
	}
	l.refuse = refused
	if _, err := l.undo(t, true); !errors.Is(err, refused) {
		t.Fatalf("undo = %v, want the error of the timer", err)
	}
	l.assertState(t, "after a refusal", applied)
	l.refuse = nil
	if _, err := l.undo(t, false); err != nil {
		t.Errorf("the next undo: %v", err)
	}
}

// The timer carries every approved change, and only an approved one. When it does
// not call the change, nothing happens.
func TestTheTimerCarriesAnApprovedChange(t *testing.T) {
	t.Parallel()
	l := newPartLab(t)
	before := l.state(t)
	notStarted := errors.New("the timer did not start")
	l.around = func(context.Context, func(context.Context) error) error { return notStarted }
	if _, err := l.apply(t, false, "22"); !errors.Is(err, notStarted) {
		t.Errorf("apply = %v, want the error of the timer", err)
	}
	l.assertState(t, "after an apply that the timer did not carry", before)

	carried := 0
	l.around = func(ctx context.Context, change func(context.Context) error) error {
		carried++
		return change(ctx)
	}
	l.mustApply(t, true, "22")
	applied := l.state(t)
	l.program(t, true, func(u *managed.Unit, e *engine.Engine) {
		if unit, err := e.RunUnit(l.run.RunID); err != nil || unit != contract.UnitFirewall {
			t.Errorf("the part of run %s = %q, %v", l.run.RunID, unit, err)
		}
		if unit, err := e.RunUnit("r-unknown"); err != nil || unit != "" {
			t.Errorf("the part of an unknown run = %q, %v", unit, err)
		}
		if _, err := e.RunUnit("../r"); !errors.Is(err, engine.ErrInvalidOptions) {
			t.Errorf("the part of a run with a bad name = %v", err)
		}
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "26.04"},
			Config:   map[contract.ConfigKey]string{partPort: "2222"},
		}
		plan, err := e.StageRootPlan(t.Context(), u, in, "test")
		if err != nil {
			t.Fatal(err)
		}
		if saved, err := e.StagedRootInputs(plan); err != nil || saved.Config[partPort] != "2222" {
			t.Errorf("the saved inputs = %+v, %v", saved, err)
		}
		if err := e.ApplyRootWithDrift(t.Context(), u, plan, "000000000000", engine.DriftReapply); err == nil {
			t.Error("a change without its approval was made")
		}
	})
	l.assertState(t, "after a change without approval", applied)
	if _, err := l.undo(t, true); err != nil {
		t.Fatal(err)
	}
	if carried != 2 {
		t.Errorf("the timer carried %d changes, want the apply and the undo", carried)
	}
	l.assertState(t, "after the undo", before)
}
