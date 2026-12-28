package agentsettings

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Login says who uses the login that the settings are for. Agent programs run
// commands without a question first only in a login that agents alone use.
type Login string

// The two answers.
const (
	LoginAgentsOnly Login = "agents-only"
	LoginPerson     Login = "person"
)

// ErrLoginFile marks a stored answer that wskit cannot use.
var ErrLoginFile = errors.New("the stored answer to who uses this login cannot be used")

// AllLogins returns the answers. The first one is the default.
func AllLogins() []Login { return []Login{LoginPerson, LoginAgentsOnly} }

// Valid reports whether l is one of the answers.
func (l Login) Valid() bool { return slices.Contains(AllLogins(), l) }

// String returns the value as a person writes it.
func (l Login) String() string { return string(l) }

// ParseLogin reads an answer.
func ParseLogin(value string) (Login, error) {
	l := Login(strings.TrimSpace(value))
	if !l.Valid() {
		return "", fmt.Errorf("%w: %s must be %q or %q, not %q", ErrInvalidConfig, ConfigKeyLogin, LoginAgentsOnly, LoginPerson, value)
	}
	return l, nil
}

const loginFileHead = "# Who uses this login: \"agents-only\" or \"person\".\n" +
	"# wskit wrote this file. To change the answer, do not edit it. Run:\n" +
	"#   wskit agent-settings apply --login-used-by person\n"

// RenderLoginFile is the file that stores the answer.
func RenderLoginFile(l Login) []byte {
	return []byte(loginFileHead + "login_used_by = \"" + l.String() + "\"\n")
}

// ReadLoginFile reads the answer that RenderLoginFile stored.
func ReadLoginFile(data []byte) (Login, error) {
	var stored struct {
		Login string `toml:"login_used_by"`
	}
	meta, err := toml.Decode(string(data), &stored)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrLoginFile, tomlProblem(err))
	}
	if len(meta.Undecoded()) > 0 {
		return "", fmt.Errorf("%w: it holds more than the answer", ErrLoginFile)
	}
	if l := Login(stored.Login); l.Valid() {
		return l, nil
	}
	return "", fmt.Errorf("%w: the answer is neither %q nor %q", ErrLoginFile, LoginAgentsOnly, LoginPerson)
}

// Step is what one finished run of wskit did to one file: what it found, and
// the digest of what it left. Run counts the runs, oldest first. Behind says that
// the run was put back, and that this file stayed, because it had changed.
type Step struct {
	Run     int
	Existed bool
	Found   []byte
	Left    contract.Digest
	Behind  bool
}

// earlierFile is what a settings file held before wskit wrote the settings for a
// login that agents alone use.
type earlierFile struct {
	data []byte
	// left is the digest of what wskit left last. It is empty when somebody
	// changed the file between two runs. Then only the modes can go back.
	left contract.Digest
}

// earlierOf follows the runs since the answer became "agents only". It is nil
// when the last one left no mode for agents, because it already took them back.
// A mode without questions in the file is then the choice of a person. In a file
// that stayed behind when its run was put back, it is not, until a later run
// stored the settings for a person there.
func earlierOf(kind string, steps []Step) *earlierFile {
	var e *earlierFile
	for _, s := range steps {
		if s.Behind {
			if e == nil {
				e = &earlierFile{data: s.Found}
			}
			e.left = ""
			continue
		}
		asPerson, err := renderPerson(kind, FileState{Exists: s.Existed, Data: s.Found}, e)
		switch {
		case err == nil && digestBytes(asPerson) == s.Left:
			e = nil
		case e == nil:
			e = &earlierFile{data: s.Found, left: s.Left}
		case s.Existed && digestBytes(s.Found) == e.left:
			e.left = s.Left
		default:
			e.left = ""
		}
	}
	return e
}

// AppliedLogin returns the answer that the last run stored. login are the steps
// of the file with the answer, and stored is what that file holds now. It is
// empty when no run stored one, or when nothing tells which one it was.
func AppliedLogin(login []Step, stored []byte) Login {
	if len(login) == 0 {
		return ""
	}
	return answerLeft(login, len(login)-1, stored)
}

