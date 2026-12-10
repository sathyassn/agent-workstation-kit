package remotedesktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys consumed by the remote-desktop unit.
const (
	KeyMode               contract.ConfigKey = "remote_desktop.mode"
	KeyPrivacy            contract.ConfigKey = "remote_desktop.privacy"
	KeyHeadless           contract.ConfigKey = "remote_desktop.headless"
	KeyDisplayServer      contract.ConfigKey = "remote_desktop.display_server"
	KeyNoMachineInstalled contract.ConfigKey = "remote_desktop.nomachine"
	KeyActivate           contract.ConfigKey = "remote_desktop.activate"
	KeyProfile            contract.ConfigKey = "profile"
)

// Profile kinds recognised for default privacy selection.
const (
	ProfileWork     = "work"
	ProfilePersonal = "personal"
)

// Check names returned by Verify and VerifyDetail.
const (
	CheckServerConfig   contract.CheckName = "nomachine-server-config"
	CheckNodeConfig     contract.CheckName = "nomachine-node-config"
	CheckSessionKeyring contract.CheckName = "remote-session-keyring-config"
	CheckActivation     contract.CheckName = "nomachine-activation"
	CheckScreenSharing  contract.CheckName = "macos-screen-sharing"
	CheckSessionHealth  contract.CheckName = "remote-session-health"
)

// CheckCategory distinguishes static file checks from service activation,
// observed live behaviour and unavailable live observations.
type CheckCategory string

// Categories for verification checks.
const (
	CheckCategoryFile        CheckCategory = "file"
	CheckCategoryActivation  CheckCategory = "activation"
	CheckCategoryHandover    CheckCategory = "handover"
	CheckCategoryObserved    CheckCategory = "observed"
	CheckCategoryUnavailable CheckCategory = "unavailable"
)

// Capability names declared by the unit.
const (
	CapRemoteDesktop       contract.Capability = "remote-desktop"
	CapRemoteDesktopBlank  contract.Capability = "remote-desktop-screen-blanking"
	CapRemoteDesktopLock   contract.Capability = "remote-desktop-lock-on-disconnect"
	CapSingleKeyringDaemon contract.Capability = "remote-desktop-single-keyring"
)

// Sentinel errors returned by the remote-desktop unit.
var (
	// ErrInvalidConfig reports an invalid or unsupported configuration value.
	ErrInvalidConfig = errors.New("invalid remote-desktop configuration")
	// ErrVirtualRequiresHeadless reports that remote_desktop.mode=virtual was
	// requested on Linux without remote_desktop.headless=true.
	ErrVirtualRequiresHeadless = errors.New("virtual mode requires a headless Linux host")
	// ErrVirtualUnsupportedOnMacOS reports that remote_desktop.mode=virtual was
	// requested on macOS, where Screen Sharing and NoMachine always share the
	// physical console session.
	ErrVirtualUnsupportedOnMacOS = errors.New("virtual mode is not supported on macOS")
	// ErrUnsupportedPlatform reports an unrecognised target operating system.
	ErrUnsupportedPlatform = errors.New("unsupported remote-desktop platform")
	// ErrPlanUnknown reports that Apply or Verify was called with a plan whose
	// digest was not produced by Plan.
	ErrPlanUnknown = errors.New("plan digest does not match a planned remote-desktop configuration")
	// ErrRevertSnapshotMissing reports that Revert cannot locate the pre-apply
	// snapshot needed to restore modified configuration files exactly.
	ErrRevertSnapshotMissing = errors.New("pre-apply revert snapshot is missing")
	// ErrRevertDigestMismatch reports that the stored revert snapshot belongs
	// to a different plan digest than the receipt being reverted.
	ErrRevertDigestMismatch = errors.New("revert snapshot digest does not match receipt")
	// ErrInterveningEdit reports that a managed configuration file changed on
	// disk after Apply, so Revert refuses to overwrite operator edits.
	ErrInterveningEdit = errors.New("configuration file changed after apply; refusing to overwrite intervening edits")
	// ErrActivationFailed reports that restarting the NoMachine server failed.
	ErrActivationFailed = errors.New("failed to activate remote-desktop configuration")
	// ErrInvalidRegistry reports malformed embedded preset or source metadata.
	ErrInvalidRegistry = errors.New("invalid remote-desktop registry data")
)

