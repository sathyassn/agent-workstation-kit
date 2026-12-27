package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/power"
)

const powerTestPlatform = "macos-26/arm64"

// powerHost is a made-up Mac for the power commands.
type powerHost struct {
	base   string
	root   string
	runner *platformtest.PowerRunner
	reads  map[string]platform.ExecResult
	hooks  PowerHooks
	// open is the root engine. Nil is a process without administrator rights.
	open func(context.Context, engine.RootUnit) (*engine.Engine, error)
	// table holds the processes since the last restart.
	table *platformtest.ProcessTable
	boots int
	// afterCommand runs after each pmset command of the engine.
	afterCommand func()
}

func newPowerHost(t *testing.T, state platformtest.PowerState) *powerHost {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &powerHost{
		base:   base,
		root:   filepath.Join(base, "root"),
		runner: platformtest.NewPowerRunner(state),
		reads: map[string]platform.ExecResult{
			"/usr/bin/fdesetup status":                     {Stdout: "FileVault is On.\n"},
			"/usr/bin/fdesetup list":                       {Stdout: "lab_person,00000000-0000-4000-8000-000000000001\n"},
			"/bin/launchctl print system/com.openssh.sshd": {},
			"/bin/launchctl print-disabled system":         {Stdout: "disabled services = {\n\t\"com.openssh.sshd\" => enabled\n}\n"},
		},
	}
	if err := os.MkdirAll(h.root, 0o700); err != nil {
		t.Fatal(err)
	}
	h.hooks = PowerHooks{
		OS:         platform.Darwin,
		Platform:   powerTestPlatform,
		FormFactor: contract.FormFactorFixed,
		Now:        func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) },
		Unit: power.Options{
			Provider: &darwin.PowerProvider{Runner: h.runner, Timeout: time.Minute},
			Root:     h.root,
			Runner: platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
				res, ok := h.reads[strings.Join(argv, " ")]
				if !ok {
					return platform.ExecResult{}, errors.New("unexpected command")
				}
				return res, nil
			}),
		},
	}
	return h
}

// asAdministrator connects a root engine under the test root. The machine has a
// baseline.
func (h *powerHost) asAdministrator(t *testing.T) {
	t.Helper()
	h.openWith(t, enginetest.SeedPublicBaselineReceipt(t, h.base))
}

func (h *powerHost) openWith(t *testing.T, export string) {
	t.Helper()
	h.table = platformtest.NewProcessTable("boot-cli-power")
	h.open = func(_ context.Context, u engine.RootUnit) (*engine.Engine, error) {
		unit, err := asPower(u)
		if err != nil {
			return nil, err
		}
		cont := platformtest.NewContainment(h.table)
		cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
			darwintest.CheckJobFile(t, spec)
			res, err := h.runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
			if spec.Output != nil && res.Stdout != "" {
				_, _ = spec.Output.Write([]byte(res.Stdout))
			}
			if spec.Stderr != nil && res.Stderr != "" {
				_, _ = spec.Stderr.Write([]byte(res.Stderr))
			}
			if h.afterCommand != nil {
				h.afterCommand()
			}
			return contract.CommandResult{ExitCode: res.ExitCode}, err
		})
		return enginetest.NewRootEngine(t, engine.Options{
			JournalDir: filepath.Join(h.base, "journal"), HostLock: filepath.Join(h.base, "host.lock"),
			Root: h.root, Scope: contract.ScopeRoot, PublicExportDir: export,
			Inspector: h.table.Inspector(h.table.Spawn()), Containment: cont,
			LookupEnv: func(string) (string, bool) { return "", false },
			Providers: map[contract.StateProviderName]contract.StateProvider{contract.ProviderPower: unit.Provider()},
		})
	}
}

