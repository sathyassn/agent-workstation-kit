package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/ui"
)

const (
	loginClaude = ".claude/settings.json"
	loginCodex  = ".codex/config.toml"
	loginGrok   = ".grok/config.toml"
	loginAgy    = ".gemini/antigravity-cli/settings.json"

	openQuestion = "Open question: who uses this login"
)

// loginAccount is an account with the four agent programs. The commands run as
// they ship, with the real engine and the real files.
type loginAccount struct {
	*settingsAccount
	home  string
	asked int
}

// newLoginAccount gives an account on this system. With desktop it has the GNOME
// settings too.
func newLoginAccount(t *testing.T, desktop bool) *loginAccount {
	t.Helper()
	t.Parallel()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil { //nolint:gosec // private test home
		t.Fatal(err)
	}
	runner := platformtest.NewGSettingsRunner(platformtest.GSettingsState{
		HasBaseSchema: true, HasAppSchema: true, ShowInLockScreen: "true", SettingsDaemonEnable: "true",
	})
	env := map[string]string{homeEnv: home, xdgStateHomeEnv: filepath.Join(home, "state")}
	system := platform.Darwin
	if desktop {
		system = platform.Linux
	}
	account := &settingsAccount{runner: runner, opts: Options{
		Getenv:          func(k string) string { return env[k] },
		accountHome:     home,
		AgentSettingsOS: system,
		AgentSettingsProvider: &linux.GSettingsProvider{
			Runner:       runner,
			CheckBinary:  func(string) error { return nil },
			CheckSession: func(context.Context) (bool, string, error) { return true, "", nil },
		},
		AgentSettingsGeteuid: func() int { return 1000 },
		geteuid:              func() int { return 1000 },
	}}
	account.table = platformtest.NewProcessTable("boot-1")
	return &loginAccount{settingsAccount: account, home: home}
}

