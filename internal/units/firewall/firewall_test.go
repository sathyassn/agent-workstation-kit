package firewall_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

func sha256Digest(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

type fakeStateProvider struct {
	name  contract.StateProviderName
	state map[contract.StateKey]contract.State
}

func newFakeProvider(name contract.StateProviderName, initKey contract.StateKey, initVal contract.State) *fakeStateProvider {
	return &fakeStateProvider{
		name:  name,
		state: map[contract.StateKey]contract.State{initKey: initVal},
	}
}

func (p *fakeStateProvider) Name() contract.StateProviderName { return p.name }

func (p *fakeStateProvider) Read(_ context.Context, key contract.StateKey) (contract.State, error) {
	return p.state[key], nil
}

func (p *fakeStateProvider) Write(_ context.Context, key contract.StateKey, want contract.State) error {
	p.state[key] = want
	return nil
}

func (p *fakeStateProvider) Snapshot(_ context.Context) (contract.Snapshot, error) {
	var parts []string
	for k, v := range p.state {
		parts = append(parts, string(k)+"="+v.Value)
	}
	return contract.Snapshot{Provider: p.name, Data: []byte(strings.Join(parts, "\n"))}, nil
}

func (p *fakeStateProvider) Restore(_ context.Context, s contract.Snapshot) error {
	next := map[contract.StateKey]contract.State{}
	for _, line := range strings.Split(string(s.Data), "\n") {
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			next[contract.StateKey(k)] = contract.State{Value: v}
		}
	}
	p.state = next
	return nil
}

type fakeDeadMan struct{ armed bool }

func (d *fakeDeadMan) IsArmed(context.Context) (bool, error) { return d.armed, nil }

type fakeHost struct {
	osName   string
	lan      []string
	mesh     []string
	files    map[string][]byte
	dirs     map[string]bool
	services map[string]firewall.ServiceStatus
	ufw      *fakeStateProvider
	appfw    *fakeStateProvider
	deadMan  *fakeDeadMan
}

func (h *fakeHost) OS() string                                       { return h.osName }
func (h *fakeHost) LANInterfaces(context.Context) ([]string, error)  { return h.lan, nil }
func (h *fakeHost) MeshInterfaces(context.Context) ([]string, error) { return h.mesh, nil }
func (h *fakeHost) UFWProvider() contract.StateProvider              { return h.ufw }
func (h *fakeHost) AppFirewallProvider() contract.StateProvider      { return h.appfw }
func (h *fakeHost) DeadMan() firewall.DeadManGate {
	if h.deadMan == nil {
		return nil
	}
	return h.deadMan
}

func (h *fakeHost) ReadFile(_ context.Context, path string) (firewall.FileState, error) {
	data, ok := h.files[path]
	if !ok {
		return firewall.FileState{Exists: false}, nil
	}
	return firewall.FileState{Exists: true, Regular: true, Mode: 0o644, Data: bytes.Clone(data)}, nil
}

func (h *fakeHost) DirExists(_ context.Context, dir string) (bool, error) {
	return h.dirs[dir], nil
}

func (h *fakeHost) ServiceState(_ context.Context, name string) (firewall.ServiceStatus, error) {
	return h.services[name], nil
}

type fakeTx struct {
	host     *fakeHost
	declared map[string]bool
	keys     map[contract.StateKey]bool
	backups  map[contract.BackupRef][]byte
	changes  []contract.AppliedChange
	seq      int
}

var (
	_ contract.Tx           = (*fakeTx)(nil)
	_ firewall.BackupReader = (*fakeTx)(nil)
)

func newFakeTx(h *fakeHost, desc contract.Description) *fakeTx {
	dec := map[string]bool{}
	for _, p := range desc.OwnedPaths {
		dec[p] = true
	}
	keys := map[contract.StateKey]bool{}
	for _, k := range desc.OwnedStateKeys {
		keys[k] = true
	}
	return &fakeTx{
		host:     h,
		declared: dec,
		keys:     keys,
		backups:  map[contract.BackupRef][]byte{},
	}
}

