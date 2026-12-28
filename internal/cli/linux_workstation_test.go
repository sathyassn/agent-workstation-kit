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
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
)

func executeWithOpts(t *testing.T, opts Options, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	opts.Stdin = strings.NewReader("")
	opts.Stdout = &out
	opts.Stderr = &errOut
	if opts.Getenv == nil {
		opts.Getenv = func(string) string { return "" }
	}
	if opts.Version == "" {
		opts.Version = testVersion
	}
	err := Execute(context.Background(), args, opts)
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

func TestDoctorAndAgentSettingsCLIAreWired(t *testing.T) {
	t.Parallel()

	t.Run("wskit doctor two-report alarm plain and json", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		reports := []string{"_usr_bin_alpha.1000.crash", "_usr_bin_beta.1000.crash"}
		for _, name := range reports {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("ProblemType: Crash\n"), 0o600); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}

		opts := doctorLab(t, "linux")
		opts.CrashCheck.Dir = dir
		plain := executeWithOpts(t, opts, contract.VerbDoctor.String())
		if ExitCodeFor(plain.err) != contract.ExitFailed {
			t.Fatalf("wskit doctor alarm exit = %d, want 1 (err=%v)", ExitCodeFor(plain.err), plain.err)
		}
		if plain.stderr != "" {
			t.Fatalf("wskit doctor alarm wrote unexpected stderr: %q", plain.stderr)
		}
		if !strings.Contains(plain.stdout, "PROBLEM  doctor.var_crash\n  ALARM:") {
			t.Fatalf("wskit doctor alarm stdout = %q, want the alarm", plain.stdout)
		}
		for _, name := range reports {
			if !strings.Contains(plain.stdout, strconv.Quote(name)) {
				t.Errorf("wskit doctor alarm stdout %q missing quoted %s", plain.stdout, strconv.Quote(name))
			}
		}

		asJSON := executeWithOpts(t, opts, contract.VerbDoctor.String(), "--json")
		if ExitCodeFor(asJSON.err) != contract.ExitFailed {
			t.Fatalf("wskit doctor --json alarm exit = %d, want 1 (err=%v)", ExitCodeFor(asJSON.err), asJSON.err)
		}
		if asJSON.stderr != "" {
			t.Fatalf("wskit doctor --json stderr = %q, want empty", asJSON.stderr)
		}
		var parsed doctorDocument
		if err := json.Unmarshal([]byte(asJSON.stdout), &parsed); err != nil {
			t.Fatalf("decode doctor JSON %q: %v", asJSON.stdout, err)
		}
		if parsed.SchemaVersion != 3 || parsed.Outcome != doctor.HealthProblem || len(parsed.Checks) != 2 ||
			parsed.Checks[1].Name != doctor.CheckCrashReportsName || parsed.Checks[1].State != doctor.CheckFails {
			t.Fatalf("doctor JSON = %s, want schema_version=3 and a failed check", asJSON.stdout)
		}

		// Unit verb `wskit doctor verify` uses the same check.
		verify := executeWithOpts(t, opts, contract.VerbDoctor.String(), contract.VerbVerify.String())
		if ExitCodeFor(verify.err) != contract.ExitFailed || !strings.Contains(verify.stdout, "ALARM:") {
			t.Fatalf("wskit doctor verify = err:%v stdout:%q, want exit 1 with ALARM", verify.err, verify.stdout)
		}
	})

	t.Run("wskit doctor names its scope and never reports a skipped check as healthy", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, os, label string
			state           doctor.CheckState
		}{
			{"check ran", "linux", "OK", doctor.CheckOK},
			{"check skipped", "darwin", "NOT CHECKED", doctor.CheckSkipped},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				opts := doctorLab(t, tc.os)
				for _, args := range [][]string{
					{contract.VerbDoctor.String()},
					{contract.VerbDoctor.String(), contract.VerbVerify.String()},
				} {
					plain := executeWithOpts(t, opts, args...)
					if plain.err != nil {
						t.Fatalf("%v = %v, want exit 0", args, plain.err)
					}
					for _, want := range []string{tc.label + "  doctor.var_crash:", "This checks the parts of the kit.", "scripts/validate-host.sh AGENT_ACCOUNT"} {
						if !strings.Contains(plain.stdout, want) {
							t.Errorf("%v stdout = %q, want %q", args, plain.stdout, want)
						}
					}
					asJSON := executeWithOpts(t, opts, append(args, "--json")...)
					if asJSON.err != nil {
						t.Fatalf("%v --json = %v, want exit 0", args, asJSON.err)
					}
					var doc doctorDocument
					if err := json.Unmarshal([]byte(asJSON.stdout), &doc); err != nil {
						t.Fatalf("%v JSON = %s: %v", args, asJSON.stdout, err)
					}
					if len(doc.Checks) != 2 || doc.Checks[1].State != tc.state || doc.HostAudit != doctorHostAudit {
						t.Errorf("%v JSON = %s, want the check as %s", args, asJSON.stdout, tc.state)
					}
				}
			})
		}
	})

	t.Run("wskit doctor refuses --apply", func(t *testing.T) {
		t.Parallel()
		for _, more := range []string{"--apply", "apply", "revert"} {
			r := executeWithOpts(t, doctorLab(t, "linux"), contract.VerbDoctor.String(), more)
			if ExitCodeFor(r.err) != contract.ExitRefused || errors.Is(r.err, ErrNotImplemented) {
				t.Errorf("wskit doctor %s exit = %d, want 2 (err=%v)", more, ExitCodeFor(r.err), r.err)
			}
		}
	})

	t.Run("wskit agent-settings plan is not a stub and skips headless", func(t *testing.T) {
		t.Parallel()
		r := execute(t, contract.UnitAgentSettings.String(), contract.VerbPlan.String())
		if errors.Is(r.err, ErrNotImplemented) {
			t.Fatalf("wskit agent-settings plan returned ErrNotImplemented: %v", r.err)
		}
		if r.err != nil {
			t.Fatalf("wskit agent-settings plan failed: err=%v stderr=%q", r.err, r.stderr)
		}
		if !strings.Contains(r.stdout, "Outcome skipped") {
			t.Fatalf("headless agent-settings plan stdout = %q, want Outcome skipped", r.stdout)
		}
	})
}

