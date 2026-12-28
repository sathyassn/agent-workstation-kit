package managed_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/guard/guardtest"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

var _ engine.RootRevertUnit = (*managed.Unit)(nil)

const (
	ownFile    = "/etc/lab.d/10-kit.conf"
	sharedFile = "/etc/lab.conf"
	blockFile  = "/etc/lab.list"
	recordDir  = "/var/lib/agent-workstation-kit/parts/firewall"
	portKey    = contract.ConfigKey("lab.port")
)

var errCut = errors.New("power cut")

// settings is a provider with its values in memory.
type settings struct {
	mu     sync.Mutex
	values map[contract.StateKey]string
	// written are the keys in the order of the writes.
	written []string
}

func (*settings) Name() contract.StateProviderName { return contract.ProviderSysctl }

func (s *settings) Read(_ context.Context, key contract.StateKey) (contract.State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !strings.HasPrefix(string(key), "lab.") {
		return contract.State{}, platform.ErrStateKeyNotFound
	}
	v, ok := s.values[key]
	if !ok {
		return contract.State{}, platform.ErrStateNotSet
	}
	return contract.State{Value: v}, nil
}

func (s *settings) Write(_ context.Context, key contract.StateKey, want contract.State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = want.Value
	s.written = append(s.written, string(key))
	return nil
}

func (s *settings) Unset(_ context.Context, key contract.StateKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	s.written = append(s.written, string(key))
	return nil
}

func (s *settings) Snapshot(context.Context) (contract.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(s.values)
	return contract.Snapshot{Provider: contract.ProviderSysctl, Data: data}, err
}

func (s *settings) Restore(_ context.Context, snap contract.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values = map[contract.StateKey]string{}
	return json.Unmarshal(snap.Data, &s.values)
}

// lab is a made-up machine. Every step opens its own unit and engine, as
// separate processes do.
type lab struct {
	base, root, export string
	table              *platformtest.ProcessTable
	settings           *settings
	want               func(in contract.Inputs) managed.Want
	// paths are more files of the part.
	paths []string
	// stays is Options.FileStays. It can be nil. blockedFails is Options.BlockedFails.
	stays         func(ctx context.Context, path string) (string, error)
	blockedFails  bool
	guard         guard.Guard
	check, reload [][]string
	commands      []string
	// tools answers the commands of accounts, its provider. Both can be nil.
	tools    *platformtest.AccountTools
	accounts *platform.Accounts
	// onCommand runs at each command. It can be nil.
	onCommand func(line string)
	// fail is a command that ends with status 1.
	fail string
	// changes counts the changes of the engine. At cutAt the process ends.
	changes, cutAt int
}

func newLab(t *testing.T) *lab {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &lab{
		base: base, root: filepath.Join(base, "root"), export: enginetest.SeedPublicBaselineReceipt(t, base),
		table:    platformtest.NewProcessTable("boot"),
		settings: &settings{values: map[contract.StateKey]string{"lab.swap": "60"}},
		check:    [][]string{{"/usr/bin/lab", "-t"}},
		reload:   [][]string{{"/usr/bin/lab", "reload"}},
	}
	l.want = func(in contract.Inputs) managed.Want {
		port := in.Config[portKey]
		if port == "" {
			port = "22"
		}
		return managed.Want{
			Files: []managed.File{
				{Path: ownFile, Data: []byte("port " + port + "\n")},
				{Path: sharedFile, Data: []byte("shared " + port + "\n"), Shared: true},
				{Path: blockFile, Block: &contract.ManagedBlock{ID: "wskit-lab", Begin: "# begin wskit-lab", End: "# end wskit-lab", Body: "port " + port}},
			},
			Settings: []managed.Setting{
				{Provider: l.settings, Key: "lab.swap", Value: "10", Label: "Swap use"},
				{Provider: l.settings, Key: "lab.new", Value: port, Label: "New value"},
			},
		}
	}
	l.write(t, sharedFile, "from the system\n")
	l.write(t, blockFile, "mine\n")
	l.write(t, "/usr/bin/lab", "a program\n")
	return l
}

func (l *lab) Deliver(ev contract.Event) {
	if ev.Kind != contract.EventChange {
		return
	}
	if l.changes++; l.changes == l.cutAt {
		panic(errCut)
	}
}

