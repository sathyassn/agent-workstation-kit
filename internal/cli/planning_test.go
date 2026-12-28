package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/conductor"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
)

// Every command that `wskit next` prints is one that wskit takes, for each part and
// each source of the plan.
func TestNextNamesCommandsThatSetupTakes(t *testing.T) {
	h, l := newRecoveryHome(t), newSetupLab(t)
	account := h.options(h.table.Spawn())
	account.setup = &setupHooks{account: "lab", sel: l.opts.setup.sel}
	// The other parts of the machine refuse a preview without the baseline.
	l.want(t, contract.ExitDone, "applied and checked", "baseline", "apply", "--apply", "--approve-plan",
		l.preview(t, "baseline", "apply").ApprovalPhrase)
	// The parts of the account only have to take the command. A cancelled command
	// starts no program of this machine.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	file := filepath.Join(t.TempDir(), "a plan.json")
	for _, system := range []string{"ubuntu-26.04", "macos-26"} {
		for _, id := range contract.AllUnitIDs() {
			p, err := planner.Build(t.Context(), planner.Config{}, planner.Selectors{Platform: system, FormFactor: contract.FormFactorFixed, Units: []contract.UnitID{id}})
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			writeLabFile(t, file, string(data))
			p.PreviewOnly = false // as if this were the machine
			progress := conductor.Progress{Units: map[contract.UnitID]contract.Outcome{}, Gates: map[planner.GateID]contract.Outcome{}}
			for _, phase := range p.Phases {
				if phase.Gate != nil {
					progress.Gates[*phase.Gate] = contract.OutcomeVerified
				}
			}
			planned := false
			for _, u := range p.Units {
				if u.ID != id {
					progress.Units[u.ID] = contract.OutcomeVerified
				} else {
					planned = u.Outcome == nil
				}
			}
			for _, source := range []conductor.Source{{}, {ConfigFile: l.config}, {PlanFile: file}} {
				n := conductor.Next(p, progress, source)
				if named := n.Unit != nil && *n.Unit == id; named != planned {
					t.Fatalf("%s on %s: planned %t, next is %+v", id, system, planned, n)
				}
				if !planned { // the plan leaves the part out on this system
					continue
				}
				argv, opts, ctx := n.PreviewArgv, account, cancelled
				if n.Root {
					if argv = n.Handover.Command.Argv; len(argv) < 3 || argv[0] != "sudo" || argv[1] != stagedExecutable {
						t.Errorf("%s on %s: the step of an administrator is %q", id, system, argv)
						continue
					}
					argv, opts, ctx = argv[1:], l.opts, t.Context()
				} else if !slices.Equal(n.ApplyArgv, append(slices.Clone(argv), "--"+flagApply)) {
					t.Errorf("%s on %s: preview %q, apply %q", id, system, argv, n.ApplyArgv)
				}
				var out lockedBuffer
				opts.Stdout, opts.Stderr = &out, &out
				err := Execute(ctx, argv[1:], opts)
				var e *Error
				if errors.As(err, &e) && (e.Class == ClassUsage || e.Rule == ruleDoctorReadOnly) {
					t.Errorf("%s on %s: %q is refused: %v", id, system, argv, err)
				}
				if _, connected := l.parts.Parts[id]; connected && err != nil {
					t.Errorf("%s on %s: %q: %v\n%s", id, system, argv, err, out.String())
				}
			}
		}
	}
}

