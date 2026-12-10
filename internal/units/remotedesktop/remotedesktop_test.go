package remotedesktop_test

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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/remotedesktop"
)

const (
	sampleLinuxServerCfg = `# NoMachine server configuration (pilot baseline)
ServerName "acme-ws-001"
CreateDisplay 1
#EnableLockScreen 0
AcceptedAuthenticationMethods all
`
	sampleLinuxNodeCfg = `# NoMachine node configuration (pilot baseline)
EnableScreenBlanking 0
EnableScreenBlankingEffect 1
AudioInterface pulseaudio
`
	sampleMacOSServerCfg = `# NoMachine macOS server configuration
ServerName "acme-mac-001"
#CreateDisplay 0
EnableLockScreen 0
`
	sampleMacOSNodeCfg = `# NoMachine macOS node configuration
#EnableScreenBlanking 0
EnableScreenBlankingEffect 1
`
	samplePAMSafe = `#%PAM-1.0
auth    include common-auth
account include common-account
session include common-session
# -session optional pam_gnome_keyring.so auto_start
`
	samplePAMAutoStart = `#%PAM-1.0
auth     include  common-auth
account  include  common-account
session  include  common-session
-session optional pam_gnome_keyring.so auto_start
`
)

func seedFile(t *testing.T, root, absPath string, content []byte, perm fs.FileMode) {
	t.Helper()
	full := filepath.Join(root, filepath.Clean(absPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, content, perm); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func seedParentDirs(t *testing.T, root string, paths remotedesktop.ConfigPaths) {
	t.Helper()
	for _, p := range []string{paths.ServerCfg, paths.NodeCfg, paths.SnapshotFile} {
		if p == "" {
			continue
		}
		dir := filepath.Join(root, filepath.Dir(filepath.Clean(p)))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
}

func readFileOrMissing(t *testing.T, root, absPath string) ([]byte, bool) {
	t.Helper()
	full := filepath.Join(root, filepath.Clean(absPath))
	data, err := os.ReadFile(full) //nolint:gosec // test fixture rooted under t.TempDir()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("read %s: %v", full, err)
	}
	return data, true
}

type testEngineEnv struct {
	engine     *engine.Engine
	table      *platformtest.ProcessTable
	cont       *platformtest.Containment
	sink       *contracttest.FakeSink
	self       platform.ProcessIdentity
	journalDir string
	hostLock   string
	root       string
}

func newTestEngineEnv(t *testing.T, root string) *testEngineEnv {
	t.Helper()
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil { //nolint:gosec // private directory needs execute bit
		t.Fatalf("chmod temp base: %v", err)
	}
	if platform.CheckTrustedAncestors(base) != nil {
		privRoot, err := os.MkdirTemp("/tmp", "wskit-rd-test-*")
		if err != nil {
			t.Fatalf("mkdtemp /tmp: %v", err)
		}
		if err := os.Chmod(privRoot, 0o700); err != nil { //nolint:gosec // private directory needs execute bit
			t.Fatalf("chmod privRoot: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(privRoot) })
		base = privRoot
	}

	journalDir := filepath.Join(base, "journal")
	lockDir := filepath.Join(base, "lock")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatalf("mkdir lockDir: %v", err)
	}
	hostLock := filepath.Join(lockDir, "host.lock")

	table := platformtest.NewProcessTable("boot-1")
	cont := platformtest.NewContainment(table)
	sink := contracttest.NewFakeSink(128)
	self := table.Spawn()
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    hostLock,
		Root:        root,
		Scope:       contract.ScopeUser, // non-root test root journal (TSK-024 root admission)
		Containment: cont,
		Inspector:   table.Inspector(self),
		Sink:        sink,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	return &testEngineEnv{
		engine:     eng,
		table:      table,
		cont:       cont,
		sink:       sink,
		self:       self,
		journalDir: journalDir,
		hostLock:   hostLock,
		root:       root,
	}
}

func (env *testEngineEnv) newEngineWithFault(t *testing.T, fault engine.FaultFunc) (*engine.Engine, platform.ProcessIdentity) {
	t.Helper()
	execID := env.table.Spawn()
	eng, err := engine.New(engine.Options{
		JournalDir:  env.journalDir,
		HostLock:    env.hostLock,
		Root:        env.root,
		Scope:       contract.ScopeUser, // non-root test root journal (TSK-024 root admission)
		Containment: env.cont,
		Inspector:   env.table.Inspector(execID),
		Fault:       fault,
	})
	if err != nil {
		t.Fatalf("engine.New with fault: %v", err)
	}
	return eng, execID
}

// revertTxUnit adapts remotedesktop.Unit.Revert so the production engine
// executes Revert as a full durable transaction (manifest backup, intent,
// containment, verification, receipt, and Resume recovery on crash).
type revertTxUnit struct {
	inner   *remotedesktop.Unit
	receipt contract.Receipt
	root    string
	want    map[string][]byte
}

func (r *revertTxUnit) ID() contract.UnitID { return r.inner.ID() }

func (r *revertTxUnit) Describe(ctx context.Context) (contract.Description, error) {
	return r.inner.Describe(ctx)
}

func (r *revertTxUnit) Plan(_ context.Context, _ contract.Inputs) (contract.Plan, error) {
	return contract.Plan{
		ID:          "plan-revert-remote-desktop",
		Unit:        r.inner.ID(),
		Digest:      r.receipt.PlanDigest,
		Changes:     []contract.Change{},
		NonDefaults: []contract.ConfigKey{},
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}, nil
}

func (r *revertTxUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return r.inner.Revert(ctx, tx, r.receipt)
}

func (r *revertTxUnit) Verify(_ context.Context, _ contract.Plan) (contract.Result, error) {
	checks := make([]contract.CheckResult, 0, len(r.want))
	outcome := contract.OutcomeVerified
	for path, wantBytes := range r.want {
		got, err := os.ReadFile(filepath.Join(r.root, filepath.Clean(path))) //nolint:gosec // test root path
		ok := err == nil && bytes.Equal(got, wantBytes)
		if !ok {
			outcome = contract.OutcomeFailed
		}
		checks = append(checks, contract.CheckResult{
			Name:   contract.CheckName("restored:" + filepath.Base(path)),
			OK:     ok,
			Detail: "restored bytes match pre-apply content",
		})
	}
	return contract.Result{Unit: r.inner.ID(), Outcome: outcome, Checks: checks}, nil
}

func (r *revertTxUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }

func (r *revertTxUnit) Status(ctx context.Context) (contract.Status, error) {
	return r.inner.Status(ctx)
}

// customOwnerInspector wraps FSInspector to simulate existing files owned by a
// distinct UID/GID (such as root/nx) in unit tests running unprivileged.
type customOwnerInspector struct {
	*remotedesktop.FSInspector
	owners map[string]contract.Owner
}

func (c *customOwnerInspector) ReadFile(ctx context.Context, path string) (remotedesktop.FileInfo, error) {
	fi, err := c.FSInspector.ReadFile(ctx, path)
	if err != nil {
		return fi, err
	}
	if fi.Exists {
		if own, ok := c.owners[path]; ok {
			fi.Owner = own
		}
	}
	return fi, nil
}

func TestContractUnit(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	paths := remotedesktop.DefaultLinuxPaths()
	seedParentDirs(t, root, paths)
	seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
	seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

	u, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	contracttest.TestUnit(t, u)
}

func TestRegistryDefaultsAndSources(t *testing.T) {
	t.Parallel()

	defs, err := remotedesktop.LoadDefaults()
	if err != nil {
		t.Fatalf("LoadDefaults: %v", err)
	}
	if defs.Mode != remotedesktop.ModePhysical {
		t.Errorf("default mode = %q, want %q", defs.Mode, remotedesktop.ModePhysical)
	}
	if defs.HeadlessMode != remotedesktop.ModeVirtual {
		t.Errorf("headless default mode = %q, want %q", defs.HeadlessMode, remotedesktop.ModeVirtual)
	}
	if !defs.PrivacyWork {
		t.Error("privacy_work = false, want true")
	}
	if defs.PrivacyPersonal {
		t.Error("privacy_personal = true, want false")
	}
	if !defs.ScreenBlanking {
		t.Error("screen_blanking = false, want true")
	}
	if defs.ScreenBlankingEffect {
		t.Error("screen_blanking_effect = true, want false (plain blank, no fade loop)")
	}
	if !defs.LockOnDisconnect {
		t.Error("lock_on_disconnect = false, want true")
	}
	if defs.Activate != remotedesktop.ActivationRestart {
		t.Errorf("default activate = %q, want %q", defs.Activate, remotedesktop.ActivationRestart)
	}

	srcs, err := remotedesktop.LoadSources()
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	urls := map[string]bool{}
	covered := map[string]bool{}
	for _, s := range srcs {
		urls[s.URL] = true
		for _, setting := range s.Settings {
			covered[setting] = true
		}
	}
	for _, wantURL := range []string{
		"https://support.apple.com/en-sg/guide/mac-help/mh14066/mac",
		"https://support.apple.com/guide/mac-help/mchl1883115d/mac",
		"https://kb.nomachine.com/AR07M00851",
	} {
		if !urls[wantURL] {
			t.Errorf("registry/sources.toml missing expected primary source URL %s", wantURL)
		}
	}
	for _, key := range []string{string(remotedesktop.KeyMode), string(remotedesktop.KeyPrivacy)} {
		if !covered[key] {
			t.Errorf("registry/sources.toml has no source entry covering %s", key)
		}
	}
}

func TestAC1ModePerOSAndDefaults(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name               string
		platform           remotedesktop.Platform
		osInput            string
		config             map[contract.ConfigKey]string
		nomachineInstalled bool
		wantErr            error
		wantErrSubstr      string
		wantMode           remotedesktop.Mode
		wantCreateDisplay  string
		wantWarnings       []string
		wantUnlockSubstr   []string
		wantNonDefaults    []contract.ConfigKey
	}{
		{
			name:              "linux local login defaults to physical",
			platform:          remotedesktop.PlatformLinux,
			osInput:           "linux",
			config:            map[contract.ConfigKey]string{},
			wantMode:          remotedesktop.ModePhysical,
			wantCreateDisplay: "0",
		},
		{
			name:     "linux headless defaults to virtual with warnings and in-session unlock path",
			platform: remotedesktop.PlatformLinux,
			osInput:  "linux",
			config: map[contract.ConfigKey]string{
				remotedesktop.KeyHeadless: "true",
			},
			wantMode:          remotedesktop.ModeVirtual,
			wantCreateDisplay: "1",
			wantWarnings: []string{
				"login keyring stays locked",
				"never also log in locally",
			},
			wantUnlockSubstr: []string{
				"Passwords and Keys (seahorse)",
				"gnome-keyring-daemon --unlock",
				"separate shared agent account",
			},
		},
		{
			name:     "linux explicit virtual with headless=true succeeds",
			platform: remotedesktop.PlatformLinux,
			osInput:  "linux",
			config: map[contract.ConfigKey]string{
				remotedesktop.KeyHeadless: "true",
				remotedesktop.KeyMode:     "virtual",
			},
			wantMode:          remotedesktop.ModeVirtual,
			wantCreateDisplay: "1",
			wantWarnings: []string{
				"login keyring stays locked",
				"never also log in locally",
			},
			wantUnlockSubstr: []string{"Passwords and Keys"},
		},
		{
			name:     "linux virtual without headless flag is rejected",
			platform: remotedesktop.PlatformLinux,
			osInput:  "linux",
			config: map[contract.ConfigKey]string{
				remotedesktop.KeyMode: "virtual",
			},
			wantErr:       remotedesktop.ErrVirtualRequiresHeadless,
			wantErrSubstr: "remote_desktop.headless=true",
		},
		{
			name:     "linux virtual with headless=false is rejected",
			platform: remotedesktop.PlatformLinux,
			osInput:  "linux",
			config: map[contract.ConfigKey]string{
				remotedesktop.KeyHeadless: "false",
				remotedesktop.KeyMode:     "virtual",
			},
			wantErr:       remotedesktop.ErrVirtualRequiresHeadless,
			wantErrSubstr: "headless Linux host",
		},
		{
			name:     "linux explicit physical on headless overrides default",
			platform: remotedesktop.PlatformLinux,
			osInput:  "linux",
			config: map[contract.ConfigKey]string{
				remotedesktop.KeyHeadless: "true",
				remotedesktop.KeyMode:     "physical",
			},
			wantMode:          remotedesktop.ModePhysical,
			wantCreateDisplay: "0",
			wantNonDefaults:   []contract.ConfigKey{remotedesktop.KeyMode},
		},
		{
			name:               "macos defaults to physical with NoMachine",
			platform:           remotedesktop.PlatformMacOS,
			osInput:            "macos",
			config:             map[contract.ConfigKey]string{},
			nomachineInstalled: true,
			wantMode:           remotedesktop.ModePhysical,
			wantCreateDisplay:  "0",
		},
		{
			name:               "macos headless still defaults to physical",
			platform:           remotedesktop.PlatformMacOS,
			osInput:            "macos",
			config:             map[contract.ConfigKey]string{remotedesktop.KeyHeadless: "true"},
			nomachineInstalled: true,
			wantMode:           remotedesktop.ModePhysical,
			wantCreateDisplay:  "0",
		},
		{
			name:          "macos virtual mode refused with reason",
			platform:      remotedesktop.PlatformMacOS,
			osInput:       "macos",
			config:        map[contract.ConfigKey]string{remotedesktop.KeyMode: "virtual"},
			wantErr:       remotedesktop.ErrVirtualUnsupportedOnMacOS,
			wantErrSubstr: "macOS Screen Sharing and NoMachine always share the physical console session",
		},
		{
			name:     "macos virtual mode refused even with headless=true",
			platform: remotedesktop.PlatformMacOS,
			osInput:  "macos",
			config: map[contract.ConfigKey]string{
				remotedesktop.KeyHeadless: "true",
				remotedesktop.KeyMode:     "virtual",
			},
			wantErr:       remotedesktop.ErrVirtualUnsupportedOnMacOS,
			wantErrSubstr: "physical console session",
		},
		{
			name:          "darwin alias virtual mode also refused",
			platform:      remotedesktop.PlatformMacOS,
			osInput:       "darwin",
			config:        map[contract.ConfigKey]string{remotedesktop.KeyMode: "virtual"},
			wantErr:       remotedesktop.ErrVirtualUnsupportedOnMacOS,
			wantErrSubstr: "physical console session",
		},
		{
			name:          "invalid mode rejected",
			platform:      remotedesktop.PlatformLinux,
			osInput:       "linux",
			config:        map[contract.ConfigKey]string{remotedesktop.KeyMode: "headless"},
			wantErr:       remotedesktop.ErrInvalidConfig,
			wantErrSubstr: "physical or virtual",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if tc.platform == remotedesktop.PlatformLinux {
				p := remotedesktop.DefaultLinuxPaths()
				seedParentDirs(t, root, p)
				seedFile(t, root, p.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
				seedFile(t, root, p.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)
			} else if tc.nomachineInstalled {
				p := remotedesktop.DefaultMacOSPaths()
				seedParentDirs(t, root, p)
				seedFile(t, root, p.ServerCfg, []byte(sampleMacOSServerCfg), 0o644)
				seedFile(t, root, p.NodeCfg, []byte(sampleMacOSNodeCfg), 0o644)
			}

			insp := &remotedesktop.FSInspector{
				Root:          root,
				DisplayServer: remotedesktop.DisplayServerWayland,
				ScreenSharing: remotedesktop.ScreenSharingState{
					Observed:             true,
					ScreenSharingEnabled: true,
					AppleSilicon:         true,
					MacOSMajorVersion:    15,
					NoMachineInstalled:   tc.nomachineInstalled,
				},
			}
			u, err := remotedesktop.New(remotedesktop.Options{
				Platform:  tc.platform,
				Inspector: insp,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			detail, err := u.PlanDetail(context.Background(), contract.Inputs{
				Config:   tc.config,
				Platform: contract.PlatformFacts{OS: tc.osInput, Arch: "arm64", OSVersion: "15.0"},
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("PlanDetail err = %v, want %v", err, tc.wantErr)
				}
				if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("PlanDetail unexpected error: %v", err)
			}
			if detail.Settings.Mode != tc.wantMode {
				t.Errorf("mode = %q, want %q", detail.Settings.Mode, tc.wantMode)
			}
			if !slices.Equal(detail.Plan.NonDefaults, tc.wantNonDefaults) {
				t.Errorf("NonDefaults = %v, want %v", detail.Plan.NonDefaults, tc.wantNonDefaults)
			}
			for _, substr := range tc.wantWarnings {
				if !strings.Contains(detail.Text, substr) {
					t.Errorf("plan text missing warning %q:\n%s", substr, detail.Text)
				}
			}
			for _, substr := range tc.wantUnlockSubstr {
				if !strings.Contains(detail.UnlockPath, substr) || !strings.Contains(detail.Text, substr) {
					t.Errorf("unlock path missing %q: %q", substr, detail.UnlockPath)
				}
			}

			// Verify generated server.cfg directive through real engine.
			if tc.wantCreateDisplay != "" {
				env := newTestEngineEnv(t, root)
				plan, err := env.engine.Plan(context.Background(), u, contract.Inputs{
					Config:   tc.config,
					Platform: contract.PlatformFacts{OS: tc.osInput, Arch: "arm64", OSVersion: "15.0"},
				})
				if err != nil {
					t.Fatalf("eng.Plan: %v", err)
				}
				if err := env.engine.Apply(context.Background(), u, plan); err != nil {
					t.Fatalf("eng.Apply: %v", err)
				}
				serverPath := remotedesktop.DefaultLinuxPaths().ServerCfg
				if tc.platform == remotedesktop.PlatformMacOS {
					serverPath = remotedesktop.DefaultMacOSPaths().ServerCfg
				}
				got, ok := readFileOrMissing(t, root, serverPath)
				if !ok {
					t.Fatalf("expected %s to exist after Apply", serverPath)
				}
				parsed := remotedesktop.ParseDirectives(string(got))
				if vals := parsed[remotedesktop.DirectiveCreateDisplay]; !slices.Equal(vals, []string{tc.wantCreateDisplay}) {
					t.Errorf("CreateDisplay = %v, want [%s]\nfile:\n%s", vals, tc.wantCreateDisplay, string(got))
				}
			}
		})
	}
}

func TestAC2SingleKeyringSessionConfigAndPAMCheck(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	paths := remotedesktop.DefaultLinuxPaths()
	seedParentDirs(t, root, paths)
	seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
	seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)
	seedFile(t, root, paths.PAMFile, []byte(samplePAMSafe), 0o644)

	insp := &remotedesktop.FSInspector{
		Root:          root,
		DisplayServer: remotedesktop.DisplayServerWayland,
		SessionHealth: remotedesktop.SessionHealth{
			Observed:                    true,
			SharedConsoleSession:        true,
			DesktopSessions:             1,
			AudioStacks:                 1,
			KeyringDaemons:              1,
			KeyringUnlocked:             true,
			ScreenBlanked:               true,
			ScreenLockedAfterDisconnect: true,
		},
	}
	u, err := remotedesktop.New(remotedesktop.Options{
		Platform:  remotedesktop.PlatformLinux,
		Inspector: insp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	env := newTestEngineEnv(t, root)
	in := contract.Inputs{
		Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	}
	plan, err := env.engine.Plan(context.Background(), u, in)
	if err != nil {
		t.Fatalf("eng.Plan: %v", err)
	}
	if err := env.engine.Apply(context.Background(), u, plan); err != nil {
		t.Fatalf("eng.Apply: %v", err)
	}

	// Confirm node.cfg does NOT emit an unsupported UserScriptBeforeSessionStart hook.
	nodeBytes, ok := readFileOrMissing(t, root, paths.NodeCfg)
	if !ok {
		t.Fatal("node.cfg missing after Apply")
	}
	if strings.Contains(string(nodeBytes), "UserScriptBeforeSessionStart") {
		t.Errorf("node.cfg unexpectedly sets UserScriptBeforeSessionStart:\n%s", string(nodeBytes))
	}

	// Verify passes when CreateDisplay 0, safe PAM and 1 gnome-keyring-daemon hold.
	rep, err := u.VerifyDetail(context.Background(), plan)
	if err != nil {
		t.Fatalf("VerifyDetail: %v", err)
	}
	if rep.Result.Outcome != contract.OutcomeVerified || !rep.FilesOK || !rep.Activated || !rep.LiveObserved {
		t.Fatalf("unexpected healthy verify report: %+v", rep)
	}

	// If /etc/pam.d/nx enables pam_gnome_keyring.so auto_start, Verify must fail.
	seedFile(t, root, paths.PAMFile, []byte(samplePAMAutoStart), 0o644)
	pamBad, err := u.VerifyDetail(context.Background(), plan)
	if err != nil {
		t.Fatalf("VerifyDetail with PAM auto_start: %v", err)
	}
	if pamBad.Result.Outcome != contract.OutcomeFailed || pamBad.FilesOK {
		t.Fatalf("expected failure when /etc/pam.d/nx enables pam_gnome_keyring.so auto_start, got %+v", pamBad)
	}

	// Restore safe PAM, then simulate 2 running gnome-keyring-daemon processes.
	seedFile(t, root, paths.PAMFile, []byte(samplePAMSafe), 0o644)
	insp.SessionHealth.KeyringDaemons = 2
	dupBad, err := u.VerifyDetail(context.Background(), plan)
	if err != nil {
		t.Fatalf("VerifyDetail with duplicate keyring daemons: %v", err)
	}
	if dupBad.Result.Outcome != contract.OutcomeFailed {
		t.Fatalf("expected failure when 2 keyring daemons run, got %+v", dupBad)
	}
}

func TestAC3ActivationHandoverAndObservationCategories(t *testing.T) {
	t.Parallel()

	t.Run("restart activation runs nxserver --restart inside engine containment", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

		u, err := remotedesktop.New(remotedesktop.Options{
			Platform: remotedesktop.PlatformLinux,
			Root:     root,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		env := newTestEngineEnv(t, root)
		in := contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		}
		plan, err := env.engine.Plan(context.Background(), u, in)
		if err != nil {
			t.Fatalf("eng.Plan: %v", err)
		}
		if err := env.engine.Apply(context.Background(), u, plan); err != nil {
			t.Fatalf("eng.Apply: %v", err)
		}

		launched := env.cont.Launched()
		wantArgv := []string{paths.NXServerBin, "--restart"}
		foundRestart := false
		for _, spec := range launched {
			if slices.Equal(spec.Argv, wantArgv) {
				foundRestart = true
			}
		}
		if !foundRestart {
			t.Fatalf("expected %v to be launched in containment, got %+v", wantArgv, launched)
		}

		// With unobserved SessionHealth, VerifyDetail must mark FilesOK=true,
		// Activated=true, LiveObserved=false and tag the health check [unavailable].
		rep, err := u.VerifyDetail(context.Background(), plan)
		if err != nil {
			t.Fatalf("VerifyDetail: %v", err)
		}
		if !rep.FilesOK || !rep.Activated || rep.LiveObserved {
			t.Errorf("unexpected category summary: FilesOK=%t Activated=%t LiveObserved=%t", rep.FilesOK, rep.Activated, rep.LiveObserved)
		}
		var sawUnavailable bool
		for _, dc := range rep.Checks {
			if dc.Result.Name == remotedesktop.CheckSessionHealth &&
				dc.Category == remotedesktop.CheckCategoryUnavailable &&
				strings.HasPrefix(dc.Result.Detail, "[unavailable] ") {
				sawUnavailable = true
			}
		}
		if !sawUnavailable {
			t.Errorf("expected CheckSessionHealth to be categorised unavailable, got %+v", rep.Checks)
		}
	})

	t.Run("handover activation keeps applied files through production engine without rollback", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

		insp := &remotedesktop.FSInspector{Root: root, DisplayServer: remotedesktop.DisplayServerWayland}
		u, err := remotedesktop.New(remotedesktop.Options{
			Platform:  remotedesktop.PlatformLinux,
			Inspector: insp,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		in := contract.Inputs{
			Config: map[contract.ConfigKey]string{
				remotedesktop.KeyProfile:  "work",
				remotedesktop.KeyActivate: "handover",
			},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		}
		env := newTestEngineEnv(t, root)
		plan, err := env.engine.Plan(context.Background(), u, in)
		if err != nil {
			t.Fatalf("eng.Plan: %v", err)
		}
		if len(plan.Warnings) == 0 || len(plan.Handovers) == 0 {
			t.Fatalf("standard contract.Plan must carry warnings and handovers before approval: warnings=%v handovers=%v", plan.Warnings, plan.Handovers)
		}
		sawHandoverPlan := false
		for _, h := range plan.Handovers {
			if strings.Contains(h, "sudo /etc/NX/nxserver --restart") {
				sawHandoverPlan = true
			}
		}
		if !sawHandoverPlan {
			t.Errorf("contract.Plan.Handovers missing restart command: %v", plan.Handovers)
		}

		// Apply through the real production engine: Verify must NOT fail the
		// transaction or roll back the newly written configuration files.
		if err := env.engine.Apply(context.Background(), u, plan); err != nil {
			t.Fatalf("eng.Apply handover unexpectedly failed/rolled back: %v", err)
		}
		if len(env.cont.Launched()) != 0 {
			t.Errorf("handover mode must not launch nxserver --restart, launched %+v", env.cont.Launched())
		}
		sawHandoverEvent := false
		for _, ev := range env.sink.Events() {
			if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, "/etc/NX/nxserver --restart") {
				sawHandoverEvent = true
			}
		}
		if !sawHandoverEvent {
			t.Errorf("expected EventHandover in engine sink, got %+v", env.sink.Events())
		}

		// Verify the newly written configuration files stayed on disk (not rolled back).
		gotServer, ok := readFileOrMissing(t, root, paths.ServerCfg)
		if !ok {
			t.Fatal("server.cfg missing after handover apply")
		}
		if mismatches := remotedesktop.VerifyDirectives(string(gotServer), []remotedesktop.Directive{
			{Key: remotedesktop.DirectiveCreateDisplay, Value: "0"},
			{Key: remotedesktop.DirectiveEnableLockScreen, Value: "1"},
		}); len(mismatches) != 0 {
			t.Fatalf("server.cfg was rolled back or missing directives: %v", mismatches)
		}
		gotNode, ok := readFileOrMissing(t, root, paths.NodeCfg)
		if !ok {
			t.Fatal("node.cfg missing after handover apply")
		}
		if mismatches := remotedesktop.VerifyDirectives(string(gotNode), []remotedesktop.Directive{
			{Key: remotedesktop.DirectiveEnableScreenBlanking, Value: "1"},
			{Key: remotedesktop.DirectiveEnableScreenBlankingEffect, Value: "0"},
		}); len(mismatches) != 0 {
			t.Fatalf("node.cfg was rolled back or missing directives: %v", mismatches)
		}

		// VerifyDetail must keep OutcomeVerified (so engine commits) while
		// explicitly marking Activated=false and ActivationPending=true.
		repBefore, err := u.VerifyDetail(context.Background(), plan)
		if err != nil {
			t.Fatalf("VerifyDetail before restart: %v", err)
		}
		if repBefore.Result.Outcome != contract.OutcomeVerified || !repBefore.FilesOK || repBefore.Activated || !repBefore.ActivationPending {
			t.Fatalf("unexpected handover VerifyDetail before restart: %+v", repBefore)
		}
		var sawHandoverCheck bool
		for _, dc := range repBefore.Checks {
			if dc.Result.Name == remotedesktop.CheckActivation &&
				dc.Category == remotedesktop.CheckCategoryHandover &&
				strings.HasPrefix(dc.Result.Detail, "[handover-pending] ") {
				sawHandoverCheck = true
			}
		}
		if !sawHandoverCheck {
			t.Errorf("expected CheckCategoryHandover on CheckActivation, got %+v", repBefore.Checks)
		}

		// Status reports Applied=true and surfaces the pending restart in Drift.
		stBefore, err := u.Status(context.Background())
		if err != nil {
			t.Fatalf("Status before restart: %v", err)
		}
		if !stBefore.Applied || len(stBefore.Drift) == 0 {
			t.Errorf("Status before restart should report Applied=true with pending activation drift: %+v", stBefore)
		}

		// Once live host confirms server restarted, activation completes.
		insp.SessionHealth.ServerRestarted = true
		repAfter, err := u.VerifyDetail(context.Background(), plan)
		if err != nil {
			t.Fatalf("VerifyDetail after restart: %v", err)
		}
		if repAfter.Result.Outcome != contract.OutcomeVerified || !repAfter.Activated || repAfter.ActivationPending {
			t.Fatalf("Verify should report Activated=true, ActivationPending=false after restart: %+v", repAfter)
		}
		stAfter, err := u.Status(context.Background())
		if err != nil {
			t.Fatalf("Status after restart: %v", err)
		}
		if !stAfter.Applied || len(stAfter.Drift) != 0 {
			t.Errorf("Status after restart should have empty drift: %+v", stAfter)
		}
	})

	t.Run("restart activation mode still fails Verify when server restart never ran", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

		u, err := remotedesktop.New(remotedesktop.Options{
			Platform: remotedesktop.PlatformLinux,
			Root:     root,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		detail, err := u.PlanDetail(context.Background(), contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		})
		if err != nil {
			t.Fatalf("PlanDetail: %v", err)
		}
		// Write files without running Apply (so restart did not run).
		seedFile(t, root, paths.ServerCfg, []byte(remotedesktop.ApplyDirectives(sampleLinuxServerCfg, remotedesktop.ServerDirectives(detail.Settings))), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(remotedesktop.ApplyDirectives(sampleLinuxNodeCfg, remotedesktop.NodeDirectives(detail.Settings))), 0o644)

		rep, err := u.VerifyDetail(context.Background(), detail.Plan)
		if err != nil {
			t.Fatalf("VerifyDetail: %v", err)
		}
		if rep.Result.Outcome != contract.OutcomeFailed || !rep.FilesOK || rep.Activated || rep.ActivationPending {
			t.Fatalf("restart mode without restart must fail Verify: %+v", rep)
		}
	})

	t.Run("macos Screen Sharing never reports success when unknown or disabled", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			state       remotedesktop.ScreenSharingState
			wantOutcome contract.Outcome
			wantPrefix  string
		}{
			{
				name: "unknown Screen Sharing state fails closed",
				state: remotedesktop.ScreenSharingState{
					Observed: false,
				},
				wantOutcome: contract.OutcomeFailed,
				wantPrefix:  "[unavailable] ",
			},
			{
				name: "disabled Screen Sharing and Remote Management fails closed",
				state: remotedesktop.ScreenSharingState{
					Observed:                true,
					ScreenSharingEnabled:    false,
					RemoteManagementEnabled: false,
				},
				wantOutcome: contract.OutcomeFailed,
				wantPrefix:  "[observed] ",
			},
			{
				name: "enabled Screen Sharing observed passes with recorded gaps",
				state: remotedesktop.ScreenSharingState{
					Observed:             true,
					ScreenSharingEnabled: true,
					AppleSilicon:         true,
					MacOSMajorVersion:    15,
				},
				wantOutcome: contract.OutcomeVerified,
				wantPrefix:  "[observed] ",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				insp := &remotedesktop.FSInspector{
					Root:          root,
					ScreenSharing: tc.state,
				}
				u, err := remotedesktop.New(remotedesktop.Options{
					Platform:  remotedesktop.PlatformMacOS,
					Inspector: insp,
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				detail, err := u.PlanDetail(context.Background(), contract.Inputs{
					Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
					Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "15.2"},
				})
				if err != nil {
					t.Fatalf("PlanDetail: %v", err)
				}
				rep, err := u.VerifyDetail(context.Background(), detail.Plan)
				if err != nil {
					t.Fatalf("VerifyDetail: %v", err)
				}
				if rep.Result.Outcome != tc.wantOutcome {
					t.Errorf("outcome = %q, want %q (checks=%+v)", rep.Result.Outcome, tc.wantOutcome, rep.Checks)
				}
				var ssDetail string
				for _, dc := range rep.Checks {
					if dc.Result.Name == remotedesktop.CheckScreenSharing {
						ssDetail = dc.Result.Detail
					}
				}
				if !strings.HasPrefix(ssDetail, tc.wantPrefix) {
					t.Errorf("CheckScreenSharing detail = %q, want prefix %q", ssDetail, tc.wantPrefix)
				}
			})
		}
	})
}

func TestAC3RevertSafetyInterveningEditsMetadataAndEngineInterrupt(t *testing.T) {
	t.Parallel()

	t.Run("receipt digest mismatch and intervening operator edit fail closed", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		origServer := []byte(sampleLinuxServerCfg)
		origNode := []byte(sampleLinuxNodeCfg)
		seedFile(t, root, paths.ServerCfg, origServer, 0o640)
		seedFile(t, root, paths.NodeCfg, origNode, 0o640)

		u, err := remotedesktop.New(remotedesktop.Options{
			Platform: remotedesktop.PlatformLinux,
			Root:     root,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		env := newTestEngineEnv(t, root)
		in := contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		}
		plan, err := env.engine.Plan(context.Background(), u, in)
		if err != nil {
			t.Fatalf("eng.Plan: %v", err)
		}
		if err := env.engine.Apply(context.Background(), u, plan); err != nil {
			t.Fatalf("eng.Apply: %v", err)
		}

		desc, err := u.Describe(context.Background())
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		ftx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))

		// 1. Mismatched receipt digest must fail closed with ErrRevertDigestMismatch.
		err = u.Revert(context.Background(), ftx, contract.Receipt{
			RunID:      "r-wrong",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: contract.Digest(strings.Repeat("a", 64)),
			Outcome:    contract.OutcomeVerified,
		})
		if !errors.Is(err, remotedesktop.ErrRevertDigestMismatch) {
			t.Fatalf("Revert wrong digest err = %v, want ErrRevertDigestMismatch", err)
		}
		if len(ftx.Changes()) != 0 {
			t.Fatalf("mismatched digest revert mutated %d targets", len(ftx.Changes()))
		}

		// 2. Intervening operator edit on server.cfg must fail closed with
		// ErrInterveningEdit without touching node.cfg or snapshot.json.
		appliedServer, _ := readFileOrMissing(t, root, paths.ServerCfg)
		editedServer := append(bytes.Clone(appliedServer), []byte("# operator custom comment\n")...)
		seedFile(t, root, paths.ServerCfg, editedServer, 0o640)

		err = u.Revert(context.Background(), ftx, contract.Receipt{
			RunID:      "r-edit",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: plan.Digest,
			Outcome:    contract.OutcomeVerified,
		})
		if !errors.Is(err, remotedesktop.ErrInterveningEdit) {
			t.Fatalf("Revert after operator edit err = %v, want ErrInterveningEdit", err)
		}
		if len(ftx.Changes()) != 0 {
			t.Fatalf("intervening-edit revert mutated %d targets", len(ftx.Changes()))
		}
		// Snapshot and operator edit remain intact.
		gotServer, _ := readFileOrMissing(t, root, paths.ServerCfg)
		if !bytes.Equal(gotServer, editedServer) {
			t.Error("operator edit was modified despite ErrInterveningEdit")
		}
		if _, exists := readFileOrMissing(t, root, paths.SnapshotFile); !exists {
			t.Error("snapshot was deleted despite ErrInterveningEdit")
		}
	})

	t.Run("revert preserves original file owner and mode", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o640)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o600)

		wantServerOwner := contract.Owner{UID: 4242, GID: 4343}
		wantNodeOwner := contract.Owner{UID: 5252, GID: 5353}
		insp := &customOwnerInspector{
			FSInspector: &remotedesktop.FSInspector{Root: root},
			owners: map[string]contract.Owner{
				paths.ServerCfg: wantServerOwner,
				paths.NodeCfg:   wantNodeOwner,
			},
		}
		u, err := remotedesktop.New(remotedesktop.Options{
			Platform:  remotedesktop.PlatformLinux,
			Inspector: insp,
			Owner:     &contract.Owner{UID: 9999, GID: 9999},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		desc, err := u.Describe(context.Background())
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}

		// Apply with FakeTx so we can inspect exact Owner & Perm passed to WriteFile.
		applyTx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		if err := u.Apply(context.Background(), applyTx, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		sEntry, ok := applyTx.File(paths.ServerCfg)
		if !ok || sEntry.Owner != wantServerOwner || sEntry.Perm != 0o640 {
			t.Fatalf("Apply server.cfg entry = (%+v, %v), want owner %+v perm 0640", sEntry, ok, wantServerOwner)
		}

		// Revert with FakeTx and verify original owners and modes are restored.
		revTx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		if err := u.Revert(context.Background(), revTx, contract.Receipt{
			RunID:      "r-meta",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: plan.Digest,
			Outcome:    contract.OutcomeVerified,
		}); err != nil {
			t.Fatalf("Revert: %v", err)
		}
		rs, ok := revTx.File(paths.ServerCfg)
		if !ok || rs.Owner != wantServerOwner || rs.Perm != 0o640 || !bytes.Equal(rs.Data, []byte(sampleLinuxServerCfg)) {
			t.Errorf("Revert server.cfg = (owner=%+v perm=%04o), want (owner=%+v perm=0640)", rs.Owner, rs.Perm, wantServerOwner)
		}
		rn, ok := revTx.File(paths.NodeCfg)
		if !ok || rn.Owner != wantNodeOwner || rn.Perm != 0o600 || !bytes.Equal(rn.Data, []byte(sampleLinuxNodeCfg)) {
			t.Errorf("Revert node.cfg = (owner=%+v perm=%04o), want (owner=%+v perm=0600)", rn.Owner, rn.Perm, wantNodeOwner)
		}
	})

	t.Run("production engine interrupted revert and Resume recover across every boundary", func(t *testing.T) {
		t.Parallel()

		type crashSentinel struct{}

		crashCases := []struct {
			name        string
			targetPoint engine.Point
			hitNumber   int
		}{
			{
				name:        "crash after restoring first config file",
				targetPoint: engine.PointMutation,
				hitNumber:   1,
			},
			{
				name:        "crash right after deleting snapshot before durable receipt",
				targetPoint: engine.PointMutation,
				hitNumber:   3, // server.cfg restored (#1), node.cfg restored (#2), snapshot removed (#3)
			},
			{
				name:        "crash after revert returns before durable receipt",
				targetPoint: engine.PointApplied,
				hitNumber:   1,
			},
		}

		for _, cc := range crashCases {
			t.Run(cc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				paths := remotedesktop.DefaultLinuxPaths()
				seedParentDirs(t, root, paths)
				origServer := []byte(sampleLinuxServerCfg)
				origNode := []byte(sampleLinuxNodeCfg)
				seedFile(t, root, paths.ServerCfg, origServer, 0o644)
				seedFile(t, root, paths.NodeCfg, origNode, 0o644)

				u, err := remotedesktop.New(remotedesktop.Options{
					Platform: remotedesktop.PlatformLinux,
					Root:     root,
				})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				env := newTestEngineEnv(t, root)
				in := contract.Inputs{
					Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
					Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
				}
				plan, err := env.engine.Plan(context.Background(), u, in)
				if err != nil {
					t.Fatalf("eng.Plan: %v", err)
				}
				if err := env.engine.Apply(context.Background(), u, plan); err != nil {
					t.Fatalf("eng.Apply: %v", err)
				}

				// Run Revert inside the production engine and crash the process
				// at cc.targetPoint hit #cc.hitNumber.
				revReceipt := contract.Receipt{
					RunID:      "r-apply-1",
					Unit:       contract.UnitRemoteDesktop,
					PlanDigest: plan.Digest,
					Outcome:    contract.OutcomeVerified,
				}
				makeRevertUnit := func() *revertTxUnit {
					fresh, ferr := remotedesktop.New(remotedesktop.Options{
						Platform: remotedesktop.PlatformLinux,
						Root:     root,
					})
					if ferr != nil {
						t.Fatalf("New fresh: %v", ferr)
					}
					return &revertTxUnit{
						inner:   fresh,
						receipt: revReceipt,
						root:    root,
						want: map[string][]byte{
							paths.ServerCfg: origServer,
							paths.NodeCfg:   origNode,
						},
					}
				}

				hits := 0
				crashEng, exec1 := env.newEngineWithFault(t, func(p engine.Point) {
					if p == cc.targetPoint {
						hits++
						if hits == cc.hitNumber {
							panic(crashSentinel{})
						}
					}
				})
				ru1 := makeRevertUnit()
				revPlan, err := crashEng.Plan(context.Background(), ru1, in)
				if err != nil {
					t.Fatalf("crashEng.Plan: %v", err)
				}

				crashed := false
				func() {
					defer func() {
						if r := recover(); r != nil {
							if _, ok := r.(crashSentinel); ok {
								crashed = true
								return
							}
							panic(r)
						}
					}()
					_ = crashEng.Apply(context.Background(), ru1, revPlan)
				}()
				if !crashed {
					t.Fatalf("expected simulated crash at %s hit #%d (hits=%d)", cc.targetPoint, cc.hitNumber, hits)
				}
				env.table.Kill(exec1)

				// Start a second production engine process and call Resume to
				// recover the interrupted revert transaction to durable completion.
				resumeEng, _ := env.newEngineWithFault(t, nil)
				res, err := resumeEng.Resume(context.Background(), func(ctx context.Context, _ contract.UnitID) (contract.Unit, contract.Plan, error) {
					ru2 := makeRevertUnit()
					p2, perr := resumeEng.Plan(ctx, ru2, in)
					return ru2, p2, perr
				}, engine.ResumeOptions{})
				if err != nil {
					t.Fatalf("Resume failed: %v", err)
				}
				if res.Action != engine.ResumeReapplied {
					t.Fatalf("Resume action = %q, want %q", res.Action, engine.ResumeReapplied)
				}

				gotServer, ok := readFileOrMissing(t, root, paths.ServerCfg)
				if !ok || !bytes.Equal(gotServer, origServer) {
					t.Errorf("server.cfg after resumed revert differs:\ngot:\n%q\nwant:\n%q", gotServer, origServer)
				}
				gotNode, ok := readFileOrMissing(t, root, paths.NodeCfg)
				if !ok || !bytes.Equal(gotNode, origNode) {
					t.Errorf("node.cfg after resumed revert differs:\ngot:\n%q\nwant:\n%q", gotNode, origNode)
				}
				if _, exists := readFileOrMissing(t, root, paths.SnapshotFile); exists {
					t.Error("snapshot.json still exists after resumed revert completed")
				}
			})
		}
	})
}

