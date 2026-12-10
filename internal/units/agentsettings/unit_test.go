package agentsettings_test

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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

// diskTx is a lightweight real-disk contract.Tx used by unit tests to prove
// atomic file writes, backup capture, receipt recording and exact byte-for-byte
// revert against real files in t.TempDir().
type diskTx struct {
	mu      sync.Mutex
	desc    contract.Description
	allowed map[string]bool
	backups *agentsettings.MemoryBackupStore
	changes []contract.AppliedChange
	events  []contract.Event
	seq     int
}

var _ contract.Tx = (*diskTx)(nil)

func newDiskTx(desc contract.Description, backups *agentsettings.MemoryBackupStore) *diskTx {
	allowed := make(map[string]bool, len(desc.OwnedPaths))
	for _, p := range desc.OwnedPaths {
		allowed[filepath.Clean(p)] = true
	}
	return &diskTx{desc: desc, allowed: allowed, backups: backups}
}

func (d *diskTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clean := filepath.Clean(path)
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.allowed[clean] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	var before contract.Digest
	var ref contract.BackupRef
	action := contract.ActionCreate
	if prev, err := os.ReadFile(clean); err == nil { //nolint:gosec // test temp dir
		action = contract.ActionReplace
		before = sha256Hex(prev)
		d.seq++
		ref = contract.BackupRef(fmt.Sprintf("disk-backup-%04d", d.seq))
		info, _ := os.Stat(clean)
		prevPerm := perm
		if info != nil {
			prevPerm = info.Mode().Perm()
		}
		d.backups.Save(ref, agentsettings.BackupEntry{
			Data:  prev,
			Perm:  prevPerm,
			Owner: owner,
		})
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(clean, data, perm); err != nil {
		return err
	}
	d.changes = append(d.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: clean,
			Action: action,
			Before: before,
			After:  sha256Hex(data),
			Risk:   contract.RiskLow,
		},
		Backup: ref,
	})
	return nil
}

func (d *diskTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return errors.New("unsupported in test diskTx")
}

func (d *diskTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return errors.New("unsupported in test diskTx")
}

func (d *diskTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return errors.New("unsupported in test diskTx")
}

func (d *diskTx) Remove(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clean := filepath.Clean(path)
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.allowed[clean] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if err := os.Remove(clean); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (d *diskTx) Package(context.Context, contract.PackageState) error {
	return errors.New("unsupported in test diskTx")
}

func (d *diskTx) Service(context.Context, contract.ServiceState) error {
	return errors.New("unsupported in test diskTx")
}

func (d *diskTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("unsupported in test diskTx")
}

func (d *diskTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("unsupported in test diskTx")
}

func (d *diskTx) Emit(e contract.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, e)
}

func (d *diskTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("unsupported in test diskTx")
}

func (d *diskTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("unsupported in test diskTx")
}

func (d *diskTx) receipt(planDigest contract.Digest) contract.Receipt {
	d.mu.Lock()
	defer d.mu.Unlock()
	return contract.Receipt{
		RunID:      "run-disk-test",
		Unit:       d.desc.Unit,
		PlanDigest: planDigest,
		Changes:    slices.Clone(d.changes),
		Time:       time.Now().UTC(),
		Outcome:    contract.OutcomeVerified,
	}
}

func (d *diskTx) recordedEvents() []contract.Event {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.events)
}

func sha256Hex(b []byte) contract.Digest {
	s := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(s[:]))
}

func mustMkdirAll(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatalf("mkdir %q: %v", p, err)
	}
}

func mustWriteFile(t *testing.T, p string, data []byte, perm fs.FileMode) {
	t.Helper()
	mustMkdirAll(t, filepath.Dir(p))
	if err := os.WriteFile(p, data, perm); err != nil {
		t.Fatalf("write %q: %v", p, err)
	}
}

func TestContractCompliance(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	mustMkdirAll(t, filepath.Join(home, ".claude"))
	mustWriteFile(t, filepath.Join(home, ".claude", "settings.json"), []byte(`{"model":"sonnet"}`+"\n"), 0o600)

	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			OS:      agentsettings.OSLinux,
			HomeDir: home,
		},
	})
	contracttest.TestUnit(t, u)
}

