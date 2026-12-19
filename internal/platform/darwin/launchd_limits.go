package darwin

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// State keys owned by LaunchdLimitsProvider for contract.ProviderLaunchd.
const (
	LaunchdLimitKeyMaxFiles contract.StateKey = "launchd.limit.maxfiles"
	LaunchdLimitKeyMaxProc  contract.StateKey = "launchd.limit.maxproc"

	// DefaultResourceLimitsLabel is the LaunchDaemon label applying maxfiles
	// and maxproc limits at boot on macOS.
	DefaultResourceLimitsLabel = "dev.agent-workstation-kit.resource-limits"
	// DefaultAgentServicePolicyLabel is the label written to the kit's
	// agent-service policy plist on macOS.
	DefaultAgentServicePolicyLabel = "dev.agent-workstation-kit.agent-service-policy"

	launchdLimitSubcmd   = "limit"
	launchdLimitMaxFiles = "maxfiles"
	launchdLimitMaxProc  = "maxproc"
	launchdUnlimited     = "unlimited"

	launchdLimitsSnapshotVer = 1
	minNiceValue             = 0
	maxNiceValue             = 20
	maxLimitValue            = 10_000_000
)

// ErrInvalidResourceConfig reports an invalid macOS resource limit, QoS class,
// nice increment, or launchd ProcessType value.
var ErrInvalidResourceConfig = errors.New("invalid macOS resource configuration")

var validPolicyLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// QoSClass names a macOS taskpolicy(8) Quality of Service tier or the default
// opt-out mode.
type QoSClass string

// Supported macOS QoS settings: taskpolicy -c clamp tiers (maintenance,
// background, utility) plus default (opt out of QoS clamping).
const (
	QoSMaintenance QoSClass = "maintenance"
	QoSBackground  QoSClass = "background"
	QoSUtility     QoSClass = "utility"
	QoSDefault     QoSClass = "default"
)

// AllQoSClasses returns every supported QoSClass in a stable order.
func AllQoSClasses() []QoSClass {
	return []QoSClass{QoSUtility, QoSBackground, QoSMaintenance, QoSDefault}
}

// Valid reports whether q is a known macOS QoS setting.
func (q QoSClass) Valid() bool {
	switch q {
	case QoSMaintenance, QoSBackground, QoSUtility, QoSDefault:
		return true
	default:
		return false
	}
}

// IsTaskpolicyClamp reports whether q is a valid `taskpolicy -c` clamp tier.
// QoSDefault opts out of QoS clamping and must not be passed to `taskpolicy -c`.
func (q QoSClass) IsTaskpolicyClamp() bool {
	switch q {
	case QoSMaintenance, QoSBackground, QoSUtility:
		return true
	default:
		return false
	}
}

// String returns the configuration/flag token for q.
func (q QoSClass) String() string { return string(q) }

// AtLeastAsConstrained reports whether q enforces a priority ceiling that is
// at least as constrained as want (maintenance >= background >= utility >= default).
func (q QoSClass) AtLeastAsConstrained(want QoSClass) bool {
	if !q.Valid() || !want.Valid() {
		return false
	}
	return q.constraintRank() >= want.constraintRank()
}

func (q QoSClass) constraintRank() int {
	switch q {
	case QoSMaintenance:
		return 4
	case QoSBackground:
		return 3
	case QoSUtility:
		return 2
	case QoSDefault:
		return 1
	default:
		return -1
	}
}

// LaunchdProcessType names a launchd.plist(5) ProcessType value.
type LaunchdProcessType string

// Supported macOS launchd ProcessType values.
const (
	ProcessTypeBackground  LaunchdProcessType = "Background"
	ProcessTypeAdaptive    LaunchdProcessType = "Adaptive"
	ProcessTypeStandard    LaunchdProcessType = "Standard"
	ProcessTypeInteractive LaunchdProcessType = "Interactive"
)

