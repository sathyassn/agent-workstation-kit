package planner

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func build(t *testing.T, c Config, s Selectors) Plan {
	t.Helper()
	p, err := Build(t.Context(), c, s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func findUnit(t *testing.T, p Plan, id contract.UnitID) Unit {
	t.Helper()
	for _, u := range p.Units {
		if u.ID == id {
			return u
		}
	}
	t.Fatalf("missing unit %s", id)
	return Unit{}
}

func TestPresetMatrix(t *testing.T) {
	t.Parallel()
	r, err := loadRegistries()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range r.platforms.Platforms {
		for _, arch := range row.Architectures {
			for _, purpose := range []Purpose{Developer, AgentHost} {
				for _, tier := range []Tier{Minimal, Standard, Full} {
					for _, factor := range contract.AllFormFactors() {
						for _, topology := range contract.AllTopologies() {
							name := strings.Join([]string{row.ID, arch, string(purpose), string(tier), factor.String(), topology.String()}, "/")
							t.Run(name, func(t *testing.T) {
								p := build(t, Config{Purpose: purpose, Tier: tier, Topology: topology},
									Selectors{Platform: row.ID + "/" + arch, FormFactor: factor})
								if len(p.Units) != len(contract.AllUnitIDs()) || p.Digest == "" {
									t.Fatalf("incomplete plan for %s", name)
								}
								for _, u := range p.Units {
									if u.Outcome != nil && (*u.Outcome != contract.OutcomeSkipped || u.Reason == "") {
										t.Errorf("%s skipped without reason: %+v", u.ID, u)
									}
									if tier == Full {
										// Power is only for a Mac that stands in one place.
										feasible := u.Stage != nil &&
											(u.ID != contract.UnitBrowserTunnel || topology != contract.TopologySeparate) &&
											(u.ID != contract.UnitPower || factor == contract.FormFactorFixed)
										if feasible != (u.Outcome == nil) {
											t.Errorf("full feasibility for %s: selected=%t feasible=%t", u.ID, u.Outcome == nil, feasible)
										}
									}
								}
								if purpose == AgentHost && findUnit(t, p, contract.UnitResourceLimits).Outcome != nil {
									t.Error("agent-host is missing resource limits")
								}
								assertDependencyOrder(t, p)
							})
						}
					}
				}
			}
		}
	}
}

func TestPowerUnitNeedsAFixedMacWithAlwaysOnServices(t *testing.T) {
	t.Parallel()
	off := false
	on := true
	mac := Selectors{Platform: "macos-26", FormFactor: contract.FormFactorFixed}
	portable := Selectors{Platform: "macos-26", FormFactor: contract.FormFactorPortable}
	for name, tc := range map[string]struct {
		config    Config
		selectors Selectors
		reason    string
	}{
		"fixed agent host":     {Config{Purpose: AgentHost}, mac, ""},
		"services off":         {Config{Purpose: AgentHost, AlwaysOnServices: &off}, mac, "always_on_services is off"},
		"portable":             {Config{Purpose: AgentHost}, portable, "portable"},
		"portable, forced on":  {Config{Purpose: AgentHost, AlwaysOnServices: &on}, portable, "portable"},
		"linux":                {Config{Purpose: AgentHost}, Selectors{Platform: "ubuntu-24.04", FormFactor: contract.FormFactorFixed}, "Mac only"},
		"fixed developer Mac":  {Config{Purpose: Developer}, mac, "Outside the selected preset"},
		"removed by a person":  {Config{Purpose: AgentHost, Remove: []contract.UnitID{contract.UnitPower}}, mac, "Removed"},
		"added on a portable":  {Config{Purpose: Developer, Add: []contract.UnitID{contract.UnitPower}}, portable, "portable"},
		"added on a fixed Mac": {Config{Purpose: Developer, Add: []contract.UnitID{contract.UnitPower}}, mac, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := build(t, tc.config, tc.selectors)
			u := findUnit(t, p, contract.UnitPower)
			if (u.Outcome == nil) != (tc.reason == "") || !strings.Contains(u.Reason, tc.reason) {
				t.Fatalf("power = %+v, want reason %q", u, tc.reason)
			}
			data, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Decode(data); err != nil {
				t.Fatalf("the exported plan does not decode: %v", err)
			}
		})
	}
}

func TestColdStartDateIsCheckedAndNotInvented(t *testing.T) {
	t.Parallel()
	c, err := ReadConfig([]byte("[power]\ncold_start_confirmed = \"2026-12-01\"\n"))
	if err != nil || c.Power.ColdStartConfirmed != "2026-12-01" {
		t.Fatalf("ReadConfig = (%+v, %v)", c.Power, err)
	}
	c, err = ReadConfig(nil)
	if err != nil || c.Power.ColdStartConfirmed != "" {
		t.Fatalf("an empty configuration gives the date %q (%v)", c.Power.ColdStartConfirmed, err)
	}
	bad := Config{Power: PowerConfig{ColdStartConfirmed: "yesterday"}}
	if _, err := Build(t.Context(), bad, Selectors{Platform: "macos-26"}); !errors.Is(err, ErrInput) {
		t.Fatalf("Build with an invalid date = %v, want ErrInput", err)
	}
}

func TestConfigNamesTheGitIdentity(t *testing.T) {
	t.Parallel()
	c, err := ReadConfig([]byte("[git]\nname = \"Lab Agent\"\nemail = \"agent@example.com\"\n"))
	if want := (GitConfig{Name: "Lab Agent", Email: "agent@example.com"}); err != nil || c.Git != want {
		t.Fatalf("ReadConfig = (%+v, %v), want %+v", c.Git, err, want)
	}
	if _, err := ReadConfig([]byte("[git]\nuser = \"Lab Agent\"\n")); !errors.Is(err, ErrInput) {
		t.Fatalf("an unknown key under [git] = %v, want ErrInput", err)
	}
}

// No list of folders is not the same as an empty one.
func TestConfigNamesTheProjectFolders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"[workspace]\nroot = \"~/work\"\n", nil},
		{"[workspace]\nroot = \"~/work\"\nsubdirs = []\n", []string{}},
		{"[workspace]\nroot = \"~/work\"\nsubdirs = [\"a\", \"b/c\"]\n", []string{"a", "b/c"}},
	} {
		c, err := ReadConfig([]byte(tc.text))
		if err != nil || c.Workspace.Root != "~/work" || (c.Workspace.Subdirs == nil) != (tc.want == nil) || !slices.Equal(c.Workspace.Subdirs, tc.want) {
			t.Errorf("%s: read %#v, %v, want %#v", tc.text, c.Workspace, err, tc.want)
		}
	}
	if _, err := ReadConfig([]byte("[[workspace.repos]]\nname = \"lab\"\n")); !errors.Is(err, ErrInput) {
		t.Errorf("repositories = %v, want ErrInput: no command clones them yet", err)
	}
}

