package runtimes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	miseName      = "mise"
	osMacOS       = "macos"
	installerFile = "scripts/install-mise.py"
	misePinFile   = "config/mise-bootstrap.toml"
	systemPython  = "/usr/bin/python3"
	// miseTimeout is for the download of mise, which has about 100 MB.
	miseTimeout = 15 * time.Minute
)

// MiseSource says where an account gets mise from. The zero value is this machine.
// The fields are for tests.
type MiseSource struct {
	// OS is "linux" or "macos".
	OS string
	// Python starts the installer of the kit.
	Python string
	// Look finds a command in PATH.
	Look func(string) (string, error)
	// Homebrew are the folders in which Homebrew puts its commands.
	Homebrew []string
}

// WithMiseSource replaces the places that mise comes from.
func WithMiseSource(s MiseSource) OSHostOption { return func(h *OSHost) { h.mise = s } }

func (h *OSHost) miseOS() string { return cmp.Or(h.mise.OS, h.osName) }

// systemMise finds a mise outside the home folder, or "". On a Mac it also looks where
// Homebrew puts its commands, because a new account does not have that in its PATH.
func (h *OSHost) systemMise() string {
	look := h.mise.Look
	if look == nil {
		look = exec.LookPath
	}
	if found, err := look(miseName); err == nil {
		return found
	}
	folders := h.mise.Homebrew
	if folders == nil {
		folders = []string{"/opt/homebrew/bin", "/usr/local/bin"}
	}
	if h.miseOS() != osMacOS {
		return ""
	}
	for _, folder := range folders {
		path := filepath.Join(folder, miseName)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return ""
}

// MiseInstall is how an account without mise gets it.
type MiseInstall struct {
	// Version is what the kit installs. It is empty when Blocked is not.
	Version string
	// Blocked says why the kit cannot install it, and what a person does.
	Blocked string
}

// PlanMise says how this account gets mise. It lets the installer of the kit show
// what it would do, because that also finds what stands in its way. Nothing changes.
func (h *OSHost) PlanMise(ctx context.Context) (MiseInstall, error) {
	if h.miseOS() == osMacOS {
		return MiseInstall{Blocked: "mise is not installed. The account that owns Homebrew installs it with `wskit packages-user apply`"}, nil
	}
	script, remove, err := unpackInstaller()
	if err != nil {
		return MiseInstall{}, err
	}
	defer remove()
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	python := cmp.Or(h.mise.Python, systemPython)
	cmd := exec.CommandContext(ctx, python, installerArgs(script)...) //nolint:gosec // the Python of the system and the script of the kit
	cmd.Dir, cmd.Env = "/", []string{envKeyHome + "=" + h.homeDir, envKeyPath + "=" + os.Getenv(envKeyPath)}
	stderr := &cappedBuffer{limit: maxProbeStderr}
	cmd.Stderr = stderr
	err = cmd.Run()
	var refused *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return MiseInstall{}, fmt.Errorf("ask the installer of mise: %w", ctx.Err())
	case errors.As(err, &refused):
		lines := strings.Split(strings.TrimSpace(stderr.buf.String()), "\n")
		return MiseInstall{Blocked: "mise is not installed, and the installer of the kit stopped: " + strings.TrimPrefix(lines[len(lines)-1], "ERROR mise: ")}, nil
	case errors.Is(err, fs.ErrNotExist):
		return MiseInstall{Blocked: "mise is not installed, and the installer of the kit needs " + python + ". An administrator installs it with `sudo apt-get install python3`"}, nil
	case err != nil:
		return MiseInstall{}, fmt.Errorf("ask the installer of mise: %w", err)
	}
	var pin struct {
		Version string `toml:"version"`
	}
	data, err := fs.ReadFile(wskit.MiseInstallerFS(), misePinFile)
	if err == nil {
		err = toml.Unmarshal(data, &pin)
	}
	if err != nil {
		return MiseInstall{}, fmt.Errorf("read the version of mise: %w", err)
	}
	return MiseInstall{Version: pin.Version}, nil
}

// InstallMise runs the installer of the kit. It compares the download with the
// SHA-256 of the kit before it starts it, and never replaces a mise that is there.
func (h *OSHost) InstallMise(ctx context.Context, tx contract.Tx) error {
	script, remove, err := unpackInstaller()
	if err != nil {
		return err
	}
	defer remove()
	res, err := tx.Run(ctx, contract.Command{
		Argv:    append(append([]string{cmp.Or(h.mise.Python, systemPython)}, installerArgs(script)...), "--apply"),
		EnvKeys: []string{envKeyHome, envKeyPath}, Dir: "/", Timeout: miseTimeout, PackageTransaction: true,
	})
	if err != nil {
		return fmt.Errorf("install mise: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: the installer of mise ended with status %d. To see why, run `python3 scripts/install-mise.py --baseline --apply` in the folder of the kit", ErrInstallFailed, res.ExitCode)
	}
	return nil
}

func installerArgs(script string) []string { return []string{"-I", script, "--baseline"} }

// unpackInstaller writes the installer and its list of versions into a private
// folder, side by side as in the kit.
func unpackInstaller() (script string, remove func(), err error) {
	fail := func(err error) (string, func(), error) {
		return "", nil, fmt.Errorf("unpack the installer of mise: %w", err)
	}
	dir, err := os.MkdirTemp("", "wskit-mise-")
	if err != nil {
		return fail(err)
	}
	remove = func() { _ = os.RemoveAll(dir) } // a leftover in the temporary folder harms nobody
	for _, name := range []string{installerFile, misePinFile} {
		data, err := fs.ReadFile(wskit.MiseInstallerFS(), name)
		path := filepath.Join(dir, name)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(path), dirPerm)
		}
		if err == nil {
			err = os.WriteFile(path, data, filePerm)
		}
		if err != nil {
			remove()
			return fail(err)
		}
	}
	return filepath.Join(dir, installerFile), remove, nil
}
