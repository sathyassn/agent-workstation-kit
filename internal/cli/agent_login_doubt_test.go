package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

// In doubt the login counts as a person's, and nothing of a person is lost.

func never(t *testing.T, got string, unwanted ...string) {
	t.Helper()
	for _, text := range unwanted {
		if strings.Contains(got, text) {
			t.Errorf("the output holds %q:\n%s", text, got)
		}
	}
}

func jsonArgs(args []string) []string { return append(slices.Clone(args), "--json") }

// between runs other after a command read the history and before it plans, and
// then answers the question of that command.
func (a *loginAccount) between(answer string, other func()) {
	a.opts.askLogin = func(set schema.QuestionSet) (map[string]string, error) {
		a.opts.askLogin = nil
		other()
		return map[string]string{set.Groups[0].Questions[0].ID: answer}, nil
	}
}

// A file with an answer that no run of wskit recorded is no answer. It is named,
// and no run uses it.
func TestAnswerThatNoRunRecorded(t *testing.T) {
	for _, answer := range agentsettings.AllLogins() {
		t.Run(answer.String(), func(t *testing.T) {
			a := newLoginAccount(t, false)
			a.programs(t, nil)
			if err := os.MkdirAll(filepath.Dir(a.loginFile()), 0o700); err != nil {
				t.Fatal(err)
			}
			text := string(agentsettings.RenderLoginFile(answer))
			if err := os.WriteFile(a.loginFile(), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			named := a.loginFile() + " does not count"
			for _, args := range [][]string{{"agent-settings", "plan"}, settingsStatus, settingsApply} {
				says(t, a.ok(t, args...), openQuestion, named)
			}
			a.wantAsking(t)
			out := a.ok(t, jsonArgs(settingsStatus)...)
			validateJSON(t, compileSchema(t, "status"), []byte(out))
			says(t, out, `"answered":false`, `"answer_problem":"`)
			out = a.ok(t, "agent-settings", "plan", "--json")
			validateJSON(t, compileSchema(t, "plan"), []byte(out))
			says(t, out, `"answer_problem":"`)

			a.fails(t, contract.ExitRefused, []string{a.loginFile(), "nothing was changed", "Move the file away"}, answerArgs("agents-only")...)
			a.wantAsking(t)
			if data, err := os.ReadFile(a.loginFile()); err != nil || string(data) != text {
				t.Errorf("the file changed: %q, %v", data, err)
			}
			if err := os.Remove(a.loginFile()); err != nil {
				t.Fatal(err)
			}
			a.ok(t, answerArgs("agents-only")...)
			a.wantNoQuestions(t, true)
		})
	}
}

// The answer "agents only" was stored and its file is gone. The modes of wskit
// are then still active, and status says so. A run that nobody answers takes
// them back, once: a mode that the person chooses after that stays.
func TestAnswerThatIsGone(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, ownFiles())
	a.ok(t, answerArgs("agents-only")...)
	if err := os.Remove(a.loginFile()); err != nil {
		t.Fatal(err)
	}
	says(t, a.ok(t, settingsStatus...), openQuestion, "applied=false", a.loginFile()+" is gone",
		"Claude Code: the mode for agents that wskit wrote is still active", "`wskit agent-settings apply --apply`")
	out := a.ok(t, jsonArgs(settingsStatus)...)
	validateJSON(t, compileSchema(t, "status"), []byte(out))
	says(t, out, `"answer_problem":"`, `"state":"no-questions"`)
	if r := a.run(t, "agent-settings", "verify"); ExitCodeFor(r.err) != contract.ExitFailed {
		t.Errorf("verify: exit %d\n%s", ExitCodeFor(r.err), r.stdout)
	}

	a.ok(t, settingsApply...)
	a.wantNoQuestions(t, false)
	files := a.files(t)
	says(t, files[loginClaude], `"defaultMode": "plan"`)
	says(t, files[loginAgy], `"agentMode": "plan"`)
	if files[loginCodex] != ownFiles()[loginCodex] || files[loginGrok] != ownFiles()[loginGrok] {
		t.Errorf("a file did not go back: %q", files)
	}
	if _, err := os.Stat(a.loginFile()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an answer that nobody gave is stored: %v", err)
	}
	out = a.ok(t, settingsStatus...)
	says(t, out, openQuestion, "applied=true")
	never(t, out, "still active")

	a.write(t, loginGrok, "[ui]\npermission_mode = \"auto\"\n")
	says(t, a.ok(t, settingsApply...), `Grok: wskit leaves permission_mode = "auto"`)
	a.ok(t, answerArgs("agents-only")...)
	a.write(t, loginGrok, "[ui]\npermission_mode = \"auto\"\nadded = 1\n")
	a.ok(t, answerArgs("person")...)
	says(t, a.files(t)[loginGrok], `permission_mode = "auto"`, "added = 1")
	says(t, a.files(t)[loginClaude], `"defaultMode": "plan"`)
}

