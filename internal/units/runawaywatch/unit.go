// Package runawaywatch installs the watch for memory and disk on a Mac: a
// program that runs in the agents' account all day, stops a runaway program,
// and writes down what it stopped, when and why. The watch itself is
// scripts/agent-runaway-watchdog.py; this unit puts it in place as a launch
// agent, loads it, checks it and removes it, without administrator rights.
package runawaywatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

// Errors returned by the runaway-watch unit.
var (
	ErrConfig  = errors.New("invalid runaway-watch configuration")
	ErrProgram = errors.New("the embedded watch program is not usable")
	ErrDrift   = errors.New("runaway-watch files changed since the preview")
	ErrForeign = errors.New("a file with the watch's name was not written by the kit")
	// ErrEdited means that somebody changed a file of the watch.
	ErrEdited = errors.New("somebody changed a file of the watch, and nothing was changed now")
	// ErrBlocked means that a person has to do something first.
	ErrBlocked = errors.New("the watch cannot be installed yet")
	ErrTx      = errors.New("runaway-watch requires file transactions")
)

// Label is the watch's launchd label.
const Label = "wskit.runaway-watch"

const (
	scriptAsset = "scripts/agent-runaway-watchdog.py"
	plistAsset  = "config/launchd/agent-runaway-watchdog.plist.tmpl"

	scriptPrefix = "agent-runaway-watchdog-"
	scriptSuffix = ".py"
	digestChars  = 12

	defaultReadyWait = 30 * time.Second
	defaultPoll      = time.Second

	sysctlBin     = "/usr/sbin/sysctl"
	applyCommand  = "wskit runaway-watch apply --apply"
	editedWayOut  = "Keep what you need from it, move it away and run the command again"
	placeholderID = "__LAUNCHD_LABEL__"
	placeholderER = "__ERROR_LOG__"
	placeholderAR = "    <string>__PROGRAM_ARGUMENTS__</string>\n"
)

// Options describe one account's watch. The fields after Limits replace
// access to the machine in tests.
type Options struct {
	Home string
	// CopyDir is a private folder for the launch agent copy that a restore
	// may need.
	CopyDir string
	// HeavyJobsDir is where `wskit resource-limits run` keeps its files.
	HeavyJobsDir string
	Limits       Limits

	OS  string
	UID *int
	// Runner starts launchctl and sysctl.
	Runner    platform.CommandRunner
	Pythons   []string
	Now       func() time.Time
	ReadyWait time.Duration
	Poll      time.Duration
}

// Unit implements the watch for one account.
type Unit struct {
	home string
	// heavyJobsDir is a folder of another unit. The watch only reads it.
	heavyJobsDir string
	uid          int
	installed    float64 // the Mac's memory in GiB, or 0 if it could not be read
	limits       limits
	script       []byte
	template     string
	stops        []string
	spares       []string
	runner       platform.CommandRunner
	agent        *darwin.UserAgent
	pythons      []string
	now          func() time.Time
	readyWait    time.Duration
	poll         time.Duration
}

var _ contract.Unit = (*Unit)(nil)

// defaultPythons are the Python programs the watch can run with: the kit's
// Homebrew package first, then Apple's developer tools. /usr/bin/python3 is
// left out, because without those tools it only opens an install dialog.
func defaultPythons() []string {
	return []string{
		"/opt/homebrew/opt/python@3.13/bin/python3.13",
		"/usr/local/opt/python@3.13/bin/python3.13",
		"/Library/Developer/CommandLineTools/usr/bin/python3",
		"/Applications/Xcode.app/Contents/Developer/usr/bin/python3",
	}
}

// New validates the request without reading or changing the account's files.
// It asks macOS for the installed memory, because a default depends on it.
func New(ctx context.Context, o Options) (*Unit, error) {
	u, err := newUnit(o)
	if err != nil {
		return nil, err
	}
	u.installed = u.installedMemory(ctx)
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if u.limits, err = o.Limits.resolve(u.installed); err != nil {
		return nil, err
	}
	return u, nil
}

