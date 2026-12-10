package firewall_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

func sha256Digest(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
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
	osName       string
	lan          []string
	mesh         []string
	listeners    []firewall.UDPListener
	files        map[string][]byte
	dirs         map[string]bool
	services     map[string]firewall.ServiceStatus
	ufw          *fakeStateProvider
	appfw        *fakeStateProvider
	remoteAccess bool
	deadMan      *fakeDeadMan
}

func (h *fakeHost) OS() string                                       { return h.osName }
func (h *fakeHost) LANInterfaces(context.Context) ([]string, error)  { return h.lan, nil }
func (h *fakeHost) MeshInterfaces(context.Context) ([]string, error) { return h.mesh, nil }
func (h *fakeHost) UDP5353Listeners(context.Context) ([]firewall.UDPListener, error) {
	return h.listeners, nil
}
func (h *fakeHost) UFWProvider() contract.StateProvider         { return h.ufw }
func (h *fakeHost) AppFirewallProvider() contract.StateProvider { return h.appfw }
func (h *fakeHost) RemoteAccessEnabled(context.Context) (bool, error) {
	return h.remoteAccess, nil
}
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

// SetState mirrors engine/tx.go: prefixes target with provider name, stores
// durable snapshot bytes under BackupRef, and records After digest.
func (f *fakeTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if !f.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	snap, err := p.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("snapshot %s: %w", key, err)
	}
	f.seq++
	target := string(p.Name()) + ":" + string(key)
	ref := contract.BackupRef(fmt.Sprintf("state-%d:%s", f.seq, target))
	f.backups[ref] = bytes.Clone(snap.Data)
	if err := p.Write(ctx, key, want); err != nil {
		return fmt.Errorf("write state %s: %w", key, err)
	}
	f.changes = append(f.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: target,
			Action: contract.ActionSet,
			After:  sha256Digest([]byte(want.Value)),
			Risk:   contract.RiskHigh,
		},
		Backup: ref,
	})
	return nil
}

