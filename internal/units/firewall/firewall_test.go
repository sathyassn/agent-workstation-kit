package firewall_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

type fakeInspector struct {
	id       platform.ProcessIdentity
	deadPIDs map[int]bool
}

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(_ context.Context, id platform.ProcessIdentity) (bool, error) {
	if f.deadPIDs != nil && f.deadPIDs[id.PID] {
		return false, nil
	}
	return true, nil
}

type fakeDeadMan struct {
	proof         firewall.DeadManArmProof
	bootID        string
	expectedRunID contract.RunID
	recoveryClaim firewall.DeadManRecoveryClaim
	earlierBoot   bool
	consoleOnly   bool
}

func (d *fakeDeadMan) ArmProof(context.Context) (firewall.DeadManArmProof, error) {
	return d.proof, nil
}
func (d *fakeDeadMan) CurrentBootID(context.Context) (string, error) { return d.bootID, nil }
func (d *fakeDeadMan) ExpectedRunID(context.Context) (contract.RunID, error) {
	if d.expectedRunID != "" {
		return d.expectedRunID, nil
	}
	return d.proof.RunID, nil
}
func (d *fakeDeadMan) RecoveryClaim(_ context.Context, _ contract.RunID) (firewall.DeadManRecoveryClaim, error) {
	return d.recoveryClaim, nil
}
func (d *fakeDeadMan) EarlierBootArmed(context.Context) (bool, error) { return d.earlierBoot, nil }
func (d *fakeDeadMan) ConsoleOnly(context.Context) (bool, error)      { return d.consoleOnly, nil }

type fakeUFW struct {
	snap          firewall.UFWSnapshot
	applies       int
	failApplyOnce bool
	onApply       func(context.Context) error
}

func (f *fakeUFW) Read(context.Context) (firewall.UFWSnapshot, error) {
	s := f.snap
	s.MDNSInterfaces = slices.Clone(s.MDNSInterfaces)
	return s, nil
}

func (f *fakeUFW) Apply(ctx context.Context, snap firewall.UFWSnapshot) error {
	f.applies++
	if f.onApply != nil {
		if err := f.onApply(ctx); err != nil {
			return err
		}
	}
	if f.failApplyOnce {
		f.failApplyOnce = false
		return errors.New("injected UFW apply failure")
	}
	snap.MDNSInterfaces = slices.Clone(snap.MDNSInterfaces)
	f.snap = snap
	return nil
}

type fakeAvahi struct {
	snap           firewall.AvahiSnapshot
	applies        int
	reloads        int
	failReloadOnce bool
}

func (f *fakeAvahi) Read(context.Context) (firewall.AvahiSnapshot, error) { return f.snap, nil }
func (f *fakeAvahi) Apply(_ context.Context, snap firewall.AvahiSnapshot) error {
	f.applies++
	f.snap = snap
	return nil
}
func (f *fakeAvahi) Reload(context.Context) error {
	if f.failReloadOnce {
		f.failReloadOnce = false
		return errors.New("injected avahi reload failure")
	}
	f.reloads++
	return nil
}

type fakeAppFW struct {
	snap    firewall.AppFirewallSnapshot
	applies int
}

func (f *fakeAppFW) Read(context.Context) (firewall.AppFirewallSnapshot, error) { return f.snap, nil }
func (f *fakeAppFW) Apply(_ context.Context, snap firewall.AppFirewallSnapshot) error {
	f.applies++
	f.snap = snap
	return nil
}

// rootedHost reads declared paths under the test root, as the engine does.
type rootedHost struct {
	*firewall.OSHost
	root string
}

func (h *rootedHost) ReadFile(ctx context.Context, path string) (firewall.FileState, error) {
	return h.OSHost.ReadFile(ctx, filepath.Join(h.root, path))
}

type revertTx struct {
	root          string
	declared      map[string]bool
	backups       map[contract.BackupRef][]byte
	modes         map[contract.BackupRef]fs.FileMode
	owners        map[contract.BackupRef]contract.Owner
	writtenOwners map[string]contract.Owner
	events        []contract.Event
}

type runIDTx struct {
	*revertTx
	runID contract.RunID
}

func (r *runIDTx) RunID() contract.RunID { return r.runID }

