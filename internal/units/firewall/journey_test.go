package firewall_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

// TestLinuxOnInterfacesJourney exercises AC-6 end-to-end through the real
// engine: preview on-interfaces=eth0 on a Linux host with eth0, wlan0 and
// tailscale0, inspect the transcript (UFW rule, avahi change, what stays off),
// apply, verify, audit, and revert from a fresh Unit instance loading the
// persisted receipt and on-disk revert snapshot.
func TestLinuxOnInterfacesJourney(t *testing.T) {
	ctx := context.Background()

	// Create a private base dir directly under /tmp so the engine's ancestor
	// privacy check never skips even when an outer sandbox sets a loose TMPDIR.
	base, err := os.MkdirTemp("/tmp", "wskit-fw-journey-*")
	if err != nil {
		t.Fatalf("mkdir temp under /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private test dir requires 0700
		t.Fatalf("chmod base: %v", err)
	}

	root := filepath.Join(base, "root")
	stateDir := filepath.Join(base, "fw-state")
	journalDir := filepath.Join(base, "journal")
	lockPath := filepath.Join(base, "host.lock")

	const initialAvahi = "[server]\n# managed host baseline\nuse-ipv4=yes\n\n[publish]\npublish-workstation=yes\n"
	avahiPath := filepath.Join(root, "etc", "avahi", "avahi-daemon.conf")
	if err := os.MkdirAll(filepath.Dir(avahiPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(avahiPath, []byte(initialAvahi), 0o600); err != nil {
		t.Fatal(err)
	}

	initialRules := []string{
		"ufw allow in on tailscale0 to any port 22 proto tcp",
		"ufw allow in on tailscale0 to any port 4000 proto tcp",
	}
	ufwRunner := newFakeUFWRunner(initialRules...)
	sysRunner := newFakeSystemctlRunner(false, false)
	ufwProv := firewall.NewUFWProvider(ufwRunner)
	svcProv := firewall.NewAvahiServiceProvider(sysRunner)
	lister := newFakeInterfaceLister(
		firewall.NetInterface{Name: "lo", IsLoopback: true, IsUp: true},
		firewall.NetInterface{Name: "tailscale0", IsUp: true},
		firewall.NetInterface{Name: "eth0", IsUp: true},
		firewall.NetInterface{Name: "wlan0", IsUp: true},
	)

	u := firewall.New(firewall.Options{
		Platform:     firewall.PlatformLinux,
		Root:         root,
		StateDir:     stateDir,
		FileOwner:    contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
		UFW:          ufwProv,
		AvahiService: svcProv,
		Interfaces:   lister,
	})

	table := platformtest.NewProcessTable("boot-a")
	cont := platformtest.NewContainment(table)
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Root:        root,
		Scope:       contract.ScopeUser, // non-root test root journal (TSK-024 root admission)
		Containment: cont,
		Inspector:   table.Inspector(table.Spawn()),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderUFW:       ufwProv,
			contract.ProviderUnitMasks: svcProv,
		},
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	inputs := contract.Inputs{
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyProfileKind:    firewall.ProfileWork,
			firewall.ConfigKeyMDNS:           string(firewall.MDNSOnInterfaces),
			firewall.ConfigKeyMDNSInterfaces: "eth0",
		},
		Platform: contract.PlatformFacts{OS: firewall.PlatformLinux},
	}

	// Step 1: Preview.
	details, err := u.ExplainPlan(ctx, inputs)
	if err != nil {
		t.Fatalf("ExplainPlan: %v", err)
	}
	preview := firewall.FormatPreview(details)
	t.Logf("=== PREVIEW TRANSCRIPT ===\n%s", preview)

	for _, want := range []string{
		"firewall.mdns: on-interfaces",
		"ufw allow in on eth0 to any port 5353 proto udp comment wskit:mdns",
		"/etc/avahi/avahi-daemon.conf: allow-interfaces=eth0, deny-interfaces=tailscale0, publish-workstation=no",
		"enable and start avahi-daemon",
		"stays off: tailscale0 (mesh-VPN), wlan0; publish-workstation=no",
	} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview transcript missing %q", want)
		}
	}

	plan, err := eng.Plan(ctx, u, inputs)
	if err != nil {
		t.Fatalf("eng.Plan: %v", err)
	}

	// Step 2: Approve plan, confirm console recovery, arm dead-man timer, and Apply.
	u.SetGuard(firewall.MutationGuard{
		ApprovedPlanDigest: plan.Digest,
		RecoveryConfirmed:  true,
		RemoteAccess:       true,
		DeadManArmed:       true,
	})
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("eng.Apply: %v", err)
	}
	t.Logf("=== APPLIED STATE ===\nUFW rules: %v\navahi-daemon: %+v", ufwRunner.Rules(), sysRunner.State())

	// Step 3: Verify and Audit from a fresh Unit instance (simulating a new process).
	freshUnit := firewall.New(firewall.Options{
		Platform:     firewall.PlatformLinux,
		Root:         root,
		StateDir:     stateDir,
		FileOwner:    contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
		UFW:          ufwProv,
		AvahiService: svcProv,
		Interfaces:   lister,
	})
	verRes, err := freshUnit.Verify(ctx, plan)
	if err != nil {
		t.Fatalf("freshUnit.Verify: %v", err)
	}
	if verRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %q, checks = %+v", verRes.Outcome, verRes.Checks)
	}
	audRes, err := freshUnit.Audit(ctx, inputs)
	if err != nil {
		t.Fatalf("freshUnit.Audit: %v", err)
	}
	if audRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("Audit outcome = %q, checks = %+v", audRes.Outcome, audRes.Checks)
	}

	// Step 4: Load the real persisted receipt written by engine.Engine and
	// revert through the fresh Unit instance (no in-memory cache).
	receipts, err := filepath.Glob(filepath.Join(journalDir, "receipts", "*.json"))
	if err != nil || len(receipts) == 0 {
		t.Fatalf("expected persisted engine receipt under %s/receipts, got %v (err=%v)", journalDir, receipts, err)
	}
	recBytes, err := os.ReadFile(receipts[0]) //nolint:gosec // test receipt path
	if err != nil {
		t.Fatalf("read persisted receipt: %v", err)
	}
	var persistedReceipt contract.Receipt
	if err := json.Unmarshal(recBytes, &persistedReceipt); err != nil {
		t.Fatalf("decode persisted receipt: %v", err)
	}

	freshUnit.SetGuard(firewall.MutationGuard{
		ApprovedPlanDigest: persistedReceipt.PlanDigest,
		RecoveryConfirmed:  true,
		RemoteAccess:       true,
		DeadManArmed:       true,
	})
	if err := freshUnit.Revert(ctx, nil, persistedReceipt); err != nil {
		t.Fatalf("freshUnit.Revert: %v", err)
	}
	t.Logf("=== REVERTED STATE ===\nUFW rules: %v\navahi-daemon: %+v", ufwRunner.Rules(), sysRunner.State())

	if !slices.Equal(ufwRunner.Rules(), initialRules) {
		t.Fatalf("reverted UFW rules = %v, want %v", ufwRunner.Rules(), initialRules)
	}
	gotAvahi, err := os.ReadFile(avahiPath) //nolint:gosec // test temp file
	if err != nil {
		t.Fatalf("read reverted avahi: %v", err)
	}
	if !bytes.Equal(gotAvahi, []byte(initialAvahi)) {
		t.Fatalf("reverted avahi-daemon.conf differs:\ngot:\n%s\nwant:\n%s", gotAvahi, initialAvahi)
	}
	gotSvc := sysRunner.State()
	if gotSvc.Enabled || gotSvc.Active || gotSvc.UnitFileState != "disabled" {
		t.Fatalf("reverted avahi-daemon state = %+v, want disabled+inactive", gotSvc)
	}

	// Ensure unused import of platform is checked via ExecSpec compatibility.
	var _ platform.CommandRunner = ufwRunner
}