// answerLeft is the answer that step i left. A step records only the digest, so
// the content comes from the next step or from the file itself.
func answerLeft(login []Step, i int, stored []byte) Login {
	content := stored
	if i+1 < len(login) {
		content = login[i+1].Found
	}
	if digestBytes(content) == login[i].Left {
		if l, err := ReadLoginFile(content); err == nil {
			return l
		}
		return ""
	}
	// Somebody removed or changed the file since. The digest still tells which
	// answer it was.
	for _, l := range AllLogins() {
		if digestBytes(RenderLoginFile(l)) == login[i].Left {
			return l
		}
	}
	return ""
}

// LeftByLastRun reports whether a file holds what the last run left there. steps
// are what the runs did to it.
func LeftByLastRun(steps []Step, data []byte) bool {
	return len(steps) > 0 && digestBytes(data) == steps[len(steps)-1].Left
}

// SinceAgentsOnly returns the steps of each file since the answer became "agents
// only". It is empty unless that is the answer that the last run stored. A file
// that no run changed since then is not in the result. A file that stayed behind is
// in the result whatever the answer is, until a later run stored the settings for
// a person there.
func SinceAgentsOnly(login []Step, stored []byte, files map[string][]Step) map[string][]Step {
	first := len(login)
	for first > 0 && answerLeft(login, first-1, stored) == LoginAgentsOnly {
		first--
	}
	out := map[string][]Step{}
	for path, steps := range files {
		from := 0
		behind := slices.ContainsFunc(steps, func(s Step) bool { return s.Behind })
		for i, s := range steps {
			switch {
			case behind && (s.Behind || answerAt(login, s.Run, stored) != LoginPerson):
			case behind || first == len(login) || s.Run < login[first].Run:
				from = i + 1
			}
		}
		if from < len(steps) {
			out[path] = slices.Clone(steps[from:])
		}
	}
	return out
}

// answerAt is the answer that was stored when a run had finished.
func answerAt(login []Step, run int, stored []byte) Login {
	n := 0
	for n < len(login) && login[n].Run <= run {
		n++
	}
	if n == 0 {
		return ""
	}
	return answerLeft(login, n-1, stored)
}

// renderPerson renders a settings file for a login that a person uses. It stores
// the asking mode where no mode is set, and leaves every other mode as it is.
// earlier is set when wskit wrote the settings for agents before: then they go
// back first.
func renderPerson(kind string, live FileState, earlier *earlierFile) ([]byte, error) {
	base := live.Data
	if earlier != nil && live.Exists {
		var err error
		if earlier.left != "" && digestBytes(live.Data) == earlier.left {
			base = earlier.data
		} else if base, err = putBackModes(kind, live.Data, earlier.data); err != nil {
			return nil, err
		}
	}
	return personSettings(kind, base)
}

// renderAgentsOnly renders a settings file for a login that agents alone use.
// earlier is set when wskit wrote these settings before.
func renderAgentsOnly(kind string, live FileState, cfg Config, earlier *earlierFile) ([]byte, error) {
	if kind == kindAgy && earlier != nil && cfg.AgyMode == agyModeAuto {
		// AC-10: agy drops the stored mode when it writes the file, and stays in auto.
		root, err := parseJSONObject(live.Data)
		if _, stored := root[agyModeKey]; err == nil && !stored && hasAgyAllowRule(root) {
			return live.Data, nil
		}
	}
	return renderTarget(kind, live.Data, cfg)
}

// personSettings adds the asking mode where no mode is set, and the settings
// that both answers share. It returns base itself when nothing is missing.
func personSettings(kind string, base []byte) ([]byte, error) {
	mode, err := readMode(kind, base)
	if err != nil {
		return nil, err
	}
	ask := askingModes()
	switch kind {
	case kindClaude:
		return editJSON(base, func(root map[string]any) {
			if mode.text == "" {
				ensureMap(root, permissionsKey)[claudeModeKey] = ask.ClaudeMode
			}
			setClaudeInstructions(root)
		})
	case kindAgy:
		return editJSON(base, func(root map[string]any) {
			if mode.text == "" {
				root[agyModeKey] = ask.AgyMode
			}
			addAgyAllowRule(root)
		})
	case kindCodex:
		return personCodex(base)
	case kindGrok:
		if mode.text != "" {
			return base, nil
		}
		return checkedTOML(RenderGrokConfig(base, ask))
	default:
		return nil, fmt.Errorf("%w: unknown target kind %q", ErrInvalidConfig, kind)
	}
}

