// Package recoverytest holds the checks of the recovery commands as a person
// meets them: a real process in a temporary home, killed for real, and then
// the next command. tests/recovery runs them against the finished program.
// internal/cli runs the same checks where a sandbox hides the boot session.
package recoverytest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Exit codes the recovery commands promise (contract.ExitCode). They are
// written out here because the checks look at the program from outside.
const (
	exitDone          = 0
	exitRefused       = 2
	exitPerson        = 3
	exitRecoveryBlock = 4
	exitDrift         = 6
)

const (
	ownZshrc  = "alias ll='ls -l'\n"
	ownBashrc = "export EDITOR=vi\n"
	laterLine = "export ADDED_LATER=1\n"
	// behindLink is in the file that a person's link points to.
	behindLink = "my own\n"
	// linkedZshrc is the file, beside ~/.zshrc, that a person's link points to.
	linkedZshrc = "dotfiles-zshrc"
	// absent is what read returns for a missing file.
	absent = "(absent)"

	zshrc    = ".zshrc"
	wrapper  = ".local/bin/agent-work-shell"
	stateDir = ".local/state/agent-workstation-kit"
	journal  = stateDir + "/journal"
	record   = journal + "/record.json"

	commandTimeout = 2 * time.Minute
)

// Program starts wskit. A non-empty killAt is WSKIT_FAULT_KILL_AT, for a
// build with fault injection; without it the release build runs.
type Program func(ctx context.Context, killAt string, args ...string) *exec.Cmd

const (
	apply      = "agent-placement apply --topology separate --apply"
	unitRevert = "agent-placement revert"
	resume     = "resume"
	putBack    = resume + " --restore-only"
	undo       = "revert --to baseline"

	nothingToPutBack = "Nothing to put back"
	nothingToUndo    = "Nothing to undo"
	// What resume says while the put-back is switched off.
	putsNothingBack    = "does not put files back after an interrupted run"
	nothingInterrupted = "No run of this account is interrupted"

	// Points at which a run had already finished its work.
	receiptWritten = "receipt.written"
	recordIdle     = "record.idle"
	// Points before the first change, and after each one.
	backedUp      = "backup.manifest"
	intentWritten = "intent.written"
	mutation      = "tx.mutation"
	// changed is a point after the run changed every file.
	changed = "apply.returned"
	// checked is the point after the run checked its work.
	checked = "verify.returned"
)

// Run runs every check. Each has its own home, so they run in parallel. putBack
// says whether the program offers the put-back after a crash
// (cli.PutBackOffered). Without it, the checks follow the steps by hand that
// resume names, and the checks of the put-back itself do not run.
func Run(t *testing.T, program Program, putBack bool) {
	newHome := func(t *testing.T, program Program) *home {
		t.Helper()
		h := newHome(t, program)
		h.putBack = putBack
		return h
	}
	t.Run("interrupted apply", func(t *testing.T) {
		for _, point := range []string{
			"atomic.temp", "atomic.renamed", "backup.entry:3", backedUp, intentWritten,
			mutation, mutation + ":2", mutation + ":4", changed, checked, receiptWritten, recordIdle,
		} {
			t.Run(point, func(t *testing.T) { interruptedApply(newHome(t, program), point) })
		}
	})
	t.Run("interrupted undo", func(t *testing.T) {
		for _, point := range []string{
			backedUp, intentWritten, mutation, mutation + ":2", receiptWritten, recordIdle,
		} {
			t.Run(point, func(t *testing.T) { interruptedUndo(newHome(t, program), point) })
		}
	})
	checks := map[string]func(*home){
		"undo shows, then acts once":         undoOnce,
		"undo with a later edit":             undoWithEdit,
		"undo with a link":                   undoWithLink,
		"interrupted unit revert":            interruptedUnitRevert,
		"unit revert that ends at its end":   endedUnitRevert,
		"no write permission":                noWritePermission,
		"files cannot grow":                  noSpace,
		"bad journals":                       badJournals,
		"missing backup":                     missingBackup,
		"no journal":                         noJournal,
		"what is not available":              notAvailable,
		"a preview approves only what it is": approval,
	}
	if putBack {
		t.Run("interrupted put-back", func(t *testing.T) {
			for _, point := range []string{"restore.start", "atomic.temp:2", "restore.entry", "restore.entry:2", "restore.done", recordIdle} {
				t.Run(point, func(t *testing.T) { interruptedPutBack(newHome(t, program), point) })
			}
		})
		checks["put back with a later edit"] = putBackWithEdit
		checks["put back with a link"] = putBackWithLink
		checks["two put-backs at once"] = twoPutBacks
	} else {
		checks["by hand with a later edit"] = byHandWithEdit
		checks["by hand with a link"] = byHandWithLink
	}
	for name, check := range checks {
		t.Run(name, func(t *testing.T) { check(newHome(t, program)) })
	}
}