func TestAgentSettingsCLILifecycle(t *testing.T) {
	t.Parallel()

	runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
		ShowInLockScreen:     "true",
		SettingsDaemonEnable: "true",
		HasBaseSchema:        true,
		HasAppSchema:         true,
	})
	prov := &linux.GSettingsProvider{
		Runner:       runner,
		CheckBinary:  func(string) error { return nil },
		CheckSession: func(context.Context) (bool, string, error) { return true, "", nil },
	}

	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test directory for engine journal
		t.Fatalf("chmod tmp: %v", err)
	}
	stateHome := filepath.Join(tmp, "state")
	if err := os.MkdirAll(stateHome, 0o700); err != nil {
		t.Fatalf("mkdir stateHome: %v", err)
	}

	journalDir := filepath.Join(stateHome, "agent-workstation-kit", "journal", "agent-settings")
	makeEngine := func(p agentsettings.NotificationProvider) (*engine.Engine, error) {
		table := platformtest.NewProcessTable("boot-1")
		self := table.Spawn()
		cont := platformtest.NewContainment(table)
		cont.SetRun(func(runCtx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
			res, err := runner.Run(runCtx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
			if spec.Output != nil && res.Stdout != "" {
				_, _ = spec.Output.Write([]byte(res.Stdout))
			}
			if spec.Stderr != nil && res.Stderr != "" {
				_, _ = spec.Stderr.Write([]byte(res.Stderr))
			}
			return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
		})
		// No public receipt and no account baseline: the account is fresh, as
		// on a first production run.
		return engine.New(engine.Options{
			JournalDir:  journalDir,
			HostLock:    filepath.Join(stateHome, "agent-workstation-kit", "host.lock"),
			Scope:       contract.ScopeUser,
			Containment: cont,
			Inspector:   table.Inspector(self),
			Providers:   map[contract.StateProviderName]contract.StateProvider{contract.ProviderGSettings: p},
			Sink:        contracttest.NewFakeSink(64),
		})
	}

	opts := Options{
		Getenv: func(k string) string {
			switch k {
			case "XDG_STATE_HOME":
				return stateHome
			case homeEnv:
				return tmp // the home of the account
			}
			return ""
		},
		accountHome:           tmp,
		AgentSettingsOS:       "linux",
		AgentSettingsProvider: prov,
		AgentSettingsGeteuid:  func() int { return 1000 },
		AgentSettingsEngine:   makeEngine,
	}

	// 1. Plan --json matches plan.schema.json and makes zero mutations.
	planSchema := compileSchema(t, "plan")
	planRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbPlan.String(), "--json")
	if planRes.err != nil {
		t.Fatalf("agent-settings plan --json: err=%v stderr=%q", planRes.err, planRes.stderr)
	}
	validateJSON(t, planSchema, []byte(planRes.stdout))
	for _, argv := range runner.Calls() {
		if len(argv) >= 2 && argv[1] == "set" {
			t.Fatalf("agent-settings plan called set: %v", argv)
		}
	}

	// 2. Apply without --apply previews only (no mutation).
	prevRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String())
	if prevRes.err != nil || !strings.Contains(prevRes.stdout, "Preview only") {
		t.Fatalf("agent-settings apply without --apply: err=%v stdout=%q", prevRes.err, prevRes.stdout)
	}
	if st := runner.State(); st.ShowInLockScreen != "true" || st.SettingsDaemonEnable != "true" {
		t.Fatalf("apply without --apply mutated state: %+v", st)
	}

	// 3. Verify before apply reports drift (exit 6).
	verifyBefore := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbVerify.String())
	if ExitCodeFor(verifyBefore.err) != contract.ExitDriftFound {
		t.Fatalf("verify before apply exit = %d, want 6 (err=%v)", ExitCodeFor(verifyBefore.err), verifyBefore.err)
	}

	// 4. Root apply is refused (exit 2).
	rootOpts := opts
	rootOpts.AgentSettingsGeteuid = func() int { return 0 }
	rootApply := executeWithOpts(t, rootOpts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply")
	if ExitCodeFor(rootApply.err) != contract.ExitRefused {
		t.Fatalf("root agent-settings apply --apply exit = %d, want 2 (err=%v)", ExitCodeFor(rootApply.err), rootApply.err)
	}

	// 5. Non-root apply --apply mutates both keys cleanly.
	applyRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply")
	if applyRes.err != nil {
		t.Fatalf("agent-settings apply --apply: err=%v stderr=%q", applyRes.err, applyRes.stderr)
	}
	if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
		t.Fatalf("state after apply --apply = %+v, want both false", st)
	}
	// The first apply recorded the account-local baseline the gate needs.
	acct, err := engine.ReadBaselineRecord(filepath.Join(journalDir, engine.BaselineRecordFile))
	if err != nil || acct.Label != contract.BaselineLabelPreKit || acct.Scope != contract.ScopeUser {
		t.Fatalf("account baseline after first apply = %+v, %v; want a pre-kit user record", acct, err)
	}

	// 6. Verify after apply passes (exit 0).
	verifyAfter := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbVerify.String())
	if verifyAfter.err != nil {
		t.Fatalf("verify after apply: err=%v stdout=%q", verifyAfter.err, verifyAfter.stdout)
	}

	// 7. Status --json matches status.schema.json.
	statusSchema := compileSchema(t, "status")
	statusRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbStatus.String(), "--json")
	if statusRes.err != nil {
		t.Fatalf("status --json: err=%v stderr=%q", statusRes.err, statusRes.stderr)
	}
	validateJSON(t, statusSchema, []byte(statusRes.stdout))

	// 8. Explain --json matches explain.schema.json.
	explainSchema := compileSchema(t, "explain")
	explainRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbExplain.String(), "--json")
	if explainRes.err != nil {
		t.Fatalf("explain --json: err=%v stderr=%q", explainRes.err, explainRes.stderr)
	}
	validateJSON(t, explainSchema, []byte(explainRes.stdout))

	// 9. Revert preview makes no changes; revert --apply restores both keys to true.
	revPreview := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String())
	if revPreview.err != nil || !strings.Contains(revPreview.stdout, "Preview only") {
		t.Fatalf("revert preview: err=%v stdout=%q", revPreview.err, revPreview.stdout)
	}
	if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
		t.Fatalf("revert preview mutated state: %+v", st)
	}
	revApply := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply")
	if revApply.err != nil {
		t.Fatalf("revert --apply: err=%v stderr=%q", revApply.err, revApply.stderr)
	}
	if st := runner.State(); st.ShowInLockScreen != "true" || st.SettingsDaemonEnable != "true" {
		t.Fatalf("state after revert --apply = %+v, want both true", st)
	}
}