// Valid reports whether p is a valid launchd ProcessType.
func (p LaunchdProcessType) Valid() bool {
	switch p {
	case ProcessTypeBackground, ProcessTypeAdaptive, ProcessTypeStandard, ProcessTypeInteractive:
		return true
	default:
		return false
	}
}

// String returns the plist string for p.
func (p LaunchdProcessType) String() string { return string(p) }

// PressureLevel names a macOS kern.memorystatus_vm_pressure_level state.
type PressureLevel string

// Supported macOS memory-pressure states.
const (
	PressureNormal   PressureLevel = "normal"
	PressureWarn     PressureLevel = "warn"
	PressureCritical PressureLevel = "critical"
	PressureUnknown  PressureLevel = "unknown"
)

// String returns the display label for l.
func (l PressureLevel) String() string { return string(l) }

// PressureWarnAction names the runner admission policy under warn pressure.
type PressureWarnAction string

// Supported warn-pressure actions.
const (
	PressureWarnDeferHeavy PressureWarnAction = "defer-heavy"
	PressureWarnNone       PressureWarnAction = "none"
)

// Valid reports whether a is a known warn-pressure action.
func (a PressureWarnAction) Valid() bool {
	return a == PressureWarnDeferHeavy || a == PressureWarnNone
}

// String returns the configuration token for a.
func (a PressureWarnAction) String() string { return string(a) }

// PressureCriticalAction names the runner stop policy under critical pressure.
type PressureCriticalAction string

// Supported critical-pressure actions.
const (
	PressureCriticalStopNewest PressureCriticalAction = "stop-newest-heavy"
	PressureCriticalNone       PressureCriticalAction = "none"
)

// Valid reports whether a is a known critical-pressure action.
func (a PressureCriticalAction) Valid() bool {
	return a == PressureCriticalStopNewest || a == PressureCriticalNone
}

// String returns the configuration token for a.
func (a PressureCriticalAction) String() string { return string(a) }

// ResourceLimit holds a soft/hard pair for `launchctl limit`. A soft or hard
// value of 0 with Unlimited flags represents "unlimited" from live macOS reads.
type ResourceLimit struct {
	Soft          int  `json:"soft"`
	Hard          int  `json:"hard"`
	SoftUnlimited bool `json:"soft_unlimited,omitempty"`
	HardUnlimited bool `json:"hard_unlimited,omitempty"`
}

// FormatState formats l as the two-token string "<soft> <hard>".
func (l ResourceLimit) FormatState() string {
	return formatLimitToken(l.Soft, l.SoftUnlimited) + " " + formatLimitToken(l.Hard, l.HardUnlimited)
}

// Validate checks that l is a well-formed soft/hard limit pair.
func (l ResourceLimit) Validate() error {
	if !l.SoftUnlimited {
		if l.Soft < 1 || l.Soft > maxLimitValue {
			return fmt.Errorf("%w: soft limit %d out of range 1..%d", ErrInvalidResourceConfig, l.Soft, maxLimitValue)
		}
	}
	if !l.HardUnlimited {
		if l.Hard < 1 || l.Hard > maxLimitValue {
			return fmt.Errorf("%w: hard limit %d out of range 1..%d", ErrInvalidResourceConfig, l.Hard, maxLimitValue)
		}
	}
	if l.SoftUnlimited && !l.HardUnlimited {
		return fmt.Errorf("%w: soft limit cannot be unlimited when hard limit is finite", ErrInvalidResourceConfig)
	}
	if !l.SoftUnlimited && !l.HardUnlimited && l.Soft > l.Hard {
		return fmt.Errorf("%w: soft limit %d exceeds hard limit %d", ErrInvalidResourceConfig, l.Soft, l.Hard)
	}
	return nil
}

