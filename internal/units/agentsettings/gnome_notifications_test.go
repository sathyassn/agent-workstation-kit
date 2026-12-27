package agentsettings_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func newTestGSettingsUnit(t *testing.T, osName string, st platformtest.GSettingsState, binErr error, euid int) (*agentsettings.GnomeNotificationsUnit, *linux.GSettingsProvider, *platformtest.GSettingsRunner) {
	t.Helper()
	runner := platformtest.NewGSettingsRunner(st)
	prov := &linux.GSettingsProvider{
		Runner:       runner,
		CheckBinary:  func(string) error { return binErr },
		CheckSession: func(context.Context) (bool, string, error) { return true, "", nil },
	}
	u, err := agentsettings.NewGnomeNotifications(agentsettings.GnomeNotificationsOptions{
		OS:       osName,
		Provider: prov,
		Geteuid:  func() int { return euid },
	})
	if err != nil {
		t.Fatalf("NewGnomeNotifications: %v", err)
	}
	return u, prov, runner
}

func TestGnomeNotificationsPassesContractTest(t *testing.T) {
	t.Parallel()

	u, _, _ := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	}, nil, 1000)

	contracttest.TestUnit(t, u)
}

func TestGnomeNotificationsPreviewIsSideEffectFree(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	u, _, runner := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	}, nil, 1000)

	plan, err := u.Preview(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if plan.Outcome != nil {
		t.Fatalf("Preview outcome = %v, want nil (pending apply)", *plan.Outcome)
	}
	if len(plan.Changes) != 2 {
		t.Fatalf("Preview changes = %d, want 2", len(plan.Changes))
	}
	for _, ch := range plan.Changes {
		if ch.Action != contract.ActionSet {
			t.Errorf("change %q action = %q, want %q", ch.Target, ch.Action, contract.ActionSet)
		}
	}

	// Verify preview never called gsettings set and state is unchanged.
	for _, argv := range runner.Calls() {
		if len(argv) >= 2 && argv[1] == "set" {
			t.Fatalf("Preview invoked mutating command: %v", argv)
		}
	}
	st := runner.State()
	if st.ShowInLockScreen != "true" || st.SettingsDaemonEnable != "true" {
		t.Fatalf("Preview mutated state: %+v", st)
	}
}

func TestGnomeNotificationsApplyIdempotentAndVerify(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	u, _, runner := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	}, nil, 1000)

	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if desc.Scope != contract.ScopeUser {
		t.Fatalf("Describe.Scope = %q, want %q", desc.Scope, contract.ScopeUser)
	}

	in := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}}
	plan1, err := u.Preview(ctx, in)
	if err != nil {
		t.Fatalf("first Preview: %v", err)
	}
	tx1 := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
	if err := u.Apply(ctx, tx1, plan1); err != nil {
		t.Fatalf("first Apply: %v", err)
	}

	st := runner.State()
	if st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
		t.Fatalf("state after Apply = %+v, want both false", st)
	}

	res, err := u.Verify(ctx, plan1)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %q, want %q (checks: %+v)", res.Outcome, contract.OutcomeVerified, res.Checks)
	}

	// Second preview + apply must be a clean no-op with zero gsettings set calls.
	plan2, err := u.Preview(ctx, in)
	if err != nil {
		t.Fatalf("second Preview: %v", err)
	}
	for _, ch := range plan2.Changes {
		if ch.Action != contract.ActionNone {
			t.Errorf("repeat Preview change %q action = %q, want %q", ch.Target, ch.Action, contract.ActionNone)
		}
	}
	callsBefore := len(runner.Calls())
	tx2 := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
	if err := u.Apply(ctx, tx2, plan2); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	for _, argv := range runner.Calls()[callsBefore:] {
		if len(argv) >= 2 && argv[1] == "set" {
			t.Fatalf("idempotent repeat Apply invoked mutating command: %v", argv)
		}
	}
	if len(tx2.Changes()) != 0 {
		t.Fatalf("idempotent repeat Apply recorded %d changes, want 0", len(tx2.Changes()))
	}
}