func (a *loginAccount) programs(t *testing.T, files map[string]string) {
	t.Helper()
	for _, name := range []string{loginClaude, loginCodex, loginGrok, loginAgy} {
		if err := os.MkdirAll(filepath.Dir(a.path(name)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		a.write(t, name, content)
	}
}

func (a *loginAccount) path(name string) string { return filepath.Join(a.home, name) }

func (a *loginAccount) loginFile() string {
	return filepath.Join(a.opts.Getenv(xdgStateHomeEnv), "agent-workstation-kit", loginFileName)
}

func (a *loginAccount) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(a.path(name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// files returns what the four settings files hold now.
func (a *loginAccount) files(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range []string{loginClaude, loginCodex, loginGrok, loginAgy} {
		data, err := os.ReadFile(a.path(name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if err == nil {
			out[name] = string(data)
		}
	}
	return out
}

func (a *loginAccount) wantFiles(t *testing.T, what string, want map[string]string) {
	t.Helper()
	got := a.files(t)
	for _, name := range []string{loginClaude, loginCodex, loginGrok, loginAgy} {
		if got[name] != want[name] {
			t.Errorf("%s: %s holds\n%s\nwant\n%s", what, name, got[name], want[name])
		}
	}
}

// noQuestions are the texts of the modes that switch questions off.
func noQuestions() map[string]string {
	return map[string]string{
		loginClaude: "bypassPermissions", loginCodex: `approval_policy = "never"`,
		loginGrok: `permission_mode = "auto"`, loginAgy: `"agentMode": "auto"`,
	}
}

func (a *loginAccount) wantNoQuestions(t *testing.T, want bool) {
	t.Helper()
	files := a.files(t)
	for name, mode := range noQuestions() {
		if got := strings.Contains(files[name], mode); got != want {
			t.Errorf("%s holds %s: %v, want %v\n%s", name, mode, got, want, files[name])
		}
	}
}

// wantAsking fails unless every program has the mode in which it asks.
func (a *loginAccount) wantAsking(t *testing.T) {
	t.Helper()
	files := a.files(t)
	says(t, files[loginClaude], `"defaultMode": "default"`)
	says(t, files[loginCodex], `approval_policy = "on-request"`, `approvals_reviewer = "user"`)
	says(t, files[loginGrok], `permission_mode = "ask"`)
	says(t, files[loginAgy], `"agentMode": ""`)
}

// install puts commands into the account, for programs that never started.
func (a *loginAccount) install(t *testing.T, commands ...string) {
	t.Helper()
	dir := a.path(".local/bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range commands {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // a command must be executable
			t.Fatal(err)
		}
	}
}

// wantFolder fails unless a folder below the home is there, or is not.
func (a *loginAccount) wantFolder(t *testing.T, name string, want bool) {
	t.Helper()
	info, err := os.Lstat(a.path(name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if (err == nil) != want {
		t.Errorf("the folder %s is there: %v, want %v", name, err == nil, want)
	}
	if err == nil && info.Mode().Perm() != 0o700 {
		t.Errorf("the folder %s has the mode %v", name, info.Mode())
	}
}

func (a *loginAccount) ok(t *testing.T, args ...string) string {
	t.Helper()
	r := a.run(t, args...)
	if r.err != nil {
		t.Fatalf("wskit %s: %v\n%s", strings.Join(args, " "), r.err, r.stderr)
	}
	return r.stdout
}

func (a *loginAccount) fails(t *testing.T, code contract.ExitCode, wants []string, args ...string) {
	t.Helper()
	r := a.run(t, args...)
	if got := ExitCodeFor(r.err); got != code {
		t.Fatalf("wskit %s: exit %d (%v), want %d\n%s", strings.Join(args, " "), got, r.err, code, r.stdout)
	}
	says(t, r.stderr, wants...)
}

// at answers the question as a person at a terminal would.
func (a *loginAccount) at(answer string, err error) {
	a.opts.askLogin = func(set schema.QuestionSet) (map[string]string, error) {
		a.asked++
		return map[string]string{set.Groups[0].Questions[0].ID: answer}, err
	}
}

func answerArgs(answer string) []string {
	return []string{"agent-settings", "apply", "--login-used-by", answer, "--apply"}
}

var (
	settingsApply  = []string{"agent-settings", "apply", "--apply"}
	settingsStatus = []string{"agent-settings", "status"}
	settingsRevert = []string{"agent-settings", "revert"}
)

// ownFiles are the settings of a person who chose every mode.
func ownFiles() map[string]string {
	return map[string]string{
		loginClaude: "{\"theme\": \"dark\", \"permissions\": {\"defaultMode\": \"plan\"}}\n",
		loginCodex:  "approval_policy = \"on-request\" # mine\napprovals_reviewer = \"user\"\nsandbox_mode = \"read-only\"\n",
		loginGrok:   "[ui]\npermission_mode = \"ask\"\n",
		loginAgy:    "{\"agentMode\": \"plan\"}\n",
	}
}

// agent-settings changes files in the home of the account. With HOME pointing
// elsewhere its apply stops and changes nothing; its status goes on with the home
// of the account and says so.
func TestLoginWithAnotherHome(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, ownFiles())
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	getenv := a.opts.Getenv
	a.opts.Getenv = func(k string) string {
		if k == homeEnv {
			return other
		}
		return getenv(k)
	}
	before := a.files(t)
	a.fails(t, contract.ExitRefused, []string{"HOME points to " + other + ", but the home of this account is " + a.home}, answerArgs("agents-only")...)
	a.wantFiles(t, "after the refused apply", before)
	if _, err := os.Stat(a.loginFile()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an answer was stored: %v", err)
	}
	r := a.run(t, settingsStatus...)
	if r.err != nil {
		t.Fatalf("status with another HOME: %v\n%s", r.err, r.stderr)
	}
	says(t, r.stderr, "Note: HOME points to "+other+", but the home of this account is "+a.home)
}

// Without HOME, a command that only reads takes the home of the account from the
// system, reads the stored answer in the account's own state folder, and says so.
// An XDG_STATE_HOME of that moment does not lead it elsewhere.
func TestLoginReadWithoutHOME(t *testing.T) {
	a := newLoginAccount(t, true)
	getenv := a.opts.Getenv
	ownHome := func(k string) string {
		if k == xdgStateHomeEnv {
			return "" // the answer goes into ~/.local/state
		}
		return getenv(k)
	}
	a.opts.Getenv = ownHome
	a.programs(t, ownFiles())
	a.ok(t, answerArgs("agents-only")...)
	elsewhere := t.TempDir()
	a.opts.Getenv = func(k string) string {
		switch k {
		case homeEnv:
			return ""
		case xdgStateHomeEnv:
			return elsewhere
		}
		return getenv(k)
	}
	// The home comes from the account database, as on a real machine.
	a.opts.accountHome = ""
	a.opts.AgentPlacement = &AgentPlacementHooks{LookupUID: func(id string) (*user.User, error) {
		return &user.User{Uid: id, HomeDir: a.home}, nil
	}}
	r := a.run(t, settingsStatus...)
	if r.err != nil {
		t.Fatalf("status without HOME: %v\n%s", r.err, r.stderr)
	}
	says(t, r.stdout, "only agents use it")
	says(t, r.stderr, "Note: HOME is not set. wskit reads the home of this account, "+a.home)

	// The preview of the undo finds the same records: the files and the desktop
	// settings of the account, not an empty folder named by XDG_STATE_HOME.
	r = a.run(t, settingsRevert...)
	if r.err != nil {
		t.Fatalf("revert preview without HOME: %v\n%s", r.err, r.stderr)
	}
	says(t, r.stdout, filepath.Join(a.home, ".claude", "settings.json"))
	if strings.Contains(r.stdout, "nothing to revert") {
		t.Fatalf("revert preview without HOME found nothing:\n%s", r.stdout)
	}
	// A change needs HOME. With HOME set the undo takes everything back.
	a.opts.Getenv = ownHome
	if r := a.approve(t, settingsRevert); r.err != nil {
		t.Fatalf("revert with HOME: %v\n%s", r.err, r.stderr)
	}
	a.wantFiles(t, "after the undo", ownFiles())
	a.assertSettings(t, "true", "true")
}

// Agents only: the modes without questions, on a Mac and on a Linux desktop. One
// undo takes all of it back, exactly.
func TestLoginOfAgentsOnly(t *testing.T) {
	for _, desktop := range []bool{false, true} {
		for _, own := range []map[string]string{nil, ownFiles()} {
			t.Run("", func(t *testing.T) {
				a := newLoginAccount(t, desktop)
				a.programs(t, own)
				says(t, a.ok(t, answerArgs("agents-only")...), "Claude Code: runs commands without a question first")
				a.wantNoQuestions(t, true)
				says(t, a.ok(t, settingsStatus...), "applied=true", "only agents use it")
				a.ok(t, "agent-settings", "verify")
				if desktop {
					a.assertSettings(t, "false", "false")
				}
				a.ok(t, settingsApply...) // the stored answer
				a.wantNoQuestions(t, true)

				if r := a.approve(t, settingsRevert); r.err != nil {
					t.Fatal(r.err)
				}
				a.wantFiles(t, "after the undo", own)
				a.assertSettings(t, "true", "true")
				if _, err := os.Stat(a.loginFile()); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the answer is still stored: %v", err)
				}
				says(t, a.ok(t, settingsStatus...), openQuestion)
			})
		}
	}
}

// A person: the asking mode where there is none, and every mode that stood there
// before stays and is named.
func TestLoginOfAPerson(t *testing.T) {
	for _, own := range []map[string]string{nil, ownFiles()} {
		t.Run("", func(t *testing.T) {
			a := newLoginAccount(t, false)
			a.programs(t, own)
			preview := a.ok(t, "agent-settings", "apply", "--login-used-by", "person")
			says(t, preview, "stores the asking mode of each program")
			if own == nil {
				says(t, preview, `Claude Code: wskit stores the asking mode, permissions.defaultMode = "default".`,
					`Codex: wskit stores the asking mode, approval_policy = "on-request" and approvals_reviewer = "user". Codex changes files in the project folder without asking`,
					`Grok: wskit stores the asking mode, permission_mode = "ask".`, `agy: wskit stores the asking mode, agentMode = "".`)
			} else {
				says(t, preview, `Claude Code: wskit leaves permissions.defaultMode = "plan", because wskit did not write it.`,
					`Codex: the asking mode is set`, `Grok: the asking mode is set`, `agy: wskit leaves agentMode = "plan"`)
			}
			a.wantFiles(t, "after the preview", own)
			done := a.ok(t, answerArgs("person")...)
			a.wantNoQuestions(t, false)
			files := a.files(t)
			says(t, files[loginClaude], "claude-md-and-agents-md")
			says(t, files[loginAgy], "orca orchestration")
			if own == nil {
				says(t, done, "agy: the asking mode is stored")
				a.wantAsking(t)
			} else {
				says(t, files[loginClaude], `"defaultMode": "plan"`)
				says(t, files[loginAgy], `"agentMode": "plan"`)
				if files[loginCodex] != own[loginCodex] || files[loginGrok] != own[loginGrok] {
					t.Errorf("a file of the person changed: %q", files)
				}
			}
			says(t, a.ok(t, settingsStatus...), "applied=true", "a person uses it")
			a.ok(t, "agent-settings", "verify")
			if r := a.approve(t, settingsRevert); r.err != nil {
				t.Fatal(r.err)
			}
			a.wantFiles(t, "after the undo", own)
		})
	}
}

// Without an answer the login is a person's, and the question stays open.
func TestLoginWithoutAnAnswer(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, nil)
	says(t, a.ok(t, "agent-settings", "plan"), openQuestion, "stores the asking mode of each program")
	says(t, a.ok(t, settingsApply...), openQuestion, "`wskit agent-settings apply --login-used-by person` or `wskit agent-settings apply --login-used-by agents-only`")
	a.wantAsking(t)
	if _, err := os.Stat(a.loginFile()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an answer that nobody gave is stored: %v", err)
	}
	says(t, a.ok(t, settingsStatus...), openQuestion, "applied=true", "agy: the asking mode is set")
	before := a.files(t)
	a.ok(t, settingsApply...)
	a.wantFiles(t, "after a second run without an answer", before)

	a.write(t, loginAgy, "{\"added\": 1}\n") // agy dropped the mode
	says(t, a.ok(t, settingsStatus...), openQuestion, "applied=false", "agy: the asking mode is not set")
	a.ok(t, settingsApply...)
	a.wantAsking(t)
	says(t, a.files(t)[loginAgy], "added")

	a.ok(t, answerArgs("agents-only")...)
	a.wantNoQuestions(t, true)
}

// The person at the terminal is asked once. A preview stores nothing, and shows
// the command with the answer in it.
func TestLoginIsAskedOnce(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, nil)
	a.at("agents-only", nil)
	says(t, a.ok(t, "agent-settings", "apply"), "risk high", "Preview only", "wskit agent-settings apply --login-used-by agents-only --apply")
	if len(a.files(t)) > 0 || a.asked != 1 {
		t.Fatalf("after the preview: %d questions, files %v", a.asked, a.files(t))
	}
	for _, args := range [][]string{{"agent-settings", "plan"}, {"agent-settings", "verify"}, settingsStatus} {
		a.run(t, args...)
	}
	if a.asked != 1 {
		t.Fatalf("a command that only reads asked: %d", a.asked)
	}
	a.ok(t, "setup", "--unit", "agent-settings", "--apply")
	a.wantNoQuestions(t, true)
	a.ok(t, settingsApply...)
	if a.asked != 2 {
		t.Errorf("a stored answer is asked again: %d", a.asked)
	}
}

func TestLeavingTheQuestionChangesNothing(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, ownFiles())
	a.at("", ui.ErrInterviewAborted)
	a.fails(t, contract.ExitCancelled, []string{"nothing was changed"}, settingsApply...)
	a.wantFiles(t, "after leaving the question", ownFiles())
}

// A change of the answer puts the earlier settings back, in both directions.
func TestChangeOfTheAnswer(t *testing.T) {
	for _, own := range []map[string]string{nil, ownFiles()} {
		t.Run("", func(t *testing.T) {
			a := newLoginAccount(t, true)
			a.programs(t, own)
			a.ok(t, answerArgs("person")...)
			person := a.files(t)
			a.ok(t, answerArgs("agents-only")...)
			a.wantNoQuestions(t, true)
			a.ok(t, answerArgs("person")...)
			a.wantFiles(t, "back to a person", person)
			a.wantNoQuestions(t, false)
			a.ok(t, answerArgs("agents-only")...)
			a.wantNoQuestions(t, true)
			a.ok(t, answerArgs("person")...)
			a.wantFiles(t, "back to a person again", person)
			if r := a.approve(t, settingsRevert); r.err != nil {
				t.Fatal(r.err)
			}
			a.wantFiles(t, "after the undo", own)

			a.ok(t, answerArgs("agents-only")...) // the runs before the undo do not count
			a.ok(t, answerArgs("person")...)
			a.wantFiles(t, "back to a person after an undo", person)
		})
	}
}

// The first answer was agents only, so the way back leads to what was there
// before wskit, plus the settings that both answers share.
func TestFromAgentsOnlyToAPerson(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, ownFiles())
	a.ok(t, answerArgs("agents-only")...)
	a.ok(t, settingsApply...)
	says(t, a.ok(t, "agent-settings", "plan", "--login-used-by", "person"), "replace", loginClaude)
	a.ok(t, answerArgs("person")...)
	files := a.files(t)
	if files[loginCodex] != ownFiles()[loginCodex] || files[loginGrok] != ownFiles()[loginGrok] {
		t.Errorf("a file did not go back: %q", files)
	}
	says(t, files[loginClaude], `"defaultMode": "plan"`, `"theme": "dark"`)
	says(t, files[loginAgy], `"agentMode": "plan"`)
}

// The programs write into their files. The undo then changes nothing and names
// the way that still works, and that way keeps what the programs wrote.
func TestChangeOfTheAnswerAfterTheProgramsWrote(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, ownFiles())
	a.ok(t, answerArgs("agents-only")...)
	a.write(t, loginClaude, strings.Replace(a.files(t)[loginClaude], "{", "{\"model\": \"added\",", 1))
	a.write(t, loginCodex, a.files(t)[loginCodex]+"\n[added]\nkey = 1\n")
	before := a.files(t)
	a.fails(t, contract.ExitDriftFound, []string{"it is not as the kit left it", "--login-used-by person --apply"}, settingsRevert...)
	a.wantFiles(t, "after the refused undo", before)

	a.ok(t, answerArgs("person")...)
	a.wantNoQuestions(t, false)
	files := a.files(t)
	says(t, files[loginClaude], `"model": "added"`, `"defaultMode": "plan"`)
	says(t, files[loginCodex], "[added]", `approval_policy = "on-request" # mine`)
}

