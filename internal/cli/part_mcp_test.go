package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/mcp"
)

const (
	mcpRecord      = ".local/state/agent-workstation-kit/" + mcp.RecordFilename
	claudeServers  = ".claude.json"
	claudeSettings = ".claude/settings.json"
	codexServers   = ".codex/config.toml"
	grokServers    = ".grok/config.toml"
	agyFolder      = ".gemini/config"
	agyServers     = agyFolder + "/mcp_config.json"

	mcpOptions = "[mcp]\nservers = [\"github\", \"context7\"]\n"
)

var (
	applyMCP  = []string{"mcp", "apply", "--apply"}
	addMCP    = []string{"mcp", "add", "context7", "--apply"}
	revertMCP = []string{"mcp", "revert"}
)

// mcpFiles are the settings of four programs as they are before the part, with a
// server and a token of a person.
func mcpFiles() map[string]string {
	return map[string]string{
		claudeServers:  "{\n  \"numStartups\": 7,\n  \"oauthAccount\": {\n    \"id\": \"TOKEN\"\n  },\n  \"mcpServers\": {\n    \"mine\": {\n      \"command\": \"mine\",\n      \"env\": {\n        \"KEY\": \"TOKEN\"\n      }\n    }\n  }\n}",
		claudeSettings: "{\n  \"model\": \"x\"\n}\n",
		codexServers:   "model = \"x\" # mine\nnote = \"\"\"\n[not a table # and no comment\n\"\"\"\n\n[mcp_servers.mine]\ncommand = \"mine\"\nargs = [\"a#b\", \"x[y\"]\nenv = { KEY = \"TOKEN\" }\n",
		grokServers:    "[ui]\ntheme = \"dark\"",
		agyServers:     "(absent)",
		mcpRecord:      "(absent)",
	}
}

