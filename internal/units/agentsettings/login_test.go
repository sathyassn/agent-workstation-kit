package agentsettings_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func loginInputs(l agentsettings.Login) contract.Inputs {
	return contract.Inputs{Config: map[contract.ConfigKey]string{agentsettings.ConfigKeyLogin: l.String()}}
}

func agentsOnly() contract.Inputs { return loginInputs(agentsettings.LoginAgentsOnly) }

func digestOf(text string) contract.Digest {
	sum := sha256.Sum256([]byte(text))
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// The four settings files, below the home folder.
const (
	claudeName = ".claude/settings.json"
	codexName  = ".codex/config.toml"
	grokName   = ".grok/config.toml"
	agyName    = ".gemini/antigravity-cli/settings.json"
)

// programHome is an account with the settings folders of the four programs.
type programHome struct{ dir string }

func newProgramHome(t *testing.T, files map[string]string) programHome {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := programHome{dir: dir}
	for _, name := range []string{claudeName, codexName, grokName, agyName} {
		if err := os.MkdirAll(filepath.Dir(h.path(name)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		h.write(t, name, content)
	}
	return h
}

func (h programHome) path(name string) string { return filepath.Join(h.dir, name) }

func (h programHome) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(h.path(name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h programHome) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(h.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return "(absent)"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (h programHome) unit(t *testing.T, options ...agentsettings.Option) *agentsettings.Unit {
	t.Helper()
	osHost, err := agentsettings.NewOSHost(agentsettings.WithHomes(agentsettings.DefaultHomes(h.dir)))
	if err != nil {
		t.Fatal(err)
	}
	return agentsettings.New(&fakeHost{OSHost: osHost, username: "agent-01", uid: os.Getuid(), gid: os.Getgid()}, options...)
}

// mode is what wskit says about one program in the login of a person.
func (h programHome) mode(t *testing.T, program string, when agentsettings.Moment) agentsettings.ProgramMode {
	t.Helper()
	u := h.unit(t)
	p, err := u.Plan(t.Context(), loginInputs(agentsettings.LoginPerson))
	if err != nil {
		t.Fatal(err)
	}
	modes, err := u.Modes(p, when)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range modes {
		if m.Program == program {
			return m
		}
	}
	t.Fatalf("nothing is said about %s: %+v", program, modes)
	return agentsettings.ProgramMode{}
}

// apply plans and applies one answer without the engine, and checks the result.
func (h programHome) apply(t *testing.T, l agentsettings.Login, earlier map[string][]agentsettings.Step) contract.Plan {
	t.Helper()
	u := h.unit(t, agentsettings.WithEarlier(earlier))
	p, err := u.Plan(t.Context(), loginInputs(l))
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
	if res, err := u.Verify(t.Context(), p); err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("verify = %+v, %v", res, err)
	}
	again, err := u.Plan(t.Context(), loginInputs(l))
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range again.Changes {
		if ch.Action != contract.ActionNone {
			t.Errorf("a second apply would %s %s", ch.Action, ch.Target)
		}
	}
	return p
}

// earlier is what SinceAgentsOnly returns when one run wrote every file.
func (h programHome) earlier(t *testing.T, before map[string]string) map[string][]agentsettings.Step {
	t.Helper()
	out := map[string][]agentsettings.Step{}
	for _, name := range []string{claudeName, codexName, grokName, agyName} {
		found, existed := before[name]
		out[h.path(name)] = []agentsettings.Step{{Run: 1, Existed: existed, Found: []byte(found), Left: digestOf(h.read(t, name))}}
	}
	return out
}

// modes reads the setting of each program that decides whether it asks. A
// missing one is empty.
func (h programHome) modes(t *testing.T) map[string]any {
	t.Helper()
	out := map[string]any{}
	read := func(name string, unmarshal func([]byte, any) error) map[string]any {
		root := map[string]any{}
		if text := h.read(t, name); text != "(absent)" {
			if err := unmarshal([]byte(text), &root); err != nil {
				t.Fatalf("%s: %v\n%s", name, err, text)
			}
		}
		return root
	}
	claude := read(claudeName, json.Unmarshal)
	if perms, ok := claude["permissions"].(map[string]any); ok {
		out["claude"] = perms["defaultMode"]
	}
	out["claude-skip"] = claude["skipDangerousModePermissionPrompt"]
	codex := read(codexName, toml.Unmarshal)
	out["codex"], out["codex-reviewer"] = codex["approval_policy"], codex["approvals_reviewer"]
	if ui, ok := read(grokName, toml.Unmarshal)["ui"].(map[string]any); ok {
		out["grok"] = ui["permission_mode"]
	}
	out["agy"] = read(agyName, json.Unmarshal)["agentMode"]
	for name, mode := range out {
		if mode == nil {
			delete(out, name)
		}
	}
	return out
}

func (h programHome) wantModes(t *testing.T, want map[string]any) {
	t.Helper()
	got := h.modes(t)
	same := len(got) == len(want)
	for name, mode := range want {
		same = same && got[name] == mode
	}
	if !same {
		t.Errorf("modes = %v, want %v", got, want)
	}
}

func agentModes() map[string]any {
	return map[string]any{"claude": "bypassPermissions", "claude-skip": true, "codex": "never", "grok": "auto", "agy": "auto"}
}

// personModes are the modes in which the programs ask the person.
func personModes() map[string]any {
	return map[string]any{"claude": "default", "codex": "on-request", "codex-reviewer": "user", "grok": "ask", "agy": ""}
}

// shared fails unless the settings that both answers share are there.
func (h programHome) wantShared(t *testing.T) {
	t.Helper()
	for name, want := range map[string]string{
		claudeName: agentsettings.ClaudeInstructionFilesValue,
		codexName:  `default_permissions = ":workspace"`,
		agyName:    agentsettings.AgyOrcaAllowRule,
	} {
		if got := h.read(t, name); !strings.Contains(got, want) {
			t.Errorf("%s does not hold %s:\n%s", name, want, got)
		}
	}
}

// chosen are files in which a person chose every mode.
func chosen() map[string]string {
	return map[string]string{
		claudeName: "{\n  \"theme\": \"dark\",\n  \"permissions\": {\"defaultMode\": \"plan\", \"allow\": [\"Bash(ls)\"]}\n}\n",
		codexName:  "model = \"example\"\napproval_policy = \"on-request\" # my choice\napprovals_reviewer = \"auto_review\"\n\n[projects.\"/work/acme\"]\ntrust_level = \"trusted\"\n",
		grokName:   "[ui]\ntheme = \"dark\"\npermission_mode = \"ask\"\n",
		agyName:    "{\n  \"agentMode\": \"plan\"\n}\n",
	}
}

func chosenModes() map[string]any {
	return map[string]any{"claude": "plan", "codex": "on-request", "codex-reviewer": "auto_review", "grok": "ask", "agy": "plan"}
}

// Without a mode, every program gets the one in which it asks. Other settings
// of the file stay.
func TestPersonGetsTheAskingModes(t *testing.T) {
	t.Parallel()
	for _, files := range []map[string]string{nil, {
		claudeName: `{"model": "mine", "permissions": {"allow": ["mine"]}}`,
		codexName:  "model = \"mine\"\n[mine]\nkey = 1\n",
		grokName:   "[ui]\ntheme = \"mine\"\nyolo = false\n",
		agyName:    `{"mine": 1}`,
	}} {
		h := newProgramHome(t, files)
		h.apply(t, agentsettings.LoginPerson, nil)
		h.wantModes(t, personModes())
		h.wantShared(t)
		for name := range files {
			if got := h.read(t, name); !strings.Contains(got, "mine") {
				t.Errorf("%s lost a setting:\n%s", name, got)
			}
		}
	}
}

// A program wrote its file again. When the mode is gone, a check says that it is
// not set, and never that the program asks. The next apply stores it again and
// keeps what the program wrote. A mode that somebody chose meanwhile stays.
func TestAProgramWroteItsFileAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ file, dropped, chosen string }{
		"Claude Code": {claudeName, `{"added": 1, "permissions": {"allow": ["added"]}}`, `{"added": 1, "permissions": {"defaultMode": "auto"}}`},
		"Codex":       {codexName, "added = 1\n", "added = 1\napproval_policy = \"never\"\n"},
		"Grok":        {grokName, "[ui]\nadded = 1\n", "[ui]\nadded = 1\npermission_mode = \"always-approve\"\n"},
		"agy":         {agyName, `{"added": 1}`, `{"added": 1, "agentMode": "accept-edits"}`},
	} {
		h := newProgramHome(t, nil)
		h.apply(t, agentsettings.LoginPerson, nil)
		if m := h.mode(t, name, agentsettings.MomentCheck); m.State != agentsettings.ModeAsks {
			t.Fatalf("%s after the apply = %+v", name, m)
		}
		h.write(t, tc.file, tc.dropped)
		m := h.mode(t, name, agentsettings.MomentCheck)
		if m.State != agentsettings.ModeNotSet || !strings.Contains(m.Text, "is not set") || !strings.Contains(m.Text, "without asking you first") {
			t.Errorf("%s without its mode = %+v", name, m)
		}
		h.apply(t, agentsettings.LoginPerson, nil)
		h.wantModes(t, personModes())
		if got := h.read(t, tc.file); !strings.Contains(got, "added") {
			t.Errorf("%s lost what the program wrote:\n%s", name, got)
		}

		h.write(t, tc.file, tc.chosen)
		before := h.modes(t)
		h.apply(t, agentsettings.LoginPerson, nil)
		h.wantModes(t, before)
		m = h.mode(t, name, agentsettings.MomentCheck)
		if m.State != agentsettings.ModeKept || !strings.Contains(m.Text, "wskit did not write it") || !strings.Contains(m.Text, "without asking you first") {
			t.Errorf("%s with another mode = %+v", name, m)
		}
	}
}

// What a person can have set for Codex and Grok in another place, or in an older
// form, is a choice too.
func TestAChoiceInAnotherForm(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		program, file, content string
		state                  agentsettings.ModeState
		silent                 bool
	}{
		{"Grok", grokName, "[ui]\nyolo = true\n", agentsettings.ModeKept, true},
		{"Grok", grokName, "[ui]\napproval_mode = \"always-approve\"\n", agentsettings.ModeKept, true},
		{"Grok", grokName, "[ui]\napproval_mode = \"ask\"\n", agentsettings.ModeAsks, false},
		{"Codex", codexName, "profile = \"mine\"\nsandbox_mode = \"read-only\"\n[profiles.mine]\napproval_policy = \"never\"\n", agentsettings.ModeKept, true},
		{"Codex", codexName, "sandbox_mode = \"danger-full-access\"\n", agentsettings.ModeKept, true},
		{"Codex", codexName, "default_permissions = \":danger-full-access\"\n", agentsettings.ModeKept, true},
		{"Codex", codexName, "approval_policy = \"on-request\"\napprovals_reviewer = \"auto_review\"\nsandbox_mode = \"read-only\"\n", agentsettings.ModeKept, true},
		{"Codex", codexName, "default_permissions = \"mine\"\n[approval_policy.granular]\nrules = true\n", agentsettings.ModeKept, false},
		{"Claude Code", claudeName, `{"permissions": {"defaultMode": "manual"}}`, agentsettings.ModeAsks, false},
	} {
		h := newProgramHome(t, map[string]string{tc.file: tc.content})
		m := h.mode(t, tc.program, agentsettings.MomentPreview)
		if m.State != tc.state || strings.Contains(m.Text, "without asking you first") != tc.silent {
			t.Errorf("%s with %q = %+v", tc.program, tc.content, m)
		}
		h.apply(t, agentsettings.LoginPerson, nil)
		if got := h.read(t, tc.file); tc.file != claudeName && got != tc.content {
			t.Errorf("%s: the choice %q became\n%s", tc.program, tc.content, got)
		}
	}
}

// Codex asks somebody only about some things. The text says so, and it says it
// only when it is true.
func TestWhatIsSaidAboutCodex(t *testing.T) {
	t.Parallel()
	for content, wants := range map[string]bool{
		"":                                     true,
		"approval_policy = \"on-request\"\n":   true, // the reviewer is missing
		"sandbox_mode = \"read-only\"\n":       false,
		"sandbox_mode = \"workspace-write\"\n": false,
	} {
		h := newProgramHome(t, map[string]string{codexName: content})
		m := h.mode(t, "Codex", agentsettings.MomentPreview)
		if m.State != agentsettings.ModeStores || !strings.Contains(m.Text, `approvals_reviewer = "user"`) {
			t.Errorf("Codex with %q = %+v", content, m)
		}
		if got := strings.Contains(m.Text, "changes files in the project folder without asking") && strings.Contains(m.Text, "codex --sandbox read-only"); got != wants {
			t.Errorf("Codex with %q: said %v, want %v: %s", content, got, wants, m.Text)
		}
	}
}

func TestPersonKeepsTheChosenModes(t *testing.T) {
	t.Parallel()
	own := agentModes() // a person can switch the questions off
	files := map[string]string{
		claudeName: `{"permissions": {"defaultMode": "bypassPermissions"}, "skipDangerousModePermissionPrompt": true}`,
		codexName:  "approval_policy = \"never\"\nsandbox_mode = \"read-only\"\n",
		grokName:   "[ui]\npermission_mode = \"auto\"\n",
		agyName:    `{"agentMode": "auto", "count": 12345678901234567890}`,
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  map[string]any
	}{"questions": {chosen(), chosenModes()}, "no questions": {files, own}} {
		h := newProgramHome(t, tc.files)
		h.apply(t, agentsettings.LoginPerson, nil)
		h.wantModes(t, tc.want)
		if got := h.read(t, grokName); got != tc.files[grokName] {
			t.Errorf("%s: the grok file changed:\n%s", name, got)
		}
		if name == "questions" {
			h.wantShared(t)
			continue
		}
		if got := h.read(t, codexName); got != files[codexName] {
			t.Errorf("a person who chose a sandbox gets no profile:\n%s", got)
		}
		if got := h.read(t, agyName); !strings.Contains(got, "12345678901234567890") {
			t.Errorf("a large number changed:\n%s", got)
		}
	}
}

func TestAgentsOnlyGetsThePresentSettings(t *testing.T) {
	t.Parallel()
	for _, files := range []map[string]string{nil, chosen()} {
		h := newProgramHome(t, files)
		h.apply(t, agentsettings.LoginAgentsOnly, nil)
		h.wantModes(t, agentModesOver(files))
		h.wantShared(t)
	}
}

// agentModesOver are agentModes in files that had other settings. Who answers
// Codex stays as the person set it: with these modes Codex has no question.
func agentModesOver(files map[string]string) map[string]any {
	want := agentModes()
	if strings.Contains(files[codexName], "auto_review") {
		want["codex-reviewer"] = "auto_review"
	}
	return want
}

// The files are as wskit left them, so all of them go back, and then get the
// settings that both answers share.
func TestFromAgentsOnlyToPerson(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		files map[string]string
		want  map[string]any
	}{{nil, personModes()}, {chosen(), chosenModes()}} {
		h := newProgramHome(t, tc.files)
		h.apply(t, agentsettings.LoginAgentsOnly, nil)
		h.apply(t, agentsettings.LoginPerson, h.earlier(t, tc.files))
		h.wantModes(t, tc.want)
		h.wantShared(t)
		if got := h.read(t, grokName); tc.files != nil && got != tc.files[grokName] {
			t.Errorf("grok = %q, want %q", got, tc.files[grokName])
		}
		h.apply(t, agentsettings.LoginAgentsOnly, nil)
		h.wantModes(t, agentModesOver(tc.files))
	}
}

