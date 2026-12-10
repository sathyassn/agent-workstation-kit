package remotedesktop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	// Default Linux paths.
	linuxServerCfgPath = "/usr/NX/etc/server.cfg"
	linuxNodeCfgPath   = "/usr/NX/etc/node.cfg"
	linuxPAMFilePath   = "/etc/pam.d/nx"
	linuxNXServerBin   = "/etc/NX/nxserver"
	linuxSnapshotPath  = "/var/lib/agent-workstation-kit/units/remote-desktop/snapshot.json"

	// Default macOS paths.
	macosServerCfgPath = "/Applications/NoMachine.app/Contents/Frameworks/etc/server.cfg"
	macosNodeCfgPath   = "/Applications/NoMachine.app/Contents/Frameworks/etc/node.cfg"
	macosNXServerBin   = "/Applications/NoMachine.app/Contents/Frameworks/bin/nxserver"
	macosSnapshotPath  = "/Library/Application Support/agent-workstation-kit/units/remote-desktop/snapshot.json"

	defaultConfigPerm = fs.FileMode(0o644)
	snapshotFilePerm  = fs.FileMode(0o600)
	posixModeMask     = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

	platformDarwinAlias = "darwin"
	highPerfMinMacOS    = 14

	// Activation service target and command arguments.
	serviceTargetNXServer = "service:nxserver"
	nxserverRestartArg    = "--restart"

	// Diagnostic prefixes distinguishing static file checks from activation,
	// pending operator handover, observed live behaviour and unavailable observations.
	tagFile        = "[file] "
	tagActivation  = "[activation] "
	tagHandover    = "[handover-pending] "
	tagObserved    = "[observed] "
	tagUnavailable = "[unavailable] "

	// Linux procfs inspection constants. Linux /proc/<pid>/comm is truncated to
	// TASK_COMM_LEN-1 (15 bytes), so gnome-keyring-daemon appears as
	// "gnome-keyring-d" on real Linux kernels.
	defaultLinuxProcRoot = "/proc"
	procKeyringCommTrunc = "gnome-keyring-d"
	procKeyringCommFull  = "gnome-keyring-daemon"
	procAudioPipewire    = "pipewire"
	procAudioPulse       = "pulseaudio"
	procNXServerBin      = "nxserver.bin"
	procNXServer         = "nxserver"
	procNXD              = "nxd"
	linuxNXUsrPrefix     = "/usr/NX/"
	linuxNXEtcPrefix     = "/etc/NX/"
	linuxUserHZ          = 100
	procStatStartIdx     = 19 // field 22 (starttime) relative to field 3 after ')'

	// Plan messages and guidance constants.
	reasonPhysicalDefault   = "shares the local console session (CreateDisplay 0) so one account never runs two desktops, duplicate audio stacks or a second keyring daemon"
	reasonVirtualHeadless   = "headless Linux host has no local console session to share (CreateDisplay 1)"
	reasonMacOSPhysicalOnly = "macOS Screen Sharing and NoMachine always share the physical console session"
	reasonPrivacyWork       = "work machines blank the physical screen without a fade effect and lock on disconnect by default"
	reasonPrivacyPersonal   = "personal machines leave screen blanking and lock on disconnect off unless opted in"
	reasonExplicitOverride  = "explicitly configured in inputs"

	warnVirtualKeyringLocked = "virtual mode starts a headless desktop whose login keyring stays locked; agent CLIs reading gnome-keyring will hang until unlocked"
	warnVirtualNoLocalLogin  = "never also log in locally at the physical console with the same account while virtual mode is active, or that account will have two desktop sessions, duplicate audio stacks and a second keyring daemon"
	//nolint:gosec // human-readable unlock guidance, not a credential
	virtualUnlockPath = "In the remote desktop session for your own account, unlock the Login keyring in Passwords and Keys (seahorse) or run `gnome-keyring-daemon --unlock` reading the password on stdin from a terminal. Only for the separate shared agent account, use `agentctl keyring-unlock`."

	//nolint:gosec // human-readable plan note, not a credential
	gapWaylandLocalInput     = "Wayland limit: screen blanking hides the physical display while connected, but does not block local keyboard or pointer input"
	gapMacOSNoCurtainStd     = "macOS Standard Screen Sharing has no built-in curtain mode; curtain blanking requires High Performance mode (Apple silicon + macOS 14+ on both sides, same logged-in user) or Apple Remote Desktop (Remote Management, mutually exclusive with Screen Sharing)"
	gapMacOSHighPerfLimits   = "macOS High Performance Screen Sharing needs Apple silicon and macOS 14 or later on both sides, UDP 5900 to 5902, about 75 Mbps (wired preferred), and caps its Dynamic Resolution virtual display at 3840x2160 or 1920x1080 HiDPI (ultrawide 5K2K monitors cannot be matched one to one)"
	gapMacOSEscapeEnds       = "macOS Screen Sharing can be ended by pressing Escape on a physically attached keyboard (does not apply when Apple Remote Desktop / Remote Management is used)"
	gapMacOSNoServerLockFlag = "macOS Screen Sharing has no server-side lock-on-disconnect toggle; lock the session before disconnecting or enforce immediate screen lock on idle (NoMachine EnableLockScreen 1 provides lock on disconnect where NoMachine is installed)"
	warnHandoverPending      = "remote_desktop.activate=handover writes configuration files only; privacy and mode changes do not take effect until the NoMachine server is restarted"
)

// HostInspector provides read-only host observations to the remote-desktop
// unit. Platform differences and test fakes sit behind this interface.
type HostInspector interface {
	ReadFile(ctx context.Context, path string) (FileInfo, error)
	DetectDisplayServer(ctx context.Context) (DisplayServer, error)
	InspectScreenSharing(ctx context.Context) (ScreenSharingState, error)
	InspectSessionHealth(ctx context.Context) (SessionHealth, error)
}

// FSInspector is the default read-only HostInspector backed by the local
// filesystem (optionally rooted under Root for tests) and Linux /proc process
// inspection (injectable via ProcRoot, SessionUID, Getenv, Geteuid and
// ServerStartTime for unit tests).
type FSInspector struct {
	Root              string
	ProcRoot          string
	NXInstallPrefixes []string
	SessionUID        *int
	Getenv            func(string) string
	Geteuid           func() int
	ServerStartTime   *time.Time
	DisplayServer     DisplayServer
	ScreenSharing     ScreenSharingState
	SessionHealth     SessionHealth
}

