package linux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// GNOME desktop notification GSettings schemas, paths and keys used on Ubuntu
// desktop workstations.
const (
	// DefaultGSettingsBin is the system gsettings binary on Ubuntu.
	DefaultGSettingsBin = "/usr/bin/gsettings"

	// GSettingsSchemaNotifications is the base GNOME notifications schema.
	GSettingsSchemaNotifications = "org.gnome.desktop.notifications"
	// GSettingsSchemaNotificationApp is the relocatable per-application
	// notifications schema.
	GSettingsSchemaNotificationApp = "org.gnome.desktop.notifications.application"
	// GSettingsSettingsDaemonAppPath is the dconf path for gnome-settings-daemon
	// notifications on Ubuntu desktop.
	GSettingsSettingsDaemonAppPath = "/org/gnome/desktop/notifications/application/gnome-settings-daemon/"
	// GSettingsSettingsDaemonSpec is the gsettings SCHEMA:PATH target for
	// gnome-settings-daemon notifications.
	GSettingsSettingsDaemonSpec = GSettingsSchemaNotificationApp + ":" + GSettingsSettingsDaemonAppPath

	// GSettingsKeyShowInLockScreen is the lock-screen notification key.
	GSettingsKeyShowInLockScreen = "show-in-lock-screen"
	// GSettingsKeyEnable is the per-application notification enable key.
	GSettingsKeyEnable = "enable"

	// gsettingsNoSchemas is what gsettings answers to every command, with status 1, on
	// a machine without any schema. The image of Ubuntu without a desktop is one.
	gsettingsNoSchemas = "No schemas installed"

	gsettingsSnapshotVer            = 1
	gsettingsCmdGet                 = "get"
	gsettingsCmdSet                 = "set"
	gsettingsCmdWritable            = "writable"
	gsettingsCmdListSchemas         = "list-schemas"
	gsettingsCmdListRelocSchemas    = "list-relocatable-schemas"
	gsettingsLocaleEnv              = "LANG=C"
	envHome                         = "HOME"
	envXDGConfigHome                = "XDG_CONFIG_HOME"
	envXDGCurrentDesktop            = "XDG_CURRENT_DESKTOP"
	envDisplay                      = "DISPLAY"
	envWaylandDisplay               = "WAYLAND_DISPLAY"
	envXDGSessionType               = "XDG_SESSION_TYPE"
	dbusUnixPathPrefix              = "unix:path="
	dbusProbeTimeout                = 2 * time.Second
	gsettingsUnavailableBinReason   = "gsettings binary not found (headless or non-GNOME host)"
	gsettingsUnavailableBusReason   = "no usable user D-Bus session bus (headless or busless session)"
	gsettingsUnavailableDeskReason  = "no active GNOME desktop session (headless or non-GNOME session)"
	gsettingsUnavailableDconfReason = "dconf runtime state not initialised in XDG_RUNTIME_DIR (skipping side-effect-free preview)"
	gsettingsUnavailableSchReason   = "GNOME notification schemas not installed (headless or non-GNOME host)"
)

// GSettingsSnapshot is the versioned JSON payload stored in a StateProvider
// snapshot for contract.ProviderGSettings.
type GSettingsSnapshot struct {
	Version              int    `json:"version"`
	ShowInLockScreen     string `json:"show_in_lock_screen"`
	SettingsDaemonEnable string `json:"settings_daemon_enable"`
}

// DecodeGSettingsSnapshot strictly decodes and validates a GSettings snapshot
// payload, returning the recorded values keyed by contract.StateKey.
func DecodeGSettingsSnapshot(data []byte) (map[contract.StateKey]string, error) {
	var snap GSettingsSnapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != gsettingsSnapshotVer {
		return nil, fmt.Errorf("%w: unsupported snapshot version %d", platform.ErrCorruptSnapshot, snap.Version)
	}
	if err := platform.ValidateGSettingsBool(snap.ShowInLockScreen); err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if err := platform.ValidateGSettingsBool(snap.SettingsDaemonEnable); err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	return map[contract.StateKey]string{
		platform.GSettingsKeyNotificationsShowInLockScreen:     snap.ShowInLockScreen,
		platform.GSettingsKeyNotificationsSettingsDaemonEnable: snap.SettingsDaemonEnable,
	}, nil
}

