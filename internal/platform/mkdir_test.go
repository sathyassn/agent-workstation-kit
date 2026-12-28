package platform

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

const testDirName = "kit"

func openTestParent(t *testing.T) *os.File {
	t.Helper()
	parent, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open parent: %v", err)
	}
	t.Cleanup(func() { _ = parent.Close() })
	return parent
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != want {
		t.Errorf("%s is %v, want a folder with mode %#o", filepath.Base(path), info.Mode(), want)
	}
}

// assertOnlyEntry checks that no private folder was left beside name.
func assertOnlyEntry(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != name {
		t.Errorf("entries = %v, want only %q", entries, name)
	}
}

// TestCreateDirInterruptedBeforeModeIsSet stops the first run right after its
// mkdir, as a kill would: the panic skips all later steps. The next run must
// not find a folder with the wrong mode and accept it. The umask is
// process-wide, so this test is not parallel.
func TestCreateDirInterruptedBeforeModeIsSet(t *testing.T) {
	parent := openTestParent(t)
	place := filepath.Join(parent.Name(), testDirName)

	old := unix.Umask(0o077)
	defer unix.Umask(old)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the first run was not interrupted")
			}
		}()
		_ = createDir(parent, testDirName, 0o755, func() { panic("interrupted") })
	}()
	if _, err := os.Lstat(place); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the interrupted run left something in the place: lstat err = %v", err)
	}

	if err := CreateDir(parent, testDirName, 0o755); err != nil {
		t.Fatalf("run after the interruption: %v", err)
	}
	assertMode(t, place, 0o755)
}

// TestCreateDirLeavesNothingWhenModeCannotBeSet uses a umask that closes the
// new folder even to its owner. An account other than root then cannot open
// it to set the mode. The run fails, and a later run starts clean.
func TestCreateDirLeavesNothingWhenModeCannotBeSet(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open the folder whatever its mode")
	}
	parent := openTestParent(t)

	old := unix.Umask(0o777)
	err := CreateDir(parent, testDirName, 0o755)
	unix.Umask(old)
	if !errors.Is(err, unix.EACCES) {
		t.Errorf("CreateDir under umask 0777 = %v, want EACCES", err)
	}
	entries, err := os.ReadDir(parent.Name())
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("entries = %v, want none", entries)
	}
	if err := CreateDir(parent, testDirName, 0o755); err != nil {
		t.Fatalf("run after the failure: %v", err)
	}
	assertMode(t, filepath.Join(parent.Name(), testDirName), 0o755)
}

// TestCreateDirDropsInheritedSetgid creates a folder in a parent with the
// setgid bit. Linux gives that bit to each new folder inside. The new folder
// must have only the permission bits asked for, because release staging
// refuses special bits. macOS passes on the group without the bit.
func TestCreateDirDropsInheritedSetgid(t *testing.T) {
	t.Parallel()
	parent := openTestParent(t)
	// Only a member of the folder's group may set the bit.
	if err := parent.Chown(-1, os.Getegid()); err != nil {
		t.Fatalf("chown parent: %v", err)
	}
	if err := parent.Chmod(0o755 | os.ModeSetgid); err != nil {
		t.Fatalf("chmod parent: %v", err)
	}
	info, err := parent.Stat()
	if err != nil {
		t.Fatalf("stat parent: %v", err)
	}
	if info.Mode()&os.ModeSetgid == 0 {
		// Linux must run this case. Elsewhere the bit is not inherited, and a
		// sandbox can drop it from the parent without an error.
		if runtime.GOOS == "linux" {
			t.Fatalf("parent is %v, want the setgid bit", info.Mode())
		}
		t.Skipf("the system did not keep the setgid bit on the parent (%v)", info.Mode())
	}

	if err := CreateDir(parent, testDirName, 0o755); err != nil {
		t.Fatalf("CreateDir: %v", err)
	}
	info, err = os.Lstat(filepath.Join(parent.Name(), testDirName))
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if want := os.ModeDir | 0o755; info.Mode() != want {
		t.Errorf("new folder is %v, want %v", info.Mode(), want)
	}
}

// TestCreateDirRefusesFileOrLinkInPlace covers an entry that was there before
// the call and one that appears during it. Neither is replaced or followed.
func TestCreateDirRefusesFileOrLinkInPlace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		put  func(place string) error
		want os.FileMode
	}{
		{name: "file", put: func(place string) error { return os.WriteFile(place, []byte("mine"), 0o600) }, want: 0},
		{name: "link to a folder", put: func(place string) error { return os.Symlink(os.TempDir(), place) }, want: os.ModeSymlink},
	} {
		for _, during := range []bool{false, true} {
			name := tc.name + " before the call"
			if during {
				name = tc.name + " during the call"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				parent := openTestParent(t)
				place := filepath.Join(parent.Name(), testDirName)
				put := func() {
					if err := tc.put(place); err != nil {
						t.Errorf("put the entry in place: %v", err)
					}
				}
				var hook func()
				if during {
					hook = put
				} else {
					put()
				}
				if err := createDir(parent, testDirName, 0o755, hook); !errors.Is(err, ErrPathLink) {
					t.Errorf("createDir = %v, want ErrPathLink", err)
				}
				info, err := os.Lstat(place)
				if err != nil {
					t.Fatalf("lstat: %v", err)
				}
				if info.Mode().Type() != tc.want {
					t.Errorf("the entry changed to %v", info.Mode())
				}
				assertOnlyEntry(t, parent.Name(), testDirName)
			})
		}
	}
}

// TestCreateDirKeepsFolderMadeMeanwhile lets another process win the race. Its
// folder keeps its mode and content, and only the private folder is removed.
func TestCreateDirKeepsFolderMadeMeanwhile(t *testing.T) {
	t.Parallel()
	parent := openTestParent(t)
	place := filepath.Join(parent.Name(), testDirName)
	err := createDir(parent, testDirName, 0o755, func() {
		if err := os.Mkdir(place, 0o700); err != nil {
			t.Errorf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(place, "theirs"), nil, 0o600); err != nil {
			t.Errorf("write: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("createDir: %v", err)
	}
	assertMode(t, place, 0o700)
	assertOnlyEntry(t, parent.Name(), testDirName)
	assertOnlyEntry(t, place, "theirs")
}
