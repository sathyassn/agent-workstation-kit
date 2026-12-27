package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

const (
	miseConfig    = runtimes.MiseConfigRelPath
	miseLock      = runtimes.MiseLockfileRelPath
	installedFile = "installed"
	ownMiseConfig = "[tools]\npython = \"3.13.1\"\n"
)

var (
	applyRuntimes  = []string{"runtimes", "apply", "--apply"}
	revertRuntimes = []string{"runtimes", "revert"}
)

// runtimesHome is an account with a stand-in for mise. installs are the
// commands that would have downloaded something.
type runtimesHome struct {
	*recoveryHome
	installs []platform.LaunchSpec
}

func newRuntimesHome(t *testing.T) *runtimesHome {
	t.Helper()
	h := &runtimesHome{recoveryHome: newRecoveryHome(t)}
	for _, dir := range []string{filepath.Dir(miseConfig), ".local/bin"} {
		if err := os.MkdirAll(h.path(dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tool, err := filepath.Abs(filepath.Join("testdata", "mise-stand-in"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tool, h.path(".local/bin/mise")); err != nil {
		t.Fatal(err)
	}
	h.onRun = func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		h.installs = append(h.installs, spec)
		return contract.CommandResult{}, os.WriteFile(h.path(installedFile), nil, 0o600)
	}
	return h
}

// noFiles proves that neither file of the part is there.
func (h *runtimesHome) noFiles(t *testing.T) {
	t.Helper()
	for _, name := range []string{miseConfig, miseLock} {
		if got := h.read(t, name); got != "(absent)" {
			t.Fatalf("%s = %q, want no file", name, got)
		}
	}
}

func TestRuntimesPartWholeCircle(t *testing.T) {
	h := newRuntimesHome(t)
	h.unchanged(t, func() {
		for _, args := range [][]string{{"runtimes", "plan"}, {"runtimes", "apply"}} {
			says(t, h.ok(t, args...), "create "+h.path(miseConfig), "create "+h.path(miseLock), "set mise:install",
				"An undo does not take back: the runtimes that mise downloaded")
		}
		says(t, h.ok(t, "runtimes", "status"), "not in place", "no changes recorded")
		says(t, h.ok(t, revertRuntimes...), "Nothing to undo")
		h.fails(t, contract.ExitFailed, nil, "runtimes", "verify")
	})
	if len(h.installs) != 0 {
		t.Fatalf("a command without --apply started %v", h.installs)
	}
	says(t, h.ok(t, applyRuntimes...), "Applied runtimes", "wskit runtimes revert")
	if len(h.installs) != 1 {
		t.Fatalf("%d installs, want 1", len(h.installs))
	}
	want := []string{"/usr/bin/env", "MISE_GLOBAL_CONFIG_FILE=" + h.path(miseConfig), h.path(".local/bin/mise"), "install", "--locked"}
	if got := h.installs[0]; !slices.Equal(got.Argv, want) || got.Dir != "/" {
		t.Fatalf("the install ran %q in %s, want %q", got.Argv, got.Dir, want)
	}
	config := h.read(t, miseConfig)
	if !strings.Contains(config, `node = "24.18.0"`) || !strings.Contains(h.read(t, miseLock), "[tools.node.platforms.") {
		t.Fatalf("config %q\nlock %q", config, h.read(t, miseLock))
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, "runtimes", "verify"), "runtimes: verified")
		says(t, h.ok(t, "runtimes", "status"), "runtimes: in place", "can take the changes back")
	})
	// A second apply finds nothing to change and installs nothing.
	says(t, h.ok(t, applyRuntimes...), "no file changes needed")
	if len(h.installs) != 1 || h.read(t, miseConfig) != config {
		t.Fatalf("after a second apply: %d installs, config %q", len(h.installs), h.read(t, miseConfig))
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, revertRuntimes...), "Undo all changes of runtimes", "remove    "+h.path(miseConfig), "remove    "+h.path(miseLock),
			"These stay: mise itself, the versions of Node.js that it installed, and the folder ~/.config/mise.")
	})
	h.ok(t, h.approved(t, revertRuntimes)...)
	h.noFiles(t)
	if h.read(t, installedFile) == "(absent)" {
		t.Fatal("the undo took the download back, and the preview says that it stays")
	}
	// The circle works again, this time with the command for the whole account.
	h.ok(t, applyRuntimes...)
	h.ok(t, h.approved(t, undoArgs)...)
	h.noFiles(t)
}