func (l *lab) write(t *testing.T, path, text string) {
	t.Helper()
	name := filepath.Join(l.root, path)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	// A new file on a Mac gets the group of its folder.
	if err := os.Chown(name, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
}

func (l *lab) read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(l.root, path)) //nolint:gosec // below the test's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return "(none)"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// state is everything that a person sees of the machine: files with their
// modes, and settings.
func (l *lab) state(t *testing.T) map[string]string {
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
		name := strings.TrimPrefix(path, l.root)
		if l.accounts != nil && name == l.accounts.System.NumberFile() {
			return nil // it stays after an undo, so no new account gets that number
		}
		out[name] = info.Mode().String() + " " + l.read(t, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (l *lab) runCommand(argv []string) int {
	line := strings.Join(argv, " ")
	l.commands = append(l.commands, line)
	if l.onCommand != nil {
		l.onCommand(line)
	}
	if line == l.fail {
		return 1
	}
	return 0
}

// Run is for the commands outside a transaction.
func (l *lab) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult{ExitCode: l.runCommand(spec.Argv)}, nil
}

func (l *lab) unit(t *testing.T) *managed.Unit {
	t.Helper()
	var more []contract.StateProvider
	if l.accounts != nil {
		more = append(more, l.accounts)
	}
	u, err := managed.New(managed.Options{
		Unit: contract.UnitFirewall, Dir: recordDir, OwnsKey: platform.IsAccountKey,
		Paths:     append([]string{ownFile, sharedFile, blockFile}, l.paths...),
		Providers: append([]contract.StateProvider{l.settings}, more...), Keys: []contract.StateKey{"lab.swap", "lab.new", "lab.old"},
		Want:       func(_ context.Context, in contract.Inputs) (managed.Want, error) { return l.want(in), nil },
		CheckFiles: l.check, Reload: l.reload, Guard: l.guard, FileStays: l.stays, BlockedFails: l.blockedFails,
		Host: platform.HostReader{Root: l.root, Runner: l, CheckTool: func(string) error { return nil }},
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (l *lab) open(t *testing.T) (*managed.Unit, *engine.Engine) {
	t.Helper()
	u := l.unit(t)
	cont := platformtest.NewContainment(l.table)
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if l.tools != nil && !strings.HasPrefix(spec.Argv[0], "/usr/bin/lab") {
			res, err := l.tools.Run(ctx, platform.ExecSpec{Argv: spec.Argv})
			if spec.Output != nil {
				_, _ = io.WriteString(spec.Output, res.Stdout)
			}
			_, _ = io.WriteString(spec.Stderr, res.Stderr)
			return contract.CommandResult{ExitCode: res.ExitCode}, err
		}
		return contract.CommandResult{ExitCode: l.runCommand(spec.Argv)}, nil
	})
	providers := map[contract.StateProviderName]contract.StateProvider{}
	for _, p := range u.Providers() {
		providers[p.Name()] = p
	}
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir: filepath.Join(l.base, "journal"), HostLock: filepath.Join(l.base, "host.lock"),
		Root: l.root, PublicExportDir: l.export, Scope: contract.ScopeRoot, Sink: l,
		Containment: cont, Inspector: l.table.Inspector(l.table.Spawn()),
		Providers: providers,
	})
	if err != nil {
		t.Fatal(err)
	}
	return u, eng
}

func inputs(port string) contract.Inputs {
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "26.04"}}
	if port != "" {
		in.Config = map[contract.ConfigKey]string{portKey: port}
	}
	return in
}

// apply previews in one process and applies in the next.
func (l *lab) apply(t *testing.T, in contract.Inputs) error {
	t.Helper()
	u, eng := l.open(t)
	plan, err := eng.StageRootPlan(t.Context(), u, in, "test")
	if err != nil {
		return err
	}
	u, eng = l.open(t)
	phrase := engine.ApprovalPhrase(plan.Digest)
	staged, ok, err := eng.FindStagedRootPlanByPhrase(contract.UnitFirewall, engine.OpApply, phrase)
	if err != nil || !ok {
		t.Fatalf("find the saved plan: %t, %v", ok, err)
	}
	return eng.ApplyRootWithDrift(t.Context(), u, staged, phrase, engine.DriftReapply)
}

func (l *lab) mustApply(t *testing.T, in contract.Inputs) {
	t.Helper()
	if err := l.apply(t, in); err != nil {
		t.Fatalf("apply: %v", err)
	}
	res, err := l.unit(t).VerifyCurrent(t.Context())
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("verify = %+v, %v", res, err)
	}
}

func (l *lab) undo(t *testing.T) error {
	t.Helper()
	u, eng := l.open(t)
	receipt, ok, err := eng.LatestVerifiedReceipt(contract.UnitFirewall)
	if err != nil || !ok {
		t.Fatalf("latest receipt: %t, %v", ok, err)
	}
	plan, err := eng.StageRootRevert(t.Context(), u, receipt, "test")
	if err != nil {
		return err
	}
	u, eng = l.open(t)
	return eng.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest))
}

func assertSame(t *testing.T, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("the machine is\n%v\nwant\n%v", got, want)
	}
}

func (l *lab) changedTargets(t *testing.T, in contract.Inputs) []string {
	t.Helper()
	plan, err := l.unit(t).Plan(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ch := range plan.Changes {
		if ch.Action != contract.ActionNone {
			out = append(out, ch.Target)
		}
	}
	return out
}

func TestApplyTwiceAndUndoBringsTheFirstStateBack(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	before := l.state(t)

	notes, err := l.unit(t).Notes(t.Context(), inputs(""))
	if err != nil || !strings.Contains(strings.Join(notes, "\n"), sharedFile+" is changed; the file from before is kept as "+recordDir+"/earlier-etc%2Flab.conf") {
		t.Fatalf("the preview does not name the copy: %q, %v", notes, err)
	}
	assertSame(t, l.state(t), before)

	l.mustApply(t, inputs(""))
	if got := l.read(t, ownFile) + l.read(t, sharedFile) + l.read(t, blockFile); got != "port 22\nshared 22\nmine\n# begin wskit-lab\nport 22\n# end wskit-lab\n" {
		t.Fatalf("files = %q", got)
	}
	if got := l.read(t, recordDir+"/earlier-etc%2Flab.conf"); got != "from the system\n" {
		t.Errorf("copy = %q", got)
	}
	if want := []string{"/usr/bin/lab -t", "/usr/bin/lab reload"}; !slices.Equal(l.commands, want) {
		t.Errorf("commands = %q, want %q", l.commands, want)
	}
	if again := l.changedTargets(t, inputs("")); len(again) != 0 {
		t.Errorf("a second apply changes %q", again)
	}

	// Another option is a second apply. The undo still goes to the first state,
	// also when an option goes back to its earlier value in between.
	l.mustApply(t, inputs("2222"))
	l.mustApply(t, inputs(""))
	l.mustApply(t, inputs("2222"))
	in, found, err := l.unit(t).Remembered()
	if err != nil || !found || in.Config[portKey] != "2222" {
		t.Errorf("remembered = %v, %t, %v", in.Config, found, err)
	}
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	assertSame(t, l.state(t), before)
	if _, found, err := l.unit(t).Remembered(); found || err != nil {
		t.Errorf("after the undo remembered = %t, %v", found, err)
	}
	l.mustApply(t, inputs(""))
	if err := l.undo(t); err != nil {
		t.Fatalf("a second undo: %v", err)
	}
	assertSame(t, l.state(t), before)
}

func TestUndoTextSaysWhichFileExistedBefore(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	notes, err := l.unit(t).UndoNotes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(notes, "\n")
	for _, want := range []string{
		ownFile + " is removed; it did not exist before", sharedFile + " gets back the content from before",
		"Swap use: now 10, becomes 60", "New value: now 22, becomes no value",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the undo does not say %q:\n%s", want, text)
		}
	}
}