// Mode controls whether remote desktop shares the physical console session or
// creates a virtual headless desktop (Linux headless hosts only).
type Mode string

// Supported remote desktop modes.
const (
	ModePhysical Mode = "physical"
	ModeVirtual  Mode = "virtual"
)

// AllModes returns every valid Mode in a stable order.
func AllModes() []Mode {
	return []Mode{ModePhysical, ModeVirtual}
}

// Valid reports whether m is a known Mode.
func (m Mode) Valid() bool {
	return slices.Contains(AllModes(), m)
}

// String returns m as written in configuration and JSON.
func (m Mode) String() string { return string(m) }

// UnmarshalText decodes a Mode and rejects unknown values.
func (m *Mode) UnmarshalText(b []byte) error {
	v := Mode(b)
	if !v.Valid() {
		return fmt.Errorf("%w: remote_desktop.mode %q (want physical or virtual)", ErrInvalidConfig, string(b))
	}
	*m = v
	return nil
}

// UnmarshalJSON decodes a Mode and rejects null and unknown values.
func (m *Mode) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return fmt.Errorf("%w: remote_desktop.mode is null", ErrInvalidConfig)
	}
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("decode remote_desktop.mode: %w", err)
	}
	return m.UnmarshalText([]byte(raw))
}

// ActivationMode controls how NoMachine server configuration changes are
// activated: either through an approved server restart during Apply/Revert or
// through an explicit operator restart hand-off.
type ActivationMode string

// Supported activation modes.
const (
	ActivationRestart  ActivationMode = "restart"
	ActivationHandover ActivationMode = "handover"
)

// AllActivationModes returns every valid ActivationMode in a stable order.
func AllActivationModes() []ActivationMode {
	return []ActivationMode{ActivationRestart, ActivationHandover}
}

// Valid reports whether a is a known ActivationMode.
func (a ActivationMode) Valid() bool {
	return slices.Contains(AllActivationModes(), a)
}

// String returns a as written in configuration and JSON.
func (a ActivationMode) String() string { return string(a) }

// UnmarshalText decodes an ActivationMode and rejects unknown values.
func (a *ActivationMode) UnmarshalText(b []byte) error {
	v := ActivationMode(b)
	if !v.Valid() {
		return fmt.Errorf("%w: remote_desktop.activate %q (want restart or handover)", ErrInvalidConfig, string(b))
	}
	*a = v
	return nil
}

// UnmarshalJSON decodes an ActivationMode and rejects null and unknown values.
func (a *ActivationMode) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return fmt.Errorf("%w: remote_desktop.activate is null", ErrInvalidConfig)
	}
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("decode remote_desktop.activate: %w", err)
	}
	return a.UnmarshalText([]byte(raw))
}

// Platform identifies the target operating system for the unit backend.
type Platform string

// Supported platforms.
const (
	PlatformLinux Platform = "linux"
	PlatformMacOS Platform = "macos"
)

// AllPlatforms returns every supported Platform in a stable order.
func AllPlatforms() []Platform {
	return []Platform{PlatformLinux, PlatformMacOS}
}

// Valid reports whether p is a supported Platform.
func (p Platform) Valid() bool {
	return slices.Contains(AllPlatforms(), p)
}

// String returns the canonical platform name.
func (p Platform) String() string { return string(p) }

// DisplayServer identifies the active graphical display server on Linux.
type DisplayServer string

// Known display server values.
const (
	DisplayServerWayland  DisplayServer = "wayland"
	DisplayServerX11      DisplayServer = "x11"
	DisplayServerHeadless DisplayServer = "headless"
	DisplayServerUnknown  DisplayServer = "unknown"
)

