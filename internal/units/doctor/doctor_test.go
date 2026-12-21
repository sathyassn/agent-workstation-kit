package doctor_test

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
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
)

var _ engine.RootUnit = (*doctor.Unit)(nil)

const testRootFleetCommit = "test-fleet-commit"

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type recordingSink struct {
	events []contract.Event
}

func (s *recordingSink) Deliver(e contract.Event) { s.events = append(s.events, e) }

type fakeProvider struct {
	snap  doctor.HostAuditSnapshot
	calls int
}

func (p *fakeProvider) CollectHostAudit(context.Context, doctor.Config) (doctor.HostAuditSnapshot, error) {
	p.calls++
	return p.snap, nil
}

type fakeHost struct {
	*doctor.OSHost
	root string
}

func (f *fakeHost) Owner(context.Context) (contract.Owner, error) {
	return contract.Owner{UID: os.Getuid(), GID: os.Getgid()}, nil
}

func (f *fakeHost) ReadFile(ctx context.Context, path string) (doctor.FileState, error) {
	if f.root != "" {
		return f.OSHost.ReadFile(ctx, filepath.Join(f.root, path))
	}
	return f.OSHost.ReadFile(ctx, path)
}

func (f *fakeHost) VerifyRootPathTrust(context.Context, string) error {
	return nil
}

type backupMetaEntry struct {
	mode  fs.FileMode
	owner contract.Owner
}

// revertTx is a unit-local revert harness exercising Unit.Revert directly until
// EPC-005 wires full engine-driven revert transactions.
type revertTx struct {
	root       string
	declared   map[string]bool
	backups    map[contract.BackupRef][]byte
	backupMeta map[contract.BackupRef]backupMetaEntry
	failPath   string
	failedOnce map[string]bool
	events     []contract.Event
}

func (r *revertTx) resolve(path string) string {
	if r.root == "" {
		return path
	}
	return filepath.Join(r.root, path)
}

