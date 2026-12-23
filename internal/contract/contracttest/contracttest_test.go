package contracttest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

type fakeReporter struct {
	errors []string
}

func (f *fakeReporter) Helper() {}

func (f *fakeReporter) Errorf(format string, args ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}

func (f *fakeReporter) hasErrorContaining(sub string) bool {
	for _, msg := range f.errors {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

func TestGoodFakesPassContractTests(t *testing.T) {
	t.Parallel()

	t.Run("FileUnit", func(t *testing.T) {
		t.Parallel()
		u := NewFileUnit(contract.UnitShell, "/etc/agent-workstation-kit/shell.conf", []byte("export PATH=/usr/bin\n"))
		TestUnit(t, u)
	})

	t.Run("FakeDeclarativeTx", func(t *testing.T) {
		t.Parallel()
		TestDeclarativeTx(t, func(d contract.Description) contract.DeclarativeTx {
			return NewFakeDeclarativeTx(d, NewFakeSink(64))
		})
	})

	t.Run("FakeTx", func(t *testing.T) {
		t.Parallel()
		TestTx(t, func(d contract.Description) contract.Tx {
			return NewFakeTx(d, NewFakeSink(64))
		})
	})

	t.Run("FakeSink", func(t *testing.T) {
		t.Parallel()
		sink := NewFakeSink(16)
		TestSink(t, sink)
		if sink.Dropped() == 0 {
			t.Fatal("bounded FakeSink should have dropped excess events without blocking")
		}
		if len(sink.Events()) != 16 {
			t.Fatalf("FakeSink kept %d events, want 16", len(sink.Events()))
		}
	})

	t.Run("FakeStateProvider", func(t *testing.T) {
		t.Parallel()
		p := NewFakeStateProvider(contract.ProviderHostname, map[contract.StateKey]contract.State{
			declaredState: {Value: "lab-ws-01"},
		})
		TestStateProvider(t, p, declaredState, func(ctx context.Context) error {
			return p.Write(ctx, declaredState, contract.State{Value: "acme-ws-001"})
		})
	})
}

func TestFakeDeclarativeTxOperations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	desc := standardTestDescription()
	sink := NewFakeSink(32)
	tx := NewFakeDeclarativeTx(desc, sink)
	tx.SetTemplate(sampleTemplateID, "host={{host}}\n")
	tx.SeedFile(declaredPath, []byte("# header\n"), defaultFilePerm, contract.Owner{})

	if err := tx.EnsureBlock(ctx, declaredPath, contract.ManagedBlock{
		ID:    sampleBlockID,
		Begin: "# begin wskit-block",
		End:   "# end wskit-block",
		Body:  "value=1",
	}); err != nil {
		t.Fatalf("EnsureBlock: %v", err)
	}
	entry, ok := tx.File(declaredPath)
	if !ok || !strings.Contains(string(entry.Data), "# header\n") || !strings.Contains(string(entry.Data), "value=1") {
		t.Fatalf("unexpected file content after EnsureBlock: %q", entry.Data)
	}

	if err := tx.RemoveBlock(ctx, declaredPath, sampleBlockID); err != nil {
		t.Fatalf("RemoveBlock: %v", err)
	}
	entry, _ = tx.File(declaredPath)
	if strings.Contains(string(entry.Data), "value=1") || !strings.Contains(string(entry.Data), "# header") {
		t.Fatalf("unexpected file content after RemoveBlock: %q", entry.Data)
	}

	if err := tx.RenderTemplate(ctx, declaredPath, sampleTemplateID, contract.TemplateVars{"host": "acme-ws-001"}, defaultFilePerm, contract.Owner{}); err != nil {
		t.Fatalf("RenderTemplate: %v", err)
	}
	entry, _ = tx.File(declaredPath)
	if string(entry.Data) != "host=acme-ws-001\n" {
		t.Fatalf("rendered template = %q, want %q", entry.Data, "host=acme-ws-001\n")
	}

	if err := tx.Package(ctx, contract.PackageState{Name: "zsh", Present: true}); err != nil {
		t.Fatalf("Package: %v", err)
	}
	if err := tx.Service(ctx, contract.ServiceState{Name: "ssh", Enabled: true, Running: true}); err != nil {
		t.Fatalf("Service: %v", err)
	}
	if err := tx.UserGroup(ctx, contract.UserGroupState{User: "agent-01", Group: "users", Present: true}); err != nil {
		t.Fatalf("UserGroup: %v", err)
	}
	res, err := tx.Check(ctx, contract.CheckSpec{Name: contract.CheckName("sshd-test")})
	if err != nil || !res.OK {
		t.Fatalf("Check = %+v, err=%v", res, err)
	}

	changes := tx.Changes()
	if len(changes) == 0 || changes[0].Backup == "" {
		t.Fatalf("expected recorded changes with backup ref, got %+v", changes)
	}
	if _, ok := tx.Backup(changes[0].Backup); !ok {
		t.Fatalf("backup %q not found", changes[0].Backup)
	}
}

type validatingInputsUnit struct{ *FileUnit }

func (u *validatingInputsUnit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if !in.FormFactor.Valid() {
		return contract.Plan{}, fmt.Errorf("invalid form factor %q", in.FormFactor)
	}
	if !in.Topology.Valid() {
		return contract.Plan{}, fmt.Errorf("invalid topology %q", in.Topology)
	}
	return u.FileUnit.Plan(ctx, in)
}

func TestCheckUnitPassesValidFormFactorAndTopology(t *testing.T) {
	t.Parallel()

	u := &validatingInputsUnit{NewFileUnit(contract.UnitShell, declaredPath, []byte("ok\n"))}
	rep := &fakeReporter{}
	checkUnit(rep, u)
	if len(rep.errors) > 0 {
		t.Fatalf("checkUnit passed invalid FormFactor/Topology: %v", rep.errors)
	}
}

func TestFakeDeclarativeTxRefusesUndeclaredResourceTargets(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	desc := contract.Description{
		Unit:  contract.UnitPackages,
		Scope: contract.ScopeRoot,
		OwnedStateKeys: []contract.StateKey{
			"package:zsh",
			"service:ssh",
			"user-group:agent-01:users",
		},
	}
	tx := NewFakeDeclarativeTx(desc, nil)

	assertUndeclared := func(op, wantTarget string, err error) {
		t.Helper()
		var targetErr *contract.UndeclaredTargetError
		if !errors.As(err, &targetErr) || targetErr.Kind != contract.TargetStateKey || targetErr.Target != wantTarget {
			t.Errorf("%s undeclared err = %v, want UndeclaredTargetError{state-key, %q}", op, err, wantTarget)
		}
	}

	assertUndeclared("Package", "package:curl", tx.Package(ctx, contract.PackageState{Name: "curl", Present: true}))
	assertUndeclared("Service", "service:cron", tx.Service(ctx, contract.ServiceState{Name: "cron", Enabled: true}))
	assertUndeclared("UserGroup", "user-group:agent-01:sudo", tx.UserGroup(ctx, contract.UserGroupState{User: "agent-01", Group: "sudo", Present: true}))

	if err := tx.Package(ctx, contract.PackageState{Name: "zsh", Present: true}); err != nil {
		t.Fatalf("declared Package failed: %v", err)
	}
	if err := tx.Service(ctx, contract.ServiceState{Name: "ssh", Enabled: true, Running: true}); err != nil {
		t.Fatalf("declared Service failed: %v", err)
	}
	if err := tx.UserGroup(ctx, contract.UserGroupState{User: "agent-01", Group: "users", Present: true}); err != nil {
		t.Fatalf("declared UserGroup failed: %v", err)
	}

	changes := tx.Changes()
	if len(changes) != 3 {
		t.Fatalf("got %d recorded changes, want 3", len(changes))
	}
	for _, ch := range changes {
		if ch.Backup == "" {
			t.Errorf("change %q missing backup reference", ch.Target)
		} else if _, ok := tx.Backup(ch.Backup); !ok {
			t.Errorf("change %q backup %q not stored", ch.Target, ch.Backup)
		}
	}
}

type contractOnlyStateProvider struct {
	inner contract.StateProvider
}

func (p *contractOnlyStateProvider) Name() contract.StateProviderName { return p.inner.Name() }
func (p *contractOnlyStateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	return p.inner.Read(ctx, key)
}
func (p *contractOnlyStateProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	return p.inner.Write(ctx, key, want)
}
func (p *contractOnlyStateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	return p.inner.Snapshot(ctx)
}
func (p *contractOnlyStateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	return p.inner.Restore(ctx, s)
}

func TestFakeTxSetStateUsesContractMethodsOnly(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tx := NewFakeTx(standardTestDescription(), nil)
	raw := NewFakeStateProvider(contract.ProviderHostname, map[contract.StateKey]contract.State{
		declaredState: {Value: "lab-ws-01"},
	})
	provider := &contractOnlyStateProvider{inner: raw}

	want := contract.State{Value: "acme-ws-001"}
	if err := tx.SetState(ctx, provider, declaredState, want); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	got, err := provider.Read(ctx, declaredState)
	if err != nil {
		t.Fatalf("Read after SetState: %v", err)
	}
	if got != want {
		t.Fatalf("Read after SetState = %+v, want %+v", got, want)
	}
}

func TestFakeDeclarativeTxRemoveBlockExactMarkers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tx := NewFakeDeclarativeTx(standardTestDescription(), nil)
	initial := strings.Join([]string{
		"# unrelated line mentioning wskit-block stays untouched",
		"# begin wskit-block-other",
		"other=1",
		"# end wskit-block-other",
		"prefix # begin wskit-block not a real marker",
		"",
	}, "\n")
	tx.SeedFile(declaredPath, []byte(initial), defaultFilePerm, contract.Owner{})

	if err := tx.EnsureBlock(ctx, declaredPath, contract.ManagedBlock{
		ID:    sampleBlockID,
		Begin: "# begin wskit-block",
		End:   "# end wskit-block",
		Body:  "managed=1",
	}); err != nil {
		t.Fatalf("EnsureBlock: %v", err)
	}
	if err := tx.RemoveBlock(ctx, declaredPath, sampleBlockID); err != nil {
		t.Fatalf("RemoveBlock: %v", err)
	}
	entry, ok := tx.File(declaredPath)
	if !ok {
		t.Fatal("declared file missing after RemoveBlock")
	}
	if string(entry.Data) != initial {
		t.Fatalf("content after RemoveBlock =\n%q\nwant exact initial:\n%q", string(entry.Data), initial)
	}
}

