package machineidentity_test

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
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/machineidentity"
)

var _ engine.RootUnit = (*machineidentity.Unit)(nil)

const testRootFleetCommit = "test-fleet-commit"

// rootedHost adapts *machineidentity.OSHost to an engine.Options.Root test
// root: HostsPath returns the virtual target path (e.g. /etc/hosts) that the
// engine resolves under root, while ReadFile resolves virtual paths against
// root on disk.
type rootedHost struct {
	*machineidentity.OSHost
	root        string
	virtualPath string
}

func (h *rootedHost) HostsPath() string { return h.virtualPath }

func (h *rootedHost) realPath(p string) string {
	if h.root == "" {
		return p
	}
	return filepath.Join(h.root, p)
}

func (h *rootedHost) ReadFile(ctx context.Context, path string) (machineidentity.FileState, error) {
	return h.OSHost.ReadFile(ctx, h.realPath(path))
}

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type revertTx struct {
	root         string
	declared     map[string]bool
	backups      map[contract.BackupRef][]byte
	backupMeta   map[contract.BackupRef]machineidentity.FileMetadata
	writtenPerms map[string]fs.FileMode
	writtenOwner map[string]contract.Owner
}

var (
	_ contract.Tx                      = (*revertTx)(nil)
	_ machineidentity.BackupReader     = (*revertTx)(nil)
	_ machineidentity.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (machineidentity.FileMetadata, bool) {
	m, ok := r.backupMeta[ref]
	return m, ok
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
	target := r.resolve(path)
	if err := os.WriteFile(target, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(target, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if r.writtenPerms == nil {
		r.writtenPerms = map[string]fs.FileMode{}
	}
	if r.writtenOwner == nil {
		r.writtenOwner = map[string]contract.Owner{}
	}
	r.writtenPerms[path] = perm
	r.writtenOwner[path] = owner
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

func (r *revertTx) Emit(contract.Event) {}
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
func (r *revertTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("not implemented")
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

// faultRunner wraps a CommandRunner and fails once on the Nth matching write
// invocation (1-based) so tests can interrupt Revert after an earlier undo
// step has already succeeded.
type faultRunner struct {
	base      platform.CommandRunner
	matchArg  string
	failOnNth int

	mu    sync.Mutex
	seen  int
	armed bool
}

func (f *faultRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	f.mu.Lock()
	if f.armed && slices.Contains(spec.Argv, f.matchArg) {
		f.seen++
		if f.seen == f.failOnNth {
			f.armed = false
			f.mu.Unlock()
			return platform.ExecResult{}, errors.New("injected mid-revert hostname interruption")
		}
	}
	f.mu.Unlock()
	res, err := f.base.Run(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("base run: %w", err)
	}
	return res, nil
}

func wireHostnameRunner(cont *platformtest.Containment, runner platform.CommandRunner) {
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, err := runner.Run(ctx, platform.ExecSpec{
			Argv: spec.Argv,
			Env:  spec.Env,
			Dir:  spec.Dir,
		})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		stderrW := spec.Stderr
		if stderrW == nil {
			stderrW = spec.Output
		}
		if stderrW != nil && res.Stderr != "" {
			_, _ = stderrW.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	})
}

func loadReceiptAndBackups(t *testing.T, journalDir string, desc contract.Description, root string) (contract.Receipt, *revertTx, engine.Manifest) {
	t.Helper()
	receiptEntries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(receiptEntries) == 0 {
		t.Fatalf("expected at least 1 receipt, got %v err=%v", receiptEntries, err)
	}
	var receipt contract.Receipt
	found := false
	for _, ent := range receiptEntries {
		rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", ent.Name())) //nolint:gosec // temp receipt
		if err != nil {
			t.Fatalf("read receipt: %v", err)
		}
		var cand contract.Receipt
		if err := json.Unmarshal(rawReceipt, &cand); err != nil {
			t.Fatalf("unmarshal receipt: %v", err)
		}
		if len(cand.Changes) > 0 {
			receipt = cand
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no receipt with changes found")
	}

	backupDir := filepath.Join(journalDir, "backups", string(receipt.RunID))
	rawManifest, err := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // temp manifest
	if err != nil {
		t.Fatalf("read backup manifest: %v", err)
	}
	var manifest engine.Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	entryByPath := map[string]engine.ManifestEntry{}
	for _, en := range manifest.Entries {
		if en.Kind == engine.KindFile && en.Data != "" {
			entryByPath[en.Path] = en
		}
	}

	rtx := &revertTx{
		root:       root,
		declared:   map[string]bool{},
		backups:    map[contract.BackupRef][]byte{},
		backupMeta: map[contract.BackupRef]machineidentity.FileMetadata{},
	}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, ch := range receipt.Changes {
		switch ch.Action {
		case contract.ActionReplace:
			en, ok := entryByPath[ch.Target]
			if !ok {
				t.Fatalf("missing file backup for %s", ch.Target)
			}
			b, err := os.ReadFile(filepath.Join(backupDir, en.Data)) //nolint:gosec // temp backup
			if err != nil {
				t.Fatalf("read file backup %s: %v", en.Data, err)
			}
			rtx.backups[ch.Backup] = b
			rtx.backupMeta[ch.Backup] = machineidentity.FileMetadata{
				Mode:  en.Mode,
				Owner: contract.Owner{UID: en.UID, GID: en.GID},
			}
		case contract.ActionSet:
			_, fileName, ok := strings.Cut(string(ch.Backup), ":")
			if !ok {
				t.Fatalf("unexpected state backup ref %q", ch.Backup)
			}
			b, err := os.ReadFile(filepath.Join(backupDir, fileName)) //nolint:gosec // temp state snapshot
			if err != nil {
				t.Fatalf("read state snapshot %s: %v", fileName, err)
			}
			rtx.backups[ch.Backup] = b
		}
	}
	return receipt, rtx, manifest
}

func TestValidationPlanBindingAndHostsConflictDetection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, bad := range []string{"", "-bad", "bad-", "bad_host", "bad host", "bad..host"} {
		if _, _, err := machineidentity.ParseConfig(machineidentity.OSLinux, map[contract.ConfigKey]string{
			machineidentity.ConfigKeyHostname: bad,
		}); !errors.Is(err, machineidentity.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%q) = %v, want ErrInvalidConfig", bad, err)
		}
	}

	// Non-loopback /etc/hosts conflict MUST be refused; loopback is allowed.
	if err := machineidentity.CheckHostsConflicts("198.51.100.10 lab-ws-01\n", "lab-ws-01"); !errors.Is(err, machineidentity.ErrHostsConflict) {
		t.Fatalf("CheckHostsConflicts(non-loopback) = %v, want ErrHostsConflict", err)
	}
	if err := machineidentity.CheckHostsConflicts("127.0.0.1 localhost\n127.0.1.1 lab-ws-01\n", "lab-ws-01"); err != nil {
		t.Fatalf("CheckHostsConflicts(loopback) = %v, want nil", err)
	}

	// Existing end marker without trailing newline matches internal/engine/block.go:67-70.
	blk := machineidentity.ManagedHostsBlock("lab-ws-02")
	existing := "127.0.0.1 localhost\n" + machineidentity.BlockBegin + "\n127.0.1.1 lab-ws-01\n" + machineidentity.BlockEnd
	got, err := machineidentity.ApplyManagedBlock(existing, blk)
	if err != nil {
		t.Fatalf("ApplyManagedBlock: %v", err)
	}
	if strings.HasSuffix(got, "\n") {
		t.Fatalf("expected no trailing newline when existing end marker had none, got %q", got)
	}

	// Plan ID encoding must be collision-free even when pretty names contain "->".
	tmp := t.TempDir()
	runner1, err := platformtest.NewFileHostnameRunner(filepath.Join(tmp, "h1.json"), platformtest.HostnameState{
		Static: "ws-1", Pretty: "a->b", LocalHostName: "ws-1",
	})
	if err != nil {
		t.Fatalf("runner1: %v", err)
	}
	runner2, err := platformtest.NewFileHostnameRunner(filepath.Join(tmp, "h2.json"), platformtest.HostnameState{
		Static: "ws-1", Pretty: "a", LocalHostName: "ws-1",
	})
	if err != nil {
		t.Fatalf("runner2: %v", err)
	}
	u1 := machineidentity.New(machineidentity.NewOSHost(machineidentity.OSMacOS, machineidentity.WithHostnameProvider(&darwin.HostnameProvider{Runner: runner1})))
	u2 := machineidentity.New(machineidentity.NewOSHost(machineidentity.OSMacOS, machineidentity.WithHostnameProvider(&darwin.HostnameProvider{Runner: runner2})))
	p1, err := u1.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{
		machineidentity.ConfigKeyHostname: "ws-1", machineidentity.ConfigKeyPrettyName: "c", machineidentity.ConfigKeyLocalName: "ws-1",
	}})
	if err != nil {
		t.Fatalf("p1: %v", err)
	}
	p2, err := u2.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{
		machineidentity.ConfigKeyHostname: "ws-1", machineidentity.ConfigKeyPrettyName: "b->c", machineidentity.ConfigKeyLocalName: "ws-1",
	}})
	if err != nil {
		t.Fatalf("p2: %v", err)
	}
	if p1.ID == p2.ID || p1.Digest == p2.Digest {
		t.Fatalf("plan ID/digest collided across delimiter boundary: %s vs %s", p1.ID, p2.ID)
	}

	// Apply must refuse a plan whose Digest or Changes were tampered with.
	tampered := p1
	tampered.Digest = "deadbeef"
	if err := u1.Apply(ctx, &revertTx{}, tampered); !errors.Is(err, machineidentity.ErrPlanDrifted) {
		t.Fatalf("Apply(tampered digest) = %v, want ErrPlanDrifted", err)
	}
	tamperedChanges := p1
	tamperedChanges.Changes = append(slices.Clone(p1.Changes), contract.Change{Target: "extra"})
	if err := u1.Apply(ctx, &revertTx{}, tamperedChanges); !errors.Is(err, machineidentity.ErrPlanDrifted) {
		t.Fatalf("Apply(tampered changes) = %v, want ErrPlanDrifted", err)
	}
}

