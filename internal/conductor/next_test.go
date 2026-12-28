package conductor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
)

func buildPlan(t *testing.T, c planner.Config, s planner.Selectors) planner.Plan {
	t.Helper()
	p, err := planner.Build(t.Context(), c, s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPortableDeveloperReachesAgentStage(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"ubuntu-24.04", "macos-26"} {
		t.Run(platform, func(t *testing.T) {
			p := buildPlan(t, planner.Config{}, planner.Selectors{
				Platform: platform, FormFactor: contract.FormFactorPortable,
			})
			progress := Progress{Units: map[contract.UnitID]contract.Outcome{}, Gates: map[planner.GateID]contract.Outcome{}}
			for _, phase := range p.Phases {
				switch {
				case phase.Gate != nil && (*phase.Gate == planner.GateAccess || *phase.Gate == planner.GateSession):
					if phase.Outcome == nil || *phase.Outcome != contract.OutcomeSkipped {
						t.Errorf("unneeded gate active: %s", *phase.Gate)
					}
				case phase.Stage != nil && (*phase.Stage == contract.StageRemote || *phase.Stage == contract.StageServices):
					if phase.Outcome == nil || *phase.Outcome != contract.OutcomeSkipped {
						t.Errorf("unneeded stage active: %s", *phase.Stage)
					}
				}
			}
			for range len(p.Units) {
				n := Next(p, progress, Source{})
				switch {
				case n.Gate != nil && *n.Gate == string(planner.GateRecovery):
					if n.Handover == nil || !strings.Contains(n.Handover.Step, "disk encryption") {
						t.Fatalf("portable recovery gate must require encryption: %+v", n)
					}
					progress.Gates[planner.GateRecovery] = contract.OutcomeVerified
				case n.Stage != nil && *n.Stage == contract.StageAgent:
					if n.Unit == nil || n.Root {
						t.Fatalf("agent stage issued a root action: %+v", n)
					}
					return
				case n.Gate != nil || n.Unit == nil:
					t.Fatalf("unexpected step before S6: %+v", n)
				default:
					progress.Units[*n.Unit] = contract.OutcomeVerified
				}
			}
			t.Fatal("conductor never reached the agent stage")
		})
	}
}

func TestPortableDoctorWaitsForRecovery(t *testing.T) {
	t.Parallel()
	p := buildPlan(t, planner.Config{}, planner.Selectors{
		Platform: "ubuntu-24.04", FormFactor: contract.FormFactorPortable,
		Units: []contract.UnitID{contract.UnitDoctor},
	})
	n := Next(p, Progress{}, Source{})
	if n.Gate == nil || *n.Gate != string(planner.GateRecovery) || n.Unit != nil ||
		n.Handover == nil || n.Handover.Status != contract.HandoverOpen ||
		!strings.Contains(n.Handover.Step, "disk encryption") {
		t.Fatalf("want an open disk encryption hand-over before doctor, got %+v", n)
	}
	progress := Progress{Gates: map[planner.GateID]contract.Outcome{
		planner.GateRecovery: contract.OutcomeVerified,
	}}
	n = Next(p, progress, Source{})
	if n.Unit == nil || *n.Unit != contract.UnitDoctor {
		t.Fatalf("want doctor after recovery verification, got %+v", n)
	}
}

func TestRemoteOrderingAndDisarm(t *testing.T) {
	t.Parallel()
	p := buildPlan(t, planner.Config{Purpose: planner.AgentHost, Tier: planner.Full},
		planner.Selectors{Platform: "ubuntu-26.04"})
	progress := Progress{Units: map[contract.UnitID]contract.Outcome{}, Gates: map[planner.GateID]contract.Outcome{}}
	var seen []string
	for range len(p.Phases) + len(p.Units) {
		n := Next(p, progress, Source{})
		switch {
		case n.Gate != nil:
			seen = append(seen, *n.Gate)
			progress.Gates[planner.GateID(*n.Gate)] = contract.OutcomeVerified
		case n.Unit != nil:
			seen = append(seen, n.Unit.String())
			progress.Units[*n.Unit] = contract.OutcomeVerified
		default:
			for _, ordered := range [][2]string{
				{"packages", "access"}, {"access", "mesh-vpn"}, {"mesh-vpn", "firewall"},
				{"firewall", "ssh"}, {"ssh", "s5-disarm"}, {"s5-disarm", "vpn"}, {"s5-disarm", "remote-desktop"},
			} {
				a, b := slices.Index(seen, ordered[0]), slices.Index(seen, ordered[1])
				if a < 0 || b <= a {
					t.Errorf("want %s before %s in %v", ordered[0], ordered[1], seen)
				}
			}
			if n.Outcome == nil || *n.Outcome != contract.OutcomeVerified {
				t.Errorf("completed plan returned %+v", n)
			}
			return
		}
	}
	t.Fatal("conductor never completed")
}

func TestNextGolden(t *testing.T) {
	t.Parallel()
	p := buildPlan(t, planner.Config{}, planner.Selectors{Platform: "ubuntu-24.04",
		Units: []contract.UnitID{contract.UnitShell}})
	user := buildPlan(t, planner.Config{}, planner.Selectors{Platform: "ubuntu-24.04",
		Units: []contract.UnitID{contract.UnitBrowserTunnel}})
	// Exercise the native command shapes without depending on the test host.
	nativeRoot := p
	nativeRoot.PreviewOnly = false
	user.PreviewOnly = false
	recoveryVerified := map[planner.GateID]contract.Outcome{planner.GateRecovery: contract.OutcomeVerified}
	for _, tc := range []struct {
		name  string
		plan  planner.Plan
		gates map[planner.GateID]contract.Outcome
	}{
		{"planner-recovery", p, nil},
		{"planner-root", p, recoveryVerified},
		{"planner-root-staged", nativeRoot, recoveryVerified},
		{"planner-user", user, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Spaces and shell syntax must stay inside one path argument.
			const file = "/tmp/plan (review).json"
			got := Next(tc.plan, Progress{RunID: "run-fixture", Gates: tc.gates}, Source{PlanFile: file})
			data, err := json.MarshalIndent(got, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, '\n')
			path := filepath.Join("..", "..", "testdata", "json", "next", "valid", tc.name+".json")
			if os.Getenv("WSKIT_UPDATE_GOLDEN") == "1" {
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path) //nolint:gosec // fixed fixture directory and table entries
			if err != nil || string(data) != string(want) {
				t.Fatalf("fixture %s differs: %v\n%s", tc.name, err, data)
			}
			if tc.name != "planner-user" && got.Unit != nil && !slices.Contains(got.PreviewArgv, file) {
				t.Errorf("the preview split the path: %v", got.PreviewArgv)
			}
			if got.Root && (len(got.ApplyArgv) != 0 || got.Handover == nil) {
				t.Errorf("root action must be a hand-over: %+v", got)
			}
		})
	}
}