func TestPlanningCommands(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		errOut.Reset()
		return Execute(t.Context(), args, Options{
			Stdout: &out, Stderr: &errOut, Getenv: func(name string) string {
				switch name {
				case "XDG_STATE_HOME":
					return dir
				case homeEnv:
					return dir // the home of the account
				}
				return ""
			},
			accountHome: dir,
		})
	}
	freshCode := ExitCodeFor(run("next", "--json"))
	freshJSON := out.String()
	path := filepath.Join(dir, "plan for review.json")
	if err := run("plan", "--platform", "ubuntu-24.04", "--form-factor", "portable", "--export-plan", path, "--json"); err != nil {
		t.Fatalf("plan export: %v (%s)", err, out.String())
	}
	p, err := planner.Decode(out.Bytes())
	if err != nil || p.FormFactor != contract.FormFactorPortable {
		t.Fatalf("decode CLI preview: %v", err)
	}
	exported, err := os.ReadFile(path) //nolint:gosec // test-owned temporary export
	if err != nil || string(exported) != out.String() {
		t.Fatalf("exported plan differs from stdout: %v", err)
	}
	if err := run("plan", "--platform", "ubuntu-24.04", "--export-plan", path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing exported plan replaced or unexpected error: %v", err)
	}
	if err := run("plan", "--plan-file", path, "--json"); err != nil || out.String() != string(exported) {
		t.Fatalf("inspect exported plan: %v", err)
	}
	for _, args := range [][]string{{"next", "--json"}, {"next", "--json", "--plan-file", path}} {
		err := run(args...)
		if ExitCodeFor(err) != contract.ExitPersonMustAct || errOut.Len() != 0 {
			t.Fatalf("next exit code = %d, stderr=%q", ExitCodeFor(err), errOut.String())
		}
		var next contract.Next
		if err := json.Unmarshal(out.Bytes(), &next); err != nil {
			t.Fatal(err)
		}
		if next.Gate == nil || *next.Gate != "recovery" || next.Handover == nil || !next.Root ||
			len(next.Handover.Verify.Argv) != 0 || next.RunID != contract.RunID(string(p.Digest)[:32]) {
			t.Fatalf("next returned %+v", next)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := run("next", "--json", "--plan-file", path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit missing export: %v", err)
	}
	if err := run("next", "--json"); ExitCodeFor(err) != freshCode || out.String() != freshJSON {
		t.Fatalf("next with a missing saved export differs from a fresh next: %v\n%s", err, out.String())
	}
}

func TestApplyRefusesPreviewSelectors(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"setup", "--apply", "--platform", "ubuntu-24.04", "--json"},
		{"shell", "apply", "--platform=ubuntu-24.04", "--json"},
		{"--form-factor", "portable", "setup", "--apply", "--json"},
		{"--platform=", "setup", "--apply", "--json"},
		{"plan", "--apply", "--platform", "ubuntu-24.04", "--json"},
	} {
		got := execute(t, args...)
		var refusal contract.CLIError
		if err := json.Unmarshal([]byte(got.stdout), &refusal); err != nil {
			t.Fatalf("%v did not return a JSON refusal: %v", args, err)
		}
		if refusal.Code != contract.ExitRefused || refusal.Rule == nil || *refusal.Rule != "preview-selectors" {
			t.Fatalf("%v returned %+v", args, refusal)
		}
	}
}

func TestPlanRefusesAnExportInsideTheKit(t *testing.T) {
	t.Parallel()
	got := execute(t, "plan", "--platform", "ubuntu-24.04", "--export-plan", "unexpected-plan.json", "--json")
	if ExitCodeFor(got.err) != contract.ExitRefused || !strings.Contains(got.stdout, "private-plan-location") {
		t.Fatalf("export was not refused: %s %v", got.stdout, got.err)
	}
}

func TestPlanConfigurationAndNamedUnits(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "planning.toml")
	content := "purpose = 'agent-host'\ntier = 'minimal'\ntopology = 'single'\nremove = ['vpn']\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got := execute(t, "plan", "--config", path, "--platform", "ubuntu-24.04", "--purpose", "developer", "--unit", "shell", "--unit", "vpn", "--json")
	if got.err != nil {
		t.Fatalf("plan: %v (%s)", got.err, got.stdout)
	}
	p, err := planner.Decode([]byte(got.stdout))
	if err != nil || p.Purpose != planner.Developer || p.Tier != planner.Minimal || p.InputDigests["config"] == "" {
		t.Fatalf("configuration precedence or digest failed: %v", err)
	}
	for _, u := range p.Units {
		if u.ID == contract.UnitVPN && (u.Outcome == nil || !strings.Contains(u.Reason, "Removed")) {
			t.Errorf("removal was ignored: %+v", u)
		}
	}
}

// When the system cannot name the account's home, plan --export-plan still
// exports the plan, skips writing last-plan.json, and says so in one sentence.
func TestPlanExportSkipsLastPlanPointerWithoutSystemHome(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	xdgState := filepath.Join(dir, "xdg-state")
	exportPath := filepath.Join(dir, "exported-plan.json")
	var out, errOut bytes.Buffer
	err = Execute(t.Context(), []string{
		"plan", "--platform", "ubuntu-24.04", "--export-plan", exportPath, "--json",
	}, Options{
		Stdout: &out,
		Stderr: &errOut,
		Getenv: func(k string) string {
			if k == xdgStateHomeEnv {
				return xdgState
			}
			return ""
		},
		AgentPlacement: &AgentPlacementHooks{
			LookupUID: func(string) (*user.User, error) {
				return nil, user.UnknownUserIdError(0)
			},
		},
	})
	if err != nil {
		t.Fatalf("plan --export-plan without system home: %v (stderr=%q)", err, errOut.String())
	}
	exported, err := os.ReadFile(exportPath) //nolint:gosec // test-owned temporary export
	if err != nil || string(exported) != out.String() {
		t.Fatalf("exported plan missing or differs from stdout: err=%v", err)
	}
	pointer := filepath.Join(xdgState, kitFolderName, lastPlanFile)
	if _, err := os.Stat(pointer); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("last-plan pointer was written at %s: %v", pointer, err)
	}
	if !strings.Contains(errOut.String(), "without writing "+lastPlanFile) {
		t.Fatalf("stderr did not note skipped pointer: %q", errOut.String())
	}
}
