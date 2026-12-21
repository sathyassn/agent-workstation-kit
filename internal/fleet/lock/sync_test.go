package lock

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSyncDirFDSucceedsOnTempDir(t *testing.T) {
	dir := t.TempDir()
	var fd int
	var err error
	for {
		fd, err = unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })

	if err := syncDirFD(fd); err != nil {
		t.Fatalf("syncDirFD(%d) = %v, want nil", fd, err)
	}
}

func TestSyncDirFDRejectsInvalidFD(t *testing.T) {
	if err := syncDirFD(-1); !errors.Is(err, unix.EBADF) {
		t.Fatalf("syncDirFD(-1) = %v, want %v", err, unix.EBADF)
	}
}
