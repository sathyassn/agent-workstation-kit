package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// TestRestoreOneLink: a saved link comes back only over a state the run
// recorded. The caller gives the states, here as after a crash.
func TestRestoreOneLink(t *testing.T) {
	const path = "/etc/link"
	owned := []byte("written by the run\n")
	tests := []struct {
		name  string
		place func(target string) error
		want  string
		left  bool
	}{
		{"unchanged link", func(p string) error { return os.Symlink("old", p) }, "old", false},
		{"link changed by a person", func(p string) error { return os.Symlink("new", p) }, "new", true},
		{"file written by the run", func(p string) error { return os.WriteFile(p, owned, 0o600) }, "old", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, "etc"), 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, path)
			if err := tc.place(target); err != nil {
				t.Fatal(err)
			}
			e := &Engine{opts: Options{Root: root, JournalDir: filepath.Join(root, "journal")}}
			m := &Manifest{RunID: "run", Unit: "unit"}
			if err := os.MkdirAll(e.backupDir(m.RunID), 0o700); err != nil {
				t.Fatal(err)
			}
			after := e.newAfter(m)
			if err := errors.Join(after.add(ManifestEntry{
				Path: path, Kind: KindFile, Mode: 0o600, UID: os.Getuid(), GID: fileGID(t, target), Digest: digest(owned),
			}), after.place(path)); err != nil {
				t.Fatal(err)
			}
			left, err := e.restoreOne(t.TempDir(), ManifestEntry{Path: path, Kind: KindSymlink, Link: "old"}, after)
			if err != nil || (left != nil) != tc.left {
				t.Fatalf("restoreOne = %+v, %v; want left = %v", left, err, tc.left)
			}
			if got, err := os.Readlink(target); err != nil || got != tc.want {
				t.Fatalf("link = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func fileGID(t *testing.T, path string) int {
	t.Helper()
	p, err := openParent(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	st, err := p.lstat()
	if err != nil {
		t.Fatal(err)
	}
	return int(st.Gid)
}

// The order of the first writes decides only about files that the run wrote. The
// first version of the record proves no order, and a damaged record is refused
// before anybody asks for one.
func TestEntriesInWriteOrder(t *testing.T) {
	entries := func(names ...string) []ManifestEntry {
		var out []ManifestEntry
		for _, name := range names {
			en := ManifestEntry{Path: "/" + name, Kind: KindFile}
			if name == "made" {
				en.Kind = KindCreated
			}
			out = append(out, en)
		}
		return out
	}
	wrote := func(names ...string) []fileAfter {
		var out []fileAfter
		for _, name := range names {
			out = append(out, fileAfter{Path: "/" + name, States: []fileState{{Kind: KindFile}}})
		}
		return out
	}
	backup := entries("a", "b", "c", "d", "made")
	for name, tc := range map[string]struct {
		record runAfter
		want   []ManifestEntry
	}{
		"all written":          {runAfter{Version: afterVersion, Files: wrote("c", "a", "d", "b")}, entries("c", "a", "d", "b", "made")},
		"some written":         {runAfter{Version: afterVersion, Files: wrote("d", "made", "a")}, entries("d", "b", "c", "a", "made")},
		"left, never written":  {runAfter{Version: afterVersion, Files: append(wrote("d", "b"), fileAfter{Path: "/a", Left: true})}, entries("a", "d", "c", "b", "made")},
		"nothing written":      {runAfter{Version: afterVersion}, backup},
		"the first version":    {runAfter{Version: afterVersionFirst, Files: wrote("c", "a", "d", "b")}, backup},
		"a file not backed up": {runAfter{Version: afterVersion, Files: wrote("other", "b", "a")}, entries("b", "a", "c", "d", "made")},
	} {
		got := tc.record.inWriteOrder(backup)
		if !slices.EqualFunc(got, tc.want, func(a, b ManifestEntry) bool { return a.Path == b.Path && a.Kind == b.Kind }) {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
	if !slices.EqualFunc(backup, entries("a", "b", "c", "d", "made"), func(a, b ManifestEntry) bool { return a.Path == b.Path }) {
		t.Error("the backup itself changed its order")
	}
}

// TestFailedFolderSyncProvesNothing: a write whose folder sync fails has
// replaced the file, but a power cut could take that back. It is not finished.
func TestFailedFolderSyncProvesNothing(t *testing.T) {
	const path = "/etc/file"
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{RunID: "run", Unit: contract.UnitBrowserTunnel}
	e := &Engine{opts: Options{Root: root, JournalDir: filepath.Join(root, "journal")}}
	for _, dir := range []string{filepath.Join(root, "etc"), e.backupDir(m.RunID)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	after := e.newAfter(m)
	write := func(content string) error {
		p, err := e.openParent(e.real(path))
		if err != nil {
			t.Fatal(err)
		}
		defer p.close()
		spec := fileSpec{data: []byte(content), perm: 0o600}
		after.track(&spec, path)
		return e.atomicWriteAt(p, spec)
	}
	proven := func(content string, want bool) {
		t.Helper()
		live, err := e.liveTarget(path)
		if err != nil || live.Digest != digest([]byte(content)) {
			t.Fatalf("file = %+v, %v; want %q", live, err, content)
		}
		stored, err := e.readAfter(m)
		if err != nil {
			t.Fatal(err)
		}
		if after.owns(live) != want || stored.owns(live) != want {
			t.Fatalf("%q proven: %t in memory, %t in the journal, want %t", content, after.owns(live), stored.owns(live), want)
		}
	}
	if err := write("first\n"); err != nil {
		t.Fatal(err)
	}
	proven("first\n", true)
	refused := errors.New("the folder cannot be synced")
	e.opts.failSync = func(dir string) error {
		if dir == filepath.Dir(e.real(path)) {
			return refused
		}
		return nil
	}
	if err := write("second\n"); !errors.Is(err, refused) {
		t.Fatalf("second write = %v, want a failed folder sync", err)
	}
	proven("second\n", false)
	e.opts.failSync = nil
	if err := write("third\n"); err != nil {
		t.Fatal(err)
	}
	proven("third\n", true)
}

// savingReader lets somebody save path by rename during the nth read of it.
type savingReader struct {
	osMetadataOps
	path string
	nth  int
	save func()
}

func (r *savingReader) Read(f *os.File) (FileMetadata, error) {
	meta, err := r.osMetadataOps.Read(f)
	if f.Name() == r.path {
		if r.nth--; r.nth == 0 {
			r.save()
		}
	}
	return meta, err
}

// TestSaveDuringTheRead: an editor saves by renaming a new file over the old
// one. A read that began before still sees the old file, so what was read is
// not what is at the path.
func TestSaveDuringTheRead(t *testing.T) {
	const path = "/etc/file"
	before := map[string]ManifestEntry{
		"removed":     {Path: path, Kind: KindAbsent},
		"put back":    {Path: path, Kind: KindFile, Mode: 0o600, UID: os.Getuid(), Digest: digest([]byte("before\n")), Data: "0"},
		"put back ln": {Path: path, Kind: KindSymlink, Link: "old"},
	}
	for name, en := range before {
		// The restore of a run reads the target twice, an undo once.
		for _, nth := range []int{0, 1, 2} {
			if nth == 0 && en.Kind == KindSymlink {
				continue // an undo has no links
			}
			t.Run(fmt.Sprintf("%s, read %d", name, nth), func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(root, path)
				e := &Engine{opts: Options{Root: root, JournalDir: filepath.Join(root, "journal")}}
				m := &Manifest{RunID: "run", Unit: "unit"}
				for _, dir := range []string{filepath.Dir(target), e.backupDir(m.RunID)} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				put := func(name, content string) {
					if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				put(target, "kit\n")
				put(filepath.Join(e.backupDir(m.RunID), "0"), "before\n")
				en := en
				en.GID = fileGID(t, target)
				live, err := e.look(path)
				if err != nil {
					t.Fatal(err)
				}
				after := e.newAfter(m)
				if err := errors.Join(after.add(live), after.place(path)); err != nil {
					t.Fatal(err)
				}
				reader := &savingReader{path: target, nth: max(nth, 1), save: func() {
					put(target+".new", "saved by a person\n")
					if err := os.Rename(target+".new", target); err != nil {
						t.Fatal(err)
					}
				}}
				e.opts.metaOps = reader
				if nth == 0 {
					took, err := e.putExact(m.RunID, live, en, []byte("before\n"), nil)
					if took || !errors.Is(err, errEditedMeanwhile) {
						t.Errorf("putExact = %t, %v; want the file left", took, err)
					}
				} else if left, err := e.restoreOne(e.backupDir(m.RunID), en, after); err != nil || left == nil {
					t.Errorf("restoreOne = %+v, %v; want the file left", left, err)
				}
				if reader.nth > 0 {
					t.Fatal("nobody saved the file")
				}
				if data, err := os.ReadFile(target); err != nil || string(data) != "saved by a person\n" {
					t.Fatalf("the saved file is lost: %q, %v", data, err)
				}
			})
		}
	}
}

// TestMatchesTargetIgnoresSystemAttributes: attributes that the system sets
// by itself do not make a file foreign; any other attribute does.
func TestMatchesTargetIgnoresSystemAttributes(t *testing.T) {
	want := ManifestEntry{Path: "/f", Kind: KindFile, Digest: digest(nil), XattrsStatus: MetadataCaptured, ACLStatus: MetadataCaptured}
	for name, same := range map[string]bool{
		xattrLastUsedDate: true, xattrSecurityPrefix + "selinux": true, "user.note": false,
	} {
		cur := want
		cur.Xattrs = []XattrEntry{{Name: []byte(name), Value: []byte("x")}}
		if matchesTarget(want, cur) != same {
			t.Errorf("attribute %s: match = %v, want %v", name, !same, same)
		}
	}
	other := want
	other.ACL = &FileACL{Kind: ACLKindLinuxPOSIX, Access: []byte("x")}
	if matchesTarget(want, other) {
		t.Error("a changed ACL counts as unchanged")
	}
}

// TestExitCodeOfFilesLeft: a real restore failure keeps exit 4 also when files
// were left.
func TestExitCodeOfFilesLeft(t *testing.T) {
	left := &FilesLeftError{Files: []LeftFile{{Path: "/f"}}}
	if got := ExitCode(errors.Join(ErrTargetChanged, left)); got != 1 {
		t.Errorf("files left: exit %d, want 1", got)
	}
	if got := ExitCode(errors.Join(ErrRestoreFailed, left)); got != 4 {
		t.Errorf("restore failed: exit %d, want 4", got)
	}
	if (&FilesLeftError{}).orNil() != nil || (*FilesLeftError)(nil).orNil() != nil {
		t.Error("an empty list is an error")
	}
}

// TestFileBackInWordsOnly: a left file gets no command, because the file can change before
// somebody types it and a copy brings back no access list or security label. The words
// say to look for a link first, then name the saved copy, the place, the owner and the
// mode. They promise no restore by wskit, which this version does not do.
func TestFileBackInWordsOnly(t *testing.T) {
	plain := ManifestEntry{Path: "/etc/f", Kind: KindFile, Mode: 0o640, UID: 0, GID: 4}
	acl := plain
	acl.ACLStatus, acl.ACL = MetadataCaptured, &FileACL{Kind: ACLKindLinuxPOSIX, Access: []byte{2, 0, 0, 0}}
	xattr := plain
	xattr.XattrsStatus, xattr.Xattrs = MetadataCaptured, []XattrEntry{{Name: []byte("user.mine"), Value: []byte("1")}}
	label := plain
	label.XattrsStatus, label.Xattrs = MetadataCaptured, []XattrEntry{{Name: []byte("security.selinux"), Value: []byte("x")}}
	used := plain
	used.XattrsStatus, used.Xattrs = MetadataCaptured, []XattrEntry{{Name: []byte(xattrLastUsedDate), Value: []byte("x")}}
	for name, tc := range map[string]struct {
		en   ManifestEntry
		more bool // it names the access list and the attributes
	}{
		"plain": {plain, false}, "access list": {acl, true}, "attribute": {xattr, true}, "security label": {label, true}, "date of last use": {used, false},
	} {
		byHand := byHandBack(tc.en, ManifestEntry{Path: "/etc/f", Kind: KindFile}, "/s")
		if !strings.HasPrefix(byHand, "look first whether /etc/f is a link or a folder. If it is, stop and copy nothing. Otherwise copy /s to /etc/f, with the owner 0:4 and the mode 0640") ||
			strings.Contains(byHand, "resume") {
			t.Errorf("%s: by hand %q", name, byHand)
		}
		if got := strings.Contains(byHand, "access list"); got != tc.more {
			t.Errorf("%s: names the access list = %t: %q", name, got, byHand)
		}
	}
	if byHand := byHandBack(ManifestEntry{Path: "/etc/new", Kind: KindAbsent}, ManifestEntry{}, ""); !strings.HasPrefix(byHand, "remove /etc/new, which was not there before.") {
		t.Errorf("absent: %q", byHand)
	}
	if byHand := byHandBack(ManifestEntry{Path: "/etc/link", Kind: KindSymlink}, ManifestEntry{}, "/s"); byHand != "" {
		t.Errorf("a link that was there before: %q", byHand)
	}
	// A target that is a link now gets no step, only the link and its target.
	byHand := byHandBack(plain, ManifestEntry{Path: "/etc/f", Kind: KindSymlink, Link: "/srv/lab/f"}, "/s")
	if byHand != "/etc/f is a link to /srv/lab/f now. wskit gives no step to copy or change anything through it. Decide yourself what belongs at /etc/f." {
		t.Errorf("a link now: %q", byHand)
	}
	// The preview of the way back says the same, and shows no command.
	target := (&Engine{}).fileTarget("run-1", ManifestEntry{Path: "/etc/f", Kind: KindFile}, acl)
	if target.Command != "" || !strings.Contains(target.WayBack(), "is a link or a folder. If it is, stop") || strings.Contains(target.WayBack(), "run: ") {
		t.Errorf("target = %+v, way back %q", target, target.WayBack())
	}
}

// Only an administrator changes the settings of an administrator part, so a shown
// command has sudo. The commands of an account stay as they are.
func TestCommandsForAdministratorsHaveSudo(t *testing.T) {
	const command = "systemctl enable ssh.socket"
	for scope, want := range map[contract.Scope]string{contract.ScopeRoot: "sudo " + command, contract.ScopeUser: command} {
		left := &FilesLeftError{Files: []LeftFile{{Path: "ssh.socket", Command: command}, {Path: "/etc/f", ByHand: "copy"}}}
		left.forScope(scope)
		if got := left.Files[0].Command; got != want {
			t.Errorf("command for %s = %s\nwant %s", scope, got, want)
		}
		if got := left.Files[1].Command; got != "" {
			t.Errorf("a file got a command for %s: %s", scope, got)
		}
	}
}
