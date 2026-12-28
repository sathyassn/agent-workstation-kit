package agentsettings_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

var errCutOff = errors.New("the run is cut off")

// cutTx ends a run before its write number left+1. Nothing goes back, as after a
// power cut.
type cutTx struct {
	*revertTx
	left int
}

func (c *cutTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if c.left == 0 {
		return errCutOff
	}
	c.left--
	return c.revertTx.WriteFile(ctx, path, data, perm, owner)
}

// The stored answer "a person" never stands beside a mode for agents, wherever a
// run ends: in both directions, after every write.
func TestARunCutOffAtEveryStep(t *testing.T) {
	t.Parallel()
	const answerName = "login.toml"
	for _, to := range agentsettings.AllLogins() {
		for cut := 0; ; cut++ {
			h := newProgramHome(t, nil)
			answer := agentsettings.WithLoginFile(h.path(answerName))
			tx := &revertTx{declared: map[string]bool{h.path(answerName): true}}
			for _, name := range []string{claudeName, codexName, grokName, agyName} {
				tx.declared[h.path(name)] = true
			}
			change := func(tx contract.Tx, l agentsettings.Login, earlier map[string][]agentsettings.Step) error {
				t.Helper()
				u := h.unit(t, answer, agentsettings.WithEarlier(earlier))
				p, err := u.Plan(t.Context(), loginInputs(l))
				if err != nil {
					t.Fatal(err)
				}
				return u.Apply(t.Context(), tx, p)
			}
			var earlier map[string][]agentsettings.Step
			from := agentsettings.LoginPerson
			if to == agentsettings.LoginPerson {
				from = agentsettings.LoginAgentsOnly
			}
			if err := change(tx, from, nil); err != nil {
				t.Fatal(err)
			}
			if from == agentsettings.LoginAgentsOnly {
				earlier = h.earlier(t, nil)
			}
			err := change(&cutTx{revertTx: tx, left: cut}, to, earlier)
			if err != nil && !errors.Is(err, errCutOff) {
				t.Fatal(err)
			}
			stored, readErr := agentsettings.ReadLoginFile([]byte(h.read(t, answerName)))
			if readErr != nil {
				t.Fatal(readErr)
			}
			for program, mode := range h.modes(t) {
				if stored == agentsettings.LoginPerson && mode == agentModes()[program] {
					t.Errorf("to %s, cut off after %d writes: %s has %v beside the answer %s", to, cut, program, mode, stored)
				}
			}
			if err == nil {
				if cut != 5 || stored != to {
					t.Errorf("to %s: %d writes, and the answer is %s", to, cut, stored)
				}
				break
			}
		}
	}
}

// A file that stayed behind after a put-back is in the result, whatever the
// answer is, until a later run stored the settings for a person there.
func TestSinceAgentsOnlyKeepsAFileThatStayedBehind(t *testing.T) {
	t.Parallel()
	agents, person := agentsettings.RenderLoginFile(agentsettings.LoginAgentsOnly), agentsettings.RenderLoginFile(agentsettings.LoginPerson)
	step := func(run int, left string, behind bool) agentsettings.Step {
		return agentsettings.Step{Run: run, Existed: true, Left: digestOf(left), Behind: behind}
	}
	asPerson := []agentsettings.Step{step(1, string(person), false)}
	thenAgents := []agentsettings.Step{asPerson[0], {Run: 3, Existed: true, Found: person, Left: digestOf(string(agents))}}
	for name, tc := range map[string]struct {
		login  []agentsettings.Step
		stored []byte
		steps  []agentsettings.Step
		from   int // the first run in the result, 0 for none
	}{
		"nobody answered":           {nil, nil, []agentsettings.Step{step(1, "a", true)}, 1},
		"a person":                  {asPerson, person, []agentsettings.Step{step(1, "a", false), step(2, "b", true)}, 2},
		"a person, settled":         {asPerson, person, []agentsettings.Step{step(1, "a", false), step(2, "b", true), step(3, "c", false)}, 0},
		"then agents only":          {thenAgents, agents, []agentsettings.Step{step(2, "a", true), step(3, "b", false)}, 2},
		"agents only, then a fault": {thenAgents, agents, []agentsettings.Step{step(1, "a", false), step(3, "b", false), step(4, "c", true)}, 3},
	} {
		got := agentsettings.SinceAgentsOnly(tc.login, tc.stored, map[string][]agentsettings.Step{"/file": tc.steps})["/file"]
		if (len(got) == 0) != (tc.from == 0) || len(got) > 0 && got[0].Run != tc.from {
			t.Errorf("%s: %+v, want the steps from run %d on", name, got, tc.from)
		}
	}
}

