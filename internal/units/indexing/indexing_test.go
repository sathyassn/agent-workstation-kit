package indexing_test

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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

type fakeEnv struct {
	mu               sync.Mutex
	root             string
	stateDir         string
	apfsPlist        string
	fileProviderOut  string
	fileProviderExit int
	spotlight        map[string]bool
	tmHasDest        bool
	tmExcluded       map[string]bool
	mdfindMatches    map[string]bool
	fseventsRestarts int
	mdutilCalls      []string
	tmutilCalls      []string
	addVolumeCalls   int
	newVolumeUUID    string
	failMdutilErase  bool
	failLaunchctl    bool
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir symlinks: %v", err)
	}
	return dir
}

func newFakeEnv(t *testing.T) *fakeEnv {
	t.Helper()
	root := canonicalTempDir(t)
	const stateDir = "/private/var/db/agent-workstation-kit/indexing"
	if err := os.MkdirAll(filepath.Join(root, stateDir), 0o700); err != nil {
		t.Fatalf("mkdir stateDir: %v", err)
	}
	return &fakeEnv{
		root:          root,
		stateDir:      stateDir,
		apfsPlist:     apfsPlistWithVolumes([]apfsVolSpec{{Name: "Dev", Mount: "/Volumes/Dev", UUID: "11111111-2222-3333-4444-555555555555"}}),
		spotlight:     map[string]bool{"/Volumes/Dev": true, "/": true, "/Volumes/Other": true},
		tmHasDest:     true,
		tmExcluded:    map[string]bool{"/Volumes/Dev": false, "/Volumes/Other": false},
		mdfindMatches: map[string]bool{},
		newVolumeUUID: "99999999-8888-7777-6666-555555555555",
	}
}

type apfsVolSpec struct {
	Name  string
	Mount string
	UUID  string
	Roles []string
}

