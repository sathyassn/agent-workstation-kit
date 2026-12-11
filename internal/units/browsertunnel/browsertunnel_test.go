package browsertunnel_test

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type fakeSupervisor struct {
	mu         sync.Mutex
	alive      map[string]bool
	started    []browsertunnel.SupervisorSpec
	stopped    []string
	skipAck    bool
	writeLog   func(spec browsertunnel.SupervisorSpec)
	sshPID     int
	autoExpire time.Duration
}

func (s *fakeSupervisor) JobName(port int) string {
	return fmt.Sprintf("wskit-tunnel-%d", port)
}

func (s *fakeSupervisor) Start(_ context.Context, spec browsertunnel.SupervisorSpec) error {
	s.mu.Lock()
	if s.alive == nil {
		s.alive = make(map[string]bool)
	}
	s.alive[spec.JobName] = true
	s.started = append(s.started, spec)
	skipAck := s.skipAck
	pid := s.sshPID
	if pid == 0 {
		pid = 42424
	}
	writeLog := s.writeLog
	expire := s.autoExpire
	s.mu.Unlock()

	if !skipAck {
		ack := browsertunnel.AckRecord{
			SchemaVersion: 1,
			JobName:       spec.JobName,
			Deadline:      spec.Deadline,
			SSHPID:        pid,
		}
		raw, _ := json.Marshal(ack)
		if err := os.WriteFile(spec.AckFile, raw, 0o600); err != nil {
			return fmt.Errorf("write fake ack: %w", err)
		}
	}
	if writeLog != nil {
		writeLog(spec)
	}
	if expire > 0 {
		go func(name string) {
			time.Sleep(expire)
			s.mu.Lock()
			s.alive[name] = false
			s.stopped = append(s.stopped, name+":deadline")
			s.mu.Unlock()
		}(spec.JobName)
	}
	return nil
}

func (s *fakeSupervisor) Stop(_ context.Context, jobName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.alive != nil {
		s.alive[jobName] = false
	}
	s.stopped = append(s.stopped, jobName)
	return nil
}

func (s *fakeSupervisor) Alive(_ context.Context, jobName string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alive[jobName], nil
}

type fakeProbe struct {
	owns bool
}

func (p *fakeProbe) OwnsListener(context.Context, int, string, int) (bool, error) {
	return p.owns, nil
}

type fakePortChecker struct {
	available bool
}

func (c *fakePortChecker) PortAvailable(string, int) bool { return c.available }

type revertTx struct {
	declared       map[string]bool
	backups        map[contract.BackupRef][]byte
	modes          map[contract.BackupRef]fs.FileMode
	owners         map[contract.BackupRef]contract.Owner
	writtenOwners  map[string]contract.Owner
	failRemoveOnce bool
	events         []contract.Event
}

