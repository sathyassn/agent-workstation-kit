package power_test

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/power"
)

var _ engine.RootRevertUnit = (*power.Unit)(nil)

const testCommit = "test-fleet-commit"

// bench is a made-up Mac with a root engine. No test touches the real Mac.
type bench struct {
	base   string
	root   string
	runner *platformtest.PowerRunner
	table  *platformtest.ProcessTable
	export string
}

func newBench(t *testing.T, state platformtest.PowerState) *bench {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	b := &bench{
		base:   base,
		root:   filepath.Join(base, "root"),
		runner: platformtest.NewPowerRunner(state),
		table:  platformtest.NewProcessTable("boot-power"),
		export: enginetest.SeedPublicBaselineReceipt(t, base),
	}
	if err := os.MkdirAll(b.root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return b
}

// open returns a unit and an engine as one new process would have them.
func (b *bench) open(t *testing.T) (*power.Unit, *engine.Engine, platform.ProcessIdentity) {
	t.Helper()
	u := power.New(power.Options{
		Provider: &darwin.PowerProvider{Runner: b.runner, Timeout: time.Minute},
		Root:     b.root,
	})
	cont := platformtest.NewContainment(b.table)
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		darwintest.CheckJobFile(t, spec)
		res, err := b.runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	})
	self := b.table.Spawn()
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      filepath.Join(b.base, "journal"),
		HostLock:        filepath.Join(b.base, "host.lock"),
		Root:            b.root,
		PublicExportDir: b.export,
		Scope:           contract.ScopeRoot,
		Containment:     cont,
		Inspector:       b.table.Inspector(self),
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderPower: u.Provider()},
	})
	if err != nil {
		t.Fatalf("NewRootEngine: %v", err)
	}
	return u, eng, self
}

func (b *bench) recordExists(t *testing.T) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(b.root, power.DefaultStateDir, power.RecordFilename))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat record: %v", err)
	}
	return err == nil
}

// apply stages in one process and applies in the next, as a person does.
func (b *bench) apply(t *testing.T) error {
	t.Helper()
	u, eng, _ := b.open(t)
	plan, err := eng.StageRootPlan(t.Context(), u, inputs(), testCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	u, eng, _ = b.open(t)
	phrase := engine.ApprovalPhrase(plan.Digest)
	staged, ok, err := eng.FindStagedRootPlanByPhrase(contract.UnitPower, engine.OpApply, phrase)
	if err != nil || !ok {
		t.Fatalf("FindStagedRootPlanByPhrase = (%t, %v)", ok, err)
	}
	// The power commands pass this choice too: the approved plan shows the value.
	return eng.ApplyRootWithDrift(t.Context(), u, staged, phrase, engine.DriftReapply)
}

func (b *bench) stageUndo(t *testing.T) (contract.Plan, error) {
	t.Helper()
	u, eng, _ := b.open(t)
	receipt, ok, err := eng.LatestVerifiedReceipt(contract.UnitPower)
	if err != nil || !ok {
		t.Fatalf("LatestVerifiedReceipt = (%t, %v)", ok, err)
	}
	return eng.StageRootRevert(t.Context(), u, receipt, testCommit)
}

func (b *bench) undo(t *testing.T) error {
	t.Helper()
	plan, err := b.stageUndo(t)
	if err != nil {
		return err
	}
	u, eng, _ := b.open(t)
	return eng.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest))
}

func inputs() contract.Inputs {
	return contract.Inputs{
		Platform:   contract.PlatformFacts{OS: power.OSMacOS, Arch: "arm64", OSVersion: "26"},
		FormFactor: contract.FormFactorFixed,
		Config:     map[contract.ConfigKey]string{power.KeyAlwaysOn: "true"},
	}
}

func deskMac() platformtest.PowerState { return platformtest.PowerState{Sleep: "10", Restart: "0"} }

func values(s platformtest.PowerState) [2]string { return [2]string{s.Sleep, s.Restart} }