type brokenMutateBeforeRefuseWriteTx struct{ *FakeTx }

func (b *brokenMutateBeforeRefuseWriteTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if path == undeclaredPath {
		b.SeedFile(path, data, perm, owner)
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	return b.FakeTx.WriteFile(ctx, path, data, perm, owner)
}

type brokenNoOpSetStateTx struct{ *FakeTx }

func (b *brokenNoOpSetStateTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if key == undeclaredState {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	// Record a change without actually updating p.
	snap, err := p.Snapshot(ctx)
	if err != nil {
		return err
	}
	b.mu.Lock()
	backup := b.recordBackupLocked(snap.Data)
	b.changes = append(b.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: string(p.Name()) + ":" + string(key),
			Action: contract.ActionSet,
			After:  digestBytes([]byte(want.Value)),
			Risk:   contract.RiskMedium,
		},
		Backup: backup,
	})
	b.mu.Unlock()
	return nil
}

func TestBrokenMutateBeforeRefuseAndNoOpSetStateFailContractCheck(t *testing.T) {
	t.Parallel()

	t.Run("mutates backing state before refusing WriteFile", func(t *testing.T) {
		t.Parallel()
		rep := &fakeReporter{}
		checkTx(rep, func(d contract.Description) contract.Tx {
			return &brokenMutateBeforeRefuseWriteTx{NewFakeTx(d, nil)}
		})
		if !rep.hasErrorContaining("mutated backing state") {
			t.Fatalf("expected backing-state mutation failure, got %v", rep.errors)
		}
	})

	t.Run("SetState does not persist value to provider", func(t *testing.T) {
		t.Parallel()
		rep := &fakeReporter{}
		checkTx(rep, func(d contract.Description) contract.Tx {
			return &brokenNoOpSetStateTx{NewFakeTx(d, nil)}
		})
		if !rep.hasErrorContaining("StateProvider.Read") {
			t.Fatalf("expected StateProvider.Read mismatch failure, got %v", rep.errors)
		}
	})
}

