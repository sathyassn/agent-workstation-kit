package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// These tests give no provider to the commands, as the shipped program does. So the
// commands themselves find out whether this system has the program behind a setting.

const (
	// presentProgram stands for a gsettings that is there. It is a file of the
	// administrator on every system, as the check of the program asks for. No test
	// starts it.
	presentProgram = "/usr/bin/env"
	missingProgram = "/usr/bin/wskit-test-no-such-program"

	lockScreenSetting = "gsettings:gsettings.gnome.notifications.show-in-lock-screen"
	daemonSetting     = "gsettings:gsettings.gnome.notifications.gnome-settings-daemon.enable"
)

var settingsVerify = []string{"agent-settings", "verify"}

// wiredAccount is an account whose desktop the commands look for themselves.
type wiredAccount struct {
	*loginAccount
	// program is where gsettings is. It can change between two commands.
	program string
	// answer is what gsettings says to every command. Without it a made-up desktop
	// answers.
	answer *platform.ExecResult
}

// newWiredAccount gives an account on osName. With session somebody is signed in at
// a GNOME desktop; without it the commands look for a session and find none.
func newWiredAccount(t *testing.T, osName, program string, session bool) *wiredAccount {
	t.Helper()
	a := &wiredAccount{loginAccount: newLoginAccount(t, osName == platform.Linux), program: program}
	a.opts.AgentSettingsProvider = nil
	a.through = a
	a.opts.gsettings = func(p *linux.GSettingsProvider) {
		p.GSettings, p.Runner = a.program, a
		if session {
			p.CheckSession = func(context.Context) (bool, string, error) { return true, "", nil }
		}
	}
	return a
}

// Run is what the system does with a command: it starts no program that is not
// there.
func (a *wiredAccount) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if _, err := os.Stat(spec.Argv[0]); err != nil {
		return platform.ExecResult{}, &fs.PathError{Op: "start", Path: spec.Argv[0], Err: fs.ErrNotExist}
	}
	if a.answer != nil {
		return *a.answer, nil
	}
	spec.Argv = append([]string{linux.DefaultGSettingsBin}, spec.Argv[1:]...)
	return a.runner.Run(ctx, spec) //nolint:wrapcheck // the stand-in is part of this test
}

// noSchemas is the answer of gsettings on the image of Ubuntu 26.04 without a
// desktop.
func noSchemas() *platform.ExecResult {
	return &platform.ExecResult{ExitCode: 1, Stderr: "No schemas installed\n"}
}

// undo takes everything back and returns what the command said.
func (a *wiredAccount) undo(t *testing.T) string {
	t.Helper()
	r := a.approve(t, settingsRevert)
	if r.err != nil {
		t.Fatalf("the undo: %v\n%s", r.err, r.stderr)
	}
	return r.stdout
}

// inPlace fails unless verify and status find everything as an apply left it.
func (a *wiredAccount) inPlace(t *testing.T) {
	t.Helper()
	a.ok(t, settingsVerify...)
	says(t, a.ok(t, settingsStatus...), "applied=true")
}

// notInPlace fails unless verify and status both say that the files are missing.
func (a *wiredAccount) notInPlace(t *testing.T, names ...string) {
	t.Helper()
	r := a.run(t, settingsVerify...)
	if ExitCodeFor(r.err) != contract.ExitFailed {
		t.Errorf("verify: exit %d, want %d\n%s", ExitCodeFor(r.err), contract.ExitFailed, r.stdout)
	}
	says(t, r.stdout, names...)
	status := a.ok(t, settingsStatus...)
	says(t, status, "applied=false")
	says(t, status, names...)
}

