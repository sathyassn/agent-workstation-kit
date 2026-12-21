// Package agentplacement puts agent work inside the agent-work ceiling
// whatever starts it (TSK-046): a guarded shell hook for login and
// interactive non-login shells, optional app launchers, the agent-manager
// terminal shell setting as a guided step, and a check that lists agent
// processes still outside the ceiling and can move them when the person
// chooses. The ceiling itself belongs to the resource-limits unit.
package agentplacement

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Errors returned by the agent-placement unit.
var (
	ErrConfig = errors.New("invalid agent-placement configuration")
	ErrDrift  = errors.New("agent-placement files changed")
	ErrTx     = errors.New("agent-placement requires file transactions")
)

// Configuration keys this unit reads.
const (
	// ConfigShellHook is "true" or "false"; unset follows the topology.
	ConfigShellHook contract.ConfigKey = "agent_placement.shell_hook"
	// ConfigLaunchers is a comma-separated list of apps to start in the
	// ceiling: on Linux a user unit (NAME.service) or desktop file
	// (NAME.desktop), on macOS the executable inside an app bundle.
	ConfigLaunchers contract.ConfigKey = "agent_placement.launchers"
)

// WrapperName is the agent-work wrapper's file name. The agent manager's
// terminal shell setting points at it.
const WrapperName = "agent-work-shell"

const (
	linuxOS  = "linux"
	darwinOS = "darwin"

	dropInName  = "50-wskit-agent-placement.conf"
	wrapperMode = 0o755
)

// bashLogins are the files a bash login shell reads, in its order; it reads
// only the first that exists.
var bashLogins = [...]string{".bash_profile", ".bash_login", ".profile"}

