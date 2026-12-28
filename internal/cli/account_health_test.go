package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// asked is the answer of one part of this account to the health check.
func (h *recoveryHome) asked(t *testing.T, id contract.UnitID) health.Report {
	t.Helper()
	self := h.table.Spawn()
	defer h.table.Kill(self)
	return askAccountPart(t, h.options(self), id)
}

func askAccountPart(t *testing.T, opts Options, id contract.UnitID) health.Report {
	t.Helper()
	part, ok := accountPartHealth(opts, id)
	if !ok || part.ID() != id {
		t.Fatalf("%s gives no answer to the health check", id)
	}
	return health.Ask(t.Context(), part)
}

func wantHealth(t *testing.T, r health.Report, want health.State, findings ...string) {
	t.Helper()
	text := strings.Join(r.Findings, "\n")
	if r.State != want || (want == health.InPlace && text != "") {
		t.Fatalf("%s is %q, want %q\n%s", r.Unit, r.State, want, text)
	}
	says(t, text, findings...)
}

// The journal says whether a part is applied, also after an edit. An edit is
// named, and a part that is not there is not taken for a changed one.
func TestHealthOfAnAccountPartComesFromItsJournal(t *testing.T) {
	remark := func(wrote string) string { return wrote + "# mine\n" }
	for name, tc := range map[string]struct {
		unit  contract.UnitID
		apply []string
		undo  []string
		file  string
		edit  func(wrote string) string
	}{
		"shell":           {contract.UnitShell, applyShell, revertShell, pluginsFile, remark},
		"git-identity":    {contract.UnitGitIdentity, applyGitAgain, revertGit, gitIdentityFile, remark},
		"workspace":       {contract.UnitWorkspace, applyWorkspace, revertWorkspace, workspaceRecord, remark},
		"runtimes":        {contract.UnitRuntimes, applyRuntimes, revertRuntimes, miseConfig, remark},
		"agent-placement": {contract.UnitAgentPlacement, applyPlacement, undoArgs, wrapperFile, remark},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRuntimesHome(t)
			h.write(t, gitConfigFile, ownGitConfig)
			h.write(t, optionsFile, gitOptions)
			apply := slices.Clone(tc.apply)
			if tc.unit == contract.UnitGitIdentity {
				apply = h.withOptions(apply...)
			}
			h.unchanged(t, func() { wantHealth(t, h.asked(t, tc.unit), health.NotApplied) })
			h.ok(t, apply...)
			h.unchanged(t, func() { wantHealth(t, h.asked(t, tc.unit), health.InPlace) })
			// The file itself moves away and back, so that it is exactly the same again.
			wrote, away := h.read(t, tc.file), h.path("away")
			if err := os.Rename(h.path(tc.file), away); err != nil {
				t.Fatal(err)
			}
			if r := h.asked(t, tc.unit); r.State != health.Changed && r.State != health.Failing {
				t.Errorf("without %s, %s is %q", tc.file, tc.unit, r.State)
			}
			h.write(t, tc.file, tc.edit(wrote))
			h.unchanged(t, func() { wantHealth(t, h.asked(t, tc.unit), health.Changed, h.path(tc.file)) })
			if err := os.Rename(away, h.path(tc.file)); err != nil {
				t.Fatal(err)
			}
			h.ok(t, h.approved(t, tc.undo)...)
			wantHealth(t, h.asked(t, tc.unit), health.NotApplied)
		})
	}
}

// A file with the marks of the kit that no run wrote does not make a part applied.
// A file that an undo left does, and it is named with the reason.
func TestHealthAfterAnUndoThatLeftAFile(t *testing.T) {
	h := newGitHome(t)
	h.write(t, pluginsFile, "somebody/plugin\n")
	wantHealth(t, h.asked(t, contract.UnitShell), health.NotApplied)
	if err := os.Remove(h.path(pluginsFile)); err != nil {
		t.Fatal(err)
	}
	// workspace is the last one: git-identity reads its list of folders and refuses
	// one that an undo left.
	for _, tc := range []struct {
		unit  contract.UnitID
		apply []string
		file  string
	}{
		{contract.UnitShell, applyShell, pluginsFile},
		{contract.UnitGitIdentity, h.withOptions(applyGitAgain...), gitIdentityFile},
		{contract.UnitWorkspace, applyWorkspace, workspaceRecord},
	} {
		unit := tc.unit
		h.ok(t, tc.apply...)
		h.openRun(t, unit)
		interrupted := h.asked(t, unit)
		wantHealth(t, interrupted, health.Unknown, "interrupted run")
		h.editAfterCrash(t, unit, tc.file, h.read(t, tc.file)+"# TOKEN of somebody\n")
		r := h.asked(t, unit)
		wantHealth(t, r, health.Changed, "undo left "+h.path(tc.file), "it was changed after wskit wrote it")
		if strings.Contains(strings.Join(r.Findings, "\n"), "TOKEN") {
			t.Errorf("the answer shows what is in the file: %q", r.Findings)
		}
	}
}

