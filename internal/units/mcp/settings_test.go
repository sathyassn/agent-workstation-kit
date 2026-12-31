package mcp

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func contractKey(text string) contract.StateKey { return contract.StateKey(text) }

// replaceForTest stands in for the shared way to write a file.
func replaceForTest(path string, before contract.Digest, data []byte, perm fs.FileMode) error {
	live, err := os.ReadFile(path) //nolint:gosec // test helper
	switch {
	case before == "" && err == nil:
		return ErrPlanDrifted
	case before == "" && !errors.Is(err, fs.ErrNotExist):
		return err
	case before != "" && err != nil:
		if errors.Is(err, fs.ErrNotExist) {
			return ErrPlanDrifted
		}
		return err
	case before != "" && digestOf(string(live)) != before:
		return ErrPlanDrifted
	}
	if data == nil {
		return os.Remove(path)
	}
	if info, err := os.Lstat(path); err == nil {
		perm = info.Mode().Perm()
	}
	next := path + ".next"
	if err := os.WriteFile(next, data, perm); err != nil {
		return err
	}
	return os.Rename(next, path)
}

type settingsLab struct {
	*Settings
	dir string
	cat *Catalog
}

func newSettingsLab(t *testing.T) settingsLab {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cat := testCatalog(t)
	return settingsLab{NewSettings(cat, replaceForTest), dir, cat}
}

