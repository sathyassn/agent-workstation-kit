// Package orcatest gives tests a made-up Orca: a small file in place of the
// download, a folder in place of the app and a list in place of the
// processes. Nothing is downloaded, started or asked of macOS.
package orcatest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	appFolder  = "Orca.app"
	versionDoc = "version"
)

// Tools stands in for the macOS tools of the orca unit.
type Tools struct {
	// Archive is what Download writes. Its text is the version of the app
	// that Unpack makes from it.
	Archive string
	// DownloadErr, CheckErr and ProcessErr are returned by those tools.
	DownloadErr, CheckErr, ProcessErr error
	Processes                         []darwin.SessionProcess
	// OnProcesses runs when the unit asks for the processes.
	OnProcesses func()
	// Downloads lists the addresses asked for.
	Downloads []string
}

// SHA256 is the digest of the archive.
func (t *Tools) SHA256() string {
	sum := sha256.Sum256([]byte(t.Archive))
	return hex.EncodeToString(sum[:])
}

// Download writes the archive, or half of it when DownloadErr is set.
func (t *Tools) Download(_ context.Context, url, dest string, _ int64) error {
	t.Downloads = append(t.Downloads, url)
	data := t.Archive
	if t.DownloadErr != nil {
		data = data[:len(data)/2]
	}
	if err := os.WriteFile(dest, []byte(data), 0o600); err != nil {
		return fmt.Errorf("write the made-up archive: %w", err)
	}
	return t.DownloadErr
}

// Unpack makes the app whose version is the archive's text.
func (t *Tools) Unpack(_ context.Context, archive, dir string) error {
	data, err := os.ReadFile(archive) //nolint:gosec // a test's own file
	if err != nil {
		return fmt.Errorf("read the made-up archive: %w", err)
	}
	return MakeApp(dir, string(data))
}

// MakeApp puts an app of the given version into dir.
func MakeApp(dir, version string) error {
	app := filepath.Join(dir, appFolder)
	if err := os.MkdirAll(app, 0o700); err != nil {
		return fmt.Errorf("make the made-up app: %w", err)
	}
	if err := os.WriteFile(filepath.Join(app, versionDoc), []byte(version), 0o600); err != nil { //nolint:gosec // a test's own folder
		return fmt.Errorf("write the made-up version: %w", err)
	}
	return nil
}

// CheckApp returns CheckErr.
func (t *Tools) CheckApp(context.Context, string, string, string) error { return t.CheckErr }

// AppVersion reads the version MakeApp wrote.
func (t *Tools) AppVersion(_ context.Context, app string) (string, error) {
	data, err := os.ReadFile(filepath.Join(app, versionDoc)) //nolint:gosec // a test's own file
	if err != nil {
		return "", fmt.Errorf("read the made-up version: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// SessionProcesses returns the made-up processes.
func (t *Tools) SessionProcesses(context.Context) ([]darwin.SessionProcess, error) {
	if t.OnProcesses != nil {
		t.OnProcesses()
	}
	return t.Processes, t.ProcessErr
}