// run connects the shared path of the administrator parts, as the program does.
func (h *powerHost) run(t *testing.T, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	hooks := h.hooks
	parts := RootParts{
		OS: platform.Darwin,
		Open: func(ctx context.Context, u engine.RootUnit) (*engine.Engine, error) {
			if h.open == nil {
				return nil, engine.ErrRootApprovalRequired
			}
			return h.open(ctx, u)
		},
		Parts: map[contract.UnitID]RootPart{
			contract.UnitPower: newPowerPart(hooks.Unit, planner.Selectors{Platform: hooks.Platform, FormFactor: hooks.FormFactor}),
		},
	}
	err := Execute(t.Context(), append([]string{"power"}, args...), Options{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut,
		Getenv: func(string) string { return "" }, Version: testVersion, Power: &hooks,
		ResolveRootStep: parts.ResolveStep, ResolveRootRevertStep: parts.RevertResolver(nil),
		OpenRootRun: parts.OpenRun,
	})
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

func (h *powerHost) config(t *testing.T, text string) string {
	t.Helper()
	// Every call gets its own file, so one test can hold several at once.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func approvalPhrase(t *testing.T, r result) string {
	t.Helper()
	var doc rootChangeDocument
	if r.err != nil {
		t.Fatalf("preview: %v (stderr=%s)", r.err, r.stderr)
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("decode preview %s: %v", r.stdout, err)
	}
	if !doc.Saved || len(doc.ApprovalPhrase) != 12 {
		t.Fatalf("the preview was not saved: %s", r.stdout)
	}
	return doc.ApprovalPhrase
}

func assertShows(t *testing.T, r result, wants ...string) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("command failed: %v (stderr=%s)", r.err, r.stderr)
	}
	for _, want := range wants {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("the output does not show %q:\n%s", want, r.stdout)
		}
	}
}

func TestPowerPreviewWithoutAdministrator(t *testing.T) {
	t.Parallel()
	h := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	assertShows(t, h.run(t, "plan"), "10 becomes 0", "0 becomes 1", "Preview only",
		"sudo /opt/agent-workstation-kit/bin/wskit power apply",
		"sudo /usr/bin/pmset -c sleep 0", "sudo /usr/bin/pmset -c sleep 10")
	for _, args := range [][]string{
		{"apply"},
		{"apply", "--apply", "--approve-plan", "000000000000"},
		{"revert"},
		{"revert", "--apply", "--approve-plan", "000000000000"},
	} {
		r := h.run(t, args...)
		if ExitCodeFor(r.err) != contract.ExitPersonMustAct || !strings.Contains(r.stderr, "sudo /opt/agent-workstation-kit/bin/wskit power "+args[0]) {
			t.Fatalf("power %v without an administrator = %v (stderr=%s), want exit %d with the command", args, r.err, r.stderr, contract.ExitPersonMustAct)
		}
	}
	if _, err := os.Lstat(filepath.Join(h.base, "journal")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the journal of the administrator was touched: %v", err)
	}
	if r := h.run(t, "plan", "--apply"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("plan --apply = %v, want a refusal", r.err)
	}
	if got := h.runner.Writes(); len(got) != 0 {
		t.Fatalf("a preview changed the Mac: %v", got)
	}
}