// A machine that was set up before the question existed does not change by
// itself. Its status says that the question is open.
func TestLoginSetUpBeforeTheQuestion(t *testing.T) {
	a := newLoginAccount(t, true)
	a.ok(t, settingsApply...) // only the desktop: there are no programs yet
	own := map[string]string{loginClaude: "{\"permissions\": {\"defaultMode\": \"bypassPermissions\"}}\n", loginGrok: "[ui]\npermission_mode = \"auto\"\n"}
	a.programs(t, own)
	for _, args := range [][]string{{"agent-settings", "plan"}, settingsApply, {"agent-settings", "verify"}, settingsStatus} {
		says(t, a.ok(t, args...), openQuestion, "leaves the settings of the agent programs as they are")
		a.wantFiles(t, strings.Join(args, " "), own)
	}
	a.ok(t, answerArgs("person")...)
	files := a.files(t)
	says(t, files[loginClaude], "bypassPermissions") // it stood there before, so the person chose it
	says(t, files[loginGrok], `"auto"`)
	if r := a.approve(t, settingsRevert); r.err != nil {
		t.Fatal(r.err)
	}
	a.wantFiles(t, "after the undo", own)
	a.assertSettings(t, "true", "true")
}

// The record of alpha.1 is not enough for an undo, so an answer changes nothing.
func TestLoginWithTheJournalOfAlpha1(t *testing.T) {
	a := newLoginAccount(t, true)
	a.ok(t, settingsApply...)
	a.asAlpha1(t)
	a.programs(t, ownFiles())
	says(t, a.ok(t, settingsStatus...), openQuestion)
	a.fails(t, contract.ExitRefused, []string{"nothing was changed", "agent-settings revert --apply", "move the folder"}, answerArgs("agents-only")...)
	a.wantFiles(t, "after the refusal", ownFiles())
	a.ok(t, "agent-settings", "revert", "--apply")
	a.assertSettings(t, "true", "true")
}

