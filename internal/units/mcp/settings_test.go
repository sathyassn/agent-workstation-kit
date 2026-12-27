package mcp

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func contractKey(text string) contract.StateKey { return contract.StateKey(text) }

// replaceForTest stands in for the shared way to write a file.
func replaceForTest(path string, data []byte, perm fs.FileMode) error {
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

// A write that was cut off leaves a copy next to the file. The next one removes it,
// and nothing that only looks like it.
func TestAnUnfinishedCopyGoes(t *testing.T) {
	t.Parallel()
	l := newSettingsLab(t)
	path := l.write(t, ".claude.json", "{}\n")
	l.write(t, "..claude.json"+unfinishedMark+"0123456789abcdef", "{")
	other := l.write(t, "..claude.json"+unfinishedMark+"notes", "mine")
	l.set(t, place{kind: placeGroup, path: path}, valueThere)
	entries, err := os.ReadDir(l.dir)
	if err != nil || len(entries) != 2 || text(t, other) != "mine" {
		t.Fatalf("the folder holds %v, %v", entries, err)
	}
}

// After an interruption a person runs these commands.
func TestCommandsByHand(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not here")
	}
	l := newSettingsLab(t)
	const before = "{\n  \"a\": 1\n}\n"
	path := l.write(t, "it's.json", before)
	places := []place{{kind: placeGroup, path: path}, {kind: placeServer, path: path, id: "docs"}}
	l.set(t, places[0], valueThere)
	l.set(t, places[1], wanted(t, l.cat, "docs"))
	for _, p := range slices.Backward(places) {
		command := l.SetCommand(p.key(), contract.State{})
		if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", command).CombinedOutput(); err != nil { //nolint:gosec // the command under test
			t.Fatalf("%s: %v\n%s", command, err, out)
		}
		if got, err := l.Read(t.Context(), p.key()); err != nil || got.Value != valueNone {
			t.Fatalf("after %s: %q, %v", command, got.Value, err)
		}
	}
	if now, want := mustParse(t, path, text(t, path)).tree, mustParse(t, path, before).tree; !reflect.DeepEqual(now, want) {
		t.Errorf("the file holds %v, want %v", now, want)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the file: %v, %v", info, err)
	}

	// The program can have written into a file that was new. Then the file stays.
	file := place{kind: placeFile, path: path}
	command := l.SetCommand(file.key(), contract.State{})
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", command).CombinedOutput(); err == nil { //nolint:gosec // the command under test
		t.Errorf("%s ended without an error: %s", command, out)
	}
	if got := mustParse(t, path, text(t, path)).tree; len(got) != 1 {
		t.Errorf("the file with settings in it holds %v afterwards", got)
	}
	l.write(t, "it's.json", "{ }\n")
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", command).CombinedOutput(); err != nil || text(t, path) != "(absent)" { //nolint:gosec // the command under test
		t.Errorf("%s: %v\n%s\n%s", command, err, out, text(t, path))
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
		for id, out := range map[string]string{"docs": "url, serverUrl, type", "forge": "command, args, serverUrl, type"} {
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
				"change " + path + " in an editor", "directly below the line [mcp_servers." + id + "]", "if they are there: " + out + ".",
				"such as enabled or a time limit", "its tool tables", "that of the next server", "`wskit mcp verify`",
			} {
				if !strings.Contains(step, part) {
					t.Errorf("the step does not say %q:\n%s", part, step)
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
			for _, part := range []string{"change " + path + " in an editor", "Take out the table [mcp_servers." + id + "]", "starts with [mcp_servers." + id + ".", "Every other table stays, such as that of the next server"} {
				if !strings.Contains(step, part) {
					t.Errorf("the step does not say %q:\n%s", part, step)
				}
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
	if got := l.ByHand(place{kind: placeServer, path: filepath.Join(l.dir, "a.json"), id: "docs"}.key(), contract.State{}); got != "" {
		t.Errorf("a JSON file has a command, and also the step %q", got)
	}
	if got := l.ByHand(place{kind: placeServer, path: filepath.Join(l.dir, "a.toml"), id: "docs"}.key(), contract.State{Value: valueOther + "00"}); got != "" {
		t.Errorf("the step for a server that the kit does not know is %q", got)
	}
}

// After an undo that was cut, the commands put back what it took out, in the order
// of the message: what is in a file comes before the file and its folder.
func TestCommandsByHandPutBack(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not here")
	}
	l := newSettingsLab(t)
	docs := wanted(t, l.cat, "docs")
	folder := filepath.Join(l.dir, "it's")
	js := filepath.Join(folder, "a.json")
	for _, want := range []struct {
		p     place
		value string
	}{
		{place{kind: placeConnectors, path: js}, valueOn}, {place{kind: placeServer, path: js, id: "docs"}, docs},
		{place{kind: placeGroup, path: js}, valueThere}, {place{kind: placeFile, path: js}, valueThere},
		{place{kind: placeFolder, path: folder}, folderValue},
	} {
		for range 2 { // a second time changes nothing
			command := l.SetCommand(want.p.key(), contract.State{Value: want.value})
			if command == "" || strings.Contains(command, "\n") {
				t.Fatalf("the command for %s is %q, want one line", want.p.key(), command)
			}
			if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", command).CombinedOutput(); err != nil { //nolint:gosec // the command under test
				t.Fatalf("%s: %v\n%s", command, err, out)
			}
		}
	}
	for key, want := range map[contract.StateKey]string{
		place{kind: placeServer, path: js, id: "docs"}.key(): docs,
		place{kind: placeConnectors, path: js}.key():         valueOn,
		place{kind: placeFolder, path: folder}.key():         folderValue,
	} {
		if got, err := l.Read(t.Context(), key); err != nil || got.Value != want {
			t.Errorf("%s = %q, %v, want %q", key, got.Value, err, want)
		}
	}
	if info, err := os.Lstat(js); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%s: %v, %v", js, info, err)
	}
	if got := l.SetCommand(place{kind: placeServer, path: js, id: "docs"}.key(), contract.State{Value: valueOther + "00"}); got != "" {
		t.Errorf("the command for a server that the kit does not know is %q", got)
	}
}