// home is one account in a temporary folder.
type home struct {
	*testing.T
	program Program
	dir     string
	// before lists the account's own files as they were before wskit.
	before string
	// putBack: the program offers the put-back.
	putBack bool
}

func newHome(t *testing.T, program Program) *home {
	t.Helper()
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a home folder that only its owner may enter
		t.Fatal(err)
	}
	h := &home{T: t, program: program, dir: dir}
	h.write(zshrc, ownZshrc)
	h.write(".bashrc", ownBashrc)
	h.before = h.files(false)
	return h
}

func (h *home) path(name string) string { return filepath.Join(h.dir, name) }

func (h *home) write(name, content string) {
	h.Helper()
	if err := os.WriteFile(h.path(name), []byte(content), 0o600); err != nil {
		h.Fatal(err)
	}
}

func (h *home) read(name string) string {
	h.Helper()
	data, err := os.ReadFile(h.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return absent
	}
	if err != nil {
		h.Fatal(err)
	}
	return string(data)
}

// files lists the files and links of the home with their mode and content.
// Without state it leaves the kit's own state folder out.
func (h *home) files(state bool) string {
	h.Helper()
	var b strings.Builder
	err := filepath.WalkDir(h.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, h.dir+"/")
		if d.IsDir() {
			if rel == stateDir && !state {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			to, err := os.Readlink(p)
			b.WriteString(rel + " -> " + to + "\n")
			return err //nolint:wrapcheck // reported below
		}
		info, err := d.Info()
		if err != nil {
			return err //nolint:wrapcheck // reported below
		}
		data, err := os.ReadFile(p) //nolint:gosec // the check's own home
		b.WriteString(info.Mode().String() + " " + rel + ": " + string(data) + "\n")
		return err //nolint:wrapcheck // reported below
	})
	if err != nil {
		h.Fatal(err)
	}
	return b.String()
}

type outcome struct {
	code   int
	killed bool
	out    string
}

func (h *home) start(killAt, line string) outcome {
	h.Helper()
	ctx, cancel := context.WithTimeout(h.Context(), commandTimeout)
	defer cancel()
	return h.finish(ctx, h.program(ctx, killAt, strings.Fields(line)...), killAt)
}

func (h *home) finish(ctx context.Context, cmd *exec.Cmd, killAt string) outcome {
	h.Helper()
	// Nothing of the caller's environment reaches the program, above all
	// not its home.
	cmd.Env = append(cmd.Env, "HOME="+h.dir, "USER=agent", "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "WSKIT_PLAIN=1")
	if killAt != "" {
		cmd.Env = append(cmd.Env, "WSKIT_FAULT_KILL_AT="+killAt)
	}
	cmd.Dir = h.dir
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		h.Fatalf("%v did not end: %v\n%s", cmd.Args, ctx.Err(), out)
	}
	res := outcome{out: string(out)}
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		res.code = exit.ExitCode()
		ws, ok := exit.Sys().(syscall.WaitStatus)
		res.killed = ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL //nolint:misspell // Go API name
	default:
		h.Fatalf("%v: %v", cmd.Args, err)
	}
	return res
}

// run runs a command line that must end with code and print every want.
func (h *home) run(code int, line string, wants ...string) string {
	h.Helper()
	res := h.start("", line)
	if res.code != code {
		h.Fatalf("wskit %s: exit %d, want %d\n%s", line, res.code, code, res.out)
	}
	for _, want := range wants {
		if !strings.Contains(res.out, want) {
			h.Fatalf("wskit %s does not say %q:\n%s", line, want, res.out)
		}
	}
	return res.out
}