func TestLoginAnswerThatCannotBeUsed(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, ownFiles())
	a.fails(t, contract.ExitRefused, []string{"agent_settings.login_used_by"}, answerArgs("both")...)
	config := filepath.Join(a.home, "config.toml")
	a.write(t, "config.toml", "[agent_settings]\nlogin_used_by = \"both\"\n")
	a.fails(t, contract.ExitRefused, []string{"agent_settings.login_used_by"}, "agent-settings", "plan", "--config", config)
	a.wantFiles(t, "after a wrong answer", ownFiles())

	a.write(t, "config.toml", "[agent_settings]\nlogin_used_by = \"agents-only\"\n")
	a.ok(t, "agent-settings", "apply", "--config", config, "--apply")
	a.wantNoQuestions(t, true)
	a.ok(t, "agent-settings", "apply", "--config", config, "--login-used-by", "person", "--apply") // the flag wins
	a.wantNoQuestions(t, false)

	a.ok(t, answerArgs("agents-only")...)
	data, err := os.ReadFile(a.loginFile())
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(data), `= "agents-only"`, `= "person"`, 1)
	if err := os.WriteFile(a.loginFile(), []byte(edited), 0o600); err != nil { //nolint:gosec // the test's own file
		t.Fatal(err)
	}
	a.fails(t, contract.ExitRefused, []string{"is not as wskit wrote it", "Move the file away"}, answerArgs("person")...)
	a.wantNoQuestions(t, true)

	if err := os.Remove(a.loginFile()); err != nil {
		t.Fatal(err)
	}
	says(t, a.ok(t, settingsStatus...), openQuestion)
	a.ok(t, answerArgs("person")...) // wskit still knows what it changed
	a.wantNoQuestions(t, false)
}

