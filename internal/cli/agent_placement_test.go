package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
)

func TestPlanRendersAgentPlacementSettings(t *testing.T) {
	t.Parallel()

	// AC-1 + AC-2 + AC-6: macOS single-account default shows shell_hook off
	// with reason, launchers off with instructions, and macOS memory gap.
	mac := execute(t, "plan", "--platform", "macos-26")
	if mac.err != nil {
		t.Fatalf("plan macos-26: %v (stderr=%q)", mac.err, mac.stderr)
	}
	for _, want := range []string{
		"always_on_services =",
		"Setting agent_placement.shell_hook = off (default).",
		"your own shells share this account",
		"Setting agent_placement.launchers = off (default).",
		"Setting agent_placement.agent_manager_shell = /srv/accounts/setup-user/.local/bin/agent-work-shell (default).",
		"Gap agent-placement. macOS has no group memory ceiling",
	} {
		if !strings.Contains(mac.stdout, want) {
			t.Errorf("macOS plan output missing %q:\n%s", want, mac.stdout)
		}
	}

	// AC-1: dedicated agent account on Linux turns shell_hook on by default.
	linuxSep := execute(t, "plan", "--platform", "ubuntu-24.04", "--purpose", "agent-host")
	if linuxSep.err != nil {
		t.Fatalf("plan ubuntu-24.04 agent-host: %v (stderr=%q)", linuxSep.err, linuxSep.stderr)
	}
	for _, want := range []string{
		"Setting agent_placement.shell_hook = on (default).",
		"this is a dedicated agent account",
		"Setting agent_placement.launchers = off (default).",
		"Setting agent_placement.agent_manager_shell = /srv/accounts/agent/.local/bin/agent-work-shell (default).",
	} {
		if !strings.Contains(linuxSep.stdout, want) {
			t.Errorf("Linux separate plan output missing %q:\n%s", want, linuxSep.stdout)
		}
	}

	// Explicit [agent_placement] config overrides show up as explicit.
	cfgPath := filepath.Join(t.TempDir(), "plan.toml")
	cfgData := "topology = 'single'\n[agent_placement]\nshell_hook = true\nlaunchers = ['sync.service']\n"
	if err := os.WriteFile(cfgPath, []byte(cfgData), 0o600); err != nil {
		t.Fatal(err)
	}
	explicit := execute(t, "plan", "--platform", "ubuntu-24.04", "--config", cfgPath)
	if explicit.err != nil {
		t.Fatalf("plan with explicit agent_placement config: %v (stderr=%q)", explicit.err, explicit.stderr)
	}
	for _, want := range []string{
		"Setting agent_placement.shell_hook = on (explicit).",
		"Setting agent_placement.launchers = sync.service (explicit).",
	} {
		if !strings.Contains(explicit.stdout, want) {
			t.Errorf("explicit plan output missing %q:\n%s", want, explicit.stdout)
		}
	}
}

// shownValue is the approval value in the preview r.
func shownValue(t *testing.T, r result) string {
	t.Helper()
	m := approvalValue.FindStringSubmatch(r.stdout)
	if r.err != nil || m == nil {
		t.Fatalf("the preview shows no approval value: %v\n%s", r.err, r.stdout)
	}
	return m[1]
}

