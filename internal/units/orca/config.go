// Package orca installs the Orca desktop app for one account on a Mac,
// starts it when that account signs in, and checks whether Orca's terminals
// run through agent-work-shell. It needs no administrator rights.
//
// It never reads, changes or copies Orca's own data folder, its sign-in
// state or a pairing link. A setting that lives only there is a step for a
// person, printed with the exact words.
package orca

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
)

// Errors returned by the orca unit. They are never reassigned.
var (
	ErrConfig = errors.New("invalid orca configuration")
	ErrDrift  = errors.New("the files of the orca unit changed")
	ErrTx     = errors.New("the orca unit requires file transactions")
	// ErrDownload reports a download that is not the file the profile names.
	ErrDownload = errors.New("the Orca download was refused")
	// ErrNotPrepared reports an apply without a checked download.
	ErrNotPrepared = errors.New("no checked Orca download is ready")
	// ErrRunning reports a removal while Orca runs.
	ErrRunning = errors.New("orca is running")
)

// Configuration keys this unit reads.
const (
	// ConfigVersion is the exact Orca version, such as "1.2.3".
	ConfigVersion contract.ConfigKey = "orca.version"
	// ConfigSHA256 is the SHA-256 of the maker's .zip file for this Mac's
	// processor type.
	ConfigSHA256 contract.ConfigKey = "orca.sha256"
	// ConfigStartAtLogin is whether Orca starts when the account signs in.
	ConfigStartAtLogin contract.ConfigKey = "orca.start_at_login"
)

const (
	// BundleID is the app's name for macOS, as in the maker's public build
	// file (registry/sources.toml, orca-build-file).
	BundleID = "com.stablyai.orca"
	// TeamID is the team the maker signs Orca with, from the same file.
	TeamID = "6CX3WHS9HZ"

	appName        = "Orca.app"
	appExecutable  = "Contents/MacOS/Orca"
	releaseAddress = "https://github.com/stablyai/orca/releases/download/v"
	// ReleasePage shows a version's files, each with its SHA-256.
	ReleasePage = "https://github.com/stablyai/orca/releases/tag/v"

	startLabel   = "wskit.orca"
	plistExt     = ".plist"
	startComment = "Written by wskit orca; revert removes it. Do not edit."

	// maxArchiveBytes bounds the download. Orca 1.4.321 has about 340 MB.
	maxArchiveBytes = 2 << 30

	darwinOS     = "darwin"
	archARM      = "arm64"
	archIntel    = "amd64"
	systemFolder = "/Applications"
)