// A program wrote its file again and dropped the mode. wskit then never says that
// the program asks, and the next apply stores the mode again.
func TestAskingModeThatAProgramDropped(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, nil)
	a.ok(t, answerArgs("person")...)
	a.write(t, loginAgy, "{\"added\": 1}\n")
	out := a.ok(t, settingsStatus...)
	says(t, out, "applied=false", "agy: the asking mode is not set. agy can work without asking you first.", "Grok: the asking mode is set")
	if strings.Contains(out, "agy: the asking mode is set") {
		t.Errorf("wskit says that agy asks:\n%s", out)
	}
	r := a.run(t, "agent-settings", "verify")
	if ExitCodeFor(r.err) != contract.ExitFailed {
		t.Errorf("verify: exit %d", ExitCodeFor(r.err))
	}
	says(t, r.stdout, "agy: the asking mode is not set")

	held := a.files(t)
	a.fails(t, contract.ExitDriftFound, []string{"it is not as the kit left it", "take only that out by hand"}, settingsRevert...)
	a.wantFiles(t, "after the refused undo", held)

	a.ok(t, settingsApply...)
	a.wantAsking(t)
	says(t, a.files(t)[loginAgy], "added")
	a.ok(t, "agent-settings", "verify")
}

// An installed program that never started has no settings folder. wskit makes
// one, so the first start already asks. The undo removes it while it is empty.
func TestAProgramThatNeverStarted(t *testing.T) {
	for _, answer := range []string{"person", "agents-only"} {
		t.Run(answer, func(t *testing.T) {
			a := newLoginAccount(t, false)
			a.install(t, "claude", "codex", "grok", "agy")
			preview := a.ok(t, "agent-settings", "apply", "--login-used-by", answer)
			says(t, preview, "new folder: "+a.path(".codex"), "new folder: "+a.path(".gemini")+",", "new folder: "+a.path(".gemini/antigravity-cli"))
			a.wantFolder(t, ".codex", false)

			a.ok(t, answerArgs(answer)...)
			for _, name := range []string{".claude", ".codex", ".grok", ".gemini", ".gemini/antigravity-cli"} {
				a.wantFolder(t, name, true)
			}
			if answer == "person" {
				a.wantAsking(t)
			} else {
				a.wantNoQuestions(t, true)
			}
			says(t, a.ok(t, settingsStatus...), "applied=true")
			a.ok(t, "agent-settings", "verify")
			a.ok(t, settingsApply...) // the list of folders stays

			a.write(t, ".codex/history", "of the program")
			says(t, a.run(t, settingsRevert...).stderr, "also removes the folder "+a.path(".claude"))
			r := a.approve(t, settingsRevert)
			if r.err != nil {
				t.Fatal(r.err)
			}
			says(t, r.stderr, "Removed the folder "+a.path(".claude"), "The folder "+a.path(".codex")+" stays, because it is not empty")
			a.wantFiles(t, "after the undo", nil)
			a.wantFolder(t, ".codex", true)
			for _, name := range []string{".claude", ".grok", ".gemini"} {
				a.wantFolder(t, name, false)
			}
			if _, err := os.Stat(a.path(".codex/history")); err != nil {
				t.Errorf("a file of the program is gone: %v", err)
			}
		})
	}
}

