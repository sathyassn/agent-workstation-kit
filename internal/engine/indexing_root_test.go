package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

type rootIndexingFakeHost struct {
	mu                 sync.Mutex
	root               string
	apfsPlist          string
	extraDiskInfo      map[string][5]string
	spotlight          map[string]bool
	tmHasDest          bool
	tmExcluded         map[string]bool
	mdfindMatches      map[string]bool
	mdutilCalls        []string
	tmutilCalls        []string
	addVolumeCalls     int
	fseventsRestarts   int
	failTMAddExclusion bool
	failKickstart      bool
	failKickstartOnce  bool
	onAddVolume        func(container, name string)
	onCommand          func(spec platform.ExecSpec)
}

func newRootIndexingFakeHost(t *testing.T) *rootIndexingFakeHost {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "root")
	// Darwin-style layout: /private/var/db/agent-workstation-kit/indexing is real,
	// /var is a symlink to private/var (matching real macOS).
	if err := os.MkdirAll(filepath.Join(root, "private/var/db/agent-workstation-kit/indexing"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private/var", filepath.Join(root, "var")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "Volumes/DevA/proj/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "Volumes/DevA/.Spotlight-V100/Store-V2"), 0o750); err != nil {
		t.Fatal(err)
	}
	return &rootIndexingFakeHost{
		root: root,
		apfsPlist: `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s7</string><key>APFSVolumeUUID</key><string>11111111-2222-3333-4444-555555555555</string><key>Name</key><string>DevA</string><key>MountPoint</key><string>/Volumes/DevA</string><key>FileVault</key><true/><key>Roles</key><array/></dict>
</array></dict></array></dict></plist>`,
		spotlight:     map[string]bool{"/Volumes/DevA": true},
		tmHasDest:     true,
		tmExcluded:    map[string]bool{"/Volumes/DevA": false},
		mdfindMatches: map[string]bool{},
	}
}

func (h *rootIndexingFakeHost) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	h.mu.Lock()
	onCmd := h.onCommand
	h.mu.Unlock()
	if onCmd != nil {
		onCmd(spec)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(spec.Argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	base := filepath.Base(spec.Argv[0])
	switch base {
	case "diskutil":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "apfs" && spec.Argv[2] == "list" {
			return platform.ExecResult{ExitCode: 0, Stdout: h.apfsPlist}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "info" && spec.Argv[2] == "-plist" {
			mk := func(dev, parent, uuid, name, mount string) platform.ExecResult {
				return platform.ExecResult{
					ExitCode: 0,
					Stdout: fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>DeviceIdentifier</key><string>%s</string>
<key>ParentWholeDisk</key><string>%s</string>
<key>APFSVolumeUUID</key><string>%s</string>
<key>VolumeUUID</key><string>%s</string>
<key>VolumeName</key><string>%s</string>
<key>MountPoint</key><string>%s</string>
</dict></plist>`, dev, parent, uuid, uuid, name, mount),
				}
			}
			switch spec.Argv[3] {
			case "/":
				return mk("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"), nil
			case "/System/Volumes/Data":
				return mk("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"), nil
			case "disk3s1":
				return mk("disk3s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", ""), nil
			case "disk3s7":
				return mk("disk3s7", "disk3", "11111111-2222-3333-4444-555555555555", "DevA", "/Volumes/DevA"), nil
			default:
				if info, ok := h.extraDiskInfo[spec.Argv[3]]; ok {
					return mk(info[0], info[1], info[2], info[3], info[4]), nil
				}
			}
		}
		if len(spec.Argv) >= 6 && spec.Argv[1] == "apfs" && spec.Argv[2] == "addVolume" {
			h.addVolumeCalls++
			if h.onAddVolume != nil {
				h.onAddVolume(spec.Argv[3], spec.Argv[5])
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "Finished APFS operation\n"}, nil
		}
	case "fileproviderctl":
		if len(spec.Argv) >= 2 && spec.Argv[1] == "dump" {
			return platform.ExecResult{ExitCode: 0, Stdout: ""}, nil
		}
	case "mdutil":
		h.mdutilCalls = append(h.mdutilCalls, strings.Join(spec.Argv, " "))
		if len(spec.Argv) >= 3 && spec.Argv[1] == "-s" {
			if h.spotlight[spec.Argv[2]] {
				return platform.ExecResult{ExitCode: 0, Stdout: spec.Argv[2] + ":\n\tIndexing enabled.\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: spec.Argv[2] + ":\n\tIndexing disabled.\n"}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-i" {
			h.spotlight[spec.Argv[3]] = spec.Argv[2] == "on"
			return platform.ExecResult{ExitCode: 0}, nil
		}
		if len(spec.Argv) >= 3 && (spec.Argv[1] == "-X" || spec.Argv[1] == "-E") {
			_ = os.RemoveAll(filepath.Join(h.root, spec.Argv[2], ".Spotlight-V100"))
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "mdfind":
		// mdfind -onlyin <dir> <token>
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-onlyin" {
			dir := spec.Argv[2]
			token := spec.Argv[3]
			if dir == "/private/tmp" || h.mdfindMatches[dir] {
				return platform.ExecResult{ExitCode: 0, Stdout: filepath.Join(dir, token+".txt") + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: ""}, nil
		}
	case "mdls":
		if len(spec.Argv) >= 2 {
			target := spec.Argv[len(spec.Argv)-1]
			if strings.HasPrefix(target, "/private/tmp/") || h.mdfindMatches[filepath.Dir(target)] {
				return platform.ExecResult{ExitCode: 0, Stdout: filepath.Base(target) + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "(null)\n"}, nil
		}
	case "tmutil":
		h.tmutilCalls = append(h.tmutilCalls, strings.Join(spec.Argv, " "))
		if len(spec.Argv) >= 2 && spec.Argv[1] == "destinationinfo" {
			if !h.tmHasDest {
				return platform.ExecResult{ExitCode: 1, Stderr: "tmutil: No destinations configured.\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "Name : LabBackup\nKind : Local\nID : 1234\n"}, nil
		}
		if len(spec.Argv) >= 3 && spec.Argv[1] == "isexcluded" {
			if h.tmExcluded[spec.Argv[2]] {
				return platform.ExecResult{ExitCode: 0, Stdout: "[Excluded] " + spec.Argv[2] + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "[Included] " + spec.Argv[2] + "\n"}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "addexclusion" && spec.Argv[2] == "-v" {
			if h.failTMAddExclusion {
				return platform.ExecResult{ExitCode: 1, Stderr: "simulated tmutil addexclusion failure"}, nil
			}
			h.tmExcluded[spec.Argv[3]] = true
			return platform.ExecResult{ExitCode: 0}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "removeexclusion" && spec.Argv[2] == "-v" {
			h.tmExcluded[spec.Argv[3]] = false
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "launchctl":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "kickstart" && spec.Argv[3] == "system/com.apple.fseventsd" {
			if h.failKickstart {
				return platform.ExecResult{ExitCode: 1, Stderr: "simulated kickstart failure"}, nil
			}
			if h.failKickstartOnce {
				h.failKickstartOnce = false
				return platform.ExecResult{ExitCode: 1, Stderr: "simulated one-shot kickstart failure"}, nil
			}
			h.fseventsRestarts++
			return platform.ExecResult{ExitCode: 0}, nil
		}
	}
	return platform.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("unexpected %v", spec.Argv)}, nil
}

func (h *rootIndexingFakeHost) newUnit(stateDir string) *indexing.Unit {
	return indexing.New(indexing.Options{
		Root:              h.root,
		StateDir:          stateDir,
		Runner:            h,
		ControlDir:        "/private/tmp",
		ProbePollAttempts: 1,
		ProbePollInterval: time.Millisecond,
		Owner:             contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
	})
}

func (h *rootIndexingFakeHost) newRootEngine(t *testing.T, journalBase string, u *indexing.Unit, fault FaultFunc) *Engine {
	t.Helper()
	if fault != nil && !FaultInjectionEnabledForTest {
		t.Skip("requires -tags faultinject")
	}
	table := platformtest.NewProcessTable("boot-idx-1")
	self := table.Spawn()
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, err := h.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
	})
	e, err := New(Options{
		JournalDir:  filepath.Join(journalBase, "journal"),
		HostLock:    filepath.Join(journalBase, "host.lock"),
		Root:        h.root,
		Scope:       contract.ScopeRoot,
		Containment: cont,
		Inspector:   table.Inspector(self),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderIndexing: u.Provider(),
		},
		PublicExportDir: seedInternalRootBaseline(t, journalBase),

		Fault:  fault,
		isRoot: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	return e
}

// B1 + B2: Stage A, Plan B (create volume) on the SAME unit, Approve A ->
// executes ONLY A (never B), AND uses the canonical default /private/var/db
// receipt path through a real Darwin /var -> private/var layout.
func TestRegressionB1B2_StageAPlanBApproveAAndDefaultReceiptPath(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()
	u := h.newUnit("") // empty StateDir -> default receipt path!
	if !strings.HasPrefix(u.FirstReceiptPath(), "/private/var/db/") {
		t.Fatalf("default FirstReceiptPath = %q, want prefix /private/var/db/", u.FirstReceiptPath())
	}
	eng := h.newRootEngine(t, jDir, u, nil)

	inputsA := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	planA, err := eng.StageRootPlan(t.Context(), u, inputsA, "commit-a")
	if err != nil {
		t.Fatalf("StageRootPlan A: %v", err)
	}

	// Plan B on the SAME unit requesting volume creation (hide DevA temporarily so
	// Plan B resolves to ModeCreateVolume "DevB").
	savedPlist := h.apfsPlist
	h.apfsPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
</array></dict></array></dict></plist>`
	inputsB := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyCreateVolume:     "true",
			indexing.KeyCreateVolumeName: "DevB",
		},
	}
	planB, err := eng.Plan(t.Context(), u, inputsB)
	if err != nil {
		t.Fatalf("Plan B (create volume): %v", err)
	}
	if u.LastReport().Mode != indexing.ModeCreateVolume || planB.ID == planA.ID {
		t.Fatalf("expected Plan B to be ModeCreateVolume with distinct ID, got mode=%s id=%s (A=%s)", u.LastReport().Mode, planB.ID, planA.ID)
	}
	h.apfsPlist = savedPlist

	// Approve A: MUST execute A (full Spotlight off + TM exclusion on DevA), NOT B (create DevB)!
	if err := eng.ApplyRoot(t.Context(), u, planA, ApprovalPhrase(planA.Digest)); err != nil {
		t.Fatalf("ApplyRoot A after Plan B failed: %v", err)
	}
	if h.addVolumeCalls != 0 {
		t.Fatalf("addVolumeCalls = %d, want 0", h.addVolumeCalls)
	}
	if h.spotlight["/Volumes/DevA"] {
		t.Fatal("ApplyRoot A executed Plan B (keep_spotlight=true) instead of approved Plan A!")
	}
	if !h.tmExcluded["/Volumes/DevA"] {
		t.Fatal("ApplyRoot A did not apply Plan A's Time Machine exclusion")
	}

	// B2 negative check: explicit symlinked /var/db/... StateDir MUST fail with ErrPathLink
	// (either during trusted-state staging or during ApplyRoot).
	uSymlink := h.newUnit("/var/db/agent-workstation-kit/indexing")
	engSym := h.newRootEngine(t, t.TempDir(), uSymlink, nil)
	planSym, symErr := engSym.StageRootPlan(t.Context(), uSymlink, inputsA, "commit-sym")
	if symErr == nil {
		symErr = engSym.ApplyRoot(t.Context(), uSymlink, planSym, ApprovalPhrase(planSym.Digest))
	}
	if !errors.Is(symErr, ErrPathLink) {
		t.Fatalf("expected symlinked /var receipt path to fail with ErrPathLink, got %v", symErr)
	}
}

// B1: Fresh-process root Apply and fresh-process root Resume (reapplyRoot) must
// reconstruct from verified staged inputs on a brand-new Unit with empty cache.
func TestRegressionB1_FreshProcessRootApplyAndResume(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()

	// Process 1: stage Plan A on u1.
	u1 := h.newUnit("")
	eng1 := h.newRootEngine(t, jDir, u1, nil)
	inputsA := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	planA, err := eng1.StageRootPlan(t.Context(), u1, inputsA, "commit-fresh")
	if err != nil {
		t.Fatalf("StageRootPlan A: %v", err)
	}

	// Process 2: brand-new Unit u2 (empty cache!) applies Plan A, simulating a crash at PointApplied.
	u2 := h.newUnit("")
	var crashPanic = errors.New("simulated crash at PointApplied")
	eng2 := h.newRootEngine(t, jDir, u2, func(pt Point) {
		if pt == PointApplied {
			panic(crashPanic)
		}
	})
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected simulated crash panic")
			}
			if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashPanic) {
				panic(r)
			}
		}()
		_ = eng2.ApplyRoot(t.Context(), u2, planA, ApprovalPhrase(planA.Digest))
	}()

	// Process 3: brand-new Unit u3 (empty cache!) runs Resume -> restores and reapplies Plan A!
	u3 := h.newUnit("")
	eng3 := h.newRootEngine(t, jDir, u3, nil)
	res, err := eng3.Resume(t.Context(), nil, ResumeOptions{
		ResolveRootUnit: func(_ context.Context, id contract.UnitID) (RootUnit, error) {
			if id != contract.UnitIndexing {
				return nil, fmt.Errorf("unexpected unit %s", id)
			}
			return u3, nil
		},
	})
	if err != nil {
		t.Fatalf("fresh-process Resume failed: %v", err)
	}
	if res.Action != ResumeReapplied {
		t.Fatalf("Resume action = %q, want %q", res.Action, ResumeReapplied)
	}
	if h.spotlight["/Volumes/DevA"] || !h.tmExcluded["/Volumes/DevA"] {
		t.Fatalf("fresh-process Resume did not converge approved state: spotlight=%v tm=%v",
			h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
	}
	if darwin.HasSpotlightStore("/Volumes/DevA", h.root) {
		t.Fatal("Spotlight store still present after fresh-process Resume")
	}
}

// B1: Concurrent Plan, Describe, LastReport and Provider reads must be race-free.
func TestRegressionB1_ConcurrentCallsRaceFree(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	u := h.newUnit("")
	inA := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	inB := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
			indexing.KeyKeepSpotlight:   "true",
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				in := inA
				if (idx+j)%2 == 1 {
					in = inB
				}
				if _, err := u.Plan(t.Context(), in); err != nil {
					t.Errorf("concurrent Plan: %v", err)
					return
				}
				if _, err := u.Describe(t.Context()); err != nil {
					t.Errorf("concurrent Describe: %v", err)
					return
				}
				_ = u.LastReport()
				_, _, _, _ = u.Provider().Identity()
			}
		}(i)
	}
	wg.Wait()
}

// M5: A staged opted-out root plan (OutcomeSkipped, 0 changes) must still
// enforce root approval checks and then succeed as a validated no-op through
// ApplyRoot instead of failing Verify.
func TestRegressionM5_RootOptOutApplyRootSucceedsAsNoOp(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()
	u := h.newUnit("")
	eng := h.newRootEngine(t, jDir, u, nil)

	optOutInputs := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyMacOSDevelopmentVolumes: indexing.ModeVolumesOn,
			indexing.KeyVolumePath:              "/Volumes/DevA",
			indexing.KeyVolumeConfirmed:         "true",
		},
	}
	plan, err := eng.StageRootPlan(t.Context(), u, optOutInputs, "commit-optout")
	if err != nil {
		t.Fatalf("StageRootPlan opt-out: %v", err)
	}
	if plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped || len(plan.Changes) != 0 {
		t.Fatalf("staged opt-out plan = outcome:%v changes:%d, want skipped/0", plan.Outcome, len(plan.Changes))
	}

	// Wrong phrase must still be refused (exit 3).
	if err := eng.ApplyRoot(t.Context(), u, plan, "000000000000"); !errors.Is(err, ErrRootApprovalRequired) {
		t.Fatalf("ApplyRoot opt-out with wrong phrase = %v, want ErrRootApprovalRequired", err)
	}

	// Approved opt-out plan must succeed as a validated no-op without failing Verify.
	if err := eng.ApplyRoot(t.Context(), u, plan, ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("ApplyRoot opt-out failed: %v", err)
	}
	if !h.spotlight["/Volumes/DevA"] || h.tmExcluded["/Volumes/DevA"] || h.fseventsRestarts != 0 {
		t.Fatalf("opt-out ApplyRoot mutated host state: spotlight=%v tm=%v restarts=%d",
			h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"], h.fseventsRestarts)
	}
}

