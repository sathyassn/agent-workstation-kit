package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/snapshots"
	"github.com/sathyassn/agent-workstation-kit/internal/units/snapshots/snapshotstest"
)

const (
	snapshotsUnit = "snapshots"
	btrfsFirst    = "/.snapshots/wskit/baseline"
	zfsFirst      = snapshotstest.Dataset + "@wskit-baseline"
)

// snapshotJourney returns the way of the part on a machine with the file system
// fsType, and the machine of the last lab.
func snapshotJourney(t *testing.T, fsType string) (journey, func() *snapshotstest.Machine) {
	t.Helper()
	var machine *snapshotstest.Machine
	j := journey{part: func(l *partsLab) managedPart {
		m, err := snapshotstest.New(l.root, fsType)
		if err != nil {
			t.Fatal(err)
		}
		machine = m
		l.command = toolsOf(m)
		part := snapshotPart(func() (*managed.Unit, error) {
			return snapshots.New(snapshots.Options{Dir: "/var/lib/agent-workstation-kit/parts/" + snapshotsUnit, System: m.Host()})
		})
		part.sel = planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
		return part
	}}
	return j, func() *snapshotstest.Machine { return machine }
}

func TestSnapshotsFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	for fsType, tc := range map[string]struct{ name, remove string }{
		"btrfs": {btrfsFirst, "sudo btrfs subvolume delete " + btrfsFirst},
		"zfs":   {zfsFirst, "sudo zfs destroy -r " + zfsFirst},
	} {
		t.Run(fsType, func(t *testing.T) {
			t.Parallel()
			j, machine := snapshotJourney(t, fsType)
			j.undoSays = []string{"The snapshot " + tc.name + " stays.", tc.remove}
			j.run(t)
			if got := machine().Taken(); !slices.Equal(got, []string{tc.name}) {
				t.Errorf("after the undo the snapshots are %q, want %s once", got, tc.name)
			}
		})
		for name, cut := range map[string]func(journey, *testing.T){"cut apply": journey.cutApply, "cut undo": journey.cutUndo} {
			t.Run(fsType+" "+name, func(t *testing.T) {
				t.Parallel()
				j, _ := snapshotJourney(t, fsType)
				cut(j, t)
			})
		}
	}
}

func (l *partsLab) takeSnapshot(t *testing.T, code contract.ExitCode, text string, more ...string) {
	t.Helper()
	doc := l.preview(t, append([]string{snapshotsUnit, "apply"}, more...)...)
	l.want(t, code, text, snapshotsUnit, "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
}

func TestSnapshotsOverTime(t *testing.T) {
	t.Parallel()
	j, machine := snapshotJourney(t, "btrfs")
	lab, _ := j.lab(t)
	lab.takeSnapshot(t, contract.ExitDone, "applied and checked")
	if info, err := os.Stat(filepath.Join(lab.root, filepath.Dir(btrfsFirst))); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("others can enter the folder of the snapshots: %v, %v", info, err)
	}

	// Another label takes another snapshot, and the undo names both.
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "[snapshots]\nlabel = 'before-upgrade'\n")
	lab.takeSnapshot(t, contract.ExitDone, "applied and checked", "--config", file)
	second := filepath.Dir(btrfsFirst) + "/before-upgrade"
	if got := machine().Taken(); !slices.Equal(got, []string{btrfsFirst, second}) {
		t.Errorf("snapshots = %q", got)
	}
	undo := strings.Join(lab.preview(t, snapshotsUnit, "revert").Notes, "\n")
	for _, name := range []string{btrfsFirst, second} {
		if !strings.Contains(undo, "The snapshot "+name+" stays.") {
			t.Errorf("the undo does not name %s: %s", name, undo)
		}
	}

	if err := machine().Delete(); err != nil {
		t.Fatal(err)
	}
	lab.want(t, contract.ExitFailed, second+" is gone", snapshotsUnit, "verify")
	lab.takeSnapshot(t, contract.ExitDone, "applied and checked")
	lab.want(t, contract.ExitDone, "verified", snapshotsUnit, "verify")
}

