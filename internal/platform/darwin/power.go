package darwin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	defaultPmsetBin     = "/usr/bin/pmset"
	defaultPmsetTimeout = 10 * time.Second
	powerSnapshotVer    = 1

	pmsetGet         = "-g"
	pmsetCustom      = "custom"
	pmsetCap         = "cap"
	pmsetWallPower   = "-c"
	pmsetSleep       = "sleep"
	pmsetAutoRestart = "autorestart"

	pmsetSectionAC      = "AC Power:"
	pmsetSectionBattery = "Battery Power:"
	pmsetSectionUPS     = "UPS Power:"
	pmsetCapAC          = "Capabilities for AC Power:"
)

// Sentinel errors of the power provider.
var (
	// ErrPowerOutput reports pmset text that the kit does not understand.
	ErrPowerOutput = errors.New("pmset gave text the kit does not understand")
	// ErrPowerSettingNotKnown reports a setting this Mac does not have.
	ErrPowerSettingNotKnown = errors.New("this Mac does not know the power setting")
	// ErrPowerNotChanged reports a change that pmset accepted and that the
	// next read does not show.
	ErrPowerNotChanged = errors.New("the power setting did not change")
	// ErrPowerChangedByOthers reports a value that neither the earlier state
	// nor the kit explains.
	ErrPowerChangedByOthers = errors.New("somebody else changed the power setting")
)