// NewProvider returns the state provider alone, for an undo and for the report
// on an interrupted run. Both take everything else from the journal.
func NewProvider(o Options) (contract.StateProvider, error) {
	u, err := newUnit(o)
	if err != nil {
		return nil, err
	}
	return u.Provider(), nil
}

// newUnit is New without the limits.
func newUnit(o Options) (*Unit, error) {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.OS != platform.Darwin {
		return nil, fmt.Errorf("%w: this command installs the watch on macOS only", platform.ErrUnsupported)
	}
	if !filepath.IsAbs(o.Home) || filepath.Clean(o.Home) != o.Home || o.Home == "/" {
		return nil, fmt.Errorf("%w: home must be a clean absolute account path", ErrConfig)
	}
	if !filepath.IsAbs(o.HeavyJobsDir) {
		return nil, fmt.Errorf("%w: the folder of the heavy jobs must be an absolute path", ErrConfig)
	}
	u := &Unit{
		home: o.Home, heavyJobsDir: o.HeavyJobsDir, uid: os.Getuid(), runner: o.Runner, pythons: o.Pythons,
		now: o.Now, readyWait: o.ReadyWait, poll: o.Poll,
	}
	if o.UID != nil {
		u.uid = *o.UID
	}
	if u.uid <= 0 {
		return nil, fmt.Errorf("%w: run this as the account that agents run in, not as root", ErrConfig)
	}
	if u.runner == nil {
		u.runner = platform.OSCommandRunner{}
	}
	var err error
	if u.script, err = fs.ReadFile(wskit.RunawayWatchFS(), scriptAsset); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrProgram, err)
	}
	template, err := fs.ReadFile(wskit.RunawayWatchFS(), plistAsset)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrProgram, err)
	}
	u.template = string(template)
	if u.stops, u.spares, err = watchedPrograms(u.script); err != nil {
		return nil, err
	}
	if u.pythons == nil {
		u.pythons = defaultPythons()
	}
	if u.now == nil {
		u.now = time.Now
	}
	if u.readyWait <= 0 {
		u.readyWait = defaultReadyWait
	}
	if u.poll <= 0 {
		u.poll = defaultPoll
	}
	u.agent = &darwin.UserAgent{
		Runner: u.runner, UID: u.uid, Label: Label,
		Definition: u.plistPath(), CopyDir: o.CopyDir, Render: u.render, Poll: o.Poll,
	}
	return u, nil
}

// Provider is the state provider the engine needs for this unit.
func (u *Unit) Provider() contract.StateProvider { return u.agent }

// installedMemory returns the Mac's memory in GiB, or 0 if it cannot be read.
// The reason of the free-memory floor then says so.
func (u *Unit) installedMemory(ctx context.Context) float64 {
	res, err := u.runner.Run(ctx, platform.ExecSpec{Argv: []string{sysctlBin, "-n", "hw.memsize"}})
	if err != nil || res.ExitCode != 0 {
		return 0
	}
	n, err := strconv.ParseUint(strings.TrimSpace(res.Stdout), 10, 64)
	if err != nil {
		return 0
	}
	return float64(n) / bytesPerGiB
}

func (u *Unit) programDir() string {
	return filepath.Join(u.home, ".local", "share", "agent-workstation-kit", "runaway-watch")
}
func logDirIn(home string) string {
	return filepath.Join(home, "Library", "Logs", "agent-workstation-kit")
}
func (u *Unit) logDir() string { return logDirIn(u.home) }
func (u *Unit) plistPath() string {
	return filepath.Join(u.home, "Library", "LaunchAgents", Label+".plist")
}

// StartFile is the file that starts the watch. It is there after every apply, and the
// removal takes it away.
func (u *Unit) StartFile() string { return u.plistPath() }

func (u *Unit) errorLog() string   { return filepath.Join(u.programDir(), "watch-errors.log") }
func (u *Unit) statusPath() string { return filepath.Join(u.logDir(), statusFile) }

// LogPath is the file with one line for each stopped program and warning.
func (u *Unit) LogPath() string { return filepath.Join(u.logDir(), logFile) }