func TestRevertPreflightRefusesDriftAndCorruptSnapshotWithoutMutatingHosts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	etcDir := filepath.Join(fsRoot, "etc")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{etcDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	virtualHosts := machineidentity.DefaultHostsPath
	hostsPath := filepath.Join(etcDir, "hosts")
	if err := os.WriteFile(hostsPath, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatalf("write hosts: %v", err)
	}
	runner, err := platformtest.NewFileHostnameRunner(filepath.Join(realTmp, "linux-hostname.json"), platformtest.HostnameState{
		Static: "old-ws", Pretty: "Old WS", Transient: "old-ws",
	})
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	prov := &linux.HostnameProvider{Runner: runner}
	host := &rootedHost{
		OSHost: machineidentity.NewOSHost(machineidentity.OSLinux,
			machineidentity.WithHostsPath(hostsPath),
			machineidentity.WithHostnameProvider(prov),
		),
		root:        fsRoot,
		virtualPath: virtualHosts,
	}
	u := machineidentity.New(host)
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: machineidentity.OSLinux},
		Config: map[contract.ConfigKey]string{
			machineidentity.ConfigKeyHostname:   "new-ws",
			machineidentity.ConfigKeyPrettyName: "New WS",
		},
	}
	cont := platformtest.NewContainment(platformtest.NewProcessTable("boot-epc014-preflight"))
	wireHostnameRunner(cont, runner)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     cont,
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc014-preflight"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: prov},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("engine.ApplyRoot: %v", err)
	}
	appliedHosts, err := os.ReadFile(hostsPath) //nolint:gosec // temp hosts file
	if err != nil {
		t.Fatalf("read applied hosts: %v", err)
	}

	desc, _ := u.Describe(ctx)
	receipt, rtx, _ := loadReceiptAndBackups(t, journalDir, desc, fsRoot)

	// 1. Corrupt hostname snapshot must fail preflight WITHOUT mutating /etc/hosts.
	corruptTx := &revertTx{
		root:       fsRoot,
		declared:   rtx.declared,
		backups:    map[contract.BackupRef][]byte{},
		backupMeta: rtx.backupMeta,
	}
	for k, v := range rtx.backups {
		corruptTx.backups[k] = v
	}
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionSet {
			corruptTx.backups[ch.Backup] = []byte("{not-json")
		}
	}
	if err := u.Revert(ctx, corruptTx, receipt); !errors.Is(err, platform.ErrCorruptSnapshot) {
		t.Fatalf("Revert(corrupt snapshot) = %v, want ErrCorruptSnapshot", err)
	}
	afterCorrupt, _ := os.ReadFile(hostsPath) //nolint:gosec // temp hosts file
	if !bytes.Equal(afterCorrupt, appliedHosts) {
		t.Fatal("Revert mutated /etc/hosts despite corrupt hostname snapshot")
	}

	// 2. Post-apply hostname drift must fail preflight WITHOUT mutating /etc/hosts.
	if err := prov.Write(ctx, platform.HostnameKeyStatic, contract.State{Value: "drifted-ws"}); err != nil {
		t.Fatalf("drift hostname: %v", err)
	}
	if err := u.Revert(ctx, rtx, receipt); !errors.Is(err, machineidentity.ErrPlanDrifted) {
		t.Fatalf("Revert(drifted hostname) = %v, want ErrPlanDrifted", err)
	}
	afterDrift, _ := os.ReadFile(hostsPath) //nolint:gosec // temp hosts file
	if !bytes.Equal(afterDrift, appliedHosts) {
		t.Fatal("Revert mutated /etc/hosts despite drifted live hostname")
	}
}

func TestLinuxApplyVerifyAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	etcDir := filepath.Join(fsRoot, "etc")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{etcDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	virtualHosts := machineidentity.DefaultHostsPath
	hostsPath := filepath.Join(etcDir, "hosts")
	origHosts := []byte("127.0.0.1 localhost\n::1 localhost ip6-localhost\n")
	const origMode fs.FileMode = 0o640
	if err := os.WriteFile(hostsPath, origHosts, 0o600); err != nil {
		t.Fatalf("write orig hosts: %v", err)
	}
	if err := os.Chmod(hostsPath, origMode); err != nil {
		t.Fatalf("chmod orig hosts: %v", err)
	}

	backing := filepath.Join(realTmp, "linux-hostname.json")
	baseRunner, err := platformtest.NewFileHostnameRunner(backing, platformtest.HostnameState{
		Static:    "old-ws-01",
		Pretty:    "Old WS 01",
		Transient: "old-ws-01",
	})
	if err != nil {
		t.Fatalf("NewFileHostnameRunner: %v", err)
	}
	fr := &faultRunner{base: baseRunner, matchArg: "set-hostname", failOnNth: 1}
	prov := &linux.HostnameProvider{Runner: fr}

	providers := map[contract.StateProviderName]contract.StateProvider{
		contract.ProviderHostname: prov,
	}

	host := &rootedHost{
		OSHost: machineidentity.NewOSHost(machineidentity.OSLinux,
			machineidentity.WithHostsPath(hostsPath),
			machineidentity.WithHostnameProvider(prov),
		),
		root:        fsRoot,
		virtualPath: virtualHosts,
	}
	u := machineidentity.New(host)
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: machineidentity.OSLinux},
		Config: map[contract.ConfigKey]string{
			machineidentity.ConfigKeyHostname:   "lab-ws-01",
			machineidentity.ConfigKeyPrettyName: "Lab Workstation 01",
		},
	}

	table := platformtest.NewProcessTable("boot-epc014-mi-linux")
	cont := platformtest.NewContainment(table)
	wireHostnameRunner(cont, fr)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     cont,
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc014-mi-linux"}},
		Providers:       providers,
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("unexpected blockers: %v", plan.BlockedBy)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("engine.ApplyRoot: %v", err)
	}

	// Confirm foreign /etc/hosts lines stayed byte-identical and Verify passes.
	gotHosts, err := os.ReadFile(hostsPath) //nolint:gosec // temp hosts file
	if err != nil || !bytes.HasPrefix(gotHosts, origHosts) {
		t.Fatalf("foreign /etc/hosts content lost: err=%v\n%s", err, gotHosts)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// Simulate an untouched key (transient) changing externally after Apply;
	// Revert must restore ONLY the keys Apply changed (static, pretty).
	if err := prov.Write(ctx, platform.HostnameKeyTransient, contract.State{Value: "runtime-transient"}); err != nil {
		t.Fatalf("set transient: %v", err)
	}

	// Re-plan is idempotent (all ActionNone).
	plan2, err := u.Plan(ctx, in)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	for _, ch := range plan2.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("expected ActionNone on re-plan for %s, got %q", ch.Target, ch.Action)
		}
	}

	desc, _ := u.Describe(ctx)
	receipt, rtx, manifest := loadReceiptAndBackups(t, journalDir, desc, fsRoot)
	var manifestEntry engine.ManifestEntry
	for _, en := range manifest.Entries {
		if en.Path == virtualHosts {
			manifestEntry = en
		}
	}
	if manifestEntry.Mode != origMode {
		t.Fatalf("manifest recorded mode %o, want %o", manifestEntry.Mode, origMode)
	}

	// Change /etc/hosts permissions before Revert so we prove Revert restores the
	// manifest-recorded mode (0640) rather than copying the current mode.
	if err := os.Chmod(hostsPath, 0o600); err != nil {
		t.Fatalf("chmod hosts before revert: %v", err)
	}

	// Interrupt Revert AFTER /etc/hosts restore succeeds and BEFORE the first
	// hostname key restore completes!
	fr.armed = true
	freshUnit := machineidentity.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected mid-revert hostname interruption")
	}

	// Verify partial-undo state: /etc/hosts is ALREADY restored (bytes + 0640)
	// while static hostname is still at the applied value.
	midHosts, err := os.ReadFile(hostsPath) //nolint:gosec // temp hosts file
	if err != nil || !bytes.Equal(midHosts, origHosts) {
		t.Fatalf("expected /etc/hosts already restored at interruption point: err=%v", err)
	}
	midStatic, err := prov.Read(ctx, platform.HostnameKeyStatic)
	if err != nil || midStatic.Value != "lab-ws-01" {
		t.Fatalf("expected static hostname still applied before resume, got (%q, %v)", midStatic.Value, err)
	}

	// Resume Revert from durable state with a brand-new Unit instance.
	resumedUnit := machineidentity.New(host)
	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("resumed Revert: %v", err)
	}
	restoredHosts, err := os.ReadFile(hostsPath) //nolint:gosec // temp hosts file
	if err != nil || !bytes.Equal(restoredHosts, origHosts) {
		t.Fatalf("restored /etc/hosts mismatch: err=%v got=%q want=%q", err, restoredHosts, origHosts)
	}
	info, err := os.Stat(hostsPath)
	if err != nil || info.Mode().Perm() != origMode {
		t.Fatalf("restored /etc/hosts mode = %o (err=%v), want %o", info.Mode().Perm(), err, origMode)
	}
	wantOwner := contract.Owner{UID: manifestEntry.UID, GID: manifestEntry.GID}
	if gotOwner := rtx.writtenOwner[virtualHosts]; gotOwner != wantOwner {
		t.Fatalf("restored /etc/hosts owner = %+v, want %+v", gotOwner, wantOwner)
	}
	gotStatic, err := prov.Read(ctx, platform.HostnameKeyStatic)
	if err != nil || gotStatic.Value != "old-ws-01" {
		t.Fatalf("restored static hostname = (%q, %v), want old-ws-01", gotStatic.Value, err)
	}
	gotPretty, err := prov.Read(ctx, platform.HostnameKeyPretty)
	if err != nil || gotPretty.Value != "Old WS 01" {
		t.Fatalf("restored pretty hostname = (%q, %v), want Old WS 01", gotPretty.Value, err)
	}
	gotTransient, err := prov.Read(ctx, platform.HostnameKeyTransient)
	if err != nil || gotTransient.Value != "runtime-transient" {
		t.Fatalf("Revert clobbered untouched transient key: got (%q, %v), want runtime-transient", gotTransient.Value, err)
	}
	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}

	// If /etc/hosts bytes match origHosts but mode (including special bits)
	// drifted, Revert MUST NOT skip restore and must restore the exact recorded mode.
	if err := os.Chmod(hostsPath, origMode|fs.ModeSticky); err != nil {
		t.Fatalf("chmod sticky hosts: %v", err)
	}
	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("Revert after special-mode drift: %v", err)
	}
	if info2, err := os.Stat(hostsPath); err != nil || (info2.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)) != origMode {
		t.Fatalf("mode after special-mode retry Revert = %v (err=%v), want %v", info2.Mode(), err, origMode)
	}

	// Recorded mode 0000 must be treated as valid metadata (not missing) on retry.
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionReplace {
			origMeta := rtx.backupMeta[ch.Backup]
			rtx.backupMeta[ch.Backup] = machineidentity.FileMetadata{Mode: 0, Owner: origMeta.Owner}
			if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
				t.Fatalf("Revert with recorded mode 0000: %v", err)
			}
			if gotPerm := rtx.writtenPerms[virtualHosts]; gotPerm != 0 {
				t.Fatalf("Revert treated recorded mode 0000 as missing: wrote perm %o, want 0000", gotPerm)
			}
			_ = os.Chmod(hostsPath, origMode)
			rtx.backupMeta[ch.Backup] = origMeta
		}
	}
}

func TestMacOSApplyVerifyStatusAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{fsRoot, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	backing := filepath.Join(realTmp, "macos-hostname.json")
	baseRunner, err := platformtest.NewFileHostnameRunner(backing, platformtest.HostnameState{
		Static:        "old-mac",
		Pretty:        "Old Mac",
		LocalHostName: "old-mac",
	})
	if err != nil {
		t.Fatalf("NewFileHostnameRunner: %v", err)
	}
	// Fail on the 2nd scutil --set call during Revert so 1st key undo succeeds
	// before interruption!
	fr := &faultRunner{base: baseRunner, matchArg: "--set", failOnNth: 2}
	prov := &darwin.HostnameProvider{Runner: fr}
	providers := map[contract.StateProviderName]contract.StateProvider{
		contract.ProviderHostname: prov,
	}

	host := machineidentity.NewOSHost(machineidentity.OSMacOS,
		machineidentity.WithHostnameProvider(prov),
		machineidentity.WithReceiptsDir(filepath.Join(journalDir, "receipts")),
	)
	u := machineidentity.New(host)

	// Before Apply, Status MUST report Applied: false even though HostName is
	// non-empty ("old-mac").
	stBefore, err := u.Status(ctx)
	if err != nil {
		t.Fatalf("Status(before): %v", err)
	}
	if stBefore.Applied {
		t.Fatal("Status(before) reported Applied=true without a verified receipt")
	}

	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: machineidentity.OSMacOS},
		Config: map[contract.ConfigKey]string{
			machineidentity.ConfigKeyHostname:   "lab-mac-01",
			machineidentity.ConfigKeyPrettyName: "Lab Mac 01",
			machineidentity.ConfigKeyLocalName:  "lab-mac-01",
		},
	}

	table := platformtest.NewProcessTable("boot-epc014-mi-macos")
	cont := platformtest.NewContainment(table)
	wireHostnameRunner(cont, fr)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     cont,
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc014-mi-macos"}},
		Providers:       providers,
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("engine.ApplyRoot(macos): %v", err)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(macos): outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// After Apply, Status MUST report Applied: true backed by the real receipt.
	stAfter, err := u.Status(ctx)
	if err != nil || !stAfter.Applied || len(stAfter.Drift) != 0 {
		t.Fatalf("Status(after apply) = (%+v, %v), want Applied=true Drift=[]", stAfter, err)
	}

	// Run a second no-op Apply (empty Changes) and verify Status walks back to
	// the latest receipt that recorded hostname changes instead of returning false.
	noopPlan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan(noop): %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, noopPlan, engine.ApprovalPhrase(noopPlan.Digest)); err != nil {
		t.Fatalf("engine.ApplyRoot(noop): %v", err)
	}
	stAfterNoop, err := u.Status(ctx)
	if err != nil || !stAfterNoop.Applied || len(stAfterNoop.Drift) != 0 {
		t.Fatalf("Status(after noop apply) = (%+v, %v), want Applied=true Drift=[]", stAfterNoop, err)
	}

	desc, _ := u.Describe(ctx)
	receipt, rtx, _ := loadReceiptAndBackups(t, journalDir, desc, fsRoot)

	// Interrupt macOS Revert AFTER 1st scutil --set succeeds and BEFORE 2nd completes.
	fr.armed = true
	freshUnit := machineidentity.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected mid-revert interruption on macOS Revert")
	}

	// Confirm genuine partial-undo state: LocalHostName (restored first in reverse
	// order) is already back to "old-mac", while Static is still "lab-mac-01".
	midLocal, err := prov.Read(ctx, platform.HostnameKeyLocal)
	if err != nil || midLocal.Value != "old-mac" {
		t.Fatalf("expected LocalHostName already restored before interruption, got (%q, %v)", midLocal.Value, err)
	}
	midStatic, err := prov.Read(ctx, platform.HostnameKeyStatic)
	if err != nil || midStatic.Value != "lab-mac-01" {
		t.Fatalf("expected HostName still applied before resume, got (%q, %v)", midStatic.Value, err)
	}

	// Resume from durable state with a brand-new Unit and verify all 3 keys
	// return to their pre-apply receipt state.
	resumedUnit := machineidentity.New(host)
	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("resumed macOS Revert: %v", err)
	}
	for _, want := range []struct {
		key contract.StateKey
		val string
	}{
		{platform.HostnameKeyStatic, "old-mac"},
		{platform.HostnameKeyPretty, "Old Mac"},
		{platform.HostnameKeyLocal, "old-mac"},
	} {
		got, err := prov.Read(ctx, want.key)
		if err != nil || got.Value != want.val {
			t.Fatalf("restored macOS %s = (%q, %v), want %q", want.key, got.Value, err, want.val)
		}
	}

	// After Revert, Status MUST report Applied: false (keys no longer match apply receipt).
	stReverted, err := resumedUnit.Status(ctx)
	if err != nil || stReverted.Applied || len(stReverted.Drift) == 0 {
		t.Fatalf("Status(after revert) = (%+v, %v), want Applied=false with drift", stReverted, err)
	}

	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat macOS Revert: %v", err)
	}
}

