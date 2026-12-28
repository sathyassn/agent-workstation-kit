package platform

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// CurrentDir is the folder number of the working folder, for a path that is
// not relative to an open folder.
const CurrentDir = unix.AT_FDCWD

// RenameNoReplace renames only while the new name is free (EEXIST otherwise).
func RenameNoReplace(fromDir int, from string, toDir int, to string) error {
	if err := unix.Renameat2(fromDir, from, toDir, to, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("renameat2: %w", err)
	}
	return nil
}

// RenameSwap atomically exchanges the directory entries at from and to.
func RenameSwap(fromDir int, from string, toDir int, to string) error {
	if err := unix.Renameat2(fromDir, from, toDir, to, unix.RENAME_EXCHANGE); err != nil {
		return fmt.Errorf("renameat2 exchange: %w", err)
	}
	return nil
}