func (f *fakeTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := f.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (f *fakeTx) WriteFile(_ context.Context, path string, data []byte, _ fs.FileMode, _ contract.Owner) error {
	if !f.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	f.seq++
	ref := contract.BackupRef(fmt.Sprintf("bak-%d:%s", f.seq, path))
	action := contract.ActionCreate
	var before contract.Digest
	if orig, ok := f.host.files[path]; ok {
		f.backups[ref] = bytes.Clone(orig)
		before = sha256Digest(orig)
		action = contract.ActionReplace
	}
	f.host.files[path] = bytes.Clone(data)
	f.changes = append(f.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: path,
			Action: action,
			Before: before,
			After:  sha256Digest(data),
			Risk:   contract.RiskMedium,
		},
		Backup: ref,
	})
	return nil
}

func (f *fakeTx) Remove(_ context.Context, path string) error {
	if !f.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	delete(f.host.files, path)
	return nil
}

func (f *fakeTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if !f.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	if err := p.Write(ctx, key, want); err != nil {
		return fmt.Errorf("write state %s: %w", key, err)
	}
	f.changes = append(f.changes, contract.AppliedChange{
		Change: contract.Change{Target: string(key), Action: contract.ActionSet, Risk: contract.RiskHigh},
	})
	return nil
}

func (f *fakeTx) Service(_ context.Context, want contract.ServiceState) error {
	key := contract.StateKey("service:" + want.Name)
	if !f.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	f.host.services[want.Name] = firewall.ServiceStatus{Enabled: want.Enabled, Running: want.Running}
	f.changes = append(f.changes, contract.AppliedChange{
		Change: contract.Change{Target: string(key), Action: contract.ActionSet, Risk: contract.RiskMedium},
	})
	return nil
}

func (f *fakeTx) Emit(contract.Event) {}

func (f *fakeTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return errors.New("not implemented")
}

func (f *fakeTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return errors.New("not implemented")
}

func (f *fakeTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return errors.New("not implemented")
}

func (f *fakeTx) Package(context.Context, contract.PackageState) error {
	return errors.New("not implemented")
}

func (f *fakeTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("not implemented")
}

func (f *fakeTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("not implemented")
}

func (f *fakeTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func TestParseConfigValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		raw       map[contract.ConfigKey]string
		mesh      []string
		wantField contract.ConfigKey
	}{
		{
			name:      "invalid mdns value",
			raw:       map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "sometimes"},
			wantField: firewall.ConfigKeyMDNS,
		},
		{
			name:      "on-interfaces with empty list",
			raw:       map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on-interfaces"},
			wantField: firewall.ConfigKeyMDNSInterfaces,
		},
		{
			name: "on-interfaces with tailscale0",
			raw: map[contract.ConfigKey]string{
				firewall.ConfigKeyMDNS:           "on-interfaces",
				firewall.ConfigKeyMDNSInterfaces: "eth0,tailscale0",
			},
			mesh:      []string{"tailscale0"},
			wantField: firewall.ConfigKeyMDNSInterfaces,
		},
		{
			name: "on-interfaces with custom mesh interface",
			raw: map[contract.ConfigKey]string{
				firewall.ConfigKeyMDNS:           "on-interfaces",
				firewall.ConfigKeyMDNSInterfaces: "mesh0",
				firewall.ConfigKeyMeshInterface:  "mesh0",
			},
			wantField: firewall.ConfigKeyMDNSInterfaces,
		},
		{
			name: "interfaces set when mdns is off",
			raw: map[contract.ConfigKey]string{
				firewall.ConfigKeyMDNS:           "off",
				firewall.ConfigKeyMDNSInterfaces: "eth0",
			},
			wantField: firewall.ConfigKeyMDNSInterfaces,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := firewall.ParseConfig(tc.raw, tc.mesh)
			if !errors.Is(err, firewall.ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
			var ve *firewall.ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
			}
			if ve.Field != tc.wantField {
				t.Fatalf("ValidationError.Field = %q, want %q", ve.Field, tc.wantField)
			}
			if !strings.Contains(err.Error(), string(tc.wantField)) {
				t.Fatalf("error %q does not name field path %q", err.Error(), tc.wantField)
			}
		})
	}
}