func TestAFileOfSomebodyBlocksThePreview(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.write(t, ownFile, "mine\n")
	plan, err := l.unit(t).Plan(t.Context(), inputs(""))
	if err != nil || len(plan.BlockedBy) != 1 || !strings.Contains(plan.BlockedBy[0], ownFile) {
		t.Fatalf("plan = %+v, %v", plan.BlockedBy, err)
	}
	if err := l.apply(t, inputs("")); err == nil {
		t.Error("the apply replaced a file of somebody")
	}
	if got := l.read(t, ownFile); got != "mine\n" {
		t.Errorf("file = %q", got)
	}
}

func TestAnEditedFileStopsTheNextApplyAndTheUndo(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	l.write(t, sharedFile, "edited\n")
	now := l.state(t)

	st, err := l.unit(t).Status(t.Context())
	if err != nil || !st.Applied || !slices.Equal(st.Drift, []string{sharedFile + ": was changed"}) {
		t.Errorf("status = %+v, %v", st, err)
	}
	if plan, err := l.unit(t).Plan(t.Context(), inputs("2222")); err != nil || len(plan.BlockedBy) != 1 {
		t.Errorf("plan = %+v, %v", plan.BlockedBy, err)
	}
	if err := l.undo(t); !errors.Is(err, managed.ErrChangedByOthers) {
		t.Errorf("undo = %v, want %v", err, managed.ErrChangedByOthers)
	}
	assertSame(t, l.state(t), now)
}

func TestUndoTakesOnlyTheBlockOutOfAnEditedFile(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	l.write(t, blockFile, l.read(t, blockFile)+"added later\n")
	if st, err := l.unit(t).Status(t.Context()); err != nil || len(st.Drift) != 0 {
		t.Errorf("a line beside the block counts as a change: %+v, %v", st, err)
	}
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := l.read(t, blockFile); got != "mine\nadded later\n" {
		t.Errorf("file = %q", got)
	}
}

// A person writes a line beside the block between two applies that both change the
// block, as with two hostnames in /etc/hosts. The undo keeps the line: only the
// block goes out, and the preview says so.
func TestUndoKeepsALineWrittenBetweenTwoApplies(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	l.write(t, blockFile, l.read(t, blockFile)+"added between\n")
	l.mustApply(t, inputs("2222"))
	if got := l.read(t, blockFile); got != "mine\n# begin wskit-lab\nport 2222\n# end wskit-lab\nadded between\n" {
		t.Fatalf("file after the second apply = %q", got)
	}
	notes, err := l.unit(t).UndoNotes(t.Context())
	if err != nil || !strings.Contains(strings.Join(notes, "\n"), blockFile+": only the block of wskit is taken out") {
		t.Errorf("the preview of the undo: %q, %v", notes, err)
	}
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := l.read(t, blockFile); got != "mine\nadded between\n" {
		t.Errorf("file = %q", got)
	}
}

func TestASettingChangedBySomebody(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	l.settings.values["lab.swap"] = "33"
	if err := l.undo(t); !errors.Is(err, managed.ErrChangedByOthers) || !strings.Contains(err.Error(), "Swap use is 33") {
		t.Errorf("undo = %v", err)
	}
	l.mustApply(t, inputs(""))
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := l.settings.values["lab.swap"]; got != "60" {
		t.Errorf("setting = %q, want the first earlier value", got)
	}
}

func TestWhatThePartNoLongerWantsGoesBack(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	before := l.state(t)
	l.mustApply(t, inputs(""))
	all := l.want
	l.want = func(in contract.Inputs) managed.Want {
		w := all(in)
		return managed.Want{Files: w.Files[:1], Settings: w.Settings[:1]}
	}
	l.mustApply(t, inputs(""))
	if got := l.read(t, sharedFile) + l.read(t, blockFile); got != "from the system\nmine\n" {
		t.Errorf("files = %q", got)
	}
	if _, there := l.settings.values["lab.new"]; there {
		t.Error("the setting stayed")
	}
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	assertSame(t, l.state(t), before)
}

func TestAFailedCheckTakesTheFilesBack(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	before := l.state(t)
	l.fail = "/usr/bin/lab -t"
	if err := l.apply(t, inputs("")); err == nil {
		t.Fatal("the apply went through")
	}
	assertSame(t, l.state(t), before)
	if slices.Contains(l.commands, "/usr/bin/lab reload") {
		t.Error("the service read files that the check refused")
	}
}

func TestSettleCanRunTwice(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	for range 2 {
		if err := l.unit(t).Settle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"/usr/bin/lab -t", "/usr/bin/lab reload", "/usr/bin/lab -t", "/usr/bin/lab reload"}; !slices.Equal(l.commands, want) {
		t.Errorf("commands = %q", l.commands)
	}
	l.fail = "/usr/bin/lab -t"
	if err := l.unit(t).Settle(t.Context()); !errors.Is(err, managed.ErrCommand) {
		t.Errorf("settle = %v, want %v", err, managed.ErrCommand)
	}
}