// The answer is gone, and the run that takes the modes for agents out fails. No
// file in that run holds an answer, so the modes for agents do not come back.
func TestAFailedRunAfterTheAnswerIsGone(t *testing.T) {
	a := newLoginAccount(t, true)
	a.programs(t, ownFiles())
	a.ok(t, answerArgs("agents-only")...)
	if err := os.Remove(a.loginFile()); err != nil {
		t.Fatal(err)
	}
	provider, ok := a.opts.AgentSettingsProvider.(*linux.GSettingsProvider)
	if !ok {
		t.Fatal("no provider for the desktop")
	}
	answers := provider.CheckSession
	provider.CheckSession = func(ctx context.Context) (bool, string, error) {
		if strings.Contains(a.files(t)[loginGrok], `"auto"`) {
			return answers(ctx)
		}
		provider.CheckSession = answers
		return false, "", errors.New("the desktop does not answer")
	}
	settle := "`wskit agent-settings apply --login-used-by person --apply`"
	a.fails(t, contract.ExitFailed, []string{a.path(loginClaude), a.path(loginGrok), "no stored answer allows its earlier version", settle}, settingsApply...)
	a.wantNoQuestions(t, false)
	if _, err := os.Stat(a.loginFile()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an answer that nobody gave is stored: %v", err)
	}
	out := a.ok(t, settingsStatus...)
	says(t, out, openQuestion, "the login counts as a person's")
	never(t, out, "without a question first", "still active")

	a.ok(t, answerArgs("person")...)
	a.wantNoQuestions(t, false)
	says(t, a.files(t)[loginClaude], `"defaultMode": "plan"`)
	says(t, a.ok(t, settingsStatus...), "applied=true")
}

// A run to "agents only" fails and is put back, and Claude Code had changed its
// file meanwhile, so that file stays with the mode for agents. The answer "agents
// only" then stays too. Both are named with the command that settles it, and the
// mode is not taken for the choice of the person.
func TestAFileThatThePutBackLeft(t *testing.T) {
	for _, first := range []string{"", "person"} {
		t.Run("before: "+first, func(t *testing.T) {
			a := newLoginAccount(t, true)
			a.programs(t, ownFiles())
			if first != "" {
				a.ok(t, answerArgs(first)...)
			}
			before := a.files(t)
			provider, ok := a.opts.AgentSettingsProvider.(*linux.GSettingsProvider)
			if !ok {
				t.Fatal("no provider for the desktop")
			}
			answers := provider.CheckSession
			provider.CheckSession = func(ctx context.Context) (bool, string, error) {
				if !strings.Contains(a.files(t)[loginGrok], `"auto"`) {
					return answers(ctx)
				}
				// The files are written. Claude Code writes its own, and the check fails.
				provider.CheckSession = answers
				a.write(t, loginClaude, strings.Replace(a.files(t)[loginClaude], "{", `{"added": 1,`, 1))
				return false, "", errors.New("the desktop does not answer")
			}
			settle := "`wskit agent-settings apply --login-used-by person --apply`"
			a.fails(t, contract.ExitFailed, []string{a.path(loginClaude), a.loginFile(), settle}, answerArgs("agents-only")...)
			if data, err := os.ReadFile(a.loginFile()); err != nil || string(data) != string(agentsettings.RenderLoginFile(agentsettings.LoginAgentsOnly)) {
				t.Errorf("the stored answer is %q, %v", data, err)
			}
			files := a.files(t)
			says(t, files[loginClaude], "bypassPermissions", `"added": 1`)
			for _, name := range []string{loginCodex, loginGrok, loginAgy} {
				if files[name] != before[name] {
					t.Errorf("%s did not go back:\n%s", name, files[name])
				}
			}

			says(t, a.ok(t, settingsStatus...), "applied=false", a.path(loginClaude)+" stayed", settle,
				"Claude Code: runs commands without a question first", "Grok: the mode for agents is not set")
			out := a.ok(t, jsonArgs(settingsStatus)...)
			validateJSON(t, compileSchema(t, "status"), []byte(out))
			says(t, out, `"state":"no-questions"`, `"answer_problem":"`)
			if r := a.run(t, "agent-settings", "verify"); ExitCodeFor(r.err) != contract.ExitFailed {
				t.Errorf("verify: exit %d\n%s", ExitCodeFor(r.err), r.stdout)
			}

			a.ok(t, answerArgs("person")...)
			a.wantNoQuestions(t, false)
			says(t, a.files(t)[loginClaude], `"defaultMode": "plan"`, `"added": 1`)
			out = a.ok(t, settingsStatus...)
			says(t, out, "applied=true")
			never(t, out, "stayed", "still active")

			// From now on the mode in the file is the choice of the person again.
			a.write(t, loginClaude, `{"permissions": {"defaultMode": "bypassPermissions"}}`)
			says(t, a.ok(t, settingsApply...), `Claude Code: wskit leaves permissions.defaultMode = "bypassPermissions"`)
			says(t, a.files(t)[loginClaude], "bypassPermissions")
		})
	}
}