func (l settingsLab) write(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(l.dir, name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func text(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return "(absent)"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (l settingsLab) set(t *testing.T, p place, want string) {
	t.Helper()
	if err := l.Write(t.Context(), p.key(), contract.State{Value: want}); err != nil {
		t.Fatalf("give %s the value %q: %v", p.key(), want, err)
	}
	if got, err := l.Read(t.Context(), p.key()); err != nil || got.Value != want {
		t.Fatalf("%s = %q, %v, want %q", p.key(), got.Value, err, want)
	}
}

func TestSettingsMakeAndRemoveEachPlace(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	folder := place{kind: placeFolder, path: filepath.Join(l.dir, "config")}
	file := place{kind: placeFile, path: filepath.Join(folder.path, agyFile)}
	group := place{kind: placeGroup, path: file.path}
	docs := place{kind: placeServer, path: file.path, id: "docs"}
	l.set(t, folder, folderValue)
	l.set(t, file, valueThere)
	l.set(t, group, valueThere)
	l.set(t, docs, wanted(t, l.cat, "docs"))
	if info, err := os.Lstat(file.path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the new file: %v, %v", info, err)
	}
	// Nothing goes that still holds something.
	for _, p := range []place{group, file, folder} {
		reason, err := l.KeepReason(t.Context(), p.key(), contract.State{}, nil)
		if err != nil || reason == "" {
			t.Errorf("%s can go while it holds something: %q, %v", p.key(), reason, err)
		}
		if err := l.Write(t.Context(), p.key(), contract.State{}); err == nil {
			t.Errorf("%s was removed while it holds something", p.key())
		}
	}
	gone := []contract.StateKey{}
	for _, p := range []place{docs, group, file, folder} {
		reason, err := l.KeepReason(t.Context(), p.key(), contract.State{}, gone)
		if err != nil || reason != "" {
			t.Errorf("%s stays although the same undo takes out what is in it: %q, %v", p.key(), reason, err)
		}
		gone = append(gone, p.key())
	}
	for _, p := range []place{docs, group, file, folder} {
		l.set(t, p, valueNone)
	}
	if entries, err := os.ReadDir(l.dir); err != nil || len(entries) != 0 {
		t.Fatalf("left behind: %v, %v", entries, err)
	}
}

// RemoveFileIfUnchanged keeps no copy, so the part removes only a settings file
// that holds nothing: a comment of a person keeps the file, byte for byte.
func TestSettingsKeepAFileWithAComment(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	for _, c := range []struct{ name, text string }{
		{"config.toml", "# my notes\n"},
		{agyFile, "{} \n// my notes\n"},
	} {
		path := l.write(t, c.name, c.text)
		err := l.Write(t.Context(), place{kind: placeFile, path: path}.key(), contract.State{Value: valueNone})
		if !errors.Is(err, ErrPlanDrifted) {
			t.Errorf("%s: removing a file with a comment: %v, want ErrPlanDrifted", c.name, err)
		}
		if got := text(t, path); got != c.text {
			t.Errorf("%s = %q, want it unchanged %q", c.name, got, c.text)
		}
	}
}

// The journal keeps what Snapshot gives it, so no secret of a person may be there.
func TestSnapshotHoldsNoContentOfAPerson(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	path := l.write(t, ".claude.json", `{"key":"TOKEN","mcpServers":{"docs":{"command":"x","env":{"K":"TOKEN"}}}}`)
	for _, p := range []place{{kind: placeFile, path: path}, {kind: placeGroup, path: path}, {kind: placeServer, path: path, id: "docs"}} {
		if _, err := l.Read(t.Context(), p.key()); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := l.Snapshot(t.Context())
	if err != nil || strings.Contains(string(snap.Data), "TOKEN") {
		t.Fatalf("the snapshot is %s, %v", snap.Data, err)
	}
	before := text(t, path)
	if err := l.Restore(t.Context(), snap); err != nil || text(t, path) != before {
		t.Fatalf("a restore without a change: %v\n%s", err, text(t, path))
	}
}

func TestRestoreTakesOutWhatCameLater(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	const before = "{\n  \"a\": 1\n}\n"
	path := l.write(t, ".claude.json", before)
	group, docs := place{kind: placeGroup, path: path}, place{kind: placeServer, path: path, id: "docs"}
	for _, p := range []place{group, docs} {
		if _, err := l.Read(t.Context(), p.key()); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := l.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	l.set(t, group, valueThere)
	l.set(t, docs, wanted(t, l.cat, "docs"))
	if err := l.Restore(t.Context(), snap); err != nil || text(t, path) != before {
		t.Fatalf("after the restore: %v\n%s", err, text(t, path))
	}
	if err := l.Restore(t.Context(), contract.Snapshot{Provider: ProviderName, Data: []byte(`{"version":9}`)}); err == nil {
		t.Error("a snapshot of another version was restored")
	}
	if err := l.Restore(t.Context(), contract.Snapshot{Provider: "other"}); err == nil {
		t.Error("a snapshot of another provider was restored")
	}
}

// Another value than the one that was read, or something of a person, stops a write.
func TestWriteStopsAtAChange(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	mine := `{"mcpServers":{"docs":{"command":"mine"}}}`
	path := l.write(t, ".claude.json", mine)
	docs := place{kind: placeServer, path: path, id: "docs"}
	want := contract.State{Value: wanted(t, l.cat, "docs")}
	for name, err := range map[string]error{
		"Write":             l.Write(t.Context(), docs.key(), want),
		"Write of nothing":  l.Write(t.Context(), docs.key(), contract.State{}),
		"WriteFrom nothing": l.WriteFrom(t.Context(), docs.key(), contract.State{}, want),
	} {
		if !errors.Is(err, ErrPlanDrifted) {
			t.Errorf("%s: %v, want ErrPlanDrifted", name, err)
		}
	}
	if text(t, path) != mine {
		t.Errorf("the file is %s", text(t, path))
	}
	if err := l.Write(t.Context(), place{kind: placeServer, path: filepath.Join(l.dir, "gone.json"), id: "docs"}.key(), want); !errors.Is(err, ErrPlanDrifted) {
		t.Errorf("a file that is gone: %v", err)
	}
}

func TestSettingsLeaveALink(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	path := l.write(t, "real.json", "{}\n")
	link := filepath.Join(l.dir, ".claude.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []place{{kind: placeFile, path: link}, {kind: placeGroup, path: link}} {
		if got, err := l.Read(t.Context(), p.key()); err != nil || !isOther(got.Value) {
			t.Errorf("%s = %q, %v, want something that wskit does not use", p.key(), got.Value, err)
		}
		if err := l.Write(t.Context(), p.key(), contract.State{Value: valueThere}); !errors.Is(err, ErrPlanDrifted) {
			t.Errorf("%s was written: %v", p.key(), err)
		}
	}
}

// A write that was cut off after an atomic swap can leave the person's own save
// under a temporary name. The next write never deletes it: it stops and names
// the file and its place so a person can inspect it.
func TestUnfinishedCopyIsKeptAndNamed(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	path := l.write(t, ".claude.json", "{}\n")
	tempFile := l.write(t, "..claude.json"+unfinishedMark+"0123456789abcdef", `{"savedByPerson":true}`)
	other := l.write(t, "..claude.json"+unfinishedMark+"notes", "mine")
	err := l.Write(t.Context(), place{kind: placeGroup, path: path}.key(), contract.State{Value: valueThere})
	if !errors.Is(err, ErrPlanDrifted) || !strings.Contains(err.Error(), tempFile) {
		t.Fatalf("Write = %v, want ErrPlanDrifted naming %s", err, tempFile)
	}
	if text(t, tempFile) != `{"savedByPerson":true}` || text(t, other) != "mine" {
		t.Fatalf("temp files were modified or deleted: temp=%q other=%q", text(t, tempFile), text(t, other))
	}
}

// Settings files never get a shell command in manual recovery; ByHand names the
// file, entry and exact kit values so a person's edits and concurrent saves stay.
func TestByHandNamesExactKitValuesForJSON(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	path := l.write(t, "it's.json", "{\n  \"a\": 1\n}\n")
	docs := wanted(t, l.cat, "docs")
	for _, tc := range []struct {
		p     place
		want  string
		parts []string
	}{
		{
			place{kind: placeServer, path: path, id: "docs"}, valueNone,
			[]string{
				"change " + path + " in an editor",
				"In mcpServers.docs, the settings of wskit are:",
				`"command": "npx"`,
				`(only if it still reads "npx"; otherwise it is yours, leave it)`,
				`"args": ["-y","@example/docs@2.0.0"]`,
				`(only if it still reads ["-y","@example/docs@2.0.0"]; otherwise it is yours, leave it)`,
				"Remove mcpServers.docs whole only when all its values are wskit's values above",
				"If you changed any of them, leave the whole entry as it is",
			},
		},
		{
			place{kind: placeServer, path: path, id: "docs"}, docs,
			[]string{
				"change " + path + " in an editor",
				"If mcpServers.docs is already there and is not exactly wskit's entry below, leave it whole; add nothing to it.",
				`Only if mcpServers.docs is gone, add it under "mcpServers" with these lines of wskit:`,
				`"command": "npx"`,
				"Everything else stays",
			},
		},
		{
			place{kind: placeGroup, path: path}, valueNone,
			[]string{"change " + path + " in an editor", `Take out "mcpServers" only if it is empty ({})`},
		},
		{
			place{kind: placeConnectors, path: path}, valueNone,
			[]string{"change " + path + " in an editor", `Take out "disableClaudeAiConnectors": true (only if it still reads true; otherwise it is yours, leave it).`},
		},
		{
			place{kind: placeFile, path: path}, valueNone,
			[]string{"remove " + path + " only if it is empty ({})"},
		},
	} {
		if cmd := l.SetCommand(tc.p.key(), contract.State{Value: tc.want}); cmd != "" {
			t.Errorf("SetCommand(%s, %q) = %q, want empty", tc.p.key(), tc.want, cmd)
		}
		step := l.ByHand(tc.p.key(), contract.State{Value: tc.want})
		for _, part := range tc.parts {
			if !strings.Contains(step, part) {
				t.Errorf("ByHand(%s, %q) missing %q:\n%s", tc.p.key(), tc.want, part, step)
			}
		}
		for _, forbidden := range []string{" jq ", " mv ", " rm ", " > "} {
			if strings.Contains(" "+step, forbidden) {
				t.Errorf("ByHand(%s, %q) contains shell command %q:\n%s", tc.p.key(), tc.want, forbidden, step)
			}
		}
	}
	if got := l.ByHand(place{kind: placeServer, path: path, id: "docs"}.key(), contract.State{Value: valueOther + "00"}); got != "" {
		t.Errorf("ByHand for unknown server = %q, want empty", got)
	}
	folder := filepath.Join(l.dir, "it's")
	if cmd := l.SetCommand(place{kind: placeFolder, path: folder}.key(), contract.State{Value: folderValue}); cmd != "" {
		t.Errorf("SetCommand for folder = %q, want empty", cmd)
	}
	if step := l.ByHand(place{kind: placeFolder, path: folder}.key(), contract.State{Value: folderValue}); !strings.Contains(step, "create the folder "+folder) {
		t.Errorf("ByHand for folder create = %q", step)
	}
	if step := l.ByHand(place{kind: placeFolder, path: folder}.key(), contract.State{Value: valueNone}); !strings.Contains(step, "remove the folder "+folder+" only if it is empty") {
		t.Errorf("ByHand for folder remove = %q", step)
	}
}

// In a TOML file a person makes the change. No command that wskit shows writes to
// such a file, because a command that reads it line by line can take a text for a
// table and drop what follows.
func TestATOMLFileIsChangedInAnEditor(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	for _, folder := range []string{".codex", grokFolder} {
		if err := os.Mkdir(filepath.Join(l.dir, folder), 0o700); err != nil {
			t.Fatal(err)
		}
		path := l.write(t, folder+"/config.toml", "")
		all := []struct {
			p    place
			want string
		}{{place{kind: placeFile, path: path}, valueThere}, {place{kind: placeFile, path: path}, valueNone}}
		for _, id := range []string{"docs", "forge"} {
			p := place{kind: placeServer, path: path, id: id}
			want := wanted(t, l.cat, id)
			all = append(all, struct {
				p    place
				want string
			}{p, want}, struct {
				p    place
				want string
			}{p, valueNone})

			step := l.ByHand(p.key(), contract.State{Value: want})
			for _, part := range []string{
				"change " + path + " in an editor",
				"If [mcp_servers." + id + "] is already there and is not exactly wskit's entry below, leave it whole; add nothing to it.",
				"Only if [mcp_servers." + id + "] is gone, add it with these lines of wskit",
				"its tool tables", "that of the next server", "`wskit mcp verify`",
			} {
				if !strings.Contains(step, part) {
					t.Errorf("the step does not say %q:\n%s", part, step)
				}
			}
			for _, forbidden := range []string{"add if missing", "Take these"} {
				if strings.Contains(step, forbidden) {
					t.Errorf("restore step must not say %q:\n%s", forbidden, step)
				}
			}
			// The lines are what an apply writes, for the reader of TOML too.
			lines := "[mcp_servers." + id + "]\n"
			for _, line := range strings.Split(step, "\n") {
				if named, ok := strings.CutPrefix(line, "        "); ok {
					lines += named + "\n"
				}
			}
			l.set(t, p, want)
			written := text(t, path)
			if got, applied := mustParse(t, path, lines).tree, mustParse(t, path, written).tree; !reflect.DeepEqual(got, applied) || len(applied) != 1 {
				t.Errorf("the step names\n%s\nand an apply writes\n%s", lines, written)
			}
			if got := mustParse(t, path, lines).value(p, l.cat); got != want {
				t.Errorf("the lines of the step have the value %q, want %q", got, want)
			}
			l.set(t, p, valueNone)

			step = l.ByHand(p.key(), contract.State{})
			for _, part := range []string{
				"change " + path + " in an editor",
				"In [mcp_servers." + id + "], the settings of wskit are:",
				"Remove [mcp_servers." + id + "] whole only when all its values are wskit's values above and nothing of yours remains",
				"no [mcp_servers." + id + ". table remains",
				"If you changed any of them, leave the whole entry as it is",
				"Leave every other table",
			} {
				if !strings.Contains(step, part) {
					t.Errorf("the step does not say %q:\n%s", part, step)
				}
			}
			if strings.Contains(step, "with everything in it") {
				t.Errorf("the step tells the person to delete everything in the table:\n%s", step)
			}
		}
		for _, one := range all {
			if got := l.SetCommand(one.p.key(), contract.State{Value: one.want}); got != "" {
				t.Errorf("a command for %s: %s", one.p.key(), got)
			}
			step := l.ByHand(one.p.key(), contract.State{Value: one.want})
			if step == "" {
				t.Errorf("no step for %s with the value %q", one.p.key(), one.want)
			}
			for _, writes := range []string{" > ", " >> ", " awk ", " sed ", " mv ", " cp ", " rm ", " tee ", " printf ", " echo ", " && "} {
				if strings.Contains(" "+step, writes) {
					t.Errorf("the step for %s holds the command %q:\n%s", one.p.key(), writes, step)
				}
			}
		}
	}
	if got := l.ByHand(place{kind: placeServer, path: filepath.Join(l.dir, "a.toml"), id: "docs"}.key(), contract.State{Value: valueOther + "00"}); got != "" {
		t.Errorf("the step for a server that the kit does not know is %q", got)
	}
}

// resume reads the values that an interrupted run saved.
func TestSavedValues(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	key := place{kind: placeServer, path: l.write(t, "a.json", "{\"mcpServers\": {\"docs\": {\"command\": \"own\", \"env\": {\"K\": \"TOKEN\"}}}}"), id: "docs"}.key()
	if _, err := l.Read(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	snap, err := l.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	values, err := l.SavedValues(snap.Data)
	if err != nil || len(values) != 1 || !isOther(values[key]) || strings.Contains(string(snap.Data), "TOKEN") {
		t.Errorf("the saved values are %q, %v", values, err)
	}
	for _, bad := range []string{"", "{}", "{\"version\":2,\"settings\":{}}", "{\"version\":1,\"settings\":{},\"more\":1}"} {
		if _, err := l.SavedValues([]byte(bad)); !errors.Is(err, platform.ErrCorruptSnapshot) {
			t.Errorf("SavedValues(%q) = %v, want ErrCorruptSnapshot", bad, err)
		}
	}
}

func TestSettingsChangeStopsWhenFileChangedAfterRead(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cat := testCatalog(t)
	path := filepath.Join(dir, ".claude.json")
	if err := os.WriteFile(path, []byte("{\"numStartups\": 1, \"mcpServers\": {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	concurrent := "{\"numStartups\": 2, \"claudeSave\": \"keep\", \"mcpServers\": {}}\n"
	s := NewSettings(cat, func(p string, before contract.Digest, data []byte, perm fs.FileMode) error {
		// Simulate Claude Code saving another key between read and rename.
		if werr := os.WriteFile(p, []byte(concurrent), 0o600); werr != nil {
			t.Fatalf("concurrent write: %v", werr)
		}
		return replaceForTest(p, before, data, perm)
	})
	docs := place{kind: placeServer, path: path, id: "docs"}
	err = s.Write(t.Context(), docs.key(), contract.State{Value: wanted(t, cat, "docs")})
	if !errors.Is(err, ErrPlanDrifted) {
		t.Fatalf("Write = %v, want ErrPlanDrifted", err)
	}
	if got := text(t, path); got != concurrent {
		t.Fatalf("file = %q, want concurrent write %q", got, concurrent)
	}
}

func TestSettingsRefusesDeleteWhenServerHasUserChoices(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	codexDir := filepath.Join(l.dir, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initial := "[mcp_servers.docs]\ncommand = \"npx\"\nargs = [\"-y\", \"@example/docs@2.0.0\"]\nenabled = false\n"
	path := filepath.Join(codexDir, "config.toml")
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	p := place{kind: placeServer, path: path, id: "docs"}
	reason, err := l.KeepReason(t.Context(), p.key(), contract.State{}, nil)
	if err != nil || !strings.Contains(reason, "enabled") {
		t.Fatalf("KeepReason = (%q, %v), want reason naming enabled", reason, err)
	}
	if err := l.Write(t.Context(), p.key(), contract.State{}); !errors.Is(err, ErrPlanDrifted) {
		t.Fatalf("Write remove = %v, want ErrPlanDrifted", err)
	}
	if got := text(t, path); got != initial {
		t.Fatalf("file changed on refused delete:\n%s", got)
	}
}