// newMCPHome is an account in which four agent programs are set up.
func newMCPHome(t *testing.T) *recoveryHome {
	t.Helper()
	h := newRecoveryHome(t)
	for _, dir := range []string{".claude", ".codex", ".grok", ".gemini/antigravity-cli"} {
		if err := os.MkdirAll(h.path(dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range mcpFiles() {
		if text != "(absent)" {
			h.write(t, name, text)
		}
	}
	h.write(t, optionsFile, mcpOptions)
	// agent-settings starts gsettings also where there is none, and then its apply
	// fails. Until that is repaired, these homes have a made-up one.
	h.notifications = &linux.GSettingsProvider{
		Runner: platformtest.NewGSettingsRunner(platformtest.GSettingsState{
			HasBaseSchema: true, HasAppSchema: true, ShowInLockScreen: "true", SettingsDaemonEnable: "true",
		}),
		CheckBinary: func(string) error { return errNoDesktop },
	}
	return h
}

var errNoDesktop = errors.New("this account has no desktop")

// nothingNew runs a command that finds everything in place. It writes that it ran
// into the journal and changes no other file.
func (h *recoveryHome) nothingNew(t *testing.T, args ...string) {
	t.Helper()
	before := map[string]string{}
	for name := range mcpFiles() {
		before[name] = h.read(t, name)
	}
	says(t, h.ok(t, args...), "no file changes needed")
	h.holds(t, before)
}

// cutAfter lets the next command end in cut after so many writes. It returns the
// number of writes until then, which is below zero after the cut.
func (h *recoveryHome) cutAfter(writes int, cut func() error) *int {
	left := writes
	reached := func() error {
		if left != 0 {
			return nil
		}
		left = -1
		return cut()
	}
	h.changeProvider = func(p contract.StateProvider) contract.StateProvider {
		if settings, ok := p.(*mcp.Settings); ok {
			settings.Around(func(write func() error) error {
				if err := reached(); err != nil {
					return err
				}
				if err := write(); err != nil {
					return err
				}
				left--
				return reached()
			})
		}
		return p
	}
	return &left
}

// dies runs a command that ends with its process in the middle.
func (h *recoveryHome) dies(t *testing.T, writes int, args ...string) {
	t.Helper()
	h.cutAfter(writes, func() error { panic(errRecoveryCrash) })
	self := h.table.Spawn()
	defer func() {
		h.changeProvider = nil
		h.table.Kill(self)
		if r := recover(); r != errRecoveryCrash { //nolint:errorlint // the exact value this test panics with
			t.Fatalf("wskit %s ended with %v, want the crash", strings.Join(args, " "), r)
		}
	}()
	_ = runCLIWithOpts(h.options(self), args...)
}

// mcpWrites are the settings that `wskit mcp add` of one server writes: three
// entries, and for agy its folder, its file, the group and the entry.
const mcpWrites = 7

// sameContent proves that the files mean the same as before the part. A step by hand
// can write a JSON file with other spaces.
func (h *recoveryHome) sameContent(t *testing.T) {
	t.Helper()
	for name, want := range mcpFiles() {
		got := h.read(t, name)
		if !strings.HasSuffix(name, ".json") || want == "(absent)" {
			if strings.TrimSpace(got) != strings.TrimSpace(want) {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
			continue
		}
		var a, b any
		if err := errors.Join(json.Unmarshal([]byte(got), &a), json.Unmarshal([]byte(want), &b)); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, got)
		}
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s = %s, want the content of %s", name, got, want)
		}
	}
}

// byHand does what resume says, as a person would, and closes the run.
func (h *recoveryHome) byHand(t *testing.T) {
	t.Helper()
	var message string
	h.unchanged(t, func() {
		for _, args := range [][]string{applyMCP, addMCP, revertMCP, {"mcp", "status"}} {
			h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume", "by hand"}, args...)
		}
		message = h.fails(t, contract.ExitRefused, []string{"of mcp was interrupted"}, putBackArgs...).stderr
	})
	if strings.Contains(message, "TOKEN") {
		t.Errorf("the steps show a secret of the person:\n%s", message)
	}
	for _, file := range followWords(t, message) {
		if strings.HasSuffix(file, ".toml") && !strings.Contains(file, mcp.RecordFilename) {
			t.Errorf("a copy for a TOML file of a program: %s", file)
		}
	}
	if strings.Contains(message, "jq ") {
		t.Errorf("the steps still print a jq command:\n%s", message)
	}
	for _, m := range shownCommand.FindAllStringSubmatch(message, -1) {
		t.Errorf("MCP manual recovery printed a shell command: %s", m[1])
	}
	for _, m := range createFolderStep.FindAllStringSubmatch(message, -1) {
		// #nosec G703 -- this path is under the test's own home.
		if err := os.MkdirAll(m[1], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range makeFileStep.FindAllStringSubmatch(message, -1) {
		if _, err := os.Stat(m[1]); os.IsNotExist(err) {
			if err := os.MkdirAll(filepath.Dir(m[1]), 0o700); err != nil {
				t.Fatal(err)
			}
			content := ""
			if strings.HasSuffix(m[1], ".json") {
				content = "{}\n"
			}
			// #nosec G703 -- this path is under the test's own home.
			if err := os.WriteFile(m[1], []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, m := range editorStep.FindAllStringSubmatch(message, -1) {
		says(t, message, "Run `wskit resume --restore-only` again")
		inAnEditor(t, m[1], m[2], func() {
			says(t, h.fails(t, contract.ExitRefused, nil, putBackArgs...).stderr, "change "+m[1]+" in an editor")
		})
	}
	for _, m := range removeFileStep.FindAllStringSubmatch(message, -1) {
		// #nosec G703 -- this path is under the test's own home.
		if err := os.Remove(m[1]); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	for _, m := range removeFolderStep.FindAllStringSubmatch(message, -1) {
		// #nosec G703 -- this path is under the test's own home.
		if err := os.Remove(m[1]); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	for _, m := range removeReceiptStep.FindAllStringSubmatch(message, -1) {
		// #nosec G703 -- this path is under the test's own home.
		if err := os.Remove(m[1]); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	for _, m := range replaceReceiptStep.FindAllStringSubmatch(message, -1) {
		// #nosec G703 -- saved copy is inside the test's own journal.
		data, err := os.ReadFile(m[2])
		if err != nil {
			t.Fatal(err)
		}
		// #nosec G703 -- this path is under the test's own home.
		if err := os.WriteFile(m[1], data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.fails(t, contract.ExitRefused, []string{"Everything is as it was before the run"}, putBackArgs...)
	closeByHand(t, message)
}

// editorStep is a step that a person does in an editor, with its file and its lines.
var (
	editorStep         = regexp.MustCompile(`change (\S+) in an editor:\n((?: {6}.*\n)+)`)
	createFolderStep   = regexp.MustCompile(`create the folder (\S+) if it is not there\.`)
	removeFolderStep   = regexp.MustCompile(`remove the folder (\S+) only if it is empty\.`)
	makeFileStep       = regexp.MustCompile(`make (\S+) (?:containing \{\}|as an empty file) if it is not there\.`)
	removeFileStep     = regexp.MustCompile(`remove (\S+) only if `)
	removeReceiptStep  = regexp.MustCompile(`remove the MCP receipt (\S+)\.`)
	replaceReceiptStep = regexp.MustCompile(`replace the MCP receipt (\S+) with the saved copy at (\S+)\.`)
)

// inAnEditor does such a step. It calls slipped after a first try with a line too few.
func inAnEditor(t *testing.T, file, step string, slipped func()) {
	t.Helper()
	save := func(text string) {
		// #nosec G703 -- this path is under the test's own home.
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(file) //nolint:gosec // the test's own home
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(file, ".json") {
		inJSONEditor(t, file, data, step, save)
		return
	}
	text, header := string(data), regexp.MustCompile(`\[mcp_servers\.[a-z0-9]+\]`).FindString(step)
	if strings.Contains(step, "the settings of wskit are:") {
		at := strings.Index(text, "\n"+header+"\n")
		if at < 0 || strings.Contains(text[at+2:], "\n[") {
			t.Fatalf("%s does not end with the table %s:\n%s", file, header, text)
		}
		save(strings.TrimRight(text[:at], "\n") + "\n")
		return
	}
	var lines []string
	for _, line := range strings.Split(step, "\n") {
		if named, ok := strings.CutPrefix(line, "        "); ok {
			lines = append(lines, named)
		}
	}
	if len(lines) != 2 || strings.Contains(text, header) {
		t.Fatalf("the step names the lines %q for\n%s", lines, text)
	}
	text = strings.TrimRight(text, "\n") + "\n\n" + header + "\n"
	save(text + lines[0] + "\n")
	slipped()
	save(text + strings.Join(lines, "\n") + "\n")
}

func inJSONEditor(t *testing.T, file string, data []byte, step string, save func(string)) {
	t.Helper()
	root := map[string]any{}
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("parse %s: %v\n%s", file, err, data)
	}
	switch {
	case strings.Contains(step, `Take out "mcpServers" only if it is empty`):
		if grp, ok := root["mcpServers"].(map[string]any); ok && len(grp) == 0 {
			delete(root, "mcpServers")
		}
	case strings.Contains(step, `Add "mcpServers": {}`):
		if _, ok := root["mcpServers"]; !ok {
			root["mcpServers"] = map[string]any{}
		}
	case strings.Contains(step, "the settings of wskit are:"):
		m := regexp.MustCompile(`In mcpServers\.([a-z0-9-]+),`).FindStringSubmatch(step)
		if len(m) != 2 {
			t.Fatalf("cannot find server name in step:\n%s", step)
		}
		if grp, ok := root["mcpServers"].(map[string]any); ok {
			delete(grp, m[1])
		}
	case strings.Contains(step, "with these lines of wskit:"):
		m := regexp.MustCompile(`Only if mcpServers\.([a-z0-9-]+) is gone,`).FindStringSubmatch(step)
		if len(m) != 2 {
			t.Fatalf("cannot find server name in step:\n%s", step)
		}
		var pairs []string
		for _, line := range strings.Split(step, "\n") {
			if named, ok := strings.CutPrefix(line, "        "); ok {
				pairs = append(pairs, named)
			}
		}
		obj := map[string]any{}
		if err := json.Unmarshal([]byte("{"+strings.Join(pairs, ",")+"}"), &obj); err != nil {
			t.Fatalf("parse json lines %q: %v", pairs, err)
		}
		grp, _ := root["mcpServers"].(map[string]any)
		if grp == nil {
			grp = map[string]any{}
			root["mcpServers"] = grp
		}
		grp[m[1]] = obj
	default:
		t.Fatalf("unhandled JSON editor step for %s:\n%s", file, step)
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	save(string(out) + "\n")
}

// The process ends after any of the writes of an apply. The steps that resume names
// lead back to the state before, and then the part works again.
func TestMCPPartAfterACutInTheApply(t *testing.T) {
	needsNoPutBack(t)
	for writes := range mcpWrites + 1 {
		t.Run(strconv.Itoa(writes), func(t *testing.T) {
			h := newMCPHome(t)
			h.dies(t, writes, addMCP...)
			h.byHand(t)
			h.sameContent(t)
			h.ok(t, addMCP...)
			h.ok(t, h.approved(t, revertMCP)...)
			h.sameContent(t)
		})
	}
}

// The same for the undo. Its steps lead to the state before the undo or after it, and
// a next undo finishes it.
func TestMCPPartAfterACutInTheUndo(t *testing.T) {
	needsNoPutBack(t)
	for writes := range mcpWrites + 1 {
		t.Run(strconv.Itoa(writes), func(t *testing.T) {
			h := newMCPHome(t)
			h.ok(t, addMCP...)
			h.dies(t, writes, h.approved(t, revertMCP)...)
			h.byHand(t)
			if out := h.ok(t, revertMCP...); !strings.Contains(out, "Nothing to undo") {
				h.ok(t, h.approved(t, revertMCP)...)
			}
			h.sameContent(t)
			h.ok(t, addMCP...)
		})
	}
}

// A write that fails after any of the others takes all of them back, byte for byte.
func TestMCPPartAfterAWriteThatFails(t *testing.T) {
	errCut := errors.New("no space left on the disk")
	h := newMCPHome(t)
	for writes := range mcpWrites + 1 {
		left := h.cutAfter(writes, func() error { return errCut })
		h.fails(t, contract.ExitFailed, []string{errCut.Error()}, addMCP...)
		if *left >= 0 {
			t.Fatalf("the apply ended %d writes before the cut", *left)
		}
		h.asBefore(t)
	}
	h.changeProvider = nil
	h.ok(t, addMCP...)
	h.ok(t, h.approved(t, revertMCP)...)
	h.asBefore(t)
}

// Somebody edits a server in a TOML file while an apply fails. That server stays, and
// the message says how it goes back in an editor, without a command.
func TestMCPPartNamesAnEditDuringAFailedApply(t *testing.T) {
	h := newMCPHome(t)
	h.cutAfter(mcpWrites, func() error {
		h.write(t, codexServers, strings.Replace(h.read(t, codexServers), "context7-mcp@", "context7-mcp@9", 1))
		return errors.New("no space left on the disk")
	})
	r := h.run(addMCP...)
	if r.err == nil {
		t.Fatal("the apply did not fail")
	}
	says(t, r.stderr,
		"change "+h.path(codexServers)+" in an editor",
		"In [mcp_servers.context7], the settings of wskit are:",
		"only if it still reads",
		"otherwise it is yours, leave it",
		"Remove [mcp_servers.context7] whole only when all its values are wskit's values above",
		"every other table",
	)
	for _, m := range shownCommand.FindAllStringSubmatch(r.stderr, -1) {
		t.Errorf("a command for a TOML file: %s", m[1])
	}
	h.wantServers(t, map[string][]string{codexServers: {"context7", "mine"}, claudeServers: {"mine"}})
}

// holds proves what the files of the part hold.
func (h *recoveryHome) holds(t *testing.T, want map[string]string) {
	t.Helper()
	for name, text := range want {
		if got := h.read(t, name); got != text {
			t.Errorf("%s = %q, want %q", name, got, text)
		}
	}
}

// asBefore proves that every file has the bytes from before the part.
func (h *recoveryHome) asBefore(t *testing.T) {
	t.Helper()
	h.holds(t, mcpFiles())
	if _, err := os.Lstat(h.path(agyFolder)); !os.IsNotExist(err) {
		t.Errorf("the folder %s is still there: %v", agyFolder, err)
	}
}

// servers returns the names of the servers that a program would load.
func (h *recoveryHome) servers(t *testing.T, name string) []string {
	t.Helper()
	var file struct {
		JSON map[string]any `json:"mcpServers" toml:"-"`
		TOML map[string]any `json:"-" toml:"mcp_servers"`
	}
	text := h.read(t, name)
	var err error
	if strings.HasSuffix(name, ".toml") {
		_, err = toml.Decode(text, &file)
	} else {
		err = json.Unmarshal([]byte(text), &file)
	}
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, text)
	}
	var names []string
	for _, servers := range []map[string]any{file.JSON, file.TOML} {
		for id := range servers {
			names = append(names, id)
		}
	}
	slices.Sort(names)
	return names
}

func (h *recoveryHome) wantServers(t *testing.T, want map[string][]string) {
	t.Helper()
	for name, ids := range want {
		if got := h.servers(t, name); !slices.Equal(got, ids) {
			t.Errorf("%s has the servers %q, want %q", name, got, ids)
		}
	}
}

func TestMCPPartWholeCircle(t *testing.T) {
	h := newMCPHome(t)
	h.unchanged(t, func() {
		for _, verb := range []string{"plan", "apply"} {
			out := h.ok(t, h.withOptions("mcp", verb)...)
			says(t, out, "create "+h.path(mcpRecord), "create agent-config:"+h.path(claudeServers)+"#mcpServers.context7",
				"create agent-config:"+h.path(codexServers)+"#mcp_servers.github", "create agent-config:"+h.path(grokServers)+"#mcp_servers.context7",
				"create agent-config:"+h.path(agyFolder)+"/\n", "create agent-config:"+h.path(agyServers)+"\n", "create agent-config:"+h.path(agyServers)+"#mcpServers\n",
				"a person signs in once. Sign in to github in Codex: `codex mcp login github`", "stay as they are in Claude Code, because this login counts as the login of a person",
				"An undo does not take back: a sign-in to a server")
			if strings.Contains(out, "TOKEN") || strings.Contains(out, "mine") {
				t.Errorf("the preview shows something of a person:\n%s", out)
			}
		}
		says(t, h.ok(t, "mcp", "status"), "not in place", "no changes recorded")
		says(t, h.ok(t, revertMCP...), "Nothing to undo")
		h.fails(t, contract.ExitFailed, nil, "mcp", "verify")
	})
	says(t, h.ok(t, h.withOptions(applyMCP...)...), "Applied mcp and checked it", "Next, for a person: Sign in to github in agy: start `agy`", "wskit mcp revert")
	h.wantServers(t, map[string][]string{
		claudeServers: {"context7", "github", "mine"}, codexServers: {"context7", "github", "mine"},
		grokServers: {"context7", "github"}, agyServers: {"context7", "github"},
	})
	h.holds(t, map[string]string{claudeSettings: mcpFiles()[claudeSettings]})
	h.unchanged(t, func() {
		says(t, h.ok(t, "mcp", "verify"), "mcp: verified", "wskit cannot see whether somebody signed in")
		says(t, h.ok(t, "mcp", "status"), "mcp: in place", "note: wskit cannot see whether somebody signed in", "can take the changes back")
	})
	h.nothingNew(t, applyMCP...)
	h.unchanged(t, func() {
		says(t, h.ok(t, revertMCP...), "Undo all changes of mcp", "remove    "+h.path(mcpRecord), "remove    agent-config:"+h.path(claudeServers)+"#mcpServers.context7",
			"remove    agent-config:"+h.path(agyServers), "remove    agent-config:"+h.path(agyFolder)+"/")
	})
	h.ok(t, h.approved(t, revertMCP)...)
	h.asBefore(t)
	h.unchanged(t, func() { says(t, h.ok(t, revertMCP...), "Nothing to undo") })
	// The circle works again, this time with the command for the whole account.
	h.ok(t, h.withOptions(applyMCP...)...)
	h.ok(t, h.approved(t, undoArgs)...)
	h.asBefore(t)
}

func TestMCPPartAddsAndRemovesOneServer(t *testing.T) {
	h := newMCPHome(t)
	h.unchanged(t, func() {
		says(t, h.ok(t, "mcp", "add", "context7"), "create agent-config:"+h.path(codexServers)+"#mcp_servers.context7", "Preview only")
	})
	h.ok(t, addMCP...)
	one := map[string]string{}
	for name := range mcpFiles() {
		one[name] = h.read(t, name)
	}
	h.ok(t, "mcp", "add", "playwright", "--apply")
	h.wantServers(t, map[string][]string{claudeServers: {"context7", "mine", "playwright"}, codexServers: {"context7", "mine", "playwright"}, agyServers: {"context7", "playwright"}})
	h.nothingNew(t, "mcp", "add", "playwright", "--apply")
	h.unchanged(t, func() {
		says(t, h.ok(t, "mcp", "remove", "playwright"), "remove agent-config:"+h.path(grokServers)+"#mcp_servers.playwright")
		h.fails(t, contract.ExitRefused, []string{"no server with this name", "context7, github, playwright"}, "mcp", "add", "other", "--apply")
		h.fails(t, contract.ExitRefused, nil, "mcp", "add")
	})
	h.ok(t, "mcp", "remove", "playwright", "--apply")
	h.holds(t, one)
	says(t, h.ok(t, "mcp", "verify"), "mcp: verified")
	h.ok(t, h.approved(t, revertMCP)...)
	h.asBefore(t)
}

// The programs write their files while they run. The part goes on working, and its
// undo takes out only what it wrote.
func TestMCPPartWhileTheProgramsWrite(t *testing.T) {
	h := newMCPHome(t)
	h.ok(t, h.withOptions(applyMCP...)...)
	claude := strings.Replace(h.read(t, claudeServers), "\"numStartups\": 7", "\"numStartups\": 8,\n  \"tipsHistory\": {}", 1)
	h.write(t, claudeServers, claude)
	// Codex keeps an approval of the person in the table of the server.
	const approval = "\n[mcp_servers.context7.tools.search]\napproval_mode = \"approve\"\n"
	const project = "\n[projects.\"/work\"]\ntrust_level = \"trusted\"\n"
	h.write(t, codexServers, h.read(t, codexServers)+approval+project)
	h.unchanged(t, func() {
		says(t, h.ok(t, "mcp", "verify"), "mcp: verified")
		says(t, h.ok(t, "mcp", "status"), "in place", "can take the changes back")
	})
	h.nothingNew(t, applyMCP...)
	says(t, h.ok(t, revertMCP...), "(it holds your own settings (tools), so it stays)")
	args := h.approved(t, revertMCP)
	h.write(t, claudeServers, strings.Replace(claude, "\"numStartups\": 8", "\"numStartups\": 9", 1)) // also after the preview
	h.ok(t, args...)
	files := mcpFiles()
	h.holds(t, map[string]string{
		claudeServers: strings.Replace(files[claudeServers], "\"numStartups\": 7", "\"numStartups\": 9,\n  \"tipsHistory\": {}", 1),
		grokServers:   files[grokServers], agyServers: "(absent)",
	})
	h.wantServers(t, map[string][]string{codexServers: {"context7", "mine"}})
	says(t, h.read(t, codexServers), approval, project)
}

func TestRemoveCodexServerWithChoicesIsBlocked(t *testing.T) {
	for name, tc := range map[string]struct {
		extra, key string
	}{
		"enabled false": {extra: "enabled = false\n", key: "enabled"},
		"timeout":       {extra: "startup_timeout_sec = 45\n", key: "startup_timeout_sec"},
		"tool approval": {extra: "\n[mcp_servers.context7.tools.search]\napproval_mode = \"approve\"\n", key: "tools"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMCPHome(t)
			h.ok(t, addMCP...)
			withChoice := h.read(t, codexServers) + tc.extra
			h.write(t, codexServers, withChoice)

			h.unchanged(t, func() {
				preview := h.ok(t, "mcp", "remove", "context7")
				says(t, preview, "blocked:", h.path(codexServers), tc.key)
				h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", tc.key}, "mcp", "remove", "context7", "--apply")
				revertPreview := h.ok(t, revertMCP...)
				says(t, revertPreview, "it holds your own settings ("+tc.key+")")
			})
			if got := h.read(t, codexServers); got != withChoice {
				t.Fatalf("codex config changed:\n%s\nwant:\n%s", got, withChoice)
			}
			// Undo keeps the server with the person's choice and removes the untouched ones.
			h.ok(t, h.approved(t, revertMCP)...)
			if got := h.read(t, codexServers); got != withChoice {
				t.Fatalf("undo deleted server with choices:\n%s\nwant:\n%s", got, withChoice)
			}
			h.wantServers(t, map[string][]string{claudeServers: {"mine"}, codexServers: {"context7", "mine"}})
		})
	}
}

// A program that started since keeps its file, with its own settings in it.
func TestMCPUndoKeepsAFileThatIsInUse(t *testing.T) {
	h := newMCPHome(t)
	h.ok(t, addMCP...)
	h.write(t, agyServers, strings.Replace(h.read(t, agyServers), "\"mcpServers\": {", "\"mcpServers\": {\n    \"later\": {\n      \"serverUrl\": \"https://later.example.com\"\n    },", 1))
	h.unchanged(t, func() {
		says(t, h.ok(t, revertMCP...), "(it holds other servers, so it stays)", "(it holds other settings, so it stays)", "(it is not empty, so it stays)")
	})
	h.ok(t, h.approved(t, revertMCP)...)
	h.wantServers(t, map[string][]string{agyServers: {"later"}, claudeServers: {"mine"}})
	h.unchanged(t, func() { says(t, h.ok(t, revertMCP...), "Nothing to undo") })
}

// A server of a person with the same name stops the part. One that is the same as
// that of the kit stays, also after an undo.
func TestMCPPartLeavesAServerOfAPerson(t *testing.T) {
	h := newMCPHome(t)
	const other = "\n[mcp_servers.context7]\nurl = \"https://own.example.com/TOKEN\"\n"
	h.write(t, grokServers, "[ui]\n"+other)
	h.unchanged(t, func() {
		for _, args := range [][]string{addMCP, h.withOptions(applyMCP...)} {
			r := h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", h.path(grokServers) + " already has a server context7 with other settings", "It stays"}, args...)
			if strings.Contains(r.stdout+r.stderr, "TOKEN") {
				t.Errorf("the message shows the server of the person: %s", r.stderr)
			}
		}
		says(t, h.ok(t, "mcp", "add", "context7"), "blocked: ")
	})
	h.write(t, grokServers, mcpFiles()[grokServers])
	h.ok(t, addMCP...)
	same := h.read(t, grokServers)
	h.ok(t, h.approved(t, revertMCP)...)
	h.asBefore(t)
	h.write(t, grokServers, same) // now it is the person's
	h.ok(t, addMCP...)
	h.ok(t, h.approved(t, revertMCP)...)
	h.holds(t, map[string]string{grokServers: same, claudeServers: mcpFiles()[claudeServers]})
}

// Somebody changed a server that the part wrote. Every command names it, no apply
// writes over it, and the undo leaves it and takes the rest back.
func TestMCPPartNamesAnEditedServer(t *testing.T) {
	h := newMCPHome(t)
	h.ok(t, addMCP...)
	edited := strings.Replace(h.read(t, codexServers), "context7-mcp@", "context7-mcp@9", 1)
	h.write(t, codexServers, edited)
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"wskit changed nothing", h.path(codexServers) + ": the server context7 is not as wskit wrote it"}, applyMCP...)
		says(t, h.fails(t, contract.ExitFailed, nil, "mcp", "verify").stdout, h.path(codexServers)+": the server context7 is not as this version of wskit writes it")
		says(t, h.ok(t, "mcp", "status"), "not in place", h.path(codexServers))
		says(t, h.ok(t, revertMCP...), "(it is not as wskit wrote it, so it stays)")
	})
	h.ok(t, h.approved(t, revertMCP)...)
	h.holds(t, map[string]string{codexServers: edited, claudeServers: mcpFiles()[claudeServers], grokServers: mcpFiles()[grokServers], agyServers: "(absent)", mcpRecord: "(absent)"})
}

// A server that somebody took out comes back with the next apply, and the undo still
// works.
func TestMCPPartWritesAMissingServerAgain(t *testing.T) {
	h := newMCPHome(t)
	h.ok(t, addMCP...)
	h.write(t, claudeServers, mcpFiles()[claudeServers])
	says(t, h.fails(t, contract.ExitFailed, nil, "mcp", "verify").stdout, h.path(claudeServers)+": the server context7 is missing")
	h.ok(t, applyMCP...)
	h.wantServers(t, map[string][]string{claudeServers: {"context7", "mine"}})
	h.ok(t, h.approved(t, revertMCP)...)
	h.asBefore(t)
}

func TestMCPPartRefusesBadOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		options string
		wants   []string
	}{
		"damaged":            {"[mcp]\nservers = [\"context7\"\n", nil},
		"an unknown server":  {"[mcp]\nservers = [\"other\"]\n", []string{"no server with this name", `"other"`, "context7, github, playwright"}},
		"a wrong name":       {"[mcp]\nserver = [\"context7\"]\n", []string{"unknown TOML keys"}},
		"not a list of text": {"[mcp]\nservers = [1]\n", []string{"mcp.servers"}},
		"not a switch":       {"[mcp]\nallow_chat_connectors = \"maybe\"\n", []string{"must be true or false"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMCPHome(t)
			h.write(t, optionsFile, tc.options)
			h.unchanged(t, func() {
				for _, verb := range [][]string{applyMCP, {"mcp", "plan"}, {"mcp", "verify"}} {
					h.fails(t, contract.ExitRefused, tc.wants, h.withOptions(verb...)...)
				}
			})
		})
	}
	t.Run("missing", func(t *testing.T) {
		h := newMCPHome(t)
		if err := os.Remove(h.path(optionsFile)); err != nil {
			t.Fatal(err)
		}
		h.unchanged(t, func() {
			if r := h.run(h.withOptions(applyMCP...)...); r.err == nil || !strings.Contains(r.stderr, h.path(optionsFile)) {
				t.Errorf("without the file: %v\n%s", r.err, r.stderr)
			}
		})
	})
	t.Run("no table for the part", func(t *testing.T) {
		h := newMCPHome(t)
		h.ok(t, addMCP...)
		h.write(t, optionsFile, "[git]\nname = \"Lab\"\n")
		h.nothingNew(t, h.withOptions(applyMCP...)...)
	})
}

// A file of a program that cannot be read as a whole stops the part before the first
// change. The message names the line and not what stands there.
func TestMCPPartStopsAtADamagedFile(t *testing.T) {
	for name, tc := range map[string]struct{ file, text, want string }{
		"JSON":        {claudeServers, "{\n  \"a\": \"TOKEN\",\n  oops\n}", "line 3 is not valid JSON"},
		"empty":       {claudeServers, "", "it does not hold a JSON object"},
		"twice":       {claudeServers, "{\"mcpServers\": {\"mine\": {}, \"mine\": \"TOKEN\"}}", "a name is there twice"},
		"TOML":        {codexServers, "a = 1\nb = TOKEN\n", "line 2 is not valid TOML"},
		"other group": {claudeServers, "{\"mcpServers\": [\"TOKEN\"]}", "has a form that wskit does not know"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMCPHome(t)
			h.write(t, tc.file, tc.text)
			h.unchanged(t, func() {
				r := h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", h.path(tc.file), tc.want}, addMCP...)
				out := h.ok(t, "mcp", "add", "context7")
				says(t, out, "blocked: ", tc.want)
				if strings.Contains(r.stdout+r.stderr+out, "TOKEN") {
					t.Errorf("the message shows what is in the file: %s%s", r.stderr, out)
				}
				h.ok(t, "mcp", "status")
			})
		})
	}
	t.Run("after the apply", func(t *testing.T) {
		h := newMCPHome(t)
		h.ok(t, addMCP...)
		good := h.read(t, claudeServers)
		h.write(t, claudeServers, good+"TOKEN")
		h.unchanged(t, func() {
			for _, args := range [][]string{applyMCP, revertMCP} {
				if r := h.run(args...); r.err == nil || !strings.Contains(r.stderr, h.path(claudeServers)) || strings.Contains(r.stderr, "TOKEN") {
					t.Errorf("wskit %v: %v\n%s", args, r.err, r.stderr)
				}
			}
			h.fails(t, contract.ExitFailed, nil, "mcp", "verify")
		})
		h.write(t, claudeServers, good)
		h.ok(t, h.approved(t, revertMCP)...)
		h.asBefore(t)
	})
	t.Run("a link", func(t *testing.T) {
		h := newMCPHome(t)
		if err := os.Rename(h.path(codexServers), h.path("dotfile")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../dotfile", h.path(codexServers)); err != nil {
			t.Fatal(err)
		}
		h.unchanged(t, func() {
			h.fails(t, contract.ExitRefused, []string{h.path(codexServers) + " is a link"}, addMCP...)
		})
	})
}

// The record is the part's own file, and the journal says who wrote it.
func TestMCPPartLeavesARecordItDidNotWrite(t *testing.T) {
	h := newMCPHome(t)
	if err := os.MkdirAll(h.path(".local/state/agent-workstation-kit"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.write(t, mcpRecord, "servers = [\"playwright\"]\n")
	h.unchanged(t, func() {
		for _, args := range [][]string{addMCP, applyMCP, h.withOptions(applyMCP...)} {
			h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", h.path(mcpRecord) + " exists and wskit did not write it"}, args...)
		}
	})
	if err := os.Remove(h.path(mcpRecord)); err != nil {
		t.Fatal(err)
	}
	h.ok(t, addMCP...)
	record := h.read(t, mcpRecord)
	h.write(t, mcpRecord, record+"# mine\n")
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{h.path(mcpRecord)}, applyMCP...)
		h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(mcpRecord)}, revertMCP...)
		says(t, h.fails(t, contract.ExitFailed, nil, "mcp", "verify").stdout, "last apply")
	})
	h.write(t, mcpRecord, record)
	h.ok(t, h.approved(t, revertMCP)...)
	h.asBefore(t)
}

