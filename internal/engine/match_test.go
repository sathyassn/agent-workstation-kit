package engine_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

const sampleAPTHistory = `
Start-Date: 2026-11-22  06:15:02
Requested-By: unattended-upgrades (0)
Upgrade: openssl:amd64 (3.0.13-0ubuntu3.4, 3.0.13-0ubuntu3.5), libssl3t64:amd64 (3.0.13-0ubuntu3.4, 3.0.13-0ubuntu3.5)
Install: libcrypto-secdep:amd64 (1.2-1, automatic)
End-Date: 2026-11-22  06:15:18

Start-Date: 2026-11-23  06:10:00
Commandline: /usr/bin/unattended-upgrade --minimal-upgrade-steps
Upgrade: openssl:amd64 (3.0.13-0ubuntu3.5, 3.0.13-0ubuntu3.6)
End-Date: 2026-11-23  06:10:12

Start-Date: 2026-11-24  08:00:00
Commandline: apt-get -f install
Upgrade: libc6:amd64 (2.39-0ubuntu8.1, 2.39-0ubuntu8.2)
End-Date: 2026-11-24  08:00:15

Start-Date: 2026-11-25  09:00:00
Requested-By: operator (1000)
Commandline: apt-get upgrade
Upgrade: vim:amd64 (9.1-1, 9.1-2)
End-Date: 2026-11-25  09:00:10

Start-Date: 2026-11-26  10:00:00
Requested-By: operator (1000)
Commandline: apt-get -f install roguepkg
Upgrade: tar:amd64 (1.35-1, 1.35-2)
Install: roguepkg:amd64 (1.0-1)
End-Date: 2026-11-26  10:00:10
`

func TestParseAPTHistoryClassifiesActorsStrictly(t *testing.T) {
	t.Parallel()

	stanzas, err := engine.ParseAPTHistory(strings.NewReader(sampleAPTHistory))
	if err != nil {
		t.Fatalf("ParseAPTHistory: %v", err)
	}
	if len(stanzas) != 5 {
		t.Fatalf("len(stanzas) = %d, want 5", len(stanzas))
	}
	wantActors := []engine.APTActor{
		engine.APTActorUnattendedUpgrades,
		engine.APTActorUnattendedUpgrades,
		engine.APTActorDPKGRepair,
		engine.APTActorOther,
		engine.APTActorOther, // apt-get -f install with positional pkg is NOT pure dpkg repair
	}
	for i, want := range wantActors {
		if stanzas[i].Actor != want {
			t.Errorf("stanza[%d].Actor = %q, want %q", i, stanzas[i].Actor, want)
		}
	}
	if len(stanzas[0].Installs) != 1 || !stanzas[0].Installs[0].Automatic || stanzas[0].Installs[0].Name != "libcrypto-secdep" {
		t.Fatalf("stanza[0].Installs = %+v", stanzas[0].Installs)
	}
}

