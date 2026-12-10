package firewall_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

func TestValidateMDNS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mode      string
		ifaces    []string
		mesh      string
		wantMode  firewall.MDNSMode
		wantIfs   []string
		wantField string
	}{
		{
			name:     "off valid",
			mode:     "off",
			wantMode: firewall.MDNSOff,
		},
		{
			name:     "on valid",
			mode:     "on",
			wantMode: firewall.MDNSOn,
		},
		{
			name:     "on-interfaces valid sorted",
			mode:     "on-interfaces",
			ifaces:   []string{"wlan0", "eth0"},
			wantMode: firewall.MDNSOnInterfaces,
			wantIfs:  []string{"eth0", "wlan0"},
		},
		{
			name:      "invalid mode refused with field path",
			mode:      "auto",
			wantField: string(firewall.ConfigKeyMDNS),
		},
		{
			name:      "on-interfaces with empty list refused",
			mode:      "on-interfaces",
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
		{
			name:      "mesh interface tailscale0 refused",
			mode:      "on-interfaces",
			ifaces:    []string{"eth0", "tailscale0"},
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
		{
			name:      "tailscale1 mesh prefix refused",
			mode:      "on-interfaces",
			ifaces:    []string{"tailscale1"},
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
		{
			name:      "custom mesh interface refused",
			mode:      "on-interfaces",
			ifaces:    []string{"wg-mesh0"},
			mesh:      "wg-mesh0",
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
		{
			name:      "loopback interface refused",
			mode:      "on-interfaces",
			ifaces:    []string{"lo"},
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
		{
			name:      "duplicate interfaces refused",
			mode:      "on-interfaces",
			ifaces:    []string{"eth0", "eth0"},
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
		{
			name:      "invalid interface name refused",
			mode:      "on-interfaces",
			ifaces:    []string{"-bad"},
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
		{
			name:      "interfaces provided when off refused",
			mode:      "off",
			ifaces:    []string{"eth0"},
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
		{
			name:      "interfaces provided when on refused",
			mode:      "on",
			ifaces:    []string{"eth0"},
			wantField: string(firewall.ConfigKeyMDNSInterfaces),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotMode, gotIfs, err := firewall.ValidateMDNS(tc.mode, tc.ifaces, tc.mesh)
			if tc.wantField != "" {
				if !errors.Is(err, firewall.ErrInvalidMDNSConfig) {
					t.Fatalf("err = %v, want ErrInvalidMDNSConfig", err)
				}
				var ve *firewall.ValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("err = %T, want *ValidationError", err)
				}
				if ve.Field != tc.wantField {
					t.Fatalf("field = %q, want %q (err=%v)", ve.Field, tc.wantField, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotMode != tc.wantMode {
				t.Fatalf("mode = %q, want %q", gotMode, tc.wantMode)
			}
			if !slices.Equal(gotIfs, tc.wantIfs) {
				t.Fatalf("interfaces = %v, want %v", gotIfs, tc.wantIfs)
			}
		})
	}
}

func TestWorkMachineDefaultAndPlanText(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	lister := newFakeInterfaceLister(
		firewall.NetInterface{Name: "lo", IsLoopback: true, IsUp: true},
		firewall.NetInterface{Name: "tailscale0", IsUp: true},
		firewall.NetInterface{Name: "eth0", IsUp: true},
	)
	u := firewall.New(firewall.Options{
		Platform:     firewall.PlatformLinux,
		Root:         root,
		UFW:          firewall.NewUFWProvider(newFakeUFWRunner()),
		AvahiService: firewall.NewAvahiServiceProvider(newFakeSystemctlRunner(false, false)),
		Interfaces:   lister,
	})

	// Empty config on a work machine must default to mdns=off from presets.toml.
	details, err := u.ExplainPlan(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyProfileKind: firewall.ProfileWork,
		},
	})
	if err != nil {
		t.Fatalf("ExplainPlan: %v", err)
	}
	if details.Config.Mode != firewall.MDNSOff || !details.Config.FromDefault {
		t.Fatalf("config = %+v, want off from default", details.Config)
	}
	preview := firewall.FormatPreview(details)
	for _, want := range []string{
		"firewall.mdns: off (default for work machines)",
		"reason:",
		"source: mdns-firewall-default",
		"automatic printer, AirPlay and cast discovery",
		"printers added by hand keep working",
		"tailscale0 (mesh-VPN)",
		"publish-workstation=no",
	} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview missing %q:\n%s", want, preview)
		}
	}
}

func TestLinuxMDNSApplyVerifyRevert(t *testing.T) {
	t.Parallel()

	const initialAvahi = "[server]\n# existing comment\nuse-ipv4=yes\n\n[publish]\npublish-workstation=yes\n"
	initialRules := []string{
		"ufw allow in on tailscale0 to any port 22 proto tcp",
		"ufw allow in on tailscale0 to any port 4000 proto tcp",
	}

	cases := []struct {
		name          string
		mode          string
		ifaces        string
		initialAvahi  *string
		initEnabled   bool
		initActive    bool
		wantUFWIfaces []string
		wantRunning   bool
	}{
		{
			name:          "off stops avahi and allows no 5353",
			mode:          "off",
			initialAvahi:  ptrString(initialAvahi),
			initEnabled:   true,
			initActive:    true,
			wantUFWIfaces: nil,
			wantRunning:   false,
		},
		{
			name:          "on allows all non-mesh LAN interfaces",
			mode:          "on",
			initialAvahi:  ptrString(initialAvahi),
			initEnabled:   false,
			initActive:    false,
			wantUFWIfaces: []string{"eth0", "wlan0"},
			wantRunning:   true,
		},
		{
			name:          "on-interfaces allows only named interface",
			mode:          "on-interfaces",
			ifaces:        "eth0",
			initialAvahi:  ptrString(initialAvahi),
			initEnabled:   false,
			initActive:    false,
			wantUFWIfaces: []string{"eth0"},
			wantRunning:   true,
		},
		{
			name:          "on-interfaces when avahi file initially absent reverts by removing file",
			mode:          "on-interfaces",
			ifaces:        "eth0",
			initialAvahi:  nil,
			initEnabled:   false,
			initActive:    false,
			wantUFWIfaces: []string{"eth0"},
			wantRunning:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root := t.TempDir()
			avahiPath := filepath.Join(root, "etc", "avahi", "avahi-daemon.conf")
			if tc.initialAvahi != nil {
				if err := os.MkdirAll(filepath.Dir(avahiPath), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(avahiPath, []byte(*tc.initialAvahi), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			ufwRunner := newFakeUFWRunner(initialRules...)
			if tc.mode == "off" {
				// Seed a prior kit-managed 5353 rule to confirm off removes it and revert puts it back.
				ufwRunner.AddRawRule("ufw allow in on eth0 to any port 5353 proto udp comment 'wskit:mdns'")
			}
			origRules := ufwRunner.Rules()
			sysRunner := newFakeSystemctlRunner(tc.initEnabled, tc.initActive)
			lister := newFakeInterfaceLister(
				firewall.NetInterface{Name: "lo", IsLoopback: true, IsUp: true},
				firewall.NetInterface{Name: "tailscale0", IsUp: true},
				firewall.NetInterface{Name: "eth0", IsUp: true},
				firewall.NetInterface{Name: "wlan0", IsUp: true},
			)

			u := firewall.New(firewall.Options{
				Platform:     firewall.PlatformLinux,
				Root:         root,
				UFW:          firewall.NewUFWProvider(ufwRunner),
				AvahiService: firewall.NewAvahiServiceProvider(sysRunner),
				Interfaces:   lister,
			})

			cfg := map[contract.ConfigKey]string{
				firewall.ConfigKeyMDNS: tc.mode,
			}
			if tc.ifaces != "" {
				cfg[firewall.ConfigKeyMDNSInterfaces] = tc.ifaces
			}

			plan, err := u.Plan(ctx, contract.Inputs{Config: cfg})
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			u.SetGuard(firewall.MutationGuard{
				ApprovedPlanDigest: plan.Digest,
				RecoveryConfirmed:  true,
				RemoteAccess:       true,
				DeadManArmed:       true,
			})

			tx := &simpleTx{root: root}
			if err := u.Apply(ctx, tx, plan); err != nil {
				t.Fatalf("Apply: %v", err)
			}

			// Verify live state matches.
			res, err := u.Verify(ctx, plan)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Outcome != contract.OutcomeVerified {
				t.Fatalf("Verify outcome = %q, checks = %+v", res.Outcome, res.Checks)
			}

			// Check avahi-daemon.conf directly: publish-workstation=no and no tailscale0.
			avahiBytes, err := os.ReadFile(avahiPath) //nolint:gosec // test temp file
			if err != nil {
				t.Fatalf("read avahi config: %v", err)
			}
			parsed := firewall.ParseAvahiConfig(avahiBytes)
			if parsed.PublishWorkstation != "no" {
				t.Fatalf("publish-workstation = %q, want no", parsed.PublishWorkstation)
			}
			if slices.Contains(parsed.AllowInterfaces, "tailscale0") {
				t.Fatalf("tailscale0 must never be in allow-interfaces: %v", parsed.AllowInterfaces)
			}
			if !slices.Equal(parsed.AllowInterfaces, tc.wantUFWIfaces) {
				t.Fatalf("avahi allow-interfaces = %v, want %v", parsed.AllowInterfaces, tc.wantUFWIfaces)
			}
			if sysRunner.State().Active != tc.wantRunning || sysRunner.State().Enabled != tc.wantRunning {
				t.Fatalf("avahi-daemon state = %+v, want running=%t", sysRunner.State(), tc.wantRunning)
			}

			// For mdns=on, adding a new LAN interface after apply must be reported as drift.
			if tc.mode == "on" {
				lister.Set(
					firewall.NetInterface{Name: "lo", IsLoopback: true, IsUp: true},
					firewall.NetInterface{Name: "tailscale0", IsUp: true},
					firewall.NetInterface{Name: "eth0", IsUp: true},
					firewall.NetInterface{Name: "wlan0", IsUp: true},
					firewall.NetInterface{Name: "eth1", IsUp: true},
				)
				driftRes, err := u.Verify(ctx, plan)
				if err != nil {
					t.Fatalf("Verify after new LAN iface: %v", err)
				}
				if driftRes.Outcome != contract.OutcomeStale {
					t.Fatalf("Verify outcome after added LAN interface = %q, want stale (checks=%+v)", driftRes.Outcome, driftRes.Checks)
				}
				foundDrift := false
				for _, ch := range driftRes.Checks {
					if ch.Name == firewall.CheckLANDrift && !ch.OK && strings.Contains(ch.Detail, "eth1") {
						foundDrift = true
					}
				}
				if !foundDrift {
					t.Fatalf("expected CheckLANDrift mentioning eth1, got %+v", driftRes.Checks)
				}
			}

			// Revert must restore UFW rules, avahi file and daemon state byte for byte.
			if err := u.Revert(ctx, tx, contract.Receipt{
				Unit:       contract.UnitFirewall,
				PlanDigest: plan.Digest,
			}); err != nil {
				t.Fatalf("Revert: %v", err)
			}
			if !slices.Equal(ufwRunner.Rules(), origRules) {
				t.Fatalf("reverted UFW rules = %v, want %v", ufwRunner.Rules(), origRules)
			}
			if sysRunner.State().Enabled != tc.initEnabled || sysRunner.State().Active != tc.initActive {
				t.Fatalf("reverted daemon state = %+v, want enabled=%t active=%t", sysRunner.State(), tc.initEnabled, tc.initActive)
			}
			if tc.initialAvahi == nil {
				if _, err := os.Stat(avahiPath); !os.IsNotExist(err) {
					t.Fatalf("expected avahi file removed on revert, stat err=%v", err)
				}
			} else {
				revertedAvahi, err := os.ReadFile(avahiPath) //nolint:gosec // test temp file
				if err != nil {
					t.Fatalf("read reverted avahi file: %v", err)
				}
				if !bytes.Equal(revertedAvahi, []byte(*tc.initialAvahi)) {
					t.Fatalf("reverted avahi file differs:\ngot:\n%s\nwant:\n%s", revertedAvahi, *tc.initialAvahi)
				}
			}
		})
	}
}

func TestMacOSMDNSApplyVerifyRevert(t *testing.T) {
	t.Parallel()

	initialFW := firewall.AppFirewallState{
		GlobalEnabled: true,
		StealthMode:   false,
		Apps: map[string]string{
			"/usr/sbin/sshd":          "allow",
			"/usr/sbin/mDNSResponder": "allow",
			"/Applications/My Bonjour App.app/Contents/MacOS/My Bonjour App": "block",
		},
	}

	cases := []struct {
		name        string
		mode        string
		ifaces      string
		wantStealth bool
		wantRule    string
	}{
		{
			name:        "off enables stealth and blocks Bonjour services",
			mode:        "off",
			wantStealth: true,
			wantRule:    "block",
		},
		{
			name:        "on disables stealth and allows Bonjour services",
			mode:        "on",
			wantStealth: false,
			wantRule:    "allow",
		},
		{
			name:        "on-interfaces behaves as on and documents macOS gaps",
			mode:        "on-interfaces",
			ifaces:      "en0",
			wantStealth: false,
			wantRule:    "allow",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			stateDir := t.TempDir()
			fwRunner := newFakeSocketFilterFWRunner(initialFW)
			fwProv := firewall.NewAppFirewallProvider(fwRunner, nil)
			u := firewall.New(firewall.Options{
				Platform:    firewall.PlatformMacOS,
				StateDir:    stateDir,
				AppFirewall: fwProv,
			})

			cfg := map[contract.ConfigKey]string{
				firewall.ConfigKeyMDNS: tc.mode,
			}
			if tc.ifaces != "" {
				cfg[firewall.ConfigKeyMDNSInterfaces] = tc.ifaces
			}

			details, err := u.ExplainPlan(ctx, contract.Inputs{Config: cfg})
			if err != nil {
				t.Fatalf("ExplainPlan: %v", err)
			}
			preview := firewall.FormatPreview(details)
			for _, want := range []string{
				"Application Firewall: enable global firewall (--setglobalstate on)",
				"macOS cannot turn mDNSResponder off without breaking the system",
				"macOS cannot limit mDNS to chosen interfaces, so on-interfaces behaves as on",
				"pf is never touched",
			} {
				if !strings.Contains(preview, want) {
					t.Errorf("macOS preview missing %q:\n%s", want, preview)
				}
			}

			plan, err := u.Plan(ctx, contract.Inputs{Config: cfg})
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			u.SetGuard(firewall.MutationGuard{
				ApprovedPlanDigest: plan.Digest,
				RecoveryConfirmed:  true,
				RemoteAccess:       true,
				DeadManArmed:       true,
			})

			tx := &simpleTx{root: t.TempDir()}
			if err := u.Apply(ctx, tx, plan); err != nil {
				t.Fatalf("Apply: %v", err)
			}

			live := fwRunner.State()
			if live.StealthMode != tc.wantStealth {
				t.Fatalf("stealth mode = %t, want %t", live.StealthMode, tc.wantStealth)
			}
			for _, svc := range firewall.DefaultBonjourServices() {
				if live.Apps[svc] != tc.wantRule {
					t.Fatalf("service %s rule = %q, want %q", svc, live.Apps[svc], tc.wantRule)
				}
			}

			res, err := u.Verify(ctx, plan)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Outcome != contract.OutcomeVerified {
				t.Fatalf("Verify outcome = %q, checks = %+v", res.Outcome, res.Checks)
			}

			// Revert from a fresh Unit instance restores exact earlier Application Firewall state.
			freshMac := firewall.New(firewall.Options{
				Platform:    firewall.PlatformMacOS,
				StateDir:    stateDir,
				AppFirewall: fwProv,
				Guard: firewall.MutationGuard{
					ApprovedPlanDigest: plan.Digest,
					RecoveryConfirmed:  true,
					RemoteAccess:       true,
					DeadManArmed:       true,
				},
			})
			if err := freshMac.Revert(ctx, tx, contract.Receipt{
				Unit:       contract.UnitFirewall,
				PlanDigest: plan.Digest,
			}); err != nil {
				t.Fatalf("freshMac.Revert: %v", err)
			}
			reverted := fwRunner.State()
			if reverted.GlobalEnabled != initialFW.GlobalEnabled || reverted.StealthMode != initialFW.StealthMode {
				t.Fatalf("reverted state = %+v, want %+v", reverted, initialFW)
			}
			if len(reverted.Apps) != len(initialFW.Apps) {
				t.Fatalf("reverted apps = %+v, want %+v", reverted.Apps, initialFW.Apps)
			}
			for app, rule := range initialFW.Apps {
				if reverted.Apps[app] != rule {
					t.Fatalf("reverted app %s = %q, want %q", app, reverted.Apps[app], rule)
				}
			}

			// Confirm pfctl was never called.
			for _, call := range fwRunner.Calls() {
				if strings.Contains(strings.Join(call, " "), "pfctl") {
					t.Fatalf("pfctl must never be called: %v", call)
				}
			}
		})
	}
}

func TestEPC015GuardRefusesUnprotectedMutation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fwRunner := newFakeSocketFilterFWRunner(firewall.AppFirewallState{GlobalEnabled: true})
	u := firewall.New(firewall.Options{
		Platform:    firewall.PlatformMacOS,
		AppFirewall: firewall.NewAppFirewallProvider(fwRunner, nil),
	})
	plan, err := u.Plan(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "off"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	tests := []struct {
		name    string
		guard   firewall.MutationGuard
		wantErr error
	}{
		{
			name:    "missing approval digest",
			guard:   firewall.MutationGuard{RecoveryConfirmed: true, RemoteAccess: true, DeadManArmed: true},
			wantErr: firewall.ErrApprovalRequired,
		},
		{
			name: "missing recovery confirmation",
			guard: firewall.MutationGuard{
				ApprovedPlanDigest: plan.Digest,
				RemoteAccess:       true,
				DeadManArmed:       true,
			},
			wantErr: firewall.ErrRecoveryRequired,
		},
		{
			name: "dead-man timer not armed with remote access",
			guard: firewall.MutationGuard{
				ApprovedPlanDigest: plan.Digest,
				RecoveryConfirmed:  true,
				RemoteAccess:       true,
				DeadManArmed:       false,
			},
			wantErr: firewall.ErrDeadManNotArmed,
		},
		{
			name: "remote access off requires console proof not timer flag alone",
			guard: firewall.MutationGuard{
				ApprovedPlanDigest:    plan.Digest,
				RecoveryConfirmed:     true,
				RemoteAccess:          false,
				DeadManArmed:          true,
				ConsoleProofConfirmed: false,
			},
			wantErr: firewall.ErrDeadManNotArmed,
		},
	}

	tx := &simpleTx{root: t.TempDir()}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u.SetGuard(tc.guard)
			if err := u.Apply(ctx, tx, plan); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Apply err = %v, want %v", err, tc.wantErr)
			}
			if err := u.Revert(ctx, tx, contract.Receipt{PlanDigest: plan.Digest}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Revert err = %v, want %v", err, tc.wantErr)
			}
		})
	}
	// Digest mismatch with matching Plan.ID must be refused (no Plan.ID fallback).
	tampered := plan
	tampered.Digest = "deadbeef00000000000000000000000000000000000000000000000000000000"
	u.SetGuard(firewall.MutationGuard{
		ApprovedPlanDigest: tampered.Digest,
		RecoveryConfirmed:  true,
		RemoteAccess:       true,
		DeadManArmed:       true,
	})
	if err := u.Apply(ctx, tx, tampered); !errors.Is(err, firewall.ErrApprovalRequired) {
		t.Fatalf("Apply with tampered digest err = %v, want ErrApprovalRequired", err)
	}
	if len(fwRunner.Calls()) != 0 {
		t.Fatalf("expected zero socketfilterfw mutations when guard refused, got %d", len(fwRunner.Calls()))
	}
}

func TestResolveConfigRejectsExplicitBlankMode(t *testing.T) {
	t.Parallel()

	for _, blank := range []string{"", "   "} {
		_, err := firewall.ResolveConfig(contract.Inputs{
			Config: map[contract.ConfigKey]string{
				firewall.ConfigKeyMDNS: blank,
			},
		})
		if !errors.Is(err, firewall.ErrInvalidMDNSConfig) {
			t.Fatalf("blank %q: err = %v, want ErrInvalidMDNSConfig", blank, err)
		}
		var ve *firewall.ValidationError
		if !errors.As(err, &ve) || ve.Field != string(firewall.ConfigKeyMDNS) {
			t.Fatalf("blank %q: err = %v, want field %q", blank, err, firewall.ConfigKeyMDNS)
		}
	}
}

func TestFilterLANInterfacesExcludesVirtualAndTunnels(t *testing.T) {
	t.Parallel()

	ifaces := []firewall.NetInterface{
		{Name: "lo", IsLoopback: true, IsUp: true},
		{Name: "tailscale0", IsUp: true},
		{Name: "wg0", IsUp: true},
		{Name: "tun0", IsPointToPoint: true, IsUp: true},
		{Name: "ppp0", IsPointToPoint: true, IsUp: true},
		{Name: "docker0", IsUp: true},
		{Name: "veth1a2b3c", IsUp: true},
		{Name: "br-abcdef1234", IsUp: true},
		{Name: "virbr0", IsUp: true},
		{Name: "eth0", IsUp: true},
		{Name: "wlan0", IsUp: true},
	}
	got := firewall.FilterLANInterfaces(ifaces, "tailscale0")
	want := []string{"eth0", "wlan0"}
	if !slices.Equal(got, want) {
		t.Fatalf("FilterLANInterfaces = %v, want %v", got, want)
	}
}

func TestLinuxOnRechecksLANAtApplyPreservesOrderAndMaskedAvahi(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()

	// Seed rules with a kit mDNS rule in the MIDDLE so order preservation is tested.
	origRules := []string{
		"ufw allow in on tailscale0 to any port 22 proto tcp",
		"ufw allow in on eth0 to any port 5353 proto udp comment 'wskit:mdns'",
		"ufw allow in on tailscale0 to any port 4000 proto tcp",
	}
	ufwRunner := newFakeUFWRunner(origRules...)
	sysRunner := newFakeSystemctlRunnerWithUnitState("masked", false)
	lister := newFakeInterfaceLister(
		firewall.NetInterface{Name: "lo", IsLoopback: true, IsUp: true},
		firewall.NetInterface{Name: "tailscale0", IsUp: true},
		firewall.NetInterface{Name: "eth0", IsUp: true},
	)

	u := firewall.New(firewall.Options{
		Platform:     firewall.PlatformLinux,
		Root:         root,
		UFW:          firewall.NewUFWProvider(ufwRunner),
		AvahiService: firewall.NewAvahiServiceProvider(sysRunner),
		Interfaces:   lister,
	})

	plan, err := u.Plan(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// Add a new LAN interface (wlan0) and a tunnel (wg0) AFTER Plan and BEFORE Apply.
	// Apply must fail closed with ErrPlanDrift rather than applying an unapproved
	// interface under the old plan digest.
	lister.Set(
		firewall.NetInterface{Name: "lo", IsLoopback: true, IsUp: true},
		firewall.NetInterface{Name: "tailscale0", IsUp: true},
		firewall.NetInterface{Name: "wg0", IsUp: true},
		firewall.NetInterface{Name: "eth0", IsUp: true},
		firewall.NetInterface{Name: "wlan0", IsUp: true},
	)

	u.SetGuard(firewall.MutationGuard{
		ApprovedPlanDigest: plan.Digest,
		RecoveryConfirmed:  true,
		RemoteAccess:       true,
		DeadManArmed:       true,
	})
	tx := &simpleTx{root: root}
	if err := u.Apply(ctx, tx, plan); !errors.Is(err, firewall.ErrPlanDrift) {
		t.Fatalf("Apply after LAN change err = %v, want ErrPlanDrift", err)
	}
	if !slices.Equal(ufwRunner.Rules(), origRules) {
		t.Fatalf("UFW rules mutated despite ErrPlanDrift: %v", ufwRunner.Rules())
	}

	// Re-plan and re-approve with the new LAN interface set (eth0 + wlan0, excluding wg0).
	plan2, err := u.Plan(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on"},
	})
	if err != nil {
		t.Fatalf("re-Plan: %v", err)
	}
	u.SetGuard(firewall.MutationGuard{
		ApprovedPlanDigest: plan2.Digest,
		RecoveryConfirmed:  true,
		RemoteAccess:       true,
		DeadManArmed:       true,
	})
	if err := u.Apply(ctx, tx, plan2); err != nil {
		t.Fatalf("Apply after re-plan: %v", err)
	}

	// Verify live state includes both eth0 and wlan0 and excludes wg0.
	res, err := u.Verify(ctx, plan2)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %q, checks = %+v", res.Outcome, res.Checks)
	}

	// Revert must restore exact rule order AND masked avahi-daemon state.
	if err := u.Revert(ctx, tx, contract.Receipt{Unit: contract.UnitFirewall, PlanDigest: plan2.Digest}); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if !slices.Equal(ufwRunner.Rules(), origRules) {
		t.Fatalf("reverted UFW rules order = %v, want %v", ufwRunner.Rules(), origRules)
	}
	gotSvc := sysRunner.State()
	if gotSvc.UnitFileState != "masked" || gotSvc.Active {
		t.Fatalf("reverted avahi-daemon = %+v, want masked+inactive", gotSvc)
	}
}