// One command reads an empty history. Another one finishes with "agents only",
// and only then the first one plans. It must see that, and change nothing.
func TestAnotherRunFinishesBeforeThePlan(t *testing.T) {
	a := newLoginAccount(t, true)
	a.programs(t, nil)
	var after map[string]string
	a.between("person", func() {
		a.ok(t, answerArgs("agents-only")...)
		after = a.files(t)
	})
	a.fails(t, contract.ExitDriftFound, []string{"another run of wskit", "nothing was changed"}, settingsApply...)
	a.wantFiles(t, "after the run that came too late", after)
	says(t, a.ok(t, settingsStatus...), "applied=true", "only agents use it")
	a.ok(t, answerArgs("person")...)
	a.wantAsking(t)
}

// A settings folder that is a link is named. wskit does not report success for
// that program and does not write through the link.
func TestSettingsFolderThatIsALink(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, nil)
	link := func() {
		t.Helper()
		if err := errors.Join(os.Rename(a.path(".claude"), a.path("elsewhere")), os.Symlink(a.path("elsewhere"), a.path(".claude"))); err != nil {
			t.Fatal(err)
		}
	}
	link()
	named := "Claude Code: wskit changed nothing, because " + a.path(".claude") + " is a link"
	says(t, a.ok(t, "agent-settings", "apply"), named)
	r := a.run(t, settingsApply...)
	if ExitCodeFor(r.err) != contract.ExitPersonMustAct {
		t.Errorf("apply: exit %d (%v)", ExitCodeFor(r.err), r.err)
	}
	says(t, r.stdout, named, "deferred", "Grok: the asking mode is stored")
	if entries, err := os.ReadDir(a.path("elsewhere")); err != nil || len(entries) > 0 {
		t.Errorf("wskit wrote through the link: %v, %v", entries, err)
	}
	says(t, a.ok(t, settingsStatus...), "applied=false", named)
	r = a.run(t, "agent-settings", "verify")
	if ExitCodeFor(r.err) != contract.ExitFailed {
		t.Errorf("verify: exit %d", ExitCodeFor(r.err))
	}
	says(t, r.stdout, "FAIL agent_settings.programs", named)
	r = a.run(t, jsonArgs(settingsApply)...)
	says(t, r.stdout, `"outcome":"deferred"`, `"state":"not-managed"`)
	out := a.ok(t, jsonArgs(settingsStatus)...)
	validateJSON(t, compileSchema(t, "status"), []byte(out))
	says(t, out, `"state":"not-managed"`)
	validateJSON(t, compileSchema(t, "plan"), []byte(a.ok(t, "agent-settings", "plan", "--json")))

	if err := errors.Join(os.Remove(a.path(".claude")), os.Rename(a.path("elsewhere"), a.path(".claude"))); err != nil {
		t.Fatal(err)
	}
	a.ok(t, answerArgs("agents-only")...)
	link()
	before := a.files(t)
	a.fails(t, contract.ExitRefused, []string{a.path(".claude"), "nothing was changed", "agents"}, answerArgs("person")...)
	a.wantFiles(t, "with a mode for agents that wskit cannot reach", before)
	says(t, a.ok(t, settingsStatus...), "only agents use it")
}