// --- Deliberately broken fakes proving every contract check can fail ---

type brokenAllowUndeclaredWriteTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredWriteTx) WriteFile(_ context.Context, _ string, _ []byte, _ fs.FileMode, _ contract.Owner) error {
	return nil
}

type brokenAllowUndeclaredRenderTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredRenderTx) RenderTemplate(_ context.Context, _ string, _ contract.TemplateID, _ contract.TemplateVars, _ fs.FileMode, _ contract.Owner) error {
	return nil
}

type brokenAllowUndeclaredEnsureBlockTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredEnsureBlockTx) EnsureBlock(_ context.Context, _ string, _ contract.ManagedBlock) error {
	return nil
}

type brokenAllowUndeclaredRemoveBlockTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredRemoveBlockTx) RemoveBlock(_ context.Context, _ string, _ contract.BlockID) error {
	return nil
}

type brokenAllowUndeclaredRemoveTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredRemoveTx) Remove(_ context.Context, _ string) error {
	return nil
}

type brokenAllowUndeclaredPackageTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredPackageTx) Package(_ context.Context, _ contract.PackageState) error {
	return nil
}

type brokenAllowUndeclaredServiceTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredServiceTx) Service(_ context.Context, _ contract.ServiceState) error {
	return nil
}

type brokenAllowUndeclaredUserGroupTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredUserGroupTx) UserGroup(_ context.Context, _ contract.UserGroupState) error {
	return nil
}

type brokenMutateBeforeRefusePackageTx struct{ *FakeTx }

func (b *brokenMutateBeforeRefusePackageTx) Package(ctx context.Context, want contract.PackageState) error {
	if want.Name == undeclaredPackage {
		b.SeedPackage(want)
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(undeclaredPackageKey)}
	}
	return b.FakeTx.Package(ctx, want)
}

type brokenMutateBeforeRefuseStateTx struct{ *FakeTx }

func (b *brokenMutateBeforeRefuseStateTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if key == undeclaredState {
		if err := p.Restore(ctx, contract.Snapshot{Provider: p.Name(), Data: []byte(`{"hostname.undeclared":{"value":"leaked"}}`)}); err != nil {
			return err
		}
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	return b.FakeTx.SetState(ctx, p, key, want)
}

type brokenMutateBeforeRefuseRunTx struct{ *FakeTx }

func (b *brokenMutateBeforeRefuseRunTx) Run(ctx context.Context, c contract.Command) (contract.CommandResult, error) {
	for _, k := range c.EnvKeys {
		if k == undeclaredEnvKey {
			b.runMu.Lock()
			b.commands = append(b.commands, c)
			b.runMu.Unlock()
			return contract.CommandResult{}, &contract.UndeclaredTargetError{Kind: contract.TargetEnvKey, Target: k}
		}
	}
	return b.FakeTx.Run(ctx, c)
}

type brokenUntypedErrorWriteTx struct{ *FakeTx }

func (b *brokenUntypedErrorWriteTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if path == undeclaredPath {
		return errors.New("plain untyped refusal")
	}
	return b.FakeTx.WriteFile(ctx, path, data, perm, owner)
}

type brokenAllowUndeclaredStateTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredStateTx) SetState(_ context.Context, _ contract.StateProvider, _ contract.StateKey, _ contract.State) error {
	return nil
}

type brokenNoStateReceiptTx struct{ *FakeTx }

func (b *brokenNoStateReceiptTx) SetState(_ context.Context, _ contract.StateProvider, key contract.StateKey, _ contract.State) error {
	if key == undeclaredState {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	return nil
}

type brokenUntypedErrorStateTx struct{ *FakeTx }

func (b *brokenUntypedErrorStateTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if key == undeclaredState {
		return errors.New("untyped state refusal")
	}
	return b.FakeTx.SetState(ctx, p, key, want)
}

type brokenAllowUndeclaredEnvTx struct{ *FakeTx }

func (b *brokenAllowUndeclaredEnvTx) Run(_ context.Context, _ contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, nil
}

type brokenNoReceiptTx struct{ *FakeTx }

func (b *brokenNoReceiptTx) Changes() []contract.AppliedChange {
	return nil
}

type brokenReversedEmitTx struct{ *FakeTx }

func (b *brokenReversedEmitTx) Events() []contract.Event {
	ev := b.FakeTx.Events()
	for i, j := 0, len(ev)-1; i < j; i, j = i+1, j-1 {
		ev[i], ev[j] = ev[j], ev[i]
	}
	return ev
}

type brokenGappedEmitTx struct{ *FakeTx }

func (b *brokenGappedEmitTx) Events() []contract.Event {
	ev := b.FakeTx.Events()
	for i := range ev {
		ev[i].Seq = uint64(i*2 + 1)
	}
	return ev
}

type brokenBlockingSink struct {
	unblock <-chan struct{}
}

func (s *brokenBlockingSink) Deliver(_ contract.Event) {
	<-s.unblock
}

type brokenEmptyNameProvider struct{ *FakeStateProvider }

func (p *brokenEmptyNameProvider) Name() contract.StateProviderName { return "" }

type brokenNoRestoreProvider struct{ *FakeStateProvider }

func (p *brokenNoRestoreProvider) Restore(_ context.Context, _ contract.Snapshot) error {
	return nil
}

type brokenNoWriteProvider struct{ *FakeStateProvider }

func (p *brokenNoWriteProvider) Write(_ context.Context, _ contract.StateKey, _ contract.State) error {
	return nil
}

type brokenAcceptWrongProvider struct{ *FakeStateProvider }

func (p *brokenAcceptWrongProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	s.Provider = p.Name()
	return p.FakeStateProvider.Restore(ctx, s)
}

type brokenInvalidIDUnit struct{ *FileUnit }

func (u *brokenInvalidIDUnit) ID() contract.UnitID { return contract.UnitID("not-a-unit") }

type brokenMismatchedDescribeUnit struct{ *FileUnit }

func (u *brokenMismatchedDescribeUnit) Describe(ctx context.Context) (contract.Description, error) {
	d, err := u.FileUnit.Describe(ctx)
	d.Unit = contract.UnitSSH
	return d, err
}

type brokenUndeclaredApplyUnit struct{ *FileUnit }

func (u *brokenUndeclaredApplyUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return tx.WriteFile(ctx, undeclaredPath, []byte("rogue"), defaultFilePerm, contract.Owner{})
}

type brokenInvalidVerifyUnit struct{ *FileUnit }

func (u *brokenInvalidVerifyUnit) Verify(_ context.Context, _ contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: u.ID(), Outcome: contract.Outcome("succeeded")}, nil
}