func TestAnUndoWorksWithoutTheProgram(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	if err := os.Remove(filepath.Join(l.root, "/usr/bin/lab")); err != nil {
		t.Fatal(err)
	}
	l.commands = nil
	if err := l.undo(t); err != nil || len(l.commands) != 0 {
		t.Errorf("undo = %v, commands %q", err, l.commands)
	}
}

// cutUndo ends the undo after some of its changes, as a power cut does.
func (l *lab) cutUndo(t *testing.T, changes int) contract.Plan {
	t.Helper()
	u, eng := l.open(t)
	receipt, _, err := eng.LatestVerifiedReceipt(contract.UnitFirewall)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := eng.StageRootRevert(t.Context(), u, receipt, "test")
	if err != nil {
		t.Fatal(err)
	}
	l.changes, l.cutAt = 0, changes
	func() {
		defer func() {
			if r := recover(); r != errCut { //nolint:errorlint // the exact value this test panics with
				t.Fatalf("cut %d: ended with %v", changes, r)
			}
		}()
		u, eng := l.open(t)
		t.Errorf("cut %d: ended without the cut: %v", changes, eng.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest)))
	}()
	l.cutAt = 0
	l.table = platformtest.NewProcessTable("after-the-cut")
	return plan
}

// An undo that is cut off after any of its changes goes on with the same
// approval.
func TestAnUndoGoesOnAfterACut(t *testing.T) {
	t.Parallel()
	for cut := 1; cut <= 7; cut++ {
		l := newLab(t)
		before := l.state(t)
		l.mustApply(t, inputs(""))
		plan := l.cutUndo(t, cut)
		u, eng := l.open(t)
		if err := eng.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
			t.Fatalf("cut %d: the undo does not go on: %v", cut, err)
		}
		assertSame(t, l.state(t), before)
	}
}

// Work alone is remembered too, and the undo says that it stays.
func TestWorkIsDoneOnceAndStays(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	before := l.state(t)
	l.want = func(contract.Inputs) managed.Want {
		return managed.Want{Work: []managed.Work{
			{
				Target: "apt:install lab", Needed: !slices.Contains(l.commands, "/usr/bin/install-lab --yes"), Stays: "The package lab stays installed.",
				Commands: []contract.Command{{Argv: []string{"/usr/bin/install-lab", "--yes"}, Timeout: time.Minute}},
			},
			{Target: "apt:install other", Stays: "The package other stays installed."},
		}}
	}
	if notes, err := l.unit(t).Notes(t.Context(), inputs("")); err != nil || !slices.Contains(notes, "  apt:install lab runs: /usr/bin/install-lab --yes") {
		t.Errorf("the preview does not show the command: %q, %v", notes, err)
	}
	l.mustApply(t, inputs(""))
	if want := []string{"/usr/bin/install-lab --yes", "/usr/bin/lab -t", "/usr/bin/lab reload"}; !slices.Equal(l.commands, want) {
		t.Errorf("commands = %q, want %q", l.commands, want)
	}
	if again := l.changedTargets(t, inputs("")); len(again) != 0 {
		t.Errorf("a second apply changes %q", again)
	}
	notes, err := l.unit(t).UndoNotes(t.Context())
	if text := strings.Join(notes, "\n"); err != nil || !strings.Contains(text, "The package lab stays") || strings.Contains(text, "package other") {
		t.Errorf("undo notes = %q, %v", notes, err)
	}
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	assertSame(t, l.state(t), before)
}

// An approval is for the commands that the preview showed, and for no others.
func TestOtherCommandsNeedAnotherApproval(t *testing.T) {
	t.Parallel()
	for name, other := range map[string]contract.Command{
		"argument": {Argv: []string{"/usr/bin/install-lab", "--all"}},
		"program":  {Argv: []string{"/usr/bin/remove-lab", "--yes"}},
		"folder":   {Argv: []string{"/usr/bin/install-lab", "--yes"}, Dir: "/tmp"},
	} {
		l := newLab(t)
		before := l.state(t)
		command := contract.Command{Argv: []string{"/usr/bin/install-lab", "--yes"}}
		l.want = func(contract.Inputs) managed.Want {
			return managed.Want{Work: []managed.Work{{Target: "apt:install lab", Needed: true, Commands: []contract.Command{command}}}}
		}
		u, eng := l.open(t)
		plan, err := eng.StageRootPlan(t.Context(), u, inputs(""), "test")
		if err != nil {
			t.Fatal(err)
		}
		command = other
		u, eng = l.open(t)
		phrase := engine.ApprovalPhrase(plan.Digest)
		if err := eng.ApplyRootWithDrift(t.Context(), u, plan, phrase, engine.DriftReapply); !errors.Is(err, managed.ErrPlanChanged) {
			t.Errorf("another %s: apply = %v, want %v", name, err, managed.ErrPlanChanged)
		}
		if len(l.commands) != 0 {
			t.Errorf("another %s: it ran %q", name, l.commands)
		}
		assertSame(t, l.state(t), before)
	}
}

func TestWorkMustShowItsCommands(t *testing.T) {
	t.Parallel()
	for name, work := range map[string]managed.Work{
		"no command":    {Target: "a", Needed: true},
		"no target":     {Needed: true, Commands: []contract.Command{{Argv: []string{"/bin/a"}}}},
		"tool by name":  {Target: "a", Needed: true, Commands: []contract.Command{{Argv: []string{"a"}}}},
		"empty command": {Target: "a", Needed: true, Commands: []contract.Command{{}}},
	} {
		l := newLab(t)
		l.want = func(contract.Inputs) managed.Want { return managed.Want{Work: []managed.Work{work}} }
		if _, err := l.unit(t).Plan(t.Context(), inputs("")); !errors.Is(err, managed.ErrPart) {
			t.Errorf("%s: %v, want %v", name, err, managed.ErrPart)
		}
	}
}

