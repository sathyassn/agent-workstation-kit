package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
	"github.com/sathyassn/agent-workstation-kit/internal/units/tools"
)

const (
	recoveryZshrc = "alias ll='ls -l'\n"
	recoveryLater = "export ADDED_LATER=1\n"
	wrapperFile   = ".local/bin/agent-work-shell"
	recordFile    = ".local/state/agent-workstation-kit/journal/record.json"
)

var (
	errRecoveryCrash = errors.New("simulated crash")
	applyPlacement   = []string{"agent-placement", "apply", "--topology", "separate", "--apply"}
	undoArgs         = []string{"revert", "--to", "baseline"}
	putBackArgs      = []string{"resume", "--restore-only"}
	approvalValue    = regexp.MustCompile(`--approve-plan ([0-9a-f]{12})`)
)

// recoveryHome is one account in a temporary home. The commands run as they
// ship, with the real units and the default journal. Only the process
// inspector and the containment are fakes, because a test cannot kill itself.
type recoveryHome struct {
	t        *testing.T
	home     string
	table    *platformtest.ProcessTable
	onVerify func()
	// onRun is what a tool does that a part starts, and checkPin is the answer
	// of the source of a runtime. Without them both do nothing and succeed.
	onRun    platformtest.RunFunc
	checkPin runtimes.PinChecker
	watch    *runtimes.Watch
	// searchPath is PATH. Without it the commands find no other program.
	searchPath string
	// changePart changes a part for the preview of its undo.
	changePart func(accountPart) accountPart
	mise       runtimes.MiseSource
	homebrew   *homebrewHost
	// gitTools are the programs of Git for the part tools. Without them it finds no Git
	// and no Git LFS.
	gitTools tools.Git
	// public is the folder with the receipt of the baseline.
	public string
	// tunnel is the machine for browser-tunnel.
	tunnel *tunnelHost
	// adjust changes the options of every command.
	adjust func(*Options)
	// notifications are the desktop settings of agent-settings. Without them it looks
	// for those of this machine.
	notifications agentsettings.NotificationProvider
	// changeProvider changes the settings that a part writes, for example to cut a run.
	changeProvider func(contract.StateProvider) contract.StateProvider
}

func newRecoveryHome(t *testing.T) *recoveryHome {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("agent-placement runs on Linux and macOS")
	}
	t.Parallel() // every home has its own process table and journal
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil { //nolint:gosec // private test home
		t.Fatal(err)
	}
	h := &recoveryHome{t: t, home: home, table: platformtest.NewProcessTable("boot-1")}
	h.write(t, ".zshrc", recoveryZshrc)
	return h
}

func (h *recoveryHome) path(name string) string { return filepath.Join(h.home, name) }
func (h *recoveryHome) journal() string {
	return h.path(".local/state/agent-workstation-kit/journal")
}

func (h *recoveryHome) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(h.path(name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *recoveryHome) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(h.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return "(absent)"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// options is a new process of the same account.
func (h *recoveryHome) options(self platform.ProcessIdentity) Options {
	env := map[string]string{"HOME": h.home, "USER": "agent", "PATH": h.searchPath}
	containment := platformtest.NewContainment(h.table)
	containment.SetRun(darwintest.WithJobFiles(h.t, h.onRun))
	checkPin := h.checkPin
	if checkPin == nil {
		checkPin = func(context.Context, runtimes.RuntimePin) error { return nil }
	}
	opts := Options{
		Getenv:      func(k string) string { return env[k] },
		accountHome: h.home,
		AgentPlacement: &AgentPlacementHooks{
			Home: h.home,
			Processes: func(context.Context) ([]agentplacement.Process, error) {
				if h.onVerify != nil {
					h.onVerify()
				}
				return nil, nil
			},
		},
		userEngine: &userEngineParts{inspector: h.table.Inspector(self), containment: containment, provider: h.changeProvider},
		geteuid:    func() int { return 1000 },
		pinChecker: checkPin, runtimesWatch: h.watch,
		changePart: h.changePart,
		miseSource: h.mise,
		homebrew:   h.homebrew,
		git:        func() tools.Git { return h.gitTools },
		PublicDir:  h.public,
		tunnel:     h.tunnel,

		AgentSettingsProvider: h.notifications,
	}
	if h.adjust != nil {
		h.adjust(&opts)
	}
	return opts
}

// run is one process: it is gone when the command returns.
func (h *recoveryHome) run(args ...string) result {
	self := h.table.Spawn()
	defer h.table.Kill(self)
	return runCLIWithOpts(h.options(self), args...)
}

func (h *recoveryHome) ok(t *testing.T, args ...string) string {
	t.Helper()
	r := h.run(args...)
	if r.err != nil {
		t.Fatalf("wskit %s: %v", strings.Join(args, " "), r.err)
	}
	return r.stdout
}

// fails runs a command that must end with this exit code and say every want.
func (h *recoveryHome) fails(t *testing.T, code contract.ExitCode, wants []string, args ...string) result {
	t.Helper()
	r := h.run(args...)
	if got := ExitCodeFor(r.err); got != code {
		t.Fatalf("wskit %s: exit %d (%v), want %d\n%s", strings.Join(args, " "), got, r.err, code, r.stdout)
	}
	says(t, r.stderr, wants...)
	return r
}

func says(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("the output does not say %q:\n%s", want, text)
		}
	}
}