func TestMultiHomeApplyVerifyAndExactRevert(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		osName     string
		profileRel string
	}{
		{name: "linux", osName: agentsettings.OSLinux, profileRel: ".config/orca/claude-profiles"},
		{name: "macos", osName: agentsettings.OSMacOS, profileRel: "Library/Application Support/orca/claude-profiles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			base := t.TempDir()
			home := filepath.Join(base, "account")
			codeRoot := filepath.Join(base, "work")
			mustMkdirAll(t, codeRoot)

			// 1. Default ~/.claude with custom spacing, large int, HTML chars, and sibling plugin config.
			defaultHome := filepath.Join(home, ".claude")
			defaultSettingsPath := filepath.Join(defaultHome, "settings.json")
			origDefault := []byte("{\n    \"customExpr\": \"a < b && c > d\",\n    \"largeId\": 9007199254740993,\n    \"pluginConfigs\": {\n        \"other@plugin\": {\"enabled\": true},\n        \"cc-plugin-agents-md@builtin\": {\n            \"options\": {\"keepMe\": \"yes\"}\n        }\n    }\n}\n")
			mustWriteFile(t, defaultSettingsPath, origDefault, 0o600)

			// 2. Agent-manager profile with <profile>/home layout and NO settings.json yet.
			profileNewHome := filepath.Join(home, filepath.FromSlash(tc.profileRel), "profile-alpha", "home")
			mustMkdirAll(t, profileNewHome)
			profileNewSettings := filepath.Join(profileNewHome, "settings.json")

			// 3. Agent-manager profile with <profile>/home layout and wrong route value.
			profileWrongHome := filepath.Join(home, filepath.FromSlash(tc.profileRel), "profile-beta", "home")
			profileWrongSettings := filepath.Join(profileWrongHome, "settings.json")
			origWrong := []byte("{\"pluginConfigs\":{\"cc-plugin-agents-md@builtin\":{\"options\":{\"instructionFiles\":\"claude-md-only\"}}}}\n")
			mustWriteFile(t, profileWrongSettings, origWrong, 0o600)

			// 4. Direct profile directory already configured (idempotent no-op).
			profileDirectHome := filepath.Join(home, filepath.FromSlash(tc.profileRel), "profile-gamma")
			profileDirectSettings := filepath.Join(profileDirectHome, "settings.json")
			origDirect := []byte("{\"pluginConfigs\":{\"cc-plugin-agents-md@builtin\":{\"options\":{\"instructionFiles\":\"claude-md-and-agents-md\"}}}}\n")
			mustWriteFile(t, profileDirectSettings, origDirect, 0o600)

			// 5. Explicit extra user-scope Claude config home.
			extraHome := filepath.Join(base, "extra-claude-home")
			mustMkdirAll(t, extraHome)
			extraSettings := filepath.Join(extraHome, "settings.json")

			// 6. Symlink inside claude-profiles must be safely skipped.
			symlinkTarget := filepath.Join(base, "outside-target")
			mustMkdirAll(t, symlinkTarget)
			symlinkProfile := filepath.Join(home, filepath.FromSlash(tc.profileRel), "profile-link")
			if err := os.Symlink(symlinkTarget, symlinkProfile); err != nil {
				t.Fatalf("symlink: %v", err)
			}

			backups := agentsettings.NewMemoryBackupStore()
			u := agentsettings.New(agentsettings.Options{
				Discovery: agentsettings.DiscoveryOptions{
					OS:               tc.osName,
					HomeDir:          home,
					ExtraClaudeHomes: []string{extraHome},
					CodeRoots:        []string{codeRoot},
				},
				Backups: backups,
			})

			desc, err := u.Describe(ctx)
			if err != nil {
				t.Fatalf("Describe: %v", err)
			}
			if desc.Scope != contract.ScopeUser {
				t.Fatalf("Scope = %q, want %q", desc.Scope, contract.ScopeUser)
			}
			if !slices.Equal(desc.DependsOn, []contract.UnitID{contract.UnitTools}) {
				t.Fatalf("DependsOn = %v, want [%s]", desc.DependsOn, contract.UnitTools)
			}

			in := contract.Inputs{
				Config:   map[contract.ConfigKey]string{},
				Platform: contract.PlatformFacts{OS: tc.osName, Arch: "amd64", OSVersion: "24.04"},
			}
			rep, err := u.PlanDetails(ctx, in)
			if err != nil {
				t.Fatalf("PlanDetails: %v", err)
			}
			if len(rep.Plan.NonDefaults) != 0 {
				t.Fatalf("NonDefaults = %v, want empty when using defaults", rep.Plan.NonDefaults)
			}
			if len(rep.Settings) == 0 || rep.Settings[0].Key != agentsettings.ConfigClaudeInstructionsRoute ||
				rep.Settings[0].Value != agentsettings.RouteClaudeMDAndAgentsMD || !rep.Settings[0].IsDefault ||
				rep.Settings[0].Reason == "" {
				t.Fatalf("unexpected planned settings: %+v", rep.Settings)
			}
			// 4 homes need changes (default, profile-alpha, profile-beta, extra); profile-gamma is already set.
			if len(rep.Plan.Changes) != 4 {
				t.Fatalf("len(Changes) = %d, want 4: %+v", len(rep.Plan.Changes), rep.Plan.Changes)
			}
			for _, ch := range rep.Plan.Changes {
				if ch.Target == profileDirectSettings {
					t.Fatalf("already-configured home %s should not be in plan changes", profileDirectSettings)
				}
			}

			// Plan must be deterministic.
			rep2, err := u.PlanDetails(ctx, in)
			if err != nil {
				t.Fatalf("second PlanDetails: %v", err)
			}
			if rep2.Plan.ID != rep.Plan.ID || rep2.Plan.Digest != rep.Plan.Digest {
				t.Fatalf("plan not deterministic: (%s, %s) vs (%s, %s)", rep.Plan.ID, rep.Plan.Digest, rep2.Plan.ID, rep2.Plan.Digest)
			}

			// Apply.
			tx := newDiskTx(desc, backups)
			if err := u.Apply(ctx, tx, rep.Plan); err != nil {
				t.Fatalf("Apply: %v", err)
			}

			// Verify every managed home now has the setting and unrelated keys survived.
			for _, p := range []string{defaultSettingsPath, profileNewSettings, profileWrongSettings, profileDirectSettings, extraSettings} {
				raw, err := os.ReadFile(p) //nolint:gosec // test temp dir
				if err != nil {
					t.Fatalf("read %s: %v", p, err)
				}
				val, present, err := agentsettings.ReadInstructionFilesOption(raw)
				if err != nil || !present || val != agentsettings.RouteClaudeMDAndAgentsMD {
					t.Fatalf("%s: got (%q, %v, %v), want (%q, true, nil)", p, val, present, err, agentsettings.RouteClaudeMDAndAgentsMD)
				}
			}
			// Verify preservation of unrelated keys, HTML chars and large int in default settings.
			updatedDefault, err := os.ReadFile(defaultSettingsPath) //nolint:gosec // test temp dir
			if err != nil {
				t.Fatalf("read default settings: %v", err)
			}
			if !strings.Contains(string(updatedDefault), "a < b && c > d") {
				t.Fatalf("HTML chars were escaped or lost in %s", updatedDefault)
			}
			if !strings.Contains(string(updatedDefault), "9007199254740993") {
				t.Fatalf("large integer precision lost in %s", updatedDefault)
			}
			var decoded map[string]any
			if err := json.Unmarshal(updatedDefault, &decoded); err != nil {
				t.Fatalf("unmarshal updated default: %v", err)
			}
			pc := decoded["pluginConfigs"].(map[string]any)
			if _, ok := pc["other@plugin"]; !ok {
				t.Fatalf("sibling pluginConfigs entry lost: %s", updatedDefault)
			}
			optsMap := pc["cc-plugin-agents-md@builtin"].(map[string]any)["options"].(map[string]any)
			if optsMap["keepMe"] != "yes" {
				t.Fatalf("sibling option keepMe lost: %s", updatedDefault)
			}
			// Symlink target was never touched.
			if _, err := os.Stat(filepath.Join(symlinkTarget, "settings.json")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("symlink profile target should not have settings.json, err=%v", err)
			}

			// Verify & Status pass; repeat Plan is a no-op.
			res, err := u.Verify(ctx, rep.Plan)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Outcome != contract.OutcomeVerified {
				t.Fatalf("Verify outcome = %q, want verified; checks=%+v", res.Outcome, res.Checks)
			}
			st, err := u.Status(ctx)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if !st.Applied || len(st.Drift) != 0 {
				t.Fatalf("Status = %+v, want Applied=true Drift=[]", st)
			}
			idempPlan, err := u.Plan(ctx, in)
			if err != nil {
				t.Fatalf("idempotent Plan: %v", err)
			}
			if len(idempPlan.Changes) != 0 {
				t.Fatalf("repeat Plan should have 0 changes, got %+v", idempPlan.Changes)
			}

			// Revert restores every file byte-for-byte and removes newly created files.
			receipt := tx.receipt(rep.Plan.Digest)
			revertTx := newDiskTx(desc, agentsettings.NewMemoryBackupStore())
			if err := u.Revert(ctx, revertTx, receipt); err != nil {
				t.Fatalf("Revert: %v", err)
			}

			gotDefault, err := os.ReadFile(defaultSettingsPath) //nolint:gosec // test temp dir
			if err != nil || !bytes.Equal(gotDefault, origDefault) {
				t.Fatalf("default settings after revert:\ngot:  %q\nwant: %q (err=%v)", gotDefault, origDefault, err)
			}
			gotWrong, err := os.ReadFile(profileWrongSettings) //nolint:gosec // test temp dir
			if err != nil || !bytes.Equal(gotWrong, origWrong) {
				t.Fatalf("wrong-route settings after revert:\ngot:  %q\nwant: %q (err=%v)", gotWrong, origWrong, err)
			}
			gotDirect, err := os.ReadFile(profileDirectSettings) //nolint:gosec // test temp dir
			if err != nil || !bytes.Equal(gotDirect, origDirect) {
				t.Fatalf("already-configured settings changed during revert: %q (err=%v)", gotDirect, err)
			}
			for _, created := range []string{profileNewSettings, extraSettings} {
				if _, err := os.Stat(created); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("newly created file %s still exists after revert (err=%v)", created, err)
				}
			}
		})
	}
}