func newCLIAgentSettingsFixture(t *testing.T, initial platformtest.GSettingsState, wrapRunner func(*platformtest.GSettingsRunner) platform.CommandRunner) (Options, *platformtest.GSettingsRunner, string, *platformtest.ProcessTable, *engine.Engine) {
	t.Helper()
	baseRunner := platformtest.NewGSettingsRunner(initial)
	var cmdRunner platform.CommandRunner = baseRunner
	if wrapRunner != nil {
		cmdRunner = wrapRunner(baseRunner)
	}
	prov := &linux.GSettingsProvider{
		Runner:       cmdRunner,
		CheckBinary:  func(string) error { return nil },
		CheckSession: func(context.Context) (bool, string, error) { return true, "", nil },
	}
	tmp := t.TempDir()
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test directory for engine journal
		t.Fatalf("chmod tmp: %v", err)
	}
	stateHome := filepath.Join(tmp, "state")
	if err := os.MkdirAll(stateHome, 0o700); err != nil {
		t.Fatalf("mkdir stateHome: %v", err)
	}
	journalDir := filepath.Join(stateHome, "agent-workstation-kit", "journal", "agent-settings")
	table := platformtest.NewProcessTable("boot-1")
	self := table.Spawn()
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(runCtx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, err := cmdRunner.Run(runCtx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
	})
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        filepath.Join(stateHome, "agent-workstation-kit", "host.lock"),
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, stateHome),
		Scope:           contract.ScopeUser,
		Containment:     cont,
		Inspector:       table.Inspector(self),
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderGSettings: prov},
		Sink:            contracttest.NewFakeSink(64),
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	opts := Options{
		Getenv: func(k string) string {
			switch k {
			case "XDG_STATE_HOME":
				return stateHome
			case homeEnv:
				return tmp // the home of the account
			}
			return ""
		},
		accountHome:           tmp,
		AgentSettingsOS:       "linux",
		AgentSettingsProvider: prov,
		AgentSettingsGeteuid:  func() int { return 1000 },
		AgentSettingsEngine: func(agentsettings.NotificationProvider) (*engine.Engine, error) {
			return eng, nil
		},
	}
	return opts, baseRunner, journalDir, table, eng
}