// machinesWithoutADesktop are the ones on which the part has only the files.
func machinesWithoutADesktop() map[string]func(t *testing.T) *wiredAccount {
	ubuntu := func(program string, session bool, answer *platform.ExecResult) func(t *testing.T) *wiredAccount {
		return func(t *testing.T) *wiredAccount {
			t.Helper()
			a := newWiredAccount(t, platform.Linux, program, session)
			a.answer = answer
			return a
		}
	}
	return map[string]func(t *testing.T) *wiredAccount{
		"Mac, as shipped": func(t *testing.T) *wiredAccount {
			t.Helper()
			a := newWiredAccount(t, platform.Darwin, "", false)
			a.opts.gsettings = nil
			return a
		},
		"Ubuntu without gsettings":                     ubuntu(missingProgram, false, nil),
		"Ubuntu without schemas":                       ubuntu(presentProgram, false, noSchemas()),
		"a session without gsettings":                  ubuntu(missingProgram, true, nil),
		"a session without schemas":                    ubuntu(presentProgram, true, noSchemas()),
		"a session with other schemas than the wanted": ubuntu(presentProgram, true, &platform.ExecResult{Stdout: "org.example.other\n"}),
	}
}

// What the preview promises, the apply does, also without a desktop.
func TestAgentSettingsWithoutADesktop(t *testing.T) {
	for name, machine := range machinesWithoutADesktop() {
		t.Run(name, func(t *testing.T) {
			a := machine(t)
			a.programs(t, ownFiles())
			preview := a.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only")
			never(t, preview, "gsettings:")
			for _, file := range []string{loginClaude, loginCodex, loginGrok, loginAgy} {
				says(t, preview, "replace "+a.path(file))
			}
			a.ok(t, answerArgs("agents-only")...)
			a.wantNoQuestions(t, true)
			a.inPlace(t)
			a.ok(t, settingsApply...) // a second apply, with the stored answer
			a.inPlace(t)
			a.undo(t)
			a.wantFiles(t, "after the undo", ownFiles())
			says(t, a.ok(t, undoArgs...), "Nothing to undo")
		})
	}
}