// agent-settings and mcp write into the same files. While a run of one of them is open,
// the other changes nothing. shell writes no file of agent-settings, so it goes on.
func TestMCPPartAndAgentSettingsWaitForEachOther(t *testing.T) {
	const agentsOnly = "agents-only"
	for name, tc := range map[string]struct {
		open         contract.UnitID
		first, other []string
	}{
		"an open run of agent-settings": {contract.UnitAgentSettings, answerArgs(agentsOnly), addMCP},
		"an open run of mcp":            {contract.UnitMCP, addMCP, answerArgs(agentsOnly)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMCPHome(t)
			h.ok(t, tc.first...)
			h.openRun(t, tc.open)
			h.unchanged(t, func() {
				h.fails(t, contract.ExitRecoveryBlocks, []string{"of " + tc.open.String() + " was interrupted and both can write the same files", "wskit resume --restore-only"}, tc.other...)
			})
			if tc.open == contract.UnitAgentSettings {
				h.ok(t, applyShell...)
			}
		})
	}
}

// Only in a login of agents alone the connectors go off without a word of a person.
func TestMCPPartAndTheConnectors(t *testing.T) {
	const off = "\"disableClaudeAiConnectors\": true"
	agentsOnly := []string{"agent-settings", "apply", "--login-used-by", "agents-only", "--apply"}
	person := []string{"agent-settings", "apply", "--login-used-by", "person", "--apply"}
	t.Run("agents only, then a person", func(t *testing.T) {
		h := newMCPHome(t)
		h.ok(t, agentsOnly...)
		settings := h.read(t, claudeSettings)
		says(t, h.ok(t, "mcp", "plan"), "stops loading the connectors of the claude.ai account, because only agents use this login", "No server is chosen")
		h.ok(t, applyMCP...)
		says(t, h.read(t, claudeSettings), off)
		says(t, h.ok(t, "mcp", "verify"), "mcp: verified")
		h.ok(t, h.approved(t, revertMCP)...)
		h.holds(t, map[string]string{claudeSettings: settings, mcpRecord: "(absent)"})
		// The files have their bytes again, so the undo of agent-settings goes on.
		h.ok(t, applyMCP...)
		h.ok(t, h.approved(t, revertMCP)...)
		h.ok(t, h.approved(t, []string{"agent-settings", "revert"})...)
		h.holds(t, map[string]string{claudeSettings: mcpFiles()[claudeSettings], codexServers: mcpFiles()[codexServers]})
	})
	t.Run("the answer changes", func(t *testing.T) {
		h := newMCPHome(t)
		h.ok(t, agentsOnly...)
		h.ok(t, applyMCP...)
		h.ok(t, person...)
		says(t, h.read(t, claudeSettings), off)
		says(t, h.fails(t, contract.ExitFailed, nil, "mcp", "verify").stdout, "still off")
		h.unchanged(t, func() {
			says(t, h.ok(t, "mcp", "plan"), "wskit had turned the connectors of the claude.ai account off", "turns them on again, because this login counts as the login of a person now",
				"To keep them off, set allow_chat_connectors = false under [mcp]")
		})
		says(t, h.ok(t, applyMCP...), "remove agent-config:"+h.path(claudeSettings)+"#disableClaudeAiConnectors")
		if strings.Contains(h.read(t, claudeSettings), "disableClaudeAiConnectors") {
			t.Errorf("the connectors are still off:\n%s", h.read(t, claudeSettings))
		}
		says(t, h.ok(t, "mcp", "verify"), "mcp: verified")
	})
	t.Run("a person turns them off", func(t *testing.T) {
		h := newMCPHome(t)
		h.write(t, optionsFile, "[mcp]\nallow_chat_connectors = false\n")
		says(t, h.ok(t, h.withOptions("mcp", "plan")...), "stops loading the connectors of the claude.ai account, as you chose")
		h.ok(t, h.withOptions(applyMCP...)...)
		says(t, h.read(t, claudeSettings), off)
		h.nothingNew(t, applyMCP...) // it remembers the choice
		h.ok(t, addMCP...)
		says(t, h.read(t, claudeSettings), off)
		h.ok(t, h.approved(t, revertMCP)...)
		h.asBefore(t)
	})
	t.Run("agents keep them", func(t *testing.T) {
		h := newMCPHome(t)
		h.ok(t, agentsOnly...)
		settings := h.read(t, claudeSettings)
		h.write(t, optionsFile, "[mcp]\nservers = [\"context7\"]\nallow_chat_connectors = true\n")
		h.ok(t, h.withOptions(applyMCP...)...)
		h.holds(t, map[string]string{claudeSettings: settings})
	})
	t.Run("a choice in the file of Claude Code", func(t *testing.T) {
		h := newMCPHome(t)
		const mine = "{\"disableClaudeAiConnectors\": false}\n"
		h.write(t, claudeSettings, mine)
		h.ok(t, agentsOnly...)
		before := h.read(t, claudeSettings)
		h.fails(t, contract.ExitRefused, []string{"wskit did not write it, so it stays", h.path(claudeSettings)}, applyMCP...)
		says(t, h.ok(t, "mcp", "plan"), "blocked: ", "wskit did not write it, so it stays")
		h.holds(t, map[string]string{claudeSettings: before})
	})
}