func TestEngineApplyVerifyAndRestore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp, err := os.MkdirTemp("/tmp", "wskit-agentsettings-*")
	if err != nil {
		t.Fatalf("mkdir temp under /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	root := filepath.Join(tmp, "root")
	journalDir := filepath.Join(tmp, "journal")
	lockDir := filepath.Join(tmp, "lock")
	mustMkdirAll(t, root)
	mustMkdirAll(t, lockDir)

	logicalHome := "/var/tmp/wskit-test-account"
	logicalWork := "/var/tmp/wskit-test-work"
	mustMkdirAll(t, filepath.Join(root, logicalHome, ".claude"))
	mustMkdirAll(t, filepath.Join(root, logicalHome, ".config/orca/claude-profiles/p1/home"))
	mustMkdirAll(t, filepath.Join(root, logicalWork))

	origSettings := []byte("{\"theme\":\"dark\"}\n")
	mustWriteFile(t, filepath.Join(root, logicalHome, ".claude", "settings.json"), origSettings, 0o600)
	origClaudeMD := []byte(strings.Join([]string{"# Root", "", "@AGENTS.md", "", "Notes.", ""}, "\n"))
	mustWriteFile(t, filepath.Join(root, logicalWork, "CLAUDE.md"), origClaudeMD, 0o600)

	procs := platformtest.NewProcessTable("boot-test-1")
	self := procs.Spawn()
	e, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    filepath.Join(lockDir, "host.lock"),
		Root:        root,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(procs),
		Inspector:   procs.Inspector(self),
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			Root:           root,
			OS:             agentsettings.OSLinux,
			HomeDir:        logicalHome,
			WorkspaceRoots: []string{logicalWork},
		},
	})

	in := contract.Inputs{
		Config:   map[contract.ConfigKey]string{},
		Platform: contract.PlatformFacts{OS: agentsettings.OSLinux, Arch: "amd64", OSVersion: "24.04"},
	}
	plan, err := e.Plan(ctx, u, in)
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	if len(plan.Changes) != 3 {
		t.Fatalf("engine.Plan changes = %d, want 3: %+v", len(plan.Changes), plan.Changes)
	}
	if err := e.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}

	// Confirm files on disk under root were updated and verified.
	for _, rel := range []string{
		filepath.Join(logicalHome, ".claude", "settings.json"),
		filepath.Join(logicalHome, ".config/orca/claude-profiles/p1/home", "settings.json"),
	} {
		data, err := os.ReadFile(filepath.Join(root, rel)) //nolint:gosec // test temp root
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		val, present, err := agentsettings.ReadInstructionFilesOption(data)
		if err != nil || !present || val != agentsettings.RouteClaudeMDAndAgentsMD {
			t.Fatalf("%s: got (%q, %v, %v)", rel, val, present, err)
		}
	}
	gotClaudeMD, err := os.ReadFile(filepath.Join(root, logicalWork, "CLAUDE.md")) //nolint:gosec // test temp root
	if err != nil {
		t.Fatalf("read CLAUDE.md: %v", err)
	}
	wantClaudeMD := "# Root\n\n\nNotes.\n"
	if string(gotClaudeMD) != wantClaudeMD {
		t.Fatalf("CLAUDE.md after engine.Apply = %q, want %q", gotClaudeMD, wantClaudeMD)
	}

	// Prove engine backup/restore recovers exact original bytes if an apply fails.
	failDir := filepath.Join(tmp, "fail-case")
	failRoot := filepath.Join(failDir, "root")
	failJournal := filepath.Join(failDir, "journal")
	failLock := filepath.Join(failDir, "lock")
	mustMkdirAll(t, failRoot)
	mustMkdirAll(t, failLock)
	mustMkdirAll(t, filepath.Join(failRoot, logicalHome, ".claude"))
	mustMkdirAll(t, filepath.Join(failRoot, logicalWork))
	mustWriteFile(t, filepath.Join(failRoot, logicalHome, ".claude", "settings.json"), origSettings, 0o600)
	mustWriteFile(t, filepath.Join(failRoot, logicalWork, "CLAUDE.md"), origClaudeMD, 0o600)

	eFail, err := engine.New(engine.Options{
		JournalDir:  failJournal,
		HostLock:    filepath.Join(failLock, "host.lock"),
		Root:        failRoot,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(procs),
		Inspector:   procs.Inspector(self),
	})
	if err != nil {
		t.Fatalf("engine.New (fail case): %v", err)
	}
	uFail := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			Root:           failRoot,
			OS:             agentsettings.OSLinux,
			HomeDir:        logicalHome,
			WorkspaceRoots: []string{logicalWork},
		},
	})
	failPlan, err := eFail.Plan(ctx, uFail, in)
	if err != nil {
		t.Fatalf("engine.Plan (fail case): %v", err)
	}
	// Corrupt the second planned change's expected digest so Apply fails after
	// mutating the first file, triggering engine rollback from its backup manifest.
	failPlan.Changes[1].After = "0000000000000000000000000000000000000000000000000000000000000000"
	if err := eFail.Apply(ctx, uFail, failPlan); err == nil {
		t.Fatalf("expected engine.Apply to fail on tampered plan digest")
	}
	restoredSettings, err := os.ReadFile(filepath.Join(failRoot, logicalHome, ".claude", "settings.json")) //nolint:gosec // test temp root
	if err != nil || !bytes.Equal(restoredSettings, origSettings) {
		t.Fatalf("settings.json after engine rollback = %q (err=%v), want %q", restoredSettings, err, origSettings)
	}
	restoredMD, err := os.ReadFile(filepath.Join(failRoot, logicalWork, "CLAUDE.md")) //nolint:gosec // test temp root
	if err != nil || !bytes.Equal(restoredMD, origClaudeMD) {
		t.Fatalf("CLAUDE.md after engine rollback = %q (err=%v), want %q", restoredMD, err, origClaudeMD)
	}
}