var _ HostInspector = (*FSInspector)(nil)

// ReadFile reads path (prefixed by Root when set) along with its POSIX mode
// (including setuid, setgid and sticky bits), numeric UID/GID and modification
// time without mutating disk.
func (f *FSInspector) ReadFile(ctx context.Context, path string) (FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return FileInfo{}, fmt.Errorf("read %s: %w", path, err)
	}
	target := resolvePath(f.Root, path)
	info, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return FileInfo{Exists: false}, nil
	}
	if err != nil {
		return FileInfo{}, fmt.Errorf("stat %s: %w", path, err)
	}
	data, err := os.ReadFile(target) //nolint:gosec // path is a declared unit config path rooted under f.Root
	if err != nil {
		return FileInfo{}, fmt.Errorf("read %s: %w", path, err)
	}
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		owner = contract.Owner{UID: int(st.Uid), GID: int(st.Gid)}
	}
	return FileInfo{
		Exists:  true,
		Data:    data,
		Mode:    info.Mode() & posixModeMask,
		Owner:   owner,
		ModTime: info.ModTime().UTC(),
	}, nil
}

// DetectDisplayServer returns the configured display server or inspects
// XDG_SESSION_TYPE when unset.
func (f *FSInspector) DetectDisplayServer(ctx context.Context) (DisplayServer, error) {
	if err := ctx.Err(); err != nil {
		return DisplayServerUnknown, fmt.Errorf("detect display server: %w", err)
	}
	if f.DisplayServer != "" && f.DisplayServer.Valid() {
		return f.DisplayServer, nil
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("XDG_SESSION_TYPE"))) {
	case string(DisplayServerWayland):
		return DisplayServerWayland, nil
	case string(DisplayServerX11):
		return DisplayServerX11, nil
	default:
		return DisplayServerUnknown, nil
	}
}

// InspectScreenSharing returns the recorded macOS Screen Sharing posture and
// checks whether the NoMachine macOS server config exists under Root.
func (f *FSInspector) InspectScreenSharing(ctx context.Context) (ScreenSharingState, error) {
	if err := ctx.Err(); err != nil {
		return ScreenSharingState{}, fmt.Errorf("inspect screen sharing: %w", err)
	}
	state := f.ScreenSharing
	if !state.NoMachineInstalled {
		fi, err := f.ReadFile(ctx, macosServerCfgPath)
		if err != nil {
			return ScreenSharingState{}, err
		}
		state.NoMachineInstalled = fi.Exists
	}
	return state, nil
}

// InspectSessionHealth returns a caller-supplied full live observation when
// Observed is true, or inspects Linux /proc (via ProcRoot, <Root>/proc when
// present, or /proc on Linux hosts) to count gnome-keyring-daemon and audio
// stack processes for the resolved non-root desktop user UID and observe the
// NoMachine server process start time. When invoked as root without an
// explicit SessionUID or SUDO_UID/PKEXEC_UID, daemon counts stay unavailable
// rather than counting UID 0.
func (f *FSInspector) InspectSessionHealth(ctx context.Context) (SessionHealth, error) {
	if err := ctx.Err(); err != nil {
		return SessionHealth{}, fmt.Errorf("inspect session health: %w", err)
	}
	h := f.SessionHealth
	if f.ServerStartTime != nil && !f.ServerStartTime.IsZero() {
		h.ServerStartTime = f.ServerStartTime.UTC()
		h.ServerStartTimeObserved = true
	}
	if h.Observed {
		return h, nil
	}
	procRoot := f.resolveProcRoot()
	if procRoot == "" {
		return h, nil
	}
	if targetUID, ok := f.resolveSessionUID(); ok {
		keyringCount, audioCount, observed, err := inspectProcDaemons(ctx, procRoot, targetUID)
		if err != nil {
			return SessionHealth{}, err
		}
		if observed {
			h.KeyringObserved = true
			h.KeyringDaemons = keyringCount
			h.AudioObserved = true
			h.AudioStacks = audioCount
		}
	}
	if !h.ServerStartTimeObserved {
		startTime, observed, err := inspectProcNXServerStartTime(ctx, procRoot, f.nxInstallPrefixes())
		if err != nil {
			return SessionHealth{}, err
		}
		if observed {
			h.ServerStartTime = startTime
			h.ServerStartTimeObserved = true
		}
	}
	return h, nil
}

func (f *FSInspector) getenv(key string) string {
	if f.Getenv != nil {
		return f.Getenv(key)
	}
	return os.Getenv(key)
}

func (f *FSInspector) geteuid() int {
	if f.Geteuid != nil {
		return f.Geteuid()
	}
	return os.Geteuid()
}

// resolveSessionUID determines the non-root desktop user UID to inspect for
// keyring and audio daemons. It never silently falls back to UID 0.
func (f *FSInspector) resolveSessionUID() (int, bool) {
	if f.SessionUID != nil {
		if *f.SessionUID > 0 {
			return *f.SessionUID, true
		}
		return 0, false
	}
	if euid := f.geteuid(); euid > 0 {
		return euid, true
	}
	for _, envKey := range []string{"SUDO_UID", "PKEXEC_UID"} {
		raw := strings.TrimSpace(f.getenv(envKey))
		if raw == "" {
			continue
		}
		if uid, err := strconv.Atoi(raw); err == nil && uid > 0 {
			return uid, true
		}
	}
	return 0, false
}

func (f *FSInspector) nxInstallPrefixes() []string {
	if len(f.NXInstallPrefixes) > 0 {
		return f.NXInstallPrefixes
	}
	return []string{linuxNXUsrPrefix, linuxNXEtcPrefix}
}