func TestPowerApplyVerifyAndUndo(t *testing.T) {
	t.Parallel()
	b := newBench(t, deskMac())
	if err := b.apply(t); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := values(b.runner.State()); got != [2]string{"0", "1"} {
		t.Fatalf("values after apply = %v", got)
	}
	u, _, _ := b.open(t)
	st, err := u.Status(t.Context())
	if err != nil || !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("Status = (%+v, %v)", st, err)
	}
	res, skip, err := u.VerifyCurrent(t.Context(), inputs())
	if err != nil || skip != "" || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("VerifyCurrent = (%+v, %q, %v)", res, skip, err)
	}

	if err := b.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := values(b.runner.State()); got != values(deskMac()) {
		t.Fatalf("values after undo = %v, want the exact earlier ones", got)
	}
	if b.recordExists(t) {
		t.Fatal("the record is still there after undo")
	}
	if _, err := u.PreviewUndo(t.Context()); !errors.Is(err, power.ErrNothingToUndo) {
		t.Fatalf("PreviewUndo after undo = %v, want ErrNothingToUndo", err)
	}

	// A new apply after the undo starts from the restored values.
	if err := b.apply(t); err != nil {
		t.Fatalf("apply after undo: %v", err)
	}
}

func TestPowerSecondRunChangesNothingAndKeepsTheEarlierValues(t *testing.T) {
	t.Parallel()
	b := newBench(t, deskMac())
	if err := b.apply(t); err != nil {
		t.Fatalf("first run: %v", err)
	}
	writes := b.runner.Writes()
	u, _, _ := b.open(t)
	plan, err := u.Plan(t.Context(), inputs())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	for _, ch := range plan.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("second plan changes %+v", ch)
		}
	}
	if err := b.apply(t); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := b.runner.Writes(); !slices.Equal(got, writes) {
		t.Fatalf("the second run wrote %v", got[len(writes):])
	}

	// Somebody changes a value, the kit sets it again, and undo still knows
	// the value from before the first run.
	b.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "30" })
	if err := b.apply(t); err != nil {
		t.Fatalf("third run: %v", err)
	}
	if err := b.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := values(b.runner.State()); got != values(deskMac()) {
		t.Fatalf("values after undo = %v", got)
	}
}

func TestPowerUndoRefusesAfterAChangeBySomebodyElse(t *testing.T) {
	t.Parallel()
	b := newBench(t, deskMac())
	if err := b.apply(t); err != nil {
		t.Fatalf("apply: %v", err)
	}
	plan, err := b.stageUndo(t)
	if err != nil {
		t.Fatalf("StageRootRevert: %v", err)
	}
	b.runner.Change(func(s *platformtest.PowerState) { s.Restart, s.Sleep = "0", "45" })
	writes := b.runner.Writes()

	// The undo was approved before the change: it must stop as well.
	u, eng, _ := b.open(t)
	if err := eng.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, power.ErrChangedByOthers) {
		t.Fatalf("approved undo = %v, want ErrChangedByOthers", err)
	}
	_, err = b.stageUndo(t)
	if !errors.Is(err, power.ErrChangedByOthers) {
		t.Fatalf("new undo = %v, want ErrChangedByOthers", err)
	}
	for _, want := range []string{"is 45", "sudo /usr/bin/pmset -c sleep 0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not contain %q: %v", want, err)
		}
	}
	if got := b.runner.Writes(); !slices.Equal(got, writes) {
		t.Fatalf("a refused undo wrote %v", got[len(writes):])
	}
	if !b.recordExists(t) {
		t.Fatal("a refused undo removed the record")
	}
	st, err := u.Status(t.Context())
	if err != nil || len(st.Drift) != 2 {
		t.Fatalf("Status = (%+v, %v), want both settings named", st, err)
	}
}

func TestPowerApplyStopsWhenTheMacChangedAfterThePreview(t *testing.T) {
	t.Parallel()
	b := newBench(t, deskMac())
	u, eng, _ := b.open(t)
	plan, err := eng.StageRootPlan(t.Context(), u, inputs(), testCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	b.runner.Change(func(s *platformtest.PowerState) { s.Sleep = "20" })
	if err := eng.ApplyRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, power.ErrPlanDrifted) {
		t.Fatalf("ApplyRoot = %v, want ErrPlanDrifted", err)
	}
	if got := b.runner.Writes(); len(got) != 0 || b.recordExists(t) {
		t.Fatalf("a refused run changed the Mac: %v", got)
	}
}

func TestPowerApplyWithoutPermissionLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*platformtest.PowerState){
		"refused": func(s *platformtest.PowerState) { s.Refuse = true },
		"ignored": func(s *platformtest.PowerState) { s.Ignore = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			state := deskMac()
			edit(&state)
			b := newBench(t, state)
			if err := b.apply(t); err == nil {
				t.Fatal("apply passed although pmset changed nothing")
			}
			if got := values(b.runner.State()); got != values(deskMac()) {
				t.Fatalf("values = %v", got)
			}
			if b.recordExists(t) {
				t.Fatal("the failed run left a record of earlier values")
			}
		})
	}
}

func TestPowerPlanReportsUnreadableSettings(t *testing.T) {
	t.Parallel()
	garbled := deskMac()
	garbled.Garbled = true
	b := newBench(t, garbled)
	u, _, _ := b.open(t)
	if _, err := u.Plan(t.Context(), inputs()); !errors.Is(err, darwin.ErrPowerOutput) {
		t.Fatalf("Plan with unexpected text = %v, want ErrPowerOutput", err)
	}
	hanging := deskMac()
	hanging.Hang = true
	b = newBench(t, hanging)
	// This stand-in waits on purpose, so it gets a short limit of its own.
	u = power.New(power.Options{
		Provider: &darwin.PowerProvider{Runner: b.runner, Timeout: 20 * time.Millisecond},
		Root:     b.root,
	})
	if _, err := u.Plan(t.Context(), inputs()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Plan with a hanging pmset = %v, want DeadlineExceeded", err)
	}
}

// The run ends right after the first change. The next start must find the
// earlier values, because they were written down before the change.
func TestPowerInterruptedAfterAChange(t *testing.T) {
	t.Parallel()
	b := newBench(t, deskMac())
	u, eng, self := b.open(t)
	plan, err := eng.StageRootPlan(t.Context(), u, inputs(), testCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	b.runner.Change(func(s *platformtest.PowerState) { s.DieAfter = 1 })
	if err := eng.ApplyRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest)); err == nil {
		t.Fatal("the interrupted run passed")
	}
	if got := b.runner.State().Sleep; got != "0" {
		t.Fatalf("sleep = %s: the test did not stop after the first change", got)
	}
	b.table.Kill(self)
	b.runner.Change(func(s *platformtest.PowerState) { s.DieAfter = 0 })

	next, eng, _ := b.open(t)
	res, err := eng.Resume(t.Context(), nil, engine.ResumeOptions{
		RestoreOnly:     true,
		ResolveRootUnit: func(context.Context, contract.UnitID) (engine.RootUnit, error) { return next, nil },
	})
	if err != nil || res.Action != engine.ResumeRestored {
		t.Fatalf("Resume = (%+v, %v), want restored", res, err)
	}
	if got := values(b.runner.State()); got != values(deskMac()) {
		t.Fatalf("values after the restart = %v, want the earlier ones", got)
	}
	if b.recordExists(t) {
		t.Fatal("the restored run left its record")
	}
	if err := b.apply(t); err != nil {
		t.Fatalf("apply after the restart: %v", err)
	}
}

func TestPowerInterruptedUndoGoesOn(t *testing.T) {
	t.Parallel()
	b := newBench(t, deskMac())
	if err := b.apply(t); err != nil {
		t.Fatalf("apply: %v", err)
	}
	plan, err := b.stageUndo(t)
	if err != nil {
		t.Fatalf("StageRootRevert: %v", err)
	}
	u, eng, self := b.open(t)
	stopAt := len(b.runner.Writes()) + 1
	b.runner.Change(func(s *platformtest.PowerState) { s.DieAfter = stopAt })
	if err := eng.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest)); err == nil {
		t.Fatal("the interrupted undo passed")
	}
	b.table.Kill(self)
	b.runner.Change(func(s *platformtest.PowerState) { s.DieAfter = 0 })

	next, eng, _ := b.open(t)
	res, err := eng.Resume(t.Context(), nil, engine.ResumeOptions{
		ResolveRootUnit: func(context.Context, contract.UnitID) (engine.RootUnit, error) { return next, nil },
	})
	if err != nil || res.Action != engine.ResumeReverted {
		t.Fatalf("Resume = (%+v, %v), want reverted", res, err)
	}
	if got := values(b.runner.State()); got != values(deskMac()) || b.recordExists(t) {
		t.Fatalf("after the resumed undo: values %v, record %t", got, b.recordExists(t))
	}
}