// H11: Interrupting an engine rollback right at launchctl kickstart (after
// .fseventsd/no_log was removed) and resuming with a brand-new Engine and Unit
// must still replay launchctl kickstart before rollback completes.
func TestRegressionH11_EngineRollbackResumeReplaysFSEventsRestart(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()

	// Process 1: stage & apply, crashing at PointApplied after no_log is written.
	u1 := h.newUnit("")
	eng1 := h.newRootEngine(t, jDir, u1, nil)
	inputs := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	plan, err := eng1.StageRootPlan(t.Context(), u1, inputs, "commit-h11")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	var crashAtApplied = errors.New("crash at PointApplied")
	engCrash := h.newRootEngine(t, jDir, u1, func(pt Point) {
		if pt == PointApplied {
			panic(crashAtApplied)
		}
	})
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected crash panic")
			}
			if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashAtApplied) {
				panic(r)
			}
		}()
		_ = engCrash.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
	}()
	restartsAfterApply := h.fseventsRestarts
	if restartsAfterApply != 1 {
		t.Fatalf("expected 1 fseventsd restart during apply, got %d", restartsAfterApply)
	}
	if _, statErr := os.Lstat(filepath.Join(h.root, "/Volumes/DevA/.fseventsd/no_log")); statErr != nil {
		t.Fatalf("expected no_log present before rollback: %v", statErr)
	}

	// Process 2: rollback starts via Resume(RestoreOnly), removes no_log, then FAILS at kickstart!
	h.failKickstart = true
	u2 := h.newUnit("")
	eng2 := h.newRootEngine(t, jDir, u2, nil)
	if _, err := eng2.Resume(t.Context(), nil, ResumeOptions{
		RestoreOnly: true,
		ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) {
			return u2, nil
		},
	}); err == nil {
		t.Fatal("expected rollback Resume to fail when launchctl kickstart fails")
	}
	if _, statErr := os.Lstat(filepath.Join(h.root, "/Volumes/DevA/.fseventsd/no_log")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no_log removed during interrupted rollback, got %v", statErr)
	}
	if h.fseventsRestarts != restartsAfterApply {
		t.Fatalf("unexpected restart count while kickstart failed: %d", h.fseventsRestarts)
	}

	// Process 3: brand-new Engine and brand-new Unit resume rollback after kickstart recovers!
	h.failKickstart = false
	u3 := h.newUnit("")
	eng3 := h.newRootEngine(t, jDir, u3, nil)
	res, err := eng3.Resume(t.Context(), nil, ResumeOptions{
		RestoreOnly: true,
		ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) {
			return u3, nil
		},
	})
	if err != nil {
		t.Fatalf("fresh-engine Resume after kickstart failure failed: %v", err)
	}
	if res.Action != ResumeRestored {
		t.Fatalf("Resume action = %q, want %q", res.Action, ResumeRestored)
	}
	if h.fseventsRestarts != restartsAfterApply+1 {
		t.Fatalf("engine rollback lost fseventsd restart across fresh engine: restarts=%d, want %d",
			h.fseventsRestarts, restartsAfterApply+1)
	}
}

// B4: Root revert must enforce non-root refusal, missing/wrong/stale approval
// refusals with zero changes, then succeed with approved undo and resume cleanly
// across interruption without ever reapplying.
func TestRegressionB4_RootRevertRequiresApprovalAndResumes(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()
	u := h.newUnit("")
	eng := h.newRootEngine(t, jDir, u, nil)

	inputs := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	applyPlan, err := eng.StageRootPlan(t.Context(), u, inputs, "commit-b4")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), u, applyPlan, ApprovalPhrase(applyPlan.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}

	verifiedRec, foundRec, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
	if err != nil || !foundRec {
		t.Fatalf("LatestVerifiedReceipt: found=%v err=%v", foundRec, err)
	}
	revPlan, err := eng.StageRootRevert(t.Context(), u, verifiedRec, "commit-b4-rev")
	if err != nil {
		t.Fatalf("StageRootRevert: %v", err)
	}
	phrase := ApprovalPhrase(revPlan.Digest)
	if len(phrase) != 12 {
		t.Fatalf("unexpected revert approval phrase %q", phrase)
	}

	assertUnchanged := func(label string) {
		t.Helper()
		if h.spotlight["/Volumes/DevA"] || !h.tmExcluded["/Volumes/DevA"] {
			t.Fatalf("%s mutated volume state: spotlight=%v tm=%v", label, h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, "/Volumes/DevA/.fseventsd/no_log")); statErr != nil {
			t.Fatalf("%s removed .fseventsd/no_log: %v", label, statErr)
		}
		if _, exists, readErr := u.ReadFirstReceipt(); readErr != nil || !exists {
			t.Fatalf("%s removed first receipt: exists=%v err=%v", label, exists, readErr)
		}
	}

	// 1. Non-root caller refused (exit 3) with zero changes.
	nonRootEng := h.newRootEngine(t, t.TempDir(), u, nil)
	nonRootEng.opts.isRoot = func() bool { return false }
	if err := nonRootEng.RevertRoot(t.Context(), u, revPlan, phrase); ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("non-root RevertRoot = %v (exit %d), want exit 3", err, ExitCode(err))
	}
	assertUnchanged("non-root RevertRoot")

	// 2. Missing approval phrase refused (exit 3) with zero changes.
	if err := eng.RevertRoot(t.Context(), u, revPlan, ""); ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("missing-phrase RevertRoot = %v (exit %d), want exit 3", err, ExitCode(err))
	}
	assertUnchanged("missing-phrase RevertRoot")

	// 3. Wrong approval phrase refused (exit 3) with zero changes.
	if err := eng.RevertRoot(t.Context(), u, revPlan, "000000000000"); ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("wrong-phrase RevertRoot = %v (exit %d), want exit 3", err, ExitCode(err))
	}
	assertUnchanged("wrong-phrase RevertRoot")

	// 4. Stale approval (state file modified after staging) refused (exit 2) with zero changes.
	msHost := filepath.Join(h.root, u.ManagedStatePath())
	origMS, err := os.ReadFile(msHost) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(msHost, append(append([]byte(nil), origMS...), '\n'), 0o600); err != nil { //nolint:gosec // test fixture under t.TempDir
		t.Fatal(err)
	}
	if err := eng.RevertRoot(t.Context(), u, revPlan, phrase); !errors.Is(err, ErrRootInputsChanged) || ExitCode(err) != contract.ExitRefused {
		t.Fatalf("stale-approval RevertRoot = %v (exit %d), want ErrRootInputsChanged (exit 2)", err, ExitCode(err))
	}
	assertUnchanged("stale-approval RevertRoot")
	if err := os.WriteFile(msHost, origMS, 0o600); err != nil { //nolint:gosec // test fixture under t.TempDir
		t.Fatal(err)
	}

	// 5. Approved undo interrupted at kickstart (mid-revert), then resumed by a brand-new Engine+Unit!
	h.failKickstart = true
	if err := eng.RevertRoot(t.Context(), u, revPlan, phrase); err == nil {
		t.Fatal("expected RevertRoot to fail when launchctl kickstart fails")
	}
	// Verify journal stayed OpRevert / StatusReverting and first receipt was preserved.
	rec, err := eng.readRecord()
	if err != nil || rec == nil || rec.Op != OpRevert || rec.Status != StatusReverting {
		t.Fatalf("record after interrupted revert = %+v (err=%v), want OpRevert/StatusReverting", rec, err)
	}
	if _, exists, readErr := u.ReadFirstReceipt(); readErr != nil || !exists {
		t.Fatalf("first receipt deleted despite interrupted revert: exists=%v err=%v", exists, readErr)
	}

	// Brand-new Engine + brand-new Unit resume the interrupted revert!
	h.failKickstart = false
	restartsBeforeResume := h.fseventsRestarts
	u2 := h.newUnit("")
	eng2 := h.newRootEngine(t, jDir, u2, nil)
	res, err := eng2.Resume(t.Context(), nil, ResumeOptions{
		ResolveRootUnit: func(_ context.Context, id contract.UnitID) (RootUnit, error) {
			if id != contract.UnitIndexing {
				return nil, fmt.Errorf("unexpected unit %s", id)
			}
			return u2, nil
		},
	})
	if err != nil {
		t.Fatalf("Resume of interrupted root revert failed: %v", err)
	}
	if res.Action != ResumeReverted {
		t.Fatalf("Resume action = %q, want %q", res.Action, ResumeReverted)
	}
	if !h.spotlight["/Volumes/DevA"] || h.tmExcluded["/Volumes/DevA"] {
		t.Fatalf("resumed root revert did not restore state: spotlight=%v tm=%v", h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
	}
	if _, statErr := os.Lstat(filepath.Join(h.root, "/Volumes/DevA/.fseventsd/no_log")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("no_log still present after resumed root revert: %v", statErr)
	}
	if h.fseventsRestarts != restartsBeforeResume+1 {
		t.Fatalf("resumed root revert did not replay fseventsd restart: restarts=%d want %d", h.fseventsRestarts, restartsBeforeResume+1)
	}
	if _, exists, readErr := u2.ReadFirstReceipt(); readErr != nil || exists {
		t.Fatalf("first receipt still present after resumed root revert: exists=%v err=%v", exists, readErr)
	}
}