func TestRuntimesPartJSON(t *testing.T) {
	h := newRuntimesHome(t)
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, "runtimes", "plan", "--json")))
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "runtimes", "explain", "--json")))
	h.ok(t, applyRuntimes...)
	validateJSON(t, compileSchema(t, "status"), []byte(h.ok(t, "runtimes", "status", "--json")))
}

// A file of a person is not replaced.
func TestRuntimesPartIsBlocked(t *testing.T) {
	for _, name := range []string{miseConfig, miseLock} {
		t.Run(filepath.Base(name), func(t *testing.T) {
			h := newRuntimesHome(t)
			h.write(t, name, ownMiseConfig)
			h.unchanged(t, func() {
				wants := []string{h.path(name) + " exists and wskit did not write it", "Move it away first"}
				says(t, h.ok(t, "runtimes", "apply"), wants...)
				h.fails(t, contract.ExitRefused, wants, applyRuntimes...)
			})
			if len(h.installs) != 0 {
				t.Fatalf("a refused apply started %v", h.installs)
			}
			if err := os.Rename(h.path(name), h.path("mine")); err != nil {
				t.Fatal(err)
			}
			h.ok(t, applyRuntimes...)
		})
	}
}

// withoutFolders takes the folder of mise away, and the one above it.
func (h *runtimesHome) withoutFolders(t *testing.T) {
	t.Helper()
	for _, dir := range []string{h.path(filepath.Dir(miseConfig)), h.path(".config")} {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
	}
}

// A new account has no folder for mise. The apply makes it for this account alone,
// also after an install that failed, and the undo leaves it, as the preview says.
func TestRuntimesPartMakesTheFolder(t *testing.T) {
	h := newRuntimesHome(t)
	h.withoutFolders(t)
	h.unchanged(t, func() {
		says(t, h.ok(t, "runtimes", "apply"), "An undo does not take back: the folder "+h.path(".config")+", which this part makes",
			"An undo does not take back: the folder "+h.path(filepath.Dir(miseConfig))+", which this part makes")
		h.fails(t, contract.ExitFailed, nil, "runtimes", "verify")
	})
	works := h.onRun
	h.onRun = func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		return contract.CommandResult{ExitCode: 1}, nil
	}
	h.fails(t, contract.ExitFailed, []string{"mise install --locked exited 1"}, applyRuntimes...)
	h.noFiles(t)
	h.onRun = works
	h.withoutFolders(t)
	h.ok(t, applyRuntimes...)
	says(t, h.ok(t, "runtimes", "verify"), "runtimes: verified")
	h.ok(t, h.approved(t, revertRuntimes)...)
	h.noFiles(t)
	for _, dir := range []string{".config", filepath.Dir(miseConfig)} {
		if info, err := os.Stat(h.path(dir)); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s after the undo: %v, %v, want a folder for this account alone", dir, info, err)
		}
	}
}

// The part writes through no link, and it says so before it installs anything.
func TestRuntimesPartRefusesALinkAboveTheFolder(t *testing.T) {
	h := newRuntimesHome(t)
	h.withoutFolders(t)
	if err := os.Symlink(t.TempDir(), h.path(".config")); err != nil {
		t.Fatal(err)
	}
	h.unchanged(t, func() {
		for _, args := range [][]string{{"runtimes", "apply"}, applyRuntimes} {
			h.fails(t, contract.ExitFailed, []string{h.path(".config") + " is not a directory"}, args...)
		}
	})
	if len(h.installs) != 0 {
		t.Fatalf("a refused apply started %v", h.installs)
	}
}