func assertDependencyOrder(t *testing.T, p Plan) {
	t.Helper()
	done := make(map[contract.UnitID]bool)
	for _, phase := range p.Phases {
		for _, id := range phase.Units {
			for _, dep := range findUnit(t, p, id).Depends {
				if !done[dep] {
					t.Errorf("%s scheduled ahead of %s", id, dep)
				}
			}
			if done[id] {
				t.Errorf("%s scheduled twice", id)
			}
			done[id] = true
		}
	}
	for _, u := range p.Units {
		if (u.Outcome == nil) != done[u.ID] {
			t.Errorf("stage membership does not match selection for %s", u.ID)
		}
	}
}

func TestFormFactorDefaultsAndSafetyFloor(t *testing.T) {
	t.Parallel()
	s := Selectors{Platform: "ubuntu-24.04", FormFactor: contract.FormFactorFixed}
	c := Config{Purpose: AgentHost}
	fixed := build(t, c, s)
	s.FormFactor = contract.FormFactorPortable
	portable := build(t, c, s)
	wantFixed := Settings{AlwaysOnServices: true, RemoteAccess: true, DiskEncryption: EncryptionWarn}
	// The agent-host purpose keeps incoming access on a portable workstation
	// (SPC-001 edge cases), so form factor changes four settings here, not five.
	wantPortable := Settings{RoamingFirewall: true, RemoteAccess: true, DiskEncryption: EncryptionRequired, SleepAwareBackups: true}
	if got := portable.Settings.Reasons[SettingRemote]; got != "The agent-host purpose keeps incoming access on portable workstations." {
		t.Errorf("portable agent-host remote-access reason = %q", got)
	}
	for _, pair := range [][2]Settings{{fixed.Settings, wantFixed}, {portable.Settings, wantPortable}} {
		got, want := pair[0], pair[1]
		if len(got.Reasons) != 5 {
			t.Errorf("reasons = %v", got.Reasons)
		}
		got.Reasons = nil
		if got.AlwaysOnServices != want.AlwaysOnServices || got.RoamingFirewall != want.RoamingFirewall ||
			got.RemoteAccess != want.RemoteAccess || got.DiskEncryption != want.DiskEncryption ||
			got.SleepAwareBackups != want.SleepAwareBackups {
			t.Errorf("defaults = %+v, want %+v", got, want)
		}
	}
	if len(portable.Warnings) != 1 || len(fixed.Warnings) != 0 || portable.Digest == fixed.Digest {
		t.Fatal("portable warning or digest is missing")
	}
	for _, u := range fixed.Units {
		if (u.Outcome == nil) != (findUnit(t, portable, u.ID).Outcome == nil) {
			t.Errorf("form factor changed selection for %s", u.ID)
		}
	}
	on := true
	c.RemoteAccess = &on
	if got := build(t, c, s).Settings; !got.RemoteAccess || got.Reasons[SettingRemote] != "Explicit planning configuration." {
		t.Errorf("override did not win: %+v", got)
	}
	c.DiskEncryption = EncryptionWarn
	if _, err := Build(t.Context(), c, s); !errors.Is(err, ErrInput) {
		t.Fatalf("portable encryption downgrade returned %v", err)
	}
}