var (
	_ contract.Tx                    = (*revertTx)(nil)
	_ browsertunnel.BackupReader     = (*revertTx)(nil)
	_ browsertunnel.BackupMetaReader = (*revertTx)(nil)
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
func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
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
	if r.failRemoveOnce {
		r.failRemoveOnce = false
		return errors.New("injected remove interruption")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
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
func (r *revertTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("not implemented")
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func loadVerifiedReceiptAndBackups(t *testing.T, journalDir string, desc contract.Description) (contract.Receipt, *revertTx) {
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
		declared: make(map[string]bool, len(desc.OwnedPaths)),
		backups:  make(map[contract.BackupRef][]byte, len(manifest.Entries)),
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
	return receipt, rtx
}

func TestRedirectURIAndParityFixtures(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "tunnel", "fixtures.json"))
	if err != nil {
		t.Fatalf("read parity fixtures: %v", err)
	}
	var doc struct {
		SchemaVersion int `json:"schema_version"`
		RedirectCases []struct {
			Name         string `json:"name"`
			URL          string `json:"url"`
			NeedsForward bool   `json:"needs_forward"`
			BindAddr     string `json:"bind_addr"`
			Port         int    `json:"port"`
		} `json:"redirect_cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal fixtures: %v", err)
	}
	if doc.SchemaVersion != 1 || len(doc.RedirectCases) == 0 {
		t.Fatalf("invalid fixtures doc: %+v", doc)
	}
	for _, tc := range doc.RedirectCases {
		got, err := browsertunnel.ParseRedirectURI(tc.URL)
		if err != nil {
			t.Fatalf("%s: ParseRedirectURI error: %v", tc.Name, err)
		}
		if got.NeedsForward != tc.NeedsForward || got.BindAddr != tc.BindAddr || got.Port != tc.Port {
			t.Fatalf("%s: got %+v, want needs=%v bind=%q port=%d", tc.Name, got, tc.NeedsForward, tc.BindAddr, tc.Port)
		}
	}

	// Injection guards: invalid aliases, handles, ports, and non-loopback bind addresses refused.
	for _, badAlias := range []string{"", "Upper", "a;id", "a b", "-dash"} {
		if err := browsertunnel.ValidateAlias(badAlias); !errors.Is(err, browsertunnel.ErrInvalidAlias) {
			t.Fatalf("ValidateAlias(%q) = %v, want ErrInvalidAlias", badAlias, err)
		}
	}
	if err := browsertunnel.ValidateHandle("too-short"); !errors.Is(err, browsertunnel.ErrInvalidHandle) {
		t.Fatalf("ValidateHandle = %v, want ErrInvalidHandle", err)
	}
	if err := browsertunnel.ValidatePort(80); !errors.Is(err, browsertunnel.ErrInvalidPort) {
		t.Fatalf("ValidatePort(80) = %v, want ErrInvalidPort", err)
	}
	if _, err := browsertunnel.BuildSSHArgs("0.0.0.0", 8400, "lab-ws", "/tmp/x.log"); !errors.Is(err, browsertunnel.ErrInvalidConfig) {
		t.Fatalf("BuildSSHArgs(0.0.0.0) = %v, want ErrInvalidConfig", err)
	}
}

func TestHandleStoreHookSingleUseConcurrentAndExpiry(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "tunnel")
	store := browsertunnel.NewHandleStore(dir)
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	authURL := "https://auth.example.test/authorize?state=demo-state-val&redirect_uri=http%3A%2F%2F127.0.0.1%3A8400%2Fcb"
	out, err := store.Hook("lab-ws", authURL, 5*time.Minute, now)
	if err != nil {
		t.Fatalf("Hook: %v", err)
	}
	// AC-5: Hook output NEVER prints the URL!
	if strings.Contains(out.HandoverLine, "demo-state-val") || strings.Contains(out.SignalLine, "demo-state-val") ||
		strings.Contains(out.HandoverLine, "https://") || strings.Contains(out.SignalLine, "https://") {
		t.Fatalf("Hook leaked URL in output: %+v", out)
	}
	if out.Port != 8400 || !strings.Contains(out.SignalLine, "WSKIT-TUNNEL v1 host=lab-ws handle="+out.Handle+" port=8400") {
		t.Fatalf("unexpected Hook output: %+v", out)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 run dir, got err=%v mode=%v", err, st.Mode().Perm())
	}

	// Concurrent single-use Fetch: strictly ONE goroutine wins!
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gotURL, fErr := store.Fetch(out.Handle, now.Add(time.Minute))
			if fErr == nil && gotURL == authURL {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent Fetch winner, got %d", wins.Load())
	}

	// Expired handle is swept and refused.
	outExp, err := store.Hook("lab-ws", authURL, 10*time.Second, now)
	if err != nil {
		t.Fatalf("Hook(exp): %v", err)
	}
	if _, err := store.Fetch(outExp.Handle, now.Add(20*time.Second)); !errors.Is(err, browsertunnel.ErrHandleNotFound) && !errors.Is(err, browsertunnel.ErrHandleExpired) {
		t.Fatalf("Fetch(expired) = %v, want not found / expired", err)
	}
}

func TestClientSpoofProofReadinessAckWatchdogAndPortLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	runDir := filepath.Join(t.TempDir(), "client-run")
	handle := "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

	// 1. AC-1: Non-loopback redirect_uri opens browser directly with ZERO forward!
	supNoFwd := &fakeSupervisor{}
	var openedURL string
	cliNoFwd := &browsertunnel.Client{
		RunDir:      runDir,
		Supervisor:  supNoFwd,
		Probe:       &fakeProbe{owns: true},
		PortChecker: &fakePortChecker{available: true},
		FetchURL: func(context.Context, string, string) (string, error) {
			return "https://auth.example.test/authorize?redirect_uri=https%3A%2F%2Fapp.example.test%3A8443%2Fcb", nil
		},
		OpenBrowser: func(_ context.Context, u string) error {
			openedURL = u
			return nil
		},
	}
	resNoFwd, err := cliNoFwd.Auth(ctx, "lab-ws", handle, 60*time.Second)
	if err != nil || resNoFwd.ForwardOpened || !resNoFwd.URLOpened || openedURL == "" {
		t.Fatalf("non-loopback Auth = %+v err=%v", resNoFwd, err)
	}
	if len(supNoFwd.started) != 0 {
		t.Fatalf("forward opened for non-loopback redirect_uri: %+v", supNoFwd.started)
	}

	// 2. AC-2: Spoofed readiness (fake non-loopback log OR missing ListenerProbe ownership) NEVER opens browser!
	browserCalled := false
	supSpoof := &fakeSupervisor{
		writeLog: func(spec browsertunnel.SupervisorSpec) {
			_ = os.WriteFile(spec.LogFile, []byte("debug1: Local connections to 127.0.0.1:8401 forwarded to remote address 127.0.0.1:8401\n"), 0o600)
		},
	}
	cliSpoof := &browsertunnel.Client{
		RunDir:       runDir,
		Supervisor:   supSpoof,
		Probe:        &fakeProbe{owns: false}, // SSH PID does NOT own listener -> spoof refused!
		PortChecker:  &fakePortChecker{available: true},
		AckTimeout:   100 * time.Millisecond,
		ReadyTimeout: 80 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
		FetchURL: func(context.Context, string, string) (string, error) {
			return "https://auth.example.test/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A8401%2Fcb", nil
		},
		OpenBrowser: func(context.Context, string) error {
			browserCalled = true
			return nil
		},
	}
	if _, err := cliSpoof.Auth(ctx, "lab-ws", handle, 60*time.Second); !errors.Is(err, browsertunnel.ErrForwardNotReady) {
		t.Fatalf("Auth(unowned listener) = %v, want ErrForwardNotReady", err)
	}
	if browserCalled {
		t.Fatal("browser opened despite unverified listener ownership")
	}

	// 3. AC-8: Missing supervisor ack stops job and fails closed BEFORE ssh/browser!
	supNoAck := &fakeSupervisor{skipAck: true}
	cliNoAck := &browsertunnel.Client{
		RunDir:       runDir,
		Supervisor:   supNoAck,
		Probe:        &fakeProbe{owns: true},
		PortChecker:  &fakePortChecker{available: true},
		AckTimeout:   60 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
		FetchURL: func(context.Context, string, string) (string, error) {
			return "https://auth.example.test/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A8402%2Fcb", nil
		},
		OpenBrowser: func(context.Context, string) error { return nil },
	}
	if _, err := cliNoAck.Auth(ctx, "lab-ws", handle, 60*time.Second); !errors.Is(err, browsertunnel.ErrSupervisorAck) {
		t.Fatalf("Auth(no ack) = %v, want ErrSupervisorAck", err)
	}
	if !slices.Contains(supNoAck.stopped, "wskit-tunnel-8402") {
		t.Fatalf("supervisor job not stopped after ack timeout: %v", supNoAck.stopped)
	}

	// 4. AC-4: Port already bound is refused!
	cliInUse := &browsertunnel.Client{
		RunDir:      runDir,
		Supervisor:  &fakeSupervisor{},
		Probe:       &fakeProbe{owns: true},
		PortChecker: &fakePortChecker{available: false},
		FetchURL: func(context.Context, string, string) (string, error) {
			return "https://auth.example.test/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A8403%2Fcb", nil
		},
		OpenBrowser: func(context.Context, string) error { return nil },
	}
	if _, err := cliInUse.Auth(ctx, "lab-ws", handle, 60*time.Second); !errors.Is(err, browsertunnel.ErrPortInUse) {
		t.Fatalf("Auth(port in use) = %v, want ErrPortInUse", err)
	}

	// 5. AC-3 & IPv6 happy path + concurrent per-port lock refusal + watchdog expiry!
	var events []string
	supOK := &fakeSupervisor{
		autoExpire: 40 * time.Millisecond,
		writeLog: func(spec browsertunnel.SupervisorSpec) {
			_ = os.WriteFile(spec.LogFile, []byte("debug1: Local connections to [::1]:9443 forwarded to remote address [::1]:9443\n"), 0o600)
		},
	}
	cliOK := &browsertunnel.Client{
		RunDir:       runDir,
		Supervisor:   supOK,
		Probe:        &fakeProbe{owns: true},
		PortChecker:  &fakePortChecker{available: true},
		AckTimeout:   200 * time.Millisecond,
		ReadyTimeout: 200 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
		FetchURL: func(context.Context, string, string) (string, error) {
			return "https://auth.example.test/authorize?redirect_uri=http%3A%2F%2F%5B%3A%3A1%5D%3A9443%2Fcb", nil
		},
		OpenBrowser: func(context.Context, string) error { return nil },
		OnEvent:     func(ev browsertunnel.TunnelEvent) { events = append(events, ev.Name) },
	}
	resV6, err := cliOK.Auth(ctx, "lab-ws", handle, 60*time.Second)
	if err != nil || !resV6.ForwardOpened || resV6.BindAddr != "::1" || resV6.Port != 9443 {
		t.Fatalf("IPv6 Auth = %+v err=%v", resV6, err)
	}
	if !slices.Contains(events, browsertunnel.EventForwardReady) || !slices.Contains(events, browsertunnel.EventBrowserOpened) {
		t.Fatalf("missing lifecycle events: %v", events)
	}
	// Concurrent second Auth on same port 9443 refused by per-port lock!
	if _, err := cliOK.Auth(ctx, "lab-ws", handle, 60*time.Second); !errors.Is(err, browsertunnel.ErrPortInUse) {
		t.Fatalf("concurrent Auth on same port = %v, want ErrPortInUse", err)
	}
	// Watchdog closes supervisor job at deadline even if client does nothing!
	time.Sleep(70 * time.Millisecond)
	if alive, _ := supOK.Alive(ctx, resV6.JobName); alive {
		t.Fatal("expected supervisor watchdog to stop tunnel job at deadline")
	}
	if err := cliOK.Close(ctx, 9443); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestUnitTopologyApplyVerifyStatusAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	homeDir := filepath.Join(realTmp, "home")
	runDir := filepath.Join(realTmp, "run", "tunnel")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{homeDir, runDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	zshenvPath := filepath.Join(homeDir, ".zshenv")
	origZshenv := []byte("export EDITOR=vi\n")
	if err := os.WriteFile(zshenvPath, origZshenv, 0o640); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write .zshenv: %v", err)
	}

	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	host := browsertunnel.NewOSHost(browsertunnel.OSLinux,
		browsertunnel.WithHomeDir(homeDir),
		browsertunnel.WithRunDir(runDir),
		browsertunnel.WithOwner(owner),
	)
	u := browsertunnel.New(host)

	// 1. AC-10: Separate-agent topology is skipped at Plan time with reason!
	planSkip, err := u.Plan(ctx, contract.Inputs{Topology: contract.TopologySeparate})
	if err != nil {
		t.Fatalf("Plan(separate): %v", err)
	}
	if planSkip.Outcome == nil || *planSkip.Outcome != contract.OutcomeSkipped {
		t.Fatalf("expected OutcomeSkipped on separate topology, got %+v", planSkip.Outcome)
	}
	resSkip, err := u.Verify(ctx, planSkip)
	if err != nil || resSkip.Outcome != contract.OutcomeSkipped {
		t.Fatalf("Verify(separate) = %q err=%v, want skipped", resSkip.Outcome, err)
	}

	// 2. AC-7 & AC-10: Single-account Linux Apply, Verify, Status, and interrupted Revert through real engine!
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-bt")),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-bt"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	inLinux := contract.Inputs{
		Topology: contract.TopologySingle,
		Config:   map[contract.ConfigKey]string{browsertunnel.ConfigKeyAlias: "lab-ws"},
	}
	plan, err := eng.Plan(ctx, u, inLinux)
	if err != nil {
		t.Fatalf("eng.Plan: %v", err)
	}
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("unexpected blockers: %v", plan.BlockedBy)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("eng.Apply: %v", err)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
	st, err := u.Status(ctx)
	if err != nil || !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("Status: %+v err=%v", st, err)
	}

	// Interrupted Revert: fails removing alias file after restoring .zshenv, then resumes cleanly!
	desc, _ := u.Describe(ctx)
	receipt, rtx := loadVerifiedReceiptAndBackups(t, journalDir, desc)
	rtx.failRemoveOnce = true
	if err := browsertunnel.New(host).Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected Remove interruption during Revert")
	}
	if got, _ := os.ReadFile(zshenvPath); !bytes.Equal(got, origZshenv) { //nolint:gosec // temp file
		t.Fatalf(".zshenv not restored before interruption: %q", got)
	}
	if err := browsertunnel.New(host).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert: %v", err)
	}
	if _, err := os.Stat(host.AliasFilePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("alias file not removed on retry Revert: %v", err)
	}
	if fi, err := os.Stat(zshenvPath); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("expected restored .zshenv mode 0640, got err=%v mode=%v", err, fi.Mode().Perm())
	}

	// 3. macOS client-side only (SSH config Include + workstations file; hook skipped with notice).
	macHome := filepath.Join(realTmp, "mac-home")
	macSSH := filepath.Join(macHome, ".ssh")
	macSSHD := filepath.Join(macSSH, "config.d")
	macJournal := filepath.Join(realTmp, "journal-mac")
	macLock := filepath.Join(realTmp, "host-mac.lock")
	for _, d := range []string{macSSHD, macJournal} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	macHost := browsertunnel.NewOSHost(browsertunnel.OSMacOS,
		browsertunnel.WithHomeDir(macHome),
		browsertunnel.WithOwner(owner),
	)
	macUnit := browsertunnel.New(macHost)
	macEng, err := engine.New(engine.Options{
		JournalDir:  macJournal,
		HostLock:    macLock,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-bt-mac")),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-bt-mac"}},
	})
	if err != nil {
		t.Fatalf("engine.New(mac): %v", err)
	}
	macPlan, err := macEng.Plan(ctx, macUnit, inLinux)
	if err != nil {
		t.Fatalf("macEng.Plan: %v", err)
	}
	if err := macEng.Apply(ctx, macUnit, macPlan); err != nil {
		t.Fatalf("macEng.Apply: %v", err)
	}
	macRes, err := macUnit.Verify(ctx, macPlan)
	if err != nil || macRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("mac Verify: %q err=%v", macRes.Outcome, err)
	}
}