func TestConnectorsOffNotPossibleFailsVerify(t *testing.T) {
	t.Run("explicit false in settings file", func(t *testing.T) {
		h := newMCPHome(t)
		h.write(t, claudeSettings, "{\"disableClaudeAiConnectors\": false}\n")
		h.ok(t, "agent-settings", "apply", "--login-used-by", "person", "--apply")
		h.ok(t, applyMCP...)
		h.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only", "--apply")
		out := h.fails(t, contract.ExitFailed, nil, "mcp", "verify").stdout
		says(t, out, "mcp-connectors", h.path(claudeSettings), "disableClaudeAiConnectors")
	})
	t.Run("symlinked settings file", func(t *testing.T) {
		h := newMCPHome(t)
		h.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only", "--apply")
		target := h.path("linked-settings.json")
		if err := os.Rename(h.path(claudeSettings), target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, h.path(claudeSettings)); err != nil {
			t.Fatal(err)
		}
		out := h.fails(t, contract.ExitFailed, nil, "mcp", "verify").stdout
		says(t, out, "mcp-connectors", h.path(claudeSettings), "link")
	})
	t.Run("symlinked .claude folder", func(t *testing.T) {
		h := newMCPHome(t)
		h.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only", "--apply")
		h.ok(t, applyMCP...)
		target := h.path("linked-claude")
		if err := os.Rename(h.path(".claude"), target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, h.path(".claude")); err != nil {
			t.Fatal(err)
		}
		out := h.fails(t, contract.ExitFailed, nil, "mcp", "verify").stdout
		says(t, out, "mcp-connectors", h.path(".claude"), "link")
		h.fails(t, contract.ExitRefused, []string{h.path(".claude"), "link"}, applyMCP...)
	})
}

