package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/shell"
)

const (
	pluginsFile = ".zsh_plugins.txt"
	ownPlugins  = "me/my-own-plugin\n"
)

var (
	applyShell      = []string{"shell", "apply", "--apply"}
	revertShell     = []string{"shell", "revert"}
	revertPlacement = []string{"agent-placement", "revert"}
	namedJournal    = regexp.MustCompile("`wskit ([^`]*) --journal '([^']+)'`")
)

// partJournal is the journal folder of a part in this home.
func (h *recoveryHome) partJournal(unit contract.UnitID) string {
	return filepath.Join(h.journal(), unit.String())
}

// atStart proves that the account is as it was before any part.
func (h *recoveryHome) atStart(t *testing.T) {
	t.Helper()
	for name, want := range map[string]string{".zshrc": recoveryZshrc, pluginsFile: "(absent)", wrapperFile: "(absent)"} {
		if got := h.read(t, name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
}

// openRun turns the finished run of a part into one that was cut off before it
// wrote its result. The engine lists a run in the index of the journal only after
// its result, and this is the first run, so there is no index yet either.
func (h *recoveryHome) openRun(t *testing.T, unit contract.UnitID) {
	t.Helper()
	dir := h.partJournal(unit)
	receipts, err := filepath.Glob(filepath.Join(dir, "receipts", "*.json"))
	if err != nil || len(receipts) != 1 {
		t.Fatalf("results of %s = %q, %v, want one", unit, receipts, err)
	}
	index := filepath.Join(dir, "unit-index.json")
	listed, err := os.ReadFile(index) //nolint:gosec // the test's own home
	if err != nil {
		t.Fatal(err)
	}
	var runs struct {
		Units []struct {
			Unit     contract.UnitID `json:"unit"`
			Receipts []string        `json:"receipts"`
		} `json:"units"`
	}
	if err := json.Unmarshal(listed, &runs); err != nil {
		t.Fatal(err)
	}
	run := strings.TrimSuffix(filepath.Base(receipts[0]), ".json")
	if len(runs.Units) != 1 || runs.Units[0].Unit != unit || !slices.Equal(runs.Units[0].Receipts, []string{run}) {
		t.Fatalf("%s lists more or less than run %s of %s:\n%s", index, run, unit, listed)
	}
	for _, name := range []string{receipts[0], index} {
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	record := filepath.Join(dir, "record.json")
	data, err := os.ReadFile(record) //nolint:gosec // the test's own home
	if err != nil {
		t.Fatal(err)
	}
	const idle = `"status": "idle"`
	if strings.Count(string(data), idle) != 1 {
		t.Fatalf("%s does not hold %s once:\n%s", record, idle, data)
	}
	// #nosec G703 -- this path is under the test's own home.
	if err := os.WriteFile(record, []byte(strings.Replace(string(data), idle, `"status": "applying"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestShellPartWholeCircle(t *testing.T) {
	h := newRecoveryHome(t)
	h.unchanged(t, func() {
		for _, args := range [][]string{{"shell", "plan"}, {"shell", "apply"}} {
			says(t, h.ok(t, args...), "replace "+h.path(".zshrc"), "create "+h.path(pluginsFile))
		}
		says(t, h.ok(t, "shell", "status"), "not in place", "no changes recorded")
		says(t, h.ok(t, revertShell...), "Nothing to undo")
		h.fails(t, contract.ExitFailed, nil, "shell", "verify")
	})
	says(t, h.ok(t, applyShell...), "Applied shell", "wskit shell revert")
	after := h.read(t, ".zshrc")
	if !strings.HasPrefix(after, recoveryZshrc+shell.BlockBegin+"\n") || !strings.HasSuffix(after, shell.BlockEnd+"\n") {
		t.Fatalf(".zshrc = %q", after)
	}
	if h.read(t, pluginsFile) == "(absent)" {
		t.Fatal("the plugin list is missing")
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, "shell", "verify"), "shell: verified")
		says(t, h.ok(t, "shell", "status"), "shell: in place", "can take the changes back")
	})
	// A second apply finds nothing to change.
	says(t, h.ok(t, applyShell...), "no file changes needed")
	if h.read(t, ".zshrc") != after {
		t.Fatalf(".zshrc after a second apply = %q", h.read(t, ".zshrc"))
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, revertShell...), "Undo all changes of shell", "put back  "+h.path(".zshrc"), "remove    "+h.path(pluginsFile),
			"wskit shell revert --apply --approve-plan")
		h.fails(t, contract.ExitPersonMustAct, []string{"--apply needs --approve-plan"}, append(slices.Clone(revertShell), "--apply")...)
		h.fails(t, contract.ExitPersonMustAct, []string{"does not name what would happen now"},
			append(slices.Clone(revertShell), "--apply", "--approve-plan", "000000000000")...)
	})
	h.ok(t, h.approved(t, revertShell)...)
	h.atStart(t)
	h.unchanged(t, func() { says(t, h.ok(t, revertShell...), "Nothing to undo") })
	// The circle works again, this time with the command for the whole account.
	h.ok(t, applyShell...)
	h.ok(t, h.approved(t, undoArgs)...)
	h.atStart(t)
	h.unchanged(t, func() { says(t, h.ok(t, undoArgs...), "Nothing to undo") })
}

// The parts write JSON of the published schemas.
func TestShellPartJSON(t *testing.T) {
	h := newRecoveryHome(t)
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, "shell", "plan", "--json")))
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "shell", "explain", "--json")))
	h.ok(t, applyShell...)
	raw := []byte(h.ok(t, "shell", "status", "--json"))
	validateJSON(t, compileSchema(t, "status"), raw)
	var st contract.Status
	if err := json.Unmarshal(raw, &st); err != nil || !st.Applied || st.Unit != contract.UnitShell || len(st.Drift) != 0 {
		t.Fatalf("status = %+v, %v", st, err)
	}
}

// A person's line outside the block stays through a second apply. If the person
// takes it out again, the undo brings the whole file back.
func TestShellPartKeepsAPersonsLines(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	edited := h.read(t, ".zshrc") + recoveryLater
	h.write(t, ".zshrc", edited)
	h.ok(t, applyShell...)
	if h.read(t, ".zshrc") != edited {
		t.Fatalf(".zshrc = %q", h.read(t, ".zshrc"))
	}
	h.write(t, ".zshrc", strings.TrimSuffix(edited, recoveryLater))
	says(t, h.ok(t, revertShell...), "put back  "+h.path(".zshrc"))
	h.ok(t, h.approved(t, revertShell)...)
	h.atStart(t)
}

// An edit inside the block is not written over.
func TestShellPartRefusesAnEditedBlock(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	h.write(t, ".zshrc", strings.Replace(h.read(t, ".zshrc"), "PAGER=less", "PAGER=more", 1))
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"shell was not applied, and wskit changed nothing", "wskit shell revert"}, applyShell...)
		h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", "is saved at " + h.partJournal(contract.UnitShell)}, revertShell...)
	})
}

// The plugin list is one file of the kit. A person's own one is not replaced.
func TestShellPartRefusesAPersonsPluginList(t *testing.T) {
	h := newRecoveryHome(t)
	h.write(t, pluginsFile, ownPlugins)
	h.unchanged(t, func() {
		wants := []string{h.path(pluginsFile) + " exists and wskit did not write it", "Move it away first"}
		says(t, h.ok(t, "shell", "apply"), wants...)
		h.fails(t, contract.ExitRefused, wants, applyShell...)
	})
	if err := os.Rename(h.path(pluginsFile), h.path("my-plugins")); err != nil {
		t.Fatal(err)
	}
	h.ok(t, applyShell...)
	h.ok(t, h.approved(t, revertShell)...)
	h.atStart(t)
	if got := h.read(t, "my-plugins"); got != ownPlugins {
		t.Fatalf("the person's list = %q", got)
	}
}

// Both parts write into .zshrc. The later one has to be undone first, in either
// order, and nothing is lost on the way.
func TestTwoPartsInOneFile(t *testing.T) {
	for name, order := range map[string][]contract.UnitID{
		"placement last": {contract.UnitShell, contract.UnitAgentPlacement},
		"shell last":     {contract.UnitAgentPlacement, contract.UnitShell},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			apply := map[contract.UnitID][]string{contract.UnitShell: applyShell, contract.UnitAgentPlacement: applyPlacement}
			journal := map[contract.UnitID]string{contract.UnitShell: h.partJournal(contract.UnitShell), contract.UnitAgentPlacement: h.journal()}
			first, last := order[0], order[1]
			h.ok(t, apply[first]...)
			h.ok(t, apply[last]...)
			both := h.read(t, ".zshrc")
			for _, want := range []string{recoveryZshrc, shell.BlockBegin, "agent-work-shell"} {
				if !strings.Contains(both, want) {
					t.Fatalf(".zshrc does not hold %q:\n%s", want, both)
				}
			}
			var message string
			h.unchanged(t, func() {
				early := append(slices.Clone(undoArgs), "--journal", journal[first])
				h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", "Do not use a command above", "--journal '" + journal[last] + "'"}, early...)
				if first == contract.UnitShell {
					h.fails(t, contract.ExitDriftFound, []string{"--journal '" + journal[last] + "'"}, revertShell...)
				}
				message = h.fails(t, contract.ExitRefused, []string{"2 journals have work", "Keep this order"}, undoArgs...).stderr
			})
			named := namedJournal.FindAllStringSubmatch(message, -1)
			if len(named) != 2 || named[0][2] != journal[last] || named[1][2] != journal[first] {
				t.Fatalf("the message does not name %s and then %s:\n%s", last, first, message)
			}
			for _, m := range named {
				h.ok(t, h.approved(t, append(strings.Fields(m[1]), "--journal", m[2]))...)
			}
			h.atStart(t)
		})
	}
}

// The unit's own revert of agent-placement takes only its lines out. The file is
// then not as shell left it, but the block of shell is, so its undo works.
func TestShellPartAfterThePlacementRevert(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	h.ok(t, applyShell...)
	h.ok(t, h.approved(t, revertPlacement)...)
	got := h.read(t, ".zshrc")
	if strings.Contains(got, "agent-work-shell") || !strings.HasPrefix(got, recoveryZshrc+shell.BlockBegin) {
		t.Fatalf(".zshrc = %q", got)
	}
	h.ok(t, h.approved(t, revertShell)...)
	h.atStart(t)
	h.unchanged(t, func() { says(t, h.ok(t, revertShell...), "Nothing to undo") })
}

// While a run of one part is cut off, no other part writes into the files that
// its saved copies would bring back.
func TestPartsWaitForAnInterruptedPart(t *testing.T) {
	needsNoPutBack(t)
	t.Run("shell", func(t *testing.T) {
		h := newRecoveryHome(t)
		h.ok(t, applyShell...)
		h.openRun(t, contract.UnitShell)
		var message string
		h.unchanged(t, func() {
			h.fails(t, contract.ExitRecoveryBlocks, []string{"agent-placement was not changed", "of shell was interrupted", "wskit resume"}, applyPlacement...)
			h.fails(t, contract.ExitRecoveryBlocks, []string{"by hand"}, applyShell...)
			h.fails(t, contract.ExitRecoveryBlocks, []string{"by hand"}, revertShell...)
			h.fails(t, contract.ExitRecoveryBlocks, []string{"by hand"}, "shell", "status")
			message = h.fails(t, contract.ExitRefused, []string{
				"of shell was interrupted", h.path(".zshrc") + ": it is different", h.path(pluginsFile) + ": it was not there before the run",
				h.partJournal(contract.UnitShell) + "/backups/",
			}, putBackArgs...).stderr
		})
		closeByHand(t, message)
		h.write(t, ".zshrc", recoveryZshrc)
		if err := os.Remove(h.path(pluginsFile)); err != nil {
			t.Fatal(err)
		}
		h.ok(t, applyPlacement...)
	})
	t.Run("agent-placement", func(t *testing.T) {
		h := newRecoveryHome(t)
		h.crash(t, applyPlacement...)
		h.unchanged(t, func() {
			h.fails(t, contract.ExitRecoveryBlocks, []string{"shell was not changed", "of agent-placement was interrupted"}, applyShell...)
		})
	})
}

// selfInspector calls onSelf once, directly before the engine takes the lock of
// the account for a change.
type selfInspector struct {
	engine.ProcessInspector
	onSelf func()
}

func (i *selfInspector) Self(ctx context.Context) (platform.ProcessIdentity, error) {
	if do := i.onSelf; do != nil {
		i.onSelf = nil
		do()
	}
	id, err := i.ProcessInspector.Self(ctx)
	if err != nil {
		return id, fmt.Errorf("own identity of the test: %w", err)
	}
	return id, nil
}

// A run of another part can be cut off while this command waits for the lock.
// The command looks again once it has the lock, and then changes no file.
func TestPartsLookAgainUnderTheLock(t *testing.T) {
	needsNoPutBack(t)
	undoPlacement := func(h *recoveryHome) []string { return append(slices.Clone(undoArgs), "--journal", h.journal()) }
	for name, prepare := range map[string]func(t *testing.T, h *recoveryHome) []string{
		"apply": func(t *testing.T, h *recoveryHome) []string {
			t.Helper()
			h.ok(t, applyShell...)
			return applyPlacement
		},
		"undo": func(t *testing.T, h *recoveryHome) []string {
			t.Helper()
			h.ok(t, applyShell...)
			h.ok(t, applyPlacement...)
			return h.approved(t, undoPlacement(h))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			args := prepare(t, h)
			zshrc, placed := h.read(t, ".zshrc"), h.read(t, wrapperFile)
			self := h.table.Spawn()
			defer h.table.Kill(self)
			opts, cutOff := h.options(self), false
			opts.userEngine.inspector = &selfInspector{ProcessInspector: opts.userEngine.inspector, onSelf: func() {
				h.openRun(t, contract.UnitShell)
				cutOff = true
			}}
			r := runCLIWithOpts(opts, args...)
			if !cutOff || ExitCodeFor(r.err) != contract.ExitRecoveryBlocks {
				t.Fatalf("wskit %s: %v, and the other run was cut off: %t; want exit %d", strings.Join(args, " "), r.err, cutOff, contract.ExitRecoveryBlocks)
			}
			says(t, r.stderr, "agent-placement was not changed", "of shell was interrupted", "wskit resume")
			if h.read(t, ".zshrc") != zshrc || h.read(t, wrapperFile) != placed {
				t.Errorf("a file was changed: .zshrc = %q, wrapper = %q", h.read(t, ".zshrc"), h.read(t, wrapperFile))
			}
		})
	}
}

// A person puts a link in place of a file after an interruption. The part cannot
// plan with it, but the interrupted run is what has to be settled first.
func TestApplyNamesTheInterruptedRunBeforeALink(t *testing.T) {
	needsNoPutBack(t)
	link := func(t *testing.T, h *recoveryHome) {
		t.Helper()
		h.write(t, "dotfiles", recoveryZshrc)
		if err := os.Remove(h.path(".zshrc")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("dotfiles", h.path(".zshrc")); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		args      []string
		interrupt func(t *testing.T, h *recoveryHome)
	}{
		{applyPlacement, func(t *testing.T, h *recoveryHome) { t.Helper(); h.crash(t, applyPlacement...) }},
		{applyShell, func(t *testing.T, h *recoveryHome) {
			t.Helper()
			h.ok(t, applyShell...)
			h.openRun(t, contract.UnitShell)
		}},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			h := newRecoveryHome(t)
			tc.interrupt(t, h)
			link(t, h)
			h.unchanged(t, func() {
				h.fails(t, contract.ExitRecoveryBlocks, []string{"must be resumed first", "wskit resume --restore-only", "by hand"}, tc.args...)
			})
		})
	}
	t.Run("without an interruption", func(t *testing.T) {
		h := newRecoveryHome(t)
		link(t, h)
		h.fails(t, contract.ExitFailed, []string{".zshrc"}, applyPlacement...)
		if target, err := os.Readlink(h.path(".zshrc")); err != nil || target != "dotfiles" || h.read(t, "dotfiles") != recoveryZshrc {
			t.Fatalf("the link goes to %q (%v), and the file behind it holds %q", target, err, h.read(t, "dotfiles"))
		}
	})
}

func TestShellPartRefusals(t *testing.T) {
	t.Run("a link", func(t *testing.T) {
		h := newRecoveryHome(t)
		h.write(t, "dotfiles", recoveryZshrc)
		if err := os.Remove(h.path(".zshrc")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("dotfiles", h.path(".zshrc")); err != nil {
			t.Fatal(err)
		}
		h.unchanged(t, func() {
			h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", "is a symlink"}, applyShell...)
		})
	})
	t.Run("root, options and writing verbs", func(t *testing.T) {
		h := newRecoveryHome(t)
		h.unchanged(t, func() {
			opts := h.options(h.table.Spawn())
			opts.geteuid = func() int { return 0 }
			r := runCLIWithOpts(opts, applyShell...)
			if ExitCodeFor(r.err) != contract.ExitRefused {
				t.Fatalf("as root: %v", r.err)
			}
			says(t, r.stderr, "not as root")
			h.fails(t, contract.ExitRefused, []string{"takes no options from --config"}, append(slices.Clone(applyShell), "--config", h.path("c.toml"))...)
			for _, verb := range []string{"plan", "verify", "status", "explain"} {
				h.fails(t, contract.ExitRefused, []string{"does not accept --apply"}, "shell", verb, "--apply")
			}
		})
	})
	t.Run("no home", func(t *testing.T) {
		h := newRecoveryHome(t)
		opts := h.options(h.table.Spawn())
		opts.Getenv = func(string) string { return "" }
		h.unchanged(t, func() {
			// A change and an undo stop.
			for _, args := range [][]string{applyShell, append(slices.Clone(revertShell), "--apply")} {
				r := runCLIWithOpts(opts, args...)
				var e *Error
				if !errors.As(r.err, &e) || e.Rule != rulePartAccount {
					t.Fatalf("%v without HOME: %v", args, r.err)
				}
			}
			// A command that only reads, also the preview of an undo, goes on
			// with the home of the account, says so, and ends as with HOME set.
			for _, args := range [][]string{{"shell", "status"}, revertShell} {
				want := runCLIWithOpts(h.options(h.table.Spawn()), args...)
				r := runCLIWithOpts(opts, args...)
				if got, code := ExitCodeFor(r.err), ExitCodeFor(want.err); got != contract.ExitDone || got != code || r.stdout != want.stdout {
					t.Fatalf("%v without HOME = %d %v\n%s\nwith HOME = %d %v\n%s", args, got, r.err, r.stdout, code, want.err, want.stdout)
				}
				says(t, r.stderr, "Note: HOME is not set. wskit reads the home of this account")
			}
		})
	})
}

// Every part has its own journal, resume and revert --to look at each, and a
// message names the right part.
func TestEveryAccountPartHasAJournal(t *testing.T) {
	t.Parallel()
	seen := map[string]contract.UnitID{}
	journals := accountJournals("/state/journal", "/state/host.lock", "/state")
	for _, j := range journals {
		if other, ok := seen[j.dir]; ok {
			t.Errorf("%s and %s share the journal %s", other, j.unit, j.dir)
		}
		seen[j.dir] = j.unit
		if got := unitOfJournal(j.dir); got != j.unit {
			t.Errorf("the journal %s belongs to %s, and messages name %s", j.dir, j.unit, got)
		}
	}
	for _, part := range accountParts() {
		if !slices.ContainsFunc(journals, func(j recoveryJournal) bool { return j.unit == part.id }) {
			t.Errorf("resume and revert --to do not know %s", part.id)
		}
	}
}