// GSettingsProvider manages non-root user-level GNOME desktop notification
// settings through gsettings(1). It implements contract.StateProvider for
// contract.ProviderGSettings.
type GSettingsProvider struct {
	Runner platform.CommandRunner
	// GSettings is the absolute path to gsettings; empty uses DefaultGSettingsBin.
	GSettings string
	// LookupEnv reads user desktop session variables (HOME, XDG_CONFIG_HOME,
	// XDG_RUNTIME_DIR, DBUS_SESSION_BUS_ADDRESS, XDG_CURRENT_DESKTOP, DISPLAY,
	// WAYLAND_DISPLAY, XDG_SESSION_TYPE). Nil uses os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// CheckBinary verifies that the gsettings binary exists and is trusted.
	// When nil, Available checks os.Stat and platform.CheckTrustedBinary.
	CheckBinary func(string) error
	// CheckSession verifies that a usable GNOME desktop session and initialised
	// dconf runtime state exist before reading or planning writes. When nil,
	// Available inspects XDG_RUNTIME_DIR, the user bus socket, GNOME desktop
	// session variables, and existing dconf runtime state.
	CheckSession func(context.Context) (bool, string, error)
	// Geteuid reports the effective UID used for ownership checks on runtime
	// files and sockets; nil uses os.Geteuid.
	Geteuid func() int
	// RunUserRoot holds each user's canonical runtime directory (matching
	// Containment.RunUserRoot); empty uses /run/user.
	RunUserRoot string
	// TempDir is the parent directory used for disposable private scratch
	// XDG_RUNTIME_DIR directories during read-only gsettings queries; empty
	// uses os.TempDir().
	TempDir string
}

var _ contract.StateProvider = (*GSettingsProvider)(nil)

// NewGSettingsProvider returns a GSettingsProvider wired to the system
// gsettings binary. It does not fail on headless hosts where gsettings is
// absent; callers check Available before planning or applying.
func NewGSettingsProvider() *GSettingsProvider {
	return &GSettingsProvider{
		Runner:    platform.OSCommandRunner{},
		GSettings: DefaultGSettingsBin,
		LookupEnv: os.LookupEnv,
	}
}

// Name returns contract.ProviderGSettings.
func (p *GSettingsProvider) Name() contract.StateProviderName {
	return contract.ProviderGSettings
}

func (p *GSettingsProvider) bin() string {
	if p.GSettings != "" {
		return p.GSettings
	}
	return DefaultGSettingsBin
}

func (p *GSettingsProvider) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if p.Runner != nil {
		return p.Runner
	}
	return platform.OSCommandRunner{}
}

func (p *GSettingsProvider) lookupEnv(key string) (string, bool) {
	lookup := p.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	return lookup(key)
}

func (p *GSettingsProvider) euid() int {
	if p.Geteuid != nil {
		return p.Geteuid()
	}
	return os.Geteuid()
}

func canonicalRuntimeDir(runUserRoot string, uid int) string {
	root := runUserRoot
	if root == "" {
		root = defaultRunUser
	}
	return filepath.Join(root, strconv.Itoa(uid))
}

func (p *GSettingsProvider) env() []string {
	env := []string{supervisorPath, gsettingsLocaleEnv}
	for _, key := range []string{envHome, envXDGConfigHome, envXDGRuntimeDir, envDBusSessionBusAddress} {
		if val, ok := p.lookupEnv(key); ok && val != "" {
			env = append(env, key+"="+val)
		}
	}
	return env
}