func inspectProcNXServerStartTime(ctx context.Context, procRoot string, allowedPrefixes []string) (time.Time, bool, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, fmt.Errorf("read proc root %s: %w", procRoot, err)
	}
	bootTime, hasBootTime := parseProcBootTime(filepath.Join(procRoot, "stat"))
	if !hasBootTime {
		return time.Time{}, false, nil
	}
	var earliest time.Time
	var found bool
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return time.Time{}, false, fmt.Errorf("inspect nxserver start time: %w", err)
		}
		if !entry.IsDir() || !isAllDigits(entry.Name()) {
			continue
		}
		pidDir := filepath.Join(procRoot, entry.Name())
		commRaw, err := os.ReadFile(filepath.Join(pidDir, "comm")) //nolint:gosec // numeric PID entry under validated procRoot
		if err != nil {
			continue
		}
		comm := strings.TrimSpace(string(commRaw))
		if !isNoMachineProcessName(comm) {
			continue
		}
		if !isVerifiedNoMachineProcess(pidDir, allowedPrefixes) {
			continue
		}
		startTime, ok := parseProcPIDStartTime(filepath.Join(pidDir, "stat"), bootTime)
		if !ok {
			continue
		}
		if !found || startTime.Before(earliest) {
			earliest = startTime
			found = true
		}
	}
	return earliest, found, nil
}

func isNoMachineProcessName(name string) bool {
	return name == procNXServerBin || name == procNXServer || name == procNXD
}

// isVerifiedNoMachineProcess verifies that a /proc/<pid> candidate is a real
// NoMachine binary under an allowed NoMachine install prefix by requiring
// /proc/<pid>/exe to resolve directly under allowedPrefixes. If exe is absent
// or unreadable, it fails closed rather than trusting process-controlled
// /proc/<pid>/cmdline argv[0].
func isVerifiedNoMachineProcess(pidDir string, allowedPrefixes []string) bool {
	exeTarget, err := os.Readlink(filepath.Join(pidDir, "exe"))
	if err != nil {
		return false
	}
	return isAllowedNoMachinePath(exeTarget, allowedPrefixes)
}

func isAllowedNoMachinePath(candidate string, allowedPrefixes []string) bool {
	clean := filepath.Clean(strings.TrimSpace(candidate))
	if !filepath.IsAbs(clean) || !isNoMachineProcessName(filepath.Base(clean)) {
		return false
	}
	for _, prefix := range allowedPrefixes {
		cleanPrefix := filepath.Clean(prefix)
		if !filepath.IsAbs(cleanPrefix) {
			continue
		}
		if !strings.HasSuffix(cleanPrefix, string(filepath.Separator)) {
			cleanPrefix += string(filepath.Separator)
		}
		if strings.HasPrefix(clean, cleanPrefix) {
			return true
		}
	}
	return false
}

func parseProcBootTime(statPath string) (int64, bool) {
	raw, err := os.ReadFile(statPath) //nolint:gosec // fixed /proc/stat under validated procRoot
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "btime ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false
		}
		btime, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || btime <= 0 {
			return 0, false
		}
		return btime, true
	}
	return 0, false
}

func parseProcPIDStartTime(pidStatPath string, bootTime int64) (time.Time, bool) {
	raw, err := os.ReadFile(pidStatPath) //nolint:gosec // numeric PID stat under validated procRoot
	if err != nil {
		return time.Time{}, false
	}
	s := string(raw)
	closeIdx := strings.LastIndexByte(s, ')')
	if closeIdx < 0 || closeIdx+1 >= len(s) {
		return time.Time{}, false
	}
	fields := strings.Fields(s[closeIdx+1:])
	if len(fields) <= procStatStartIdx {
		return time.Time{}, false
	}
	ticks, err := strconv.ParseInt(fields[procStatStartIdx], 10, 64)
	if err != nil || ticks < 0 {
		return time.Time{}, false
	}
	return time.Unix(bootTime, 0).UTC().Add(time.Duration(ticks) * (time.Second / linuxUserHZ)), true
}

func observedRestartAfterConfig(h SessionHealth, files ...FileInfo) bool {
	if !h.ServerStartTimeObserved || h.ServerStartTime.IsZero() {
		return false
	}
	var latest time.Time
	for _, fi := range files {
		if fi.Exists && fi.ModTime.After(latest) {
			latest = fi.ModTime
		}
	}
	if latest.IsZero() {
		return false
	}
	return !h.ServerStartTime.Before(latest)
}

func (f *FSInspector) resolveProcRoot() string {
	if f.ProcRoot != "" {
		return filepath.Clean(f.ProcRoot)
	}
	if f.Root != "" {
		candidate := filepath.Join(f.Root, "proc")
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
		return ""
	}
	if runtime.GOOS == string(PlatformLinux) {
		return defaultLinuxProcRoot
	}
	return ""
}

func inspectProcDaemons(ctx context.Context, procRoot string, targetUID int) (int, int, bool, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return 0, 0, false, nil
		}
		return 0, 0, false, fmt.Errorf("read proc root %s: %w", procRoot, err)
	}
	var keyringCount, audioCount int
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return 0, 0, false, fmt.Errorf("inspect proc daemons: %w", err)
		}
		if !entry.IsDir() || !isAllDigits(entry.Name()) {
			continue
		}
		pidDir := filepath.Join(procRoot, entry.Name())
		commRaw, err := os.ReadFile(filepath.Join(pidDir, "comm")) //nolint:gosec // numeric PID entry under validated procRoot
		if err != nil {
			continue
		}
		comm := strings.TrimSpace(string(commRaw))
		isKeyring := comm == procKeyringCommTrunc || comm == procKeyringCommFull
		isAudio := comm == procAudioPipewire || comm == procAudioPulse
		if !isKeyring && !isAudio {
			continue
		}
		statusRaw, err := os.ReadFile(filepath.Join(pidDir, "status")) //nolint:gosec // numeric PID entry under validated procRoot
		if err != nil {
			continue
		}
		uid, ok := parseProcRealUID(string(statusRaw))
		if !ok || uid != targetUID {
			continue
		}
		if isKeyring {
			keyringCount++
		}
		if isAudio {
			audioCount++
		}
	}
	return keyringCount, audioCount, true, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseProcRealUID(status string) (int, bool) {
	for _, line := range strings.Split(status, "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "Uid:"))
		if len(fields) == 0 {
			return 0, false
		}
		uid, err := strconv.Atoi(fields[0])
		if err != nil {
			return 0, false
		}
		return uid, true
	}
	return 0, false
}

