package machineidentity_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/machineidentity"
)

func options(hostname, pretty, local string) map[contract.ConfigKey]string {
	out := map[contract.ConfigKey]string{}
	for key, value := range map[contract.ConfigKey]string{
		machineidentity.ConfigKeyHostname: hostname, machineidentity.ConfigKeyPrettyName: pretty, machineidentity.ConfigKeyLocalName: local,
	} {
		if value != "" {
			out[key] = value
		}
	}
	return out
}

func TestOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		os      string
		options map[contract.ConfigKey]string
		want    machineidentity.Config
	}{
		{machineidentity.OSLinux, options("lab-ws-01", "", ""), machineidentity.Config{Hostname: "lab-ws-01", PrettyName: "lab-ws-01", LocalName: "lab-ws-01"}},
		{machineidentity.OSMacOS, options(" lab-mac.example.com ", "Lab Mac", ""), machineidentity.Config{Hostname: "lab-mac.example.com", PrettyName: "Lab Mac", LocalName: "lab-mac"}},
		{machineidentity.OSMacOS, options("lab-mac-01", "", "studio"), machineidentity.Config{Hostname: "lab-mac-01", PrettyName: "lab-mac-01", LocalName: "studio"}},
	} {
		got, err := machineidentity.ParseConfig(tc.os, tc.options)
		if err != nil || got != tc.want {
			t.Errorf("%s %v = %+v, %v, want %+v", tc.os, tc.options, got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		os      string
		options map[contract.ConfigKey]string
		key     contract.ConfigKey
	}{
		{machineidentity.OSLinux, options("", "Lab", ""), machineidentity.ConfigKeyHostname},
		{machineidentity.OSLinux, options("-bad", "", ""), machineidentity.ConfigKeyHostname},
		{machineidentity.OSLinux, options("bad_host", "", ""), machineidentity.ConfigKeyHostname},
		{machineidentity.OSLinux, options("bad..host", "", ""), machineidentity.ConfigKeyHostname},
		{machineidentity.OSLinux, options(strings.Repeat("a", 40)+"."+strings.Repeat("b", 40), "", ""), machineidentity.ConfigKeyHostname},
		{"windows", options("lab-ws-01", "", ""), machineidentity.ConfigKeyHostname},
		{machineidentity.OSLinux, options("lab-ws-01", " ", ""), machineidentity.ConfigKeyPrettyName},
		{machineidentity.OSLinux, options("lab-ws-01", "two\nlines", ""), machineidentity.ConfigKeyPrettyName},
		{machineidentity.OSMacOS, options("lab-mac-01", "", "with.dot"), machineidentity.ConfigKeyLocalName},
	} {
		var bad *machineidentity.ValidationError
		if err := machineidentity.CheckOptions(contract.Inputs{Platform: contract.PlatformFacts{OS: tc.os}, Config: tc.options}); !errors.As(err, &bad) ||
			bad.Field != tc.key || !errors.Is(err, machineidentity.ErrInvalidConfig) {
			t.Errorf("%s %v = %v, want an error for %s", tc.os, tc.options, err, tc.key)
		}
	}
}

// preview is what a person reads before an apply on an Ubuntu with these names and
// this /etc/hosts.
func preview(t *testing.T, names platformtest.HostnameState, hosts string, options map[contract.ConfigKey]string) (blocked, notes string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/hosts"), []byte(hosts), 0o600); err != nil {
		t.Fatal(err)
	}
	unit, err := machineidentity.NewOn(machineidentity.Machine{
		OS: machineidentity.OSLinux, Names: &linux.HostnameProvider{Runner: platformtest.NewHostnameRunner(names)},
		Host: platform.HostReader{Root: root}, Dir: "/var/lib/lab",
	})
	if err != nil {
		t.Fatal(err)
	}
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: machineidentity.OSLinux}, Config: options}
	p, err := unit.Plan(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := unit.Notes(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(p.BlockedBy, "\n"), strings.Join(lines, "\n")
}

func TestWhatThePreviewSays(t *testing.T) {
	t.Parallel()
	named := platformtest.HostnameState{Static: "earlier", Transient: "earlier"}
	const other = "198.51.100.10"
	for name, tc := range map[string]struct {
		names                  platformtest.HostnameState
		hosts                  string
		options                map[contract.ConfigKey]string
		blocked, says, saysNot string
	}{
		"a usual machine": {
			names: named, hosts: "127.0.0.1 localhost\n127.0.1.1 earlier\n", options: options("lab-ws-01", "", ""),
			says: "Programs that run already show the old name", saysNot: "cloud-init",
		},
		"names that are right already": {
			names: platformtest.HostnameState{Static: "lab-ws-01", Pretty: "lab-ws-01"}, hosts: "127.0.0.1 localhost\n", options: options("lab-ws-01", "", ""),
			saysNot: "Programs that run already",
		},
		"the name of another machine": {
			names: named, hosts: other + " printer LAB-ws-01 # the old one\n", options: options("lab-ws-01", "", ""),
			blocked: "gives the name lab-ws-01 to the address " + other,
		},
		"the name in a comment, on the loopback address and in the own block": {
			names: named, options: options("lab-ws-01", "", ""),
			hosts: "# " + other + " lab-ws-01\n::1 lab-ws-01\n" + other + " other\n",
		},
		"a file of cloud-init": {
			names: named, hosts: "# Your system has configured 'manage_etc_hosts' as True.\n127.0.0.1 localhost\n", options: options("lab-ws-01", "", ""),
			says: "cloud-init writes /etc/hosts again at each start",
		},
		"a name that the tools do not take": {
			names: platformtest.HostnameState{Static: "old_name"}, hosts: "127.0.0.1 localhost\n", options: options("lab-ws-01", "", ""),
			blocked: `Host name is "old_name" now, and an undo could not bring it back`,
		},
		"an option for a Mac": {
			names: named, hosts: "127.0.0.1 localhost\n", options: options("lab-ws-01", "", "studio"),
			says: "machine.bonjour_name is only for a Mac",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			blocked, notes := preview(t, tc.names, tc.hosts, tc.options)
			if !strings.Contains(blocked, tc.blocked) || (tc.blocked == "") != (blocked == "") {
				t.Errorf("blocked = %q, want %q", blocked, tc.blocked)
			}
			if !strings.Contains(notes, tc.says) || (tc.saysNot != "" && strings.Contains(notes, tc.saysNot)) {
				t.Errorf("notes = %q, want %q and not %q", notes, tc.says, tc.saysNot)
			}
		})
	}
}