func TestPowerCommandsApplyCheckAndUndo(t *testing.T) {
	t.Parallel()
	h := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	h.asAdministrator(t)

	if r := h.run(t, "verify"); ExitCodeFor(r.err) != contract.ExitFailed {
		t.Fatalf("verify before apply = %v, want exit %d", r.err, contract.ExitFailed)
	}
	assertShows(t, h.run(t, "apply"), "10 becomes 0", "0 becomes 1", "Approval value: ",
		"sudo /usr/bin/pmset -c sleep 0", "sudo /usr/bin/pmset -c sleep 10")
	phrase := approvalPhrase(t, h.run(t, "apply", "--json"))
	if r := h.run(t, "apply", "--apply", "--approve-plan", "000000000000"); ExitCodeFor(r.err) != contract.ExitPersonMustAct {
		t.Fatalf("a wrong phrase = %v, want exit %d", r.err, contract.ExitPersonMustAct)
	}
	if got := h.runner.Writes(); len(got) != 0 {
		t.Fatalf("a wrong phrase changed the Mac: %v", got)
	}
	if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); r.err != nil {
		t.Fatalf("apply: %v (stderr=%s)", r.err, r.stderr)
	}
	if s := h.runner.State(); s.Sleep != "0" || s.Restart != "1" {
		t.Fatalf("state after apply = %+v", s)
	}
	writes := len(h.runner.Writes())
	if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); ExitCodeFor(r.err) != contract.ExitPersonMustAct || len(h.runner.Writes()) != writes {
		t.Fatalf("a used value = %v, want exit %d and no change", r.err, contract.ExitPersonMustAct)
	}
	assertShows(t, h.run(t, "verify"), "verified")
	assertShows(t, h.run(t, "status"), "The kit changed power settings")
	for _, verb := range []string{"plan", "apply"} {
		assertShows(t, h.run(t, verb), "Nothing to change.")
	}

	h.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "45" })
	if r := h.run(t, "status"); ExitCodeFor(r.err) != contract.ExitDriftFound {
		t.Fatalf("status after a change = %v, want exit %d", r.err, contract.ExitDriftFound)
	}
	if r := h.run(t, "revert"); ExitCodeFor(r.err) != contract.ExitRefused || !strings.Contains(r.stderr, "is 45") {
		t.Fatalf("revert after a change = %v (stderr=%s), want a refusal that names the value", r.err, r.stderr)
	}
	// An approved apply sets the changed value again, but only the one that the
	// preview showed. The undo still knows the value from before the first run.
	assertShows(t, h.run(t, "apply"), "45 becomes 0")
	phrase = approvalPhrase(t, h.run(t, "apply", "--json"))
	h.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "30" })
	writes = len(h.runner.Writes())
	if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); r.err == nil || len(h.runner.Writes()) != writes {
		t.Fatalf("an apply after a change since the preview = %v, want a refusal and no change", r.err)
	}
	h.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "45" })
	phrase = approvalPhrase(t, h.run(t, "apply", "--json"))
	if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); r.err != nil || h.runner.State().Sleep != "0" {
		t.Fatalf("second apply: %v (stderr=%s), sleep = %s", r.err, r.stderr, h.runner.State().Sleep)
	}

	assertShows(t, h.run(t, "revert"), "0 becomes 10", "1 becomes 0", "Approval value: ")
	phrase = approvalPhrase(t, h.run(t, "revert", "--json"))
	if r := h.run(t, "revert", "--apply", "--approve-plan", phrase); r.err != nil {
		t.Fatalf("revert: %v (stderr=%s)", r.err, r.stderr)
	}
	if s := h.runner.State(); s.Sleep != "10" || s.Restart != "0" {
		t.Fatalf("state after undo = %+v, want the earlier values", s)
	}
	if r := h.run(t, "revert"); r.err != nil || !strings.Contains(r.stdout, "nothing to undo") {
		t.Fatalf("second revert = %q, %v", r.stdout, r.err)
	}
}

// restart ends every process of the Mac.
func (h *powerHost) restart() {
	h.boots++
	h.table = platformtest.NewProcessTable("boot-cli-power-" + strconv.Itoa(h.boots))
}

// cutOff runs a command of the administrator that ends after this many changes,
// as with a power cut. Then the Mac starts again.
func (h *powerHost) cutOff(t *testing.T, changes int, args ...string) {
	t.Helper()
	before := len(h.runner.Writes())
	h.afterCommand = func() {
		if len(h.runner.Writes()) == before+changes {
			panic(errRecoveryCrash)
		}
	}
	defer func() {
		h.afterCommand = nil
		h.restart()
		if r := recover(); r != errRecoveryCrash { //nolint:errorlint // the exact value this test panics with
			t.Fatalf("power %v ended with %v, want the power cut", args, r)
		}
	}()
	h.run(t, args...)
}

