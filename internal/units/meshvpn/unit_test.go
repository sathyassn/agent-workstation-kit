package meshvpn

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

type darwinMachine struct {
	launchctl *platformtest.Launchctl
	status    platform.ExecResult
}

func (m *darwinMachine) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if filepath.Base(spec.Argv[0]) == "tailscale" {
		return m.status, nil
	}
	return m.launchctl.Run(ctx, spec)
}

func writeExecutable(t *testing.T, root, path string, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil { //nolint:gosec // test binary mode under the test root
		t.Fatal(err)
	}
}

// TestDarwinWithoutServiceChecksDaemon checks that on a Mac with the plist missing,
// wskit names the sudo install-system-daemon command only when the daemon binary
// exists and only administrators can change it. Every case sets CheckTool to a
// stand-in rooted in its own temporary folder, so RunTool never touches the real host.
func TestDarwinWithoutServiceChecksDaemon(t *testing.T) {
	t.Parallel()
	const (
		installCmd = "sudo " + darwinDaemon + " install-system-daemon"
		untrusted  = darwinDaemon + " is missing, or an account that is no administrator can change it. " +
			"It would run as administrator, so wskit does not turn it on"
	)
	for name, tc := range map[string]struct {
		daemonMode   os.FileMode // 0: daemon is missing
		refuseDaemon bool
		wantCmd      bool
	}{
		"plist missing and daemon trusted": {
			daemonMode: 0o755,
			wantCmd:    true,
		},
		"plist missing and daemon changeable": {
			daemonMode: 0o775,
			wantCmd:    false,
		},
		"plist missing and daemon missing": {
			daemonMode: 0,
			wantCmd:    false,
		},
		"plist missing and CheckTool refuses daemon": {
			daemonMode:   0o755,
			refuseDaemon: true,
			wantCmd:      false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			writeExecutable(t, root, "/bin/launchctl", 0o755)
			writeExecutable(t, root, darwinProgram, 0o755)
			if tc.daemonMode != 0 {
				writeExecutable(t, root, darwinDaemon, tc.daemonMode)
			}
			checkHost := platform.HostReader{Root: root, Owner: func(string) int { return 0 }}
			checked := map[string]bool{}
			checkTool := func(path string) error {
				checked[path] = true
				if tc.refuseDaemon && path == darwinDaemon {
					return platform.ErrUntrustedBinary
				}
				return checkHost.CheckTrustedBinary(path)
			}
			m := &darwinMachine{
				launchctl: platformtest.NewLaunchctl(nil),
				status:    platform.ExecResult{ExitCode: 1, Stderr: "no service"},
			}
			u, err := New(Options{
				Dir: "/var/lib/agent-workstation-kit/parts/mesh-vpn",
				Reader: Reader{
					OS: platform.Darwin,
					Host: platform.HostReader{
						Root:      root,
						Runner:    m,
						Owner:     func(string) int { return 0 },
						CheckTool: checkTool,
					},
					Interfaces: func() ([]Interface, error) { return nil, nil },
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := u.Plan(t.Context(), contract.Inputs{})
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			for _, want := range []string{"/bin/launchctl", darwinProgram, darwinDaemon} {
				if !checked[want] {
					t.Errorf("CheckTool was not called for %s (checked=%v)", want, checked)
				}
			}
			if len(plan.BlockedBy) != 1 {
				t.Fatalf("BlockedBy = %q, want 1 message", plan.BlockedBy)
			}
			got := plan.BlockedBy[0]
			if tc.wantCmd {
				if !strings.Contains(got, installCmd) {
					t.Errorf("BlockedBy[0] = %q, want %q", got, installCmd)
				}
				return
			}
			if got != untrusted {
				t.Errorf("BlockedBy[0] = %q, want %q", got, untrusted)
			}
			if strings.Contains(got, "sudo ") || strings.Contains(got, "install-system-daemon") {
				t.Errorf("BlockedBy[0] names a sudo install command: %q", got)
			}
		})
	}
}

// TestDarwinWithoutServiceNilCheckToolUsesHostCheckTrustedBinary proves that when
// Host.CheckTool is nil, withoutService falls back to Host.CheckTrustedBinary against
// Host.Root using only files of the test's own.
func TestDarwinWithoutServiceNilCheckToolUsesHostCheckTrustedBinary(t *testing.T) {
	t.Parallel()
	const (
		installCmd = "sudo " + darwinDaemon + " install-system-daemon"
		untrusted  = darwinDaemon + " is missing, or an account that is no administrator can change it. " +
			"It would run as administrator, so wskit does not turn it on"
	)
	for name, tc := range map[string]struct {
		daemonMode os.FileMode
		wantCmd    bool
	}{
		"daemon trusted":    {daemonMode: 0o755, wantCmd: true},
		"daemon changeable": {daemonMode: 0o775, wantCmd: false},
		"daemon missing":    {daemonMode: 0, wantCmd: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if tc.daemonMode != 0 {
				writeExecutable(t, root, darwinDaemon, tc.daemonMode)
			}
			p := part{
				reader: Reader{
					OS:   platform.Darwin,
					Host: platform.HostReader{Root: root, Owner: func(string) int { return 0 }},
				},
				name: darwinService,
			}
			got := p.withoutService()
			if tc.wantCmd {
				if !strings.Contains(got, installCmd) {
					t.Errorf("withoutService() = %q, want %q", got, installCmd)
				}
				return
			}
			if got != untrusted {
				t.Errorf("withoutService() = %q, want %q", got, untrusted)
			}
			if strings.Contains(got, "sudo ") || strings.Contains(got, "install-system-daemon") {
				t.Errorf("withoutService() names a sudo install command: %q", got)
			}
		})
	}
}