// A key without a value and a key with an empty value both come back as they were.
func TestNoValueAndAnEmptyValueAreTwoThings(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.settings.values = map[contract.StateKey]string{"lab.swap": "", "lab.old": "1"}
	before := l.state(t)
	l.want = func(contract.Inputs) managed.Want {
		return managed.Want{Settings: []managed.Setting{
			{Provider: l.settings, Key: "lab.swap", Value: "10", Label: "Was empty"},
			{Provider: l.settings, Key: "lab.new", Value: "", Label: "Was not set"},
			{Provider: l.settings, Key: "lab.old", Unset: true, Label: "Was set"},
		}}
	}
	notes, err := l.unit(t).Notes(t.Context(), inputs(""))
	if text := strings.Join(notes, "\n"); err != nil || !strings.Contains(text, "Was empty: now an empty value, becomes 10") ||
		!strings.Contains(text, "Was not set: now no value, becomes an empty value") || !strings.Contains(text, "Was set: now 1, becomes no value") {
		t.Errorf("notes = %q, %v", notes, err)
	}
	l.mustApply(t, inputs(""))
	if want := map[contract.StateKey]string{"lab.swap": "10", "lab.new": ""}; !maps.Equal(l.settings.values, want) {
		t.Errorf("settings = %q, want %q", l.settings.values, want)
	}
	if again := l.changedTargets(t, inputs("")); len(again) != 0 {
		t.Errorf("a second apply changes %q", again)
	}
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	assertSame(t, l.state(t), before)
}

// writeOnly is a provider that cannot take a value away.
type writeOnly struct{ contract.StateProvider }