// The revert command of agent-placement is a run of its own in the journal. After it the
// part is not applied, as on the Mac where doctor called it a problem.
func TestHealthAfterTheRevertOfPlacement(t *testing.T) {
	h := newRecoveryHome(t)
	for range 2 {
		h.ok(t, applyPlacement...)
		h.ok(t, applyAgain...)
		wantHealth(t, h.asked(t, contract.UnitAgentPlacement), health.InPlace)
		h.ok(t, h.approved(t, undoPlacement)...)
		h.unchanged(t, func() { wantHealth(t, h.asked(t, contract.UnitAgentPlacement), health.NotApplied) })
	}
}

func TestHealthOfOrca(t *testing.T) {
	m := newOrcaMachine(t)
	wrapper := filepath.Join(m.home, ".local", "bin", "agent-work-shell")
	if err := os.MkdirAll(filepath.Dir(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapper, darwin.RenderShellWrapper(darwin.DefaultWrapperPaths()), 0o700); err != nil { //nolint:gosec // executable wrapper fixture
		t.Fatal(err)
	}
	runningOrca := func() []darwin.SessionProcess {
		return []darwin.SessionProcess{
			{PID: 100, PPID: 1, UID: m.uid, Nice: 0, Priority: darwin.AgentMaxPriority + 10, Path: filepath.Join(m.app(), "Contents/MacOS/Orca")},
			{PID: 101, PPID: 100, UID: m.uid, Nice: darwin.AgentNice, Priority: darwin.AgentMaxPriority, Age: time.Minute, TTY: "ttys001", Path: "-zsh"},
		}
	}
	ask := func() health.Report {
		self := m.table.Spawn()
		defer m.table.Kill(self)
		return askAccountPart(t, m.options(self), contract.UnitOrca)
	}
	wantHealth(t, ask(), health.NotApplied)
	for range 2 {
		m.tools.Processes = nil
		m.want(contract.ExitDone, []string{"apply", "--config", m.config, "--apply"})
		// When Orca is closed, unknown process checks must report not checked, never passing.
		wantHealth(t, ask(), health.WaitsForPerson, "not checked", "Orca does not run")
		// When Orca runs with a placed terminal, doctor reports InPlace.
		m.tools.Processes = runningOrca()
		wantHealth(t, ask(), health.InPlace)
		// An app reinstall/update whose receipt leaves wskit.orca.plist intact keeps
		// start_at_login from the saved choice instead of guessing from the receipt.
		m.tools.Processes = nil
		if err := os.RemoveAll(m.app()); err != nil {
			t.Fatal(err)
		}
		m.tools.Archive = "1.2.4"
		m.configure("purpose = 'agent-host'\n", "1.2.4")
		m.want(contract.ExitDone, []string{"apply", "--config", m.config, "--apply"})
		m.tools.Processes = runningOrca()
		wantHealth(t, ask(), health.InPlace)
		// An older choice without a run ID makes doctor say it cannot tell until
		// the next apply.
		if err := os.WriteFile(filepath.Join(m.state, orcaChoiceFile), []byte(`{"schema_version":1,"start_at_login":true}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantHealth(t, ask(), health.WaitsForPerson, "not checked", "orca-start", "until the next apply", "no run ID")
		// A stale orca.json (cut after a new apply changed start_at_login, before
		// saving the choice) must report not checked, never a false failure.
		if err := os.WriteFile(filepath.Join(m.state, orcaChoiceFile), []byte(`{"schema_version":1,"run_id":"stale-run","start_at_login":false}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantHealth(t, ask(), health.WaitsForPerson, "not checked", "orca-start", "until the next apply")
		// Re-running apply records orca.json under this run's own RunID.
		m.want(contract.ExitDone, []string{"apply", "--config", m.config, "--apply"})
		wantHealth(t, ask(), health.InPlace)
		m.tools.Processes = nil
		m.want(contract.ExitDone, []string{"revert", "--apply"})
		wantHealth(t, ask(), health.NotApplied)
		m.tools.Archive = "1.2.3"
		m.configure("purpose = 'agent-host'\n", "1.2.3")
	}
}

func TestDoctorOrcaMissingAppFails(t *testing.T) {
	m := newOrcaMachine(t)
	wrapper := filepath.Join(m.home, ".local", "bin", "agent-work-shell")
	if err := os.MkdirAll(filepath.Dir(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapper, darwin.RenderShellWrapper(darwin.DefaultWrapperPaths()), 0o700); err != nil { //nolint:gosec // executable wrapper fixture
		t.Fatal(err)
	}
	m.want(contract.ExitDone, []string{"apply", "--config", m.config, "--apply"})
	if err := os.RemoveAll(m.app()); err != nil {
		t.Fatal(err)
	}
	self := m.table.Spawn()
	defer m.table.Kill(self)
	rep := askAccountPart(t, m.options(self), contract.UnitOrca)
	wantHealth(t, rep, health.Failing, "orca-app", "Orca is not in")
}

// The journal alone does not show that the hook is gone from the startup files. With the
// options of the last apply doctor sees it, as verify does.
func TestHealthNamesADeletedHook(t *testing.T) {
	created := []string{".zprofile", ".profile", ".bashrc"}
	for name, others := range map[string][]string{"one file": nil, "every file": created} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.ok(t, applyPlacement...)
			wantHealth(t, h.asked(t, contract.UnitAgentPlacement), health.InPlace)
			h.write(t, ".zshrc", recoveryZshrc)
			gone := []string{h.path(".zshrc")}
			for _, file := range others {
				if err := os.Remove(h.path(file)); err != nil {
					t.Fatal(err)
				}
				gone = append(gone, h.path(file))
			}
			h.unchanged(t, func() {
				h.fails(t, contract.ExitDriftFound, nil, "agent-placement", "verify")
				wantHealth(t, h.asked(t, contract.UnitAgentPlacement), health.Failing, gone...)
			})
			h.ok(t, applyAgain...)
			wantHealth(t, h.asked(t, contract.UnitAgentPlacement), health.InPlace)
		})
	}
}

// A check that fails although nobody changed a file of the kit is no change.
func TestHealthOfAGitNameFromAnotherFile(t *testing.T) {
	h := newGitHome(t)
	h.useGit(t)
	h.ok(t, h.withOptions(applyGitAgain...)...)
	h.write(t, "mine", "[user]\n\tname = Somebody\n")
	h.write(t, gitConfigFile, ownGitConfig+gitBlock+"[include]\n\tpath = mine\n")
	r := h.asked(t, contract.UnitGitIdentity)
	if r.State != health.Changed && r.State != health.Failing {
		t.Fatalf("git-identity is %q", r.State)
	}
	says(t, strings.Join(r.Findings, "\n"), "user.name", h.path("mine"))
}

// The settings of the agent programs: applied is what a run did, and a mode that a
// program dropped is a check that fails.
func TestHealthOfAgentSettings(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, map[string]string{loginClaude: "{}\n"})
	ask := func() health.Report {
		self := a.table.Spawn()
		defer a.table.Kill(self)
		opts := a.opts
		opts.userEngine = &userEngineParts{inspector: a.table.Inspector(self), containment: platformtest.NewContainment(a.table)}
		return askAccountPart(t, opts, contract.UnitAgentSettings)
	}
	wantHealth(t, ask(), health.NotApplied)
	a.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only", "--apply")
	wantHealth(t, ask(), health.InPlace)
	a.write(t, loginClaude, "{}\n")
	wantHealth(t, ask(), health.Failing, a.path(loginClaude))
}