func TestAgentPlacementCLILifecycleAndExplicitMove(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("agent-placement engine runs on Linux and macOS")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	// No seeded baseline: the first apply records the account baseline, as
	// on a fresh production account.
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	userZshrc := "# my zshrc\nalias ll='ls -la'\n"
	if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte(userZshrc), 0o600); err != nil {
		t.Fatal(err)
	}

	uid := os.Getuid()
	outsideProcs := []agentplacement.Process{
		{PID: 400, PPID: 1, UID: uid, Command: "zsh", Nice: 0, Priority: 31, Cgroup: "/user.slice/session-1.scope"},
		{PID: 401, PPID: 400, UID: uid, Command: "claude", Nice: 0, Priority: 31, Cgroup: "/user.slice/session-1.scope"},
		{PID: 402, PPID: 401, UID: uid, Command: "node", Nice: 0, Priority: 31, Cgroup: "/user.slice/session-1.scope"},
	}
	var movedPIDs []int
	var movedScopes [][]int
	hooks := &AgentPlacementHooks{
		Home:     home,
		OS:       runtime.GOOS,
		UID:      &uid,
		StateDir: stateDir,
		Processes: func(context.Context) ([]agentplacement.Process, error) {
			return slices.Clone(outsideProcs), nil
		},
		MoveProcess: func(_ context.Context, pid int) error {
			movedPIDs = append(movedPIDs, pid)
			for i := range outsideProcs {
				if outsideProcs[i].PID == pid {
					outsideProcs[i].Nice = 5
					outsideProcs[i].Priority = 4
				}
			}
			return nil
		},
		MoveScope: func(_ context.Context, pids []int) error {
			movedScopes = append(movedScopes, slices.Clone(pids))
			for i := range outsideProcs {
				if slices.Contains(pids, outsideProcs[i].PID) {
					outsideProcs[i].Cgroup = "/user.slice/user@1000.service/agent.slice/agent-work.slice/run-u1.scope"
				}
			}
			return nil
		},
	}

	runCLI := func(args ...string) result {
		t.Helper()
		var out, errOut bytes.Buffer
		err := Execute(t.Context(), args, Options{
			Stdin:  strings.NewReader(""),
			Stdout: &out,
			Stderr: &errOut,
			Getenv: func(k string) string {
				if k == "HOME" {
					return home
				}
				if k == "USER" {
					return "agent"
				}
				return ""
			},
			Version:        testVersion,
			AgentPlacement: hooks,
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	wrapper := filepath.Join(home, ".local", "bin", agentplacement.WrapperName)

	// 1. Plan (plain + JSON conforming to plan.schema.json).
	r := runCLI("agent-placement", "plan", "--topology", "separate")
	if r.err != nil {
		t.Fatalf("agent-placement plan: %v (stderr=%q)", r.err, r.stderr)
	}
	if !strings.Contains(r.stdout, "Setting agent_placement.shell_hook = on (default).") || !strings.Contains(r.stdout, "create "+wrapper) {
		t.Fatalf("unexpected plan output:\n%s", r.stdout)
	}
	rJSON := runCLI("agent-placement", "plan", "--topology", "separate", "--json")
	if rJSON.err != nil {
		t.Fatalf("agent-placement plan --json: %v", rJSON.err)
	}
	validateJSON(t, compileSchema(t, "plan"), []byte(rJSON.stdout))

	// 2. Apply preview (no --apply) and setup --unit agent-placement preview
	// write nothing to disk and print the AC-5 HAND-OVER block.
	for _, args := range [][]string{
		{"agent-placement", "apply", "--topology", "separate"},
		{"setup", "--unit", "agent-placement"},
	} {
		r = runCLI(args...)
		if r.err != nil {
			t.Fatalf("%v preview: %v (stderr=%q)", args, r.err, r.stderr)
		}
		if !strings.Contains(r.stdout, apPreviewNotice) || !strings.Contains(r.stdout, "HAND-OVER") || !strings.Contains(r.stdout, wrapper) {
			t.Fatalf("%v preview missing notice/handover:\n%s", args, r.stdout)
		}
		if _, err := os.Stat(wrapper); !os.IsNotExist(err) {
			t.Fatalf("%v preview created wrapper on disk", args)
		}
	}

	// 3. Apply with --apply creates the wrapper (0755) + hooks and prints HAND-OVER.
	r = runCLI("agent-placement", "apply", "--topology", "separate", "--apply")
	if r.err != nil {
		t.Fatalf("agent-placement apply --apply: %v (stderr=%q)", r.err, r.stderr)
	}
	for _, want := range []string{"Applied agent-placement", "HAND-OVER", wrapper, "Steps:"} {
		if !strings.Contains(r.stdout, want) {
			t.Fatalf("apply output missing %q:\n%s", want, r.stdout)
		}
	}
	info, err := os.Stat(wrapper)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("wrapper after apply: err=%v mode=%v", err, info)
	}
	acct, err := engine.ReadBaselineRecord(filepath.Join(stateDir, apJournalDirName, engine.BaselineRecordFile))
	if err != nil || acct.Label != contract.BaselineLabelPreKit || acct.Scope != contract.ScopeUser {
		t.Fatalf("account baseline after first apply = %+v, %v; want a pre-kit user record", acct, err)
	}

	// 4. Status (plain + JSON conforming to status.schema.json).
	r = runCLI("agent-placement", "status", "--topology", "separate")
	if r.err != nil || !strings.Contains(r.stdout, "Status agent-placement: applied") {
		t.Fatalf("status: err=%v out=%q", r.err, r.stdout)
	}
	rStatusJSON := runCLI("agent-placement", "status", "--topology", "separate", "--json")
	if rStatusJSON.err != nil {
		t.Fatalf("status --json: %v", rStatusJSON.err)
	}
	validateJSON(t, compileSchema(t, "status"), []byte(rStatusJSON.stdout))

	// 5. Verify WITHOUT --move lists outside PIDs and offers --move,
	// without moving any process (AC-3).
	r = runCLI("agent-placement", "verify", "--topology", "separate")
	if r.err != nil {
		t.Fatalf("verify without --move: %v (stderr=%q)", r.err, r.stderr)
	}
	for _, want := range []string{"400", "401", "402", "wskit agent-placement verify --move"} {
		if !strings.Contains(r.stdout, want) {
			t.Fatalf("verify output missing %q:\n%s", want, r.stdout)
		}
	}
	if len(movedPIDs) != 0 || len(movedScopes) != 0 {
		t.Fatalf("verify without --move moved processes: pids=%v scopes=%v", movedPIDs, movedScopes)
	}

	// 6. Verify WITH --move explicitly moves the listed processes (AC-3).
	r = runCLI("agent-placement", "verify", "--topology", "separate", "--move")
	if r.err != nil {
		t.Fatalf("verify --move: %v (stderr=%q)", r.err, r.stderr)
	}
	if !strings.Contains(r.stdout, "Moved running agent processes:") {
		t.Fatalf("verify --move output missing moved section:\n%s", r.stdout)
	}
	if runtime.GOOS == "darwin" {
		if !slices.Equal(movedPIDs, []int{400, 401, 402}) {
			t.Fatalf("macOS move PIDs = %v, want [400 401 402]", movedPIDs)
		}
	} else if len(movedScopes) != 1 || !slices.Equal(movedScopes[0], []int{400, 401, 402}) {
		t.Fatalf("Linux move scopes = %v, want [[400 401 402]]", movedScopes)
	}

	// Subsequent verify reports all processes inside.
	r = runCLI("agent-placement", "verify", "--topology", "separate")
	if r.err != nil || !strings.Contains(r.stdout, "All agent processes run inside the agent-work ceiling.") {
		t.Fatalf("post-move verify: err=%v out=%q", r.err, r.stdout)
	}

	// 7. Explain (plain + JSON conforming to explain.schema.json).
	r = runCLI("agent-placement", "explain", "--topology", "separate")
	if r.err != nil || !strings.Contains(r.stdout, "HAND-OVER") || !strings.Contains(r.stdout, "Setting agent_placement.shell_hook") {
		t.Fatalf("explain: err=%v out=%q", r.err, r.stdout)
	}
	rExplainJSON := runCLI("agent-placement", "explain", "--topology", "separate", "--json")
	if rExplainJSON.err != nil {
		t.Fatalf("explain --json: %v", rExplainJSON.err)
	}
	validateJSON(t, compileSchema(t, "explain"), []byte(rExplainJSON.stdout))

	// 8. Permission drift on wrapper: status reports drift, verify exits 6,
	// apply --apply repairs mode back to 0755, verify exits 0.
	if err := os.Chmod(wrapper, 0o644); err != nil { // #nosec G302 -- testing non-executable 0644 permission drift
		t.Fatal(err)
	}
	r = runCLI("agent-placement", "verify", "--topology", "separate")
	if ExitCodeFor(r.err) != contract.ExitDriftFound {
		t.Fatalf("verify on 0644 wrapper exit = %d, want %d (out=%q)", ExitCodeFor(r.err), contract.ExitDriftFound, r.stdout)
	}
	r = runCLI("agent-placement", "apply", "--topology", "separate", "--apply")
	if r.err != nil {
		t.Fatalf("reapply after chmod 0644: %v (stderr=%q)", r.err, r.stderr)
	}
	info, err = os.Stat(wrapper)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("wrapper after repair: err=%v mode=%v", err, info)
	}

	// 9. No-op reapply followed by revert preview and revert --apply on the
	// SAME home/stateDir (no fresh-home reset): receipt selection must skip
	// both the mode-repair receipt and the no-op receipt, remove the wrapper
	// and hooks, restore original .zshrc, and leave a second revert nothing to do.
	r = runCLI("agent-placement", "apply", "--topology", "separate", "--apply")
	if r.err != nil {
		t.Fatalf("no-op reapply: %v (stderr=%q)", r.err, r.stderr)
	}
	r = runCLI("agent-placement", "revert", "--topology", "separate")
	if r.err != nil || !strings.Contains(r.stdout, "Nothing was changed yet") || !strings.Contains(r.stdout, "remove    "+wrapper) {
		t.Fatalf("revert preview: err=%v out=%q", r.err, r.stdout)
	}
	if _, err := os.Stat(wrapper); err != nil {
		t.Fatalf("revert preview removed wrapper: %v", err)
	}

	r = runCLI("agent-placement", "revert", "--topology", "separate", "--apply", "--approve-plan", shownValue(t, r))
	if r.err != nil || !strings.Contains(r.stdout, "Reverted agent-placement") {
		t.Fatalf("revert --apply: err=%v out=%q stderr=%q", r.err, r.stdout, r.stderr)
	}
	if _, err := os.Stat(wrapper); !os.IsNotExist(err) {
		t.Fatalf("wrapper still exists after revert: %v", err)
	}
	gotZshrc, err := os.ReadFile(filepath.Join(home, ".zshrc")) //nolint:gosec // test file
	if err != nil || string(gotZshrc) != userZshrc {
		t.Fatalf(".zshrc after revert = %q (err=%v), want %q", string(gotZshrc), err, userZshrc)
	}
	for _, created := range []string{".zprofile", ".profile", ".bashrc"} {
		if _, err := os.Stat(filepath.Join(home, created)); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after revert: %v", created, err)
		}
	}

	// Post-revert status conforms to status.schema.json with applied=false.
	rStatusJSON = runCLI("agent-placement", "status", "--topology", "separate", "--json")
	if rStatusJSON.err != nil {
		t.Fatalf("post-revert status --json: %v", rStatusJSON.err)
	}
	validateJSON(t, compileSchema(t, "status"), []byte(rStatusJSON.stdout))
	var postRevertStatus unitStatusDocument
	if err := json.Unmarshal([]byte(rStatusJSON.stdout), &postRevertStatus); err != nil {
		t.Fatalf("decode post-revert status: %v", err)
	}
	if postRevertStatus.Applied || postRevertStatus.LastReceipt != nil {
		t.Fatalf("post-revert status = %+v, want applied=false and nil last_receipt", postRevertStatus)
	}

	// A second revert has nothing to do (must not consume the revert receipt).
	r = runCLI("agent-placement", "revert", "--topology", "separate", "--apply", "--json")
	if r.err != nil {
		t.Fatalf("second revert: %v (out=%q)", r.err, r.stdout)
	}
	var nothing agentPlacementRevertDocument
	if err := json.Unmarshal([]byte(r.stdout), &nothing); err != nil {
		t.Fatalf("decode second revert: %v (%s)", err, r.stdout)
	}
	if nothing.Applied || nothing.ReceiptRunID != "" || len(nothing.Targets) != 0 {
		t.Fatalf("second revert = %+v, want nothing to do", nothing)
	}
	if _, err := os.Stat(wrapper); !os.IsNotExist(err) {
		t.Fatalf("second revert recreated wrapper: %v", err)
	}

	// 10. Re-install via setup --unit agent-placement --apply --json after
	// revert, then revert again cleanly.
	r = runCLI("setup", "--unit", "agent-placement", "--apply", "--json")
	if r.err != nil {
		t.Fatalf("setup --unit agent-placement --apply --json: %v (stderr=%q)", r.err, r.stderr)
	}
	var applyDoc agentPlacementApplyDocument
	if err := json.Unmarshal([]byte(r.stdout), &applyDoc); err != nil {
		t.Fatalf("decode apply JSON: %v (%s)", err, r.stdout)
	}
	if !applyDoc.Applied || applyDoc.Handover.Status != contract.HandoverOpen || !strings.Contains(applyDoc.Handover.Step, agentplacement.WrapperName) {
		t.Fatalf("unexpected apply JSON: %+v", applyDoc)
	}
	r = runCLI("agent-placement", "revert", "--apply", "--approve-plan", shownValue(t, runCLI("agent-placement", "revert")))
	if r.err != nil || !strings.Contains(r.stdout, "Reverted agent-placement") {
		t.Fatalf("revert after reinstall: err=%v out=%q stderr=%q", r.err, r.stdout, r.stderr)
	}
	if _, err := os.Stat(wrapper); !os.IsNotExist(err) {
		t.Fatalf("wrapper still exists after second lifecycle revert: %v", err)
	}
}