func apfsPlistWithVolumes(extra []apfsVolSpec) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1s1</string><key>VolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>MountPoint</key><string>/</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>VolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>`)
	for i, v := range extra {
		roles := "<array/>"
		if len(v.Roles) > 0 {
			var rb strings.Builder
			rb.WriteString("<array>")
			for _, r := range v.Roles {
				rb.WriteString("<string>" + r + "</string>")
			}
			rb.WriteString("</array>")
			roles = rb.String()
		}
		b.WriteString(`<dict><key>DeviceIdentifier</key><string>disk3s` + strconv.Itoa(7+i) +
			`</string><key>VolumeUUID</key><string>` + v.UUID +
			`</string><key>Name</key><string>` + v.Name +
			`</string><key>MountPoint</key><string>` + v.Mount +
			`</string><key>FileVault</key><true/><key>Roles</key>` + roles + `</dict>`)
	}
	b.WriteString(`</array></dict></array></dict></plist>`)
	return b.String()
}

func (f *fakeEnv) mkdirAll(t *testing.T, rel string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(f.root, rel), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
}

func (f *fakeEnv) writeFile(t *testing.T, rel string, data []byte, perm fs.FileMode) {
	t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatalf("mkdir parent %s: %v", rel, err)
	}
	if err := os.WriteFile(p, data, perm); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func (f *fakeEnv) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(spec.Argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	base := filepath.Base(spec.Argv[0])
	switch base {
	case "diskutil":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "apfs" && spec.Argv[2] == "list" {
			return platform.ExecResult{ExitCode: 0, Stdout: f.apfsPlist}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "info" && spec.Argv[2] == "-plist" {
			target := spec.Argv[3]
			return f.diskInfoFor(target), nil
		}
		if len(spec.Argv) >= 6 && spec.Argv[1] == "apfs" && spec.Argv[2] == "addVolume" {
			f.addVolumeCalls++
			volName := spec.Argv[5]
			mount := "/Volumes/" + volName
			_ = os.MkdirAll(filepath.Join(f.root, mount), 0o750)
			f.apfsPlist = apfsPlistWithVolumes([]apfsVolSpec{{Name: volName, Mount: mount, UUID: f.newVolumeUUID}})
			f.spotlight[mount] = true
			f.tmExcluded[mount] = false
			return platform.ExecResult{ExitCode: 0, Stdout: "Finished APFS operation\n"}, nil
		}
	case "fileproviderctl":
		if len(spec.Argv) < 2 || spec.Argv[1] != "dump" {
			return platform.ExecResult{ExitCode: 64, Stderr: "Error: unknown command"}, nil
		}
		return platform.ExecResult{ExitCode: f.fileProviderExit, Stdout: f.fileProviderOut}, nil
	case "mdutil":
		f.mdutilCalls = append(f.mdutilCalls, strings.Join(spec.Argv[1:], " "))
		if len(spec.Argv) >= 3 && spec.Argv[1] == "-s" {
			vol := spec.Argv[2]
			if f.spotlight[vol] {
				return platform.ExecResult{ExitCode: 0, Stdout: vol + ":\n\tIndexing enabled.\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: vol + ":\n\tIndexing disabled.\n"}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-i" {
			f.spotlight[spec.Argv[3]] = spec.Argv[2] == "on"
			return platform.ExecResult{ExitCode: 0}, nil
		}
		if len(spec.Argv) >= 3 && (spec.Argv[1] == "-X" || spec.Argv[1] == "-E") {
			if f.failMdutilErase {
				return platform.ExecResult{ExitCode: 1, Stderr: "erase failed"}, nil
			}
			_ = os.RemoveAll(filepath.Join(f.root, spec.Argv[2], ".Spotlight-V100"))
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "tmutil":
		f.tmutilCalls = append(f.tmutilCalls, strings.Join(spec.Argv[1:], " "))
		if len(spec.Argv) >= 2 && spec.Argv[1] == "destinationinfo" {
			if !f.tmHasDest {
				return platform.ExecResult{ExitCode: 1, Stderr: "tmutil: No destinations configured.\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "Name : LabBackup\nKind : Local\nID : 1234\n"}, nil
		}
		if len(spec.Argv) >= 3 && spec.Argv[1] == "isexcluded" {
			vol := spec.Argv[2]
			if f.tmExcluded[vol] {
				return platform.ExecResult{ExitCode: 0, Stdout: "[Excluded] " + vol + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "[Included] " + vol + "\n"}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "addexclusion" && spec.Argv[2] == "-v" {
			f.tmExcluded[spec.Argv[3]] = true
			return platform.ExecResult{ExitCode: 0}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "removeexclusion" && spec.Argv[2] == "-v" {
			f.tmExcluded[spec.Argv[3]] = false
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "launchctl":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "kickstart" && spec.Argv[3] == "system/com.apple.fseventsd" {
			if f.failLaunchctl {
				return platform.ExecResult{ExitCode: 1, Stderr: "kickstart failed"}, nil
			}
			f.fseventsRestarts++
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "mdfind":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-onlyin" {
			dir := spec.Argv[2]
			token := spec.Argv[3]
			if strings.HasPrefix(token, "wskit-spotlight-control-") || f.mdfindMatches[dir] {
				return platform.ExecResult{ExitCode: 0, Stdout: filepath.Join(dir, token+".txt") + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "mdls":
		return platform.ExecResult{ExitCode: 0, Stdout: "(null)\n"}, nil
	}
	return platform.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("unexpected command %v", spec.Argv)}, nil
}

func (f *fakeEnv) diskInfoFor(target string) platform.ExecResult {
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
	switch target {
	case "/":
		return mk("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/")
	case "/System/Volumes/Data":
		return mk("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data")
	}
	// Parse matching entry from f.apfsPlist for per-device info queries.
	for _, chunk := range strings.Split(f.apfsPlist, "<dict>") {
		if !strings.Contains(chunk, "<string>"+target+"</string>") {
			continue
		}
		extract := func(key string) string {
			tag := "<key>" + key + "</key><string>"
			idx := strings.Index(chunk, tag)
			if idx < 0 {
				return ""
			}
			rest := chunk[idx+len(tag):]
			end := strings.Index(rest, "</string>")
			if end < 0 {
				return ""
			}
			return rest[:end]
		}
		dev := extract("DeviceIdentifier")
		uuid := extract("APFSVolumeUUID")
		if uuid == "" {
			uuid = extract("VolumeUUID")
		}
		name := extract("Name")
		mount := extract("MountPoint")
		if dev != "" {
			return mk(dev, "disk3", uuid, name, mount)
		}
	}
	return platform.ExecResult{ExitCode: 1, Stderr: "not found: " + target}
}

func (f *fakeEnv) newUnit() *indexing.Unit {
	return indexing.New(indexing.Options{
		Root:              f.root,
		StateDir:          f.stateDir,
		Runner:            f,
		ControlDir:        "/control",
		ProbePollAttempts: 1,
		ProbePollInterval: time.Millisecond,
		Owner:             contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
	})
}

type fakeTx struct {
	root   string
	runner platform.CommandRunner
	events []contract.Event
}

func (tx *fakeTx) hostPath(p string) string {
	if tx.root == "" {
		return p
	}
	if strings.HasPrefix(p, tx.root) {
		return p
	}
	return filepath.Join(tx.root, p)
}

func (tx *fakeTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	p := tx.hostPath(path)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	return os.WriteFile(p, data, perm)
}

func (tx *fakeTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return nil
}
func (tx *fakeTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error { return nil }
func (tx *fakeTx) RemoveBlock(context.Context, string, contract.BlockID) error      { return nil }
func (tx *fakeTx) Remove(_ context.Context, path string) error {
	err := os.Remove(tx.hostPath(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
func (tx *fakeTx) Package(context.Context, contract.PackageState) error     { return nil }
func (tx *fakeTx) Service(context.Context, contract.ServiceState) error     { return nil }
func (tx *fakeTx) UserGroup(context.Context, contract.UserGroupState) error { return nil }
func (tx *fakeTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{OK: true}, nil
}
func (tx *fakeTx) Emit(e contract.Event) { tx.events = append(tx.events, e) }
func (tx *fakeTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	return p.Write(ctx, key, want)
}
func (tx *fakeTx) Run(ctx context.Context, c contract.Command) (contract.CommandResult, error) {
	res, err := tx.runner.Run(ctx, platform.ExecSpec{Argv: c.Argv, Dir: c.Dir})
	return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
}

func macInputs(cfg map[contract.ConfigKey]string) contract.Inputs {
	return contract.Inputs{
		Config:   cfg,
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "26"},
	}
}

// AC-1: The system volume is never accepted.
func TestAC1_SystemVolumeNeverAccepted(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/.git")
	u := env.newUnit()

	for _, bad := range []string{"/", "/System", "/System/Volumes/Data"} {
		_, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
			indexing.KeyVolumePath:      bad,
			indexing.KeyVolumeConfirmed: "true",
		}))
		if !errors.Is(err, darwin.ErrSystemVolumeRefused) {
			t.Errorf("Plan with volume_path=%q returned %v, want ErrSystemVolumeRefused", bad, err)
		}
	}

	// Symlink masquerading as /Volumes/FakeDev -> / must be refused.
	env.mkdirAll(t, "/Volumes")
	if err := os.Symlink("/", filepath.Join(env.root, "/Volumes/FakeDev")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	_, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/FakeDev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if !errors.Is(err, darwin.ErrSystemVolumeRefused) {
		t.Fatalf("Plan with symlink /Volumes/FakeDev returned %v, want ErrSystemVolumeRefused", err)
	}
}

// EPC-033 AC-1: Detected dev volume requires confirmation before apply.
func TestAC1_DetectedVolumeRequiresConfirmationAndCreateWorks(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/repo/.git")
	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	p, err := u.Plan(t.Context(), macInputs(nil))
	if err != nil {
		t.Fatalf("Plan unconfirmed: %v", err)
	}
	if u.LastReport().Mode != indexing.ModeNeedsConfirmation || len(p.BlockedBy) == 0 {
		t.Fatalf("expected ModeNeedsConfirmation with BlockedBy, got mode=%s blocked=%v", u.LastReport().Mode, p.BlockedBy)
	}
	if err := u.Apply(t.Context(), tx, p); !errors.Is(err, indexing.ErrPlanBlocked) {
		t.Fatalf("Apply unconfirmed returned %v, want ErrPlanBlocked", err)
	}

	// Create dedicated APFS volume on approval when none exists.
	env2 := newFakeEnv(t)
	env2.apfsPlist = apfsPlistWithVolumes(nil)
	u2 := env2.newUnit()
	tx2 := &fakeTx{root: env2.root, runner: env2}
	p2, err := u2.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyCreateVolume:     "true",
		indexing.KeyCreateVolumeName: "DevWork",
	}))
	if err != nil {
		t.Fatalf("Plan create volume: %v", err)
	}
	if u2.LastReport().Mode != indexing.ModeCreateVolume {
		t.Fatalf("mode = %s, want ModeCreateVolume", u2.LastReport().Mode)
	}
	if err := u2.Apply(t.Context(), tx2, p2); err != nil {
		t.Fatalf("Apply create volume: %v", err)
	}
	if env2.addVolumeCalls != 1 || env2.spotlight["/Volumes/DevWork"] {
		t.Fatalf("addVolumeCalls=%d spotlight=%v", env2.addVolumeCalls, env2.spotlight["/Volumes/DevWork"])
	}
	ver, err := u2.Verify(t.Context(), p2)
	if err != nil || ver.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify created volume: outcome=%v err=%v checks=%+v", ver.Outcome, err, ver.Checks)
	}
}

// AC-2: Apply -> Revert restores exact pre-first-apply state; re-apply NEVER
// overwrites first receipt; removed index store listed in CannotUndo;
// keep_spotlight touches only FSEvents log; other volumes untouched.
func TestAC2_ApplyReapplyPreservesFirstReceiptAndExactRevert(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.apfsPlist = apfsPlistWithVolumes([]apfsVolSpec{
		{Name: "Dev", Mount: "/Volumes/Dev", UUID: "11111111-2222-3333-4444-555555555555"},
		{Name: "Other", Mount: "/Volumes/Other", UUID: "22222222-2222-3333-4444-555555555555"},
	})
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env.mkdirAll(t, "/Volumes/Dev/.Spotlight-V100")
	env.mkdirAll(t, "/Volumes/Other")

	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	in := macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	})
	plan1, err := u.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 1: %v", err)
	}
	if len(plan1.CannotUndo) == 0 || !strings.Contains(strings.Join(plan1.CannotUndo, " "), ".Spotlight-V100") {
		t.Fatalf("Plan.CannotUndo missing .Spotlight-V100: %v", plan1.CannotUndo)
	}
	desc, err := u.Describe(t.Context())
	if err != nil || len(desc.Irreversible) == 0 {
		t.Fatalf("Describe.Irreversible missing .Spotlight-V100: desc=%+v err=%v", desc, err)
	}

	if err := u.Apply(t.Context(), tx, plan1); err != nil {
		t.Fatalf("Apply 1: %v", err)
	}
	res, err := u.Verify(t.Context(), plan1)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify 1: outcome=%s err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
	if env.spotlight["/Volumes/Dev"] || !env.tmExcluded["/Volumes/Dev"] || env.fseventsRestarts != 1 {
		t.Fatalf("post-apply state wrong: spotlight=%v tm=%v restarts=%d",
			env.spotlight["/Volumes/Dev"], env.tmExcluded["/Volumes/Dev"], env.fseventsRestarts)
	}
	if darwin.HasSpotlightStore("/Volumes/Dev", env.root) {
		t.Fatal(".Spotlight-V100 was not erased")
	}
	// Other volume and system volume must be completely untouched.
	if !env.spotlight["/Volumes/Other"] || env.tmExcluded["/Volumes/Other"] || !env.spotlight["/"] {
		t.Fatal("another volume was modified")
	}

	firstReceiptHostPath := filepath.Join(env.root, u.FirstReceiptPath())
	firstReceiptBytes, err := os.ReadFile(firstReceiptHostPath) //nolint:gosec // test-owned path under t.TempDir
	if err != nil {
		t.Fatalf("read first receipt: %v", err)
	}

	// Re-apply with keep_spotlight=true after state has already been mutated.
	// The first receipt MUST NOT be overwritten!
	plan2, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
		indexing.KeyKeepSpotlight:   "true",
	}))
	if err != nil {
		t.Fatalf("Plan 2 (re-apply): %v", err)
	}
	if err := u.Apply(t.Context(), tx, plan2); err != nil {
		t.Fatalf("Apply 2 (re-apply): %v", err)
	}
	afterReapplyBytes, err := os.ReadFile(firstReceiptHostPath) //nolint:gosec // test-owned path under t.TempDir
	if err != nil {
		t.Fatalf("read first receipt after re-apply: %v", err)
	}
	if !bytes.Equal(firstReceiptBytes, afterReapplyBytes) {
		t.Fatalf("re-apply overwrote the first receipt!\nbefore: %s\nafter:  %s", firstReceiptBytes, afterReapplyBytes)
	}

	// Revert must restore Spotlight ON, .fseventsd/no_log ABSENT, Time Machine INCLUDED (pre-FIRST-apply state).
	if err := u.Revert(t.Context(), tx, contract.Receipt{
		RunID:   "run-revert-1",
		Unit:    contract.UnitIndexing,
		Outcome: contract.OutcomeVerified,
	}); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if !env.spotlight["/Volumes/Dev"] {
		t.Error("Spotlight was not restored to pre-first-apply ON state")
	}
	if env.tmExcluded["/Volumes/Dev"] {
		t.Error("Time Machine exclusion was not restored to pre-first-apply INCLUDED state")
	}
	if _, err := os.Lstat(filepath.Join(env.root, "/Volumes/Dev/.fseventsd/no_log")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".fseventsd/no_log still present after revert: %v", err)
	}
	if _, err := os.Lstat(firstReceiptHostPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("first receipt still present after completed revert: %v", err)
	}
}

// AC-2: keep_spotlight turns off ONLY the FSEvents log, leaving Spotlight and TM untouched.
func TestAC2_KeepSpotlightAndExistingNoLogExactRestore(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env.writeFile(t, "/Volumes/Dev/.Spotlight-V100/Store-V2/index.db", []byte("idx"), 0o600)
	// Pre-existing custom .fseventsd/no_log with specific bytes and mode.
	env.writeFile(t, "/Volumes/Dev/.fseventsd/no_log", []byte("existing-marker\n"), 0o640)

	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}
	p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
		indexing.KeyKeepSpotlight:   "true",
	}))
	if err != nil {
		t.Fatalf("Plan keep_spotlight: %v", err)
	}
	if len(p.CannotUndo) != 0 {
		t.Errorf("keep_spotlight should have no CannotUndo entries, got %v", p.CannotUndo)
	}
	if err := u.Apply(t.Context(), tx, p); err != nil {
		t.Fatalf("Apply keep_spotlight: %v", err)
	}
	if !env.spotlight["/Volumes/Dev"] || !darwin.HasSpotlightStore("/Volumes/Dev", env.root) || env.tmExcluded["/Volumes/Dev"] {
		t.Fatal("keep_spotlight unexpectedly modified Spotlight or Time Machine")
	}
	// Mutate no_log manually and revert -> must restore original custom bytes & mode!
	env.writeFile(t, "/Volumes/Dev/.fseventsd/no_log", []byte("changed"), 0o600)
	if err := u.Revert(t.Context(), tx, contract.Receipt{RunID: "run-keep-1", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err != nil {
		t.Fatalf("Revert keep_spotlight: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(env.root, "/Volumes/Dev/.fseventsd/no_log"))
	if err != nil || string(got) != "existing-marker\n" {
		t.Fatalf("restored no_log = %q (err=%v), want %q", got, err, "existing-marker\n")
	}
}

// AC-2: Engine integration (real engine.Engine with ProviderIndexing),
// including failure rollback cleaning up the uncommitted first receipt and
// ModeCreateVolume deferred snapshot.
func TestAC2_EngineApplyAndRollbackOnFailure(t *testing.T) {
	t.Parallel()
	newEngine := func(t *testing.T, env *fakeEnv, u *indexing.Unit) *engine.Engine {
		t.Helper()
		baseDir := canonicalTempDir(t)
		if err := os.Chmod(baseDir, 0o700); err != nil { //nolint:gosec // 0700 required for private directory
			t.Fatalf("chmod baseDir: %v", err)
		}
		table := platformtest.NewProcessTable("boot-test-1")
		self := table.Spawn()
		cont := platformtest.NewContainment(table)
		cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
			darwintest.CheckJobFile(t, spec)
			res, err := env.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
			if spec.Output != nil && res.Stdout != "" {
				_, _ = spec.Output.Write([]byte(res.Stdout))
			}
			if spec.Stderr != nil && res.Stderr != "" {
				_, _ = spec.Stderr.Write([]byte(res.Stderr))
			}
			return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
		})
		eng, err := engine.New(engine.Options{
			JournalDir: filepath.Join(baseDir, "journal"),
			HostLock:   filepath.Join(baseDir, "host.lock"),
			Root:       env.root,

			PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, baseDir),

			Scope:       contract.ScopeUser,
			Containment: cont,
			Inspector:   table.Inspector(self),
			Providers: map[contract.StateProviderName]contract.StateProvider{
				contract.ProviderIndexing: u.Provider(),
			},
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		return eng
	}

	// 1. Successful dedicated-volume Apply through real engine.Engine.
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env.mkdirAll(t, "/Volumes/Dev/.Spotlight-V100")
	u := env.newUnit()
	eng := newEngine(t, env, u)

	in := macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	})
	p, err := eng.Plan(t.Context(), u, in)
	if err != nil {
		t.Fatalf("eng.Plan: %v", err)
	}
	if err := u.CheckPreconditions(t.Context(), p); err != nil {
		t.Fatalf("CheckPreconditions: %v", err)
	}
	if err := eng.Apply(t.Context(), u, p); err != nil {
		t.Fatalf("eng.Apply: %v", err)
	}
	if env.spotlight["/Volumes/Dev"] || !env.tmExcluded["/Volumes/Dev"] {
		t.Fatal("engine apply did not apply indexing settings")
	}

	// 2. Failed first apply (mdutil -E error) rolls back Spotlight AND removes first receipt.
	envFail := newFakeEnv(t)
	envFail.mkdirAll(t, "/Volumes/Dev/proj/.git")
	envFail.mkdirAll(t, "/Volumes/Dev/.Spotlight-V100")
	envFail.failMdutilErase = true
	uFail := envFail.newUnit()
	engFail := newEngine(t, envFail, uFail)

	pFail, err := engFail.Plan(t.Context(), uFail, in)
	if err != nil {
		t.Fatalf("engFail.Plan: %v", err)
	}
	if err := engFail.Apply(t.Context(), uFail, pFail); err == nil {
		t.Fatal("expected engFail.Apply to fail when mdutil -E fails")
	}
	if !envFail.spotlight["/Volumes/Dev"] {
		t.Error("engine rollback did not restore Spotlight to ON")
	}
	if _, err := os.Lstat(filepath.Join(envFail.root, uFail.FirstReceiptPath())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("uncommitted first receipt survived failed first apply: %v", err)
	}

	// 3. ModeCreateVolume through real engine.Engine (deferred initial snapshot).
	envCreate := newFakeEnv(t)
	envCreate.apfsPlist = apfsPlistWithVolumes(nil)
	uCreate := envCreate.newUnit()
	engCreate := newEngine(t, envCreate, uCreate)
	pCreate, err := engCreate.Plan(t.Context(), uCreate, macInputs(map[contract.ConfigKey]string{
		indexing.KeyCreateVolume:     "true",
		indexing.KeyCreateVolumeName: "DevNew",
	}))
	if err != nil {
		t.Fatalf("engCreate.Plan: %v", err)
	}
	if err := engCreate.Apply(t.Context(), uCreate, pCreate); err != nil {
		t.Fatalf("engCreate.Apply: %v", err)
	}
	if envCreate.addVolumeCalls != 1 || envCreate.spotlight["/Volumes/DevNew"] || !envCreate.tmExcluded["/Volumes/DevNew"] {
		t.Fatalf("create volume via engine failed: addCalls=%d spotlight=%v tm=%v",
			envCreate.addVolumeCalls, envCreate.spotlight["/Volumes/DevNew"], envCreate.tmExcluded["/Volumes/DevNew"])
	}
}

func TestAC2_InterruptedRevertIsRetrySafeAndNoTM(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.tmHasDest = false
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env.mkdirAll(t, "/Volumes/Dev/.Spotlight-V100")

	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}
	p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := u.Apply(t.Context(), tx, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if env.tmExcluded["/Volumes/Dev"] {
		t.Fatal("tmutil addexclusion called when no Time Machine destination exists")
	}

	// Simulate crash/failure during revert (launchctl kickstart fails).
	env.failLaunchctl = true
	rec := contract.Receipt{RunID: "run-retry-1", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}
	if err := u.Revert(t.Context(), tx, rec); err == nil {
		t.Fatal("expected first Revert to fail on launchctl error")
	}
	// First receipt MUST still be present so retry can complete.
	if _, exists, err := u.ReadFirstReceipt(); err != nil || !exists {
		t.Fatalf("first receipt lost after interrupted revert: exists=%v err=%v", exists, err)
	}

	// Retry revert after transient error clears -> completes cleanly.
	env.failLaunchctl = false
	if err := u.Revert(t.Context(), tx, rec); err != nil {
		t.Fatalf("retry Revert failed: %v", err)
	}
	if !env.spotlight["/Volumes/Dev"] {
		t.Error("Spotlight not restored after retried revert")
	}
	if _, exists, err := u.ReadFirstReceipt(); err != nil || exists {
		t.Fatalf("first receipt still present after completed revert: exists=%v err=%v", exists, err)
	}
}

func TestAC5_FileProviderAddedBetweenPlanAndApplyRefused(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	// Cloud storage appears after Plan and before Apply.
	env.mkdirAll(t, "/Volumes/Dev/.CloudStorage")
	if err := u.Apply(t.Context(), tx, p); !errors.Is(err, darwin.ErrFileProviderPresent) {
		t.Fatalf("Apply returned %v, want ErrFileProviderPresent", err)
	}
	if !env.spotlight["/Volumes/Dev"] || env.tmExcluded["/Volumes/Dev"] || env.fseventsRestarts != 0 {
		t.Fatal("volume mutated despite File Provider appearing before Apply")
	}
}

func TestAC6_KitCacheCannotOverlapUserDevFolderAndNonMacOSSkips(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.apfsPlist = apfsPlistWithVolumes(nil)
	u := env.newUnit()

	if _, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/workspace",
		indexing.KeyKitCacheDirs: "/srv/workspace/build",
	})); !errors.Is(err, indexing.ErrInvalidConfig) {
		t.Fatalf("overlapping kit cache dir returned %v, want ErrInvalidConfig", err)
	}

	linuxPlan, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Linux Plan: %v", err)
	}
	if linuxPlan.Outcome == nil || *linuxPlan.Outcome != contract.OutcomeSkipped {
		t.Fatalf("Linux Plan outcome = %v, want skipped", linuxPlan.Outcome)
	}
}

// AC-3: Default is on for developer and agent-host at every tier, shown with reason/source; opt-out works.
func TestAC3_DefaultOnEveryTierAndOptOut(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	for _, purpose := range []registry.PresetPurpose{registry.PurposeDeveloper, registry.PurposeAgentHost} {
		for _, tier := range []registry.PresetTier{registry.TierMinimal, registry.TierStandard, registry.TierFull} {
			p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
				indexing.KeyPresetPurpose:   string(purpose),
				indexing.KeyPresetTier:      string(tier),
				indexing.KeyVolumePath:      "/Volumes/Dev",
				indexing.KeyVolumeConfirmed: "true",
			}))
			if err != nil {
				t.Fatalf("Plan %s/%s: %v", purpose, tier, err)
			}
			rep := u.LastReport()
			if !rep.DefaultEnabled || rep.DefaultReason == "" || rep.DefaultSource == "" {
				t.Errorf("%s/%s: expected default enabled with reason & source, got %+v", purpose, tier, rep)
			}
			if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped {
				t.Errorf("%s/%s should not be skipped by default", purpose, tier)
			}
		}
	}

	// Opt-out works cleanly with zero mutations.
	optPlan, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyMacOSDevelopmentVolumes: indexing.ModeVolumesOn,
		indexing.KeyVolumePath:              "/Volumes/Dev",
		indexing.KeyVolumeConfirmed:         "true",
	}))
	if err != nil {
		t.Fatalf("Plan opt-out: %v", err)
	}
	if optPlan.Outcome == nil || *optPlan.Outcome != contract.OutcomeSkipped {
		t.Fatalf("opt-out outcome = %v, want skipped", optPlan.Outcome)
	}
	if !slices.Contains(optPlan.NonDefaults, indexing.KeyMacOSDevelopmentVolumes) {
		t.Errorf("opt-out NonDefaults = %v, want %s", optPlan.NonDefaults, indexing.KeyMacOSDevelopmentVolumes)
	}
	if err := u.Apply(t.Context(), tx, optPlan); err != nil {
		t.Fatalf("Apply opt-out: %v", err)
	}
	if !env.spotlight["/Volumes/Dev"] || env.fseventsRestarts != 0 {
		t.Fatal("opt-out modified volume state")
	}

	// Explain returns curated sources from registry/sources.toml.
	exp, err := indexing.Explain("")
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if exp.Subject != string(contract.UnitIndexing) || len(exp.Sources) == 0 {
		t.Fatalf("Explain missing subject or sources: %+v", exp)
	}
	if _, err := json.Marshal(exp); err != nil {
		t.Fatalf("marshal explain: %v", err)
	}
}

// EPC-033 AC-5: Refuses volumes holding File Provider data and lists every cloud sync root.
func TestAC5_FileProviderRefusedAndUnchanged(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env.mkdirAll(t, "/Volumes/Dev/sync/.CloudStorage")
	env.fileProviderOut = "Domain: com.example.drive.FileProvider\n  Root: /Volumes/Dev/DriveRoot\n"
	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if err != nil {
		t.Fatalf("Plan with File Provider: %v", err)
	}
	rep := u.LastReport()
	if rep.Mode != indexing.ModeRefusedFileProvider || len(rep.CloudSyncRoots) < 2 {
		t.Fatalf("expected ModeRefusedFileProvider with >=2 cloud sync roots, got mode=%s roots=%+v", rep.Mode, rep.CloudSyncRoots)
	}
	if len(p.BlockedBy) == 0 {
		t.Fatal("expected BlockedBy to list cloud sync roots")
	}
	if err := u.Apply(t.Context(), tx, p); !errors.Is(err, darwin.ErrFileProviderPresent) {
		t.Fatalf("Apply on File Provider volume returned %v, want ErrFileProviderPresent", err)
	}
	if !env.spotlight["/Volumes/Dev"] || env.tmExcluded["/Volumes/Dev"] || env.fseventsRestarts != 0 {
		t.Fatal("refused File Provider volume was modified")
	}
}

// EPC-033 AC-6: Without a dedicated volume, no volume-level changes; System Settings handover + .noindex only on kit caches + workspace probe.
func TestAC6_NoVolumeHandoverAndSpotlightProbe(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.apfsPlist = apfsPlistWithVolumes(nil)
	env.mkdirAll(t, "/srv/workspace")
	env.mkdirAll(t, "/private/var/cache/agent-workstation-kit/build")
	env.mkdirAll(t, "/control")

	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyDevFolders:   "/srv/workspace",
		indexing.KeyWorkspaceDir: "/srv/workspace",
		indexing.KeyKitCacheDirs: "/private/var/cache/agent-workstation-kit/build",
	}))
	if err != nil {
		t.Fatalf("Plan no-volume: %v", err)
	}
	rep := u.LastReport()
	if rep.Mode != indexing.ModeNoVolumeHandover || rep.Handover == nil {
		t.Fatalf("expected ModeNoVolumeHandover with Handover, got %+v", rep)
	}
	if p.Outcome == nil || *p.Outcome != contract.OutcomeDeferred {
		t.Fatalf("expected OutcomeDeferred, got %v", p.Outcome)
	}
	if !strings.Contains(rep.Handover.Step, "Spotlight Privacy") || rep.FSEventsLimitNote == "" {
		t.Fatalf("handover missing Spotlight Privacy or FSEvents limit note: %+v", rep)
	}

	if err := u.Apply(t.Context(), tx, p); err != nil {
		t.Fatalf("Apply no-volume: %v", err)
	}
	if len(env.mdutilCalls) != 0 || len(env.tmutilCalls) != 0 || env.fseventsRestarts != 0 {
		t.Fatalf("no-volume mode must not make volume-level changes: mdutil=%v tmutil=%v restarts=%d",
			env.mdutilCalls, env.tmutilCalls, env.fseventsRestarts)
	}
	if _, err := os.Lstat(filepath.Join(env.root, "/private/var/cache/agent-workstation-kit/build/.noindex")); err != nil {
		t.Fatalf("kit cache .noindex not created: %v", err)
	}

	// Verify passes when workspace probe is NOT returned by mdfind.
	res, err := u.Verify(t.Context(), p)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify no-volume excluded: outcome=%v err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// Verify fails when Spotlight still indexes the workspace.
	env.mdfindMatches["/srv/workspace"] = true
	res2, err := u.Verify(t.Context(), p)
	if err != nil || res2.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify no-volume leaked: outcome=%v err=%v checks=%+v", res2.Outcome, err, res2.Checks)
	}
}
