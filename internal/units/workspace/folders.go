package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// FolderProviderName names the provider of the folders. A key is the absolute
// path of a folder.
const FolderProviderName contract.StateProviderName = "folder"

// Values of a folder. An empty value is a path where nothing is.
const (
	folderAbsent = ""
	folderThere  = "folder"
	folderOther  = "not a folder"
)

const folderSnapshotVersion = 1

// folderSnapshot is what Snapshot saves.
type folderSnapshot struct {
	Version int                          `json:"version"`
	Folders map[contract.StateKey]string `json:"folders"`
}

// Folders makes and removes single folders. The engine records each one on its
// own, so an undo in a later command needs nothing but the journal. It never
// removes a folder that holds something, and never works through a link.
type Folders struct {
	mu sync.Mutex
	// seen are the folders that somebody read. Snapshot saves exactly those.
	seen map[contract.StateKey]bool
}

var _ contract.StateProvider = (*Folders)(nil)

// NewFolders returns a provider that has not read any folder yet.
func NewFolders() *Folders { return &Folders{seen: map[contract.StateKey]bool{}} }

// Name returns FolderProviderName.
func (*Folders) Name() contract.StateProviderName { return FolderProviderName }

// folderLabel is the name of a folder in plans, receipts and messages.
func folderLabel(key contract.StateKey) string { return string(FolderProviderName) + ":" + string(key) }

// lookAt returns the value of a folder. What is behind a link counts as not a
// folder, because a change would reach another place.
func lookAt(ctx context.Context, key contract.StateKey) (string, error) {
	path := string(key)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return "", fmt.Errorf("%w: %q is not a clean absolute path", ErrInvalidConfig, path)
	}
	err := (&OSHost{}).CheckNoSymlinkAncestors(ctx, path)
	switch {
	case errors.Is(err, ErrSymlinkRefused):
		return folderOther, nil
	case errors.Is(err, syscall.ENOTDIR):
		return folderAbsent, nil // a file is where a folder above it should be
	case err != nil:
		return "", err
	}
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return folderAbsent, nil
	case err != nil:
		return "", fmt.Errorf("inspect %s: %w", path, err)
	case info.IsDir():
		return folderThere, nil
	}
	return folderOther, nil
}

// unusable says why this account cannot work in the folder at path. It is empty
// when the account can.
func unusable(path string) (string, error) {
	err := unix.Access(path, unix.R_OK|unix.W_OK|unix.X_OK)
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, fs.ErrPermission) || errors.Is(err, unix.EROFS):
		return "this account cannot use " + path + ": it has to be able to list the folder, to enter it and to write into it", nil
	}
	return "", fmt.Errorf("check the access to %s: %w", path, err)
}

// Read returns the value of a folder, and Snapshot saves it from then on.
func (p *Folders) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	value, err := lookAt(ctx, key)
	if err != nil {
		return contract.State{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen[key] = true
	return contract.State{Value: value}, nil
}

// Write makes one folder in a folder that is there, or removes an empty one.
func (*Folders) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	path, parent := string(key), filepath.Dir(string(key))
	now, err := lookAt(ctx, key)
	switch {
	case err != nil:
		return err
	case now == want.Value:
		return nil
	case now == folderOther:
		return fmt.Errorf("%w: %s is a link, is behind a link, or is not a folder", ErrPlanDrifted, path)
	case want.Value == folderThere:
		if err := os.Mkdir(path, dirPerm); err != nil {
			return fmt.Errorf("make the folder: %w", err)
		}
	case want.Value == folderAbsent:
		// Not os.Remove: that would remove a file as well.
		if err := syscall.Rmdir(path); err != nil {
			return fmt.Errorf("remove the empty folder %s: %w", path, err)
		}
	default:
		return fmt.Errorf("%w: a folder cannot be %q", ErrInvalidConfig, want.Value)
	}
	return syncFolder(parent)
}

func syncFolder(path string) error {
	f, err := os.Open(path) //nolint:gosec // the folder that was just changed
	if err != nil {
		return fmt.Errorf("open the folder to sync it: %w", err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("sync the folder %s: %w", path, err)
	}
	return nil
}

// KeepReason says why an undo leaves a folder: it is no folder any more, or it
// holds something that the same undo does not remove first.
func (*Folders) KeepReason(ctx context.Context, key contract.StateKey, want contract.State, gone []contract.StateKey) (string, error) {
	if want.Value != folderAbsent {
		return "", nil
	}
	now, err := lookAt(ctx, key)
	if err != nil {
		return "", err
	}
	switch now {
	case folderAbsent:
		return "", nil
	case folderOther:
		return "it is not the folder that wskit made any more, so it stays", nil
	}
	entries, err := os.ReadDir(string(key))
	if err != nil {
		return "", fmt.Errorf("list the folder: %w", err)
	}
	for _, en := range entries {
		if !slices.Contains(gone, contract.StateKey(filepath.Join(string(key), en.Name()))) {
			return "it is not empty, so it stays", nil
		}
	}
	return "", nil
}

// Snapshot saves the value of every folder that was read.
func (p *Folders) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	p.mu.Lock()
	keys := slices.Collect(maps.Keys(p.seen))
	p.mu.Unlock()
	snap := folderSnapshot{Version: folderSnapshotVersion, Folders: make(map[contract.StateKey]string, len(keys))}
	for _, key := range keys {
		value, err := lookAt(ctx, key)
		if err != nil {
			return contract.Snapshot{}, fmt.Errorf("save the state of %s: %w", key, err)
		}
		snap.Folders[key] = value
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("encode the state of the folders: %w", err)
	}
	return contract.Snapshot{Provider: FolderProviderName, Data: data}, nil
}

// SavedValues reads the values that a snapshot of this provider holds.
func (*Folders) SavedValues(snapshot []byte) (map[contract.StateKey]string, error) {
	var snap folderSnapshot
	dec := json.NewDecoder(bytes.NewReader(snapshot))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != folderSnapshotVersion || snap.Folders == nil {
		return nil, fmt.Errorf("%w: version %d of the saved folders", platform.ErrCorruptSnapshot, snap.Version)
	}
	return snap.Folders, nil
}

// Restore gives every folder of s its saved value again. A folder that is not
// empty stays.
func (p *Folders) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != FolderProviderName {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q", platform.ErrSnapshotProviderMismatch, s.Provider, FolderProviderName)
	}
	values, err := p.SavedValues(s.Data)
	if err != nil {
		return err
	}
	keys := slices.Sorted(maps.Keys(values))
	for _, key := range slices.Backward(keys) { // what is in a folder before the folder
		if values[key] != folderAbsent {
			continue
		}
		reason, err := p.KeepReason(ctx, key, contract.State{}, nil)
		if err != nil {
			return err
		}
		if reason != "" {
			continue
		}
		if err := p.Write(ctx, key, contract.State{}); err != nil {
			return err
		}
	}
	for _, key := range keys {
		if values[key] == folderThere {
			if err := p.Write(ctx, key, contract.State{Value: folderThere}); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetCommand is the shell command with which a person gives a folder the value
// want. rmdir refuses a folder that is not empty.
func (*Folders) SetCommand(key contract.StateKey, want contract.State) string {
	path := "'" + strings.ReplaceAll(string(key), "'", `'\''`) + "'"
	switch want.Value {
	case folderAbsent:
		return "rmdir " + path
	case folderThere:
		return "mkdir -p " + path + " && chmod 0700 " + path
	}
	return ""
}