func personCodex(base []byte) ([]byte, error) {
	root, err := decodeSettings(base)
	if err != nil {
		return nil, err
	}
	lines := missingCodexMode(root)
	_, profile := root[codexPermsKey]
	if _, sandbox := codexSetting(root, codexSandboxKey); !profile && !sandbox {
		// Otherwise the person chose what Codex can reach.
		lines = append(lines, fmt.Sprintf("%s = %q", codexPermsKey, codexDefaultPerms))
	}
	if len(lines) == 0 {
		return base, nil
	}
	return checkedTOML(addToBlock(base, strings.Join(lines, "\n")))
}

// putBackModes puts the modes back that wskit wrote for agents, in a file that
// somebody changed since. Everything else stays, and so does a mode that is not
// the one that wskit wrote: somebody chose it later.
func putBackModes(kind string, live, earlier []byte) ([]byte, error) {
	return putBackModesWith(kind, live, earlier, agentsOnlyModes())
}

func putBackModesWith(kind string, live, earlier []byte, kit Config) ([]byte, error) {
	switch kind {
	case kindClaude:
		orig, err := parseJSONObject(earlier)
		if err != nil {
			return nil, fmt.Errorf("parse the earlier claude settings: %w", err)
		}
		return editJSON(live, func(root map[string]any) {
			putBackKey(root, orig, claudeSkipPromptKey, true)
			perms, ok := root[permissionsKey].(map[string]any)
			if !ok {
				return
			}
			origPerms, had := orig[permissionsKey].(map[string]any)
			putBackKey(perms, origPerms, claudeModeKey, kit.ClaudeMode)
			if len(perms) == 0 && !had {
				delete(root, permissionsKey)
			}
		})
	case kindAgy:
		orig, err := parseJSONObject(earlier)
		if err != nil {
			return nil, fmt.Errorf("parse the earlier agy settings: %w", err)
		}
		return editJSON(live, func(root map[string]any) {
			if _, ok := root[agyModeKey]; !ok && kit.AgyMode == agyModeAuto {
				root[agyModeKey] = kit.AgyMode // agy drops the key itself and stays in this mode
			}
			putBackKey(root, orig, agyModeKey, kit.AgyMode)
		})
	case kindCodex:
		return putBackCodex(live, earlier, kit)
	case kindGrok:
		return putBackGrok(live, earlier, kit)
	default:
		return nil, fmt.Errorf("%w: unknown target kind %q", ErrInvalidConfig, kind)
	}
}

func restoreCheckModes(kind string) []Config {
	base := agentsOnlyModes()
	switch kind {
	case kindGrok:
		alt := base
		alt.GrokMode = grokModeAlwaysApprove
		return []Config{base, alt}
	case kindAgy:
		alt := base
		alt.AgyMode = agyModeAcceptEdits
		return []Config{base, alt}
	default:
		return []Config{base}
	}
}

// StandsAgainst reports whether the settings file at path has the mode for agents
// that wskit writes, and the answer is not "agents only". No answer counts as "a
// person". before is the other version of the file: a mode that both have is the
// choice of the person. A file that wskit cannot read counts, because the mode can
// be in it.
func StandsAgainst(answer []byte, path string, before, content []byte) bool {
	if l, err := ReadLoginFile(answer); err == nil && l == LoginAgentsOnly || len(content) == 0 {
		return false
	}
	kind := kindAt(path)
	if kind == "" {
		return false
	}
	now, err := readMode(kind, content)
	if err != nil {
		return true
	}
	for _, kit := range restoreCheckModes(kind) {
		without, err := putBackModesWith(kind, content, before, kit)
		if err != nil {
			return true
		}
		back, err := readMode(kind, without)
		if err != nil || now.text != back.text {
			return true
		}
	}
	return false
}

