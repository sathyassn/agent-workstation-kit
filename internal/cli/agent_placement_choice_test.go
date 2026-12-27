package cli

import (
	"encoding/json"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
)

const choiceFile = ".local/state/agent-workstation-kit/" + apChoiceFile

// applyAgain is an apply without options.
var applyAgain = []string{"agent-placement", "apply", "--apply"}

// inPlaceWithoutOptions proves that the commands after an apply for an account that
// only agents use need no option.
func inPlaceWithoutOptions(t *testing.T, h *recoveryHome) {
	t.Helper()
	h.unchanged(t, func() {
		says(t, h.ok(t, statusPlacement...), "agent-placement: applied")
		h.ok(t, "agent-placement", "verify")
		h.ok(t, "agent-placement", "verify", "--move")
		says(t, h.ok(t, "agent-placement", "plan"), "no file changes needed")
	})
}

// The part remembers the options of its last apply.
func TestPlacementRemembersItsOptions(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	inPlaceWithoutOptions(t, h)

	// An apply without options keeps the hook.
	with := h.read(t, ".zshrc")
	h.ok(t, applyAgain...)
	if got := h.read(t, ".zshrc"); got != with {
		t.Errorf("an apply without options changed .zshrc:\n%s", got)
	}
	inPlaceWithoutOptions(t, h)

	// An option still wins, and a later apply is the one to remember.
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, nil, "agent-placement", "verify", "--topology", "single")
	})
	h.ok(t, "agent-placement", "apply", "--topology", "single", "--apply")
	if got := h.read(t, ".zshrc"); got != recoveryZshrc {
		t.Errorf(".zshrc = %q, want it without the hook", got)
	}
	inPlaceWithoutOptions(t, h)
}

// Launchers and an explicit hook setting come from a configuration file. They are
// remembered too.
func TestPlacementRemembersItsConfiguration(t *testing.T) {
	h := newRecoveryHome(t)
	h.write(t, "wskit.toml", "[agent_placement]\nshell_hook = true\n")
	h.ok(t, "agent-placement", "apply", "--config", h.path("wskit.toml"), "--apply")
	inPlaceWithoutOptions(t, h)
	says(t, h.read(t, choiceFile), `"topology":"single"`, `"shell_hook":true`)
}

// After an undo the choice is gone with the change.
func TestPlacementForgetsAnUndoneChoice(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	h.ok(t, h.approved(t, undoPlacement)...)
	h.ok(t, applyAgain...)
	if got := h.read(t, ".zshrc"); got != recoveryZshrc {
		t.Errorf("an undone choice came back: .zshrc = %q", got)
	}
}

