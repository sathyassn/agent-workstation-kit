package baseline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// HostCollector reads the state of the real machine. It changes nothing.
type HostCollector struct {
	os     string
	reader platform.HostReader
}

var _ Collector = (*HostCollector)(nil)

// NewHostCollector returns the collector for goos, a runtime.GOOS value.
func NewHostCollector(goos string, reader platform.HostReader) (*HostCollector, error) {
	if goos != platform.Darwin && goos != platform.Linux {
		return nil, fmt.Errorf("%w: no baseline on %q", ErrConfig, goos)
	}
	return &HostCollector{os: goos, reader: reader}, nil
}

// Collect reads the state that the baseline records.
func (c *HostCollector) Collect(ctx context.Context, _ contract.Inputs) (contract.StateView, error) {
	read := linux.ReadHostState
	if c.os == platform.Darwin {
		read = darwin.ReadHostState
	}
	view, err := read(ctx, c.reader)
	if err != nil {
		return contract.StateView{}, fmt.Errorf("read this machine: %w", err)
	}
	return view, nil
}

// kitPaths are files and folders that only an earlier setup leaves. The staged
// program and a staged plan are not among them, because they come before the
// baseline.
func (c *HostCollector) kitPaths() []string {
	paths := []string{
		"/usr/local/bin/agentctl",
		"/usr/local/libexec/agentctl-session",
		"/usr/local/lib/agent-workstation-kit",
	}
	if c.os == platform.Darwin {
		return append(paths,
			"/private/etc/agentctl", "/private/etc/agent-workstation-kit",
			"/private/var/db/agent-workstation-kit",
			"/Library/Application Support/Agent Workstation Kit")
	}
	return append(paths,
		"/etc/agentctl", "/etc/agent-workstation-kit", "/etc/wskit",
		"/var/lib/agent-workstation-kit/resource-policy")
}

// kitFolders hold files of many programs; the names of the kit's files tell
// them apart.
func (c *HostCollector) kitFolders() []string {
	if c.os == platform.Darwin {
		return []string{
			"/private/etc/sudoers.d", "/private/etc/ssh/sshd_config.d",
			"/Library/LaunchDaemons", "/Library/LaunchAgents",
		}
	}
	return []string{
		"/etc/sudoers.d", "/etc/ssh/sshd_config.d", "/etc/sysctl.d", "/etc/profile.d",
		"/etc/polkit-1/rules.d", "/etc/systemd/oomd.conf.d", "/etc/systemd/user",
		"/etc/systemd/user/agent.slice.d", "/etc/systemd/system/user.slice.d",
	}
}

func isKitName(name string) bool {
	for _, part := range []string{"agent-workstation", "agent-fleet", "agentctl", "agent-work.slice", "wskit"} {
		if strings.Contains(name, part) {
			return true
		}
	}
	return false
}

// AlreadyManaged reports whether an earlier setup of the kit changed this
// machine, with the paths that show it.
func (c *HostCollector) AlreadyManaged(ctx context.Context) (bool, []string, error) {
	var found []string
	for _, path := range c.kitPaths() {
		if err := ctx.Err(); err != nil {
			return false, nil, fmt.Errorf("look for an earlier setup: %w", err)
		}
		_, err := os.Lstat(c.reader.Path(path))
		if err == nil {
			found = append(found, path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, nil, fmt.Errorf("look for an earlier setup: %w", err)
		}
	}
	for _, dir := range c.kitFolders() {
		names, err := c.reader.Names(dir)
		if err != nil {
			return false, nil, fmt.Errorf("look for an earlier setup: %w", err)
		}
		for _, name := range names {
			if isKitName(name) {
				found = append(found, filepath.Join(dir, name))
			}
		}
	}
	return len(found) > 0, found, nil
}