func TestGnomeNotificationsCheckDetectsDrift(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	u, prov, _ := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
		ShowInLockScreen:     "false",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	}, nil, 1000)

	rep, err := u.Check(ctx)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !rep.Applicable {
		t.Fatal("Check.Applicable = false, want true")
	}
	if rep.InSync {
		t.Fatal("Check.InSync = true, want false when one setting drifted")
	}
	if len(rep.Drift) != 1 || !strings.Contains(rep.Drift[0], "gnome-settings-daemon") {
		t.Fatalf("Check.Drift = %v, want single gnome-settings-daemon drift entry", rep.Drift)
	}

	status, err := u.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.Applied || len(status.Drift) != 1 {
		t.Fatalf("Status = %+v, want Applied=false and 1 drift", status)
	}

	// Plan then mutate out-of-band before Apply: Apply must refuse on drift.
	plan, err := u.Preview(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if err := prov.Write(ctx, platform.GSettingsKeyNotificationsShowInLockScreen, contract.State{Value: "true"}); err != nil {
		t.Fatalf("simulate external drift: %v", err)
	}
	desc, _ := u.Describe(ctx)
	tx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
	err = u.Apply(ctx, tx, plan)
	if !errors.Is(err, agentsettings.ErrGnomeNotificationsDrift) || !errors.Is(err, contract.ErrApplyPreflight) {
		t.Fatalf("Apply after drift err = %v, want ErrApplyPreflight + ErrGnomeNotificationsDrift", err)
	}
}

func TestGnomeNotificationsRevertRestoresPriorValues(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		initialLock  string
		initialGSD   string
		wantAfterRev [2]string
	}{
		{
			name:         "both originally true",
			initialLock:  "true",
			initialGSD:   "true",
			wantAfterRev: [2]string{"true", "true"},
		},
		{
			name:         "mixed prior values preserved",
			initialLock:  "false",
			initialGSD:   "true",
			wantAfterRev: [2]string{"false", "true"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			u, _, runner := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
				ShowInLockScreen:     tc.initialLock,
				SettingsDaemonEnable: tc.initialGSD,
				HasBaseSchema:        true,
				HasAppSchema:         true,
			}, nil, 1000)

			desc, err := u.Describe(ctx)
			if err != nil {
				t.Fatalf("Describe: %v", err)
			}
			plan, err := u.Preview(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
			if err != nil {
				t.Fatalf("Preview: %v", err)
			}
			txApply := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
			if err := u.Apply(ctx, txApply, plan); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			st := runner.State()
			if st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
				t.Fatalf("state after Apply = %+v, want both false", st)
			}

			receipt := txApply.Receipt(contract.RunID("run-revert-test"), plan.Digest, contract.OutcomeVerified)
			if err := u.Revert(ctx, txApply, receipt); err != nil {
				t.Fatalf("Revert: %v", err)
			}
			st = runner.State()
			if st.ShowInLockScreen != tc.wantAfterRev[0] || st.SettingsDaemonEnable != tc.wantAfterRev[1] {
				t.Fatalf("state after Revert = %+v, want %v", st, tc.wantAfterRev)
			}

			// Repeat revert is idempotent (no additional set calls).
			callsBefore := len(runner.Calls())
			if err := u.Revert(ctx, txApply, receipt); err != nil {
				t.Fatalf("repeat Revert: %v", err)
			}
			for _, argv := range runner.Calls()[callsBefore:] {
				if len(argv) >= 2 && argv[1] == "set" {
					t.Fatalf("repeat Revert invoked mutating command: %v", argv)
				}
			}
		})
	}
}

