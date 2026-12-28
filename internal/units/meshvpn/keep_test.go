package meshvpn

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// machine is an Ubuntu with Tailscale. status is how `tailscale status` ends.
type machine struct {
	systemctl *platformtest.Systemctl
	status    platform.ExecResult
}

func (m *machine) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if filepath.Base(spec.Argv[0]) == "tailscale" {
		return m.status, nil
	}
	return m.systemctl.Run(ctx, spec)
}

// tailscale returns the connection of a made-up Ubuntu on which the service runs or not,
// and the program answers with status.
func tailscale(t *testing.T, runs bool, status platform.ExecResult) *connection {
	t.Helper()
	r, _ := ubuntu(t, runs, status, linuxProgram)
	name, services, err := r.service()
	if err != nil {
		t.Fatal(err)
	}
	return &connection{Services: services, running: platform.ServiceRunningKey(name), look: r.Look}
}

// ubuntu is a made-up Ubuntu with these files, on which the service of Tailscale runs or
// not, and the program answers with status.
func ubuntu(t *testing.T, runs bool, status platform.ExecResult, files ...string) (Reader, *platformtest.Systemctl) {
	t.Helper()
	unit := platformtest.Unit{File: "disabled"}
	if runs {
		unit.Active = "active"
	}
	return ubuntuWith(t, &unit, status, files...)
}

// ubuntuWith is ubuntu with a unit of Tailscale in this state, or none that systemd knows.
func ubuntuWith(t *testing.T, unit *platformtest.Unit, status platform.ExecResult, files ...string) (Reader, *platformtest.Systemctl) {
	t.Helper()
	root := t.TempDir()
	for _, file := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, file)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	units := map[string]platformtest.Unit{}
	if unit != nil {
		units[linuxService] = *unit
	}
	m := &machine{systemctl: platformtest.NewSystemctl(units), status: status}
	return Reader{
		Host: platform.HostReader{Root: root, Runner: m, CheckTool: func(string) error { return nil }}, OS: platform.Linux,
		Interfaces: func() ([]Interface, error) { return nil, nil },
	}, m.systemctl
}

// TestLookUnknownIsNeverStopped: the status command fails, is killed or is gone while the
// service can still carry the network. Look then says that it cannot tell, for the
// preview, the apply, verify, the undo and the way back alike. Only the service manager
// says stopped.
func TestLookUnknownIsNeverStopped(t *testing.T) {
	t.Parallel()
	failed := platform.ExecResult{ExitCode: 1}
	program := []string{linuxProgram}
	for name, tc := range map[string]struct {
		unit   *platformtest.Unit // nil: systemd knows none
		status platform.ExecResult
		files  []string
		want   State // empty: cannot tell
	}{
		"killed while it runs":         {unit: &platformtest.Unit{File: "disabled", Active: "active"}, status: platform.ExecResult{ExitCode: 137}, files: program},
		"fails while it runs":          {unit: &platformtest.Unit{File: "disabled", Active: "active"}, status: failed, files: program},
		"no answer, service inactive":  {unit: &platformtest.Unit{File: "disabled"}, status: failed, files: program, want: ServiceStopped},
		"no answer, service failed":    {unit: &platformtest.Unit{File: "enabled", Active: "failed"}, status: failed, files: program, want: ServiceStopped},
		"no answer, service starting":  {unit: &platformtest.Unit{File: "enabled", Active: "activating", Sub: "auto-restart"}, status: failed, files: program},
		"no answer, service stopping":  {unit: &platformtest.Unit{File: "enabled", Active: "deactivating"}, status: failed, files: program},
		"no answer, service reloading": {unit: &platformtest.Unit{File: "enabled", Active: "reloading"}, status: failed, files: program},
		"command gone, daemon there":   {unit: &platformtest.Unit{File: "disabled", Active: "active"}, files: []string{linuxDaemon}},
		"command gone, unit known":     {unit: &platformtest.Unit{File: "disabled"}},
		"command gone, unit elsewhere": {unit: &platformtest.Unit{File: "linked"}},
		"nothing of it":                {want: NotInstalled},
	} {
		r, _ := ubuntuWith(t, tc.unit, tc.status, tc.files...)
		n, err := r.Look(t.Context())
		switch {
		case tc.want == "" && (!errors.Is(err, ErrCannotAsk) || n.State != ""):
			t.Errorf("%s: Look = %+v, %v, want that it cannot tell", name, n, err)
		case tc.want != "" && (err != nil || n.State != tc.want):
			t.Errorf("%s: Look = %+v, %v, want %s", name, n, err, tc.want)
		}
		if c := Connected(t.Context(), r); tc.want != NotInstalled && c.OK {
			t.Errorf("%s: the check passes: %+v", name, c)
		}
	}
}