// AllDisplayServers returns every valid DisplayServer in a stable order.
func AllDisplayServers() []DisplayServer {
	return []DisplayServer{
		DisplayServerWayland,
		DisplayServerX11,
		DisplayServerHeadless,
		DisplayServerUnknown,
	}
}

// Valid reports whether d is a known DisplayServer.
func (d DisplayServer) Valid() bool {
	return slices.Contains(AllDisplayServers(), d)
}

// String returns the canonical display server name.
func (d DisplayServer) String() string { return string(d) }

// Defaults holds the best-practice defaults loaded from registry/presets.toml.
type Defaults struct {
	Mode                 Mode
	HeadlessMode         Mode
	PrivacyWork          bool
	PrivacyPersonal      bool
	ScreenBlanking       bool
	ScreenBlankingEffect bool
	LockOnDisconnect     bool
	Activate             ActivationMode
}

// SourceEntry is one curated authoritative reference from registry/sources.toml.
type SourceEntry struct {
	ID           string   `toml:"id" json:"id"`
	Unit         string   `toml:"unit" json:"unit"`
	Topic        string   `toml:"topic" json:"topic,omitempty"`
	Settings     []string `toml:"settings" json:"settings"`
	URL          string   `toml:"url" json:"url"`
	Purpose      string   `toml:"purpose" json:"purpose"`
	LastVerified string   `toml:"last_verified" json:"last_verified"`
}

// ConfigPaths names the canonical host paths managed or inspected by a
// platform backend.
type ConfigPaths struct {
	ServerCfg    string
	NodeCfg      string
	PAMFile      string
	NXServerBin  string
	SnapshotFile string
}

// FileInfo holds the content, POSIX metadata (including special mode bits) and
// modification time of a single inspected file.
type FileInfo struct {
	Exists  bool
	Data    []byte
	Mode    fs.FileMode
	Owner   contract.Owner
	ModTime time.Time
}

// Settings holds the resolved remote-desktop configuration for one plan.
type Settings struct {
	Platform             Platform             `json:"platform"`
	Profile              string               `json:"profile"`
	Headless             bool                 `json:"headless"`
	DisplayServer        DisplayServer        `json:"display_server"`
	Mode                 Mode                 `json:"mode"`
	ModeFromDefault      bool                 `json:"mode_from_default"`
	ModeReason           string               `json:"mode_reason"`
	Privacy              bool                 `json:"privacy"`
	PrivacyFromDefault   bool                 `json:"privacy_from_default"`
	PrivacyReason        string               `json:"privacy_reason"`
	ScreenBlanking       bool                 `json:"screen_blanking"`
	ScreenBlankingEffect bool                 `json:"screen_blanking_effect"`
	LockOnDisconnect     bool                 `json:"lock_on_disconnect"`
	Activate             ActivationMode       `json:"activate"`
	ActivateFromDefault  bool                 `json:"activate_from_default"`
	NoMachineManaged     bool                 `json:"nomachine_managed"`
	NonDefaults          []contract.ConfigKey `json:"non_defaults"`
}

// ScreenSharingState reports read-only macOS Screen Sharing observations.
// Observed must be true before ScreenSharingEnabled or RemoteManagementEnabled
// is treated as known; an unobserved state fails verification closed.
type ScreenSharingState struct {
	Observed                   bool     `json:"observed"`
	ScreenSharingEnabled       bool     `json:"screen_sharing_enabled"`
	RemoteManagementEnabled    bool     `json:"remote_management_enabled"`
	CurtainModeAvailable       bool     `json:"curtain_mode_available"`
	CurtainModeActive          bool     `json:"curtain_mode_active"`
	LockOnDisconnectConfigured bool     `json:"lock_on_disconnect_configured"`
	AppleSilicon               bool     `json:"apple_silicon"`
	MacOSMajorVersion          int      `json:"macos_major_version"`
	NoMachineInstalled         bool     `json:"nomachine_installed"`
	Gaps                       []string `json:"gaps,omitempty"`
}