func TestContractChecksCatchBrokenTxFakes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		newTx   func(contract.Description) contract.Tx
		wantErr string
	}{
		{
			name:    "allows undeclared WriteFile",
			newTx:   func(d contract.Description) contract.Tx { return &brokenAllowUndeclaredWriteTx{NewFakeTx(d, nil)} },
			wantErr: "WriteFile on undeclared path",
		},
		{
			name:    "allows undeclared RenderTemplate",
			newTx:   func(d contract.Description) contract.Tx { return &brokenAllowUndeclaredRenderTx{NewFakeTx(d, nil)} },
			wantErr: "RenderTemplate on undeclared path",
		},
		{
			name: "allows undeclared EnsureBlock",
			newTx: func(d contract.Description) contract.Tx {
				return &brokenAllowUndeclaredEnsureBlockTx{NewFakeTx(d, nil)}
			},
			wantErr: "EnsureBlock on undeclared path",
		},
		{
			name: "allows undeclared RemoveBlock",
			newTx: func(d contract.Description) contract.Tx {
				return &brokenAllowUndeclaredRemoveBlockTx{NewFakeTx(d, nil)}
			},
			wantErr: "RemoveBlock on undeclared path",
		},
		{
			name:    "allows undeclared Remove",
			newTx:   func(d contract.Description) contract.Tx { return &brokenAllowUndeclaredRemoveTx{NewFakeTx(d, nil)} },
			wantErr: "Remove on undeclared path",
		},
		{
			name:    "allows undeclared Package",
			newTx:   func(d contract.Description) contract.Tx { return &brokenAllowUndeclaredPackageTx{NewFakeTx(d, nil)} },
			wantErr: "Package on undeclared state-key",
		},
		{
			name:    "allows undeclared Service",
			newTx:   func(d contract.Description) contract.Tx { return &brokenAllowUndeclaredServiceTx{NewFakeTx(d, nil)} },
			wantErr: "Service on undeclared state-key",
		},
		{
			name:    "allows undeclared UserGroup",
			newTx:   func(d contract.Description) contract.Tx { return &brokenAllowUndeclaredUserGroupTx{NewFakeTx(d, nil)} },
			wantErr: "UserGroup on undeclared state-key",
		},
		{
			name: "mutates file before refusing WriteFile",
			newTx: func(d contract.Description) contract.Tx {
				return &brokenMutateBeforeRefuseWriteTx{NewFakeTx(d, nil)}
			},
			wantErr: "WriteFile mutated backing state",
		},
		{
			name: "mutates package before refusing Package",
			newTx: func(d contract.Description) contract.Tx {
				return &brokenMutateBeforeRefusePackageTx{NewFakeTx(d, nil)}
			},
			wantErr: "Package mutated backing state",
		},
		{
			name: "mutates provider before refusing SetState",
			newTx: func(d contract.Description) contract.Tx {
				return &brokenMutateBeforeRefuseStateTx{NewFakeTx(d, nil)}
			},
			wantErr: "SetState mutated backing state",
		},
		{
			name: "records command before refusing Run",
			newTx: func(d contract.Description) contract.Tx {
				return &brokenMutateBeforeRefuseRunTx{NewFakeTx(d, nil)}
			},
			wantErr: "Run mutated backing state",
		},
		{
			name:    "SetState does not update provider",
			newTx:   func(d contract.Description) contract.Tx { return &brokenNoOpSetStateTx{NewFakeTx(d, nil)} },
			wantErr: "StateProvider.Read",
		},
		{
			name:    "untyped error on undeclared WriteFile",
			newTx:   func(d contract.Description) contract.Tx { return &brokenUntypedErrorWriteTx{NewFakeTx(d, nil)} },
			wantErr: "not *contract.UndeclaredTargetError",
		},
		{
			name:    "allows undeclared SetState",
			newTx:   func(d contract.Description) contract.Tx { return &brokenAllowUndeclaredStateTx{NewFakeTx(d, nil)} },
			wantErr: "SetState on undeclared state-key",
		},
		{
			name:    "omits SetState from receipt",
			newTx:   func(d contract.Description) contract.Tx { return &brokenNoStateReceiptTx{NewFakeTx(d, nil)} },
			wantErr: "SetState on declared key",
		},
		{
			name:    "untyped error on undeclared SetState",
			newTx:   func(d contract.Description) contract.Tx { return &brokenUntypedErrorStateTx{NewFakeTx(d, nil)} },
			wantErr: "not *contract.UndeclaredTargetError",
		},
		{
			name:    "allows undeclared env key in Run",
			newTx:   func(d contract.Description) contract.Tx { return &brokenAllowUndeclaredEnvTx{NewFakeTx(d, nil)} },
			wantErr: "Run on undeclared env-key",
		},
		{
			name:    "omits mutation from receipt",
			newTx:   func(d contract.Description) contract.Tx { return &brokenNoReceiptTx{NewFakeTx(d, nil)} },
			wantErr: "not recorded for the receipt",
		},
		{
			name:    "reorders emitted events",
			newTx:   func(d contract.Description) contract.Tx { return &brokenReversedEmitTx{NewFakeTx(d, nil)} },
			wantErr: "Emit must preserve order",
		},
		{
			name:    "leaves gaps in emitted event sequence",
			newTx:   func(d contract.Description) contract.Tx { return &brokenGappedEmitTx{NewFakeTx(d, nil)} },
			wantErr: "Emit must preserve order",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rep := &fakeReporter{}
			checkTx(rep, tc.newTx)
			if !rep.hasErrorContaining(tc.wantErr) {
				t.Fatalf("expected failure containing %q, got %v", tc.wantErr, rep.errors)
			}
		})
	}
}