// The folder above the settings folder of agy can be a link too, also one that
// leads nowhere.
func TestLinkAboveASettingsFolder(t *testing.T) {
	for name, there := range map[string]bool{"to a folder": true, "to nothing": false} {
		t.Run(name, func(t *testing.T) {
			a := newLoginAccount(t, false)
			a.programs(t, nil)
			a.install(t, "agy")
			err := os.Rename(a.path(".gemini"), a.path("elsewhere"))
			if !there {
				err = errors.Join(err, os.RemoveAll(a.path("elsewhere")))
			}
			if err := errors.Join(err, os.Symlink(a.path("elsewhere"), a.path(".gemini"))); err != nil {
				t.Fatal(err)
			}
			r := a.run(t, answerArgs("person")...)
			if ExitCodeFor(r.err) != contract.ExitPersonMustAct {
				t.Errorf("apply: exit %d (%v)", ExitCodeFor(r.err), r.err)
			}
			says(t, r.stdout, "agy: wskit changed nothing, because "+a.path(".gemini")+" is a link", "Grok: the asking mode is stored")
			if len(a.files(t)) != 3 {
				t.Errorf("files = %v", a.files(t))
			}
		})
	}
}

// A setting of another type than wskit knows stays as it is. wskit leaves that
// program out, names the file and the place, and sets up the others.
func TestSettingOfAnotherType(t *testing.T) {
	for name, tc := range map[string]struct{ program, file, content, place string }{
		"permissions":  {"Claude Code", loginClaude, `{"permissions": ["mine"]}`, "permissions"},
		"mode":         {"Claude Code", loginClaude, `{"permissions": {"defaultMode": ["mine"]}}`, "permissions.defaultMode"},
		"plugin":       {"Claude Code", loginClaude, `{"pluginConfigs": "mine"}`, "pluginConfigs"},
		"rules":        {"agy", loginAgy, `{"permissions": {"allow": "mine"}}`, "permissions.allow"},
		"all rules":    {"agy", loginAgy, `{"permissions": null}`, "permissions"},
		"agy mode":     {"agy", loginAgy, `{"agentMode": {"mine": 1}}`, "agentMode"},
		"codex policy": {"Codex", loginCodex, "approval_policy = [\"mine\"]\n", "approval_policy"},
		"grok table":   {"Grok", loginGrok, "ui = \"mine\"\n", "ui"},
		"grok mode":    {"Grok", loginGrok, "[ui]\npermission_mode = [\"mine\"]\n", "ui.permission_mode"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newLoginAccount(t, false)
			a.programs(t, map[string]string{tc.file: tc.content})
			for _, answer := range []string{"person", "agents-only"} {
				r := a.run(t, answerArgs(answer)...)
				if ExitCodeFor(r.err) != contract.ExitPersonMustAct {
					t.Errorf("%s: exit %d (%v)", answer, ExitCodeFor(r.err), r.err)
				}
				says(t, r.stdout, tc.program+": wskit changed nothing, because "+tc.place+" in "+a.path(tc.file))
				never(t, r.stdout, "mine")
				files := a.files(t)
				if files[tc.file] != tc.content {
					t.Errorf("%s: the file became\n%s", answer, files[tc.file])
				}
				if len(files) != 4 {
					t.Errorf("%s: the other programs are not set up: %v", answer, files)
				}
				says(t, a.ok(t, settingsStatus...), "applied=false", tc.place+" in "+a.path(tc.file))
			}
		})
	}
}