func TestAgentSettingsRevertHistoryHandling(t *testing.T) {
	t.Parallel()

	t.Run("first no-op apply followed by revert preserves false settings", func(t *testing.T) {
		t.Parallel()
		opts, runner, _, _, _ := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "false",
			SettingsDaemonEnable: "false",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, nil)

		applyRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply")
		if applyRes.err != nil {
			t.Fatalf("no-op apply --apply: err=%v stderr=%q", applyRes.err, applyRes.stderr)
		}

		prevRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--json")
		if prevRes.err != nil {
			t.Fatalf("revert preview after no-op apply: err=%v stderr=%q", prevRes.err, prevRes.stderr)
		}
		var prev unitRevertWire
		if err := json.Unmarshal([]byte(prevRes.stdout), &prev); err != nil {
			t.Fatalf("decode revert preview %q: %v", prevRes.stdout, err)
		}
		if len(prev.Targets) != 0 {
			t.Fatalf("revert preview targets after no-op apply = %v, want 0 targets", prev.Targets)
		}

		callsBefore := len(runner.Calls())
		revRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply")
		if revRes.err != nil {
			t.Fatalf("revert --apply after no-op apply: err=%v stderr=%q", revRes.err, revRes.stderr)
		}
		for _, argv := range runner.Calls()[callsBefore:] {
			if len(argv) >= 2 && argv[1] == "set" {
				t.Fatalf("revert after no-op apply invoked set: %v", argv)
			}
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("state after no-op revert = %+v, want both false", st)
		}
	})

	t.Run("mixed pair preserves untouched false setting across repeat apply and revert", func(t *testing.T) {
		t.Parallel()
		opts, runner, _, _, _ := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "false",
			SettingsDaemonEnable: "true",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, nil)

		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply"); r.err != nil {
			t.Fatalf("first apply: err=%v", r.err)
		}
		// Second idempotent apply produces a verified no-op receipt.
		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply"); r.err != nil {
			t.Fatalf("second no-op apply: err=%v", r.err)
		}

		prevRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--json")
		if prevRes.err != nil {
			t.Fatalf("revert preview: err=%v", prevRes.err)
		}
		var prev unitRevertWire
		if err := json.Unmarshal([]byte(prevRes.stdout), &prev); err != nil {
			t.Fatalf("decode revert preview %q: %v", prevRes.stdout, err)
		}
		wantTarget := string(contract.ProviderGSettings) + ":" + string(platform.GSettingsKeyNotificationsSettingsDaemonEnable)
		if len(prev.Targets) != 1 || prev.Targets[0] != wantTarget {
			t.Fatalf("mixed-pair revert targets = %v, want [%s]", prev.Targets, wantTarget)
		}

		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply"); r.err != nil {
			t.Fatalf("revert --apply: err=%v", r.err)
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "true" {
			t.Fatalf("state after mixed-pair revert = %+v, want (false, true)", st)
		}

		// Repeat revert must be a clean no-op (never un-reverting the prior revert).
		repeatPrev := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--json")
		if repeatPrev.err != nil {
			t.Fatalf("repeat revert preview: err=%v", repeatPrev.err)
		}
		var repeatWire unitRevertWire
		if err := json.Unmarshal([]byte(repeatPrev.stdout), &repeatWire); err != nil {
			t.Fatalf("decode repeat revert preview: %v", err)
		}
		if len(repeatWire.Targets) != 0 {
			t.Fatalf("repeat revert preview targets = %v, want 0", repeatWire.Targets)
		}
	})

	t.Run("malformed receipt history is refused on preview and apply", func(t *testing.T) {
		t.Parallel()
		opts, runner, journalDir, _, _ := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "false",
			SettingsDaemonEnable: "false",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, nil)
		receiptsDir := filepath.Join(journalDir, "receipts")
		if err := os.MkdirAll(receiptsDir, 0o700); err != nil {
			t.Fatalf("mkdir receipts: %v", err)
		}
		if err := os.WriteFile(filepath.Join(receiptsDir, "corrupt.json"), []byte("{not valid json"), 0o600); err != nil {
			t.Fatalf("write corrupt receipt: %v", err)
		}

		// The undo of the files reads the same journal first and refuses it.
		prevRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String())
		if ExitCodeFor(prevRes.err) != contract.ExitRecoveryBlocks {
			t.Fatalf("revert preview on corrupt receipt exit = %d (err=%v, stdout=%q), want 4",
				ExitCodeFor(prevRes.err), prevRes.err, prevRes.stdout)
		}
		applyRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply")
		if ExitCodeFor(applyRes.err) != contract.ExitRecoveryBlocks {
			t.Fatalf("revert --apply on corrupt receipt exit = %d (err=%v), want 4",
				ExitCodeFor(applyRes.err), applyRes.err)
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("corrupt history revert mutated state: %+v", st)
		}
	})

	t.Run("missing history does not invent fallback mutations", func(t *testing.T) {
		t.Parallel()
		opts, runner, _, _, _ := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "false",
			SettingsDaemonEnable: "false",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, nil)

		prevRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--json")
		if prevRes.err != nil {
			t.Fatalf("revert preview with no history: err=%v", prevRes.err)
		}
		var prev unitRevertWire
		if err := json.Unmarshal([]byte(prevRes.stdout), &prev); err != nil {
			t.Fatalf("decode revert preview: %v", err)
		}
		if len(prev.Targets) != 0 {
			t.Fatalf("revert preview with no history targets = %v, want 0", prev.Targets)
		}
		revRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply")
		if revRes.err != nil {
			t.Fatalf("revert --apply with no history: err=%v", revRes.err)
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("no-history revert mutated state: %+v", st)
		}
	})

	t.Run("a receipt without the records of its run is refused", func(t *testing.T) {
		t.Parallel()
		opts, runner, journalDir, _, _ := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "false",
			SettingsDaemonEnable: "false",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, nil)
		receiptsDir := filepath.Join(journalDir, "receipts")
		if err := os.MkdirAll(receiptsDir, 0o700); err != nil {
			t.Fatalf("mkdir receipts: %v", err)
		}
		rec := contract.Receipt{
			RunID:   contract.RunID("rmissingprior01"),
			Unit:    contract.UnitAgentSettings,
			Outcome: contract.OutcomeVerified,
			Changes: []contract.AppliedChange{
				{
					Change: contract.Change{
						Target: string(contract.ProviderGSettings) + ":" + string(platform.GSettingsKeyNotificationsSettingsDaemonEnable),
						Action: contract.ActionSet,
						Risk:   contract.RiskLow,
					},
				},
			},
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal receipt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(receiptsDir, "rmissingprior01.json"), raw, 0o600); err != nil {
			t.Fatalf("write receipt: %v", err)
		}

		// The undo reads this journal and finds no backup and no record of the run.
		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply"); ExitCodeFor(r.err) != contract.ExitRecoveryBlocks {
			t.Fatalf("revert --apply missing-prior case: exit %d, err=%v stderr=%q, want 4", ExitCodeFor(r.err), r.err, r.stderr)
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("state after the refused revert = %+v, want it unchanged (false, false)", st)
		}
	})

	t.Run("corrupt backup referenced by verified receipt is refused", func(t *testing.T) {
		t.Parallel()
		opts, runner, journalDir, _, _ := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "true",
			SettingsDaemonEnable: "true",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, nil)
		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply"); r.err != nil {
			t.Fatalf("initial apply: err=%v", r.err)
		}
		// Corrupt every backup file under journalDir/backups.
		backupsRoot := filepath.Join(journalDir, "backups")
		entries, err := os.ReadDir(backupsRoot)
		if err != nil || len(entries) == 0 {
			t.Fatalf("readdir backups: entries=%v err=%v", entries, err)
		}
		corrupted := false
		for _, d := range entries {
			p := filepath.Join(backupsRoot, d.Name(), "state-op-1")
			if _, serr := os.Stat(p); serr == nil {
				if werr := os.WriteFile(p, []byte("{corrupt backup"), 0o600); werr != nil {
					t.Fatalf("corrupt backup: %v", werr)
				}
				corrupted = true
			}
		}
		if !corrupted {
			t.Fatal("did not find state-op-1 backup to corrupt")
		}
		prevRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String())
		if ExitCodeFor(prevRes.err) != contract.ExitRefused {
			t.Fatalf("revert preview with corrupt backup exit = %d (err=%v), want 2", ExitCodeFor(prevRes.err), prevRes.err)
		}
		revRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply")
		if ExitCodeFor(revRes.err) != contract.ExitRefused {
			t.Fatalf("revert --apply with corrupt backup exit = %d (err=%v), want 2", ExitCodeFor(revRes.err), revRes.err)
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("corrupt backup revert mutated state: %+v", st)
		}
	})
}