func resolvePath(root, path string) string {
	if root == "" {
		return filepath.Clean(path)
	}
	return filepath.Join(root, filepath.Clean(path))
}

// DefaultLinuxPaths returns the canonical Linux paths managed or inspected by
// this unit.
func DefaultLinuxPaths() ConfigPaths {
	return ConfigPaths{
		ServerCfg:    linuxServerCfgPath,
		NodeCfg:      linuxNodeCfgPath,
		PAMFile:      linuxPAMFilePath,
		NXServerBin:  linuxNXServerBin,
		SnapshotFile: linuxSnapshotPath,
	}
}

// DefaultMacOSPaths returns the canonical macOS paths managed or inspected by
// this unit.
func DefaultMacOSPaths() ConfigPaths {
	return ConfigPaths{
		ServerCfg:    macosServerCfgPath,
		NodeCfg:      macosNodeCfgPath,
		NXServerBin:  macosNXServerBin,
		SnapshotFile: macosSnapshotPath,
	}
}

type existingFiles struct {
	server FileInfo
	node   FileInfo
}

type planNotes struct {
	warnings           []string
	gaps               []string
	unlockPath         string
	activationHandover string
}

// osBackend encapsulates platform-specific remote desktop behaviour so Linux
// and macOS logic never leaks into scattered OS conditionals.
type osBackend interface {
	Platform() Platform
	Paths() ConfigPaths
	DependsOn() []contract.UnitID
	Resolve(ctx context.Context, in contract.Inputs, defs Defaults, insp HostInspector) (Settings, ScreenSharingState, error)
	Render(s Settings, cur existingFiles, defaultOwner contract.Owner) []RenderedFile
	Notes(s Settings, ss ScreenSharingState) planNotes
	Verify(ctx context.Context, s Settings, activated bool, insp HostInspector) ([]DetailedCheck, error)
}

func backendFor(p Platform, override *ConfigPaths) (osBackend, error) {
	switch p {
	case PlatformLinux:
		paths := DefaultLinuxPaths()
		if override != nil {
			paths = mergePaths(paths, *override)
		}
		return linuxBackend{paths: paths}, nil
	case PlatformMacOS:
		paths := DefaultMacOSPaths()
		if override != nil {
			paths = mergePaths(paths, *override)
		}
		return macosBackend{paths: paths}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedPlatform, p)
	}
}

func mergePaths(base, over ConfigPaths) ConfigPaths {
	if over.ServerCfg != "" {
		base.ServerCfg = filepath.Clean(over.ServerCfg)
	}
	if over.NodeCfg != "" {
		base.NodeCfg = filepath.Clean(over.NodeCfg)
	}
	if over.PAMFile != "" {
		base.PAMFile = filepath.Clean(over.PAMFile)
	}
	if over.NXServerBin != "" {
		base.NXServerBin = filepath.Clean(over.NXServerBin)
	}
	if over.SnapshotFile != "" {
		base.SnapshotFile = filepath.Clean(over.SnapshotFile)
	}
	return base
}

func parsePlatform(raw string) (Platform, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(PlatformLinux):
		return PlatformLinux, nil
	case string(PlatformMacOS), platformDarwinAlias:
		return PlatformMacOS, nil
	default:
		return "", fmt.Errorf("%w: %q (want linux or macos)", ErrUnsupportedPlatform, raw)
	}
}

func parseConfigBool(cfg map[contract.ConfigKey]string, key contract.ConfigKey) (val, present bool, err error) {
	raw, ok := cfg[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return false, false, nil
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, true, fmt.Errorf("%w: %s %q (want true or false)", ErrInvalidConfig, key, raw)
	}
	return parsed, true, nil
}

func resolveProfile(cfg map[contract.ConfigKey]string) (string, error) {
	raw := strings.ToLower(strings.TrimSpace(cfg[KeyProfile]))
	if raw == "" {
		return ProfileWork, nil
	}
	switch raw {
	case ProfileWork, ProfilePersonal:
		return raw, nil
	default:
		return "", fmt.Errorf("%w: %s %q (want work or personal)", ErrInvalidConfig, KeyProfile, raw)
	}
}

func resolvePrivacy(cfg map[contract.ConfigKey]string, profile string, defs Defaults) (privacy, fromDefault bool, reason string, err error) {
	defaultVal := defs.PrivacyWork
	defaultReason := reasonPrivacyWork
	if profile == ProfilePersonal {
		defaultVal = defs.PrivacyPersonal
		defaultReason = reasonPrivacyPersonal
	}
	explicit, present, err := parseConfigBool(cfg, KeyPrivacy)
	if err != nil {
		return false, false, "", err
	}
	if !present {
		return defaultVal, true, defaultReason, nil
	}
	return explicit, false, reasonExplicitOverride, nil
}

func resolveActivation(cfg map[contract.ConfigKey]string, defs Defaults) (act ActivationMode, fromDefault bool, err error) {
	raw, ok := cfg[KeyActivate]
	if !ok || strings.TrimSpace(raw) == "" {
		return defs.Activate, true, nil
	}
	var parsed ActivationMode
	if err := parsed.UnmarshalText([]byte(strings.TrimSpace(raw))); err != nil {
		return "", false, err
	}
	return parsed, false, nil
}

func restartCommandString(nxBin string) string {
	return "sudo " + nxBin + " " + nxserverRestartArg
}

func filePermOrDefault(fi FileInfo) fs.FileMode {
	if fi.Exists && fi.Mode != 0 {
		return fi.Mode
	}
	return defaultConfigPerm
}

func fileOwnerOrDefault(fi FileInfo, fallback contract.Owner) contract.Owner {
	if fi.Exists {
		return fi.Owner
	}
	return fallback
}

// linuxBackend implements NoMachine configuration, PAM single-keyring checks
// and host session verification on Linux workstations.
type linuxBackend struct {
	paths ConfigPaths
}

func (b linuxBackend) Platform() Platform { return PlatformLinux }

func (b linuxBackend) Paths() ConfigPaths { return b.paths }

func (b linuxBackend) DependsOn() []contract.UnitID {
	return []contract.UnitID{contract.UnitPackages, contract.UnitFirewall}
}

