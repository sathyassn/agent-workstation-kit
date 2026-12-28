//go:build darwin

package darwin

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// MountPoint returns where the volume that holds path is mounted. For a folder
// of a person on the startup disk that is DataVolume.
func MountPoint(path string) (string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return "", fmt.Errorf("find the volume of %s: %w", path, err)
	}
	return unix.ByteSliceToString(st.Mntonname[:]), nil
}