// TestUndoAsksWhenCommandIsGone: the undo of the part and the way back of a cut-off apply
// do not stop a service whose command is gone.
func TestUndoAsksWhenCommandIsGone(t *testing.T) {
	t.Parallel()
	r, _ := ubuntu(t, true, platform.ExecResult{}, linuxDaemon)
	name, services, err := r.service()
	if err != nil {
		t.Fatal(err)
	}
	c := &connection{Services: services, running: platform.ServiceRunningKey(name), look: r.Look}
	if _, first, err := c.CanGo(t.Context(), c.running, nil); err != nil || first == "" {
		t.Errorf("CanGo = %q, %v, want a step for the person first", first, err)
	}
	if kept, err := c.Keeps(t.Context(), c.running, nil); err != nil || kept.Stays == "" {
		t.Errorf("Keeps = %+v, %v, want it kept", kept, err)
	}
}

// TestCanGoAsksWhenStatusProbeKilled: a status command that is killed or fails while the
// service runs says nothing about who is connected, so the undo asks the person first.
func TestCanGoAsksWhenStatusProbeKilled(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]platform.ExecResult{
		"killed": {ExitCode: 137},
		"failed": {ExitCode: 1, Stderr: "made-up failure"},
	} {
		c := tailscale(t, true, status)
		stays, first, err := c.CanGo(t.Context(), c.running, nil)
		if err != nil || stays != "" || first == "" {
			t.Errorf("%s: CanGo = %q, %q, %v, want a step for the person first", name, stays, first, err)
		}
	}
	// The service manager says that it is stopped: nothing to ask.
	c := tailscale(t, false, platform.ExecResult{ExitCode: 1})
	if stays, first, err := c.CanGo(t.Context(), c.running, nil); err != nil || stays != "" || first != "" {
		t.Errorf("stopped: CanGo = %q, %q, %v, want nothing", stays, first, err)
	}
}

// TestKeepsTailscaleWhenUp: the way back of an interrupted apply leaves a service that
// carries the network, or of which nobody can tell, running and names it.
func TestKeepsTailscaleWhenUp(t *testing.T) {
	t.Parallel()
	up := platform.ExecResult{Stdout: `{"BackendState":"Running","TUN":true,"TailscaleIPs":["2001:db8::7"]}`}
	for name, tc := range map[string]struct {
		status platform.ExecResult
		keeps  bool
	}{
		"up":          {status: up, keeps: true},
		"cannot tell": {status: platform.ExecResult{ExitCode: 137}, keeps: true},
		"signed out":  {status: platform.ExecResult{Stdout: `{"BackendState":"NeedsLogin"}`}},
		"turned off":  {status: platform.ExecResult{Stdout: `{"BackendState":"Stopped"}`}},
	} {
		c := tailscale(t, true, tc.status)
		if name == "up" {
			c.look = func(context.Context) (Network, error) { return Network{State: Up, Interface: "tailscale0"}, nil }
		}
		kept, err := c.Keeps(t.Context(), c.running, nil)
		if err != nil || (kept.Stays != "") != tc.keeps || (kept.Instead != "") != tc.keeps {
			t.Errorf("%s: Keeps = %+v, %v, want it kept: %t", name, kept, err, tc.keeps)
		}
	}
	c := tailscale(t, true, up)
	if kept, err := c.Keeps(t.Context(), platform.ServiceBootKey(linuxService), nil); err != nil || kept.Stays != "" {
		t.Errorf("boot: Keeps = %+v, %v, want nothing kept", kept, err)
	}
}
