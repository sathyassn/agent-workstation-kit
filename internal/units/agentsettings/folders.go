package agentsettings

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"
)

// ErrFolderFile marks a list of folders that wskit cannot use.
var ErrFolderFile = errors.New("the list of settings folders that wskit made cannot be used")

const folderFileHead = "# Settings folders that wskit made, because the program had never started.\n" +
	"# wskit wrote this file. An undo reads it to remove the folders that are still empty.\n"

type folderList struct {
	Folders []string `toml:"folders"`
}

// RenderFolderFile is the file that lists the folders.
func RenderFolderFile(folders []string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(folderFileHead)
	if err := toml.NewEncoder(&b).Encode(folderList{Folders: folders}); err != nil {
		return nil, fmt.Errorf("list the settings folders: %w", err)
	}
	return b.Bytes(), nil
}

// ReadFolderFile reads the list that RenderFolderFile wrote.
func ReadFolderFile(data []byte) ([]string, error) {
	var listed folderList
	meta, err := toml.Decode(string(data), &listed)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrFolderFile, err)
	case len(meta.Undecoded()) > 0:
		return nil, fmt.Errorf("%w: it holds the unknown keys %v", ErrFolderFile, meta.Undecoded())
	}
	for _, dir := range listed.Folders {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
			return nil, fmt.Errorf("%w: %q is no full path", ErrFolderFile, dir)
		}
	}
	return listed.Folders, nil
}

// MissingFolders returns dir and the folders above it that do not exist yet, the
// outer one first.
func MissingFolders(dir string) ([]string, error) {
	var missing []string
	for ; ; dir = filepath.Dir(dir) {
		_, err := os.Lstat(dir)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || dir == filepath.Dir(dir) {
			return nil, fmt.Errorf("look at the settings folder: %w", err)
		}
		missing = append(missing, dir)
	}
	slices.Reverse(missing)
	return missing, nil
}

// KeptFolder is a folder that wskit made and that stays.
type KeptFolder struct {
	Path, Reason string
}

// RemoveFolders removes the folders of a list that are still as wskit made them:
// empty and private. It removes nothing else, and never a file or a link.
func RemoveFolders(folders []string) (removed []string, kept []KeptFolder) {
	for _, dir := range slices.Backward(folders) {
		info, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			kept = append(kept, KeptFolder{dir, "it cannot be read"})
			continue
		case !info.IsDir() || info.Mode()&fullModeMask != 0o700:
			kept = append(kept, KeptFolder{dir, "somebody changed it"})
			continue
		}
		// The system refuses this for a folder that is not empty, also when a
		// file appears at this moment.
		switch err := unix.Rmdir(dir); {
		case err == nil:
			removed = append(removed, dir)
		case errors.Is(err, unix.ENOTEMPTY), errors.Is(err, unix.EEXIST):
			kept = append(kept, KeptFolder{dir, "it is not empty"})
		default:
			kept = append(kept, KeptFolder{dir, "it cannot be removed: " + err.Error()})
		}
	}
	return removed, kept
}
