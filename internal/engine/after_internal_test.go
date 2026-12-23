package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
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
			e := &Engine{opts: Options{Root: root}}
			after := []ManifestEntry{{
				Path: path, Kind: KindFile, Mode: 0o600, UID: os.Getuid(), GID: fileGID(t, target), Digest: digest(owned),
			}}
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

// TestFailedFolderSyncKeepsRename: a write whose folder sync fails has still
// replaced the file. When a later write is announced and fails before its
// rename, a restore must know the file as it is on disk.
func TestFailedFolderSyncKeepsRename(t *testing.T) {
	const path = "/etc/file"
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{RunID: "run"}
	e := &Engine{opts: Options{Root: root, JournalDir: filepath.Join(root, "journal")}}
	for _, dir := range []string{filepath.Join(root, "etc"), e.backupDir(m.RunID)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	after := e.newAfter(m)
	write := func(content string, breaks func(parent, *fileSpec)) error {
		p, err := e.openParent(e.real(path))
		if err != nil {
			t.Fatal(err)
		}
		defer p.close()
		spec := fileSpec{data: []byte(content), perm: 0o600}
		after.track(&spec, path)
		breaks(p, &spec)
		return e.atomicWriteAt(p, spec)
	}
	refused := errors.New("refused before the rename")
	if err := write("first\n", func(parent, *fileSpec) {}); err != nil {
		t.Fatal(err)
	}
	if err := write("second\n", func(p parent, spec *fileSpec) {
		// A closed folder cannot be synced.
		renamed := spec.renamed
		spec.renamed = func() {
			renamed()
			_ = p.dir.Close()
		}
	}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("second write = %v, want a failed folder sync", err)
	}
	if err := write("third\n", func(_ parent, spec *fileSpec) {
		spec.beforeRename = func() error { return refused }
	}); !errors.Is(err, refused) {
		t.Fatalf("third write = %v, want it refused before the rename", err)
	}
	live, err := e.liveTarget(path)
	if err != nil || live.Digest != digest([]byte("second\n")) {
		t.Fatalf("file = %+v, %v; want the second content", live, err)
	}
	if !matchesAny(after.current(path), live) {
		t.Fatalf("the run does not know its own file: %+v", after.current(path))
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
