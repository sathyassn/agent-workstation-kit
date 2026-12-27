package agentsettings

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Moment says when a mode is described: before a change, after it, or in a check
// that changes nothing.
type Moment int

// The moments.
const (
	MomentPreview Moment = iota
	MomentDone
	MomentCheck
)

// ModeState says what wskit does with the mode of a program.
type ModeState string

// The states. Only ModeAsks and ModeStored say that the asking mode is in the
// file now.
const (
	ModeStores      ModeState = "stores"       // the change writes the asking mode
	ModeStored      ModeState = "stored"       // the change wrote it
	ModeAsks        ModeState = "asks"         // it was there already
	ModeNotSet      ModeState = "not-set"      // nothing makes the program ask
	ModeKept        ModeState = "kept"         // another mode, which wskit did not write
	ModePutBack     ModeState = "put-back"     // the mode from before "agents only"
	ModeNoQuestions ModeState = "no-questions" // the mode for agents
	ModeNotManaged  ModeState = "not-managed"  // wskit leaves the program alone and does not know
)

// ProgramMode is what wskit says about the mode of one program.
type ProgramMode struct {
	Program string    `json:"program"`
	File    string    `json:"file"`
	State   ModeState `json:"state"`
	Text    string    `json:"text"`
}

// fileMode is the mode that one settings file holds.
type fileMode struct {
	// text is the setting as it stands in the file. It is empty without one.
	text string
	// asks: with it the program asks the person.
	asks bool
	// silent: with it the program can work without asking first.
	silent bool
	// folder: Codex can change files in the project folder without asking.
	folder bool
	// profile: the mode comes from the profile that the file of Codex selects.
	profile bool
}

func programName(kind string) string {
	switch kind {
	case kindClaude:
		return "Claude Code"
	case kindCodex:
		return "Codex"
	case kindGrok:
		return "Grok"
	default:
		return kind
	}
}

// readMode finds the mode in a settings file.
func readMode(kind string, data []byte) (fileMode, error) {
	switch kind {
	case kindClaude:
		root, err := parseJSONObject(data)
		if err != nil {
			return fileMode{}, err
		}
		perms, _ := root[permissionsKey].(map[string]any)
		mode, _ := perms[claudeModeKey].(string)
		if mode == "" {
			return fileMode{}, nil
		}
		return fileMode{
			text:   showSetting(permissionsKey+"."+claudeModeKey, mode, claudeModeDefault, claudeModeManual, claudeModePlan, "dontAsk", "acceptEdits", "auto", claudeModeBypass),
			asks:   mode == claudeModeDefault || mode == claudeModeManual,
			silent: !slices.Contains([]string{claudeModeDefault, claudeModeManual, claudeModePlan, "dontAsk"}, mode),
		}, nil
	case kindAgy:
		root, err := parseJSONObject(data)
		if err != nil {
			return fileMode{}, err
		}
		mode, set := root[agyModeKey].(string)
		if !set {
			return fileMode{}, nil
		}
		return fileMode{
			text:   showSetting(agyModeKey, mode, agyModeAsk, agyModePlan, agyModeAcceptEdits, agyModeAuto),
			asks:   mode == agyModeAsk,
			silent: mode != agyModeAsk && mode != agyModePlan,
		}, nil
	case kindCodex:
		root, err := decodeSettings(data)
		if err != nil {
			return fileMode{}, err
		}
		return codexMode(root), nil
	case kindGrok:
		root, err := decodeSettings(data)
		if err != nil {
			return fileMode{}, err
		}
		return grokMode(root), nil
	default:
		return fileMode{}, fmt.Errorf("%w: unknown target kind %q", ErrInvalidConfig, kind)
	}
}

// codexSetting returns a setting of Codex as it takes effect: a profile that the
// file selects comes first.
func codexSetting(root map[string]any, key string) (any, bool) {
	if v, ok := codexProfile(root)[key]; ok {
		return v, true
	}
	v, ok := root[key]
	return v, ok
}

