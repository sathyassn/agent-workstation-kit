package darwin_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestAppFirewallThereAndBack(t *testing.T) {
	t.Parallel()
	m := platformtest.NewAppFirewall(true)
	f := darwin.AppFirewall{Host: m.Host(t.TempDir())}
	ctx := t.Context()
	before, err := f.Look(ctx)
	if want := (darwin.AppFirewallState{BuiltIn: true, SSHPermitted: true}); err != nil || before != want {
		t.Fatalf("look = %+v, %v, want %+v", before, err, want)
	}
	snap, err := f.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range f.Keys() {
		if err := f.Write(ctx, key, contract.State{Value: darwin.FirewallOn}); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := f.Look(ctx); err != nil || !s.On || !s.Stealth {
		t.Errorf("look = %+v, %v", s, err)
	}
	if got := m.Changes(); !slices.Equal(got, []string{"--setglobalstate on", "--setstealthmode on"}) {
		t.Errorf("commands = %q", got)
	}
	if err := f.Restore(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if s, err := f.Look(ctx); err != nil || s != before {
		t.Errorf("after the restore %+v, %v, want %+v", s, err, before)
	}
	if on, err := f.SSHServer(ctx); err != nil || !on {
		t.Errorf("SSH = %t, %v", on, err)
	}
}

// macOS answers for the whole firewall when it blocks everything.
func TestAppFirewallThatBlocksAll(t *testing.T) {
	t.Parallel()
	m := platformtest.NewAppFirewall(true)
	m.Set("blockall", true)
	s, err := darwin.AppFirewall{Host: m.Host(t.TempDir())}.Look(t.Context())
	if err != nil || !s.On || !s.BlockAll {
		t.Errorf("look = %+v, %v, want on and all blocked", s, err)
	}
}

func TestAppFirewallThatMayNotChange(t *testing.T) {
	t.Parallel()
	m := platformtest.NewAppFirewall(false)
	m.Refuse = true
	f := darwin.AppFirewall{Host: m.Host(t.TempDir())}
	if err := f.Write(t.Context(), darwin.AppFirewallKeyOn, contract.State{Value: darwin.FirewallOn}); !errors.Is(err, darwin.ErrFirewallNotChanged) {
		t.Errorf("write = %v", err)
	}
	if err := f.Write(t.Context(), darwin.AppFirewallKeyOn, contract.State{Value: "maybe"}); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Errorf("write = %v", err)
	}
	if _, err := f.Read(t.Context(), "app-firewall.other"); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Errorf("read = %v", err)
	}
	if on, err := f.SSHServer(t.Context()); err != nil || on {
		t.Errorf("SSH = %t, %v", on, err)
	}
}

type answers platform.ExecResult

func (a answers) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult(a), nil
}

// Only the answer about a job that is not loaded means that SSH is off. The answers are
// from macOS 27, the last one in a sandbox.
func TestSSHServerWithAnUnclearAnswer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer platform.ExecResult
		on     bool
		reason string
	}{
		"on":  {platform.ExecResult{Stdout: "system/com.openssh.sshd = {\n}\n"}, true, ""},
		"off": {platform.ExecResult{ExitCode: 113, Stderr: "Bad request.\nCould not find service \"com.openssh.sshd\" in domain for system"}, false, ""},
		"unclear": {
			platform.ExecResult{ExitCode: 1, Stderr: "Could not print domain: 1: Operation not permitted"}, false,
			"launchd does not say whether SSH is on",
		},
	} {
		f := darwin.AppFirewall{Host: platform.HostReader{Runner: answers(tc.answer), CheckTool: func(string) error { return nil }}}
		on, err := f.SSHServer(t.Context())
		if on != tc.on || (err != nil) != (tc.reason != "") {
			t.Errorf("%s: SSH = %t, %v", name, on, err)
		}
		if err != nil && (!strings.Contains(err.Error(), tc.reason) || !strings.Contains(err.Error(), "Operation not permitted")) {
			t.Errorf("%s: the error names no reason: %v", name, err)
		}
	}
}

type says string

func (s says) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult{Stdout: string(s)}, nil
}

// The first four lines are from macOS 27. The next three are forms that earlier ones may
// use; nobody looked at a machine for them.
func TestWordsOfTheAppFirewall(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"Firewall is enabled. (State = 1) \n": "on", "Firewall is disabled. (State = 0)\n": "off",
		"Firewall stealth mode is on\n": "on", "Firewall stealth mode is off\n": "off",
		"Stealth mode enabled \n": "on", "Stealth mode disabled\n": "off", "Block all DISABLED! \n": "off",
		"": "", "Something else\n": "",

		// macOS 26.5.2 after --setblockall on.
		"Firewall is blocking all non-essential incoming connections. (State = 2)\n": "on",
	} {
		f := darwin.AppFirewall{Host: platform.HostReader{Runner: says(text), CheckTool: func(string) error { return nil }}}
		got, err := f.Read(t.Context(), darwin.AppFirewallKeyOn)
		if got.Value != want || (want == "") != errors.Is(err, darwin.ErrFirewallOutput) {
			t.Errorf("%q = %q, %v, want %q", text, got.Value, err, want)
		}
	}
}
