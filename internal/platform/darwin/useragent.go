package darwin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// ErrUserAgent reports a launch agent that launchd refused to load or unload,
// or an invalid request for one.
var ErrUserAgent = errors.New("launch agent")

const (
	launchdKeyPrefix = string(contract.ProviderLaunchd) + "."

	// userAgentNotLoaded is the state value of an agent launchd does not know.
	// The value of a loaded agent is its argument list as JSON.
	userAgentNotLoaded  = "not loaded"
	userAgentSnapshot   = 1
	userAgentUnloadWait = 20 * time.Second
	userAgentPoll       = 500 * time.Millisecond

	// launchctl exits with these when a job is already gone, or is still
	// ending while bootout returns.
	launchctlNoProcess  = 3
	launchctlInProgress = 36

	plistKeyArguments = "ProgramArguments"
	plistKeyLabel     = "Label"
	disabledWord      = "disabled"
)

var validUserAgentLabel = regexp.MustCompile(`^wskit\.[a-z0-9][a-z0-9.-]{0,62}$`)

// UserAgentJob is what launchd reports about one launch agent.
type UserAgentJob struct {
	Loaded    bool
	PID       int
	Arguments []string
}

// UserAgent loads and unloads one launch agent in the account's desktop
// session. It implements contract.StateProvider for contract.ProviderLaunchd,
// so an engine transaction can put the earlier state back. The state is
// whether the agent is loaded, and with which arguments.
//
// It reads `launchctl print`, whose text Apple does not promise to keep. An
// unexpected text is an error, never a guess.
type UserAgent struct {
	Runner platform.CommandRunner
	UID    int
	Label  string
	// Definition is the property list launchd reads at sign-in.
	Definition string
	// CopyDir is a private folder. When a restore needs arguments that
	// Definition does not hold (any more, or yet), the agent is loaded from a
	// copy written here.
	CopyDir string
	// Render returns the property list for an argument list.
	Render func(arguments []string) ([]byte, error)
	// UnloadWait bounds the wait for the old program to end, and Poll is how
	// often its state is read. Zero selects the defaults.
	UnloadWait time.Duration
	Poll       time.Duration
}

var _ contract.StateProvider = (*UserAgent)(nil)

// UserAgentKey is the state key of the launch agent label.
func UserAgentKey(label string) contract.StateKey {
	return contract.StateKey(launchdKeyPrefix + label)
}

// UserAgentLoaded is the state of an agent loaded with arguments.
func UserAgentLoaded(arguments []string) contract.State {
	// A string slice always encodes.
	raw, _ := json.Marshal(arguments)
	return contract.State{Value: string(raw)}
}

// UserAgentAbsent is the state of an agent that is not loaded.
func UserAgentAbsent() contract.State { return contract.State{Value: userAgentNotLoaded} }

// State returns the job as a state value.
func (j UserAgentJob) State() contract.State {
	if !j.Loaded {
		return UserAgentAbsent()
	}
	return UserAgentLoaded(j.Arguments)
}

// Name returns contract.ProviderLaunchd.
func (*UserAgent) Name() contract.StateProviderName { return contract.ProviderLaunchd }

func (a *UserAgent) domain() string { return domainGUIPref + strconv.Itoa(a.UID) }
func (a *UserAgent) target() string { return a.domain() + "/" + a.Label }