var (
	validVersion = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,5}\.[0-9]{1,5}$`)
	validSHA256  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// CheckPin reports whether version and sha256 name one release file: both
// set and well formed, or both empty. Without them the unit installs nothing.
func CheckPin(version, sha256 string) error {
	switch {
	case version == "" && sha256 == "":
		return nil
	case !validVersion.MatchString(version):
		return fmt.Errorf("%w: %s must be an exact version such as 1.2.3", ErrConfig, ConfigVersion)
	case !validSHA256.MatchString(sha256):
		return fmt.Errorf("%w: %s must be the 64 lowercase hex characters of the .zip file's SHA-256, from %s%s", ErrConfig, ConfigSHA256, ReleasePage, version)
	}
	return nil
}

// Tools are the macOS tools the unit needs. Tests replace them, so no test
// downloads or starts anything.
type Tools interface {
	Download(ctx context.Context, url, dest string, maxBytes int64) error
	Unpack(ctx context.Context, archive, dir string) error
	CheckApp(ctx context.Context, app, bundleID, teamID string) error
	AppVersion(ctx context.Context, app string) (string, error)
	SessionProcesses(ctx context.Context) ([]darwin.SessionProcess, error)
}

// Options specifies one account's Orca. An empty OS or Arch uses the running
// system; the fields after Arguments replace host access in tests.
type Options struct {
	Home string
	// StateDir is the kit's private state folder of this account.
	StateDir string
	OS       string
	Arch     string
	Topology contract.Topology
	Version  string
	SHA256   string
	// StartAtLogin nil follows the topology: on for a separate agent
	// account, off where a person works in the same account.
	StartAtLogin *bool
	// Arguments are what the person gave the command besides the verb, such
	// as " --config FILE". The printed steps repeat them.
	Arguments string

	UID *int
	// SystemFolder is the applications folder all accounts share.
	SystemFolder string
	Tools        Tools
}

// Unit implements the Orca installation for one account.
type Unit struct {
	home          string
	stateDir      string
	arch          string
	topology      contract.Topology
	version       string
	sha256        string
	start         bool
	startExplicit bool
	arguments     string
	uid           int
	systemFolder  string
	tools         Tools
}

var _ contract.Unit = (*Unit)(nil)

// New validates the request without reading or changing the account's files.
func New(o Options) (*Unit, error) {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Arch == "" {
		o.Arch = runtime.GOARCH
	}
	if o.OS != darwinOS {
		return nil, fmt.Errorf("%w: this unit sets up Orca on a Mac only", platform.ErrUnsupported)
	}
	if o.Arch != archARM && o.Arch != archIntel {
		return nil, fmt.Errorf("%w: Orca has no Mac download for processor type %q", platform.ErrUnsupported, o.Arch)
	}
	for _, dir := range []string{o.Home, o.StateDir} {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
			return nil, fmt.Errorf("%w: the home and state folders must be clean absolute paths", ErrConfig)
		}
	}
	if !o.Topology.Valid() {
		return nil, fmt.Errorf("%w: the account topology must be separate or single", ErrConfig)
	}
	if err := CheckPin(o.Version, o.SHA256); err != nil {
		return nil, err
	}
	u := &Unit{
		home: o.Home, stateDir: o.StateDir, arch: o.Arch, topology: o.Topology,
		version: o.Version, sha256: o.SHA256,
		start: o.Topology == contract.TopologySeparate, arguments: o.Arguments,
		uid: os.Getuid(), systemFolder: systemFolder, tools: o.Tools,
	}
	if o.StartAtLogin != nil {
		u.start, u.startExplicit = *o.StartAtLogin, true
	}
	if o.UID != nil {
		u.uid = *o.UID
	}
	if o.SystemFolder != "" {
		u.systemFolder = o.SystemFolder
	}
	if u.tools == nil {
		u.tools = darwin.AppTools{Runner: platform.OSCommandRunner{}}
	}
	return u, nil
}

// StartAtLogin reports whether this unit is configured to start Orca at sign-in.
func (u *Unit) StartAtLogin() bool { return u.start }

func (u *Unit) userFolder() string  { return filepath.Join(u.home, "Applications") }
func (u *Unit) userApp() string     { return filepath.Join(u.userFolder(), appName) }
func (u *Unit) startEntry() string  { return filepath.Join(u.startEntries(), startLabel+plistExt) }
func (u *Unit) unitState() string   { return filepath.Join(u.stateDir, "orca") }
func (u *Unit) recordPath() string  { return filepath.Join(u.unitState(), "installed.json") }
func (u *Unit) stage() string       { return filepath.Join(u.unitState(), "download") }
func (u *Unit) archive() string     { return filepath.Join(u.stage(), "orca.zip") }
func (u *Unit) unpacked() string    { return filepath.Join(u.stage(), "unpacked") }
func (u *Unit) ticketPath() string  { return filepath.Join(u.stage(), "checked.json") }
func (u *Unit) removedPath() string { return filepath.Join(u.unitState(), "removed") }
func (u *Unit) startEntries() string {
	return filepath.Join(u.home, "Library", "LaunchAgents")
}

// ShellWrapper is the path a person enters as Orca's terminal shell.
func (u *Unit) ShellWrapper() string {
	return filepath.Join(u.home, ".local", "bin", agentplacement.WrapperName)
}

// DownloadAddress is the maker's file for the named version, or empty when
// the profile names none.
func (u *Unit) DownloadAddress() string {
	if u.version == "" {
		return ""
	}
	return releaseAddress + u.version + "/" + u.fileName(u.version)
}

func (u *Unit) fileName(version string) string {
	ending := "-mac.zip"
	if u.arch == archARM {
		ending = "-arm64-mac.zip"
	}
	return "Orca-" + version + ending
}