func TestLinuxMDNSAllModesVerifyDriftAndExactRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	origAvahi := []byte("[server]\nuse-ipv4=yes\n\n[publish]\npublish-workstation=yes\n")
	origUFW, err := firewall.EncodeUFWState(firewall.UFWState{
		AllowedInterfaces:    []string{"eth0"},
		DeniedMeshInterfaces: []string{},
	})
	if err != nil {
		t.Fatalf("EncodeUFWState: %v", err)
	}

	modes := []struct {
		name         string
		cfg          map[contract.ConfigKey]string
		wantAllow    []string
		wantAvahiRun bool
	}{
		{
			name:         "off",
			cfg:          map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "off"},
			wantAllow:    nil,
			wantAvahiRun: false,
		},
		{
			name:         "on",
			cfg:          map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on"},
			wantAllow:    []string{"eth0", "wlan0"},
			wantAvahiRun: true,
		},
		{
			name: "on-interfaces",
			cfg: map[contract.ConfigKey]string{
				firewall.ConfigKeyMDNS:           "on-interfaces",
				firewall.ConfigKeyMDNSInterfaces: "eth0",
			},
			wantAllow:    []string{"eth0"},
			wantAvahiRun: true,
		},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &fakeHost{
				osName:   "linux",
				lan:      []string{"eth0", "wlan0"},
				mesh:     []string{"tailscale0"},
				files:    map[string][]byte{firewall.AvahiConfigPath: bytes.Clone(origAvahi)},
				dirs:     map[string]bool{"/etc/avahi": true},
				services: map[string]firewall.ServiceStatus{firewall.AvahiServiceName: {Enabled: true, Running: true}},
				ufw:      newFakeProvider(contract.ProviderUFW, firewall.StateKeyUFWMDNS, origUFW),
				deadMan:  &fakeDeadMan{armed: false},
			}
			unit := firewall.New(h)
			in := contract.Inputs{
				Platform: contract.PlatformFacts{OS: "linux"},
				Config:   tc.cfg,
			}

			desc, err := unit.Describe(ctx)
			if err != nil {
				t.Fatalf("Describe: %v", err)
			}
			plan, err := unit.Plan(ctx, in)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}

			// Dead-man timer not armed -> Apply MUST fail closed with ErrDeadManNotArmed.
			tx := newFakeTx(h, desc)
			if err := unit.Apply(ctx, tx, plan); !errors.Is(err, firewall.ErrDeadManNotArmed) {
				t.Fatalf("Apply without armed dead-man timer = %v, want ErrDeadManNotArmed", err)
			}

			// Arm dead-man timer and Apply.
			h.deadMan.armed = true
			if err := unit.Apply(ctx, tx, plan); err != nil {
				t.Fatalf("Apply: %v", err)
			}

			// Verify passes immediately after apply.
			res, err := unit.Verify(ctx, plan)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Outcome != contract.OutcomeVerified {
				t.Fatalf("Verify outcome = %q, checks = %+v", res.Outcome, res.Checks)
			}

			// Check live avahi file has publish-workstation=no and preserves unrelated keys.
			gotAvahi := h.files[firewall.AvahiConfigPath]
			if !bytes.Contains(gotAvahi, []byte("use-ipv4=yes")) {
				t.Fatalf("lost unrelated key use-ipv4=yes in:\n%s", gotAvahi)
			}
			avahiSt := firewall.InspectAvahiConfig(gotAvahi)
			if avahiSt.PublishWorkstation != "no" {
				t.Fatalf("publish-workstation = %q, want no", avahiSt.PublishWorkstation)
			}
			if h.services[firewall.AvahiServiceName].Running != tc.wantAvahiRun {
				t.Fatalf("avahi running = %t, want %t", h.services[firewall.AvahiServiceName].Running, tc.wantAvahiRun)
			}

			// For mdns=on, adding a new LAN interface after apply must be reported as drift.
			if tc.name == "on" {
				h.lan = append(h.lan, "eth1")
				driftRes, err := unit.Verify(ctx, plan)
				if err != nil {
					t.Fatalf("Verify with added LAN iface: %v", err)
				}
				if driftRes.Outcome != contract.OutcomeFailed {
					t.Fatalf("expected OutcomeFailed for post-apply LAN drift, got %q", driftRes.Outcome)
				}
				h.lan = []string{"eth0", "wlan0"}
			}

			// Revert restores UFW, avahi-daemon.conf, and avahi-daemon state byte-for-byte.
			receipt := contract.Receipt{
				RunID:   contract.RunID(plan.ID),
				Unit:    unit.ID(),
				Changes: tx.changes,
			}
			if err := unit.Revert(ctx, tx, receipt); err != nil {
				t.Fatalf("Revert: %v", err)
			}
			if !bytes.Equal(h.files[firewall.AvahiConfigPath], origAvahi) {
				t.Fatalf("reverted avahi-daemon.conf mismatch:\ngot:  %q\nwant: %q", h.files[firewall.AvahiConfigPath], origAvahi)
			}
			restoredUFW, _ := h.ufw.Read(ctx, firewall.StateKeyUFWMDNS)
			if restoredUFW.Value != origUFW.Value {
				t.Fatalf("reverted UFW state = %q, want %q", restoredUFW.Value, origUFW.Value)
			}
			if !h.services[firewall.AvahiServiceName].Enabled || !h.services[firewall.AvahiServiceName].Running {
				t.Fatalf("reverted avahi service = %+v, want enabled+running", h.services[firewall.AvahiServiceName])
			}
		})
	}
}

func TestMacOSMDNSAllModesAndExactRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	origState, err := firewall.EncodeAppFirewallState(firewall.AppFirewallState{
		StealthMode:          false,
		AllowBonjourIncoming: true,
	})
	if err != nil {
		t.Fatalf("EncodeAppFirewallState: %v", err)
	}

	cases := []struct {
		name        string
		cfg         map[contract.ConfigKey]string
		wantStealth bool
		wantAllow   bool
		wantGapText string
	}{
		{
			name:        "off",
			cfg:         map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "off"},
			wantStealth: true,
			wantAllow:   false,
			wantGapText: "mDNSResponder",
		},
		{
			name:        "on",
			cfg:         map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on"},
			wantStealth: false,
			wantAllow:   true,
			wantGapText: "mDNSResponder",
		},
		{
			name: "on-interfaces behaves as on with gap",
			cfg: map[contract.ConfigKey]string{
				firewall.ConfigKeyMDNS:           "on-interfaces",
				firewall.ConfigKeyMDNSInterfaces: "en0",
			},
			wantStealth: false,
			wantAllow:   true,
			wantGapText: "behaves as on",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := &fakeHost{
				osName:  "macos",
				mesh:    []string{"utun4"},
				appfw:   newFakeProvider(contract.ProviderAppFirewall, firewall.StateKeyAppFirewallMDNS, origState),
				deadMan: &fakeDeadMan{armed: true},
			}
			unit := firewall.New(h)
			in := contract.Inputs{
				Platform: contract.PlatformFacts{OS: "macos"},
				Config:   tc.cfg,
			}

			rep, err := unit.Explain(ctx, in)
			if err != nil {
				t.Fatalf("Explain: %v", err)
			}
			joinedGaps := strings.Join(rep.Gaps, "\n")
			if !strings.Contains(joinedGaps, tc.wantGapText) {
				t.Fatalf("expected gap containing %q, got %v", tc.wantGapText, rep.Gaps)
			}

			desc, err := unit.Describe(ctx)
			if err != nil {
				t.Fatalf("Describe: %v", err)
			}
			plan, err := unit.Plan(ctx, in)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			tx := newFakeTx(h, desc)
			if err := unit.Apply(ctx, tx, plan); err != nil {
				t.Fatalf("Apply: %v", err)
			}

			rawAfter, _ := h.appfw.Read(ctx, firewall.StateKeyAppFirewallMDNS)
			after, err := firewall.DecodeAppFirewallState(rawAfter)
			if err != nil {
				t.Fatalf("DecodeAppFirewallState: %v", err)
			}
			if after.StealthMode != tc.wantStealth || after.AllowBonjourIncoming != tc.wantAllow {
				t.Fatalf("macOS AppFirewall = %+v, want stealth=%t allow=%t", after, tc.wantStealth, tc.wantAllow)
			}

			res, err := unit.Verify(ctx, plan)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Outcome != contract.OutcomeVerified {
				t.Fatalf("Verify outcome = %q, checks = %+v", res.Outcome, res.Checks)
			}

			receipt := contract.Receipt{
				RunID:   contract.RunID(plan.ID),
				Unit:    unit.ID(),
				Changes: tx.changes,
			}
			if err := unit.Revert(ctx, tx, receipt); err != nil {
				t.Fatalf("Revert: %v", err)
			}
			rawRestored, _ := h.appfw.Read(ctx, firewall.StateKeyAppFirewallMDNS)
			if rawRestored.Value != origState.Value {
				t.Fatalf("reverted macOS AppFirewall = %q, want %q", rawRestored.Value, origState.Value)
			}
		})
	}
}