func TestSetupApplyRefusesMismatchedExportedPlan(t *testing.T) {
	if runtime.GOOS != platform.Darwin && runtime.GOOS != platform.Linux {
		t.Skip("agent-placement engine runs on Linux and macOS")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	foreignPlatform := "ubuntu-24.04"
	if runtime.GOOS == platform.Linux {
		foreignPlatform = "macos-26"
	}
	planPath := filepath.Join(root, "foreign-plan.json")
	exp := execute(t, "plan", "--platform", foreignPlatform, "--export-plan", planPath, "--json")
	if exp.err != nil {
		t.Fatalf("export foreign plan: %v (stderr=%q)", exp.err, exp.stderr)
	}

	var out, errOut bytes.Buffer
	applyErr := Execute(t.Context(), []string{
		"setup", "--unit", "agent-placement", "--plan-file", planPath, "--apply", "--json",
	}, Options{
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
		Getenv: func(k string) string {
			if k == "HOME" {
				return home
			}
			return ""
		},
		Version: testVersion,
		AgentPlacement: &AgentPlacementHooks{
			Home:     home,
			StateDir: stateDir,
		},
	})
	if ExitCodeFor(applyErr) != contract.ExitRefused {
		t.Fatalf("mismatched plan apply exit = %d, want %d (stdout=%q stderr=%q err=%v)",
			ExitCodeFor(applyErr), contract.ExitRefused, out.String(), errOut.String(), applyErr)
	}
	var refusal contract.CLIError
	if err := json.Unmarshal(out.Bytes(), &refusal); err != nil {
		t.Fatalf("decode refusal JSON: %v (%s)", err, out.String())
	}
	if refusal.Rule == nil || *refusal.Rule != "supported-platform" {
		t.Fatalf("refusal = %+v, want rule supported-platform", refusal)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "bin", agentplacement.WrapperName)); !os.IsNotExist(err) {
		t.Fatalf("refused apply created wrapper on disk: %v", err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("refused apply created state dir on disk: %v", err)
	}

	// A preview-only plan (exported with --platform/--form-factor) is also
	// refused on --apply even if CheckHost matches the current host.
	out.Reset()
	errOut.Reset()
	previewErr := Execute(t.Context(), []string{
		"setup", "--unit", "agent-placement", "--plan-file", planPath, "--apply", "--json",
	}, Options{
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
		Getenv: func(k string) string {
			if k == "HOME" {
				return home
			}
			return ""
		},
		Version: testVersion,
		AgentPlacement: &AgentPlacementHooks{
			Home:      home,
			StateDir:  stateDir,
			CheckHost: func(context.Context, planner.Plan) error { return nil },
		},
	})
	if ExitCodeFor(previewErr) != contract.ExitRefused {
		t.Fatalf("preview-only plan apply exit = %d, want %d (stdout=%q err=%v)",
			ExitCodeFor(previewErr), contract.ExitRefused, out.String(), previewErr)
	}
	var previewRefusal contract.CLIError
	if err := json.Unmarshal(out.Bytes(), &previewRefusal); err != nil {
		t.Fatalf("decode preview refusal JSON: %v (%s)", err, out.String())
	}
	if previewRefusal.Rule == nil || *previewRefusal.Rule != "preview-only-plan" {
		t.Fatalf("preview refusal = %+v, want rule preview-only-plan", previewRefusal)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("preview-only refused apply created state dir on disk: %v", err)
	}
}

func TestPlanExportReadAndSetupApplyEquivalence(t *testing.T) {
	if runtime.GOOS != platform.Darwin && runtime.GOOS != platform.Linux {
		t.Skip("agent-placement engine runs on Linux and macOS")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	launcher := "sync.service"
	wantLauncherRel := filepath.Join(".config", "systemd", "user", "sync.service.d", "50-wskit-agent-placement.conf")
	if runtime.GOOS == platform.Darwin {
		launcher = "/Applications/Example.app/Contents/MacOS/Example"
		wantLauncherRel = filepath.Join("Library", "LaunchAgents", "wskit.agent-placement.example.plist")
	}

	cfgPath := filepath.Join(root, "explicit.toml")
	cfgData := "topology = 'single'\n[agent_placement]\nshell_hook = true\nlaunchers = ['" + launcher + "']\n"
	if err := os.WriteFile(cfgPath, []byte(cfgData), 0o600); err != nil {
		t.Fatal(err)
	}

	// Try exporting natively for the current host first; if the runner's OS
	// release is outside the platform registry, fall back to a same-OS target
	// for display/schema checks and skip the host-bound native apply check.
	planPath := filepath.Join(root, "explicit-plan.json")
	exported := execute(t, "plan", "--config", cfgPath, "--export-plan", planPath)
	nativeHost := exported.err == nil
	if !nativeHost {
		target := "ubuntu-24.04"
		if runtime.GOOS == platform.Darwin {
			target = "macos-26"
		}
		exported = execute(t, "plan", "--platform", target, "--config", cfgPath, "--export-plan", planPath)
		if exported.err != nil {
			t.Fatalf("export plan: %v (stderr=%q)", exported.err, exported.stderr)
		}
	}

	rawPlan, err := os.ReadFile(planPath) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	validateJSON(t, compileSchema(t, "workflow-plan"), rawPlan)

	replayed := execute(t, "plan", "--plan-file", planPath)
	if replayed.err != nil {
		t.Fatalf("plan --plan-file: %v (stderr=%q)", replayed.err, replayed.stderr)
	}
	if replayed.stdout != exported.stdout {
		t.Fatalf("plan --plan-file output differs from original export:\ngot:\n%s\nwant:\n%s", replayed.stdout, exported.stdout)
	}
	for _, want := range []string{
		"Setting agent_placement.shell_hook = on (explicit).",
		"Setting agent_placement.launchers = " + launcher + " (explicit).",
	} {
		if !strings.Contains(replayed.stdout, want) {
			t.Errorf("replayed plan missing %q:\n%s", want, replayed.stdout)
		}
	}

	// Verify explicit shell_hook=false on separate topology also survives export/read.
	sepOffCfg := filepath.Join(root, "sep-off.toml")
	if err := os.WriteFile(sepOffCfg, []byte("topology = 'separate'\n[agent_placement]\nshell_hook = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sepOffPlan := filepath.Join(root, "sep-off.json")
	sepTarget := "ubuntu-24.04"
	if runtime.GOOS == platform.Darwin {
		sepTarget = "macos-26"
	}
	sepExp := execute(t, "plan", "--platform", sepTarget, "--config", sepOffCfg, "--export-plan", sepOffPlan)
	if sepExp.err != nil {
		t.Fatalf("export separate off plan: %v", sepExp.err)
	}
	sepReplay := execute(t, "plan", "--plan-file", sepOffPlan)
	if sepReplay.err != nil || sepReplay.stdout != sepExp.stdout || !strings.Contains(sepReplay.stdout, "Setting agent_placement.shell_hook = off (explicit).") {
		t.Fatalf("separate explicit-off replay mismatch: err=%v out=%q", sepReplay.err, sepReplay.stdout)
	}

	if !nativeHost {
		return
	}

	// Compare applying from --plan-file (without --config) vs applying directly
	// from --config: both must install the wrapper, shell hooks, and launcher.
	runInHome := func(homeName string, args ...string) string {
		t.Helper()
		home := filepath.Join(root, homeName)
		stateDir := filepath.Join(root, homeName+"-state")
		enginetest.SeedAccountBaseline(t, filepath.Join(stateDir, apJournalDirName))
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte("# user rc\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		err := Execute(t.Context(), args, Options{
			Stdin:  strings.NewReader(""),
			Stdout: &out,
			Stderr: &errOut,
			Getenv: func(k string) string {
				if k == "HOME" {
					return home
				}
				return ""
			},
			Version: testVersion,
			AgentPlacement: &AgentPlacementHooks{
				Home:      home,
				StateDir:  stateDir,
				Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
			},
		})
		if err != nil {
			t.Fatalf("%v failed: %v (stderr=%q)", args, err, errOut.String())
		}
		return home
	}

	homePlan := runInHome("home-plan", "setup", "--unit", "agent-placement", "--plan-file", planPath, "--apply")
	homeDirect := runInHome("home-direct", "agent-placement", "apply", "--config", cfgPath, "--apply")

	for _, rel := range []string{
		filepath.Join(".local", "bin", agentplacement.WrapperName),
		".zshrc",
		wantLauncherRel,
	} {
		a, err := os.ReadFile(filepath.Join(homePlan, rel)) //nolint:gosec // test file
		if err != nil {
			t.Fatalf("plan-file apply missing %s: %v", rel, err)
		}
		b, err := os.ReadFile(filepath.Join(homeDirect, rel)) //nolint:gosec // test file
		if err != nil {
			t.Fatalf("direct config apply missing %s: %v", rel, err)
		}
		// Normalise each home's own wrapper path before comparing .zshrc content.
		normA := strings.ReplaceAll(string(a), homePlan, "$HOME")
		normB := strings.ReplaceAll(string(b), homeDirect, "$HOME")
		if normA != normB {
			t.Fatalf("%s differs between plan-file apply and direct apply:\nplan-file:\n%s\ndirect:\n%s", rel, normA, normB)
		}
	}
	zshrcPlan, _ := os.ReadFile(filepath.Join(homePlan, ".zshrc")) //nolint:gosec // test file
	if !strings.Contains(string(zshrcPlan), agentplacement.WrapperName) {
		t.Fatalf("plan-file apply did not install explicit shell_hook in .zshrc:\n%s", string(zshrcPlan))
	}
}

func TestPlacementPlanBindsAccountAndSystemHome(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	aliceHome := filepath.Join(root, "alice-home")
	agentHome := filepath.Join(root, "agent-home")
	wrongHome := filepath.Join(root, "wrong-home")
	for _, dir := range []string{aliceHome, agentHome, wrongHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	plan := planner.Plan{
		Topology: contract.TopologySeparate,
		Accounts: planner.Accounts{Agent: "agent-01"},
	}
	lookupAgent := func(name string) (*user.User, error) {
		if name == "agent-01" {
			return &user.User{Username: "agent-01", Uid: "502", Gid: "502", HomeDir: agentHome}, nil
		}
		return nil, user.UnknownUserError(name)
	}

	// Preview as alice with HOME=aliceHome must show agent-01's system home, not HOME.
	aliceUID := 501
	previewOpts := Options{
		Getenv: func(k string) string {
			if k == "HOME" {
				return aliceHome
			}
			return ""
		},
		AgentPlacement: &AgentPlacementHooks{UID: &aliceUID, LookupUser: lookupAgent},
	}
	gotPreviewHome, err := placementPlanHome(previewOpts, plan, false)
	if err != nil || gotPreviewHome != agentHome {
		t.Fatalf("preview home = (%q, %v), want %q", gotPreviewHome, err, agentHome)
	}

	// Preview when agent-01 does not exist yet must show /srv/accounts/agent-01, never caller's HOME.
	missingOpts := previewOpts
	missingOpts.AgentPlacement = &AgentPlacementHooks{
		UID:        &aliceUID,
		LookupUser: func(name string) (*user.User, error) { return nil, user.UnknownUserError(name) },
	}
	gotMissingHome, err := placementPlanHome(missingOpts, plan, false)
	if err != nil || gotMissingHome != "/srv/accounts/agent-01" {
		t.Fatalf("preview missing-account home = (%q, %v), want /srv/accounts/agent-01", gotMissingHome, err)
	}

	// Apply as alice (UID 501 != 502) must be refused with exit 2.
	if _, err := placementPlanHome(previewOpts, plan, true); ExitCodeFor(err) != contract.ExitRefused {
		t.Fatalf("other-account apply exit = %d (%v), want %d", ExitCodeFor(err), err, contract.ExitRefused)
	}

	// Apply as agent-01 (UID 502) with overridden HOME=wrongHome must bind to system agentHome.
	agentUID := 502
	overrideOpts := Options{
		Getenv: func(k string) string {
			if k == "HOME" {
				return wrongHome
			}
			return ""
		},
		AgentPlacement: &AgentPlacementHooks{UID: &agentUID, LookupUser: lookupAgent},
	}
	gotApplyHome, err := placementPlanHome(overrideOpts, plan, true)
	if err != nil || gotApplyHome != agentHome {
		t.Fatalf("apply home with overridden HOME = (%q, %v), want %q", gotApplyHome, err, agentHome)
	}
	if gotPreview, err := previewAccountHome(plan, overrideOpts); err != nil || gotPreview != agentHome {
		t.Fatalf("previewAccountHome = (%q, %v), want %q", gotPreview, err, agentHome)
	}

	// Default single-account export ("setup-user") and placementHome (used by
	// revert/verify/status) must also use the current UID's system home, not HOME.
	defaultPlan := planner.Plan{
		Topology: contract.TopologySingle,
		Accounts: planner.Accounts{Agent: "setup-user"},
	}
	overrideOpts.AgentPlacement.LookupUID = func(id string) (*user.User, error) {
		if id == "502" {
			return &user.User{Username: "agent-01", Uid: "502", Gid: "502", HomeDir: agentHome}, nil
		}
		return nil, user.UnknownUserIdError(502)
	}
	if got, err := placementHome(overrideOpts); err != nil || got != agentHome {
		t.Fatalf("placementHome with overridden HOME = (%q, %v), want %q", got, err, agentHome)
	}
	if got, err := placementPlanHome(overrideOpts, defaultPlan, true); err != nil || got != agentHome {
		t.Fatalf("default single apply home = (%q, %v), want %q", got, err, agentHome)
	}
	if got, err := placementPlanHome(overrideOpts, defaultPlan, false); err != nil || got != agentHome {
		t.Fatalf("default single preview home = (%q, %v), want %q", got, err, agentHome)
	}
	if got, err := previewAccountHome(defaultPlan, overrideOpts); err != nil || got != agentHome {
		t.Fatalf("default single previewAccountHome = (%q, %v), want %q", got, err, agentHome)
	}

	// If the system user database cannot resolve the current UID, never fall back
	// to HOME: stop with a refusal error across placement, default export, and preview.
	noSysOpts := Options{
		Getenv: func(k string) string {
			if k == "HOME" {
				return wrongHome
			}
			return ""
		},
		AgentPlacement: &AgentPlacementHooks{
			UID:        &agentUID,
			LookupUser: func(name string) (*user.User, error) { return nil, user.UnknownUserError(name) },
			LookupUID:  func(id string) (*user.User, error) { return nil, user.UnknownUserIdError(agentUID) },
		},
	}
	if got, err := systemAccountHome(noSysOpts); ExitCodeFor(err) != contract.ExitRefused {
		t.Fatalf("systemAccountHome without system entry = (%q, %v), want exit %d", got, err, contract.ExitRefused)
	}
	if got, err := placementPlanHome(noSysOpts, defaultPlan, true); ExitCodeFor(err) != contract.ExitRefused {
		t.Fatalf("default export apply without system entry = (%q, %v), want exit %d", got, err, contract.ExitRefused)
	}
	if got, err := previewAccountHome(defaultPlan, noSysOpts); ExitCodeFor(err) != contract.ExitRefused {
		t.Fatalf("default export preview without system entry = (%q, %v), want exit %d", got, err, contract.ExitRefused)
	}
}

func TestPlacementPlanFileRefusesOtherAccount(t *testing.T) {
	if runtime.GOOS != platform.Darwin && runtime.GOOS != platform.Linux {
		t.Skip("agent-placement engine runs on Linux and macOS")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "agents-only.toml")
	if err := os.WriteFile(cfgPath, []byte("purpose = 'agent-host'\n[accounts]\nsetup = 'alice'\nagent = 'agent-01'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(root, "plan.json")
	exp := execute(t, "plan", "--config", cfgPath, "--export-plan", planPath)
	if exp.err != nil {
		t.Skipf("native host not in platform registry: %v", exp.err)
	}
	aliceHome := filepath.Join(root, "alice-home")
	agentHome := filepath.Join(root, "agent-home")
	wrongHome := filepath.Join(root, "wrong-home")
	stateDir := filepath.Join(root, "alice-state")
	for _, dir := range []string{aliceHome, agentHome, wrongHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const personZshrc = "# alice own zshrc\n"
	if err := os.WriteFile(filepath.Join(aliceHome, ".zshrc"), []byte(personZshrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wrongHome, ".zshrc"), []byte(personZshrc), 0o600); err != nil {
		t.Fatal(err)
	}

	agentUID := os.Getuid()
	if agentUID == 0 {
		agentUID = 502
	}
	agentUIDStr := strconv.Itoa(agentUID)
	agentGIDStr := strconv.Itoa(os.Getgid())
	personUID := agentUID + 1
	personUIDStr := strconv.Itoa(personUID)

	lookupAgent := func(name string) (*user.User, error) {
		if name == "agent-01" {
			return &user.User{Username: "agent-01", Uid: agentUIDStr, Gid: agentGIDStr, HomeDir: agentHome}, nil
		}
		return nil, user.UnknownUserError(name)
	}

	// Preview as alice must show agent-01's system home, not alice's HOME.
	lookupAliceUID := func(id string) (*user.User, error) {
		if id == personUIDStr {
			return &user.User{Username: "alice", Uid: personUIDStr, Gid: personUIDStr, HomeDir: aliceHome}, nil
		}
		return nil, user.UnknownUserIdError(personUID)
	}
	var prevOut, prevErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"setup", "--unit", "agent-placement", "--plan-file", planPath,
	}, Options{
		Stdin:  strings.NewReader(""),
		Stdout: &prevOut,
		Stderr: &prevErr,
		Getenv: func(k string) string {
			if k == "HOME" {
				return aliceHome
			}
			return ""
		},
		Version: testVersion,
		AgentPlacement: &AgentPlacementHooks{
			UID:        &personUID,
			LookupUser: lookupAgent,
			LookupUID:  lookupAliceUID,
			Processes:  func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
		},
	}); err != nil {
		t.Fatalf("preview error: %v (stderr=%q)", err, prevErr.String())
	}
	if !strings.Contains(prevOut.String(), agentHome) || strings.Contains(prevOut.String(), aliceHome) {
		t.Fatalf("preview must show agent home %q and not caller home %q:\n%s", agentHome, aliceHome, prevOut.String())
	}

	// Apply as alice (UID 501) must be refused with exit 2 and write no files.
	var out, errOut bytes.Buffer
	applyErr := Execute(t.Context(), []string{
		"setup", "--unit", "agent-placement", "--plan-file", planPath, "--apply",
	}, Options{
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
		Getenv: func(k string) string {
			if k == "HOME" {
				return aliceHome
			}
			return ""
		},
		Version: testVersion,
		AgentPlacement: &AgentPlacementHooks{
			StateDir:   stateDir,
			UID:        &personUID,
			LookupUser: lookupAgent,
			LookupUID:  lookupAliceUID,
			Processes:  func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
		},
	})
	if got := ExitCodeFor(applyErr); got != contract.ExitRefused {
		t.Fatalf("other-account apply exit = %d, want %d (err=%v, stdout=%q, stderr=%q)",
			got, contract.ExitRefused, applyErr, out.String(), errOut.String())
	}
	if got, err := os.ReadFile(filepath.Join(aliceHome, ".zshrc")); err != nil || string(got) != personZshrc { //nolint:gosec // the test's own home
		t.Fatalf(".zshrc was modified on refused apply: %q (%v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(aliceHome, ".local", "bin", agentplacement.WrapperName)); !os.IsNotExist(err) {
		t.Fatalf("wrapper was created on refused apply: %v", err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("state dir was created on refused apply: %v", err)
	}

	// Apply, revert --apply, and resume as agent-01 with overridden
	// HOME=wrongHome must stop before reading or writing anything and tell the
	// person to restart with HOME set to agentHome. Read-only previews go on and
	// name the difference.
	lookupUID := func(id string) (*user.User, error) {
		if id == agentUIDStr {
			return &user.User{Username: "agent-01", Uid: agentUIDStr, Gid: agentGIDStr, HomeDir: agentHome}, nil
		}
		return nil, user.UnknownUserIdError(agentUID)
	}
	enginetest.SeedAccountBaseline(t, filepath.Join(agentHome, ".local", "state", kitFolderName, apJournalDirName))
	agentOptsWithHome := func(envHome string, stdout, stderr *bytes.Buffer) Options {
		return Options{
			Stdin:  strings.NewReader(""),
			Stdout: stdout,
			Stderr: stderr,
			Getenv: func(k string) string {
				if k == "HOME" {
					return envHome
				}
				return ""
			},
			Version: testVersion,
			AgentPlacement: &AgentPlacementHooks{
				UID:        &agentUID,
				LookupUser: lookupAgent,
				LookupUID:  lookupUID,
				Processes:  func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
			},
		}
	}
	wantMismatch := "HOME points to " + wrongHome + ", but the home of this account is " + agentHome + ". Start the command again with HOME set to " + agentHome + "."
	for _, args := range [][]string{
		{"setup", "--unit", "agent-placement", "--plan-file", planPath, "--apply"},
		{"agent-placement", "revert", "--apply"},
		{"resume", "--restore-only"},
	} {
		out.Reset()
		errOut.Reset()
		err := Execute(t.Context(), args, agentOptsWithHome(wrongHome, &out, &errOut))
		if ExitCodeFor(err) != contract.ExitRefused {
			t.Fatalf("%v with mismatched HOME exit = %d (%v), want %d", args, ExitCodeFor(err), err, contract.ExitRefused)
		}
		if !strings.Contains(errOut.String(), wantMismatch) {
			t.Fatalf("%v mismatch error = %q, want %q", args, errOut.String(), wantMismatch)
		}
	}
	if _, err := os.Stat(filepath.Join(agentHome, ".local", "bin", agentplacement.WrapperName)); !os.IsNotExist(err) {
		t.Fatalf("refused apply wrote wrapper to agentHome: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wrongHome, ".local", "bin", agentplacement.WrapperName)); !os.IsNotExist(err) {
		t.Fatalf("refused apply wrote wrapper to wrongHome: %v", err)
	}

	// Read-only preview with mismatched HOME goes on and names the difference.
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"setup", "--unit", "agent-placement", "--plan-file", planPath}, agentOptsWithHome(wrongHome, &out, &errOut)); err != nil {
		t.Fatalf("preview with mismatched HOME failed: %v (stderr=%q)", err, errOut.String())
	}
	if !strings.Contains(errOut.String(), "HOME points to "+wrongHome+", but the home of this account is "+agentHome) {
		t.Fatalf("preview did not name HOME mismatch on stderr:\n%s", errOut.String())
	}

	// Ordinary lifecycle with HOME == agentHome: preview -> apply -> verify -> undo.
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"setup", "--unit", "agent-placement", "--plan-file", planPath, "--apply"}, agentOptsWithHome(agentHome, &out, &errOut)); err != nil {
		t.Fatalf("agent apply failed: %v (stderr=%q)", err, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(agentHome, ".local", "bin", agentplacement.WrapperName)); err != nil {
		t.Fatalf("wrapper missing in real agent home: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"agent-placement", "verify"}, agentOptsWithHome(agentHome, &out, &errOut)); err != nil {
		t.Fatalf("agent verify failed: %v (stderr=%q)", err, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{"agent-placement", "revert", "--json"}, agentOptsWithHome(agentHome, &out, &errOut)); err != nil {
		t.Fatalf("agent revert preview failed: %v (stderr=%q)", err, errOut.String())
	}
	var revDoc agentPlacementRevertDocument
	if err := json.Unmarshal(out.Bytes(), &revDoc); err != nil {
		t.Fatalf("decode revert preview: %v (%s)", err, out.String())
	}
	if len(revDoc.Targets) == 0 || revDoc.Digest == "" {
		t.Fatalf("revert preview found nothing to undo: %+v", revDoc)
	}
	out.Reset()
	errOut.Reset()
	if err := Execute(t.Context(), []string{
		"agent-placement", "revert", "--apply", "--approve-plan", engine.ApprovalPhrase(revDoc.Digest),
	}, agentOptsWithHome(agentHome, &out, &errOut)); err != nil {
		t.Fatalf("agent revert apply failed: %v (stderr=%q)", err, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(agentHome, ".local", "bin", agentplacement.WrapperName)); !os.IsNotExist(err) {
		t.Fatalf("wrapper still present after revert: %v", err)
	}
}

// Revert names older placement journals with their place and says that this
// version does not undo them and that the version that wrote them can — both
// when there is nothing left in the real home and after it has undone the
// journal of the real home.
func TestAgentPlacementRevertNamesOlderJournalAlsoAfterRealUndo(t *testing.T) {
	if runtime.GOOS != platform.Darwin && runtime.GOOS != platform.Linux {
		t.Skip("agent-placement engine runs on Linux and macOS")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realHome := filepath.Join(root, "real-home")
	otherHome := filepath.Join(root, "other-home")
	activeState := filepath.Join(root, "active-state")
	for _, dir := range []string{realHome, otherHome, activeState} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(realHome, ".zshrc"), []byte("# keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	enginetest.SeedAccountBaseline(t, filepath.Join(activeState, kitFolderName, apJournalDirName))

	olderDefaultJournal := filepath.Join(realHome, ".local", "state", kitFolderName, apJournalDirName)
	olderOtherHomeJournal := filepath.Join(otherHome, ".local", "state", kitFolderName, apJournalDirName)
	for _, dir := range []string{olderDefaultJournal, olderOtherHomeJournal} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	run := func(envHome string, args ...string) result {
		t.Helper()
		var out, errOut bytes.Buffer
		err := Execute(t.Context(), args, Options{
			Stdin:       strings.NewReader(""),
			Stdout:      &out,
			Stderr:      &errOut,
			Version:     testVersion,
			accountHome: realHome,
			Getenv: func(k string) string {
				switch k {
				case homeEnv:
					return envHome
				case xdgStateHomeEnv:
					return activeState
				}
				return ""
			},
			AgentPlacement: &AgentPlacementHooks{
				OS:        runtime.GOOS,
				Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	// Ordinary lifecycle: preview -> apply -> verify.
	if r := run(realHome, "agent-placement", "plan", "--topology", "single"); r.err != nil {
		t.Fatalf("plan: %v (stderr=%q)", r.err, r.stderr)
	}
	if r := run(realHome, "agent-placement", "apply", "--topology", "single", "--apply"); r.err != nil {
		t.Fatalf("apply: %v (stderr=%q)", r.err, r.stderr)
	}
	if r := run(realHome, "agent-placement", "verify"); r.err != nil {
		t.Fatalf("verify: %v (stderr=%q)", r.err, r.stderr)
	}

	// Preview with another HOME ignores XDG_STATE_HOME, reads the real home's
	// default state folder (which has no recorded changes), refuses, and names
	// the older journal under the other HOME without undoing it.
	prevOther := run(otherHome, "agent-placement", "revert")
	if ExitCodeFor(prevOther.err) != contract.ExitRefused {
		t.Fatalf("revert preview with other HOME exit = %d (%v), want %d (stderr=%q)", ExitCodeFor(prevOther.err), prevOther.err, contract.ExitRefused, prevOther.stderr)
	}
	for _, want := range []string{
		"Note: HOME points to " + otherHome + ", but the home of this account is " + realHome,
		"no changes of agent-placement are recorded under " + realHome,
		olderOtherHomeJournal,
		"this version does not undo it; the version that wrote it can",
	} {
		if !strings.Contains(prevOther.stderr, want) {
			t.Fatalf("revert preview with other HOME stderr missing %q:\n%s", want, prevOther.stderr)
		}
	}

	// Preview and undo with real HOME use XDG_STATE_HOME for the active journal
	// AND still name the older default journal with its place and say this
	// version does not undo it.
	prevReal := run(realHome, "agent-placement", "revert")
	if prevReal.err != nil {
		t.Fatalf("revert preview: %v (stderr=%q)", prevReal.err, prevReal.stderr)
	}
	for _, want := range []string{
		olderDefaultJournal,
		"this version does not undo it; the version that wrote it can",
	} {
		if !strings.Contains(prevReal.stdout, want) {
			t.Fatalf("revert preview missing %q:\n%s", want, prevReal.stdout)
		}
	}
	undone := run(realHome, "agent-placement", "revert", "--apply", "--approve-plan", shownValue(t, prevReal))
	if undone.err != nil {
		t.Fatalf("revert apply: %v (stderr=%q)", undone.err, undone.stderr)
	}
	for _, want := range []string{
		"Reverted agent-placement:",
		olderDefaultJournal,
		"this version does not undo it; the version that wrote it can",
	} {
		if !strings.Contains(undone.stdout, want) {
			t.Fatalf("revert apply output missing %q:\n%s", want, undone.stdout)
		}
	}
	if _, err := os.Stat(filepath.Join(realHome, ".local", "bin", agentplacement.WrapperName)); !os.IsNotExist(err) {
		t.Fatalf("wrapper still exists after revert: %v", err)
	}
	// The older journal itself is untouched and still reported instead of "Nothing to undo".
	after := run(realHome, "agent-placement", "revert")
	if ExitCodeFor(after.err) != contract.ExitRefused {
		t.Fatalf("second revert exit = %d (%v), want %d", ExitCodeFor(after.err), after.err, contract.ExitRefused)
	}
	if strings.Contains(after.stdout+after.stderr, "Nothing to undo") ||
		!strings.Contains(after.stderr, olderDefaultJournal) ||
		!strings.Contains(after.stderr, "this version does not undo it; the version that wrote it can") {
		t.Fatalf("second revert did not report older journal:\nstdout=%s\nstderr=%s", after.stdout, after.stderr)
	}
}

func TestAgentPlacementIncrementalApplyAndRevertLifecycle(t *testing.T) {
	if runtime.GOOS != platform.Darwin && runtime.GOOS != platform.Linux {
		t.Skip("agent-placement engine runs on Linux and macOS")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	enginetest.SeedAccountBaseline(t, filepath.Join(stateDir, apJournalDirName))
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	origZshrc := "# keep me\nexport EDITOR=vim\n"
	if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte(origZshrc), 0o600); err != nil {
		t.Fatal(err)
	}

	launcher := "sync.service"
	launcherPath := filepath.Join(home, ".config", "systemd", "user", "sync.service.d", "50-wskit-agent-placement.conf")
	if runtime.GOOS == platform.Darwin {
		launcher = "/Applications/Example.app/Contents/MacOS/Example"
		launcherPath = filepath.Join(home, "Library", "LaunchAgents", "wskit.agent-placement.example.plist")
	}
	cfgPath := filepath.Join(root, "hook-and-launcher.toml")
	if err := os.WriteFile(cfgPath, []byte("topology = 'single'\n[agent_placement]\nshell_hook = true\nlaunchers = ['"+launcher+"']\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args ...string) result {
		t.Helper()
		var out, errOut bytes.Buffer
		err := Execute(t.Context(), args, Options{
			Stdin:  strings.NewReader(""),
			Stdout: &out,
			Stderr: &errOut,
			Getenv: func(k string) string {
				if k == "HOME" {
					return home
				}
				return ""
			},
			Version: testVersion,
			AgentPlacement: &AgentPlacementHooks{
				Home:      home,
				OS:        runtime.GOOS,
				StateDir:  stateDir,
				Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
			},
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	wrapper := filepath.Join(home, ".local", "bin", agentplacement.WrapperName)

	// 1. Apply #1 (single topology: wrapper only), then Apply #2 (no-op).
	if r := runCLI("agent-placement", "apply", "--topology", "single", "--apply"); r.err != nil {
		t.Fatalf("apply #1: %v (stderr=%q)", r.err, r.stderr)
	}
	if r := runCLI("agent-placement", "apply", "--topology", "single", "--apply"); r.err != nil {
		t.Fatalf("apply #2 (no-op): %v (stderr=%q)", r.err, r.stderr)
	}
	// 2. Apply #3 (incremental update adding shell_hook and launcher), then Apply #4 (no-op).
	if r := runCLI("agent-placement", "apply", "--config", cfgPath, "--apply"); r.err != nil {
		t.Fatalf("apply #3 (incremental): %v (stderr=%q)", r.err, r.stderr)
	}
	if r := runCLI("agent-placement", "apply", "--config", cfgPath, "--apply"); r.err != nil {
		t.Fatalf("apply #4 (no-op): %v (stderr=%q)", r.err, r.stderr)
	}
	if _, err := os.Stat(launcherPath); err != nil {
		t.Fatalf("launcher missing after incremental apply: %v", err)
	}

	// 3. Revert #1 must undo wrapper, hooks, AND launcher together.
	if r := runCLI("agent-placement", "revert", "--apply", "--approve-plan", shownValue(t, runCLI("agent-placement", "revert"))); r.err != nil {
		t.Fatalf("revert #1: %v (stderr=%q)", r.err, r.stderr)
	}
	for _, p := range []string{wrapper, launcherPath, filepath.Join(home, ".zprofile"), filepath.Join(home, ".profile"), filepath.Join(home, ".bashrc")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after revert #1: %v", p, err)
		}
	}
	gotZshrc, err := os.ReadFile(filepath.Join(home, ".zshrc")) //nolint:gosec // test file
	if err != nil || string(gotZshrc) != origZshrc {
		t.Fatalf(".zshrc after revert #1 = %q (err=%v), want %q", string(gotZshrc), err, origZshrc)
	}

	// 4. Revert #2 has nothing to do and leaves the filesystem untouched.
	if r := runCLI("agent-placement", "revert", "--apply"); r.err != nil || !strings.Contains(r.stdout, "Nothing to undo") {
		t.Fatalf("revert #2: %v (out=%q)", r.err, r.stdout)
	}
	if _, err := os.Stat(wrapper); !os.IsNotExist(err) {
		t.Fatalf("revert #2 recreated wrapper: %v", err)
	}
}

func TestAgentPlacementReadOnlyCommandsLeaveFilesystemUnchanged(t *testing.T) {
	if runtime.GOOS != platform.Darwin && runtime.GOOS != platform.Linux {
		t.Skip("agent-placement engine runs on Linux and macOS")
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "nonexistent-state")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	origZshrc := "# untouched\n"
	if err := os.WriteFile(filepath.Join(home, ".zshrc"), []byte(origZshrc), 0o600); err != nil {
		t.Fatal(err)
	}

	// HOME is the home of the account that the hooks name, as for a person in that
	// account: an apply into another home is refused.
	runWithHooks := func(hooks *AgentPlacementHooks, args ...string) result {
		t.Helper()
		var out, errOut bytes.Buffer
		err := Execute(t.Context(), args, Options{
			Stdin:  strings.NewReader(""),
			Stdout: &out,
			Stderr: &errOut,
			Getenv: func(k string) string {
				if k == "HOME" {
					return hooks.Home
				}
				return ""
			},
			Version:        testVersion,
			AgentPlacement: hooks,
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	baseHooks := &AgentPlacementHooks{
		Home:      home,
		OS:        runtime.GOOS,
		StateDir:  stateDir,
		Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
	}

	// Every read-only verb (and revert without a receipt) must not create stateDir.
	for _, tc := range []struct {
		args     []string
		wantCode contract.ExitCode
	}{
		{[]string{"agent-placement", "plan"}, contract.ExitDone},
		{[]string{"agent-placement", "status"}, contract.ExitDone},
		{[]string{"agent-placement", "status", "--json"}, contract.ExitDone},
		{[]string{"agent-placement", "verify"}, contract.ExitDriftFound},
		{[]string{"agent-placement", "explain"}, contract.ExitDone},
		{[]string{"agent-placement", "apply"}, contract.ExitDone},
		{[]string{"agent-placement", "revert"}, contract.ExitDone},
		{[]string{"agent-placement", "revert", "--apply"}, contract.ExitDone},
	} {
		r := runWithHooks(baseHooks, tc.args...)
		if ExitCodeFor(r.err) != tc.wantCode {
			t.Fatalf("%v exit = %d, want %d (out=%q stderr=%q err=%v)",
				tc.args, ExitCodeFor(r.err), tc.wantCode, r.stdout, r.stderr, r.err)
		}
		if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
			t.Fatalf("%v created stateDir %s", tc.args, stateDir)
		}
		if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
			t.Fatalf("%v created .local inside home", tc.args)
		}
	}

	// Even when a journal already holds a receipt, revert preview (exit 0) and
	// status must not create a missing stateDir.
	appliedHome := filepath.Join(root, "applied-home")
	appliedState := filepath.Join(root, "applied-state")
	enginetest.SeedAccountBaseline(t, filepath.Join(appliedState, apJournalDirName))
	if err := os.MkdirAll(appliedHome, 0o700); err != nil {
		t.Fatal(err)
	}
	r := runWithHooks(&AgentPlacementHooks{
		Home:      appliedHome,
		OS:        runtime.GOOS,
		StateDir:  appliedState,
		Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
	}, "agent-placement", "apply", "--apply")
	if r.err != nil {
		t.Fatalf("seed apply: %v (stderr=%q)", r.err, r.stderr)
	}

	missingState := filepath.Join(root, "still-missing-state")
	previewHooks := &AgentPlacementHooks{
		Home:       appliedHome,
		OS:         runtime.GOOS,
		StateDir:   missingState,
		JournalDir: filepath.Join(appliedState, apJournalDirName),
		Processes:  func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
	}
	for _, args := range [][]string{
		{"agent-placement", "status"},
		{"agent-placement", "revert"},
	} {
		r = runWithHooks(previewHooks, args...)
		if r.err != nil {
			t.Fatalf("%v with existing journal: %v (stderr=%q)", args, r.err, r.stderr)
		}
		if _, err := os.Stat(missingState); !os.IsNotExist(err) {
			t.Fatalf("%v created missing stateDir %s", args, missingState)
		}
	}
}