// A plan does not hold the options of the parts, so nothing is applied with others
// than those that a person chose.
func TestNextOfAPlanWithAConfiguration(t *testing.T) {
	t.Parallel()
	const file = "/tmp/plan (review).json"
	for unit, want := range map[contract.UnitID][]string{
		contract.UnitBrowserTunnel:  nil,
		contract.UnitAgentPlacement: {program, "setup", optionUnit, "agent-placement", optionPlanFile, file, optionApply},
	} {
		p := buildPlan(t, planner.Config{}, planner.Selectors{Platform: "ubuntu-24.04", Units: []contract.UnitID{unit}})
		p.PreviewOnly = false
		p.InputDigests[planner.InputConfig] = p.Digest
		progress := Progress{Units: map[contract.UnitID]contract.Outcome{}, Gates: map[planner.GateID]contract.Outcome{planner.GateRecovery: contract.OutcomeVerified}}
		for _, u := range p.Units {
			if u.ID != unit {
				progress.Units[u.ID] = contract.OutcomeVerified
			}
		}
		n := Next(p, progress, Source{PlanFile: file})
		if n.Unit == nil || *n.Unit != unit || !slices.Equal(n.ApplyArgv, want) || (len(n.BlockedBy) == 0) != (want != nil) {
			t.Errorf("%s: %+v", unit, n)
		}
	}
}

func TestNextUsesPlanningConfigAndBlocksPreviewApply(t *testing.T) {
	t.Parallel()
	p := buildPlan(t, planner.Config{}, planner.Selectors{Platform: "ubuntu-24.04",
		Units: []contract.UnitID{contract.UnitBrowserTunnel}})
	const config = "/tmp/planning config.toml"
	source := Source{ConfigFile: config}
	preview := Next(p, Progress{}, source)
	if len(preview.ApplyArgv) != 0 || len(preview.BlockedBy) == 0 {
		t.Fatalf("preview plan supplied apply guidance: %+v", preview)
	}
	p.PreviewOnly = false // simulate a native selection without using host facts
	action := Next(p, Progress{}, source)
	for _, argv := range [][]string{action.PreviewArgv, action.ApplyArgv} {
		i := slices.Index(argv, "--config")
		if i < 0 || i+1 >= len(argv) || argv[i+1] != config {
			t.Errorf("configuration missing from argv: %v", argv)
		}
	}
}