func TestPortableRemoteAccessFollowsPurpose(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		purpose Purpose
		want    bool
		reason  string
	}{
		{Developer, false, "Incoming access defaults to off on portable workstations."},
		{AgentHost, true, "The agent-host purpose keeps incoming access on portable workstations."},
	} {
		t.Run(string(tc.purpose), func(t *testing.T) {
			p := build(t, Config{Purpose: tc.purpose}, Selectors{Platform: "ubuntu-24.04", FormFactor: contract.FormFactorPortable})
			if p.Settings.RemoteAccess != tc.want || p.Settings.Reasons[SettingRemote] != tc.reason {
				t.Errorf("remote access = %t (%q), want %t (%q)",
					p.Settings.RemoteAccess, p.Settings.Reasons[SettingRemote], tc.want, tc.reason)
			}
		})
	}
}

func TestPortableAgentHostKeepsDisarmGate(t *testing.T) {
	t.Parallel()
	// Remote desktop has no macOS unit, so the macOS cases add the VPN, which
	// waits for the disarm barrier on both platforms.
	for _, tc := range []struct {
		name     string
		platform string
		add      []contract.UnitID
		after    []contract.UnitID
	}{
		{"ubuntu-24.04", "ubuntu-24.04", nil, []contract.UnitID{contract.UnitRemoteDesktop}},
		{"ubuntu-24.04/vpn", "ubuntu-24.04", []contract.UnitID{contract.UnitVPN},
			[]contract.UnitID{contract.UnitRemoteDesktop, contract.UnitVPN}},
		{"macos-26", "macos-26", nil, nil},
		{"macos-26/vpn", "macos-26", []contract.UnitID{contract.UnitVPN}, []contract.UnitID{contract.UnitVPN}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := build(t, Config{Purpose: AgentHost, Add: tc.add},
				Selectors{Platform: tc.platform, FormFactor: contract.FormFactorPortable})
			if !p.Settings.RemoteAccess {
				t.Error("portable agent-host planned with remote access off")
			}
			disarm := -1
			for i, phase := range p.Phases {
				if phase.Gate != nil && *phase.Gate == GateDisarm {
					disarm = i
				}
			}
			if disarm < 1 {
				t.Fatal("missing disarm gate")
			}
			if gate := p.Phases[disarm]; gate.Outcome != nil {
				t.Fatalf("disarm gate skipped on a portable agent-host: %q", gate.Reason)
			}
			before := p.Phases[disarm-1]
			for _, id := range []contract.UnitID{contract.UnitFirewall, contract.UnitSSH} {
				if before.Stage == nil || *before.Stage != contract.StageRemote || !slices.Contains(before.Units, id) {
					t.Errorf("%s is not in the remote stage ahead of the disarm gate", id)
				}
			}
			var after []contract.UnitID
			if next := disarm + 1; next < len(p.Phases) && p.Phases[next].Stage != nil &&
				*p.Phases[next].Stage == contract.StageRemote {
				after = p.Phases[next].Units
			}
			if len(after) != len(tc.after) {
				t.Fatalf("units after the disarm gate = %v, want %v", after, tc.after)
			}
			for _, id := range tc.after {
				if !slices.Contains(after, id) || findUnit(t, p, id).Outcome != nil {
					t.Errorf("%s is not scheduled after the disarm gate: %v", id, after)
				}
			}
			assertDependencyOrder(t, p)
		})
	}
}

