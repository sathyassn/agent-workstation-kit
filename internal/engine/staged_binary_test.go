package engine

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func TestCheckStagedBinary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, dir, file string) string
		want  error
	}{
		{name: "trusted"},
		{name: "non-root owner", want: platform.ErrUntrustedBinary},
		{name: "group-writable file", setup: stagedMode(0o720, false), want: platform.ErrUntrustedBinary},
		{name: "other-writable file", setup: stagedMode(0o702, false), want: platform.ErrUntrustedBinary},
		{name: "group-writable directory", setup: stagedMode(0o720, true), want: platform.ErrUntrustedBinary},
		{name: "other-writable directory", setup: stagedMode(0o702, true), want: platform.ErrUntrustedBinary},
		{name: "non-executable file", setup: stagedMode(0o600, false), want: platform.ErrUntrustedBinary},
		{name: "directory in place of file", setup: func(_ *testing.T, dir, _ string) string {
			return dir
		}, want: platform.ErrUntrustedBinary},
		{name: "symlink at file", setup: func(t *testing.T, dir, file string) string {
			return stagedSymlink(t, file, filepath.Join(dir, "linked-wskit"))
		}, want: unix.ELOOP},
		{name: "symlink at parent", setup: func(t *testing.T, dir, file string) string {
			link := stagedSymlink(t, dir, filepath.Join(filepath.Dir(dir), "linked-bin"))
			return filepath.Join(link, filepath.Base(file))
		}, want: platform.ErrPathLink},
		{name: "missing file", setup: func(_ *testing.T, dir, _ string) string {
			return filepath.Join(dir, "missing")
		}, want: fs.ErrNotExist},
		{name: "macOS write ACL", setup: func(t *testing.T, _, file string) string {
			if runtime.GOOS != "darwin" {
				t.Skip("extended macOS ACLs are available only on macOS")
			}
			// #nosec G204 -- fixed system tool modifying a test fixture.
			out, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", "everyone allow write", file).CombinedOutput()
			if err != nil {
				t.Fatalf("cannot set a macOS write ACL on the test file: %v %s", err, out)
			}
			return file
		}, want: platform.ErrUntrustedBinary},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "bin")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "wskit")
			if err := os.WriteFile(file, nil, 0o700); err != nil { //nolint:gosec // the staged binary under test must be executable
				t.Fatal(err)
			}
			if tc.setup != nil {
				file = tc.setup(t, dir, file)
			}
			owner := uint32(os.Geteuid()) //nolint:gosec // OS user IDs are non-negative uint32 values.
			fileOwner := owner
			if tc.name == "non-root owner" {
				if owner == 0 {
					t.Skip("this case needs a file owned by the non-root test user")
				}
				fileOwner = 0
			}
			err = checkStagedBinary(file, func(fd int, name string, fileType uint32) error {
				// The host's temporary-directory ancestors can be shared and
				// writable. Walk them as usual and check metadata in the fixture.
				if name != root && !strings.HasPrefix(name, root+string(os.PathSeparator)) {
					return nil
				}
				if fileType == unix.S_IFREG {
					return checkStagedMode(fd, name, fileType, fileOwner)
				}
				return checkStagedMode(fd, name, fileType, owner)
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("staged binary check returned %v, want %v", err, tc.want)
			}
		})
	}
}

func stagedMode(mode fs.FileMode, dirMode bool) func(*testing.T, string, string) string {
	return func(t *testing.T, dir, file string) string {
		t.Helper()
		path := file
		if dirMode {
			path = dir
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return file
	}
}

func stagedSymlink(t *testing.T, target, link string) string {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}
