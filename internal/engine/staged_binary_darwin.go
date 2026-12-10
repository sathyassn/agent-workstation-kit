package engine

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func checkStagedACL(fd int, name string) error {
	// The extended ACL can grant writes independently of the mode bits.
	// A staged path uses owner and mode permissions alone.
	fileFD, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("inspect ACL on staged path %q: %w", name, err)
	}
	file := os.NewFile(uintptr(fileFD), name)
	defer func() { _ = file.Close() }()
	_, acl, err := readDarwinACL(file)
	if err != nil {
		return err
	}
	if acl != nil {
		return fmt.Errorf("%w: staged path %q has an extended ACL", platform.ErrUntrustedBinary, name)
	}
	return nil
}
