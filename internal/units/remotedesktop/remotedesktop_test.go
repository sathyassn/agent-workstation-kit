package remotedesktop_test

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
	"github.com/sathyassn/agent-workstation-kit/internal/units/remotedesktop"
)

func sha256Digest(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

type fakeHost struct {
	osName        string
	localLogin    bool
	displayServer string
	files         map[string][]byte
	dirs          map[string]bool
	macScreen     remotedesktop.MacOSScreenSharingState
}

func (h *fakeHost) OS() string                                    { return h.osName }
func (h *fakeHost) LocalLogin(context.Context) (bool, error)      { return h.localLogin, nil }
func (h *fakeHost) DisplayServer(context.Context) (string, error) { return h.displayServer, nil }
func (h *fakeHost) MacOSScreenSharing(context.Context) (remotedesktop.MacOSScreenSharingState, error) {
	return h.macScreen, nil
}

func (h *fakeHost) ReadFile(_ context.Context, path string) (remotedesktop.FileState, error) {
	data, ok := h.files[path]
	if !ok {
		return remotedesktop.FileState{Exists: false}, nil
	}
	return remotedesktop.FileState{Exists: true, Regular: true, Mode: 0o644, Data: bytes.Clone(data)}, nil
}

func (h *fakeHost) DirExists(_ context.Context, dir string) (bool, error) {
	return h.dirs[dir], nil
}

type fakeTx struct {
	host     *fakeHost
	declared map[string]bool
	backups  map[contract.BackupRef][]byte
	changes  []contract.AppliedChange
	seq      int
}

var (
	_ contract.Tx                = (*fakeTx)(nil)
	_ remotedesktop.BackupReader = (*fakeTx)(nil)
)

func newFakeTx(h *fakeHost, desc contract.Description) *fakeTx {
	dec := map[string]bool{}
	for _, p := range desc.OwnedPaths {
		dec[p] = true
	}
	return &fakeTx{
		host:     h,
		declared: dec,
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

func (f *fakeTx) Service(context.Context, contract.ServiceState) error {
	return errors.New("not implemented")
}

func (f *fakeTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("not implemented")
}

func (f *fakeTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("not implemented")
}

func (f *fakeTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("not implemented")
}

func (f *fakeTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func TestParseConfigModeDefaultsAndMacOSRefusal(t *testing.T) {
	t.Parallel()

	// Linux local-login defaults to physical + privacy=true.
	cfgLocal, err := remotedesktop.ParseConfig("linux", true, nil)
	if err != nil {
		t.Fatalf("ParseConfig linux local: %v", err)
	}
	if cfgLocal.Mode != remotedesktop.ModePhysical || !cfgLocal.Privacy {
		t.Fatalf("linux local default = %+v, want physical + privacy=true", cfgLocal)
	}

	// Linux headless defaults to virtual + privacy=true.
	cfgHeadless, err := remotedesktop.ParseConfig("linux", false, nil)
	if err != nil {
		t.Fatalf("ParseConfig linux headless: %v", err)
	}
	if cfgHeadless.Mode != remotedesktop.ModeVirtual || !cfgHeadless.Privacy {
		t.Fatalf("linux headless default = %+v, want virtual + privacy=true", cfgHeadless)
	}

	// macOS refuses virtual mode with field path remote_desktop.mode.
	_, err = remotedesktop.ParseConfig("macos", true, map[contract.ConfigKey]string{
		remotedesktop.ConfigKeyMode: "virtual",
	})
	var ve *remotedesktop.ValidationError
	if !errors.As(err, &ve) || ve.Field != remotedesktop.ConfigKeyMode {
		t.Fatalf("macOS virtual err = %v, want ValidationError on %s", err, remotedesktop.ConfigKeyMode)
	}

	// Explicit empty/whitespace mode is refused.
	for _, bad := range []string{"", "   ", "hybrid"} {
		_, err := remotedesktop.ParseConfig("linux", true, map[contract.ConfigKey]string{
			remotedesktop.ConfigKeyMode: bad,
		})
		if !errors.Is(err, remotedesktop.ErrInvalidConfig) {
			t.Fatalf("ParseConfig mode=%q err = %v, want ErrInvalidConfig", bad, err)
		}
	}
}

func TestLinuxPhysicalPrivacyWaylandJourneyAndExactRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	origServer := []byte("# NoMachine server\nCreateDisplay 1\nEnableClipboard both\n")
	origNode := []byte("# NoMachine node\nAvailableSessionTypes unix-desktop,physical-desktop\nStartKeyringDaemon 1\n")
	h := &fakeHost{
		osName:        "linux",
		localLogin:    true,
		displayServer: remotedesktop.DisplayWayland,
		files: map[string][]byte{
			remotedesktop.NoMachineServerCfgPath: bytes.Clone(origServer),
			remotedesktop.NoMachineNodeCfgPath:   bytes.Clone(origNode),
		},
		dirs: map[string]bool{"/usr/NX/etc": true},
	}

	unit := remotedesktop.New(h)
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}}

	// Explain states physical default, privacy on, and the Wayland blanking limit.
	rep, err := unit.Explain(ctx, in)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if rep.Mode != remotedesktop.ModePhysical || !rep.Privacy {
		t.Fatalf("unexpected Explain mode/privacy: %+v", rep)
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "Wayland") {
		t.Fatalf("expected Wayland blanking limit in Explain notes, got %v", rep.Notes)
	}

	desc, err := unit.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	plan, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Changes) != 2 {
		t.Fatalf("expected 2 planned file changes, got %+v", plan.Changes)
	}

	tx := newFakeTx(h, desc)
	if err := unit.Apply(ctx, tx, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Verify server.cfg has CreateDisplay 0, EnableScreenBlanking 1,
	// EnableScreenBlankingEffect 0, EnableLockScreen 1, and keeps unrelated lines.
	gotServer := h.files[remotedesktop.NoMachineServerCfgPath]
	if !bytes.Contains(gotServer, []byte("EnableClipboard both")) {
		t.Fatalf("lost unrelated line EnableClipboard both:\n%s", gotServer)
	}
	srvSt := remotedesktop.InspectServerCfg(gotServer)
	if srvSt.CreateDisplay != "0" || srvSt.EnableScreenBlanking != "1" || srvSt.EnableScreenBlankingEffect != "0" || srvSt.EnableLockScreen != "1" {
		t.Fatalf("unexpected server.cfg state: %+v", srvSt)
	}

	// Verify node.cfg shares physical desktop without spawning a second keyring daemon.
	nodeSt := remotedesktop.InspectNodeCfg(h.files[remotedesktop.NoMachineNodeCfgPath])
	if nodeSt.AvailableSessionTypes != "physical-desktop" || nodeSt.PhysicalDesktopSharing != "1" || nodeSt.StartKeyringDaemon != "0" {
		t.Fatalf("unexpected node.cfg state: %+v", nodeSt)
	}

	res, err := unit.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// Post-apply edit drift refusal before clean cross-instance revert.
	appliedServer := bytes.Clone(gotServer)
	h.files[remotedesktop.NoMachineServerCfgPath] = append(bytes.Clone(appliedServer), []byte("# person edit\n")...)
	receipt := contract.Receipt{RunID: "engine-run-rd", Unit: unit.ID(), Changes: tx.changes}
	freshUnit := remotedesktop.New(h)
	if err := freshUnit.Revert(ctx, tx, receipt); !errors.Is(err, remotedesktop.ErrPlanDrifted) {
		t.Fatalf("Revert with post-apply edit = %v, want ErrPlanDrifted", err)
	}

	// Restore exact applied bytes and confirm byte-for-byte revert of both files.
	h.files[remotedesktop.NoMachineServerCfgPath] = appliedServer
	if err := freshUnit.Revert(ctx, tx, receipt); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if !bytes.Equal(h.files[remotedesktop.NoMachineServerCfgPath], origServer) {
		t.Fatalf("reverted server.cfg mismatch")
	}
	if !bytes.Equal(h.files[remotedesktop.NoMachineNodeCfgPath], origNode) {
		t.Fatalf("reverted node.cfg mismatch")
	}
}

func TestLinuxVirtualModeWarningsAndMacOSScreenSharing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Linux virtual mode warns about locked keyring, unlock path, and never logging in locally.
	headlessHost := &fakeHost{
		osName:        "linux",
		localLogin:    false,
		displayServer: remotedesktop.DisplayX11,
		files:         map[string][]byte{},
		dirs:          map[string]bool{"/usr/NX/etc": true},
	}
	linuxUnit := remotedesktop.New(headlessHost)
	rep, err := linuxUnit.Explain(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Explain headless linux: %v", err)
	}
	warnText := strings.Join(rep.Warnings, "\n")
	if !strings.Contains(warnText, "keyring") || !strings.Contains(warnText, "NEVER also log in locally") {
		t.Fatalf("virtual mode warnings missing keyring/local-login notice: %v", rep.Warnings)
	}

	// macOS Screen Sharing checks curtain + lock on disconnect and states gaps.
	macHost := &fakeHost{
		osName:        "macos",
		localLogin:    true,
		displayServer: remotedesktop.DisplayAqua,
		macScreen: remotedesktop.MacOSScreenSharingState{
			Enabled:          true,
			CurtainAvailable: false,
			CurtainEnabled:   false,
			LockOnDisconnect: false,
		},
	}
	macUnit := remotedesktop.New(macHost)
	macIn := contract.Inputs{Platform: contract.PlatformFacts{OS: "macos"}}
	macRep, err := macUnit.Explain(ctx, macIn)
	if err != nil {
		t.Fatalf("Explain macOS: %v", err)
	}
	gapText := strings.Join(macRep.Gaps, "\n")
	if !strings.Contains(gapText, "3840x2160") || !strings.Contains(gapText, "curtain mode is unavailable") {
		t.Fatalf("macOS Explain gaps missing expected notes: %v", macRep.Gaps)
	}

	macPlan, err := macUnit.Plan(ctx, macIn)
	if err != nil {
		t.Fatalf("Plan macOS: %v", err)
	}
	macRes, err := macUnit.Verify(ctx, macPlan)
	if err != nil || macRes.Outcome != contract.OutcomeFailed {
		t.Fatalf("expected OutcomeFailed when LockOnDisconnect=false, got outcome=%q err=%v", macRes.Outcome, err)
	}
	macHost.macScreen.LockOnDisconnect = true
	macRes2, err := macUnit.Verify(ctx, macPlan)
	if err != nil || macRes2.Outcome != contract.OutcomeVerified {
		t.Fatalf("expected OutcomeVerified once LockOnDisconnect=true, got outcome=%q err=%v", macRes2.Outcome, err)
	}
}
