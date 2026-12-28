package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// folderHome is a home folder with a state folder, without links above them.
func folderHome(t *testing.T) (home string, u *FolderUnit) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if u, err = NewFolderUnit(FolderOptions{Home: home, StateDir: state}); err != nil {
		t.Fatal(err)
	}
	return home, u
}

func keyOf(parts ...string) contract.StateKey { return contract.StateKey(filepath.Join(parts...)) }

func folderValue(t *testing.T, p *Folders, key contract.StateKey, want string) {
	t.Helper()
	if state, err := p.Read(t.Context(), key); err != nil || state.Value != want {
		t.Fatalf("%s = %q, %v, want %q", key, state.Value, err, want)
	}
}

func TestFolderPlanNamesEveryMissingFolder(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		in   map[contract.ConfigKey]string
		want []string
	}{
		"defaults":           {nil, []string{"workspace", "workspace/projects", "workspace/scratch"}},
		"a root further in":  {map[contract.ConfigKey]string{ConfigKeyRoot: "~/a/b", ConfigKeySubdirs: ""}, []string{"a", "a/b"}},
		"a folder in others": {map[contract.ConfigKey]string{ConfigKeySubdirs: "x/y"}, []string{"workspace", "workspace/x", "workspace/x/y"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, u := folderHome(t)
			p, err := u.Plan(t.Context(), contract.Inputs{Config: tc.in})
			if err != nil || len(p.BlockedBy) != 0 {
				t.Fatalf("plan = %+v, %v", p, err)
			}
			var made []string
			for _, ch := range p.Changes[1:] { // the first one is the record
				rel, err := filepath.Rel(home, strings.TrimPrefix(ch.Target, "folder:"))
				if err != nil || ch.Action != contract.ActionCreate {
					t.Fatalf("change %+v, %v", ch, err)
				}
				made = append(made, rel)
			}
			if !slices.Equal(made, tc.want) {
				t.Fatalf("folders = %q, want %q", made, tc.want)
			}
			desc, err := u.Describe(t.Context())
			if err != nil || len(desc.OwnedStateKeys) != len(tc.want) {
				t.Fatalf("declared %q, %v, want %d folders", desc.OwnedStateKeys, err, len(tc.want))
			}
		})
	}
}

func TestFolderPlanIsBlocked(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prepare func(home string) error
		root    string
		want    string
	}{
		"a file":            {func(home string) error { return os.WriteFile(filepath.Join(home, "work"), nil, 0o600) }, "~/work", "is not a folder"},
		"a link":            {func(home string) error { return os.Symlink("state", filepath.Join(home, "work")) }, "~/work", "is a link"},
		"behind a link":     {func(home string) error { return os.Symlink("state", filepath.Join(home, "work")) }, "~/work/deep", "is behind a link"},
		"not absolute":      {nil, "work", "must be an absolute path"},
		"out of the folder": {nil, "~/../work", "must not contain '..'"},
		"a damaged record": {func(home string) error {
			return os.WriteFile(filepath.Join(home, "state", RecordFilename), []byte("subdirs = []\nroot = made-up-password\n"), 0o600)
		}, "", RecordFilename + ", line 2 has an error"},
		"a record with another folder": {func(home string) error {
			return os.WriteFile(filepath.Join(home, "state", RecordFilename), []byte("root = \"/lab\"\nsubdirs = [\"/made-up-password\"]\n"), 0o600)
		}, "", RecordFilename + " names a folder that wskit cannot use"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, u := folderHome(t)
			if tc.prepare != nil {
				if err := tc.prepare(home); err != nil {
					t.Fatal(err)
				}
			}
			// The journal knows the record, so that its content is looked at.
			u.SetLast(&contract.Receipt{Changes: []contract.AppliedChange{{Change: contract.Change{Target: filepath.Join(home, "state", RecordFilename)}}}}, nil)
			in := contract.Inputs{}
			if tc.root != "" {
				in.Config = map[contract.ConfigKey]string{ConfigKeyRoot: tc.root}
			}
			p, err := u.Plan(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(p.BlockedBy, "; ")
			if !strings.Contains(got, tc.want) || len(p.Changes) != 0 {
				t.Fatalf("blocked by %q with %d changes, want %q", got, len(p.Changes), tc.want)
			}
			if strings.Contains(got, "made") {
				t.Fatalf("the message repeats what the record holds: %q", got)
			}
			if err := u.Apply(t.Context(), nil, p); !errors.Is(err, ErrPlanBlocked) {
				t.Fatalf("apply of a blocked plan = %v", err)
			}
		})
	}
}

