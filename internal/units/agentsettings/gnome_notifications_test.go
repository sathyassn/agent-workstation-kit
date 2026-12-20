package agentsettings_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func newTestGSettingsUnit(t *testing.T, osName string, st platformtest.GSettingsState, binErr error, euid int) (*agentsettings.GnomeNotificationsUnit, *linux.GSettingsProvider, *platformtest.GSettingsRunner) {
	t.Helper()
	runner := platformtest.NewGSettingsRunner(st)
	prov := &linux.GSettingsProvider{
		Runner:      runner,
		CheckBinary: func(string) error { return binErr },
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

			desc, _ := u.Describe(ctx)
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
		JournalDir:  filepath.Join(tmp, "journal"),
		HostLock:    filepath.Join(tmp, "host.lock"),
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   table.Inspector(self),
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
