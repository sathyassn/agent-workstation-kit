package searchprivacy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const (
	recordVersion = 1

	// maxRecordSize is far above the size of a real record.
	maxRecordSize = 1024 * 1024
)

// recordedFolder is one folder as it was before the kit first named it.
type recordedFolder struct {
	Path   string `json:"path"`
	Volume string `json:"volume"`
	// LeftOutBefore is true when the search left the folder out already. The
	// undo then leaves it alone.
	LeftOutBefore bool `json:"left_out_before"`
}

// namedFolder is one folder as the option names it. Path can be a link.
type namedFolder struct {
	Path string `json:"path"`
	// Folder is the real folder at the last apply; empty when there was none.
	Folder string `json:"folder,omitempty"`
}

// record is the file that undo reads. The first state of a folder is never
// replaced while the folder is in the record.
type record struct {
	Version int `json:"version"`
	// Named are the folders as the last apply got them, also one that does not
	// exist yet. A command without the option uses them.
	Named []namedFolder `json:"named"`
	// Folders are the real folders that need an entry of their own.
	Folders []recordedFolder `json:"folders"`
}

func (r record) find(folder string) (recordedFolder, bool) {
	i := slices.IndexFunc(r.Folders, func(f recordedFolder) bool { return f.Path == folder })
	if i < 0 {
		return recordedFolder{}, false
	}
	return r.Folders[i], true
}

func encodeRecord(named []namedFolder, folders []recordedFolder) ([]byte, error) {
	sorted := slices.SortedFunc(slices.Values(folders), func(a, b recordedFolder) int { return strings.Compare(a.Path, b.Path) })
	data, err := json.MarshalIndent(record{Version: recordVersion, Named: named, Folders: sorted}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode the record of the project folders: %w", err)
	}
	return append(data, '\n'), nil
}

func decodeRecord(data []byte) (record, error) {
	var r record
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return record{}, fmt.Errorf("%w: %w", ErrRecordInvalid, err)
	}
	if r.Version != recordVersion || len(r.Named) == 0 || len(r.Folders) == 0 {
		return record{}, fmt.Errorf("%w: unknown version or no folders", ErrRecordInvalid)
	}
	for _, n := range r.Named {
		if checkFolder(n.Path) != nil || strings.Contains(n.Path, listSeparator) || (n.Folder != "" && checkFolder(n.Folder) != nil) {
			return record{}, fmt.Errorf("%w: %q cannot be a named folder", ErrRecordInvalid, n.Path)
		}
	}
	for _, f := range r.Folders {
		if checkFolder(f.Path) != nil || !path.IsAbs(f.Volume) {
			return record{}, fmt.Errorf("%w: a folder or its volume is not a full path", ErrRecordInvalid)
		}
	}
	return r, nil
}

// Remembered returns the folders of the last apply as the text of KeyFolders, so
// nobody names them twice. found is false when the part is not applied.
func (u *Unit) Remembered() (folders string, found bool, err error) {
	r, raw, err := u.readRecord()
	if err != nil {
		return "", false, err
	}
	names := make([]string, 0, len(r.Named))
	for _, n := range r.Named {
		names = append(names, n.Path)
	}
	return strings.Join(names, listSeparator), raw != nil, nil
}

// readRecord returns the record and its bytes. Nil bytes mean that the kit has
// not named a folder on this Mac.
func (u *Unit) readRecord() (record, []byte, error) {
	name := u.RecordPath()
	host := filepath.Join(u.opts.Root, name)
	info, err := os.Lstat(host)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return record{}, nil, nil
	case errors.Is(err, fs.ErrPermission):
		return record{}, nil, fmt.Errorf("%w: %s", ErrNeedsAdministrator, name)
	case err != nil:
		return record{}, nil, fmt.Errorf("read %s: %w", name, err)
	case !info.Mode().IsRegular() || info.Size() > maxRecordSize:
		return record{}, nil, fmt.Errorf("%w: %s is not a normal file of the expected size", ErrRecordInvalid, name)
	}
	data, err := os.ReadFile(host) //nolint:gosec // fixed path of the kit's own record
	if errors.Is(err, fs.ErrPermission) {
		return record{}, nil, fmt.Errorf("%w: %s", ErrNeedsAdministrator, name)
	}
	if err != nil {
		return record{}, nil, fmt.Errorf("read %s: %w", name, err)
	}
	r, err := decodeRecord(data)
	if err != nil {
		return record{}, nil, fmt.Errorf("read %s: %w", name, err)
	}
	return r, data, nil
}