func TestAbsentDefaultHomeReportedInBlockedBy(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	home := t.TempDir()
	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			OS:      agentsettings.OSLinux,
			HomeDir: home,
		},
	})
	plan, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Changes) != 0 {
		t.Fatalf("expected 0 changes when ~/.claude does not exist yet, got %+v", plan.Changes)
	}
	if len(plan.BlockedBy) != 1 || !strings.Contains(plan.BlockedBy[0], ".claude") {
		t.Fatalf("BlockedBy = %v, want missing .claude note", plan.BlockedBy)
	}
}

func TestApplyRefusesStalePreviewDrift(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("settings.json edited between Plan and Apply", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		home := filepath.Join(base, "account")
		settingsPath := filepath.Join(home, ".claude", "settings.json")
		mustWriteFile(t, settingsPath, []byte(`{"model":"sonnet"}`+"\n"), 0o600)

		backups := agentsettings.NewMemoryBackupStore()
		u := agentsettings.New(agentsettings.Options{
			Discovery: agentsettings.DiscoveryOptions{OS: agentsettings.OSLinux, HomeDir: home},
			Backups:   backups,
		})
		desc, err := u.Describe(ctx)
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		plan, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}

		// User adds an unrelated key after preview.
		intervening := []byte(`{"model":"sonnet","theme":"high-contrast"}` + "\n")
		mustWriteFile(t, settingsPath, intervening, 0o600)

		tx := newDiskTx(desc, backups)
		if err := u.Apply(ctx, tx, plan); !errors.Is(err, agentsettings.ErrPlanDrift) {
			t.Fatalf("Apply err = %v, want ErrPlanDrift", err)
		}
		got, err := os.ReadFile(settingsPath) //nolint:gosec // test temp dir
		if err != nil || !bytes.Equal(got, intervening) {
			t.Fatalf("intervening edit was overwritten: got %q (err=%v), want %q", got, err, intervening)
		}
	})

	t.Run("settings.json created between Plan and Apply", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		home := filepath.Join(base, "account")
		mustMkdirAll(t, filepath.Join(home, ".claude"))
		settingsPath := filepath.Join(home, ".claude", "settings.json")

		backups := agentsettings.NewMemoryBackupStore()
		u := agentsettings.New(agentsettings.Options{
			Discovery: agentsettings.DiscoveryOptions{OS: agentsettings.OSLinux, HomeDir: home},
			Backups:   backups,
		})
		desc, err := u.Describe(ctx)
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		plan, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}

		// File created after preview.
		created := []byte(`{"userCreated":true}` + "\n")
		mustWriteFile(t, settingsPath, created, 0o600)

		tx := newDiskTx(desc, backups)
		if err := u.Apply(ctx, tx, plan); !errors.Is(err, agentsettings.ErrPlanDrift) {
			t.Fatalf("Apply err = %v, want ErrPlanDrift", err)
		}
		got, err := os.ReadFile(settingsPath) //nolint:gosec // test temp dir
		if err != nil || !bytes.Equal(got, created) {
			t.Fatalf("newly created file was overwritten: got %q (err=%v), want %q", got, err, created)
		}
	})

	t.Run("CLAUDE.md edited between Plan and Apply refuses before any write", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		home := filepath.Join(base, "account")
		work := filepath.Join(base, "work")
		settingsPath := filepath.Join(home, ".claude", "settings.json")
		claudeMDPath := filepath.Join(work, "CLAUDE.md")
		origSettings := []byte(`{"model":"sonnet"}` + "\n")
		origMD := []byte(strings.Join([]string{"# Root", "@AGENTS.md", "Keep.", ""}, "\n"))
		mustWriteFile(t, settingsPath, origSettings, 0o600)
		mustWriteFile(t, claudeMDPath, origMD, 0o600)

		backups := agentsettings.NewMemoryBackupStore()
		u := agentsettings.New(agentsettings.Options{
			Discovery: agentsettings.DiscoveryOptions{
				OS:             agentsettings.OSLinux,
				HomeDir:        home,
				WorkspaceRoots: []string{work},
			},
			Backups: backups,
		})
		desc, err := u.Describe(ctx)
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		plan, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}

		// User edits another line of CLAUDE.md after preview.
		interveningMD := []byte(strings.Join([]string{"# Root", "@AGENTS.md", "Keep + new user note.", ""}, "\n"))
		mustWriteFile(t, claudeMDPath, interveningMD, 0o600)

		tx := newDiskTx(desc, backups)
		if err := u.Apply(ctx, tx, plan); !errors.Is(err, agentsettings.ErrPlanDrift) {
			t.Fatalf("Apply err = %v, want ErrPlanDrift", err)
		}
		// Neither CLAUDE.md nor settings.json may have been touched.
		gotMD, err := os.ReadFile(claudeMDPath) //nolint:gosec // test temp dir
		if err != nil || !bytes.Equal(gotMD, interveningMD) {
			t.Fatalf("intervening CLAUDE.md edit overwritten: %q (err=%v)", gotMD, err)
		}
		gotSettings, err := os.ReadFile(settingsPath) //nolint:gosec // test temp dir
		if err != nil || !bytes.Equal(gotSettings, origSettings) {
			t.Fatalf("settings.json should not be mutated when CLAUDE.md drifted: %q (err=%v)", gotSettings, err)
		}
	})

	t.Run("CLAUDE.md removed between Plan and Apply", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		home := filepath.Join(base, "account")
		work := filepath.Join(base, "work")
		mustMkdirAll(t, filepath.Join(home, ".claude"))
		claudeMDPath := filepath.Join(work, "CLAUDE.md")
		mustWriteFile(t, claudeMDPath, []byte(strings.Join([]string{"# Root", "@AGENTS.md", ""}, "\n")), 0o600)

		backups := agentsettings.NewMemoryBackupStore()
		u := agentsettings.New(agentsettings.Options{
			Discovery: agentsettings.DiscoveryOptions{
				OS:             agentsettings.OSLinux,
				HomeDir:        home,
				WorkspaceRoots: []string{work},
			},
			Backups: backups,
		})
		desc, err := u.Describe(ctx)
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		plan, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := os.Remove(claudeMDPath); err != nil {
			t.Fatalf("remove CLAUDE.md: %v", err)
		}
		if err := u.Apply(ctx, newDiskTx(desc, backups), plan); !errors.Is(err, agentsettings.ErrPlanDrift) {
			t.Fatalf("Apply err = %v, want ErrPlanDrift", err)
		}
	})
}

