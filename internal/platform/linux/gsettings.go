package linux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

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

	gsettingsSnapshotVer          = 1
	gsettingsCmdGet               = "get"
	gsettingsCmdSet               = "set"
	gsettingsCmdListSchemas       = "list-schemas"
	gsettingsCmdListRelocSchemas  = "list-relocatable-schemas"
	gsettingsLocaleEnv            = "LANG=C"
	gsettingsUnavailableBinReason = "gsettings binary not found (headless or non-GNOME host)"
	gsettingsUnavailableSchReason = "GNOME notification schemas not installed (headless or non-GNOME host)"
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
	// XDG_RUNTIME_DIR, DBUS_SESSION_BUS_ADDRESS). Nil uses os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// CheckBinary verifies that the gsettings binary exists and is trusted.
	// When nil, Available checks os.Stat and platform.CheckTrustedBinary.
	CheckBinary func(string) error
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

func (p *GSettingsProvider) env() []string {
	lookup := p.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	env := []string{supervisorPath, gsettingsLocaleEnv}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", envXDGRuntimeDir, envDBusSessionBusAddress} {
		if val, ok := lookup(key); ok && val != "" {
			env = append(env, key+"="+val)
		}
	}
	return env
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
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), gsettingsCmdGet, schemaSpec, gsKey},
		Env:  p.env(),
	})
	if err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	if res.ExitCode != 0 {
		return contract.State{}, fmt.Errorf("%w: gsettings get %s %s exited %d: %s",
			platform.ErrProviderCommandFailed, schemaSpec, gsKey, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	val := strings.TrimSpace(res.Stdout)
	if err := platform.ValidateGSettingsBool(val); err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	return contract.State{Value: val}, nil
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
		if err := p.Write(ctx, key, contract.State{Value: vals[key]}); err != nil {
			return err
		}
	}
	return nil
}
