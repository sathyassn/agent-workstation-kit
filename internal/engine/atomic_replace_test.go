package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestReplaceFilePreservingMetadataSyncsParent verifies that
// ReplaceFilePreservingMetadata renames into place, preserves owner and mode,
// and fsyncs the parent directory after replacing an existing file.
func TestReplaceFilePreservingMetadataSyncsParent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dst := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(dst, []byte("old = true\n"), 0o640); err != nil { //nolint:gosec // testing 0640 mode preservation
		t.Fatalf("write initial file: %v", err)
	}
	if err := os.Chmod(dst, 0o640); err != nil { //nolint:gosec // testing 0640 mode preservation
		t.Fatalf("chmod initial file: %v", err)
	}

	var beforeSys unix.Stat_t
	if err := unix.Stat(dst, &beforeSys); err != nil {
		t.Fatalf("stat initial file: %v", err)
	}
	wantUID, wantGID := beforeSys.Uid, beforeSys.Gid
	if groups, gErr := os.Getgroups(); gErr == nil {
		for _, g := range groups {
			if g >= 0 && uint32(g) != wantGID { //nolint:gosec // checked non-negative GID
				if chErr := os.Chown(dst, -1, g); chErr == nil {
					wantGID = uint32(g) //nolint:gosec // checked non-negative GID
					break
				}
			}
		}
	}

	var events []string
	e := &Engine{
		opts: Options{
			traceFn: func(op, _, _ string) {
				events = append(events, op)
			},
		},
	}
	if err := e.replaceFilePreservingMetadata(dst, []byte("new = true\n"), 0o600); err != nil {
		t.Fatalf("replaceFilePreservingMetadata: %v", err)
	}
	if len(events) < 2 || events[len(events)-2] != traceEntry || events[len(events)-1] != traceSync {
		t.Fatalf("trace events = %v, want trailing [%s %s]", events, traceEntry, traceSync)
	}
	afterInfo, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat replaced file: %v", err)
	}
	if afterInfo.Mode().Perm() != 0o640 {
		t.Errorf("mode after replace = %04o, want 0640", afterInfo.Mode().Perm())
	}
	var afterSys unix.Stat_t
	if err := unix.Stat(dst, &afterSys); err != nil {
		t.Fatalf("unix.Stat replaced file: %v", err)
	}
	if afterSys.Uid != wantUID || afterSys.Gid != wantGID {
		t.Errorf("owner after replace = %d:%d, want %d:%d", afterSys.Uid, afterSys.Gid, wantUID, wantGID)
	}
	got, err := os.ReadFile(dst) //nolint:gosec // temp file
	if err != nil || string(got) != "new = true\n" {
		t.Fatalf("content after replace = (%q, %v), want %q", string(got), err, "new = true\n")
	}
}

func TestReplaceFileIfUnchangedStopsOnConcurrentSave(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "claude.json")
	initial := []byte("{\"numStartups\": 1}\n")
	if err := os.WriteFile(dst, initial, 0o600); err != nil {
		t.Fatal(err)
	}
	concurrent := []byte("{\"numStartups\": 2, \"savedByClaude\": true}\n")
	e := &Engine{}
	err := e.replaceFileIfUnchanged(dst, digest(initial), []byte("{\"numStartups\": 1, \"mcpServers\": {}}\n"), 0o600, func() {
		if werr := os.WriteFile(dst, concurrent, 0o600); werr != nil {
			t.Errorf("concurrent write: %v", werr)
		}
	}, nil)
	if !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("err = %v, want ErrTargetChanged", err)
	}
	got, err := os.ReadFile(dst) //nolint:gosec // temp file
	if err != nil || string(got) != string(concurrent) {
		t.Fatalf("content = (%q, %v), want %q", string(got), err, string(concurrent))
	}

	// Creating a missing file refuses a concurrent creation via RenameNoReplace.
	fresh := filepath.Join(dir, "fresh.json")
	createdByOther := []byte("{\"other\": 1}\n")
	err = e.replaceFileIfUnchanged(fresh, "", []byte("{}\n"), 0o600, func() {
		if werr := os.WriteFile(fresh, createdByOther, 0o600); werr != nil {
			t.Errorf("concurrent create: %v", werr)
		}
	}, nil)
	if !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("concurrent create err = %v, want ErrTargetChanged", err)
	}
	got, err = os.ReadFile(fresh) //nolint:gosec // temp file
	if err != nil || string(got) != string(createdByOther) {
		t.Fatalf("fresh content = (%q, %v), want %q", string(got), err, string(createdByOther))
	}
}

func TestReplaceFileIfUnchangedRestoresSaveBetweenCompareAndSwap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "claude.json")
	initial := []byte("{\"numStartups\": 1}\n")
	if err := os.WriteFile(dst, initial, 0o600); err != nil {
		t.Fatal(err)
	}
	lateSave := []byte("{\"numStartups\": 3, \"savedRightBeforeSwap\": true}\n")
	e := &Engine{}
	err := e.replaceFileIfUnchanged(dst, digest(initial), []byte("{\"numStartups\": 1, \"mcpServers\": {}}\n"), 0o600, nil, func() {
		// Simulate an atomic save by another program between compare and swap.
		other := filepath.Join(dir, ".other.tmp")
		if werr := os.WriteFile(other, lateSave, 0o600); werr != nil {
			t.Errorf("late write: %v", werr)
			return
		}
		if rerr := os.Rename(other, dst); rerr != nil {
			t.Errorf("late rename: %v", rerr)
		}
	})
	if !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("err = %v, want ErrTargetChanged", err)
	}
	got, err := os.ReadFile(dst) //nolint:gosec // temp file
	if err != nil || string(got) != string(lateSave) {
		t.Fatalf("content = (%q, %v), want restored %q", string(got), err, string(lateSave))
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "claude.json" {
		t.Fatalf("leftover files in dir: %v (%v)", entries, err)
	}
}

func TestRemoveFileIfUnchangedRestoresSaveBeforeMove(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "mcp_config.json")
	empty := []byte("{}\n")
	if err := os.WriteFile(dst, empty, 0o600); err != nil {
		t.Fatal(err)
	}
	populated := []byte("{\"mcpServers\": {\"mine\": {}}}\n")
	e := &Engine{}
	err := e.removeFileIfUnchanged(dst, digest(empty), nil, func() {
		if werr := os.WriteFile(dst, populated, 0o600); werr != nil {
			t.Errorf("late write: %v", werr)
		}
	})
	if !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("err = %v, want ErrTargetChanged", err)
	}
	got, err := os.ReadFile(dst) //nolint:gosec // temp file
	if err != nil || string(got) != string(populated) {
		t.Fatalf("content = (%q, %v), want restored %q", string(got), err, string(populated))
	}
	// When unchanged, the file is moved aside, verified, and unlinked cleanly.
	if err := e.removeFileIfUnchanged(dst, digest(populated), nil, nil); err != nil {
		t.Fatalf("unchanged remove: %v", err)
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("file still exists after remove: %v", err)
	}
}