func TestAvahiServiceProviderRestoreRuntimeAndMaskedActive(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		unitFileState string
		active        bool
		writeWant     firewall.AvahiDaemonState
	}{
		{
			name:          "enabled-runtime active restored after off",
			unitFileState: "enabled-runtime",
			active:        true,
			writeWant:     firewall.AvahiDaemonState{Enabled: false, Active: false},
		},
		{
			name:          "enabled-runtime active restored after persistent enable",
			unitFileState: "enabled-runtime",
			active:        true,
			writeWant:     firewall.AvahiDaemonState{Enabled: true, Active: true},
		},
		{
			name:          "masked-runtime inactive restored",
			unitFileState: "masked-runtime",
			active:        false,
			writeWant:     firewall.AvahiDaemonState{Enabled: true, Active: true},
		},
		{
			name:          "masked but active restored without stopping",
			unitFileState: "masked",
			active:        true,
			writeWant:     firewall.AvahiDaemonState{Enabled: false, Active: false},
		},
		{
			name:          "masked-runtime and active restored without stopping",
			unitFileState: "masked-runtime",
			active:        true,
			writeWant:     firewall.AvahiDaemonState{Enabled: false, Active: false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			runner := newFakeSystemctlRunnerWithUnitState(tc.unitFileState, tc.active)
			prov := firewall.NewAvahiServiceProvider(runner)

			snap, err := prov.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			// Mutate via Write (off or on).
			wantJSON := `{"enabled":false,"active":false}`
			if tc.writeWant.Active {
				wantJSON = `{"enabled":true,"active":true}`
			}
			if err := prov.Write(ctx, firewall.StateKeyAvahiService, contract.State{Value: wantJSON}); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := prov.Restore(ctx, snap); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			got := runner.State()
			if got.UnitFileState != tc.unitFileState || got.Active != tc.active {
				t.Fatalf("restored state = %+v, want unitFileState=%q active=%t", got, tc.unitFileState, tc.active)
			}
			// Repeated restore of the already-restored state (including masked+active)
			// must be idempotent and must never fail by calling restart under a mask.
			if err := prov.Restore(ctx, snap); err != nil {
				t.Fatalf("repeated Restore: %v", err)
			}
			got2 := runner.State()
			if got2.UnitFileState != tc.unitFileState || got2.Active != tc.active {
				t.Fatalf("repeated restored state = %+v, want unitFileState=%q active=%t", got2, tc.unitFileState, tc.active)
			}
		})
	}
}

