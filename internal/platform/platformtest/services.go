package platformtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	systemctlBin = "/usr/bin/systemctl"
	launchctlBin = "/bin/launchctl"
	shellBin     = "/bin/sh"

	unitEnabled  = "enabled"
	unitDisabled = "disabled"
	unitMasked   = "masked"
	unitStatic   = "static"

	unitActive    = "active"
	verbShow      = "show"
	verbEnable    = "enable"
	verbDisable   = "disable"
	verbStart     = "start"
	verbStop      = "stop"
	systemDomain  = "system"
	systemJobs    = systemDomain + "/"
	jobNotFound   = 113
	jobIOError    = 5
	socketSuffix  = ".socket"
	serviceSuffix = ".service"
)

// ErrServicesDead is the failure of every call after DieAfter.
var ErrServicesDead = errors.New("the made-up machine stopped answering")

// serviceTool is what the two stand-ins share: the list of changes, and the ways
// to make them fail.
type serviceTool struct {
	mu       sync.Mutex
	calls    []string
	refuse   map[string]bool
	ignore   map[string]bool
	dieAfter int
}

// Calls returns the changes that were asked for, in order, such as
// "enable ssh.service". Questions are not among them.
func (s *serviceTool) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Refuse makes a change such as "start ssh.service" end with a failure.
func (s *serviceTool) Refuse(change string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse[change] = true
}

// Ignore makes a change end without a failure and without an effect.
func (s *serviceTool) Ignore(change string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ignore[change] = true
}

// DieAfter makes every call fail once n changes were made, as when the machine
// goes away in the middle. Zero is never.
func (s *serviceTool) DieAfter(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dieAfter = n
}

func (s *serviceTool) dead() bool { return s.dieAfter > 0 && len(s.calls) >= s.dieAfter }

// change notes a change. stop is true when it ends here with res.
func (s *serviceTool) change(text string) (res platform.ExecResult, stop bool) {
	s.calls = append(s.calls, text)
	if s.refuse[text] {
		return failed(1, "refused "+text), true
	}
	return platform.ExecResult{}, s.ignore[text]
}

func failed(code int, text string) platform.ExecResult {
	return platform.ExecResult{ExitCode: code, Stderr: text + "\n"}
}

// asCommand answers a command that the engine runs, with the runner of a
// stand-in. The text goes to the places that the engine gave.
func asCommand(ctx context.Context, r platform.CommandRunner, spec platform.LaunchSpec) (contract.CommandResult, error) {
	res, err := r.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
	errs := spec.Stderr
	if errs == nil {
		errs = spec.Output
	}
	for _, to := range []struct {
		w    io.Writer
		text string
	}{{spec.Output, res.Stdout}, {errs, res.Stderr}} {
		if to.w == nil || to.text == "" {
			continue
		}
		if _, writeErr := io.WriteString(to.w, to.text); writeErr != nil {
			err = errors.Join(err, writeErr)
		}
	}
	return contract.CommandResult{ExitCode: res.ExitCode}, err
}

// Unit is one made-up unit of systemd.
type Unit struct {
	// File is the word of systemd for its unit file, such as "enabled",
	// "disabled", "static" or "masked". Empty is a unit that is not installed.
	File string
	// Active is the word of systemd for its state. Empty is "inactive".
	Active string
	// Sub is the second word, such as "auto-restart".
	Sub string
	PID int
	// Reloads counts how often the unit read its files again.
	Reloads int
	// Under is File below a mask.
	Under string
}

func (u Unit) active() bool { return u.Active == unitActive || u.Active == "reloading" }

// Systemctl is an in-memory stand-in for systemctl on a machine with units. It
// never touches the services of the computer it runs on.
type Systemctl struct {
	serviceTool
	units map[string]Unit
	// notes are the notes of linux.UnderMaskDir, by unit.
	notes map[string]string
}

var _ platform.CommandRunner = (*Systemctl)(nil)

// underMaskDir is linux.UnderMaskDir.
const underMaskDir = "/var/lib/agent-workstation-kit/under-mask"

// Note returns the note of how unit was below its mask, or empty.
func (s *Systemctl) Note(unit string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notes[unit]
}

// NewSystemctl returns a stand-in with units. Any other unit is not installed.
func NewSystemctl(units map[string]Unit) *Systemctl {
	s := &Systemctl{units: map[string]Unit{}, notes: map[string]string{}}
	s.refuse, s.ignore = map[string]bool{}, map[string]bool{}
	maps.Copy(s.units, units)
	return s
}

// Unit returns one unit.
func (s *Systemctl) Unit(name string) Unit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.units[name]
}

// Set changes one unit, as a package or another person would.
func (s *Systemctl) Set(name string, u Unit) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.units[name] = u
}

// State is every installed unit as text, for a comparison before and after.
func (s *Systemctl) State() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(s.units)) {
		if u := s.units[name]; u.File != "" {
			b.WriteString(name + " " + u.File + " running=" + strconv.FormatBool(u.active()) + "\n")
		}
	}
	return b.String()
}