func TestMCPKeepsConnectorsOffWhenLoginAnswerUnknown(t *testing.T) {
	const off = "\"disableClaudeAiConnectors\": true"
	const loginFile = ".local/state/agent-workstation-kit/" + loginFileName
	for name, damage := range map[string]func(t *testing.T, h *recoveryHome){
		"answer file removed": func(t *testing.T, h *recoveryHome) {
			t.Helper()
			if err := os.Remove(h.path(loginFile)); err != nil {
				t.Fatal(err)
			}
		},
		"answer file edited": func(t *testing.T, h *recoveryHome) {
			t.Helper()
			h.write(t, loginFile, "login_used_by = \"person\"\n# edited\n")
		},
		"unreadable history with person answer": func(t *testing.T, h *recoveryHome) {
			t.Helper()
			jdir := partJournalDir(h.path(".local/state/agent-workstation-kit"), contract.UnitAgentSettings)
			if err := os.WriteFile(filepath.Join(jdir, "record.json"), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
			h.write(t, loginFile, "login_used_by = \"person\"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMCPHome(t)
			h.ok(t, "agent-settings", "apply", "--login-used-by", "agents-only", "--apply")
			h.ok(t, applyMCP...)
			says(t, h.read(t, claudeSettings), off)

			damage(t, h)
			plan := h.run("mcp", "plan")
			if plan.err != nil {
				t.Fatalf("mcp plan: %v (stderr=%q)", plan.err, plan.stderr)
			}
			planOut := plan.stdout
			if strings.Contains(planOut, "remove agent-config:"+h.path(claudeSettings)+"#disableClaudeAiConnectors") {
				t.Fatalf("plan turns connectors back on:\n%s", planOut)
			}
			says(t, planOut, "keeps the connectors of the claude.ai account off")

			if name == "unreadable history with person answer" {
				// The plan names the part that needs attention first; the apply stops at it.
				says(t, plan.stderr, "another part of the account needs attention first")
				if r := h.run(applyMCP...); r.err == nil || !strings.Contains(r.stderr+r.err.Error(), "another part of the account needs attention first") {
					t.Fatalf("mcp apply with a broken journal of agent-settings: %v (stderr=%q)", r.err, r.stderr)
				}
			} else {
				h.nothingNew(t, applyMCP...)
			}
			says(t, h.read(t, claudeSettings), off)
		})
	}
}

// A write that fails in the middle leaves every file as it was.
func TestMCPPartAfterAFailedWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write in every folder")
	}
	h := newMCPHome(t)
	folder := h.path(".grok")
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) }) //nolint:gosec // lets the test folder be removed
	if err := os.Chmod(folder, 0o500); err != nil {   //nolint:gosec // the test's own folder
		t.Fatal(err)
	}
	h.fails(t, contract.ExitFailed, []string{h.path(grokServers)}, h.withOptions(applyMCP...)...)
	h.asBefore(t)
	if err := os.Chmod(folder, 0o700); err != nil { //nolint:gosec // the test's own folder
		t.Fatal(err)
	}
	h.ok(t, h.withOptions(applyMCP...)...)
	h.ok(t, h.approved(t, revertMCP)...)
	h.asBefore(t)
}