// scriptPath carries the program's digest, so launchd's argument list shows
// which version runs, and a new version never overwrites a running one.
func (u *Unit) scriptPath() string {
	return filepath.Join(u.programDir(), scriptPrefix+string(digest(u.script))[:digestChars]+scriptSuffix)
}

// oldScripts are other versions of the watch program in its folder. A file
// that the kit did not write, or that somebody edited, is not one of them.
func (u *Unit) oldScripts() []string {
	// The pattern is fixed, so Glob cannot fail.
	found, _ := filepath.Glob(filepath.Join(u.programDir(), scriptPrefix+"*"+scriptSuffix))
	return slices.DeleteFunc(found, func(p string) bool { return p == u.scriptPath() || !u.untouchedScript(p) })
}

// untouchedScript reports whether path is a watch program as the kit wrote it:
// its name holds the start of its own digest.
func (u *Unit) untouchedScript(path string) bool {
	data, err := readFile(path)
	if err != nil || data == nil {
		return false
	}
	return filepath.Base(path) == scriptPrefix+string(digest(data))[:digestChars]+scriptSuffix
}

// editedScript refuses the program of this version when it holds something
// else. Its name comes from its content, so somebody changed it.
func (u *Unit) editedScript() error {
	data, err := readFile(u.scriptPath())
	if err != nil {
		return err
	}
	if data != nil && !u.untouchedScript(u.scriptPath()) {
		return fmt.Errorf("%w: %s. %s", ErrEdited, u.scriptPath(), editedWayOut)
	}
	return nil
}

func (u *Unit) arguments(python string) []string {
	return []string{
		python, "-I", u.scriptPath(),
		"--platform", platform.Darwin,
		"--role", string(u.limits.role),
		"--uid", strconv.Itoa(u.uid),
		"--enforce",
		"--interval", "3",
		"--rss-cap-gib", number(u.limits.programMemory),
		"--free-memory-floor-gib", number(u.limits.freeMemory),
		"--disk-free-floor-gib", number(u.limits.freeDisk),
		"--disk-floor-action", "warn",
		"--heavy-jobs-dir", u.heavyJobsDir,
		"--log-file", u.LogPath(),
		"--status-file", u.statusPath(),
	}
}

// render returns the start file for an argument list.
func (u *Unit) render(arguments []string) ([]byte, error) {
	for _, p := range []string{placeholderID, placeholderER, placeholderAR} {
		if strings.Count(u.template, p) != 1 {
			return nil, fmt.Errorf("%w: the start file needs %s once", ErrProgram, strings.TrimSpace(p))
		}
	}
	var lines strings.Builder
	for _, a := range arguments {
		// The kit also compares the arguments with what launchctl print shows, line by line.
		text, err := darwin.PlistLine(a)
		if err != nil {
			return nil, fmt.Errorf("%w: the start file: %w", ErrProgram, err)
		}
		lines.WriteString("    <string>" + text + "</string>\n")
	}
	errorLog, err := darwin.PlistLine(u.errorLog())
	if err != nil {
		return nil, fmt.Errorf("%w: the start file: %w", ErrProgram, err)
	}
	return []byte(strings.NewReplacer(
		placeholderAR, lines.String(),
		placeholderID, Label,
		placeholderER, errorLog,
	).Replace(u.template)), nil
}

func usableProgram(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// python returns the first usable Python, or "".
func (u *Unit) python() string {
	for _, p := range u.pythons {
		if usableProgram(p) {
			return p
		}
	}
	return ""
}

// ID is the generated unit ID.
func (*Unit) ID() contract.UnitID { return contract.UnitRunawayWatch }

// Describe declares the program, the start file and the launchd state.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	return contract.Description{
		Unit: u.ID(), Scope: contract.ScopeUser,
		OwnedPaths:     append([]string{u.scriptPath(), u.plistPath()}, u.oldScripts()...),
		OwnedStateKeys: []contract.StateKey{darwin.UserAgentKey(Label)},
	}, contextError(ctx)
}