// SessionHealth reports live session observations used for verification and
// end-to-end journey tests.
type SessionHealth struct {
	Observed                    bool      `json:"observed"`
	KeyringObserved             bool      `json:"keyring_observed,omitempty"`
	AudioObserved               bool      `json:"audio_observed,omitempty"`
	ServerRestarted             bool      `json:"server_restarted"`
	ServerStartTime             time.Time `json:"server_start_time,omitempty"`
	ServerStartTimeObserved     bool      `json:"server_start_time_observed,omitempty"`
	SharedConsoleSession        bool      `json:"shared_console_session"`
	DesktopSessions             int       `json:"desktop_sessions"`
	AudioStacks                 int       `json:"audio_stacks"`
	KeyringDaemons              int       `json:"keyring_daemons"`
	KeyringUnlocked             bool      `json:"keyring_unlocked"`
	ScreenBlanked               bool      `json:"screen_blanked"`
	ScreenLockedAfterDisconnect bool      `json:"screen_locked_after_disconnect"`
}

// PlanDetail pairs a contract.Plan with resolved settings, warnings, platform
// gaps, unlock guidance, activation hand-off, reference sources and plain-text
// plan output.
type PlanDetail struct {
	Plan               contract.Plan      `json:"plan"`
	Settings           Settings           `json:"settings"`
	ScreenSharing      ScreenSharingState `json:"screen_sharing"`
	Warnings           []string           `json:"warnings"`
	Gaps               []string           `json:"gaps"`
	UnlockPath         string             `json:"unlock_path,omitempty"`
	ActivationHandover string             `json:"activation_handover,omitempty"`
	Sources            []SourceEntry      `json:"sources"`
	Text               string             `json:"text"`
}

// DetailedCheck tags a contract.CheckResult with its verification category so
// callers can separate file checks, activation, observed live behaviour and
// unavailable checks.
type DetailedCheck struct {
	Category CheckCategory        `json:"category"`
	Result   contract.CheckResult `json:"result"`
}

// VerifyReport holds the full contract.Result together with structured
// category breakdowns.
type VerifyReport struct {
	Result            contract.Result `json:"result"`
	Checks            []DetailedCheck `json:"checks"`
	FilesOK           bool            `json:"files_ok"`
	Activated         bool            `json:"activated"`
	ActivationPending bool            `json:"activation_pending,omitempty"`
	LiveObserved      bool            `json:"live_observed"`
}

// FileSnapshot captures the exact pre-apply state (content, mode and owner)
// and post-apply state (digest, mode and owner) of one target file so Revert
// can detect intervening operator content or metadata edits and restore earlier
// configuration files byte-for-byte with their original metadata.
type FileSnapshot struct {
	Path           string          `json:"path"`
	Exists         bool            `json:"exists"`
	Mode           fs.FileMode     `json:"mode,omitempty"`
	Owner          contract.Owner  `json:"owner"`
	HasAppliedMeta bool            `json:"has_applied_meta,omitempty"`
	AppliedMode    fs.FileMode     `json:"applied_mode,omitempty"`
	AppliedOwner   contract.Owner  `json:"applied_owner"`
	Data           []byte          `json:"data,omitempty"`
	BeforeDigest   contract.Digest `json:"before_digest,omitempty"`
	AfterDigest    contract.Digest `json:"after_digest"`
}

// RevertSnapshot is the on-disk record written before configuration files are
// modified so standalone Revert and interrupted-revert resume can verify the
// receipt digest, protect intervening edits and restore every earlier file
// with its original metadata.
type RevertSnapshot struct {
	Version    int             `json:"version"`
	PlanDigest contract.Digest `json:"plan_digest"`
	Activation ActivationMode  `json:"activation"`
	Files      []FileSnapshot  `json:"files"`
}

// RenderedFile is one target file produced by a backend for Plan and Apply.
type RenderedFile struct {
	Path  string
	Data  []byte
	Mode  fs.FileMode
	Owner contract.Owner
	Risk  contract.Risk
}