// readEnv builds a side-effect-free environment for read-only gsettings
// queries (get, writable). libdconf opens $XDG_RUNTIME_DIR/dconf/user with
// O_RDWR|O_CREAT and pwrite64 even for reads, so Read and Writable redirect
// XDG_RUNTIME_DIR to a private disposable directory while still reading the
// user's real dconf database from XDG_CONFIG_HOME/HOME and system profiles.
func (p *GSettingsProvider) readEnv() ([]string, func(), error) {
	scratch, err := os.MkdirTemp(p.TempDir, "wskit-dconf-read-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create read-only dconf runtime dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(scratch) }
	if err := os.Chmod(scratch, 0o700); err != nil { //nolint:gosec // private disposable runtime directory
		cleanup()
		return nil, nil, fmt.Errorf("chmod read-only dconf runtime dir: %w", err)
	}
	if realRunDir, ok := p.lookupEnv(envXDGRuntimeDir); ok && realRunDir != "" && filepath.IsAbs(realRunDir) {
		profileSrc := filepath.Join(realRunDir, "dconf", "profile")
		if checkOwnedRegularFile(profileSrc, p.euid()) {
			data, rerr := os.ReadFile(profileSrc) //nolint:gosec // user's own runtime dconf profile
			if rerr != nil {
				cleanup()
				return nil, nil, fmt.Errorf("read runtime dconf profile: %w", rerr)
			}
			dconfDir := filepath.Join(scratch, "dconf")
			if merr := os.Mkdir(dconfDir, 0o700); merr != nil {
				cleanup()
				return nil, nil, fmt.Errorf("create scratch dconf dir: %w", merr)
			}
			if werr := os.WriteFile(filepath.Join(dconfDir, "profile"), data, 0o600); werr != nil { //nolint:gosec // fixed profile file inside private scratch dir from os.MkdirTemp
				cleanup()
				return nil, nil, fmt.Errorf("stage runtime dconf profile: %w", werr)
			}
		}
	}
	env := []string{supervisorPath, gsettingsLocaleEnv}
	for _, key := range []string{envHome, envXDGConfigHome, envDBusSessionBusAddress} {
		if val, ok := p.lookupEnv(key); ok && val != "" {
			env = append(env, key+"="+val)
		}
	}
	env = append(env, envXDGRuntimeDir+"="+scratch)
	return env, cleanup, nil
}

func parseDBusUnixPath(addr string) (string, bool) {
	if !strings.HasPrefix(addr, dbusUnixPathPrefix) || strings.Contains(addr, ";") {
		return "", false
	}
	rest := strings.TrimPrefix(addr, dbusUnixPathPrefix)
	if idx := strings.IndexByte(rest, ','); idx >= 0 {
		rest = rest[:idx]
	}
	if rest == "" || !filepath.IsAbs(rest) {
		return "", false
	}
	return rest, true
}

func checkOwnedPrivateDir(path string, uid int) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

func checkOwnedSocket(path string, uid int) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// checkLiveOwnedSocket verifies that path is a Unix socket owned by uid and
// has an active listener accepting connections, rejecting stale socket files.
func checkLiveOwnedSocket(ctx context.Context, path string, uid int) bool {
	if !checkOwnedSocket(path, uid) {
		return false
	}
	dialer := net.Dialer{Timeout: dbusProbeTimeout}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func checkOwnedRegularFile(path string, uid int) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

func hasGnomeDesktopToken(desktop string) bool {
	for _, token := range strings.Split(desktop, ":") {
		if strings.EqualFold(strings.TrimSpace(token), "gnome") {
			return true
		}
	}
	return false
}

// checkDesktopSession verifies that the canonical user manager runtime
// directory and D-Bus socket used by Containment are active and match the
// session environment, that a GNOME graphical desktop session is active, and
// that dconf runtime state is already initialised before any gsettings command
// runs.
func (p *GSettingsProvider) checkDesktopSession(ctx context.Context) (bool, string) {
	uid := p.euid()
	canonRunDir := filepath.Clean(canonicalRuntimeDir(p.RunUserRoot, uid))
	canonBus := filepath.Join(canonRunDir, "bus")

	runDir, ok := p.lookupEnv(envXDGRuntimeDir)
	if !ok || runDir == "" || !filepath.IsAbs(runDir) || filepath.Clean(runDir) != canonRunDir {
		return false, gsettingsUnavailableBusReason
	}
	if !checkOwnedPrivateDir(canonRunDir, uid) {
		return false, gsettingsUnavailableBusReason
	}
	if addr, hasAddr := p.lookupEnv(envDBusSessionBusAddress); hasAddr && addr != "" {
		sockPath, valid := parseDBusUnixPath(addr)
		if !valid || filepath.Clean(sockPath) != canonBus {
			return false, gsettingsUnavailableBusReason
		}
	}
	if !checkLiveOwnedSocket(ctx, canonBus, uid) {
		return false, gsettingsUnavailableBusReason
	}
	if sessType, _ := p.lookupEnv(envXDGSessionType); strings.EqualFold(strings.TrimSpace(sessType), "tty") {
		return false, gsettingsUnavailableDeskReason
	}
	display, _ := p.lookupEnv(envDisplay)
	wayland, _ := p.lookupEnv(envWaylandDisplay)
	if strings.TrimSpace(display) == "" && strings.TrimSpace(wayland) == "" {
		return false, gsettingsUnavailableDeskReason
	}
	desktop, _ := p.lookupEnv(envXDGCurrentDesktop)
	if !hasGnomeDesktopToken(desktop) {
		return false, gsettingsUnavailableDeskReason
	}
	dconfDir := filepath.Join(canonRunDir, "dconf")
	if !checkOwnedPrivateDir(dconfDir, uid) || !checkOwnedRegularFile(filepath.Join(dconfDir, "user"), uid) {
		return false, gsettingsUnavailableDconfReason
	}
	return true, ""
}

func gsettingsTarget(key contract.StateKey) (schemaSpec, gsKey string, err error) {
	switch key {
	case platform.GSettingsKeyNotificationsShowInLockScreen:
		return GSettingsSchemaNotifications, GSettingsKeyShowInLockScreen, nil
	case platform.GSettingsKeyNotificationsSettingsDaemonEnable:
		return GSettingsSettingsDaemonSpec, GSettingsKeyEnable, nil
	default:
		return "", "", fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
}

// Available reports whether gsettings and the required GNOME notification
// schemas are present on this Linux host. On headless hosts without GNOME or
// gsettings it returns (false, reason, nil) without mutating anything.
func (p *GSettingsProvider) Available(ctx context.Context) (bool, string, error) {
	if err := ctx.Err(); err != nil {
		return false, "", fmt.Errorf("check gsettings availability: %w", err)
	}
	bin := p.bin()
	if p.CheckBinary != nil {
		if err := p.CheckBinary(bin); err != nil {
			return false, gsettingsUnavailableBinReason, nil
		}
	} else {
		if _, err := os.Stat(bin); errors.Is(err, fs.ErrNotExist) {
			return false, gsettingsUnavailableBinReason, nil
		} else if err != nil {
			return false, "", fmt.Errorf("stat %s: %w", bin, err)
		}
		if err := platform.CheckTrustedBinary(bin); err != nil {
			return false, "", fmt.Errorf("check gsettings binary: %w", err)
		}
	}

	if p.CheckSession != nil {
		ok, reason, err := p.CheckSession(ctx)
		if err != nil {
			return false, "", err
		}
		if !ok {
			if reason == "" {
				reason = gsettingsUnavailableDeskReason
			}
			return false, reason, nil
		}
	} else {
		ok, reason := p.checkDesktopSession(ctx)
		if !ok {
			return false, reason, nil
		}
	}

	hasBase, err := p.hasSchema(ctx, gsettingsCmdListSchemas, GSettingsSchemaNotifications)
	if err != nil {
		return false, "", err
	}
	if !hasBase {
		return false, gsettingsUnavailableSchReason, nil
	}
	hasApp, err := p.hasSchema(ctx, gsettingsCmdListRelocSchemas, GSettingsSchemaNotificationApp)
	if err != nil {
		return false, "", err
	}
	if !hasApp {
		return false, gsettingsUnavailableSchReason, nil
	}
	return true, "", nil
}

func (p *GSettingsProvider) hasSchema(ctx context.Context, listCmd, want string) (bool, error) {
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), listCmd},
		Env:  p.env(),
	})
	if err != nil {
		return false, fmt.Errorf("gsettings %s: %w", listCmd, err)
	}
	if res.ExitCode == 1 && strings.TrimSpace(res.Stderr) == gsettingsNoSchemas {
		return false, nil
	}
	if res.ExitCode != 0 {
		return false, fmt.Errorf("%w: gsettings %s exited %d: %s",
			platform.ErrProviderCommandFailed, listCmd, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	lines := strings.Split(res.Stdout, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return slices.Contains(lines, want), nil
}

// Read returns the current boolean value of a managed GNOME notification key.
func (p *GSettingsProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if err := ctx.Err(); err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	schemaSpec, gsKey, err := gsettingsTarget(key)
	if err != nil {
		return contract.State{}, err
	}
	env, cleanup, err := p.readEnv()
	if err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	defer cleanup()
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), gsettingsCmdGet, schemaSpec, gsKey},
		Env:  env,
	})
	if err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	if res.ExitCode != 0 {
		return contract.State{}, fmt.Errorf("%w: gsettings get %s %s exited %d: %s",
			platform.ErrProviderCommandFailed, schemaSpec, gsKey, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	if stderr := strings.TrimSpace(res.Stderr); stderr != "" {
		return contract.State{}, fmt.Errorf("%w: gsettings get %s %s reported backend error: %s",
			platform.ErrProviderCommandFailed, schemaSpec, gsKey, stderr)
	}
	val := strings.TrimSpace(res.Stdout)
	if err := platform.ValidateGSettingsBool(val); err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	return contract.State{Value: val}, nil
}

// Writable reports whether a managed GNOME notification key can be written
// (for example, returning false when dconf policy locks the key).
func (p *GSettingsProvider) Writable(ctx context.Context, key contract.StateKey) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("check writable %s: %w", key, err)
	}
	schemaSpec, gsKey, err := gsettingsTarget(key)
	if err != nil {
		return false, err
	}
	env, cleanup, err := p.readEnv()
	if err != nil {
		return false, fmt.Errorf("check writable %s: %w", key, err)
	}
	defer cleanup()
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), gsettingsCmdWritable, schemaSpec, gsKey},
		Env:  env,
	})
	if err != nil {
		return false, fmt.Errorf("check writable %s: %w", key, err)
	}
	if res.ExitCode != 0 {
		return false, fmt.Errorf("%w: gsettings writable %s %s exited %d: %s",
			platform.ErrProviderCommandFailed, schemaSpec, gsKey, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	if stderr := strings.TrimSpace(res.Stderr); stderr != "" {
		return false, fmt.Errorf("%w: gsettings writable %s %s reported backend error: %s",
			platform.ErrProviderCommandFailed, schemaSpec, gsKey, stderr)
	}
	val := strings.TrimSpace(res.Stdout)
	if err := platform.ValidateGSettingsBool(val); err != nil {
		return false, fmt.Errorf("check writable %s: %w", key, err)
	}
	return val == "true", nil
}

// SetCommand is the shell command with which a person sets key to want, or
// empty for a key or value that Write refuses.
func (p *GSettingsProvider) SetCommand(key contract.StateKey, want contract.State) string {
	schemaSpec, gsKey, err := gsettingsTarget(key)
	if err != nil || platform.ValidateGSettingsBool(want.Value) != nil {
		return ""
	}
	return strings.Join([]string{"gsettings", gsettingsCmdSet, schemaSpec, gsKey, want.Value}, " ")
}

// SavedValues reads the values that a snapshot of this provider holds.
func (*GSettingsProvider) SavedValues(snapshot []byte) (map[contract.StateKey]string, error) {
	return DecodeGSettingsSnapshot(snapshot)
}

// Write sets a managed GNOME notification key to "true" or "false" through
// gsettings set.
func (p *GSettingsProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	schemaSpec, gsKey, err := gsettingsTarget(key)
	if err != nil {
		return err
	}
	if err := platform.ValidateGSettingsBool(want.Value); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), gsettingsCmdSet, schemaSpec, gsKey, want.Value},
		Env:  p.env(),
	})
	if err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: gsettings set %s %s %s exited %d: %s",
			platform.ErrProviderCommandFailed, schemaSpec, gsKey, want.Value, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// Snapshot captures both managed GNOME notification keys into one versioned