// A file that has the same key twice in one group is never written again, because
// one of the two values would be lost. wskit names the file and the place, and
// sets up the other programs.
func TestADoubleKeyStaysAsItIs(t *testing.T) {
	for name, tc := range map[string]struct{ program, file, content, place string }{
		"at the top":       {"Claude Code", loginClaude, `{"model": "mine-1", "theme": "dark", "model": "mine-2"}`, "model"},
		"inside":           {"Claude Code", loginClaude, `{"permissions": {"defaultMode": "plan", "defaultMode": "bypassPermissions"}}`, "permissions.defaultMode"},
		"a whole group":    {"agy", loginAgy, `{"permissions": {"allow": ["mine-1"]}, "permissions": {"deny": ["mine-2"]}}`, "permissions"},
		"in a list":        {"Claude Code", loginClaude, `{"hooks": {"Stop": [{}, {"command": "mine-1", "command": "mine-2"}]}}`, "hooks.Stop[1].command"},
		"written in a way": {"agy", loginAgy, `{"agentMode": "plan", "\u0061gentMode": "mine-2"}`, "agentMode"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newLoginAccount(t, false)
			a.programs(t, map[string]string{tc.file: tc.content})
			for _, answer := range []string{"person", "agents-only"} {
				r := a.run(t, answerArgs(answer)...)
				if ExitCodeFor(r.err) != contract.ExitPersonMustAct {
					t.Errorf("%s: exit %d (%v)", answer, ExitCodeFor(r.err), r.err)
				}
				says(t, r.stdout, tc.program+": wskit changed nothing, because "+tc.place+" is twice in "+a.path(tc.file))
				never(t, r.stdout+r.stderr, "mine-")
				files := a.files(t)
				if files[tc.file] != tc.content {
					t.Errorf("%s: the file became\n%s", answer, files[tc.file])
				}
				if len(files) != 4 {
					t.Errorf("%s: the other programs are not set up: %v", answer, files)
				}
				says(t, a.ok(t, settingsStatus...), "applied=false", tc.place+" is twice in "+a.path(tc.file))
			}
		})
	}
}

// agy still has the mode for agents, and its rules became something that wskit
// does not know. Then "a person" is not stored beside that mode.
func TestAPersonIsNotStoredBesideAModeForAgents(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, nil)
	a.ok(t, answerArgs("agents-only")...)
	a.write(t, loginAgy, `{"agentMode": "auto", "permissions": {"allow": "mine"}}`)
	before := a.files(t)
	a.fails(t, contract.ExitRefused, []string{"permissions.allow in " + a.path(loginAgy), "nothing was changed"}, answerArgs("person")...)
	a.wantFiles(t, "after the refusal", before)
	says(t, a.ok(t, settingsStatus...), "only agents use it")
}

// The undo removes only a folder that wskit made.
func TestUndoLeavesAFolderThatWskitDidNotMake(t *testing.T) {
	t.Run("a list that no run recorded", func(t *testing.T) {
		a := newLoginAccount(t, false)
		a.programs(t, nil)
		own := a.path("own")
		list, err := agentsettings.RenderFolderFile([]string{own})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.Mkdir(own, 0o700), os.MkdirAll(filepath.Dir(a.loginFile()), 0o700),
			os.WriteFile(filepath.Join(filepath.Dir(a.loginFile()), folderFileName), list, 0o600)); err != nil {
			t.Fatal(err)
		}
		a.ok(t, answerArgs("person")...)
		never(t, a.run(t, settingsRevert...).stderr, own)
		if r := a.approve(t, settingsRevert); r.err != nil {
			t.Fatal(r.err)
		}
		a.wantFolder(t, "own", true)
	})
	t.Run("a folder that the program made first", func(t *testing.T) {
		a := newLoginAccount(t, false)
		a.install(t, "codex", "grok")
		a.between("person", func() { // the program starts while the question is open
			if err := os.Mkdir(a.path(".codex"), 0o700); err != nil {
				t.Fatal(err)
			}
		})
		a.fails(t, contract.ExitDriftFound, []string{a.path(".codex"), "nothing was changed"}, settingsApply...)
		a.wantFolder(t, ".codex", true)
		a.wantFolder(t, ".grok", false)
		a.ok(t, answerArgs("person")...)
		if r := a.approve(t, settingsRevert); r.err != nil {
			t.Fatal(r.err)
		}
		a.wantFolder(t, ".codex", true)
		a.wantFolder(t, ".grok", false)
	})
	t.Run("a list that somebody changed", func(t *testing.T) {
		a := newLoginAccount(t, false)
		a.install(t, "codex", "grok")
		if err := os.Mkdir(a.path("own"), 0o700); err != nil {
			t.Fatal(err)
		}
		a.ok(t, answerArgs("person")...)
		file := filepath.Join(filepath.Dir(a.loginFile()), folderFileName)
		list, err := agentsettings.RenderFolderFile([]string{a.path("own")})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, list, 0o600); err != nil {
			t.Fatal(err)
		}
		a.install(t, "agy")
		a.fails(t, contract.ExitRefused, []string{file, "is not as wskit wrote it"}, settingsApply...)
		a.wantFolder(t, "own", true)
	})
}