// The programs wrote into their files since. Only the modes go back, and what
// the programs wrote stays.
func TestFromAgentsOnlyToPersonAfterTheProgramsWrote(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		files map[string]string
		want  map[string]any
	}{{nil, personModes()}, {chosen(), chosenModes()}} {
		h := newProgramHome(t, tc.files)
		h.apply(t, agentsettings.LoginAgentsOnly, nil)
		earlier := h.earlier(t, tc.files)
		h.write(t, claudeName, strings.Replace(h.read(t, claudeName), "{\n", "{\n  \"model\": \"added\",\n", 1))
		h.write(t, codexName, strings.Replace(h.read(t, codexName), "default_permissions = \":workspace\"\n", "default_permissions = \":workspace\"\npersonality = \"added\"\n", 1)+"\n[added]\nkey = 1\n")
		h.write(t, grokName, strings.Replace(h.read(t, grokName), "[ui]\n", "[ui]\ncompact = true\n", 1)+"\n[added]\nkey = 1\n")
		h.write(t, agyName, `{"lastOpened": 1, "permissions": {"allow": ["added", `+quoted(agentsettings.AgyOrcaAllowRule)+`]}}`) // agy drops the mode
		h.apply(t, agentsettings.LoginPerson, earlier)
		h.wantModes(t, tc.want)
		h.wantShared(t)
		for name, wants := range map[string][]string{
			claudeName: {`"model": "added"`}, codexName: {`personality = "added"`, "[added]"},
			grokName: {"compact = true", "[added]"}, agyName: {`"lastOpened": 1`, `"added"`},
		} {
			for _, want := range wants {
				if got := h.read(t, name); !strings.Contains(got, want) {
					t.Errorf("%s lost %s:\n%s", name, want, got)
				}
			}
		}
	}
}

