package meshvpn_test

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

// The made-up address, name and link must never come out of the package.
const (
	address = "2001:db8::7"
	private = `"AuthURL":"https://login.example/a/made-up","Self":{"HostName":"made-up-name"},"CurrentTailnet":{"Name":"made-up.example"}`
)

type answers struct {
	res  platform.ExecResult
	err  error
	argv []string
}

func (a *answers) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	a.argv = spec.Argv
	return a.res, a.err
}

func said(state string) string {
	return `{"BackendState":"` + state + `","TUN":true,"TailscaleIPs":["192.0.2.7","` + address + `"],` + private + `}`
}

func put(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, path := range paths {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func interfaces(up bool, addr string) func() ([]meshvpn.Interface, error) {
	return func() ([]meshvpn.Interface, error) {
		return []meshvpn.Interface{
			{Name: "eth0", Up: true, Addresses: []netip.Addr{netip.MustParseAddr("192.0.2.200")}},
			{Name: "mesh7", Up: up, Addresses: []netip.Addr{netip.MustParseAddr(addr)}},
		}, nil
	}
}

func TestLook(t *testing.T) {
	t.Parallel()
	const linux, mac = "/usr/bin/tailscale", "/usr/local/bin/tailscale"
	for name, tc := range map[string]struct {
		os, file   string
		res        platform.ExecResult
		interfaces func() ([]meshvpn.Interface, error)
		want       meshvpn.Network
	}{
		"up on Ubuntu":        {os: platform.Linux, file: linux, res: platform.ExecResult{Stdout: said("Running")}, want: meshvpn.Network{State: meshvpn.Up, Interface: "mesh7"}},
		"up on a Mac":         {os: platform.Darwin, file: mac, res: platform.ExecResult{Stdout: said("Running")}, want: meshvpn.Network{State: meshvpn.Up, Interface: "mesh7"}},
		"the interface comes": {os: platform.Linux, file: linux, res: platform.ExecResult{Stdout: said("Running")}, interfaces: interfaces(false, address), want: meshvpn.Network{State: meshvpn.Starting}},
		"another address":     {os: platform.Linux, file: linux, res: platform.ExecResult{Stdout: said("Running")}, interfaces: interfaces(true, "2001:db8::8"), want: meshvpn.Network{State: meshvpn.Starting}},
		"no interface": {
			os: platform.Linux, file: linux, res: platform.ExecResult{Stdout: strings.Replace(said("Running"), `"TUN":true`, `"TUN":false`, 1)},
			want: meshvpn.Network{State: meshvpn.NoInterface},
		},
		"nobody signed in": {os: platform.Linux, file: linux, res: platform.ExecResult{Stdout: said("NeedsLogin")}, want: meshvpn.Network{State: meshvpn.NeedsSignIn}},
		"not admitted":     {os: platform.Linux, file: linux, res: platform.ExecResult{Stdout: said("NeedsMachineAuth")}, want: meshvpn.Network{State: meshvpn.NeedsApproval}},
		"turned off":       {os: platform.Linux, file: linux, res: platform.ExecResult{Stdout: said("Stopped")}, want: meshvpn.Network{State: meshvpn.Disconnected}},
		"starting":         {os: platform.Linux, file: linux, res: platform.ExecResult{Stdout: said("Starting")}, want: meshvpn.Network{State: meshvpn.Starting}},
		"no service":       {os: platform.Linux, file: linux, res: platform.ExecResult{ExitCode: 1, Stderr: address}, want: meshvpn.Network{State: meshvpn.ServiceStopped}},
		"not installed":    {os: platform.Linux, file: "/usr/bin/other", want: meshvpn.Network{State: meshvpn.NotInstalled}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			put(t, root, tc.file)
			tool := &answers{res: tc.res}
			r := meshvpn.Reader{
				Host: platform.HostReader{Root: root, Runner: tool, CheckTool: func(string) error { return nil }},
				OS:   tc.os, Interfaces: tc.interfaces,
			}
			if r.Interfaces == nil {
				r.Interfaces = interfaces(true, address)
			}
			got, err := r.Look(t.Context())
			if err != nil || got != tc.want {
				t.Fatalf("Look = %+v, %v, want %+v", got, err, tc.want)
			}
			if got.Up() != (got.Reason() == "") {
				t.Errorf("up = %t, but the reason is %q", got.Up(), got.Reason())
			}
			if tool.argv != nil && strings.Join(tool.argv[1:], " ") != "status --json --peers=false" {
				t.Errorf("the reader ran %q", tool.argv)
			}
		})
	}
}

// Whatever goes wrong, the text names no address, no name and no link.
func TestLookCannotAsk(t *testing.T) {
	t.Parallel()
	const linux = "/usr/bin/tailscale"
	broken := errors.New("read " + address + " of made-up-name")
	for name, tc := range map[string]struct {
		os, file string
		tool     answers
		check    error
		list     error
		says     string
	}{
		"a program of another account": {os: platform.Linux, file: linux, check: platform.ErrUntrustedBinary, says: "can change " + linux},
		"no answer":                    {os: platform.Linux, file: linux, tool: answers{err: broken}, says: "did not answer"},
		"another form":                 {os: platform.Linux, file: linux, tool: answers{res: platform.ExecResult{Stdout: address + " made-up-name"}}, says: "in a form"},
		"another state":                {os: platform.Linux, file: linux, tool: answers{res: platform.ExecResult{Stdout: said("made-up-name")}}, says: "does not know"},
		"no list of interfaces":        {os: platform.Linux, file: linux, tool: answers{res: platform.ExecResult{Stdout: said("Running")}}, list: broken, says: "cannot be read"},
		"the app on a Mac":             {os: platform.Darwin, file: "/Applications/Tailscale.app", says: "the app of Tailscale"},
		"a Mac without the command":    {os: platform.Darwin, file: "/Library/LaunchDaemons/com.tailscale.tailscaled.plist", says: "not the command"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			put(t, root, tc.file)
			r := meshvpn.Reader{
				Host: platform.HostReader{Root: root, Runner: &tc.tool, CheckTool: func(string) error { return tc.check }}, OS: tc.os,
				Interfaces: func() ([]meshvpn.Interface, error) { return nil, tc.list },
			}
			n, err := r.Look(t.Context())
			if !errors.Is(err, meshvpn.ErrCannotAsk) || !strings.Contains(err.Error(), tc.says) || n.Up() {
				t.Fatalf("Look = %+v, %v, want an error with %q", n, err, tc.says)
			}
			if strings.Contains(err.Error(), address) || strings.Contains(err.Error(), "made-up") {
				t.Errorf("the error repeats what the program said: %v", err)
			}
		})
	}
}