// Command answers a command of a part that the engine runs.
func (s *Systemctl) Command(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	return asCommand(ctx, s, spec)
}

// Run answers one call of systemctl, or of the shell line of
// linux.ReloadService.
func (s *Systemctl) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	argv := spec.Argv
	if s.dead() {
		return failed(1, "gone"), ErrServicesDead
	}
	if len(argv) == 6 && argv[0] == shellBin && argv[4] == systemctlBin && strings.Contains(argv[2], "try-reload-or-restart") {
		if !s.units[argv[5]].active() {
			return platform.ExecResult{}, nil
		}
		return s.do("try-reload-or-restart", argv[5]), nil
	}
	if len(argv) >= 6 && argv[0] == shellBin && argv[4] == underMaskDir { // the note of linux.systemd
		switch {
		case len(argv) == 6:
			return platform.ExecResult{Stdout: s.notes[argv[5]]}, nil
		case argv[6] == "":
			delete(s.notes, argv[5])
		default:
			s.notes[argv[5]] = argv[6]
		}
		return platform.ExecResult{}, nil
	}
	if len(argv) < 2 || argv[0] != systemctlBin {
		return failed(127, "unexpected program"), nil
	}
	args := slices.DeleteFunc(slices.Clone(argv[1:]), func(a string) bool { return strings.HasPrefix(a, "-") })
	switch {
	case len(args) == 1 && args[0] == "daemon-reload":
		res, _ := s.change(args[0])
		return res, nil
	case len(args) == 2 && args[0] == verbShow:
		return platform.ExecResult{Stdout: s.show(args[1])}, nil
	case len(args) == 2:
		return s.do(args[0], args[1]), nil
	}
	return failed(1, "unexpected arguments"), nil
}

func (s *Systemctl) show(name string) string {
	u := s.units[name]
	load, active, sub := "loaded", u.Active, u.Sub
	switch u.File {
	case "":
		load = "not-found"
	case unitMasked:
		load = unitMasked
	}
	if active == "" {
		active = "inactive"
	}
	if sub == "" {
		sub = "dead"
	}
	return fmt.Sprintf("LoadState=%s\nActiveState=%s\nSubState=%s\nUnitFileState=%s\nMainPID=%d\n", load, active, sub, u.File, u.PID)
}

func (s *Systemctl) do(verb, name string) platform.ExecResult {
	if res, stop := s.change(verb + " " + name); stop {
		return res
	}
	u := s.units[name]
	missing := failed(5, "Unit "+name+" not found.")
	masked := failed(1, "Unit "+name+" is masked.")
	switch verb {
	case verbEnable, verbDisable:
		switch {
		case u.File == "":
			return failed(1, "Unit file "+name+" does not exist.")
		case u.File == unitMasked:
			return masked
		case u.File == unitStatic: // systemctl only prints a remark
		case verb == verbEnable:
			u.File = unitEnabled
		default:
			u.File = unitDisabled
		}
	case "mask":
		if u.File != unitMasked {
			u.Under, u.File = u.File, unitMasked
		}
	case "unmask":
		if u.File == unitMasked {
			u.File, u.Under = u.Under, ""
		}
	case verbStart:
		service := strings.TrimSuffix(name, socketSuffix) + serviceSuffix
		switch {
		case u.File == "":
			return missing
		case u.File == unitMasked:
			return masked
		case strings.HasSuffix(name, socketSuffix) && !u.active() && s.units[service].active():
			return failed(1, "Socket service "+service+" already active, refusing.")
		}
		u.Active, u.Sub = unitActive, "running"
	case verbStop:
		if u.File == "" && !u.active() {
			return missing
		}
		u.Active, u.Sub, u.PID = "", "", 0
	case "try-reload-or-restart":
		switch {
		case u.File == "":
			return missing
		case u.File == unitMasked:
			return masked
		case u.active():
			u.Reloads++
		}
	default:
		return failed(1, "Unknown command verb "+verb+".")
	}
	s.units[name] = u
	return platform.ExecResult{}
}

// Job is one made-up job of launchd.
type Job struct {
	// Plist is the path of the definition. It must be the one that the part names.
	Plist string
	// Off is Disabled in the definition.
	Off bool
	// Set is "enabled" or "disabled" when somebody turned the job on or off.
	Set    string
	Loaded bool
	PID    int
	// Loads counts how often launchd read the definition.
	Loads int
	// Slow is for how many questions the job still shows after a bootout.
	Slow    int
	leaving int
}

// Launchctl is an in-memory stand-in for launchctl. It never touches the jobs of
// the computer it runs on. The files of the definitions are the caller's.
type Launchctl struct {
	serviceTool
	jobs map[string]Job
}

var _ platform.CommandRunner = (*Launchctl)(nil)

// NewLaunchctl returns a stand-in that knows jobs by their label.
func NewLaunchctl(jobs map[string]Job) *Launchctl {
	l := &Launchctl{jobs: map[string]Job{}}
	l.refuse, l.ignore = map[string]bool{}, map[string]bool{}
	maps.Copy(l.jobs, jobs)
	return l
}