var (
	powerMinutes = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,4})$`)
	powerSwitch  = regexp.MustCompile(`^[01]$`)
)

// PowerValue is one power setting. Known is false when this Mac does not
// offer the setting; Value is then empty.
type PowerValue struct {
	Known bool
	Value string
}

// PowerSettings is what pmset reports for this Mac.
type PowerSettings struct {
	// Battery is true when pmset holds settings for a battery, which only a
	// portable Mac has.
	Battery bool
	// UPS is true when pmset holds separate settings for a UPS.
	UPS     bool
	Sleep   PowerValue
	Restart PowerValue
}

// Get returns the setting of key. It is not known for a key that the power
// provider does not own.
func (s PowerSettings) Get(key contract.StateKey) PowerValue {
	switch key {
	case platform.PowerKeyACSleep:
		return s.Sleep
	case platform.PowerKeyACAutoRestart:
		return s.Restart
	default:
		return PowerValue{}
	}
}

// PowerProvider manages the wall-power settings of a Mac through pmset(1).
// It implements contract.StateProvider for contract.ProviderPower.
type PowerProvider struct {
	Runner platform.CommandRunner
	// Pmset is the absolute path to pmset; empty uses /usr/bin/pmset.
	Pmset string
	// Timeout bounds each pmset call; zero uses ten seconds.
	Timeout time.Duration

	mu sync.Mutex
	// attempted holds the last value this process tried to write per key, so
	// Restore can tell the kit's own value from a change by somebody else.
	attempted map[contract.StateKey]string
}

var _ contract.StateProvider = (*PowerProvider)(nil)

// NewPowerProvider returns a PowerProvider for the real pmset, after checking
// that only root can replace that program.
func NewPowerProvider() (*PowerProvider, error) {
	if err := platform.CheckTrustedBinary(defaultPmsetBin); err != nil {
		return nil, fmt.Errorf("darwin power provider: %w", err)
	}
	return &PowerProvider{Runner: platform.OSCommandRunner{}, Pmset: defaultPmsetBin}, nil
}

// Name returns contract.ProviderPower.
func (p *PowerProvider) Name() contract.StateProviderName { return contract.ProviderPower }

func (p *PowerProvider) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if p.Runner != nil {
		return p.Runner
	}
	return platform.OSCommandRunner{}
}

func (p *PowerProvider) pmset(ctx context.Context, args ...string) (string, error) {
	limit := p.Timeout
	if limit <= 0 {
		limit = defaultPmsetTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	bin := p.Pmset
	if bin == "" {
		bin = defaultPmsetBin
	}
	what := "pmset " + strings.Join(args, " ")
	res, err := p.runner(ctx).Run(callCtx, platform.ExecSpec{Argv: append([]string{bin}, args...), Env: launchctlEnv()})
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	if err := callCtx.Err(); err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%w: %s exited %d: %s", platform.ErrProviderCommandFailed, what, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return res.Stdout, nil
}

// Settings reads the power settings of this Mac. A setting is known only when
// pmset lists it as a capability and also shows a valid value for it.
func (p *PowerProvider) Settings(ctx context.Context) (PowerSettings, error) {
	if err := ctx.Err(); err != nil {
		return PowerSettings{}, fmt.Errorf("read power settings: %w", err)
	}
	capText, err := p.pmset(ctx, pmsetGet, pmsetCap)
	if err != nil {
		return PowerSettings{}, fmt.Errorf("read power settings: %w", err)
	}
	offered, err := parsePowerCapabilities(capText)
	if err != nil {
		return PowerSettings{}, fmt.Errorf("read power settings: %w", err)
	}
	customText, err := p.pmset(ctx, pmsetGet, pmsetCustom)
	if err != nil {
		return PowerSettings{}, fmt.Errorf("read power settings: %w", err)
	}
	sections, err := parsePowerSections(customText)
	if err != nil {
		return PowerSettings{}, fmt.Errorf("read power settings: %w", err)
	}
	_, battery := sections[pmsetSectionBattery]
	_, ups := sections[pmsetSectionUPS]
	ac := sections[pmsetSectionAC]
	return PowerSettings{
		Battery: battery,
		UPS:     ups,
		Sleep:   knownPowerValue(offered[pmsetSleep], ac, pmsetSleep, powerMinutes),
		Restart: knownPowerValue(offered[pmsetAutoRestart], ac, pmsetAutoRestart, powerSwitch),
	}, nil
}

func knownPowerValue(offered bool, section map[string]string, name string, valid *regexp.Regexp) PowerValue {
	value, shown := section[name]
	if !offered || !shown || !valid.MatchString(value) {
		return PowerValue{}
	}
	return PowerValue{Known: true, Value: value}
}

// parsePowerCapabilities reads "pmset -g cap": a heading and one name per line.
func parsePowerCapabilities(text string) (map[string]bool, error) {
	names := map[string]bool{}
	heading := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case line == pmsetCapAC:
			heading = true
		case strings.HasSuffix(line, ":"):
			// The names below belong to another power source.
			heading = false
		case heading:
			names[line] = true
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: no list of settings for wall power", ErrPowerOutput)
	}
	return names, nil
}

// parsePowerSections reads "pmset -g custom": headings such as "AC Power:",
// each followed by lines with a name and a value. A name can hold spaces.
func parsePowerSections(text string) (map[string]map[string]string, error) {
	sections := map[string]map[string]string{}
	var current map[string]string
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case "":
			continue
		case pmsetSectionAC, pmsetSectionBattery, pmsetSectionUPS:
			if _, twice := sections[trimmed]; twice {
				return nil, fmt.Errorf("%w: %q appears twice", ErrPowerOutput, trimmed)
			}
			current = map[string]string{}
			sections[trimmed] = current
			continue
		}
		if strings.HasSuffix(trimmed, ":") {
			return nil, fmt.Errorf("%w: unknown heading %q", ErrPowerOutput, trimmed)
		}
		if current == nil {
			return nil, fmt.Errorf("%w: a setting stands before the first heading", ErrPowerOutput)
		}
		// pmset can add a remark in brackets, such as who keeps the Mac awake.
		setting, _, _ := strings.Cut(trimmed, " (")
		fields := strings.Fields(setting)
		if len(fields) < 2 {
			continue
		}
		name := strings.Join(fields[:len(fields)-1], " ")
		if _, twice := current[name]; twice {
			return nil, fmt.Errorf("%w: setting %q appears twice", ErrPowerOutput, name)
		}
		current[name] = fields[len(fields)-1]
	}
	if _, ok := sections[pmsetSectionAC]; !ok {
		return nil, fmt.Errorf("%w: no settings for wall power", ErrPowerOutput)
	}
	return sections, nil
}

func pmsetName(key contract.StateKey) (string, *regexp.Regexp, error) {
	switch key {
	case platform.PowerKeyACSleep:
		return pmsetSleep, powerMinutes, nil
	case platform.PowerKeyACAutoRestart:
		return pmsetAutoRestart, powerSwitch, nil
	default:
		return "", nil, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
}

// PowerCommand returns the command with which a person sets key to value.
func PowerCommand(key contract.StateKey, value string) (string, error) {
	name, valid, err := pmsetName(key)
	if err != nil {
		return "", err
	}
	if !valid.MatchString(value) {
		return "", fmt.Errorf("%w: %s cannot be %q", platform.ErrInvalidStateValue, name, value)
	}
	return strings.Join([]string{"sudo", defaultPmsetBin, pmsetWallPower, name, value}, " "), nil
}

// Read returns the value of key. A setting this Mac does not know is an
// error, never an empty or guessed value.
func (p *PowerProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	name, _, err := pmsetName(key)
	if err != nil {
		return contract.State{}, err
	}
	s, err := p.Settings(ctx)
	if err != nil {
		return contract.State{}, err
	}
	v := s.Get(key)
	if !v.Known {
		return contract.State{}, fmt.Errorf("%w: %s", ErrPowerSettingNotKnown, name)
	}
	return contract.State{Value: v.Value}, nil
}

// Write sets key for wall power and reads it back. pmset can end without an
// error and still change nothing, so only the second read counts.
func (p *PowerProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	name, valid, err := pmsetName(key)
	if err != nil {
		return err
	}
	if !valid.MatchString(want.Value) {
		return fmt.Errorf("%w: %s cannot be %q", platform.ErrInvalidStateValue, name, want.Value)
	}
	before, err := p.Read(ctx, key)
	if err != nil {
		return err
	}
	if before.Value == want.Value {
		return nil
	}
	p.remember(key, want.Value)
	if _, err := p.pmset(ctx, pmsetWallPower, name, want.Value); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	after, err := p.Read(ctx, key)
	if err != nil {
		return fmt.Errorf("read %s back: %w", key, err)
	}
	if after.Value != want.Value {
		return fmt.Errorf("%w: %s is %s, wanted %s", ErrPowerNotChanged, name, after.Value, want.Value)
	}
	return nil
}

func (p *PowerProvider) remember(key contract.StateKey, value string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := maps.Clone(p.attempted)
	if next == nil {
		next = map[contract.StateKey]string{}
	}
	next[key] = value
	p.attempted = next
}

// ours reports whether the kit itself explains value: it is the value the kit
// sets on every always-on Mac, or the last one this process tried to write.
func (p *PowerProvider) ours(key contract.StateKey, value string) bool {
	if (key == platform.PowerKeyACSleep && value == platform.PowerValueNeverSleep) ||
		(key == platform.PowerKeyACAutoRestart && value == platform.PowerValueStartAfterFailure) {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	last, ok := p.attempted[key]
	return ok && last == value
}

// powerSnapshot holds the managed settings. A null value is a setting this
// Mac does not know.
type powerSnapshot struct {
	Version int     `json:"version"`
	Sleep   *string `json:"ac_sleep"`
	Restart *string `json:"ac_autorestart"`
}

// Snapshot captures the managed settings.
func (p *PowerProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	s, err := p.Settings(ctx)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", p.Name(), err)
	}
	data, err := json.Marshal(powerSnapshot{
		Version: powerSnapshotVer,
		Sleep:   optString(s.Sleep.Value, s.Sleep.Known),
		Restart: optString(s.Restart.Value, s.Restart.Known),
	})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal %s snapshot: %w", p.Name(), err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: data}, nil
}

// Restore puts the settings of s back. It looks at every setting first and
// writes nothing when one of them holds a value that neither s nor the kit
// explains, because that value belongs to somebody else.
func (p *PowerProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q", platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	snap, err := decodePowerSnapshot(s.Data)
	if err != nil {
		return err
	}
	live, err := p.Settings(ctx)
	if err != nil {
		return fmt.Errorf("restore %s: %w", p.Name(), err)
	}
	type step struct {
		key   contract.StateKey
		value string
	}
	var steps []step
	for _, item := range []struct {
		key  contract.StateKey
		want *string
	}{
		{platform.PowerKeyACSleep, snap.Sleep},
		{platform.PowerKeyACAutoRestart, snap.Restart},
	} {
		cur := live.Get(item.key)
		switch {
		case item.want == nil || (cur.Known && cur.Value == *item.want):
			continue
		case !cur.Known:
			return fmt.Errorf("restore %s: %w", item.key, ErrPowerSettingNotKnown)
		case !p.ours(item.key, cur.Value):
			command, cmdErr := PowerCommand(item.key, *item.want)
			if cmdErr != nil {
				return cmdErr
			}
			return fmt.Errorf("%w: %s is %s and was %s before the kit; to go on, a person decides and sets the earlier value back with: %s",
				ErrPowerChangedByOthers, item.key, cur.Value, *item.want, command)
		}
		steps = append(steps, step{key: item.key, value: *item.want})
	}
	for _, st := range steps {
		if err := p.Write(ctx, st.key, contract.State{Value: st.value}); err != nil {
			return fmt.Errorf("restore %s: %w", p.Name(), err)
		}
	}
	return nil
}

func decodePowerSnapshot(data []byte) (powerSnapshot, error) {
	var snap powerSnapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return powerSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != powerSnapshotVer {
		return powerSnapshot{}, fmt.Errorf("%w: unsupported snapshot version %d", platform.ErrCorruptSnapshot, snap.Version)
	}
	if (snap.Sleep != nil && !powerMinutes.MatchString(*snap.Sleep)) || (snap.Restart != nil && !powerSwitch.MatchString(*snap.Restart)) {
		return powerSnapshot{}, fmt.Errorf("%w: invalid power value", platform.ErrCorruptSnapshot)
	}
	return snap, nil
}
