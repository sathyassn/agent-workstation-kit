package agentsettings_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

const (
	settingsBegin = "# >>> agent-workstation-kit agent-settings >>>\n"
	settingsEnd   = "# <<< agent-workstation-kit agent-settings <<<\n"
	codexBody     = "approval_policy = \"never\"\ndefault_permissions = \":workspace\"\n"
	grokBody      = "[ui]\npermission_mode = \"auto\"\n"
)

// tomlBodies are the two TOML files, each with what the block holds for agents.
func tomlBodies() map[string]string {
	return map[string]string{codexName: codexBody, grokName: grokBody}
}

// agentModeIn returns the mode for agents that the file holds.
func agentModeIn(name string, root map[string]any) any {
	if name == grokName {
		root, _ = root["ui"].(map[string]any)
		return root["permission_mode"]
	}
	return root["approval_policy"]
}

func decoded(t *testing.T, content string) map[string]any {
	t.Helper()
	root := map[string]any{}
	if _, err := toml.Decode(content, &root); err != nil {
		t.Fatalf("%v\n%s", err, content)
	}
	return root
}

// sameValues fails unless every value of the person is what it was.
func sameValues(t *testing.T, before, after map[string]any) {
	t.Helper()
	for key := range before {
		if key == "ui" || key == "approval_policy" || key == "default_permissions" {
			continue // the settings of wskit
		}
		was, wasErr := toml.Marshal(map[string]any{key: before[key]})
		now, nowErr := toml.Marshal(map[string]any{key: after[key]})
		if wasErr != nil || nowErr != nil || string(was) != string(now) {
			t.Errorf("%s was changed (%v, %v)\n--- before\n%s\n--- after\n%s", key, wasErr, nowErr, was, now)
		}
	}
}

// The text of a mark inside a string is a value of the person. It is no mark, and
// neither are the lines around it settings of wskit.
func TestMarksInAStringAreNoMarks(t *testing.T) {
	t.Parallel()
	inside := settingsBegin + "%BODY%" + settingsEnd
	marks := strings.TrimSpace(settingsBegin) + " and " + strings.TrimSpace(settingsEnd)
	for name, text := range map[string]string{
		"one line":                         "note = \"" + marks + "\"\n",
		"one line in single quotes":        "note = '" + marks + "'\n",
		"several lines":                    "note = \"\"\"\n" + inside + "\"\"\"\n",
		"several lines in single quotes":   "note = '''\n" + inside + "'''\n",
		"after an escaped quote":           "note = \"\"\"\n\\\"\"\" \n" + inside + "\"\"\"\n",
		"a quote before the end":           "note = \"\"\"\n" + inside + "end\"\"\"\"\nlater = '''\n" + inside + "'''\n",
		"a quote sign in a comment":        "# don't \"\"\"\nnote = \"\"\"\n" + inside + "\"\"\"\n",
		"a number sign in a string":        "first = '#'\nnote = \"\"\"#\n" + inside + "\"\"\"\n",
		"only the first mark":              "note = \"\"\"\n" + settingsBegin + "\"\"\"\n",
		"only the second mark":             "note = '''\n" + settingsEnd + "'''\n",
		"with other contents":              "note = \"\"\"\n" + settingsBegin + "made up\n" + settingsEnd + "\"\"\"\n",
		"with a line that looks a table":   "note = \"\"\"\n[ui]\npermission_mode = \"manual\"\napproval_policy = \"untrusted\"\n\"\"\"\n",
		"in a table":                       "[notes]\nnote = \"\"\"\n" + inside + "\"\"\"\n",
		"line ends of another system":      strings.ReplaceAll("note = \"\"\"\n"+inside+"\"\"\"\n", "\n", "\r\n"),
		"an empty string before the note":  "empty = \"\"\nalso = ''\nnote = \"\"\"\n" + inside + "\"\"\"\n",
		"a list with a line like a table":  "list = [\n[\"a\"],\n[\"b\"]\n]\nnote = \"\"\"\n" + inside + "\"\"\"\n",
		"a real block after a note, alike": "note = \"\"\"\n" + inside + "\"\"\"\n" + inside,
	} {
		for file, body := range tomlBodies() {
			t.Run(name+", "+file, func(t *testing.T) {
				t.Parallel()
				start := strings.ReplaceAll(text, "%BODY%", body)
				h := newProgramHome(t, map[string]string{file: start})
				h.apply(t, agentsettings.LoginAgentsOnly, nil)
				after := decoded(t, h.read(t, file))
				sameValues(t, decoded(t, start), after)
				if got, want := agentModeIn(file, after), agentModeIn(file, decoded(t, body)); got != want {
					t.Errorf("the mode is %v, want %v:\n%s", got, want, h.read(t, file))
				}
			})
		}
	}
}