// kill runs a command line that must die at the point.
func (h *home) kill(point, line string) {
	h.Helper()
	if res := h.start(point, line); !res.killed {
		h.Fatalf("wskit %s was not killed at %s: exit %d\n%s", line, point, res.code, res.out)
	}
}

var approvalValue = regexp.MustCompile(`--approve-plan ([0-9a-f]{12})`)

// approved runs the preview, which changes nothing, and returns the command
// line that the preview offers.
func (h *home) approved(line string, wants ...string) string {
	h.Helper()
	var out string
	h.unchanged(func() { out = h.run(exitDone, line, wants...) })
	m := approvalValue.FindStringSubmatch(out)
	if m == nil {
		h.Fatalf("the preview of wskit %s shows no approval value:\n%s", line, out)
	}
	return line + " --apply --approve-plan " + m[1]
}

// unchanged proves that do changes no file, also none of the journal.
func (h *home) unchanged(do func()) {
	h.Helper()
	before := h.files(true)
	do()
	if after := h.files(true); after != before {
		h.Fatalf("a file changed\n--- before\n%s\n--- after\n%s", before, after)
	}
}

func (h *home) applied() {
	h.Helper()
	if got := h.read(zshrc); !strings.Contains(got, "agent-work-shell") || !strings.Contains(got, ownZshrc) || h.read(wrapper) == absent {
		h.Fatalf("the unit is not applied: %s = %q", zshrc, got)
	}
}

func (h *home) asBefore() {
	h.Helper()
	if after := h.files(false); after != h.before {
		h.Fatalf("the account is not as it was before wskit\n--- before\n%s\n--- after\n%s", h.before, after)
	}
}

// settle puts back whatever a killed command left, if it left anything. New
// changes are refused until then. The one file that the command was working on
// can stay; then settle runs the command that is shown for it. Without the
// put-back it follows the steps by hand.
func (h *home) settle() {
	h.Helper()
	if !h.putBack {
		h.settleByHand()
		return
	}
	if strings.Contains(h.run(exitDone, putBack), nothingToPutBack) {
		return
	}
	h.unchanged(func() { h.run(exitRecoveryBlock, apply); h.run(exitRecoveryBlock, undo) })
	line := h.approved(putBack)
	switch res := h.start("", line); res.code {
	case exitDone:
	case exitDrift:
		h.byHand(res.out, 1)
	default:
		h.Fatalf("wskit %s: exit %d\n%s", line, res.code, res.out)
	}
	h.unchanged(func() { h.run(exitDone, putBack, nothingToPutBack) })
}

var (
	shownCommand = regexp.MustCompile(`what is there now, run: (.+)`)
	shownStatus  = regexp.MustCompile(`in (\S+), change the status from "(\w+)" to "idle"`)
	// The words for a file that the kit leaves.
	shownCopy   = regexp.MustCompile(`To go back to how it was before, look first whether (.+) is a link or a folder\. If it is, stop and copy nothing\. Otherwise copy (.+) to (.+), with the owner (\d+):(\d+) and the mode ([0-7]+)\.`)
	shownRemove = regexp.MustCompile(`To go back to how it was before, remove (.+), which was not there before\.`)
	shownLink   = regexp.MustCompile(`To go back to how it was before, (.+) is a link to (.+) now\. wskit gives no step to copy or change anything through it\.`)
)

// settleByHand does what resume says after an interruption, while the program
// itself puts nothing back: it runs the command that is shown for each file, and
// then changes the status in the journal.
func (h *home) settleByHand() {
	h.Helper()
	var out string
	h.unchanged(func() { out = h.run(exitRefused, putBack, putsNothingBack) })
	if strings.Contains(out, nothingInterrupted) {
		return
	}
	h.unchanged(func() {
		h.run(exitRecoveryBlock, apply)
		h.run(exitRecoveryBlock, undo, putBack)
		for _, line := range []string{resume, resume + " --apply", putBack + " --apply --approve-plan 000000000000"} {
			h.run(exitRefused, line, putsNothingBack)
		}
	})
	files := len(shownCopy.FindAllString(out, -1)) + len(shownRemove.FindAllString(out, -1)) + len(shownLink.FindAllString(out, -1))
	if files > 0 && !strings.Contains(out, "Its saved copies are in "+h.path(journal+"/backups/")) {
		h.Fatalf("the folder of the saved copies is not named:\n%s", out)
	}
	h.byHand(out, files)
	m := shownStatus.FindStringSubmatch(out)
	if m == nil || m[1] != h.path(record) {
		h.Fatalf("the message does not say how to close the run:\n%s", out)
	}
	was := h.read(record)
	open := `"status": "` + m[2] + `"`
	if strings.Count(was, open) != 1 {
		h.Fatalf("%s does not hold %s once:\n%s", record, open, was)
	}
	h.write(record, strings.Replace(was, open, `"status": "idle"`, 1))
	h.unchanged(func() { h.run(exitRefused, putBack, nothingInterrupted) })
}