func TestRecordedFolders(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	record := filepath.Join(state, RecordFilename)
	wrote := folderRecord{Root: "/lab", Subdirs: []string{"a", "b/c"}}.render()
	// The runs made one of these folders and one more. The others were there before.
	there := digestBytes([]byte(folderThere))
	last := &contract.Receipt{Changes: []contract.AppliedChange{
		{Change: contract.Change{Target: folderLabel("/lab/a"), After: there}},
		{Change: contract.Change{Target: folderLabel("/lab/first"), After: there}},
		{Change: contract.Change{Target: record, After: digestBytes(wrote)}},
	}}
	for _, tc := range []struct {
		name string
		data []byte
		last *contract.Receipt
		want []string
		err  error
	}{
		{"nothing was applied", nil, nil, nil, nil},
		{"as the last apply left it", wrote, last, []string{"/lab", "/lab/a", "/lab/b/c", "/lab/first"}, nil},
		{"the record is gone", nil, last, []string{"/lab/a", "/lab/first"}, ErrRecordChanged},
		{"the record names other folders", folderRecord{Root: "/lab"}.render(), last, []string{"/lab/a", "/lab/first"}, ErrRecordChanged},
		{"the journal knows of no apply", wrote, nil, nil, ErrRecordChanged},
	} {
		if err := os.RemoveAll(record); err != nil {
			t.Fatal(err)
		}
		if tc.data != nil {
			if err := os.WriteFile(record, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := RecordedFolders(state, tc.last, nil); !errors.Is(err, tc.err) || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, %v, want %q, %v", tc.name, got, err, tc.want, tc.err)
		}
	}
	// The last loop left a record that no apply knows. An undo can have left it.
	if got, err := RecordedFolders(state, nil, []string{record}); !errors.Is(err, ErrRecordChanged) || !strings.Contains(err.Error(), "an earlier undo left "+record) || len(got) != 0 {
		t.Errorf("a record that an undo left: %q, %v", got, err)
	}
	// A link is not what the apply left, whatever it leads to.
	same := filepath.Join(t.TempDir(), "same")
	if err := os.WriteFile(same, wrote, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"a link to the same contents": same, "a link to nothing": same + "-gone"} {
		if err := os.RemoveAll(record); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, record); err != nil {
			t.Fatal(err)
		}
		if got, err := RecordedFolders(state, last, nil); !errors.Is(err, ErrRecordChanged) || !strings.Contains(err.Error(), "is a symlink") || !slices.Equal(got, []string{"/lab/a", "/lab/first"}) {
			t.Errorf("%s: %q, %v", name, got, err)
		}
		if got, err := RecordedFolders(state, nil, nil); !errors.Is(err, ErrRecordChanged) || len(got) != 0 {
			t.Errorf("%s, and no journal: %q, %v", name, got, err)
		}
	}
}

// A folder with something in it is never removed, and a link is never followed.
func TestFoldersRemoveOnlyWhatIsEmpty(t *testing.T) {
	t.Parallel()
	home, _ := folderHome(t)
	p := NewFolders()
	outer, inner := keyOf(home, "outer"), keyOf(home, "outer", "inner")
	folderValue(t, p, outer, folderAbsent)
	folderValue(t, p, inner, folderAbsent)
	before, err := p.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	there := contract.State{Value: folderThere}
	for _, key := range []contract.StateKey{outer, inner} {
		if err := p.Write(t.Context(), key, there); err != nil {
			t.Fatal(err)
		}
		folderValue(t, p, key, folderThere)
	}
	if info, err := os.Stat(string(inner)); err != nil || info.Mode().Perm() != dirPerm {
		t.Fatalf("the new folder: %v, %v", info, err)
	}
	keeps := func(key contract.StateKey, gone []contract.StateKey, want bool) {
		t.Helper()
		if reason, err := p.KeepReason(t.Context(), key, contract.State{}, gone); err != nil || (reason != "") != want {
			t.Fatalf("%s with %q gone: %q, %v, want a reason: %t", key, gone, reason, err, want)
		}
	}
	keeps(outer, nil, true)
	keeps(outer, []contract.StateKey{inner}, false)
	if err := p.Write(t.Context(), outer, contract.State{}); err == nil {
		t.Fatal("a folder with something in it was removed")
	}

	// The saved state brings both back to where nothing was, but not a file.
	file := filepath.Join(string(inner), "notes")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	keeps(inner, nil, true)
	if err := p.Restore(t.Context(), before); err != nil {
		t.Fatal(err)
	}
	folderValue(t, p, inner, folderThere)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := p.Restore(t.Context(), before); err != nil {
		t.Fatal(err)
	}
	folderValue(t, p, outer, folderAbsent)

	if err := os.Symlink("state", string(outer)); err != nil {
		t.Fatal(err)
	}
	folderValue(t, p, outer, folderOther)
	folderValue(t, p, inner, folderOther)
	keeps(outer, nil, true)
	for _, key := range []contract.StateKey{outer, inner} {
		for _, want := range []contract.State{there, {}} {
			if err := p.Write(t.Context(), key, want); !errors.Is(err, ErrPlanDrifted) {
				t.Errorf("write %q through a link to %s = %v", want.Value, key, err)
			}
		}
	}
}

// The commands that a message shows do what they say, for any name.
func TestFolderCommands(t *testing.T) {
	t.Parallel()
	home, _ := folderHome(t)
	p := NewFolders()
	key := keyOf(home, "it's $HOME", "in here")
	run := func(want contract.State) error {
		return exec.CommandContext(t.Context(), "/bin/sh", "-c", p.SetCommand(key, want)).Run() //nolint:gosec // the command under test
	}
	if err := run(contract.State{Value: folderThere}); err != nil {
		t.Fatal(err)
	}
	folderValue(t, p, key, folderThere)
	if err := run(contract.State{}); err != nil {
		t.Fatal(err)
	}
	folderValue(t, p, key, folderAbsent)
	if got := p.SetCommand(key, contract.State{Value: "other"}); got != "" {
		t.Errorf("a command for a value that no folder has: %q", got)
	}
}

func TestFolderSnapshotsAreChecked(t *testing.T) {
	t.Parallel()
	p := NewFolders()
	for _, data := range []string{"", "{}", `{"version":2,"folders":{}}`, `{"version":1,"folders":{},"more":1}`} {
		if _, err := p.SavedValues([]byte(data)); !errors.Is(err, platform.ErrCorruptSnapshot) {
			t.Errorf("%q = %v, want ErrCorruptSnapshot", data, err)
		}
	}
	if err := p.Restore(t.Context(), contract.Snapshot{Provider: "other"}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Errorf("the snapshot of another provider = %v", err)
	}
}