func TestGnomeNotificationsHeadlessAndNonLinuxSkip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		osName string
		binErr error
		state  platformtest.GSettingsState
	}{
		{
			name:   "headless linux without gsettings binary",
			osName: "linux",
			binErr: errors.New("not found"),
			state:  platformtest.GSettingsState{HasBaseSchema: false, HasAppSchema: false},
		},
		{
			name:   "headless linux without GNOME notification schemas",
			osName: "linux",
			state:  platformtest.GSettingsState{HasBaseSchema: false, HasAppSchema: false},
		},
		{
			name:   "non-linux darwin host",
			osName: "darwin",
			state:  platformtest.GSettingsState{HasBaseSchema: true, HasAppSchema: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			u, _, runner := newTestGSettingsUnit(t, tc.osName, tc.state, tc.binErr, 1000)

			rep, err := u.Check(ctx)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if rep.Applicable || !rep.InSync || rep.SkipReason == "" {
				t.Fatalf("Check = %+v, want Applicable=false, InSync=true, non-empty SkipReason", rep)
			}

			plan, err := u.Preview(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: tc.osName}})
			if err != nil {
				t.Fatalf("Preview: %v", err)
			}
			if plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped || len(plan.Changes) != 0 {
				t.Fatalf("Preview = %+v, want OutcomeSkipped and 0 changes", plan)
			}

			desc, err := u.Describe(ctx)
			if err != nil || len(desc.OwnedStateKeys) != 0 {
				t.Fatalf("Describe = %q, %v, want no setting: the engine reads each one before a change", desc.OwnedStateKeys, err)
			}
			tx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(16))
			if err := u.Apply(ctx, tx, plan); err != nil {
				t.Fatalf("Apply skipped plan: %v", err)
			}
			for _, argv := range runner.Calls() {
				if len(argv) >= 2 && argv[1] == "set" {
					t.Fatalf("skipped Apply invoked mutating command: %v", argv)
				}
			}

			res, err := u.Verify(ctx, plan)
			if err != nil {
				t.Fatalf("Verify skipped plan: %v", err)
			}
			if res.Outcome != contract.OutcomeSkipped {
				t.Fatalf("Verify outcome = %q, want %q", res.Outcome, contract.OutcomeSkipped)
			}
		})
	}
}

func TestGnomeNotificationsRefusesRoot(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	u, _, _ := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	}, nil, 0)

	plan, err := u.Preview(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Preview as root should still be read-only: %v", err)
	}
	desc, _ := u.Describe(ctx)
	tx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(16))
	if err := u.Apply(ctx, tx, plan); !errors.Is(err, agentsettings.ErrGnomeNotificationsRoot) {
		t.Fatalf("Apply as root err = %v, want ErrGnomeNotificationsRoot", err)
	}
	receipt := contract.Receipt{
		RunID:   contract.RunID("run-root-revert"),
		Unit:    u.ID(),
		Outcome: contract.OutcomeVerified,
		Changes: []contract.AppliedChange{
			{
				Change: contract.Change{
					Target: string(contract.ProviderGSettings) + ":" + string(platform.GSettingsKeyNotificationsShowInLockScreen),
					Action: contract.ActionSet,
				},
			},
		},
	}
	if err := u.Revert(ctx, tx, receipt); !errors.Is(err, agentsettings.ErrGnomeNotificationsRoot) {
		t.Fatalf("Revert as root err = %v, want ErrGnomeNotificationsRoot", err)
	}
}

func TestGnomeNotificationsRevertFallsBackToTrueWithoutBackup(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	u, _, runner := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
		ShowInLockScreen:     "false",
		SettingsDaemonEnable: "false",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	}, nil, 1000)

	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	tx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(16))
	receipt := contract.Receipt{
		RunID:   contract.RunID("run-fallback-revert"),
		Unit:    u.ID(),
		Outcome: contract.OutcomeVerified,
		Changes: []contract.AppliedChange{
			{
				Change: contract.Change{
					Target: string(contract.ProviderGSettings) + ":" + string(platform.GSettingsKeyNotificationsShowInLockScreen),
					Action: contract.ActionSet,
				},
			},
			{
				Change: contract.Change{
					Target: string(contract.ProviderGSettings) + ":" + string(platform.GSettingsKeyNotificationsSettingsDaemonEnable),
					Action: contract.ActionSet,
				},
			},
		},
	}
	if err := u.Revert(ctx, tx, receipt); err != nil {
		t.Fatalf("Revert fallback: %v", err)
	}
	st := runner.State()
	if st.ShowInLockScreen != "true" || st.SettingsDaemonEnable != "true" {
		t.Fatalf("state after fallback Revert = %+v, want both true", st)
	}
}