func TestEngineApplyWithConfigSuppliedRoots(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp, err := os.MkdirTemp("/tmp", "wskit-agentsettings-cfgroots-*")
	if err != nil {
		t.Fatalf("mkdir temp under /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })

	root := filepath.Join(tmp, "root")
	journalDir := filepath.Join(tmp, "journal")
	lockDir := filepath.Join(tmp, "lock")
	mustMkdirAll(t, root)
	mustMkdirAll(t, lockDir)

	logicalHome := "/var/tmp/wskit-cfgroots-account"
	logicalCode := "/var/tmp/wskit-cfgroots-code"
	logicalWork := "/var/tmp/wskit-cfgroots-work"
	mustMkdirAll(t, filepath.Join(root, logicalHome, ".claude"))
	mustMkdirAll(t, filepath.Join(root, logicalCode))
	mustMkdirAll(t, filepath.Join(root, logicalWork))

	managedMD := filepath.Join(logicalCode, "CLAUDE.md")
	personMD := filepath.Join(logicalWork, "CLAUDE.md")
	origManaged := []byte(strings.Join([]string{"# Code root", "@AGENTS.md", "Keep.", ""}, "\n"))
	origPerson := []byte(strings.Join([]string{"# Personal root", "@AGENTS.md", "Mine.", ""}, "\n"))
	mustWriteFile(t, filepath.Join(root, managedMD), origManaged, 0o600)
	mustWriteFile(t, filepath.Join(root, personMD), origPerson, 0o600)

	procs := platformtest.NewProcessTable("boot-cfgroots")
	self := procs.Spawn()
	e, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    filepath.Join(lockDir, "host.lock"),
		Root:        root,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(procs),
		Inspector:   procs.Inspector(self),
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// Roots are supplied ONLY through Inputs.Config, not Options.Discovery.
	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			Root:    root,
			OS:      agentsettings.OSLinux,
			HomeDir: logicalHome,
		},
	})
	in := contract.Inputs{
		Config: map[contract.ConfigKey]string{
			agentsettings.ConfigCodeRoots:           logicalCode,
			agentsettings.ConfigWorkspaceRoots:      logicalWork,
			agentsettings.ConfigPersonOwnedClaudeMD: personMD,
		},
		Platform: contract.PlatformFacts{OS: agentsettings.OSLinux, Arch: "amd64", OSVersion: "24.04"},
	}

	plan, err := e.Plan(ctx, u, in)
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	if err := e.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply with config-supplied roots failed: %v", err)
	}

	gotManaged, err := os.ReadFile(filepath.Join(root, managedMD)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatalf("read managed CLAUDE.md: %v", err)
	}
	if string(gotManaged) != "# Code root\nKeep.\n" {
		t.Fatalf("managed CLAUDE.md = %q, want import removed", gotManaged)
	}
	gotPerson, err := os.ReadFile(filepath.Join(root, personMD)) //nolint:gosec // test temp root
	if err != nil || !bytes.Equal(gotPerson, origPerson) {
		t.Fatalf("person-owned CLAUDE.md was modified: %q (err=%v)", gotPerson, err)
	}
}