func (b linuxBackend) Resolve(ctx context.Context, in contract.Inputs, defs Defaults, insp HostInspector) (Settings, ScreenSharingState, error) {
	profile, err := resolveProfile(in.Config)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}
	headless, _, err := parseConfigBool(in.Config, KeyHeadless)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}
	displayServer, err := resolveLinuxDisplayServer(ctx, in.Config, headless, insp)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}

	defaultMode := defs.Mode
	defaultModeReason := reasonPhysicalDefault
	if headless {
		defaultMode = defs.HeadlessMode
		defaultModeReason = reasonVirtualHeadless
	}

	mode := defaultMode
	modeFromDefault := true
	modeReason := defaultModeReason
	var nonDefaults []contract.ConfigKey

	if rawMode, ok := in.Config[KeyMode]; ok && strings.TrimSpace(rawMode) != "" {
		var parsed Mode
		if err := parsed.UnmarshalText([]byte(strings.TrimSpace(rawMode))); err != nil {
			return Settings{}, ScreenSharingState{}, err
		}
		if parsed == ModeVirtual && !headless {
			return Settings{}, ScreenSharingState{}, fmt.Errorf(
				"%w: set %s=true only on a headless Linux host with no local console login",
				ErrVirtualRequiresHeadless, KeyHeadless,
			)
		}
		mode = parsed
		modeFromDefault = false
		modeReason = reasonExplicitOverride
		if mode != defaultMode {
			nonDefaults = append(nonDefaults, KeyMode)
		}
	}

	privacy, privacyFromDefault, privacyReason, err := resolvePrivacy(in.Config, profile, defs)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}
	defaultPrivacy := defs.PrivacyWork
	if profile == ProfilePersonal {
		defaultPrivacy = defs.PrivacyPersonal
	}
	if !privacyFromDefault && privacy != defaultPrivacy {
		nonDefaults = append(nonDefaults, KeyPrivacy)
	}

	activate, activateFromDefault, err := resolveActivation(in.Config, defs)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}
	if !activateFromDefault && activate != defs.Activate {
		nonDefaults = append(nonDefaults, KeyActivate)
	}

	s := Settings{
		Platform:             PlatformLinux,
		Profile:              profile,
		Headless:             headless,
		DisplayServer:        displayServer,
		Mode:                 mode,
		ModeFromDefault:      modeFromDefault,
		ModeReason:           modeReason,
		Privacy:              privacy,
		PrivacyFromDefault:   privacyFromDefault,
		PrivacyReason:        privacyReason,
		ScreenBlanking:       privacy && defs.ScreenBlanking,
		ScreenBlankingEffect: defs.ScreenBlankingEffect,
		LockOnDisconnect:     privacy && defs.LockOnDisconnect,
		Activate:             activate,
		ActivateFromDefault:  activateFromDefault,
		NoMachineManaged:     true,
		NonDefaults:          nonDefaults,
	}
	return s, ScreenSharingState{}, nil
}

func resolveLinuxDisplayServer(ctx context.Context, cfg map[contract.ConfigKey]string, headless bool, insp HostInspector) (DisplayServer, error) {
	if raw := strings.ToLower(strings.TrimSpace(cfg[KeyDisplayServer])); raw != "" {
		ds := DisplayServer(raw)
		if !ds.Valid() {
			return DisplayServerUnknown, fmt.Errorf("%w: %s %q (want wayland, x11, headless or unknown)", ErrInvalidConfig, KeyDisplayServer, raw)
		}
		return ds, nil
	}
	if headless {
		return DisplayServerHeadless, nil
	}
	if insp == nil {
		return DisplayServerUnknown, nil
	}
	ds, err := insp.DetectDisplayServer(ctx)
	if err != nil {
		return DisplayServerUnknown, fmt.Errorf("detect linux display server: %w", err)
	}
	return ds, nil
}

func (b linuxBackend) Render(s Settings, cur existingFiles, defaultOwner contract.Owner) []RenderedFile {
	return []RenderedFile{
		{
			Path:  b.paths.ServerCfg,
			Data:  []byte(ApplyDirectives(string(cur.server.Data), ServerDirectives(s))),
			Mode:  filePermOrDefault(cur.server),
			Owner: fileOwnerOrDefault(cur.server, defaultOwner),
			Risk:  contract.RiskMedium,
		},
		{
			Path:  b.paths.NodeCfg,
			Data:  []byte(ApplyDirectives(string(cur.node.Data), NodeDirectives(s))),
			Mode:  filePermOrDefault(cur.node),
			Owner: fileOwnerOrDefault(cur.node, defaultOwner),
			Risk:  contract.RiskMedium,
		},
	}
}

func (b linuxBackend) Notes(s Settings, _ ScreenSharingState) planNotes {
	var out planNotes
	if s.Mode == ModeVirtual {
		out.warnings = append(out.warnings, warnVirtualKeyringLocked, warnVirtualNoLocalLogin)
		out.unlockPath = virtualUnlockPath
	}
	if s.Privacy && s.ScreenBlanking {
		switch s.DisplayServer {
		case DisplayServerWayland, DisplayServerUnknown:
			out.warnings = append(out.warnings, gapWaylandLocalInput)
			out.gaps = append(out.gaps, gapWaylandLocalInput)
		case DisplayServerX11:
			out.gaps = append(out.gaps, gapWaylandLocalInput+" (X11 grabs local input; Wayland does not)")
		case DisplayServerHeadless:
		}
	}
	if s.NoMachineManaged && s.Activate == ActivationHandover {
		out.warnings = append(out.warnings, warnHandoverPending)
		out.activationHandover = restartCommandString(b.paths.NXServerBin)
	}
	return out
}