type directTx struct{ contract.Tx }

func (directTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	return p.Write(ctx, key, want)
}

func TestMachineIdentityVerifyFailsOnConflict(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	hostsFile := filepath.Join(root, "etc/hosts")
	if err := os.WriteFile(hostsFile, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unit, err := machineidentity.NewOn(machineidentity.Machine{
		OS:    machineidentity.OSLinux,
		Names: &linux.HostnameProvider{Runner: platformtest.NewHostnameRunner(platformtest.HostnameState{Static: "earlier", Pretty: "earlier"})},
		Host:  platform.HostReader{Root: root},
		Dir:   "/var/lib/lab",
	})
	if err != nil {
		t.Fatal(err)
	}
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: machineidentity.OSLinux}, Config: options("lab-ws-01", "", "")}
	p, err := unit.Plan(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.BlockedBy) != 0 {
		t.Fatalf("clean plan blocked by %q", p.BlockedBy)
	}
	if err := unit.Apply(t.Context(), directTx{}, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res, err := unit.Verify(t.Context(), p); err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("clean Verify = %+v, %v, want verified", res, err)
	}
	if res, err := unit.VerifyCurrent(t.Context()); err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("clean VerifyCurrent = %+v, %v, want verified", res, err)
	}
	// Add a conflicting /etc/hosts entry outside the managed block.
	applied, err := os.ReadFile(hostsFile) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostsFile, append(applied, "198.51.100.10 lab-ws-01\n"...), 0o600); err != nil { //nolint:gosec // test fixture path
		t.Fatal(err)
	}
	res, err := unit.Verify(t.Context(), p)
	if !errors.Is(err, managed.ErrNotInPlace) {
		t.Fatalf("Verify error = %v, want ErrNotInPlace", err)
	}
	if res.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with conflicting hosts = %+v, want failed", res)
	}
	found := false
	for _, c := range res.Checks {
		if !c.OK && strings.Contains(c.Detail, "198.51.100.10") {
			found = true
		}
	}
	if !found {
		t.Fatalf("Verify checks do not name the conflicting address: %+v", res.Checks)
	}
	cur, err := unit.VerifyCurrent(t.Context())
	if err != nil {
		t.Fatalf("VerifyCurrent: %v", err)
	}
	if cur.Outcome != contract.OutcomeFailed {
		t.Fatalf("VerifyCurrent with conflicting hosts = %+v, want failed", cur)
	}
	st, err := unit.Status(t.Context())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !strings.Contains(strings.Join(st.Drift, "\n"), "198.51.100.10") {
		t.Fatalf("Status drift does not name conflicting address: %+v", st.Drift)
	}
}