// The approved root unit revert and the restore-point revert (TSK-020) share
// one journal: each must leave the unit index, the receipt lookup and pruning
// in a state from which the unit can be applied and reverted by the other.
func TestRootUnitRevertAndRevertUnitShareJournal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := newRootIndexingFakeHost(t)
	u := h.newUnit("")
	eng := h.newRootEngine(t, t.TempDir(), u, nil)
	inputs := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	apply := func(label string) contract.Receipt {
		t.Helper()
		p, err := eng.StageRootPlan(ctx, u, inputs, "commit-shared")
		if err != nil {
			t.Fatalf("%s: StageRootPlan: %v", label, err)
		}
		if err := eng.ApplyRoot(ctx, u, p, ApprovalPhrase(p.Digest)); err != nil {
			t.Fatalf("%s: ApplyRoot: %v", label, err)
		}
		r, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("%s: LatestVerifiedReceipt found=%v err=%v", label, found, err)
		}
		return r
	}
	assertReverted := func(label string) {
		t.Helper()
		if !h.spotlight["/Volumes/DevA"] || h.tmExcluded["/Volumes/DevA"] {
			t.Fatalf("%s left the volume changed", label)
		}
		idx, err := eng.readUnitIndex()
		if err != nil || idx.find(contract.UnitIndexing).applied() {
			t.Fatalf("%s: unit index still lists indexing as applied (err=%v)", label, err)
		}
		if _, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing); err != nil || found {
			t.Fatalf("%s: LatestVerifiedReceipt found=%v err=%v, want none", label, found, err)
		}
		if st, err := eng.Status(ctx, u); err != nil || st.LastReceipt != nil {
			t.Fatalf("%s: Status receipt = %+v (err=%v), want none", label, st.LastReceipt, err)
		}
		if _, err := eng.Prune(ctx, PruneOptions{}); err != nil {
			t.Fatalf("%s: Prune: %v", label, err)
		}
	}

	revPlan, err := eng.StageRootRevert(ctx, u, apply("first apply"), "commit-shared")
	if err != nil {
		t.Fatalf("StageRootRevert: %v", err)
	}
	if err := eng.RevertRoot(ctx, u, revPlan, ApprovalPhrase(revPlan.Digest)); err != nil {
		t.Fatalf("RevertRoot: %v", err)
	}
	assertReverted("RevertRoot")

	second := apply("apply after RevertRoot")
	resolve := func(context.Context, contract.UnitID) (contract.Unit, contract.Plan, error) {
		return u, contract.Plan{Unit: contract.UnitIndexing}, nil
	}
	idx, err := eng.readUnitIndex()
	if err != nil {
		t.Fatal(err)
	}
	stage := idx.effectiveStage(contract.UnitIndexing, eng.catalogGraph(osMacOS))
	digest, err := revertPlanDigest(RevertPlan{
		Target: "unit-indexing",
		Steps:  []RevertStep{{Unit: contract.UnitIndexing, Stage: stage, Receipt: second.RunID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RevertUnit(ctx, contract.UnitIndexing, resolve, RevertOptions{
		PlatformOS: osMacOS, ApprovePlan: ApprovalPhrase(digest),
	}); err != nil {
		t.Fatalf("RevertUnit: %v", err)
	}
	assertReverted("RevertUnit")
	apply("apply after RevertUnit")
}

// H13: Actual root Resume must recover cleanly across BOTH irreversible creation
// boundaries (Boundary 1: immediately after addVolume before validation/provenance;
// Boundary 2: after provenance at PointApplied) with addVolume called ONCE, and
// must fail closed with an explicit safe recovery hand-over on ambiguity.
func TestRegressionH13_CreationRecoveryRootResumeAtBothBoundariesAndAmbiguity(t *testing.T) {
	t.Parallel()
	const baseEmptyPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
</array></dict></array></dict></plist>`

	appendVolume := func(plist, dev, uuid, name, mount string) string {
		entry := fmt.Sprintf(`<dict><key>DeviceIdentifier</key><string>%s</string><key>APFSVolumeUUID</key><string>%s</string><key>Name</key><string>%s</string><key>MountPoint</key><string>%s</string><key>FileVault</key><true/><key>Roles</key><array/></dict>`,
			dev, uuid, name, mount)
		return strings.Replace(plist, "</array></dict></array>", entry+"</array></dict></array>", 1)
	}

	// --- Boundary 1: Crash immediately after addVolume (BEFORE ValidateCreatedVolume & writeCreatedVolume) ---
	t.Run("boundary1_crash_right_after_addVolume", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = baseEmptyPlist
		const createdUUID = "AAAA1111-2222-3333-4444-555555555555"
		h.extraDiskInfo = map[string][5]string{}
		h.onAddVolume = func(_, name string) {
			mount := "/Volumes/" + name
			_ = os.MkdirAll(filepath.Join(h.root, mount), 0o750)
			h.apfsPlist = appendVolume(h.apfsPlist, "disk3s8", createdUUID, name, mount)
			h.extraDiskInfo["disk3s8"] = [5]string{"disk3s8", "disk3", createdUUID, name, mount}
			h.spotlight[mount] = true
			h.tmExcluded[mount] = false
		}
		jDir := t.TempDir()
		var crashAfterAdd = errors.New("simulated crash immediately after addVolume")
		u1 := indexing.New(indexing.Options{
			Root:              h.root,
			Runner:            h,
			ControlDir:        "/private/tmp",
			ProbePollAttempts: 1,
			ProbePollInterval: time.Millisecond,
			Owner:             contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			AfterAddVolume:    func() { panic(crashAfterAdd) },
		})
		eng1 := h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyCreateVolume:     "true",
				indexing.KeyCreateVolumeName: "DevNew",
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-h13-b1")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashAfterAdd) {
					t.Fatalf("unexpected panic value: %v", r)
				}
			}()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()
		if h.addVolumeCalls != 1 {
			t.Fatalf("addVolumeCalls before resume = %d, want 1", h.addVolumeCalls)
		}

		// Fresh process runs actual root Engine.Resume! Without persisted UUID
		// provenance, Boundary 1 MUST fail closed with ErrCreateRecoveryAmbiguous
		// and hand over for operator confirmation instead of auto-adopting an
		// unverified volume or recreating a duplicate volume (B7).
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		if _, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		}); !errors.Is(err, indexing.ErrCreateRecoveryAmbiguous) {
			t.Fatalf("root Resume after Boundary 1 crash = %v, want ErrCreateRecoveryAmbiguous", err)
		}
		if h.addVolumeCalls != 1 {
			t.Fatalf("addVolumeCalls after Boundary 1 resume = %d, want 1 (must not create duplicate volume)", h.addVolumeCalls)
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, "/private/var/db/agent-workstation-kit/indexing/indexing-created-volume.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("Boundary 1 resume wrote provenance without UUID proof: %v", statErr)
		}
		if !h.spotlight["/Volumes/DevNew"] || h.tmExcluded["/Volumes/DevNew"] {
			t.Fatalf("Boundary 1 resume mutated unverified volume: spotlight=%v tm=%v", h.spotlight["/Volumes/DevNew"], h.tmExcluded["/Volumes/DevNew"])
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, "/Volumes/DevNew/.fseventsd/no_log")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("Boundary 1 resume wrote .fseventsd/no_log on unverified volume: %v", statErr)
		}
		pHandover, err := u2.Plan(t.Context(), in)
		if err != nil {
			t.Fatalf("Plan after Boundary 1 crash: %v", err)
		}
		rep := u2.LastReport()
		if len(pHandover.BlockedBy) == 0 || rep.Handover == nil || rep.Handover.Status != contract.HandoverBlocked {
			t.Fatalf("expected confirmation hand-over after Boundary 1 crash, got blocked=%v handover=%+v", pHandover.BlockedBy, rep.Handover)
		}
	})

	// --- Boundary 2: Crash AFTER writeCreatedVolume (at PointApplied) ---
	t.Run("boundary2_crash_after_provenance_at_PointApplied", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = baseEmptyPlist
		const createdUUID = "BBBB1111-2222-3333-4444-555555555555"
		h.extraDiskInfo = map[string][5]string{}
		h.onAddVolume = func(_, name string) {
			mount := "/Volumes/" + name
			_ = os.MkdirAll(filepath.Join(h.root, mount), 0o750)
			h.apfsPlist = appendVolume(h.apfsPlist, "disk3s8", createdUUID, name, mount)
			h.extraDiskInfo["disk3s8"] = [5]string{"disk3s8", "disk3", createdUUID, name, mount}
			h.spotlight[mount] = true
			h.tmExcluded[mount] = false
		}
		jDir := t.TempDir()
		u1 := h.newUnit("")
		var crashAtApplied = errors.New("simulated crash at PointApplied")
		eng1 := h.newRootEngine(t, jDir, u1, func(pt Point) {
			if pt == PointApplied {
				panic(crashAtApplied)
			}
		})
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyCreateVolume:     "true",
				indexing.KeyCreateVolumeName: "DevNew2",
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-h13-b2")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashAtApplied) {
					t.Fatalf("unexpected panic value: %v", r)
				}
			}()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()
		if h.addVolumeCalls != 1 {
			t.Fatalf("addVolumeCalls before Boundary 2 resume = %d, want 1", h.addVolumeCalls)
		}

		// Fresh process runs actual root Engine.Resume!
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		res, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		})
		if err != nil {
			t.Fatalf("root Resume after Boundary 2 crash failed: %v", err)
		}
		if res.Action != ResumeReapplied {
			t.Fatalf("Resume action = %q, want %q", res.Action, ResumeReapplied)
		}
		if h.addVolumeCalls != 1 {
			t.Fatalf("addVolumeCalls after Boundary 2 resume = %d, want 1", h.addVolumeCalls)
		}
		if h.spotlight["/Volumes/DevNew2"] || !h.tmExcluded["/Volumes/DevNew2"] {
			t.Fatalf("Boundary 2 resume did not converge settings: spotlight=%v tm=%v", h.spotlight["/Volumes/DevNew2"], h.tmExcluded["/Volumes/DevNew2"])
		}
	})

	// --- Ambiguous recovery: two new UUIDs appear -> fails closed with safe recovery hand-over ---
	t.Run("ambiguous_creation_recovery_handover", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = baseEmptyPlist
		h.onAddVolume = func(_, name string) {
			mount := "/Volumes/" + name
			_ = os.MkdirAll(filepath.Join(h.root, mount), 0o750)
			_ = os.MkdirAll(filepath.Join(h.root, "/Volumes/ConcurrentOther"), 0o750)
			h.apfsPlist = appendVolume(h.apfsPlist, "disk3s8", "CCCC1111-2222-3333-4444-555555555555", name, mount)
			h.apfsPlist = appendVolume(h.apfsPlist, "disk3s9", "DDDD1111-2222-3333-4444-555555555555", "ConcurrentOther", "/Volumes/ConcurrentOther")
		}
		jDir := t.TempDir()
		var crashAmbig = errors.New("simulated crash with concurrent new volume")
		u1 := indexing.New(indexing.Options{
			Root:              h.root,
			Runner:            h,
			ControlDir:        "/private/tmp",
			ProbePollAttempts: 1,
			ProbePollInterval: time.Millisecond,
			Owner:             contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			AfterAddVolume:    func() { panic(crashAmbig) },
		})
		eng1 := h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyCreateVolume:     "true",
				indexing.KeyCreateVolumeName: "DevAmbig",
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-h13-ambig")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashAmbig) {
					t.Fatalf("unexpected panic value: %v", r)
				}
			}()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()

		// Root Resume MUST fail closed with ErrCreateRecoveryAmbiguous and never call addVolume again.
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		if _, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		}); !errors.Is(err, indexing.ErrCreateRecoveryAmbiguous) {
			t.Fatalf("ambiguous Resume = %v, want ErrCreateRecoveryAmbiguous", err)
		}
		if h.addVolumeCalls != 1 {
			t.Fatalf("addVolumeCalls after ambiguous resume = %d, want 1", h.addVolumeCalls)
		}

		// Re-planning must emit an explicit safe recovery hand-over (blocked plan).
		pRecovery, err := u2.Plan(t.Context(), in)
		if err != nil {
			t.Fatalf("Plan on ambiguous creation intent: %v", err)
		}
		rep := u2.LastReport()
		if len(pRecovery.BlockedBy) == 0 || rep.Handover == nil || rep.Handover.Status != contract.HandoverBlocked {
			t.Fatalf("expected blocked plan with recovery Handover, got blocked=%v handover=%+v", pRecovery.BlockedBy, rep.Handover)
		}
	})

	// --- B7: Crash AFTER writeCreatedVolume and BEFORE clearing create-intent; volume A disappears and volume B mounts at same path ---
	t.Run("b7_crash_between_provenance_and_intent_clear_rejects_replacement_volume", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = baseEmptyPlist
		const uuidA = "AAAA9999-2222-3333-4444-555555555555"
		const uuidB = "BBBB9999-2222-3333-4444-555555555555"
		h.extraDiskInfo = map[string][5]string{}
		h.onAddVolume = func(_, name string) {
			mount := "/Volumes/" + name
			_ = os.MkdirAll(filepath.Join(h.root, mount), 0o750)
			h.apfsPlist = appendVolume(h.apfsPlist, "disk3s8", uuidA, name, mount)
			h.extraDiskInfo["disk3s8"] = [5]string{"disk3s8", "disk3", uuidA, name, mount}
			h.spotlight[mount] = true
			h.tmExcluded[mount] = false
		}
		jDir := t.TempDir()
		var crashAfterProv = errors.New("simulated crash between writeCreatedVolume and remove create-intent")
		u1 := indexing.New(indexing.Options{
			Root:                    h.root,
			Runner:                  h,
			ControlDir:              "/private/tmp",
			ProbePollAttempts:       1,
			ProbePollInterval:       time.Millisecond,
			Owner:                   contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			AfterWriteCreatedVolume: func() { panic(crashAfterProv) },
		})
		eng1 := h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyCreateVolume:     "true",
				indexing.KeyCreateVolumeName: "DevSwap",
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-b7")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashAfterProv) {
					t.Fatalf("unexpected panic value: %v", r)
				}
			}()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()

		// Volume A disappears and Volume B becomes the sole new UUID at /Volumes/DevSwap!
		h.mu.Lock()
		h.apfsPlist = appendVolume(baseEmptyPlist, "disk3s9", uuidB, "DevSwap", "/Volumes/DevSwap")
		h.extraDiskInfo = map[string][5]string{
			"disk3s9": {"disk3s9", "disk3", uuidB, "DevSwap", "/Volumes/DevSwap"},
		}
		h.spotlight["/Volumes/DevSwap"] = true
		h.tmExcluded["/Volumes/DevSwap"] = false
		h.mdutilCalls = nil
		h.tmutilCalls = nil
		h.mu.Unlock()

		// Fresh process Resume MUST reject Volume B fail-closed and preserve Volume A provenance!
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		if _, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		}); err == nil {
			t.Fatal("B7 regression: Resume accepted replacement volume B despite existing provenance for volume A")
		}
		provBytes, readErr := os.ReadFile(filepath.Join(h.root, "/private/var/db/agent-workstation-kit/indexing/indexing-created-volume.json")) //nolint:gosec // test fixture
		if readErr != nil || !strings.Contains(string(provBytes), uuidA) || strings.Contains(string(provBytes), uuidB) {
			t.Fatalf("B7 regression: provenance for volume A was overwritten: %q (err=%v)", provBytes, readErr)
		}
		if !h.spotlight["/Volumes/DevSwap"] || h.tmExcluded["/Volumes/DevSwap"] {
			t.Fatalf("B7 regression: replacement volume B was mutated: spotlight=%v tm=%v", h.spotlight["/Volumes/DevSwap"], h.tmExcluded["/Volumes/DevSwap"])
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, "/Volumes/DevSwap/.fseventsd/no_log")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("B7 regression: .fseventsd/no_log written on replacement volume B: %v", statErr)
		}
		if h.addVolumeCalls != 1 {
			t.Fatalf("addVolumeCalls = %d, want 1", h.addVolumeCalls)
		}
	})

	// --- B7: Stale create-intent from a different plan ID/digest must be rejected before any write ---
	t.Run("b7_stale_create_intent_rejected_before_write", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		const uuidStale = "EEEE1111-2222-3333-4444-555555555555"
		h.apfsPlist = appendVolume(baseEmptyPlist, "disk3s8", uuidStale, "DevStale", "/Volumes/DevStale")
		h.extraDiskInfo = map[string][5]string{
			"disk3s8": {"disk3s8", "disk3", uuidStale, "DevStale", "/Volumes/DevStale"},
		}
		_ = os.MkdirAll(filepath.Join(h.root, "/Volumes/DevStale"), 0o750)
		h.spotlight["/Volumes/DevStale"] = true
		h.tmExcluded["/Volumes/DevStale"] = false

		// Plant a stale create-intent belonging to an unrelated plan ID and digest.
		staleIntent := `{
  "version": 1,
  "unit": "indexing",
  "plan_id": "indexing-create-volume-0000000000000000",
  "plan_digest": "0000000000000000000000000000000000000000000000000000000000000000",
  "container": "disk3",
  "volume_name": "DevStale",
  "target_mount_point": "/Volumes/DevStale",
  "before_uuids": ["00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002"],
  "created_at": "2026-01-01T00:00:00Z"
}
`
		intentHost := filepath.Join(h.root, "/private/var/db/agent-workstation-kit/indexing/indexing-create-intent.json")
		if err := os.WriteFile(intentHost, []byte(staleIntent), 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}

		// Stage a brand-new create plan (first with empty container so Plan succeeds, then the stale intent + volume are present at Apply/CheckPreconditions).
		h.apfsPlist = baseEmptyPlist
		_ = os.RemoveAll(filepath.Join(h.root, "/Volumes/DevStale"))
		_ = os.Remove(intentHost)

		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyCreateVolume:     "true",
				indexing.KeyCreateVolumeName: "DevStale",
			},
		}
		plan, err := eng.StageRootPlan(t.Context(), u, in, "commit-b7-stale")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}

		// Now plant the stale intent + foreign volume before ApplyRoot.
		h.apfsPlist = appendVolume(baseEmptyPlist, "disk3s8", uuidStale, "DevStale", "/Volumes/DevStale")
		_ = os.MkdirAll(filepath.Join(h.root, "/Volumes/DevStale"), 0o750)
		if err := os.WriteFile(intentHost, []byte(staleIntent), 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		if err := eng.ApplyRoot(t.Context(), u, plan, ApprovalPhrase(plan.Digest)); err == nil {
			t.Fatal("B7 regression: ApplyRoot accepted stale create-intent with mismatched PlanID/PlanDigest")
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, "/private/var/db/agent-workstation-kit/indexing/indexing-created-volume.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("B7 regression: stale intent wrote provenance file: %v", statErr)
		}
		if !h.spotlight["/Volumes/DevStale"] {
			t.Fatal("B7 regression: stale intent allowed mutating Spotlight on foreign volume")
		}
	})

	// --- B7 (fix4): Crash at AfterAddVolume (BEFORE writeCreatedVolume saves A), A replaced by B -> MUST refuse with no provenance write or setters on B ---
	t.Run("b7_crash_before_provenance_rejects_replacement_volume", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = baseEmptyPlist
		const uuidA = "AAAA5555-2222-3333-4444-555555555555"
		const uuidB = "BBBB5555-2222-3333-4444-555555555555"
		h.extraDiskInfo = map[string][5]string{}
		h.onAddVolume = func(_, name string) {
			mount := "/Volumes/" + name
			_ = os.MkdirAll(filepath.Join(h.root, mount), 0o750)
			h.apfsPlist = appendVolume(h.apfsPlist, "disk3s8", uuidA, name, mount)
			h.extraDiskInfo["disk3s8"] = [5]string{"disk3s8", "disk3", uuidA, name, mount}
			h.spotlight[mount] = true
			h.tmExcluded[mount] = false
		}
		jDir := t.TempDir()
		var crashAfterAdd = errors.New("simulated crash immediately after addVolume before provenance")
		u1 := indexing.New(indexing.Options{
			Root:              h.root,
			Runner:            h,
			ControlDir:        "/private/tmp",
			ProbePollAttempts: 1,
			ProbePollInterval: time.Millisecond,
			Owner:             contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			AfterAddVolume:    func() { panic(crashAfterAdd) },
		})
		eng1 := h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyCreateVolume:     "true",
				indexing.KeyCreateVolumeName: "DevEarlySwap",
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-b7-early")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashAfterAdd) {
					t.Fatalf("unexpected panic value: %v", r)
				}
			}()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()

		// Swap A -> B before writeCreatedVolume ever ran!
		h.mu.Lock()
		h.apfsPlist = appendVolume(baseEmptyPlist, "disk3s9", uuidB, "DevEarlySwap", "/Volumes/DevEarlySwap")
		h.extraDiskInfo = map[string][5]string{
			"disk3s9": {"disk3s9", "disk3", uuidB, "DevEarlySwap", "/Volumes/DevEarlySwap"},
		}
		h.spotlight["/Volumes/DevEarlySwap"] = true
		h.tmExcluded["/Volumes/DevEarlySwap"] = false
		h.mdutilCalls = nil
		h.tmutilCalls = nil
		h.mu.Unlock()

		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		if _, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		}); !errors.Is(err, indexing.ErrCreateRecoveryAmbiguous) {
			t.Fatalf("B7 regression: Resume after pre-provenance swap = %v, want ErrCreateRecoveryAmbiguous", err)
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, "/private/var/db/agent-workstation-kit/indexing/indexing-created-volume.json")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("B7 regression: provenance file was written for unverified replacement volume B: %v", statErr)
		}
		if !h.spotlight["/Volumes/DevEarlySwap"] || h.tmExcluded["/Volumes/DevEarlySwap"] {
			t.Fatalf("B7 regression: replacement volume B was mutated: spotlight=%v tm=%v", h.spotlight["/Volumes/DevEarlySwap"], h.tmExcluded["/Volumes/DevEarlySwap"])
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, "/Volumes/DevEarlySwap/.fseventsd/no_log")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("B7 regression: .fseventsd/no_log written on replacement volume B: %v", statErr)
		}
		for _, call := range h.mdutilCalls {
			if strings.Contains(call, " -i ") || strings.Contains(call, " -X ") || strings.Contains(call, " -E ") {
				t.Fatalf("B7 regression: mdutil setter ran on replacement volume B: %q", call)
			}
		}
		for _, call := range h.tmutilCalls {
			if strings.Contains(call, "addexclusion") {
				t.Fatalf("B7 regression: tmutil setter ran on replacement volume B: %q", call)
			}
		}
		if h.addVolumeCalls != 1 {
			t.Fatalf("addVolumeCalls = %d, want 1", h.addVolumeCalls)
		}
		// Re-planning must emit a confirmation hand-over instead of adopting B.
		pRec, err := u2.Plan(t.Context(), in)
		if err != nil {
			t.Fatalf("Plan after pre-provenance swap: %v", err)
		}
		rep := u2.LastReport()
		if len(pRec.BlockedBy) == 0 || rep.Handover == nil || rep.Handover.Status != contract.HandoverBlocked {
			t.Fatalf("B7 regression: expected blocked hand-over plan, got blocked=%v handover=%+v", pRec.BlockedBy, rep.Handover)
		}
	})
}

// B6: Rollback on failed verification or interrupted recovery through ApplyRoot
// must NEVER delete a concurrently created unowned marker or overwrite a
// pre-existing marker, while still rolling back any proven kit-created sibling.
func TestRegressionB6_RollbackProtectsUnownedMarkersThroughApplyRoot(t *testing.T) {
	t.Parallel()
	const emptyAPFSPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
</array></dict></array></dict></plist>`

	setup := func(t *testing.T) (
		h *rootIndexingFakeHost,
		wsDir, cacheRace, cacheOwned, cacheExisting string,
		raceHost, ownedHost, existingHost string,
	) {
		t.Helper()
		h = newRootIndexingFakeHost(t)
		h.apfsPlist = emptyAPFSPlist
		wsDir = "/srv/work/ws"
		cacheRace = "/private/var/cache/agent-workstation-kit/race"
		cacheOwned = "/private/var/cache/agent-workstation-kit/owned"
		cacheExisting = "/private/var/cache/agent-workstation-kit/existing"
		for _, d := range []string{wsDir, cacheRace, cacheOwned, cacheExisting, "/private/tmp"} {
			if err := os.MkdirAll(filepath.Join(h.root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		raceHost = filepath.Join(h.root, cacheRace, ".noindex")
		ownedHost = filepath.Join(h.root, cacheOwned, ".noindex")
		existingHost = filepath.Join(h.root, cacheExisting, ".noindex")
		if err := os.WriteFile(existingHost, []byte("pre-existing-v1\n"), 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		return h, wsDir, cacheRace, cacheOwned, cacheExisting, raceHost, ownedHost, existingHost
	}

	// 1. Failed verification (Spotlight probe leaks) triggers engine rollback.
	t.Run("failed_verification_rollback", func(t *testing.T) {
		t.Parallel()
		h, wsDir, cacheRace, cacheOwned, cacheExisting, raceHost, ownedHost, existingHost := setup(t)
		h.mdfindMatches[wsDir] = true // force Verify probe failure -> triggers rollback!

		u := indexing.New(indexing.Options{
			Root:                  h.root,
			Runner:                h,
			ControlDir:            "/private/tmp",
			ProbePollAttempts:     1,
			ProbePollInterval:     time.Millisecond,
			WorkspacePollAttempts: 1,
			WorkspacePollInterval: time.Millisecond,
			Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			BeforeNoIndexCreate: func(path string) {
				if path == cacheRace+"/.noindex" {
					_ = os.WriteFile(raceHost, []byte("concurrent-owner\n"), 0o600) //nolint:gosec // test fixture
					// Also simulate a concurrent edit to the pre-existing file that the kit never touched.
					_ = os.WriteFile(existingHost, []byte("pre-existing-v2\n"), 0o600) //nolint:gosec // test fixture
				}
			},
		})
		eng := h.newRootEngine(t, t.TempDir(), u, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyWorkspaceDir: wsDir,
				indexing.KeyDevFolders:   wsDir,
				indexing.KeyKitCacheDirs: cacheRace + "," + cacheOwned + "," + cacheExisting,
			},
		}
		plan, err := eng.StageRootPlan(t.Context(), u, in, "commit-b6-verify")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, plan, ApprovalPhrase(plan.Digest)); !errors.Is(err, ErrApplyFailed) {
			t.Fatalf("ApplyRoot = %v, want ErrApplyFailed from Spotlight probe failure", err)
		}
		// Concurrent creator's marker MUST survive unchanged!
		if got, err := os.ReadFile(raceHost); err != nil || string(got) != "concurrent-owner\n" { //nolint:gosec // test fixture
			t.Fatalf("B6 regression: rollback deleted/altered concurrent creator's marker: got=%q err=%v", got, err)
		}
		// Pre-existing marker's concurrent edit MUST NOT be overwritten by rollback!
		if got, err := os.ReadFile(existingHost); err != nil || string(got) != "pre-existing-v2\n" { //nolint:gosec // test fixture
			t.Fatalf("B6 regression: rollback overwrote pre-existing unowned marker: got=%q err=%v", got, err)
		}
		// Proven kit-created sibling marker MUST have been rolled back!
		if _, err := os.Lstat(ownedHost); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("proven kit-created sibling marker was not rolled back: %v", err)
		}
	})

	// 2. Interrupted ApplyRoot (crash at PointApplied) + fresh-engine Resume(RestoreOnly).
	t.Run("interrupted_recovery_restore", func(t *testing.T) {
		t.Parallel()
		h, wsDir, cacheRace, cacheOwned, cacheExisting, raceHost, ownedHost, existingHost := setup(t)
		jDir := t.TempDir()
		var crashApplied = errors.New("simulated crash at PointApplied")
		u1 := indexing.New(indexing.Options{
			Root:                  h.root,
			Runner:                h,
			ControlDir:            "/private/tmp",
			ProbePollAttempts:     1,
			ProbePollInterval:     time.Millisecond,
			WorkspacePollAttempts: 1,
			WorkspacePollInterval: time.Millisecond,
			Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			BeforeNoIndexCreate: func(path string) {
				if path == cacheRace+"/.noindex" {
					_ = os.WriteFile(raceHost, []byte("concurrent-owner-crash\n"), 0o600)    //nolint:gosec // test fixture
					_ = os.WriteFile(existingHost, []byte("pre-existing-crash-v2\n"), 0o600) //nolint:gosec // test fixture
				}
			},
		})
		eng1 := h.newRootEngine(t, jDir, u1, func(pt Point) {
			if pt == PointApplied {
				panic(crashApplied)
			}
		})
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyWorkspaceDir: wsDir,
				indexing.KeyDevFolders:   wsDir,
				indexing.KeyKitCacheDirs: cacheRace + "," + cacheOwned + "," + cacheExisting,
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-b6-crash")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashApplied) {
					t.Fatalf("unexpected panic: %v", r)
				}
			}()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()

		// Fresh engine runs Resume(RestoreOnly) -> must NOT unlink concurrent file or overwrite pre-existing file!
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		res, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			RestoreOnly: true,
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) {
				return u2, nil
			},
		})
		if err != nil {
			t.Fatalf("Resume(RestoreOnly): %v", err)
		}
		if res.Action != ResumeRestored {
			t.Fatalf("Resume action = %q, want %q", res.Action, ResumeRestored)
		}
		if got, err := os.ReadFile(raceHost); err != nil || string(got) != "concurrent-owner-crash\n" { //nolint:gosec // test fixture
			t.Fatalf("B6 regression: interrupted recovery deleted/altered concurrent creator's marker: got=%q err=%v", got, err)
		}
		if got, err := os.ReadFile(existingHost); err != nil || string(got) != "pre-existing-crash-v2\n" { //nolint:gosec // test fixture
			t.Fatalf("B6 regression: interrupted recovery overwrote pre-existing marker: got=%q err=%v", got, err)
		}
		if _, err := os.Lstat(ownedHost); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("interrupted recovery did not roll back proven kit-created sibling marker: %v", err)
		}
	})
}