func (b linuxBackend) Verify(ctx context.Context, s Settings, activated bool, insp HostInspector) ([]DetailedCheck, error) {
	checks := make([]DetailedCheck, 0, 5)

	serverInfo, err := insp.ReadFile(ctx, b.paths.ServerCfg)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", b.paths.ServerCfg, err)
	}
	checks = append(checks, checkConfigFile(CheckServerConfig, b.paths.ServerCfg, serverInfo, ServerDirectives(s),
		fmt.Sprintf("CreateDisplay=%s EnableLockScreen=%s", nmBool(s.Mode == ModeVirtual), nmBool(s.LockOnDisconnect))))

	nodeInfo, err := insp.ReadFile(ctx, b.paths.NodeCfg)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", b.paths.NodeCfg, err)
	}
	checks = append(checks, checkConfigFile(CheckNodeConfig, b.paths.NodeCfg, nodeInfo, NodeDirectives(s),
		fmt.Sprintf("EnableScreenBlanking=%s EnableScreenBlankingEffect=%s", nmBool(s.ScreenBlanking), nmBool(s.ScreenBlankingEffect))))

	keyringCheck, err := b.verifySessionKeyringConfig(ctx, s, serverInfo, insp)
	if err != nil {
		return nil, err
	}
	checks = append(checks, keyringCheck)

	health, err := insp.InspectSessionHealth(ctx)
	if err != nil {
		return nil, fmt.Errorf("inspect session health: %w", err)
	}

	restarted := activated || health.ServerRestarted || observedRestartAfterConfig(health, serverInfo, nodeInfo)
	checks = append(checks, checkActivation(s, b.paths.NXServerBin, restarted))
	checks = append(checks, verifySessionHealth(s, health))

	return checks, nil
}

func (b linuxBackend) verifySessionKeyringConfig(ctx context.Context, s Settings, serverInfo FileInfo, insp HostInspector) (DetailedCheck, error) {
	var issues []string
	if s.Mode == ModePhysical {
		if !serverInfo.Exists {
			issues = append(issues, "server.cfg missing; cannot confirm CreateDisplay 0")
		} else if dirIssues := VerifyDirectives(string(serverInfo.Data), []Directive{{Key: DirectiveCreateDisplay, Value: nmBoolFalse}}); len(dirIssues) > 0 {
			issues = append(issues, dirIssues...)
		}
	}
	if b.paths.PAMFile != "" {
		pamInfo, err := insp.ReadFile(ctx, b.paths.PAMFile)
		if err != nil {
			return DetailedCheck{}, fmt.Errorf("read %s: %w", b.paths.PAMFile, err)
		}
		if pamInfo.Exists && HasPAMKeyringAutoStart(string(pamInfo.Data)) {
			issues = append(issues, "NoMachine PAM session enables pam_gnome_keyring.so auto_start, which can spawn a second keyring daemon")
		}
	}
	if len(issues) > 0 {
		return DetailedCheck{
			Category: CheckCategoryFile,
			Result: contract.CheckResult{
				Name:   CheckSessionKeyring,
				OK:     false,
				Detail: tagFile + strings.Join(issues, "; "),
			},
		}, nil
	}
	detail := "CreateDisplay 0 shares the existing console session and NoMachine PAM does not auto-start a second keyring daemon"
	if s.Mode == ModeVirtual {
		detail = "headless virtual mode configured; NoMachine PAM does not auto-start a duplicate keyring daemon"
	}
	return DetailedCheck{
		Category: CheckCategoryFile,
		Result: contract.CheckResult{
			Name:   CheckSessionKeyring,
			OK:     true,
			Detail: tagFile + detail,
		},
	}, nil
}

func checkConfigFile(name contract.CheckName, path string, fi FileInfo, want []Directive, okSummary string) DetailedCheck {
	if !fi.Exists {
		return DetailedCheck{
			Category: CheckCategoryFile,
			Result: contract.CheckResult{
				Name:   name,
				OK:     false,
				Detail: tagFile + path + " is missing",
			},
		}
	}
	if issues := VerifyDirectives(string(fi.Data), want); len(issues) > 0 {
		return DetailedCheck{
			Category: CheckCategoryFile,
			Result: contract.CheckResult{
				Name:   name,
				OK:     false,
				Detail: tagFile + strings.Join(issues, "; "),
			},
		}
	}
	return DetailedCheck{
		Category: CheckCategoryFile,
		Result: contract.CheckResult{
			Name:   name,
			OK:     true,
			Detail: tagFile + okSummary,
		},
	}
}

func checkActivation(s Settings, nxBin string, activated bool) DetailedCheck {
	if !s.NoMachineManaged {
		return DetailedCheck{
			Category: CheckCategoryActivation,
			Result: contract.CheckResult{
				Name:   CheckActivation,
				OK:     true,
				Detail: tagActivation + "NoMachine not managed on this host",
			},
		}
	}
	if activated {
		return DetailedCheck{
			Category: CheckCategoryActivation,
			Result: contract.CheckResult{
				Name:   CheckActivation,
				OK:     true,
				Detail: tagActivation + "NoMachine server restarted so mode and privacy settings are active",
			},
		}
	}
	if s.Activate == ActivationHandover {
		return DetailedCheck{
			Category: CheckCategoryHandover,
			Result: contract.CheckResult{
				Name:   CheckActivation,
				OK:     true,
				Detail: tagHandover + "configuration written to disk; pending operator restart: run " + restartCommandString(nxBin) + " to activate",
			},
		}
	}
	return DetailedCheck{
		Category: CheckCategoryActivation,
		Result: contract.CheckResult{
			Name:   CheckActivation,
			OK:     false,
			Detail: tagActivation + "NoMachine server restart did not run; run " + restartCommandString(nxBin) + " to activate",
		},
	}
}