// codexProfile is the profile that the file selects. An empty name selects none.
func codexProfile(root map[string]any) map[string]any {
	name, _ := root["profile"].(string)
	if name == "" {
		return nil
	}
	profiles, _ := root["profiles"].(map[string]any)
	profile, _ := profiles[name].(map[string]any)
	return profile
}

func codexReviewerLine() string { return fmt.Sprintf("%s = %q", codexReviewerKey, codexReviewerUser) }

// missingCodexMode returns the lines that make Codex ask the person. It returns
// none when somebody chose a mode, or opened the whole computer for Codex.
func missingCodexMode(root map[string]any) []string {
	ask := fmt.Sprintf("%s = %q", codexApprovalKey, codexApprovalOnRequest)
	reviewer := codexReviewerLine()
	_, hasReviewer := codexSetting(root, codexReviewerKey)
	policy, _ := codexSetting(root, codexApprovalKey)
	switch {
	case codexMode(root).text == "" && !hasReviewer:
		return []string{ask, reviewer}
	case codexMode(root).text == "":
		return []string{ask}
	case policy == codexApprovalOnRequest && !hasReviewer && !codexOpen(root):
		return []string{reviewer}
	default:
		return nil
	}
}

// codexOpen reports whether Codex can reach the whole computer without asking.
func codexOpen(root map[string]any) bool {
	sandbox, _ := codexSetting(root, codexSandboxKey)
	return sandbox == codexSandboxOpen || root[codexPermsKey] == ":"+codexSandboxOpen
}

func codexMode(root map[string]any) fileMode {
	open := codexOpen(root)
	sandbox, hasSandbox := codexSetting(root, codexSandboxKey)
	policy, set := codexSetting(root, codexApprovalKey)
	switch {
	case !set && open && hasSandbox:
		return fileMode{text: showSetting(codexSandboxKey, sandbox, "read-only", "workspace-write", codexSandboxOpen), silent: true}
	case !set && open:
		return fileMode{text: fmt.Sprintf("%s = %q", codexPermsKey, ":"+codexSandboxOpen), silent: true}
	case !set:
		return fileMode{}
	}
	reviewer, hasReviewer := codexSetting(root, codexReviewerKey)
	_, own := policy.(map[string]any)
	m := fileMode{text: codexApprovalKey + " with rules of its own"}
	if !own {
		m.text = showSetting(codexApprovalKey, policy, "untrusted", "on-failure", codexApprovalOnRequest, codexApprovalNever)
	}
	unknown := strings.Contains(m.text, unknownValue)
	if hasReviewer {
		m.text += " and " + showSetting(codexReviewerKey, reviewer, codexReviewerUser, "auto_review")
	}
	_, m.profile = codexProfile(root)[codexApprovalKey]
	m.asks = policy == any(codexApprovalOnRequest) && reviewer == codexReviewerUser && !open
	m.silent = open || unknown || policy == any(codexApprovalNever) || (hasReviewer && reviewer != codexReviewerUser)
	m.folder = m.asks && !hasSandbox && root[codexPermsKey] == codexDefaultPerms
	return m
}

// grokMode also finds the two older settings that Grok still reads.
func grokMode(root map[string]any) fileMode {
	table, _ := root[grokTable].(map[string]any)
	for _, key := range []string{grokModeKey, grokOldModeKey} {
		if mode, _ := table[key].(string); mode != "" {
			return fileMode{
				text:   showSetting(key, mode, grokModeAsk, grokModeDefault, grokModePlan, grokModeAuto, grokModeAlwaysApprove),
				asks:   mode == grokModeAsk || mode == grokModeDefault,
				silent: mode != grokModeAsk && mode != grokModeDefault && mode != grokModePlan,
			}
		}
	}
	if table["yolo"] == true {
		return fileMode{text: "yolo = true", silent: true}
	}
	return fileMode{}
}