// A program that is not set up is named, and gets the servers when it is there.
func TestMCPPartWaitsForAProgram(t *testing.T) {
	h := newRecoveryHome(t)
	says(t, h.ok(t, "mcp", "add", "context7"), "Codex has no folder "+h.path(".codex")+" here", "found no agent program that is set up")
	h.ok(t, addMCP...)
	for _, name := range []string{claudeServers, codexServers, grokServers, agyServers} {
		if h.read(t, name) != "(absent)" {
			t.Errorf("wskit made %s for a program that is not there", name)
		}
	}
	for _, dir := range []string{".claude", ".codex"} {
		if err := os.Mkdir(h.path(dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	says(t, h.fails(t, contract.ExitFailed, nil, "mcp", "verify").stdout, h.path(codexServers)+": the server context7 is missing")
	h.ok(t, applyMCP...)
	h.wantServers(t, map[string][]string{claudeServers: {"context7"}, codexServers: {"context7"}})
	h.ok(t, h.approved(t, revertMCP)...)
	for _, name := range []string{claudeServers, codexServers, mcpRecord} {
		if h.read(t, name) != "(absent)" {
			t.Errorf("%s stayed: %q", name, h.read(t, name))
		}
	}
}

// Each program reads the address of a server under its own name. verify looks for that
// one, in the file of each program, and an undo keeps an address of a person.
func TestMCPPartKnowsTheKeysOfEachProgram(t *testing.T) {
	const address = "https://api.githubcopilot.com/mcp/"
	h := newMCPHome(t)
	h.ok(t, "mcp", "add", "github", "--apply")
	written := map[string]string{}
	for name := range mcpFiles() {
		written[name] = h.read(t, name)
	}
	changed := func(name, from, to string) string {
		t.Helper()
		if strings.Count(written[name], from) != 1 {
			t.Fatalf("%s does not hold %q once:\n%s", name, from, written[name])
		}
		return strings.Replace(written[name], from, to, 1)
	}
	for _, tc := range []struct{ name, from, to string }{
		{claudeServers, `"url": "` + address + `"`, `"serverUrl": "` + address + `"`},
		{claudeServers, `"type": "http",`, ``},
		{claudeServers, `"url": "` + address + `"`, `"url": "` + address + `", "serverUrl": "https://own.example.com"`},
		{codexServers, `url = "` + address + `"`, `serverUrl = "` + address + `"`},
		{codexServers, `url = "` + address + `"`, `url = "` + address + `"` + "\nserverUrl = \"https://own.example.com\""},
		{grokServers, `url = "` + address + `"`, `serverUrl = "` + address + `"`},
		{grokServers, `url = "` + address + `"`, `url = "` + address + `"` + "\nserverUrl = \"https://own.example.com\""},
		{agyServers, `"serverUrl": "` + address + `"`, `"url": "` + address + `"`},
		{agyServers, `"serverUrl": "` + address + `"`, `"serverUrl": "` + address + `", "url": "https://own.example.com"`},
	} {
		h.write(t, tc.name, changed(tc.name, tc.from, tc.to))
		for range 5 { // the same each time
			r := h.run("mcp", "verify")
			if ExitCodeFor(r.err) != contract.ExitFailed || !strings.Contains(r.stdout, h.path(tc.name)+": the server github is not as this version of wskit writes it") {
				t.Errorf("verify with %q in %s: %v\n%s", tc.to, tc.name, r.err, r.stdout)
				break
			}
		}
		h.write(t, tc.name, written[tc.name])
	}
	says(t, h.ok(t, "mcp", "verify"), "mcp: verified")

	// A person turned the server off in two programs. That is their choice, and verify
	// says that these programs do not load it.
	codex := changed(codexServers, `url = "`+address+`"`, `url = "`+address+`"`+"\nenabled = false")
	h.write(t, codexServers, codex)
	h.write(t, agyServers, changed(agyServers, `"serverUrl": "`+address+`"`, `"serverUrl": "`+address+`", "disabled": true`))
	out := h.ok(t, "mcp", "verify")
	says(t, out, "mcp: verified", h.path(codexServers)+": the server github is turned off there", h.path(agyServers)+": the server github is turned off there")

	claude := changed(claudeServers, `"url": "`+address+`"`, `"url": "`+address+`", "serverUrl": "https://own.example.com"`)
	agy := changed(agyServers, `"serverUrl": "`+address+`"`, `"serverUrl": "`+address+`", "url": "https://own.example.com"`)
	h.write(t, claudeServers, claude)
	h.write(t, agyServers, agy)
	h.ok(t, h.approved(t, revertMCP)...)
	h.holds(t, map[string]string{claudeServers: claude, agyServers: agy, codexServers: codex, grokServers: mcpFiles()[grokServers]})
}

func TestMCPPartJSON(t *testing.T) {
	h := newMCPHome(t)
	says(t, h.ok(t, "mcp", "explain"), "wskit never writes or shows a token")
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, h.withOptions("mcp", "plan", "--json")...)))
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, "mcp", "add", "context7", "--json")))
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "mcp", "explain", "--json")))
	h.ok(t, h.withOptions(applyMCP...)...)
	validateJSON(t, compileSchema(t, "status"), []byte(h.ok(t, "mcp", "status", "--json")))
	// Nothing in the journal and its copies holds a secret of the person.
	h.unchanged(t, func() {
		var walk func(dir string)
		walk = func(dir string) {
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, en := range entries {
				name := dir + "/" + en.Name()
				if en.IsDir() {
					walk(name)
					continue
				}
				data, err := os.ReadFile(name) //nolint:gosec // the test's own journal
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), "TOKEN") {
					t.Errorf("%s holds a secret of the person", name)
				}
			}
		}
		walk(h.partJournal(contract.UnitMCP))
	})
}