func verifySessionHealth(s Settings, h SessionHealth) DetailedCheck {
	if !h.Observed {
		if h.KeyringObserved || h.AudioObserved {
			var procIssues []string
			if h.KeyringObserved && h.KeyringDaemons > 1 {
				procIssues = append(procIssues, fmt.Sprintf("found %d keyring daemons for one account (want 1)", h.KeyringDaemons))
			}
			if h.AudioObserved && h.AudioStacks > 1 {
				procIssues = append(procIssues, fmt.Sprintf("found %d audio stacks for one account (want 1)", h.AudioStacks))
			}
			if len(procIssues) > 0 {
				return DetailedCheck{
					Category: CheckCategoryObserved,
					Result: contract.CheckResult{
						Name:   CheckSessionHealth,
						OK:     false,
						Detail: tagObserved + strings.Join(procIssues, "; "),
					},
				}
			}
			return DetailedCheck{
				Category: CheckCategoryUnavailable,
				Result: contract.CheckResult{
					Name: CheckSessionHealth,
					OK:   true,
					Detail: fmt.Sprintf("%shost process check observed %d keyring daemon(s) and %d audio stack(s); live remote desktop, screen-blanking and lock-on-disconnect behaviour was not observed; verify on a live remote connection",
						tagUnavailable, h.KeyringDaemons, h.AudioStacks),
				},
			}
		}
		return DetailedCheck{
			Category: CheckCategoryUnavailable,
			Result: contract.CheckResult{
				Name:   CheckSessionHealth,
				OK:     true,
				Detail: tagUnavailable + "live desktop, audio, keyring, screen-blanking and lock-on-disconnect behaviour was not observed; verify on a live remote connection",
			},
		}
	}
	var issues []string
	if s.Mode == ModePhysical && !h.SharedConsoleSession {
		issues = append(issues, "remote session is not sharing the physical console session")
	}
	if h.DesktopSessions > 1 {
		issues = append(issues, fmt.Sprintf("found %d desktop sessions for one account (want 1)", h.DesktopSessions))
	}
	if h.AudioStacks > 1 {
		issues = append(issues, fmt.Sprintf("found %d audio stacks for one account (want 1)", h.AudioStacks))
	}
	if h.KeyringDaemons > 1 {
		issues = append(issues, fmt.Sprintf("found %d keyring daemons for one account (want 1)", h.KeyringDaemons))
	}
	if s.ScreenBlanking && !h.ScreenBlanked {
		issues = append(issues, "physical screen was not blanked while connected")
	}
	if s.LockOnDisconnect && !h.ScreenLockedAfterDisconnect {
		issues = append(issues, "physical screen was not locked after disconnecting")
	}
	if len(issues) > 0 {
		return DetailedCheck{
			Category: CheckCategoryObserved,
			Result: contract.CheckResult{
				Name:   CheckSessionHealth,
				OK:     false,
				Detail: tagObserved + strings.Join(issues, "; "),
			},
		}
	}
	return DetailedCheck{
		Category: CheckCategoryObserved,
		Result: contract.CheckResult{
			Name:   CheckSessionHealth,
			OK:     true,
			Detail: tagObserved + "shared physical desktop with single audio stack, single keyring daemon, blanked while connected and locked on disconnect",
		},
	}
}

// macosBackend implements macOS NoMachine configuration (when NoMachine is
// installed) and macOS Screen Sharing checks and gap reporting.
type macosBackend struct {
	paths ConfigPaths
}

func (b macosBackend) Platform() Platform { return PlatformMacOS }

func (b macosBackend) Paths() ConfigPaths { return b.paths }

func (b macosBackend) DependsOn() []contract.UnitID {
	return []contract.UnitID{}
}

func (b macosBackend) Resolve(ctx context.Context, in contract.Inputs, defs Defaults, insp HostInspector) (Settings, ScreenSharingState, error) {
	profile, err := resolveProfile(in.Config)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}
	headless, _, err := parseConfigBool(in.Config, KeyHeadless)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}

	modeFromDefault := true
	modeReason := reasonMacOSPhysicalOnly
	if rawMode, ok := in.Config[KeyMode]; ok && strings.TrimSpace(rawMode) != "" {
		var parsed Mode
		if err := parsed.UnmarshalText([]byte(strings.TrimSpace(rawMode))); err != nil {
			return Settings{}, ScreenSharingState{}, err
		}
		if parsed == ModeVirtual {
			return Settings{}, ScreenSharingState{}, fmt.Errorf(
				"%w: %s; virtual mode is only supported on headless Linux hosts",
				ErrVirtualUnsupportedOnMacOS, reasonMacOSPhysicalOnly,
			)
		}
		modeFromDefault = false
		modeReason = reasonExplicitOverride
	}

	privacy, privacyFromDefault, privacyReason, err := resolvePrivacy(in.Config, profile, defs)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}
	var nonDefaults []contract.ConfigKey
	defaultPrivacy := defs.PrivacyWork
	if profile == ProfilePersonal {
		defaultPrivacy = defs.PrivacyPersonal
	}
	if !privacyFromDefault && privacy != defaultPrivacy {
		nonDefaults = append(nonDefaults, KeyPrivacy)
	}

	activate, activateFromDefault, err := resolveActivation(in.Config, defs)
	if err != nil {
		return Settings{}, ScreenSharingState{}, err
	}
	if !activateFromDefault && activate != defs.Activate {
		nonDefaults = append(nonDefaults, KeyActivate)
	}

	var ss ScreenSharingState
	if insp != nil {
		ss, err = insp.InspectScreenSharing(ctx)
		if err != nil {
			return Settings{}, ScreenSharingState{}, fmt.Errorf("inspect macOS Screen Sharing: %w", err)
		}
	}

	nmManaged := ss.NoMachineInstalled
	if explicitNM, present, err := parseConfigBool(in.Config, KeyNoMachineInstalled); err != nil {
		return Settings{}, ScreenSharingState{}, err
	} else if present {
		nmManaged = explicitNM
		ss.NoMachineInstalled = explicitNM
	}

	ss.Gaps = macosScreenSharingGaps(privacy, ss)

	s := Settings{
		Platform:             PlatformMacOS,
		Profile:              profile,
		Headless:             headless,
		DisplayServer:        DisplayServerUnknown,
		Mode:                 ModePhysical,
		ModeFromDefault:      modeFromDefault,
		ModeReason:           modeReason,
		Privacy:              privacy,
		PrivacyFromDefault:   privacyFromDefault,
		PrivacyReason:        privacyReason,
		ScreenBlanking:       privacy && defs.ScreenBlanking,
		ScreenBlankingEffect: defs.ScreenBlankingEffect,
		LockOnDisconnect:     privacy && defs.LockOnDisconnect,
		Activate:             activate,
		ActivateFromDefault:  activateFromDefault,
		NoMachineManaged:     nmManaged,
		NonDefaults:          nonDefaults,
	}
	return s, ss, nil
}