// Nobody answered the question yet. The apply stores the asking modes, so verify and
// status both say while they are missing.
func TestVerifyNamesMissingFilesWithoutADesktop(t *testing.T) {
	for name, machine := range machinesWithoutADesktop() {
		t.Run(name, func(t *testing.T) {
			a := machine(t)
			for _, args := range [][]string{settingsVerify, settingsApply} {
				out := a.ok(t, args...)
				says(t, out, "skipped", "found no agent program")
				if a.opts.AgentSettingsOS == platform.Darwin {
					never(t, out, "GNOME") // the reason on a Mac is another one
				}
			}

			for _, name := range []string{loginClaude, loginCodex} {
				if err := os.MkdirAll(filepath.Dir(a.path(name)), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			missing := []string{a.path(loginClaude), a.path(loginCodex)}
			a.notInPlace(t, missing...)

			// An apply that fails writes neither file, and both commands still say so.
			codex := filepath.Dir(a.path(loginCodex))
			if err := os.Chmod(codex, 0o500); err != nil { //nolint:gosec // nobody can write into it
				t.Fatal(err)
			}
			a.fails(t, contract.ExitFailed, nil, settingsApply...)
			if err := os.Chmod(codex, 0o700); err != nil { //nolint:gosec // a private folder
				t.Fatal(err)
			}
			a.wantFiles(t, "after the failed apply", nil)
			a.notInPlace(t, missing...)

			a.ok(t, settingsApply...)
			files := a.files(t)
			says(t, files[loginClaude], `"defaultMode": "default"`)
			says(t, files[loginCodex], `approval_policy = "on-request"`)
			a.inPlace(t)
		})
	}
}

// A run without a desktop that was cut off before it wrote its result.
func TestAgentSettingsWithoutADesktopCutOff(t *testing.T) {
	needsNoPutBack(t)
	h := newRecoveryHome(t)
	if err := os.Mkdir(h.path(".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	own := ownFiles()[loginClaude]
	h.write(t, loginClaude, own)
	h.ok(t, answerArgs("agents-only")...)
	h.openRun(t, contract.UnitAgentSettings)
	r := h.run(putBackArgs...)
	if ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("resume = %v\n%s", r.err, r.stdout)
	}
	says(t, r.stderr, h.path(loginClaude))
	never(t, r.stderr, "gsettings")
	// The steps of the message: the file of the person as before, and the answer away.
	h.write(t, loginClaude, own)
	if err := os.Remove(filepath.Join(filepath.Dir(h.journal()), loginFileName)); err != nil {
		t.Fatal(err)
	}
	closeByHand(t, r.stderr)

	h.ok(t, answerArgs("agents-only")...)
	h.ok(t, h.approved(t, settingsRevert)...)
	if got := h.read(t, loginClaude); got != own {
		t.Errorf("after the undo the file holds %q", got)
	}
}

func TestAgentSettingsWithADesktop(t *testing.T) {
	a := newWiredAccount(t, platform.Linux, presentProgram, true)
	a.programs(t, ownFiles())
	for range 2 {
		says(t, a.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only"), "set "+lockScreenSetting, "set "+daemonSetting)
		a.ok(t, answerArgs("agents-only")...)
		a.assertSettings(t, "false", "false")
		a.inPlace(t)
		a.ok(t, settingsApply...)
		a.inPlace(t)
		a.undo(t)
		a.wantFiles(t, "after the undo", ownFiles())
		a.assertSettings(t, "true", "true")
	}
}

// Somebody took the desktop away after the apply. The files go back all the same.
// The settings stay, the undo says so, and it returns them once the desktop is there
// again.
func TestUndoAfterTheDesktopIsGone(t *testing.T) {
	for name, tc := range map[string]struct {
		undo  []string
		leave func(a *wiredAccount)
	}{
		"no gsettings, undo of the part":  {settingsRevert, func(a *wiredAccount) { a.program = missingProgram }},
		"no schemas, undo of the account": {undoArgs, func(a *wiredAccount) { a.answer = noSchemas() }},
	} {
		t.Run(name, func(t *testing.T) {
			a := newWiredAccount(t, platform.Linux, presentProgram, true)
			a.programs(t, ownFiles())
			a.ok(t, answerArgs("agents-only")...)
			tc.leave(a)
			a.inPlace(t)
			a.ok(t, settingsApply...)
			a.inPlace(t)

			says(t, a.ok(t, tc.undo...), "no change "+lockScreenSetting, "no change "+daemonSetting, "it stays as it is", "undo it again")
			r := a.approve(t, tc.undo)
			if r.err != nil {
				t.Fatalf("the undo: %v\n%s", r.err, r.stderr)
			}
			says(t, r.stdout, "it stays as it is")
			a.wantFiles(t, "after the undo", ownFiles())
			a.assertSettings(t, "false", "false")
			says(t, a.ok(t, undoArgs...), "Nothing to undo") // it holds no other part back

			a.program, a.answer = presentProgram, nil
			if r := a.approve(t, tc.undo); r.err != nil {
				t.Fatalf("the undo with the desktop: %v\n%s", r.err, r.stderr)
			}
			a.assertSettings(t, "true", "true")
			a.wantFiles(t, "after the second undo", ownFiles())
			says(t, a.ok(t, undoArgs...), "Nothing to undo")
			says(t, a.ok(t, settingsRevert...), "nothing to revert")
		})
	}
}

// An account without an agent program has only the two settings of the desktop. When the
// desktop is gone, the undo can return neither, and says so. It never says that there was
// nothing to do.
func TestUndoOfTheDesktopAloneAfterItIsGone(t *testing.T) {
	for name, leave := range map[string]func(a *wiredAccount){
		"no gsettings": func(a *wiredAccount) { a.program = missingProgram },
		"no schemas":   func(a *wiredAccount) { a.answer = noSchemas() },
	} {
		t.Run(name, func(t *testing.T) {
			a := newWiredAccount(t, platform.Linux, presentProgram, true)
			a.ok(t, settingsApply...)
			a.assertSettings(t, "false", "false")
			leave(a)
			for range 2 {
				out := a.ok(t, settingsRevert...)
				never(t, out, "skipped")
				says(t, out, "no change "+lockScreenSetting, "no change "+daemonSetting, "it stays as it is", "undo it again")
			}
			says(t, a.undo(t), "it stays as it is")
			a.assertSettings(t, "false", "false")

			a.program, a.answer = presentProgram, nil
			a.undo(t)
			a.assertSettings(t, "true", "true")

			// Now nothing is left, so without a desktop the part does not fit again.
			leave(a)
			says(t, a.ok(t, settingsRevert...), "revert skipped")
		})
	}
}

// A journal that cannot be read is no reason to say that nothing was there.
func TestUndoWithoutADesktopNamesADamagedJournal(t *testing.T) {
	a := newWiredAccount(t, platform.Linux, presentProgram, true)
	a.ok(t, settingsApply...)
	a.program = missingProgram
	receipts, err := filepath.Glob(filepath.Join(agentSettingsJournal(planStateDir(a.opts)), "receipts", "*.json"))
	if err != nil || len(receipts) == 0 {
		t.Fatalf("receipts = %q, %v", receipts, err)
	}
	if err := os.WriteFile(receipts[0], []byte("{\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := a.run(t, settingsRevert...)
	if r.err == nil {
		t.Errorf("the undo with a damaged journal says %q", r.stdout)
	}
	never(t, r.stdout, "skipped")
}

// The desktop came after the apply. An undo leaves its settings alone, and a new
// apply sets them and can take them back.
func TestUndoAfterADesktopCame(t *testing.T) {
	a := newWiredAccount(t, platform.Linux, missingProgram, true)
	a.programs(t, ownFiles())
	a.ok(t, answerArgs("agents-only")...)
	a.program = presentProgram
	never(t, a.undo(t), "gsettings")
	a.wantFiles(t, "after the undo", ownFiles())
	a.assertSettings(t, "true", "true")

	a.program = missingProgram
	a.ok(t, answerArgs("agents-only")...)
	a.program = presentProgram
	a.ok(t, settingsApply...)
	a.assertSettings(t, "false", "false")
	a.inPlace(t)
	a.undo(t)
	a.wantFiles(t, "after the undo of both", ownFiles())
	a.assertSettings(t, "true", "true")
}

// A cut apply on a machine whose desktop is gone when the person comes back.
func TestDesktopGoneAfterACutApply(t *testing.T) {
	needsNoPutBack(t)
	a := newWiredAccount(t, platform.Linux, presentProgram, true)
	a.programs(t, ownFiles())
	a.cutOff(t)
	a.program = missingProgram
	r := a.run(t, putBackArgs...)
	if ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("resume = %v\n%s", r.err, r.stdout)
	}
	says(t, r.stderr, lockScreenSetting, "gsettings set ")
	closeByHand(t, r.stderr)
	a.ok(t, answerArgs("agents-only")...)
	a.undo(t)
	a.wantFiles(t, "after the undo", ownFiles())
}

// A gsettings that is there and fails is an error, not a machine without a desktop.
// So nothing changes.
func TestADesktopThatFailsIsAnError(t *testing.T) {
	broken := &platform.ExecResult{ExitCode: 1, Stderr: "made-up failure\n"}
	a := newWiredAccount(t, platform.Linux, presentProgram, true)
	a.programs(t, ownFiles())
	a.answer = broken
	a.fails(t, contract.ExitFailed, []string{"made-up failure"}, answerArgs("agents-only")...)
	a.wantFiles(t, "after the refused apply", ownFiles())

	a.answer = nil
	a.ok(t, answerArgs("agents-only")...)
	after := a.files(t)
	a.answer = broken
	a.fails(t, contract.ExitFailed, []string{"made-up failure"}, settingsRevert...)
	a.wantFiles(t, "after the refused undo", after)
	a.assertSettings(t, "false", "false")
}

// Every part of an account runs on this system with what the program wires itself,
// in a made-up home. The table names each part, so a new one has to be put into it.
func TestAccountPartsWithTheirOwnWiring(t *testing.T) {
	const installs = "it installs or starts programs for the real account, so its own test has made-up ones"
	type wired struct {
		// apart is why the part does not run here.
		apart string
		apply []string
		// before prepares the home.
		before func(t *testing.T, h *recoveryHome)
	}
	parts := map[contract.UnitID]wired{
		contract.UnitShell:     {apply: applyShell},
		contract.UnitWorkspace: {apply: applyWorkspace},
		contract.UnitGitIdentity: {apply: append(slices.Clone(applyGitAgain), "--config", optionsFile), before: func(t *testing.T, h *recoveryHome) {
			t.Helper()
			h.useGit(t)
			h.write(t, optionsFile, gitOptions)
		}},
		contract.UnitBrowserTunnel: {apply: append(slices.Clone(applyTunnel), "--config", optionsFile), before: func(t *testing.T, h *recoveryHome) {
			t.Helper()
			h.write(t, optionsFile, clientOptions)
		}},
		contract.UnitAgentPlacement: {apply: applyPlacement},
		contract.UnitAgentSettings: {apply: answerArgs("person"), before: func(t *testing.T, h *recoveryHome) {
			t.Helper()
			if err := os.Mkdir(h.path(".claude"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		contract.UnitMCP: {apply: append(slices.Clone(applyMCP), "--config", optionsFile), before: func(t *testing.T, h *recoveryHome) {
			t.Helper()
			if err := os.Mkdir(h.path(".claude"), 0o700); err != nil {
				t.Fatal(err)
			}
			h.write(t, claudeServers, mcpFiles()[claudeServers])
			h.write(t, optionsFile, mcpOptions)
		}},
		// It asks other parts of the account, so one of them is there.
		contract.UnitAuditAgent: {apply: append(slices.Clone(applyAudit), "--config", optionsFile), before: func(t *testing.T, h *recoveryHome) {
			t.Helper()
			h.ok(t, applyShell...)
			h.write(t, optionsFile, "[audit_agent]\nrequire_checks = [\"shell\"]\n")
		}},
		contract.UnitRuntimes:     {apart: installs},
		contract.UnitTools:        {apart: installs},
		contract.UnitPackagesUser: {apart: installs},
		contract.UnitWorkloads:    {apart: installs},
		contract.UnitRunawayWatch: {apart: installs},
		contract.UnitOrca:         {apart: installs},
	}
	for _, j := range accountJournals("", "", "") {
		part, known := parts[j.unit]
		t.Run(j.unit.String(), func(t *testing.T) {
			switch {
			case !known:
				t.Fatal("this part is not in the table")
			case part.apart != "":
				t.Skip(part.apart)
			}
			h := newRecoveryHome(t)
			if part.before != nil {
				part.before(t, h)
			}
			apply := slices.Clone(part.apply)
			if i := slices.Index(apply, optionsFile); i >= 0 {
				apply[i] = h.path(optionsFile)
			}
			verify := []string{j.unit.String(), "verify"}
			if i := slices.Index(apply, "--topology"); i >= 0 {
				verify = append(verify, apply[i:i+2]...)
			}
			start := h.tree(t)
			for range 2 {
				h.ok(t, apply...)
				h.ok(t, apply...)
				h.ok(t, verify...)
				h.ok(t, h.approved(t, []string{j.unit.String(), "revert"})...)
				if got := h.tree(t); got != start {
					t.Fatalf("after the undo the home holds\n%s\nwant\n%s", got, start)
				}
			}
		})
	}
}

// tree lists the files of the home with their content, without the state folder,
// which keeps the journal.
func (h *recoveryHome) tree(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(h.home, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case path == h.path(".local/state"):
			return filepath.SkipDir
		case d.IsDir():
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // the test's own home
		if err != nil {
			return errors.Join(errors.New("read "+path), err)
		}
		out.WriteString(strings.TrimPrefix(path, h.home) + "\n" + string(data) + "\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}