// The same approved undo finishes one that was cut off, and frees the journal.
func TestPowerUndoThatWasCutOffCanRunAgain(t *testing.T) {
	t.Parallel()
	for _, changes := range []int{1, 2} {
		h := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
		h.asAdministrator(t)
		phrase := approvalPhrase(t, h.run(t, "apply", "--json"))
		if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); r.err != nil {
			t.Fatal(r.err)
		}
		phrase = approvalPhrase(t, h.run(t, "revert", "--json"))
		h.cutOff(t, changes, "revert", "--apply", "--approve-plan", phrase)

		finish := "sudo /opt/agent-workstation-kit/bin/wskit power revert --apply --approve-plan " + phrase
		for _, verb := range []string{"revert", "apply"} {
			args := []string{verb}
			if verb == "apply" {
				args = append(args, "--apply", "--approve-plan", approvalPhrase(t, h.run(t, "apply", "--json")))
			}
			writes := len(h.runner.Writes())
			r := h.run(t, args...)
			if ExitCodeFor(r.err) != contract.ExitRecoveryBlocks || !strings.Contains(r.stderr, finish) || len(h.runner.Writes()) != writes {
				t.Fatalf("power %v after the cut = %v (stderr=%s), want exit %d, no change and %q", args, r.err, r.stderr, contract.ExitRecoveryBlocks, finish)
			}
		}

		// Somebody else's value stops it, and the way on stays the same.
		was := h.runner.State().Restart
		h.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "45" })
		r := h.run(t, "revert", "--apply", "--approve-plan", phrase)
		if r.err == nil || !strings.Contains(r.stderr, "is 45") || !strings.Contains(r.stderr, finish) || h.runner.State().Sleep != "45" {
			t.Fatalf("undo over another value = %v (stderr=%s)", r.err, r.stderr)
		}
		h.runner.Change(func(s *platformtest.PowerState) { s.Sleep, s.Restart = "0", was })

		if r := h.run(t, "revert", "--apply", "--approve-plan", phrase); r.err != nil {
			t.Fatalf("the same undo again: %v (stderr=%s)", r.err, r.stderr)
		}
		if s := h.runner.State(); s.Sleep != "10" || s.Restart != "0" {
			t.Fatalf("state after the undo = %+v, want the earlier values", s)
		}
		assertShows(t, h.run(t, "revert"), "nothing to undo")
		// The journal takes changes again.
		phrase = approvalPhrase(t, h.run(t, "apply", "--json"))
		if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); r.err != nil {
			t.Fatalf("apply after the undo: %v (stderr=%s)", r.err, r.stderr)
		}
	}
}

// newCutOffPower is a Mac on which `power apply` was cut off after this many
// changes. approved is the approval value of that apply.
func newCutOffPower(t *testing.T, changes int) (h *powerHost, approved string) {
	t.Helper()
	h = newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	h.asAdministrator(t)
	approved = approvalPhrase(t, h.run(t, "apply", "--json"))
	h.cutOff(t, changes, "apply", "--apply", "--approve-plan", approved)
	return h, approved
}

// closing returns the approval value of verb while an interrupted apply is
// open. The preview must name that apply, and never says that there is nothing
// to do.
func (h *powerHost) closing(t *testing.T, verb string, wants ...string) string {
	t.Helper()
	r := h.run(t, verb)
	assertShows(t, r, append(wants, "The apply of power was interrupted.", "record.json", "wskit power "+verb+"\n")...)
	if text := strings.ToLower(r.stdout); strings.Contains(text, "nothing to") {
		t.Errorf("power %s says that there is nothing to do:\n%s", verb, r.stdout)
	}
	return approvalPhrase(t, h.run(t, verb, "--json"))
}

func (h *powerHost) assertAsBefore(t *testing.T) {
	t.Helper()
	if s := h.runner.State(); s.Sleep != "10" || s.Restart != "0" {
		t.Fatalf("state = %+v, want the earlier values", s)
	}
	if _, err := os.Lstat(filepath.Join(h.root, power.New(h.hooks.Unit).RecordPath())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file with the earlier values is still there: %v", err)
	}
}

// On macOS 26.5.2 the status after kill -9 was "The kit changed power settings on
// this Mac." with exit code 0, although the open run kept every other part out.
func TestPowerStatusNamesAnApplyThatWasCutOff(t *testing.T) {
	t.Parallel()
	for changes := range 3 {
		h, _ := newCutOffPower(t, changes)
		const next = "The apply of power was interrupted and keeps out every change of a part for administrators. " +
			"To go on, start with the preview: sudo /opt/agent-workstation-kit/bin/wskit power apply"
		r := h.run(t, "status")
		if ExitCodeFor(r.err) != contract.ExitDriftFound || !strings.HasPrefix(r.stdout, "A change of an administrator part is not closed.\n") || !strings.Contains(r.stdout, next) {
			t.Errorf("status after %d changes = %v\n%s", changes, r.err, r.stdout)
		}
		r = h.run(t, "verify")
		if ExitCodeFor(r.err) != contract.ExitFailed || !strings.Contains(r.stdout, next) {
			t.Errorf("verify after %d changes = %v\n%s", changes, r.err, r.stdout)
		}
		phrase := h.closing(t, "apply")
		assertShows(t, h.run(t, "apply", "--apply", "--approve-plan", phrase), "is closed")
		assertShows(t, h.run(t, "status"), "The kit has not changed a power setting on this Mac.")
	}
}