func TestGnomeNotificationsEngineIntegration(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	u, prov, runner := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	}, nil, 1000)

	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test directory for engine journal
		t.Fatalf("chmod tmp: %v", err)
	}
	table := platformtest.NewProcessTable("boot-1")
	self := table.Spawn()
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(runCtx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, err := runner.Run(runCtx, platform.ExecSpec{
			Argv: spec.Argv,
			Env:  spec.Env,
			Dir:  spec.Dir,
		})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
	})
	eng, err := engine.New(engine.Options{
		JournalDir:      filepath.Join(tmp, "journal"),
		HostLock:        filepath.Join(tmp, "host.lock"),
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, tmp),
		Scope:           contract.ScopeUser,
		Containment:     cont,
		Inspector:       table.Inspector(self),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderGSettings: prov,
		},
		Sink: contracttest.NewFakeSink(64),
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	plan, err := eng.Plan(ctx, u, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}
	st := runner.State()
	if st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
		t.Fatalf("state after engine.Apply = %+v, want both false", st)
	}
	verifyRes, err := u.Verify(ctx, plan)
	if err != nil {
		t.Fatalf("Verify after engine.Apply: %v", err)
	}
	if verifyRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %q, want %q", verifyRes.Outcome, contract.OutcomeVerified)
	}
}

type lockedSecondKeyRunner struct {
	base *platformtest.GSettingsRunner
}

func (r *lockedSecondKeyRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if len(spec.Argv) >= 4 && spec.Argv[1] == "set" &&
		spec.Argv[2] == linux.GSettingsSettingsDaemonSpec &&
		spec.Argv[3] == linux.GSettingsKeyEnable {
		return platform.ExecResult{ExitCode: 1, Stderr: "The key is not writable\n"}, nil
	}
	return r.base.Run(ctx, spec)
}

func TestGnomeNotificationsEngineLockedSecondKeyRecoveryLeavesIdleJournal(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	baseRunner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	})
	runner := &lockedSecondKeyRunner{base: baseRunner}
	prov := &linux.GSettingsProvider{
		Runner:       runner,
		CheckBinary:  func(string) error { return nil },
		CheckSession: func(context.Context) (bool, string, error) { return true, "", nil },
	}
	u, err := agentsettings.NewGnomeNotifications(agentsettings.GnomeNotificationsOptions{
		OS:       "linux",
		Provider: prov,
		Geteuid:  func() int { return 1000 },
	})
	if err != nil {
		t.Fatalf("NewGnomeNotifications: %v", err)
	}

	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test directory for engine journal
		t.Fatalf("chmod tmp: %v", err)
	}
	journalDir := filepath.Join(tmp, "journal")
	table := platformtest.NewProcessTable("boot-1")
	self := table.Spawn()
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(runCtx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, runErr := runner.Run(runCtx, platform.ExecSpec{
			Argv: spec.Argv,
			Env:  spec.Env,
			Dir:  spec.Dir,
		})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, runErr
	})
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        filepath.Join(tmp, "host.lock"),
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, tmp),
		Scope:           contract.ScopeUser,
		Containment:     cont,
		Inspector:       table.Inspector(self),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderGSettings: prov,
		},
		Sink: contracttest.NewFakeSink(64),
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	plan, err := eng.Plan(ctx, u, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	applyErr := eng.Apply(ctx, u, plan)
	if applyErr == nil {
		t.Fatal("engine.Apply succeeded with locked second key, want error")
	}
	if code := engine.ExitCode(applyErr); code == contract.ExitRecoveryBlocks {
		t.Fatalf("engine.Apply left recovery blocked (exit 4): %v", applyErr)
	}

	// Both keys must be restored to their original pair ("true", "true").
	st := baseRunner.State()
	if st.ShowInLockScreen != "true" || st.SettingsDaemonEnable != "true" {
		t.Fatalf("state after failed apply = %+v, want original (true, true)", st)
	}

	// Journal record must be idle (never stuck in restoring).
	recBytes, err := os.ReadFile(filepath.Join(journalDir, "record.json")) //nolint:gosec // test journal record under t.TempDir
	if err != nil {
		t.Fatalf("read journal record: %v", err)
	}
	var rec engine.Record
	if err := json.Unmarshal(recBytes, &rec); err != nil {
		t.Fatalf("decode journal record: %v", err)
	}
	if rec.Status != engine.StatusIdle {
		t.Fatalf("journal record status = %q, want %q", rec.Status, engine.StatusIdle)
	}
}