// NeedsAnswer reports whether a run with this answer set the program whose file is
// at path to its mode for agents.
func NeedsAnswer(answer []byte, path string) bool {
	l, err := ReadLoginFile(answer)
	return err == nil && l == LoginAgentsOnly && kindAt(path) != ""
}

// grokAlwaysApprove reports whether the Grok settings in data set the mode in which
// agents run commands without asking. The mode text of readMode names the key too,
// so the value is read here.
func grokAlwaysApprove(data []byte) bool {
	root, err := decodeSettings(data)
	if err != nil {
		return false
	}
	table, _ := root[grokTable].(map[string]any)
	for _, key := range []string{grokModeKey, grokOldModeKey} {
		if mode, _ := table[key].(string); mode != "" {
			return mode == grokModeAlwaysApprove
		}
	}
	return false
}

// HeldReason explains why saved at path is not restored when no stored
// "agents-only" answer allows it. For Grok's always-approve it names the mode
// and explains why it is held back.
func HeldReason(path string, saved []byte) string {
	if kindAt(path) != kindGrok || len(saved) == 0 {
		return ""
	}
	if grokAlwaysApprove(saved) {
		return `nothing was restored: its saved copy holds Grok permission_mode = "always-approve", which is not restored because no stored "agents-only" answer allows agents to run commands without asking in this login`
	}
	return ""
}

// HeldAnswerReason explains why both a saved "agents-only" answer file and
// Grok's always-approve file are withheld in manual recovery, printing settle
// (for the saved answer) above the two earlier values and noting that the
// person has to choose Grok's mode.
func HeldAnswerReason(settle string, answerSaved []byte, heldPath string, heldSaved []byte) string {
	ans, err := ReadLoginFile(answerSaved)
	if err != nil || ans != LoginAgentsOnly {
		return ""
	}
	if kindAt(heldPath) != kindGrok || len(heldSaved) == 0 {
		return ""
	}
	if !grokAlwaysApprove(heldSaved) {
		return ""
	}
	return fmt.Sprintf(
		"nothing was restored, because live login_used_by is not %q and restoring the saved answer while withholding Grok's mode would leave inconsistent settings. %s\n    Earlier values: login_used_by = %q and %s permission_mode = %q. Grok's mode is not restored automatically and has to be chosen by the person.",
		LoginAgentsOnly, settle, LoginAgentsOnly, heldPath, grokModeAlwaysApprove,
	)
}

// kindAt is the kind of the settings file at path. It is empty for another file.
func kindAt(path string) string {
	for _, t := range DefaultHomes("/").targets() {
		if strings.HasSuffix(path, t.path) {
			return t.kind
		}
	}
	return ""
}

// putBackKey returns key to what orig holds, if it still has the value wrote.
func putBackKey(root, orig map[string]any, key string, wrote any) {
	if root[key] != wrote {
		return
	}
	if before, ok := orig[key]; ok {
		root[key] = before
	} else {
		delete(root, key)
	}
}

func putBackCodex(live, earlier []byte, kit Config) ([]byte, error) {
	now, err := decodeSettings(live)
	if err != nil {
		return nil, err
	}
	orig, err := decodeSettings(earlier)
	if err != nil {
		return nil, err
	}
	out := keepForeignLines(live)
	for _, k := range []struct{ key, wrote string }{{codexApprovalKey, kit.CodexApproval}, {codexPermsKey, codexDefaultPerms}} {
		_, had := orig[k.key]
		_, sandbox := now[codexSandboxKey]
		if now[k.key] != k.wrote || (k.key == codexPermsKey && !had && !sandbox) {
			continue // not what wskit wrote, or a setting that both answers share
		}
		out = dropBlockWith(removeTopLevelKeys(out, k.key))
		if line := topLevelLine(earlier, k.key); line != "" {
			out = insertTopLevel(out, line)
		}
		if after, err := decodeSettings(out); err != nil || !reflect.DeepEqual(after[k.key], orig[k.key]) {
			return nil, fmt.Errorf("%w: %s", errUnusualTOML, k.key)
		}
	}
	return out, nil
}

