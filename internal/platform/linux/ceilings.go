package linux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Constants for Linux desktop-service ceilings and agent-work slice placement.
const (
	AgentWorkSlice            = "agent-work.slice"
	DropInFileName            = "50-agent-workstation-kit.conf"
	DefaultUserUnitDir        = "/etc/systemd/user"
	DefaultDockerDaemonConfig = "/etc/docker/daemon.json"
	DefaultPodmanConfDir      = "/etc/containers/containers.conf.d"
	RestartOnFailure          = "on-failure"
	ManagedHeaderPrefix       = "# Managed by wskit (resource-limits):"

	loadStateLoaded  = "loaded"
	propInfinity     = "infinity"
	propNotSet       = "[not set]"
	systemctlShowCmd = "show"
	maxCPUQuotaPct   = 100000
)

// RootlessDockerDaemonConfigPath returns the per-account rootless Docker
// daemon.json path under XDG_CONFIG_HOME or ~/.config/docker/daemon.json.
func RootlessDockerDaemonConfigPath(userHome, xdgConfigHome string) string {
	base := strings.TrimSpace(xdgConfigHome)
	if base == "" {
		base = filepath.Join(strings.TrimSpace(userHome), ".config")
	}
	return filepath.Join(base, "docker", "daemon.json")
}

// RootlessPodmanConfDir returns the per-account rootless Podman containers.conf.d
// directory under XDG_CONFIG_HOME or ~/.config/containers/containers.conf.d.
func RootlessPodmanConfDir(userHome, xdgConfigHome string) string {
	base := strings.TrimSpace(xdgConfigHome)
	if base == "" {
		base = filepath.Join(strings.TrimSpace(userHome), ".config")
	}
	return filepath.Join(base, "containers", "containers.conf.d")
}

// Sentinel errors returned by Linux ceiling helpers.
var (
	ErrInvalidUnitName         = errors.New("invalid systemd unit name")
	ErrInvalidCeilingValue     = errors.New("invalid resource ceiling value")
	ErrInvalidSliceName        = errors.New("invalid systemd slice name")
	ErrConflictingCgroupParent = errors.New("conflicting container cgroup parent or cgroups mode")
	ErrRestartNotTriggered     = errors.New("service restart requires an explicit person trigger")
	ErrServiceNotAllowlisted   = errors.New("service is not in the restart-safe allowlist")
	ErrSystemDaemonRefused     = errors.New("system daemons are never restarted by this action")
	ErrSystemctlFailed         = errors.New("systemctl command failed")
)