var (
	_ contract.Tx               = (*revertTx)(nil)
	_ firewall.BackupReader     = (*revertTx)(nil)
	_ firewall.BackupMetaReader = (*revertTx)(nil)
	_ firewall.RunIDProvider    = (*runIDTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}
func (r *revertTx) BackupMode(ref contract.BackupRef) (fs.FileMode, bool) {
	m, ok := r.modes[ref]
	return m, ok
}
func (r *revertTx) BackupOwner(ref contract.BackupRef) (contract.Owner, bool) {
	o, ok := r.owners[ref]
	return o, ok
}
func (r *revertTx) resolve(path string) string {
	if r.root == "" {
		return path
	}
	return filepath.Join(r.root, path)
}
func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	realPath := r.resolve(path)
	if err := os.WriteFile(realPath, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(realPath, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if r.writtenOwners == nil {
		r.writtenOwners = make(map[string]contract.Owner)
	}
	r.writtenOwners[path] = owner
	return nil
}
func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if err := os.Remove(r.resolve(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}
func (r *revertTx) Emit(e contract.Event) { r.events = append(r.events, e) }
func (r *revertTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return errors.New("not implemented")
}
func (r *revertTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return errors.New("not implemented")
}
func (r *revertTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return errors.New("not implemented")
}
func (r *revertTx) Package(context.Context, contract.PackageState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Service(context.Context, contract.ServiceState) error {
	return errors.New("not implemented")
}
func (r *revertTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("not implemented")
}
func (r *revertTx) SetState(ctx context.Context, p contract.StateProvider, k contract.StateKey, want contract.State) error {
	if err := p.Write(ctx, k, want); err != nil {
		return fmt.Errorf("set state %s: %w", k, err)
	}
	return nil
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func loadVerifiedReceiptAndBackups(t *testing.T, journalDir, root string, desc contract.Description) (contract.Receipt, *revertTx) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected receipts, got %v err=%v", entries, err)
	}
	var receipt contract.Receipt
	found := false
	for _, ent := range entries {
		raw, err := os.ReadFile(filepath.Join(journalDir, "receipts", ent.Name())) //nolint:gosec // temp receipt
		if err != nil {
			t.Fatalf("read receipt: %v", err)
		}
		var cand contract.Receipt
		if err := json.Unmarshal(raw, &cand); err != nil {
			t.Fatalf("unmarshal receipt: %v", err)
		}
		if cand.Outcome == contract.OutcomeVerified {
			receipt = cand
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no verified receipt found")
	}

	backupDir := filepath.Join(journalDir, "backups", string(receipt.RunID))
	rawManifest, err := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // temp manifest
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest engine.Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}

	rtx := &revertTx{
		root:     root,
		declared: make(map[string]bool, len(desc.OwnedPaths)),
		backups:  make(map[contract.BackupRef][]byte, len(manifest.Entries)+len(manifest.States)),
		modes:    make(map[contract.BackupRef]fs.FileMode, len(manifest.Entries)),
		owners:   make(map[contract.BackupRef]contract.Owner, len(manifest.Entries)),
	}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, ent := range manifest.Entries {
		if ent.Data == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(backupDir, ent.Data)) //nolint:gosec // temp file backup
		if err != nil {
			t.Fatalf("read file backup %s: %v", ent.Data, err)
		}
		for _, ch := range receipt.Changes {
			if ch.Target == ent.Path && ch.Backup != "" {
				rtx.backups[ch.Backup] = b
				rtx.modes[ch.Backup] = ent.Mode
				rtx.owners[ch.Backup] = contract.Owner{UID: ent.UID, GID: ent.GID}
			}
		}
	}
	for _, st := range manifest.States {
		if st.Data == "" {
			continue
		}
		snapBytes, err := os.ReadFile(filepath.Join(backupDir, st.Data)) //nolint:gosec // temp state backup
		if err != nil {
			t.Fatalf("read state backup %s: %v", st.Data, err)
		}
		for _, ch := range receipt.Changes {
			if ch.Action == contract.ActionSet && strings.HasPrefix(ch.Target, string(st.Provider)+":") {
				rtx.backups[ch.Backup] = snapBytes
			}
		}
	}
	return receipt, rtx
}

func TestConfigParsingAndMDNSValidation(t *testing.T) {
	t.Parallel()

	// Work default: mdns=off, ssh.port=22, remote_access=on.
	cfg, nonDef, err := firewall.ParseConfig(firewall.OSLinux, nil)
	if err != nil {
		t.Fatalf("ParseConfig(default): %v", err)
	}
	if cfg.MDNS != firewall.MDNSOff || cfg.SSHPort != 22 || !cfg.RemoteAccess || len(nonDef) != 0 {
		t.Fatalf("unexpected defaults: cfg=%+v nonDef=%v", cfg, nonDef)
	}
	notices := strings.Join(firewall.PlanNotices(cfg), "\n")
	if !strings.Contains(notices, "printer") || !strings.Contains(notices, "AirPlay") {
		t.Fatalf("mdns=off notice missing discovery impact: %s", notices)
	}

	// Valid on-interfaces.
	cfgIf, nonDefIf, err := firewall.ParseConfig(firewall.OSLinux, map[contract.ConfigKey]string{
		firewall.ConfigKeyMDNS:           "on-interfaces",
		firewall.ConfigKeyMDNSInterfaces: "wlan0, eth0",
	})
	if err != nil {
		t.Fatalf("ParseConfig(on-interfaces): %v", err)
	}
	if !slices.Equal(cfgIf.MDNSInterfaces, []string{"eth0", "wlan0"}) || len(nonDefIf) != 2 {
		t.Fatalf("unexpected on-interfaces parse: cfg=%+v nonDef=%v", cfgIf, nonDefIf)
	}

	// Refusals with field paths (TSK-038 AC-1).
	for _, tc := range []struct {
		name string
		raw  map[contract.ConfigKey]string
		want string
	}{
		{"invalid_mdns", map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "maybe"}, "firewall.mdns"},
		{"empty_on_interfaces", map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on-interfaces"}, "firewall.mdns_interfaces"},
		{"ifaces_with_off", map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "off", firewall.ConfigKeyMDNSInterfaces: "eth0"}, "firewall.mdns_interfaces"},
		{"mesh_iface_in_mdns", map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on-interfaces", firewall.ConfigKeyMDNSInterfaces: "eth0,tailscale0"}, "firewall.mdns_interfaces"},
		{"unknown_key", map[contract.ConfigKey]string{"firewall.bogus": "1"}, "firewall.bogus"},
	} {
		_, _, err := firewall.ParseConfig(firewall.OSLinux, tc.raw)
		if !errors.Is(err, firewall.ErrInvalidConfig) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got err=%v, want ErrInvalidConfig naming %q", tc.name, err, tc.want)
		}
	}
}

func TestAvahiConfigRenderAndCheck(t *testing.T) {
	t.Parallel()
	orig := []byte("# avahi\n[server]\nuse-ipv4=yes\ndeny-interfaces=docker0,virbr0\nallow-interfaces=eth0,tailscale0\n[publish]\npublish-workstation=yes\n")

	// mdns=off preserves operator deny-interfaces (docker0,virbr0) while appending tailscale0,
	// removes allow-interfaces, and sets publish-workstation=no.
	offBytes := firewall.RenderAvahiConfig(orig, firewall.MDNSOff, nil, "tailscale0")
	if issues := firewall.CheckAvahiConfig(offBytes, firewall.MDNSOff, nil, "tailscale0"); len(issues) != 0 {
		t.Fatalf("CheckAvahiConfig(off): %v\n%s", issues, offBytes)
	}
	if !strings.Contains(string(offBytes), "use-ipv4=yes") {
		t.Fatalf("unrelated line lost:\n%s", offBytes)
	}
	if !strings.Contains(string(offBytes), "deny-interfaces=docker0,virbr0,tailscale0") {
		t.Fatalf("operator deny-interfaces not preserved:\n%s", offBytes)
	}

	// mdns=on with empty discovered LAN interfaces omits allow-interfaces cleanly.
	onEmpty := firewall.RenderAvahiConfig(orig, firewall.MDNSOn, nil, "tailscale0")
	if issues := firewall.CheckAvahiConfig(onEmpty, firewall.MDNSOn, nil, "tailscale0"); len(issues) != 0 {
		t.Fatalf("CheckAvahiConfig(on empty): %v\n%s", issues, onEmpty)
	}

	// mdns=on-interfaces sets allow-interfaces=eth0,wlan0 and preserves operator deny-interfaces.
	onBytes := firewall.RenderAvahiConfig(orig, firewall.MDNSOnInterfaces, []string{"wlan0", "eth0"}, "tailscale0")
	if issues := firewall.CheckAvahiConfig(onBytes, firewall.MDNSOnInterfaces, []string{"eth0", "wlan0"}, "tailscale0"); len(issues) != 0 {
		t.Fatalf("CheckAvahiConfig(on-interfaces): %v\n%s", issues, onBytes)
	}
	// Idempotent second render.
	onBytes2 := firewall.RenderAvahiConfig(onBytes, firewall.MDNSOnInterfaces, []string{"eth0", "wlan0"}, "tailscale0")
	if !bytes.Equal(onBytes, onBytes2) {
		t.Fatalf("RenderAvahiConfig not idempotent:\n1:\n%s\n2:\n%s", onBytes, onBytes2)
	}
}

func TestDeadManGatesAndMeshVPNPreservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	avahiPath := filepath.Join(tmp, "avahi-daemon.conf")
	if err := os.WriteFile(avahiPath, []byte("[server]\n[publish]\n"), 0o644); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write avahi: %v", err)
	}

	ufw := &fakeUFW{snap: firewall.UFWSnapshot{Version: 1, Enabled: false}}
	avahi := &fakeAvahi{snap: firewall.AvahiSnapshot{Version: 1, Enabled: true, Active: true}}

	// 1. Missing tx.RunID() fails closed with ErrDeadManRequired even when timer arm matches ExpectedRunID.
	dm := &fakeDeadMan{
		proof:         firewall.DeadManArmProof{RunID: "run-fw-1", BootID: "boot-1", Acknowledged: true},
		bootID:        "boot-1",
		expectedRunID: "run-fw-1",
	}
	host := firewall.NewOSHost(firewall.OSLinux,
		firewall.WithAvahiConfigPath(avahiPath),
		firewall.WithDeadManStatus(dm),
		firewall.WithUFWController(ufw),
		firewall.WithAvahiController(avahi),
		firewall.WithMeshVPNProof(firewall.MeshVPNProof{Proven: true, Interface: "tailscale0", Port: 22}),
	)
	u := firewall.New(host)
	plan, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	// Blocking 1: Plan() directly surfaces mDNS default reason, source, and discovery impact.
	foundMDNSNotice := false
	for _, ch := range plan.Changes {
		if ch.Action == contract.ActionNone &&
			strings.Contains(ch.Target, "registry/presets.toml") &&
			strings.Contains(ch.Target, "AirPlay") {
			foundMDNSNotice = true
		}
	}
	if !foundMDNSNotice {
		t.Fatalf("expected Plan.Changes to surface mDNS default reason/source/impact, got %+v", plan.Changes)
	}
	if err := u.Apply(ctx, &revertTx{declared: map[string]bool{avahiPath: true}}, plan); !errors.Is(err, firewall.ErrDeadManRequired) {
		t.Fatalf("Apply without tx.RunID() = %v, want ErrDeadManRequired", err)
	}
	if ufw.applies != 0 || avahi.applies != 0 {
		t.Fatalf("mutated state despite missing tx.RunID(): ufw=%d avahi=%d", ufw.applies, avahi.applies)
	}

	// 2. Another run on same boot is refused with zero mutations.
	if err := u.Apply(ctx, &runIDTx{revertTx: &revertTx{declared: map[string]bool{avahiPath: true}}, runID: "run-other"}, plan); !errors.Is(err, firewall.ErrDeadManRequired) {
		t.Fatalf("Apply(another run, same boot) = %v, want ErrDeadManRequired", err)
	}

	// 3. remote_access=off without DeadManConsoleOnly() blocks Plan and refuses Apply.
	dmNoConsole := &fakeDeadMan{bootID: "boot-1", consoleOnly: false}
	uNoConsole := firewall.New(firewall.NewOSHost(firewall.OSLinux,
		firewall.WithAvahiConfigPath(avahiPath),
		firewall.WithDeadManStatus(dmNoConsole),
		firewall.WithUFWController(ufw),
		firewall.WithAvahiController(avahi),
	))
	inConsole := contract.Inputs{Config: map[contract.ConfigKey]string{firewall.ConfigKeyRemoteAccess: "off"}}
	planNC, err := uNoConsole.Plan(ctx, inConsole)
	if err != nil {
		t.Fatalf("Plan(no console): %v", err)
	}
	if len(planNC.BlockedBy) == 0 {
		t.Fatal("expected blocker when remote_access=off without consoleOnly")
	}
	if err := uNoConsole.Apply(ctx, &revertTx{declared: map[string]bool{avahiPath: true}}, planNC); !errors.Is(err, firewall.ErrDeadManRequired) {
		t.Fatalf("Apply(no console) = %v, want ErrDeadManRequired", err)
	}

	// 4. Mesh-VPN preservation: Apply refuses if ssh.port mismatches proven mesh-VPN port.
	planWrongPort, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{firewall.ConfigKeySSHPort: "2222"}})
	if err != nil {
		t.Fatalf("Plan(wrong port): %v", err)
	}
	if err := u.Apply(ctx, &runIDTx{revertTx: &revertTx{declared: map[string]bool{avahiPath: true}}, runID: "run-fw-1"}, planWrongPort); !errors.Is(err, firewall.ErrMeshListenerSevered) {
		t.Fatalf("Apply(severing proven mesh SSH port) = %v, want ErrMeshListenerSevered", err)
	}
	if ufw.applies != 0 {
		t.Fatalf("UFW mutated despite ErrMeshListenerSevered: %d", ufw.applies)
	}

	// 5. Revert refuses wrong r.Unit, refuses UFW backup that severs proven mesh-VPN SSH,
	// and honours run-bound DeadManRecoveryClaim on earlier boot.
	if err := u.Revert(ctx, &revertTx{}, contract.Receipt{Unit: contract.UnitSSH, RunID: "run-fw-1"}); !errors.Is(err, firewall.ErrInvalidConfig) {
		t.Fatalf("Revert(wrong unit) = %v, want ErrInvalidConfig", err)
	}
	badUFWSnap, _ := json.Marshal(firewall.UFWSnapshot{Version: 1, Enabled: true, DefaultIncoming: "deny", MeshSSHAllowed: false})
	badRec := contract.Receipt{
		Unit:  contract.UnitFirewall,
		RunID: "run-fw-1",
		Changes: []contract.AppliedChange{
			{Change: contract.Change{Target: string(contract.ProviderUFW) + ":" + string(firewall.StateKeyUFW), Action: contract.ActionSet}, Backup: "b-ufw"},
		},
	}
	if err := u.Revert(ctx, &revertTx{backups: map[contract.BackupRef][]byte{"b-ufw": badUFWSnap}}, badRec); !errors.Is(err, firewall.ErrMeshListenerSevered) {
		t.Fatalf("Revert(severing mesh SSH) = %v, want ErrMeshListenerSevered", err)
	}

	// 5b. Blocking 2: Revert verifies state snapshot digest (ErrChecksumMismatch),
	// live state drift (ErrPlanDrifted), and fails closed on unknown state target!
	corruptRec := contract.Receipt{
		Unit:  contract.UnitFirewall,
		RunID: "run-fw-1",
		Changes: []contract.AppliedChange{
			{Change: contract.Change{Target: string(contract.ProviderUFW) + ":" + string(firewall.StateKeyUFW), Action: contract.ActionSet, Before: "deadbeef"}, Backup: "b-ufw"},
		},
	}
	if err := u.Revert(ctx, &revertTx{backups: map[contract.BackupRef][]byte{"b-ufw": badUFWSnap}}, corruptRec); !errors.Is(err, firewall.ErrChecksumMismatch) {
		t.Fatalf("Revert(state snapshot checksum mismatch) = %v, want ErrChecksumMismatch", err)
	}
	driftRec := contract.Receipt{
		Unit:  contract.UnitFirewall,
		RunID: "run-fw-1",
		Changes: []contract.AppliedChange{
			{Change: contract.Change{Target: string(contract.ProviderUFW) + ":" + string(firewall.StateKeyUFW), Action: contract.ActionSet, After: "wrong-after-digest"}, Backup: "b-ufw"},
		},
	}
	if err := u.Revert(ctx, &revertTx{backups: map[contract.BackupRef][]byte{"b-ufw": badUFWSnap}}, driftRec); !errors.Is(err, firewall.ErrPlanDrifted) {
		t.Fatalf("Revert(live state drifted) = %v, want ErrPlanDrifted", err)
	}
	unknownStateRec := contract.Receipt{
		Unit:  contract.UnitFirewall,
		RunID: "run-fw-1",
		Changes: []contract.AppliedChange{
			{Change: contract.Change{Target: "unknown:firewall.unknown", Action: contract.ActionSet}, Backup: "b-unk"},
		},
	}
	if err := u.Revert(ctx, &revertTx{backups: map[contract.BackupRef][]byte{"b-unk": []byte("{}")}}, unknownStateRec); !errors.Is(err, firewall.ErrInvalidConfig) {
		t.Fatalf("Revert(unknown state target) = %v, want ErrInvalidConfig", err)
	}

	// 5c. Revert restores UFW when ONLY DefaultOutgoing differs (deny -> allow -> deny).
	ufwOut := &fakeUFW{snap: firewall.UFWSnapshot{
		Version:         1,
		Enabled:         true,
		DefaultIncoming: "deny",
		DefaultOutgoing: "allow",
		DefaultRouted:   "deny",
		MeshSSHAllowed:  true,
		MeshInterface:   "tailscale0",
		SSHPort:         22,
		MDNSInterfaces:  []string{},
	}}
	wantDenyOut, _ := json.Marshal(firewall.UFWSnapshot{
		Version:         1,
		Enabled:         true,
		DefaultIncoming: "deny",
		DefaultOutgoing: "deny",
		DefaultRouted:   "deny",
		MeshSSHAllowed:  true,
		MeshInterface:   "tailscale0",
		SSHPort:         22,
		MDNSInterfaces:  []string{},
	})
	uOut := firewall.New(firewall.NewOSHost(firewall.OSLinux,
		firewall.WithDeadManStatus(&fakeDeadMan{bootID: "boot-1", consoleOnly: true}),
		firewall.WithUFWController(ufwOut),
	))
	recOut := contract.Receipt{
		Unit:  contract.UnitFirewall,
		RunID: "run-out",
		Changes: []contract.AppliedChange{
			{Change: contract.Change{Target: string(contract.ProviderUFW) + ":" + string(firewall.StateKeyUFW), Action: contract.ActionSet}, Backup: "b-out"},
		},
	}
	if err := uOut.Revert(ctx, &revertTx{backups: map[contract.BackupRef][]byte{"b-out": wantDenyOut}}, recOut); err != nil {
		t.Fatalf("Revert(DefaultOutgoing=deny): %v", err)
	}
	if ufwOut.snap.DefaultOutgoing != "deny" {
		t.Fatalf("Revert did not restore DefaultOutgoing=deny: got %q", ufwOut.snap.DefaultOutgoing)
	}

	dmRec := &fakeDeadMan{
		earlierBoot:   true,
		bootID:        "boot-2",
		recoveryClaim: firewall.DeadManRecoveryClaim{RunID: "run-earlier", EarlierBoot: true, Authorized: true},
	}
	uRec := firewall.New(firewall.NewOSHost(firewall.OSLinux, firewall.WithDeadManStatus(dmRec)))
	if err := uRec.Revert(ctx, &revertTx{}, contract.Receipt{Unit: contract.UnitFirewall, RunID: "run-earlier"}); err != nil {
		t.Fatalf("Revert(matching recovery claim) = %v, want nil", err)
	}
}