// Job returns one job.
func (l *Launchctl) Job(label string) Job {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.jobs[label]
}

// Set changes one job, as another person or program would.
func (l *Launchctl) Set(label string, j Job) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.jobs[label] = j
}

func (j Job) on() bool { return j.Set == unitEnabled || (j.Set == "" && !j.Off) }

// State is every job as text, for a comparison before and after.
func (l *Launchctl) State() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var b strings.Builder
	for _, label := range slices.Sorted(maps.Keys(l.jobs)) {
		j := l.jobs[label]
		b.WriteString(label + " on=" + strconv.FormatBool(j.on()) + " loaded=" + strconv.FormatBool(j.Loaded) + "\n")
	}
	return b.String()
}

// Command answers a command of a part that the engine runs.
func (l *Launchctl) Command(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	return asCommand(ctx, l, spec)
}

// Run answers one call of launchctl, or of the shell line of
// darwin.RestartDaemon.
func (l *Launchctl) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	argv := spec.Argv
	if l.dead() {
		return failed(1, "gone"), ErrServicesDead
	}
	if len(argv) == 6 && argv[0] == shellBin && argv[4] == launchctlBin && strings.Contains(argv[2], "kickstart") {
		if !l.jobs[strings.TrimPrefix(argv[5], systemJobs)].Loaded {
			return platform.ExecResult{}, nil
		}
		return l.do("kickstart", argv[5]), nil
	}
	if len(argv) == 0 || argv[0] != launchctlBin {
		return failed(127, "unexpected program"), nil
	}
	switch args := argv[1:]; {
	case len(args) == 2 && args[0] == launchctlPrintDisabled && args[1] == systemDomain:
		return platform.ExecResult{Stdout: l.overrides()}, nil
	case len(args) == 2 && args[0] == "print":
		return l.print(strings.TrimPrefix(args[1], systemJobs)), nil
	case len(args) == 3 && args[0] == launchctlBootstrap && args[1] == systemDomain:
		return l.bootstrap(args[2]), nil
	case len(args) == 2 && strings.HasPrefix(args[1], systemJobs):
		return l.do(args[0], args[1]), nil
	}
	return failed(64, "unexpected arguments"), nil
}

func (l *Launchctl) overrides() string {
	var b strings.Builder
	b.WriteString("\n\tdisabled services = {\n\t\t\"com.example.other\" => disabled\n")
	for _, label := range slices.Sorted(maps.Keys(l.jobs)) {
		if set := l.jobs[label].Set; set != "" {
			b.WriteString("\t\t" + strconv.Quote(label) + " => " + set + "\n")
		}
	}
	b.WriteString("\t}\n\tlogin item associations = {\n\t}\n")
	return b.String()
}

func (l *Launchctl) print(label string) platform.ExecResult {
	j := l.jobs[label]
	if !j.Loaded {
		if j.leaving == 0 {
			return failed(jobNotFound, "Could not find service \""+label+"\" in domain for system")
		}
		j.leaving--
		l.jobs[label] = j
	}
	text := "system/" + label + " = {\n\tactive count = 1\n\tpath = " + j.Plist + "\n\tstate = not running\n"
	if j.PID > 0 {
		text = strings.Replace(text, "not running", "running", 1) + fmt.Sprintf("\tpid = %d\n", j.PID)
	}
	return platform.ExecResult{Stdout: text + "}\n"}
}

func (l *Launchctl) bootstrap(plist string) platform.ExecResult {
	if res, stop := l.change("bootstrap " + plist); stop {
		return res
	}
	for label, j := range l.jobs {
		if j.Plist != plist {
			continue
		}
		if j.Loaded || j.leaving > 0 || !j.on() {
			break
		}
		j.Loaded = true
		j.Loads++
		l.jobs[label] = j
		return platform.ExecResult{}
	}
	return failed(jobIOError, "Bootstrap failed: 5: Input/output error")
}

func (l *Launchctl) do(verb, target string) platform.ExecResult {
	label := strings.TrimPrefix(target, systemJobs)
	if res, stop := l.change(verb + " " + label); stop {
		return res
	}
	j := l.jobs[label]
	switch verb {
	case verbEnable:
		j.Set = unitEnabled
	case verbDisable:
		j.Set = unitDisabled
	case "kickstart":
		if !j.Loaded {
			return failed(jobNotFound, "Could not find service")
		}
	case launchctlBootout:
		if !j.Loaded {
			return failed(3, "Boot-out failed: 3: No such process")
		}
		j.Loaded, j.PID, j.leaving = false, 0, j.Slow
		if j.Slow > 0 {
			l.jobs[label] = j
			return failed(36, "Boot-out failed: 36: Operation now in progress")
		}
	default:
		return failed(64, "Unknown subcommand: "+verb)
	}
	l.jobs[label] = j
	return platform.ExecResult{}
}