// step is one change with what Apply needs to make it.
type step struct {
	change contract.Change
	data   []byte          // the new file; nil removes it
	state  *contract.State // the wanted launchd state, for that step only
}

func (u *Unit) stateTarget() string {
	return string(contract.ProviderLaunchd) + ":" + string(darwin.UserAgentKey(Label))
}

func fileStep(path string, before, after []byte) step {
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
	return step{change: ch, data: after}
}

// stateStep always loads the agent again when reload is set, because launchd
// keeps using the start file it read before.
func (u *Unit) stateStep(live darwin.UserAgentJob, want contract.State, reload bool) step {
	have := live.State()
	ch := contract.Change{
		Target: u.stateTarget(), Action: contract.ActionNone, Risk: contract.RiskMedium,
		Before: digest([]byte(have.Value)), After: digest([]byte(want.Value)),
	}
	if have != want || reload {
		ch.Action = contract.ActionSet
	}
	return step{change: ch, state: &want}
}

// installSteps are the changes in the order Apply makes them: the program
// before the start file that names it, and an old program only once launchd
// runs the new one. blocked names what a person has to do first.
func (u *Unit) installSteps(ctx context.Context) (steps []step, blocked []string, err error) {
	current, err := u.ownStartFile()
	if err != nil {
		return nil, nil, err
	}
	in, err := u.agent.SignedIn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read the desktop session: %w", err)
	}
	var live darwin.UserAgentJob
	if !in {
		blocked = append(blocked, "This account has no desktop session. Sign in with it at the Mac's screen or through Screen Sharing, then run the command again.")
	} else {
		off, err := u.agent.Disabled(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("read the disabled launch agents: %w", err)
		}
		if off {
			blocked = append(blocked, "Somebody switched the watch off for this account. To allow it again, run: "+u.enableCommand())
		}
		if live, err = u.agent.Job(ctx); err != nil {
			return nil, nil, fmt.Errorf("read the watch's launchd state: %w", err)
		}
	}
	python := u.python()
	if python == "" {
		return nil, append(blocked, "No Python for the watch was found. Install the kit's packages, or run: xcode-select --install"), nil
	}
	arguments := u.arguments(python)
	start, err := u.render(arguments)
	if err != nil {
		return nil, nil, err
	}
	if err := u.editedScript(); err != nil {
		return nil, nil, err
	}
	script, err := readFile(u.scriptPath())
	if err != nil {
		return nil, nil, err
	}
	program, file := fileStep(u.scriptPath(), script, u.script), fileStep(u.plistPath(), current, start)
	reload := program.change.Action != contract.ActionNone || file.change.Action != contract.ActionNone
	steps = append(steps, program, file, u.stateStep(live, darwin.UserAgentLoaded(arguments), reload))
	old, err := u.removals(u.oldScripts())
	return append(steps, old...), blocked, err
}

func (u *Unit) enableCommand() string {
	return "launchctl enable gui/" + strconv.Itoa(u.uid) + "/" + Label
}

func (u *Unit) removals(paths []string) ([]step, error) {
	var steps []step
	for _, p := range paths {
		data, err := readFile(p)
		if err != nil {
			return nil, err
		}
		steps = append(steps, fileStep(p, data, nil))
	}
	return steps, nil
}

// ownStartFile returns the installed start file, or nil. It refuses a file
// that does not start the kit's watch.
func (u *Unit) ownStartFile() ([]byte, error) {
	data, err := readFile(u.plistPath())
	if err != nil || data == nil {
		return nil, err
	}
	label, arguments, err := darwin.ParseUserAgent(data)
	ours := err == nil && label == Label && slices.ContainsFunc(arguments, func(a string) bool {
		return strings.HasPrefix(a, filepath.Join(u.programDir(), scriptPrefix))
	})
	if !ours {
		return nil, fmt.Errorf("%w: %s. Look at it, move it away and run the command again", ErrForeign, u.plistPath())
	}
	return data, nil
}