type failSecondRevertWriteRunner struct {
	base               *platformtest.GSettingsRunner
	failLockScreenOn   bool
	failRestoreGSDDown bool
}

func (r *failSecondRevertWriteRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if r.failLockScreenOn && len(spec.Argv) >= 5 && spec.Argv[1] == "set" &&
		spec.Argv[2] == linux.GSettingsSchemaNotifications &&
		spec.Argv[3] == linux.GSettingsKeyShowInLockScreen &&
		spec.Argv[4] == "true" {
		return platform.ExecResult{ExitCode: 1, Stderr: "The key is not writable\n"}, nil
	}
	if r.failRestoreGSDDown && len(spec.Argv) >= 5 && spec.Argv[1] == "set" &&
		spec.Argv[2] == linux.GSettingsSettingsDaemonSpec &&
		spec.Argv[3] == linux.GSettingsKeyEnable &&
		spec.Argv[4] == "false" {
		return platform.ExecResult{ExitCode: 1, Stderr: "transient restore write failure\n"}, nil
	}
	return r.base.Run(ctx, spec)
}

func TestAgentSettingsCLIRevertTransactionAndRecovery(t *testing.T) {
	t.Parallel()

	t.Run("second revert write failure rolls back first write to pre-revert pair", func(t *testing.T) {
		t.Parallel()
		var wrapper *failSecondRevertWriteRunner
		opts, runner, journalDir, _, _ := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "true",
			SettingsDaemonEnable: "true",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, func(base *platformtest.GSettingsRunner) platform.CommandRunner {
			wrapper = &failSecondRevertWriteRunner{base: base}
			return wrapper
		})

		// First apply cleanly sets both keys to false.
		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply"); r.err != nil {
			t.Fatalf("initial apply: err=%v", r.err)
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("state after apply = %+v, want (false, false)", st)
		}

		// Fail the second write of revert (show-in-lock-screen=true) after preflight writable passes.
		wrapper.failLockScreenOn = true
		revRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply")
		if revRes.err == nil {
			t.Fatal("revert --apply succeeded despite failing second write, want error")
		}
		// Both keys must be restored to their exact pre-revert pair (false, false).
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("state after failed revert = %+v, want pre-revert pair (false, false)", st)
		}
		recBytes, err := os.ReadFile(filepath.Join(journalDir, "record.json")) //nolint:gosec // test journal record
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
	})

	t.Run("unfinished journal blocks revert and competing writes until recovered", func(t *testing.T) {
		t.Parallel()
		opts, runner, journalDir, table, eng := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "true",
			SettingsDaemonEnable: "true",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, nil)

		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply"); r.err != nil {
			t.Fatalf("initial apply: err=%v", r.err)
		}
		// Simulate a crashed prior run with a dead executor, manifest holding
		// pre-revert ("false", "false") and live state holding partial ("false", "true").
		dead := table.Spawn()
		table.Kill(dead)
		crashedRunID := contract.RunID("rdead0001")
		backupDir := filepath.Join(journalDir, "backups", string(crashedRunID))
		if err := os.MkdirAll(backupDir, 0o700); err != nil {
			t.Fatalf("mkdir backup dir: %v", err)
		}
		snapData := []byte(`{"version":1,"show_in_lock_screen":"false","settings_daemon_enable":"false"}`)
		if err := os.WriteFile(filepath.Join(backupDir, "state-op-1"), snapData, 0o600); err != nil {
			t.Fatalf("write state backup: %v", err)
		}
		snapSum := linuxStateDigestForTest(snapData)
		manifest := engine.Manifest{
			Version: 2,
			RunID:   crashedRunID,
			Unit:    contract.UnitAgentSettings,
			Entries: []engine.ManifestEntry{},
			States: []engine.ManifestState{
				{Provider: contract.ProviderGSettings, Digest: snapSum, Data: "state-op-1"},
			},
		}
		mBytes, err := json.Marshal(manifest)
		if err != nil {
			t.Fatalf("marshal manifest: %v", err)
		}
		if err := os.WriteFile(filepath.Join(backupDir, "manifest.json"), mBytes, 0o600); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
		// The list of changes that every run writes. Without it a recovery
		// changes nothing. Its checksum is over the list without the checksum.
		list := `{"version":2,"run_id":"` + string(crashedRunID) + `","unit":"` + contract.UnitAgentSettings.String() +
			`","files":[],"settings":[{"provider":"` + string(contract.ProviderGSettings) + `","key":"` +
			string(platform.GSettingsKeyNotificationsSettingsDaemonEnable) + `","values":["false","true"],"placed":true}],"entries":1`
		list += `,"checksum":"` + string(linuxStateDigestForTest([]byte(list+"}"))) + `"}`
		if err := os.WriteFile(filepath.Join(backupDir, "after.json"), []byte(list), 0o600); err != nil {
			t.Fatalf("write the list of changes: %v", err)
		}
		rec := engine.Record{
			Version:     2,
			Op:          engine.OpApply,
			Status:      engine.StatusApplying,
			RunID:       crashedRunID,
			Unit:        contract.UnitAgentSettings,
			Scope:       contract.ScopeUser,
			Executor:    dead,
			RestoreOnly: true,
		}
		recBytes, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal record: %v", err)
		}
		if err := os.WriteFile(filepath.Join(journalDir, "record.json"), recBytes, 0o600); err != nil {
			t.Fatalf("write unfinished record: %v", err)
		}
		// Put live state in a partial state to prove neither revert nor apply
		// mutates it while recovery is pending, and Resume restores it.
		if _, err := runner.Run(context.Background(), platform.ExecSpec{
			Argv: []string{linux.DefaultGSettingsBin, "set", linux.GSettingsSettingsDaemonSpec, linux.GSettingsKeyEnable, "true"},
			Env:  []string{"PATH=/usr/bin:/bin", "LANG=C"},
		}); err != nil {
			t.Fatalf("seed partial live state: %v", err)
		}

		// Competing revert --apply must be refused with exit 4 (ExitRecoveryBlocks).
		revRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply")
		if ExitCodeFor(revRes.err) != contract.ExitRecoveryBlocks {
			t.Fatalf("revert --apply with unfinished journal exit = %d (err=%v), want 4", ExitCodeFor(revRes.err), revRes.err)
		}
		// Competing apply --apply must also be refused with exit 4.
		appRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply")
		if ExitCodeFor(appRes.err) != contract.ExitRecoveryBlocks {
			t.Fatalf("apply --apply with unfinished journal exit = %d (err=%v), want 4", ExitCodeFor(appRes.err), appRes.err)
		}
		// Neither competing call mutated live state.
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "true" {
			t.Fatalf("competing write mutated state while recovery pending: %+v", st)
		}

		// Recovery restores the pre-revert pair ("false", "false") and closes the journal.
		resumed, err := eng.Resume(context.Background(), nil, engine.ResumeOptions{RestoreOnly: true})
		if err != nil {
			t.Fatalf("engine.Resume: %v", err)
		}
		if resumed.Action != engine.ResumeRestored {
			t.Fatalf("Resume action = %q, want %q", resumed.Action, engine.ResumeRestored)
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("state after Resume = %+v, want pre-revert pair (false, false)", st)
		}
	})

	t.Run("failed rollback during revert leaves recoverable journal and blocks competing writes", func(t *testing.T) {
		t.Parallel()
		var wrapper *failSecondRevertWriteRunner
		opts, runner, journalDir, _, eng := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
			ShowInLockScreen:     "true",
			SettingsDaemonEnable: "true",
			HasBaseSchema:        true,
			HasAppSchema:         true,
		}, func(base *platformtest.GSettingsRunner) platform.CommandRunner {
			wrapper = &failSecondRevertWriteRunner{base: base}
			return wrapper
		})

		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply"); r.err != nil {
			t.Fatalf("initial apply: err=%v", r.err)
		}
		// Fail both the second revert write AND the immediate rollback write
		// so the journal stays StatusRestoring (OpRevert, RestoreOnly=true).
		wrapper.failLockScreenOn = true
		wrapper.failRestoreGSDDown = true
		revRes := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply")
		if ExitCodeFor(revRes.err) != contract.ExitRecoveryBlocks {
			t.Fatalf("revert with failed rollback exit = %d (err=%v), want 4", ExitCodeFor(revRes.err), revRes.err)
		}
		recBytes, err := os.ReadFile(filepath.Join(journalDir, "record.json")) //nolint:gosec // test journal record
		if err != nil {
			t.Fatalf("read journal record: %v", err)
		}
		var rec engine.Record
		if err := json.Unmarshal(recBytes, &rec); err != nil {
			t.Fatalf("decode journal record: %v", err)
		}
		if rec.Op != engine.OpRevert || rec.Status != engine.StatusRestoring || !rec.RestoreOnly {
			t.Fatalf("journal record = %+v, want Op=revert Status=restoring RestoreOnly=true", rec)
		}

		// Competing revert and apply must both refuse with exit 4 while recovery is pending.
		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbRevert.String(), "--apply"); ExitCodeFor(r.err) != contract.ExitRecoveryBlocks {
			t.Fatalf("competing revert exit = %d (err=%v), want 4", ExitCodeFor(r.err), r.err)
		}
		if r := executeWithOpts(t, opts, contract.UnitAgentSettings.String(), contract.VerbApply.String(), "--apply"); ExitCodeFor(r.err) != contract.ExitRecoveryBlocks {
			t.Fatalf("competing apply exit = %d (err=%v), want 4", ExitCodeFor(r.err), r.err)
		}

		// Once the transient failure clears, Resume recovers cleanly to ("false", "false") and StatusIdle.
		wrapper.failRestoreGSDDown = false
		resumed, err := eng.Resume(context.Background(), nil, engine.ResumeOptions{})
		if err != nil {
			t.Fatalf("engine.Resume: %v", err)
		}
		if resumed.Action != engine.ResumeRestored {
			t.Fatalf("Resume action = %q, want %q", resumed.Action, engine.ResumeRestored)
		}
		if st := runner.State(); st.ShowInLockScreen != "false" || st.SettingsDaemonEnable != "false" {
			t.Fatalf("state after Resume = %+v, want pre-revert pair (false, false)", st)
		}
	})
}

func linuxStateDigestForTest(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}