// An earlier version kept no options, and a cut-off command may not get to it. Then
// the block in the startup files shows the choice.
func TestPlacementReadsTheChoiceFromTheStartupFiles(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *recoveryHome){
		"no record": func(t *testing.T, h *recoveryHome) {
			t.Helper()
			if err := os.Remove(h.path(choiceFile)); err != nil {
				t.Fatal(err)
			}
		},
		"damaged record": func(t *testing.T, h *recoveryHome) {
			t.Helper()
			h.write(t, choiceFile, "{")
		},
		"record of another run": func(t *testing.T, h *recoveryHome) {
			t.Helper()
			h.write(t, choiceFile, `{"schema_version":1,"run_id":"another","topology":"single"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.ok(t, applyPlacement...)
			prepare(t, h)
			inPlaceWithoutOptions(t, h)
		})
	}
}

// askedAgain is what every command says that does not know the options.
var askedAgain = []string{"cannot tell with which options", "--topology separate", "--config FILE"}

// notLookedAt is what status, verify and doctor say then: these two they did not check.
var notLookedAt = []string{"did not check whether the hook is still in the startup files", "did not look for shells outside the agent-work ceiling"}

// reportsWithoutOptions proves for a part in place, whose options nothing holds, that
// each command that only reads reports what it can, names what it cannot tell and
// changes nothing, and that each command that changes something asks first.
func reportsWithoutOptions(t *testing.T, h *recoveryHome) {
	t.Helper()
	unknown := slices.Concat(askedAgain, notLookedAt)
	h.unchanged(t, func() {
		status := h.ok(t, statusPlacement...)
		says(t, status, append([]string{"agent-placement: applied, but not fully checked\n", "not known: "}, unknown...)...)
		if strings.Contains(status, "drift") {
			t.Errorf("status names a change that nobody made:\n%s", status)
		}
		data := h.ok(t, append(slices.Clone(statusPlacement), "--json")...)
		validateJSON(t, compileSchema(t, "status"), []byte(data))
		var doc unitStatusDocument
		if err := json.Unmarshal([]byte(data), &doc); err != nil {
			t.Fatal(err)
		}
		if !doc.Applied || len(doc.Drift) != 0 || doc.LastReceipt == nil {
			t.Errorf("status --json = %+v, want applied without a change", doc)
		}
		says(t, doc.NotKnown, unknown...)

		verify := h.fails(t, contract.ExitPersonMustAct, nil, "agent-placement", "verify").stdout
		says(t, verify, append([]string{"deferred", "PASS agent-placement-wrapper", "FAIL agent-placement-options: "}, unknown...)...)
		if strings.Contains(verify, "agent-placement-file") {
			t.Errorf("verify judges the files although it did not look for the hook:\n%s", verify)
		}

		for _, args := range [][]string{{"agent-placement", "plan"}, {"agent-placement", "apply"}} {
			out := h.ok(t, args...)
			says(t, out, append([]string{"Changes:\n  not known\n", "blocked: "}, askedAgain...)...)
			for _, guess := range []string{"no file changes needed", "Setting ", "  remove ", "  create ", "  replace "} {
				if strings.Contains(out, guess) {
					t.Errorf("%v guesses: it says %q\n%s", args, guess, out)
				}
			}
		}
		var plan unitPlanDocument
		if err := json.Unmarshal([]byte(h.ok(t, "agent-placement", "plan", "--json")), &plan); err != nil {
			t.Fatal(err)
		}
		if len(plan.Changes) != 0 || len(plan.BlockedBy) != 1 {
			t.Errorf("plan --json has the changes %v and is blocked by %q", plan.Changes, plan.BlockedBy)
		}

		explain := h.run("agent-placement", "explain")
		if explain.err != nil {
			t.Errorf("explain: %v", explain.err)
		}
		says(t, explain.stderr, append([]string{"the defaults, not those of this account"}, askedAgain...)...)

		wantHealth(t, h.asked(t, contract.UnitAgentPlacement), health.WaitsForPerson, unknown...)
		h.ok(t, undoPlacement...)

		for _, args := range [][]string{applyAgain, {"agent-placement", "verify", "--move"}} {
			h.fails(t, contract.ExitRefused, askedAgain, args...)
		}
	})
}

// The journal does not hold the launchers or an explicit hook setting. Without the
// record of the options, as after an apply of an earlier version, a command that
// changes something asks for them again. The others report the rest. An undo needs
// none.
func TestPlacementAsksForOptionsItCannotKnow(t *testing.T) {
	launcher, other := "sync.service", "backup.service"
	if runtime.GOOS == "darwin" {
		launcher, other = "/Applications/Sync.app/Contents/MacOS/Sync", "/Applications/Backup.app/Contents/MacOS/Backup"
	}
	for name, config := range map[string]string{
		"launcher":         "topology = 'separate'\n[agent_placement]\nlaunchers = ['" + launcher + "']\n",
		"two launchers":    "topology = 'separate'\n[agent_placement]\nlaunchers = ['" + launcher + "', '" + other + "']\n",
		"no hook, a guess": "topology = 'separate'\n[agent_placement]\nshell_hook = false\n",
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.write(t, "wskit.toml", config)
			withConfig := []string{"agent-placement", "apply", "--config", h.path("wskit.toml"), "--apply"}
			h.ok(t, withConfig...)
			whole := h.read(t, choiceFile)
			for _, damage := range []string{"", "{", whole[:len(whole)/2]} {
				h.write(t, choiceFile, damage)
				reportsWithoutOptions(t, h)
			}
			h.unchanged(t, func() {
				if out := h.ok(t, "agent-placement", "status", "--config", h.path("wskit.toml")); strings.Contains(out, "not known") {
					t.Errorf("status does not know the options that it got:\n%s", out)
				}
			})
			h.ok(t, withConfig...)
			inPlaceWithoutOptions(t, h)
			if err := os.Remove(h.path(choiceFile)); err != nil {
				t.Fatal(err)
			}
			reportsWithoutOptions(t, h)
			h.ok(t, h.approved(t, undoPlacement)...)
			if got := h.read(t, ".zshrc"); got != recoveryZshrc {
				t.Errorf("after the undo: .zshrc = %q", got)
			}
		})
	}
}

// A file that somebody changed is still named when nothing holds the options.
func TestPlacementWithoutItsOptionsNamesAChange(t *testing.T) {
	h := newRecoveryHome(t)
	h.write(t, "wskit.toml", "topology = 'separate'\n[agent_placement]\nshell_hook = false\n")
	h.ok(t, "agent-placement", "apply", "--config", h.path("wskit.toml"), "--apply")
	if err := os.Remove(h.path(choiceFile)); err != nil {
		t.Fatal(err)
	}
	h.write(t, wrapperFile, h.read(t, wrapperFile)+"# mine\n")
	unknown := slices.Concat(askedAgain, notLookedAt)
	h.unchanged(t, func() {
		says(t, h.ok(t, statusPlacement...), append([]string{"agent-placement: drifted", "drift " + h.path(wrapperFile)}, unknown...)...)
		says(t, h.fails(t, contract.ExitDriftFound, nil, "agent-placement", "verify").stdout,
			append([]string{"stale", "FAIL agent-placement-file: " + h.path(wrapperFile)}, unknown...)...)
		wantHealth(t, h.asked(t, contract.UnitAgentPlacement), health.Changed, append([]string{h.path(wrapperFile)}, unknown...)...)
	})
}

// Without the options nobody knows whether the hook belongs in the startup files. So
// when somebody deleted it, no command says that everything is as the apply left it.
func TestPlacementWithoutItsOptionsDoesNotVouchForTheHook(t *testing.T) {
	launcher := "sync.service"
	if runtime.GOOS == "darwin" {
		launcher = "/Applications/Sync.app/Contents/MacOS/Sync"
	}
	for name, tc := range map[string]struct {
		config string
		// created are the startup files that only the apply made, and that go away.
		created []string
	}{
		"deleted from every file":              {"topology = 'separate'\n", []string{".zprofile", ".profile", ".bashrc"}},
		"deleted from one file, with launcher": {"topology = 'separate'\n[agent_placement]\nlaunchers = ['" + launcher + "']\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.write(t, "wskit.toml", tc.config)
			h.ok(t, "agent-placement", "apply", "--config", h.path("wskit.toml"), "--apply")
			if h.read(t, ".zshrc") == recoveryZshrc {
				t.Fatal("the apply set no hook")
			}
			for _, file := range append([]string{choiceFile}, tc.created...) {
				if err := os.Remove(h.path(file)); err != nil {
					t.Fatal(err)
				}
			}
			h.write(t, ".zshrc", recoveryZshrc)
			reportsWithoutOptions(t, h)
		})
	}
}

// The preview is blocked then, and nothing of the plan that rests on the defaults may
// be in it. The unit here has a setting that would show.
func TestPlacementPreviewWithoutItsOptionsHoldsNoGuess(t *testing.T) {
	h := newRecoveryHome(t)
	hook := true
	unit, err := agentplacement.New(agentplacement.Options{Home: h.home, Topology: contract.TopologySingle, ShellHook: &hook})
	if err != nil {
		t.Fatal(err)
	}
	r := resolvedAgentPlacement{unit: unit, topology: contract.TopologySingle, osName: runtime.GOOS, home: h.home, lost: "the options are lost"}
	p, _, err := placementPreview(t.Context(), h.options(h.table.Spawn()), r)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.BlockedBy, r.lost) {
		t.Errorf("the preview is blocked by %q, want %q in it", p.BlockedBy, r.lost)
	}
	got, err := makeUnitPlanDocument(p)
	if err != nil {
		t.Fatal(err)
	}
	want, err := makeUnitPlanDocument(contract.Plan{Unit: contract.UnitAgentPlacement, BlockedBy: p.BlockedBy})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the preview is %+v, want %+v", got, want)
	}
}

// The page tells a person with a damaged wrapper to delete it and to apply again.
func TestADeletedWrapperComesBack(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	whole := h.read(t, wrapperFile)
	h.write(t, wrapperFile, whole[:len(whole)/2])
	h.fails(t, contract.ExitDriftFound, nil, "agent-placement", "verify")
	h.fails(t, contract.ExitDriftFound, []string{"delete " + h.path(wrapperFile) + " and run the same command again"}, applyAgain...)
	if err := os.Remove(h.path(wrapperFile)); err != nil {
		t.Fatal(err)
	}
	h.fails(t, contract.ExitDriftFound, []string{"delete it and run: wskit agent-placement apply --apply"}, undoPlacement...)
	h.ok(t, applyAgain...)
	if got := h.read(t, wrapperFile); got != whole {
		t.Errorf("the wrapper is not back:\n%s", got)
	}
	inPlaceWithoutOptions(t, h)
	out := h.ok(t, append(slices.Clone(undoPlacement), "--json")...)
	if !strings.Contains(out, wrapperFile) {
		t.Errorf("the undo does not know the wrapper:\n%s", out)
	}
	h.ok(t, h.approved(t, undoPlacement)...)
	h.atStart(t)
}
