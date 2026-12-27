package linux_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func sshOn(name string) linux.UFWOpening {
	return linux.UFWOpening{Interface: name, Port: 22, Protocol: "tcp"}
}

func newUFW(t *testing.T, on bool, rules ...string) (linux.UFW, *platformtest.UFW) {
	t.Helper()
	m, err := platformtest.NewUFW(t.TempDir(), on, rules...)
	if err != nil {
		t.Fatal(err)
	}
	return linux.UFW{Host: m.Host()}, m
}

func TestUFWRules(t *testing.T) {
	t.Parallel()
	// The lines are as get_command in parser.py of UFW 0.36.2 writes them.
	for line, want := range map[string]struct {
		text              string
		letsIn, sshTail   bool // about SSH on tailscale0
		decides, ofTheKit bool
	}{
		"allow 22/tcp":                          {text: "allow 22/tcp", letsIn: true, decides: true, sshTail: true},
		"allow OpenSSH":                         {text: "allow OpenSSH", letsIn: true},
		"allow 'Apache Full' comment 'the web'": {text: "allow 'Apache Full'", letsIn: true},
		"allow in on tailscale0 to any port 22 proto tcp comment 'agent-workstation-kit'": {text: "allow in on tailscale0 to any port 22 proto tcp", letsIn: true, decides: true, sshTail: true, ofTheKit: true},
		"allow in on eth0 to any port 22 proto tcp":                                       {text: "allow in on eth0 to any port 22 proto tcp", letsIn: true},
		"limit in on tailscale0 log to any port 22 proto tcp":                             {text: "limit in on tailscale0 log to any port 22 proto tcp", letsIn: true, decides: true, sshTail: true},
		"allow from 192.0.2.7 to any port 22 proto tcp":                                   {text: "allow from (an address) to any port 22 proto tcp", letsIn: true},
		"deny from 2001:db8::7":                                                           {text: "deny from (an address)", decides: true},
		"deny in on tail+":                                                                {text: "deny in on tail+", decides: true},
		"reject 20:30/tcp":                                                                {text: "reject 20:30/tcp", decides: true},
		"deny 80,443/tcp":                                                                 {text: "deny 80,443/tcp"},
		"deny out 25/tcp":                                                                 {text: "deny out 25/tcp"},
		"route allow in on eth0 out on eth1 from 192.0.2.0/24 to 198.51.100.7 port 80 proto tcp": {text: "route allow in on eth0 out on eth1 from (an address) to (an address) port 80 proto tcp"},
		"allow to any":                          {text: "allow to any", letsIn: true, decides: true, sshTail: true},
		"allow out on eth0 to any app 'My App'": {text: "allow out on eth0 to any app 'My App'"},
	} {
		u, _ := newUFW(t, true, line)
		s, err := u.Look(t.Context())
		if err != nil || len(s.Rules) != 1 {
			t.Errorf("%s: %+v, %v", line, s.Rules, err)
			continue
		}
		r := s.Rules[0]
		if r.Text() != want.text || r.LetsIn() != want.letsIn || r.ByKit != want.ofTheKit {
			t.Errorf("%s: text %q, lets in %t, of the kit %t", line, r.Text(), r.LetsIn(), r.ByKit)
		}
		if first, found := linux.FirstRule(s.Rules, sshOn("tailscale0")); found != want.decides || first.LetsIn() != want.sshTail {
			t.Errorf("%s: decides about SSH = %t, %t, want %t, %t", line, found, first.LetsIn(), want.decides, want.sshTail)
		}
	}
}

func TestUFWTextThatIsNew(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"permit 22/tcp", "allow", "allow in on", "allow from", "allow 'open", "allow maybe 192.0.2.7 port 22"} {
		u, _ := newUFW(t, true, line)
		_, err := u.Look(t.Context())
		if !errors.Is(err, linux.ErrUFWOutput) || strings.Contains(err.Error(), "192.0.2.7") {
			t.Errorf("%s: %v", line, err)
		}
	}
}

func TestUFWKeys(t *testing.T) {
	t.Parallel()
	if key := sshOn("tailscale0").Key(); !linux.IsUFWRuleKey(key) {
		t.Errorf("%s is no key", key)
	}
	for _, key := range []contract.StateKey{
		linux.UFWKeyOn, "ufw.rule:eth0", "ufw.rule:eth0:0/tcp", "ufw.rule:eth0:022/tcp", "ufw.rule:eth0:22/icmp", "ufw.rule:-x:22/tcp",
		"ufw.rule:a b:22/tcp", "ufw.rule:eth+:22/tcp", "ufw.rule:eth0:65536/tcp",
	} {
		if linux.IsUFWRuleKey(key) {
			t.Errorf("%s is a key", key)
		}
	}
}