func TestDefaultOffAndPlanExplanation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	preset, err := firewall.PresetDefaults()
	if err != nil {
		t.Fatalf("PresetDefaults: %v", err)
	}
	if preset.MDNS != firewall.MDNSOff {
		t.Fatalf("default mdns = %q, want off", preset.MDNS)
	}
	if !strings.Contains(strings.ToLower(preset.StopsWorking), "printer") || !strings.Contains(preset.StopsWorking, "AirPlay") {
		t.Fatalf("StopsWorking missing expected discovery notice: %q", preset.StopsWorking)
	}

	h := &fakeHost{
		osName:   "linux",
		lan:      []string{"eth0"},
		mesh:     []string{"tailscale0"},
		files:    map[string][]byte{},
		dirs:     map[string]bool{"/etc/avahi": true},
		services: map[string]firewall.ServiceStatus{},
	}
	unit := firewall.New(h)
	rep, err := unit.Explain(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if !rep.Setting.IsDefault || rep.Setting.Value != firewall.MDNSOff || rep.Setting.Reason == "" || rep.Setting.SourceRef == "" {
		t.Fatalf("unexpected default setting summary: %+v", rep.Setting)
	}
}

func TestDoctorApprovedAndUnexplained5353Fails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	unscopedUFW, err := firewall.EncodeUFWState(firewall.UFWState{
		AllowedInterfaces:    []string{},
		DeniedMeshInterfaces: []string{"tailscale0"},
		UnscopedMDNSOpen:     true,
	})
	if err != nil {
		t.Fatalf("EncodeUFWState: %v", err)
	}
	h := &fakeHost{
		osName:   "linux",
		lan:      []string{"eth0"},
		mesh:     []string{"tailscale0"},
		files:    map[string][]byte{firewall.AvahiConfigPath: firewall.RenderAvahiConfig(nil, nil, []string{"tailscale0"})},
		dirs:     map[string]bool{"/etc/avahi": true},
		services: map[string]firewall.ServiceStatus{firewall.AvahiServiceName: {Enabled: false, Running: false}},
		ufw:      newFakeProvider(contract.ProviderUFW, firewall.StateKeyUFWMDNS, unscopedUFW),
	}
	cfg, err := firewall.ParseConfig(nil, h.mesh)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	rep, err := firewall.CheckDoctor(ctx, h, cfg)
	if err != nil {
		t.Fatalf("CheckDoctor: %v", err)
	}
	if rep.Approved || rep.OK() {
		t.Fatalf("expected doctor to FAIL on unexplained 5353/udp rule, got %+v", rep)
	}

	// Removing the unexplained 5353/udp rule makes doctor approve firewall.mdns=off.
	cleanUFW, _ := firewall.EncodeUFWState(firewall.UFWState{
		AllowedInterfaces:    []string{},
		DeniedMeshInterfaces: []string{"tailscale0"},
	})
	_ = h.ufw.Write(ctx, firewall.StateKeyUFWMDNS, cleanUFW)
	rep2, err := firewall.CheckDoctor(ctx, h, cfg)
	if err != nil {
		t.Fatalf("CheckDoctor clean: %v", err)
	}
	if !rep2.Approved || !rep2.OK() {
		t.Fatalf("expected doctor Approved=true, got %+v", rep2)
	}
}