// byHand does what out tells a person in words for the files that stayed. No command
// is shown for a file. Each saved copy must be there. A target that is a link stops the
// copy, as the words say, and stays as it is.
func (h *home) byHand(out string, files int) {
	h.Helper()
	copies, removals := shownCopy.FindAllStringSubmatch(out, -1), shownRemove.FindAllStringSubmatch(out, -1)
	links := shownLink.FindAllStringSubmatch(out, -1)
	if len(copies)+len(removals)+len(links) != files {
		h.Fatalf("%d files have words, want %d:\n%s", len(copies)+len(removals)+len(links), files, out)
	}
	for _, m := range links {
		// A link gets no step: only its name and its target. The person decides.
		if to, err := os.Readlink(m[1]); err != nil || !strings.HasSuffix(m[2], to) {
			h.Fatalf("the words name the link %s to %s, but it is %q (%v)", m[1], m[2], to, err)
		}
	}
	for _, m := range shownCommand.FindAllStringSubmatch(out, -1) {
		if strings.HasPrefix(m[1], "rm ") || strings.Contains(m[1], "install ") {
			h.Fatalf("a command for a file is shown: %s", m[1])
		}
	}
	for _, m := range copies {
		target, saved := m[3], m[2]
		if m[1] != target {
			h.Fatalf("the words look at %s and copy to %s", m[1], target)
		}
		data, err := os.ReadFile(saved) //nolint:gosec // the saved copy that the message names
		if err != nil {
			h.Fatalf("the saved copy of %s: %v", target, err)
		}
		if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
			continue // the words say: stop and copy nothing
		}
		mode, err := strconv.ParseUint(m[6], 8, 32)
		if err != nil {
			h.Fatal(err)
		}
		next := filepath.Join(filepath.Dir(target), ".by-hand")
		if err := os.WriteFile(next, data, 0o600); err != nil { //nolint:gosec // below the home of the test
			h.Fatal(err)
		}
		if err := errors.Join(os.Chmod(next, os.FileMode(mode).Perm()), os.Rename(next, target)); err != nil {
			h.Fatal(err)
		}
	}
	for _, m := range removals {
		if err := os.Remove(m[1]); err != nil && !errors.Is(err, os.ErrNotExist) {
			h.Fatal(err)
		}
	}
}

// circle proves that the journal works on: apply again, and undo.
func (h *home) circle() {
	h.Helper()
	h.run(exitDone, apply)
	h.applied()
	h.run(exitDone, h.approved(undo))
	h.asBefore()
}

func interruptedApply(h *home, point string) {
	h.kill(point, apply)
	h.settle()
	if point == receiptWritten || point == recordIdle {
		h.applied() // the run had finished, so only its journal is closed
	} else {
		h.asBefore()
	}
	h.circle()
}

// interruptedUndo: a put-back returns to the applied state, and then the undo
// can run again.
func interruptedUndo(h *home, point string) {
	h.run(exitDone, apply)
	h.kill(point, h.approved(undo))
	h.settle()
	if point == receiptWritten || point == recordIdle {
		h.asBefore()
		h.run(exitDone, undo, nothingToUndo)
	} else {
		h.applied()
		h.run(exitDone, h.approved(undo))
		h.asBefore()
	}
	h.circle()
}

func interruptedPutBack(h *home, point string) {
	h.kill(changed, apply)
	h.kill(point, h.approved(putBack))
	h.settle()
	h.asBefore()
	h.circle()
}

