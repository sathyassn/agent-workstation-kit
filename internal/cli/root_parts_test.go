package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

const (
	labRecordPath  = "/var/backups/agent-workstation-kit/baseline.json"
	labReceiptPath = "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
)

type labCollector struct{ name string }

func (c labCollector) Collect(context.Context, contract.Inputs) (contract.StateView, error) {
	return contract.StateView{
		Hostname: contract.HostnameView{Static: "lab-host", Pretty: c.name},
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerAPT, Name: "curl", Version: "8.5.0-1", Mark: contract.PackageMarkManual},
		},
	}, nil
}

func (labCollector) AlreadyManaged(context.Context) (bool, []string, error) { return false, nil, nil }

// partsLab is a made-up machine. Every command opens its own engine and unit,
// as separate processes do.
type partsLab struct {
	root, journal string
	name          string
	admin         bool
	opened        atomic.Int64
	parts         RootParts
	// part is the part of the journey.
	part contract.UnitID
	// fresh reports that no administrator part has run here. Nil is never.
	fresh       func() (bool, error)
	opts        Options
	out, stderr bytes.Buffer
	// table holds the processes since the last restart.
	table *platformtest.ProcessTable
	// changes counts the changes of the engine. At cutAt the command ends, as
	// with a power cut. Zero is never.
	changes, cutAt int
	// meanwhile runs once, when a command asks for its own identity. A command
	// that goes on with an open run does so after it checked the approval and
	// before it claims the run.
	meanwhile func()
	// command answers the commands of a part. nil answers all with success.
	command platformtest.RunFunc
	// settings returns as text what neither files nor providers of a part show. nil
	// is nothing.
	settings func() string
	// self is the process of the command that runs now.
	self platform.ProcessIdentity
	// timer is what the safety timer sees of the machine, and guard is the timer
	// for a part that can shut a person out.
	timer *labTimer
	guard guard.Guard
	// system is the one whose dependencies between the parts count, as in
	// runtime.GOOS. Empty is the system that runs the test.
	system string
}

// labInspector is the view that one command has of the processes.
type labInspector struct {
	lab  *partsLab
	self platform.ProcessIdentity
}

func (i labInspector) Self(context.Context) (platform.ProcessIdentity, error) {
	if work := i.lab.meanwhile; work != nil {
		i.lab.meanwhile = nil
		work()
	}
	return i.self, nil
}

func (i labInspector) Alive(ctx context.Context, id platform.ProcessIdentity) (bool, error) {
	return i.lab.table.Inspector(i.self).Alive(ctx, id)
}

// Deliver receives the events of the engine.
func (l *partsLab) Deliver(ev contract.Event) {
	if ev.Kind != contract.EventChange {
		return
	}
	if l.changes++; l.changes == l.cutAt {
		panic(errRecoveryCrash)
	}
}

// restart ends every process of the machine.
func (l *partsLab) restart(boot string) {
	l.changes, l.cutAt = 0, 0
	l.table = platformtest.NewProcessTable(boot)
	l.timer.restart()
}

// cutOff runs a command that ends after this many changes.
func (l *partsLab) cutOff(t *testing.T, changes int, args ...string) {
	t.Helper()
	l.changes, l.cutAt = 0, changes
	defer func() {
		l.restart("after-the-cut")
		if r := recover(); r != errRecoveryCrash { //nolint:errorlint // the exact value this test panics with
			t.Fatalf("wskit %v ended with %v, want the power cut", args, r)
		}
	}()
	l.run(t, args...)
}