// Next to a string with the same text, the block of wskit is still found and
// changed in its place.
func TestTheBlockIsFoundNextToAString(t *testing.T) {
	t.Parallel()
	const (
		note = "note = \"\"\"\n" + settingsBegin + "made up\n" + settingsEnd + "\"\"\"\n"
		own  = "# mine\n"
	)
	for file, earlier := range map[string]string{
		codexName: strings.Replace(codexBody, "never", "on-request", 1),
		grokName:  strings.Replace(grokBody, "auto", "always-approve", 1),
	} {
		h := newProgramHome(t, map[string]string{file: note + settingsBegin + earlier + settingsEnd + own})
		h.apply(t, agentsettings.LoginAgentsOnly, nil)
		if got, want := h.read(t, file), note+settingsBegin+tomlBodies()[file]+settingsEnd+own; got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
}

// A block can hold lines that wskit did not write, and marks can be missing or
// stand in another order. An apply for agents and the way back to a person then
// keep every line of the person, also a comment.
func TestNoLineOfThePersonIsLost(t *testing.T) {
	t.Parallel()
	const (
		first  = "# my first line\nmodel = \"example\"\n"
		line   = "service = \"made-up-value-1234\" # my note\n"
		remark = "# a remark of the person\n"
	)
	for name, text := range map[string]string{
		"a line in the block":            first + settingsBegin + line + settingsEnd,
		"a line after the settings":      first + settingsBegin + "%BODY%" + line + remark + settingsEnd,
		"a line before the settings":     first + settingsBegin + line + remark + "%BODY%" + settingsEnd,
		"an empty block":                 first + settingsBegin + settingsEnd + line,
		"only the first mark":            settingsBegin + first + line,
		"only the second mark":           first + line + settingsEnd,
		"the wrong order":                settingsEnd + first + line + settingsBegin,
		"two blocks":                     settingsBegin + first + settingsEnd + line + settingsBegin + remark + settingsEnd,
		"the first mark twice":           settingsBegin + first + settingsBegin + line + settingsEnd,
		"the second mark twice":          settingsBegin + first + settingsEnd + line + settingsEnd,
		"the second mark is in a string": first + settingsBegin + "note = \"\"\"\nmade up\n" + settingsEnd + "\"\"\"\n" + line,
	} {
		for file, body := range tomlBodies() {
			t.Run(name+", "+file, func(t *testing.T) {
				t.Parallel()
				start := strings.ReplaceAll(text, "%BODY%", body)
				h := newProgramHome(t, map[string]string{file: start})
				h.apply(t, agentsettings.LoginAgentsOnly, nil)
				keepsLines(t, "for agents", start, h.read(t, file))
				h.backToPerson(t, map[string]string{file: start})
				keepsLines(t, "back to a person", start, h.read(t, file))
			})
		}
	}
}

// backToPerson applies the answer of a person after one for agents. Afterwards no
// step since the answer for agents is left, so the next plan gets none.
func (h programHome) backToPerson(t *testing.T, before map[string]string) {
	t.Helper()
	u := h.unit(t, agentsettings.WithEarlier(h.earlier(t, before)))
	p, err := u.Plan(t.Context(), loginInputs(agentsettings.LoginPerson))
	if err != nil {
		t.Fatal(err)
	}
	tx := &revertTx{declared: map[string]bool{}}
	for _, name := range []string{claudeName, codexName, grokName, agyName} {
		tx.declared[h.path(name)] = true
	}
	if err := u.Apply(t.Context(), tx, p); err != nil {
		t.Fatal(err)
	}
	again, err := h.unit(t).Plan(t.Context(), loginInputs(agentsettings.LoginPerson))
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range again.Changes {
		if ch.Action != contract.ActionNone {
			t.Errorf("the next apply would %s %s", ch.Action, ch.Target)
		}
	}
}

// keepsLines fails unless every line of the person from before is in after, as
// often as it was, and every value is the same.
func keepsLines(t *testing.T, when, before, after string) {
	t.Helper()
	for _, line := range strings.SplitAfter(before, "\n") {
		ofWskit := line == settingsBegin || line == settingsEnd || strings.Contains(codexBody+grokBody, line)
		if !ofWskit && strings.Count(after, line) < strings.Count(before, line) {
			t.Errorf("%s: the line %q is gone:\n%s", when, line, after)
		}
	}
	sameValues(t, decoded(t, before), decoded(t, after))
}

// A string that never ends leaves no safe place. Nothing is changed, and the
// message names the file and never what stands in it.
func TestAStringWithoutAnEndIsRefused(t *testing.T) {
	t.Parallel()
	const madeUp = "made-up-value-1234"
	for _, text := range []string{
		"a = 1\nnote = \"\"\"\n" + madeUp + "\n" + settingsBegin + settingsEnd,
		"note = '''" + madeUp + "\n",
	} {
		for file := range tomlBodies() {
			h := newProgramHome(t, map[string]string{file: text})
			_, err := h.unit(t).Plan(t.Context(), agentsOnly())
			if !errors.Is(err, agentsettings.ErrSettingsUnreadable) || !strings.Contains(err.Error(), h.path(file)) || strings.Contains(err.Error(), madeUp) {
				t.Errorf("%s: %v", file, err)
			}
			if h.read(t, file) != text {
				t.Errorf("%s was changed:\n%s", file, h.read(t, file))
			}
		}
	}
}