// Somebody chose another mode after wskit had written its own. It stays.
func TestFromAgentsOnlyToPersonKeepsALaterChoice(t *testing.T) {
	t.Parallel()
	h := newProgramHome(t, nil)
	h.apply(t, agentsettings.LoginAgentsOnly, nil)
	earlier := h.earlier(t, nil)
	h.write(t, claudeName, strings.Replace(h.read(t, claudeName), "bypassPermissions", "acceptEdits", 1))
	h.write(t, codexName, strings.Replace(h.read(t, codexName), `"never"`, `"untrusted"`, 1))
	h.write(t, grokName, strings.Replace(h.read(t, grokName), `"auto"`, `"always-approve"`, 1))
	h.write(t, agyName, strings.Replace(h.read(t, agyName), `"auto"`, `"accept-edits"`, 1))
	h.apply(t, agentsettings.LoginPerson, earlier)
	h.wantModes(t, map[string]any{"claude": "acceptEdits", "codex": "untrusted", "grok": "always-approve", "agy": "accept-edits"})
}

// Codex writes a new setting after the last top-level key. That is in the block
// of wskit, and the next apply must keep it.
func TestCodexKeepsASettingInTheBlock(t *testing.T) {
	t.Parallel()
	h := newProgramHome(t, nil)
	h.apply(t, agentsettings.LoginPerson, nil)
	h.write(t, codexName, strings.Replace(h.read(t, codexName), "default_permissions", "model = \"added\"\ndefault_permissions", 1))
	h.apply(t, agentsettings.LoginAgentsOnly, nil)
	h.wantModes(t, agentModes())
	if got := h.read(t, codexName); !strings.Contains(got, `model = "added"`) {
		t.Errorf("the setting of codex is gone:\n%s", got)
	}
}

