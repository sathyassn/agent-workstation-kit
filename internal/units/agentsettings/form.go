package agentsettings

import (
	"fmt"
	"strings"
)

// The forms of the settings that wskit reads or writes.
const (
	formGroup  = "a group of settings"
	formList   = "a list"
	formText   = "a text"
	formSwitch = "true or false"
	formPolicy = "a text or a group of settings"
)

type formCheck struct {
	want  string
	place []string
}

// formChecks are the settings of a program that wskit reads or writes, the outer
// ones first.
func formChecks(kind string) []formCheck {
	switch kind {
	case kindClaude:
		return []formCheck{
			{formGroup, []string{permissionsKey}},
			{formText, []string{permissionsKey, claudeModeKey}},
			{formSwitch, []string{claudeSkipPromptKey}},
			{formGroup, []string{claudePluginsKey}},
			{formGroup, []string{claudePluginsKey, claudeAgentsPlugin}},
			{formGroup, []string{claudePluginsKey, claudeAgentsPlugin, "options"}},
		}
	case kindAgy:
		return []formCheck{
			{formGroup, []string{permissionsKey}},
			{formList, []string{permissionsKey, "allow"}},
			{formText, []string{agyModeKey}},
		}
	case kindCodex:
		return []formCheck{
			{formPolicy, []string{codexApprovalKey}},
			{formText, []string{codexReviewerKey}},
			{formText, []string{codexPermsKey}},
			{formText, []string{codexSandboxKey}},
			{formText, []string{"profile"}},
			{formGroup, []string{"profiles"}},
		}
	case kindGrok:
		return []formCheck{
			{formGroup, []string{grokTable}},
			{formText, []string{grokTable, grokModeKey}},
			{formText, []string{grokTable, grokOldModeKey}},
			{formSwitch, []string{grokTable, "yolo"}},
		}
	default:
		return nil
	}
}

func hasForm(value any, want string) bool {
	_, group := value.(map[string]any)
	_, list := value.([]any)
	_, text := value.(string)
	_, onOff := value.(bool)
	switch want {
	case formGroup:
		return group
	case formList:
		return list
	case formText:
		return text
	case formSwitch:
		return onOff
	case formPolicy:
		return text || group
	default:
		return false
	}
}

// otherForm names the first setting that has another form than wskit knows, and
// the form that it should have. Both are empty when all settings are as expected.
func otherForm(kind string, root map[string]any) (place, want string) {
	for _, c := range formChecks(kind) {
		var value any = root
		found := true
		for _, key := range c.place {
			group, _ := value.(map[string]any)
			if value, found = group[key]; !found {
				break
			}
		}
		if found && !hasForm(value, c.want) {
			return strings.Join(c.place, "."), c.want
		}
	}
	return "", ""
}

// leaveAlone says why wskit must not touch the settings of a program: one of them
// has a form that wskit does not know, or a key is there twice, and writing would
// lose what a person put there. It is empty for a file that wskit can edit, and
// for one that it cannot read at all.
func leaveAlone(kind, path string, data []byte) string {
	var root map[string]any
	var err error
	if kind == kindClaude || kind == kindAgy {
		if root, err = readJSONObject(data); err == nil {
			if place := doubleKey(data); place != "" {
				return fmt.Sprintf("%s is twice in %s", place, path)
			}
		}
	} else {
		root, err = decodeSettings(data)
	}
	if err != nil {
		return "" // the plan refuses this file
	}
	place, want := otherForm(kind, root)
	if place == "" {
		return ""
	}
	return fmt.Sprintf("%s in %s is not %s", place, path, want)
}

// NotManaged is what wskit says about a program whose settings it leaves alone.
func NotManaged(kind, file, why string) ProgramMode {
	name := programName(kind)
	return ProgramMode{Program: name, File: file, State: ModeNotManaged, Text: name + ": wskit changed nothing, because " + why +
		". wskit does not know whether " + name + " asks. Repair that and run the command again, or set the mode yourself."}
}

// unknownValue stands for a value in the output that somebody typed into a file.
// It can be anything, so it is never shown.
const unknownValue = "a value that wskit does not know"

// showSetting is a setting as the output shows it. Only the names that wskit
// knows are printed.
func showSetting(key string, value any, known ...string) string {
	for _, name := range known {
		if value == any(name) {
			return fmt.Sprintf("%s = %q", key, name)
		}
	}
	return key + " with " + unknownValue
}