// ChangeText says one planned change in plain words.
func (u *Unit) ChangeText(ch contract.Change) string {
	switch {
	case ch.Target != u.stateTarget():
		return string(ch.Action) + " " + ch.Target
	case ch.After == digest([]byte(darwin.UserAgentAbsent().Value)):
		return "stop the watch, and do not start it again"
	case ch.Before == digest([]byte(darwin.UserAgentAbsent().Value)):
		return "start the watch now, and again after each sign-in of this account"
	default:
		return "restart the watch, so that the changes count from now on"
	}
}

func planOf(id contract.UnitID, steps []step, blocked []string) contract.Plan {
	p := contract.Plan{Unit: id, BlockedBy: blocked}
	for _, s := range steps {
		p.Changes = append(p.Changes, s.change)
	}
	return p
}

// Plan reads the live state and returns the changes. It changes nothing.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := contextError(ctx); err != nil {
		return contract.Plan{Unit: u.ID()}, err
	}
	if in.Platform.OS != "" && in.Platform.OS != platform.Darwin {
		return contract.Plan{Unit: u.ID()}, fmt.Errorf("%w: plan platform differs from the target platform", ErrConfig)
	}
	steps, blocked, err := u.installSteps(ctx)
	if err != nil {
		return contract.Plan{Unit: u.ID()}, err
	}
	p := planOf(u.ID(), steps, blocked)
	for _, s := range u.limits.settings {
		if !s.Default {
			p.NonDefaults = append(p.NonDefaults, s.Key)
		}
	}
	return p, nil
}

// Warnings are remarks on this Mac that the preview shows.
func (u *Unit) Warnings() []string {
	if u.installed == 0 || u.limits.freeMemory == 0 || u.limits.freeMemory < u.installed*largeFloorShare {
		return nil
	}
	return []string{
		"This Mac has " + number(twoDecimals(u.installed)) + " GiB of memory, so a floor of " + number(u.limits.freeMemory) +
			" GiB free memory is reached easily, and ordinary builds may be stopped. If the report shows that, lower " +
			string(ConfigFreeMemoryFloor) + ".",
	}
}

// Apply makes the previewed changes.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	steps, blocked, err := u.installSteps(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if len(blocked) > 0 {
		return fmt.Errorf("%w: %w: %s", contract.ErrApplyPreflight, ErrBlocked, strings.Join(blocked, " "))
	}
	return u.applySteps(ctx, tx, p, steps)
}

func (u *Unit) applySteps(ctx context.Context, tx contract.Tx, p contract.Plan, steps []step) error {
	if p.Unit != u.ID() {
		return fmt.Errorf("%w: %w: plan belongs to a different unit", contract.ErrApplyPreflight, ErrConfig)
	}
	if len(steps) != len(p.Changes) {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, ErrDrift)
	}
	for i, s := range steps {
		if s.change != p.Changes[i] {
			return fmt.Errorf("%w: %w: %s", contract.ErrApplyPreflight, ErrDrift, s.change.Target)
		}
	}
	files, ok := tx.(contract.FileTx)
	if !ok {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, ErrTx)
	}
	for _, s := range steps {
		if s.change.Action == contract.ActionNone {
			continue
		}
		if s.state != nil {
			if err := tx.SetState(ctx, u.agent, darwin.UserAgentKey(Label), *s.state); err != nil {
				return fmt.Errorf("change the watch's launchd state: %w", err)
			}
			continue
		}
		if err := files.ReplaceFile(ctx, s.change.Target, s.change.Before, s.data); err != nil {
			return fmt.Errorf("change %q: %w", s.change.Target, err)
		}
	}
	return nil
}

// Verify waits until the watch has reported once, then checks it.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	r := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeFailed}
	if p.Unit != u.ID() {
		return r, fmt.Errorf("%w: plan belongs to a different unit", ErrConfig)
	}
	deadline := time.Now().Add(u.readyWait)
	for {
		rep, err := u.Check(ctx)
		if err != nil {
			return r, err
		}
		if r = rep.Result(); r.Outcome == contract.OutcomeVerified || !time.Now().Before(deadline) {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, contextError(ctx)
		case <-time.After(u.poll):
		}
	}
}

