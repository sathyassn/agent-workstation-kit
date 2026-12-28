package browsertunnel_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

const (
	repairHandle = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	repairPort   = 8410
	repairURL    = "https://auth.example.test/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A8410%2Fcb"
)

var errRepair = errors.New("made up failure")

// strictSupervisor does what a real service manager does: it does nothing for a
// context that has ended, and a failed start can leave the job behind.
type strictSupervisor struct {
	fakeSupervisor
	onStart  func(spec browsertunnel.SupervisorSpec)
	startErr error
	stopErr  error
}

func (s *strictSupervisor) Start(ctx context.Context, spec browsertunnel.SupervisorSpec) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.fakeSupervisor.Start(ctx, spec); err != nil {
		return err
	}
	if s.onStart != nil {
		s.onStart(spec)
	}
	return s.startErr
}

func (s *strictSupervisor) Stop(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stopErr != nil {
		return s.stopErr
	}
	return s.fakeSupervisor.Stop(ctx, name)
}

func (s *strictSupervisor) runs() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alive[s.JobName(repairPort)]
}

func repairClient(t *testing.T, sup browsertunnel.Supervisor) (*browsertunnel.Client, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "run")
	return &browsertunnel.Client{
		RunDir: dir, Supervisor: sup, Probe: &fakeProbe{listeners: []string{"127.0.0.1:8410"}}, Processes: &fakeProcesses{},
		PortChecker: &fakePortChecker{here: []string{"127.0.0.1", "::1"}},
		Settings:    onlyThisForward, AckTimeout: 60 * time.Millisecond, ReadyTimeout: 60 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		FetchURL:    func(context.Context, string, string) (string, error) { return repairURL, nil },
		OpenBrowser: func(context.Context, string) error { return nil },
	}, dir
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// The log of an earlier tunnel on the same port would say that this one is ready.
func TestANewTunnelDoesNotReadTheLogOfAnEarlierOne(t *testing.T) {
	t.Parallel()
	sup := &strictSupervisor{}
	c, dir := repairClient(t, sup)
	log := filepath.Join(dir, "tunnel-8410.log")
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(log, []byte("debug1: an earlier tunnel\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	old := false
	sup.onStart = func(browsertunnel.SupervisorSpec) { old = exists(log) }
	_, _ = c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute)
	if len(sup.started) != 1 || old {
		t.Fatalf("started %d jobs, and the log of the earlier tunnel was there: %t", len(sup.started), old)
	}
}

// Ctrl-C ends the context. The job must end all the same.
func TestCancelStopsTheJob(t *testing.T) {
	t.Parallel()
	sup := &strictSupervisor{fakeSupervisor: fakeSupervisor{skipAck: true}}
	c, _ := repairClient(t, sup)
	c.AckTimeout = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	sup.onStart = func(browsertunnel.SupervisorSpec) { cancel() }
	if _, err := c.Auth(ctx, "lab-ws", repairHandle, time.Minute); err == nil {
		t.Fatal("a cancelled sign-in succeeded")
	}
	if len(sup.started) != 1 || sup.runs() {
		t.Fatalf("started %d jobs, and the job still runs: %t", len(sup.started), sup.runs())
	}
}

// Without its record nobody finds a job that still runs.
func TestARecordStaysWhileItsJobCannotBeStopped(t *testing.T) {
	t.Parallel()
	sup := &strictSupervisor{fakeSupervisor: fakeSupervisor{skipAck: true}, stopErr: errRepair}
	c, dir := repairClient(t, sup)
	if _, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute); !errors.Is(err, errRepair) {
		t.Errorf("the error does not say that the job was not stopped: %v", err)
	}
	if !exists(filepath.Join(dir, "tunnel-8410.json")) {
		t.Error("the record of a job that still runs is gone")
	}
}

// A service manager can start the job and report a failure, such as a timeout.
func TestAFailedStartLeavesNoJob(t *testing.T) {
	t.Parallel()
	sup := &strictSupervisor{startErr: errRepair}
	c, _ := repairClient(t, sup)
	if _, err := c.Auth(t.Context(), "lab-ws", repairHandle, time.Minute); !errors.Is(err, errRepair) {
		t.Fatalf("error = %v", err)
	}
	if sup.runs() {
		t.Error("the job still runs after a failed start")
	}
}

// A damaged file can still hold the address of a sign-in.
func TestADamagedHandleFileDoesNotStay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	for name, age := range map[string]time.Duration{"OLD.handle": 2 * time.Hour, "OLD.used": 2 * time.Hour, "NEW.handle": 0} {
		path := filepath.Join(dir, name)
		if err := errors.Join(os.WriteFile(path, []byte(`{"url":"https://auth`), 0o600), os.Chtimes(path, now.Add(-age), now.Add(-age))); err != nil {
			t.Fatal(err)
		}
	}
	if err := browsertunnel.NewHandleStore(dir).SweepExpired(now); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, "OLD.handle")) || exists(filepath.Join(dir, "OLD.used")) || !exists(filepath.Join(dir, "NEW.handle")) {
		t.Error("the sweep must take the old damaged files and leave the new one")
	}
}