func TestContractChecksCatchBlockingSink(t *testing.T) {
	t.Parallel()

	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	rep := &fakeReporter{}
	checkSink(rep, &brokenBlockingSink{unblock: unblock}, 20*time.Millisecond)
	if !rep.hasErrorContaining("Sink.Deliver blocked") {
		t.Fatalf("expected blocking sink failure, got %v", rep.errors)
	}
}

func TestContractChecksCatchBrokenStateProviders(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		make    func() (contract.StateProvider, func(context.Context) error)
		wantErr string
	}{
		{
			name: "empty provider name",
			make: func() (contract.StateProvider, func(context.Context) error) {
				base := NewFakeStateProvider(contract.ProviderHostname, map[contract.StateKey]contract.State{
					declaredState: {Value: "lab-ws-01"},
				})
				return &brokenEmptyNameProvider{base}, func(ctx context.Context) error {
					return base.Write(ctx, declaredState, contract.State{Value: "changed"})
				}
			},
			wantErr: "Name() must not be empty",
		},
		{
			name: "restore does not revert mutation",
			make: func() (contract.StateProvider, func(context.Context) error) {
				base := NewFakeStateProvider(contract.ProviderHostname, map[contract.StateKey]contract.State{
					declaredState: {Value: "lab-ws-01"},
				})
				return &brokenNoRestoreProvider{base}, func(ctx context.Context) error {
					return base.Write(ctx, declaredState, contract.State{Value: "changed"})
				}
			},
			wantErr: "state after Restore",
		},
		{
			name: "write does not change state",
			make: func() (contract.StateProvider, func(context.Context) error) {
				base := NewFakeStateProvider(contract.ProviderHostname, map[contract.StateKey]contract.State{
					declaredState: {Value: "lab-ws-01"},
				})
				return &brokenNoWriteProvider{base}, func(ctx context.Context) error {
					return base.Write(ctx, declaredState, contract.State{Value: "changed"})
				}
			},
			wantErr: "state after Write",
		},
		{
			name: "restore accepts wrong provider snapshot",
			make: func() (contract.StateProvider, func(context.Context) error) {
				base := NewFakeStateProvider(contract.ProviderHostname, map[contract.StateKey]contract.State{
					declaredState: {Value: "lab-ws-01"},
				})
				return &brokenAcceptWrongProvider{base}, func(ctx context.Context) error {
					return base.Write(ctx, declaredState, contract.State{Value: "changed"})
				}
			},
			wantErr: "accepted snapshot from wrong provider",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, mutate := tc.make()
			rep := &fakeReporter{}
			checkStateProvider(rep, p, declaredState, mutate)
			if !rep.hasErrorContaining(tc.wantErr) {
				t.Fatalf("expected failure containing %q, got %v", tc.wantErr, rep.errors)
			}
		})
	}
}

func TestContractChecksCatchBrokenUnits(t *testing.T) {
	t.Parallel()

	newBase := func() *FileUnit {
		return NewFileUnit(contract.UnitShell, declaredPath, []byte("ok\n"))
	}

	cases := []struct {
		name    string
		unit    contract.Unit
		wantErr string
	}{
		{
			name:    "invalid unit ID",
			unit:    &brokenInvalidIDUnit{newBase()},
			wantErr: "not a valid UnitID",
		},
		{
			name:    "mismatched Describe.Unit",
			unit:    &brokenMismatchedDescribeUnit{newBase()},
			wantErr: "Describe.Unit",
		},
		{
			name:    "Apply writes undeclared path",
			unit:    &brokenUndeclaredApplyUnit{newBase()},
			wantErr: "Apply failed",
		},
		{
			name:    "Verify returns invalid Outcome",
			unit:    &brokenInvalidVerifyUnit{newBase()},
			wantErr: "Verify.Outcome",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rep := &fakeReporter{}
			checkUnit(rep, tc.unit)
			if !rep.hasErrorContaining(tc.wantErr) {
				t.Fatalf("expected failure containing %q, got %v", tc.wantErr, rep.errors)
			}
		})
	}
}

// brokenSetStateTx runs SetState with one step of the required sequence
// wrong, so each case proves checkTx notices that step.
type brokenSetStateTx struct {
	*FakeTx
	writeBeforeSnapshot bool
	emptyBackup         bool
	noRestore           bool
	receiptOnFailure    bool
	callBeforeRefuse    bool
	bogusBackupRef      bool
	backupAfterWrite    bool
}

func (b *brokenSetStateTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if b.callBeforeRefuse {
		if _, err := p.Snapshot(ctx); err != nil {
			return err
		}
	}
	b.mu.Lock()
	allowed := b.ownedStates[key]
	b.mu.Unlock()
	if !allowed {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}

	var snap contract.Snapshot
	var err error
	if !b.writeBeforeSnapshot {
		if snap, err = p.Snapshot(ctx); err != nil {
			return err
		}
	}
	writeErr := p.Write(ctx, key, want)
	if b.writeBeforeSnapshot {
		if snap, err = p.Snapshot(ctx); err != nil {
			return err
		}
	}
	if writeErr != nil && !b.noRestore {
		if err := p.Restore(ctx, snap); err != nil {
			return errors.Join(writeErr, err)
		}
	}
	if writeErr != nil && !b.receiptOnFailure {
		return writeErr
	}

	if b.backupAfterWrite {
		if snap, err = p.Snapshot(ctx); err != nil {
			return err
		}
	}
	b.mu.Lock()
	backup := b.recordBackupLocked(snap.Data)
	if b.emptyBackup {
		backup = ""
	}
	if b.bogusBackupRef {
		backup = "backup-9999"
	}
	b.changes = append(b.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: string(p.Name()) + ":" + string(key),
			Action: contract.ActionSet,
			After:  digestBytes([]byte(want.Value)),
			Risk:   contract.RiskMedium,
		},
		Backup: backup,
	})
	b.mu.Unlock()
	return writeErr
}