func TestMatchDigestAC1AllListedDifferencesWithProvenOrigins(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 11, 28, 12, 30, 0, 0, time.UTC)

	base := contract.StateView{
		CapturedAt: &t0,
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerAPT, Name: "openssl", Version: "3.0.13-0ubuntu3.4", Mark: contract.PackageMarkManual, InstalledAt: &t0},
			{Manager: contract.PackageManagerAPT, Name: "libssl3t64", Version: "3.0.13-0ubuntu3.4", Mark: contract.PackageMarkAuto},
			{Manager: contract.PackageManagerAPT, Name: "libc6", Version: "2.39-0ubuntu8.1", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "curl", Version: "8.5.0-2ubuntu10.1", Mark: contract.PackageMarkManual},
		},
		Accounts: []contract.AccountEntry{
			{Name: "admin", UID: 1000, GID: 1000, Home: "/home/admin", Shell: "/bin/bash", Groups: []string{"sudo"}},
		},
		Groups: []contract.GroupEntry{
			{Name: "sudo", GID: 27, Members: []string{"admin"}},
		},
		Hostname: contract.HostnameView{Static: "lab-01"},
		Services: []contract.ServiceEntry{
			{Manager: contract.ServiceManagerSystemd, Name: "systemd-journald", Enabled: true, Running: true},
		},
		Firewall: contract.FirewallView{Provider: contract.ProviderUFW, Enabled: false},
		SSH:      contract.SSHView{Enabled: false},
		Files: []contract.FileEntry{
			{Path: "/etc/hosts", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "1111111111111111111111111111111111111111111111111111111111111111", ModTime: &t0},
		},
	}

	// Build a kit ledger recording:
	// - kit baseline upgrade of curl (8.5.0-2ubuntu10.1 -> 8.5.0-2ubuntu10.2)
	// - created-auto package libshared-auto pulled in by kit package
	afterKit := base
	afterKit.Packages = append([]contract.PackageEntry(nil), base.Packages...)
	afterKit.Packages[3].Version = "8.5.0-2ubuntu10.2"
	afterKit.Packages = append(afterKit.Packages,
		contract.PackageEntry{Manager: contract.PackageManagerAPT, Name: "kit-tool", Version: "1.0", Mark: contract.PackageMarkManual},
		contract.PackageEntry{Manager: contract.PackageManagerAPT, Name: "libshared-auto", Version: "2.0-1", Mark: contract.PackageMarkAuto},
	)
	ledger, err := engine.ComputeLedger(contract.UnitPackages, "run-kit-1", base, afterKit)
	if err != nil {
		t.Fatalf("ComputeLedger: %v", err)
	}

	stanzas, err := engine.ParseAPTHistory(strings.NewReader(sampleAPTHistory))
	if err != nil {
		t.Fatalf("ParseAPTHistory: %v", err)
	}

	// Reverted host state containing ALL 8 listed allowable differences:
	current := contract.StateView{
		CapturedAt: &t1, // (8) snapshot timestamp
		Packages: []contract.PackageEntry{
			// (1) multi-hop OS security update (3.0.13-0ubuntu3.4 -> .5 -> .6)
			{Manager: contract.PackageManagerAPT, Name: "openssl", Version: "3.0.13-0ubuntu3.6", Mark: contract.PackageMarkManual, InstalledAt: &t1},
			// (1) single-hop OS security update
			{Manager: contract.PackageManagerAPT, Name: "libssl3t64", Version: "3.0.13-0ubuntu3.5", Mark: contract.PackageMarkAuto},
			// (1) dpkg repair upgrade
			{Manager: contract.PackageManagerAPT, Name: "libc6", Version: "2.39-0ubuntu8.2", Mark: contract.PackageMarkManual},
			// (4) kit-initiated baseline package upgrade
			{Manager: contract.PackageManagerAPT, Name: "curl", Version: "8.5.0-2ubuntu10.2", Mark: contract.PackageMarkManual},
			// (2) new auto-marked dependency pulled by unattended-upgrades for baseline openssl
			{Manager: contract.PackageManagerAPT, Name: "libcrypto-secdep", Version: "1.2-1", Mark: contract.PackageMarkAuto},
			// (3) created-auto package kept because external package depends on it
			{Manager: contract.PackageManagerAPT, Name: "libshared-auto", Version: "2.0-1", Mark: contract.PackageMarkAuto},
		},
		Accounts: base.Accounts,
		Groups:   base.Groups,
		Hostname: base.Hostname,
		Services: base.Services,
		Firewall: base.Firewall,
		SSH:      base.SSH,
		Files: []contract.FileEntry{
			// (8) file mtime changed only
			{Path: "/etc/hosts", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "1111111111111111111111111111111111111111111111111111111111111111", ModTime: &t1},
			// (5) package manager caches and lists
			{Path: "/var/cache/apt/pkgcache.bin", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			{Path: "/var/lib/apt/lists/archive.ubuntu.com_InRelease", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			// (6) kit's own records (state, public export, backups, logs)
			{Path: "/var/lib/agent-workstation-kit/public/baseline-receipt.json", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
			{Path: "/var/backups/agent-workstation-kit/baseline.json", Kind: contract.StateFileRegular, Mode: 0o600, Digest: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"},
			{Path: "/var/log/agent-workstation-kit/run-1/step.log", Kind: contract.StateFileRegular, Mode: 0o600, Digest: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"},
			// (7) uninstall-only items (staged release, state folders, day-zero copy)
			{Path: "/opt/agent-workstation-kit/bin/wskit", Kind: contract.StateFileRegular, Mode: 0o755, Digest: "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"},
			{Path: "/srv/accounts/admin/.local/bin/wskit-dayzero", Kind: contract.StateFileRegular, Mode: 0o755, Digest: "9999999999999999999999999999999999999999999999999999999999999999"},
		},
	}

	report, err := engine.CompareMatchDigest(base, current, engine.MatchOptions{
		OS:            "linux",
		BaselineLabel: contract.BaselineLabelPreKit,
		Ledger:        &ledger,
		Provenance: &engine.PackageProvenance{
			APTHistory:            stanzas,
			ExternalReverseDeps:   map[string][]string{"libshared-auto": {"local-ext-app"}},
			SecurityDepRequiredBy: map[string][]string{"libcrypto-secdep": {"openssl"}},
		},
		DayZeroPaths: []string{"/srv/accounts/admin/.local/bin/wskit-dayzero"},
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest: %v", err)
	}
	if !report.Matched {
		t.Fatalf("expected match PASS, got FAIL:\n%s", report.Format())
	}
	if report.BaselineMatchDigest != report.CurrentMatchDigest {
		t.Fatalf("match digests differ despite Matched=true: %s != %s", report.BaselineMatchDigest, report.CurrentMatchDigest)
	}
	if report.BaselineStateDigest == report.CurrentStateDigest {
		t.Fatal("expected full state digests to differ (reported for information)")
	}
	if len(report.Unexplained) != 0 {
		t.Fatalf("Unexplained = %+v, want empty", report.Unexplained)
	}

	// Verify EVERY expected origin is present in Exempted.
	gotOrigins := make(map[engine.DifferenceOrigin]int)
	for _, d := range report.Exempted {
		if d.Proof == "" {
			t.Errorf("exempted difference %+v missing proof detail", d)
		}
		gotOrigins[d.Origin]++
	}
	wantOrigins := []engine.DifferenceOrigin{
		engine.OriginOSSecurityUpdate,
		engine.OriginDPKGRepair,
		engine.OriginOSSecurityUpdateDep,
		engine.OriginRetainedAutoDep,
		engine.OriginKitBaselineUpgrade,
		engine.OriginPackageManagerCache,
		engine.OriginKitRecords,
		engine.OriginUninstallOnly,
		engine.OriginTimestamp,
	}
	for _, origin := range wantOrigins {
		if gotOrigins[origin] == 0 {
			t.Errorf("missing expected exempted origin %q in report:\n%s", origin, report.Format())
		}
	}

	text := report.Format()
	if !strings.Contains(text, "Baseline match digest: PASS") || !strings.Contains(text, "(for information)") {
		t.Fatalf("unexpected report text:\n%s", text)
	}
}

func TestMatchDigestAC1RefusesUnprovenAndInvalidOrigins(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	stanzas, err := engine.ParseAPTHistory(strings.NewReader(sampleAPTHistory))
	if err != nil {
		t.Fatalf("ParseAPTHistory: %v", err)
	}

	base := contract.StateView{
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerAPT, Name: "openssl", Version: "3.0.13-0ubuntu3.4", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "vim", Version: "9.1-1", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "tar", Version: "1.35-1", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerBrew, Name: "git", Version: "2.46.0", Mark: contract.PackageMarkManual},
		},
		Files: []contract.FileEntry{
			{Path: "/etc/hosts", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "1111111111111111111111111111111111111111111111111111111111111111", ModTime: &t0},
		},
	}

	cases := []struct {
		name       string
		osName     string
		mutate     func(v *contract.StateView)
		wantTarget string
	}{
		{
			name:       "human apt-get upgrade has no exempt origin",
			osName:     "linux",
			mutate:     func(v *contract.StateView) { v.Packages[1].Version = "9.1-2" },
			wantTarget: "apt:vim",
		},
		{
			name:       "apt-get -f install with positional arg is not dpkg repair",
			osName:     "linux",
			mutate:     func(v *contract.StateView) { v.Packages[2].Version = "1.35-2" },
			wantTarget: "apt:tar",
		},
		{
			name:   "baseline package mark changed even with unattended-upgrades version",
			osName: "linux",
			mutate: func(v *contract.StateView) {
				v.Packages[0].Version = "3.0.13-0ubuntu3.5"
				v.Packages[0].Mark = contract.PackageMarkAuto
			},
			wantTarget: "apt:openssl",
		},
		{
			name:       "unrecorded Homebrew upgrade fails because Homebrew keeps no requester log",
			osName:     "darwin",
			mutate:     func(v *contract.StateView) { v.Packages[3].Version = "2.47.0" },
			wantTarget: "brew:git",
		},
		{
			name:   "prefix collision outside /var/cache/apt is not exempted",
			osName: "linux",
			mutate: func(v *contract.StateView) {
				v.Files = append(v.Files, contract.FileEntry{
					Path: "/var/cache/apt-evil/backdoor", Kind: contract.StateFileRegular, Mode: 0o644,
					Digest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				})
			},
			wantTarget: "/var/cache/apt-evil/backdoor",
		},
		{
			name:   "dpkg database file is never exempted as a cache",
			osName: "linux",
			mutate: func(v *contract.StateView) {
				v.Files = append(v.Files, contract.FileEntry{
					Path: "/var/lib/dpkg/status", Kind: contract.StateFileRegular, Mode: 0o644,
					Digest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				})
			},
			wantTarget: "/var/lib/dpkg/status",
		},
		{
			name:   "file content change is never masked by timestamp change",
			osName: "linux",
			mutate: func(v *contract.StateView) {
				t1 := t0.Add(time.Hour)
				v.Files[0].ModTime = &t1
				v.Files[0].Digest = "2222222222222222222222222222222222222222222222222222222222222222"
			},
			wantTarget: "/etc/hosts",
		},
		{
			name:   "unproven extra file in /etc fails match",
			osName: "linux",
			mutate: func(v *contract.StateView) {
				v.Files = append(v.Files, contract.FileEntry{
					Path: "/etc/cron.d/unexpected", Kind: contract.StateFileRegular, Mode: 0o644,
					Digest: "3333333333333333333333333333333333333333333333333333333333333333",
				})
			},
			wantTarget: "/etc/cron.d/unexpected",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cur := cloneStateView(base)
			tc.mutate(&cur)
			report, err := engine.CompareMatchDigest(base, cur, engine.MatchOptions{
				OS:         tc.osName,
				Provenance: &engine.PackageProvenance{APTHistory: stanzas},
			})
			if err != nil {
				t.Fatalf("CompareMatchDigest: %v", err)
			}
			if report.Matched {
				t.Fatalf("expected FAIL for %s, got PASS:\n%s", tc.name, report.Format())
			}
			if report.BaselineMatchDigest == report.CurrentMatchDigest {
				t.Fatalf("expected match digests to differ for %s", tc.name)
			}
			found := false
			for _, u := range report.Unexplained {
				if u.Target == tc.wantTarget && u.Origin == engine.OriginUnknown {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected unexplained target %q, got %+v", tc.wantTarget, report.Unexplained)
			}
		})
	}
}

func TestMatchDigestHomebrewLedgerUpgradeAndHumanAcceptance(t *testing.T) {
	t.Parallel()

	base := contract.StateView{
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerBrew, Name: "git", Version: "2.46.0", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerBrew, Name: "jq", Version: "1.7.0", Mark: contract.PackageMarkManual},
		},
	}
	afterKit := cloneStateView(base)
	afterKit.Packages[0].Version = "2.47.0" // kit upgraded git
	ledger, err := engine.ComputeLedger(contract.UnitPackagesUser, "run-mac-1", base, afterKit)
	if err != nil {
		t.Fatalf("ComputeLedger: %v", err)
	}

	current := cloneStateView(afterKit)
	current.Packages[1].Version = "1.7.1" // unrecorded Homebrew upgrade of jq

	// Without human acceptance: git passes (kit ledger), jq fails (Homebrew unknown origin).
	rep1, err := engine.CompareMatchDigest(base, current, engine.MatchOptions{
		OS:     "darwin",
		Ledger: &ledger,
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest: %v", err)
	}
	if rep1.Matched || len(rep1.Unexplained) != 1 || rep1.Unexplained[0].Target != "brew:jq" {
		t.Fatalf("expected only brew:jq unexplained, got:\n%s", rep1.Format())
	}

	// With human acceptance bound to exact before/after of brew:jq -> PASSES!
	exc := engine.AcceptedException{
		Kind:       engine.ItemPackage,
		Target:     "brew:jq",
		Before:     "jq@1.7.0 (manual)",
		After:      "jq@1.7.1 (manual)",
		Origin:     engine.OriginHumanAccepted,
		Reason:     "operator accepted Homebrew formula update",
		AcceptedBy: "operator",
	}
	rep2, err := engine.CompareMatchDigest(base, current, engine.MatchOptions{
		OS:                 "darwin",
		Ledger:             &ledger,
		AcceptedExceptions: []engine.AcceptedException{exc},
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest accepted: %v", err)
	}
	if !rep2.Matched {
		t.Fatalf("expected PASS with exact human acceptance:\n%s", rep2.Format())
	}

	// If jq changes to a DIFFERENT version (1.7.2), old acceptance MUST NOT mask it!
	current.Packages[1].Version = "1.7.2"
	rep3, err := engine.CompareMatchDigest(base, current, engine.MatchOptions{
		OS:                 "darwin",
		Ledger:             &ledger,
		AcceptedExceptions: []engine.AcceptedException{exc},
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest changed after acceptance: %v", err)
	}
	if rep3.Matched {
		t.Fatal("stale human acceptance must not mask a different version")
	}
}

func TestMatchDigestAC2ProtectedAccessClosureExactnessAndPrinting(t *testing.T) {
	t.Parallel()

	provenAt := time.Date(2026, 11, 22, 15, 0, 0, 0, time.UTC)

	// Baseline had NO mesh-VPN, NO SSH, NO firewall, NO ops account, NO keys.
	base := contract.StateView{
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerAPT, Name: "curl", Version: "8.5.0-1", Mark: contract.PackageMarkManual},
		},
		Accounts: []contract.AccountEntry{
			{Name: "admin", UID: 1000, GID: 1000, Home: "/home/admin", Shell: "/bin/bash", Groups: []string{"sudo"}},
		},
		Groups: []contract.GroupEntry{
			{Name: "sudo", GID: 27, Members: []string{"admin"}},
		},
		Hostname: contract.HostnameView{Static: "lab-01"},
		Services: []contract.ServiceEntry{},
		Firewall: contract.FirewallView{Provider: contract.ProviderUFW, Enabled: false},
		SSH:      contract.SSHView{Enabled: false},
		Files: []contract.FileEntry{
			{Path: "/etc/hosts", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "1111111111111111111111111111111111111111111111111111111111111111"},
		},
	}

	closure := &engine.ProtectedAccessClosure{
		ProofRunID:      "run-proof-01",
		ProvenAt:        provenAt,
		Path:            "mesh-vpn SSH path",
		Packages:        []string{"openssh-server", "tailscale"},
		Account:         "ops",
		Groups:          []string{"ssh-users", "sudo"},
		KeyPaths:        []string{"/srv/accounts/ops/.ssh/authorized_keys", "/etc/ssh/sshd_config.d/50-wskit.conf"},
		FirewallEnabled: true,
		FirewallRules:   []string{"allow in on tailscale0 to any port 22 proto tcp"},
		Services:        []string{"ssh", "tailscaled"},
		SSHEnabled:      true,
		SSHSettings:     []string{"AllowUsers"},
	}

	// Reverted host retains ONLY the exact protected-access closure.
	reverted := contract.StateView{
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerAPT, Name: "curl", Version: "8.5.0-1", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "openssh-server", Version: "9.6p1-1", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "tailscale", Version: "1.76.1", Mark: contract.PackageMarkManual},
		},
		Accounts: []contract.AccountEntry{
			{Name: "admin", UID: 1000, GID: 1000, Home: "/home/admin", Shell: "/bin/bash", Groups: []string{"sudo"}},
			{Name: "ops", UID: 1002, GID: 1002, Home: "/srv/accounts/ops", Shell: "/bin/bash", Groups: []string{"ssh-users", "sudo"}},
		},
		Groups: []contract.GroupEntry{
			{Name: "sudo", GID: 27, Members: []string{"admin", "ops"}},
			{Name: "ssh-users", GID: 1002, Members: []string{"ops"}},
		},
		Hostname: contract.HostnameView{Static: "lab-01"},
		Services: []contract.ServiceEntry{
			{Manager: contract.ServiceManagerSystemd, Name: "ssh", Enabled: true, Running: true},
			{Manager: contract.ServiceManagerSystemd, Name: "tailscaled", Enabled: true, Running: true},
		},
		Firewall: contract.FirewallView{
			Provider: contract.ProviderUFW,
			Enabled:  true,
			Rules:    []contract.FirewallRule{{Spec: "allow in on tailscale0 to any port 22 proto tcp"}},
		},
		SSH: contract.SSHView{
			Enabled:  true,
			Settings: map[string]string{"AllowUsers": "ops"},
		},
		Files: []contract.FileEntry{
			{Path: "/etc/hosts", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "1111111111111111111111111111111111111111111111111111111111111111"},
			{Path: "/srv/accounts/ops/.ssh/authorized_keys", Kind: contract.StateFileRegular, Mode: 0o600, Digest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			{Path: "/etc/ssh/sshd_config.d/50-wskit.conf", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		},
	}

	report, err := engine.CompareMatchDigest(base, reverted, engine.MatchOptions{
		OS:              "linux",
		BaselineLabel:   contract.BaselineLabelPreKit,
		ProtectedAccess: closure,
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest: %v", err)
	}
	if !report.Matched {
		t.Fatalf("expected PASS with exact protected-access closure:\n%s", report.Format())
	}
	if len(report.ProtectedAccessExempted) == 0 {
		t.Fatal("expected ProtectedAccessExempted to list exempted closure items")
	}

	// Verify report prints every part of the protected-access closure (AC-2).
	printed := report.Format()
	for _, want := range []string{
		"Protected-access closure (proof run run-proof-01, path: mesh-vpn SSH path):",
		"Account:          ops",
		"Packages:         openssh-server, tailscale",
		"Key paths:        /etc/ssh/sshd_config.d/50-wskit.conf, /srv/accounts/ops/.ssh/authorized_keys",
		"Firewall rules:   allow in on tailscale0 to any port 22 proto tcp",
		"Services:         ssh, tailscaled",
		"Exempted by protected-access closure:",
		"origin=protected-access-closure",
	} {
		if !strings.Contains(printed, want) {
			t.Errorf("report missing %q:\n%s", want, printed)
		}
	}

	// Exactness negative tests: adding ANY single item outside the closure MUST FAIL!
	extras := []struct {
		name   string
		mutate func(v *contract.StateView)
	}{
		{
			name: "extra package outside closure",
			mutate: func(v *contract.StateView) {
				v.Packages = append(v.Packages, contract.PackageEntry{
					Manager: contract.PackageManagerAPT, Name: "htop", Version: "3.3.0", Mark: contract.PackageMarkManual,
				})
			},
		},
		{
			name: "extra account outside closure",
			mutate: func(v *contract.StateView) {
				v.Accounts = append(v.Accounts, contract.AccountEntry{
					Name: "agent", UID: 1003, GID: 1003, Home: "/home/agent", Shell: "/bin/bash",
				})
			},
		},
		{
			name: "unauthorised member smuggled into closure group ssh-users",
			mutate: func(v *contract.StateView) {
				v.Groups[1].Members = append(v.Groups[1].Members, "eve")
			},
		},
		{
			name: "unauthorised member smuggled into baseline group sudo",
			mutate: func(v *contract.StateView) {
				v.Groups[0].Members = append(v.Groups[0].Members, "eve")
			},
		},
		{
			name: "sibling key file not listed in closure",
			mutate: func(v *contract.StateView) {
				v.Files = append(v.Files, contract.FileEntry{
					Path: "/srv/accounts/ops/.ssh/extra_key", Kind: contract.StateFileRegular, Mode: 0o600,
					Digest: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
				})
			},
		},
		{
			name: "extra firewall rule outside closure",
			mutate: func(v *contract.StateView) {
				v.Firewall.Rules = append(v.Firewall.Rules, contract.FirewallRule{Spec: "allow 80/tcp"})
			},
		},
		{
			name: "extra service outside closure",
			mutate: func(v *contract.StateView) {
				v.Services = append(v.Services, contract.ServiceEntry{
					Manager: contract.ServiceManagerSystemd, Name: "nginx", Enabled: true, Running: true,
				})
			},
		},
		{
			name: "extra SSH setting outside closure",
			mutate: func(v *contract.StateView) {
				v.SSH.Settings["PermitRootLogin"] = "yes"
			},
		},
	}

	for _, tc := range extras {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cur := cloneStateView(reverted)
			tc.mutate(&cur)
			rep, err := engine.CompareMatchDigest(base, cur, engine.MatchOptions{
				OS:              "linux",
				ProtectedAccess: closure,
			})
			if err != nil {
				t.Fatalf("CompareMatchDigest: %v", err)
			}
			if rep.Matched {
				t.Fatalf("closure over-exempted %s:\n%s", tc.name, rep.Format())
			}
		})
	}
}

func TestProtectedAccessClosureValidationRefusesWildcardsAndMissingProof(t *testing.T) {
	t.Parallel()

	badClosures := []engine.ProtectedAccessClosure{
		{Path: "mesh-vpn SSH", Packages: []string{"tailscale"}}, // missing ProofRunID
		{ProofRunID: "run-1", Packages: []string{"tailscale"}},  // missing Path
		{ProofRunID: "run-1", Path: "mesh", KeyPaths: []string{"/srv/accounts/ops/.ssh/*"}},
		{ProofRunID: "run-1", Path: "mesh", KeyPaths: []string{"relative/key"}},
		{ProofRunID: "run-1", Path: "mesh", Packages: []string{"tailscale*"}},
		{ProofRunID: "run-1", Path: "mesh", FirewallRules: []string{"allow *"}},
	}
	for i, c := range badClosures {
		if err := c.Validate(); !errors.Is(err, engine.ErrInvalidClosure) {
			t.Errorf("badClosure[%d].Validate() = %v, want ErrInvalidClosure", i, err)
		}
	}
}

func TestMatchOptionsValidationRefusesUnsafePrefixes(t *testing.T) {
	t.Parallel()

	base := contract.StateView{}
	badOpts := []engine.MatchOptions{
		{OS: "linux", ExtraCachePrefixes: []string{"/var/lib/dpkg"}},
		{OS: "darwin", ExtraCachePrefixes: []string{"/opt/homebrew/Cellar"}},
		{OS: "linux", AccountStateDir: "/srv/accounts/operator"},
		{OS: "linux", DayZeroPaths: []string{"/etc"}},
	}
	for i, opts := range badOpts {
		if _, err := engine.CompareMatchDigest(base, base, opts); !errors.Is(err, engine.ErrInvalidOptions) {
			t.Errorf("badOpts[%d] err = %v, want ErrInvalidOptions", i, err)
		}
	}
}

func TestMatchDigestOutOfOrderBrokenChainAndDarwinRecords(t *testing.T) {
	t.Parallel()

	base := contract.StateView{
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerAPT, Name: "openssl", Version: "1.0-1", Mark: contract.PackageMarkManual},
		},
	}

	// Out-of-order stanzas (1.0-2 -> 1.0-3 listed before 1.0-1 -> 1.0-2) must fail.
	outOfOrder := `
Start-Date: 2026-11-22  06:00:00
Requested-By: unattended-upgrades (0)
Upgrade: openssl:amd64 (1.0-2, 1.0-3)
End-Date: 2026-11-22  06:00:05

Start-Date: 2026-11-23  06:00:00
Requested-By: unattended-upgrades (0)
Upgrade: openssl:amd64 (1.0-1, 1.0-2)
End-Date: 2026-11-23  06:00:05
`
	stOut, err := engine.ParseAPTHistory(strings.NewReader(outOfOrder))
	if err != nil {
		t.Fatalf("ParseAPTHistory out-of-order: %v", err)
	}
	cur := cloneStateView(base)
	cur.Packages[0].Version = "1.0-3"
	rep, err := engine.CompareMatchDigest(base, cur, engine.MatchOptions{
		OS:         "linux",
		Provenance: &engine.PackageProvenance{APTHistory: stOut},
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest out-of-order: %v", err)
	}
	if rep.Matched {
		t.Fatal("out-of-order APT stanzas must not prove a version chain")
	}

	// Broken chain (manual hop in the middle) must fail.
	broken := `
Start-Date: 2026-11-22  06:00:00
Requested-By: unattended-upgrades (0)
Upgrade: openssl:amd64 (1.0-1, 1.0-2)
End-Date: 2026-11-22  06:00:05

Start-Date: 2026-11-23  06:00:00
Requested-By: operator (1000)
Commandline: apt-get install openssl
Upgrade: openssl:amd64 (1.0-2, 1.0-3)
End-Date: 2026-11-23  06:00:05

Start-Date: 2026-11-24  06:00:00
Requested-By: unattended-upgrades (0)
Upgrade: openssl:amd64 (1.0-3, 1.0-4)
End-Date: 2026-11-24  06:00:05
`
	stBroken, err := engine.ParseAPTHistory(strings.NewReader(broken))
	if err != nil {
		t.Fatalf("ParseAPTHistory broken: %v", err)
	}
	cur.Packages[0].Version = "1.0-4"
	repBroken, err := engine.CompareMatchDigest(base, cur, engine.MatchOptions{
		OS:         "linux",
		Provenance: &engine.PackageProvenance{APTHistory: stBroken},
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest broken: %v", err)
	}
	if repBroken.Matched {
		t.Fatal("version chain with manual middle hop must fail match")
	}

	// Unattended-upgrades auto dep NOT tied to any baseline package upgrade must fail.
	nonBaselineStanza := `
Start-Date: 2026-11-25  06:00:00
Requested-By: unattended-upgrades (0)
Upgrade: some-non-baseline-pkg:amd64 (1.0, 1.1)
Install: orphan-auto:amd64 (2.0, automatic)
End-Date: 2026-11-25  06:00:05
`
	stNonBase, err := engine.ParseAPTHistory(strings.NewReader(nonBaselineStanza))
	if err != nil {
		t.Fatalf("ParseAPTHistory non-baseline: %v", err)
	}
	curOrphan := cloneStateView(base)
	curOrphan.Packages = append(curOrphan.Packages, contract.PackageEntry{
		Manager: contract.PackageManagerAPT, Name: "orphan-auto", Version: "2.0", Mark: contract.PackageMarkAuto,
	})
	repOrphan, err := engine.CompareMatchDigest(base, curOrphan, engine.MatchOptions{
		OS:         "linux",
		Provenance: &engine.PackageProvenance{APTHistory: stNonBase},
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest orphan auto: %v", err)
	}
	if repOrphan.Matched {
		t.Fatal("auto dep from unattended-upgrades stanza touching no baseline package must fail match")
	}

	// macOS caches, kit records, account-local kit state, as-found label and unmanage tombstone.
	macBase := contract.StateView{}
	macCur := contract.StateView{
		Files: []contract.FileEntry{
			{Path: "/Library/Caches/Homebrew/api/formula.jws.json", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "1111111111111111111111111111111111111111111111111111111111111111"},
			{Path: "/Library/Application Support/agent-workstation-kit/public/baseline-receipt.json", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "2222222222222222222222222222222222222222222222222222222222222222"},
			{Path: "/Library/Logs/agent-workstation-kit/run-1/step.log", Kind: contract.StateFileRegular, Mode: 0o600, Digest: "3333333333333333333333333333333333333333333333333333333333333333"},
			{Path: "/srv/accounts/operator/.local/state/agent-workstation-kit/record.json", Kind: contract.StateFileRegular, Mode: 0o600, Digest: "4444444444444444444444444444444444444444444444444444444444444444"},
			{Path: "/srv/accounts/operator/.zshrc", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "5555555555555555555555555555555555555555555555555555555555555555"},
		},
	}
	macRep, err := engine.CompareMatchDigest(macBase, macCur, engine.MatchOptions{
		OS:              "darwin",
		BaselineLabel:   contract.BaselineLabelAsFound,
		AccountStateDir: "/srv/accounts/operator/.local/state/agent-workstation-kit",
		AcceptedExceptions: []engine.AcceptedException{
			{
				Kind:   engine.ItemFile,
				Target: "/srv/accounts/operator/.zshrc",
				Before: "absent",
				After:  "mode=0644 uid=0 gid=0 digest=5555555555555555555555555555555555555555555555555555555555555555",
				Origin: engine.OriginUnmanageTombstone,
				Unit:   contract.UnitShell,
				Reason: "shell unit unmanaged by operator",
			},
		},
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest darwin: %v", err)
	}
	if !macRep.Matched {
		t.Fatalf("expected PASS on darwin fixture:\n%s", macRep.Format())
	}
	if !strings.Contains(macRep.Format(), "Baseline label: as-found (not the pre-kit state)") {
		t.Fatalf("report missing as-found warning:\n%s", macRep.Format())
	}
}

func TestProtectedAccessClosureAccountExemptionIsScoped(t *testing.T) {
	t.Parallel()

	provenAt := time.Date(2026, 11, 22, 15, 0, 0, 0, time.UTC)

	// 1. Existing baseline account used by the protected-access closure.
	base := contract.StateView{
		Accounts: []contract.AccountEntry{
			{
				Name:           "ops",
				UID:            1002,
				GID:            1002,
				Home:           "/srv/accounts/ops",
				Shell:          "/bin/bash",
				Groups:         []string{"sudo"},
				AuthorizedKeys: []string{"SHA256:baseline-key-01"},
			},
		},
	}
	closure := &engine.ProtectedAccessClosure{
		ProofRunID:     "run-proof-acct-01",
		ProvenAt:       provenAt,
		Path:           "mesh-vpn SSH path",
		Account:        "ops",
		Groups:         []string{"ssh-users"},
		AuthorizedKeys: []string{"SHA256:closure-key-01"},
	}

	// Exact closure-scoped change ONLY (adding listed group + listed authorized key)
	// while UID/GID/Home/Shell and baseline group/key remain unchanged -> PASSES.
	allowedCur := cloneStateView(base)
	allowedCur.Accounts[0].Groups = []string{"sudo", "ssh-users"}
	allowedCur.Accounts[0].AuthorizedKeys = []string{"SHA256:baseline-key-01", "SHA256:closure-key-01"}
	repOK, err := engine.CompareMatchDigest(base, allowedCur, engine.MatchOptions{
		OS:              "linux",
		ProtectedAccess: closure,
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest allowed closure account change: %v", err)
	}
	if !repOK.Matched {
		t.Fatalf("expected PASS for exact closure-scoped account change:\n%s", repOK.Format())
	}

	// Unauthorised changes to the existing closure account MUST NOT be exempted.
	existingNegatives := []struct {
		name   string
		mutate func(a *contract.AccountEntry)
	}{
		{
			name:   "unauthorised shell change",
			mutate: func(a *contract.AccountEntry) { a.Shell = "/bin/zsh" },
		},
		{
			name:   "unauthorised uid change",
			mutate: func(a *contract.AccountEntry) { a.UID = 1099 },
		},
		{
			name:   "unauthorised gid change",
			mutate: func(a *contract.AccountEntry) { a.GID = 1099 },
		},
		{
			name:   "unauthorised home change",
			mutate: func(a *contract.AccountEntry) { a.Home = "/tmp/ops" },
		},
		{
			name:   "unauthorised authorized key added",
			mutate: func(a *contract.AccountEntry) { a.AuthorizedKeys = append(a.AuthorizedKeys, "SHA256:rogue-key-99") },
		},
		{
			name:   "baseline authorized key removed",
			mutate: func(a *contract.AccountEntry) { a.AuthorizedKeys = []string{"SHA256:closure-key-01"} },
		},
		{
			name:   "unauthorised group added",
			mutate: func(a *contract.AccountEntry) { a.Groups = append(a.Groups, "docker") },
		},
		{
			name:   "baseline group removed",
			mutate: func(a *contract.AccountEntry) { a.Groups = []string{"ssh-users"} },
		},
	}

	for _, tc := range existingNegatives {
		t.Run("existing_"+tc.name, func(t *testing.T) {
			t.Parallel()
			cur := cloneStateView(allowedCur)
			tc.mutate(&cur.Accounts[0])
			rep, err := engine.CompareMatchDigest(base, cur, engine.MatchOptions{
				OS:              "linux",
				ProtectedAccess: closure,
			})
			if err != nil {
				t.Fatalf("CompareMatchDigest: %v", err)
			}
			if rep.Matched {
				t.Fatalf("closure over-exempted %s on existing account:\n%s", tc.name, rep.Format())
			}
			if len(rep.Unexplained) != 1 || rep.Unexplained[0].Kind != engine.ItemAccount || rep.Unexplained[0].Target != "ops" {
				t.Fatalf("expected unexplained account ops for %s, got %+v", tc.name, rep.Unexplained)
			}
		})
	}

	// 2. Newly created closure account with pinned UID/Shell and exact groups/keys.
	pinnedUID := 1002
	newClosure := &engine.ProtectedAccessClosure{
		ProofRunID:     "run-proof-acct-02",
		ProvenAt:       provenAt,
		Path:           "mesh-vpn SSH path",
		Account:        "ops",
		AccountUID:     &pinnedUID,
		AccountShell:   "/bin/bash",
		Groups:         []string{"ssh-users"},
		AuthorizedKeys: []string{"SHA256:closure-key-01"},
	}
	emptyBase := contract.StateView{}
	validCreated := contract.StateView{
		Accounts: []contract.AccountEntry{
			{
				Name:           "ops",
				UID:            1002,
				GID:            1002,
				Home:           "/srv/accounts/ops",
				Shell:          "/bin/bash",
				Groups:         []string{"ssh-users"},
				AuthorizedKeys: []string{"SHA256:closure-key-01"},
			},
		},
	}
	repCreated, err := engine.CompareMatchDigest(emptyBase, validCreated, engine.MatchOptions{
		OS:              "linux",
		ProtectedAccess: newClosure,
	})
	if err != nil {
		t.Fatalf("CompareMatchDigest valid created closure account: %v", err)
	}
	if !repCreated.Matched {
		t.Fatalf("expected PASS for exact created closure account:\n%s", repCreated.Format())
	}

	createdNegatives := []struct {
		name   string
		mutate func(a *contract.AccountEntry)
	}{
		{
			name:   "uid mismatch",
			mutate: func(a *contract.AccountEntry) { a.UID = 1099 },
		},
		{
			name:   "root uid 0",
			mutate: func(a *contract.AccountEntry) { a.UID = 0 },
		},
		{
			name:   "shell mismatch",
			mutate: func(a *contract.AccountEntry) { a.Shell = "/bin/sh" },
		},
		{
			name:   "unlisted group",
			mutate: func(a *contract.AccountEntry) { a.Groups = append(a.Groups, "wheel") },
		},
		{
			name:   "unlisted authorized key",
			mutate: func(a *contract.AccountEntry) { a.AuthorizedKeys = append(a.AuthorizedKeys, "SHA256:rogue-key-99") },
		},
	}
	for _, tc := range createdNegatives {
		t.Run("created_"+tc.name, func(t *testing.T) {
			t.Parallel()
			cur := cloneStateView(validCreated)
			tc.mutate(&cur.Accounts[0])
			rep, err := engine.CompareMatchDigest(emptyBase, cur, engine.MatchOptions{
				OS:              "linux",
				ProtectedAccess: newClosure,
			})
			if err != nil {
				t.Fatalf("CompareMatchDigest: %v", err)
			}
			if rep.Matched {
				t.Fatalf("closure over-exempted %s on created account:\n%s", tc.name, rep.Format())
			}
		})
	}
}

func cloneStateView(v contract.StateView) contract.StateView {
	out := v
	out.Packages = append([]contract.PackageEntry(nil), v.Packages...)
	out.Accounts = make([]contract.AccountEntry, len(v.Accounts))
	for i, a := range v.Accounts {
		a.Groups = append([]string(nil), a.Groups...)
		a.AuthorizedKeys = append([]string(nil), a.AuthorizedKeys...)
		out.Accounts[i] = a
	}
	out.Groups = make([]contract.GroupEntry, len(v.Groups))
	for i, g := range v.Groups {
		g.Members = append([]string(nil), g.Members...)
		out.Groups[i] = g
	}
	out.Services = append([]contract.ServiceEntry(nil), v.Services...)
	out.Firewall.Rules = append([]contract.FirewallRule(nil), v.Firewall.Rules...)
	if v.SSH.Settings != nil {
		out.SSH.Settings = make(map[string]string, len(v.SSH.Settings))
		for k, val := range v.SSH.Settings {
			out.SSH.Settings[k] = val
		}
	}
	out.Files = append([]contract.FileEntry(nil), v.Files...)
	return out
}