// H14: Undo approval must bind the verified journal receipt and operation in
// the digest, reject invented/substituted receipts, reject unstaged or missing
// ledgers on resume, and allow missing state files ONLY with durable step completion.
func TestRegressionH14_UndoApprovalBindsVerifiedReceiptAndStepCompletion(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()
	u := h.newUnit("")
	eng := h.newRootEngine(t, jDir, u, nil)

	// Apply 1 (keep-only) then Apply 2 (full with Spotlight + TM) so ManagedState holds added keys!
	inKeep := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
			indexing.KeyKeepSpotlight:   "true",
		},
	}
	p1, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-1")
	if err != nil {
		t.Fatalf("StageRootPlan 1: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
		t.Fatalf("ApplyRoot 1: %v", err)
	}
	inFull := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-2")
	if err != nil {
		t.Fatalf("StageRootPlan 2: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
		t.Fatalf("ApplyRoot 2: %v", err)
	}

	// 1. Invented RunID not present in journal MUST be rejected by StageRootRevert!
	invented := contract.Receipt{
		RunID:      "run-invented-does-not-exist",
		Unit:       contract.UnitIndexing,
		PlanDigest: p2.Digest,
		Outcome:    contract.OutcomeVerified,
	}
	if _, err := eng.StageRootRevert(t.Context(), u, invented, "commit-h14-rev"); err == nil {
		t.Fatal("H14 regression: StageRootRevert accepted an invented receipt not in the journal")
	}

	// Read the real verified receipt written by ApplyRoot 2 from the journal.
	recEntry, err := eng.readRecord()
	if err != nil || recEntry == nil {
		t.Fatalf("readRecord: rec=%v err=%v", recEntry, err)
	}
	realRec, err := eng.readReceipt(recEntry.RunID)
	if err != nil || realRec == nil {
		t.Fatalf("readReceipt(%s): rec=%v err=%v", recEntry.RunID, realRec, err)
	}

	revPlan, err := eng.StageRootRevert(t.Context(), u, *realRec, "commit-h14-rev")
	if err != nil {
		t.Fatalf("StageRootRevert with real journal receipt: %v", err)
	}
	phrase := ApprovalPhrase(revPlan.Digest)

	// 2. Tampering with staged.Receipt inside the staged bundle MUST be rejected by RevertRoot!
	bundlePath := eng.rootPlanPath(revPlan.Digest)
	origBundle, err := os.ReadFile(bundlePath) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	tamperedBundle := strings.Replace(string(origBundle), string(realRec.RunID), "run-substituted-99999999", 1)
	if tamperedBundle == string(origBundle) {
		t.Fatal("failed to tamper staged bundle receipt")
	}
	if err := os.WriteFile(bundlePath, []byte(tamperedBundle), 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := eng.RevertRoot(t.Context(), u, revPlan, phrase); !errors.Is(err, ErrRootInputsChanged) {
		t.Fatalf("H14 regression: RevertRoot accepted tampered staged.Receipt: err=%v, want ErrRootInputsChanged", err)
	}
	if err := os.WriteFile(bundlePath, origBundle, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}

	// 3. Interrupt revert during step 1 (launchctl kickstart fails), then delete ManagedState BEFORE step 1 completed ->
	// Resume MUST reject missing ManagedState rather than silently dropping added keys (Spotlight + TM)!
	h.failKickstart = true
	if err := eng.RevertRoot(t.Context(), u, revPlan, phrase); err == nil {
		t.Fatal("expected RevertRoot to fail when kickstart fails")
	}
	h.failKickstart = false
	msHost := filepath.Join(h.root, u.ManagedStatePath())
	msBackup, err := os.ReadFile(msHost) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(msHost); err != nil {
		t.Fatal(err)
	}
	uResumeMissing := h.newUnit("")
	engResumeMissing := h.newRootEngine(t, jDir, uResumeMissing, nil)
	if _, err := engResumeMissing.Resume(t.Context(), nil, ResumeOptions{
		ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return uResumeMissing, nil },
	}); err == nil {
		t.Fatal("H14 regression: Resume accepted missing ManagedState before step 1 completed (silently dropping added keys)")
	}
	// Restore ManagedState and also test missing FirstReceipt before durable step completion -> MUST fail!
	if err := os.WriteFile(msHost, msBackup, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	firstHost := filepath.Join(h.root, u.FirstReceiptPath())
	firstBackup, err := os.ReadFile(firstHost) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	// Remove both state files and revert progress without durable step completion -> MUST fail!
	_ = os.Remove(msHost)
	_ = os.Remove(firstHost)
	_ = os.Remove(filepath.Join(h.root, "/private/var/db/agent-workstation-kit/indexing/indexing-revert-progress.json"))
	uNoSteps := h.newUnit("")
	engNoSteps := h.newRootEngine(t, jDir, uNoSteps, nil)
	if _, err := engNoSteps.Resume(t.Context(), nil, ResumeOptions{
		ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return uNoSteps, nil },
	}); err == nil {
		t.Fatal("H14 regression: Resume accepted missing state files without durable step completion")
	}
	// Restore both state files and complete the resume cleanly; all keys (including added Spotlight + TM) MUST be restored!
	if err := os.WriteFile(firstHost, firstBackup, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.WriteFile(msHost, msBackup, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	uFinish := h.newUnit("")
	engFinish := h.newRootEngine(t, jDir, uFinish, nil)
	res, err := engFinish.Resume(t.Context(), nil, ResumeOptions{
		ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return uFinish, nil },
	})
	if err != nil || res.Action != ResumeReverted {
		t.Fatalf("Resume after restoring state files: res=%+v err=%v", res, err)
	}
	if !h.spotlight["/Volumes/DevA"] || h.tmExcluded["/Volumes/DevA"] {
		t.Fatalf("resumed revert did not restore all added keys: spotlight=%v tm=%v", h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
	}

	// 4. Unstaged newly appearing ManagedState during resume MUST be rejected
	// (when staging from a legacy receipt that never journaled ManagedState)!
	t.Run("unstaged_newly_appearing_ledger_rejected_on_resume", func(t *testing.T) {
		t.Parallel()
		h2 := newRootIndexingFakeHost(t)
		jDir2 := t.TempDir()
		uApply := h2.newUnit("")
		engApply := h2.newRootEngine(t, jDir2, uApply, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p, err := engApply.StageRootPlan(t.Context(), uApply, in, "commit-h14-u")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		if err := engApply.ApplyRoot(t.Context(), uApply, p, ApprovalPhrase(p.Digest)); err != nil {
			t.Fatalf("ApplyRoot: %v", err)
		}
		// Simulate a legacy apply receipt that never journaled ManagedState,
		// and remove ManagedState before staging so it is absent from the staged bundle.
		msPath := filepath.Join(h2.root, uApply.ManagedStatePath())
		origMS, err := os.ReadFile(msPath) //nolint:gosec // test fixture
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(msPath); err != nil {
			t.Fatal(err)
		}
		recApply, found, err := engApply.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt: found=%v err=%v", found, err)
		}
		filtered := recApply.Changes[:0]
		for _, ch := range recApply.Changes {
			if ch.Target != uApply.ManagedStatePath() {
				filtered = append(filtered, ch)
			}
		}
		recApply.Changes = filtered
		if err := engApply.writeReceipt(recApply); err != nil {
			t.Fatalf("write legacy receipt without ManagedState: %v", err)
		}
		rp, err := engApply.StageRootRevert(t.Context(), uApply, recApply, "commit-h14-u-rev")
		if err != nil {
			t.Fatalf("StageRootRevert: %v", err)
		}
		// Interrupt revert at PointIntent (steps=[]), then plant an UNSTAGED ManagedState ledger!
		var crashIntent = errors.New("crash at PointIntent")
		uCrash := h2.newUnit("")
		engCrash := h2.newRootEngine(t, jDir2, uCrash, func(pt Point) {
			if pt == PointIntent {
				panic(crashIntent)
			}
		})
		func() {
			defer func() { _ = recover() }()
			_ = engCrash.RevertRoot(t.Context(), uCrash, rp, ApprovalPhrase(rp.Digest))
		}()
		if err := os.WriteFile(msPath, origMS, 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		uRes := h2.newUnit("")
		engRes := h2.newRootEngine(t, jDir2, uRes, nil)
		if _, err := engRes.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return uRes, nil },
		}); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: Resume accepted newly appearing unstaged ManagedState: err=%v, want ErrRootInputsChanged", err)
		}
	})

	// 5. SPC-001:192-198 step transitions: crash at PointApplied (after ALL undo
	// steps completed and state files removed, before writing revert receipt) ->
	// Resume allows missing state files ONLY because durable CompletedSteps proves
	// all undo steps completed, then writes the verified revert receipt and goes idle!
	t.Run("all_steps_completed_crash_before_receipt_resumes_to_idle", func(t *testing.T) {
		t.Parallel()
		h3 := newRootIndexingFakeHost(t)
		jDir3 := t.TempDir()
		u3 := h3.newUnit("")
		eng3 := h3.newRootEngine(t, jDir3, u3, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p, err := eng3.StageRootPlan(t.Context(), u3, in, "commit-h14-done")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		if err := eng3.ApplyRoot(t.Context(), u3, p, ApprovalPhrase(p.Digest)); err != nil {
			t.Fatalf("ApplyRoot: %v", err)
		}
		recApply, found, err := eng3.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt: found=%v err=%v", found, err)
		}
		rp, err := eng3.StageRootRevert(t.Context(), u3, recApply, "commit-h14-done-rev")
		if err != nil {
			t.Fatalf("StageRootRevert: %v", err)
		}
		var crashApplied = errors.New("crash right after all revert steps, before receipt")
		uCrash := h3.newUnit("")
		engCrash := h3.newRootEngine(t, jDir3, uCrash, func(pt Point) {
			if pt == PointApplied {
				panic(crashApplied)
			}
		})
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashApplied) {
					t.Fatalf("unexpected panic: %v", r)
				}
			}()
			_ = engCrash.RevertRoot(t.Context(), uCrash, rp, ApprovalPhrase(rp.Digest))
		}()
		// Verify record durably recorded all 3 completed steps and state files are gone.
		midRec, err := engCrash.readRecord()
		if err != nil || midRec == nil || midRec.Op != OpRevert || midRec.Status != StatusReverting || len(midRec.CompletedSteps) != 3 {
			t.Fatalf("record after all steps completed = %+v (err=%v), want 3 CompletedSteps", midRec, err)
		}
		uRes := h3.newUnit("")
		engRes := h3.newRootEngine(t, jDir3, uRes, nil)
		res, err := engRes.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return uRes, nil },
		})
		if err != nil || res.Action != ResumeReverted {
			t.Fatalf("Resume after all steps completed: res=%+v err=%v", res, err)
		}
		endRec, err := engRes.readRecord()
		if err != nil || endRec == nil || endRec.Status != StatusIdle {
			t.Fatalf("final record = %+v (err=%v), want StatusIdle", endRec, err)
		}
		revReceipt, err := engRes.readReceipt(midRec.RunID)
		if err != nil || revReceipt == nil || revReceipt.Outcome != contract.OutcomeVerified {
			t.Fatalf("revert receipt = %+v (err=%v), want OutcomeVerified for same RunID %s", revReceipt, err, midRec.RunID)
		}
	})
}

