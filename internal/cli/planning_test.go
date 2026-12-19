package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
)

func TestPlanningCommands(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		errOut.Reset()
		return Execute(t.Context(), args, Options{
			Stdout: &out, Stderr: &errOut, Getenv: func(name string) string {
				if name == "XDG_STATE_HOME" {
					return dir
				}
				return ""
			},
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