// ParseResourceLimit parses "<soft> <hard>" where each token is a positive
// integer or "unlimited".
func ParseResourceLimit(raw string) (ResourceLimit, error) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) != 2 {
		return ResourceLimit{}, fmt.Errorf("%w: expected two tokens (<soft> <hard>)", ErrInvalidResourceConfig)
	}
	soft, softUnlim, err := parseLimitToken(fields[0])
	if err != nil {
		return ResourceLimit{}, err
	}
	hard, hardUnlim, err := parseLimitToken(fields[1])
	if err != nil {
		return ResourceLimit{}, err
	}
	lim := ResourceLimit{
		Soft:          soft,
		Hard:          hard,
		SoftUnlimited: softUnlim,
		HardUnlimited: hardUnlim,
	}
	if err := lim.Validate(); err != nil {
		return ResourceLimit{}, err
	}
	return lim, nil
}

func parseLimitToken(tok string) (int, bool, error) {
	if tok == launchdUnlimited {
		return 0, true, nil
	}
	v, err := strconv.Atoi(tok)
	if err != nil {
		return 0, false, fmt.Errorf("%w: invalid limit token %q", ErrInvalidResourceConfig, tok)
	}
	return v, false, nil
}

func formatLimitToken(v int, unlim bool) string {
	if unlim {
		return launchdUnlimited
	}
	return strconv.Itoa(v)
}

// LaunchdLimitsProvider manages macOS launchctl limit maxfiles and maxproc.
// It implements contract.StateProvider for contract.ProviderLaunchd.
type LaunchdLimitsProvider struct {
	Runner platform.CommandRunner
	// Launchctl is the absolute path to launchctl; empty uses /bin/launchctl.
	Launchctl string
}

var _ contract.StateProvider = (*LaunchdLimitsProvider)(nil)

// NewLaunchdLimitsProvider returns a LaunchdLimitsProvider wired to the system
// /bin/launchctl binary after verifying it is root-owned and not world-writable.
func NewLaunchdLimitsProvider() (*LaunchdLimitsProvider, error) {
	if err := platform.CheckTrustedBinary(launchctlBin); err != nil {
		return nil, fmt.Errorf("darwin launchd limits provider: %w", err)
	}
	return &LaunchdLimitsProvider{
		Runner:    platform.OSCommandRunner{},
		Launchctl: launchctlBin,
	}, nil
}

// Name returns contract.ProviderLaunchd.
func (p *LaunchdLimitsProvider) Name() contract.StateProviderName {
	return contract.ProviderLaunchd
}

func (p *LaunchdLimitsProvider) bin() string {
	if p != nil && p.Launchctl != "" {
		return p.Launchctl
	}
	return launchctlBin
}

func (p *LaunchdLimitsProvider) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if p != nil && p.Runner != nil {
		return p.Runner
	}
	return platform.OSCommandRunner{}
}

func launchdLimitName(key contract.StateKey) (string, error) {
	switch key {
	case LaunchdLimitKeyMaxFiles:
		return launchdLimitMaxFiles, nil
	case LaunchdLimitKeyMaxProc:
		return launchdLimitMaxProc, nil
	default:
		return "", fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
}

// Read queries `launchctl limit <name>` and returns "<soft> <hard>".
func (p *LaunchdLimitsProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	lim, err := p.readLimit(ctx, key)
	if err != nil {
		return contract.State{}, err
	}
	return contract.State{Value: lim.FormatState()}, nil
}

func (p *LaunchdLimitsProvider) readLimit(ctx context.Context, key contract.StateKey) (ResourceLimit, error) {
	if err := ctx.Err(); err != nil {
		return ResourceLimit{}, fmt.Errorf("read %s: %w", key, err)
	}
	name, err := launchdLimitName(key)
	if err != nil {
		return ResourceLimit{}, err
	}
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), launchdLimitSubcmd, name},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return ResourceLimit{}, fmt.Errorf("read %s: %w", key, err)
	}
	if res.ExitCode != 0 {
		return ResourceLimit{}, fmt.Errorf("%w: launchctl limit %s exited %d: %s",
			platform.ErrProviderCommandFailed, name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return parseLaunchctlLimitOutput(name, res.Stdout)
}

func parseLaunchctlLimitOutput(wantName, out string) (ResourceLimit, error) {
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == wantName {
			return ParseResourceLimit(fields[1] + " " + fields[2])
		}
	}
	return ResourceLimit{}, fmt.Errorf("%w: launchctl limit output missing %s", platform.ErrProviderCommandFailed, wantName)
}