var (
	validUserServiceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@._-]{0,127}\.service$`)
	validSliceName       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.slice$`)
	validTransientScope  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.scope$`)
)

// knownSystemDaemons lists system-level daemons that must never be restarted by
// the user-service restart action, even if a caller passes them in an allowlist.
func isRefusedSystemDaemon(unit string) bool {
	switch unit {
	case "sshd.service", "ssh.service", "systemd-journald.service", "systemd-udevd.service",
		"systemd-logind.service", "systemd-networkd.service", "systemd-resolved.service",
		"systemd-oomd.service", "NetworkManager.service", "tailscaled.service",
		"ufw.service", "polkit.service", "dbus.service", "dbus-broker.service",
		"gdm.service", "gdm3.service", "lightdm.service", "sddm.service",
		"nxserver.service", "cron.service", "rsyslog.service", "auditd.service":
		return true
	default:
		return strings.HasPrefix(unit, "systemd-") || strings.Contains(unit, "/")
	}
}

// ServiceCeiling describes per-service memory, CPU and restart directives.
type ServiceCeiling struct {
	Unit       string
	MemoryHigh string
	MemoryMax  string
	CPUQuota   string
	Restart    string
}

// ServiceUsage holds measured normal usage read from systemd for one user service.
type ServiceUsage struct {
	Unit               string
	LoadState          string
	ActiveState        string
	MemoryCurrentBytes uint64
	HasMemory          bool
	CPUUsageNSec       uint64
	HasCPU             bool
}

// ServiceLimitsState holds live resource limit properties reported by systemd.
type ServiceLimitsState struct {
	Unit               string
	LoadState          string
	ActiveState        string
	MemoryHigh         string
	MemoryMax          string
	CPUQuotaPerSecUSec string
	Restart            string
	Slice              string
}

// UserSystemd inspects and controls user-manager systemd units.
type UserSystemd struct {
	Runner      platform.CommandRunner
	Bin         Binaries
	UID         int
	RunUserRoot string
	UserUnitDir string
}

func (u *UserSystemd) binaries() Binaries {
	b, d := u.Bin, DefaultBinaries()
	if b.SystemdRun == "" {
		b.SystemdRun = d.SystemdRun
	}
	if b.Systemctl == "" {
		b.Systemctl = d.Systemctl
	}
	if b.Shell == "" {
		b.Shell = d.Shell
	}
	return b
}

func (u *UserSystemd) unitDir() string {
	if u.UserUnitDir != "" {
		return u.UserUnitDir
	}
	return DefaultUserUnitDir
}

const (
	envXDGRuntimeDir         = "XDG_RUNTIME_DIR"
	envDBusSessionBusAddress = "DBUS_SESSION_BUS_ADDRESS"
	flagLogLevel             = "--log-level"
	flagConfig               = "--config"
	flagHelp                 = "--help"
	flagVersion              = "--version"
	flagCgroupManager        = "--cgroup-manager"
	flagQuiet                = "--quiet"
	valCgroupManagerSystemd  = "systemd"
	valCgroupsEnabled        = "enabled"
	subcmdContainerRun       = "run"
	subcmdContainerCreate    = "create"
)

// TargetBusEnv returns the user systemd runtime directory and D-Bus session
// bus address bound to u.UID and u.RunUserRoot. Both read-only probes and
// contained daemon-reload calls use this exact target binding.
func (u *UserSystemd) TargetBusEnv() map[string]string {
	root := u.RunUserRoot
	if root == "" {
		root = defaultRunUser
	}
	dir := filepath.Join(root, strconv.Itoa(u.UID))
	return map[string]string{
		envXDGRuntimeDir:         dir,
		envDBusSessionBusAddress: "unix:path=" + filepath.Join(dir, "bus"),
	}
}

func (u *UserSystemd) env() []string {
	bus := u.TargetBusEnv()
	return []string{
		supervisorPath,
		hostnamectlLocaleEnv,
		envXDGRuntimeDir + "=" + bus[envXDGRuntimeDir],
		envDBusSessionBusAddress + "=" + bus[envDBusSessionBusAddress],
	}
}

func (u *UserSystemd) runner() platform.CommandRunner {
	if u.Runner != nil {
		return u.Runner
	}
	return platform.OSCommandRunner{}
}

// ValidateUserServiceName checks that unit is a safe systemd .service name.
func ValidateUserServiceName(unit string) error {
	if !validUserServiceName.MatchString(unit) || strings.Contains(unit, "..") {
		return fmt.Errorf("%w: %q", ErrInvalidUnitName, unit)
	}
	return nil
}

// ValidateSliceName checks that slice is a safe systemd .slice name.
func ValidateSliceName(slice string) error {
	if !validSliceName.MatchString(slice) || strings.Contains(slice, "..") {
		return fmt.Errorf("%w: %q", ErrInvalidSliceName, slice)
	}
	return nil
}

// DropInPath returns the managed drop-in file path for unit.
func (u *UserSystemd) DropInPath(unit string) (string, error) {
	if err := ValidateUserServiceName(unit); err != nil {
		return "", err
	}
	return filepath.Join(u.unitDir(), unit+".d", DropInFileName), nil
}

// ParseSystemdSize parses a systemd binary byte size such as 256M, 512M, or 2G.
func ParseSystemdSize(s string) (uint64, error) {
	if s == "" || strings.TrimSpace(s) != s || strings.ContainsAny(s, "\r\n\x00") {
		return 0, fmt.Errorf("%w: invalid size %q", ErrInvalidCeilingValue, s)
	}
	var mult uint64 = 1
	numPart := s
	switch s[len(s)-1] {
	case 'K':
		mult = 1 << 10
		numPart = s[:len(s)-1]
	case 'M':
		mult = 1 << 20
		numPart = s[:len(s)-1]
	case 'G':
		mult = 1 << 30
		numPart = s[:len(s)-1]
	case 'T':
		mult = 1 << 40
		numPart = s[:len(s)-1]
	}
	if numPart == "" {
		return 0, fmt.Errorf("%w: missing digits in size %q", ErrInvalidCeilingValue, s)
	}
	n, err := strconv.ParseUint(numPart, 10, 64)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("%w: size %q must be a positive integer", ErrInvalidCeilingValue, s)
	}
	if n > math.MaxUint64/mult {
		return 0, fmt.Errorf("%w: size %q overflows uint64", ErrInvalidCeilingValue, s)
	}
	return n * mult, nil
}

// ParseCPUQuotaPercent parses a positive systemd CPUQuota percentage such as 50%.
func ParseCPUQuotaPercent(s string) (int, error) {
	if !strings.HasSuffix(s, "%") || strings.TrimSpace(s) != s || strings.ContainsAny(s, "\r\n\x00") {
		return 0, fmt.Errorf("%w: CPUQuota %q must end with %%", ErrInvalidCeilingValue, s)
	}
	raw := strings.TrimSuffix(s, "%")
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > maxCPUQuotaPct {
		return 0, fmt.Errorf("%w: CPUQuota %q must be between 1%% and %d%%", ErrInvalidCeilingValue, s, maxCPUQuotaPct)
	}
	return n, nil
}

// FormatBytesHuman formats byte counts in readable binary units.
func FormatBytesHuman(b uint64) string {
	const (
		kib = uint64(1) << 10
		mib = uint64(1) << 20
		gib = uint64(1) << 30
	)
	switch {
	case b >= gib:
		if b%gib == 0 {
			return fmt.Sprintf("%d GiB", b/gib)
		}
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		if b%mib == 0 {
			return fmt.Sprintf("%d MiB", b/mib)
		}
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%d KiB", b/kib)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// CPUQuotaMatchesUSec reports whether systemd's CPUQuotaPerSecUSec string (for
// example "500ms", "1s", "1.500s", or "500000us") matches quota (for example "50%").
func CPUQuotaMatchesUSec(quota, usecStr string) bool {
	pct, err := ParseCPUQuotaPercent(quota)
	if err != nil {
		return false
	}
	wantUSec := int64(pct) * 10000 // 100% == 1,000,000 us per second
	gotUSec, ok := parseSystemdTimespanUSec(strings.TrimSpace(usecStr))
	return ok && gotUSec == wantUSec
}

func parseSystemdTimespanUSec(s string) (int64, bool) {
	if s == "" || s == propInfinity {
		return 0, false
	}
	switch {
	case strings.HasSuffix(s, "us"):
		v, err := strconv.ParseInt(strings.TrimSuffix(s, "us"), 10, 64)
		return v, err == nil
	case strings.HasSuffix(s, "ms"):
		v, err := strconv.ParseFloat(strings.TrimSuffix(s, "ms"), 64)
		if err != nil {
			return 0, false
		}
		return int64(math.Round(v * 1000)), true
	case strings.HasSuffix(s, "s"):
		v, err := strconv.ParseFloat(strings.TrimSuffix(s, "s"), 64)
		if err != nil {
			return 0, false
		}
		return int64(math.Round(v * 1_000_000)), true
	default:
		v, err := strconv.ParseInt(s, 10, 64)
		return v, err == nil
	}
}

// RenderServiceCeilingDropIn renders a user-unit drop-in enforcing c.
func RenderServiceCeilingDropIn(c ServiceCeiling) ([]byte, error) {
	if err := ValidateUserServiceName(c.Unit); err != nil {
		return nil, err
	}
	highBytes, err := ParseSystemdSize(c.MemoryHigh)
	if err != nil {
		return nil, fmt.Errorf("MemoryHigh: %w", err)
	}
	maxBytes, err := ParseSystemdSize(c.MemoryMax)
	if err != nil {
		return nil, fmt.Errorf("MemoryMax: %w", err)
	}
	if highBytes > maxBytes {
		return nil, fmt.Errorf("%w: MemoryHigh (%s) exceeds MemoryMax (%s)", ErrInvalidCeilingValue, c.MemoryHigh, c.MemoryMax)
	}
	if _, err := ParseCPUQuotaPercent(c.CPUQuota); err != nil {
		return nil, fmt.Errorf("CPUQuota: %w", err)
	}
	restart := c.Restart
	if restart == "" {
		restart = RestartOnFailure
	}
	if restart != RestartOnFailure {
		return nil, fmt.Errorf("%w: Restart must be %q, got %q", ErrInvalidCeilingValue, RestartOnFailure, restart)
	}
	var b strings.Builder
	b.WriteString("# Managed by wskit (resource-limits): desktop-service ceiling\n")
	b.WriteString("[Service]\n")
	b.WriteString("MemoryHigh=" + c.MemoryHigh + "\n")
	b.WriteString("MemoryMax=" + c.MemoryMax + "\n")
	b.WriteString("CPUQuota=" + c.CPUQuota + "\n")
	b.WriteString("Restart=" + restart + "\n")
	return []byte(b.String()), nil
}

// RenderContainerSliceDropIn renders a user-unit drop-in placing unit in slice.
func RenderContainerSliceDropIn(unit, slice string) ([]byte, error) {
	if err := ValidateUserServiceName(unit); err != nil {
		return nil, err
	}
	if err := ValidateSliceName(slice); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("# Managed by wskit (resource-limits): container service in agent-work ceiling\n")
	b.WriteString("[Service]\n")
	b.WriteString("Slice=" + slice + "\n")
	return []byte(b.String()), nil
}

// RenderDockerDaemonConfig merges "cgroup-parent": slice into a Docker
// daemon.json payload while preserving every other top-level key. When the
// existing file already sets "cgroup-parent" to slice, its exact bytes are
// returned unchanged so compact or custom-formatted operator configs are not
// reformatted or claimed as kit-owned replacements.
func RenderDockerDaemonConfig(existing []byte, slice string) ([]byte, error) {
	if err := ValidateSliceName(slice); err != nil {
		return nil, err
	}
	doc := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(existing))
		if err := dec.Decode(&doc); err != nil || doc == nil {
			return nil, fmt.Errorf("%w: docker daemon.json must be a JSON object", ErrInvalidCeilingValue)
		}
		if rawVal, ok := doc["cgroup-parent"]; ok {
			var curSlice string
			if err := json.Unmarshal(rawVal, &curSlice); err == nil && curSlice == slice {
				return bytes.Clone(existing), nil
			}
		}
	}
	val, err := json.Marshal(slice)
	if err != nil {
		return nil, fmt.Errorf("marshal cgroup-parent: %w", err)
	}
	doc["cgroup-parent"] = json.RawMessage(val)
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode docker daemon.json: %w", err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return nil, fmt.Errorf("indent docker daemon.json: %w", err)
	}
	pretty.WriteByte('\n')
	return pretty.Bytes(), nil
}

// DockerDaemonHasCgroupParent reports whether existing parses as a JSON object
// containing a "cgroup-parent" key and whether its string value matches slice.
func DockerDaemonHasCgroupParent(existing []byte, slice string) (hasKey, matchesSlice bool) {
	if len(bytes.TrimSpace(existing)) == 0 {
		return false, false
	}
	doc := map[string]json.RawMessage{}
	if err := json.NewDecoder(bytes.NewReader(existing)).Decode(&doc); err != nil || doc == nil {
		return false, false
	}
	rawVal, ok := doc["cgroup-parent"]
	if !ok {
		return false, false
	}
	var curSlice string
	if err := json.Unmarshal(rawVal, &curSlice); err != nil {
		return true, false
	}
	return true, curSlice == slice
}

// DockerDaemonCgroupParentRaw returns the raw JSON value of "cgroup-parent" if
// existing parses as a JSON object containing that key.
func DockerDaemonCgroupParentRaw(existing []byte) (json.RawMessage, bool) {
	if len(bytes.TrimSpace(existing)) == 0 {
		return nil, false
	}
	doc := map[string]json.RawMessage{}
	if err := json.NewDecoder(bytes.NewReader(existing)).Decode(&doc); err != nil || doc == nil {
		return nil, false
	}
	rawVal, ok := doc["cgroup-parent"]
	if !ok {
		return nil, false
	}
	return bytes.Clone(rawVal), true
}

// RestoreDockerCgroupParent replaces "cgroup-parent" with priorRaw only when
// existing currently sets "cgroup-parent" to managedSlice, preserving all other
// top-level keys (including unrelated edits made after enable).
func RestoreDockerCgroupParent(existing []byte, managedSlice string, priorRaw json.RawMessage) ([]byte, bool, error) {
	if err := ValidateSliceName(managedSlice); err != nil {
		return nil, false, err
	}
	if len(bytes.TrimSpace(existing)) == 0 || len(bytes.TrimSpace(priorRaw)) == 0 {
		return existing, false, nil
	}
	doc := map[string]json.RawMessage{}
	if err := json.NewDecoder(bytes.NewReader(existing)).Decode(&doc); err != nil || doc == nil {
		return nil, false, fmt.Errorf("%w: docker daemon.json must be a JSON object", ErrInvalidCeilingValue)
	}
	rawVal, ok := doc["cgroup-parent"]
	if !ok {
		return existing, false, nil
	}
	var curSlice string
	if err := json.Unmarshal(rawVal, &curSlice); err != nil || curSlice != managedSlice {
		return existing, false, nil
	}
	doc["cgroup-parent"] = bytes.Clone(priorRaw)
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, false, fmt.Errorf("encode docker daemon.json: %w", err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return nil, false, fmt.Errorf("indent docker daemon.json: %w", err)
	}
	pretty.WriteByte('\n')
	return pretty.Bytes(), true, nil
}

// RemoveDockerCgroupParent removes "cgroup-parent" from a Docker daemon.json
// payload only when it matches slice, preserving all other top-level keys.
// When removing "cgroup-parent" leaves the object empty, removeFile is true.
func RemoveDockerCgroupParent(existing []byte, slice string) (out []byte, changed, removeFile bool, err error) {
	if err := ValidateSliceName(slice); err != nil {
		return nil, false, false, err
	}
	if len(bytes.TrimSpace(existing)) == 0 {
		return nil, false, false, nil
	}
	doc := map[string]json.RawMessage{}
	if err := json.NewDecoder(bytes.NewReader(existing)).Decode(&doc); err != nil || doc == nil {
		return nil, false, false, fmt.Errorf("%w: docker daemon.json must be a JSON object", ErrInvalidCeilingValue)
	}
	rawVal, ok := doc["cgroup-parent"]
	if !ok {
		return existing, false, false, nil
	}
	var curSlice string
	if err := json.Unmarshal(rawVal, &curSlice); err != nil || curSlice != slice {
		return existing, false, false, nil
	}
	delete(doc, "cgroup-parent")
	if len(doc) == 0 {
		return nil, true, true, nil
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, false, false, fmt.Errorf("encode docker daemon.json: %w", err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return nil, false, false, fmt.Errorf("indent docker daemon.json: %w", err)
	}
	pretty.WriteByte('\n')
	return pretty.Bytes(), true, false, nil
}

// RenderPodmanContainersConfDropIn renders a containers.conf.d drop-in that
// enforces the supported systemd cgroup manager and enabled cgroups mode for
// rootless Podman. Container slice placement uses the supported runtime
// --cgroup-parent option (and Slice=<slice> on podman.service), because
// containers.conf does not define a cgroup_parent key.
func RenderPodmanContainersConfDropIn(slice string) ([]byte, error) {
	if err := ValidateSliceName(slice); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString(ManagedHeaderPrefix + " rootless Podman systemd cgroup ceiling\n")
	b.WriteString("[engine]\n")
	b.WriteString("cgroup_manager = \"systemd\"\n\n")
	b.WriteString("[containers]\n")
	b.WriteString("cgroups = \"enabled\"\n")
	return []byte(b.String()), nil
}

func parseKeyValueOutput(out string) map[string]string {
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	return props
}

// ProbeServiceUsage reads measured normal memory and CPU usage for unit.
func (u *UserSystemd) ProbeServiceUsage(ctx context.Context, unit string) (ServiceUsage, error) {
	if err := ValidateUserServiceName(unit); err != nil {
		return ServiceUsage{}, err
	}
	argv := []string{
		u.binaries().Systemctl,
		flagUser,
		systemctlShowCmd,
		"--property=LoadState,ActiveState,MemoryCurrent,CPUUsageNSec",
		unit,
	}
	res, err := u.runner().Run(ctx, platform.ExecSpec{Argv: argv, Env: u.env()})
	if err != nil {
		return ServiceUsage{}, fmt.Errorf("probe usage for %s: %w", unit, err)
	}
	if res.ExitCode != 0 {
		return ServiceUsage{}, fmt.Errorf("%w: systemctl show %s exited %d", ErrSystemctlFailed, unit, res.ExitCode)
	}
	props := parseKeyValueOutput(res.Stdout)
	if strings.TrimSpace(props["LoadState"]) == "" {
		return ServiceUsage{}, fmt.Errorf("%w: systemctl show %s returned no LoadState", ErrSystemctlFailed, unit)
	}
	usage := ServiceUsage{
		Unit:        unit,
		LoadState:   props["LoadState"],
		ActiveState: props["ActiveState"],
	}
	if raw := props["MemoryCurrent"]; raw != "" && raw != propNotSet && raw != propInfinity {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return ServiceUsage{}, fmt.Errorf("%w: systemctl show %s returned invalid MemoryCurrent=%q", ErrSystemctlFailed, unit, raw)
		}
		usage.MemoryCurrentBytes = n
		usage.HasMemory = true
	}
	if raw := props["CPUUsageNSec"]; raw != "" && raw != propNotSet && raw != propInfinity {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return ServiceUsage{}, fmt.Errorf("%w: systemctl show %s returned invalid CPUUsageNSec=%q", ErrSystemctlFailed, unit, raw)
		}
		usage.CPUUsageNSec = n
		usage.HasCPU = true
	}
	return usage, nil
}

// InspectServiceLimits reads live limit properties for unit from systemd.
func (u *UserSystemd) InspectServiceLimits(ctx context.Context, unit string) (ServiceLimitsState, error) {
	if err := ValidateUserServiceName(unit); err != nil {
		return ServiceLimitsState{}, err
	}
	argv := []string{
		u.binaries().Systemctl,
		flagUser,
		systemctlShowCmd,
		"--property=LoadState,ActiveState,MemoryHigh,MemoryMax,CPUQuotaPerSecUSec,Restart,Slice",
		unit,
	}
	res, err := u.runner().Run(ctx, platform.ExecSpec{Argv: argv, Env: u.env()})
	if err != nil {
		return ServiceLimitsState{}, fmt.Errorf("inspect limits for %s: %w", unit, err)
	}
	if res.ExitCode != 0 {
		return ServiceLimitsState{}, fmt.Errorf("%w: systemctl show %s exited %d", ErrSystemctlFailed, unit, res.ExitCode)
	}
	props := parseKeyValueOutput(res.Stdout)
	if strings.TrimSpace(props["LoadState"]) == "" {
		return ServiceLimitsState{}, fmt.Errorf("%w: systemctl show %s returned no LoadState", ErrSystemctlFailed, unit)
	}
	return ServiceLimitsState{
		Unit:               unit,
		LoadState:          props["LoadState"],
		ActiveState:        props["ActiveState"],
		MemoryHigh:         props["MemoryHigh"],
		MemoryMax:          props["MemoryMax"],
		CPUQuotaPerSecUSec: props["CPUQuotaPerSecUSec"],
		Restart:            props["Restart"],
		Slice:              props["Slice"],
	}, nil
}

// SliceExists reports whether slice is loaded in the user service manager.
func (u *UserSystemd) SliceExists(ctx context.Context, slice string) (bool, error) {
	if err := ValidateSliceName(slice); err != nil {
		return false, err
	}
	argv := []string{u.binaries().Systemctl, flagUser, systemctlShowCmd, "--property=LoadState", slice}
	res, err := u.runner().Run(ctx, platform.ExecSpec{Argv: argv, Env: u.env()})
	if err != nil {
		return false, fmt.Errorf("check slice %s: %w", slice, err)
	}
	if res.ExitCode != 0 {
		return false, fmt.Errorf("%w: systemctl show %s exited %d", ErrSystemctlFailed, slice, res.ExitCode)
	}
	props := parseKeyValueOutput(res.Stdout)
	if strings.TrimSpace(props["LoadState"]) == "" {
		return false, fmt.Errorf("%w: systemctl show %s returned no LoadState", ErrSystemctlFailed, slice)
	}
	return props["LoadState"] == loadStateLoaded, nil
}

// DaemonReloadArgv returns the argv for reloading the user service manager.
func (u *UserSystemd) DaemonReloadArgv() []string {
	return []string{u.binaries().Systemctl, flagUser, "daemon-reload"}
}

// DaemonReload reloads the user service manager configuration.
func (u *UserSystemd) DaemonReload(ctx context.Context) error {
	argv := u.DaemonReloadArgv()
	res, err := u.runner().Run(ctx, platform.ExecSpec{Argv: argv, Env: u.env()})
	if err != nil {
		return fmt.Errorf("systemctl --user daemon-reload: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl --user daemon-reload exited %d", ErrSystemctlFailed, res.ExitCode)
	}
	return nil
}

// RestartAllowlistedService restarts unit only when triggered by a person and allowlisted.
func (u *UserSystemd) RestartAllowlistedService(ctx context.Context, unit string, allowlist []string, triggeredByPerson bool) error {
	if !triggeredByPerson {
		return fmt.Errorf("%w: %s", ErrRestartNotTriggered, unit)
	}
	if isRefusedSystemDaemon(unit) {
		return fmt.Errorf("%w: %s", ErrSystemDaemonRefused, unit)
	}
	if err := ValidateUserServiceName(unit); err != nil {
		return err
	}
	if !slices.Contains(allowlist, unit) {
		return fmt.Errorf("%w: %s", ErrServiceNotAllowlisted, unit)
	}
	argv := []string{u.binaries().Systemctl, flagUser, "restart", unit}
	res, err := u.runner().Run(ctx, platform.ExecSpec{Argv: argv, Env: u.env()})
	if err != nil {
		return fmt.Errorf("systemctl --user restart %s: %w", unit, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl --user restart %s exited %d", ErrSystemctlFailed, unit, res.ExitCode)
	}
	return nil
}

// CappedJobRunner starts agent jobs inside agent-work.slice when present.
// By default (Disabled == false) it wraps jobs in a transient user scope and
// adds --slice=agent-work.slice plus container --cgroup-parent when the slice exists.
type CappedJobRunner struct {
	Systemd   *UserSystemd
	SliceName string
	Disabled  bool
}

func (r *CappedJobRunner) sliceName() string {
	if r.SliceName != "" {
		return r.SliceName
	}
	return AgentWorkSlice
}

func (r *CappedJobRunner) systemd() *UserSystemd {
	if r.Systemd != nil {
		return r.Systemd
	}
	return &UserSystemd{}
}

func dockerGlobalBoolFlag(flag string) bool {
	switch flag {
	case "-D", "--debug", "--tls", "--tlsverify", "-v", flagVersion, "-h", flagHelp:
		return true
	default:
		return false
	}
}

func dockerGlobalFlagTakesValue(flag string) bool {
	switch flag {
	case "-c", "--context", "-H", "--host", flagConfig, "-l", flagLogLevel,
		"--tlscacert", "--tlscert", "--tlskey":
		return true
	default:
		return false
	}
}

func podmanGlobalBoolFlag(flag string) bool {
	switch flag {
	case "-h", flagHelp, "-r", "--remote", "--syslog", "--transient-store", "-v", flagVersion, "--noout":
		return true
	default:
		return false
	}
}

func podmanGlobalFlagTakesValue(flag string) bool {
	switch flag {
	case "-c", "--connection", flagConfig, "--root", "--runroot", "--storage-driver", "--storage-opt",
		flagLogLevel, "--runtime", "--runtime-flag", "--tmpdir", "--url", "--identity",
		flagCgroupManager, "--events-backend", "--hooks-dir", "--namespace",
		"--network-cmd-path", "--network-config-dir", "--conmon", "--module",
		"--volumepath", "--imagestore", "--cdi-spec-dir", "--out", "--ssh",
		"--tls-ca", "--tls-cert", "--tls-key", "--cni-config-dir", "--default-mounts-file",
		"--network-backend", "--runlabel":
		return true
	default:
		return false
	}
}

func containerRunBoolLongFlag(flag string) bool {
	switch flag {
	case "--detach", "--disable-content-trust", "--env-host", flagHelp, "--http-proxy",
		"--init", "--interactive", "--no-healthcheck", "--no-hostname", "--no-hosts",
		"--oom-kill-disable", "--passwd", "--privileged", "--publish-all", flagQuiet,
		"--read-only", "--read-only-tmpfs", "--replace", "--rm", "--rmi", "--rootfs",
		"--sig-proxy", "--tls-verify", "--tty", "--unsetenv-all", "--use-api-socket":
		return true
	default:
		return false
	}
}

// containerRunShortFlagTakesValue reports whether a short option token (such as
// "-e" or "-it") expects the following argv token as its option value.
// Boolean short flags (-d, -i, -P, -q, -t) never consume the next token;
// value-taking short flags consume the next token only when no value is
// attached in the same token (for example "-e" does, "-eFOO=1" does not).
func containerRunShortFlagTakesValue(arg string) bool {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return false
	}
	flags := arg[1:]
	for idx := 0; idx < len(flags); idx++ {
		switch flags[idx] {
		case 'd', 'i', 'P', 'q', 't':
			continue
		default:
			// Value-taking short flag: consumes next token iff it is the last char in arg.
			return idx == len(flags)-1
		}
	}
	return false
}

// injectContainerCgroupParent adds --cgroup-parent=<slice> to podman/docker
// run or create invocations (including after global options such as
// `docker --context rootless run` or `docker container run`), and refuses
// conflicting --cgroup-parent, --cgroups, or --cgroup-manager values that
// would escape or conflict with slice. Scanning stops at the first positional
// image argument (or "--") so container payload arguments are never misread
// as runtime options.
func injectContainerCgroupParent(command []string, slice string) ([]string, error) {
	if len(command) < 2 {
		return command, nil
	}
	base := filepath.Base(command[0])
	if base != runtimePodman && base != runtimeDocker {
		return command, nil
	}
	cmdIdx := -1
	for i := 1; i < len(command); i++ {
		arg := command[i]
		if arg == "--" {
			// Docker and Podman still parse global options after a leading "--"
			// (for example `docker -- -D run ...` or `docker -- --context default create ...`).
			// Keep scanning global options until the subcommand or an ambiguous option.
			continue
		}
		if strings.HasPrefix(arg, "-") {
			if base == runtimePodman {
				if val, hasEq := strings.CutPrefix(arg, flagCgroupManager+"="); hasEq {
					if val != valCgroupManagerSystemd {
						return nil, fmt.Errorf("%w: podman --cgroup-manager=%q conflicts with systemd slice %s", ErrConflictingCgroupParent, val, slice)
					}
					continue
				}
				if arg == flagCgroupManager {
					if i+1 >= len(command) || command[i+1] != valCgroupManagerSystemd {
						return nil, fmt.Errorf("%w: podman --cgroup-manager must be systemd for %s", ErrConflictingCgroupParent, slice)
					}
					i++
					continue
				}
			}
			if strings.Contains(arg, "=") {
				continue
			}
			takesVal := (base == runtimeDocker && dockerGlobalFlagTakesValue(arg)) ||
				(base == runtimePodman && podmanGlobalFlagTakesValue(arg))
			if takesVal {
				if i+1 >= len(command) {
					return nil, fmt.Errorf("%w: %s global option %q is missing its value", ErrConflictingCgroupParent, base, arg)
				}
				i++ // skip option value token
				continue
			}
			isBool := (base == runtimeDocker && dockerGlobalBoolFlag(arg)) ||
				(base == runtimePodman && podmanGlobalBoolFlag(arg))
			if isBool {
				continue
			}
			return nil, fmt.Errorf("%w: ambiguous %s global option %q before subcommand; pass %s=<value> form", ErrConflictingCgroupParent, base, arg, arg)
		}
		cmdIdx = i
		break
	}
	subIdx := -1
	if cmdIdx >= 0 {
		switch command[cmdIdx] {
		case subcmdContainerRun, subcmdContainerCreate:
			subIdx = cmdIdx
		case "container":
			if cmdIdx+1 < len(command) && (command[cmdIdx+1] == subcmdContainerRun || command[cmdIdx+1] == subcmdContainerCreate) {
				subIdx = cmdIdx + 1
			}
		}
	}
	if subIdx < 0 {
		return command, nil
	}
	alreadyMatches := false
	for i := subIdx + 1; i < len(command); i++ {
		arg := command[i]
		if arg == "--" || !strings.HasPrefix(arg, "-") || arg == "-" {
			// Reached end-of-options or the container image positional argument;
			// everything after this is container payload, not runtime flags.
			break
		}
		if val, ok := strings.CutPrefix(arg, "--cgroup-parent="); ok {
			if val != slice {
				return nil, fmt.Errorf("%w: --cgroup-parent=%q conflicts with %s", ErrConflictingCgroupParent, val, slice)
			}
			alreadyMatches = true
			continue
		}
		if arg == "--cgroup-parent" {
			if i+1 >= len(command) || command[i+1] != slice {
				got := ""
				if i+1 < len(command) {
					got = command[i+1]
				}
				return nil, fmt.Errorf("%w: --cgroup-parent %q conflicts with %s", ErrConflictingCgroupParent, got, slice)
			}
			alreadyMatches = true
			i++
			continue
		}
		if base == runtimePodman {
			if val, ok := strings.CutPrefix(arg, "--cgroups="); ok {
				if val != valCgroupsEnabled {
					return nil, fmt.Errorf("%w: podman --cgroups=%q conflicts with --cgroup-parent=%s", ErrConflictingCgroupParent, val, slice)
				}
				continue
			}
			if arg == "--cgroups" {
				if i+1 >= len(command) || command[i+1] != valCgroupsEnabled {
					got := ""
					if i+1 < len(command) {
						got = command[i+1]
					}
					return nil, fmt.Errorf("%w: podman --cgroups %q conflicts with --cgroup-parent=%s", ErrConflictingCgroupParent, got, slice)
				}
				i++
				continue
			}
		}
		if strings.Contains(arg, "=") {
			continue
		}
		if strings.HasPrefix(arg, "--") {
			if !containerRunBoolLongFlag(arg) {
				i++ // skip value token of value-taking long option
			}
			continue
		}
		if containerRunShortFlagTakesValue(arg) {
			i++ // skip value token of value-taking short option
		}
	}
	if alreadyMatches {
		return append([]string(nil), command...), nil
	}
	out := make([]string, 0, len(command)+1)
	out = append(out, command[:subIdx+1]...)
	out = append(out, "--cgroup-parent="+slice)
	out = append(out, command[subIdx+1:]...)
	return out, nil
}

// BuildArgv constructs the argv for running command, adding --slice and
// container --cgroup-parent when applicable.
func (r *CappedJobRunner) BuildArgv(ctx context.Context, scopeName string, command []string) ([]string, bool, error) {
	if len(command) == 0 {
		return nil, false, platform.ErrCommandEmpty
	}
	if r.Disabled {
		return append([]string(nil), command...), false, nil
	}
	slice := r.sliceName()
	if err := ValidateSliceName(slice); err != nil {
		return nil, false, err
	}
	if scopeName != "" && (!validTransientScope.MatchString(scopeName) || strings.Contains(scopeName, "..")) {
		return nil, false, fmt.Errorf("%w: %q", platform.ErrInvalidContainmentName, scopeName)
	}
	sysd := r.systemd()
	exists, err := sysd.SliceExists(ctx, slice)
	if err != nil {
		return nil, false, err
	}
	launchCmd := command
	argv := []string{sysd.binaries().SystemdRun, flagUser, "--scope", flagQuiet}
	if exists {
		argv = append(argv, "--slice="+slice)
		launchCmd, err = injectContainerCgroupParent(command, slice)
		if err != nil {
			return nil, false, err
		}
	}
	if scopeName != "" {
		argv = append(argv, "--unit="+scopeName)
	}
	argv = append(argv, "--")
	argv = append(argv, launchCmd...)
	return argv, exists, nil
}

// JobIO controls optional process stream attachment for capped job execution.
type JobIO struct {
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	DirectIO bool
}

// Run executes command using the capped job runner.
func (r *CappedJobRunner) Run(ctx context.Context, scopeName string, command, env []string, dir string) (platform.ExecResult, bool, error) {
	return r.RunWithIO(ctx, scopeName, command, env, dir, JobIO{})
}

// RunWithIO executes command using the capped job runner with explicit stream attachment.
func (r *CappedJobRunner) RunWithIO(ctx context.Context, scopeName string, command, env []string, dir string, streams JobIO) (platform.ExecResult, bool, error) {
	argv, inSlice, err := r.BuildArgv(ctx, scopeName, command)
	if err != nil {
		return platform.ExecResult{}, false, err
	}
	sysd := r.systemd()
	runEnv := env
	if runEnv == nil {
		runEnv = sysd.env()
	}
	res, err := sysd.runner().Run(ctx, platform.ExecSpec{
		Argv:     argv,
		Env:      runEnv,
		Dir:      dir,
		Stdin:    streams.Stdin,
		Stdout:   streams.Stdout,
		Stderr:   streams.Stderr,
		DirectIO: streams.DirectIO,
	})
	if err != nil {
		return res, inSlice, fmt.Errorf("run capped job: %w", err)
	}
	return res, inSlice, nil
}
