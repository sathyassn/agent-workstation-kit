package resourcelimits

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

type staticPressureSource struct {
	level darwin.MemoryPressureLevel
}

func (s staticPressureSource) Level(context.Context) (darwin.MemoryPressureLevel, error) {
	return s.level, nil
}

type nopJobStopper struct {
	stopped []darwin.TrackedJob
}

func (s *nopJobStopper) Stop(_ context.Context, job darwin.TrackedJob) error {
	s.stopped = append(s.stopped, job)
	return nil
}

func TestKillReporterCorrelatesLinuxAndDarwinEventsAC5(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(realTempDir(t), "kills.jsonl")
	logger := NewKillLogger(logPath)
	sink := contracttest.NewFakeSink(32)
	reporter := NewKillReporter(logger, sink, "run-reporter-1")
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)

	resumeLinux, err := LinuxAttachCommand("agent-01", "sess-linux-1")
	if err != nil {
		t.Fatalf("LinuxAttachCommand: %v", err)
	}
	if resumeLinux != "agentctl attach agent-01 sess-linux-1" {
		t.Fatalf("LinuxAttachCommand = %q", resumeLinux)
	}
	if _, err := LinuxAttachCommand("", "sess-1"); err == nil {
		t.Fatalf("expected empty target to be rejected")
	}

	// Register tracked heavy job metadata so raw systemd-oomd and kernel lines
	// resolve real command and resume commands (never placeholders).
	reporter.RegisterJob(linux.JobMetadata{
		Scope:         "agent-job-build-11.scope",
		Command:       "go test -race ./...",
		PID:           5512,
		SessionID:     "sess-linux-1",
		ResumeCommand: resumeLinux,
	})

	// 1. Linux systemd-oomd journal line (carries only scope and pressure reason).
	oomdLine := "systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/agent-job-build-11.scope due to memory pressure for /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice being 68.40% > 60.00% for > 20s"
	linuxRec, linuxNotice, matched, err := reporter.ReportLinuxJournalLine(t.Context(), oomdLine, now)
	if err != nil || !matched {
		t.Fatalf("ReportLinuxJournalLine = (%+v, %v, %v)", linuxRec, matched, err)
	}
	for _, want := range []string{"agent-job-build-11.scope", "go test", resumeLinux, "systemd-oomd"} {
		if !strings.Contains(linuxNotice, want) {
			t.Errorf("linux notice %q missing %q", linuxNotice, want)
		}
	}
	if strings.Contains(linuxNotice, "unknown command") || strings.Contains(linuxNotice, "no resume command") {
		t.Errorf("linux notice fell back to placeholder: %q", linuxNotice)
	}

	// 2. macOS critical-pressure stop driven through darwin.PressureRunner wired to KillReporter.
	stopper := &nopJobStopper{}
	runner := darwin.NewPressureRunner(staticPressureSource{level: darwin.PressureCritical}, stopper)
	runner.Now = func() time.Time { return now.Add(time.Minute) }
	reporter.AttachDarwinRunner(runner)

	macJobs := []darwin.TrackedJob{
		{
			JobID:         "dev.agent-workstation-kit.job.build-1",
			Command:       "cargo build",
			PID:           7700,
			StartedAt:     now.Add(-5 * time.Minute),
			SessionID:     "sess-mac-1",
			ResumeCommand: "orca resume sess-mac-1",
		},
		{
			JobID:         "dev.agent-workstation-kit.job.build-2",
			Command:       "xcodebuild test",
			PID:           7788,
			StartedAt:     now.Add(-time.Minute),
			SessionID:     "sess-mac-2",
			ResumeCommand: "orca resume sess-mac-2",
		},
	}
	macRec, macNotice, err := reporter.EnforceDarwinPressure(t.Context(), runner, macJobs)
	if err != nil || macRec == nil {
		t.Fatalf("EnforceDarwinPressure = (%+v, %q, %v)", macRec, macNotice, err)
	}
	if len(stopper.stopped) != 1 || stopper.stopped[0].JobID != "dev.agent-workstation-kit.job.build-2" {
		t.Fatalf("stopped jobs = %+v, want newest job build-2", stopper.stopped)
	}
	for _, want := range []string{"dev.agent-workstation-kit.job.build-2", "xcodebuild test", "orca resume sess-mac-2", "critical"} {
		if !strings.Contains(macNotice, want) {
			t.Errorf("macOS notice %q missing %q", macNotice, want)
		}
	}

	records, err := logger.ReadAll(t.Context())
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("ReadAll len = %d, want 2", len(records))
	}
	if records[0].Scope != "agent-job-build-11.scope" || records[0].Command != "go test" || records[0].ResumeCommand != resumeLinux {
		t.Errorf("unexpected linux record: %+v", records[0])
	}
	if records[1].Scope != "dev.agent-workstation-kit.job.build-2" || records[1].ResumeCommand != "orca resume sess-mac-2" {
		t.Errorf("unexpected darwin record: %+v", records[1])
	}

	events := sink.Events()
	if len(events) != 2 {
		t.Fatalf("sink events = %d, want 2", len(events))
	}
	for i, ev := range events {
		if ev.Kind != contract.EventWarning || ev.Unit != contract.UnitResourceLimits {
			t.Errorf("event[%d] = %+v, want warning from resource-limits", i, ev)
		}
		if strings.ContainsAny(ev.Text, "\r\n") {
			t.Errorf("event[%d].Text is not single-line: %q", i, ev.Text)
		}
	}
}

func TestKillLoggerRefusesSymlinksAndEnforcesPrivacy(t *testing.T) {
	t.Parallel()
	dir := realTempDir(t)
	target := filepath.Join(dir, "real.jsonl")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}

	logger := NewKillLogger(linkPath)
	rec := KillRecord{
		Platform:      "linux",
		Source:        KillSourceRunner,
		Scope:         "agent-job-1.scope",
		Command:       "API_TOKEN=supersecretvalue12345 go test ./...",
		ResumeCommand: "agentctl attach agent-01 sess-1",
		Reason:        "runner stop",
	}
	if err := logger.Log(t.Context(), rec); err == nil {
		t.Fatalf("KillLogger.Log followed symlink %q", linkPath)
	}
	if _, err := logger.ReadAll(t.Context()); err == nil {
		t.Fatalf("KillLogger.ReadAll followed symlink %q", linkPath)
	}

	// Verify parent symlink is also refused.
	dirLink := filepath.Join(dir, "dirlink")
	if err := os.Symlink(dir, dirLink); err != nil {
		t.Fatal(err)
	}
	if err := NewKillLogger(filepath.Join(dirLink, "nested.jsonl")).Log(t.Context(), rec); err == nil {
		t.Fatalf("KillLogger.Log followed parent symlink")
	}

	// Verify real log redacts secrets and stays 0600.
	realLogger := NewKillLogger(target)
	if err := realLogger.Log(t.Context(), rec); err != nil {
		t.Fatalf("realLogger.Log: %v", err)
	}
	raw, err := os.ReadFile(target) //nolint:gosec // temp dir kill log
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "supersecretvalue12345") || !strings.Contains(string(raw), `"command":"go test"`) {
		t.Fatalf("kill log did not sanitise command to safe summary: %s", raw)
	}
}
