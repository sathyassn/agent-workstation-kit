// Package snapshotstest is a made-up Ubuntu machine for tests of the part
// snapshots, with btrfs, ZFS or a file system without snapshots.
package snapshotstest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/snapshots"
)

const (
	// Dataset is the ZFS dataset of /.
	Dataset = "rpool/ROOT/ubuntu_1"

	btrfs = "btrfs"
)

// Machine has one file system, at /.
type Machine struct {
	Root string
	// FSType is the file system: btrfs, zfs or another one.
	FSType string

	mu sync.Mutex
	// taken are the snapshots. One of btrfs is a folder too.
	taken []string
	full  bool
}

// New makes the machine below root, with every program.
func New(root, fsType string) (*Machine, error) {
	m := &Machine{Root: root, FSType: fsType}
	for _, dir := range []string{"/usr", "/home/lab"} {
		if err := os.MkdirAll(m.path(dir), 0o755); err != nil { //nolint:gosec // as on a real machine
			return nil, fmt.Errorf("made-up machine: %w", err)
		}
	}
	for _, tool := range []string{snapshots.Findmnt, snapshots.Btrfs, snapshots.ZFS, snapshots.Mkdir, snapshots.Chmod} {
		if err := os.MkdirAll(filepath.Dir(m.path(tool)), 0o755); err != nil { //nolint:gosec // as on a real machine
			return nil, fmt.Errorf("made-up machine: %w", err)
		}
		if err := os.WriteFile(m.path(tool), []byte("a program\n"), 0o600); err != nil {
			return nil, fmt.Errorf("made-up machine: %w", err)
		}
	}
	return m, nil
}

func (m *Machine) path(name string) string { return filepath.Join(m.Root, name) }

// Host reads and runs on this machine.
func (m *Machine) Host() platform.HostReader {
	return platform.HostReader{Root: m.Root, Runner: m, CheckTool: func(string) error { return nil }}
}

// Fill leaves no space for another snapshot.
func (m *Machine) Fill() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.full = true
}

// Taken are the snapshots of the machine.
func (m *Machine) Taken() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.taken)
}

// Delete deletes every snapshot, as a person does.
func (m *Machine) Delete() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FSType == btrfs {
		for _, name := range m.taken {
			if err := os.Remove(m.path(name)); err != nil {
				return fmt.Errorf("made-up machine: %w", err)
			}
		}
	}
	m.taken = nil
	return nil
}

// Run is every program of the part.
func (m *Machine) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := spec.Argv[len(spec.Argv)-1]
	bad := func(text string) (platform.ExecResult, error) {
		return platform.ExecResult{ExitCode: 1, Stderr: text}, nil
	}
	done := func(err error) (platform.ExecResult, error) {
		if err != nil {
			return bad(err.Error())
		}
		return platform.ExecResult{}, nil
	}
	has := func(words ...string) bool {
		return strings.HasPrefix(strings.Join(spec.Argv[1:], " "), strings.Join(words, " "))
	}
	switch tool := spec.Argv[0]; {
	case tool == snapshots.Findmnt:
		return m.findmnt()
	case tool == snapshots.Mkdir:
		return done(os.MkdirAll(m.path(last), 0o755)) //nolint:gosec // as the real one
	case tool == snapshots.Chmod:
		return done(os.Chmod(m.path(last), 0o700)) //nolint:gosec // a folder
	case tool == snapshots.Btrfs && has("property", "get"):
		if !slices.Contains(m.taken, spec.Argv[len(spec.Argv)-2]) {
			return bad("ERROR: object is not a btrfs object")
		}
		return platform.ExecResult{Stdout: "ro=true\n"}, nil
	case tool == snapshots.ZFS && has("list"):
		if !slices.Contains(m.taken, last) {
			return bad("cannot open '" + last + "': dataset does not exist\n")
		}
		return platform.ExecResult{Stdout: last + "\n"}, nil
	case m.full:
		return bad("no space left on device")
	case tool == snapshots.Btrfs && has("subvolume", "snapshot", "-r"):
		if err := os.Mkdir(m.path(last), 0o700); err != nil {
			return bad(err.Error())
		}
	case tool != snapshots.ZFS || !has("snapshot", "-r"):
		return bad("this machine does not know " + strings.Join(spec.Argv, " "))
	}
	m.taken = append(m.taken, last)
	return platform.ExecResult{}, nil
}

// findmnt knows only the file system at /.
func (m *Machine) findmnt() (platform.ExecResult, error) {
	source := "/dev/sda2"
	switch m.FSType {
	case btrfs:
		source += "[/@]"
	case "zfs":
		source = Dataset
	}
	out, err := json.Marshal(map[string]any{"filesystems": []map[string]string{{"fstype": m.FSType, "source": source, "target": "/"}}})
	if err != nil {
		return platform.ExecResult{}, fmt.Errorf("made-up machine: %w", err)
	}
	return platform.ExecResult{Stdout: string(out)}, nil
}