// withoutMise is an account of osName that has no mise yet. The installer of the kit
// puts the stand-in there.
func (h *runtimesHome) withoutMise(t *testing.T, osName string) {
	t.Helper()
	mise := h.path(".local/bin/mise")
	tool, err := os.Readlink(mise)
	if err == nil {
		err = os.Remove(mise)
	}
	if err != nil {
		t.Fatal(err)
	}
	python, err := filepath.Abs(filepath.Join("testdata", "python-stand-in"))
	if err != nil {
		t.Fatal(err)
	}
	h.mise = runtimes.MiseSource{
		OS: osName, Python: python, Homebrew: []string{h.path("homebrew")},
		Look: func(string) (string, error) { return "", os.ErrNotExist },
	}
	installs := h.onRun
	h.onRun = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if spec.Argv[0] != python {
			return installs(ctx, spec)
		}
		h.installs = append(h.installs, spec)
		return contract.CommandResult{}, os.Symlink(tool, mise)
	}
}

// On a new Ubuntu account one apply installs mise and then Node.js. The undo leaves
// mise, and a second apply does not install it again.
func TestRuntimesPartInstallsMise(t *testing.T) {
	h := newRuntimesHome(t)
	h.withoutMise(t, "linux")
	h.unchanged(t, func() {
		says(t, h.ok(t, "runtimes", "apply"), "set mise:program mise@2026.12.7", "An undo does not take back: mise itself, in ~/.local/bin/mise")
		h.fails(t, contract.ExitFailed, nil, "runtimes", "verify")
	})
	h.ok(t, applyRuntimes...)
	if len(h.installs) != 2 || h.installs[1].Argv[2] != h.path(".local/bin/mise") {
		t.Fatalf("the apply ran %v, want the installer of mise and then mise", h.installs)
	}
	first := h.installs[0]
	if first.Argv[1] != "-I" || !slices.Equal(first.Argv[3:], []string{"--baseline", "--apply"}) {
		t.Errorf("the installer ran as %q", first.Argv)
	}
	if _, err := os.Stat(first.Argv[2]); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the unpacked installer is still there: %v", err)
	}
	says(t, h.ok(t, "runtimes", "verify"), "runtimes: verified")
	says(t, h.ok(t, applyRuntimes...), "no file changes needed")
	h.ok(t, h.approved(t, revertRuntimes)...)
	h.noFiles(t)
	if _, err := os.Stat(h.path(".local/bin/mise")); err != nil {
		t.Errorf("the undo took mise away: %v", err)
	}
	if len(h.installs) != 2 {
		t.Errorf("mise was installed again: %v", h.installs)
	}
}

// What stands in the way of the installer is in the preview, and nothing starts.
func TestRuntimesPartCannotInstallMise(t *testing.T) {
	for name, tc := range map[string]struct {
		osName, refuse, python, want string
	}{
		"open folder": {osName: "linux", refuse: "other accounts may write into ~/.local; run: chmod g-w ~/.local", want: "the installer of the kit stopped: other accounts may write into ~/.local; run: chmod g-w ~/.local"},
		"no Python":   {osName: "linux", python: "/nowhere/python3", want: "sudo apt-get install python3"},
		"a Mac":       {osName: "macos", want: "wskit packages-user apply"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRuntimesHome(t)
			h.withoutMise(t, tc.osName)
			if tc.python != "" {
				h.mise.Python = tc.python
			}
			if tc.refuse != "" {
				h.write(t, "refuse", tc.refuse+"\n")
			}
			h.unchanged(t, func() {
				says(t, h.ok(t, "runtimes", "apply"), "blocked: mise is not installed", tc.want)
				h.fails(t, contract.ExitRefused, []string{tc.want}, applyRuntimes...)
			})
			if len(h.installs) != 0 {
				t.Errorf("a refused apply started %v", h.installs)
			}
		})
	}
}