// Write applies `launchctl limit <name> <soft> <hard>` for key.
func (p *LaunchdLimitsProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	name, err := launchdLimitName(key)
	if err != nil {
		return err
	}
	lim, err := ParseResourceLimit(want.Value)
	if err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	return p.writeLimit(ctx, name, lim)
}

func (p *LaunchdLimitsProvider) writeLimit(ctx context.Context, name string, lim ResourceLimit) error {
	if err := lim.Validate(); err != nil {
		return err
	}
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), launchdLimitSubcmd, name, formatLimitToken(lim.Soft, lim.SoftUnlimited), formatLimitToken(lim.Hard, lim.HardUnlimited)},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return fmt.Errorf("launchctl limit %s: %w", name, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: launchctl limit %s exited %d: %s",
			platform.ErrProviderCommandFailed, name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

type launchdLimitsSnapshot struct {
	Version  int           `json:"version"`
	MaxFiles ResourceLimit `json:"maxfiles"`
	MaxProc  ResourceLimit `json:"maxproc"`
}

// Snapshot reads both maxfiles and maxproc into one versioned JSON snapshot.
func (p *LaunchdLimitsProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", p.Name(), err)
	}
	mf, err := p.readLimit(ctx, LaunchdLimitKeyMaxFiles)
	if err != nil {
		return contract.Snapshot{}, err
	}
	mp, err := p.readLimit(ctx, LaunchdLimitKeyMaxProc)
	if err != nil {
		return contract.Snapshot{}, err
	}
	snap := launchdLimitsSnapshot{
		Version:  launchdLimitsSnapshotVer,
		MaxFiles: mf,
		MaxProc:  mp,
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal %s snapshot: %w", p.Name(), err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: data}, nil
}

// Restore replays the maxfiles and maxproc limits captured in s.
func (p *LaunchdLimitsProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("restore %s: %w", p.Name(), err)
	}
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	var snap launchdLimitsSnapshot
	dec := json.NewDecoder(bytes.NewReader(s.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != launchdLimitsSnapshotVer {
		return fmt.Errorf("%w: unsupported snapshot version %d", platform.ErrCorruptSnapshot, snap.Version)
	}
	if err := snap.MaxFiles.Validate(); err != nil {
		return fmt.Errorf("%w: maxfiles: %w", platform.ErrCorruptSnapshot, err)
	}
	if err := snap.MaxProc.Validate(); err != nil {
		return fmt.Errorf("%w: maxproc: %w", platform.ErrCorruptSnapshot, err)
	}
	if err := p.writeLimit(ctx, launchdLimitMaxFiles, snap.MaxFiles); err != nil {
		return err
	}
	if err := p.writeLimit(ctx, launchdLimitMaxProc, snap.MaxProc); err != nil {
		return err
	}
	return nil
}

// RenderLaunchdLimitsPlist renders the boot-time LaunchDaemon plist that
// enforces launchctl limit maxfiles and maxproc across reboots.
func RenderLaunchdLimitsPlist(label string, maxfiles, maxproc ResourceLimit) ([]byte, error) {
	if !validPolicyLabel.MatchString(label) {
		return nil, fmt.Errorf("%w: invalid launchd label %q", ErrInvalidResourceConfig, label)
	}
	if err := maxfiles.Validate(); err != nil {
		return nil, fmt.Errorf("maxfiles: %w", err)
	}
	if err := maxproc.Validate(); err != nil {
		return nil, fmt.Errorf("maxproc: %w", err)
	}
	if maxfiles.SoftUnlimited || maxfiles.HardUnlimited || maxproc.SoftUnlimited || maxproc.HardUnlimited {
		return nil, fmt.Errorf("%w: boot LaunchDaemon requires finite limits", ErrInvalidResourceConfig)
	}

	cmd := fmt.Sprintf("%s limit %s %d %d && %s limit %s %d %d",
		launchctlBin, launchdLimitMaxFiles, maxfiles.Soft, maxfiles.Hard,
		launchctlBin, launchdLimitMaxProc, maxproc.Soft, maxproc.Hard)

	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	if err := writePlistString(&b, "Label", label); err != nil {
		return nil, err
	}
	b.WriteString("<key>ProgramArguments</key>\n<array>\n")
	for _, arg := range []string{shellBin, "-c", cmd} {
		if err := writePlistArrayString(&b, arg); err != nil {
			return nil, err
		}
	}
	b.WriteString("</array>\n")
	b.WriteString("<key>RunAtLoad</key><true/>\n")
	b.WriteString("<key>ServiceIPC</key><false/>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes(), nil
}

// RenderAgentServicePolicyPlist renders the kit's agent-service launchd policy
// plist carrying ProcessType, Nice, SoftResourceLimits, and HardResourceLimits.
func RenderAgentServicePolicyPlist(label string, procType LaunchdProcessType, nice int, maxfiles, maxproc ResourceLimit) ([]byte, error) {
	if !validPolicyLabel.MatchString(label) {
		return nil, fmt.Errorf("%w: invalid launchd label %q", ErrInvalidResourceConfig, label)
	}
	if !procType.Valid() {
		return nil, fmt.Errorf("%w: unsupported launchd ProcessType %q", ErrInvalidResourceConfig, procType)
	}
	if nice < minNiceValue || nice > maxNiceValue {
		return nil, fmt.Errorf("%w: nice %d out of range %d..%d", ErrInvalidResourceConfig, nice, minNiceValue, maxNiceValue)
	}
	if err := maxfiles.Validate(); err != nil {
		return nil, fmt.Errorf("maxfiles: %w", err)
	}
	if err := maxproc.Validate(); err != nil {
		return nil, fmt.Errorf("maxproc: %w", err)
	}
	if maxfiles.SoftUnlimited || maxfiles.HardUnlimited || maxproc.SoftUnlimited || maxproc.HardUnlimited {
		return nil, fmt.Errorf("%w: agent-service policy plist requires finite limits", ErrInvalidResourceConfig)
	}

	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	if err := writePlistString(&b, "Label", label); err != nil {
		return nil, err
	}
	if err := writePlistString(&b, "ProcessType", procType.String()); err != nil {
		return nil, err
	}
	b.WriteString("<key>Nice</key><integer>" + strconv.Itoa(nice) + "</integer>\n")
	b.WriteString("<key>SoftResourceLimits</key>\n<dict>\n")
	b.WriteString("  <key>NumberOfFiles</key><integer>" + strconv.Itoa(maxfiles.Soft) + "</integer>\n")
	b.WriteString("  <key>NumberOfProcesses</key><integer>" + strconv.Itoa(maxproc.Soft) + "</integer>\n")
	b.WriteString("</dict>\n")
	b.WriteString("<key>HardResourceLimits</key>\n<dict>\n")
	b.WriteString("  <key>NumberOfFiles</key><integer>" + strconv.Itoa(maxfiles.Hard) + "</integer>\n")
	b.WriteString("  <key>NumberOfProcesses</key><integer>" + strconv.Itoa(maxproc.Hard) + "</integer>\n")
	b.WriteString("</dict>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes(), nil
}

func writePlistString(b *bytes.Buffer, key, val string) error {
	b.WriteString("<key>")
	if err := xml.EscapeText(b, []byte(key)); err != nil {
		return fmt.Errorf("escape plist key: %w", err)
	}
	b.WriteString("</key><string>")
	if err := xml.EscapeText(b, []byte(val)); err != nil {
		return fmt.Errorf("escape plist value: %w", err)
	}
	b.WriteString("</string>\n")
	return nil
}

func writePlistArrayString(b *bytes.Buffer, val string) error {
	b.WriteString("  <string>")
	if err := xml.EscapeText(b, []byte(val)); err != nil {
		return fmt.Errorf("escape plist array string: %w", err)
	}
	b.WriteString("</string>\n")
	return nil
}