func undoOnce(h *home) {
	h.run(exitDone, apply)
	h.run(exitDone, h.approved(undo, "put back  "+h.path(zshrc), "remove    "+h.path(wrapper), "Close programs", "Nothing was changed yet"),
		"put back  "+h.path(zshrc), "removed   "+h.path(wrapper))
	h.asBefore()
	h.unchanged(func() {
		h.run(exitDone, undo, nothingToUndo)
		h.run(exitDone, "agent-placement revert", "Nothing to undo")
	})
	h.circle()
}

func undoWithEdit(h *home) {
	h.run(exitDone, apply)
	line := h.approved(undo)
	h.write(zshrc, h.read(zshrc)+laterLine)
	h.unchanged(func() {
		h.run(exitDrift, undo, "nothing was undone", h.path(zshrc))
		h.run(exitDrift, line, "nothing was undone", h.path(zshrc))
	})
	// Only the permissions differ.
	h.write(zshrc, strings.TrimSuffix(h.read(zshrc), laterLine))
	if err := os.Chmod(h.path(zshrc), 0o640); err != nil { //nolint:gosec // the changed mode under test
		h.Fatal(err)
	}
	h.unchanged(func() { h.run(exitDrift, undo, h.path(zshrc)) })
	if err := os.Chmod(h.path(zshrc), 0o600); err != nil {
		h.Fatal(err)
	}
	h.run(exitDone, line)
	h.asBefore()
}

// link replaces .zshrc with a link to a file of the person.
func (h *home) link() {
	h.Helper()
	h.write(linkedZshrc, behindLink)
	if err := os.Remove(h.path(zshrc)); err != nil {
		h.Fatal(err)
	}
	if err := os.Symlink(linkedZshrc, h.path(zshrc)); err != nil {
		h.Fatal(err)
	}
}

func undoWithLink(h *home) {
	h.run(exitDone, apply)
	h.link()
	h.unchanged(func() { h.run(exitDrift, undo, "nothing was undone", h.path(zshrc)) })
}

func putBackWithEdit(h *home) {
	h.kill(changed, apply)
	for _, name := range []string{zshrc, wrapper} {
		h.write(name, h.read(name)+laterLine)
	}
	edited, script := h.read(zshrc), h.read(wrapper)
	out := h.run(exitDrift, h.approved(putBack, "leave     "+h.path(zshrc), "leave     "+h.path(wrapper)),
		"left      "+h.path(zshrc), "left      "+h.path(wrapper), "is saved at "+h.path(journal))
	if h.read(zshrc) != edited || h.read(wrapper) != script {
		h.Fatalf("%s = %q, wrapper %q", zshrc, h.read(zshrc), h.read(wrapper))
	}
	// The files still hold the kit's lines, so an undo names them until the
	// person runs the commands that the message shows.
	h.unchanged(func() {
		h.run(exitDone, putBack, nothingToPutBack)
		h.run(exitDrift, undo, "nothing was undone", h.path(zshrc), h.path(wrapper))
	})
	h.byHand(out, 2)
	h.asBefore()
	h.run(exitDone, h.approved(undo))
	h.asBefore()
	h.circle()
}

func putBackWithLink(h *home) {
	h.kill(changed, apply)
	h.link()
	out := h.run(exitDrift, h.approved(putBack), "left      "+h.path(zshrc))
	if to, err := os.Readlink(h.path(zshrc)); err != nil || to != linkedZshrc || h.read(linkedZshrc) != behindLink {
		h.Fatalf("the link or the file behind it changed: %q, %v", to, err)
	}
	h.byHand(out, 1)
	h.linkStays()
}

// byHandWithEdit: the person added a line since the interruption, and adds it
// again after the steps. It then belongs to the file, also after an undo.
func byHandWithEdit(h *home) {
	h.kill(changed, apply)
	h.write(zshrc, h.read(zshrc)+laterLine)
	h.unchanged(func() {
		h.run(exitRefused, putBack, h.path(zshrc)+": it is different", h.path(wrapper)+": it was not there before the run")
	})
	h.settle()
	h.asBefore()
	h.write(zshrc, ownZshrc+laterLine)
	h.before = h.files(false)
	h.circle()
}