func TestStandardPlanAndApplySurfaceReasonsPreviewsAndFullHandovers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "account")
	codeRoot := filepath.Join(base, "code")
	workRoot := filepath.Join(base, "work")
	mustMkdirAll(t, filepath.Join(home, ".claude"))

	managedMD := filepath.Join(codeRoot, "CLAUDE.md")
	personMD := filepath.Join(workRoot, "CLAUDE.md")
	mustWriteFile(t, managedMD, []byte(strings.Join([]string{"# Managed", "@AGENTS.md", "Keep.", ""}, "\n")), 0o600)
	mustWriteFile(t, personMD, []byte(strings.Join([]string{"<!-- wskit:owner=person -->", "@AGENTS.md", "Mine.", ""}, "\n")), 0o600)

	planSink := contracttest.NewFakeSink(512)
	backups := agentsettings.NewMemoryBackupStore()
	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			OS:             agentsettings.OSLinux,
			HomeDir:        home,
			CodeRoots:      []string{codeRoot},
			WorkspaceRoots: []string{workRoot},
		},
		Machine: "acme-ws-001",
		Account: "agent-01",
		Backups: backups,
		Sink:    planSink,
	})

	plan, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	rep, ok := u.LastPlanReport()
	if !ok {
		t.Fatal("LastPlanReport returned false after Unit.Plan")
	}
	if len(rep.Settings) == 0 || len(rep.ClaudeMDEdits) != 1 || len(rep.Handovers) != 1 || len(rep.GuidedSteps) != 2 {
		t.Fatalf("unexpected LastPlanReport: settings=%d edits=%d handovers=%d guided=%d",
			len(rep.Settings), len(rep.ClaudeMDEdits), len(rep.Handovers), len(rep.GuidedSteps))
	}

	// Verify StepPlan events delivered to Sink are single-line and include reasons, diff preview, and full hand-overs.
	var planLines []string
	for _, ev := range planSink.Events() {
		if strings.ContainsAny(ev.Text, "\r\n") {
			t.Fatalf("plan event text contains newline: %q", ev.Text)
		}
		planLines = append(planLines, ev.Text)
	}
	joinedPlan := strings.Join(planLines, "\n")
	for _, want := range []string{
		string(agentsettings.ConfigClaudeInstructionsRoute),
		"-@AGENTS.md",
		"HAND-OVER",
		"1. ",
		"Verification:",
		"Undo steps:",
		"Codex",
	} {
		if !strings.Contains(joinedPlan, want) {
			t.Errorf("StepPlan events missing %q:\n%s", want, joinedPlan)
		}
	}

	// Apply must emit full line-by-line EventHandover blocks (not just a one-line summary).
	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	tx := newDiskTx(desc, backups)
	if err := u.Apply(ctx, tx, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	var handoverLines []string
	for _, ev := range tx.recordedEvents() {
		if strings.ContainsAny(ev.Text, "\r\n") {
			t.Fatalf("apply event text contains newline: %q", ev.Text)
		}
		if ev.Kind == contract.EventHandover {
			handoverLines = append(handoverLines, ev.Text)
		}
	}
	joinedHandovers := strings.Join(handoverLines, "\n")
	for _, want := range []string{
		"HAND-OVER",
		personMD,
		"1. ",
		"Verification:",
		"Undo steps:",
		"trust_level",
	} {
		if !strings.Contains(joinedHandovers, want) {
			t.Errorf("Apply EventHandover lines missing %q:\n%s", want, joinedHandovers)
		}
	}
}