func TestHealthOfTheWatch(t *testing.T) {
	t.Parallel()
	m := newWatchMac(t)
	ask := func() health.Report {
		self := m.table.Spawn()
		defer m.table.Kill(self)
		return askAccountPart(t, m.as(self), contract.UnitRunawayWatch)
	}
	wantHealth(t, ask(), health.NotApplied)
	m.run(contract.ExitDone, "apply", "--apply")
	wantHealth(t, ask(), health.InPlace)
	m.run(contract.ExitDone, "revert", "--apply")
	wantHealth(t, ask(), health.NotApplied)
	m.run(contract.ExitDone, "apply", "--apply")
	wantHealth(t, ask(), health.InPlace)
	if err := os.Remove(m.startFile()); err != nil {
		t.Fatal(err)
	}
	if r := ask(); r.State != health.Failing || len(r.Findings) == 0 {
		t.Fatalf("without its start file the watch is %q: %q", r.State, r.Findings)
	}
}

// An administrator gets no answer: each account checks its own parts.
func TestHealthOfAccountPartsNeedsTheAccount(t *testing.T) {
	h := newRecoveryHome(t)
	opts := h.options(h.table.Spawn())
	opts.geteuid = func() int { return 0 }
	for _, j := range accountJournals("", "", "") { // every part of an account
		wantHealth(t, askAccountPart(t, opts, j.unit), health.NeedsOtherAccount, "only the account of this part can check it")
	}
	if _, ok := accountPartHealth(opts, contract.UnitPower); ok {
		t.Error("power is a part of the machine, not of an account")
	}
}