// An apply of indexing that was cut off after its changes is put back with an
// approval that names the run. The approval of the apply itself does not fit.
func TestInterruptedIndexingApplyIsClosedWithItsOwnApproval(t *testing.T) {
	t.Parallel()
	h, journal := newRootIndexingFakeHost(t), t.TempDir()
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	errCut := errors.New("power cut")
	u := h.newUnit("")
	eng := h.newRootEngine(t, journal, u, func(p Point) {
		if p == PointApplied {
			panic(errCut)
		}
	})
	approved, err := eng.StageRootPlan(t.Context(), u, in, "commit")
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if r := recover(); r != errCut { //nolint:errorlint // the exact value this test panics with
				t.Fatalf("the apply ended with %v, want the power cut", r)
			}
		}()
		_ = eng.ApplyRoot(t.Context(), u, approved, ApprovalPhrase(approved.Digest))
	}()

	u = h.newUnit("")
	eng = h.newRootEngine(t, journal, u, nil)
	table := platformtest.NewProcessTable("boot-idx-2")
	eng.opts.Inspector = table.Inspector(table.Spawn())
	p, open, err := eng.InterruptedRootApply(t.Context())
	if err != nil || !open || p.Unit != contract.UnitIndexing || len(p.Changes) < 2 {
		t.Fatalf("interrupted apply = %+v, %t, %v; want its changes and the journal", p, open, err)
	}
	if err := eng.ApplyRoot(t.Context(), u, approved, ApprovalPhrase(approved.Digest)); !errors.Is(err, ErrRecoveryPending) {
		t.Fatalf("the approval of the apply = %v, want %v", err, ErrRecoveryPending)
	}
	if err := eng.ApplyRoot(t.Context(), u, p, ApprovalPhrase(approved.Digest)); !errors.Is(err, ErrRootApprovalRequired) {
		t.Fatalf("the earlier value for the put-back = %v, want %v", err, ErrRootApprovalRequired)
	}
	if err := eng.ApplyRoot(t.Context(), u, p, ApprovalPhrase(p.Digest)); err != nil {
		t.Fatalf("put back: %v", err)
	}
	if _, open, err := eng.InterruptedRootApply(t.Context()); err != nil || open {
		t.Fatalf("after the put-back: open = %t, %v", open, err)
	}
	// The same plan again proves that the machine is as before the apply.
	again, err := eng.StageRootPlan(t.Context(), u, in, "commit")
	if err != nil || again.Digest != approved.Digest {
		t.Fatalf("plan after the put-back = %s, %v; want %s", again.Digest, err, approved.Digest)
	}
}

// H16: Revert commands must run inside the engine's supervised containment and
// be drained by Resume when interrupted mid-command (SPC-001:247-256).
func TestRegressionH16_RevertCommandsSupervisedAndDrainedOnResume(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()
	u := h.newUnit("")
	eng := h.newRootEngine(t, jDir, u, nil)

	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	applyPlan, err := eng.StageRootPlan(t.Context(), u, in, "commit-h16")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), u, applyPlan, ApprovalPhrase(applyPlan.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}
	recApply, err := eng.readRecord()
	if err != nil || recApply == nil {
		t.Fatalf("readRecord: %v", err)
	}
	verifiedRec, err := eng.readReceipt(recApply.RunID)
	if err != nil || verifiedRec == nil {
		t.Fatalf("readReceipt: %v", err)
	}

	// Wire a tracked containment that captures every supervised command and crashes mid-command on `mdutil -i on`.
	table := platformtest.NewProcessTable("boot-h16")
	self := table.Spawn()
	cont := platformtest.NewContainment(table)
	var supervisedCmds []string
	var crashMidRevert = errors.New("simulated crash during supervised revert mdutil")
	var liveContainmentName string
	var liveChild platform.ProcessIdentity
	var engRev *Engine
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		supervisedCmds = append(supervisedCmds, strings.Join(spec.Argv, " "))
		if len(spec.Argv) >= 3 && filepath.Base(spec.Argv[0]) == "mdutil" && spec.Argv[1] == "-i" && spec.Argv[2] == "on" {
			// Verify the engine durably recorded this containment in record.json BEFORE running!
			curRec, rErr := engRev.readRecord()
			if rErr != nil || curRec == nil || curRec.Command == nil || curRec.Command.Finished || !curRec.Command.Supervisor.Valid() {
				t.Errorf("H16: record.Command not durably recorded during live revert command: %+v (err=%v)", curRec, rErr)
			} else {
				liveContainmentName = curRec.Command.Name
				liveChild = curRec.Command.Supervisor
			}
			panic(crashMidRevert)
		}
		res, runErr := h.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, runErr
	})

	uRev := h.newUnit("")
	engRev, err = New(Options{
		JournalDir:  filepath.Join(jDir, "journal"),
		HostLock:    filepath.Join(jDir, "host.lock"),
		Root:        h.root,
		Scope:       contract.ScopeRoot,
		Containment: cont,
		Inspector:   table.Inspector(self),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderIndexing: uRev.Provider(),
		},
		isRoot: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	revPlan, err := engRev.StageRootRevert(t.Context(), uRev, *verifiedRec, "commit-h16-rev")
	if err != nil {
		t.Fatalf("StageRootRevert: %v", err)
	}
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("H16 regression: revert mdutil -i on bypassed containment and did not hit supervised hook")
			}
			if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashMidRevert) {
				t.Fatalf("unexpected panic: %v", r)
			}
		}()
		_ = engRev.RevertRoot(t.Context(), uRev, revPlan, ApprovalPhrase(revPlan.Digest))
	}()
	if len(supervisedCmds) == 0 || liveContainmentName == "" || !liveChild.Valid() {
		t.Fatalf("H16 regression: no supervised revert command recorded: cmds=%v name=%q child=%+v", supervisedCmds, liveContainmentName, liveChild)
	}

	// Simulate executor died while child in containment is still alive!
	table.Kill(self)
	if !cont.Busy(liveContainmentName) {
		t.Fatalf("expected containment %q to remain busy after mid-command crash", liveContainmentName)
	}

	// 1. If the interrupted revert containment cannot be emptied, Resume MUST fail closed with exit 4 (ErrEmptinessUnknown).
	unkillableCont := platformtest.NewContainment(table)
	unkillableCont.SetBusy(liveContainmentName, true)
	unkillableCont.SetUnkillable(liveContainmentName)
	uBlocked := h.newUnit("")
	engBlocked, err := New(Options{
		JournalDir:  filepath.Join(jDir, "journal"),
		HostLock:    filepath.Join(jDir, "host.lock"),
		Root:        h.root,
		Scope:       contract.ScopeRoot,
		Containment: unkillableCont,
		Inspector:   table.Inspector(table.Spawn()),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderIndexing: uBlocked.Provider(),
		},
		isRoot: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("engine.New blocked: %v", err)
	}
	if _, err := engBlocked.Resume(t.Context(), nil, ResumeOptions{
		ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return uBlocked, nil },
	}); !errors.Is(err, ErrEmptinessUnknown) || ExitCode(err) != contract.ExitRecoveryBlocks {
		t.Fatalf("H16: unkillable revert containment returned %v (exit %d), want ErrEmptinessUnknown (exit 4)", err, ExitCode(err))
	}

	// 2. Fresh engine sharing the host containment daemon drains the live containment and finishes revert cleanly!
	uResume := h.newUnit("")
	self2 := table.Spawn()
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, runErr := h.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, runErr
	})
	engResume, err := New(Options{
		JournalDir:  filepath.Join(jDir, "journal"),
		HostLock:    filepath.Join(jDir, "host.lock"),
		Root:        h.root,
		Scope:       contract.ScopeRoot,
		Containment: cont,
		Inspector:   table.Inspector(self2),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderIndexing: uResume.Provider(),
		},
		isRoot: func() bool { return true },
	})
	if err != nil {
		t.Fatalf("engine.New resume: %v", err)
	}
	res, err := engResume.Resume(t.Context(), nil, ResumeOptions{
		ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return uResume, nil },
	})
	if err != nil || res.Action != ResumeReverted {
		t.Fatalf("Resume after mid-command revert crash: res=%+v err=%v", res, err)
	}
	if !cont.Killed(liveContainmentName) || cont.Busy(liveContainmentName) {
		t.Fatalf("H16 regression: Resume did not drain containment %q (killed=%v busy=%v)",
			liveContainmentName, cont.Killed(liveContainmentName), cont.Busy(liveContainmentName))
	}
	drainedMatch := false
	for _, ec := range cont.EmptyCalls() {
		if ec.Name == liveContainmentName && ec.Opts.Supervisor == liveChild {
			drainedMatch = true
			break
		}
	}
	if !drainedMatch {
		t.Fatalf("H16 regression: EmptyCalls %+v did not drain containment %q with supervisor %+v",
			cont.EmptyCalls(), liveContainmentName, liveChild)
	}
	if !h.spotlight["/Volumes/DevA"] || h.tmExcluded["/Volumes/DevA"] {
		t.Fatalf("Resume did not finish reverting state: spotlight=%v tm=%v", h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
	}
}

// H17: Refusing late drift through ApplyRoot (Spotlight turns ON after engine
// backup snapshotted it OFF) must mark the refusal as ErrApplyPreflight and run
// ZERO setters (no rollback turning Spotlight back off!).
func TestRegressionH17_DriftRefusalThroughApplyRootRunsZeroSetters(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()
	u := h.newUnit("")
	eng := h.newRootEngine(t, jDir, u, nil)

	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	p1, err := eng.StageRootPlan(t.Context(), u, in, "commit-h17-1")
	if err != nil {
		t.Fatalf("StageRootPlan 1: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
		t.Fatalf("ApplyRoot 1: %v", err)
	}

	// Stage a converged (no-change) repeat plan.
	u2 := h.newUnit("")
	eng2 := h.newRootEngine(t, jDir, u2, func(pt Point) {
		if pt == PointIntent {
			// Turn Spotlight back ON AFTER engine.backup snapshotted it OFF,
			// and right BEFORE u2.Apply checks live drift!
			h.mu.Lock()
			h.spotlight["/Volumes/DevA"] = true
			h.mdutilCalls = nil
			h.tmutilCalls = nil
			h.mu.Unlock()
		}
	})
	p2, err := eng2.StageRootPlan(t.Context(), u2, in, "commit-h17-2")
	if err != nil {
		t.Fatalf("StageRootPlan 2: %v", err)
	}
	restartsBefore := h.fseventsRestarts
	err = eng2.ApplyRoot(t.Context(), u2, p2, ApprovalPhrase(p2.Digest))
	if !errors.Is(err, indexing.ErrPlanDrift) || !errors.Is(err, contract.ErrApplyPreflight) {
		t.Fatalf("H17 regression: ApplyRoot on Spotlight drift = %v, want ErrPlanDrift wrapping ErrApplyPreflight", err)
	}
	if errors.Is(err, ErrApplyFailed) {
		t.Fatalf("H17 regression: ApplyRoot ran rollback (ErrApplyFailed) on pre-mutation drift refusal: %v", err)
	}
	if !h.spotlight["/Volumes/DevA"] {
		t.Fatal("H17 regression: rollback turned Spotlight back OFF after pre-mutation drift refusal")
	}
	for _, call := range h.mdutilCalls {
		if strings.Contains(call, " -i ") || strings.Contains(call, " -X ") || strings.Contains(call, " -E ") {
			t.Fatalf("H17 regression: mutating mdutil call ran on drift refusal: %q", call)
		}
	}
	for _, call := range h.tmutilCalls {
		if strings.Contains(call, "addexclusion") || strings.Contains(call, "removeexclusion") {
			t.Fatalf("H17 regression: mutating tmutil call ran on drift refusal: %q", call)
		}
	}
	if h.fseventsRestarts != restartsBefore {
		t.Fatalf("H17 regression: fseventsd restarted on drift refusal: got %d, want %d", h.fseventsRestarts, restartsBefore)
	}
}

// M8: An unresolved-workspace no-volume handover plan (OutcomeDeferred, empty
// Verify.Argv) applied through ApplyRoot must keep the handover pending (exit 3,
// no rollback of kit .noindex markers or receipts) until the person supplies
// the workspace and verifies it.
func TestRegressionM8_UnresolvedWorkspaceRootApplyKeepsHandoverPending(t *testing.T) {
	t.Parallel()
	const emptyAPFSPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
</array></dict></array></dict></plist>`

	h := newRootIndexingFakeHost(t)
	h.apfsPlist = emptyAPFSPlist
	const cacheDir = "/private/var/cache/agent-workstation-kit/build"
	if err := os.MkdirAll(filepath.Join(h.root, cacheDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.root, "/private/tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	jDir := t.TempDir()
	u := h.newUnit("")
	eng := h.newRootEngine(t, jDir, u, nil)

	// No workspace_dir, no dev_folders, no HomeDir -> unresolved workspace handover!
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyKitCacheDirs: cacheDir,
		},
	}
	plan, err := eng.StageRootPlan(t.Context(), u, in, "commit-m8")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if plan.Outcome == nil || *plan.Outcome != contract.OutcomeDeferred {
		t.Fatalf("plan.Outcome = %v, want OutcomeDeferred", plan.Outcome)
	}

	err = eng.ApplyRoot(t.Context(), u, plan, ApprovalPhrase(plan.Digest))
	if ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("M8 regression: ApplyRoot on unresolved workspace returned %v (exit %d), want exit 3 (hand-over pending, no rollback)", err, ExitCode(err))
	}
	if errors.Is(err, ErrApplyFailed) {
		t.Fatalf("M8 regression: ApplyRoot rolled back deferred handover: %v", err)
	}
	// Kit .noindex marker and first-apply receipt MUST survive (NOT rolled back)!
	if _, statErr := os.Lstat(filepath.Join(h.root, cacheDir, ".noindex")); statErr != nil {
		t.Fatalf("M8 regression: kit .noindex marker was rolled back: %v", statErr)
	}
	if _, exists, readErr := u.ReadFirstReceipt(); readErr != nil || !exists {
		t.Fatalf("M8 regression: first-apply receipt was rolled back: exists=%v err=%v", exists, readErr)
	}
	// Journal record must be idle with an OutcomeDeferred receipt (pending human verification).
	rec, err := eng.readRecord()
	if err != nil || rec == nil || rec.Status != StatusIdle {
		t.Fatalf("journal record = %+v (err=%v), want StatusIdle", rec, err)
	}
	receipt, err := eng.readReceipt(rec.RunID)
	if err != nil || receipt == nil || receipt.Outcome != contract.OutcomeDeferred {
		t.Fatalf("journal receipt = %+v (err=%v), want OutcomeDeferred", receipt, err)
	}

	// Once the person configures/supplies a workspace, explicit verification succeeds!
	const wsDir = "/srv/homes/dev/workspace"
	if err := os.MkdirAll(filepath.Join(h.root, wsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	ver, err := u.VerifyCurrent(t.Context(), wsDir)
	if err != nil || ver.Outcome != contract.OutcomeVerified {
		t.Fatalf("VerifyCurrent with supplied workspace = %+v (err=%v), want OutcomeVerified", ver, err)
	}
}

// H14 (fix4): Missing or rolled-back ManagedState BEFORE StageRootRevert must
// be refused against the last journaled write digest so undo never drops added
// keys (Spotlight + Time Machine) and discards the first-apply receipt.
func TestRegressionH14_PreStagingMissingOrRolledBackLedgerRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		rollback bool
	}{
		{name: "missing_ledger_before_staging", rollback: false},
		{name: "rolled_back_ledger_before_staging", rollback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRootIndexingFakeHost(t)
			jDir := t.TempDir()
			u := h.newUnit("")
			eng := h.newRootEngine(t, jDir, u, nil)

			// Apply 1: keep_spotlight=true (manages FSEvents only).
			inKeep := contract.Inputs{
				Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
				Config: map[contract.ConfigKey]string{
					indexing.KeyVolumePath:      "/Volumes/DevA",
					indexing.KeyVolumeConfirmed: "true",
					indexing.KeyKeepSpotlight:   "true",
				},
			}
			p1, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-pre-1")
			if err != nil {
				t.Fatalf("StageRootPlan 1: %v", err)
			}
			if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
				t.Fatalf("ApplyRoot 1: %v", err)
			}
			msHost := filepath.Join(h.root, u.ManagedStatePath())
			msV1, err := os.ReadFile(msHost) //nolint:gosec // test fixture
			if err != nil {
				t.Fatalf("read ManagedState v1: %v", err)
			}

			// Apply 2: full (adds Spotlight + Time Machine exclusion to ManagedState v2).
			inFull := contract.Inputs{
				Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
				Config: map[contract.ConfigKey]string{
					indexing.KeyVolumePath:      "/Volumes/DevA",
					indexing.KeyVolumeConfirmed: "true",
				},
			}
			p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-pre-2")
			if err != nil {
				t.Fatalf("StageRootPlan 2: %v", err)
			}
			if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
				t.Fatalf("ApplyRoot 2: %v", err)
			}
			realRec, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
			if err != nil || !found {
				t.Fatalf("LatestVerifiedReceipt: found=%v err=%v", found, err)
			}

			// Mutate ManagedState BEFORE StageRootRevert (either delete or roll back to v1).
			if tc.rollback {
				if err := os.WriteFile(msHost, msV1, 0o600); err != nil { //nolint:gosec // test fixture
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(msHost); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := eng.StageRootRevert(t.Context(), u, realRec, "commit-h14-pre-rev"); !errors.Is(err, ErrRootInputsChanged) {
				t.Fatalf("H14 regression (%s): StageRootRevert = %v, want ErrRootInputsChanged", tc.name, err)
			}
		})
	}
}

// M8 (fix4): Interruptions at PointReceipt and PointIdle during a deferred
// hand-over apply must leave strictly one durable open hand-over record until
// explicit verification succeeds.
func TestRegressionM8_DeferredHandoverInterruptionsRecordPendingAction(t *testing.T) {
	t.Parallel()
	const emptyAPFSPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
</array></dict></array></dict></plist>`

	for _, tc := range []struct {
		name          string
		faultPoint    Point
		wantResumeAct ResumeAction
	}{
		{name: "interrupt_at_PointReceipt", faultPoint: PointReceipt, wantResumeAct: ResumeCompleted},
		{name: "interrupt_at_PointIdle", faultPoint: PointIdle, wantResumeAct: ResumeNothing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRootIndexingFakeHost(t)
			h.apfsPlist = emptyAPFSPlist
			const cacheDir = "/private/var/cache/agent-workstation-kit/m8-int"
			if err := os.MkdirAll(filepath.Join(h.root, cacheDir), 0o700); err != nil {
				t.Fatal(err)
			}
			jDir := t.TempDir()
			u1 := h.newUnit("")
			crashErr := errors.New("simulated crash at " + string(tc.faultPoint))
			eng1 := h.newRootEngine(t, jDir, u1, func(pt Point) {
				if pt == tc.faultPoint {
					panic(crashErr)
				}
			})
			in := contract.Inputs{
				Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
				Config: map[contract.ConfigKey]string{
					indexing.KeyKitCacheDirs: cacheDir,
				},
			}
			plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-m8-int")
			if err != nil {
				t.Fatalf("StageRootPlan: %v", err)
			}
			func() {
				defer func() {
					r := recover()
					if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashErr) {
						t.Fatalf("unexpected panic value: %v", r)
					}
				}()
				_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
			}()

			// Fresh process runs Resume.
			u2 := h.newUnit("")
			eng2 := h.newRootEngine(t, jDir, u2, nil)
			res, err := eng2.Resume(t.Context(), nil, ResumeOptions{
				ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
			})
			if err != nil {
				t.Fatalf("Resume after %s failed: %v", tc.faultPoint, err)
			}
			if res.Action != tc.wantResumeAct {
				t.Fatalf("Resume action = %q, want %q", res.Action, tc.wantResumeAct)
			}

			// Exactly ONE durable open hand-over entry must exist in handovers/.
			hoDir := filepath.Join(eng2.opts.JournalDir, handoversDir)
			entries, readErr := os.ReadDir(hoDir)
			if readErr != nil || len(entries) != 1 {
				t.Fatalf("M8 regression (%s): expected 1 pending hand-over entry, got entries=%v err=%v", tc.name, entries, readErr)
			}
			hoData, err := os.ReadFile(filepath.Join(hoDir, entries[0].Name())) //nolint:gosec // test fixture
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(hoData), `"status": "open"`) || !strings.Contains(string(hoData), `"unit": "indexing"`) {
				t.Fatalf("M8 regression (%s): unexpected hand-over content: %s", tc.name, hoData)
			}
			// Marker and first-apply receipt survived, record is idle with deferred receipt.
			if _, statErr := os.Lstat(filepath.Join(h.root, cacheDir, ".noindex")); statErr != nil {
				t.Fatalf("M8 regression (%s): .noindex missing: %v", tc.name, statErr)
			}
			if _, exists, readErr := u2.ReadFirstReceipt(); readErr != nil || !exists {
				t.Fatalf("M8 regression (%s): first-apply receipt missing: exists=%v err=%v", tc.name, exists, readErr)
			}
			rec, err := eng2.readRecord()
			if err != nil || rec == nil || rec.Status != StatusIdle {
				t.Fatalf("journal record = %+v (err=%v), want StatusIdle", rec, err)
			}
			receipt, err := eng2.readReceipt(rec.RunID)
			if err != nil || receipt == nil || receipt.Outcome != contract.OutcomeDeferred {
				t.Fatalf("journal receipt = %+v (err=%v), want OutcomeDeferred", receipt, err)
			}

			// Explicit verification succeeds once workspace is supplied.
			const wsDir = "/srv/homes/dev/workspace-m8"
			if err := os.MkdirAll(filepath.Join(h.root, wsDir), 0o700); err != nil {
				t.Fatal(err)
			}
			ver, err := u2.VerifyCurrent(t.Context(), wsDir)
			if err != nil || ver.Outcome != contract.OutcomeVerified {
				t.Fatalf("VerifyCurrent = %+v (err=%v), want OutcomeVerified", ver, err)
			}
		})
	}
}