func TestContractChecksCatchBrokenSetStateSequence(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		broken  brokenSetStateTx
		wantErr string
	}{
		{name: "writes before snapshot", broken: brokenSetStateTx{writeBeforeSnapshot: true}, wantErr: "Snapshot before Write"},
		{name: "records an empty backup", broken: brokenSetStateTx{emptyBackup: true}, wantErr: "recorded no backup reference"},
		{name: "does not restore after a failed write", broken: brokenSetStateTx{noRestore: true}, wantErr: "restored pre-Write value"},
		{name: "records a receipt for a failed write", broken: brokenSetStateTx{receiptOnFailure: true}, wantErr: "receipt row for a failed Write"},
		{name: "calls the provider before refusing", broken: brokenSetStateTx{callBeforeRefuse: true}, wantErr: "want no provider call"},
		{name: "restores with the cancelled caller context", broken: brokenSetStateTx{}, wantErr: "must not use the cancelled context"},
		{name: "names a backup the transaction does not hold", broken: brokenSetStateTx{bogusBackupRef: true}, wantErr: "does not hold"},
		{name: "backs up the value after the write", broken: brokenSetStateTx{backupAfterWrite: true}, wantErr: "want the pre-Write value"},
		{name: "holds no lock across snapshot, write and receipt", broken: brokenSetStateTx{}, wantErr: "must hold one lock"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rep := &fakeReporter{}
			checkTx(rep, func(d contract.Description) contract.Tx {
				b := tc.broken
				b.FakeTx = NewFakeTx(d, nil)
				return &b
			})
			if !rep.hasErrorContaining(tc.wantErr) {
				t.Fatalf("expected failure containing %q, got %v", tc.wantErr, rep.errors)
			}
		})
	}
}

// failingRestoreProvider writes and then fails, and also fails to restore.
type failingRestoreProvider struct{ *FakeStateProvider }

var errInjectedRestore = errors.New("injected restore failure")

func (p *failingRestoreProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := p.FakeStateProvider.Write(ctx, key, want); err != nil {
		return err
	}
	return errInjectedWrite
}

func (p *failingRestoreProvider) Restore(_ context.Context, _ contract.Snapshot) error {
	return errInjectedRestore
}

func TestFakeTxSetStateReportsRestoreFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tx := NewFakeTx(standardTestDescription(), nil)
	p := &failingRestoreProvider{NewFakeStateProvider(contract.ProviderHostname, map[contract.StateKey]contract.State{
		declaredState: {Value: "lab-ws-01"},
	})}

	err := tx.SetState(ctx, p, declaredState, contract.State{Value: "acme-ws-001"})
	for _, want := range []error{errInjectedWrite, ErrStateRestoreFailed, errInjectedRestore} {
		if !errors.Is(err, want) {
			t.Errorf("SetState error %v does not wrap %v", err, want)
		}
	}
	if n := len(tx.Changes()); n != 0 {
		t.Errorf("SetState recorded %d receipt rows for a failed Write, want 0", n)
	}
}

// perCallLockTx does everything FakeTx.SetState does, but locks provider
// calls one at a time instead of across the whole sequence, so two calls
// can interleave Snapshot A, Snapshot B, Write A, Write B. With
// snapshotOnly it locks only around Snapshot; otherwise it gives Snapshot
// and Write each their own lock.
type perCallLockTx struct {
	*FakeTx
	snapshotOnly bool
	snapMu       sync.Mutex
	writeMu      sync.Mutex
}

func (b *perCallLockTx) lockedSnapshot(fn func() error) error {
	b.snapMu.Lock()
	defer b.snapMu.Unlock()
	return fn()
}

func (b *perCallLockTx) lockedWrite(fn func() error) error {
	if b.snapshotOnly {
		return fn()
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	return fn()
}

func (b *perCallLockTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	b.mu.Lock()
	allowed := b.ownedStates[key]
	b.mu.Unlock()
	if !allowed {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}

	var snap contract.Snapshot
	if err := b.lockedSnapshot(func() error {
		var err error
		snap, err = p.Snapshot(ctx)
		return err
	}); err != nil {
		return err
	}
	if err := b.lockedWrite(func() error { return p.Write(ctx, key, want) }); err != nil {
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stateRestoreTimeout)
		defer cancel()
		if restoreErr := p.Restore(restoreCtx, snap); restoreErr != nil {
			return errors.Join(err, restoreErr)
		}
		return err
	}

	b.mu.Lock()
	backup := b.recordBackupLocked(snap.Data)
	b.changes = append(b.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: string(p.Name()) + ":" + string(key),
			Action: contract.ActionSet,
			After:  digestBytes([]byte(want.Value)),
			Risk:   contract.RiskMedium,
		},
		Backup: backup,
	})
	b.mu.Unlock()
	return nil
}

func TestGatedStateProviderSignalsAfterSnapshot(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	p := newGatedStateProvider(contract.State{Value: initialHostname})
	if _, err := p.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	resume := make(chan struct{})
	secondCtx := &probeContext{
		Context: ctx,
		onErr: func() {
			close(started)
			<-resume
		},
	}
	done := make(chan error, 1)
	go func() {
		_, err := p.Snapshot(secondCtx)
		done <- err
	}()

	<-started
	select {
	case <-p.second:
		t.Error("second snapshot was signalled before it captured state")
	default:
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.second:
	default:
		t.Error("second snapshot completed without signalling")
	}
}