// A cut right before the swap leaves a temporary file next to the settings file
// while the settings file itself is unchanged. resume must name that file and
// its place with the same sentence as the next apply, and must never say
// "Everything is as it was before the run" while it lies there.
func TestMCPResumeNamesTemporaryCopyLeftBeforeSwap(t *testing.T) {
	needsNoPutBack(t)
	h := newMCPHome(t)
	h.dies(t, 0, addMCP...)
	tmpName := "..claude.json.wskit-tmp-0123456789abcdef"
	h.write(t, tmpName, `{"savedByPerson":true}`)
	tmpPath := h.path(tmpName)
	wantSentence := "an earlier write left " + tmpPath + " next to " + h.path(claudeServers) + "; check whether it holds your own settings and move or remove it first"

	resumeMsg := h.fails(t, contract.ExitRefused, []string{wantSentence}, putBackArgs...).stderr
	if strings.Contains(resumeMsg, "Everything is as it was before the run") {
		t.Fatalf("resume falsely said everything is as it was while temp file lies there:\n%s", resumeMsg)
	}
	for _, m := range shownCommand.FindAllStringSubmatch(resumeMsg, -1) {
		t.Errorf("resume printed a shell command: %s", m[1])
	}
	// The record that the cut-off run wrote is named in words (A22).
	if files := followWords(t, resumeMsg); !slices.Contains(files, h.path(mcpRecord)) {
		t.Fatalf("the words do not name %s:\n%s", h.path(mcpRecord), resumeMsg)
	}
	closeByHand(t, resumeMsg)
	// Next apply (plan/apply) reports the exact same sentence while the temp file lies there.
	out := h.ok(t, "mcp", "add", "context7")
	says(t, out, wantSentence)
	// Removing the temp file lets the next apply succeed.
	if err := os.Remove(tmpPath); err != nil {
		t.Fatal(err)
	}
	h.ok(t, addMCP...)
}