// A person must not trust a snapshot that is not there.
func TestAFailedSnapshotIsNotApplied(t *testing.T) {
	t.Parallel()
	for _, fsType := range []string{"btrfs", "zfs"} {
		j, machine := snapshotJourney(t, fsType)
		lab, _ := j.lab(t)
		before := j.machine(t, lab)
		machine().Fill()
		lab.takeSnapshot(t, contract.ExitFailed, "ended with status 1")
		assertMachine(t, "after a failed snapshot with "+fsType, j.machine(t, lab), before)
		lab.want(t, contract.ExitDone, "is not applied", snapshotsUnit, "status")
	}
}

func TestNoSnapshotHere(t *testing.T) {
	t.Parallel()
	j, _ := snapshotJourney(t, "ext4")
	lab, _ := j.lab(t)
	before := j.machine(t, lab)
	lab.want(t, contract.ExitDone, "file system ext4, which has no snapshots", snapshotsUnit, "apply")
	assertMachine(t, "after a preview without snapshots", j.machine(t, lab), before)
	lab.want(t, contract.ExitDone, "is not applied", snapshotsUnit, "status")
}

func TestSnapshotsWaitForAPerson(t *testing.T) {
	t.Parallel()
	at := func(m *snapshotstest.Machine, name string) string { return filepath.Join(m.Root, name) }
	for name, tc := range map[string]struct {
		fsType, config string
		change         func(*snapshotstest.Machine) error
		want           string
	}{
		"a folder of the disk": {"btrfs", "target = '/home'", nil, "/home is a part of the file system at /."},
		"no such folder":       {"zfs", "target = '/data'", nil, "/data is no folder."},
		"no program": {"btrfs", "", func(m *snapshotstest.Machine) error {
			return os.Remove(at(m, snapshots.Btrfs))
		}, "Install the package btrfs-progs"},
		"a folder with the name": {"btrfs", "", func(m *snapshotstest.Machine) error {
			return os.MkdirAll(at(m, btrfsFirst), 0o700)
		}, "is not a read-only snapshot"},
		"a link to another place": {"btrfs", "", func(m *snapshotstest.Machine) error {
			return os.Symlink(at(m, snapshots.Btrfs), at(m, "/.snapshots"))
		}, "/.snapshots is no folder"},
		"a folder for everybody": {"btrfs", "", func(m *snapshotstest.Machine) error {
			if err := os.Mkdir(at(m, "/.snapshots"), 0o700); err != nil {
				return err
			}
			return os.Chmod(at(m, "/.snapshots"), 0o777) //nolint:gosec // the case of this test
		}, "Others than the administrator can change /.snapshots"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, machine := snapshotJourney(t, tc.fsType)
			lab, _ := j.lab(t)
			if tc.change != nil {
				if err := tc.change(machine()); err != nil {
					t.Fatal(err)
				}
			}
			before := j.machine(t, lab)
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, "[snapshots]\n"+tc.config+"\n")
			doc := lab.preview(t, snapshotsUnit, "apply", "--config", file)
			if doc.ApprovalPhrase != "" || !strings.Contains(strings.Join(doc.BlockedBy, "\n"), tc.want) {
				t.Errorf("approval %q, blocked by %q", doc.ApprovalPhrase, doc.BlockedBy)
			}
			assertMachine(t, "after the preview", j.machine(t, lab), before)
		})
	}
}

func TestSnapshotOptionsThatAreRefused(t *testing.T) {
	t.Parallel()
	j, _ := snapshotJourney(t, "btrfs")
	lab, _ := j.lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	for config, want := range map[string]string{
		"target = 'home'": "snapshots.target", "target = '/srv/../etc'": "snapshots.target", "target = '/a;b'": "snapshots.target",
		"target = ''": "snapshots.target", "label = 'a/b'": "snapshots.label", "label = '-r'": "snapshots.label", "max_keep = 3": "unknown",
	} {
		writeLabFile(t, file, "[snapshots]\n"+config+"\n")
		lab.want(t, contract.ExitRefused, want, snapshotsUnit, "apply", "--config", file)
	}
}