// A file that wskit cannot edit is refused before anything changes.
func TestAFileThatCannotBeEdited(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		claudeName: "{ not JSON", codexName: "not TOML", grokName: "ui.permission_mode = \"ask\"\n", agyName: `{} {}`,
	} {
		h := newProgramHome(t, map[string]string{name: content})
		_, err := h.unit(t).Plan(t.Context(), agentsOnly())
		if !errors.Is(err, agentsettings.ErrSettingsUnreadable) || !strings.Contains(err.Error(), h.path(name)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An undo removes a folder that wskit made only while it is empty and private.
func TestFoldersThatWskitMade(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	missing, err := agentsettings.MissingFolders(path("outer/inner"))
	if err != nil || len(missing) != 2 || missing[0] != path("outer") || missing[1] != path("outer/inner") {
		t.Fatalf("MissingFolders = %v, %v", missing, err)
	}
	for _, name := range []string{"outer/inner", "used", "opened"} {
		if err := os.MkdirAll(path(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path("used/file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path("opened"), 0o755); err != nil { //nolint:gosec // the change of a person
		t.Fatal(err)
	}
	if err := os.Symlink(path("used"), path("link")); err != nil {
		t.Fatal(err)
	}
	removed, kept := agentsettings.RemoveFolders([]string{path("outer"), path("outer/inner"), path("used"), path("opened"), path("link"), path("gone")})
	if len(removed) != 2 || removed[0] != path("outer/inner") || removed[1] != path("outer") {
		t.Errorf("removed = %v", removed)
	}
	if len(kept) != 3 {
		t.Errorf("kept = %+v", kept)
	}
	for _, name := range []string{"used/file", "opened", "link"} {
		if _, err := os.Lstat(path(name)); err != nil {
			t.Errorf("%s is gone: %v", name, err)
		}
	}

	data, err := agentsettings.RenderFolderFile(missing)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := agentsettings.ReadFolderFile(data); err != nil || !slices.Equal(got, missing) {
		t.Errorf("the stored list reads as %v, %v", got, err)
	}
	for _, text := range []string{"no TOML", "other = 1\n", "folders = [\"relative\"]\n", "folders = [\"/a/../b\"]\n"} {
		if _, err := agentsettings.ReadFolderFile([]byte(text)); !errors.Is(err, agentsettings.ErrFolderFile) {
			t.Errorf("ReadFolderFile(%q) = %v", text, err)
		}
	}
}

// agy calls its asking mode default and stores it as an empty value. Only a
// missing value means auto.
func TestEffectiveModeOfAgy(t *testing.T) {
	t.Parallel()
	for content, want := range map[string]string{`{"agentMode": ""}`: "default", `{}`: "auto", `{"agentMode": "plan"}`: "plan"} {
		h := newProgramHome(t, map[string]string{agyName: content})
		host, err := agentsettings.NewOSHost()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := host.EffectiveAgyMode(t.Context(), filepath.Dir(h.path(agyName))); err != nil || got != want {
			t.Errorf("agy with %s runs in %q, %v, want %q", content, got, err, want)
		}
	}
}

func TestLoginConfig(t *testing.T) {
	t.Parallel()
	for _, raw := range []map[contract.ConfigKey]string{nil, loginInputs(agentsettings.LoginPerson).Config} {
		cfg, nonDefaults, err := agentsettings.ParseConfig(raw)
		want := agentsettings.Config{Login: agentsettings.LoginPerson, ClaudeMode: "default", CodexApproval: "on-request", GrokMode: "ask"}
		if err != nil || cfg != want || len(nonDefaults) > 0 {
			t.Errorf("ParseConfig(%v) = %+v, %v, %v", raw, cfg, nonDefaults, err)
		}
	}
	for _, raw := range []map[contract.ConfigKey]string{
		{agentsettings.ConfigKeyLogin: "both"},
		{agentsettings.ConfigKeyLogin: ""},
		{agentsettings.ConfigKeyClaudeMode: "plan"}, // a mode needs agents-only
	} {
		if _, _, err := agentsettings.ParseConfig(raw); !errors.Is(err, agentsettings.ErrInvalidConfig) {
			t.Errorf("ParseConfig(%v) = %v", raw, err)
		}
	}
	for _, l := range agentsettings.AllLogins() {
		if got, err := agentsettings.ReadLoginFile(agentsettings.RenderLoginFile(l)); err != nil || got != l {
			t.Errorf("the stored answer %s reads as %q, %v", l, got, err)
		}
	}
	for _, text := range []string{"", "login_used_by = \"both\"\n", "login_used_by = \"person\"\nother = 1\n", "no TOML"} {
		if _, err := agentsettings.ReadLoginFile([]byte(text)); !errors.Is(err, agentsettings.ErrLoginFile) {
			t.Errorf("ReadLoginFile(%q) = %v", text, err)
		}
	}
}

func TestSinceAgentsOnly(t *testing.T) {
	t.Parallel()
	agents, person := string(agentsettings.RenderLoginFile(agentsettings.LoginAgentsOnly)), string(agentsettings.RenderLoginFile(agentsettings.LoginPerson))
	step := func(run int, found, left string) agentsettings.Step {
		return agentsettings.Step{Run: run, Existed: found != "", Found: []byte(found), Left: digestOf(left)}
	}
	login := []agentsettings.Step{step(1, "", person), step(3, person, agents)}
	files := map[string][]agentsettings.Step{
		"/clean":   {step(1, "a", "b"), step(3, "b", "c"), step(4, "c", "d")},
		"/changed": {step(3, "b", "c"), step(5, "somebody", "d")},
		"/before":  {step(1, "a", "b")},
	}
	got := agentsettings.SinceAgentsOnly(login, []byte(agents), files)
	if len(got) != 2 || len(got["/clean"]) != 2 || got["/clean"][0].Run != 3 || len(got["/changed"]) != 2 {
		t.Errorf("SinceAgentsOnly = %+v", got)
	}
	if l := agentsettings.AppliedLogin(login, []byte(agents)); l != agentsettings.LoginAgentsOnly {
		t.Errorf("AppliedLogin = %q", l)
	}
	if got := agentsettings.SinceAgentsOnly(login[:1], []byte(person), files); len(got) > 0 {
		t.Errorf("after the answer person = %+v", got)
	}
	for _, stored := range []string{"", person, "edited"} { // removed or changed by hand
		if l := agentsettings.AppliedLogin(login, []byte(stored)); l != agentsettings.LoginAgentsOnly {
			t.Errorf("AppliedLogin with %q in the file = %q", stored, l)
		}
		if got := agentsettings.SinceAgentsOnly(login, []byte(stored), files); len(got) != 2 {
			t.Errorf("SinceAgentsOnly with %q in the file = %+v", stored, got)
		}
		if agentsettings.LeftByLastRun(login, []byte(stored)) {
			t.Errorf("LeftByLastRun with %q", stored)
		}
	}
	if !agentsettings.LeftByLastRun(login, []byte(agents)) || agentsettings.LeftByLastRun(nil, []byte(agents)) {
		t.Error("LeftByLastRun is wrong about the answer that the last run left, or about one that no run left")
	}
	unknown := []agentsettings.Step{step(1, "", "text of another version")}
	if l := agentsettings.AppliedLogin(unknown, nil); l != "" {
		t.Errorf("AppliedLogin of an unknown text = %q", l)
	}
}

func quoted(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}