// Every value goes there and back, and only with the commands of UFW and systemd.
func TestUFWThereAndBack(t *testing.T) {
	t.Parallel()
	u, m := newUFW(t, false, "allow 80/tcp comment 'mine'")
	ctx := t.Context()
	before, state := m.State(), readFiles(t, m.Root)
	snap, err := u.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		key   contract.StateKey
		value string
	}{
		{sshOn("tailscale0").Key(), linux.RuleOfKit}, {linux.UFWKeyIncoming, linux.UFWReject}, {linux.UFWKeyRouted, linux.UFWAllow},
		{linux.UFWKeyBoot, linux.FirewallOff}, {linux.UFWKeyOn, linux.FirewallOn},
		{linux.AvahiKeyRunning, linux.AvahiStopped}, {linux.AvahiKeyBoot, linux.FirewallOff},
	} {
		for range 2 { // the second time changes nothing
			if err := u.Write(ctx, step.key, contract.State{Value: step.value}); err != nil {
				t.Fatalf("%s: %v", step.key, err)
			}
		}
		if got, err := u.Read(ctx, step.key); err != nil || got.Value != step.value {
			t.Errorf("%s = %q, %v, want %q", step.key, got.Value, err, step.value)
		}
	}
	want := []string{
		"ufw prepend allow in on tailscale0 to any port 22 proto tcp comment agent-workstation-kit",
		"ufw default reject incoming", "ufw default allow routed", "systemctl disable ufw.service", "ufw enable",
		"systemctl stop avahi-daemon.socket avahi-daemon.service", "systemctl disable avahi-daemon.service avahi-daemon.socket",
	}
	if got := m.Changes(); !slices.Equal(got, want) {
		t.Errorf("commands =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if err := u.Restore(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if m.State() != before || readFiles(t, m.Root) != state {
		t.Errorf("after the restore:\n%s\n%s\nwant\n%s\n%s", m.State(), readFiles(t, m.Root), before, state)
	}
}

func readFiles(t *testing.T, root string) string {
	t.Helper()
	var out strings.Builder
	for _, name := range []string{"/etc/ufw/ufw.conf", "/etc/default/ufw", "/etc/ufw/user.rules"} {
		data, err := os.ReadFile(filepath.Join(root, name)) //nolint:gosec // below the test's own folder
		if err != nil {
			t.Fatal(err)
		}
		out.Write(data)
	}
	return out.String()
}

// inside stands for the transaction. Its log keeps the output of every command.
type inside struct {
	to   platform.CommandRunner
	kept strings.Builder
}

func (r *inside) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	res, err := r.to.Run(ctx, spec)
	r.kept.WriteString(strings.Join(spec.Argv, " ") + "\n" + res.Stdout)
	return res, err
}

func TestOnlyChangesRunInTheTransaction(t *testing.T) {
	t.Parallel()
	u, m := newUFW(t, false, "allow from 192.0.2.7 comment 'mine'")
	run := &inside{to: m}
	ctx := platform.WithCommandRunner(t.Context(), run)
	snap, err := u.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(u.Write(ctx, sshOn("tailscale0").Key(), contract.State{Value: linux.RuleOfKit}), u.Restore(ctx, snap)); err != nil {
		t.Fatal(err)
	}
	const want = "/usr/sbin/ufw prepend allow in on tailscale0 to any port 22 proto tcp comment agent-workstation-kit\nRule inserted\n" +
		"/usr/sbin/ufw delete allow in on tailscale0 to any port 22 proto tcp\nRule deleted\n"
	if got := run.kept.String(); got != want {
		t.Errorf("in the transaction:\n%s\nwant\n%s", got, want)
	}
}