func TestJourneyLinuxOnInterfacesPreviewApplyRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	origAvahi := []byte("[server]\nallow-interfaces=wlan0\n[publish]\npublish-workstation=yes\n")
	origUFW, _ := firewall.EncodeUFWState(firewall.UFWState{
		AllowedInterfaces:    []string{},
		DeniedMeshInterfaces: []string{"tailscale0"},
	})
	h := &fakeHost{
		osName:   "linux",
		lan:      []string{"eth0", "wlan0"},
		mesh:     []string{"tailscale0"},
		files:    map[string][]byte{firewall.AvahiConfigPath: bytes.Clone(origAvahi)},
		dirs:     map[string]bool{"/etc/avahi": true},
		services: map[string]firewall.ServiceStatus{firewall.AvahiServiceName: {Enabled: false, Running: false}},
		ufw:      newFakeProvider(contract.ProviderUFW, firewall.StateKeyUFWMDNS, origUFW),
		deadMan:  &fakeDeadMan{armed: true},
	}

	unit := firewall.New(h)
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyMDNS:           "on-interfaces",
			firewall.ConfigKeyMDNSInterfaces: "eth0",
		},
	}

	// 1. Preview shows eth0 allowed and wlan0 + tailscale0 staying off.
	rep, err := unit.Explain(ctx, in)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	joinedNotes := strings.Join(rep.Notes, "\n")
	if !strings.Contains(joinedNotes, "wlan0") || !strings.Contains(joinedNotes, "tailscale0") {
		t.Fatalf("Explain notes should state wlan0 and tailscale0 stay off: %v", rep.Notes)
	}
	desc, err := unit.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	plan, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// 2. Apply & Verify.
	tx := newFakeTx(h, desc)
	if err := unit.Apply(ctx, tx, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	res, err := unit.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// 3. Post-apply edit drift refusal test before clean revert.
	appliedBytes := bytes.Clone(h.files[firewall.AvahiConfigPath])
	h.files[firewall.AvahiConfigPath] = append(bytes.Clone(appliedBytes), []byte("# person edit\n")...)
	receipt := contract.Receipt{
		RunID:   contract.RunID(plan.ID),
		Unit:    unit.ID(),
		Changes: tx.changes,
	}
	if err := unit.Revert(ctx, tx, receipt); !errors.Is(err, firewall.ErrPlanDrifted) {
		t.Fatalf("expected ErrPlanDrifted on post-apply avahi edit, got %v", err)
	}

	// Restore exact applied bytes and confirm clean Revert restores originals.
	h.files[firewall.AvahiConfigPath] = appliedBytes
	if err := unit.Revert(ctx, tx, receipt); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if !bytes.Equal(h.files[firewall.AvahiConfigPath], origAvahi) {
		t.Fatalf("avahi not restored byte-for-byte")
	}
}