// M9 (fix4): A crash between Linkat and temporary-name cleanup leaves two
// links to the kit-created inode. Rollback must remove BOTH links cleanly so
// reapply records the marker as kit-owned, without weakening protection for
// foreign hard links.
func TestRegressionM9_NoIndexLinkBeforeTempCleanupRollsBackAndProtectsForeignLinks(t *testing.T) {
	t.Parallel()
	const emptyAPFSPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
</array></dict></array></dict></plist>`

	t.Run("crash_between_link_and_temp_cleanup_rolls_back_and_reapplies_owned", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = emptyAPFSPlist
		const (
			wsDir    = "/srv/homes/dev/ws-m9"
			cacheDir = "/private/var/cache/agent-workstation-kit/m9-crash"
		)
		for _, d := range []string{wsDir, cacheDir} {
			if err := os.MkdirAll(filepath.Join(h.root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		jDir := t.TempDir()
		crashLink := errors.New("simulated crash right after Linkat before temp cleanup")
		u1 := indexing.New(indexing.Options{
			Root:                  h.root,
			Runner:                h,
			ControlDir:            "/private/tmp",
			ProbePollAttempts:     1,
			ProbePollInterval:     time.Millisecond,
			WorkspacePollAttempts: 1,
			WorkspacePollInterval: time.Millisecond,
			Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			AfterNoIndexLink:      func(string) { panic(crashLink) },
		})
		eng1 := h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyWorkspaceDir: wsDir,
				indexing.KeyDevFolders:   wsDir,
				indexing.KeyKitCacheDirs: cacheDir,
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-m9-1")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashLink) {
					t.Fatalf("unexpected panic value: %v", r)
				}
			}()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()

		// Confirm the interrupted state has BOTH .noindex and the temp link in cacheDir.
		entriesBefore, err := os.ReadDir(filepath.Join(h.root, cacheDir))
		if err != nil || len(entriesBefore) != 2 {
			t.Fatalf("expected 2 links (.noindex + temp) after M9 crash, got %v (err=%v)", entriesBefore, err)
		}

		// Fresh process runs Resume (restores both links, then reapplies cleanly).
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		res, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		})
		if err != nil {
			t.Fatalf("Resume after M9 crash failed: %v", err)
		}
		if res.Action != ResumeReapplied {
			t.Fatalf("Resume action = %q, want %q", res.Action, ResumeReapplied)
		}

		// No temporary link may survive after restore+reapply; only .noindex may exist.
		entriesAfter, err := os.ReadDir(filepath.Join(h.root, cacheDir))
		if err != nil || len(entriesAfter) != 1 || entriesAfter[0].Name() != ".noindex" {
			t.Fatalf("M9 regression: expected only .noindex after Resume, got %v (err=%v)", entriesAfter, err)
		}
		// Reapply MUST have created and recorded .noindex as kit-owned (NOT skipped as pre-existing)!
		firstRec, exists, err := u2.ReadFirstReceipt()
		if err != nil || !exists {
			t.Fatalf("ReadFirstReceipt: exists=%v err=%v", exists, err)
		}
		wantMarker := filepath.Join(cacheDir, ".noindex")
		if len(firstRec.CreatedMarkers) != 1 || firstRec.CreatedMarkers[0].Path != wantMarker {
			t.Fatalf("M9 regression: reapply treated leaked .noindex as pre-existing; CreatedMarkers=%+v", firstRec.CreatedMarkers)
		}
	})

	t.Run("foreign_hard_link_still_protected_on_rollback", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = emptyAPFSPlist
		const (
			wsDir    = "/srv/homes/dev/ws-m9-foreign"
			cacheDir = "/private/var/cache/agent-workstation-kit/m9-foreign"
		)
		for _, d := range []string{wsDir, cacheDir} {
			if err := os.MkdirAll(filepath.Join(h.root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		jDir := t.TempDir()
		crashLink := errors.New("crash after link for foreign-link test")
		u1 := indexing.New(indexing.Options{
			Root:                  h.root,
			Runner:                h,
			ControlDir:            "/private/tmp",
			ProbePollAttempts:     1,
			ProbePollInterval:     time.Millisecond,
			WorkspacePollAttempts: 1,
			WorkspacePollInterval: time.Millisecond,
			Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			AfterNoIndexLink:      func(string) { panic(crashLink) },
		})
		eng1 := h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyWorkspaceDir: wsDir,
				indexing.KeyDevFolders:   wsDir,
				indexing.KeyKitCacheDirs: cacheDir,
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-m9-foreign")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() { _ = recover() }()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()

		// Add a 3rd foreign hard link to the marker inode (Nlink becomes 3, exceeding expected 2).
		foreignPath := filepath.Join(h.root, cacheDir, "foreign-link")
		if err := os.Link(filepath.Join(h.root, cacheDir, ".noindex"), foreignPath); err != nil {
			t.Fatalf("create foreign hard link: %v", err)
		}

		// Restore-only Resume must leave the foreign-linked .noindex intact.
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		if _, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			RestoreOnly:     true,
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		}); err != nil {
			t.Fatalf("RestoreOnly Resume with foreign hard link failed: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, cacheDir, ".noindex")); statErr != nil {
			t.Fatalf("M9 regression: rollback unlinked .noindex despite foreign hard link: %v", statErr)
		}
		if _, statErr := os.Lstat(foreignPath); statErr != nil {
			t.Fatalf("foreign hard link missing: %v", statErr)
		}
	})

	t.Run("foreign_hard_link_after_temp_cleanup_still_protected", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = emptyAPFSPlist
		const (
			wsDir    = "/srv/homes/dev/ws-m9-post"
			cacheDir = "/private/var/cache/agent-workstation-kit/m9-post"
		)
		for _, d := range []string{wsDir, cacheDir} {
			if err := os.MkdirAll(filepath.Join(h.root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		jDir := t.TempDir()
		u1 := h.newUnit("")
		crashApplied := errors.New("crash at PointApplied after normal cleanup")
		eng1 := h.newRootEngine(t, jDir, u1, func(pt Point) {
			if pt == PointApplied {
				panic(crashApplied)
			}
		})
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyWorkspaceDir: wsDir,
				indexing.KeyDevFolders:   wsDir,
				indexing.KeyKitCacheDirs: cacheDir,
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-m9-post")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() { _ = recover() }()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()

		// Add a foreign hard link AFTER temp cleanup (Nlink becomes 2, no temp file).
		foreignPath := filepath.Join(h.root, cacheDir, "foreign-post")
		if err := os.Link(filepath.Join(h.root, cacheDir, ".noindex"), foreignPath); err != nil {
			t.Fatalf("create foreign hard link: %v", err)
		}

		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		if _, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			RestoreOnly:     true,
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		}); err != nil {
			t.Fatalf("RestoreOnly Resume with post-cleanup foreign hard link failed: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, cacheDir, ".noindex")); statErr != nil {
			t.Fatalf("M9 regression: rollback unlinked .noindex despite post-cleanup foreign hard link: %v", statErr)
		}
		if _, statErr := os.Lstat(foreignPath); statErr != nil {
			t.Fatalf("foreign hard link missing: %v", statErr)
		}
	})
}

// H14 (fix5): Clock reversal between applies must never let journal replay
// prefer stale v1 over causally newer v2, and deleting or rolling back the
// ledger must be refused before reapply can write a fresh ledger or break chain
// continuity.
func TestRegressionH14_ClockReversalAndLedgerContinuity(t *testing.T) {
	t.Parallel()

	t.Run("clock_reversal_intact_v2_restores_all_keys", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		eng.opts.Now = func() time.Time { return now }

		// Apply 1 at T1=12:00: keep_spotlight=true (FSEvents only, ManagedState v1).
		inKeep := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
				indexing.KeyKeepSpotlight:   "true",
			},
		}
		p1, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-cr-1")
		if err != nil {
			t.Fatalf("StageRootPlan 1: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
			t.Fatalf("ApplyRoot 1: %v", err)
		}

		// Step wall clock backward to T2=11:00 (< T1) before Apply 2.
		now = time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)

		// Apply 2 at T2=11:00: full apply (adds Spotlight + Time Machine, ManagedState v1 -> v2).
		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-cr-2")
		if err != nil {
			t.Fatalf("StageRootPlan 2: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
			t.Fatalf("ApplyRoot 2: %v", err)
		}
		if h.spotlight["/Volumes/DevA"] || !h.tmExcluded["/Volumes/DevA"] {
			t.Fatalf("expected Spotlight disabled and TM excluded after Apply 2: spotlight=%v tm=%v",
				h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
		}

		rec, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt: found=%v err=%v", found, err)
		}

		// With intact v2 on disk, StageRootRevert and RevertRoot MUST succeed
		// and restore FSEvents, Spotlight, and Time Machine.
		revPlan, err := eng.StageRootRevert(t.Context(), u, rec, "commit-h14-cr-rev")
		if err != nil {
			t.Fatalf("H14 regression: StageRootRevert rejected intact v2 after clock reversal: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, revPlan, ApprovalPhrase(revPlan.Digest)); err != nil {
			t.Fatalf("RevertRoot failed after clock reversal: %v", err)
		}
		if !h.spotlight["/Volumes/DevA"] || h.tmExcluded["/Volumes/DevA"] {
			t.Fatalf("H14 regression: undo after clock reversal failed to restore Spotlight and TM: spotlight=%v tm=%v",
				h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
		}
		if _, err := os.Lstat(filepath.Join(h.root, "/Volumes/DevA/.fseventsd/no_log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("H14 regression: .fseventsd/no_log still exists after undo: %v", err)
		}
	})

	t.Run("clock_reversal_rolled_back_v1_refused", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		eng.opts.Now = func() time.Time { return now }

		inKeep := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
				indexing.KeyKeepSpotlight:   "true",
			},
		}
		p1, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-crr-1")
		if err != nil {
			t.Fatalf("StageRootPlan 1: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
			t.Fatalf("ApplyRoot 1: %v", err)
		}
		msHost := filepath.Join(h.root, u.ManagedStatePath())
		msV1, err := os.ReadFile(msHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatalf("read ManagedState v1: %v", err)
		}

		// Step clock backward before Apply 2.
		now = time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)
		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-crr-2")
		if err != nil {
			t.Fatalf("StageRootPlan 2: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
			t.Fatalf("ApplyRoot 2: %v", err)
		}
		rec, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt: found=%v err=%v", found, err)
		}

		// Roll back ManagedState to v1 before staging revert.
		if err := os.WriteFile(msHost, msV1, 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		if _, err := eng.StageRootRevert(t.Context(), u, rec, "commit-h14-crr-rev"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: StageRootRevert accepted rolled-back v1 after clock reversal: err=%v, want ErrRootInputsChanged", err)
		}
	})

	t.Run("delete_v2_and_repeat_keep_only_apply_refused", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)

		inKeep := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
				indexing.KeyKeepSpotlight:   "true",
			},
		}
		p1, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-del-1")
		if err != nil {
			t.Fatalf("StageRootPlan 1: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
			t.Fatalf("ApplyRoot 1: %v", err)
		}

		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-del-2")
		if err != nil {
			t.Fatalf("StageRootPlan 2: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
			t.Fatalf("ApplyRoot 2: %v", err)
		}

		// Also pre-stage a keep-only plan while v2 is still intact.
		pKeepStaged, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-del-pre")
		if err != nil {
			t.Fatalf("StageRootPlan keep pre-delete: %v", err)
		}

		// Delete ManagedState v2.
		msHost := filepath.Join(h.root, u.ManagedStatePath())
		if err := os.Remove(msHost); err != nil {
			t.Fatal(err)
		}

		// Staging a fresh keep-only reapply MUST refuse because v2 is missing.
		if _, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-del-3"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: StageRootPlan allowed keep-only reapply after deleting v2: err=%v, want ErrRootInputsChanged", err)
		}
		// Executing an already-staged keep-only plan MUST also refuse before writing a fresh ledger.
		if err := eng.ApplyRoot(t.Context(), u, pKeepStaged, ApprovalPhrase(pKeepStaged.Digest)); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: ApplyRoot allowed pre-staged keep-only reapply after deleting v2: err=%v, want ErrRootInputsChanged", err)
		}
		// ManagedState must NOT have been recreated as an FSEvents-only ledger.
		if _, statErr := os.Lstat(msHost); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("H14 regression: deleted ManagedState was recreated by refused reapply: %v", statErr)
		}
	})

	t.Run("broken_double_create_journal_chain_refused", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)

		inKeep := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
				indexing.KeyKeepSpotlight:   "true",
			},
		}
		p1, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-brk-1")
		if err != nil {
			t.Fatalf("StageRootPlan 1: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
			t.Fatalf("ApplyRoot 1: %v", err)
		}
		msHost := filepath.Join(h.root, u.ManagedStatePath())
		msV1, err := os.ReadFile(msHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatal(err)
		}

		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-brk-2")
		if err != nil {
			t.Fatalf("StageRootPlan 2: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
			t.Fatalf("ApplyRoot 2: %v", err)
		}

		// Simulate a broken journal where a third verified receipt records a
		// brand-new ActionCreate on ManagedState without any intervening revert.
		msV3 := append(append([]byte(nil), msV1...), '\n')
		if err := os.WriteFile(msHost, msV3, 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		brokenRec := contract.Receipt{
			RunID:      "run-broken-create-h14",
			Unit:       contract.UnitIndexing,
			PlanDigest: p1.Digest,
			Time:       time.Now().UTC().Add(time.Minute),
			Outcome:    contract.OutcomeVerified,
			Changes: []contract.AppliedChange{{
				Change: contract.Change{
					Target: u.ManagedStatePath(),
					Action: contract.ActionCreate,
					Before: "",
					After:  digest(msV3),
					Risk:   contract.RiskLow,
				},
			}},
		}
		if err := eng.writeReceipt(brokenRec); err != nil {
			t.Fatalf("write broken receipt: %v", err)
		}

		if _, err := eng.StageRootRevert(t.Context(), u, brokenRec, "commit-h14-brk-rev"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: StageRootRevert accepted broken double-create journal chain: err=%v, want ErrRootInputsChanged", err)
		}
	})

	t.Run("rollback_v2_to_v1_and_reapply_refused", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)

		inKeep := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
				indexing.KeyKeepSpotlight:   "true",
			},
		}
		p1, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-h14-stale-1")
		if err != nil {
			t.Fatalf("StageRootPlan 1: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
			t.Fatalf("ApplyRoot 1: %v", err)
		}
		msHost := filepath.Join(h.root, u.ManagedStatePath())
		msV1, err := os.ReadFile(msHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatal(err)
		}

		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-stale-2")
		if err != nil {
			t.Fatalf("StageRootPlan 2: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
			t.Fatalf("ApplyRoot 2: %v", err)
		}

		// Roll ManagedState back to stale v1.
		if err := os.WriteFile(msHost, msV1, 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		if _, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-stale-3"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: StageRootPlan accepted stale v1 ledger on reapply: err=%v, want ErrRootInputsChanged", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: ApplyRoot accepted stale v1 ledger on pre-staged reapply: err=%v, want ErrRootInputsChanged", err)
		}
	})

	t.Run("apply_revert_reapply_under_clock_reversal_succeeds", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		eng.opts.Now = func() time.Time { return now }

		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p1, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-cyc-1")
		if err != nil {
			t.Fatalf("StageRootPlan 1: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
			t.Fatalf("ApplyRoot 1: %v", err)
		}

		now = time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)
		rec1, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt 1: found=%v err=%v", found, err)
		}
		rev1, err := eng.StageRootRevert(t.Context(), u, rec1, "commit-h14-cyc-rev1")
		if err != nil {
			t.Fatalf("StageRootRevert 1: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, rev1, ApprovalPhrase(rev1.Digest)); err != nil {
			t.Fatalf("RevertRoot 1: %v", err)
		}

		// Re-apply cleanly after revert at an even earlier wall-clock timestamp.
		now = time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-cyc-2")
		if err != nil {
			t.Fatalf("StageRootPlan 2 after revert: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
			t.Fatalf("ApplyRoot 2 after revert: %v", err)
		}
		rec2, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found || rec2.RunID == rec1.RunID {
			t.Fatalf("LatestVerifiedReceipt 2 = %+v (found=%v err=%v), want new unreverted run != %s", rec2, found, err, rec1.RunID)
		}
		rev2, err := eng.StageRootRevert(t.Context(), u, rec2, "commit-h14-cyc-rev2")
		if err != nil {
			t.Fatalf("StageRootRevert 2: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, rev2, ApprovalPhrase(rev2.Digest)); err != nil {
			t.Fatalf("RevertRoot 2: %v", err)
		}
		if !h.spotlight["/Volumes/DevA"] || h.tmExcluded["/Volumes/DevA"] {
			t.Fatalf("second revert did not restore all settings: spotlight=%v tm=%v",
				h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
		}
	})
}

// M9 (fix5): Temporary link unlink failures must be checked (never ignored),
// the cache directory must be fsynced BEFORE clearing TempName from the
// manifest, and recovery must clean up both links without deleting foreign hard
// links.
func TestRegressionM9_TempCleanupFailureAndSyncOrdering(t *testing.T) {
	t.Parallel()
	const emptyAPFSPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
</array></dict></array></dict></plist>`

	t.Run("unlink_failure_rolls_back_both_links_and_reapply_owns_marker", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = emptyAPFSPlist
		const (
			wsDir    = "/srv/homes/dev/ws-m9-unlink"
			cacheDir = "/private/var/cache/agent-workstation-kit/m9-unlink"
		)
		for _, d := range []string{wsDir, cacheDir} {
			if err := os.MkdirAll(filepath.Join(h.root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		jDir := t.TempDir()
		u1 := indexing.New(indexing.Options{
			Root:                  h.root,
			Runner:                h,
			ControlDir:            "/private/tmp",
			ProbePollAttempts:     1,
			ProbePollInterval:     time.Millisecond,
			WorkspacePollAttempts: 1,
			WorkspacePollInterval: time.Millisecond,
			Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			UnlinkNoIndexTemp: func(_ int, _ string) error {
				return errors.New("injected temp unlink failure")
			},
		})
		eng1 := h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyWorkspaceDir: wsDir,
				indexing.KeyDevFolders:   wsDir,
				indexing.KeyKitCacheDirs: cacheDir,
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-m9-unlink")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		if err := eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest)); err == nil {
			t.Fatalf("M9 regression: ApplyRoot succeeded despite temp unlink failure")
		}

		// Rollback MUST have removed BOTH .noindex and the temporary link.
		entriesAfterFail, err := os.ReadDir(filepath.Join(h.root, cacheDir))
		if err != nil || len(entriesAfterFail) != 0 {
			t.Fatalf("M9 regression: cacheDir still has leftover links after unlink-failure rollback: %v (err=%v)", entriesAfterFail, err)
		}

		// Clean reapply must create and record .noindex as kit-owned.
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		plan2, err := eng2.StageRootPlan(t.Context(), u2, in, "commit-m9-unlink-2")
		if err != nil {
			t.Fatalf("StageRootPlan 2: %v", err)
		}
		if err := eng2.ApplyRoot(t.Context(), u2, plan2, ApprovalPhrase(plan2.Digest)); err != nil {
			t.Fatalf("ApplyRoot 2: %v", err)
		}
		firstRec, exists, err := u2.ReadFirstReceipt()
		if err != nil || !exists {
			t.Fatalf("ReadFirstReceipt: exists=%v err=%v", exists, err)
		}
		wantMarker := filepath.Join(cacheDir, ".noindex")
		if len(firstRec.CreatedMarkers) != 1 || firstRec.CreatedMarkers[0].Path != wantMarker {
			t.Fatalf("M9 regression: reapply did not record .noindex as kit-owned: CreatedMarkers=%+v", firstRec.CreatedMarkers)
		}
	})

	t.Run("unlink_failure_with_foreign_link_preserves_both_links", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = emptyAPFSPlist
		const (
			wsDir    = "/srv/homes/dev/ws-m9-unlink-foreign"
			cacheDir = "/private/var/cache/agent-workstation-kit/m9-unlink-foreign"
		)
		for _, d := range []string{wsDir, cacheDir} {
			if err := os.MkdirAll(filepath.Join(h.root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		jDir := t.TempDir()
		foreignPath := filepath.Join(h.root, cacheDir, "foreign-link")
		u1 := indexing.New(indexing.Options{
			Root:                  h.root,
			Runner:                h,
			ControlDir:            "/private/tmp",
			ProbePollAttempts:     1,
			ProbePollInterval:     time.Millisecond,
			WorkspacePollAttempts: 1,
			WorkspacePollInterval: time.Millisecond,
			Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			UnlinkNoIndexTemp: func(_ int, _ string) error {
				// Plant a 3rd foreign hard link before returning unlink error.
				if err := os.Link(filepath.Join(h.root, cacheDir, ".noindex"), foreignPath); err != nil {
					t.Errorf("plant foreign link: %v", err)
				}
				return errors.New("injected temp unlink failure with foreign link")
			},
		})
		eng1 := h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyWorkspaceDir: wsDir,
				indexing.KeyDevFolders:   wsDir,
				indexing.KeyKitCacheDirs: cacheDir,
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-m9-uf")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		if err := eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest)); err == nil {
			t.Fatalf("M9 regression: ApplyRoot succeeded despite temp unlink failure")
		}
		if _, statErr := os.Lstat(filepath.Join(h.root, cacheDir, ".noindex")); statErr != nil {
			t.Fatalf("M9 regression: rollback deleted foreign-linked .noindex: %v", statErr)
		}
		if _, statErr := os.Lstat(foreignPath); statErr != nil {
			t.Fatalf("M9 regression: foreign hard link missing: %v", statErr)
		}
	})

	t.Run("parent_dir_synced_before_clearing_manifest_temp_name", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		h.apfsPlist = emptyAPFSPlist
		const (
			wsDir    = "/srv/homes/dev/ws-m9-sync"
			cacheDir = "/private/var/cache/agent-workstation-kit/m9-sync"
		)
		for _, d := range []string{wsDir, cacheDir} {
			if err := os.MkdirAll(filepath.Join(h.root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		jDir := t.TempDir()
		crashSync := errors.New("simulated power loss during cache dir fsync")
		var eng1 *Engine
		var manifestHadTempDuringSync bool
		var recordedTempName string
		u1 := indexing.New(indexing.Options{
			Root:                  h.root,
			Runner:                h,
			ControlDir:            "/private/tmp",
			ProbePollAttempts:     1,
			ProbePollInterval:     time.Millisecond,
			WorkspacePollAttempts: 1,
			WorkspacePollInterval: time.Millisecond,
			Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			SyncNoIndexDir: func(_ *os.File) error {
				rec, rErr := eng1.readRecord()
				if rErr == nil && rec != nil {
					if m, mErr := eng1.readManifest(rec.RunID); mErr == nil {
						for _, en := range m.Entries {
							if en.Kind == KindCreated && en.Path == filepath.Join(cacheDir, ".noindex") && en.TempName != "" {
								manifestHadTempDuringSync = true
								recordedTempName = en.TempName
							}
						}
					}
				}
				// Simulate a lost directory unlink update on power loss by
				// restoring the temp hard link before crashing.
				if recordedTempName != "" {
					_ = os.Link(filepath.Join(h.root, cacheDir, ".noindex"), filepath.Join(h.root, cacheDir, recordedTempName))
				}
				panic(crashSync)
			},
		})
		eng1 = h.newRootEngine(t, jDir, u1, nil)
		in := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyWorkspaceDir: wsDir,
				indexing.KeyDevFolders:   wsDir,
				indexing.KeyKitCacheDirs: cacheDir,
			},
		}
		plan, err := eng1.StageRootPlan(t.Context(), u1, in, "commit-m9-sync")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		func() {
			defer func() {
				r := recover()
				if errVal, ok := r.(error); !ok || !errors.Is(errVal, crashSync) {
					t.Fatalf("unexpected panic value: %v", r)
				}
			}()
			_ = eng1.ApplyRoot(t.Context(), u1, plan, ApprovalPhrase(plan.Digest))
		}()

		if !manifestHadTempDuringSync {
			t.Fatalf("M9 regression: manifest TempName was cleared BEFORE parentDir.Sync()")
		}

		// Recovery after simulated lost directory update MUST remove both links
		// and reapply with kit ownership recorded.
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		res, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		})
		if err != nil {
			t.Fatalf("Resume after sync crash failed: %v", err)
		}
		if res.Action != ResumeReapplied {
			t.Fatalf("Resume action = %q, want %q", res.Action, ResumeReapplied)
		}
		entriesAfter, err := os.ReadDir(filepath.Join(h.root, cacheDir))
		if err != nil || len(entriesAfter) != 1 || entriesAfter[0].Name() != ".noindex" {
			t.Fatalf("M9 regression: expected only .noindex after Resume, got %v (err=%v)", entriesAfter, err)
		}
		firstRec, exists, err := u2.ReadFirstReceipt()
		if err != nil || !exists {
			t.Fatalf("ReadFirstReceipt: exists=%v err=%v", exists, err)
		}
		wantMarker := filepath.Join(cacheDir, ".noindex")
		if len(firstRec.CreatedMarkers) != 1 || firstRec.CreatedMarkers[0].Path != wantMarker {
			t.Fatalf("M9 regression: reapply did not record .noindex as kit-owned: CreatedMarkers=%+v", firstRec.CreatedMarkers)
		}
	})
}