// UFW keeps one rule of a kind, whatever its action and comment are. The kit neither
// replaces nor removes that of somebody else.
func TestUFWRuleOfSomebodyElse(t *testing.T) {
	t.Parallel()
	key := sshOn("tailscale0").Key()
	for _, rule := range []string{
		"allow in on tailscale0 to any port 22 proto tcp", "deny in on tailscale0 to any port 22 proto tcp",
		"allow in on tailscale0 to any port 22 proto tcp comment 'mine'", "deny in on tailscale0 to any port 22 proto tcp comment 'agent-workstation-kit'",
	} {
		u, m := newUFW(t, true, rule)
		if got, err := u.Read(t.Context(), key); err != nil || got.Value != linux.RuleOfOthers {
			t.Errorf("%s: %q, %v", rule, got.Value, err)
		}
		if err := u.Write(t.Context(), key, contract.State{Value: linux.RuleOfKit}); !errors.Is(err, linux.ErrRuleOfOthers) {
			t.Errorf("%s: write = %v", rule, err)
		}
		if err := u.Unset(t.Context(), key); !errors.Is(err, linux.ErrRuleOfOthers) {
			t.Errorf("%s: unset = %v", rule, err)
		}
		if got := m.Changes(); len(got) != 0 {
			t.Errorf("%s: commands = %q", rule, got)
		}
	}
}

// ufw ends without an error when it skips a change.
func TestUFWThatChangesNothing(t *testing.T) {
	t.Parallel()
	u, m := newUFW(t, false)
	for line, step := range map[string]struct {
		key   contract.StateKey
		value string
	}{
		"prepend": {sshOn("tailscale0").Key(), linux.RuleOfKit}, "enable": {linux.UFWKeyOn, linux.FirewallOn},
		"default": {linux.UFWKeyIncoming, linux.UFWAllow}, "stop": {linux.AvahiKeyRunning, linux.AvahiStopped},
	} {
		m.Ignore(line)
		if err := u.Write(t.Context(), step.key, contract.State{Value: step.value}); !errors.Is(err, linux.ErrFirewallNotChanged) {
			t.Errorf("%s: %v", line, err)
		}
	}
	for key, value := range map[contract.StateKey]string{
		linux.UFWKeyOn: "maybe", linux.UFWKeyIncoming: "drop", sshOn("eth0").Key(): linux.RuleOfOthers, linux.AvahiKeyBoot: linux.ServiceMixed,
	} {
		if err := u.Write(t.Context(), key, contract.State{Value: value}); !errors.Is(err, platform.ErrInvalidStateValue) {
			t.Errorf("%s = %s: %v", key, value, err)
		}
	}
	if _, err := u.Read(t.Context(), "ufw.other"); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Errorf("unknown key: %v", err)
	}
	if _, err := u.Read(t.Context(), sshOn("eth0").Key()); !errors.Is(err, platform.ErrStateNotSet) {
		t.Errorf("no rule: %v", err)
	}
}

func TestAvahiStates(t *testing.T) {
	t.Parallel()
	u, m := newUFW(t, false)
	unit := func(file string, active bool) platformtest.FakeUnit {
		return platformtest.FakeUnit{File: file, Active: active}
	}
	for _, tc := range []struct {
		service, socket platformtest.FakeUnit
		want            linux.AvahiState
	}{
		{unit("enabled", true), unit("enabled", true), linux.AvahiState{Installed: true, Running: linux.AvahiRunning, Boot: linux.FirewallOn}},
		{unit("disabled", false), unit("disabled", true), linux.AvahiState{Installed: true, Running: linux.AvahiWaiting, Boot: linux.FirewallOff}},
		{unit("disabled", false), unit("enabled", false), linux.AvahiState{Installed: true, Running: linux.AvahiStopped, Boot: linux.ServiceMixed}},
		{unit("masked", false), unit("enabled", false), linux.AvahiState{Installed: true, Running: linux.AvahiStopped, Boot: linux.ServiceBlocked}},
	} {
		m.SetUnit("avahi-daemon.service", tc.service)
		m.SetUnit("avahi-daemon.socket", tc.socket)
		if got, err := u.Avahi(t.Context()); err != nil || got != tc.want {
			t.Errorf("Avahi = %+v, %v, want %+v", got, err, tc.want)
		}
	}
	if err := u.Write(t.Context(), linux.AvahiKeyBoot, contract.State{Value: linux.FirewallOff}); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Errorf("a masked service was changed: %v", err)
	}
}