func TestAKeyWithoutAValueNeedsAProviderThatCanUnset(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	for name, s := range map[string]managed.Setting{
		"was not set":          {Provider: writeOnly{l.settings}, Key: "lab.new", Value: "1"},
		"shall be without one": {Provider: writeOnly{l.settings}, Key: "lab.swap", Unset: true},
		"unknown to it":        {Provider: l.settings, Key: "other", Value: "1"},
	} {
		u, err := managed.New(managed.Options{
			Unit: contract.UnitFirewall, Dir: recordDir, Providers: []contract.StateProvider{s.Provider}, Keys: []contract.StateKey{s.Key},
			Host: platform.HostReader{Root: l.root},
			Want: func(context.Context, contract.Inputs) (managed.Want, error) {
				return managed.Want{Settings: []managed.Setting{s}}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := u.Plan(t.Context(), inputs("")); !errors.Is(err, managed.ErrPart) {
			t.Errorf("%s: %v, want %v", name, err, managed.ErrPart)
		}
	}
}

// The check and the reload see the machine as the run leaves it. A change of
// settings alone needs them too.
func TestChecksRunWhenEverythingIsWritten(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	all := l.want
	l.want = func(in contract.Inputs) managed.Want { return managed.Want{Settings: all(in).Settings} }
	var seen []int
	l.onCommand = func(string) { seen = append(seen, len(l.settings.written)) }
	l.mustApply(t, inputs(""))
	if want := []string{"/usr/bin/lab -t", "/usr/bin/lab reload"}; !slices.Equal(l.commands, want) || !slices.Equal(seen, []int{2, 2}) {
		t.Errorf("commands = %q after %v writes, want %q after both", l.commands, seen, want)
	}
	l.commands, l.settings.written, seen = nil, nil, nil
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if want := []string{"/usr/bin/lab -t", "/usr/bin/lab reload"}; !slices.Equal(l.commands, want) || !slices.Equal(seen, []int{2, 2}) {
		t.Errorf("the undo ran %q after %v writes, want %q after both", l.commands, seen, want)
	}
}

func TestAChangeThatCanShutYouOutNeedsTheTimer(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	before := l.state(t)
	all := l.want
	l.want = func(in contract.Inputs) managed.Want {
		w := all(in)
		w.Ways = []guard.Way{guard.PrivateNetworkSSH}
		return w
	}
	if err := l.apply(t, inputs("")); !errors.Is(err, guard.ErrNotGuarded) {
		t.Fatalf("apply without a timer = %v, want %v", err, guard.ErrNotGuarded)
	}
	assertSame(t, l.state(t), before)

	timer := &guardtest.Timer{}
	l.guard = timer
	ways, err := l.unit(t).Ways(t.Context(), inputs(""))
	if err != nil || len(ways) != 1 {
		t.Fatalf("ways = %v, %v", ways, err)
	}
	if w, err := timer.Apply(t.Context(), ways, func(context.Context) error { return l.apply(t, inputs("")) }); err != nil || w.Run == "" {
		t.Fatalf("apply under the timer = %+v, %v", w, err)
	}
	// The undo opens or closes the same ways.
	if err := l.undo(t); !errors.Is(err, guard.ErrNotGuarded) {
		t.Errorf("undo without a timer = %v, want %v", err, guard.ErrNotGuarded)
	}
	if ways, err := l.unit(t).UndoWays(); err != nil || len(ways) != 1 {
		t.Errorf("ways of the undo = %v, %v", ways, err)
	}
}

// The SSH server was off before the kit, so the undo turns it off again and a
// person confirms at the machine itself.
func TestTheUndoCanHaveOtherWaysIn(t *testing.T) {
	t.Parallel()
	ssh, console := []guard.Way{guard.PrivateNetworkSSH}, []guard.Way{guard.Console}
	type names struct{ ways, undo []guard.Way }
	for name, tc := range map[string]struct {
		applies []names
		want    []guard.Way
	}{
		"others":                       {[]names{{ssh, console}}, console},
		"none are the same":            {[]names{{ssh, nil}}, ssh},
		"the first apply counts":       {[]names{{ssh, console}, {ssh, nil}}, console},
		"also when it names none":      {[]names{{ssh, nil}, {ssh, console}}, ssh},
		"the first apply with ways":    {[]names{{nil, nil}, {ssh, console}}, console},
		"nothing more is blocked":      {[]names{{ssh, console}, {nil, nil}}, console},
		"none in between":              {[]names{{console, nil}, {nil, nil}, {ssh, nil}}, console},
		"none in between, others":      {[]names{{ssh, console}, {nil, nil}, {ssh, ssh}}, console},
		"a part that never blocks any": {[]names{{nil, nil}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLab(t)
			timer := &guardtest.Timer{}
			l.guard = timer
			all := l.want
			for i, apply := range tc.applies {
				l.want = func(in contract.Inputs) managed.Want {
					w := all(in)
					w.Ways, w.UndoWays = apply.ways, apply.undo
					return w
				}
				in := inputs(strconv.Itoa(1000 + i))
				ways, err := l.unit(t).Ways(t.Context(), in) // as a command asks for them
				if err != nil {
					t.Fatalf("ways of apply %d: %v", i, err)
				}
				if _, err := timer.Apply(t.Context(), ways, func(context.Context) error { return l.apply(t, in) }); err != nil {
					t.Fatalf("apply %d: %v", i, err)
				}
				if again := l.changedTargets(t, in); len(again) != 0 {
					t.Errorf("apply %d once more changes %q", i, again)
				}
			}
			if ways, err := l.unit(t).UndoWays(); err != nil || !slices.Equal(ways, tc.want) {
				t.Errorf("ways of the undo = %v, %v, want %v", ways, err, tc.want)
			}
			if err := l.undo(t); (len(tc.want) > 0) != errors.Is(err, guard.ErrNotGuarded) {
				t.Errorf("undo without a timer = %v", err)
			}
		})
	}
}

// When everything of the applies that blocked a way went back, an undo asks for no
// way any more.
func TestTheWaysEndWithTheLastEarlierChange(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	timer := &guardtest.Timer{}
	l.guard = timer
	all := l.want(inputs(""))
	for i, tc := range []struct {
		want managed.Want
		ways int
	}{
		{managed.Want{Settings: all.Settings, Ways: []guard.Way{guard.Console}}, 1},
		{managed.Want{Files: all.Files[:1], Settings: all.Settings[:1]}, 1},
		{managed.Want{Files: all.Files[1:2]}, 0},
	} {
		l.want = func(contract.Inputs) managed.Want { return tc.want }
		if _, err := timer.Apply(t.Context(), []guard.Way{guard.Console}, func(context.Context) error { return l.apply(t, inputs("")) }); err != nil {
			t.Fatalf("apply %d: %v", i, err)
		}
		if ways, err := l.unit(t).UndoWays(); err != nil || len(ways) != tc.ways {
			t.Errorf("ways of the undo after apply %d = %v, %v, want %d", i, ways, err, tc.ways)
		}
	}
}

// Two previews can have the same changes and another text. Each keeps its own, and
// an approval is for the text that the person read.
func TestPreviewsWithAnotherTextAreOtherPlans(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	all, text := l.want, ""
	l.want = func(in contract.Inputs) managed.Want {
		w := all(in)
		w.Notes = []string{text}
		return w
	}
	u := l.unit(t)
	plan := func(note string) contract.Plan {
		t.Helper()
		text = note
		p, err := u.Plan(t.Context(), inputs(""))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, second := plan("Two people are connected."), plan("Nobody is connected.")
	if !slices.Equal(first.Changes, second.Changes) || first.ID == second.ID || first.Digest == second.Digest {
		t.Errorf("plans %s and %s, want the same changes and other IDs", first.ID, second.ID)
	}
	if notes, err := u.PlanNotes(first); err != nil || !slices.Contains(notes, "Two people are connected.") {
		t.Errorf("notes of the first = %q, %v", notes, err)
	}
	if err := u.CheckPreconditions(t.Context(), first); !errors.Is(err, managed.ErrPlanChanged) {
		t.Errorf("the first with the text of the second = %v, want %v", err, managed.ErrPlanChanged)
	}
	if err := u.CheckPreconditions(t.Context(), second); err != nil {
		t.Errorf("the second = %v", err)
	}
}

// The text of a preview is about the plan, also when somebody changes the machine
// right after it was made.
func TestTheTextIsAboutThePlan(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	u := l.unit(t)
	plan, err := u.Plan(t.Context(), inputs(""))
	if err != nil {
		t.Fatal(err)
	}
	want, err := u.Notes(t.Context(), inputs(""))
	if err != nil {
		t.Fatal(err)
	}
	change := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(l.root, sharedFile), []byte(text), 0o600); err != nil { //nolint:gosec // below the test's own folder
			t.Fatal(err)
		}
	}
	earlier, err := os.ReadFile(filepath.Join(l.root, sharedFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(l.root, sharedFile)); err != nil {
		t.Fatal(err)
	}
	if got, err := u.PlanNotes(plan); err != nil || !slices.Equal(got, want) {
		t.Errorf("notes = %q, %v, want %q", got, err, want)
	}
	if now, err := u.Notes(t.Context(), inputs("")); err != nil || slices.Equal(now, want) {
		t.Errorf("a new look finds the same: %q, %v", now, err)
	}
	if _, err := l.unit(t).PlanNotes(plan); !errors.Is(err, managed.ErrPlanChanged) {
		t.Errorf("notes of a plan of another process = %v, want %v", err, managed.ErrPlanChanged)
	}

	change(string(earlier))
	l.mustApply(t, inputs(""))
	u = l.unit(t)
	undo, _, err := u.PlanRevert(t.Context(), contract.Receipt{Unit: contract.UnitFirewall})
	if err != nil {
		t.Fatal(err)
	}
	if want, err = u.UndoNotes(t.Context()); err != nil {
		t.Fatal(err)
	}
	change("somebody was here\n")
	if got, err := u.UndoPlanNotes(undo); err != nil || !slices.Equal(got, want) {
		t.Errorf("notes of the undo = %q, %v, want %q", got, err, want)
	}
}

func TestAFileThatCannotComeBackBlocks(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(l *lab, path string) error{
		"is not a plain file": func(l *lab, path string) error {
			return errors.Join(os.Remove(path), os.Symlink(filepath.Join(l.root, blockFile), path))
		},
		"has a second name": func(_ *lab, path string) error { return os.Link(path, path+".too") },
		"is not text":       func(_ *lab, path string) error { return os.WriteFile(path, []byte{0xff, 0xfe}, 0o600) },
	} {
		l := newLab(t)
		if err := prepare(l, filepath.Join(l.root, sharedFile)); err != nil {
			t.Fatal(err)
		}
		plan, err := l.unit(t).Plan(t.Context(), inputs(""))
		if err != nil || len(plan.BlockedBy) != 1 || !strings.Contains(plan.BlockedBy[0], name) {
			t.Errorf("%s: %q, %v", name, plan.BlockedBy, err)
		}
	}
}

func TestNewFilesCanBeReadAndOldOnesKeepTheirMode(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	for path, want := range map[string]fs.FileMode{
		filepath.Dir(ownFile): 0o755, ownFile: 0o644, blockFile: 0o600, recordDir + "/record.json": 0o600,
	} {
		info, err := os.Stat(filepath.Join(l.root, path))
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v, want %v", path, info, err, want)
		}
	}
}

func TestARecordCannotNameSomethingElse(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	path := recordDir + "/record.json"
	l.write(t, path, strings.ReplaceAll(l.read(t, path), ownFile, "/etc/passwd"))
	if _, err := l.unit(t).Status(t.Context()); !errors.Is(err, managed.ErrRecord) {
		t.Errorf("status = %v, want %v", err, managed.ErrRecord)
	}
}

// A record that lost something is damaged. It is not a part with less in it.
func TestARecordWithMissingEntriesIsDamaged(t *testing.T) {
	t.Parallel()
	path := recordDir + "/record.json"
	for name, damage := range map[string]func(map[string]any){
		"no files":           func(r map[string]any) { r["files"] = []any{} },
		"files not there":    func(r map[string]any) { delete(r, "files") },
		"no settings":        func(r map[string]any) { delete(r, "settings") },
		"nothing at all":     func(r map[string]any) { clear(r); r["version"], r["unit"] = 1, "firewall" },
		"another early text": func(r map[string]any) { r["settings"].([]any)[0].(map[string]any)["earlier"] = "61" }, //nolint:forcetypeassert,errcheck // the record of this test
	} {
		l := newLab(t)
		l.mustApply(t, inputs(""))
		var rec map[string]any
		if err := json.Unmarshal([]byte(l.read(t, path)), &rec); err != nil {
			t.Fatal(err)
		}
		damage(rec)
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		l.write(t, path, string(data))
		now := l.state(t)
		if _, err := l.unit(t).Status(t.Context()); !errors.Is(err, managed.ErrRecord) {
			t.Errorf("%s: status = %v, want %v", name, err, managed.ErrRecord)
		}
		if _, err := l.unit(t).VerifyCurrent(t.Context()); !errors.Is(err, managed.ErrRecord) {
			t.Errorf("%s: verify = %v, want %v", name, err, managed.ErrRecord)
		}
		if err := l.undo(t); !errors.Is(err, managed.ErrRecord) {
			t.Errorf("%s: undo = %v, want %v", name, err, managed.ErrRecord)
		}
		assertSame(t, l.state(t), now)
	}
}

func TestVerifyMissesACopy(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	path := recordDir + "/earlier-etc%2Flab.conf"
	l.write(t, path, "other\n")
	st, err := l.unit(t).Status(t.Context())
	if err != nil || len(st.Drift) != 1 || !strings.Contains(st.Drift[0], path) {
		t.Errorf("status = %+v, %v", st, err)
	}
	if res, err := l.unit(t).VerifyCurrent(t.Context()); err != nil || res.Outcome != contract.OutcomeFailed {
		t.Errorf("verify = %+v, %v", res, err)
	}
}

// Somebody removes the record while an undo is cut off. The undo must not say
// that it is complete.
func TestAMissingRecordIsNoFinishedUndo(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	plan := l.cutUndo(t, 1)
	now := l.state(t)
	if err := os.Remove(filepath.Join(l.root, recordDir, "record.json")); err != nil {
		t.Fatal(err)
	}
	delete(now, recordDir+"/record.json")
	u, eng := l.open(t)
	if err := eng.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, managed.ErrRecord) {
		t.Errorf("the undo goes on: %v, want %v", err, managed.ErrRecord)
	}
	assertSame(t, l.state(t), now)
}

func TestTwoFilesNeverShareACopy(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	files := map[string]string{"/etc/a/b": "one\n", "/etc/a%b": "two\n", "/etc/a%2Fb": "three\n", "/etc/a%25b": "four\n"}
	want := managed.Want{}
	for path, text := range files {
		l.write(t, path, text)
		want.Files = append(want.Files, managed.File{Path: path, Data: []byte("kit\n"), Shared: true})
	}
	slices.SortFunc(want.Files, func(a, b managed.File) int { return strings.Compare(a.Path, b.Path) })
	l.paths = slices.Collect(maps.Keys(files))
	l.want = func(contract.Inputs) managed.Want { return want }
	before := l.state(t)
	l.mustApply(t, inputs(""))
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	assertSame(t, l.state(t), before)
}

// Content alone does not say that a file is of the kit. Its rights stay, and when
// the part needs others, a person decides.
func TestAFileWithTheSameContentKeepsItsRights(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		file    managed.File
		blocked bool
	}{
		"own, other mode":           {managed.File{Path: ownFile, Data: []byte("same\n")}, true},
		"own, same mode":            {managed.File{Path: ownFile, Data: []byte("same\n"), Mode: 0o600}, false},
		"shared, no mode wanted":    {managed.File{Path: ownFile, Data: []byte("same\n"), Shared: true}, false},
		"shared, other mode":        {managed.File{Path: ownFile, Data: []byte("same\n"), Mode: 0o640, Shared: true}, true},
		"own, another owner wanted": {managed.File{Path: ownFile, Data: []byte("same\n"), Mode: 0o600, Owner: &contract.Owner{UID: 12345}}, true},
	} {
		l := newLab(t)
		l.write(t, ownFile, "same\n")
		l.want = func(contract.Inputs) managed.Want { return managed.Want{Files: []managed.File{tc.file}} }
		plan, err := l.unit(t).Plan(t.Context(), inputs(""))
		if err != nil || (len(plan.BlockedBy) == 1) != tc.blocked {
			t.Errorf("%s: blocked by %q, %v, want blocked = %t", name, plan.BlockedBy, err, tc.blocked)
		}
		if !tc.blocked {
			if targets := l.changedTargets(t, inputs("")); slices.Contains(targets, "files:"+ownFile) {
				t.Errorf("%s: the preview changes the file: %q", name, targets)
			}
		}
	}
}