func (f *fakeTx) Service(_ context.Context, want contract.ServiceState) error {
	key := contract.StateKey("service:" + want.Name)
	if !f.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	prevBytes, err := firewall.EncodeServiceStatus(f.host.services[want.Name])
	if err != nil {
		return err
	}
	wantBytes, err := firewall.EncodeServiceStatus(firewall.ServiceStatus{Enabled: want.Enabled, Running: want.Running})
	if err != nil {
		return err
	}
	f.seq++
	target := "unit-masks:" + string(key)
	ref := contract.BackupRef(fmt.Sprintf("svc-%d:%s", f.seq, target))
	f.backups[ref] = prevBytes
	f.host.services[want.Name] = firewall.ServiceStatus{Enabled: want.Enabled, Running: want.Running}
	f.changes = append(f.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: target,
			Action: contract.ActionSet,
			After:  sha256Digest(wantBytes),
			Risk:   contract.RiskMedium,
		},
		Backup: ref,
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
			name:      "explicit empty mdns value",
			raw:       map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: ""},
			wantField: firewall.ConfigKeyMDNS,
		},
		{
			name:      "explicit whitespace mdns value",
			raw:       map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "   "},
			wantField: firewall.ConfigKeyMDNS,
		},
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
				osName:       "linux",
				lan:          []string{"eth0", "wlan0"},
				mesh:         []string{"tailscale0"},
				files:        map[string][]byte{firewall.AvahiConfigPath: bytes.Clone(origAvahi)},
				dirs:         map[string]bool{"/etc/avahi": true},
				services:     map[string]firewall.ServiceStatus{firewall.AvahiServiceName: {Enabled: true, Running: true}},
				ufw:          newFakeProvider(contract.ProviderUFW, firewall.StateKeyUFWMDNS, origUFW),
				remoteAccess: true,
				deadMan:      &fakeDeadMan{armed: false},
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

			// Revert via a FRESH firewall.New(h) instance (no in-memory snapshot map)
			// using an engine-generated RunID restores UFW, avahi, and service byte-for-byte.
			freshUnit := firewall.New(h)
			receipt := contract.Receipt{
				RunID:   contract.RunID("engine-generated-run-42"),
				Unit:    freshUnit.ID(),
				Changes: tx.changes,
			}
			if err := freshUnit.Revert(ctx, tx, receipt); err != nil {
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

func TestRealEngineApplyAndCrossInstanceRevertWithLiveStateDriftCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}

	origState, err := firewall.EncodeAppFirewallState(firewall.AppFirewallState{
		StealthMode:          false,
		AllowBonjourIncoming: true,
	})
	if err != nil {
		t.Fatalf("EncodeAppFirewallState: %v", err)
	}
	appfw := newFakeProvider(contract.ProviderAppFirewall, firewall.StateKeyAppFirewallMDNS, origState)
	h := &fakeHost{
		osName:       "macos",
		mesh:         []string{"utun4"},
		appfw:        appfw,
		remoteAccess: true,
		deadMan:      &fakeDeadMan{armed: true},
	}

	unit := firewall.New(h)
	plan, err := unit.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos"},
		Config:   map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "off"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	if err := os.MkdirAll(journalDir, 0o700); err != nil {
		t.Fatalf("mkdir journal: %v", err)
	}

	table := platformtest.NewProcessTable("boot-tsk038")
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeRoot,
		Containment: platformtest.NewContainment(table),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-tsk038"}},
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderAppFirewall: appfw,
		},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Apply(ctx, unit, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}

	// Read the real receipt written by engine.Engine (with engine's own RunID
	// and provider-prefixed Target "app-firewall:app-firewall:mdns").
	receiptEntries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(receiptEntries) != 1 {
		t.Fatalf("expected 1 receipt, got %v err=%v", receiptEntries, err)
	}
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", receiptEntries[0].Name())) //nolint:gosec // test reads receipt under t.TempDir()
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	if len(receipt.Changes) != 1 {
		t.Fatalf("expected 1 state change in receipt, got %+v", receipt.Changes)
	}

	// Build a BackupReader backed by the real engine backup file on disk.
	ch := receipt.Changes[0]
	backupParts := strings.SplitN(string(ch.Backup), ":", 2)
	if len(backupParts) != 2 {
		t.Fatalf("unexpected backup ref %q", ch.Backup)
	}
	backupFile := filepath.Join(journalDir, "backups", backupParts[0], backupParts[1])
	snapBytes, err := os.ReadFile(backupFile) //nolint:gosec // test reads engine backup under t.TempDir()
	if err != nil {
		t.Fatalf("read engine backup %s: %v", backupFile, err)
	}

	desc, err := unit.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	revertTx := newFakeTx(h, desc)
	revertTx.backups[ch.Backup] = snapBytes

	// Mutate live AppFirewall state after apply -> Revert MUST fail closed with ErrPlanDrifted.
	appliedState, _ := appfw.Read(ctx, firewall.StateKeyAppFirewallMDNS)
	driftedState, _ := firewall.EncodeAppFirewallState(firewall.AppFirewallState{
		StealthMode:          true,
		AllowBonjourIncoming: true,
	})
	_ = appfw.Write(ctx, firewall.StateKeyAppFirewallMDNS, driftedState)

	freshUnit := firewall.New(h)
	if err := freshUnit.Revert(ctx, revertTx, receipt); !errors.Is(err, firewall.ErrPlanDrifted) {
		t.Fatalf("Revert with drifted live AppFirewall state = %v, want ErrPlanDrifted", err)
	}

	// Restore exact applied state and confirm freshUnit.Revert restores origState cleanly.
	_ = appfw.Write(ctx, firewall.StateKeyAppFirewallMDNS, appliedState)
	if err := freshUnit.Revert(ctx, revertTx, receipt); err != nil {
		t.Fatalf("cross-instance Revert from real engine receipt: %v", err)
	}
	restored, _ := appfw.Read(ctx, firewall.StateKeyAppFirewallMDNS)
	if restored.Value != origState.Value {
		t.Fatalf("restored AppFirewall = %q, want %q", restored.Value, origState.Value)
	}
}

func TestStaleNetworkFactsAndTimerFreePolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	origUFW, _ := firewall.EncodeUFWState(firewall.UFWState{
		AllowedInterfaces:    []string{},
		DeniedMeshInterfaces: []string{"tailscale0"},
	})
	h := &fakeHost{
		osName:       "linux",
		lan:          []string{"eth0"},
		mesh:         []string{"tailscale0"},
		files:        map[string][]byte{firewall.AvahiConfigPath: []byte("[server]\n[publish]\n")},
		dirs:         map[string]bool{"/etc/avahi": true},
		services:     map[string]firewall.ServiceStatus{firewall.AvahiServiceName: {Enabled: false, Running: false}},
		ufw:          newFakeProvider(contract.ProviderUFW, firewall.StateKeyUFWMDNS, origUFW),
		remoteAccess: true,
		deadMan:      nil, // no timer configured while remoteAccess=true
	}
	unit := firewall.New(h)
	desc, _ := unit.Describe(ctx)
	plan, err := unit.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config:   map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// 1. RemoteAccess=true with DeadMan=nil MUST fail closed with ErrDeadManNotArmed.
	tx := newFakeTx(h, desc)
	if err := unit.Apply(ctx, tx, plan); !errors.Is(err, firewall.ErrDeadManNotArmed) {
		t.Fatalf("Apply with remoteAccess=true and nil DeadMan = %v, want ErrDeadManNotArmed", err)
	}

	// 2. Explicit remoteAccess=false allows timer-free apply, BUT stale LAN change
	// between Plan and Apply MUST fail closed with ErrPlanDrifted.
	h.remoteAccess = false
	h.lan = []string{"eth0", "eth1"}
	if err := unit.Apply(ctx, tx, plan); !errors.Is(err, firewall.ErrPlanDrifted) {
		t.Fatalf("Apply after LAN changed since Plan = %v, want ErrPlanDrifted", err)
	}

	// 3. With unchanged LAN and remoteAccess=false, Apply succeeds cleanly.
	h.lan = []string{"eth0"}
	if err := unit.Apply(ctx, tx, plan); err != nil {
		t.Fatalf("Apply with remoteAccess=false and matching LAN: %v", err)
	}

	// 4. Under on-interfaces=eth0, adding an unlisted LAN interface (wlan0) and
	// re-planning must produce a distinct Plan.ID so it cannot overwrite the
	// first plan's topology snapshot in the cache.
	planA, err := unit.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyMDNS:           "on-interfaces",
			firewall.ConfigKeyMDNSInterfaces: "eth0",
		},
	})
	if err != nil {
		t.Fatalf("Plan A: %v", err)
	}
	h.lan = []string{"eth0", "wlan0"}
	planB, err := unit.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyMDNS:           "on-interfaces",
			firewall.ConfigKeyMDNSInterfaces: "eth0",
		},
	})
	if err != nil {
		t.Fatalf("Plan B: %v", err)
	}
	if planA.ID == planB.ID {
		t.Fatalf("expected distinct Plan.ID after topology change, both were %s", planA.ID)
	}
	if err := unit.Apply(ctx, tx, planA); !errors.Is(err, firewall.ErrPlanDrifted) {
		t.Fatalf("Apply stale planA after planB = %v, want ErrPlanDrifted", err)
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
				osName:       "macos",
				mesh:         []string{"utun4"},
				listeners:    []firewall.UDPListener{{Process: "mDNSResponder", Address: "*:5353"}},
				appfw:        newFakeProvider(contract.ProviderAppFirewall, firewall.StateKeyAppFirewallMDNS, origState),
				remoteAccess: true,
				deadMan:      &fakeDeadMan{armed: true},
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
				RunID:   contract.RunID("engine-run-mac"),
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

func TestDoctorApprovedAndUnexplainedLiveUDP5353FailsBothOSes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Linux: clean UFW/avahi config, BUT an unexplained live UDP 5353 listener fails doctor.
	cleanUFW, _ := firewall.EncodeUFWState(firewall.UFWState{
		AllowedInterfaces:    []string{},
		DeniedMeshInterfaces: []string{"tailscale0"},
	})
	linuxHost := &fakeHost{
		osName:    "linux",
		lan:       []string{"eth0"},
		mesh:      []string{"tailscale0"},
		listeners: []firewall.UDPListener{{Process: "rogue-mdns", Address: "0.0.0.0:5353"}},
		files:     map[string][]byte{firewall.AvahiConfigPath: firewall.RenderAvahiConfig(nil, nil, []string{"tailscale0"})},
		dirs:      map[string]bool{"/etc/avahi": true},
		services:  map[string]firewall.ServiceStatus{firewall.AvahiServiceName: {Enabled: false, Running: false}},
		ufw:       newFakeProvider(contract.ProviderUFW, firewall.StateKeyUFWMDNS, cleanUFW),
	}
	cfg, err := firewall.ParseConfig(nil, linuxHost.mesh)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	rep, err := firewall.CheckDoctor(ctx, linuxHost, cfg)
	if err != nil {
		t.Fatalf("CheckDoctor Linux live listener: %v", err)
	}
	if rep.Approved || rep.OK() {
		t.Fatalf("expected Linux doctor to FAIL on unexplained live UDP 5353 listener, got %+v", rep)
	}
	// Stopping the rogue listener approves firewall.mdns=off.
	linuxHost.listeners = nil
	rep2, err := firewall.CheckDoctor(ctx, linuxHost, cfg)
	if err != nil || !rep2.Approved || !rep2.OK() {
		t.Fatalf("expected Linux doctor Approved=true after stopping listener, got rep=%+v err=%v", rep2, err)
	}

	// 2. macOS: clean Application Firewall, mDNSResponder alone passes, but an
	// unexplained second live UDP 5353 listener fails doctor.
	cleanMac, _ := firewall.EncodeAppFirewallState(firewall.AppFirewallState{
		StealthMode:          true,
		AllowBonjourIncoming: false,
	})
	macHost := &fakeHost{
		osName: "macos",
		listeners: []firewall.UDPListener{
			{Process: "mDNSResponder", Address: "*:5353"},
			{Process: "custom-mdns-daemon", Address: "0.0.0.0:5353"},
		},
		appfw: newFakeProvider(contract.ProviderAppFirewall, firewall.StateKeyAppFirewallMDNS, cleanMac),
	}
	macCfg, _ := firewall.ParseConfig(nil, nil)
	macRep, err := firewall.CheckDoctor(ctx, macHost, macCfg)
	if err != nil {
		t.Fatalf("CheckDoctor macOS live listener: %v", err)
	}
	if macRep.Approved || macRep.OK() {
		t.Fatalf("expected macOS doctor to FAIL on unexplained live UDP 5353 listener, got %+v", macRep)
	}
	macHost.listeners = []firewall.UDPListener{{Process: "mDNSResponder", Address: "*:5353"}}
	macRep2, err := firewall.CheckDoctor(ctx, macHost, macCfg)
	if err != nil || !macRep2.Approved || !macRep2.OK() {
		t.Fatalf("expected macOS doctor Approved=true with only mDNSResponder, got rep=%+v err=%v", macRep2, err)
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
		osName:       "linux",
		lan:          []string{"eth0", "wlan0"},
		mesh:         []string{"tailscale0"},
		files:        map[string][]byte{firewall.AvahiConfigPath: bytes.Clone(origAvahi)},
		dirs:         map[string]bool{"/etc/avahi": true},
		services:     map[string]firewall.ServiceStatus{firewall.AvahiServiceName: {Enabled: false, Running: false}},
		ufw:          newFakeProvider(contract.ProviderUFW, firewall.StateKeyUFWMDNS, origUFW),
		remoteAccess: true,
		deadMan:      &fakeDeadMan{armed: true},
	}

	unit := firewall.New(h)
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config: map[contract.ConfigKey]string{
			firewall.ConfigKeyMDNS:           "on-interfaces",
			firewall.ConfigKeyMDNSInterfaces: "eth0",
		},
	}

	// 1. Preview shows eth0 allowed, tailscale0 denied, wlan0 staying off, and
	// explicit Plan.Changes for both /etc/avahi/avahi-daemon.conf and ufw:mdns.
	rep, err := unit.Explain(ctx, in)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if len(rep.AllowedInterfaces) != 1 || rep.AllowedInterfaces[0] != "eth0" {
		t.Fatalf("Explain AllowedInterfaces = %v, want [eth0]", rep.AllowedInterfaces)
	}
	if len(rep.DeniedMeshInterfaces) != 1 || rep.DeniedMeshInterfaces[0] != "tailscale0" {
		t.Fatalf("Explain DeniedMeshInterfaces = %v, want [tailscale0]", rep.DeniedMeshInterfaces)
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
	var sawAvahiReplace, sawUFWSet bool
	for _, ch := range plan.Changes {
		if ch.Target == firewall.AvahiConfigPath && ch.Action == contract.ActionReplace {
			sawAvahiReplace = true
		}
		if ch.Target == string(firewall.StateKeyUFWMDNS) && ch.Action == contract.ActionSet {
			sawUFWSet = true
		}
	}
	if !sawAvahiReplace || !sawUFWSet {
		t.Fatalf("Plan.Changes must preview both Avahi replace and UFW set, got %+v", plan.Changes)
	}
	// Emit operator-visible AC-6 preview transcript for the -v test log.
	t.Logf("PREVIEW plan=%s unit=%s mdns=%s allowed_interfaces=%v denied_mesh=%v", plan.ID, plan.Unit, rep.Setting.Value, rep.AllowedInterfaces, rep.DeniedMeshInterfaces)
	for _, note := range rep.Notes {
		t.Logf("PREVIEW NOTE: %s", note)
	}
	for _, ch := range plan.Changes {
		t.Logf("PREVIEW CHANGE: target=%s action=%s risk=%s", ch.Target, ch.Action, ch.Risk)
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
	t.Logf("APPLIED & VERIFIED outcome=%s ufw=%s avahi_allow=%v", res.Outcome, h.ufw.state[firewall.StateKeyUFWMDNS].Value, firewall.InspectAvahiConfig(h.files[firewall.AvahiConfigPath]).AllowInterfaces)

	// 3. Post-apply edit drift refusal test before clean revert.
	appliedBytes := bytes.Clone(h.files[firewall.AvahiConfigPath])
	h.files[firewall.AvahiConfigPath] = append(bytes.Clone(appliedBytes), []byte("# person edit\n")...)
	receipt := contract.Receipt{
		RunID:   contract.RunID("engine-run-journey"),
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
