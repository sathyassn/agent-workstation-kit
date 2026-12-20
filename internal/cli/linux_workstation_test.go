package cli

import (
	"bytes"
	"context"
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

	t.Run("wskit doctor is not a stub", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		r := executeWithOpts(t, Options{
			CrashCheck: doctor.CrashCheckOptions{OS: "linux", Dir: dir},
		}, contract.VerbDoctor.String())
		if errors.Is(r.err, ErrNotImplemented) {
			t.Fatalf("wskit doctor returned ErrNotImplemented: %v", r.err)
		}
		if r.err != nil {
			t.Fatalf("wskit doctor on empty dir failed: err=%v stderr=%q", r.err, r.stderr)
		}
		if !strings.Contains(r.stdout, "PASS doctor.var_crash:") {
			t.Fatalf("wskit doctor stdout = %q, want PASS doctor.var_crash", r.stdout)
		}
	})

	t.Run("wskit doctor two-report alarm plain and json", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		reports := []string{"_usr_bin_alpha.1000.crash", "_usr_bin_beta.1000.crash"}
		for _, name := range reports {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("ProblemType: Crash\n"), 0o600); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}

		opts := Options{CrashCheck: doctor.CrashCheckOptions{OS: "linux", Dir: dir}}
		plain := executeWithOpts(t, opts, contract.VerbDoctor.String())
		if ExitCodeFor(plain.err) != contract.ExitFailed {
			t.Fatalf("wskit doctor alarm exit = %d, want 1 (err=%v)", ExitCodeFor(plain.err), plain.err)
		}
		if plain.stderr != "" {
			t.Fatalf("wskit doctor alarm wrote unexpected stderr: %q", plain.stderr)
		}
		if !strings.Contains(plain.stdout, "FAIL doctor.var_crash: ALARM:") {
			t.Fatalf("wskit doctor alarm stdout = %q, want FAIL alarm", plain.stdout)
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
		var parsed doctorJSONResult
		if err := json.Unmarshal([]byte(asJSON.stdout), &parsed); err != nil {
			t.Fatalf("decode doctor JSON %q: %v", asJSON.stdout, err)
		}
		if parsed.SchemaVersion != 1 || parsed.OK || len(parsed.Checks) != 1 || parsed.Checks[0].OK {
			t.Fatalf("doctor JSON = %+v, want schema_version=1 ok=false failing check", parsed)
		}

		// Unit verb `wskit doctor verify` uses the same check.
		verify := executeWithOpts(t, opts, contract.VerbDoctor.String(), contract.VerbVerify.String())
		if ExitCodeFor(verify.err) != contract.ExitFailed || !strings.Contains(verify.stdout, "ALARM:") {
			t.Fatalf("wskit doctor verify = err:%v stdout:%q, want exit 1 with ALARM", verify.err, verify.stdout)
		}
	})

	t.Run("wskit doctor refuses --apply", func(t *testing.T) {
		t.Parallel()
		r := executeWithOpts(t, Options{
			CrashCheck: doctor.CrashCheckOptions{OS: "linux", Dir: t.TempDir()},
		}, contract.VerbDoctor.String(), "--apply")
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Fatalf("wskit doctor --apply exit = %d, want 2 (err=%v)", ExitCodeFor(r.err), r.err)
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

	makeEngine := func(p agentsettings.NotificationProvider) (*engine.Engine, error) {
		table := platformtest.NewProcessTable("boot-1")
		self := table.Spawn()
		cont := platformtest.NewContainment(table)
		cont.SetRun(func(runCtx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
			res, err := runner.Run(runCtx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
			return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
		})
		return engine.New(engine.Options{
			JournalDir:  filepath.Join(stateHome, "agent-workstation-kit", "journal", "agent-settings"),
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
			if k == "XDG_STATE_HOME" {
				return stateHome
			}
			return ""
		},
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