func putBackGrok(live, earlier []byte, kit Config) ([]byte, error) {
	now, err := decodeSettings(live)
	if err != nil {
		return nil, err
	}
	table, ok := now[grokTable].(map[string]any)
	if !ok || table[grokModeKey] != kit.GrokMode {
		return live, nil
	}
	orig, err := decodeSettings(earlier)
	if err != nil {
		return nil, err
	}
	before, _ := orig[grokTable].(map[string]any)
	header := "[" + grokTable + "]"
	out := dropBlockWith(removeTableKey(live, header, grokModeKey), header)
	if mode, ok := before[grokModeKey].(string); ok {
		out = upsertKeyInTOMLTable(live, header, grokModeKey, fmt.Sprintf("%q", mode))
	}
	after, err := decodeSettings(out)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnusualTOML, err)
	}
	if table, _ := after[grokTable].(map[string]any); table[grokModeKey] != before[grokModeKey] {
		return nil, fmt.Errorf("%w: %s", errUnusualTOML, grokModeKey)
	}
	return out, nil
}

// editJSON applies edit to a JSON file and returns the file itself when nothing
// in it changes.
func editJSON(raw []byte, edit func(map[string]any)) ([]byte, error) {
	root, err := parseJSONObject(raw)
	if err != nil {
		return nil, err
	}
	edit(root)
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("write settings: %w", err)
	}
	out = append(out, '\n')
	if sameJSON(raw, out) {
		return raw, nil
	}
	return out, nil
}

func sameJSON(a, b []byte) bool {
	x, errX := parseJSONObject(a)
	y, errY := parseJSONObject(b)
	return len(a) > 0 && errX == nil && errY == nil && reflect.DeepEqual(x, y)
}

func sameTOML(a, b []byte) bool {
	x, errX := decodeSettings(a)
	y, errY := decodeSettings(b)
	return len(a) > 0 && errX == nil && errY == nil && reflect.DeepEqual(x, y)
}

func decodeSettings(raw []byte) (map[string]any, error) {
	out := map[string]any{}
	if err := toml.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("read TOML settings: %w", tomlProblem(err))
	}
	return out, nil
}

// tomlProblem says where a file is no TOML. The message of the reader is not
// used, because it repeats what stands there.
func tomlProblem(err error) error {
	var at toml.ParseError
	if errors.As(err, &at) {
		return fmt.Errorf("line %d is not valid TOML", at.Position.Line)
	}
	return errors.New("a setting has a form that wskit does not know")
}

// errUnusualTOML marks a file that the edits cannot change. They work on lines,
// so an unusual way to write a setting is beyond them.
var errUnusualTOML = errors.New("wskit cannot edit this file safely, because a setting is written in an unusual way")

// checkedTOML refuses a result that is not TOML any more.
func checkedTOML(out []byte) ([]byte, error) {
	if _, err := decodeSettings(out); err != nil {
		return nil, fmt.Errorf("%w: %w", errUnusualTOML, err)
	}
	return out, nil
}

// keepsOthers refuses an edit of a TOML file that changes a setting which wskit
// does not write.
func keepsOthers(kind string, before, after []byte) error {
	if kind != kindCodex && kind != kindGrok {
		return nil
	}
	others := func(raw []byte) (map[string]any, error) {
		root, err := decodeSettings(raw)
		if err != nil {
			return nil, err
		}
		if kind == kindCodex {
			for _, key := range []string{codexApprovalKey, codexReviewerKey, codexPermsKey} {
				delete(root, key)
			}
		} else if table, ok := root[grokTable].(map[string]any); ok {
			if delete(table, grokModeKey); len(table) == 0 {
				delete(root, grokTable)
			}
		}
		return root, nil
	}
	was, err := others(before)
	if err != nil {
		return err
	}
	is, err := others(after)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(was, is) {
		return errUnusualTOML
	}
	return nil
}