// The undo of everything removes the folders too. A folder that was there before
// wskit stays, also when it is empty.
func TestUndoOfEverythingRemovesTheFolders(t *testing.T) {
	a := newLoginAccount(t, false)
	a.install(t, "codex", "grok")
	if err := os.Mkdir(a.path(".grok"), 0o700); err != nil {
		t.Fatal(err)
	}
	a.ok(t, answerArgs("person")...)
	if r := a.approve(t, []string{"revert", "--to", "baseline"}); r.err != nil {
		t.Fatal(r.err)
	}
	a.wantFolder(t, ".codex", false)
	a.wantFolder(t, ".grok", true)
}

// A run that fails in the middle leaves nothing behind.
func TestAFailedRunLeavesNoFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder modes")
	}
	a := newLoginAccount(t, false)
	a.install(t, "claude", "codex")
	if err := os.Mkdir(a.path(".grok"), 0o500); err != nil { //nolint:gosec // nothing can be written here
		t.Fatal(err)
	}
	if r := a.run(t, answerArgs("person")...); r.err == nil {
		t.Fatal("the run did not fail")
	}
	a.wantFiles(t, "after the failed run", nil)
	a.wantFolder(t, ".claude", false)
	a.wantFolder(t, ".codex", false)

	if err := os.Chmod(a.path(".grok"), 0o700); err != nil { //nolint:gosec // private again
		t.Fatal(err)
	}
	a.ok(t, answerArgs("person")...)
	says(t, a.files(t)[loginGrok], `permission_mode = "ask"`)
}