func TestWhatIsMissingForAnOpening(t *testing.T) {
	t.Parallel()
	const rule = "allow in on tailscale0 to any port 22 proto tcp"
	for name, tc := range map[string]struct {
		rules  []string
		change func(*platformtest.UFW)
		want   string
	}{
		"it works":              {rules: []string{rule}},
		"a deny after it":       {rules: []string{rule, "deny 22/tcp"}},
		"a deny before it":      {rules: []string{"deny 22/tcp", rule}, want: "an earlier rule can stop it: deny 22/tcp"},
		"one address before it": {rules: []string{"deny from 192.0.2.7", rule}, want: "deny from (an address)"},
		"no rule":               {want: "no rule lets it in"},
		"not loaded":            {rules: []string{rule}, change: func(m *platformtest.UFW) { m.SetLoaded(false) }, want: "UFW is not active"},
		"only IPv4":             {rules: []string{rule}, change: func(m *platformtest.UFW) { m.DropIPv6() }, want: "only for IPv4"},
	} {
		u, m := newUFW(t, true, tc.rules...)
		if tc.change != nil {
			tc.change(m)
		}
		s, err := u.Look(t.Context())
		if got := s.Works(sshOn("tailscale0")); err != nil || (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, %v, want %q", name, got, err, tc.want)
		}
	}
}

func TestLocalNetworks(t *testing.T) {
	t.Parallel()
	u, m := newUFW(t, false)
	if err := m.AddCards("wlp2s0", "enp1s0"); err != nil {
		t.Fatal(err)
	}
	// Neither the private network nor one of containers has a device.
	for _, name := range []string{"tailscale0", "docker0", "lo"} {
		if err := os.MkdirAll(filepath.Join(m.Root, "/sys/class/net", name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := u.LocalNetworks(); err != nil || !slices.Equal(got, []string{"enp1s0", "wlp2s0"}) {
		t.Errorf("networks = %q, %v", got, err)
	}
}

// Without the program everything is off, so an undo can end.
func TestUFWThatSomebodyRemoved(t *testing.T) {
	t.Parallel()
	u, m := newUFW(t, true, "allow in on tailscale0 to any port 22 proto tcp comment 'agent-workstation-kit'")
	if err := os.Remove(filepath.Join(m.Root, "/usr/sbin/ufw")); err != nil {
		t.Fatal(err)
	}
	if s, err := u.Look(t.Context()); err != nil || s.Installed {
		t.Errorf("look = %+v, %v", s, err)
	}
	if got, err := u.Read(t.Context(), linux.UFWKeyOn); err != nil || got.Value != linux.FirewallOff {
		t.Errorf("on = %q, %v", got.Value, err)
	}
	if _, err := u.Read(t.Context(), sshOn("tailscale0").Key()); !errors.Is(err, platform.ErrStateNotSet) {
		t.Errorf("rule = %v", err)
	}
}

// The script runs with a real shell and made-up programs of UFW.
func TestSettleUFW(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		config string
		loaded bool
		want   string
	}{
		"on":                          {"ENABLED=yes\n", true, "force-reload"},
		"on, and the rules are gone":  {"# comment\nENABLED=yes\n", false, "force-reload"},
		"off":                         {"ENABLED=no\n", false, ""},
		"off, and the rules are left": {"ENABLED=no\n", true, "force-stop"},
	} {
		dir := t.TempDir()
		said := filepath.Join(dir, "said")
		program := func(name, text string) string {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text), 0o700); err != nil { //nolint:gosec // a program of the test
				t.Fatal(err)
			}
			return path
		}
		argv := slices.Clone(linux.SettleUFW())
		if argv[len(argv)-3] != "/usr/lib/ufw/ufw-init" || strings.Contains(argv[2], "ufw reload") {
			t.Fatalf("command = %q", argv)
		}
		argv[len(argv)-3] = program("ufw-init", "echo \"$1\" >> "+said+"\n")
		argv[len(argv)-2] = filepath.Join(dir, "ufw.conf")
		argv[len(argv)-1] = program("iptables", map[bool]string{true: "exit 0\n", false: "exit 1\n"}[tc.loaded])
		if err := os.WriteFile(argv[len(argv)-2], []byte(tc.config), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.CommandContext(context.WithoutCancel(t.Context()), argv[0], argv[1:]...).CombinedOutput(); err != nil { //nolint:gosec // the command of the kit with programs of the test
			t.Errorf("%s: %v: %s", name, err, out)
		}
		data, err := os.ReadFile(said) //nolint:gosec // below the test's own folder
		if got := strings.TrimSpace(string(data)); got != tc.want || (err != nil && tc.want != "") {
			t.Errorf("%s: ufw-init %q, want %q", name, got, tc.want)
		}
	}
	argv := slices.Clone(linux.SettleUFW())
	argv[len(argv)-3] = filepath.Join(t.TempDir(), "nothing")
	if out, err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).CombinedOutput(); err != nil { //nolint:gosec // as above
		t.Errorf("without UFW: %v: %s", err, out)
	}
}
