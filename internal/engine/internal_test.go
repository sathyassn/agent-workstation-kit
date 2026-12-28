package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func TestEnsureBlock(t *testing.T) {
	b := contract.ManagedBlock{ID: "wskit-x", Begin: "# BEGIN wskit-x", End: "# END wskit-x", Body: "a=1"}
	tests := []struct {
		name, in, want string
		err            error
	}{
		{"empty file", "", "# BEGIN wskit-x\na=1\n# END wskit-x\n", nil},
		{"append keeps foreign bytes", "x\r\ny", "x\r\ny\n# BEGIN wskit-x\na=1\n# END wskit-x\n", nil},
		{"replace keeps both sides", "top\n# BEGIN wskit-x\nold\n# END wskit-x\nbottom\n", "top\n# BEGIN wskit-x\na=1\n# END wskit-x\nbottom\n", nil},
		{"replace at end without newline", "top\n# BEGIN wskit-x\nold\n# END wskit-x", "top\n# BEGIN wskit-x\na=1\n# END wskit-x", nil},
		{"idempotent", "# BEGIN wskit-x\na=1\n# END wskit-x\n", "# BEGIN wskit-x\na=1\n# END wskit-x\n", nil},
		{"one marker", "# BEGIN wskit-x\n", "", ErrBlockMarkers},
		{"three markers", "# BEGIN wskit-x\n# END wskit-x\n# END wskit-x\n", "", ErrBlockMarkers},
		{"reversed markers", "# END wskit-x\n# BEGIN wskit-x\n", "", ErrBlockMarkers},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ensureBlock(tc.in, b)
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Fatalf("ensureBlock = %q, %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestValidateBlockRejectsBadMarkers(t *testing.T) {
	for _, b := range []contract.ManagedBlock{
		{ID: "x", Begin: "# begin", End: "# end x"},
		{ID: "x", Begin: "# x", End: "# x"},
		{ID: "x", Begin: "# x\nmore", End: "# end x"},
		{ID: "x", Begin: "# begin x", End: "# end x", Body: "x"},
		{ID: "", Begin: "#", End: "# end"},
	} {
		if _, err := ensureBlock("", b); !errors.Is(err, ErrBlockMarkers) {
			t.Errorf("ensureBlock(%+v) err = %v, want ErrBlockMarkers", b, err)
		}
	}
}

func TestRemoveBlock(t *testing.T) {
	tests := []struct {
		name, in, want string
		err            error
	}{
		{"removes only the block", "a\n# BEGIN k\nbody\n# END k\nb\n", "a\nb\n", nil},
		{"missing block is no change", "a\nb", "a\nb", nil},
		{"one marker", "a\n# BEGIN k\n", "", ErrBlockMarkers},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := removeBlock(tc.in, "k")
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Fatalf("removeBlock = %q, %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

// TestLockOrderHostThenJournal: the host lock is never requested while the
// journal lock is held (SPC-001 "Locks").
func TestLockOrderHostThenJournal(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{opts: Options{JournalDir: dir, LockPoll: time.Millisecond}, executionLock: filepath.Join(dir, "host.lock")}
	l := &locks{e: e}
	err = l.withJournal(context.Background(), func() error { return l.takeHost(context.Background()) })
	if !errors.Is(err, ErrLockOrder) {
		t.Fatalf("host under journal: err = %v, want ErrLockOrder", err)
	}
	if err := l.takeHost(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer l.releaseHost()
	if err := l.withJournal(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("journal under host: %v", err)
	}
}

// TestLockWaitHonoursContext: a blocked lock wait ends with its context.
func TestLockWaitHonoursContext(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "host.lock")
	held, err := acquireLock(context.Background(), path, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	noted := 0
	if _, err := acquireLockNoting(ctx, path, time.Millisecond, func() { noted++ }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if noted != 1 {
		t.Errorf("a call that waits noted the other holder %d times, want once", noted)
	}
	held.release()
	free, err := acquireLockNoting(context.Background(), path, time.Millisecond, func() { noted++ })
	if err != nil {
		t.Fatal(err)
	}
	free.release()
	if noted != 1 {
		t.Error("a call that does not wait noted another holder")
	}
}

// TestPackageDBPathGuard covers M4 across both darwin (case-insensitive APFS
// and /System/Volumes/Data firmlinks) and linux.
func TestPackageDBPathGuard(t *testing.T) {
	tests := []struct {
		path string
		goos string
		want bool
	}{
		{"/var/lib/dpkg/status", "linux", true},
		{"/var/cache/debconf/config.dat", "linux", true},
		{"/var/lib/ucf/hashfile", "linux", true},
		{"/var/log/apt/history.log", "linux", true},
		{"/Library/Apple/System/Library/Receipts/pkg.bom", "darwin", true},
		{"/library/apple/system/library/receipts/pkg.bom", "darwin", true},
		{"/opt/homebrew/cellar/zsh/5.9/bin/zsh", "darwin", true},
		{"/OPT/HOMEBREW/CASKROOM/app", "darwin", true},
		{"/System/Volumes/Data/opt/homebrew/Cellar/zsh/5.9/bin/zsh", "darwin", true},
		{"/system/volumes/data/opt/homebrew/cellar/zsh/5.9/bin/zsh", "darwin", true},
		{"/System/Volumes/Data/private/var/db/receipts/com.example.bom", "darwin", true},
		{"/System/Volumes/Data/var/lib/dpkg/status", "linux", true},
		{"/opt/homebrew/cellar/zsh/5.9/bin/zsh", "linux", false},
		{"/etc/apt/sources.list.d/wskit.list", "linux", false},
		{"/etc/apt/preferences.d/wskit", "linux", false},
		{"/etc/wskit-test/a.conf", "darwin", false},
	}
	for _, tc := range tests {
		if got := isPackageDBPathForOS(tc.path, tc.goos); got != tc.want {
			t.Errorf("isPackageDBPathForOS(%q, %q) = %v, want %v", tc.path, tc.goos, got, tc.want)
		}
	}
}

// TestPackageDBGuardUnicodeCaseFold is H2 (macOS Unicode case folding):
// U+017F (long s 'ſ') folds to 's' under Unicode case folding and must not
// bypass the package-DB prefix guard on darwin.
func TestPackageDBGuardUnicodeCaseFold(t *testing.T) {
	tests := []struct {
		path string
		goos string
		want bool
	}{
		{"/u\u017fr/local/Cellar/zsh/5.9/bin/zsh", "darwin", true},
		{"/Library/Receipt\u017f/example.bom", "darwin", true},
		{"/\u017fystem/Volume\u017f/Data/opt/homebrew/Cellar/zsh/5.9/bin/zsh", "darwin", true},
		{"/u\u017fr/local/Cellar/zsh/5.9/bin/zsh", "linux", false},
	}
	for _, tc := range tests {
		if got := isPackageDBPathForOS(tc.path, tc.goos); got != tc.want {
			t.Errorf("isPackageDBPathForOS(%q, %q) = %v, want %v", tc.path, tc.goos, got, tc.want)
		}
	}
}

// TestManifestRoundTripsNonUTF8XattrName is M4: non-UTF-8 extended attribute
// names must survive manifest JSON marshalling and unmarshalling losslessly.
func TestManifestRoundTripsNonUTF8XattrName(t *testing.T) {
	rawName := []byte("user.\xff\xfe")
	rawVal := []byte("payload\x00\xff")
	in := Manifest{
		RunID: "rnonutf8",
		Unit:  contract.UnitShell,
		Entries: []ManifestEntry{{
			Path:         "/etc/wskit-test/a.conf",
			Kind:         KindFile,
			XattrsStatus: MetadataCaptured,
			Xattrs:       []XattrEntry{{Name: rawName, Value: rawVal}},
		}},
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Manifest
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Entries) != 1 || len(out.Entries[0].Xattrs) != 1 {
		t.Fatalf("unexpected decoded manifest: %+v", out)
	}
	gotName := out.Entries[0].Xattrs[0].Name
	if !bytes.Equal(gotName, rawName) {
		t.Fatalf("round-tripped xattr name = %x, want %x", gotName, rawName)
	}
	if !bytes.Equal(out.Entries[0].Xattrs[0].Value, rawVal) {
		t.Fatalf("round-tripped xattr value = %x, want %x", out.Entries[0].Xattrs[0].Value, rawVal)
	}
}

func TestOpenStepLogToleratesRestrictiveUmask(t *testing.T) {
	// Not parallel: unix.Umask is process-wide.
	for _, tc := range []struct {
		name  string
		umask int
		run   contract.RunID
	}{
		{name: "0277", umask: 0o277, run: "rumask0277"},
		{name: "0477", umask: 0o477, run: "rumask0477"},
		{name: "0777", umask: 0o777, run: "rumask0777"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Fresh journal dir without pre-creating logs/ so mkdirDurableAt
			// must restore mode 0700 on the newly created unreadable dir too.
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			e := &Engine{opts: Options{JournalDir: dir}}

			oldMask := unix.Umask(tc.umask)
			defer unix.Umask(oldMask)

			f, err := e.openStepLog(tc.run, contract.StepApply, false)
			if err != nil {
				t.Fatalf("openStepLog(create) under umask %04o = %v", tc.umask, err)
			}
			if _, err := f.WriteString("first\n"); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			dirSt, err := os.Stat(filepath.Join(dir, logsDir))
			if err != nil {
				t.Fatal(err)
			}
			if dirSt.Mode().Perm() != 0o700 {
				t.Fatalf("logs dir mode = %v, want 0700", dirSt.Mode().Perm())
			}
			st, err := os.Stat(e.logPath(tc.run, contract.StepApply))
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("apply log mode = %v, want 0600", st.Mode().Perm())
			}

			// Appending to the existing step log and creating a new revert log
			// with appendExisting=true must both succeed with mode 0600.
			for _, step := range []contract.StepID{contract.StepApply, contract.StepRevert} {
				af, err := e.openStepLog(tc.run, step, true)
				if err != nil {
					t.Fatalf("openStepLog(%s, append) under umask %04o = %v", step, tc.umask, err)
				}
				if err := af.Close(); err != nil {
					t.Fatal(err)
				}
				st, err := os.Stat(e.logPath(tc.run, step))
				if err != nil {
					t.Fatal(err)
				}
				if st.Mode().Perm() != 0o600 {
					t.Fatalf("%s log mode = %v, want 0600", step, st.Mode().Perm())
				}
			}
		})
	}

	// Overly permissive pre-existing log must still be refused.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, logsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	e := &Engine{opts: Options{JournalDir: dir}}
	badRun := contract.RunID("rumaskbad")
	badPath := e.logPath(badRun, contract.StepApply)
	if err := os.WriteFile(badPath, []byte("x"), 0o644); err != nil { //nolint:gosec // testing 0644 refusal
		t.Fatal(err)
	}
	if err := os.Chmod(badPath, 0o644); err != nil { //nolint:gosec // testing 0644 refusal
		t.Fatal(err)
	}
	if _, err := e.openStepLog(badRun, contract.StepApply, true); !errors.Is(err, platform.ErrUnsafeDir) {
		t.Fatalf("openStepLog on 0644 file = %v, want ErrUnsafeDir", err)
	}
}