// H14 (fix6): Completed undo records expected absence for removed indexing
// state files and spends the reverted apply receipt. Restoring only those two
// files from backup (leaving the journal intact) must never allow fresh revert
// staging, replay of the previous revert approval, or fresh/pre-staged apply
// to proceed, while an interrupted undo must remain resumable.
func TestRegressionH14_ResurrectedStateAfterCompletedUndoRefused(t *testing.T) {
	t.Parallel()

	t.Run("resurrected_files_and_spent_receipt_refused_for_undo_and_apply", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)

		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p1, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-res-1")
		if err != nil {
			t.Fatalf("StageRootPlan 1: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
			t.Fatalf("ApplyRoot 1: %v", err)
		}

		// Save both indexing state files after full apply.
		firstHost := filepath.Join(h.root, u.FirstReceiptPath())
		msHost := filepath.Join(h.root, u.ManagedStatePath())
		savedFirst, err := os.ReadFile(firstHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatalf("read first receipt backup: %v", err)
		}
		savedMS, err := os.ReadFile(msHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatalf("read managed state backup: %v", err)
		}

		// Stage and execute undo to completion.
		rec1, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt before undo: found=%v err=%v", found, err)
		}
		revPlan1, err := eng.StageRootRevert(t.Context(), u, rec1, "commit-h14-res-rev1")
		if err != nil {
			t.Fatalf("StageRootRevert 1: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, revPlan1, ApprovalPhrase(revPlan1.Digest)); err != nil {
			t.Fatalf("RevertRoot 1: %v", err)
		}

		// After completed undo, no active unreverted receipt remains.
		if gotRec, gotFound, err := eng.LatestVerifiedReceipt(contract.UnitIndexing); err != nil || gotFound {
			t.Fatalf("H14 regression: LatestVerifiedReceipt after completed undo returned found=%v rec=%s err=%v, want found=false",
				gotFound, gotRec.RunID, err)
		}

		// Pre-stage a fresh apply plan cleanly after undo (files are currently absent).
		preStagedApply, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-res-preapply")
		if err != nil {
			t.Fatalf("StageRootPlan clean post-undo: %v", err)
		}

		// Change Spotlight manually after undo (baseline before first apply was true).
		h.spotlight["/Volumes/DevA"] = false

		// Restore only the two indexing state files from backup, leaving journal intact.
		if err := os.WriteFile(firstHost, savedFirst, 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatalf("restore first receipt: %v", err)
		}
		if err := os.WriteFile(msHost, savedMS, 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatalf("restore managed state: %v", err)
		}
		receiptsBefore, err := os.ReadDir(filepath.Join(eng.opts.JournalDir, receiptsDir))
		if err != nil {
			t.Fatalf("read receipts dir before refused replays: %v", err)
		}

		// 1. Fresh revert staging against the spent receipt must be refused.
		if _, err := eng.StageRootRevert(t.Context(), u, rec1, "commit-h14-res-rev2"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: StageRootRevert accepted spent receipt / resurrected files: err=%v, want ErrRootInputsChanged", err)
		}

		// 2. Replaying the previous revert approval must be refused and preserve manual Spotlight setting.
		if err := eng.RevertRoot(t.Context(), u, revPlan1, ApprovalPhrase(revPlan1.Digest)); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: RevertRoot replayed previous approval with resurrected files: err=%v, want ErrRootInputsChanged", err)
		}
		if h.spotlight["/Volumes/DevA"] {
			t.Fatalf("H14 regression: replayed undo overwrote manual Spotlight=false back to old baseline true")
		}
		receiptsAfter, err := os.ReadDir(filepath.Join(eng.opts.JournalDir, receiptsDir))
		if err != nil {
			t.Fatalf("read receipts dir after refused replays: %v", err)
		}
		if len(receiptsAfter) != len(receiptsBefore) {
			t.Fatalf("H14 regression: refused undo wrote a second receipt (before=%d after=%d)", len(receiptsBefore), len(receiptsAfter))
		}

		// 3. Fresh apply staging and pre-staged apply must both refuse resurrected files.
		if _, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-res-apply2"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: StageRootPlan accepted resurrected files after undo: err=%v, want ErrRootInputsChanged", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, preStagedApply, ApprovalPhrase(preStagedApply.Digest)); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: ApplyRoot accepted resurrected files after undo: err=%v, want ErrRootInputsChanged", err)
		}

		// 4. Removing the resurrected files restores clean post-undo state, so fresh apply + undo succeed.
		if err := os.Remove(firstHost); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(msHost); err != nil {
			t.Fatal(err)
		}
		p2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-res-apply-clean")
		if err != nil {
			t.Fatalf("StageRootPlan after removing resurrected files: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p2, ApprovalPhrase(p2.Digest)); err != nil {
			t.Fatalf("ApplyRoot after removing resurrected files: %v", err)
		}
		rec2, found2, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found2 || rec2.RunID == rec1.RunID {
			t.Fatalf("LatestVerifiedReceipt after clean reapply = (%s, %v, %v), want fresh receipt != %s", rec2.RunID, found2, err, rec1.RunID)
		}
		revPlan2, err := eng.StageRootRevert(t.Context(), u, rec2, "commit-h14-res-rev-clean")
		if err != nil {
			t.Fatalf("StageRootRevert after clean reapply: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, revPlan2, ApprovalPhrase(revPlan2.Digest)); err != nil {
			t.Fatalf("RevertRoot after clean reapply: %v", err)
		}
	})

	t.Run("interrupted_undo_remains_resumable_then_refuses_replay", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		u := h.newUnit("")
		eng := h.newRootEngine(t, jDir, u, nil)

		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		p1, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-int-1")
		if err != nil {
			t.Fatalf("StageRootPlan 1: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
			t.Fatalf("ApplyRoot 1: %v", err)
		}

		firstHost := filepath.Join(h.root, u.FirstReceiptPath())
		msHost := filepath.Join(h.root, u.ManagedStatePath())
		savedFirst, err := os.ReadFile(firstHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatal(err)
		}
		savedMS, err := os.ReadFile(msHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatal(err)
		}

		rec1, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt: found=%v err=%v", found, err)
		}
		revPlan, err := eng.StageRootRevert(t.Context(), u, rec1, "commit-h14-int-rev")
		if err != nil {
			t.Fatalf("StageRootRevert: %v", err)
		}

		// Interrupt undo during launchctl kickstart; journal stays StatusReverting with no revert receipt.
		h.failKickstart = true
		if err := eng.RevertRoot(t.Context(), u, revPlan, ApprovalPhrase(revPlan.Digest)); err == nil {
			t.Fatal("expected RevertRoot to fail when launchctl kickstart fails")
		}
		h.failKickstart = false

		// Interrupted undo MUST still resume to completion.
		u2 := h.newUnit("")
		eng2 := h.newRootEngine(t, jDir, u2, nil)
		res, err := eng2.Resume(t.Context(), nil, ResumeOptions{
			ResolveRootUnit: func(_ context.Context, _ contract.UnitID) (RootUnit, error) { return u2, nil },
		})
		if err != nil {
			t.Fatalf("H14 regression: Resume of interrupted undo failed: %v", err)
		}
		if res.Action != ResumeReverted {
			t.Fatalf("Resume action = %q, want %q", res.Action, ResumeReverted)
		}

		// Now restore both files and verify replay of revPlan is refused after resumed undo completed.
		h.spotlight["/Volumes/DevA"] = false
		if err := os.WriteFile(firstHost, savedFirst, 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		if err := os.WriteFile(msHost, savedMS, 0o600); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		if err := eng2.RevertRoot(t.Context(), u2, revPlan, ApprovalPhrase(revPlan.Digest)); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("H14 regression: RevertRoot replayed approval after resumed undo completed: err=%v, want ErrRootInputsChanged", err)
		}
		if h.spotlight["/Volumes/DevA"] {
			t.Fatal("H14 regression: replayed undo overwrote manual Spotlight setting")
		}
	})
}