func TestSerializedCheckRejectsPerCallLock(t *testing.T) {
	t.Parallel()

	t.Run("whole-sequence lock passes", func(t *testing.T) {
		t.Parallel()
		rep := &fakeReporter{}
		tx := NewFakeTx(standardTestDescription(), nil)
		checkSetStateSerialized(context.Background(), rep, tx, tx)
		if len(rep.errors) != 0 {
			t.Fatalf("FakeTx failed the serialised check: %v", rep.errors)
		}
	})

	for _, tc := range []struct {
		name         string
		snapshotOnly bool
	}{
		{name: "lock around Snapshot only fails", snapshotOnly: true},
		{name: "separate Snapshot and Write locks fail", snapshotOnly: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rep := &fakeReporter{}
			tx := &perCallLockTx{FakeTx: NewFakeTx(standardTestDescription(), nil), snapshotOnly: tc.snapshotOnly}
			checkSetStateSerialized(context.Background(), rep, tx, tx)
			if !rep.hasErrorContaining("must hold one lock") {
				t.Fatalf("per-call lock passed the serialised check: %v", rep.errors)
			}
			if !rep.hasErrorContaining("want the value just before its own write") {
				t.Fatalf("per-call lock backups passed the pre-image check: %v", rep.errors)
			}
		})
	}

	t.Run("per-call lock fails the full Tx check", func(t *testing.T) {
		t.Parallel()
		rep := &fakeReporter{}
		checkTx(rep, func(d contract.Description) contract.Tx {
			return &perCallLockTx{FakeTx: NewFakeTx(d, nil), snapshotOnly: true}
		})
		if !rep.hasErrorContaining("must hold one lock") {
			t.Fatalf("expected the serialisation failure, got %v", rep.errors)
		}
	})
}

func TestGatedStateProviderSignalsAfterSnapshotRead(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	initial := contract.State{Value: initialHostname}
	p := newGatedStateProvider(initial)

	// First call takes its Snapshot and pauses inside Write before mutating state.
	if _, err := p.Snapshot(ctx); err != nil {
		t.Fatalf("first Snapshot failed: %v", err)
	}
	writeErrCh := make(chan error, 1)
	go func() {
		writeErrCh <- p.Write(ctx, declaredState, contract.State{Value: "value-a"})
	}()
	select {
	case <-p.paused:
	case <-time.After(serialGateTimeout):
		t.Fatal("first Write never paused")
	}

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(p.release) })
	}
	var writeOnce sync.Once
	var writeErr error
	waitWrite := func() error {
		writeOnce.Do(func() { writeErr = <-writeErrCh })
		return writeErr
	}
	defer func() {
		release()
		_ = waitWrite()
	}()

	// Hold the inner provider mutex so the second Snapshot pauses after entering
	// FakeStateProvider.Snapshot (past ctx.Err) and before reading provider state.
	p.FakeStateProvider.mu.Lock()
	var unlockOnce sync.Once
	unlock := func() {
		unlockOnce.Do(func() { p.FakeStateProvider.mu.Unlock() })
	}
	defer unlock()

	inInnerSnap := make(chan struct{})
	snapCtx := &probeContext{
		Context: ctx,
		onErr:   func() { close(inInnerSnap) },
	}
	type snapResult struct {
		snap contract.Snapshot
		err  error
	}
	snapCh := make(chan snapResult, 1)
	go func() {
		s, err := p.Snapshot(snapCtx)
		snapCh <- snapResult{snap: s, err: err}
	}()
	var snapOnce sync.Once
	var snapRes snapResult
	waitSnap := func() snapResult {
		snapOnce.Do(func() { snapRes = <-snapCh })
		return snapRes
	}
	defer func() {
		unlock()
		release()
		_ = waitSnap()
	}()

	select {
	case <-inInnerSnap:
	case <-time.After(serialGateTimeout):
		t.Fatal("second Snapshot did not enter FakeStateProvider.Snapshot")
	}

	// p.second must not fire before the second Snapshot has read provider state;
	// otherwise checkSetStateSerialized releases the first Write, which can race
	// ahead of the second Snapshot read and let the pre-image check pass.
	select {
	case <-p.second:
		t.Fatal("gatedStateProvider signalled second Snapshot before FakeStateProvider.Snapshot read state")
	default:
	}

	// Allow the second Snapshot to finish reading state, then verify it signals
	// p.second and captured the pre-write value even after Write is released.
	unlock()

	select {
	case <-p.second:
	case <-time.After(serialGateTimeout):
		t.Fatal("gatedStateProvider did not signal second Snapshot after read completed")
	}

	release()

	res := waitSnap()
	if res.err != nil {
		t.Fatalf("second Snapshot failed: %v", res.err)
	}
	if err := waitWrite(); err != nil {
		t.Fatalf("first Write failed: %v", err)
	}

	// Restore the second snapshot into a fresh provider to verify it captured
	// the pre-write initial value rather than "value-a".
	probe := NewFakeStateProvider(contract.ProviderHostname, nil)
	if err := probe.Restore(ctx, res.snap); err != nil {
		t.Fatalf("Restore of second snapshot failed: %v", err)
	}
	got, err := probe.Read(ctx, declaredState)
	if err != nil {
		t.Fatalf("Read restored second snapshot failed: %v", err)
	}
	if got != initial {
		t.Fatalf("second Snapshot captured %+v, want pre-write value %+v", got, initial)
	}
}

func TestGatedStateProviderSnapshotsBeforeSignallingSecond(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	initial := contract.State{Value: initialHostname}
	updated := contract.State{Value: "value-a"}

	t.Run("second is not signalled before underlying Snapshot starts", func(t *testing.T) {
		t.Parallel()
		p := newGatedStateProvider(initial)
		if _, err := p.Snapshot(ctx); err != nil {
			t.Fatalf("first Snapshot failed: %v", err)
		}

		signalledEarly := false
		probeCtx := &probeContext{
			Context: ctx,
			onErr: func() {
				select {
				case <-p.second:
					signalledEarly = true
				default:
				}
			},
		}
		if _, err := p.Snapshot(probeCtx); err != nil {
			t.Fatalf("second Snapshot failed: %v", err)
		}
		if signalledEarly {
			t.Fatal("p.second was signalled before FakeStateProvider.Snapshot ran")
		}
		select {
		case <-p.second:
		default:
			t.Fatal("p.second was not signalled after second Snapshot completed")
		}
	})

	t.Run("Write triggered by second signal cannot race into second Snapshot", func(t *testing.T) {
		t.Parallel()
		for range 50 {
			p := newGatedStateProvider(initial)
			if _, err := p.Snapshot(ctx); err != nil {
				t.Fatalf("first Snapshot failed: %v", err)
			}

			ready := make(chan struct{})
			writeDone := make(chan error, 1)
			go func() {
				close(ready)
				<-p.second
				writeDone <- p.FakeStateProvider.Write(ctx, declaredState, updated)
			}()
			<-ready

			snap, err := p.Snapshot(ctx)
			if err != nil {
				t.Fatalf("second Snapshot failed: %v", err)
			}
			if err := <-writeDone; err != nil {
				t.Fatalf("Write after second signal failed: %v", err)
			}

			verify := NewFakeStateProvider(contract.ProviderHostname, nil)
			if err := verify.Restore(ctx, snap); err != nil {
				t.Fatalf("Restore second snapshot failed: %v", err)
			}
			got, err := verify.Read(ctx, declaredState)
			if err != nil {
				t.Fatalf("Read restored snapshot failed: %v", err)
			}
			if got != initial {
				t.Fatalf("second Snapshot captured %+v after p.second triggered a Write, want %+v", got, initial)
			}
		}
	})
}

