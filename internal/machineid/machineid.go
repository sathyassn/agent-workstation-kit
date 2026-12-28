// Package machineid tells one machine from another. It returns a checksum, because the
// identity of a machine is nothing for a file that every account can read.
package machineid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	linuxFile = "/etc/machine-id"
	macTool   = "/usr/sbin/ioreg"
	// purpose makes the checksum useless for anybody who compares it with that of
	// another program.
	purpose = "agent-workstation-kit restore point 1\n"
)

var (
	// ErrUnknown says that the machine does not tell its identity.
	ErrUnknown = errors.New("this machine does not say which one it is")

	linuxID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	macID   = regexp.MustCompile(`(?m)^[ |]*"IOPlatformUUID" = "([0-9A-F]{8}(?:-[0-9A-F]{4}){3}-[0-9A-F]{12})"$`)
)

// Read returns the checksum of the machine that r reads. goos is a runtime.GOOS value.
// It stays the same after a restart and an update of the system.
func Read(ctx context.Context, goos string, r platform.HostReader) (contract.Digest, error) {
	id := ""
	switch goos {
	case platform.Linux:
		text, err := r.Text(linuxFile)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrUnknown, err)
		}
		if text = strings.TrimSpace(text); linuxID.MatchString(text) && strings.Trim(text, "0") != "" {
			id = text
		}
	case platform.Darwin:
		text, err := r.Tool(ctx, macTool, "-rd1", "-c", "IOPlatformExpertDevice")
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrUnknown, err)
		}
		if found := macID.FindAllStringSubmatch(text, -1); len(found) == 1 {
			id = found[0][1]
		}
	}
	if id == "" {
		return "", fmt.Errorf("%w (%s)", ErrUnknown, goos)
	}
	sum := sha256.Sum256([]byte(purpose + id))
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}