// approved adds --apply and the value that the preview shows.
func (h *recoveryHome) approved(t *testing.T, args []string) []string {
	t.Helper()
	out := h.ok(t, args...)
	m := approvalValue.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("the preview shows no approval value:\n%s", out)
	}
	return append(slices.Clone(args), "--apply", "--approve-plan", m[1])
}

// crash runs a command that dies after its file changes and before its
// result. The panic skips every step a live run would still take.
func (h *recoveryHome) crash(t *testing.T, args ...string) {
	t.Helper()
	self := h.table.Spawn()
	h.onVerify = func() { panic(errRecoveryCrash) }
	defer func() {
		h.onVerify = nil
		h.table.Kill(self)
		if r := recover(); r != errRecoveryCrash { //nolint:errorlint // the exact value this test panics with
			t.Fatalf("wskit %s ended with %v, want the crash", strings.Join(args, " "), r)
		}
	}()
	_ = runCLIWithOpts(h.options(self), args...)
}

// unchanged proves that do changes no file of the account.
func (h *recoveryHome) unchanged(t *testing.T, do func()) {
	t.Helper()
	snapshot := func() string {
		var b strings.Builder
		err := filepath.WalkDir(h.home, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			b.WriteString(d.Type().String() + " " + p)
			if d.Type().IsRegular() {
				data, err := os.ReadFile(p) //nolint:gosec // the test's own home
				if err != nil {
					return err
				}
				b.WriteString(" " + string(data))
			}
			b.WriteString("\n")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	before := snapshot()
	do()
	if after := snapshot(); after != before {
		t.Fatalf("something was changed\n--- before\n%s\n--- after\n%s", before, after)
	}
}

// needsPutBack skips a test of the put-back after a crash while it is switched
// off.
func needsPutBack(t *testing.T) {
	t.Helper()
	if !PutBackOffered {
		t.Skip("the put-back after a crash is switched off")
	}
}

func needsNoPutBack(t *testing.T) {
	t.Helper()
	if PutBackOffered {
		t.Skip("the put-back after a crash is switched on")
	}
}

var shownCommand = regexp.MustCompile(`what is there now, run: (.+)`)

// The words for a file that the kit leaves: copy the saved version back, or remove what
// was not there.
var (
	shownCopy   = regexp.MustCompile(`To go back to how it was before, look first whether (.+) is a link or a folder\. If it is, stop and copy nothing\. Otherwise copy (.+) to (.+), with the owner (\d+):(\d+) and the mode ([0-7]+)\.`)
	shownRemove = regexp.MustCompile(`To go back to how it was before, remove (.+), which was not there before\.`)
)

// followWords does for each file what the message tells a person in words. It checks
// that each saved copy is there and that the target is no link, and returns the files.
// The caller checks the content afterwards, which shows that the saved copy is unchanged.
func followWords(t *testing.T, message string) []string {
	t.Helper()
	var files []string
	for _, m := range shownCopy.FindAllStringSubmatch(message, -1) {
		target, saved := m[3], m[2]
		if m[1] != target {
			t.Fatalf("the words look at %s and copy to %s", m[1], target)
		}
		if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("%s is a link, and the words say to stop", target)
		}
		data, err := os.ReadFile(saved) //nolint:gosec // the saved copy that the message names
		if err != nil {
			t.Fatalf("the saved copy of %s: %v", target, err)
		}
		mode, err := strconv.ParseUint(m[6], 8, 32)
		if err != nil {
			t.Fatal(err)
		}
		next := filepath.Join(filepath.Dir(target), ".by-hand")
		if err := os.WriteFile(next, data, 0o600); err != nil { //nolint:gosec // below the test's own home
			t.Fatal(err)
		}
		if err := errors.Join(os.Chmod(next, os.FileMode(mode).Perm()), os.Rename(next, target)); err != nil {
			t.Fatal(err)
		}
		files = append(files, target)
	}
	for _, m := range shownRemove.FindAllStringSubmatch(message, -1) {
		if err := os.Remove(m[1]); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		files = append(files, m[1])
	}
	for _, m := range shownCommand.FindAllStringSubmatch(message, -1) {
		if strings.HasPrefix(m[1], "rm ") || strings.Contains(m[1], "install ") {
			t.Errorf("a command for a file is shown: %s", m[1])
		}
	}
	return files
}

// closeByHand changes the status of the open run in the journal, as the
// message of resume says.
func closeByHand(t *testing.T, message string) {
	t.Helper()
	m := regexp.MustCompile(`in (\S+), change the status from "(\w+)" to "idle"`).FindStringSubmatch(message)
	if m == nil {
		t.Fatalf("the message does not say how to close the run:\n%s", message)
	}
	data, err := os.ReadFile(m[1])
	if err != nil {
		t.Fatal(err)
	}
	old := `"status": "` + m[2] + `"`
	if strings.Count(string(data), old) != 1 {
		t.Fatalf("%s does not hold %s once:\n%s", m[1], old, data)
	}
	// #nosec G703 -- this path is under the test's own home.
	if err := os.WriteFile(m[1], []byte(strings.Replace(string(data), old, `"status": "idle"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Without the put-back, resume changes nothing and names the saved copies. Its
// steps by hand return to the state before the run.
func TestResumeNamesTheSavedCopies(t *testing.T) {
	needsNoPutBack(t)
	h := newRecoveryHome(t)
	off := []string{"wskit resume is not available in this version", "does not put files back after an interrupted run", "nothing was changed"}
	h.unchanged(t, func() {
		h.fails(t, contract.ExitRefused, append(slices.Clone(off), "No run of this account is interrupted"), putBackArgs...)
	})
	h.crash(t, applyPlacement...)
	var message string
	h.unchanged(t, func() {
		wants := append(slices.Clone(off), "Its saved copies are in "+h.journal()+"/backups/", "is saved at "+h.journal()+"/backups/",
			h.path(".zshrc")+": it is different", h.path(wrapperFile)+": it was not there before the run", h.path(recordFile))
		for _, args := range [][]string{{"resume"}, {"resume", "--apply"}, putBackArgs, append(slices.Clone(putBackArgs), "--apply", "--approve-plan", "000000000000")} {
			message = h.fails(t, contract.ExitRefused, wants, args...).stderr
		}
		h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume --restore-only", "by hand"}, undoArgs...)
		h.fails(t, contract.ExitRecoveryBlocks, nil, applyPlacement...)
	})
	if files := followWords(t, message); len(files) == 0 {
		t.Fatalf("the message names no file to put back:\n%s", message)
	}
	if h.read(t, ".zshrc") != recoveryZshrc || h.read(t, wrapperFile) != "(absent)" {
		t.Fatalf("not as before the run: %q, wrapper %q", h.read(t, ".zshrc"), h.read(t, wrapperFile))
	}
	closeByHand(t, message)
	h.ok(t, applyPlacement...)
	h.ok(t, h.approved(t, undoArgs)...)
	if h.read(t, ".zshrc") != recoveryZshrc {
		t.Fatalf(".zshrc after the undo = %q", h.read(t, ".zshrc"))
	}
}

// A folder that became a link gets no command: the command would follow it.
func TestNoCommandThroughAFolderThatIsALink(t *testing.T) {
	needsNoPutBack(t)
	for name, tc := range map[string]struct {
		start func(h *recoveryHome, t *testing.T)
		args  []string
		code  contract.ExitCode
	}{
		"resume": {func(h *recoveryHome, t *testing.T) { t.Helper(); h.crash(t, applyPlacement...) }, putBackArgs, contract.ExitRefused},
		"undo":   {func(h *recoveryHome, t *testing.T) { t.Helper(); h.ok(t, applyPlacement...) }, undoArgs, contract.ExitDriftFound},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			tc.start(h, t)
			folder, moved := filepath.Dir(h.path(wrapperFile)), h.path("elsewhere")
			if err := errors.Join(os.Rename(folder, moved), os.Symlink(moved, folder)); err != nil {
				t.Fatal(err)
			}
			h.unchanged(t, func() {
				r := h.fails(t, tc.code, []string{h.path(wrapperFile) + ": ", folder + " is a link now", "no command is shown"}, tc.args...)
				if strings.Contains(r.stderr, "rm '"+h.path(wrapperFile)+"'") {
					t.Errorf("the message shows a command that follows the link:\n%s", r.stderr)
				}
			})
		})
	}
}

func TestPutBackAnInterruptedApply(t *testing.T) {
	needsPutBack(t)
	h := newRecoveryHome(t)
	h.crash(t, applyPlacement...)
	h.fails(t, contract.ExitRecoveryBlocks, nil, applyPlacement...)
	h.unchanged(t, func() {
		says(t, h.ok(t, putBackArgs...), "put back  "+h.path(".zshrc"), "remove    "+h.path(wrapperFile), "Close programs", "Nothing was changed yet")
		h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume --restore-only"}, undoArgs...)
		// Continuing is not offered, and says so.
		for _, args := range [][]string{{"resume"}, {"resume", "--apply"}} {
			h.fails(t, contract.ExitRefused, []string{"not available in this version", "--restore-only"}, args...)
		}
	})
	says(t, h.ok(t, h.approved(t, putBackArgs)...), "put back  "+h.path(".zshrc"), "removed   "+h.path(wrapperFile))
	if h.read(t, ".zshrc") != recoveryZshrc || h.read(t, wrapperFile) != "(absent)" {
		t.Fatalf("not as before the run: %q, wrapper %q", h.read(t, ".zshrc"), h.read(t, wrapperFile))
	}
	h.unchanged(t, func() { says(t, h.ok(t, putBackArgs...), "Nothing to put back") })
	h.ok(t, applyPlacement...) // the journal is free
}

func TestPutBackLeavesAndNamesAnEditedFile(t *testing.T) {
	needsPutBack(t)
	h := newRecoveryHome(t)
	h.crash(t, applyPlacement...)
	edited := h.read(t, ".zshrc") + recoveryLater
	h.write(t, ".zshrc", edited)
	args := h.approved(t, putBackArgs)
	r := h.fails(t, contract.ExitDriftFound, []string{h.path(".zshrc"), "the version from before is saved at " + h.journal()}, args...)
	says(t, r.stdout, "left      "+h.path(".zshrc"), "removed   "+h.path(wrapperFile))
	if h.read(t, ".zshrc") != edited || h.read(t, wrapperFile) != "(absent)" {
		t.Fatalf(".zshrc = %q, wrapper %q", h.read(t, ".zshrc"), h.read(t, wrapperFile))
	}
	saved := regexp.MustCompile(`saved at (\S+)`).FindStringSubmatch(r.stderr)
	if data, err := os.ReadFile(saved[1]); err != nil || string(data) != recoveryZshrc {
		t.Fatalf("the named original holds %q, %v", data, err)
	}
	h.unchanged(t, func() { says(t, h.ok(t, putBackArgs...), "Nothing to put back") })
}

func TestUndoBackToTheBaseline(t *testing.T) {
	h := newRecoveryHome(t)
	h.unchanged(t, func() { says(t, h.ok(t, undoArgs...), "Nothing to undo") })
	h.ok(t, applyPlacement...)
	h.unchanged(t, func() {
		says(t, h.ok(t, undoArgs...), "put back  "+h.path(".zshrc"), "remove    "+h.path(wrapperFile), "Close programs", "Nothing was changed yet")
		h.fails(t, contract.ExitPersonMustAct, []string{"--apply needs --approve-plan"}, append(slices.Clone(undoArgs), "--apply")...)
		h.fails(t, contract.ExitPersonMustAct, []string{"does not name what would happen now"}, append(slices.Clone(undoArgs), "--apply", "--approve-plan", "000000000000")...)
		for flag, value := range map[string]string{"--drift": "keep", "--to": "sp-agent-1"} {
			h.fails(t, contract.ExitRefused, []string{flag + " " + value + " is not available in this version"}, append(slices.Clone(undoArgs), flag, value)...)
		}
		h.fails(t, contract.ExitRefused, []string{"not available in this version"}, append(slices.Clone(undoArgs), "--drift", "overwrite")...)
	})
	h.ok(t, h.approved(t, undoArgs)...)
	if h.read(t, ".zshrc") != recoveryZshrc || h.read(t, wrapperFile) != "(absent)" {
		t.Fatalf("not at the baseline: %q, wrapper %q", h.read(t, ".zshrc"), h.read(t, wrapperFile))
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, undoArgs...), "Nothing to undo")
		// The unit's own commands know that the run is undone.
		says(t, h.ok(t, "agent-placement", "revert"), "Nothing to undo")
	})
	// The whole circle works again.
	h.ok(t, applyPlacement...)
	h.ok(t, h.approved(t, undoArgs)...)
	if h.read(t, ".zshrc") != recoveryZshrc {
		t.Fatalf(".zshrc after the second circle = %q", h.read(t, ".zshrc"))
	}
}

func TestUndoRefusesAnEditedFile(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	before := h.approved(t, undoArgs)
	h.write(t, ".zshrc", h.read(t, ".zshrc")+recoveryLater)
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(".zshrc")}, undoArgs...)
		h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(".zshrc")}, before...)
	})
	// The unit's own revert still takes only the kit's lines out.
	h.ok(t, h.approved(t, revertPlacement)...)
	if got := h.read(t, ".zshrc"); got != recoveryZshrc+recoveryLater {
		t.Fatalf(".zshrc after the unit's revert = %q", got)
	}
	// What is left in the file is the person's, so it does not hold up an undo.
	h.unchanged(t, func() { says(t, h.ok(t, undoArgs...), "Nothing to undo") })
}

func TestUndoReportsWhatItDidNotReach(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder modes")
	}
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	args, bin := h.approved(t, undoArgs), h.path(".local/bin")
	if err := os.Chmod(bin, 0o500); err != nil { //nolint:gosec // the read-only folder under test
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bin, 0o700) }) //nolint:gosec // lets the test folder be removed
	r := h.fails(t, contract.ExitFailed, []string{"stopped before it was finished"}, args...)
	says(t, r.stdout, "not done  "+h.path(wrapperFile))
	if err := os.Chmod(bin, 0o700); err != nil { //nolint:gosec // private folder
		t.Fatal(err)
	}
	h.ok(t, h.approved(t, undoArgs)...)
	if h.read(t, ".zshrc") != recoveryZshrc || h.read(t, wrapperFile) != "(absent)" {
		t.Fatalf("not at the baseline: %q, wrapper %q", h.read(t, ".zshrc"), h.read(t, wrapperFile))
	}
}

func TestRecoveryRefusesABadJournal(t *testing.T) {
	for name, change := range map[string]func(string) string{
		"empty":         func(string) string { return "" },
		"cut":           func(s string) string { return s[:len(s)/2] },
		"unknown field": func(s string) string { return strings.Replace(s, "{", `{"added": 1,`, 1) },
		"other version": func(s string) string { return strings.Replace(s, `"version": 3`, `"version": 9`, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.crash(t, applyPlacement...)
			h.write(t, recordFile, change(h.read(t, recordFile)))
			h.unchanged(t, func() {
				for _, args := range [][]string{putBackArgs, undoArgs} {
					h.fails(t, contract.ExitRecoveryBlocks, []string{h.journal(), "cannot be used safely", "move the folder"}, args...)
				}
			})
		})
	}
}

func TestRecoveryJournalFolder(t *testing.T) {
	h := newRecoveryHome(t)
	h.unchanged(t, func() {
		for _, args := range [][]string{putBackArgs, undoArgs} {
			h.fails(t, contract.ExitRefused, []string{"no such file"}, append(slices.Clone(args), "--journal", h.path("missing"))...)
			h.fails(t, contract.ExitRefused, []string{"not a folder"}, append(slices.Clone(args), "--journal", h.path(".zshrc"))...)
		}
	})
	h.crash(t, applyPlacement...)

	// A folder others can write decides nothing.
	if err := os.Chmod(h.journal(), 0o777); err != nil { //nolint:gosec // the unsafe mode under test
		t.Fatal(err)
	}
	h.unchanged(t, func() {
		h.fails(t, contract.ExitRefused, []string{"everybody can write there", "chmod go-w " + h.journal()}, putBackArgs...)
	})
	if err := os.Chmod(h.journal(), 0o700); err != nil { //nolint:gosec // private folder
		t.Fatal(err)
	}
	// The same journal, named.
	if !PutBackOffered {
		h.fails(t, contract.ExitRefused, []string{h.path(".zshrc") + ": it is different"}, append(slices.Clone(putBackArgs), "--journal", h.journal())...)
		return
	}
	h.ok(t, h.approved(t, append(slices.Clone(putBackArgs), "--journal", h.journal()))...)
	if h.read(t, ".zshrc") != recoveryZshrc {
		t.Fatalf(".zshrc = %q", h.read(t, ".zshrc"))
	}
}

func TestAdoptAndUnmanageAreNotAvailable(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	h.unchanged(t, func() {
		for _, verb := range []string{"adopt", "unmanage"} {
			for _, rest := range [][]string{{}, {"agent-placement", "--apply"}, {"agent-placement", "--reason", "x"}} {
				h.fails(t, contract.ExitRefused, []string{verb + " is not available in this version"}, append([]string{verb}, rest...)...)
			}
			says(t, h.ok(t, verb, "--help"), "not available in this version")
		}
	})
}

func TestRecoveryIsNotAvailableAsRoot(t *testing.T) {
	h := newRecoveryHome(t)
	h.crash(t, applyPlacement...)
	opts := h.options(h.table.Spawn())
	opts.geteuid = func() int { return 0 }
	h.unchanged(t, func() {
		for _, args := range [][]string{putBackArgs, undoArgs, {"resume"}} {
			r := runCLIWithOpts(opts, args...)
			if ExitCodeFor(r.err) != contract.ExitRefused {
				t.Fatalf("root %v: %v", args, r.err)
			}
			says(t, r.stderr, "as root is not available in this version")
		}
	})
	for _, args := range [][]string{{"resume", "--help"}, {"revert", "--help"}} {
		says(t, h.ok(t, args...), "Not available in this version", "running as root")
	}
}

func TestRecoveryJSON(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	var plan engine.RecoveryPlan
	if err := json.Unmarshal([]byte(h.ok(t, append(slices.Clone(undoArgs), "--json")...)), &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Action != engine.RecoveryUndo || plan.Unit != contract.UnitAgentPlacement || len(plan.Targets) < 2 {
		t.Fatalf("plan = %+v", plan)
	}
	var res engine.RecoveryResult
	out := h.ok(t, append(slices.Clone(undoArgs), "--apply", "--approve-plan", engine.ApprovalPhrase(plan.Digest), "--json")...)
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Action != engine.RecoveryUndo || res.RunID == "" {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

// settingsAccount runs the commands with the GNOME settings unit.
type settingsAccount struct {
	recoveryHome
	opts   Options
	runner *platformtest.GSettingsRunner
	// through starts the commands of the desktop in place of runner.
	through platform.CommandRunner
	// afterSet runs after the desktop took a new value.
	afterSet func()
}

func newSettingsAccount(t *testing.T) *settingsAccount {
	t.Helper()
	opts, runner, _, _, _ := newCLIAgentSettingsFixture(t, platformtest.GSettingsState{
		HasBaseSchema: true, HasAppSchema: true, ShowInLockScreen: "true", SettingsDaemonEnable: "true",
	}, nil)
	a := &settingsAccount{opts: opts, runner: runner}
	a.table = platformtest.NewProcessTable("boot-1")
	opts.AgentSettingsEngine = nil // the engine that ships
	// Without HOME the program asks the system for the home of this account.
	// A test must never reach that one.
	fixture, home := opts.Getenv, t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil { //nolint:gosec // private test home
		t.Fatal(err)
	}
	opts.Getenv = func(k string) string {
		if k == homeEnv {
			return home
		}
		return fixture(k)
	}
	opts.accountHome = home
	opts.geteuid = func() int { return 1000 }
	a.opts = opts
	return a
}

func (a *settingsAccount) run(t *testing.T, args ...string) result {
	t.Helper()
	cont := platformtest.NewContainment(a.table)
	var runner platform.CommandRunner = a.runner
	if a.through != nil {
		runner = a.through
	}
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, err := runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if a.afterSet != nil && slices.Contains(spec.Argv, "set") {
			a.afterSet()
		}
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
	})
	self := a.table.Spawn()
	defer a.table.Kill(self)
	opts := a.opts
	opts.userEngine = &userEngineParts{inspector: a.table.Inspector(self), containment: cont}
	return runCLIWithOpts(opts, args...)
}

func (a *settingsAccount) approve(t *testing.T, args []string) result {
	t.Helper()
	r := a.run(t, args...)
	m := approvalValue.FindStringSubmatch(r.stdout)
	if r.err != nil || m == nil {
		t.Fatalf("preview of %v: %v\n%s", args, r.err, r.stdout)
	}
	return a.run(t, append(slices.Clone(args), "--apply", "--approve-plan", m[1])...)
}

// person sets the lock-screen key as a person would in the settings window.
func (a *settingsAccount) person(t *testing.T, value string) {
	t.Helper()
	for _, argv := range a.runner.Calls() {
		if slices.Contains(argv, "set") && slices.Contains(argv, "show-in-lock-screen") {
			argv = slices.Clone(argv)
			argv[len(argv)-1] = value
			if _, err := a.runner.Run(t.Context(), platform.ExecSpec{Argv: argv, Env: []string{"PATH=/usr/bin", "LANG=C"}}); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("the kit never set the key")
}

func (a *settingsAccount) assertSettings(t *testing.T, lockScreen, daemon string) {
	t.Helper()
	if st := a.runner.State(); st.ShowInLockScreen != lockScreen || st.SettingsDaemonEnable != daemon {
		t.Fatalf("settings = %s, %s, want %s, %s", st.ShowInLockScreen, st.SettingsDaemonEnable, lockScreen, daemon)
	}
}

func TestUndoOfSettings(t *testing.T) {
	a := newSettingsAccount(t)
	if r := a.run(t, "agent-settings", "apply", "--apply"); r.err != nil {
		t.Fatal(r.err)
	}
	a.assertSettings(t, "false", "false")
	if r := a.approve(t, undoArgs); r.err != nil {
		t.Fatal(r.err)
	}
	a.assertSettings(t, "true", "true")
	r := a.run(t, "agent-settings", "revert")
	says(t, r.stdout, "nothing to revert")
}

// A setting that a person already put back stays, and undo does the rest.
func TestUndoOfASettingAlreadyPutBack(t *testing.T) {
	a := newSettingsAccount(t)
	if r := a.run(t, "agent-settings", "apply", "--apply"); r.err != nil {
		t.Fatal(r.err)
	}
	a.person(t, "true")
	says(t, a.run(t, undoArgs...).stdout, "no change", "show-in-lock-screen")
	if r := a.approve(t, undoArgs); r.err != nil {
		t.Fatal(r.err)
	}
	a.assertSettings(t, "true", "true")
}

// A person changes the second setting while undo returns the first one.
func TestUndoStopsAtASettingThatChangesInBetween(t *testing.T) {
	a := newSettingsAccount(t)
	if r := a.run(t, "agent-settings", "apply", "--apply"); r.err != nil {
		t.Fatal(r.err)
	}
	a.afterSet = func() {
		a.afterSet = nil
		a.person(t, "true")
	}
	r := a.approve(t, undoArgs)
	if ExitCodeFor(r.err) != contract.ExitDriftFound {
		t.Fatalf("undo = %v\n%s", r.err, r.stdout)
	}
	says(t, r.stdout, "put back  gsettings:gsettings.gnome.notifications.gnome-settings-daemon.enable", "left      gsettings:gsettings.gnome.notifications.show-in-lock-screen")
	a.assertSettings(t, "true", "true")
	// The rest of the undo has nothing left to write.
	if r := a.approve(t, undoArgs); r.err != nil {
		t.Fatal(r.err)
	}
	a.assertSettings(t, "true", "true")
}

// With changes in both journals, one command changes only the named one.
func TestUndoOfTwoJournals(t *testing.T) {
	a := newSettingsAccount(t)
	a.opts.AgentPlacement = &AgentPlacementHooks{Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil }}
	for _, args := range [][]string{applyPlacement, {"agent-settings", "apply", "--apply"}} {
		if r := a.run(t, args...); r.err != nil {
			t.Fatalf("%v: %v", args, r.err)
		}
	}
	r := a.run(t, undoArgs...)
	if ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("undo of two journals = %v\n%s", r.err, r.stdout)
	}
	named := regexp.MustCompile(`--journal '([^']+)'`).FindAllStringSubmatch(r.stderr, -1)
	if len(named) != 2 {
		t.Fatalf("the message does not name two journals:\n%s", r.stderr)
	}
	for _, m := range named {
		a.assertSettings(t, "false", "false")
		if r := a.approve(t, append(slices.Clone(undoArgs), "--journal", m[1])); r.err != nil {
			t.Fatal(r.err)
		}
	}
	a.assertSettings(t, "true", "true")
	says(t, a.run(t, undoArgs...).stdout, "Nothing to undo")
}

// cutOff ends an apply after the desktop took the first value.
func (a *settingsAccount) cutOff(t *testing.T) {
	t.Helper()
	a.afterSet = func() { panic(errRecoveryCrash) }
	func() {
		defer func() {
			if r := recover(); r != errRecoveryCrash { //nolint:errorlint // the exact value this test panics with
				t.Fatalf("the apply ended with %v", r)
			}
		}()
		a.run(t, "agent-settings", "apply", "--apply")
	}()
	a.afterSet = nil
	a.table = platformtest.NewProcessTable("boot-2") // the machine restarted, so no command of the run is left
	if st := a.runner.State(); st.ShowInLockScreen == "true" && st.SettingsDaemonEnable == "true" {
		t.Fatal("the interrupted run changed nothing")
	}
}

// asAlpha1 turns the record of every run into one of alpha.1, which does not
// list settings.
func (a *settingsAccount) asAlpha1(t *testing.T) {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(a.opts.Getenv(xdgStateHomeEnv), "agent-workstation-kit/journal/agent-settings/backups/*/after.json"))
	if err != nil || len(found) == 0 {
		t.Fatalf("records of changes = %q, %v", found, err)
	}
	for _, path := range found {
		recordAsAlpha1(t, path)
	}
}

func recordAsAlpha1(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own journal
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version int    `json:"version"`
		RunID   string `json:"run_id"`
		Unit    string `json:"unit"`
		Files   []any  `json:"files"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Version = 1
	if data, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Settings of alpha.1 that `agent-settings revert` took back need no undo any
// more, whichever version ran that revert.
func TestUndoAfterTheOwnRevertOfSettingsOfAlpha1(t *testing.T) {
	for _, revertToo := range []bool{false, true} {
		a := newSettingsAccount(t)
		if r := a.run(t, "agent-settings", "apply", "--apply"); r.err != nil {
			t.Fatal(r.err)
		}
		a.asAlpha1(t)
		if r := a.run(t, "agent-settings", "revert", "--apply"); r.err != nil {
			t.Fatal(r.err)
		}
		a.assertSettings(t, "true", "true")
		if revertToo {
			a.asAlpha1(t)
		}
		r := a.run(t, undoArgs...)
		if r.err != nil {
			t.Fatalf("undo after the revert, also of alpha.1: %t = %v", revertToo, r.err)
		}
		says(t, r.stdout, "Nothing to undo")
		// The next circle has a record, so it can be undone.
		if r := a.run(t, "agent-settings", "apply", "--apply"); r.err != nil {
			t.Fatal(r.err)
		}
		if r := a.approve(t, undoArgs); r.err != nil {
			t.Fatal(r.err)
		}
		a.assertSettings(t, "true", "true")
	}
}

// A journal that cannot be undone is named, and the other part is undone.
func TestUndoGoesOnBesideSettingsOfAlpha1(t *testing.T) {
	a := newSettingsAccount(t)
	a.opts.AgentPlacement = &AgentPlacementHooks{Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil }}
	if r := a.run(t, "agent-settings", "apply", "--apply"); r.err != nil {
		t.Fatal(r.err)
	}
	a.asAlpha1(t)
	if r := a.run(t, applyPlacement...); r.err != nil {
		t.Fatal(r.err)
	}
	// The output shows the folder without links, such as /tmp on macOS.
	placed, err := filepath.EvalSymlinks(filepath.Join(a.opts.Getenv(homeEnv), wrapperFile))
	if err != nil {
		t.Fatal(err)
	}
	preview := a.run(t, undoArgs...)
	if preview.err != nil {
		t.Fatalf("preview = %v", preview.err)
	}
	says(t, preview.stdout, "remove    "+placed)
	says(t, preview.stderr, "Not part of this preview", "of agent-settings", "wskit agent-settings revert")
	r := a.approve(t, undoArgs)
	if ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("undo = %v, want exit %d for the part that is left", r.err, contract.ExitRefused)
	}
	says(t, r.stdout, "removed   "+placed)
	says(t, r.stderr, "this part is still as it was", "of agent-settings", "wskit agent-settings revert")
	if _, err := os.Lstat(placed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the other part was not undone: %v", err)
	}
	a.assertSettings(t, "false", "false")
	// The way that the message names works, and then nothing is left.
	if r := a.run(t, "agent-settings", "revert", "--apply"); r.err != nil {
		t.Fatal(r.err)
	}
	says(t, a.run(t, undoArgs...).stdout, "Nothing to undo")
}

// The own revert of agent-placement takes the lines of the kit out of a file
// that a person edited. Their lines stay, and nothing is left to undo.
func TestUndoAfterTheOwnRevertOfAnEditedPlacement(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	h.write(t, ".zshrc", h.read(t, ".zshrc")+recoveryLater)
	h.fails(t, contract.ExitDriftFound, []string{"wskit agent-placement revert"}, undoArgs...)
	h.ok(t, h.approved(t, revertPlacement)...)
	mine := h.read(t, ".zshrc")
	if mine != recoveryZshrc+recoveryLater {
		t.Fatalf(".zshrc after the own revert = %q", mine)
	}
	h.unchanged(t, func() { says(t, h.ok(t, undoArgs...), "Nothing to undo") })
	h.ok(t, applyPlacement...)
	h.ok(t, h.approved(t, undoArgs)...)
	if got := h.read(t, ".zshrc"); got != mine {
		t.Fatalf(".zshrc after the next circle = %q, want %q", got, mine)
	}
}

// alpha.1 does not note which settings it changed, so an undo refuses them.
func TestUndoRefusesSettingsOfAlpha1(t *testing.T) {
	a := newSettingsAccount(t)
	if r := a.run(t, "agent-settings", "apply", "--apply"); r.err != nil {
		t.Fatal(r.err)
	}
	a.asAlpha1(t)
	if r := a.run(t, undoArgs...); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("undo = %v\n%s", r.err, r.stdout)
	}
	a.assertSettings(t, "false", "false")
}

// Without the put-back, resume names the settings that are not as before the
// run, with the command for each, also after an interrupted run of alpha.1.
func TestResumeNamesTheSavedSettings(t *testing.T) {
	needsNoPutBack(t)
	for _, alpha1 := range []bool{false, true} {
		a := newSettingsAccount(t)
		a.cutOff(t)
		if alpha1 {
			a.asAlpha1(t)
		}
		before := a.runner.State()
		r := a.run(t, putBackArgs...)
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Fatalf("resume = %v\n%s", r.err, r.stdout)
		}
		a.assertSettings(t, before.ShowInLockScreen, before.SettingsDaemonEnable)
		says(t, r.stderr, "not available in this version", "state-0")
		a.runShown(t, r.stderr)
		a.assertSettings(t, "true", "true")
		closeByHand(t, r.stderr)
		if r := a.run(t, "agent-settings", "apply", "--apply"); r.err != nil {
			t.Fatal(r.err)
		}
		if r := a.approve(t, undoArgs); r.err != nil {
			t.Fatal(r.err)
		}
		a.assertSettings(t, "true", "true")
	}
}

// runShown runs the one gsettings command that the message shows.
func (a *settingsAccount) runShown(t *testing.T, message string) {
	t.Helper()
	shown := shownCommand.FindAllStringSubmatch(message, -1)
	if len(shown) != 1 || !strings.HasPrefix(shown[0][1], "gsettings set ") {
		t.Fatalf("the message does not show one command:\n%s", message)
	}
	argv := strings.Fields(shown[0][1])
	argv[0] = "/usr/bin/gsettings"
	if res, err := a.runner.Run(t.Context(), platform.ExecSpec{Argv: argv, Env: []string{"PATH=/usr/bin", "LANG=C"}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("%q = %+v, %v", argv, res, err)
	}
}

// The put-back refuses an interrupted run of alpha.1, and it stays open.
func TestPutBackRefusesSettingsOfAlpha1(t *testing.T) {
	needsPutBack(t)
	a := newSettingsAccount(t)
	a.cutOff(t)
	a.asAlpha1(t)
	before := a.runner.State()
	for range 2 {
		for _, args := range [][]string{putBackArgs, append(slices.Clone(putBackArgs), "--apply", "--approve-plan", "000000000000")} {
			r := a.run(t, args...)
			if ExitCodeFor(r.err) != contract.ExitRefused {
				t.Fatalf("%v = %v\n%s", args, r.err, r.stdout)
			}
			says(t, r.stderr, "cannot put back settings that 1.0.0-alpha.1 changed", "the run stays open", "by hand")
		}
		a.assertSettings(t, before.ShowInLockScreen, before.SettingsDaemonEnable)
	}
}

// The run was cut off before it noted that the value is its own. The setting
// stays, and the message shows the command that sets it back.
func TestPutBackOfInterruptedSettings(t *testing.T) {
	needsPutBack(t)
	a := newSettingsAccount(t)
	a.cutOff(t)
	before := a.runner.State()
	r := a.approve(t, putBackArgs)
	if ExitCodeFor(r.err) != contract.ExitDriftFound {
		t.Fatalf("put-back = %v\n%s", r.err, r.stdout)
	}
	a.assertSettings(t, before.ShowInLockScreen, before.SettingsDaemonEnable)
	a.runShown(t, r.stderr)
	a.assertSettings(t, "true", "true")
	says(t, a.run(t, putBackArgs...).stdout, "Nothing to put back")
}
