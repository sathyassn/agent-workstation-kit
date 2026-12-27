package baseline_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

func TestHostCollectorFindsAnEarlierSetup(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		os    string
		files []string
		want  []string
	}{
		"new Ubuntu": {platform.Linux, []string{"/etc/sudoers.d/README", "/etc/ssh/sshd_config.d/50-cloud.conf"}, nil},
		"new Mac":    {platform.Darwin, []string{"/Library/LaunchDaemons/com.example.on.plist"}, nil},
		// The staged program and the folders of the baseline come first.
		"prepared Ubuntu": {platform.Linux, []string{
			"/opt/agent-workstation-kit/bin/wskit", "/var/lib/agent-workstation-kit/state/journal",
			"/var/backups/agent-workstation-kit/keep", "/run/agent-workstation-kit/privileged-setup.lock",
		}, nil},
		"prepared Mac": {platform.Darwin, []string{
			"/opt/agent-workstation-kit/bin/wskit",
			"/Library/Application Support/agent-workstation-kit/state/journal",
		}, nil},
		"earlier Ubuntu": {platform.Linux, []string{
			"/usr/local/bin/agentctl", "/etc/sudoers.d/agent-workstation", "/etc/sudoers.d/admin",
			"/var/lib/agent-workstation-kit/resource-policy/receipt.tsv",
		}, []string{
			"/usr/local/bin/agentctl", "/var/lib/agent-workstation-kit/resource-policy", "/etc/sudoers.d/agent-workstation",
		}},
		"earlier Mac": {platform.Darwin, []string{
			"/Library/Application Support/Agent Workstation Kit/identity.toml",
			"/private/etc/ssh/sshd_config.d/90-agent-workstation.conf",
		}, []string{
			"/Library/Application Support/Agent Workstation Kit", "/private/etc/ssh/sshd_config.d/90-agent-workstation.conf",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, path := range tc.files {
				full := filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c, err := baseline.NewHostCollector(tc.os, platform.HostReader{Root: root})
			if err != nil {
				t.Fatal(err)
			}
			managed, found, err := c.AlreadyManaged(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if managed != (len(tc.want) > 0) || !slices.Equal(found, tc.want) {
				t.Errorf("AlreadyManaged = %t %v, want %v", managed, found, tc.want)
			}
		})
	}
}

func TestHostCollectorRefusesAnotherSystem(t *testing.T) {
	t.Parallel()
	if _, err := baseline.NewHostCollector("windows", platform.HostReader{}); !errors.Is(err, baseline.ErrConfig) {
		t.Fatalf("err = %v, want ErrConfig", err)
	}
}
