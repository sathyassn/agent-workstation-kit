package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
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

func TestAgentPlacementCLILifecycleAndExplicitMove(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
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

	// 9. Revert preview leaves files intact; revert --apply removes wrapper
	// and restores original .zshrc lines.
	// Re-apply cleanly from original state in a fresh subdirectory to verify
	// revert restores the original .zshrc after apply.
	r = runCLI("agent-placement", "revert", "--topology", "separate")
	if r.err != nil || !strings.Contains(r.stdout, apRevertPreview) {
		t.Fatalf("revert preview: err=%v out=%q", r.err, r.stdout)
	}
	if _, err := os.Stat(wrapper); err != nil {
		t.Fatalf("revert preview removed wrapper: %v", err)
	}

	// JSON apply + revert check on a fresh account folder so receipt is the initial apply.
	freshHome := filepath.Join(root, "fresh-home")
	freshState := filepath.Join(root, "fresh-state")
	if err := os.MkdirAll(freshHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(freshHome, ".zshrc"), []byte(userZshrc), 0o600); err != nil {
		t.Fatal(err)
	}
	hooks.Home = freshHome
	hooks.StateDir = freshState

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

	r = runCLI("agent-placement", "revert", "--apply")
	if r.err != nil || !strings.Contains(r.stdout, "Reverted agent-placement") {
		t.Fatalf("revert --apply: err=%v out=%q stderr=%q", r.err, r.stdout, r.stderr)
	}
	if _, err := os.Stat(filepath.Join(freshHome, ".local", "bin", agentplacement.WrapperName)); !os.IsNotExist(err) {
		t.Fatalf("wrapper still exists after revert: %v", err)
	}
	gotZshrc, err := os.ReadFile(filepath.Join(freshHome, ".zshrc")) //nolint:gosec // test file
	if err != nil || string(gotZshrc) != userZshrc {
		t.Fatalf(".zshrc after revert = %q (err=%v), want %q", string(gotZshrc), err, userZshrc)
	}
}