func TestLinuxApplyVerifyDriftRollbackResumeAndRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	avahiRel := firewall.DefaultAvahiConfigPath
	avahiPath := filepath.Join(fsRoot, avahiRel)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(avahiPath), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	origAvahi := []byte("# prior avahi\n[server]\nuse-ipv4=yes\n[publish]\npublish-workstation=yes\n")
	if err := os.WriteFile(avahiPath, origAvahi, 0o640); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write avahi: %v", err)
	}

	lanIfaces := []string{"lo", "eth0", "wlan0", "tailscale0"}
	ufw := &fakeUFW{snap: firewall.UFWSnapshot{Version: 1, Enabled: false, DefaultIncoming: "allow", DefaultOutgoing: "allow", DefaultRouted: "deny"}}
	avahi := &fakeAvahi{snap: firewall.AvahiSnapshot{Version: 1, Enabled: true, Active: true}}
	ufwProv := firewall.NewUFWStateProvider(ufw)
	avahiProv := firewall.NewAvahiStateProvider(avahi)
	dm := &fakeDeadMan{bootID: "boot-fw", consoleOnly: true}
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}

	host := &rootedHost{root: fsRoot, OSHost: firewall.NewOSHost(firewall.OSLinux,
		firewall.WithAvahiConfigPath(avahiRel),
		firewall.WithOwner(owner),
		firewall.WithLANInterfaceLister(func(context.Context) ([]string, error) { return lanIfaces, nil }),
		firewall.WithDeadManStatus(dm),
		firewall.WithUFWController(ufw),
		firewall.WithUFWProvider(ufwProv),
		firewall.WithAvahiController(avahi),
		firewall.WithAvahiProvider(avahiProv),
	)}
	origAvahiState, err := host.ReadFile(ctx, avahiRel)
	if err != nil || !origAvahiState.HasOwner {
		t.Fatalf("ReadFile(orig avahi): state=%+v err=%v", origAvahiState, err)
	}
	u := firewall.New(host)
	// A test Root with ScopeUser passes the Wave 1 root admission check; the
	// unit still describes its own scope.
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-fw")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-fw"}},
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderUFW:       ufwProv,
			contract.ProviderUnitMasks: avahiProv,
		},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// 1. mdns=on-interfaces (eth0): injected UFW failure rolls back avahi-daemon.conf byte-for-byte!
	inOnIf := contract.Inputs{Config: map[contract.ConfigKey]string{
		firewall.ConfigKeyMDNS:           "on-interfaces",
		firewall.ConfigKeyMDNSInterfaces: "eth0",
		firewall.ConfigKeyRemoteAccess:   "off",
	}}
	plan, err := eng.Plan(ctx, u, inOnIf)
	if err != nil {
		t.Fatalf("eng.Plan(on-interfaces): %v", err)
	}
	ufw.failApplyOnce = true
	if err := eng.Apply(ctx, u, plan); err == nil {
		t.Fatal("expected injected UFW failure")
	}
	if got, _ := os.ReadFile(avahiPath); !bytes.Equal(got, origAvahi) { //nolint:gosec // temp file
		t.Fatalf("avahi-daemon.conf not rolled back after UFW failure: %q", got)
	}

	// 2. Clean Apply succeeds, Verify passes all 3 checks, Status reports zero drift.
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("eng.Apply(on-interfaces): %v", err)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(on-interfaces) = %q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
	stClean, err := u.Status(ctx)
	if err != nil || !stClean.Applied || len(stClean.Drift) != 0 {
		t.Fatalf("Status(clean) = %+v err=%v", stClean, err)
	}

	// Blocking 5: Previewing a different Plan (mdns=off) MUST NOT mutate Status baseline!
	if _, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{
		firewall.ConfigKeyMDNS:         "off",
		firewall.ConfigKeyRemoteAccess: "off",
	}}); err != nil {
		t.Fatalf("preview Plan(off): %v", err)
	}
	stAfterPreview, err := u.Status(ctx)
	if err != nil || !stAfterPreview.Applied || len(stAfterPreview.Drift) != 0 {
		t.Fatalf("Status drifted after preview-only Plan: %+v err=%v", stAfterPreview, err)
	}

	// 3. Interrupted Revert (avahi Reload fails after file restore) resumes cleanly!
	desc, _ := u.Describe(ctx)
	receipt, rtx := loadVerifiedReceiptAndBackups(t, journalDir, fsRoot, desc)
	avahi.failReloadOnce = true
	reloadsBefore := avahi.reloads
	if err := firewall.New(host).Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected avahi Reload failure during Revert")
	}
	if got, _ := os.ReadFile(avahiPath); !bytes.Equal(got, origAvahi) { //nolint:gosec // temp file
		t.Fatalf("expected avahi-daemon.conf restored before reload failure: %q", got)
	}
	if err := firewall.New(host).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert: %v", err)
	}
	if avahi.reloads != reloadsBefore+1 || ufw.snap.Enabled {
		t.Fatalf("retry Revert did not complete: reloads=%d ufw=%+v", avahi.reloads, ufw.snap)
	}
	if gotOwner := rtx.writtenOwners[avahiRel]; gotOwner != origAvahiState.Owner {
		t.Fatalf("Revert did not preserve owner: got %+v want %+v", gotOwner, origAvahiState.Owner)
	}

	// 4. mdns=on discovers non-mesh LAN interfaces (eth0, wlan0), excludes tailscale0,
	// detects a newly added LAN interface (eth1) as drift in Verify & Status (TSK-038 AC-2),
	// and reverts cleanly!
	onJournal := filepath.Join(realTmp, "journal-on")
	onLock := filepath.Join(realTmp, "host-on.lock")
	if err := os.MkdirAll(onJournal, 0o700); err != nil {
		t.Fatalf("mkdir onJournal: %v", err)
	}
	engOn, err := engine.New(engine.Options{
		JournalDir:      onJournal,
		HostLock:        onLock,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-fw")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-fw"}},
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderUFW:       ufwProv,
			contract.ProviderUnitMasks: avahiProv,
		},
	})
	if err != nil {
		t.Fatalf("engine.New(on): %v", err)
	}
	inOn := contract.Inputs{Config: map[contract.ConfigKey]string{
		firewall.ConfigKeyMDNS:         "on",
		firewall.ConfigKeyRemoteAccess: "off",
	}}
	planOn, err := engOn.Plan(ctx, u, inOn)
	if err != nil {
		t.Fatalf("engOn.Plan(on): %v", err)
	}
	if err := engOn.Apply(ctx, u, planOn); err != nil {
		t.Fatalf("engOn.Apply(on): %v", err)
	}
	if !slices.Equal(ufw.snap.MDNSInterfaces, []string{"eth0", "wlan0"}) {
		t.Fatalf("mdns=on UFW interfaces = %v, want [eth0 wlan0]", ufw.snap.MDNSInterfaces)
	}
	// Add new LAN interface after apply -> Verify & Status MUST report drift!
	lanIfaces = append(lanIfaces, "eth1")
	resDrift, err := u.Verify(ctx, planOn)
	if err != nil || resDrift.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify after new LAN iface = %q err=%v, want failed", resDrift.Outcome, err)
	}
	stDrift, err := u.Status(ctx)
	if err != nil || len(stDrift.Drift) == 0 {
		t.Fatalf("Status after new LAN iface = %+v err=%v, want drift", stDrift, err)
	}
	// Revert mdns=on restores exact earlier UFW + Avahi state.
	recOn, rtxOn := loadVerifiedReceiptAndBackups(t, onJournal, fsRoot, desc)
	if err := firewall.New(host).Revert(ctx, rtxOn, recOn); err != nil {
		t.Fatalf("Revert(linux mdns=on): %v", err)
	}
	if ufw.snap.Enabled || len(ufw.snap.MDNSInterfaces) != 0 {
		t.Fatalf("Revert(linux mdns=on) did not restore UFW: %+v", ufw.snap)
	}

	// 5. mdns=off stops & disables avahi-daemon, removes 5353/udp rules, verifies, and reverts!
	offJournal := filepath.Join(realTmp, "journal-off")
	offLock := filepath.Join(realTmp, "host-off.lock")
	if err := os.MkdirAll(offJournal, 0o700); err != nil {
		t.Fatalf("mkdir offJournal: %v", err)
	}
	engOff, err := engine.New(engine.Options{
		JournalDir:      offJournal,
		HostLock:        offLock,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-fw")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-fw"}},
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderUFW:       ufwProv,
			contract.ProviderUnitMasks: avahiProv,
		},
	})
	if err != nil {
		t.Fatalf("engine.New(off): %v", err)
	}
	inOff := contract.Inputs{Config: map[contract.ConfigKey]string{
		firewall.ConfigKeyMDNS:         "off",
		firewall.ConfigKeyRemoteAccess: "off",
	}}
	planOff, err := engOff.Plan(ctx, u, inOff)
	if err != nil {
		t.Fatalf("engOff.Plan(off): %v", err)
	}
	if err := engOff.Apply(ctx, u, planOff); err != nil {
		t.Fatalf("engOff.Apply(off): %v", err)
	}
	if len(ufw.snap.MDNSInterfaces) != 0 || avahi.snap.Active || avahi.snap.Enabled {
		t.Fatalf("mdns=off expected no 5353/udp and avahi stopped/disabled: ufw=%+v avahi=%+v", ufw.snap, avahi.snap)
	}
	recOff, rtxOff := loadVerifiedReceiptAndBackups(t, offJournal, fsRoot, desc)
	if err := firewall.New(host).Revert(ctx, rtxOff, recOff); err != nil {
		t.Fatalf("Revert(linux mdns=off): %v", err)
	}
	if ufw.snap.Enabled || !avahi.snap.Active || !avahi.snap.Enabled {
		t.Fatalf("Revert(linux mdns=off) did not restore UFW/avahi: ufw=%+v avahi=%+v", ufw.snap, avahi.snap)
	}

	// 6. Real-engine interrupted Apply + eng.Resume(RestoreOnly: true) restores prior state!
	resJournal := filepath.Join(realTmp, "journal-res")
	resLock := filepath.Join(realTmp, "host-res.lock")
	if err := os.MkdirAll(resJournal, 0o700); err != nil {
		t.Fatalf("mkdir resJournal: %v", err)
	}
	preResumeAvahi, _ := os.ReadFile(avahiPath) //nolint:gosec // temp file
	applyCtx, cancelApply := context.WithCancel(ctx)
	ufw.onApply = func(rctx context.Context) error {
		ufw.onApply = nil
		cancelApply()
		<-rctx.Done()
		return rctx.Err()
	}
	deadPID := 999993
	eng1, err := engine.New(engine.Options{
		JournalDir:      resJournal,
		HostLock:        resLock,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Grace:           15 * time.Millisecond,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-fw-res")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: deadPID, BootID: "boot-fw-res"}},
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderUFW:       ufwProv,
			contract.ProviderUnitMasks: avahiProv,
		},
	})
	if err != nil {
		t.Fatalf("engine.New(res 1): %v", err)
	}
	planRes, err := eng1.Plan(ctx, u, inOnIf)
	if err != nil {
		t.Fatalf("eng1.Plan: %v", err)
	}
	if err := eng1.Apply(applyCtx, u, planRes); !errors.Is(err, engine.ErrCancelled) {
		t.Fatalf("eng1.Apply(cancelled) = %v, want engine.ErrCancelled", err)
	}
	ufw.onApply = nil
	eng2, err := engine.New(engine.Options{
		JournalDir:      resJournal,
		HostLock:        resLock,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-fw-res")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-fw-res"}, deadPIDs: map[int]bool{deadPID: true}},
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderUFW:       ufwProv,
			contract.ProviderUnitMasks: avahiProv,
		},
	})
	if err != nil {
		t.Fatalf("engine.New(res 2): %v", err)
	}
	resAct, err := eng2.Resume(ctx, nil, engine.ResumeOptions{RestoreOnly: true})
	if err != nil || resAct.Action != engine.ResumeRestored {
		t.Fatalf("eng2.Resume = %+v err=%v, want restored", resAct, err)
	}
	if got, _ := os.ReadFile(avahiPath); !bytes.Equal(got, preResumeAvahi) { //nolint:gosec // temp file
		t.Fatalf("eng.Resume did not restore avahi-daemon.conf: %q", got)
	}
}

func TestMacOSAppFirewallModesAndRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	journalDir := filepath.Join(realTmp, "journal-mac")
	lockPath := filepath.Join(realTmp, "host-mac.lock")
	for _, d := range []string{fsRoot, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	origSnap := firewall.AppFirewallSnapshot{Version: 1, GlobalEnabled: false, StealthMode: false, BlockBonjourIncoming: false}
	appFW := &fakeAppFW{snap: origSnap}
	appProv := firewall.NewMacOSAppFirewallStateProvider(appFW)
	dm := &fakeDeadMan{bootID: "boot-mac-fw", consoleOnly: true}
	host := firewall.NewOSHost(firewall.OSMacOS,
		firewall.WithDeadManStatus(dm),
		firewall.WithMacOSAppFirewallController(appFW),
		firewall.WithMacOSAppFirewallProvider(appProv),
	)
	u := firewall.New(host)
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-mac-fw")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-mac-fw"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderAppFirewall: appProv},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// Exercise all 3 macOS mDNS modes (off, on, on-interfaces) with Plan notice check,
	// Apply, Verify, and exact Revert!
	desc, _ := u.Describe(ctx)
	for _, tc := range []struct {
		name        string
		cfg         map[contract.ConfigKey]string
		wantStealth bool
	}{
		{"off", map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "off", firewall.ConfigKeyRemoteAccess: "off"}, true},
		{"on", map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on", firewall.ConfigKeyRemoteAccess: "off"}, false},
		{"on_interfaces", map[contract.ConfigKey]string{firewall.ConfigKeyMDNS: "on-interfaces", firewall.ConfigKeyMDNSInterfaces: "en0", firewall.ConfigKeyRemoteAccess: "off"}, false},
	} {
		modeJournal := filepath.Join(realTmp, "journal-mac-"+tc.name)
		modeLock := filepath.Join(realTmp, "host-mac-"+tc.name+".lock")
		if err := os.MkdirAll(modeJournal, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", modeJournal, err)
		}
		modeEng, err := engine.New(engine.Options{
			JournalDir:      modeJournal,
			HostLock:        modeLock,
			Root:            fsRoot,
			PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
			Scope:           contract.ScopeUser,
			Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-mac-fw")),
			Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-mac-fw"}},
			Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderAppFirewall: appProv},
		})
		if err != nil {
			t.Fatalf("engine.New(%s): %v", tc.name, err)
		}
		plan, err := modeEng.Plan(ctx, u, contract.Inputs{Config: tc.cfg})
		if err != nil {
			t.Fatalf("Plan(mac %s): %v", tc.name, err)
		}
		foundGap := false
		for _, ch := range plan.Changes {
			if ch.Action == contract.ActionNone && strings.Contains(ch.Target, "mDNSResponder") {
				foundGap = true
			}
		}
		if !foundGap {
			t.Fatalf("Plan(mac %s) did not surface mDNSResponder gap: %+v", tc.name, plan.Changes)
		}
		if err := modeEng.Apply(ctx, u, plan); err != nil {
			t.Fatalf("Apply(mac %s): %v", tc.name, err)
		}
		if !appFW.snap.GlobalEnabled || appFW.snap.StealthMode != tc.wantStealth || appFW.snap.BlockBonjourIncoming != tc.wantStealth {
			t.Fatalf("macOS mdns=%s mismatch: %+v", tc.name, appFW.snap)
		}
		res, err := u.Verify(ctx, plan)
		if err != nil || res.Outcome != contract.OutcomeVerified {
			t.Fatalf("Verify(mac %s) = %q err=%v", tc.name, res.Outcome, err)
		}
		receipt, rtx := loadVerifiedReceiptAndBackups(t, modeJournal, fsRoot, desc)
		if err := firewall.New(host).Revert(ctx, rtx, receipt); err != nil {
			t.Fatalf("Revert(mac %s): %v", tc.name, err)
		}
		if appFW.snap != origSnap {
			t.Fatalf("Revert(mac %s) did not restore app-firewall: got %+v want %+v", tc.name, appFW.snap, origSnap)
		}
	}
	_ = eng
}