type recordingRunner struct {
	base  platform.CommandRunner
	mu    sync.Mutex
	calls [][]string
}

func (r *recordingRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, slices.Clone(spec.Argv))
	r.mu.Unlock()
	res, err := r.base.Run(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("base run: %w", err)
	}
	return res, nil
}

type failIfCalledRunner struct{ t *testing.T }

func (f failIfCalledRunner) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	f.t.Fatalf("unexpected fallback runner invocation (context runner was bypassed)")
	return platform.ExecResult{}, errors.New("unexpected fallback runner invocation")
}

func TestRevertClearsOnlyPreviouslyUnsetKeyWithoutTouchingOthers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{fsRoot, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// HostName starts unset (""); ComputerName and LocalHostName already match target.
	baseRunner, err := platformtest.NewFileHostnameRunner(filepath.Join(realTmp, "macos-unset.json"), platformtest.HostnameState{
		Static:        "",
		Pretty:        "Lab Mac 01",
		LocalHostName: "lab-mac-01",
	})
	if err != nil {
		t.Fatalf("NewFileHostnameRunner: %v", err)
	}
	rec := &recordingRunner{base: baseRunner}
	// Supply the real runner ONLY through context, with a fail-fast fallback
	// runner on provider/host so broken context routing can never invoke real scutil.
	ctxWithRunner := platform.WithCommandRunner(ctx, rec)
	fallback := failIfCalledRunner{t: t}
	prov := &darwin.HostnameProvider{Runner: fallback}
	host := machineidentity.NewOSHost(machineidentity.OSMacOS,
		machineidentity.WithHostnameProvider(prov),
		machineidentity.WithCommandRunner(fallback),
	)
	u := machineidentity.New(host)
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: machineidentity.OSMacOS},
		Config: map[contract.ConfigKey]string{
			machineidentity.ConfigKeyHostname:   "lab-mac-01",
			machineidentity.ConfigKeyPrettyName: "Lab Mac 01",
			machineidentity.ConfigKeyLocalName:  "lab-mac-01",
		},
	}
	cont := platformtest.NewContainment(platformtest.NewProcessTable("boot-epc014-unset"))
	wireHostnameRunner(cont, rec)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     cont,
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc014-unset"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: prov},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctxWithRunner, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(ctxWithRunner, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("engine.ApplyRoot: %v", err)
	}

	// Clear recorded calls before Revert so we inspect ONLY Revert's writes.
	rec.mu.Lock()
	rec.calls = nil
	rec.mu.Unlock()

	desc, _ := u.Describe(ctxWithRunner)
	receipt, rtx, _ := loadReceiptAndBackups(t, journalDir, desc, fsRoot)
	if err := u.Revert(ctxWithRunner, rtx, receipt); err != nil {
		t.Fatalf("Revert(unset key): %v", err)
	}

	var setCalls [][]string
	rec.mu.Lock()
	for _, argv := range rec.calls {
		if slices.Contains(argv, "--set") {
			setCalls = append(setCalls, argv)
		}
	}
	rec.mu.Unlock()
	if len(setCalls) != 1 || !slices.Contains(setCalls[0], "HostName") || setCalls[0][len(setCalls[0])-1] != "" {
		t.Fatalf("expected exactly one --set HostName \"\" call (never touching untouched keys), got %v", setCalls)
	}
	gotStatic, err := prov.Read(ctxWithRunner, platform.HostnameKeyStatic)
	if err != nil || gotStatic.Value != "" {
		t.Fatalf("HostName after Revert = (%q, %v), want empty", gotStatic.Value, err)
	}
}