// Status reports whether the watch is installed and runs.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	s := contract.Status{Unit: u.ID(), Drift: []string{}}
	rep, err := u.Check(ctx)
	if err != nil {
		return s, err
	}
	s.Applied = rep.Healthy()
	if rep.Installed {
		for _, c := range rep.Checks {
			if !c.OK {
				s.Drift = append(s.Drift, c.Detail)
			}
		}
	}
	return s, nil
}

// StatusWithReceipt reports to the engine only what somebody edited since the
// last run, so that no apply and no revert takes an edit away. A stopped watch
// and a missing file are what apply repairs.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	s, err := u.Status(ctx)
	if err != nil {
		return s, err
	}
	s.Drift = []string{}
	if last == nil {
		return s, nil
	}
	for _, ch := range last.Changes {
		if ch.Target != u.plistPath() || ch.After == "" {
			continue // editedScript looks after the program
		}
		live, err := readFile(ch.Target)
		if err != nil {
			return s, err
		}
		if live != nil && digest(live) != ch.After {
			s.Drift = append(s.Drift, ch.Target+" was edited")
		}
	}
	return s, nil
}

// Revert removes the watch.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if r.Unit != u.ID() {
		return fmt.Errorf("%w: %w: receipt belongs to a different unit", contract.ErrApplyPreflight, ErrConfig)
	}
	steps, err := u.removeSteps(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	return u.applySteps(ctx, tx, planOf(u.ID(), steps, nil), steps)
}

// removeSteps unload the watch before its files go. The log of stopped
// programs and the error log stay.
func (u *Unit) removeSteps(ctx context.Context) ([]step, error) {
	current, err := u.ownStartFile()
	if err != nil {
		return nil, err
	}
	if err := u.editedScript(); err != nil {
		return nil, err
	}
	live, err := u.agent.Job(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the watch's launchd state: %w", err)
	}
	steps := []step{u.stateStep(live, darwin.UserAgentAbsent(), false)}
	if current != nil {
		steps = append(steps, fileStep(u.plistPath(), current, nil))
	}
	scripts := u.oldScripts()
	if _, err := os.Lstat(u.scriptPath()); err == nil {
		scripts = append(scripts, u.scriptPath())
	}
	old, err := u.removals(scripts)
	return append(steps, old...), err
}

// Removal is the unit's undo as a step of its own, so that the engine
// previews, backs up, checks and recovers it like an install.
type Removal struct{ *Unit }

var _ contract.Unit = Removal{}

// Plan returns the changes that remove the watch.
func (r Removal) Plan(ctx context.Context, _ contract.Inputs) (contract.Plan, error) {
	steps, err := r.removeSteps(ctx)
	if err != nil {
		return contract.Plan{Unit: r.ID()}, err
	}
	return planOf(r.ID(), steps, nil), nil
}

// Apply removes the watch as previewed.
func (r Removal) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	steps, err := r.removeSteps(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	return r.applySteps(ctx, tx, p, steps)
}

// Verify confirms that nothing of the watch is left to run.
func (r Removal) Verify(ctx context.Context, _ contract.Plan) (contract.Result, error) {
	res := contract.Result{Unit: r.ID(), Outcome: contract.OutcomeFailed}
	steps, err := r.removeSteps(ctx)
	if err != nil {
		return res, err
	}
	res.Outcome = contract.OutcomeVerified
	for _, s := range steps {
		gone := s.change.Action == contract.ActionNone
		res.Checks = append(res.Checks, contract.CheckResult{Name: checkRemoved, OK: gone, Detail: s.change.Target})
		if !gone {
			res.Outcome = contract.OutcomeStale
		}
	}
	return res, nil
}

func contextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("runaway watch: %w", err)
	}
	return nil
}

// digest returns "" for an absent file, which differs from an empty one.
func digest(data []byte) contract.Digest {
	if data == nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// readFile returns nil for an absent file and refuses anything that is not a
// regular file. The engine checks the content again before it changes a file.
func readFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrForeign, path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // a fixed name in the account's own folders
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}