// A power cut before the first change, between two changes, and after the last
// change but before the result. Both commands of the part free the journal, and
// only with the value of a preview that names the interruption.
func TestPowerApplyThatWasCutOffIsPutBackWithApproval(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"apply", "revert"} {
		for changes := range 3 {
			t.Run(verb+" after "+strconv.Itoa(changes)+" changes", func(t *testing.T) {
				t.Parallel()
				h, early := newCutOffPower(t, changes)
				was := h.runner.State()
				phrase := h.closing(t, verb, "This command only puts back", "earlier-values.json")
				for _, wrong := range []string{early, "000000000000"} {
					r := h.run(t, verb, "--apply", "--approve-plan", wrong)
					if ExitCodeFor(r.err) != contract.ExitPersonMustAct || !strings.Contains(r.stderr, "wskit power apply") || h.runner.State() != was {
						t.Fatalf("value %s = %v (stderr=%s), want exit %d and no change", wrong, r.err, r.stderr, contract.ExitPersonMustAct)
					}
				}
				assertShows(t, h.run(t, verb, "--apply", "--approve-plan", phrase), "The interrupted apply of power is closed", "wskit power "+verb)
				h.assertAsBefore(t)
				if r := h.run(t, verb, "--apply", "--approve-plan", phrase); ExitCodeFor(r.err) != contract.ExitPersonMustAct {
					t.Fatalf("the same value once more = %v, want exit %d", r.err, contract.ExitPersonMustAct)
				}
				// The parts are free again, for a change and for its undo.
				for _, next := range []string{"apply", "revert"} {
					phrase = approvalPhrase(t, h.run(t, next, "--json"))
					if r := h.run(t, next, "--apply", "--approve-plan", phrase); r.err != nil {
						t.Fatalf("%s after that: %v (stderr=%s)", next, r.err, r.stderr)
					}
				}
				h.assertAsBefore(t)
			})
		}
	}
}

// The run had written its result, and only its end is missing.
func TestPowerApplyThatHadFinishedIsOnlyClosed(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"apply", "revert"} {
		h := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
		h.asAdministrator(t)
		if r := h.run(t, "apply", "--apply", "--approve-plan", approvalPhrase(t, h.run(t, "apply", "--json"))); r.err != nil {
			t.Fatal(r.err)
		}
		editRecord(t, filepath.Join(h.base, "journal"), `"status": "idle"`, `"status": "applying"`)
		h.restart()
		phrase := h.closing(t, verb, "It had finished its work")
		writes := len(h.runner.Writes())
		if r := h.run(t, verb, "--apply", "--approve-plan", phrase); r.err != nil || len(h.runner.Writes()) != writes {
			t.Fatalf("close = %v (stderr=%s), want no change of the Mac", r.err, r.stderr)
		}
		assertShows(t, h.run(t, "revert"), "0 becomes 10", "1 becomes 0")
	}
}

// editRecord changes one text in the main record of a journal.
func editRecord(t *testing.T, journal, before, after string) {
	t.Helper()
	const name = "record.json"
	root, err := os.OpenRoot(journal)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(name)
	if err != nil || strings.Count(string(data), before) != 1 {
		t.Fatalf("record without one %s: %v\n%s", before, err, data)
	}
	if err := root.WriteFile(name, []byte(strings.Replace(string(data), before, after, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A value of somebody else is never replaced. The message names it, and after
// the command that it shows, the same approval goes on.
func TestPowerPutBackLeavesAValueOfSomebodyElse(t *testing.T) {
	t.Parallel()
	h, _ := newCutOffPower(t, 2)
	phrase := h.closing(t, "apply")
	h.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "45" })
	was := h.runner.State()
	r := h.run(t, "apply", "--apply", "--approve-plan", phrase)
	if ExitCodeFor(r.err) != contract.ExitRecoveryBlocks || h.runner.State() != was {
		t.Fatalf("put-back over another value = %v, state %+v, want exit %d and no change", r.err, h.runner.State(), contract.ExitRecoveryBlocks)
	}
	says(t, r.stderr, "is 45 and was 10 before the kit", "sudo /usr/bin/pmset -c sleep 10", "wskit power apply")
	h.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "10" })
	if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); r.err != nil {
		t.Fatalf("after the command by hand: %v (stderr=%s)", r.err, r.stderr)
	}
	h.assertAsBefore(t)
}