func TestAuditApprovedAndUnexplained5353(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	avahiPath := filepath.Join(root, "etc", "avahi", "avahi-daemon.conf")
	if err := os.MkdirAll(filepath.Dir(avahiPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(avahiPath, firewall.RenderAvahiConfig(nil, []string{"eth0"}, "tailscale0"), 0o600); err != nil {
		t.Fatal(err)
	}

	ufwRunner := newFakeUFWRunner(
		"ufw allow in on tailscale0 to any port 22 proto tcp",
		"ufw allow in on eth0 to any port 5353 proto udp comment 'wskit:mdns'",
	)
	sysRunner := newFakeSystemctlRunner(true, true)
	lister := newFakeInterfaceLister(
		firewall.NetInterface{Name: "eth0", IsUp: true},
		firewall.NetInterface{Name: "wlan0", IsUp: true},
		firewall.NetInterface{Name: "tailscale0", IsUp: true},
	)

	u := firewall.New(firewall.Options{
		Platform:     firewall.PlatformLinux,
		Root:         root,
		UFW:          firewall.NewUFWProvider(ufwRunner),
		AvahiService: firewall.NewAvahiServiceProvider(sysRunner),
		Interfaces:   lister,
	})

	// 1. Configured on-interfaces=eth0 matches live state -> approved.
	approved, err := u.Audit(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyMDNS:           "on-interfaces",
			firewall.ConfigKeyMDNSInterfaces: "eth0",
		},
	})
	if err != nil {
		t.Fatalf("Audit approved: %v", err)
	}
	if approved.Outcome != contract.OutcomeVerified {
		t.Fatalf("Audit outcome = %q, checks = %+v", approved.Outcome, approved.Checks)
	}

	// 2. Same live 5353/udp rule when config is off -> unexplained open 5353/udp fails.
	unexplainedOff, err := u.Audit(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyMDNS: "off",
		},
	})
	if err != nil {
		t.Fatalf("Audit off: %v", err)
	}
	if unexplainedOff.Outcome != contract.OutcomeFailed {
		t.Fatalf("Audit outcome with unexplained 5353 under off = %q, want failed", unexplainedOff.Outcome)
	}

	// 3. Extra unexplained 5353/udp rule on wlan0 under on-interfaces=eth0 -> fails.
	ufwRunner.AddRawRule("ufw allow in on wlan0 to any port 5353 proto udp")
	unexplainedExtra, err := u.Audit(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyMDNS:           "on-interfaces",
			firewall.ConfigKeyMDNSInterfaces: "eth0",
		},
	})
	if err != nil {
		t.Fatalf("Audit extra: %v", err)
	}
	if unexplainedExtra.Outcome != contract.OutcomeFailed {
		t.Fatalf("Audit outcome with unexplained wlan0 5353 = %q, want failed", unexplainedExtra.Outcome)
	}
}

func ptrString(s string) *string { return &s }