// An empty name selects no profile of Codex, also when there is a profile with an
// empty name. The settings outside the profiles then decide.
func TestAnEmptyNameIsNoCodexProfile(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"never", "on-request"} {
		h := newProgramHome(t, map[string]string{codexName: "profile = \"\"\n\n[profiles.\"\"]\napproval_policy = \"" + policy + "\"\napprovals_reviewer = \"user\"\n"})
		if m := h.mode(t, "Codex", agentsettings.MomentPreview); m.State != agentsettings.ModeStores {
			t.Errorf("%s: %+v", policy, m)
		}
		h.apply(t, agentsettings.LoginPerson, nil)
		if got := h.modes(t); got["codex"] != "on-request" || got["codex-reviewer"] != "user" {
			t.Errorf("%s: the asking mode is not stored: %v", policy, got)
		}
		if m := h.mode(t, "Codex", agentsettings.MomentCheck); m.State != agentsettings.ModeAsks {
			t.Errorf("%s: %+v", policy, m)
		}
	}
}

// The mode for agents stands against every answer but "agents only", unless the
// other version of the file has it too.
func TestStandsAgainst(t *testing.T) {
	t.Parallel()
	agents, person := agentsettings.RenderLoginFile(agentsettings.LoginAgentsOnly), agentsettings.RenderLoginFile(agentsettings.LoginPerson)
	for name, tc := range map[string]struct {
		file, before, content string
		want                  bool
	}{
		"claude, for agents":        {claudeName, `{"permissions": {"defaultMode": "plan"}}`, `{"permissions": {"defaultMode": "bypassPermissions"}, "added": 1}`, true},
		"claude, no file before":    {claudeName, ``, `{"permissions": {"defaultMode": "bypassPermissions"}}`, true},
		"claude, chosen before":     {claudeName, `{"permissions": {"defaultMode": "bypassPermissions"}}`, `{"permissions": {"defaultMode": "bypassPermissions"}, "added": 1}`, false},
		"claude, asks":              {claudeName, ``, `{"permissions": {"defaultMode": "plan"}, "skipDangerousModePermissionPrompt": true}`, false},
		"claude, chosen since":      {claudeName, `{"permissions": {"defaultMode": "plan"}}`, `{"permissions": {"defaultMode": "acceptEdits"}}`, false},
		"claude, cannot be read":    {claudeName, ``, `{"permissions": `, true},
		"claude, a double key":      {claudeName, ``, `{"permissions": {"defaultMode": "bypassPermissions", "defaultMode": "plan"}}`, true},
		"claude, no file now":       {claudeName, `{}`, ``, false},
		"codex, for agents":         {codexName, "approval_policy = \"on-request\"\n", "approval_policy = \"never\"\nadded = 1\n", true},
		"codex, asks":               {codexName, "", "approval_policy = \"on-request\"\n", false},
		"grok, for agents":          {grokName, "[ui]\npermission_mode = \"ask\"\n", "[ui]\npermission_mode = \"auto\"\n", true},
		"grok, always-approve":      {grokName, "[ui]\npermission_mode = \"ask\"\n", "[ui]\npermission_mode = \"always-approve\"\n", true},
		"grok, always-approve both": {grokName, "[ui]\npermission_mode = \"always-approve\"\n", "[ui]\npermission_mode = \"always-approve\"\n", false},
		"agy, for agents":           {agyName, `{"agentMode": ""}`, `{"agentMode": "auto"}`, true},
		"agy, accept-edits":         {agyName, `{"agentMode": ""}`, `{"agentMode": "accept-edits"}`, true},
		"agy, dropped the mode":     {agyName, `{"agentMode": ""}`, `{"added": 1}`, true},
		"another file of the login": {"notes.txt", ``, `bypassPermissions`, false},
	} {
		path := "/made/up/" + tc.file
		for _, answer := range [][]byte{nil, person, []byte("edited")} {
			if got := agentsettings.StandsAgainst(answer, path, []byte(tc.before), []byte(tc.content)); got != tc.want {
				t.Errorf("%s, with the answer %q: %v", name, answer, got)
			}
		}
		if agentsettings.StandsAgainst(agents, path, []byte(tc.before), []byte(tc.content)) {
			t.Errorf("%s stands against agents only", name)
		}
	}
}