// A file that cannot be read stops the command before it changes anything.
func TestAskingModeWithAFileThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	a := newLoginAccount(t, false)
	a.programs(t, map[string]string{loginAgy: "{}"})
	if err := os.Chmod(a.path(loginAgy), 0); err != nil {
		t.Fatal(err)
	}
	r := a.run(t, answerArgs("person")...)
	if r.err == nil || !strings.Contains(r.stderr, loginAgy) {
		t.Errorf("err = %v\n%s", r.err, r.stderr)
	}
	if _, err := os.Stat(a.path(loginClaude)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("another file was written: %v", err)
	}
}

// Two runs at once end with one of the two answers, and with nothing mixed.
func TestTwoAnswersAtOnce(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, nil)
	var wg sync.WaitGroup
	for _, answer := range []string{"person", "agents-only"} {
		wg.Go(func() { a.run(t, answerArgs(answer)...) }) // the later one can find changed files and stop
	}
	wg.Wait()
	data, err := os.ReadFile(a.loginFile())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `= "person"`) {
		a.wantAsking(t)
	} else {
		a.wantNoQuestions(t, true)
	}
	says(t, a.ok(t, settingsStatus...), "applied=true")
}

// A program that is not installed is left out and named. A file that wskit
// cannot read stops the command before it changes anything.
func TestLoginAndTheProgramsThatAreThere(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, map[string]string{loginClaude: "{ not JSON"})
	if err := os.RemoveAll(a.path(".codex")); err != nil {
		t.Fatal(err)
	}
	a.fails(t, contract.ExitRefused, []string{a.path(loginClaude), "nothing was changed"}, answerArgs("agents-only")...)
	if files := a.files(t); len(files) != 1 {
		t.Errorf("a refused command wrote files: %v", files)
	}
	a.write(t, loginClaude, "{}")
	says(t, a.ok(t, answerArgs("agents-only")...), "left out: "+a.path(".codex")+" does not exist")
	if _, err := os.Stat(a.path(".codex")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wskit made a settings folder: %v", err)
	}
}