// Modes describes the mode of each program for a plan of u.
func (u *Unit) Modes(p contract.Plan, when Moment) ([]ProgramMode, error) {
	b, err := u.lookup(p.ID)
	if err != nil {
		return nil, err
	}
	var out []ProgramMode
	for _, pf := range b.files {
		if !pf.target.isProgram() {
			continue
		}
		if pf.leave != "" {
			out = append(out, NotManaged(pf.target.kind, pf.target.path, pf.leave))
			continue
		}
		before, err := readMode(pf.target.kind, pf.before.Data)
		if err != nil {
			return nil, err
		}
		after, err := readMode(pf.target.kind, pf.after)
		if err != nil {
			return nil, err
		}
		for _, m := range []*fileMode{&before, &after} {
			if strings.Contains(m.text, unknownValue) {
				m.text += " in " + pf.target.path
			}
		}
		name := programName(pf.target.kind)
		state, text := describeMode(name, pf.target.path, b.cfg.Login, before, after, u.before(pf.target) != nil, when)
		out = append(out, ProgramMode{Program: name, File: pf.target.path, State: state, Text: name + ": " + text})
	}
	return out, nil
}

func describeMode(name, file string, login Login, before, after fileMode, back bool, when Moment) (ModeState, string) {
	same := before.text == after.text
	if login == LoginAgentsOnly {
		switch {
		case after.profile && strings.Contains(after.text, unknownValue):
			return ModeKept, "wskit cannot tell whether it asks, because the profile that its file selects sets " + after.text + ". wskit leaves the profile."
		case after.profile && !after.silent:
			// The profile comes before what wskit writes, and wskit leaves it.
			return ModeKept, "asks before some commands, because the profile that its file selects sets " + after.text + ". wskit leaves the profile."
		case when == MomentCheck && !same:
			return ModeNotSet, "the mode for agents is not set. `wskit agent-settings apply` stores " + after.text + "."
		case when == MomentPreview && !same:
			return ModeNoQuestions, "wskit stores the mode for agents, " + after.text + ". With it, " + name + " runs commands without a question first."
		case after.text == "": // agy drops the mode and stays in auto
			return ModeNoQuestions, "runs commands without a question first. That is how it starts without a stored mode."
		default:
			return ModeNoQuestions, "runs commands without a question first, " + after.text + "."
		}
	}
	switch {
	case same && after.asks:
		return ModeAsks, "the asking mode is set, " + after.text + "." + notes(name, after)
	case same:
		return ModeKept, "wskit leaves " + after.text + ", because wskit did not write it." + notes(name, after)
	case when == MomentCheck && back && before.silent:
		return ModeNoQuestions, "the mode for agents that wskit wrote is still active in " + file + ", " + before.text + ". `wskit agent-settings apply --apply` takes it back."
	case when == MomentCheck:
		return ModeNotSet, "the asking mode is not set. " + name + " can work without asking you first. `wskit agent-settings apply` stores " + after.text + "."
	case back && (before.text != "" || !after.asks):
		if when == MomentDone {
			return ModePutBack, "the mode is " + after.text + " now." + notes(name, after)
		}
		return ModePutBack, "the mode changes to " + after.text + "." + notes(name, after)
	case when == MomentDone:
		return ModeStored, "the asking mode is stored, " + after.text + "." + notes(name, after)
	default:
		return ModeStores, "wskit stores the asking mode, " + after.text + "." + notes(name, after)
	}
}

// notes says what a person should know about a mode that stays or is written.
func notes(name string, m fileMode) string {
	var b strings.Builder
	if m.silent {
		b.WriteString(" With it, " + name + " can work without asking you first.")
	}
	if m.folder {
		b.WriteString(" Codex changes files in the project folder without asking, and asks you before it uses the network or other folders. " +
			"To be asked before it changes a file too, start it with `codex --sandbox read-only`.")
	}
	return b.String()
}
