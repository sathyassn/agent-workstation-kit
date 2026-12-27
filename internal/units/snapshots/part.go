// Package snapshots is the part that takes a read-only snapshot of a file system
// on Ubuntu, with btrfs or ZFS. A person copies single files back from it. The kit
// never goes back to a snapshot and never deletes one.
package snapshots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// The options of the part.
const (
	KeyTarget contract.ConfigKey = "snapshots.target"
	KeyLabel  contract.ConfigKey = "snapshots.label"
)

// CheckTaken says whether the snapshot of the last apply is still there.
const CheckTaken contract.CheckName = "snapshots.taken"

// The programs of the part.
const (
	Findmnt = "/usr/bin/findmnt"
	Btrfs   = "/usr/bin/btrfs"
	ZFS     = "/usr/sbin/zfs"
	Mkdir   = "/usr/bin/mkdir"
	Chmod   = "/usr/bin/chmod"
)

const (
	defaultTarget = "/"
	defaultLabel  = "baseline"
	// folder is on the file system of the snapshot, because btrfs cannot put it on
	// another one.
	folder    = ".snapshots/wskit"
	zfsPrefix = "@wskit-"
	snapshot  = "snapshot"
)

// ErrInvalidConfig reports an option that the part cannot use.
var ErrInvalidConfig = errors.New("the option is not valid")