func byHandWithLink(h *home) {
	h.kill(changed, apply)
	h.link()
	h.settle()
	h.linkStays()
}

// linkStays: the words say to stop at a link and copy nothing, so the link and the file
// behind it are as they were.
func (h *home) linkStays() {
	h.Helper()
	if to, err := os.Readlink(h.path(zshrc)); err != nil || to != linkedZshrc || h.read(linkedZshrc) != behindLink {
		h.Fatalf("after the words: the link %q, %v, the file behind the link = %q", to, err, h.read(linkedZshrc))
	}
}

// endedUnitRevert kills the revert after its last file change. The files alone look as
// if there were nothing to undo, but the run is open: every command says so.
func endedUnitRevert(h *home) {
	for _, point := range []string{changed, checked, receiptWritten} {
		h.run(exitDone, apply)
		h.kill(point, h.approved(unitRevert))
		h.unchanged(func() {
			lines := []string{unitRevert, unitRevert + " --apply", apply, "agent-placement plan", "agent-placement apply"}
			if point != receiptWritten { // a finished run keeps no other part out
				lines = append(lines, "shell plan", "shell apply", "runtimes plan")
			}
			for _, line := range lines {
				h.run(exitRecoveryBlock, line, "wskit "+putBack)
			}
		})
		h.settle()
		if out := h.run(exitDone, unitRevert); !strings.Contains(out, nothingToUndo) {
			h.run(exitDone, h.approved(unitRevert))
		}
		h.asBefore()
	}
}

func interruptedUnitRevert(h *home) {
	h.run(exitDone, apply)
	h.kill(mutation+":2", h.approved(unitRevert, "remove    "+h.path(wrapper)))
	h.settle()
	h.applied()
	h.run(exitDone, h.approved(unitRevert), "removed   "+h.path(wrapper))
	h.asBefore()
	h.unchanged(func() { h.run(exitDone, undo, nothingToUndo) })
}

// twoPutBacks starts two at once. One may find the other at work (exit 4);
// together they put the run back exactly once.
func twoPutBacks(h *home) {
	h.kill(changed, apply)
	line := h.approved(putBack)
	ctx, cancel := context.WithTimeout(h.Context(), commandTimeout)
	defer cancel()
	var wg sync.WaitGroup
	results := make([]outcome, 2)
	for i := range results {
		wg.Go(func() { results[i] = h.finish(ctx, h.program(ctx, "", strings.Fields(line)...), "") })
	}
	wg.Wait()
	done := 0
	for _, r := range results {
		if r.code != exitDone && r.code != exitRecoveryBlock {
			h.Fatalf("exit %d\n%s", r.code, r.out)
		}
		if strings.Contains(r.out, "put back  "+h.path(zshrc)) {
			done++
		}
	}
	if done != 1 {
		h.Fatalf("%d of two commands put the run back, want one: %+v", done, results)
	}
	h.asBefore()
	h.circle()
}

func noWritePermission(h *home) {
	if os.Geteuid() == 0 {
		h.Skip("root ignores folder modes")
	}
	h.run(exitDone, apply)
	line, bin := h.approved(undo), h.path(".local/bin")
	if err := os.Chmod(bin, 0o500); err != nil { //nolint:gosec // the read-only folder under test
		h.Fatal(err)
	}
	h.Cleanup(func() { _ = os.Chmod(bin, 0o700) }) //nolint:gosec // lets the temporary home be removed
	if res := h.start("", line); res.code == exitDone || !strings.Contains(res.out, "not done  "+h.path(wrapper)) {
		h.Fatalf("without write permission: exit %d\n%s", res.code, res.out)
	}
	if err := os.Chmod(bin, 0o700); err != nil { //nolint:gosec // private folder
		h.Fatal(err)
	}
	h.settle()
	h.run(exitDone, h.approved(undo))
	h.asBefore()
	h.circle()
}