// A mode can hold anything that somebody typed there. Only the names that wskit
// knows are printed.
func TestAModeThatWskitDoesNotKnowIsNotPrinted(t *testing.T) {
	const typed = "made-up-value-1234"
	unknown := map[string]string{
		loginClaude: `{"permissions": {"defaultMode": "` + typed + `"}}`,
		loginCodex:  "approval_policy = \"on-request\"\napprovals_reviewer = \"" + typed + "\"\nsandbox_mode = \"read-only\"\n",
		loginGrok:   "[ui]\npermission_mode = \"" + typed + "\"\n",
		loginAgy:    `{"agentMode": "` + typed + `"}`,
	}
	policy := map[string]string{loginCodex: "approval_policy = \"" + typed + "\"\n", loginGrok: "[ui]\napproval_mode = \"" + typed + "\"\n"}
	broken := map[string]string{loginCodex: "approval_policy = " + typed + "\n"}
	for name, files := range map[string]map[string]string{"values": unknown, "policy": policy, "no TOML": broken} {
		t.Run(name, func(t *testing.T) {
			a := newLoginAccount(t, false)
			a.programs(t, files)
			for _, args := range [][]string{
				{"agent-settings", "plan"}, {"agent-settings", "plan", "--json"}, settingsApply, settingsStatus, jsonArgs(settingsStatus),
				answerArgs("agents-only"), answerArgs("person"), jsonArgs(settingsStatus),
			} {
				r := a.run(t, args...)
				never(t, r.stdout+r.stderr, typed)
				if name != "no TOML" && !slices.Contains(args, "agents-only") {
					says(t, r.stdout, "a value that wskit does not know", a.path(loginGrok))
				}
			}
		})
	}
	t.Run("answer", func(t *testing.T) {
		a := newLoginAccount(t, false)
		a.programs(t, nil)
		a.ok(t, answerArgs("person")...)
		if err := os.WriteFile(a.loginFile(), []byte("login_used_by = \""+typed+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := a.run(t, settingsStatus...)
		never(t, r.stdout+r.stderr, typed)
	})
}

// The profile that the file of Codex selects comes before the settings outside
// it. wskit then does not say that Codex works without questions.
func TestAnActiveCodexProfileThatAsks(t *testing.T) {
	a := newLoginAccount(t, false)
	a.programs(t, map[string]string{loginCodex: "profile = \"mine\"\napprovals_reviewer = \"user\"\n\n[profiles.mine]\napproval_policy = \"on-request\"\n"})
	const all = "agent programs run commands without"
	preview := a.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only")
	says(t, preview, `Codex: asks before some commands, because the profile that its file selects sets approval_policy = "on-request"`,
		"Grok: wskit stores the mode for agents")
	never(t, preview, "Codex: runs commands without a question first", "Grok: runs commands", all)
	done := a.ok(t, answerArgs("agents-only")...)
	never(t, done, all)
	out := a.ok(t, settingsStatus...)
	never(t, out, "Codex: runs commands without a question first", all)
	for _, text := range []string{done, out} {
		says(t, text, "Codex: asks before some commands", "Claude Code: runs commands without a question first",
			"Grok: runs commands without a question first", "agy: runs commands without a question first")
		for _, program := range []string{"Claude Code: ", "Codex: ", "Grok: ", "agy: "} {
			if n := strings.Count(text, program); n != 1 {
				t.Errorf("%d sentences begin with %q:\n%s", n, program, text)
			}
		}
	}
	plan := a.ok(t, "agent-settings", "plan", "--json")
	validateJSON(t, compileSchema(t, "plan"), []byte(plan))
}