func newPartsLab(t *testing.T) *partsLab {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lab := &partsLab{root: filepath.Join(dir, "root"), journal: filepath.Join(dir, "journal"), name: "Lab Host", admin: true}
	publicDir := filepath.Dir(filepath.Join(lab.root, labReceiptPath))
	for _, folder := range []string{publicDir, filepath.Dir(filepath.Join(lab.root, labRecordPath))} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lab.table = platformtest.NewProcessTable("boot")
	lab.timer = &labTimer{lab: lab, now: time.Hour}
	timer := safetytimer.Options{
		Dir: filepath.Join(dir, "timer"), Job: lab.timer, Sessions: lab.timer, Processes: labProcesses{lab},
		Clock: func() (time.Duration, error) { return lab.timer.now, nil }, StopWait: time.Second,
	}
	open := func(_ context.Context, u engine.RootUnit, set func(*engine.Options)) (*engine.Engine, error) {
		if u != nil {
			lab.opened.Add(1)
		}
		if !lab.admin {
			return nil, engine.ErrRootApprovalRequired
		}
		containment := platformtest.NewContainment(lab.table)
		// On a Mac each command of a part is a job of launchd.
		containment.SetRun(darwintest.WithJobFiles(t, lab.command))
		o := engine.Options{
			JournalDir: lab.journal, HostLock: filepath.Join(dir, "host.lock"), Root: lab.root, PublicExportDir: publicDir,
			Scope: contract.ScopeRoot, Inspector: labInspector{lab: lab, self: lab.process()}, Containment: containment,
			LookupEnv: func(string) (string, bool) { return "", false }, Sink: lab, CatalogOS: lab.system,
		}
		if set != nil {
			set(&o)
		}
		if waiting, ok := u.(waitingUnit); ok {
			u = waiting.Unit
		}
		if part, ok := u.(*managed.Unit); ok { // as cmd/wskit does
			o.Providers = map[contract.StateProviderName]contract.StateProvider{}
			for _, p := range part.Providers() {
				o.Providers[p.Name()] = p
			}
			o.Validators = []engine.RestoreValidator{engine.NewValidator(u.ID().String(), part.Settle)}
		}
		return enginetest.NewRootEngine(t, o)
	}
	lab.parts = TimerHost{
		Options: func(context.Context) (safetytimer.Options, error) { return timer, nil },
		OptionsToRead: func(context.Context) (*safetytimer.Options, error) {
			if _, err := os.Lstat(timer.Dir); errors.Is(err, os.ErrNotExist) {
				return nil, nil // as cmd/wskit does
			}
			return &timer, nil
		},
		Open:       open,
		OpenToRead: func(ctx context.Context, u engine.RootUnit) (*engine.Engine, error) { return open(ctx, u, nil) },
		Fresh: func() (bool, error) {
			if lab.fresh == nil {
				return false, nil
			}
			return lab.fresh()
		},
		Parts: func(g guard.Guard) map[contract.UnitID]RootPart {
			lab.guard = g
			return map[contract.UnitID]RootPart{} // the baseline follows below
		},
	}.Connect()
	lab.parts.OS = platform.Linux
	options := lab.parts.BaselineOptions(func() (baseline.Options, error) {
		host, err := baseline.NewOSHost(lab.root)
		if err != nil {
			return baseline.Options{}, err
		}
		return baseline.Options{
			Scope: contract.ScopeRoot, BaselinePath: labRecordPath, PublicReceiptPath: labReceiptPath,
			Collector: labCollector{name: lab.name}, Host: host,
		}, nil
	})
	part := NewBaselinePart(options)
	// The real one looks at the release of the machine that runs the test.
	part.Inputs = baselineInputs(options, func(context.Context, string) (contract.Inputs, error) {
		return contract.Inputs{Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"}}, nil
	})
	lab.parts.Parts[contract.UnitBaseline] = part
	lab.opts = Options{
		Stdout: &lab.out, Stderr: &lab.stderr, Getenv: func(string) string { return "" },
		ResolveRootStep: func(ctx context.Context, sel RootSelection) (*RootStep, error) {
			return lab.parts.ResolveStep(ctx, sel)
		},
		ResolveRootRevertStep: BaselineRevertStep(func(ctx context.Context, sel RootSelection) (*RootRevertStep, error) {
			return lab.parts.RevertResolver(nil)(ctx, sel)
		}),
	}
	return lab
}

// run returns the exit code and everything that a person sees.
func (l *partsLab) run(t *testing.T, args ...string) (contract.ExitCode, string) {
	t.Helper()
	return l.runWith(t, l.opts, args...)
}

func (l *partsLab) runWith(t *testing.T, o Options, args ...string) (contract.ExitCode, string) {
	t.Helper()
	l.out.Reset()
	l.stderr.Reset()
	defer func(outer platform.ProcessIdentity) { l.self = outer }(l.self)
	l.self = l.table.Spawn()
	err := Execute(t.Context(), args, o)
	return ExitCodeFor(err), l.out.String() + l.stderr.String()
}

// process is the program that runs now.
func (l *partsLab) process() platform.ProcessIdentity {
	if !l.self.Valid() {
		return l.table.Spawn()
	}
	return l.self
}

func (l *partsLab) want(t *testing.T, code contract.ExitCode, text string, args ...string) string {
	t.Helper()
	got, shown := l.run(t, args...)
	if got != code || !strings.Contains(shown, text) {
		t.Fatalf("wskit %v = %d %q, want %d with %q", args, got, shown, code, text)
	}
	return shown
}

func (l *partsLab) preview(t *testing.T, args ...string) rootChangeDocument {
	t.Helper()
	code, shown := l.run(t, append(args, "--json")...)
	var doc rootChangeDocument
	if err := json.Unmarshal([]byte(shown), &doc); err != nil || code != contract.ExitDone {
		t.Fatalf("wskit %v = %d %q (%v)", args, code, shown, err)
	}
	return doc
}

func (l *partsLab) assertBaseline(t *testing.T, want bool) {
	t.Helper()
	for _, path := range []string{labRecordPath, labReceiptPath} {
		if _, err := os.Lstat(filepath.Join(l.root, path)); (err == nil) != want {
			t.Fatalf("%s exists = %t, want %t (%v)", path, err == nil, want, err)
		}
	}
}

func TestBaselineFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	const staged = "sudo /opt/agent-workstation-kit/bin/wskit baseline "

	doc := lab.preview(t, "baseline", "apply")
	if !doc.Saved || len(doc.ApprovalPhrase) != 12 || !strings.HasPrefix(string(doc.PlanDigest), doc.ApprovalPhrase) ||
		len(doc.Changes) != 2 || len(doc.CannotUndo) != 0 || doc.ApplyCommand != staged+"apply --apply --approve-plan "+doc.ApprovalPhrase {
		t.Fatalf("preview = %+v", doc)
	}
	lab.assertBaseline(t, false)
	text := lab.want(t, contract.ExitDone, "Approval value: "+doc.ApprovalPhrase, "baseline", "apply")
	for _, part := range []string{"The system was not changed", "1 packages", "Label: pre-kit", labRecordPath, doc.ApplyCommand} {
		if !strings.Contains(text, part) {
			t.Errorf("preview does not show %q:\n%s", part, text)
		}
	}

	lab.want(t, contract.ExitPersonMustAct, "needs --approve-plan", "baseline", "apply", "--apply")
	lab.want(t, contract.ExitPersonMustAct, "Preview it again with: "+staged+"apply", "baseline", "apply", "--apply", "--approve-plan", "000000000000")
	lab.assertBaseline(t, false)
	lab.want(t, contract.ExitDone, "baseline is applied and checked", "baseline", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.assertBaseline(t, true)
	lab.want(t, contract.ExitPersonMustAct, "was applied or undone after this preview", "baseline", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)

	if again := lab.preview(t, "baseline", "apply"); again.Saved || again.ApprovalPhrase != "" || again.ApplyCommand != "" {
		t.Errorf("a preview without a change gives an approval value: %+v", again)
	}
	lab.want(t, contract.ExitDone, "It is never overwritten", "baseline", "apply")

	undo := lab.preview(t, "baseline", "revert")
	if !undo.Saved || undo.ApprovalPhrase == doc.ApprovalPhrase || len(undo.Changes) != 2 ||
		undo.ApplyCommand != staged+"revert --apply --approve-plan "+undo.ApprovalPhrase {
		t.Fatalf("preview of the undo = %+v", undo)
	}
	lab.assertBaseline(t, true)
	lab.want(t, contract.ExitPersonMustAct, "Preview it again with: "+staged+"revert", "baseline", "revert", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.assertBaseline(t, true)
	lab.want(t, contract.ExitDone, "baseline is undone", "baseline", "revert", "--apply", "--approve-plan", undo.ApprovalPhrase)
	lab.assertBaseline(t, false)
	lab.want(t, contract.ExitDone, "nothing to undo", "baseline", "revert")
	lab.want(t, contract.ExitPersonMustAct, "Preview it again with", "baseline", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.assertBaseline(t, false)
}

// A value that was used does nothing a second time. The page of the baseline
// promises status 3 for that, and the reason is there once.
func TestAUsedUndoValueIsRefusedOnce(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	apply := func() {
		t.Helper()
		doc := lab.preview(t, "baseline", "apply")
		lab.want(t, contract.ExitDone, "applied and checked", "baseline", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	}
	apply()
	used := []string{"baseline", "revert", "--apply", "--approve-plan", lab.preview(t, "baseline", "revert").ApprovalPhrase}
	lab.want(t, contract.ExitDone, "baseline is undone", used...)
	refused := func(present bool) {
		t.Helper()
		shown := lab.want(t, contract.ExitPersonMustAct, "Preview it again with: sudo /opt/agent-workstation-kit/bin/wskit baseline revert", used...)
		for _, text := range []string{"root plan inputs or preconditions changed", "nothing was changed"} {
			if strings.Count(shown, text) > 1 {
				t.Errorf("the message says %q more than once: %s", text, shown)
			}
		}
		lab.assertBaseline(t, present)
	}
	refused(false)
	// Applied again since: the value is for the change that is already undone.
	apply()
	refused(true)
}

// The baseline is cut off after its first or its second file, or only its end is
// missing in the journal. Both commands free the journal with an approval.
func TestBaselineApplyThatWasCutOffCanBeClosed(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"apply", "revert"} {
		for files := 1; files <= 3; files++ {
			lab := newPartsLab(t)
			early := lab.preview(t, "baseline", "apply").ApprovalPhrase
			apply := []string{"baseline", "apply", "--apply", "--approve-plan", early}
			finished := files == 3
			if finished {
				lab.want(t, contract.ExitDone, "applied and checked", apply...)
				editRecord(t, lab.journal, `"status": "idle"`, `"status": "applying"`)
				lab.restart("after-the-cut")
			} else {
				lab.cutOff(t, files, apply...)
			}

			shown := lab.want(t, contract.ExitDone, "The apply of baseline was interrupted.", "baseline", verb)
			if strings.Contains(strings.ToLower(shown), "nothing to") || strings.Contains(shown, "It had finished its work") != finished {
				t.Errorf("baseline %s with an open run, finished: %t:\n%s", verb, finished, shown)
			}
			lab.want(t, contract.ExitPersonMustAct, "wskit baseline apply", "baseline", verb, "--apply", "--approve-plan", early)

			// While the run belongs to another part, only that part can close it.
			editRecord(t, lab.journal, `"unit": "baseline"`, `"unit": "power"`)
			for _, args := range [][]string{{"baseline", verb}, {"baseline", verb, "--apply", "--approve-plan", early}} {
				lab.want(t, contract.ExitRecoveryBlocks, "The apply of power was interrupted", args...)
				lab.want(t, contract.ExitRecoveryBlocks, "sudo /opt/agent-workstation-kit/bin/wskit power apply", args...)
			}
			editRecord(t, lab.journal, `"unit": "power"`, `"unit": "baseline"`)

			phrase := lab.preview(t, "baseline", verb).ApprovalPhrase
			lab.want(t, contract.ExitDone, "The interrupted apply of baseline is closed", "baseline", verb, "--apply", "--approve-plan", phrase)
			lab.assertBaseline(t, finished)
			if !finished {
				lab.want(t, contract.ExitDone, "applied and checked", "baseline", "apply", "--apply", "--approve-plan", lab.preview(t, "baseline", "apply").ApprovalPhrase)
			}
			lab.want(t, contract.ExitDone, "baseline is undone", "baseline", "revert", "--apply", "--approve-plan", lab.preview(t, "baseline", "revert").ApprovalPhrase)
			lab.assertBaseline(t, false)
		}
	}
}

// forgetPlacement takes the journal back to the moment in which the file at path was
// on the disk and the run had not recorded that it put it there.
func forgetPlacement(t *testing.T, journal, path string) {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(journal, "*", "*", "after.json"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("lists of changes = %v, %v, want one", logs, err)
	}
	data, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	var list bytes.Buffer
	if err := json.Compact(&list, data); err != nil {
		t.Fatal(err)
	}
	const placed, sum = `,"placed":true`, `,"checksum":"`
	text, _, _ := strings.Cut(list.String(), sum)
	at := strings.Index(text, path)
	if at < 0 || strings.Count(text[at:], placed) != 1 {
		t.Fatalf("the list does not say once that %s was put in place: %s", path, text)
	}
	text = text[:at] + strings.Replace(text[at:], placed, "", 1)
	digest := sha256.Sum256([]byte(text + "}"))
	if err := os.WriteFile(logs[0], []byte(text+sum+hex.EncodeToString(digest[:])+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// After a power cut the files alone can look as if nothing had been started. status
// and verify name the open run and the command, and change nothing.
func TestAnOpenRunIsNamedByTheReadCommands(t *testing.T) {
	t.Parallel()
	for files := 1; files <= 2; files++ {
		lab := newPartsLab(t)
		lab.cutOff(t, files, "baseline", "apply", "--apply", "--approve-plan", lab.preview(t, "baseline", "apply").ApprovalPhrase)
		for _, verb := range []string{"status", "verify"} {
			code, shown := lab.run(t, "baseline", verb)
			if code == contract.ExitDone {
				t.Errorf("baseline %s with an open run = exit 0:\n%s", verb, shown)
			}
			for _, text := range []string{"The apply of baseline was interrupted", "sudo /opt/agent-workstation-kit/bin/wskit baseline apply"} {
				if !strings.Contains(shown, text) {
					t.Errorf("baseline %s does not say %q:\n%s", verb, text, shown)
				}
			}
		}
		// Another account cannot read the journal, and status still answers.
		lab.admin = false
		if _, shown := lab.run(t, "baseline", "status"); strings.Contains(shown, "interrupted") {
			t.Errorf("status without administrator rights = %s", shown)
		}
		lab.admin = true
		lab.want(t, contract.ExitDone, "is closed", "baseline", "apply", "--apply", "--approve-plan", lab.preview(t, "baseline", "apply").ApprovalPhrase)
		lab.want(t, contract.ExitDone, "This machine has no baseline.", "baseline", "status")
	}
}

// While an approved command waits, another terminal finishes the open run and
// starts a new one, which is cut off. The approval is not for that run.
func TestAnApprovalStaysWithItsRun(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"apply", "revert"} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()
			lab := newPartsLab(t)
			approved := func(verb string) []string {
				return []string{"baseline", verb, "--apply", "--approve-plan", lab.preview(t, "baseline", verb).ApprovalPhrase}
			}
			var command []string
			if verb == "apply" { // closes an interrupted apply
				lab.cutOff(t, 1, approved("apply")...)
				command = approved("apply")
			} else { // finishes an interrupted undo
				lab.want(t, contract.ExitDone, "applied and checked", approved("apply")...)
				command = approved("revert")
				lab.cutOff(t, 1, command...)
			}

			journal := filepath.Join(lab.journal, "record.json")
			var open []byte
			lab.meanwhile = func() {
				lab.want(t, contract.ExitDone, "baseline is ", command...)
				lab.cutOff(t, 1, approved("apply")...)
				lab.restart("one-more-boot")
				var err error
				if open, err = os.ReadFile(journal); err != nil { //nolint:gosec // the test's own journal
					t.Fatal(err)
				}
			}
			code, shown := lab.run(t, command...)
			if code != contract.ExitPersonMustAct || !strings.Contains(shown, "The apply of baseline was interrupted") {
				t.Errorf("wskit %v = %d %q, want %d and the way to close the other run", command, code, shown, contract.ExitPersonMustAct)
			}
			now, err := os.ReadFile(journal) //nolint:gosec // the test's own journal
			if err != nil || open == nil || !bytes.Equal(now, open) {
				t.Errorf("the run of the other terminal changed (%v):\n%s\nwant\n%s", err, now, open)
			}
		})
	}
}

func TestSetupUnitUsesTheSamePath(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	// On a portable Mac setup says first that it is not tested there.
	lab.opts.setup = &setupHooks{sel: planner.Selectors{Platform: "ubuntu-26.04"}}
	doc := lab.preview(t, "setup", "--unit", "baseline")
	lab.want(t, contract.ExitDone, "baseline is applied and checked", "setup", "--unit", "baseline", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.assertBaseline(t, true)

	opened := lab.opened.Load()
	lab.want(t, contract.ExitRefused, "", "setup", "--unit", "baseline", "--plan-file", "plan.json")
	if lab.opened.Load() != opened {
		t.Error("the shared path took a command with a plan file")
	}
}

func TestApplyRefusesAChangedMachine(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	doc := lab.preview(t, "baseline", "apply")
	lab.name = "Another Host"
	lab.want(t, contract.ExitRefused, "Preview it again with", "baseline", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.assertBaseline(t, false)

	newer := lab.preview(t, "baseline", "apply")
	lab.name = "Lab Host"
	lab.want(t, contract.ExitPersonMustAct, "there is a newer preview", "baseline", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.assertBaseline(t, false)
	lab.name = "Another Host"
	lab.want(t, contract.ExitDone, "applied and checked", "baseline", "apply", "--apply", "--approve-plan", newer.ApprovalPhrase)
}

func TestPartsNeedAnAdministrator(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	lab.admin = false
	for _, args := range [][]string{
		{"baseline", "apply"},
		{"baseline", "apply", "--apply", "--approve-plan", "000000000000"},
		{"baseline", "revert"},
		{"baseline", "revert", "--apply", "--approve-plan", "000000000000"},
	} {
		lab.want(t, contract.ExitPersonMustAct, "sudo /opt/agent-workstation-kit/bin/wskit baseline "+args[1], args...)
	}
	lab.assertBaseline(t, false)
	if _, err := os.Lstat(lab.journal); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the journal of the administrator was touched: %v", err)
	}
}

func TestPartsThatAreNotOffered(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	lab.parts.Parts[contract.UnitMachineIdentity] = RootPart{New: func() (engine.RootUnit, error) {
		return cliRootUnit{contracttest.NewFileUnit(contract.UnitMachineIdentity, "/etc/example.conf", nil)}, nil
	}}
	const timer, noUndoYet = "safety timer", "wskit cannot undo it yet"
	lab.want(t, contract.ExitRefused, noUndoYet, "firewall", "apply")
	lab.parts.Timer = nil // a machine without one
	for unit, text := range map[string]string{
		"firewall": timer, "ssh": timer, "remote-desktop": timer,
		"accounts": noUndoYet, "packages": noUndoYet, "machine-identity": noUndoYet,
	} {
		for _, args := range [][]string{
			{unit, "apply"},
			{unit, "apply", "--apply", "--approve-plan", "000000000000"},
			{"setup", "--unit", unit},
			{"setup", "--unit", unit, "--apply"},
		} {
			shown := lab.want(t, contract.ExitRefused, text, args...)
			if !strings.Contains(shown, "nothing was changed") {
				t.Errorf("wskit %v does not say that nothing was changed: %s", args, shown)
			}
		}
	}
	if lab.opened.Load() != 0 {
		t.Errorf("a refused part opened the engine %d times", lab.opened.Load())
	}
	// These keep the commands that they have.
	if err := Execute(t.Context(), []string{"indexing", "apply"}, lab.opts); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("wskit indexing apply = %v, want what it did before", err)
	}
}

func TestReadCommandsOfAPart(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	want := func(code contract.ExitCode, text string, verb contract.Verb) {
		t.Helper()
		lab.want(t, code, text, contract.UnitBaseline.String(), verb.String())
	}

	want(contract.ExitDone, "This machine has no baseline.", contract.VerbStatus)
	want(contract.ExitDone, "The plan was not saved.", contract.VerbPlan)
	if _, err := os.Lstat(filepath.Join(lab.journal, "root-plans")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("plan saved a plan: %v", err)
	}
	want(contract.ExitFailed, "is missing", contract.VerbVerify)
	lab.want(t, contract.ExitRefused, "does not accept --apply", "baseline", "status", "--apply")
	want(contract.ExitRefused, "not implemented", contract.VerbExplain)

	doc := lab.preview(t, "baseline", "apply")
	lab.want(t, contract.ExitDone, "", "baseline", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	want(contract.ExitDone, "baseline verified", contract.VerbVerify)
	want(contract.ExitDone, "The baseline was recorded on", contract.VerbStatus)

	lab.admin = false
	want(contract.ExitPersonMustAct, "baseline verify", contract.VerbVerify)
	want(contract.ExitPersonMustAct, "needs an administrator", contract.VerbPlan)
	want(contract.ExitDone, "The baseline was recorded on", contract.VerbStatus)
	lab.admin = true

	if err := os.WriteFile(filepath.Join(lab.root, labReceiptPath), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want(contract.ExitFailed, "journal", contract.VerbVerify)
	want(contract.ExitDriftFound, "DRIFT", contract.VerbStatus)
}

// Before the first change there is no journal to look at. The read commands then
// answer without the engine, because opening it creates the folders of the kit.
func TestReadCommandsOnAFreshMachineCreateNothing(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	for _, folder := range []string{"var", "Library"} {
		if err := os.RemoveAll(filepath.Join(lab.root, folder)); err != nil {
			t.Fatal(err)
		}
	}
	lab.fresh = func() (bool, error) {
		if !lab.admin {
			return false, engine.ErrRootApprovalRequired
		}
		_, err := os.Lstat(lab.journal)
		return errors.Is(err, os.ErrNotExist), nil
	}
	read := func(code contract.ExitCode, text string, verb contract.Verb) {
		t.Helper()
		lab.want(t, code, text, contract.UnitBaseline.String(), verb.String())
	}
	read(contract.ExitDone, "This machine has no baseline.", contract.VerbStatus)
	read(contract.ExitDone, "create "+labRecordPath, contract.VerbPlan)
	read(contract.ExitDone, "To save it and get the approval value, run: sudo", contract.VerbPlan)
	read(contract.ExitFailed, "is missing", contract.VerbVerify)
	if lab.opened.Load() != 0 {
		t.Errorf("the read commands opened the engine %d times", lab.opened.Load())
	}
	lab.admin = false
	read(contract.ExitPersonMustAct, "baseline verify", contract.VerbVerify)
	read(contract.ExitPersonMustAct, "needs an administrator", contract.VerbPlan)
	if _, err := os.Lstat(lab.journal); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the journal folder exists: %v", err)
	}
	if left, err := os.ReadDir(lab.root); err != nil || len(left) != 0 {
		t.Errorf("the read commands left %v, %v", left, err)
	}
}

func TestAPartCanKeepItsOwnReadCommands(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	part := lab.parts.Parts[contract.UnitBaseline]
	part.Verify, part.Status = nil, nil
	lab.parts.Parts[contract.UnitBaseline] = part
	for _, purpose := range []RootPurpose{RootVerify, RootStatus} {
		step, err := lab.parts.ResolveStep(t.Context(), RootSelection{Units: []contract.UnitID{contract.UnitBaseline}, Purpose: purpose})
		if step != nil || err != nil {
			t.Errorf("%s = %+v, %v, want the command of the part", purpose, step, err)
		}
	}
}

func TestRevertResolverPassesOtherUnitsOn(t *testing.T) {
	t.Parallel()
	lab := newPartsLab(t)
	var seen []contract.UnitID
	next := func(_ context.Context, sel RootSelection) (*RootRevertStep, error) {
		seen = append(seen, sel.Units...)
		return nil, nil
	}
	for _, unit := range []contract.UnitID{contract.UnitIndexing, contract.UnitBaseline} {
		sel := RootSelection{Units: []contract.UnitID{unit}, Purpose: RootPreview}
		if _, err := lab.parts.RevertResolver(next)(t.Context(), sel); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 1 || seen[0] != contract.UnitIndexing {
		t.Errorf("passed on %v, want only indexing", seen)
	}
}

func TestRootPartInputsRefusesAnUnreadableConfiguration(t *testing.T) {
	t.Parallel()
	_, err := RootPartInputs(t.Context(), filepath.Join(t.TempDir(), "missing.toml"), contract.UnitBaseline)
	if err == nil {
		t.Fatal("a missing configuration was accepted")
	}
}