func TestDoctorOnlyRecoveryGate(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"ubuntu-24.04", "macos-26"} {
		for _, factor := range []contract.FormFactor{contract.FormFactorPortable, contract.FormFactorFixed} {
			t.Run(platform+"/"+factor.String(), func(t *testing.T) {
				p := build(t, Config{}, Selectors{
					Platform: platform, FormFactor: factor, Units: []contract.UnitID{contract.UnitDoctor},
				})
				for _, phase := range p.Phases {
					if phase.Gate == nil || *phase.Gate != GateRecovery {
						continue
					}
					if factor == contract.FormFactorPortable {
						if phase.Outcome != nil || !strings.Contains(phase.Reason, "disk encryption") ||
							strings.Contains(phase.Reason, "console recovery") {
							t.Errorf("want an active encryption-only recovery gate, got reason %q (skipped: %t)",
								phase.Reason, phase.Outcome != nil && *phase.Outcome == contract.OutcomeSkipped)
						}
					} else if phase.Outcome == nil || *phase.Outcome != contract.OutcomeSkipped {
						t.Error("want a skipped recovery gate on a fixed target")
					}
					return
				}
				t.Fatal("missing recovery gate")
			})
		}
	}
}

func TestDependencyClosureRemovalsAndTier(t *testing.T) {
	t.Parallel()
	mac := Selectors{Platform: "macos-26", Units: []contract.UnitID{contract.UnitShell}}
	p := build(t, Config{}, mac)
	if findUnit(t, p, contract.UnitPackagesUser).Outcome != nil ||
		findUnit(t, p, contract.UnitPackages).Outcome != nil ||
		findUnit(t, p, contract.UnitTools).Outcome == nil {
		t.Fatal("single-unit plan did not limit selection to the dependency closure")
	}
	assertDependencyOrder(t, p)
	c := Config{Add: []contract.UnitID{contract.UnitShell}, Remove: []contract.UnitID{contract.UnitPackagesUser}}
	for _, tier := range []Tier{Minimal, Full} {
		c.Tier = tier
		p = build(t, c, mac)
		shell := findUnit(t, p, contract.UnitShell)
		if shell.Outcome == nil || !strings.Contains(shell.Reason, "packages-user") {
			t.Errorf("%s shell resolution = %+v", tier, shell)
		}
		if findUnit(t, p, contract.UnitBaseline).Outcome == nil {
			t.Errorf("%s selected an orphan dependency", tier)
		}
	}
	p = build(t, Config{Tier: Minimal}, Selectors{Platform: "ubuntu-26.04"})
	if findUnit(t, p, contract.UnitRuntimes).Outcome != nil || findUnit(t, p, contract.UnitTools).Outcome == nil {
		t.Fatal("minimal preset did not keep core runtimes independent of the standard CLI tools")
	}
}

func TestPresetTierKeepsConfiguredAddition(t *testing.T) {
	t.Parallel()
	s := Selectors{Platform: "ubuntu-24.04"}
	unit := contract.UnitTools
	if findUnit(t, build(t, Config{Tier: Minimal}, s), unit).Outcome == nil {
		t.Fatalf("minimal preset already selects %s", unit)
	}
	for _, tier := range []Tier{Minimal, Full} {
		p := build(t, Config{Tier: tier, Add: []contract.UnitID{unit}}, s)
		if findUnit(t, p, unit).Outcome != nil {
			t.Errorf("%s preset dropped configured addition %s", tier, unit)
		}
	}
}