// JSON snapshot.
func (p *GSettingsProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", p.Name(), err)
	}
	lockVal, err := p.Read(ctx, platform.GSettingsKeyNotificationsShowInLockScreen)
	if err != nil {
		return contract.Snapshot{}, err
	}
	gsdVal, err := p.Read(ctx, platform.GSettingsKeyNotificationsSettingsDaemonEnable)
	if err != nil {
		return contract.Snapshot{}, err
	}
	snap := GSettingsSnapshot{
		Version:              gsettingsSnapshotVer,
		ShowInLockScreen:     lockVal.Value,
		SettingsDaemonEnable: gsdVal.Value,
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal %s snapshot: %w", p.Name(), err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: data}, nil
}

// Restore returns both managed GNOME notification keys to the values recorded
// in s.
func (p *GSettingsProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("restore %s: %w", p.Name(), err)
	}
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	vals, err := DecodeGSettingsSnapshot(s.Data)
	if err != nil {
		return err
	}
	for _, key := range []contract.StateKey{
		platform.GSettingsKeyNotificationsShowInLockScreen,
		platform.GSettingsKeyNotificationsSettingsDaemonEnable,
	} {
		cur, err := p.Read(ctx, key)
		if err != nil {
			return err
		}
		if cur.Value == vals[key] {
			continue
		}
		if err := p.Write(ctx, key, contract.State{Value: vals[key]}); err != nil {
			return err
		}
	}
	return nil
}