// Shared account parts (like mcp) enforce the same HOME vs system home rule:
// mutating and recovery commands stop immediately on mismatch without writing
// anything, read-only previews continue and name the difference, and once HOME
// matches the system home the full preview -> apply -> verify -> undo lifecycle
// runs cleanly against that one home.
func TestAccountPartsEnforceSystemHomeLifecycle(t *testing.T) {
	h := newMCPHome(t)
	wrongHome, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wantMismatch := "HOME points to " + wrongHome + ", but the home of this account is " + h.home + ". Start the command again with HOME set to " + h.home + "."

	h.adjust = func(o *Options) {
		orig := o.Getenv
		o.Getenv = func(k string) string {
			if k == homeEnv {
				return wrongHome
			}
			return orig(k)
		}
	}
	h.unchanged(t, func() {
		// Read-only commands go on and name the difference on stderr.
		r := h.run("mcp", "add", "context7")
		if r.err != nil {
			t.Fatalf("mcp plan with mismatched HOME: %v (stderr=%q)", r.err, r.stderr)
		}
		says(t, r.stderr, "HOME points to "+wrongHome+", but the home of this account is "+h.home)
		// Mutating and recovery commands stop immediately before reading or writing anything.
		h.fails(t, contract.ExitRefused, []string{wantMismatch}, addMCP...)
		h.fails(t, contract.ExitRefused, []string{wantMismatch}, putBackArgs...)
	})
	if entries, err := os.ReadDir(wrongHome); err != nil || len(entries) != 0 {
		t.Fatalf("refused command wrote into mismatched HOME: %v (%v)", entries, err)
	}

	// Restore matching HOME and run the ordinary lifecycle to its end:
	// preview -> apply -> verify -> undo.
	h.adjust = nil
	says(t, h.ok(t, "mcp", "add", "context7"), "context7")
	h.ok(t, addMCP...)
	says(t, h.ok(t, "mcp", "verify"), "mcp: verified")
	h.ok(t, h.approved(t, revertMCP)...)
	h.asBefore(t)
}

// Ordinary MCP lifecycle (preview -> apply -> verify -> undo) plus cut-during-undo
// verifying that restore wording leaves a modified entry whole and only names
// fields for an entry that is gone.
func TestMCPOrdinaryLifecycleAndRestoreByHand(t *testing.T) {
	needsNoPutBack(t)
	h := newMCPHome(t)
	says(t, h.ok(t, "mcp", "add", "context7"), "context7")
	h.ok(t, addMCP...)
	says(t, h.ok(t, "mcp", "verify"), "mcp: verified")
	// Cut during undo after removing a server so resume prints restore guidance.
	h.dies(t, 2, h.approved(t, revertMCP)...)
	msg := h.fails(t, contract.ExitRefused, []string{
		"is already there and is not exactly wskit's entry below, leave it whole; add nothing to it.",
		"is gone, add it",
	}, putBackArgs...).stderr
	if strings.Contains(msg, "add if missing") || strings.Contains(msg, "Take these") {
		t.Fatalf("restore wording tells person to merge or delete fields on a surviving entry:\n%s", msg)
	}
	h.byHand(t)
	if out := h.ok(t, revertMCP...); !strings.Contains(out, "Nothing to undo") {
		h.ok(t, h.approved(t, revertMCP)...)
	}
	h.sameContent(t)
}