func TestTopologyRolesAndCapabilityGaps(t *testing.T) {
	t.Parallel()
	// Select SSH and the tunnel explicitly so the topology can be compared
	// under the same selected work.
	s := Selectors{Platform: "ubuntu-26.04", Units: []contract.UnitID{contract.UnitSSH, contract.UnitBrowserTunnel}}
	single := build(t, Config{Accounts: AccountNames{Setup: "operator"}}, s)
	a := single.Accounts
	if a.Admin != "operator" || a.Agent != "operator" || a.PackageOwner != "operator" ||
		!slices.Equal(a.People, []string{"operator"}) || !slices.Equal(a.SSH, a.People) ||
		a.ConductorBefore != "operator" || a.ConductorAfter != "operator" ||
		a.ResourceBoundary != AgentWorkSlice || a.Removal != RemoveNone ||
		findUnit(t, single, contract.UnitBrowserTunnel).Outcome != nil {
		t.Fatalf("single topology misresolved: %+v", a)
	}
	separate := build(t, Config{Topology: contract.TopologySeparate, Accounts: AccountNames{
		Setup: "operator", Agent: "agent", Admin: "admin", People: []string{"operator", "reviewer"},
	}}, s)
	a = separate.Accounts
	if a.Admin != "admin" || a.Agent != "agent" ||
		!slices.Equal(a.SSH, []string{"operator", "reviewer"}) ||
		a.ConductorBefore != "operator" || a.ConductorAfter != "agent" ||
		a.ResourceBoundary != AgentAccountSlice || a.Removal != RemoveKitCreated ||
		!slices.Equal(a.Protected, a.SSH) {
		t.Fatalf("separate topology misresolved: %+v", a)
	}
	tunnel := findUnit(t, separate, contract.UnitBrowserTunnel)
	if tunnel.Outcome == nil || !slices.Contains(separate.Gaps, Gap{Unit: tunnel.ID, Reason: tunnel.Reason}) {
		t.Fatalf("missing separate-account gap: %+v", tunnel)
	}
}

// TSK-046 AC-1 and AC-6: the standard tier selects agent placement; plan
// states the macOS gap, and in the single topology offers the shell hook
// with the reason it is off.
func TestAgentPlacementGaps(t *testing.T) {
	t.Parallel()
	const (
		macGap    = "macOS has no group memory ceiling. Agent placement sets the utility QoS and nice 5 only."
		singleGap = "The shell hook is off by default because your own shells share this account."
	)
	hasGap := func(p Plan, prefix string) bool {
		return slices.ContainsFunc(p.Gaps, func(g Gap) bool {
			return g.Unit == contract.UnitAgentPlacement && strings.HasPrefix(g.Reason, prefix)
		})
	}
	mac := build(t, Config{}, Selectors{Platform: "macos-26"})
	if findUnit(t, mac, contract.UnitAgentPlacement).Outcome != nil {
		t.Fatal("the standard tier does not select agent-placement")
	}
	if !hasGap(mac, macGap) || !hasGap(mac, singleGap) {
		t.Fatalf("macOS single-account gaps: %+v", mac.Gaps)
	}
	linux := build(t, Config{Topology: contract.TopologySeparate, Accounts: AccountNames{Setup: "operator", Agent: "agent"}},
		Selectors{Platform: "ubuntu-26.04"})
	if hasGap(linux, macGap) || hasGap(linux, singleGap) {
		t.Fatalf("Linux dedicated-account plan states placement gaps: %+v", linux.Gaps)
	}
}