func TestAReplacedFileOfTheSystemKeepsItsRights(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	name := filepath.Join(l.root, sharedFile)
	if err := os.Chmod(name, 0o640); err != nil { //nolint:gosec // the mode is what the test is about
		t.Fatal(err)
	}
	l.mustApply(t, inputs(""))
	if info, err := os.Stat(name); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, %v", info, err)
	}
}

// A new file has no attributes. So a file with some is not replaced.
func TestAFileWithAttributesIsNotReplaced(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	name := filepath.Join(l.root, sharedFile)
	if err := unix.Setxattr(name, "user.lab", []byte("mine"), 0); err != nil {
		t.Skipf("no attributes here: %v", err)
	}
	plan, err := l.unit(t).Plan(t.Context(), inputs(""))
	if err != nil || len(plan.BlockedBy) != 1 || !strings.Contains(plan.BlockedBy[0], sharedFile+" has user.lab") {
		t.Errorf("blocked by %q, %v", plan.BlockedBy, err)
	}
	if err := unix.Removexattr(name, "user.lab"); err != nil {
		t.Fatal(err)
	}
	l.mustApply(t, inputs(""))
	if err := unix.Setxattr(name, "user.lab", []byte("mine"), 0); err != nil {
		t.Fatal(err)
	}
	if err := l.undo(t); !errors.Is(err, managed.ErrChangedByOthers) || !strings.Contains(err.Error(), "user.lab") {
		t.Errorf("undo = %v", err)
	}
}