func TestPrivacyNoRawHostValuesInVerifyOrStatus(t *testing.T) {
	t.Parallel()

	sensitiveVal := "/var/custom/operator-secret-marker/local.sh"
	rawCfg := fmt.Sprintf("CreateDisplay %s\nEnableLockScreen 1\n", sensitiveVal)
	issues := remotedesktop.VerifyDirectives(rawCfg, []remotedesktop.Directive{
		{Key: remotedesktop.DirectiveCreateDisplay, Value: "0"},
		{Key: remotedesktop.DirectiveEnableLockScreen, Value: "1"},
	})
	if len(issues) != 1 {
		t.Fatalf("expected 1 mismatch issue, got %v", issues)
	}
	if strings.Contains(issues[0], sensitiveVal) {
		t.Errorf("VerifyDirectives leaked raw host value: %q", issues[0])
	}
	if !strings.Contains(issues[0], remotedesktop.DirectiveCreateDisplay) {
		t.Errorf("VerifyDirectives missing directive name: %q", issues[0])
	}

	// Also verify via Unit.Verify and Unit.Status after tampering on disk.
	root := t.TempDir()
	paths := remotedesktop.DefaultLinuxPaths()
	seedParentDirs(t, root, paths)
	seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
	seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

	u, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	env := newTestEngineEnv(t, root)
	in := contract.Inputs{
		Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	}
	plan, err := env.engine.Plan(context.Background(), u, in)
	if err != nil {
		t.Fatalf("eng.Plan: %v", err)
	}
	if err := env.engine.Apply(context.Background(), u, plan); err != nil {
		t.Fatalf("eng.Apply: %v", err)
	}

	seedFile(t, root, paths.ServerCfg, []byte(rawCfg), 0o644)

	vRes, err := u.Verify(context.Background(), plan)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	for _, ch := range vRes.Checks {
		if strings.Contains(ch.Detail, sensitiveVal) {
			t.Errorf("Verify check %s leaked raw host value: %q", ch.Name, ch.Detail)
		}
	}

	st, err := u.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(st.Drift) == 0 {
		t.Fatal("expected Status.Drift to report CreateDisplay mismatch")
	}
	for _, d := range st.Drift {
		if strings.Contains(d, sensitiveVal) {
			t.Errorf("Status.Drift leaked raw host value: %q", d)
		}
	}
}

