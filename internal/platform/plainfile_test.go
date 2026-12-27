package platform_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func TestReadPlainFile(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, mode, err := platform.ReadPlainFile(file)
	if err != nil || string(data) != "text" || mode != 0o600 {
		t.Fatalf("read = %q, %v, %v", data, mode, err)
	}

	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if data, _, err := platform.ReadPlainFile(empty); err != nil || data == nil {
		t.Fatalf("empty file = %v, %v; want bytes that are not nil", data, err)
	}
	for _, absent := range []string{filepath.Join(dir, "none"), filepath.Join(dir, "no-folder", "none")} {
		if data, _, err := platform.ReadPlainFile(absent); err != nil || data != nil {
			t.Fatalf("absent %s = %v, %v; want nil bytes", absent, data, err)
		}
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := platform.ReadPlainFile(link); err == nil {
		t.Fatal("read followed a link")
	}
	if _, _, err := platform.ReadPlainFile(dir); !errors.Is(err, platform.ErrNotPlainFile) {
		t.Fatalf("folder: %v", err)
	}
	if err := os.Link(file, filepath.Join(dir, "second")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := platform.ReadPlainFile(file); !errors.Is(err, platform.ErrNotPlainFile) {
		t.Fatalf("two links: %v", err)
	}
}