func TestRootApplyRefusedWithoutApprovalAndSucceedsWithApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	etcDir := filepath.Join(fsRoot, "etc")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{etcDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	virtualHosts := machineidentity.DefaultHostsPath
	realHosts := filepath.Join(etcDir, "hosts")
	origHosts := []byte("127.0.0.1 localhost\n")
	if err := os.WriteFile(realHosts, origHosts, 0o644); err != nil { //nolint:gosec // temp /etc/hosts fixture
		t.Fatalf("write orig hosts: %v", err)
	}

	runner, err := platformtest.NewFileHostnameRunner(filepath.Join(realTmp, "linux-approval.json"), platformtest.HostnameState{
		Static:    "old-ws",
		Pretty:    "Old WS",
		Transient: "old-ws",
	})
	if err != nil {
		t.Fatalf("NewFileHostnameRunner: %v", err)
	}
	prov := &linux.HostnameProvider{Runner: runner}
	host := &rootedHost{
		OSHost: machineidentity.NewOSHost(machineidentity.OSLinux,
			machineidentity.WithHostsPath(realHosts),
			machineidentity.WithHostnameProvider(prov),
		),
		root:        fsRoot,
		virtualPath: virtualHosts,
	}
	u := machineidentity.New(host)
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: machineidentity.OSLinux},
		Config: map[contract.ConfigKey]string{
			machineidentity.ConfigKeyHostname:   "lab-ws-approved",
			machineidentity.ConfigKeyPrettyName: "Lab WS Approved",
		},
	}

	cont := platformtest.NewContainment(platformtest.NewProcessTable("boot-epc014-approval"))
	wireHostnameRunner(cont, runner)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     cont,
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc014-approval"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: prov},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 1. Direct Apply without root approval must fail with ErrRootApprovalRequired
	// and mutate neither /etc/hosts nor hostname state.
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("eng.Apply(root machine-identity without approval) = %v, want ErrRootApprovalRequired", err)
	}
	if got, _ := os.ReadFile(realHosts); !bytes.Equal(got, origHosts) { //nolint:gosec // temp file
		t.Fatalf("/etc/hosts modified on unapproved Apply: %q", got)
	}
	if st, err := prov.Read(ctx, platform.HostnameKeyStatic); err != nil || st.Value != "old-ws" {
		t.Fatalf("hostname mutated on unapproved Apply: (%q, %v)", st.Value, err)
	}

	// 2. ApplyRoot with a wrong approval phrase must fail closed with ExitPersonMustAct.
	if err := eng.ApplyRoot(ctx, u, plan, "wrong-phrase"); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("eng.ApplyRoot(wrong phrase) = %v (exit %d), want ErrRootApprovalRequired (exit %d)", err, engine.ExitCode(err), contract.ExitPersonMustAct)
	}
	if got, _ := os.ReadFile(realHosts); !bytes.Equal(got, origHosts) { //nolint:gosec // temp file
		t.Fatalf("/etc/hosts modified on declined ApplyRoot: %q", got)
	}
	if st, err := prov.Read(ctx, platform.HostnameKeyStatic); err != nil || st.Value != "old-ws" {
		t.Fatalf("hostname mutated on declined ApplyRoot: (%q, %v)", st.Value, err)
	}

	// 3. Real non-root engine (os.Geteuid() != 0) refuses StageRootPlan, Apply, and ApplyRoot.
	if os.Geteuid() != 0 {
		nonRootJournal := filepath.Join(realTmp, "journal-nonroot")
		if err := os.MkdirAll(nonRootJournal, 0o700); err != nil {
			t.Fatalf("mkdir nonRootJournal: %v", err)
		}
		nonRootCont := platformtest.NewContainment(platformtest.NewProcessTable("boot-epc014-approval-nonroot"))
		wireHostnameRunner(nonRootCont, runner)
		nonRootEng, err := engine.New(engine.Options{
			JournalDir:      nonRootJournal,
			HostLock:        filepath.Join(realTmp, "host-nonroot.lock"),
			Root:            fsRoot,
			PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
			Scope:           contract.ScopeRoot,
			Containment:     nonRootCont,
			Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc014-approval-nonroot"}},
			Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: prov},
		})
		if err != nil {
			t.Fatalf("engine.New(non-root): %v", err)
		}
		if _, err := nonRootEng.StageRootPlan(ctx, u, in, testRootFleetCommit); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.StageRootPlan = %v, want ErrRootApprovalRequired", err)
		}
		if err := nonRootEng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.Apply = %v, want ErrRootApprovalRequired", err)
		}
		if err := nonRootEng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.ApplyRoot = %v, want ErrRootApprovalRequired", err)
		}
	}

	// 4. Live drift between StageRootPlan and ApplyRoot (either /etc/hosts or
	// live hostname) is caught by CheckPreconditions under both locks and
	// refused with ErrRootInputsChanged wrapping ErrPlanDrifted.
	if err := os.WriteFile(realHosts, []byte("127.0.0.1 localhost\n# drifted\n"), 0o644); err != nil { //nolint:gosec // temp file
		t.Fatalf("write drifted hosts: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) || !errors.Is(err, machineidentity.ErrPlanDrifted) {
		t.Fatalf("eng.ApplyRoot(drifted hosts) = %v, want ErrRootInputsChanged wrapping ErrPlanDrifted", err)
	}
	if st, err := prov.Read(ctx, platform.HostnameKeyStatic); err != nil || st.Value != "old-ws" {
		t.Fatalf("hostname mutated on drifted /etc/hosts refusal: (%q, %v)", st.Value, err)
	}
	if err := os.WriteFile(realHosts, origHosts, 0o644); err != nil { //nolint:gosec // temp file
		t.Fatalf("restore orig hosts: %v", err)
	}

	if err := prov.Write(ctx, platform.HostnameKeyStatic, contract.State{Value: "drifted-ws"}); err != nil {
		t.Fatalf("drift hostname: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) || !errors.Is(err, machineidentity.ErrPlanDrifted) {
		t.Fatalf("eng.ApplyRoot(drifted hostname) = %v, want ErrRootInputsChanged wrapping ErrPlanDrifted", err)
	}
	if got, _ := os.ReadFile(realHosts); !bytes.Equal(got, origHosts) { //nolint:gosec // temp file
		t.Fatalf("/etc/hosts mutated on drifted hostname refusal: %q", got)
	}
	if err := prov.Write(ctx, platform.HostnameKeyStatic, contract.State{Value: "old-ws"}); err != nil {
		t.Fatalf("restore orig hostname: %v", err)
	}

	// 5. Control: the exact same staged plan succeeds when supplied with the valid
	// approval phrase through ApplyRoot, proving steps 1-2 failed solely because
	// of the root-approval gate.
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("eng.ApplyRoot(valid phrase) = %v, want nil", err)
	}
	if st, err := prov.Read(ctx, platform.HostnameKeyStatic); err != nil || st.Value != "lab-ws-approved" {
		t.Fatalf("static hostname after approved ApplyRoot = (%q, %v), want lab-ws-approved", st.Value, err)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify after approved ApplyRoot: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
}