func TestProjectScopeNeverWritten(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "account")
	codeRoot := filepath.Join(base, "work")
	repoDir := filepath.Join(codeRoot, "demo-repo")

	mustMkdirAll(t, filepath.Join(home, ".claude"))
	projSettingsPath := filepath.Join(repoDir, ".claude", "settings.json")
	projLocalSettingsPath := filepath.Join(repoDir, ".claude", "settings.local.json")
	origProj := []byte("{\"permissions\":{\"allow\":[\"Bash(git status)\"]}}\n")
	origLocal := []byte("{\"custom\":true}\n")
	mustWriteFile(t, projSettingsPath, origProj, 0o600)
	mustWriteFile(t, projLocalSettingsPath, origLocal, 0o600)

	// 1. Normal apply never writes project-scope settings.
	backups := agentsettings.NewMemoryBackupStore()
	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			OS:        agentsettings.OSLinux,
			HomeDir:   home,
			CodeRoots: []string{codeRoot},
		},
		Backups: backups,
	})
	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	for _, p := range desc.OwnedPaths {
		if strings.HasPrefix(p, codeRoot) && strings.Contains(p, ".claude") {
			t.Fatalf("project-scope path %q leaked into OwnedPaths", p)
		}
	}
	plan, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	tx := newDiskTx(desc, backups)
	if err := u.Apply(ctx, tx, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	gotProj, err := os.ReadFile(projSettingsPath) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(gotProj, origProj) {
		t.Fatalf("project settings.json was mutated: %q (err=%v)", gotProj, err)
	}
	gotLocal, err := os.ReadFile(projLocalSettingsPath) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(gotLocal, origLocal) {
		t.Fatalf("project settings.local.json was mutated: %q (err=%v)", gotLocal, err)
	}

	// 2. Explicitly passing a project .claude folder as ExtraClaudeHomes is refused.
	for _, badExtra := range []string{
		filepath.Join(repoDir, ".claude"),
		filepath.Join(codeRoot, ".claude"),
		projLocalSettingsPath,
	} {
		badUnit := agentsettings.New(agentsettings.Options{
			Discovery: agentsettings.DiscoveryOptions{
				OS:               agentsettings.OSLinux,
				HomeDir:          home,
				CodeRoots:        []string{codeRoot},
				ExtraClaudeHomes: []string{badExtra},
			},
		})
		_, err := badUnit.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
		if !errors.Is(err, agentsettings.ErrProjectScopeRefused) {
			t.Fatalf("ExtraClaudeHomes=%q: err = %v, want ErrProjectScopeRefused", badExtra, err)
		}
	}

	// 3. Even a forged Plan targeting project-scope settings.json is refused by Apply.
	forgedPlan := contract.Plan{
		ID:   "plan-forged",
		Unit: contract.UnitAgentSettings,
		Changes: []contract.Change{
			{Target: projSettingsPath, Action: contract.ActionReplace, Risk: contract.RiskLow},
		},
	}
	if err := u.Apply(ctx, tx, forgedPlan); !errors.Is(err, agentsettings.ErrProjectScopeRefused) {
		t.Fatalf("forged project-scope Apply err = %v, want ErrProjectScopeRefused", err)
	}
}