func TestPowerIsSkippedWithAReason(t *testing.T) {
	t.Parallel()
	battery := deskMac()
	battery.Battery = true
	for name, tc := range map[string]struct {
		state platformtest.PowerState
		edit  func(*contract.Inputs)
		want  string
	}{
		"setting off":         {deskMac(), func(in *contract.Inputs) { in.Config[power.KeyAlwaysOn] = "false" }, "always_on_services"},
		"setting missing":     {deskMac(), func(in *contract.Inputs) { delete(in.Config, power.KeyAlwaysOn) }, "always_on_services"},
		"portable":            {deskMac(), func(in *contract.Inputs) { in.FormFactor = contract.FormFactorPortable }, "portable"},
		"battery settings":    {battery, func(*contract.Inputs) {}, "portable"},
		"form factor unknown": {deskMac(), func(in *contract.Inputs) { in.FormFactor = "" }, "not known"},
		"linux":               {deskMac(), func(in *contract.Inputs) { in.Platform.OS = "linux" }, "only for macOS"},
		"no known setting":    {platformtest.PowerState{}, func(*contract.Inputs) {}, "none of the power settings"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBench(t, tc.state)
			u, _, _ := b.open(t)
			in := inputs()
			in.Config = maps.Clone(in.Config)
			tc.edit(&in)
			plan, err := u.Plan(t.Context(), in)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped || len(plan.Changes) != 0 {
				t.Fatalf("plan = %+v, want skipped without changes", plan)
			}
			if len(plan.BlockedBy) != 1 || !strings.Contains(plan.BlockedBy[0], tc.want) {
				t.Fatalf("reason = %v, want %q", plan.BlockedBy, tc.want)
			}
		})
	}
	b := newBench(t, deskMac())
	u, _, _ := b.open(t)
	in := inputs()
	in.Config = map[contract.ConfigKey]string{power.KeyAlwaysOn: "perhaps"}
	if _, err := u.Plan(t.Context(), in); !errors.Is(err, power.ErrInvalidConfig) {
		t.Fatalf("Plan with an invalid setting = %v, want ErrInvalidConfig", err)
	}
}

func TestPowerNamesASettingTheHardwareDoesNotKnow(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.PowerState{Sleep: "10"})
	u, _, _ := b.open(t)
	a, err := u.Assess(t.Context(), inputs())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if len(a.Notes) != 1 || !strings.Contains(a.Notes[0], "start after a power failure") {
		t.Fatalf("notes = %v, want the missing setting by name", a.Notes)
	}
	if err := b.apply(t); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := b.runner.Writes(); !slices.Equal(got, []string{"-c sleep 0"}) {
		t.Fatalf("writes = %v, want only the known setting", got)
	}
	if err := b.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := b.runner.State().Sleep; got != "10" {
		t.Fatalf("sleep after undo = %s", got)
	}
}

func TestPowerRefusesAnInvalidRecord(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"not json":      "{",
		"unknown field": `{"version":1,"values":{"power.ac.sleep":{"earlier":"10","set":"0"}},"extra":1}`,
		"unknown key":   `{"version":1,"values":{"power.other":{"earlier":"10","set":"0"}}}`,
		"bad value":     `{"version":1,"values":{"power.ac.sleep":{"earlier":"soon","set":"0"}}}`,
		"no values":     `{"version":1,"values":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBench(t, deskMac())
			dir := filepath.Join(b.root, power.DefaultStateDir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, power.RecordFilename), []byte(text), 0o600); err != nil {
				t.Fatalf("write record: %v", err)
			}
			u, _, _ := b.open(t)
			if _, err := u.Status(t.Context()); !errors.Is(err, power.ErrRecordInvalid) {
				t.Errorf("Status = %v, want ErrRecordInvalid", err)
			}
			if _, err := u.PreviewUndo(t.Context()); !errors.Is(err, power.ErrRecordInvalid) {
				t.Errorf("PreviewUndo = %v, want ErrRecordInvalid", err)
			}
		})
	}
}