func macosScreenSharingGaps(privacy bool, ss ScreenSharingState) []string {
	var gaps []string
	if !privacy {
		return gaps
	}
	highPerfCapable := ss.AppleSilicon && ss.MacOSMajorVersion >= highPerfMinMacOS
	if !ss.RemoteManagementEnabled {
		if !highPerfCapable {
			gaps = append(gaps, gapMacOSNoCurtainStd)
		} else {
			gaps = append(gaps, gapMacOSNoCurtainStd, gapMacOSHighPerfLimits)
		}
		gaps = append(gaps, gapMacOSEscapeEnds)
	}
	if !ss.LockOnDisconnectConfigured {
		gaps = append(gaps, gapMacOSNoServerLockFlag)
	}
	return gaps
}

func (b macosBackend) Render(s Settings, cur existingFiles, defaultOwner contract.Owner) []RenderedFile {
	if !s.NoMachineManaged {
		return nil
	}
	return []RenderedFile{
		{
			Path:  b.paths.ServerCfg,
			Data:  []byte(ApplyDirectives(string(cur.server.Data), ServerDirectives(s))),
			Mode:  filePermOrDefault(cur.server),
			Owner: fileOwnerOrDefault(cur.server, defaultOwner),
			Risk:  contract.RiskMedium,
		},
		{
			Path:  b.paths.NodeCfg,
			Data:  []byte(ApplyDirectives(string(cur.node.Data), NodeDirectives(s))),
			Mode:  filePermOrDefault(cur.node),
			Owner: fileOwnerOrDefault(cur.node, defaultOwner),
			Risk:  contract.RiskMedium,
		},
	}
}

func (b macosBackend) Notes(s Settings, ss ScreenSharingState) planNotes {
	var out planNotes
	if !ss.Observed {
		out.warnings = append(out.warnings, "macOS Screen Sharing state was not observed; verify System Settings -> General -> Sharing before relying on Screen Sharing")
	} else if !ss.ScreenSharingEnabled && !ss.RemoteManagementEnabled {
		out.warnings = append(out.warnings, "macOS Screen Sharing and Remote Management are both disabled")
	}
	if len(ss.Gaps) > 0 {
		out.gaps = append(out.gaps, ss.Gaps...)
		out.warnings = append(out.warnings, ss.Gaps...)
	}
	if s.Privacy && !s.NoMachineManaged && !ss.CurtainModeAvailable && !ss.RemoteManagementEnabled {
		out.warnings = append(out.warnings, "macOS Screen Sharing curtain mode is unavailable on this host; review the documented High Performance, Remote Management or NoMachine options")
	}
	if s.NoMachineManaged && s.Activate == ActivationHandover {
		out.warnings = append(out.warnings, warnHandoverPending)
		out.activationHandover = restartCommandString(b.paths.NXServerBin)
	}
	return out
}

func (b macosBackend) Verify(ctx context.Context, s Settings, activated bool, insp HostInspector) ([]DetailedCheck, error) {
	var checks []DetailedCheck

	health, err := insp.InspectSessionHealth(ctx)
	if err != nil {
		return nil, fmt.Errorf("inspect session health: %w", err)
	}

	if s.NoMachineManaged {
		serverInfo, err := insp.ReadFile(ctx, b.paths.ServerCfg)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", b.paths.ServerCfg, err)
		}
		checks = append(checks, checkConfigFile(CheckServerConfig, b.paths.ServerCfg, serverInfo, ServerDirectives(s),
			fmt.Sprintf("CreateDisplay=0 EnableLockScreen=%s", nmBool(s.LockOnDisconnect))))

		nodeInfo, err := insp.ReadFile(ctx, b.paths.NodeCfg)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", b.paths.NodeCfg, err)
		}
		checks = append(checks, checkConfigFile(CheckNodeConfig, b.paths.NodeCfg, nodeInfo, NodeDirectives(s),
			fmt.Sprintf("EnableScreenBlanking=%s EnableScreenBlankingEffect=%s", nmBool(s.ScreenBlanking), nmBool(s.ScreenBlankingEffect))))

		restarted := activated || health.ServerRestarted || observedRestartAfterConfig(health, serverInfo, nodeInfo)
		checks = append(checks, checkActivation(s, b.paths.NXServerBin, restarted))
	}

	ss, err := insp.InspectScreenSharing(ctx)
	if err != nil {
		return nil, fmt.Errorf("inspect screen sharing: %w", err)
	}
	checks = append(checks, verifyMacOSScreenSharing(s, ss))
	checks = append(checks, verifySessionHealth(s, health))

	return checks, nil
}

func verifyMacOSScreenSharing(s Settings, ss ScreenSharingState) DetailedCheck {
	if !ss.Observed {
		return DetailedCheck{
			Category: CheckCategoryUnavailable,
			Result: contract.CheckResult{
				Name:   CheckScreenSharing,
				OK:     false,
				Detail: tagUnavailable + "macOS Screen Sharing state is unknown; inspect System Settings -> General -> Sharing",
			},
		}
	}
	if !ss.ScreenSharingEnabled && !ss.RemoteManagementEnabled {
		return DetailedCheck{
			Category: CheckCategoryObserved,
			Result: contract.CheckResult{
				Name:   CheckScreenSharing,
				OK:     false,
				Detail: tagObserved + "macOS Screen Sharing and Remote Management are both disabled",
			},
		}
	}

	var parts []string
	parts = append(parts, "physical session shared")
	if ss.RemoteManagementEnabled {
		parts = append(parts, "Remote Management curtain mode available")
	} else if ss.CurtainModeAvailable || (ss.AppleSilicon && ss.MacOSMajorVersion >= highPerfMinMacOS) {
		parts = append(parts, "High Performance same-user screen blanking available")
	} else {
		parts = append(parts, "curtain mode unavailable in Standard Screen Sharing (recorded gap)")
	}
	if ss.LockOnDisconnectConfigured {
		parts = append(parts, "lock on disconnect configured")
	} else if s.LockOnDisconnect {
		parts = append(parts, "Screen Sharing has no server-side lock-on-disconnect toggle (recorded gap)")
	}
	return DetailedCheck{
		Category: CheckCategoryObserved,
		Result: contract.CheckResult{
			Name:   CheckScreenSharing,
			OK:     true,
			Detail: tagObserved + strings.Join(parts, "; "),
		},
	}
}
