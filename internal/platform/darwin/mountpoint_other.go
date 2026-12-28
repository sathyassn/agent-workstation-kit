//go:build !darwin

package darwin

import (
	"errors"
	"fmt"
)

// MountPoint works on macOS only.
func MountPoint(path string) (string, error) {
	return "", fmt.Errorf("find the volume of %s: %w", path, errors.ErrUnsupported)
}