var validLinuxLauncher = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,127}\.(service|desktop)$`)

// Process is one process as placement sees it: by cgroup path on Linux, by
// nice level and Mach priority on macOS.
type Process struct {
	PID      int
	PPID     int
	UID      int
	Command  string
	Cgroup   string
	Nice     int
	Priority int
}

// Options specifies one account's placement. Topology is required; an empty
// OS uses the running system. ShellHook nil follows the topology. The fields
// after Launchers replace platform access in tests.
type Options struct {
	Home      string
	OS        string
	Topology  contract.Topology
	ShellHook *bool
	Launchers []string

	// UID is the account's user ID. Zero with an empty Home is refused; the
	// default is the running process's ID.
	UID *int
	// DesktopDirs are the system applications folders searched for a
	// desktop launcher, in priority order.
	DesktopDirs []string
	// AgentCommands are the command names counted as agent processes; the
	// default is the baseline agent CLIs.
	AgentCommands []string
	LinuxWrapper  *linux.WrapperPaths
	DarwinWrapper *darwin.WrapperPaths
	// Processes lists the machine's processes.
	Processes func(ctx context.Context) ([]Process, error)
	// MoveScope moves processes into a new scope in the agent-work slice
	// (Linux); MoveProcess lowers one process to the agent QoS (macOS).
	MoveScope   func(ctx context.Context, pids []int) error
	MoveProcess func(ctx context.Context, pid int) error
}

// DefaultAgentCommands are the baseline agent CLIs the kit installs
// (tooling.install_agents).
func DefaultAgentCommands() []string { return []string{"claude", "codex", "grok"} }

type launcher struct {
	name string
	path string
}

// Unit implements agent placement for one account.
type Unit struct {
	home          string
	os            string
	topology      contract.Topology
	hook          bool
	hookExplicit  bool
	launchers     []launcher
	uid           int
	desktopDirs   []string
	agentCommands []string
	linuxWrapper  linux.WrapperPaths
	darwinWrapper darwin.WrapperPaths
	processes     func(ctx context.Context) ([]Process, error)
	moveScope     func(ctx context.Context, pids []int) error
	moveProcess   func(ctx context.Context, pid int) error
}

var _ contract.Unit = (*Unit)(nil)

// ParseConfig reads this unit's keys from a plan's configuration into o.
func (o Options) ParseConfig(cfg map[contract.ConfigKey]string) (Options, error) {
	if v, ok := cfg[ConfigShellHook]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return o, fmt.Errorf("%w: %s must be true or false", ErrConfig, ConfigShellHook)
		}
		o.ShellHook = &b
	}
	if v, ok := cfg[ConfigLaunchers]; ok {
		o.Launchers = nil
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				o.Launchers = append(o.Launchers, part)
			}
		}
	}
	return o, nil
}

// New validates the request without reading or changing the account's files.
func New(opts Options) (*Unit, error) {
	if !filepath.IsAbs(opts.Home) || filepath.Clean(opts.Home) != opts.Home || opts.Home == "/" {
		return nil, fmt.Errorf("%w: home must be a clean absolute account path", ErrConfig)
	}
	if opts.OS == "" {
		opts.OS = runtime.GOOS
	}
	if opts.OS != linuxOS && opts.OS != darwinOS {
		return nil, fmt.Errorf("%w: agent placement runs on Linux or macOS", ErrConfig)
	}
	if !opts.Topology.Valid() {
		return nil, fmt.Errorf("%w: the account topology must be separate or single", ErrConfig)
	}
	u := &Unit{
		home: opts.Home, os: opts.OS, topology: opts.Topology,
		hook:          opts.Topology == contract.TopologySeparate,
		uid:           os.Getuid(),
		desktopDirs:   linux.DefaultDesktopDirs(),
		agentCommands: DefaultAgentCommands(),
		linuxWrapper:  linux.DefaultWrapperPaths(),
		darwinWrapper: darwin.DefaultWrapperPaths(),
		processes:     opts.Processes,
		moveScope:     opts.MoveScope,
		moveProcess:   opts.MoveProcess,
	}
	if opts.ShellHook != nil {
		u.hook, u.hookExplicit = *opts.ShellHook, true
	}
	if opts.UID != nil {
		u.uid = *opts.UID
	}
	if opts.DesktopDirs != nil {
		u.desktopDirs = slices.Clone(opts.DesktopDirs)
	}
	if opts.AgentCommands != nil {
		u.agentCommands = slices.Clone(opts.AgentCommands)
	}
	if opts.LinuxWrapper != nil {
		u.linuxWrapper = *opts.LinuxWrapper
	}
	if opts.DarwinWrapper != nil {
		u.darwinWrapper = *opts.DarwinWrapper
	}
	seen := map[string]bool{}
	for _, name := range opts.Launchers {
		l, err := u.launcher(name)
		if err != nil {
			return nil, err
		}
		if seen[l.path] {
			return nil, fmt.Errorf("%w: launcher %q is listed twice", ErrConfig, name)
		}
		seen[l.path] = true
		u.launchers = append(u.launchers, l)
	}
	u.defaultPlatform()
	return u, nil
}

func (u *Unit) launcher(name string) (launcher, error) {
	if u.os == darwinOS {
		label, err := darwin.LauncherLabel(name)
		if err != nil {
			return launcher{}, fmt.Errorf("%w: %w", ErrConfig, err)
		}
		return launcher{name: name, path: filepath.Join(u.launchAgents(), label+".plist")}, nil
	}
	if !validLinuxLauncher.MatchString(name) {
		return launcher{}, fmt.Errorf("%w: launcher %q must be a user unit (NAME.service) or a desktop file (NAME.desktop)", ErrConfig, name)
	}
	if strings.HasSuffix(name, ".service") {
		return launcher{name: name, path: filepath.Join(u.userUnits(), name+".d", dropInName)}, nil
	}
	return launcher{name: name, path: filepath.Join(u.applications(), name)}, nil
}

func (u *Unit) defaultPlatform() {
	runner := platform.OSCommandRunner{}
	if u.processes == nil {
		u.processes = func(ctx context.Context) ([]Process, error) {
			if u.os == darwinOS {
				ps, err := darwin.ProcessLister{Runner: runner}.Processes(ctx)
				if err != nil {
					return nil, fmt.Errorf("agent placement: %w", err)
				}
				out := make([]Process, 0, len(ps))
				for _, p := range ps {
					out = append(out, Process{PID: p.PID, PPID: p.PPID, UID: p.UID, Command: p.Command, Nice: p.Nice, Priority: p.Priority})
				}
				return out, nil
			}
			ps, err := linux.ProcReader{}.Processes(ctx)
			if err != nil {
				return nil, fmt.Errorf("agent placement: %w", err)
			}
			out := make([]Process, 0, len(ps))
			for _, p := range ps {
				out = append(out, Process{PID: p.PID, PPID: p.PPID, UID: p.UID, Command: p.Command, Cgroup: p.Cgroup})
			}
			return out, nil
		}
	}
	if u.moveScope == nil {
		u.moveScope = linux.ScopeMover{
			Busctl: "/usr/bin/busctl", Runner: runner, RuntimeDir: "/run/user/" + strconv.Itoa(u.uid),
		}.Move
	}
	if u.moveProcess == nil {
		u.moveProcess = darwin.QoSMover{Runner: runner}.Move
	}
}

func (u *Unit) wrapper() string      { return filepath.Join(u.home, ".local", "bin", WrapperName) }
func (u *Unit) userUnits() string    { return filepath.Join(u.home, ".config", "systemd", "user") }
func (u *Unit) applications() string { return filepath.Join(u.home, ".local", "share", "applications") }
func (u *Unit) launchAgents() string { return filepath.Join(u.home, "Library", "LaunchAgents") }

// WrapperPath is the agent-work wrapper's absolute path: the value for the
// agent manager's terminal shell setting.
func (u *Unit) WrapperPath() string { return u.wrapper() }

// startupFile is one shell startup file and the hook body it gets.
type startupFile struct {
	path string
	kind shellKind
}

// startupFiles are the files read by login and interactive non-login zsh and
// bash. Bash reads the first of .bash_profile, .bash_login and .profile that
// exists, so the hook goes there; with none, .profile is created because it
// does not hide another file.
func (u *Unit) startupFiles() []startupFile {
	login := filepath.Join(u.home, bashLogins[2])
	for _, name := range bashLogins[:2] {
		p := filepath.Join(u.home, name)
		if _, err := os.Lstat(p); err == nil {
			login = p
			break
		}
	}
	return []startupFile{
		{filepath.Join(u.home, ".zprofile"), shellZsh},
		{filepath.Join(u.home, ".zshrc"), shellZsh},
		{login, shellBash},
		{filepath.Join(u.home, ".bashrc"), shellBash},
	}
}

// ID is the generated unit ID.
func (*Unit) ID() contract.UnitID { return contract.UnitAgentPlacement }

// Describe declares the files this request can change: the wrapper, the
// shell startup files, the requested launchers and any earlier kit launcher
// no longer requested.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	d := contract.Description{Unit: u.ID(), Scope: contract.ScopeUser, DependsOn: []contract.UnitID{contract.UnitShell}}
	d.OwnedPaths = append(d.OwnedPaths, u.wrapper())
	for _, f := range u.startupFiles() {
		d.OwnedPaths = append(d.OwnedPaths, f.path)
	}
	launchers, err := u.launcherPaths(ctx)
	if err != nil {
		return d, err
	}
	d.OwnedPaths = append(d.OwnedPaths, launchers...)
	return d, contextError(ctx)
}

// launcherPaths are the requested launcher files, then kit launcher files
// left from an earlier request, which the plan removes.
func (u *Unit) launcherPaths(ctx context.Context) ([]string, error) {
	var paths []string
	for _, l := range u.launchers {
		paths = append(paths, l.path)
	}
	stale, err := u.staleLaunchers(ctx)
	if err != nil {
		return nil, err
	}
	return append(paths, stale...), nil
}

func (u *Unit) staleLaunchers(ctx context.Context) ([]string, error) {
	var found []string
	if u.os == darwinOS {
		matches, _ := filepath.Glob(filepath.Join(u.launchAgents(), "wskit.agent-placement.*.plist"))
		for _, m := range matches {
			if darwin.IsLauncherLabel(strings.TrimSuffix(filepath.Base(m), ".plist")) {
				found = append(found, m)
			}
		}
	} else {
		dropIns, _ := filepath.Glob(filepath.Join(u.userUnits(), "*.service.d", dropInName))
		found = append(found, dropIns...)
		desktops, _ := filepath.Glob(filepath.Join(u.applications(), "*.desktop"))
		for _, m := range desktops {
			data, err := readFile(ctx, m)
			if err != nil {
				return nil, err
			}
			if linux.IsDesktopOverride(data) {
				found = append(found, m)
			}
		}
	}
	var stale []string
	for _, p := range found {
		if !slices.ContainsFunc(u.launchers, func(l launcher) bool { return l.path == p }) {
			stale = append(stale, p)
		}
	}
	slices.Sort(stale)
	return stale, nil
}

// Plan reads the managed files and binds each desired edit to its current
// and desired digests.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p := contract.Plan{Unit: u.ID()}
	if err := contextError(ctx); err != nil {
		return p, err
	}
	if in.Platform.OS != "" && in.Platform.OS != u.os {
		return p, fmt.Errorf("%w: plan platform differs from the target platform", ErrConfig)
	}
	if in.Topology != "" && in.Topology != u.topology {
		return p, fmt.Errorf("%w: plan topology differs from the unit's topology", ErrConfig)
	}
	if u.hookExplicit {
		p.NonDefaults = append(p.NonDefaults, ConfigShellHook)
	}
	if len(u.launchers) > 0 {
		p.NonDefaults = append(p.NonDefaults, ConfigLaunchers)
	}
	edits, err := u.edits(ctx)
	if err != nil {
		return p, err
	}
	for _, e := range edits {
		p.Changes = append(p.Changes, e.change)
	}
	return p, nil
}

type fileEdit struct {
	change contract.Change
	data   []byte
	mode   fs.FileMode
}

func (u *Unit) edits(ctx context.Context) ([]fileEdit, error) {
	var edits []fileEdit
	wrapper := linux.RenderShellWrapper(u.linuxWrapper)
	if u.os == darwinOS {
		wrapper = darwin.RenderShellWrapper(u.darwinWrapper)
	}
	e, err := planEditMode(ctx, u.wrapper(), wrapperMode, func([]byte) ([]byte, error) { return wrapper, nil })
	if err != nil {
		return nil, err
	}
	edits = append(edits, e)
	for _, f := range u.startupFiles() {
		body := hookBody(f.kind, u.wrapper())
		e, err := planEdit(ctx, f.path, func(cur []byte) ([]byte, error) { return editBlock(cur, body, u.hook) })
		if err != nil {
			return nil, err
		}
		edits = append(edits, e)
	}
	for _, l := range u.launchers {
		e, err := planEdit(ctx, l.path, func(cur []byte) ([]byte, error) { return u.renderLauncher(ctx, l, cur) })
		if err != nil {
			return nil, err
		}
		edits = append(edits, e)
	}
	stale, err := u.staleLaunchers(ctx)
	if err != nil {
		return nil, err
	}
	for _, path := range stale {
		e, err := planEdit(ctx, path, func([]byte) ([]byte, error) { return nil, nil })
		if err != nil {
			return nil, err
		}
		edits = append(edits, e)
	}
	return edits, nil
}

func (u *Unit) renderLauncher(ctx context.Context, l launcher, cur []byte) ([]byte, error) {
	switch {
	case u.os == darwinOS:
		label := strings.TrimSuffix(filepath.Base(l.path), ".plist")
		data, err := darwin.RenderLaunchAgent(label, l.name)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrConfig, err)
		}
		if cur != nil && string(cur) != string(data) {
			return nil, fmt.Errorf("%w: %s exists and was not written by the kit", ErrConfig, l.path)
		}
		return data, nil
	case strings.HasSuffix(l.name, ".service"):
		data := linux.RenderServiceDropIn()
		if cur != nil && string(cur) != string(data) {
			return nil, fmt.Errorf("%w: %s exists and was not written by the kit", ErrConfig, l.path)
		}
		return data, nil
	default:
		if cur != nil && !linux.IsDesktopOverride(cur) {
			return nil, fmt.Errorf("%w: your own desktop file override %s already exists; the kit leaves it alone", ErrConfig, l.path)
		}
		if err := contextError(ctx); err != nil {
			return nil, err
		}
		src, _, err := linux.FindDesktopFile(u.desktopDirs, l.name)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrConfig, err)
		}
		data, err := linux.RenderDesktopOverride(src, u.linuxWrapper.SystemdRun)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrConfig, err)
		}
		return data, nil
	}
}

func planEdit(ctx context.Context, path string, edit func([]byte) ([]byte, error)) (fileEdit, error) {
	return planEditMode(ctx, path, 0, edit)
}

func planEditMode(ctx context.Context, path string, wantMode fs.FileMode, edit func([]byte) ([]byte, error)) (fileEdit, error) {
	before, beforeMode, err := readFileStat(ctx, path)
	if err != nil {
		return fileEdit{}, err
	}
	after, err := edit(before)
	if err != nil {
		return fileEdit{}, err
	}
	e := newEdit(path, before, after)
	e.mode = wantMode
	if wantMode != 0 && before != nil && after != nil && e.change.Action == contract.ActionNone && beforeMode.Perm() != wantMode {
		e.change.Action = contract.ActionSet
	}
	return e, nil
}

func newEdit(path string, before, after []byte) fileEdit {
	ch := contract.Change{Target: path, Before: digest(before), After: digest(after), Risk: contract.RiskLow}
	switch {
	case ch.Before == ch.After:
		ch.Action = contract.ActionNone
	case before == nil:
		ch.Action = contract.ActionCreate
	case after == nil:
		ch.Action = contract.ActionRemove
	default:
		ch.Action = contract.ActionReplace
	}
	return fileEdit{change: ch, data: after}
}

func digest(data []byte) contract.Digest {
	if data == nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// Apply makes the approved file changes. A change to the request or to the
// previewed bytes needs a new plan.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if p.Unit != u.ID() {
		return fmt.Errorf("%w: %w: plan belongs to a different unit", contract.ErrApplyPreflight, ErrConfig)
	}
	edits, err := u.edits(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if len(edits) != len(p.Changes) {
		return fmt.Errorf("%w: %w: request differs from its preview", contract.ErrApplyPreflight, ErrDrift)
	}
	for i, e := range edits {
		if e.change != p.Changes[i] {
			return fmt.Errorf("%w: %w: preview no longer matches %q", contract.ErrApplyPreflight, ErrDrift, e.change.Target)
		}
	}
	return u.applyEdits(ctx, tx, edits)
}

func (u *Unit) applyEdits(ctx context.Context, tx contract.Tx, edits []fileEdit) error {
	for _, e := range edits {
		if e.change.Action == contract.ActionNone {
			continue
		}
		files, ok := tx.(contract.FileTx)
		if !ok {
			return ErrTx
		}
		if err := files.ReplaceFile(ctx, e.change.Target, e.change.Before, e.data); err != nil {
			return fmt.Errorf("change %q: %w", e.change.Target, err)
		}
		// Ensure the required mode (for example, the executable wrapper) on
		// create, replace, or mode-only repair (ActionSet).
		if e.mode != 0 && e.data != nil {
			owner := contract.Owner{UID: u.uid, GID: os.Getgid()}
			if err := tx.WriteFile(ctx, e.change.Target, e.data, e.mode, owner); err != nil {
				return fmt.Errorf("set mode of %q: %w", e.change.Target, err)
			}
		}
	}
	return nil
}

// Verify compares the live files with the approved result, checks that the
// wrapper can run, and lists agent processes still outside the ceiling. A
// process started before apply does not make the result stale: the check
// names it and Move offers to move it.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	r := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeFailed}
	if p.Unit != u.ID() {
		return r, fmt.Errorf("%w: plan belongs to a different unit", ErrConfig)
	}
	startup := u.startupKinds()
	r.Outcome = contract.OutcomeVerified
	for _, ch := range p.Changes {
		if !u.known(ch.Target, startup) {
			r.Outcome = contract.OutcomeFailed
			return r, fmt.Errorf("%w: plan has an unknown file %q", ErrConfig, ch.Target)
		}
		data, err := readFile(ctx, ch.Target)
		if err != nil {
			r.Outcome = contract.OutcomeFailed
			return r, err
		}
		check := contract.CheckResult{Name: "agent-placement-file", OK: digest(data) == ch.After, Detail: ch.Target}
		r.Checks = append(r.Checks, check)
		if !check.OK {
			r.Outcome = contract.OutcomeStale
		}
	}
	info, err := os.Stat(u.wrapper())
	exec := err == nil && info.Mode().Perm() == wrapperMode
	r.Checks = append(r.Checks, contract.CheckResult{Name: "agent-placement-wrapper", OK: exec, Detail: u.wrapper()})
	if !exec {
		r.Outcome = contract.OutcomeStale
	}
	report, err := u.Outside(ctx)
	if err != nil {
		return r, err
	}
	r.Checks = append(r.Checks, contract.CheckResult{
		Name: "agent-placement-outside", OK: len(report.Groups) == 0, Detail: report.Summary(),
	})
	return r, contextError(ctx)
}

// Status reports whether the requested settings are already in place.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	s := contract.Status{Unit: u.ID(), Applied: true}
	edits, err := u.edits(ctx)
	if err != nil {
		return s, err
	}
	for _, e := range edits {
		if e.change.Action != contract.ActionNone {
			s.Applied = false
			s.Drift = append(s.Drift, e.change.Target)
		}
	}
	return s, nil
}

// StatusWithReceipt reports drift against what the last verified run left,
// not against the request: a changed request, or a file that was never
// managed, is not drift. A startup file belongs to the person, so only an
// edited hook block counts there.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	s, err := u.Status(ctx)
	if err != nil {
		return s, err
	}
	s.Drift = []string{}
	if last == nil {
		return s, nil
	}
	startup := u.startupKinds()
	for _, ch := range last.Changes {
		kind, isStartup := startup[ch.Target]
		if ch.Action == contract.ActionNone || !u.known(ch.Target, startup) {
			continue
		}
		live, err := readFile(ctx, ch.Target)
		if err != nil {
			return s, err
		}
		if digest(live) == ch.After {
			continue
		}
		if isStartup {
			r, err := findBlock(live)
			if err != nil {
				return s, err
			}
			if !r.present() || bytes.Equal(live[r.start:r.end], render(hookBody(kind, u.wrapper()), r.created)) {
				continue
			}
		}
		s.Drift = append(s.Drift, ch.Target)
	}
	return s, nil
}

func contextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("agent placement: %w", err)
	}
	return nil
}

// readFile never follows a link or waits on a FIFO. An absent file has nil
// bytes, which is distinct from an existing empty file.
func readFile(ctx context.Context, path string) ([]byte, error) {
	data, _, err := readFileStat(ctx, path)
	return data, err
}

func readFileStat(ctx context.Context, path string) ([]byte, fs.FileMode, error) {
	if err := contextError(ctx); err != nil {
		return nil, 0, err
	}
	dir, err := platform.OpenDirNoFollow(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read %q: %w", path, err)
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read %q: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, 0, fmt.Errorf("stat %q: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return nil, 0, fmt.Errorf("%w: %q must be a regular file with one link", ErrConfig, path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, fmt.Errorf("read %q: %w", path, err)
	}
	if int64(len(data)) != st.Size {
		return nil, 0, fmt.Errorf("%w: %q changed during the read", ErrDrift, path)
	}
	return data, fs.FileMode(st.Mode & 0o7777), nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