// The put-back itself can be cut off, and then the same command works again.
func TestPowerPutBackThatWasCutOffCanRunAgain(t *testing.T) {
	t.Parallel()
	for changes := range 3 {
		h, _ := newCutOffPower(t, 2)
		phrase := h.closing(t, "apply")
		h.cutOff(t, changes, "apply", "--apply", "--approve-plan", phrase)
		if again := h.closing(t, "apply"); again != phrase {
			t.Fatalf("approval value after %d changes = %s, want %s", changes, again, phrase)
		}
		if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); r.err != nil {
			t.Fatalf("the same command after %d changes: %v (stderr=%s)", changes, r.err, r.stderr)
		}
		h.assertAsBefore(t)
	}
}

func TestPowerApplyNeedsTheBaselineAndTheSameMac(t *testing.T) {
	t.Parallel()
	h := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	empty := filepath.Join(h.base, "no-baseline")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	h.asAdministrator(t)
	phrase := approvalPhrase(t, h.run(t, "apply", "--json"))
	h.openWith(t, empty)
	for _, args := range [][]string{{"apply"}, {"apply", "--apply", "--approve-plan", phrase}} {
		if r := h.run(t, args...); ExitCodeFor(r.err) != contract.ExitRefused || !errors.Is(r.err, engine.ErrBaselineRequired) {
			t.Fatalf("%v without a baseline = %v, want a refusal", args, r.err)
		}
	}

	h.asAdministrator(t)
	h.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "20" })
	if r := h.run(t, "apply", "--apply", "--approve-plan", phrase); ExitCodeFor(r.err) != contract.ExitRefused || !strings.Contains(r.stderr, "Preview it again with") {
		t.Fatalf("apply after a change = %v (stderr=%s), want a refusal", r.err, r.stderr)
	}
	if got := h.runner.Writes(); len(got) != 0 {
		t.Fatalf("a refused apply changed the Mac: %v", got)
	}
}

// The text of a preview shows the values that are in its plan, also when somebody
// changes one right after the plan was made.
func TestPowerPreviewShowsTheValuesOfItsPlan(t *testing.T) {
	t.Parallel()
	h := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	h.asAdministrator(t)
	part := newPowerPart(h.hooks.Unit, planner.Selectors{Platform: h.hooks.Platform, FormFactor: h.hooks.FormFactor})
	u, err := part.New()
	if err != nil {
		t.Fatal(err)
	}
	in, err := part.Inputs(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := u.Plan(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	want, err := part.Notes(t.Context(), u, in, p)
	if err != nil || len(want) == 0 {
		t.Fatalf("notes = %q, %v", want, err)
	}
	h.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "20" })
	if got, err := part.Notes(t.Context(), u, in, p); err != nil || !slices.Equal(got, want) {
		t.Errorf("after a change by somebody else the text is %q, %v, want %q", got, err, want)
	}
	p.ID = "another"
	if got, err := part.Notes(t.Context(), u, in, p); err == nil {
		t.Errorf("the text of a plan that was not made here = %q", got)
	}
}

func TestPowerApplyNamesWhyItIsLeftOut(t *testing.T) {
	t.Parallel()
	portable := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	portable.hooks.FormFactor = contract.FormFactorPortable
	off := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	path := off.config(t, "always_on_services = false\n")
	for reason, tc := range map[string]struct {
		host *powerHost
		args []string
	}{
		"portable":           {portable, []string{"apply"}},
		"always_on_services": {off, []string{"apply", "--config", path}},
	} {
		tc.host.asAdministrator(t)
		if r := tc.host.run(t, tc.args...); ExitCodeFor(r.err) != contract.ExitRefused || !strings.Contains(r.stderr, reason) {
			t.Errorf("power %v = %v (stderr=%s), want a refusal that names %q", tc.args, r.err, r.stderr, reason)
		}
	}
	// The planner does not know about a battery; the unit sees it.
	battery := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0", Battery: true})
	battery.asAdministrator(t)
	r := battery.run(t, "apply")
	assertShows(t, r, "Not on this machine: this Mac is portable")
	if strings.Contains(r.stdout, "Approval value") {
		t.Errorf("a blocked plan has an approval value:\n%s", r.stdout)
	}
}