func (a *UserAgent) launchctl(ctx context.Context, args ...string) (platform.ExecResult, error) {
	if a.UID <= 0 || !validUserAgentLabel.MatchString(a.Label) {
		return platform.ExecResult{}, fmt.Errorf("%w: invalid account %d or label %q", ErrUserAgent, a.UID, a.Label)
	}
	runner := platform.CommandRunnerFromContext(ctx)
	if runner == nil {
		runner = a.Runner
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	cctx, cancel := context.WithTimeout(ctx, defaultAckTimeout)
	defer cancel()
	res, err := runner.Run(cctx, platform.ExecSpec{Argv: append([]string{launchctlBin}, args...), Env: launchctlEnv()})
	if err != nil {
		return res, fmt.Errorf("launchctl %s: %w", args[0], err)
	}
	return res, nil
}

// SignedIn reports whether the account has a desktop session. Launch agents
// run only in one. Only the statuses of launchd for a domain that is not there
// mean no. Any other one, such as a launchctl that ran out of time, is an error,
// because it does not say that the agent is gone.
func (a *UserAgent) SignedIn(ctx context.Context) (bool, error) {
	res, err := a.launchctl(ctx, launchctlPrint, a.domain())
	switch {
	case err != nil:
		return false, err
	case res.ExitCode == 0:
		return true, nil
	case noDomain(res.ExitCode):
		return false, nil
	}
	return false, fmt.Errorf("%w: %w", ErrUserAgent, refused(res, launchctlPrint, a.domain()))
}

// Disabled reports whether somebody switched the agent off, which also stops
// it from starting at sign-in.
func (a *UserAgent) Disabled(ctx context.Context) (bool, error) {
	res, err := a.launchctl(ctx, "print-disabled", a.domain())
	if err != nil {
		return false, err
	}
	if res.ExitCode != 0 {
		return false, fmt.Errorf("%w: launchctl print-disabled exited %d", ErrUserAgent, res.ExitCode)
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		name, state, ok := strings.Cut(line, "=>")
		if !ok || strings.Trim(strings.TrimSpace(name), `"`) != a.Label {
			continue
		}
		// Older releases print true for a disabled job.
		state = strings.TrimSpace(state)
		return state == disabledWord || state == plistTagTrue, nil
	}
	return false, nil
}

// Job reads what launchd runs now.
func (a *UserAgent) Job(ctx context.Context) (UserAgentJob, error) {
	res, err := a.launchctl(ctx, "print", a.target())
	if err != nil {
		return UserAgentJob{}, err
	}
	switch res.ExitCode {
	case 0:
		return parseUserAgent(res.Stdout)
	case launchctlNotFound:
		return UserAgentJob{}, nil
	default:
		// Without a desktop session there is nothing an agent could run in.
		if in, serr := a.SignedIn(ctx); serr == nil && !in {
			return UserAgentJob{}, nil
		}
		return UserAgentJob{}, fmt.Errorf("%w: launchctl print %s exited %d", ErrUserAgent, a.target(), res.ExitCode)
	}
}

// parseUserAgent reads the process ID and the argument block of a loaded job.
func parseUserAgent(out string) (UserAgentJob, error) {
	job := UserAgentJob{Loaded: true}
	if m := printPID.FindStringSubmatch(out); m != nil {
		pid, err := strconv.Atoi(m[1])
		if err != nil {
			return UserAgentJob{}, fmt.Errorf("%w: process ID %q: %w", ErrUserAgent, m[1], err)
		}
		job.PID = pid
	}
	inside := false
	for _, line := range strings.Split(out, "\n") {
		text := strings.TrimSpace(line)
		switch {
		case !inside:
			inside = text == "arguments = {"
		case text == "}":
			if len(job.Arguments) == 0 {
				return UserAgentJob{}, fmt.Errorf("%w: launchctl print shows an empty argument list", ErrUserAgent)
			}
			return job, nil
		default:
			job.Arguments = append(job.Arguments, text)
		}
	}
	return UserAgentJob{}, fmt.Errorf("%w: launchctl print shows no argument list", ErrUserAgent)
}

// Read returns the agent's state.
func (a *UserAgent) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != UserAgentKey(a.Label) {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	job, err := a.Job(ctx)
	if err != nil {
		return contract.State{}, err
	}
	return job.State(), nil
}

// Write loads the agent with the wanted arguments, or unloads it. An agent
// that is already loaded is always loaded again, so a changed definition takes
// effect now and not at the next sign-in. When the new start fails, it loads the
// earlier agent again, so a failed Write does not leave the account without one.
func (a *UserAgent) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != UserAgentKey(a.Label) {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	arguments, err := decodeUserAgentState(want)
	if err != nil {
		return err
	}
	if arguments == nil {
		return a.unload(ctx)
	}
	path, err := a.definitionFor(arguments)
	if err != nil {
		return err
	}
	before, err := a.Job(ctx)
	if err != nil {
		return err
	}
	if err := a.unload(ctx); err != nil {
		return err
	}
	err = a.load(ctx, path)
	if err == nil || !before.Loaded {
		return err
	}
	if path, backErr := a.definitionFor(before.Arguments); backErr != nil {
		err = errors.Join(err, backErr)
	} else if backErr := a.load(ctx, path); backErr != nil {
		err = errors.Join(err, fmt.Errorf("the earlier agent does not run either: %w", backErr))
	}
	return err
}

func (a *UserAgent) load(ctx context.Context, path string) error {
	res, err := a.launchctl(ctx, "bootstrap", a.domain(), path)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: launchctl bootstrap %s exited %d: %s",
			ErrUserAgent, a.target(), res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// decodeUserAgentState returns nil for an agent that is not loaded.
func decodeUserAgentState(s contract.State) ([]string, error) {
	if s.Value == userAgentNotLoaded {
		return nil, nil
	}
	var arguments []string
	if err := json.Unmarshal([]byte(s.Value), &arguments); err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrInvalidStateValue, err)
	}
	if len(arguments) == 0 || !filepath.IsAbs(arguments[0]) {
		return nil, fmt.Errorf("%w: a loaded agent needs an absolute program path", platform.ErrInvalidStateValue)
	}
	return arguments, nil
}