// TestAC5LinuxConsoleAndRemoteJourneyWithFakes exercises the full AC-5 journey
// through the real engine with fakes: a person already logged in at the Linux
// desk connects remotely, gets the same physical desktop with no second audio
// stack or keyring daemon, sees the physical screen blank while connected, and
// finds it locked after disconnecting; regressions fail Verify; revert restores
// the earlier configuration files exactly.
func TestAC5LinuxConsoleAndRemoteJourneyWithFakes(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	paths := remotedesktop.DefaultLinuxPaths()
	seedParentDirs(t, root, paths)
	origServer := []byte(sampleLinuxServerCfg)
	origNode := []byte(sampleLinuxNodeCfg)
	seedFile(t, root, paths.ServerCfg, origServer, 0o644)
	seedFile(t, root, paths.NodeCfg, origNode, 0o644)
	seedFile(t, root, paths.PAMFile, []byte(samplePAMSafe), 0o644)

	insp := &remotedesktop.FSInspector{
		Root:          root,
		DisplayServer: remotedesktop.DisplayServerWayland,
		SessionHealth: remotedesktop.SessionHealth{
			Observed:                    true,
			SharedConsoleSession:        true,
			DesktopSessions:             1,
			AudioStacks:                 1,
			KeyringDaemons:              1,
			KeyringUnlocked:             true,
			ScreenBlanked:               true,
			ScreenLockedAfterDisconnect: true,
		},
	}

	u, err := remotedesktop.New(remotedesktop.Options{
		Platform:  remotedesktop.PlatformLinux,
		Inspector: insp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	env := newTestEngineEnv(t, root)
	in := contract.Inputs{
		Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	}

	plan, err := env.engine.Plan(context.Background(), u, in)
	if err != nil {
		t.Fatalf("eng.Plan: %v", err)
	}
	if err := env.engine.Apply(context.Background(), u, plan); err != nil {
		t.Fatalf("eng.Apply: %v", err)
	}

	rep, err := u.VerifyDetail(context.Background(), plan)
	if err != nil {
		t.Fatalf("VerifyDetail healthy journey: %v", err)
	}
	if rep.Result.Outcome != contract.OutcomeVerified || !rep.FilesOK || !rep.Activated || !rep.LiveObserved {
		t.Fatalf("VerifyDetail healthy journey failed: %+v", rep)
	}

	// Simulate the pilot regression: duplicate desktop, duplicate audio stack,
	// duplicate keyring daemon, unblanked screen, unlocked after disconnect.
	insp.SessionHealth = remotedesktop.SessionHealth{
		Observed:                    true,
		SharedConsoleSession:        false,
		DesktopSessions:             2,
		AudioStacks:                 2,
		KeyringDaemons:              2,
		KeyringUnlocked:             false,
		ScreenBlanked:               false,
		ScreenLockedAfterDisconnect: false,
	}
	badRes, err := u.Verify(context.Background(), plan)
	if err != nil {
		t.Fatalf("Verify regression: %v", err)
	}
	if badRes.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify regression outcome = %q, want failed", badRes.Outcome)
	}
	var badDetail string
	for _, ch := range badRes.Checks {
		if ch.Name == remotedesktop.CheckSessionHealth {
			badDetail = ch.Detail
		}
	}
	for _, needle := range []string{
		"[observed]",
		"not sharing the physical console session",
		"2 desktop sessions",
		"2 audio stacks",
		"2 keyring daemons",
		"not blanked",
		"not locked after disconnecting",
	} {
		if !strings.Contains(badDetail, needle) {
			t.Errorf("regression check detail missing %q: %s", needle, badDetail)
		}
	}

	// Revert through real production engine restores original files byte-for-byte.
	ru := &revertTxUnit{
		inner: u,
		receipt: contract.Receipt{
			RunID:      "r-journey",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: plan.Digest,
			Outcome:    contract.OutcomeVerified,
		},
		root: root,
		want: map[string][]byte{
			paths.ServerCfg: origServer,
			paths.NodeCfg:   origNode,
		},
	}
	revPlan, err := env.engine.Plan(context.Background(), ru, in)
	if err != nil {
		t.Fatalf("eng.Plan revert: %v", err)
	}
	if err := env.engine.Apply(context.Background(), ru, revPlan); err != nil {
		t.Fatalf("eng.Apply revert: %v", err)
	}
	gotServer, _ := readFileOrMissing(t, root, paths.ServerCfg)
	gotNode, _ := readFileOrMissing(t, root, paths.NodeCfg)
	if !bytes.Equal(gotServer, origServer) || !bytes.Equal(gotNode, origNode) {
		t.Fatal("journey revert did not restore earlier config files byte-for-byte")
	}
	if _, exists := readFileOrMissing(t, root, paths.SnapshotFile); exists {
		t.Error("snapshot.json still exists after journey revert")
	}
}

func TestDirectiveParserAndEnumDecoding(t *testing.T) {
	t.Parallel()

	t.Run("supersedes duplicate active keys and preserves comments", func(t *testing.T) {
		t.Parallel()
		raw := "# Header comment\nCreateDisplay 1\nServerName \"acme-ws-001\"\nCreateDisplay 1\n#EnableLockScreen 0\n"
		out := remotedesktop.ApplyDirectives(raw, []remotedesktop.Directive{
			{Key: remotedesktop.DirectiveCreateDisplay, Value: "0"},
			{Key: remotedesktop.DirectiveEnableLockScreen, Value: "1"},
		})
		if issues := remotedesktop.VerifyDirectives(out, []remotedesktop.Directive{
			{Key: remotedesktop.DirectiveCreateDisplay, Value: "0"},
			{Key: remotedesktop.DirectiveEnableLockScreen, Value: "1"},
		}); len(issues) > 0 {
			t.Fatalf("VerifyDirectives failed: %v\n%s", issues, out)
		}
		if !strings.Contains(out, "# Header comment\n") || !strings.Contains(out, `ServerName "acme-ws-001"`) {
			t.Errorf("unrelated lines were not preserved:\n%s", out)
		}
	})

	t.Run("mode and activation JSON and text decoding reject null and unknown", func(t *testing.T) {
		t.Parallel()
		var m remotedesktop.Mode
		if err := json.Unmarshal([]byte(`"physical"`), &m); err != nil || m != remotedesktop.ModePhysical {
			t.Errorf("Unmarshal physical = (%q, %v)", m, err)
		}
		if err := json.Unmarshal([]byte(`null`), &m); !errors.Is(err, remotedesktop.ErrInvalidConfig) {
			t.Errorf("Unmarshal null err = %v, want ErrInvalidConfig", err)
		}
		if err := m.UnmarshalText([]byte("shared")); !errors.Is(err, remotedesktop.ErrInvalidConfig) {
			t.Errorf("UnmarshalText shared err = %v, want ErrInvalidConfig", err)
		}

		var a remotedesktop.ActivationMode
		if err := json.Unmarshal([]byte(`"handover"`), &a); err != nil || a != remotedesktop.ActivationHandover {
			t.Errorf("Unmarshal handover = (%q, %v)", a, err)
		}
		if err := json.Unmarshal([]byte(`null`), &a); !errors.Is(err, remotedesktop.ErrInvalidConfig) {
			t.Errorf("Unmarshal activation null err = %v, want ErrInvalidConfig", err)
		}
		if err := a.UnmarshalText([]byte("noop")); !errors.Is(err, remotedesktop.ErrInvalidConfig) {
			t.Errorf("UnmarshalText noop err = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("PAM keyring auto_start detector handles comments and active rules", func(t *testing.T) {
		t.Parallel()
		if remotedesktop.HasPAMKeyringAutoStart(samplePAMSafe) {
			t.Error("expected safe PAM file to report false")
		}
		if !remotedesktop.HasPAMKeyringAutoStart(samplePAMAutoStart) {
			t.Error("expected PAM file with pam_gnome_keyring.so auto_start to report true")
		}
	})
}

func seedProcEntry(t *testing.T, procRoot, pid, comm string, uid int) {
	t.Helper()
	dir := filepath.Join(procRoot, pid)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir proc %s: %v", pid, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o600); err != nil {
		t.Fatalf("write comm %s: %v", pid, err)
	}
	status := "Name:\t" + comm + "\nUid:\t" + strconv.Itoa(uid) + "\t" + strconv.Itoa(uid) + "\t" + strconv.Itoa(uid) + "\t" + strconv.Itoa(uid) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o600); err != nil {
		t.Fatalf("write status %s: %v", pid, err)
	}
}

func TestProcHostDaemonCountInspector(t *testing.T) {
	t.Parallel()

	targetUID := 1001

	t.Run("single keyring daemon and single pipewire for target UID passes and ignores other UIDs", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		procRoot := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

		// 15-char Linux TASK_COMM_LEN truncation for target UID + another user's daemon.
		seedProcEntry(t, procRoot, "101", "gnome-keyring-d", targetUID)
		seedProcEntry(t, procRoot, "102", "pipewire", targetUID)
		seedProcEntry(t, procRoot, "201", "gnome-keyring-d", 2002)
		seedProcEntry(t, procRoot, "202", "gnome-keyring-daemon", 2002)
		seedProcEntry(t, procRoot, "203", "pulseaudio", 2002)

		insp := &remotedesktop.FSInspector{
			Root:       root,
			ProcRoot:   procRoot,
			SessionUID: &targetUID,
		}
		h, err := insp.InspectSessionHealth(context.Background())
		if err != nil {
			t.Fatalf("InspectSessionHealth: %v", err)
		}
		if !h.KeyringObserved || h.KeyringDaemons != 1 || !h.AudioObserved || h.AudioStacks != 1 {
			t.Fatalf("unexpected proc inspection result: %+v", h)
		}

		u, err := remotedesktop.New(remotedesktop.Options{
			Platform:  remotedesktop.PlatformLinux,
			Inspector: insp,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		env := newTestEngineEnv(t, root)
		in := contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		}
		plan, err := env.engine.Plan(context.Background(), u, in)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := env.engine.Apply(context.Background(), u, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		rep, err := u.VerifyDetail(context.Background(), plan)
		if err != nil {
			t.Fatalf("VerifyDetail: %v", err)
		}
		if rep.Result.Outcome != contract.OutcomeVerified || rep.LiveObserved {
			t.Fatalf("expected verified with LiveObserved=false (blanking/lock still unobserved): %+v", rep)
		}
		var healthDetail string
		for _, dc := range rep.Checks {
			if dc.Result.Name == remotedesktop.CheckSessionHealth {
				healthDetail = dc.Result.Detail
			}
		}
		if !strings.Contains(healthDetail, "observed 1 keyring daemon(s) and 1 audio stack(s)") {
			t.Errorf("CheckSessionHealth detail missing proc counts: %q", healthDetail)
		}
	})

	t.Run("duplicate gnome-keyring-daemon in proc fails verification immediately", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		procRoot := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

		seedProcEntry(t, procRoot, "301", "gnome-keyring-d", targetUID)
		seedProcEntry(t, procRoot, "302", "gnome-keyring-daemon", targetUID)
		seedProcEntry(t, procRoot, "303", "pipewire", targetUID)

		insp := &remotedesktop.FSInspector{
			Root:       root,
			ProcRoot:   procRoot,
			SessionUID: &targetUID,
		}
		u, err := remotedesktop.New(remotedesktop.Options{
			Platform:  remotedesktop.PlatformLinux,
			Inspector: insp,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		detail, err := u.PlanDetail(context.Background(), contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work", remotedesktop.KeyActivate: "handover"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		})
		if err != nil {
			t.Fatalf("PlanDetail: %v", err)
		}
		seedFile(t, root, paths.ServerCfg, []byte(remotedesktop.ApplyDirectives(sampleLinuxServerCfg, remotedesktop.ServerDirectives(detail.Settings))), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(remotedesktop.ApplyDirectives(sampleLinuxNodeCfg, remotedesktop.NodeDirectives(detail.Settings))), 0o644)

		rep, err := u.VerifyDetail(context.Background(), detail.Plan)
		if err != nil {
			t.Fatalf("VerifyDetail: %v", err)
		}
		if rep.Result.Outcome != contract.OutcomeFailed || !rep.LiveObserved {
			t.Fatalf("duplicate keyring daemon must fail Verify with LiveObserved=true: %+v", rep)
		}
		var sawDup bool
		for _, dc := range rep.Checks {
			if dc.Result.Name == remotedesktop.CheckSessionHealth &&
				!dc.Result.OK &&
				dc.Category == remotedesktop.CheckCategoryObserved &&
				strings.Contains(dc.Result.Detail, "found 2 keyring daemons") {
				sawDup = true
			}
		}
		if !sawDup {
			t.Errorf("expected duplicate keyring failure in CheckSessionHealth, got %+v", rep.Checks)
		}
	})
}

func TestRevertRefusesInterveningMetadataEdits(t *testing.T) {
	t.Parallel()

	t.Run("intervening chmod change fails closed with ErrInterveningEdit", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

		u, err := remotedesktop.New(remotedesktop.Options{
			Platform: remotedesktop.PlatformLinux,
			Root:     root,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		env := newTestEngineEnv(t, root)
		in := contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		}
		plan, err := env.engine.Plan(context.Background(), u, in)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := env.engine.Apply(context.Background(), u, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}

		// Operator changes ONLY file permissions (bytes untouched).
		serverFull := filepath.Join(root, filepath.Clean(paths.ServerCfg))
		if err := os.Chmod(serverFull, 0o600); err != nil {
			t.Fatalf("chmod server.cfg: %v", err)
		}

		desc, err := u.Describe(context.Background())
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		ftx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		err = u.Revert(context.Background(), ftx, contract.Receipt{
			RunID:      "r-chmod",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: plan.Digest,
			Outcome:    contract.OutcomeVerified,
		})
		if !errors.Is(err, remotedesktop.ErrInterveningEdit) {
			t.Fatalf("Revert after chmod err = %v, want ErrInterveningEdit", err)
		}
		if len(ftx.Changes()) != 0 {
			t.Errorf("intervening chmod revert mutated %d targets", len(ftx.Changes()))
		}
	})

	t.Run("intervening ownership change fails closed with ErrInterveningEdit", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o640)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o640)

		origOwner := contract.Owner{UID: 4242, GID: 4343}
		insp := &customOwnerInspector{
			FSInspector: &remotedesktop.FSInspector{Root: root},
			owners: map[string]contract.Owner{
				paths.ServerCfg: origOwner,
				paths.NodeCfg:   origOwner,
			},
		}
		u, err := remotedesktop.New(remotedesktop.Options{
			Platform:  remotedesktop.PlatformLinux,
			Inspector: insp,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		desc, err := u.Describe(context.Background())
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		applyTx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		if err := u.Apply(context.Background(), applyTx, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		// Persist applied file bytes and mode on disk.
		for _, p := range []string{paths.ServerCfg, paths.NodeCfg, paths.SnapshotFile} {
			if fe, ok := applyTx.File(p); ok {
				seedFile(t, root, p, fe.Data, fe.Perm)
			}
		}

		// Operator changes ONLY ownership on server.cfg (bytes and mode untouched).
		insp.owners[paths.ServerCfg] = contract.Owner{UID: 7777, GID: 7777}

		revTx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		err = u.Revert(context.Background(), revTx, contract.Receipt{
			RunID:      "r-chown",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: plan.Digest,
			Outcome:    contract.OutcomeVerified,
		})
		if !errors.Is(err, remotedesktop.ErrInterveningEdit) {
			t.Fatalf("Revert after chown err = %v, want ErrInterveningEdit", err)
		}
		if len(revTx.Changes()) != 0 {
			t.Errorf("intervening chown revert mutated %d targets", len(revTx.Changes()))
		}
	})
}

func TestStandardPlanSurfacesWarningsAndHandoversBeforeApproval(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	paths := remotedesktop.DefaultLinuxPaths()
	seedParentDirs(t, root, paths)
	seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
	seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

	insp := &remotedesktop.FSInspector{Root: root, DisplayServer: remotedesktop.DisplayServerHeadless}
	u, err := remotedesktop.New(remotedesktop.Options{
		Platform:  remotedesktop.PlatformLinux,
		Inspector: insp,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	env := newTestEngineEnv(t, root)
	in := contract.Inputs{
		Config: map[contract.ConfigKey]string{
			remotedesktop.KeyProfile:  "work",
			remotedesktop.KeyHeadless: "true",
			remotedesktop.KeyMode:     "virtual",
			remotedesktop.KeyActivate: "handover",
		},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	}

	unitPlan, err := u.Plan(context.Background(), in)
	if err != nil {
		t.Fatalf("Unit.Plan: %v", err)
	}
	engPlan, err := env.engine.Plan(context.Background(), u, in)
	if err != nil {
		t.Fatalf("Engine.Plan: %v", err)
	}
	if unitPlan.Digest != engPlan.Digest {
		t.Errorf("Unit.Plan digest %s != Engine.Plan digest %s", unitPlan.Digest, engPlan.Digest)
	}
	joinedWarn := strings.Join(engPlan.Warnings, "\n")
	if !strings.Contains(joinedWarn, "login keyring stays locked") || !strings.Contains(joinedWarn, "never also log in locally") {
		t.Errorf("standard Plan.Warnings missing virtual-mode warnings: %v", engPlan.Warnings)
	}
	joinedHand := strings.Join(engPlan.Handovers, "\n")
	if !strings.Contains(joinedHand, "gnome-keyring-daemon --unlock") || !strings.Contains(joinedHand, "sudo /etc/NX/nxserver --restart") {
		t.Errorf("standard Plan.Handovers missing unlock path or restart command: %v", engPlan.Handovers)
	}
}

func sha256Hex(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func seedProcNXServer(t *testing.T, procRoot, pid, comm, exeTarget string, bootSec int64, startOffset time.Duration) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(procRoot, "stat"), []byte("btime "+strconv.FormatInt(bootSec, 10)+"\n"), 0o600); err != nil {
		t.Fatalf("write proc/stat: %v", err)
	}
	dir := filepath.Join(procRoot, pid)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir proc %s: %v", pid, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o600); err != nil {
		t.Fatalf("write comm %s: %v", pid, err)
	}
	if exeTarget != "" {
		if err := os.Symlink(exeTarget, filepath.Join(dir, "exe")); err != nil {
			t.Fatalf("symlink exe %s: %v", pid, err)
		}
	}
	ticks := int64(startOffset / (time.Second / 100))
	// Field 3..21 = 19 placeholder fields, then field 22 = starttime in ticks.
	statLine := pid + " (" + comm + ") S 1 1 1 0 -1 4194304 0 0 0 0 0 0 0 0 20 0 1 0 " + strconv.FormatInt(ticks, 10) + " 0\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(statLine), 0o600); err != nil {
		t.Fatalf("write stat %s: %v", pid, err)
	}
}

func TestRootProcUIDResolution(t *testing.T) {
	t.Parallel()

	t.Run("root invocation resolves SUDO_UID and catches duplicate desktop daemons", func(t *testing.T) {
		t.Parallel()
		procRoot := t.TempDir()
		seedProcEntry(t, procRoot, "401", "gnome-keyring-d", 1001)
		seedProcEntry(t, procRoot, "402", "gnome-keyring-d", 1001)
		seedProcEntry(t, procRoot, "403", "pipewire", 1001)
		// Root UID 0 has no keyring daemon; must NOT be counted instead of SUDO_UID.
		seedProcEntry(t, procRoot, "404", "gnome-keyring-d", 0)

		insp := &remotedesktop.FSInspector{
			ProcRoot: procRoot,
			Geteuid:  func() int { return 0 },
			Getenv: func(k string) string {
				if k == "SUDO_UID" {
					return "1001"
				}
				return ""
			},
		}
		h, err := insp.InspectSessionHealth(context.Background())
		if err != nil {
			t.Fatalf("InspectSessionHealth: %v", err)
		}
		if !h.KeyringObserved || h.KeyringDaemons != 2 || !h.AudioObserved || h.AudioStacks != 1 {
			t.Fatalf("expected SUDO_UID 1001 counts (keyring=2 audio=1), got %+v", h)
		}
	})

	t.Run("root invocation without SUDO_UID or SessionUID reports counts unavailable instead of counting UID 0", func(t *testing.T) {
		t.Parallel()
		procRoot := t.TempDir()
		seedProcEntry(t, procRoot, "501", "gnome-keyring-d", 0)
		seedProcEntry(t, procRoot, "502", "gnome-keyring-d", 1001)
		seedProcEntry(t, procRoot, "503", "gnome-keyring-d", 1001)

		insp := &remotedesktop.FSInspector{
			ProcRoot: procRoot,
			Geteuid:  func() int { return 0 },
			Getenv:   func(string) string { return "" },
		}
		h, err := insp.InspectSessionHealth(context.Background())
		if err != nil {
			t.Fatalf("InspectSessionHealth: %v", err)
		}
		if h.KeyringObserved || h.AudioObserved {
			t.Fatalf("root without desktop UID must leave daemon counts unavailable, got %+v", h)
		}
	})

	t.Run("configured Options.SessionUID wires through remotedesktop.New default inspector", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		procRoot := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

		seedProcEntry(t, procRoot, "601", "gnome-keyring-d", 1005)
		seedProcEntry(t, procRoot, "602", "gnome-keyring-d", 1005)

		uid := 1005
		u, err := remotedesktop.New(remotedesktop.Options{
			Platform:   remotedesktop.PlatformLinux,
			Root:       root,
			ProcRoot:   procRoot,
			SessionUID: &uid,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		detail, err := u.PlanDetail(context.Background(), contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work", remotedesktop.KeyActivate: "handover"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		})
		if err != nil {
			t.Fatalf("PlanDetail: %v", err)
		}
		seedFile(t, root, paths.ServerCfg, []byte(remotedesktop.ApplyDirectives(sampleLinuxServerCfg, remotedesktop.ServerDirectives(detail.Settings))), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(remotedesktop.ApplyDirectives(sampleLinuxNodeCfg, remotedesktop.NodeDirectives(detail.Settings))), 0o644)

		rep, err := u.VerifyDetail(context.Background(), detail.Plan)
		if err != nil {
			t.Fatalf("VerifyDetail: %v", err)
		}
		if rep.Result.Outcome != contract.OutcomeFailed {
			t.Fatalf("expected Verify to fail on duplicate daemons for configured SessionUID, got %+v", rep)
		}
	})
}

func TestFreshProcessHandoverRestartObservationViaProc(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	procRoot := t.TempDir()
	paths := remotedesktop.DefaultLinuxPaths()
	seedParentDirs(t, root, paths)
	seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
	seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

	in := contract.Inputs{
		Config: map[contract.ConfigKey]string{
			remotedesktop.KeyProfile:  "work",
			remotedesktop.KeyActivate: "handover",
		},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	}

	uApply, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
		ProcRoot: procRoot,
	})
	if err != nil {
		t.Fatalf("New apply unit: %v", err)
	}
	env := newTestEngineEnv(t, root)
	plan, err := env.engine.Plan(context.Background(), uApply, in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := env.engine.Apply(context.Background(), uApply, plan); err != nil {
		t.Fatalf("Apply handover: %v", err)
	}

	// Fix deterministic timestamps on server.cfg and node.cfg.
	configTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for _, rel := range []string{paths.ServerCfg, paths.NodeCfg} {
		full := filepath.Join(root, filepath.Clean(rel))
		if err := os.Chtimes(full, configTime, configTime); err != nil {
			t.Fatalf("chtimes %s: %v", rel, err)
		}
	}
	bootSec := configTime.Add(-2 * time.Hour).Unix()

	// Before restart: verified nxserver.bin started 1 hour before configTime.
	seedProcNXServer(t, procRoot, "900", "nxserver.bin", "/usr/NX/bin/nxserver.bin", bootSec, time.Hour)
	// Also seed a newer child process to verify fail-closed earliest-process selection.
	seedProcNXServer(t, procRoot, "901", "nxserver.bin", "/usr/NX/bin/nxserver.bin", bootSec, 2*time.Hour+5*time.Minute)

	freshBefore, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
		ProcRoot: procRoot,
	})
	if err != nil {
		t.Fatalf("New freshBefore: %v", err)
	}
	planBefore, err := freshBefore.Plan(context.Background(), in)
	if err != nil {
		t.Fatalf("freshBefore.Plan: %v", err)
	}
	repBefore, err := freshBefore.VerifyDetail(context.Background(), planBefore)
	if err != nil {
		t.Fatalf("freshBefore.VerifyDetail: %v", err)
	}
	if repBefore.Result.Outcome != contract.OutcomeVerified || !repBefore.FilesOK || repBefore.Activated || !repBefore.ActivationPending {
		t.Fatalf("before restart expected FilesOK=true Activated=false ActivationPending=true, got %+v", repBefore)
	}

	// Remove real NoMachine processes and seed ONLY unrelated/unverified processes
	// named nxd/nxserver started AFTER configTime: must be ignored!
	if err := os.RemoveAll(filepath.Join(procRoot, "900")); err != nil {
		t.Fatalf("remove old nxserver pid: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(procRoot, "901")); err != nil {
		t.Fatalf("remove child nxserver pid: %v", err)
	}
	// 1. Unrelated binary at /tmp/fake/nxd with spoofed cmdline: exe fails closed.
	seedProcNXServer(t, procRoot, "950", "nxd", "/tmp/fake/nxd", bootSec, 2*time.Hour+5*time.Minute)
	if err := os.WriteFile(filepath.Join(procRoot, "950", "cmdline"), []byte("/usr/NX/bin/nxd\x00"), 0o600); err != nil {
		t.Fatalf("write spoofed cmdline: %v", err)
	}
	// 2. Missing exe symlink with a matching process-controlled cmdline
	// (/usr/NX/bin/nxserver.bin): must fail closed and keep activation pending.
	seedProcNXServer(t, procRoot, "951", "nxserver.bin", "", bootSec, 2*time.Hour+5*time.Minute)
	if err := os.WriteFile(filepath.Join(procRoot, "951", "cmdline"), []byte("/usr/NX/bin/nxserver.bin\x00"), 0o600); err != nil {
		t.Fatalf("write matching cmdline without exe: %v", err)
	}
	// 3. Verified exe path but missing /proc/<pid>/stat: must NOT fall back to dir mtime.
	seedProcNXServer(t, procRoot, "952", "nxserver.bin", "/usr/NX/bin/nxserver.bin", bootSec, 2*time.Hour+5*time.Minute)
	if err := os.Remove(filepath.Join(procRoot, "952", "stat")); err != nil {
		t.Fatalf("remove 952/stat: %v", err)
	}

	freshUnrelated, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
		ProcRoot: procRoot,
	})
	if err != nil {
		t.Fatalf("New freshUnrelated: %v", err)
	}
	planUnrelated, err := freshUnrelated.Plan(context.Background(), in)
	if err != nil {
		t.Fatalf("freshUnrelated.Plan: %v", err)
	}
	repUnrelated, err := freshUnrelated.VerifyDetail(context.Background(), planUnrelated)
	if err != nil {
		t.Fatalf("freshUnrelated.VerifyDetail: %v", err)
	}
	if repUnrelated.Activated || !repUnrelated.ActivationPending {
		t.Fatalf("unrelated/stat-less processes must be ignored, got %+v", repUnrelated)
	}

	// Simulate operator running `sudo /etc/NX/nxserver --restart`: verified
	// /usr/NX/bin/nxserver.bin starts 5 minutes after configTime with valid stat.
	seedProcNXServer(t, procRoot, "960", "nxserver.bin", "/usr/NX/bin/nxserver.bin", bootSec, 2*time.Hour+5*time.Minute)

	freshAfter, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
		ProcRoot: procRoot,
	})
	if err != nil {
		t.Fatalf("New freshAfter: %v", err)
	}
	planAfter, err := freshAfter.Plan(context.Background(), in)
	if err != nil {
		t.Fatalf("freshAfter.Plan: %v", err)
	}
	repAfter, err := freshAfter.VerifyDetail(context.Background(), planAfter)
	if err != nil {
		t.Fatalf("freshAfter.VerifyDetail: %v", err)
	}
	if repAfter.Result.Outcome != contract.OutcomeVerified || !repAfter.FilesOK || !repAfter.Activated || repAfter.ActivationPending {
		t.Fatalf("after restart expected FilesOK=true Activated=true ActivationPending=false, got %+v", repAfter)
	}
}