var (
	_ contract.Tx             = (*revertTx)(nil)
	_ doctor.BackupReader     = (*revertTx)(nil)
	_ doctor.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (fs.FileMode, contract.Owner, bool) {
	m, ok := r.backupMeta[ref]
	return m.mode, m.owner, ok
}

func (r *revertTx) shouldFail(path string) bool {
	if r.failPath == "" || r.failPath != path {
		return false
	}
	if r.failedOnce == nil {
		r.failedOnce = map[string]bool{}
	}
	if r.failedOnce[path] {
		return false
	}
	r.failedOnce[path] = true
	return true
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert write interruption")
	}
	target := r.resolve(path)
	tmp := target + ".revert-tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return os.Rename(tmp, target)
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert remove interruption")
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
func (r *revertTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("not implemented")
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func TestConfigTrustProviderFailClosedAndDiagnosticEvaluators(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		repPath = "/var/log/agent-workstation-kit/doctor/latest.json"
		expPath = "/var/lib/agent-workstation-kit/export/doctor-latest.json"
	)

	// Fail closed on unknown config keys, invalid topology, invalid remote desktop, unknown grant.
	for _, tc := range []struct {
		name string
		goos string
		in   map[contract.ConfigKey]string
	}{
		{"unknown_key", "linux", map[contract.ConfigKey]string{contract.ConfigKey("doctor.extra"): "1"}},
		{"bad_topology", "linux", map[contract.ConfigKey]string{doctor.ConfigKeyAccountTopology: "shared"}},
		{"screen_sharing_on_linux", "linux", map[contract.ConfigKey]string{doctor.ConfigKeyRemoteDesktop: "screen-sharing"}},
		{"unknown_grant", "darwin", map[contract.ConfigKey]string{doctor.ConfigKeyDeclaredGrants: "root-all"}},
	} {
		if _, _, err := doctor.ParseConfig(tc.goos, repPath, expPath, tc.in); !errors.Is(err, doctor.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	// Default OSHost with no AuditProvider MUST fail closed with ErrProviderNotWired,
	// and VerifyRootPathTrust MUST reject non-root-owned temp directories.
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	unwired := doctor.NewOSHost(doctor.WithOS("linux"), doctor.WithReportPath(filepath.Join(realTmp, "r.json")), doctor.WithExportPath(filepath.Join(realTmp, "e.json")))
	cfg, _, err := doctor.ParseConfig("linux", unwired.FullReportPath(), unwired.ExportPath(), nil)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if _, err := unwired.CollectHostAudit(ctx, cfg); !errors.Is(err, doctor.ErrProviderNotWired) {
		t.Fatalf("CollectHostAudit(unwired) = %v, want ErrProviderNotWired", err)
	}
	if err := unwired.VerifyRootPathTrust(ctx, filepath.Join(realTmp, "r.json")); !errors.Is(err, doctor.ErrUntrustedPath) {
		t.Fatalf("VerifyRootPathTrust(non-root dir) = %v, want ErrUntrustedPath", err)
	}

	// AC-2: 90-day OS end-of-support warning window.
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if res := doctor.EvaluateOSLifecycle("Ubuntu 24.04", now, now.AddDate(0, 0, 120)); res.Severity != "ok" {
		t.Fatalf("EOS 120d = %+v, want ok", res)
	}
	if res := doctor.EvaluateOSLifecycle("Ubuntu 24.04", now, now.AddDate(0, 0, 45)); res.Severity != "warn" {
		t.Fatalf("EOS 45d = %+v, want warn", res)
	}
	if res := doctor.EvaluateOSLifecycle("Ubuntu 24.04", now, now.AddDate(0, 0, -1)); res.Severity != "fail" {
		t.Fatalf("EOS past = %+v, want fail", res)
	}

	// AC-8 & AC-9: declared grants/remote-desktop recognised; undeclared ones fail;
	// Linux outside-ceiling counts per scope; macOS QoS check.
	linCfg, _, err := doctor.ParseConfig("linux", repPath, expPath, map[contract.ConfigKey]string{
		doctor.ConfigKeyAccountTopology: "separate",
		doctor.ConfigKeyRemoteDesktop:   "nomachine",
		doctor.ConfigKeyDeclaredGrants:  "vpn-sudoers,agent-runtime",
	})
	if err != nil {
		t.Fatalf("ParseConfig(linux): %v", err)
	}
	pf := doctor.EvaluateDeclaredPolicy("linux", linCfg, doctor.ObservedPolicy{
		SSHAccountTopology:    "separate",
		ActiveRemoteDesktop:   []string{"nomachine"},
		ActiveGrants:          []string{"vpn-sudoers", "undeclared-sudo"},
		OutsideCeilingByScope: map[string]int{"session-2.scope": 3},
		NewTerminalInCeiling:  false,
	})
	var sawRecognisedRD, sawUndeclaredGrant, sawScopeCount, sawNewTerm bool
	for _, f := range pf {
		if f.Category == "remote_desktop" && f.Severity == "ok" {
			sawRecognisedRD = true
		}
		if f.Category == "grant" && f.Severity == "fail" && strings.Contains(f.Detail, "undeclared-sudo") {
			sawUndeclaredGrant = true
		}
		if f.Category == "agent_ceiling" && strings.Contains(f.Detail, "session-2.scope has 3 process(es)") {
			sawScopeCount = true
		}
		if f.Category == "new_terminal_ceiling" && f.Severity == "warn" {
			sawNewTerm = true
		}
	}
	if !sawRecognisedRD || !sawUndeclaredGrant || !sawScopeCount || !sawNewTerm {
		t.Fatalf("EvaluateDeclaredPolicy(linux) missing expected findings: %+v", pf)
	}

	// AC-10: cold swap without pressure is NOT an error on Linux; pressure+uptime warns.
	if mf := doctor.EvaluateMemoryHealth("linux", doctor.MemoryHealthInput{
		UptimeDays: 45, DesktopSwappedOutMiB: 4096, MemoryPressureElevated: false,
	}); len(mf) != 0 {
		t.Fatalf("Linux cold swap without pressure should not warn: %+v", mf)
	}
	if mf := doctor.EvaluateMemoryHealth("linux", doctor.MemoryHealthInput{
		UptimeDays: 45, DesktopSwappedOutMiB: 4096, MemoryPressureElevated: true,
	}); len(mf) != 1 || mf[0].Severity != "warn" {
		t.Fatalf("Linux swap+pressure+uptime = %+v, want 1 warn", mf)
	}
	if mf := doctor.EvaluateMemoryHealth("darwin", doctor.MemoryHealthInput{
		UptimeDays: 40, MemoryPressureElevated: true,
	}); len(mf) != 1 || mf[0].Severity != "warn" {
		t.Fatalf("macOS pressure+uptime = %+v, want 1 warn", mf)
	}

	// AC-11: DNS without timing evidence -> insufficient_evidence; >=2s -> fail; duplicate sessions/keyring.
	hfNoDNS := doctor.EvaluateHostHealth(doctor.HostHealthInput{
		KeyringHealthy: true, DNSTimingObserved: false,
	})
	if len(hfNoDNS) != 1 || hfNoDNS[0].Severity != "insufficient_evidence" {
		t.Fatalf("EvaluateHostHealth(no DNS timing) = %+v, want insufficient_evidence", hfNoDNS)
	}
	hfBad := doctor.EvaluateHostHealth(doctor.HostHealthInput{
		RunawayProcesses:  []string{"worker-99 Bearer secret123"},
		DesktopSessions:   2,
		AudioStacks:       2,
		KeyringDaemons:    2,
		KeyringHealthy:    false,
		DNSTimingObserved: true,
		DNSLookupDuration: 2500 * time.Millisecond,
	})
	if len(hfBad) != 6 {
		t.Fatalf("EvaluateHostHealth(all bad) len=%d, want 6: %+v", len(hfBad), hfBad)
	}
	if strings.Contains(hfBad[0].Detail, "secret123") {
		t.Fatalf("EvaluateHostHealth leaked secret: %q", hfBad[0].Detail)
	}

	// AC-12: coordinated reboot plan.
	rp := doctor.BuildRebootPlan("linux", []doctor.AgentSession{
		{Name: "session-a", ResumeCommand: "example-agent resume session-a"},
	}, nil)
	if !strings.Contains(rp.RebootCommand, "systemctl reboot -i") || len(rp.PauseSteps) == 0 || len(rp.ResumeSessions) != 1 {
		t.Fatalf("BuildRebootPlan(linux) = %+v", rp)
	}
}

func TestDualOutputDriftExit6MissingDirBlockerAndInterruptedRevertBothOS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			realTmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			fsRoot := filepath.Join(realTmp, "fsroot")
			virtualReportPath := "/log/latest.json"
			virtualExportPath := "/export/doctor-latest.json"
			logDir := filepath.Join(fsRoot, "log")
			exportDir := filepath.Join(fsRoot, "export")
			journalDir := filepath.Join(realTmp, "journal")
			lockPath := filepath.Join(realTmp, "host.lock")
			for _, d := range []string{fsRoot, journalDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", d, err)
				}
			}
			reportPath := filepath.Join(fsRoot, virtualReportPath)
			exportPath := filepath.Join(fsRoot, virtualExportPath)

			now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
			// Build synthetic token fixtures dynamically so static secret scanners do not
			// flag test inputs while runtime tests prove RedactString strips every pattern.
			tokGH := "github_" + "pat_11AAABBBCCC"
			tokGL := "gl" + "pat-abcdef123456"
			tokSlack := "xo" + "xb-12345-67890"
			tokAWS := "AK" + "IA1234567890ABCDEF"
			tokPEMBody := "MIIEfakeSyntheticKeyBodyOnlyForRedactionTest"
			tokPEM := "-----BEGIN " + "PRIVATE KEY-----\n" + tokPEMBody + "\n-----END " + "PRIVATE KEY-----"

			prov := &fakeProvider{
				snap: doctor.HostAuditSnapshot{
					OSName:      goos + " " + tokGH,
					Now:         now,
					OSEndOfLife: now.AddDate(0, 0, 60),
					Drifts: []doctor.UnitDrift{
						{Unit: "ssh", Field: "PasswordAuthentication", Expected: "no", Actual: "yes Bearer leak999"},
					},
					Policy: doctor.ObservedPolicy{
						SSHAccountTopology:    "separate token=tok12345",
						ActiveRemoteDesktop:   []string{"rd " + tokGL},
						ActiveGrants:          []string{"grant " + tokSlack},
						OutsideCeilingByScope: map[string]int{"scope " + tokAWS: 2},
						MacOSQoSCompliant:     true,
						NewTerminalInCeiling:  true,
					},
					Health: doctor.HostHealthInput{
						RunawayProcesses:  []string{"proc --password=supersecret api_key=mykey99"},
						KeyringHealthy:    true,
						DNSTimingObserved: true,
						DNSLookupDuration: 50 * time.Millisecond,
					},
					ExtraNotes: []string{
						"host detail tskey-synthetic-42 password:mypassword",
						tokPEM,
					},
				},
			}
			osHost := doctor.NewOSHost(
				doctor.WithOS(goos),
				doctor.WithReportPath(virtualReportPath),
				doctor.WithExportPath(virtualExportPath),
				doctor.WithAuditProvider(prov),
			)
			fh := &fakeHost{OSHost: osHost, root: fsRoot}
			u := doctor.New(fh)

			sink := &recordingSink{}
			eng, err := enginetest.NewRootEngine(t, engine.Options{
				JournalDir:  journalDir,
				HostLock:    lockPath,
				Root:        fsRoot,
				Scope:       contract.ScopeRoot,
				Sink:        sink,
				Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-epc022-doc-" + goos)),
				Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc022-doc-" + goos}},
			})
			if err != nil {
				t.Fatalf("enginetest.NewRootEngine: %v", err)
			}

			// 0. Missing parent dirs: Plan MUST report explicit blockers matching engine.backupOne.
			blockedPlan, err := eng.Plan(ctx, u, contract.Inputs{})
			if err != nil {
				t.Fatalf("eng.Plan(missing dirs): %v", err)
			}
			if len(blockedPlan.BlockedBy) != 2 {
				t.Fatalf("Plan(missing dirs).BlockedBy = %v, want 2 blockers", blockedPlan.BlockedBy)
			}
			if prov.calls != 0 {
				t.Fatalf("Plan must be side-effect-free; provider calls=%d", prov.calls)
			}

			for _, d := range []string{logDir, exportDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", d, err)
				}
			}

			plan, err := eng.StageRootPlan(ctx, u, contract.Inputs{}, testRootFleetCommit)
			if err != nil || len(plan.BlockedBy) != 0 {
				t.Fatalf("eng.StageRootPlan(ready) = (%+v, %v), want 0 blockers", plan, err)
			}

			// 1. Drift detected -> ApplyRoot MUST commit both 0600 reports on disk (never rolled back!),
			// mask every secret token in both files and events, and expose drift via Verify,
			// Status().Drift, and ReadDriftError (ExitCode 6)!
			if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
				t.Fatalf("ApplyRoot(with drift) must commit reports on disk, got err=%v", err)
			}
			secrets := []string{
				tokGH,
				"leak999",
				"tok12345",
				tokGL,
				tokSlack,
				tokAWS,
				"supersecret",
				"mykey99",
				"tskey-synthetic-42",
				"mypassword",
				tokPEMBody,
			}
			for _, p := range []string{reportPath, exportPath} {
				info, err := os.Stat(p)
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("stat %s = (%v, %v), want mode 0600", p, info, err)
				}
				raw, err := os.ReadFile(p) //nolint:gosec // temp test output
				if err != nil {
					t.Fatalf("read %s: %v", p, err)
				}
				for _, sec := range secrets {
					if strings.Contains(string(raw), sec) {
						t.Fatalf("%s leaked secret %q:\n%s", p, sec, raw)
					}
				}
			}
			for _, ev := range sink.events {
				for _, sec := range secrets {
					if strings.Contains(ev.Text, sec) {
						t.Fatalf("event leaked secret %q: %q", sec, ev.Text)
					}
				}
			}
			st, err := u.Status(ctx)
			if err != nil || st.Applied || !slices.Equal(st.Drift, []string{"ssh"}) {
				t.Fatalf("Status(with drift) = (%+v, %v), want Applied=false Drift=[ssh]", st, err)
			}
			driftCheckErr := doctor.ReadDriftError(ctx, fh)
			var driftErr *doctor.DriftError
			if !errors.Is(driftCheckErr, doctor.ErrDriftDetected) || !errors.As(driftCheckErr, &driftErr) || driftErr.ExitCode() != 6 {
				t.Fatalf("ReadDriftError = %v, want *DriftError with ExitCode 6", driftCheckErr)
			}
			if len(driftErr.Differences) != 1 || !slices.Equal(driftErr.Differences[0].Choices, []doctor.DriftAction{"adopt", "re-apply", "ignore"}) {
				t.Fatalf("DriftError differences = %+v", driftErr.Differences)
			}

			// 2. Interrupted Revert on reportPath + idempotent repeat Revert.
			entries, _ := os.ReadDir(filepath.Join(journalDir, "receipts"))
			var receipt contract.Receipt
			for _, en := range entries {
				raw, _ := os.ReadFile(filepath.Join(journalDir, "receipts", en.Name())) //nolint:gosec // temp receipt
				var cand contract.Receipt
				if err := json.Unmarshal(raw, &cand); err == nil && cand.Outcome == contract.OutcomeVerified {
					receipt = cand
				}
			}
			if receipt.RunID == "" {
				t.Fatalf("did not find verified receipt")
			}
			rtx := &revertTx{
				root:     fsRoot,
				declared: map[string]bool{virtualReportPath: true, virtualExportPath: true},
				failPath: virtualReportPath,
			}
			if err := doctor.New(fh).Revert(ctx, rtx, receipt); err == nil {
				t.Fatalf("expected injected revert interruption")
			}
			rtx.failPath = ""
			if err := doctor.New(fh).Revert(ctx, rtx, receipt); err != nil {
				t.Fatalf("resumed Revert: %v", err)
			}
			for _, p := range []string{reportPath, exportPath} {
				if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected %s removed on Revert, got err=%v", p, err)
				}
			}
			if err := doctor.New(fh).Revert(ctx, rtx, receipt); err != nil {
				t.Fatalf("idempotent repeat Revert: %v", err)
			}
		})
	}
}