func TestLoginInJSON(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, nil)
	plan, status := compileSchema(t, "plan"), compileSchema(t, "status")
	if err := os.RemoveAll(a.path(".codex")); err != nil {
		t.Fatal(err)
	}
	a.install(t, "codex")
	for _, args := range [][]string{{"agent-settings", "plan", "--json"}, {"agent-settings", "plan", "--login-used-by", "agents-only", "--json"}} {
		out := a.ok(t, args...)
		validateJSON(t, plan, []byte(out))
		says(t, out, `"new_folders":[`, `"program":"agy"`)
	}
	says(t, a.ok(t, append(slices.Clone(settingsStatus), "--json")...), `"answered":false`)
	a.ok(t, append(answerArgs("person"), "--json")...)
	a.write(t, loginAgy, "{}")
	person := a.ok(t, append(slices.Clone(settingsStatus), "--json")...)
	validateJSON(t, status, []byte(person))
	says(t, person, `"state":"asks"`, `"state":"not-set"`)
	a.ok(t, append(answerArgs("agents-only"), "--json")...)
	out := a.ok(t, append(slices.Clone(settingsStatus), "--json")...)
	validateJSON(t, status, []byte(out))
	says(t, out, `"answered":true`, `"used_by":"agents-only"`)
}

// Nobody is asked without a terminal.
func TestLoginQuestionNeedsATerminal(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, nil)
	says(t, a.ok(t, "agent-settings", "apply"), openQuestion) // the streams of a test are no terminal
}

// The question as a person sees it: Enter takes "a person", one step down is
// "agents only", and Ctrl-C leaves it open.
func TestLoginQuestionForm(t *testing.T) {
	t.Parallel()
	profile := ui.Profile{Mode: ui.ModeTUI, Accessibility: ui.Accessibility{Prompts: true, Width: 80}}
	for keys, want := range map[string]string{"\r": "person", "\x1b[B\r": "agents-only", "\x03": ""} {
		answers, err := askInTerminal(t.Context(), loginQuestion(), strings.NewReader(keys), io.Discard, profile)
		if want == "" {
			if !errors.Is(err, ui.ErrInterviewAborted) {
				t.Errorf("%q = %v, %v", keys, answers, err)
			}
			continue
		}
		if err != nil || answers[loginQuestionID] != want {
			t.Errorf("%q = %v, %v, want %s", keys, answers, err, want)
		}
	}
}

// Ordinary lifecycle for agent-settings (preview -> apply -> verify -> undo)
// and verification that the settle command for a saved login answer names that
// saved answer rather than forcing person mode.
func TestAgentSettingsOrdinaryLifecycleAndSettleForSavedAnswer(t *testing.T) {
	a := newLoginAccount(t, false)
	orig := map[string]string{
		loginClaude: "{}\n",
		loginCodex:  "",
		loginGrok:   "",
		loginAgy:    "{}\n",
	}
	a.programs(t, orig)

	// Preview -> apply -> verify -> undo. The plain output names the modes, not the
	// word of the answer.
	preview := a.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only")
	says(t, preview, "With it, Claude Code runs commands without a question first")
	a.wantFiles(t, "after the preview", orig)
	a.ok(t, answerArgs("agents-only")...)
	a.ok(t, "agent-settings", "verify")
	says(t, a.ok(t, settingsStatus...), "Claude Code: runs commands without a question first")

	// Settle helper for a saved agents-only answer asks for agents-only, not person.
	if got := settleCommandFor("agents-only"); !strings.Contains(got, "--login-used-by agents-only --apply") || strings.Contains(got, "person") {
		t.Fatalf("settleCommandFor(agents-only) = %q", got)
	}

	// Undo back to original state, with the approval words of its preview.
	if r := a.approve(t, settingsRevert); r.err != nil {
		t.Fatal(r.err)
	}
	a.wantFiles(t, "after undo", orig)
}