func TestGnomeNotificationsPolicyLockedSecondKeyRejectedBeforeFirstMutation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	u, prov, runner := newTestGSettingsUnit(t, "linux", platformtest.GSettingsState{
		ShowInLockScreen:         "true",
		SettingsDaemonEnable:     "true",
		HasBaseSchema:            true,
		HasAppSchema:             true,
		LockSettingsDaemonEnable: true,
	}, nil, 1000)

	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test directory for engine journal
		t.Fatalf("chmod tmp: %v", err)
	}
	journalDir := filepath.Join(tmp, "journal")
	table := platformtest.NewProcessTable("boot-1")
	self := table.Spawn()
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(runCtx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, runErr := runner.Run(runCtx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, runErr
	})
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        filepath.Join(tmp, "host.lock"),
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, tmp),
		Scope:           contract.ScopeUser,
		Containment:     cont,
		Inspector:       table.Inspector(self),
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderGSettings: prov},
		Sink:            contracttest.NewFakeSink(64),
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	plan, err := eng.Plan(ctx, u, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	applyErr := eng.Apply(ctx, u, plan)
	if !errors.Is(applyErr, contract.ErrApplyPreflight) || !errors.Is(applyErr, agentsettings.ErrGnomeNotificationsLocked) {
		t.Fatalf("engine.Apply err = %v, want ErrApplyPreflight + ErrGnomeNotificationsLocked", applyErr)
	}
	for _, argv := range runner.Calls() {
		if len(argv) >= 2 && argv[1] == "set" {
			t.Fatalf("preflight writability failure should not invoke set: %v", argv)
		}
	}
	st := runner.State()
	if st.ShowInLockScreen != "true" || st.SettingsDaemonEnable != "true" {
		t.Fatalf("state after preflight refusal = %+v, want original (true, true)", st)
	}
	recBytes, err := os.ReadFile(filepath.Join(journalDir, "record.json")) //nolint:gosec // test journal record under t.TempDir
	if err != nil {
		t.Fatalf("read journal record: %v", err)
	}
	var rec engine.Record
	if err := json.Unmarshal(recBytes, &rec); err != nil {
		t.Fatalf("decode journal record: %v", err)
	}
	if rec.Status != engine.StatusIdle {
		t.Fatalf("journal record status = %q, want %q", rec.Status, engine.StatusIdle)
	}
}