func TestOptOutAndInvalidConfig(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "account")
	work := filepath.Join(base, "work")
	mustMkdirAll(t, filepath.Join(home, ".claude"))
	mustWriteFile(t, filepath.Join(work, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0o600)

	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			OS:             agentsettings.OSLinux,
			HomeDir:        home,
			WorkspaceRoots: []string{work},
		},
	})

	// Route opt-out: no changes, recorded in NonDefaults.
	rep, err := u.PlanDetails(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			agentsettings.ConfigClaudeInstructionsRoute: agentsettings.RouteOff,
		},
	})
	if err != nil {
		t.Fatalf("PlanDetails(off): %v", err)
	}
	if len(rep.Plan.Changes) != 0 {
		t.Fatalf("opt-out should produce 0 changes, got %+v", rep.Plan.Changes)
	}
	if !slices.Contains(rep.Plan.NonDefaults, agentsettings.ConfigClaudeInstructionsRoute) {
		t.Fatalf("NonDefaults = %v, want %s", rep.Plan.NonDefaults, agentsettings.ConfigClaudeInstructionsRoute)
	}

	// Parent import removal opt-out: only Claude home settings change, CLAUDE.md untouched.
	rep2, err := u.PlanDetails(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			agentsettings.ConfigClaudeRemoveParentImport: "false",
		},
	})
	if err != nil {
		t.Fatalf("PlanDetails(remove=false): %v", err)
	}
	if !slices.Contains(rep2.Plan.NonDefaults, agentsettings.ConfigClaudeRemoveParentImport) {
		t.Fatalf("NonDefaults = %v, want %s", rep2.Plan.NonDefaults, agentsettings.ConfigClaudeRemoveParentImport)
	}
	for _, ch := range rep2.Plan.Changes {
		if filepath.Base(ch.Target) == agentsettings.ClaudeMDFilename {
			t.Fatalf("CLAUDE.md should not be changed when remove_parent_agents_import=false")
		}
	}

	// Invalid config values fail closed.
	for _, cfg := range []map[contract.ConfigKey]string{
		{agentsettings.ConfigClaudeInstructionsRoute: "bogus"},
		{agentsettings.ConfigClaudeRemoveParentImport: "maybe"},
	} {
		if _, err := u.Plan(ctx, contract.Inputs{Config: cfg}); !errors.Is(err, agentsettings.ErrInvalidConfig) {
			t.Fatalf("cfg=%v: err=%v, want ErrInvalidConfig", cfg, err)
		}
	}
}

func TestCorruptSettingsAndSymlinkFailClosed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cases := []struct {
		name    string
		content string
		wantErr error
	}{
		{name: "invalid JSON", content: "{not json", wantErr: agentsettings.ErrInvalidSettingsJSON},
		{name: "top-level array", content: "[1, 2]", wantErr: agentsettings.ErrInvalidSettingsJSON},
		{name: "trailing JSON", content: "{}{}", wantErr: agentsettings.ErrInvalidSettingsJSON},
		{name: "pluginConfigs not object", content: `{"pluginConfigs":"oops"}`, wantErr: agentsettings.ErrInvalidSettingsShape},
		{name: "options not object", content: `{"pluginConfigs":{"cc-plugin-agents-md@builtin":{"options":[]}}}`, wantErr: agentsettings.ErrInvalidSettingsShape},
		{name: "instructionFiles not string", content: `{"pluginConfigs":{"cc-plugin-agents-md@builtin":{"options":{"instructionFiles":123}}}}`, wantErr: agentsettings.ErrInvalidSettingsShape},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			mustWriteFile(t, filepath.Join(home, ".claude", "settings.json"), []byte(tc.content), 0o600)
			u := agentsettings.New(agentsettings.Options{
				Discovery: agentsettings.DiscoveryOptions{OS: agentsettings.OSLinux, HomeDir: home},
			})
			_, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Plan err = %v, want %v", err, tc.wantErr)
			}
		})
	}

	t.Run("symlink settings.json refused", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		home := filepath.Join(base, "account")
		mustMkdirAll(t, filepath.Join(home, ".claude"))
		realFile := filepath.Join(base, "real.json")
		mustWriteFile(t, realFile, []byte("{}\n"), 0o600)
		if err := os.Symlink(realFile, filepath.Join(home, ".claude", "settings.json")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		u := agentsettings.New(agentsettings.Options{
			Discovery: agentsettings.DiscoveryOptions{OS: agentsettings.OSLinux, HomeDir: home},
		})
		if _, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{}}); !errors.Is(err, agentsettings.ErrSymlinkTarget) {
			t.Fatalf("Plan on symlink err = %v, want ErrSymlinkTarget", err)
		}
	})
}

func TestRevertFailClosedOnMissingOrCorruptBackup(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	home := t.TempDir()
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	mustWriteFile(t, settingsPath, []byte("{}\n"), 0o600)

	backups := agentsettings.NewMemoryBackupStore()
	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{OS: agentsettings.OSLinux, HomeDir: home},
		Backups:   backups,
	})
	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	tx := newDiskTx(desc, backups)

	// Missing backup.
	missingReceipt := contract.Receipt{
		RunID: "run-1",
		Unit:  contract.UnitAgentSettings,
		Changes: []contract.AppliedChange{
			{
				Change: contract.Change{
					Target: settingsPath,
					Action: contract.ActionReplace,
					Before: sha256Hex([]byte("{}\n")),
					After:  sha256Hex([]byte(`{"x":1}`)),
				},
				Backup: "nonexistent-ref",
			},
		},
	}
	if err := u.Revert(ctx, tx, missingReceipt); !errors.Is(err, agentsettings.ErrBackupMissing) {
		t.Fatalf("Revert missing backup err = %v, want ErrBackupMissing", err)
	}

	// Tampered backup digest mismatch.
	backups.Save("corrupt-ref", agentsettings.BackupEntry{Data: []byte("tampered"), Perm: 0o600})
	corruptReceipt := contract.Receipt{
		RunID: "run-2",
		Unit:  contract.UnitAgentSettings,
		Changes: []contract.AppliedChange{
			{
				Change: contract.Change{
					Target: settingsPath,
					Action: contract.ActionReplace,
					Before: sha256Hex([]byte("{}\n")),
					After:  sha256Hex([]byte(`{"x":1}`)),
				},
				Backup: "corrupt-ref",
			},
		},
	}
	if err := u.Revert(ctx, tx, corruptReceipt); !errors.Is(err, agentsettings.ErrBackupMismatch) {
		t.Fatalf("Revert corrupt backup err = %v, want ErrBackupMismatch", err)
	}
}