// No preset selects the orca unit; a configuration adds it on a Mac.
func TestOrcaIsOptIn(t *testing.T) {
	t.Parallel()
	c, err := ReadConfig([]byte("add = ['orca']\n[orca]\nversion = '1.2.3'\nsha256 = 'abc'\nstart_at_login = false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Orca.Version != "1.2.3" || c.Orca.SHA256 != "abc" || c.Orca.StartAtLogin == nil || *c.Orca.StartAtLogin {
		t.Fatalf("[orca] settings %+v", c.Orca)
	}
	mac := Selectors{Platform: "macos-26"}
	for _, preset := range []Config{
		{Purpose: Developer},
		{Purpose: AgentHost, Accounts: AccountNames{Setup: "operator", Agent: "agent"}},
	} {
		if findUnit(t, build(t, preset, mac), contract.UnitOrca).Outcome == nil {
			t.Errorf("the %s preset selects orca", preset.Purpose)
		}
	}
	if findUnit(t, build(t, c, mac), contract.UnitOrca).Outcome != nil {
		t.Error("add = ['orca'] does not select it")
	}
}

func TestExportDigest(t *testing.T) {
	t.Parallel()
	a, err := ReadConfig([]byte("tier = 'minimal'\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ReadConfig([]byte("tier = 'minimal'\n# a comment\n"))
	if err != nil {
		t.Fatal(err)
	}
	s := Selectors{Platform: "ubuntu-24.04/arm64"}
	p, changed := build(t, a, s), build(t, b, s)
	if p.Digest == changed.Digest || p.InputDigests["config"] == changed.InputDigests["config"] {
		t.Fatal("source bytes are not bound to the plan digest")
	}
	if again := build(t, a, s); p.Digest != again.Digest {
		t.Fatal("same inputs produced a different digest")
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(data)
	if err != nil || got.Digest != p.Digest {
		t.Fatalf("decode canonical export: %v", err)
	}
	p.Settings.RemoteAccess = !p.Settings.RemoteAccess
	data, err = json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(data); !errors.Is(err, ErrInput) {
		t.Fatalf("changed contents accepted: %v", err)
	}
}

func TestUnsupportedTarget(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"ubuntu-22.04", "macos-26/amd64", "windows-11", "ubuntu-24.04/"} {
		t.Run(target, func(t *testing.T) {
			_, err := Build(t.Context(), Config{}, Selectors{Platform: target})
			if !errors.Is(err, platform.ErrUnsupported) {
				t.Errorf("unsupported target returned %v", err)
			}
		})
	}
}

func TestExportCannotChangeRootOrGatePolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		edit func(*Plan)
	}{
		{"root as user", func(p *Plan) {
			user := contract.PrivilegeUser
			p.Units[0].Privilege = &user
		}},
		{"missing gate", func(p *Plan) {
			p.Phases = p.Phases[1:]
		}},
		{"encryption downgrade", func(p *Plan) {
			p.Settings.DiskEncryption = EncryptionWarn
		}},
		{"terminal control characters", func(p *Plan) {
			p.Settings.Reasons[SettingPower] = "\x1b[2J"
		}},
		{"missing capability list", func(p *Plan) {
			p.Gaps = nil
		}},
		{"null dependency array", func(p *Plan) {
			p.Units[0].Depends = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := build(t, Config{}, Selectors{Platform: "ubuntu-24.04", FormFactor: contract.FormFactorPortable})
			tc.edit(&p)
			var err error
			p.Digest, err = p.digest()
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Decode(data); !errors.Is(err, ErrInput) {
				t.Fatalf("rehashed export bypassed the workflow policy: %v", err)
			}
		})
	}
}

func TestExportRejectsDuplicateKeys(t *testing.T) {
	t.Parallel()
	p := build(t, Config{}, Selectors{Platform: "ubuntu-24.04"})
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	duplicate := append([]byte(`{"schema_version":1,`), data[1:]...)
	if _, err := Decode(duplicate); !errors.Is(err, ErrInput) {
		t.Fatalf("duplicate JSON key accepted: %v", err)
	}
}

func TestSeparatePackageOwnerCannotBeAgent(t *testing.T) {
	t.Parallel()
	_, err := Build(t.Context(), Config{Topology: contract.TopologySeparate, Accounts: AccountNames{
		Agent: "agent", PackageOwner: "agent",
	}}, Selectors{Platform: "macos-26"})
	if !errors.Is(err, ErrInput) {
		t.Fatalf("agent can run package-owner duties: %v", err)
	}
}

func TestIndexingLinuxReasonClaimsNoCheck(t *testing.T) {
	t.Parallel()
	u := findUnit(t, build(t, Config{}, Selectors{Platform: "ubuntu-24.04"}), contract.UnitIndexing)
	if u.Outcome == nil || strings.Contains(u.Reason, "doctor") || !strings.Contains(u.Reason, "macOS") {
		t.Fatalf("Linux indexing unit = %+v, want skipped as macOS only, with no doctor check", u)
	}
}

// Every tier leaves the project folders out of the Mac search, and says who does it.
func TestIndexingOnAMac(t *testing.T) {
	t.Parallel()
	s := Selectors{Platform: "macos-26"}
	for _, purpose := range []Purpose{Developer, AgentHost} {
		for _, tier := range []Tier{Minimal, Standard, Full} {
			t.Run(string(purpose)+"/"+string(tier), func(t *testing.T) {
				p := build(t, Config{Purpose: purpose, Tier: tier}, s)
				u := findUnit(t, p, contract.UnitIndexing)
				if u.Outcome != nil {
					t.Fatalf("indexing is skipped for %s/%s on macOS: %+v", purpose, tier, u)
				}
				if !strings.Contains(u.Reason, "A person adds them in System Settings") {
					t.Errorf("indexing Reason = %q", u.Reason)
				}
				if !slices.ContainsFunc(p.Phases, func(phase Phase) bool { return slices.Contains(phase.Units, contract.UnitIndexing) }) {
					t.Error("no stage runs indexing")
				}
				optedOut := build(t, Config{Purpose: purpose, Tier: tier, Remove: []contract.UnitID{contract.UnitIndexing}}, s)
				ou := findUnit(t, optedOut, contract.UnitIndexing)
				if ou.Outcome == nil || *ou.Outcome != contract.OutcomeSkipped {
					t.Fatalf("indexing opt-out for %s/%s was not skipped: %+v", purpose, tier, ou)
				}
			})
		}
	}
}

func TestAgentPlacementSettingsPersistAndValidate(t *testing.T) {
	t.Parallel()
	s := Selectors{Platform: "ubuntu-24.04"}

	// Default single-account plan persists resolved default shell_hook=false.
	defSingle := build(t, Config{Topology: contract.TopologySingle}, s)
	if defSingle.AgentPlacement == nil || defSingle.AgentPlacement.ShellHook || defSingle.AgentPlacement.ShellHookExplicit || len(defSingle.AgentPlacement.Launchers) != 0 {
		t.Fatalf("default single AgentPlacement = %+v", defSingle.AgentPlacement)
	}
	if cfg := defSingle.AgentPlacementConfig(); cfg.ShellHook != nil || len(cfg.Launchers) != 0 {
		t.Fatalf("default single AgentPlacementConfig = %+v", cfg)
	}

	// Explicit overrides persist, bind to the digest, and round-trip through JSON Decode.
	on := true
	explicit := build(t, Config{
		Topology: contract.TopologySingle,
		AgentPlacement: AgentPlacementConfig{
			ShellHook: &on,
			Launchers: []string{"sync.service"},
		},
	}, s)
	if explicit.Digest == defSingle.Digest {
		t.Fatal("explicit agent-placement settings did not change plan digest")
	}
	if explicit.AgentPlacement == nil || !explicit.AgentPlacement.ShellHook || !explicit.AgentPlacement.ShellHookExplicit ||
		!slices.Equal(explicit.AgentPlacement.Launchers, []string{"sync.service"}) {
		t.Fatalf("explicit AgentPlacement = %+v", explicit.AgentPlacement)
	}
	raw, err := json.Marshal(explicit)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(raw)
	if err != nil {
		t.Fatalf("decode explicit plan: %v", err)
	}
	gotCfg := decoded.AgentPlacementConfig()
	if gotCfg.ShellHook == nil || !*gotCfg.ShellHook || !slices.Equal(gotCfg.Launchers, []string{"sync.service"}) {
		t.Fatalf("decoded AgentPlacementConfig = %+v", gotCfg)
	}

	// Explicit shell_hook=false on separate topology also persists.
	off := false
	sepOff := build(t, Config{
		Topology:       contract.TopologySeparate,
		AgentPlacement: AgentPlacementConfig{ShellHook: &off},
	}, s)
	if sepOff.AgentPlacement == nil || sepOff.AgentPlacement.ShellHook || !sepOff.AgentPlacement.ShellHookExplicit {
		t.Fatalf("separate explicit off AgentPlacement = %+v", sepOff.AgentPlacement)
	}

	// Tampered non-explicit shell_hook disagreeing with topology is rejected on Decode.
	bad := defSingle
	bad.AgentPlacement = &AgentPlacementSettings{ShellHook: true, ShellHookExplicit: false}
	bad.Digest, err = bad.digest()
	if err != nil {
		t.Fatal(err)
	}
	badRaw, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(badRaw); !errors.Is(err, ErrInput) {
		t.Fatalf("tampered default shell_hook accepted: %v", err)
	}

	// Duplicate launchers are rejected at build time.
	if _, err := Build(t.Context(), Config{
		AgentPlacement: AgentPlacementConfig{Launchers: []string{"sync.service", "sync.service"}},
	}, s); !errors.Is(err, ErrInput) {
		t.Fatalf("duplicate launchers accepted: %v", err)
	}
}