func TestGnomeNotificationsHeadlessWithInstalledSchemasSkipsEngineApply(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		withBus  bool
		staleBus bool
		dconf    bool
		desktop  string
		display  string
	}{
		{name: "installed schemas without user bus", withBus: false},
		{name: "installed schemas with headless user manager and no desktop", withBus: true},
		{name: "stale bus socket with complete GNOME desktop metadata", withBus: true, staleBus: true, dconf: true, desktop: "ubuntu:GNOME", display: ":0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			runRoot, err := os.MkdirTemp("/tmp", "wskit-hl-*")
			if err != nil {
				t.Fatalf("mkdirtemp: %v", err)
			}
			if err := os.Chmod(runRoot, 0o700); err != nil { //nolint:gosec // private test runtime directory
				_ = os.RemoveAll(runRoot)
				t.Fatalf("chmod: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(runRoot) })
			runDir := filepath.Join(runRoot, strconv.Itoa(os.Geteuid()))
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatalf("mkdir runDir: %v", err)
			}

			if tc.dconf {
				dconfDir := filepath.Join(runDir, "dconf")
				if err := os.MkdirAll(dconfDir, 0o700); err != nil {
					t.Fatalf("mkdir dconf: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dconfDir, "user"), []byte{0, 0}, 0o600); err != nil {
					t.Fatalf("write dconf user: %v", err)
				}
			}
			var busAddr string
			if tc.withBus {
				sock := filepath.Join(runDir, "bus")
				ln, lerr := net.Listen("unix", sock)
				if lerr != nil {
					t.Fatalf("listen unix: %v", lerr)
				}
				if tc.staleBus {
					if uln, ok := ln.(*net.UnixListener); ok {
						uln.SetUnlinkOnClose(false)
					}
					if cerr := ln.Close(); cerr != nil {
						t.Fatalf("close stale unix listener: %v", cerr)
					}
				} else {
					t.Cleanup(func() { _ = ln.Close() })
				}
				busAddr = "unix:path=" + sock
			}

			runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
				ShowInLockScreen:     "true",
				SettingsDaemonEnable: "true",
				HasBaseSchema:        true,
				HasAppSchema:         true,
			})
			prov := &linux.GSettingsProvider{
				Runner:      runner,
				CheckBinary: func(string) error { return nil },
				RunUserRoot: runRoot,
				LookupEnv: func(k string) (string, bool) {
					switch k {
					case "HOME":
						return runDir, true
					case "XDG_RUNTIME_DIR":
						return runDir, true
					case "DBUS_SESSION_BUS_ADDRESS":
						return busAddr, busAddr != ""
					case "XDG_CURRENT_DESKTOP":
						return tc.desktop, tc.desktop != ""
					case "DISPLAY":
						return tc.display, tc.display != ""
					default:
						return "", false
					}
				},
			}
			u, err := agentsettings.NewGnomeNotifications(agentsettings.GnomeNotificationsOptions{
				OS:       "linux",
				Provider: prov,
				Geteuid:  func() int { return 1000 },
			})
			if err != nil {
				t.Fatalf("NewGnomeNotifications: %v", err)
			}

			tmp := t.TempDir()
			if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test directory for engine journal
				t.Fatalf("chmod tmp: %v", err)
			}
			journalDir := filepath.Join(tmp, "journal")
			table := platformtest.NewProcessTable("boot-1")
			self := table.Spawn()
			cont := platformtest.NewContainment(table)
			eng, err := engine.New(engine.Options{
				JournalDir:      journalDir,
				HostLock:        filepath.Join(tmp, "host.lock"),
				PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, tmp),
				Scope:           contract.ScopeUser,
				Containment:     cont,
				Inspector:       table.Inspector(self),
				Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderGSettings: prov},
				Sink:            contracttest.NewFakeSink(32),
			})
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}

			plan, err := eng.Plan(ctx, u, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
			if err != nil {
				t.Fatalf("engine.Plan: %v", err)
			}
			if plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped || len(plan.Changes) != 0 {
				t.Fatalf("plan = %+v, want OutcomeSkipped and 0 changes", plan)
			}
			if err := eng.Apply(ctx, u, plan); err != nil {
				t.Fatalf("engine.Apply skipped plan: %v", err)
			}
			if len(runner.Calls()) != 0 {
				t.Fatalf("headless skip should not invoke gsettings, got %v", runner.Calls())
			}
			if _, err := os.Stat(filepath.Join(journalDir, "record.json")); !os.IsNotExist(err) {
				t.Fatalf("skipped apply should not write journal record, stat err = %v", err)
			}
		})
	}

	t.Run("support disappearing after preview is refused", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		sessionUp := true
		runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
			ShowInLockScreen:     "true",
			SettingsDaemonEnable: "true",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		})
		prov := &linux.GSettingsProvider{
			Runner:      runner,
			CheckBinary: func(string) error { return nil },
			CheckSession: func(context.Context) (bool, string, error) {
				if sessionUp {
					return true, "", nil
				}
				return false, "desktop session ended", nil
			},
		}
		u, err := agentsettings.NewGnomeNotifications(agentsettings.GnomeNotificationsOptions{
			OS:       "linux",
			Provider: prov,
			Geteuid:  func() int { return 1000 },
		})
		if err != nil {
			t.Fatalf("NewGnomeNotifications: %v", err)
		}
		plan, err := u.Preview(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		sessionUp = false
		desc, _ := u.Describe(ctx)
		tx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(16))
		err = u.Apply(ctx, tx, plan)
		if !errors.Is(err, contract.ErrApplyPreflight) || !errors.Is(err, agentsettings.ErrGnomeNotificationsDrift) {
			t.Fatalf("Apply after session vanished err = %v, want ErrApplyPreflight + ErrGnomeNotificationsDrift", err)
		}
	})
}