// The names go into commands that a person copies, so they have no blanks and no
// signs that a shell reads.
var (
	targetPattern  = regexp.MustCompile(`^/[A-Za-z0-9._/-]*$`)
	labelPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,47}$`)
	datasetPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)
)

// Config are the options with their defaults.
type Config struct{ Target, Label string }

// Keys are the options that the part takes.
func Keys() []contract.ConfigKey { return []contract.ConfigKey{KeyTarget, KeyLabel} }

// ParseConfig reads the options.
func ParseConfig(raw map[contract.ConfigKey]string) (Config, error) {
	c := Config{Target: defaultTarget, Label: defaultLabel}
	if v, ok := raw[KeyTarget]; ok {
		if c.Target = v; !targetPattern.MatchString(v) || path.Clean(v) != v {
			return Config{}, fmt.Errorf("%w: %s is %q; write a full path such as /home, with letters, digits, dots and dashes", ErrInvalidConfig, KeyTarget, v)
		}
	}
	if v, ok := raw[KeyLabel]; ok {
		if c.Label = v; !labelPattern.MatchString(v) {
			return Config{}, fmt.Errorf("%w: %s is %q; write at most 48 small letters, digits, dots and dashes", ErrInvalidConfig, KeyLabel, v)
		}
	}
	return c, nil
}

// Options are the machine that the part works on.
type Options struct {
	// Dir and System are Dir and Host of managed.Options.
	Dir    string
	System platform.HostReader
}

type part struct{ host platform.HostReader }

// New returns the part.
func New(o Options) (*managed.Unit, error) {
	p := part{o.System}
	var u *managed.Unit
	u, err := managed.New(managed.Options{
		Unit:         contract.UnitSnapshots,
		DependsOn:    []contract.UnitID{contract.UnitBaseline},
		Irreversible: []string{"A snapshot stays until a person deletes it."},
		Want:         p.want,
		Check: func(ctx context.Context) ([]contract.CheckResult, error) {
			in, found, err := u.Remembered()
			if err != nil || !found {
				return nil, err //nolint:wrapcheck // managed names the part
			}
			return p.check(ctx, in)
		},
		Dir:  o.Dir,
		Host: o.System,
	})
	if err != nil {
		return nil, fmt.Errorf("set up %s: %w", contract.UnitSnapshots, err)
	}
	return u, nil
}

// plan is the snapshot that some options ask for.
type plan struct {
	// skip says why there is none on this disk, and blocked what a person settles.
	skip, blocked string
	name          string
	taken         bool
	commands      [][]string
	// find is where the files are, and remove deletes the snapshot.
	find, remove, without string
}

func (p part) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	if in.Platform.OS != platform.Linux {
		return managed.Want{Skip: "The kit takes snapshots on Ubuntu only"}, nil
	}
	cfg, err := ParseConfig(in.Config)
	if err != nil {
		return managed.Want{}, err
	}
	s, err := p.look(ctx, cfg)
	switch {
	case err != nil:
		return managed.Want{}, err
	case s.skip != "":
		return managed.Want{Skip: s.skip}, nil
	case s.blocked != "":
		return managed.Want{Blocked: []string{s.blocked}}, nil
	}
	work := managed.Work{
		Target: snapshot + " " + s.name, Needed: !s.taken,
		Stays: "The snapshot " + s.name + " stays. It keeps every file that changes or goes, so it needs more space with time. To delete it: " + s.remove,
	}
	for _, argv := range s.commands {
		work.Commands = append(work.Commands, contract.Command{Argv: argv})
	}
	notes := []string{
		"The snapshot " + s.name + " keeps " + cfg.Target + " as it is now. Its files are in " + s.find + ".",
		s.without,
		"The kit never goes back to a snapshot and never deletes one.",
	}
	if s.taken {
		notes = []string{"The snapshot " + s.name + " is there already and stays as it is. For a new one, choose another " + string(KeyLabel) + "."}
	}
	return managed.Want{Work: []managed.Work{work}, Notes: notes}, nil
}

// look finds out which snapshot the options mean, and whether it is there.
func (p part) look(ctx context.Context, cfg Config) (plan, error) {
	info, err := os.Lstat(p.host.Path(cfg.Target))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return plan{blocked: cfg.Target + " is no folder. Choose another " + string(KeyTarget)}, nil
	}
	if err != nil {
		return plan{}, fmt.Errorf("look at %s: %w", cfg.Target, err)
	}
	m, err := p.mount(ctx, cfg.Target)
	if err != nil {
		return plan{}, err
	}
	tool, packet := Btrfs, "btrfs-progs"
	switch m.FSType {
	case "btrfs":
	case "zfs":
		tool, packet = ZFS, "zfsutils-linux"
	default:
		return plan{skip: "The disk of " + cfg.Target + " has the file system " + m.FSType + ", which has no snapshots. btrfs and ZFS have them"}, nil
	}
	if m.Target != cfg.Target {
		return plan{blocked: cfg.Target + " is a part of the file system at " + m.Target + ". Name that one as " + string(KeyTarget)}, nil
	}
	if _, err := os.Stat(p.host.Path(tool)); err != nil {
		return plan{blocked: tool + " is missing. Install the package " + packet}, nil //nolint:nilerr // a person settles it
	}
	if tool == ZFS {
		return p.zfs(ctx, cfg, m.Source)
	}
	return p.btrfs(ctx, cfg)
}

type mount struct{ FSType, Source, Target string }

// mount is the file system that holds target.
func (p part) mount(ctx context.Context, target string) (mount, error) {
	out, err := p.host.Tool(ctx, Findmnt, "--json", "--output", "FSTYPE,SOURCE,TARGET", "--target", target)
	if err != nil {
		return mount{}, fmt.Errorf("find the file system of %s: %w", target, err)
	}
	var found struct{ Filesystems []mount }
	if err := json.Unmarshal([]byte(out), &found); err != nil {
		return mount{}, fmt.Errorf("find the file system of %s: %w", target, err)
	}
	if len(found.Filesystems) != 1 {
		return mount{}, fmt.Errorf("find the file system of %s: %w: %q", target, platform.ErrInvalidStateValue, out)
	}
	return found.Filesystems[0], nil
}

func (p part) btrfs(ctx context.Context, cfg Config) (plan, error) {
	dir := path.Join(cfg.Target, folder)
	name := path.Join(dir, cfg.Label)
	s := plan{
		name: name, find: name, remove: "sudo btrfs subvolume delete " + name,
		without: "Other subvolumes are not in it, such as a separate /home.",
		// Only an administrator may enter the folder: a snapshot keeps programs with
		// errors that an update has repaired since.
		commands: [][]string{{Mkdir, "-p", dir}, {Chmod, "0700", dir}, {Btrfs, "subvolume", snapshot, "-r", cfg.Target, name}},
	}
	reason, err := p.unsafe(dir)
	if err != nil || reason != "" {
		return plan{blocked: reason}, err
	}
	switch _, err := os.Lstat(p.host.Path(name)); {
	case errors.Is(err, fs.ErrNotExist):
		return s, nil
	case err != nil:
		return plan{}, fmt.Errorf("look at %s: %w", name, err)
	}
	res, err := p.host.RunTool(ctx, Btrfs, "property", "get", "-t", "subvol", name, "ro")
	if err != nil {
		return plan{}, fmt.Errorf("look at %s: %w", name, err)
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "ro=true" {
		return plan{blocked: name + " exists and is not a read-only snapshot. Move it away, or choose another " + string(KeyLabel)}, nil
	}
	s.taken = true
	return s, nil
}

// unsafe says why somebody else than the administrator could lead the commands to
// another place. It looks at every folder on the way to dir that exists.
func (p part) unsafe(dir string) (string, error) {
	owner := func(info fs.FileInfo) uint32 {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			return st.Uid
		}
		return 0
	}
	top, err := os.Lstat(p.host.Path("/"))
	if err != nil {
		return "", fmt.Errorf("look at /: %w", err)
	}
	way := "/"
	for _, name := range strings.Split(dir, "/") {
		way = path.Join(way, name)
		info, err := os.Lstat(p.host.Path(way))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return "", nil
		case err != nil:
			return "", fmt.Errorf("look at %s: %w", way, err)
		case !info.IsDir():
			return way + " is no folder, so the snapshot has no place there. Move it away", nil
		case owner(info) != owner(top) || info.Mode().Perm()&0o022 != 0:
			return "Others than the administrator can change " + way + ", so the kit puts no snapshot there", nil
		}
	}
	return "", nil
}

func (p part) zfs(ctx context.Context, cfg Config, dataset string) (plan, error) {
	if !datasetPattern.MatchString(dataset) {
		return plan{blocked: fmt.Sprintf("The kit cannot work with the ZFS name %q. Take the snapshot yourself with zfs snapshot", dataset)}, nil
	}
	name := dataset + zfsPrefix + cfg.Label
	s := plan{
		name: name, find: path.Join(cfg.Target, ".zfs/snapshot", "wskit-"+cfg.Label), remove: "sudo zfs destroy -r " + name,
		without: "It has a snapshot of every dataset below " + dataset + " too, all from the same moment.",
		// Ubuntu keeps /var and other folders of the system in datasets below the one
		// of /.
		commands: [][]string{{ZFS, snapshot, "-r", name}},
	}
	res, err := p.host.RunTool(ctx, ZFS, "list", "-H", "-t", snapshot, "-o", "name", name)
	switch {
	case err != nil:
		return plan{}, fmt.Errorf("look at %s: %w", name, err)
	case res.ExitCode == 0:
		s.taken = true
	case !strings.Contains(res.Stderr, "does not exist"):
		return plan{}, fmt.Errorf("look at %s: %w: %s", name, platform.ErrProviderCommandFailed, strings.TrimSpace(res.Stderr))
	}
	return s, nil
}

func (p part) check(ctx context.Context, in contract.Inputs) ([]contract.CheckResult, error) {
	cfg, err := ParseConfig(in.Config)
	if err != nil {
		return nil, err
	}
	s, err := p.look(ctx, cfg)
	if err != nil {
		return nil, err
	}
	res := contract.CheckResult{Name: CheckTaken, OK: s.taken, Detail: s.name + " is there"}
	if !s.taken {
		res.Detail = s.skip + s.blocked
		if s.name != "" {
			res.Detail = s.name + " is gone. Take a new one with apply, or undo this part"
		}
	}
	return []contract.CheckResult{res}, nil
}