func TestRevertSpecialModeBitsAndLegacySnapshotCompatibility(t *testing.T) {
	t.Parallel()

	t.Run("intervening setgid bit change fails closed with ErrInterveningEdit", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)
		seedFile(t, root, paths.ServerCfg, []byte(sampleLinuxServerCfg), 0o644)
		seedFile(t, root, paths.NodeCfg, []byte(sampleLinuxNodeCfg), 0o644)

		u, err := remotedesktop.New(remotedesktop.Options{
			Platform: remotedesktop.PlatformLinux,
			Root:     root,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		env := newTestEngineEnv(t, root)
		in := contract.Inputs{
			Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work"},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		}
		plan, err := env.engine.Plan(context.Background(), u, in)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := env.engine.Apply(context.Background(), u, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}

		// Add only setgid bit while keeping ordinary permission bits (0644) and bytes intact.
		serverFull := filepath.Join(root, filepath.Clean(paths.ServerCfg))
		if err := os.Chmod(serverFull, 0o644|fs.ModeSetgid); err != nil {
			t.Fatalf("chmod setgid server.cfg: %v", err)
		}
		info, err := os.Stat(serverFull)
		if err != nil {
			t.Fatalf("stat server.cfg: %v", err)
		}
		if info.Mode()&fs.ModeSetgid == 0 {
			t.Skip("filesystem does not preserve setgid bit for unprivileged user")
		}

		desc, err := u.Describe(context.Background())
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		ftx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		err = u.Revert(context.Background(), ftx, contract.Receipt{
			RunID:      "r-setgid",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: plan.Digest,
			Outcome:    contract.OutcomeVerified,
		})
		if !errors.Is(err, remotedesktop.ErrInterveningEdit) {
			t.Fatalf("Revert after setgid drift err = %v, want ErrInterveningEdit", err)
		}
		if len(ftx.Changes()) != 0 {
			t.Errorf("setgid drift revert mutated %d targets", len(ftx.Changes()))
		}
	})

	t.Run("legacy snapshot without applied metadata fields reverts untouched non-default mode/owner file cleanly", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)

		origServer := []byte(sampleLinuxServerCfg)
		origNode := []byte(sampleLinuxNodeCfg)
		appliedServer := []byte(remotedesktop.ApplyDirectives(sampleLinuxServerCfg, []remotedesktop.Directive{
			{Key: remotedesktop.DirectiveCreateDisplay, Value: "0"},
			{Key: remotedesktop.DirectiveEnableLockScreen, Value: "1"},
		}))
		appliedNode := []byte(remotedesktop.ApplyDirectives(sampleLinuxNodeCfg, []remotedesktop.Directive{
			{Key: remotedesktop.DirectiveEnableScreenBlanking, Value: "1"},
			{Key: remotedesktop.DirectiveEnableScreenBlankingEffect, Value: "0"},
		}))

		// Seed applied files with non-0644 mode (0640) and non-root owner (4242:4343).
		seedFile(t, root, paths.ServerCfg, appliedServer, 0o640)
		seedFile(t, root, paths.NodeCfg, appliedNode, 0o600)

		nonRootOwner := contract.Owner{UID: 4242, GID: 4343}
		insp := &customOwnerInspector{
			FSInspector: &remotedesktop.FSInspector{Root: root},
			owners: map[string]contract.Owner{
				paths.ServerCfg: nonRootOwner,
				paths.NodeCfg:   nonRootOwner,
			},
		}

		// Write a legacy v2 snapshot JSON lacking has_applied_meta / applied_mode / applied_owner.
		planDigest := contract.Digest(strings.Repeat("b", 64))
		legacySnap := remotedesktop.RevertSnapshot{
			Version:    2,
			PlanDigest: planDigest,
			Activation: remotedesktop.ActivationHandover,
			Files: []remotedesktop.FileSnapshot{
				{
					Path:         paths.ServerCfg,
					Exists:       true,
					Mode:         0o640,
					Owner:        nonRootOwner,
					Data:         origServer,
					BeforeDigest: sha256Hex(origServer),
					AfterDigest:  sha256Hex(appliedServer),
				},
				{
					Path:         paths.NodeCfg,
					Exists:       true,
					Mode:         0o600,
					Owner:        nonRootOwner,
					Data:         origNode,
					BeforeDigest: sha256Hex(origNode),
					AfterDigest:  sha256Hex(appliedNode),
				},
			},
		}
		rawSnap, err := json.MarshalIndent(legacySnap, "", "  ")
		if err != nil {
			t.Fatalf("marshal legacy snapshot: %v", err)
		}
		seedFile(t, root, paths.SnapshotFile, rawSnap, 0o600)

		u, err := remotedesktop.New(remotedesktop.Options{
			Platform:  remotedesktop.PlatformLinux,
			Inspector: insp,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		desc, err := u.Describe(context.Background())
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		revTx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		if err := u.Revert(context.Background(), revTx, contract.Receipt{
			RunID:      "r-legacy",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: planDigest,
			Outcome:    contract.OutcomeVerified,
		}); err != nil {
			t.Fatalf("Revert with legacy snapshot failed: %v", err)
		}
		gotS, ok := revTx.File(paths.ServerCfg)
		if !ok || !bytes.Equal(gotS.Data, origServer) || gotS.Perm != 0o640 || gotS.Owner != nonRootOwner {
			t.Errorf("restored server.cfg = (%+v, %v), want orig bytes perm 0640 owner %+v", gotS, ok, nonRootOwner)
		}
		gotN, ok := revTx.File(paths.NodeCfg)
		if !ok || !bytes.Equal(gotN.Data, origNode) || gotN.Perm != 0o600 || gotN.Owner != nonRootOwner {
			t.Errorf("restored node.cfg = (%+v, %v), want orig bytes perm 0600 owner %+v", gotN, ok, nonRootOwner)
		}
	})

	t.Run("legacy snapshot refuses intervening mode or owner change on existing target", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		paths := remotedesktop.DefaultLinuxPaths()
		seedParentDirs(t, root, paths)

		origServer := []byte(sampleLinuxServerCfg)
		origNode := []byte(sampleLinuxNodeCfg)
		appliedServer := []byte(remotedesktop.ApplyDirectives(sampleLinuxServerCfg, []remotedesktop.Directive{
			{Key: remotedesktop.DirectiveCreateDisplay, Value: "0"},
			{Key: remotedesktop.DirectiveEnableLockScreen, Value: "1"},
		}))
		appliedNode := []byte(remotedesktop.ApplyDirectives(sampleLinuxNodeCfg, []remotedesktop.Directive{
			{Key: remotedesktop.DirectiveEnableScreenBlanking, Value: "1"},
			{Key: remotedesktop.DirectiveEnableScreenBlankingEffect, Value: "0"},
		}))

		nonRootOwner := contract.Owner{UID: 4242, GID: 4343}
		planDigest := contract.Digest(strings.Repeat("c", 64))
		legacySnap := remotedesktop.RevertSnapshot{
			Version:    2,
			PlanDigest: planDigest,
			Activation: remotedesktop.ActivationHandover,
			Files: []remotedesktop.FileSnapshot{
				{
					Path:         paths.ServerCfg,
					Exists:       true,
					Mode:         0o640,
					Owner:        nonRootOwner,
					Data:         origServer,
					BeforeDigest: sha256Hex(origServer),
					AfterDigest:  sha256Hex(appliedServer),
				},
				{
					Path:         paths.NodeCfg,
					Exists:       true,
					Mode:         0o600,
					Owner:        nonRootOwner,
					Data:         origNode,
					BeforeDigest: sha256Hex(origNode),
					AfterDigest:  sha256Hex(appliedNode),
				},
			},
		}
		rawSnap, err := json.MarshalIndent(legacySnap, "", "  ")
		if err != nil {
			t.Fatalf("marshal legacy snapshot: %v", err)
		}
		seedFile(t, root, paths.SnapshotFile, rawSnap, 0o600)
		// Intervening mode change on server.cfg (0600 instead of preserved 0640).
		seedFile(t, root, paths.ServerCfg, appliedServer, 0o600)
		seedFile(t, root, paths.NodeCfg, appliedNode, 0o600)

		insp := &customOwnerInspector{
			FSInspector: &remotedesktop.FSInspector{Root: root},
			owners: map[string]contract.Owner{
				paths.ServerCfg: nonRootOwner,
				paths.NodeCfg:   nonRootOwner,
			},
		}
		u, err := remotedesktop.New(remotedesktop.Options{
			Platform:  remotedesktop.PlatformLinux,
			Inspector: insp,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		desc, err := u.Describe(context.Background())
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}

		// 1. Intervening chmod on legacy snapshot fails closed.
		modeTx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		err = u.Revert(context.Background(), modeTx, contract.Receipt{
			RunID:      "r-legacy-mode",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: planDigest,
			Outcome:    contract.OutcomeVerified,
		})
		if !errors.Is(err, remotedesktop.ErrInterveningEdit) {
			t.Fatalf("legacy snapshot Revert after chmod err = %v, want ErrInterveningEdit", err)
		}
		if len(modeTx.Changes()) != 0 {
			t.Errorf("legacy snapshot mode drift mutated %d targets", len(modeTx.Changes()))
		}

		// 2. Restore mode to 0640 and simulate intervening owner change: also fails closed.
		seedFile(t, root, paths.ServerCfg, appliedServer, 0o640)
		insp.owners[paths.ServerCfg] = contract.Owner{UID: 7777, GID: 7777}
		ownerTx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
		err = u.Revert(context.Background(), ownerTx, contract.Receipt{
			RunID:      "r-legacy-owner",
			Unit:       contract.UnitRemoteDesktop,
			PlanDigest: planDigest,
			Outcome:    contract.OutcomeVerified,
		})
		if !errors.Is(err, remotedesktop.ErrInterveningEdit) {
			t.Fatalf("legacy snapshot Revert after chown err = %v, want ErrInterveningEdit", err)
		}
		if len(ownerTx.Changes()) != 0 {
			t.Errorf("legacy snapshot owner drift mutated %d targets", len(ownerTx.Changes()))
		}
	})
}

func TestUnitCheckPreconditionsForRootApply(t *testing.T) {
	t.Parallel()
	var _ engine.RootUnit = (*remotedesktop.Unit)(nil)

	root := t.TempDir()
	paths := remotedesktop.DefaultLinuxPaths()
	seedFile(t, root, paths.ServerCfg, []byte("CreateDisplay 1\n#EnableLockScreen 0\n"), 0o600)
	seedFile(t, root, paths.NodeCfg, []byte("#EnableScreenBlanking 0\n#EnableScreenBlankingEffect 1\n"), 0o600)

	inputs := contract.Inputs{
		Config:   map[contract.ConfigKey]string{remotedesktop.KeyProfile: "work", remotedesktop.KeyActivate: "handover"},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64"},
	}

	previewUnit, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
	})
	if err != nil {
		t.Fatalf("preview New: %v", err)
	}
	planned, err := previewUnit.Plan(context.Background(), inputs)
	if err != nil {
		t.Fatalf("preview Plan: %v", err)
	}

	// Simulate a staged root plan in a fresh process with a recomputed staged digest.
	freshUnit, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
	})
	if err != nil {
		t.Fatalf("fresh New: %v", err)
	}
	stagedPlan := planned
	stagedPlan.Digest = contract.Digest(strings.Repeat("a", 64))
	if err := freshUnit.CheckPreconditions(context.Background(), stagedPlan); !errors.Is(err, remotedesktop.ErrPlanUnknown) {
		t.Fatalf("CheckPreconditions without StagedInputs err = %v, want ErrPlanUnknown", err)
	}

	stagedInputs := inputs
	stagedPlan.StagedInputs = &stagedInputs
	if err := freshUnit.CheckPreconditions(context.Background(), stagedPlan); err != nil {
		t.Fatalf("CheckPreconditions matching live host failed: %v", err)
	}

	desc, err := freshUnit.Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	fakeTx := contracttest.NewFakeTx(desc, contracttest.NewFakeSink(32))
	if err := freshUnit.Apply(context.Background(), fakeTx, stagedPlan); err != nil {
		t.Fatalf("Apply after CheckPreconditions failed: %v", err)
	}

	// Drift in a managed file between preview and root apply must fail closed.
	seedFile(t, root, paths.ServerCfg, []byte("CreateDisplay 1\n# modified externally\n"), 0o600)
	driftedUnit, err := remotedesktop.New(remotedesktop.Options{
		Platform: remotedesktop.PlatformLinux,
		Root:     root,
	})
	if err != nil {
		t.Fatalf("drifted New: %v", err)
	}
	if err := driftedUnit.CheckPreconditions(context.Background(), stagedPlan); !errors.Is(err, remotedesktop.ErrPlanUnknown) {
		t.Fatalf("CheckPreconditions after live drift err = %v, want ErrPlanUnknown", err)
	}
}