// H14 (fix6, medium): verifyLiveJournaledFiles must bound ledger reads before
// hashing so replacing a journaled ledger with an oversized sparse file cannot
// exhaust memory during StageRootPlan (preview) or ApplyRoot (apply).
func TestRegressionH14_OversizedJournaledLedgerBoundedRead(t *testing.T) {
	t.Parallel()
	h := newRootIndexingFakeHost(t)
	jDir := t.TempDir()
	u := h.newUnit("")
	eng := h.newRootEngine(t, jDir, u, nil)

	inFull := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
		Config: map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      "/Volumes/DevA",
			indexing.KeyVolumeConfirmed: "true",
		},
	}
	p1, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-size-1")
	if err != nil {
		t.Fatalf("StageRootPlan 1: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), u, p1, ApprovalPhrase(p1.Digest)); err != nil {
		t.Fatalf("ApplyRoot 1: %v", err)
	}

	// Pre-stage a reapply plan while the ledger is still valid so ApplyRoot
	// reaches checkRootInputs -> verifyLiveJournaledFiles.
	preStaged, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-size-pre")
	if err != nil {
		t.Fatalf("StageRootPlan pre-stage: %v", err)
	}

	// Replace ManagedState with an oversized sparse file (> 1 MiB limit).
	msHost := filepath.Join(h.root, u.ManagedStatePath())
	f, err := os.OpenFile(msHost, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // test fixture
	if err != nil {
		t.Fatalf("open oversized sparse file: %v", err)
	}
	const sparseSize = 64 << 20 // 64 MiB sparse file (> 1 MiB safety limit)
	if err := f.Truncate(sparseSize); err != nil {
		_ = f.Close()
		t.Fatalf("truncate sparse file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close sparse file: %v", err)
	}

	// 1. Root preview (StageRootPlan) must reject on the size bound without reading the whole file.
	if _, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-h14-size-2"); !errors.Is(err, ErrRootInputsChanged) || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("H14 bounded-read regression: StageRootPlan err=%v, want ErrRootInputsChanged mentioning byte limit", err)
	}

	// 2. Root apply (ApplyRoot -> checkRootInputs) must also reject on the size bound.
	if err := eng.ApplyRoot(t.Context(), u, preStaged, ApprovalPhrase(preStaged.Digest)); !errors.Is(err, ErrRootInputsChanged) || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("H14 bounded-read regression: ApplyRoot err=%v, want ErrRootInputsChanged mentioning byte limit", err)
	}
}

// Regression: undoing an idempotent reapply (or an expanding reapply) binds the
// prior epoch's active apply receipts without marking a later fresh apply spent
// when ManagedState repeats the exact same bytes (fixed unit clock).
func TestRegression_IdempotentReapplyUndoPreservesFreshApplyWithMatchingLedgerBytes(t *testing.T) {
	t.Parallel()

	newFixedClockUnit := func(h *rootIndexingFakeHost, fixedNow time.Time) *indexing.Unit {
		return indexing.New(indexing.Options{
			Root:              h.root,
			Runner:            h,
			ControlDir:        "/private/tmp",
			ProbePollAttempts: 1,
			ProbePollInterval: time.Millisecond,
			Owner:             contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
			Now:               func() time.Time { return fixedNow },
		})
	}

	t.Run("apply_A_reapply_B_undo_B_then_apply_C_with_identical_managed_state", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		fixedUnitTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		u := newFixedClockUnit(h, fixedUnitTime)
		eng := h.newRootEngine(t, jDir, u, nil)

		engNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		eng.opts.Now = func() time.Time {
			engNow = engNow.Add(time.Minute)
			return engNow
		}

		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}

		// 1. Apply A to dedicated volume.
		pA, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-apply-a")
		if err != nil {
			t.Fatalf("StageRootPlan A: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, pA, ApprovalPhrase(pA.Digest)); err != nil {
			t.Fatalf("ApplyRoot A: %v", err)
		}
		recA, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt after A: found=%v err=%v", found, err)
		}
		msHost := filepath.Join(h.root, u.ManagedStatePath())
		msBytesA, err := os.ReadFile(msHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatalf("read managed state after A: %v", err)
		}

		// 2. Reapply unchanged as B (idempotent: writes no ledger files).
		pB, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-apply-b")
		if err != nil {
			t.Fatalf("StageRootPlan B: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, pB, ApprovalPhrase(pB.Digest)); err != nil {
			t.Fatalf("ApplyRoot B: %v", err)
		}
		recB, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found || recB.RunID == recA.RunID {
			t.Fatalf("LatestVerifiedReceipt after B: rec=%s found=%v err=%v, want fresh B != %s", recB.RunID, found, err, recA.RunID)
		}
		if len(recB.Changes) != 0 {
			t.Fatalf("expected idempotent reapply B to record no file changes, got %+v", recB.Changes)
		}

		// 3. Undo B to completion.
		revB, err := eng.StageRootRevert(t.Context(), u, recB, "commit-undo-b")
		if err != nil {
			t.Fatalf("StageRootRevert B: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, revB, ApprovalPhrase(revB.Digest)); err != nil {
			t.Fatalf("RevertRoot B: %v", err)
		}

		// 4. Fresh apply C with A's volume and keys (same fixed unit clock -> identical ManagedState bytes).
		pC, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-apply-c")
		if err != nil {
			t.Fatalf("StageRootPlan C: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, pC, ApprovalPhrase(pC.Digest)); err != nil {
			t.Fatalf("ApplyRoot C: %v", err)
		}
		msBytesC, err := os.ReadFile(msHost) //nolint:gosec // test fixture
		if err != nil {
			t.Fatalf("read managed state after C: %v", err)
		}
		if !bytes.Equal(msBytesA, msBytesC) {
			t.Fatalf("expected C to repeat A's managed-state bytes under fixed unit clock")
		}

		// 5. C must be selected by LatestVerifiedReceipt and directly reversible; A and B must stay spent.
		recC, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt after C: found=%v rec=%s err=%v, want found=true (C)", found, recC.RunID, err)
		}
		if recC.RunID == recA.RunID || recC.RunID == recB.RunID {
			t.Fatalf("LatestVerifiedReceipt after C returned spent run %s (A=%s B=%s)", recC.RunID, recA.RunID, recB.RunID)
		}
		if _, err := eng.StageRootRevert(t.Context(), u, recB, "commit-replay-b"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("StageRootRevert(spent B) = %v, want ErrRootInputsChanged", err)
		}
		if _, err := eng.StageRootRevert(t.Context(), u, recA, "commit-replay-a"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("StageRootRevert(spent A) = %v, want ErrRootInputsChanged", err)
		}
		revC, err := eng.StageRootRevert(t.Context(), u, recC, "commit-undo-c")
		if err != nil {
			t.Fatalf("StageRootRevert C: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, revC, ApprovalPhrase(revC.Digest)); err != nil {
			t.Fatalf("RevertRoot C: %v", err)
		}
		if !h.spotlight["/Volumes/DevA"] || h.tmExcluded["/Volumes/DevA"] {
			t.Fatalf("RevertRoot C did not restore settings: spotlight=%v tm=%v",
				h.spotlight["/Volumes/DevA"], h.tmExcluded["/Volumes/DevA"])
		}
		if got, gotFound, err := eng.LatestVerifiedReceipt(contract.UnitIndexing); err != nil || gotFound {
			t.Fatalf("LatestVerifiedReceipt after undoing C = (%s, %v, %v), want found=false", got.RunID, gotFound, err)
		}
	})

	t.Run("expanding_reapply_undo_then_fresh_apply_with_matching_initial_ledger", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		fixedUnitTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		u := newFixedClockUnit(h, fixedUnitTime)
		eng := h.newRootEngine(t, jDir, u, nil)

		engNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		eng.opts.Now = func() time.Time {
			engNow = engNow.Add(time.Minute)
			return engNow
		}

		inKeep := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
				indexing.KeyKeepSpotlight:   "true",
			},
		}
		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}

		// Apply A (keep-only -> D_ms1), expand A2 (full -> D_ms2), undo A2, then fresh apply C (keep-only -> repeats D_ms1).
		pA, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-exp-a")
		if err != nil {
			t.Fatalf("StageRootPlan A: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, pA, ApprovalPhrase(pA.Digest)); err != nil {
			t.Fatalf("ApplyRoot A: %v", err)
		}
		recA, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt A: found=%v err=%v", found, err)
		}
		pA2, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-exp-a2")
		if err != nil {
			t.Fatalf("StageRootPlan A2: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, pA2, ApprovalPhrase(pA2.Digest)); err != nil {
			t.Fatalf("ApplyRoot A2: %v", err)
		}
		recA2, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt A2: found=%v err=%v", found, err)
		}
		revA2, err := eng.StageRootRevert(t.Context(), u, recA2, "commit-exp-undo")
		if err != nil {
			t.Fatalf("StageRootRevert A2: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, revA2, ApprovalPhrase(revA2.Digest)); err != nil {
			t.Fatalf("RevertRoot A2: %v", err)
		}

		pC, err := eng.StageRootPlan(t.Context(), u, inKeep, "commit-exp-c")
		if err != nil {
			t.Fatalf("StageRootPlan C: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, pC, ApprovalPhrase(pC.Digest)); err != nil {
			t.Fatalf("ApplyRoot C: %v", err)
		}
		recC, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found || recC.RunID == recA.RunID || recC.RunID == recA2.RunID {
			t.Fatalf("LatestVerifiedReceipt C = (%s, %v, %v), want fresh C != (%s, %s)", recC.RunID, found, err, recA.RunID, recA2.RunID)
		}
		if _, err := eng.StageRootRevert(t.Context(), u, recA2, "commit-exp-replay-a2"); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("StageRootRevert(spent A2) = %v, want ErrRootInputsChanged", err)
		}
		revC, err := eng.StageRootRevert(t.Context(), u, recC, "commit-exp-undo-c")
		if err != nil {
			t.Fatalf("StageRootRevert C: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, revC, ApprovalPhrase(revC.Digest)); err != nil {
			t.Fatalf("RevertRoot C: %v", err)
		}
	})

	t.Run("idempotent_reapply_after_staging_revert_invalidates_stale_revert", func(t *testing.T) {
		t.Parallel()
		h := newRootIndexingFakeHost(t)
		jDir := t.TempDir()
		fixedUnitTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		u := newFixedClockUnit(h, fixedUnitTime)
		eng := h.newRootEngine(t, jDir, u, nil)

		inFull := contract.Inputs{
			Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
			Config: map[contract.ConfigKey]string{
				indexing.KeyVolumePath:      "/Volumes/DevA",
				indexing.KeyVolumeConfirmed: "true",
			},
		}
		pA, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-stale-a")
		if err != nil {
			t.Fatalf("StageRootPlan A: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, pA, ApprovalPhrase(pA.Digest)); err != nil {
			t.Fatalf("ApplyRoot A: %v", err)
		}
		recA, found, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
		if err != nil || !found {
			t.Fatalf("LatestVerifiedReceipt A: found=%v err=%v", found, err)
		}
		staleRev, err := eng.StageRootRevert(t.Context(), u, recA, "commit-stale-rev")
		if err != nil {
			t.Fatalf("StageRootRevert A: %v", err)
		}

		// Idempotent reapply B runs after staleRev was staged.
		pB, err := eng.StageRootPlan(t.Context(), u, inFull, "commit-stale-b")
		if err != nil {
			t.Fatalf("StageRootPlan B: %v", err)
		}
		if err := eng.ApplyRoot(t.Context(), u, pB, ApprovalPhrase(pB.Digest)); err != nil {
			t.Fatalf("ApplyRoot B: %v", err)
		}
		if err := eng.RevertRoot(t.Context(), u, staleRev, ApprovalPhrase(staleRev.Digest)); !errors.Is(err, ErrRootInputsChanged) {
			t.Fatalf("RevertRoot(staleRev after B) = %v, want ErrRootInputsChanged", err)
		}
	})
}