// noSpace limits how large a file may grow, which fails writes the way a full
// disk does, at another place for each limit. Afterwards the undo goes on.
func noSpace(h *home) {
	failed := 0
	for _, blocks := range []string{"1", "2", "4"} {
		h.run(exitDone, apply)
		line := h.approved(undo)
		ctx, cancel := context.WithTimeout(h.Context(), commandTimeout)
		cmd := h.program(ctx, "", strings.Fields(line)...)
		limited := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", `ulimit -f "$0" && exec "$@"`, blocks}, cmd.Args...)...) //nolint:gosec // the program under test
		limited.Env = cmd.Env
		res := h.finish(ctx, limited, "")
		cancel()
		if res.code != exitDone {
			failed++
			h.settle()
			h.run(exitDone, h.approved(undo))
		}
		h.asBefore()
	}
	if failed == 0 {
		h.Fatal("no limit made a write fail, so nothing was checked")
	}
}

// secondLine is another command that acts on an interrupted run: the approved
// put-back, or resume without a flag while the put-back is switched off.
func (h *home) secondLine() string {
	h.Helper()
	if h.putBack {
		return h.approved(putBack)
	}
	return resume
}

// finishRun ends the interrupted run of an apply with the line of secondLine.
func (h *home) finishRun(line string) {
	h.Helper()
	if h.putBack {
		h.run(exitDone, line)
	} else {
		h.settle()
	}
	h.asBefore()
}

func badJournals(h *home) {
	h.kill(changed, apply)
	line, good := h.secondLine(), h.read(record)
	for name, bad := range map[string]string{
		"empty":         "",
		"cut":           good[:len(good)/2],
		"changed":       strings.Replace(good, "{", `{"added": 1,`, 1),
		"other version": strings.Replace(good, `"version": 3`, `"version": 9`, 1),
	} {
		h.write(record, bad)
		h.unchanged(func() {
			for _, l := range []string{putBack, line, undo} {
				if res := h.start("", l); res.code != exitRecoveryBlock || !strings.Contains(res.out, h.path(journal)) {
					h.Fatalf("%s journal: wskit %s: exit %d\n%s", name, l, res.code, res.out)
				}
			}
		})
	}
	h.write(record, good)
	h.finishRun(line)
}

// missingBackup takes the saved originals away: nothing may change, and the
// run stays open.
func missingBackup(h *home) {
	h.kill(changed, apply)
	line, backups := h.secondLine(), h.path(journal+"/backups")
	if err := os.Rename(backups, h.path("moved")); err != nil {
		h.Fatal(err)
	}
	h.unchanged(func() {
		h.run(exitRecoveryBlock, putBack)
		h.run(exitRecoveryBlock, line)
		h.run(exitRecoveryBlock, apply)
	})
	if err := os.Rename(h.path("moved"), backups); err != nil {
		h.Fatal(err)
	}
	h.finishRun(line)
}

func noJournal(h *home) {
	code, says := exitDone, nothingToPutBack
	if !h.putBack {
		code, says = exitRefused, nothingInterrupted
	}
	h.unchanged(func() {
		h.run(code, putBack, says)
		h.run(code, putBack+" --apply", says)
		h.run(exitDone, undo, nothingToUndo)
		h.run(exitDone, undo+" --apply", nothingToUndo)
		h.run(exitRefused, putBack+" --journal "+h.path("missing"), "no such file")
	})
}

func notAvailable(h *home) {
	h.kill(changed, apply)
	h.unchanged(func() {
		for _, line := range []string{
			"adopt", "adopt agent-placement --apply", "unmanage", "unmanage agent-placement --apply",
			resume, resume + " --apply", undo + " --drift keep", undo + " --drift overwrite --apply", "revert --to another-point --apply",
		} {
			h.run(exitRefused, line, "not available in this version")
		}
		// The way back to the stable mark is only a list, and only for an administrator.
		h.run(exitRefused, "revert --to stable --apply", "takes no --apply", "Nothing was changed")
		h.run(exitPerson, "revert --to stable", "this needs an administrator", "nothing was changed")
	})
}

func approval(h *home) {
	h.run(exitDone, apply)
	line := h.approved(undo)
	h.unchanged(func() {
		h.run(exitPerson, undo+" --apply", "--approve-plan")
		h.run(exitPerson, undo+" --apply --approve-plan 000000000000")
	})
	// The value of an earlier circle does not approve this one.
	h.run(exitDone, line)
	h.run(exitDone, apply)
	h.unchanged(func() { h.run(exitPerson, line) })
}