func (a *UserAgent) unload(ctx context.Context) error {
	job, err := a.Job(ctx)
	if err != nil || !job.Loaded {
		return err
	}
	res, err := a.launchctl(ctx, "bootout", a.target())
	if err != nil {
		return err
	}
	switch res.ExitCode {
	case 0, launchctlNotFound, launchctlNoProcess, launchctlInProgress:
	default:
		return fmt.Errorf("%w: launchctl bootout %s exited %d: %s",
			ErrUserAgent, a.target(), res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	wait, poll := a.UnloadWait, a.Poll
	if wait <= 0 {
		wait = userAgentUnloadWait
	}
	if poll <= 0 {
		poll = userAgentPoll
	}
	deadline := time.Now().Add(wait)
	for {
		if job, err = a.Job(ctx); err != nil || !job.Loaded {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %s did not end within %v", ErrUserAgent, a.target(), wait)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %s to end: %w", a.target(), ctx.Err())
		case <-time.After(poll):
		}
	}
}

// definitionFor returns the file to load arguments from: Definition when it
// holds them, otherwise a fresh private copy.
func (a *UserAgent) definitionFor(arguments []string) (string, error) {
	data, err := os.ReadFile(a.Definition) //nolint:gosec // the unit's own fixed path in the account's home
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read %q: %w", a.Definition, err)
	}
	if err == nil {
		label, held, perr := ParseUserAgent(data)
		if perr == nil && label == a.Label && slices.Equal(held, arguments) {
			return a.Definition, nil
		}
	}
	if a.Render == nil {
		return "", fmt.Errorf("%w: %q does not hold the wanted arguments", ErrUserAgent, a.Definition)
	}
	if data, err = a.Render(arguments); err != nil {
		return "", err
	}
	if err := platform.CheckPrivateDir(a.CopyDir); err != nil {
		return "", fmt.Errorf("folder for the launch agent copy: %w", err)
	}
	path := filepath.Join(a.CopyDir, a.Label+".plist")
	if err := os.WriteFile(path, data, plistMode); err != nil {
		return "", fmt.Errorf("write the launch agent copy: %w", err)
	}
	return path, nil
}

// ParseUserAgent returns the label and arguments of a launch agent file.
func ParseUserAgent(data []byte) (label string, arguments []string, err error) {
	dict, err := parsePlistXML(data)
	if err != nil {
		return "", nil, err
	}
	label, _ = dict[plistKeyLabel].(string)
	items, _ := dict[plistKeyArguments].([]any)
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			return "", nil, fmt.Errorf("%w: a program argument is not a string", ErrInvalidPlist)
		}
		arguments = append(arguments, text)
	}
	return label, arguments, nil
}

type userAgentSnapshotData struct {
	Version int    `json:"version"`
	Label   string `json:"label"`
	State   string `json:"state"`
}

// Snapshot records the agent's state. It holds no process ID, so two
// snapshots of the same state are equal.
func (a *UserAgent) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	job, err := a.Job(ctx)
	if err != nil {
		return contract.Snapshot{}, err
	}
	raw, err := json.Marshal(userAgentSnapshotData{Version: userAgentSnapshot, Label: a.Label, State: job.State().Value})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("encode launch agent state: %w", err)
	}
	return contract.Snapshot{Provider: a.Name(), Data: raw}, nil
}

// savedState reads the state that a snapshot of this agent holds.
func (a *UserAgent) savedState(snapshot []byte) (contract.State, error) {
	var data userAgentSnapshotData
	dec := json.NewDecoder(bytes.NewReader(snapshot))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&data); err != nil {
		return contract.State{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if data.Version != userAgentSnapshot || data.Label != a.Label {
		return contract.State{}, fmt.Errorf("%w: version %d for %q", platform.ErrCorruptSnapshot, data.Version, data.Label)
	}
	return contract.State{Value: data.State}, nil
}

// SavedValues reads the values that a snapshot of this provider holds.
func (a *UserAgent) SavedValues(snapshot []byte) (map[contract.StateKey]string, error) {
	saved, err := a.savedState(snapshot)
	if err != nil {
		return nil, err
	}
	return map[contract.StateKey]string{UserAgentKey(a.Label): saved.Value}, nil
}

// SetCommand is the shell command with which a person brings the agent into
// the wanted state, or empty for a key or value that Write refuses. launchd
// reads the arguments from Definition, so that file has to be right first.
func (a *UserAgent) SetCommand(key contract.StateKey, want contract.State) string {
	if key != UserAgentKey(a.Label) {
		return ""
	}
	arguments, err := decodeUserAgentState(want)
	if err != nil {
		return ""
	}
	unload := "launchctl bootout " + a.target()
	if arguments == nil {
		return unload
	}
	// The agent may not be loaded now. That is no reason to stop.
	return unload + "; launchctl bootstrap " + a.domain() + " '" + strings.ReplaceAll(a.Definition, "'", `'\''`) + "'"
}

// Restore puts the recorded state back. The state already being right is not
// a reason to restart the program.
func (a *UserAgent) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != a.Name() {
		return fmt.Errorf("%w: %q", platform.ErrSnapshotProviderMismatch, s.Provider)
	}
	saved, err := a.savedState(s.Data)
	if err != nil {
		return err
	}
	job, err := a.Job(ctx)
	if err != nil {
		return err
	}
	if job.State() == saved {
		return nil
	}
	return a.Write(ctx, UserAgentKey(a.Label), saved)
}
