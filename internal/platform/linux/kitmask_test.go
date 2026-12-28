package linux_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// underRoot puts every path of the machine under one test folder.
type underRoot string

func (r underRoot) Path(p string) string { return filepath.Join(string(r), p) }

// TestKitMaskedNeedsInodeAndNanoseconds: a mask counts as the kit's only when its
// record names the inode and the change time to the nanosecond, and both fit. A record
// with the inode alone, or with the time in whole seconds as earlier versions wrote it,
// proves nothing.
func TestKitMaskedNeedsInodeAndNanoseconds(t *testing.T) {
	t.Parallel()
	root := underRoot(t.TempDir())
	link := root.Path(filepath.Join(linux.UnitFolder, "ssh.socket"))
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil { //nolint:gosec // a folder of the test
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", link); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(link, &st); err != nil {
		t.Fatal(err)
	}
	changed := time.Unix(st.Ctim.Unix())
	full := changed.Format(linux.MaskTimeLayout)
	other := changed.Add(time.Nanosecond).Format(linux.MaskTimeLayout)
	record := root.Path(filepath.Join(linux.KitMaskDir, "ssh.socket"))
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		text string
		kits bool
	}{
		"inode and time":          {fmt.Sprintf("%d\n%s\n", st.Ino, full), true},
		"inode alone":             {fmt.Sprintf("%d\n", st.Ino), false},
		"earlier form in seconds": {fmt.Sprintf("%d %d\n", st.Ino, st.Ctim.Sec), false},
		"time in seconds":         {fmt.Sprintf("%d\n%s\n", st.Ino, changed.Format("2006-01-02 15:04:05 -0700")), false},
		"another nanosecond":      {fmt.Sprintf("%d\n%s\n", st.Ino, other), false},
		"another inode":           {fmt.Sprintf("%d\n%s\n", st.Ino+1, full), false},
		"empty":                   {"", false},
	} {
		if err := os.WriteFile(record, []byte(tc.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := linux.KitMasked(root, "ssh.socket"); got != tc.kits {
			t.Errorf("%s: kit's %v, want %v", name, got, tc.kits)
		}
	}
}