func TestAFileWithAnAccessListIsNotReplaced(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != platform.Darwin {
		t.Skip("chmod +a is a command of macOS")
	}
	l := newLab(t)
	name := filepath.Join(l.root, blockFile)
	if out, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", "everyone allow read", name).CombinedOutput(); err != nil { //nolint:gosec // a file of this test
		t.Skipf("no access lists here: %s", out)
	}
	plan, err := l.unit(t).Plan(t.Context(), inputs(""))
	if err != nil || len(plan.BlockedBy) != 1 || !strings.Contains(plan.BlockedBy[0], blockFile+" has an access list (ACL)") {
		t.Errorf("blocked by %q, %v", plan.BlockedBy, err)
	}
}

// What changes after the preview and before the write stops the run, also when
// the check at the start saw the earlier value.
func TestAChangeDuringTheApplyStopsIt(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	all := l.want
	l.want = func(in contract.Inputs) managed.Want {
		w := all(in)
		w.Work = []managed.Work{{Target: "slow work", Needed: true, Commands: []contract.Command{{Argv: []string{"/usr/bin/slow"}}}}}
		return w
	}
	l.onCommand = func(line string) {
		if line == "/usr/bin/slow" {
			l.settings.values["lab.swap"] = "33"
		}
	}
	if err := l.apply(t, inputs("")); !errors.Is(err, managed.ErrPlanChanged) {
		t.Errorf("apply = %v, want %v", err, managed.ErrPlanChanged)
	}
	if got := l.settings.values["lab.swap"]; got != "33" {
		t.Errorf("setting = %q, want the value of the person", got)
	}
}

func TestSkipChangesNothing(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.want = func(contract.Inputs) managed.Want { return managed.Want{Skip: "not for this machine"} }
	plan, err := l.unit(t).Plan(t.Context(), inputs(""))
	if err != nil || plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped || len(plan.Changes) != 0 {
		t.Errorf("plan = %+v, %v", plan, err)
	}
}

func TestNewRefusesAPartThatIsNotComplete(t *testing.T) {
	t.Parallel()
	want := func(context.Context, contract.Inputs) (managed.Want, error) { return managed.Want{}, nil }
	for name, o := range map[string]managed.Options{
		"no unit":       {Want: want},
		"no Want":       {Unit: contract.UnitSSH},
		"relative path": {Unit: contract.UnitSSH, Want: want, Paths: []string{"etc/x"}},
		"tool by name":  {Unit: contract.UnitSSH, Want: want, Reload: [][]string{{"systemctl"}}},
		"no provider":   {Unit: contract.UnitSSH, Want: want, Keys: []contract.StateKey{"a"}},
	} {
		if _, err := managed.New(o); !errors.Is(err, managed.ErrPart) {
			t.Errorf("%s: %v, want %v", name, err, managed.ErrPart)
		}
	}
}