// A new account on a Mac has no Homebrew in its PATH.
func TestRuntimesPartFindsTheMiseOfHomebrew(t *testing.T) {
	h := newRuntimesHome(t)
	h.withoutMise(t, "macos")
	tool, err := filepath.Abs(filepath.Join("testdata", "mise-stand-in"))
	if err == nil {
		err = os.Mkdir(h.path("homebrew"), 0o700)
	}
	if err == nil {
		err = os.Symlink(tool, h.path("homebrew/mise"))
	}
	if err != nil {
		t.Fatal(err)
	}
	h.ok(t, applyRuntimes...)
	if len(h.installs) != 1 || h.installs[0].Argv[2] != h.path("homebrew/mise") {
		t.Fatalf("the apply ran %v", h.installs)
	}
}

// If the source does not confirm the checksum, nothing is written or started.
func TestRuntimesPartNeedsTheSource(t *testing.T) {
	h := newRuntimesHome(t)
	h.checkPin = func(_ context.Context, pin runtimes.RuntimePin) error {
		return fmt.Errorf("%w: the stand-in lists another checksum for %s", runtimes.ErrChecksumMismatch, pin.Name)
	}
	h.unchanged(t, func() {
		for _, args := range [][]string{{"runtimes", "plan"}, applyRuntimes} {
			h.fails(t, contract.ExitFailed, []string{"lists another checksum for node"}, args...)
		}
	})
	if len(h.installs) != 0 {
		t.Fatalf("an unchecked version was installed: %v", h.installs)
	}
}

// An install that fails, or that installs nothing, leaves no file behind.
func TestRuntimesPartAfterAFailedInstall(t *testing.T) {
	for name, tc := range map[string]struct {
		exit int
		want string
	}{
		"fails":            {exit: 1, want: "mise install --locked exited 1"},
		"installs nothing": {exit: 0, want: "runtimes"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRuntimesHome(t)
			works := h.onRun
			h.onRun = func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
				return contract.CommandResult{ExitCode: tc.exit}, nil
			}
			h.fails(t, contract.ExitFailed, []string{tc.want}, applyRuntimes...)
			h.noFiles(t)
			h.unchanged(t, func() {
				says(t, h.ok(t, "runtimes", "status"), "not in place")
				says(t, h.ok(t, revertRuntimes...), "Nothing to undo")
			})
			h.onRun = works
			h.ok(t, applyRuntimes...)
			h.ok(t, h.approved(t, revertRuntimes)...)
			h.noFiles(t)
		})
	}
}

// An edit during the install cannot be told apart from a change of mise. The
// failed apply removes the file, and the message and the status name the copy.
func TestRuntimesPartKeepsAnEditDuringTheInstall(t *testing.T) {
	h := newRuntimesHome(t)
	h.onRun = func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		h.write(t, miseConfig, ownMiseConfig)
		return contract.CommandResult{ExitCode: 1}, nil
	}
	failed := h.fails(t, contract.ExitFailed, []string{"mise install --locked exited 1", h.path(miseConfig), "your edit is in"}, applyRuntimes...)
	h.noFiles(t)
	copies, err := filepath.Glob(filepath.Join(h.partJournal(contract.UnitRuntimes), "backups", "*", "kept-*"))
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies = %q, %v, want one", copies, err)
	}
	if data, err := os.ReadFile(copies[0]); err != nil || string(data) != ownMiseConfig {
		t.Fatalf("the copy holds %q, %v, want %q", data, err, ownMiseConfig)
	}
	says(t, failed.stderr, copies[0])
	h.unchanged(t, func() {
		says(t, h.ok(t, "runtimes", "status"), "kept: "+h.path(miseConfig), copies[0])
		asJSON := h.ok(t, "runtimes", "status", "--json")
		validateJSON(t, compileSchema(t, "status"), []byte(asJSON))
		says(t, asJSON, `"kept_copies"`, copies[0])
	})
	// A person who took over the edit removes the copy, and the status is quiet.
	if err := os.Remove(copies[0]); err != nil {
		t.Fatal(err)
	}
	if out := h.ok(t, "runtimes", "status"); strings.Contains(out, "kept:") {
		t.Fatalf("the status names a copy that is gone:\n%s", out)
	}
}