// Text inside a string or a list is no setting and no mark of wskit, whatever it
// looks like.
func TestTextInsideAStringStays(t *testing.T) {
	t.Parallel()
	const (
		begin = "# >>> agent-workstation-kit agent-settings >>>\n"
		end   = "# <<< agent-workstation-kit agent-settings <<<\n"
		text  = "approval_policy = \"mine\"\napprovals_reviewer = \"mine\"\ndefault_permissions = \"mine\"\n[ui]\npermission_mode = \"mine\"\n" + begin + "mine\n" + end
	)
	for name, tc := range map[string]struct{ open, close string }{
		"basic string":       {"\"\"\"", "\"\"\""},
		"literal string":     {"'''", "'''"},
		"quotes at the end":  {"\"\"\"", "\"\"\"\"\""},
		"an escaped quote":   {"\"\"\"\\\"\"\"\\\"", "\"\"\""}, // text and escaped quotes before the first line
		"in a list":          {"[\"a\", '''", "''',\n[\"b\"]\n]"},
		"in an inline table": {"{ a = \"#\", b = '''", "''' }"},
	} {
		notes := "notes = " + tc.open + "\n" + text + tc.close + " # the end\n"
		if name == "an escaped quote" {
			notes = "notes = \"\"\"\\\"\"\" \n" + text + "\"\"\"\n"
		}
		for _, file := range []string{codexName, grokName} {
			for _, at := range []string{notes, "[mine]\n" + notes, "[ui]\n" + notes} {
				h := newProgramHome(t, map[string]string{file: at})
				want := notesOf(t, at)
				check := func(when string) {
					t.Helper()
					got := h.read(t, file)
					if !strings.Contains(got, notes) || notesOf(t, got) != want {
						t.Fatalf("%s, %s, %s: the text changed:\n%s", name, file, when, got)
					}
				}
				h.apply(t, agentsettings.LoginPerson, nil)
				h.wantModes(t, personModes())
				check("as a person")
				person := h.read(t, file)
				h.apply(t, agentsettings.LoginAgentsOnly, nil)
				h.wantModes(t, agentModesOver(map[string]string{}))
				check("as agents only")

				h.write(t, file, h.read(t, file)+"[added]\nkey = 1\n")
				h.apply(t, agentsettings.LoginPerson, map[string][]agentsettings.Step{h.path(file): {{Existed: true, Found: []byte(person), Left: digestOf("changed since")}}})
				if got := h.modes(t); got["codex"] != "on-request" && file == codexName || got["grok"] != "ask" && file == grokName {
					t.Errorf("%s, %s: the modes did not go back: %v", name, file, got)
				}
				check("back to a person")
			}
		}
	}
}

// notesOf reads the notes of a file wherever they are.
func notesOf(t *testing.T, content string) string {
	t.Helper()
	root := map[string]any{}
	if err := toml.Unmarshal([]byte(content), &root); err != nil {
		t.Fatalf("%v\n%s", err, content)
	}
	for _, table := range []string{"mine", "ui"} {
		if inner, ok := root[table].(map[string]any); ok && inner["notes"] != nil {
			root = inner
		}
	}
	raw, err := toml.Marshal(map[string]any{"notes": root["notes"]})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A block of wskit from which somebody took its table can hold other settings.
// They stay.
func TestOtherSettingsInTheBlockStay(t *testing.T) {
	t.Parallel()
	h := newProgramHome(t, nil)
	h.apply(t, agentsettings.LoginPerson, nil)
	h.write(t, grokName, strings.Replace(h.read(t, grokName), "[ui]\npermission_mode = \"ask\"", "[mine]\nkey = 1", 1))
	h.apply(t, agentsettings.LoginPerson, nil)
	h.wantModes(t, personModes())
	if got := h.read(t, grokName); !strings.Contains(got, "[mine]\nkey = 1\n") {
		t.Errorf("a setting is gone:\n%s", got)
	}
}

// The undo of agy keeps rules of a type that wskit does not know.
func TestRulesOfAnotherTypeStayInTheUndo(t *testing.T) {
	t.Parallel()
	with := []byte(`{"permissions": {"allow": [` + quoted(agentsettings.AgyOrcaAllowRule) + `]}}`)
	for _, live := range []string{`{"permissions": "mine"}`, `{"permissions": {"allow": {"mine": 1}}}`} {
		if got, err := agentsettings.RestoreKitKeysFromAgyBackup([]byte(live), with); err == nil {
			t.Errorf("%s became %s", live, got)
		}
	}
	got, err := agentsettings.RestoreKitKeysFromAgyBackup([]byte(`{"permissions": {"allow": [{"mine": 1}]}}`), with)
	if err != nil || !strings.Contains(string(got), `"mine": 1`) {
		t.Errorf("a rule of another type is gone: %s, %v", got, err)
	}
}

// A folder that appeared between the plan and the run was not made by wskit. The
// run stops, and nothing says that wskit made it.
func TestAFolderThatAppearsBeforeTheRun(t *testing.T) {
	t.Parallel()
	h := newProgramHome(t, nil)
	folder := h.path(".grok")
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	u := h.unit(t, agentsettings.WithFolders(h.path("folders.toml"), nil, []string{folder}))
	p, err := u.Plan(t.Context(), loginInputs(agentsettings.LoginPerson))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	err = u.Apply(t.Context(), &revertTx{declared: map[string]bool{}}, p)
	if !errors.Is(err, agentsettings.ErrPlanDrifted) || !errors.Is(err, contract.ErrApplyPreflight) || !strings.Contains(err.Error(), folder) {
		t.Errorf("err = %v", err)
	}
}