// delayedEntryTx delays the second SetState call before it enters SetState
// (measured at ctx.Err), so tests can verify that checkSetStateSerialized
// waits for the second call to enter SetState before starting its probe wait.
type delayedEntryTx struct {
	*FakeTx
	entryDelay time.Duration
	snapDelay  time.Duration
	unserial   bool

	callsMu    sync.Mutex
	calls      int
	enteredAt  time.Time
	releasedAt time.Time
}

func (d *delayedEntryTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	d.callsMu.Lock()
	d.calls++
	n := d.calls
	d.callsMu.Unlock()

	if n == 2 {
		time.Sleep(d.entryDelay)
		_ = ctx.Err()
		d.callsMu.Lock()
		d.enteredAt = time.Now()
		d.callsMu.Unlock()
		if d.unserial {
			time.Sleep(d.snapDelay)
			snap, err := p.Snapshot(ctx)
			if err != nil {
				return err
			}
			if err := p.Write(ctx, key, want); err != nil {
				return err
			}
			d.mu.Lock()
			backup := d.recordBackupLocked(snap.Data)
			d.changes = append(d.changes, contract.AppliedChange{
				Change: contract.Change{
					Target: string(p.Name()) + ":" + string(key),
					Action: contract.ActionSet,
					After:  digestBytes([]byte(want.Value)),
					Risk:   contract.RiskMedium,
				},
				Backup: backup,
			})
			d.mu.Unlock()
			return nil
		}
	}
	err := d.FakeTx.SetState(ctx, p, key, want)
	if n == 1 {
		d.callsMu.Lock()
		d.releasedAt = time.Now()
		d.callsMu.Unlock()
	}
	return err
}

func TestSerializedCheckWaitsForSecondCallEntry(t *testing.T) {
	t.Parallel()

	t.Run("full probe wait starts after second call enters SetState", func(t *testing.T) {
		t.Parallel()
		rep := &fakeReporter{}
		tx := &delayedEntryTx{
			FakeTx:     NewFakeTx(standardTestDescription(), nil),
			entryDelay: 300 * time.Millisecond,
		}
		checkSetStateSerialized(context.Background(), rep, tx, tx)
		if len(rep.errors) != 0 {
			t.Fatalf("unexpected errors: %v", rep.errors)
		}
		tx.callsMu.Lock()
		wait := tx.releasedAt.Sub(tx.enteredAt)
		tx.callsMu.Unlock()
		if wait < serialProbeWait-50*time.Millisecond {
			t.Fatalf("probe wait after second call entered = %v, want at least %v", wait, serialProbeWait-50*time.Millisecond)
		}
	})

	t.Run("unserialised call delayed before entry is still caught", func(t *testing.T) {
		t.Parallel()
		rep := &fakeReporter{}
		tx := &delayedEntryTx{
			FakeTx: NewFakeTx(standardTestDescription(), nil),
			// Together longer than serialProbeWait, so a wait that starts before
			// the entry misses the Snapshot; alone, snapDelay leaves room.
			entryDelay: 900 * time.Millisecond,
			snapDelay:  300 * time.Millisecond,
			unserial:   true,
		}
		checkSetStateSerialized(context.Background(), rep, tx, tx)
		if !rep.hasErrorContaining("must hold one lock") {
			t.Fatalf("unserialised call after delayed entry slipped past probe wait: %v", rep.errors)
		}
	})
}

// brokenNeverEntersSetStateTx acquires stateMu before calling ctx.Err(), so
// when a first SetState call holds the lock, a second concurrent call blocks
// without ever signalling entry through ctx.Err().
type brokenNeverEntersSetStateTx struct {
	*FakeTx
	lockAttempts int
}

func (b *brokenNeverEntersSetStateTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	b.stateMu.Lock()
	b.lockAttempts++
	b.stateMu.Unlock()
	return b.FakeTx.SetState(ctx, p, key, want)
}

// brokenResetSeqEmitTx records a prior event with a high sequence number and
// then lets subsequent Emit calls reset Seq back to 1..N.
type brokenResetSeqEmitTx struct {
	*FakeTx
}

func (b *brokenResetSeqEmitTx) Events() []contract.Event {
	ev := b.FakeTx.Events()
	if len(ev) == 0 {
		return ev
	}
	prior := ev[0]
	prior.Seq = 10
	return append([]contract.Event{prior}, ev...)
}

func TestContractChecksCatchMissingSetStateEntryAndSeqReset(t *testing.T) {
	t.Parallel()

	t.Run("SetState that never signals entry fails TestTx", func(t *testing.T) {
		t.Parallel()
		rep := &fakeReporter{}
		checkTx(rep, func(d contract.Description) contract.Tx {
			return &brokenNeverEntersSetStateTx{FakeTx: NewFakeTx(d, nil)}
		})
		if !rep.hasErrorContaining("did not enter") {
			t.Fatalf("expected failure for missing SetState entry, got %v", rep.errors)
		}
	})

	t.Run("Emit that resets Seq relative to prior events fails TestTx", func(t *testing.T) {
		t.Parallel()
		rep := &fakeReporter{}
		checkTx(rep, func(d contract.Description) contract.Tx {
			return &brokenResetSeqEmitTx{FakeTx: NewFakeTx(d, nil)}
		})
		if !rep.hasErrorContaining("strictly increasing") {
			t.Fatalf("expected failure for Seq reset, got %v", rep.errors)
		}
	})
}