// A person's change to a file of the part is neither written over nor removed.
func TestRuntimesPartKeepsAnEditedFile(t *testing.T) {
	h := newRuntimesHome(t)
	h.ok(t, applyRuntimes...)
	config := h.read(t, miseConfig)
	h.write(t, miseConfig, config+"python = \"3.13.1\"\n")
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"runtimes was not applied, and wskit changed nothing", h.path(miseConfig)}, applyRuntimes...)
		h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(miseConfig)}, revertRuntimes...)
		says(t, h.ok(t, "runtimes", "status"), "a file changed since")
	})
	h.write(t, miseConfig, config)
	h.ok(t, h.approved(t, revertRuntimes)...)
	h.noFiles(t)
}

// After an interruption no command writes or installs anything. The steps that
// resume names lead back to the state before the run, and the part works again.
func TestRuntimesPartAfterAnInterruption(t *testing.T) {
	needsNoPutBack(t)
	h := newRuntimesHome(t)
	h.ok(t, applyRuntimes...)
	h.openRun(t, contract.UnitRuntimes)
	installs := len(h.installs)
	var message string
	h.unchanged(t, func() {
		for _, args := range [][]string{applyRuntimes, revertRuntimes, {"runtimes", "status"}} {
			h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume", "by hand"}, args...)
		}
		message = h.fails(t, contract.ExitRefused, []string{
			"of runtimes was interrupted", h.path(miseConfig) + ": it was not there before the run",
			h.path(miseLock) + ": it was not there before the run", h.partJournal(contract.UnitRuntimes) + "/backups/",
		}, putBackArgs...).stderr
	})
	if len(h.installs) != installs {
		t.Fatalf("a refused command started %v", h.installs[installs:])
	}
	for _, m := range shownCommand.FindAllStringSubmatch(message, -1) {
		if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", m[1]).CombinedOutput(); err != nil { //nolint:gosec // the command under test
			t.Fatalf("%s: %v\n%s", m[1], err, out)
		}
	}
	h.noFiles(t)
	closeByHand(t, message)
	h.ok(t, applyRuntimes...)
	h.ok(t, h.approved(t, revertRuntimes)...)
	h.noFiles(t)
}

// Two parts without a common file can be undone in any order.
func TestRuntimesPartBesideShell(t *testing.T) {
	h := newRuntimesHome(t)
	h.ok(t, applyShell...)
	h.ok(t, applyRuntimes...)
	h.unchanged(t, func() {
		r := h.fails(t, contract.ExitRefused, []string{"2 journals have work", h.partJournal(contract.UnitShell), h.partJournal(contract.UnitRuntimes)}, undoArgs...)
		if strings.Contains(r.stderr, "Keep this order") {
			t.Fatalf("the message asks for an order that nothing needs:\n%s", r.stderr)
		}
	})
	// A changed block holds shell back. The message still names the way for
	// runtimes, and that command works.
	block := h.read(t, ".zshrc")
	h.write(t, ".zshrc", strings.Replace(block, "PAGER=less", "PAGER=more", 1))
	free := append(slices.Clone(undoArgs), "--journal", h.partJournal(contract.UnitRuntimes))
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{h.path(".zshrc"), "Nothing holds the other parts back", "--journal '" + free[len(free)-1] + "'"}, undoArgs...)
	})
	h.ok(t, h.approved(t, free)...)
	h.noFiles(t)
	h.write(t, ".zshrc", block)
	h.ok(t, applyRuntimes...)
	h.ok(t, h.approved(t, revertShell)...)
	if h.read(t, miseConfig) == "(absent)" {
		t.Fatal("the undo of shell removed a file of runtimes")
	}
	h.ok(t, h.approved(t, revertRuntimes)...)
	h.atStart(t)
	h.noFiles(t)
}