// The command that puts a server back sets only what the kit writes. What a person
// added to the server stays, and so does the rest of the file.
func TestCommandsByHandKeepWhatAPersonAdded(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not here")
	}
	l := newSettingsLab(t)
	for name, tc := range map[string]struct{ before, want string }{
		".claude.json": {
			`{"mcpServers":{"docs":{"type":"stdio","command":"npx","args":["-y","@example/docs@1.0.0"],"env":{},"timeout":5},"mine":{"command":"x"}},"a":1}`,
			`{"mcpServers":{"docs":{"command":"npx","args":["-y","@example/docs@2.0.0"],"env":{},"timeout":5},"mine":{"command":"x"}},"a":1}`,
		},
		agyFile: {
			`{"mcpServers":{"docs":{"serverUrl":"https://old.example.com","disabled":true}}}`,
			`{"mcpServers":{"docs":{"command":"npx","args":["-y","@example/docs@2.0.0"],"disabled":true}}}`,
		},
	} {
		path := l.write(t, name, tc.before)
		p := place{kind: placeServer, path: path, id: "docs"}
		for range 2 { // a second time changes nothing
			command := l.SetCommand(p.key(), contract.State{Value: wanted(t, l.cat, "docs")})
			if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", command).CombinedOutput(); err != nil { //nolint:gosec // the command under test
				t.Fatalf("%s: %v\n%s", command, err, out)
			}
			if now, want := mustParse(t, path, text(t, path)).tree, mustParse(t, path, tc.want).tree; !reflect.DeepEqual(now, want) {
				t.Errorf("%s holds %v, want %v", name, now, want)
			}
		}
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