func TestRootApprovalGateRefusesUnapprovedApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualReportPath := "/log/latest.json"
	virtualExportPath := "/export/doctor-latest.json"
	realReportPath := filepath.Join(fsRoot, virtualReportPath)
	realExportPath := filepath.Join(fsRoot, virtualExportPath)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(realReportPath), filepath.Dir(realExportPath), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	prov := &fakeProvider{
		snap: doctor.HostAuditSnapshot{
			OSName:      "linux",
			Now:         now,
			OSEndOfLife: now.AddDate(0, 0, 180),
			Policy: doctor.ObservedPolicy{
				SSHAccountTopology:   "separate",
				NewTerminalInCeiling: true,
			},
			Health: doctor.HostHealthInput{
				KeyringHealthy:    true,
				DNSTimingObserved: true,
				DNSLookupDuration: 25 * time.Millisecond,
			},
		},
	}
	osHost := doctor.NewOSHost(
		doctor.WithOS("linux"),
		doctor.WithReportPath(virtualReportPath),
		doctor.WithExportPath(virtualExportPath),
		doctor.WithAuditProvider(prov),
	)
	fh := &fakeHost{OSHost: osHost, root: fsRoot}
	u := doctor.New(fh)

	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Root:        fsRoot,
		Scope:       contract.ScopeRoot,
		Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-doctor-gate")),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-doctor-gate"}},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, contract.Inputs{}, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 1. Direct Apply without root approval must fail with ErrRootApprovalRequired
	// and write neither report file.
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("eng.Apply(root doctor without approval) = %v, want ErrRootApprovalRequired", err)
	}
	for _, p := range []string{realReportPath, realExportPath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s created on unapproved Apply, stat err=%v", p, err)
		}
	}
	if prov.calls != 0 {
		t.Fatalf("provider called %d times on unapproved Apply, want 0", prov.calls)
	}

	// 2. ApplyRoot with a wrong approval phrase must fail closed with ExitPersonMustAct.
	if err := eng.ApplyRoot(ctx, u, plan, "wrong-phrase"); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("eng.ApplyRoot(wrong phrase) = %v (exit %d), want ErrRootApprovalRequired (exit %d)", err, engine.ExitCode(err), contract.ExitPersonMustAct)
	}
	for _, p := range []string{realReportPath, realExportPath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s created on declined ApplyRoot, stat err=%v", p, err)
		}
	}

	// 3. Real non-root engine (os.Geteuid() != 0) refuses StageRootPlan, Apply, and ApplyRoot.
	if os.Geteuid() != 0 {
		nonRootJournal := filepath.Join(realTmp, "journal-nonroot")
		if err := os.MkdirAll(nonRootJournal, 0o700); err != nil {
			t.Fatalf("mkdir nonRootJournal: %v", err)
		}
		nonRootEng, err := engine.New(engine.Options{
			JournalDir:  nonRootJournal,
			HostLock:    filepath.Join(realTmp, "host-nonroot.lock"),
			Root:        fsRoot,
			Scope:       contract.ScopeRoot,
			Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-doctor-gate")),
			Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-doctor-gate"}},
		})
		if err != nil {
			t.Fatalf("engine.New(non-root): %v", err)
		}
		if _, err := nonRootEng.StageRootPlan(ctx, u, contract.Inputs{}, testRootFleetCommit); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.StageRootPlan = %v, want ErrRootApprovalRequired", err)
		}
		if err := nonRootEng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.Apply = %v, want ErrRootApprovalRequired", err)
		}
		if err := nonRootEng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.ApplyRoot = %v, want ErrRootApprovalRequired", err)
		}
	}

	// 4. Live drift between StageRootPlan and ApplyRoot is caught by
	// CheckPreconditions under both locks and refused with ErrRootInputsChanged.
	if err := os.WriteFile(realReportPath, []byte(`{"drifted":true}`), 0o600); err != nil {
		t.Fatalf("write drifted report: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) || !errors.Is(err, doctor.ErrPlanDrifted) {
		t.Fatalf("eng.ApplyRoot(drifted target) = %v, want ErrRootInputsChanged wrapping ErrPlanDrifted", err)
	}
	if _, err := os.Stat(realExportPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("export file created on drifted precondition refusal, stat err=%v", err)
	}
	if prov.calls != 0 {
		t.Fatalf("provider called %d times on drifted precondition refusal, want 0", prov.calls)
	}
	if err := os.Remove(realReportPath); err != nil {
		t.Fatalf("remove drifted report: %v", err)
	}

	// 5. Control: the exact same staged plan succeeds when supplied with the valid
	// approval phrase through ApplyRoot.
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("eng.ApplyRoot(valid phrase) = %v, want nil", err)
	}
	for _, p := range []string{realReportPath, realExportPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected %s after approved ApplyRoot: %v", p, err)
		}
	}
}