func TestPowerCommandsSkipWithAReason(t *testing.T) {
	t.Parallel()
	portable := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	portable.hooks.FormFactor = contract.FormFactorPortable
	if r := portable.run(t, "plan"); r.err != nil || !strings.Contains(r.stdout, "portable") {
		t.Fatalf("plan on a portable Mac = %q, %v", r.stdout, r.err)
	}
	off := newPowerHost(t, platformtest.PowerState{Sleep: "10", Restart: "0"})
	path := off.config(t, "always_on_services = false\n")
	for _, verb := range []string{"plan", "verify"} {
		if r := off.run(t, verb, "--config", path); r.err != nil || !strings.Contains(r.stdout, "always_on_services") {
			t.Fatalf("%s with the setting off = %q, %v", verb, r.stdout, r.err)
		}
	}
}

func TestPowerComebackCommand(t *testing.T) {
	t.Parallel()
	const people = "[accounts]\nagent = \"lab_agent\"\npeople = [\"lab_person\"]\n"
	h := newPowerHost(t, platformtest.PowerState{Sleep: "0", Restart: "1"})

	confirmed := h.config(t, people+"[power]\ncold_start_confirmed = \"2026-12-01\"\n")
	r := h.run(t, "comeback", "--config", confirmed)
	if r.err != nil || !strings.Contains(r.stdout, power.PersonMustText) {
		t.Fatalf("comeback = %v\n%s%s", r.err, r.stdout, r.stderr)
	}
	if strings.Contains(r.stdout, "lab_person") || strings.Contains(r.stdout, "lab_agent") {
		t.Fatalf("the output names an account:\n%s", r.stdout)
	}

	// Without the date the answer is open, and only a person can close it.
	open := h.config(t, people)
	r = h.run(t, "comeback", "--config", open, "--json")
	if ExitCodeFor(r.err) != contract.ExitPersonMustAct {
		t.Fatalf("comeback without a date = %v, want exit %d", r.err, contract.ExitPersonMustAct)
	}
	var doc struct {
		Facts []power.Fact `json:"facts"`
		Must  string       `json:"person_must"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || len(doc.Facts) != 5 || doc.Must == "" {
		t.Fatalf("JSON report = %s (%v)", r.stdout, err)
	}

	h.runner.Change(func(s *platformtest.PowerState) { s.Restart = "0" })
	if r := h.run(t, "comeback", "--config", confirmed); ExitCodeFor(r.err) != contract.ExitFailed || !strings.Contains(r.stdout, "NO  Does the Mac start by itself") {
		t.Fatalf("comeback with the setting off = %v, want exit %d\n%s", r.err, contract.ExitFailed, r.stdout)
	}
	bad := h.config(t, "[power]\ncold_start_confirmed = \"yes\"\n")
	if r := h.run(t, "comeback", "--config", bad); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("comeback with an invalid date = %v, want exit %d", r.err, contract.ExitRefused)
	}
	h.hooks.OS = platform.Linux
	if r := h.run(t, "comeback"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("comeback on Linux = %v, want a refusal", r.err)
	}
	if got := h.runner.Writes(); len(got) != 0 {
		t.Fatalf("the check changed the Mac: %v", got)
	}
}

func TestPowerExplainNamesItsSources(t *testing.T) {
	t.Parallel()
	r := execute(t, "power", "explain", "--json")
	if r.err != nil {
		t.Fatalf("power explain: %v", r.err)
	}
	validateJSON(t, compileSchema(t, "explain"), []byte(r.stdout))
	if !strings.Contains(r.stdout, "change-energy-settings") {
		t.Fatalf("no source for the energy settings: %s", r.stdout)
	}
}
