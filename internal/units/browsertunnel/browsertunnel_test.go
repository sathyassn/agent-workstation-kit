package browsertunnel_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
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
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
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
	mu          sync.Mutex
	alive       map[string]bool
	started     []browsertunnel.SupervisorSpec
	stopped     []string
	skipAck     bool
	wrongDead   bool
	aliveErr    error
	writeLog    func(spec browsertunnel.SupervisorSpec)
	sshPID      int
	expireCh    chan struct{}
	expiredDone chan struct{}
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
	wrongDead := s.wrongDead
	pid := s.sshPID
	if pid == 0 {
		pid = 42424
	}
	writeLog := s.writeLog
	expireCh := s.expireCh
	expiredDone := s.expiredDone
	s.mu.Unlock()

	if !skipAck {
		dead := spec.Deadline
		if wrongDead {
			dead = dead.Add(time.Minute)
		}
		ack := browsertunnel.AckRecord{
			SchemaVersion: 1,
			JobName:       spec.JobName,
			Deadline:      dead,
		}
		raw, _ := json.Marshal(ack)
		if err := os.WriteFile(spec.AckFile, raw, 0o600); err != nil {
			return fmt.Errorf("write fake ack: %w", err)
		}
	}
	pidRec := browsertunnel.PIDRecord{
		SchemaVersion: 1,
		JobName:       spec.JobName,
		SSHPID:        pid,
	}
	pidRaw, _ := json.Marshal(pidRec)
	if err := os.WriteFile(spec.PIDFile, pidRaw, 0o600); err != nil {
		return fmt.Errorf("write fake pid: %w", err)
	}
	if writeLog != nil {
		writeLog(spec)
	}
	if expireCh != nil {
		go func(name string) {
			<-expireCh
			s.mu.Lock()
			s.alive[name] = false
			s.stopped = append(s.stopped, name+":deadline")
			s.mu.Unlock()
			if expiredDone != nil {
				close(expiredDone)
			}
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
	if s.aliveErr != nil {
		return false, s.aliveErr
	}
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
	// Hook binary validation & single-quoting.
	for _, badHook := range []string{"relative/hook", "/tmp/bad'quote", "/tmp/bad;cmd", "/tmp/has space"} {
		if err := browsertunnel.ValidateHookBinary(badHook); err == nil {
			t.Fatalf("ValidateHookBinary(%q) = nil, want error", badHook)
		}
	}
	if blk := browsertunnel.RenderZshenvHookBlock("/usr/local/bin/wskit-browser-hook"); !strings.Contains(blk, "export BROWSER='/usr/local/bin/wskit-browser-hook'") {
		t.Fatalf("expected single-quoted BROWSER export, got:\n%s", blk)
	}
	// Anchored readiness regex rejects unanchored spoofed lines.
	if browsertunnel.ParseForwardReadyLog([]byte("fake: Local connections to 127.0.0.1:8400 forwarded to remote address 127.0.0.1:8400\n"), 8400) {
		t.Fatal("expected unanchored readiness line to be rejected")
	}
	// Dual-family DefaultPortChecker refuses port bound on 127.0.0.1.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4: %v", err)
	}
	defer func() { _ = ln.Close() }()
	boundPort := ln.Addr().(*net.TCPAddr).Port
	if (browsertunnel.DefaultPortChecker{}).PortAvailable("::1", boundPort) {
		t.Fatalf("DefaultPortChecker.PortAvailable(::1, %d) = true while 127.0.0.1:%d is bound", boundPort, boundPort)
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
	// 2nd Fetch of an already-used handle returns ErrHandleAlreadyUsed!
	if _, err := store.Fetch(out.Handle, now.Add(time.Minute)); !errors.Is(err, browsertunnel.ErrHandleAlreadyUsed) {
		t.Fatalf("second Fetch = %v, want ErrHandleAlreadyUsed", err)
	}

	// Expired handle + stale .tmp / .claimed artefacts are swept cleanly.
	staleTmp := filepath.Join(dir, ".orphan.tmp")
	staleClaimed := filepath.Join(dir, "ORPHAN.handle.claimed")
	for _, p := range []string{staleTmp, staleClaimed} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		old := now.Add(-10 * time.Minute)
		_ = os.Chtimes(p, old, old)
	}
	outExp, err := store.Hook("lab-ws", authURL, 10*time.Second, now)
	if err != nil {
		t.Fatalf("Hook(exp): %v", err)
	}
	if _, err := store.Fetch(outExp.Handle, now.Add(20*time.Second)); !errors.Is(err, browsertunnel.ErrHandleNotFound) && !errors.Is(err, browsertunnel.ErrHandleExpired) {
		t.Fatalf("Fetch(expired) = %v, want not found / expired", err)
	}
	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale .tmp was not swept: %v", err)
	}
	if _, err := os.Stat(staleClaimed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale .claimed was not swept: %v", err)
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

	// 3b. AckRecord with wrong deadline is refused (ErrSupervisorAck).
	supWrongDead := &fakeSupervisor{wrongDead: true}
	cliWrongDead := &browsertunnel.Client{
		RunDir:       runDir,
		Supervisor:   supWrongDead,
		Probe:        &fakeProbe{owns: true},
		PortChecker:  &fakePortChecker{available: true},
		AckTimeout:   60 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
		FetchURL: func(context.Context, string, string) (string, error) {
			return "https://auth.example.test/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A8404%2Fcb", nil
		},
		OpenBrowser: func(context.Context, string) error { return nil },
	}
	if _, err := cliWrongDead.Auth(ctx, "lab-ws", handle, 60*time.Second); !errors.Is(err, browsertunnel.ErrSupervisorAck) {
		t.Fatalf("Auth(mismatched deadline ack) = %v, want ErrSupervisorAck", err)
	}

	// 3c. RecoverStaleJob fails closed on Supervisor.Alive error (leaves record intact),
	// and stops a live stale job before removing record when Alive succeeds.
	staleRecPath := filepath.Join(runDir, "tunnel-8405.json")
	staleRaw, _ := json.Marshal(browsertunnel.TunnelRecord{SchemaVersion: 1, Port: 8405, JobName: "wskit-tunnel-8405"})
	if err := os.WriteFile(staleRecPath, staleRaw, 0o600); err != nil {
		t.Fatalf("write stale record: %v", err)
	}
	supAliveErr := &fakeSupervisor{aliveErr: errors.New("systemd bus unreachable")}
	cliRecErr := &browsertunnel.Client{RunDir: runDir, Supervisor: supAliveErr}
	if err := cliRecErr.RecoverStaleJob(ctx, 8405); err == nil {
		t.Fatal("expected RecoverStaleJob to fail closed on Alive error")
	}
	if _, err := os.Stat(staleRecPath); err != nil {
		t.Fatalf("stale record was removed despite Alive error: %v", err)
	}
	supStaleLive := &fakeSupervisor{alive: map[string]bool{"wskit-tunnel-8405": true}}
	cliRecOK := &browsertunnel.Client{RunDir: runDir, Supervisor: supStaleLive}
	if err := cliRecOK.RecoverStaleJob(ctx, 8405); err != nil {
		t.Fatalf("RecoverStaleJob(live): %v", err)
	}
	if !slices.Contains(supStaleLive.stopped, "wskit-tunnel-8405") {
		t.Fatalf("stale live job was not stopped: %v", supStaleLive.stopped)
	}
	// Corrupt / job-less stale record falls back to Supervisor.JobName(port).
	if err := os.WriteFile(staleRecPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt stale record: %v", err)
	}
	supStaleFallback := &fakeSupervisor{alive: map[string]bool{"wskit-tunnel-8405": true}}
	cliRecFallback := &browsertunnel.Client{RunDir: runDir, Supervisor: supStaleFallback}
	if err := cliRecFallback.RecoverStaleJob(ctx, 8405); err != nil {
		t.Fatalf("RecoverStaleJob(corrupt fallback): %v", err)
	}
	if !slices.Contains(supStaleFallback.stopped, "wskit-tunnel-8405") {
		t.Fatalf("corrupt stale record did not stop fallback job: %v", supStaleFallback.stopped)
	}

	// 3d. ParseForwardReadyLog accepts both bracketed [::1]:PORT and unbracketed ::1:PORT
	// and rejects wildcard or unanchored lines.
	for _, tc := range []struct {
		name   string
		prefix string
		host   string
		want   bool
	}{
		{"bracketed_ipv6", "", "[::1]", true},
		{"unbracketed_ipv6", "", "::1", true},
		{"ipv4_loopback", "", "127.0.0.1", true},
		{"localhost", "", "localhost", true},
		{"wildcard_ipv4", "", "0.0.0.0", false},
		{"wildcard_ipv6", "", "::", false},
		{"unanchored", "noise ", "::1", false},
	} {
		line := fmt.Sprintf("%sdebug1: Local connections to %s:%d forwarded to remote address %s:%d\n", tc.prefix, tc.host, 9443, tc.host, 9443)
		if got := browsertunnel.ParseForwardReadyLog([]byte(line), 9443); got != tc.want {
			t.Fatalf("ParseForwardReadyLog(%s) = %v, want %v", tc.name, got, tc.want)
		}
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

	// 5. AC-3 & IPv6 happy path + concurrent flock refusal + deterministic watchdog expiry!
	var events []string
	expireCh := make(chan struct{})
	expiredDone := make(chan struct{})
	supOK := &fakeSupervisor{
		expireCh:    expireCh,
		expiredDone: expiredDone,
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
	// Concurrent second Auth on same port 9443 refused by flock!
	if _, err := cliOK.Auth(ctx, "lab-ws", handle, 60*time.Second); !errors.Is(err, browsertunnel.ErrPortInUse) {
		t.Fatalf("concurrent Auth on same port = %v, want ErrPortInUse", err)
	}
	// Deterministic watchdog expiry closes supervisor job without sleeping!
	close(expireCh)
	<-expiredDone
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
	origZshenv := []byte("export EDITOR=vi\n# >>> wskit-browser-tunnel-hook-extra\n# keep this comment\n")
	if err := os.WriteFile(zshenvPath, origZshenv, 0o640); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write .zshenv: %v", err)
	}
	hookDir := filepath.Join(homeDir, ".local", "bin")
	if err := os.MkdirAll(hookDir, 0o700); err != nil {
		t.Fatalf("mkdir hookDir: %v", err)
	}
	hookPath := filepath.Join(hookDir, "wskit-browser-hook")

	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	host := browsertunnel.NewOSHost(browsertunnel.OSLinux,
		browsertunnel.WithHomeDir(homeDir),
		browsertunnel.WithRunDir(runDir),
		browsertunnel.WithOwner(owner),
	)
	u := browsertunnel.NewTunnelUnit(host)

	// 0. Finding 7: Missing hook binary blocks Plan and refuses Apply!
	inLinux := contract.Inputs{
		Topology: contract.TopologySingle,
		Config:   map[contract.ConfigKey]string{browsertunnel.ConfigKeyAlias: "lab-ws"},
	}
	planMissingHook, err := u.Plan(ctx, inLinux)
	if err != nil {
		t.Fatalf("Plan(missing hook): %v", err)
	}
	if len(planMissingHook.BlockedBy) == 0 {
		t.Fatal("expected Plan blocker when wskit-browser-hook does not exist")
	}
	if err := u.Apply(ctx, &revertTx{}, planMissingHook); !errors.Is(err, browsertunnel.ErrInvalidConfig) {
		t.Fatalf("Apply(missing hook) = %v, want ErrInvalidConfig", err)
	}
	// Create the hook file/symlink so Plan & Apply proceed.
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // temp hook fixture
		t.Fatalf("write hookPath: %v", err)
	}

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

	// 2. AC-7 & AC-10: Single-account Linux Apply, Verify, disk-backed Status, and interrupted Revert through real engine!
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-bt")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-bt"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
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
	// Exact-line marker matching preserved "# >>> wskit-browser-tunnel-hook-extra"!
	if gotZsh, _ := os.ReadFile(zshenvPath); !strings.Contains(string(gotZsh), "# >>> wskit-browser-tunnel-hook-extra") { //nolint:gosec // temp file
		t.Fatalf("exact-line marker matcher clobbered similar comment:\n%s", gotZsh)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
	st, err := u.Status(ctx)
	if err != nil || !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("Status: %+v err=%v", st, err)
	}
	// Disk-backed Status works on a brand-new Unit instance!
	stDisk, err := browsertunnel.NewTunnelUnit(host).Status(ctx)
	if err != nil || !stDisk.Applied || len(stDisk.Drift) != 0 {
		t.Fatalf("fresh Unit Status from disk: %+v err=%v", stDisk, err)
	}

	// Finding 8: Fresh host without runDir creates runDir (0700) during Apply instead of blocking Plan!
	freshRunDir := filepath.Join(realTmp, "fresh-run", "tunnel")
	freshHost := browsertunnel.NewOSHost(browsertunnel.OSLinux,
		browsertunnel.WithHomeDir(homeDir),
		browsertunnel.WithRunDir(freshRunDir),
		browsertunnel.WithOwner(owner),
	)
	freshUnit := browsertunnel.NewTunnelUnit(freshHost)
	freshPlan, err := freshUnit.Plan(ctx, inLinux)
	if err != nil || len(freshPlan.BlockedBy) != 0 {
		t.Fatalf("fresh host Plan = blockers=%v err=%v, want zero blockers", freshPlan.BlockedBy, err)
	}
	freshTx := &revertTx{declared: map[string]bool{freshHost.AliasFilePath(): true, zshenvPath: true}}
	if err := freshUnit.Apply(ctx, freshTx, freshPlan); err != nil {
		t.Fatalf("fresh host Apply: %v", err)
	}
	if fi, err := os.Stat(freshRunDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("fresh host runDir not created 0700: err=%v mode=%v", err, fi.Mode().Perm())
	}

	// Interrupted Revert: fails removing alias file after restoring .zshenv, then resumes cleanly!
	desc, _ := u.Describe(ctx)
	receipt, rtx := loadVerifiedReceiptAndBackups(t, journalDir, desc)
	rtx.failRemoveOnce = true
	if err := browsertunnel.NewTunnelUnit(host).Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected Remove interruption during Revert")
	}
	if got, _ := os.ReadFile(zshenvPath); !bytes.Equal(got, origZshenv) { //nolint:gosec // temp file
		t.Fatalf(".zshenv not restored before interruption: %q", got)
	}
	if err := browsertunnel.NewTunnelUnit(host).Revert(ctx, rtx, receipt); err != nil {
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
	macUnit := browsertunnel.NewTunnelUnit(macHost)
	macEng, err := engine.New(engine.Options{
		JournalDir:      macJournal,
		HostLock:        macLock,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-bt-mac")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-bt-mac"}},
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
