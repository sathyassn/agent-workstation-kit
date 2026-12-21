package darwin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

type fakeCall struct {
	Argv []string
}

type fakeIndexingHost struct {
	mu                     sync.Mutex
	root                   string
	apfsPlist              string
	diskutilErr            error
	diskutilExit           int
	addVolumeUUID          string
	addVolumeErr           error
	fileProviderOut        string
	fileProviderErrOut     string
	fileProviderExit       int
	fileProviderErr        error
	spotlight              map[string]bool
	tmHasDest              bool
	tmExcluded             map[string]bool
	mdfindMatches          map[string]bool
	mdlsValues             map[string]string
	controlMatchAfterCalls int
	controlCalls           int
	workspaceMatchAtCall   int
	workspaceCalls         int
	calls                  []fakeCall
	fseventsRestarts       int
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir symlinks: %v", err)
	}
	return dir
}

func newFakeIndexingHost(t *testing.T) *fakeIndexingHost {
	t.Helper()
	root := canonicalTempDir(t)
	return &fakeIndexingHost{
		root:          root,
		apfsPlist:     sampleAPFSPlistWithDev("/Volumes/Dev", "11111111-2222-3333-4444-555555555555"),
		spotlight:     map[string]bool{"/Volumes/Dev": true, "/": true},
		tmHasDest:     true,
		tmExcluded:    map[string]bool{"/Volumes/Dev": false},
		mdfindMatches: map[string]bool{},
		mdlsValues:    map[string]string{},
	}
}

func (f *fakeIndexingHost) mkdirAll(t *testing.T, rel string) {
	t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(p, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
}

func (f *fakeIndexingHost) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{Argv: slices.Clone(spec.Argv)})
	if len(spec.Argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	base := filepath.Base(spec.Argv[0])
	switch base {
	case "diskutil":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "apfs" && spec.Argv[2] == "list" {
			if f.diskutilErr != nil {
				return platform.ExecResult{}, f.diskutilErr
			}
			return platform.ExecResult{ExitCode: f.diskutilExit, Stdout: f.apfsPlist}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "info" && spec.Argv[2] == "-plist" {
			target := spec.Argv[3]
			switch target {
			case "/":
				return platform.ExecResult{ExitCode: 0, Stdout: diskInfoPlist("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/")}, nil
			case "/System/Volumes/Data":
				return platform.ExecResult{ExitCode: 0, Stdout: diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data")}, nil
			default:
				if conts, err := parseAPFSContainers([]byte(f.apfsPlist)); err == nil {
					for _, c := range conts {
						for _, v := range c.Volumes {
							if v.Device == target || v.MountPoint == target {
								return platform.ExecResult{ExitCode: 0, Stdout: diskInfoPlist(v.Device, c.Ref, v.UUID, v.Name, v.MountPoint)}, nil
							}
						}
					}
				}
				return platform.ExecResult{ExitCode: 1, Stderr: "not found: " + target}, nil
			}
		}
		if len(spec.Argv) >= 6 && spec.Argv[1] == "apfs" && spec.Argv[2] == "addVolume" {
			if f.addVolumeErr != nil {
				return platform.ExecResult{}, f.addVolumeErr
			}
			volName := spec.Argv[5]
			mount := "/Volumes/" + volName
			_ = os.MkdirAll(filepath.Join(f.root, mount), 0o750)
			uuid := f.addVolumeUUID
			if uuid == "" {
				uuid = "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
			}
			f.apfsPlist = sampleAPFSPlistWithDev(mount, uuid)
			f.spotlight[mount] = true
			return platform.ExecResult{ExitCode: 0, Stdout: "Finished APFS operation\n"}, nil
		}
	case "fileproviderctl":
		if f.fileProviderErr != nil {
			return platform.ExecResult{}, f.fileProviderErr
		}
		if len(spec.Argv) < 2 || spec.Argv[1] != "dump" {
			return platform.ExecResult{ExitCode: 64, Stderr: "Error: unknown command"}, nil
		}
		return platform.ExecResult{ExitCode: f.fileProviderExit, Stdout: f.fileProviderOut, Stderr: f.fileProviderErrOut}, nil
	case "mdutil":
		if len(spec.Argv) >= 3 && spec.Argv[1] == "-s" {
			vol := spec.Argv[2]
			if f.spotlight[vol] {
				return platform.ExecResult{ExitCode: 0, Stdout: vol + ":\n\tIndexing enabled.\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: vol + ":\n\tIndexing disabled.\n"}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-i" {
			vol := spec.Argv[3]
			f.spotlight[vol] = spec.Argv[2] == "on"
			return platform.ExecResult{ExitCode: 0}, nil
		}
		if len(spec.Argv) >= 3 && spec.Argv[1] == "-X" {
			vol := spec.Argv[2]
			_ = os.RemoveAll(filepath.Join(f.root, vol, ".Spotlight-V100"))
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "tmutil":
		if len(spec.Argv) >= 2 && spec.Argv[1] == "destinationinfo" {
			if !f.tmHasDest {
				return platform.ExecResult{ExitCode: 1, Stderr: "tmutil: No destinations configured.\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "====================================================\nName          : LabBackup\nKind          : Local\nID            : 01234567-89AB-CDEF-0123-456789ABCDEF\n"}, nil
		}
		if len(spec.Argv) >= 3 && spec.Argv[1] == "isexcluded" {
			vol := spec.Argv[2]
			if f.tmExcluded[vol] {
				return platform.ExecResult{ExitCode: 0, Stdout: "[Excluded]    " + vol + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "[Included]    " + vol + "\n"}, nil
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
			f.fseventsRestarts++
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "mdfind":
		// mdfind -onlyin <dir> <token>
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-onlyin" {
			dir := spec.Argv[2]
			token := spec.Argv[3]
			if strings.HasPrefix(token, "wskit-spotlight-control-") {
				f.controlCalls++
				if f.controlMatchAfterCalls >= 0 && f.controlCalls >= f.controlMatchAfterCalls {
					return platform.ExecResult{ExitCode: 0, Stdout: filepath.Join(dir, token+".txt") + "\n"}, nil
				}
				return platform.ExecResult{ExitCode: 0}, nil
			}
			f.workspaceCalls++
			if f.workspaceMatchAtCall > 0 && f.workspaceCalls >= f.workspaceMatchAtCall {
				return platform.ExecResult{ExitCode: 0, Stdout: filepath.Join(dir, token+".txt") + "\n"}, nil
			}
			if f.mdfindMatches[dir] {
				return platform.ExecResult{ExitCode: 0, Stdout: filepath.Join(dir, token+".txt") + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "mdls":
		if len(spec.Argv) >= 4 {
			targetDir := filepath.Dir(spec.Argv[len(spec.Argv)-1])
			if v, ok := f.mdlsValues[targetDir]; ok {
				return platform.ExecResult{ExitCode: 0, Stdout: v + "\n"}, nil
			}
		}
		return platform.ExecResult{ExitCode: 0, Stdout: "(null)\n"}, nil
	}
	return platform.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("unexpected fake command: %v", spec.Argv)}, nil
}

func sampleAPFSPlistWithDev(devMount, devUUID string) string {
	devEntry := ""
	if devMount != "" {
		devEntry = fmt.Sprintf(`
				<dict>
					<key>DeviceIdentifier</key><string>disk3s7</string>
					<key>VolumeUUID</key><string>%s</string>
					<key>Name</key><string>Dev</string>
					<key>MountPoint</key><string>%s</string>
					<key>FileVault</key><true/>
					<key>Roles</key><array/>
				</dict>`, devUUID, devMount)
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Containers</key>
	<array>
		<dict>
			<key>ContainerReference</key><string>disk3</string>
			<key>Volumes</key>
			<array>
				<dict>
					<key>DeviceIdentifier</key><string>disk3s1s1</string>
					<key>VolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string>
					<key>Name</key><string>Macintosh HD</string>
					<key>MountPoint</key><string>/</string>
					<key>Roles</key><array><string>System</string></array>
				</dict>
				<dict>
					<key>DeviceIdentifier</key><string>disk3s5</string>
					<key>VolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string>
					<key>Name</key><string>Data</string>
					<key>MountPoint</key><string>/System/Volumes/Data</string>
					<key>Roles</key><array><string>Data</string></array>
				</dict>%s
			</array>
		</dict>
	</array>
</dict>
</plist>`, devEntry)
}

func TestSystemVolumeNeverAccepted(t *testing.T) {
	t.Parallel()
	host := newFakeIndexingHost(t)
	host.mkdirAll(t, "/Volumes/Dev/.git")

	disc, err := DetectDevVolumes(t.Context(), APFSOptions{Runner: host, Root: host.root})
	if err != nil {
		t.Fatalf("DetectDevVolumes: %v", err)
	}
	if len(disc.Candidates) != 1 || disc.Candidates[0].MountPoint != "/Volumes/Dev" {
		t.Fatalf("candidates = %+v, want only /Volumes/Dev", disc.Candidates)
	}

	for _, target := range []string{"/", "/System", "/System/Volumes/Data", "/Volumes/../System"} {
		if _, err := ValidateVolumeTarget(target, disc, host.root); !errors.Is(err, ErrSystemVolumeRefused) && !errors.Is(err, ErrInvalidVolumeTarget) {
			t.Errorf("ValidateVolumeTarget(%q) = %v, want refusal", target, err)
		}
	}
	if err := ValidateMountPointPath("/"); !errors.Is(err, ErrSystemVolumeRefused) {
		t.Errorf("ValidateMountPointPath(/) = %v, want ErrSystemVolumeRefused", err)
	}
	if err := ValidateMountPointPath("/System/Volumes/Data"); !errors.Is(err, ErrSystemVolumeRefused) {
		t.Errorf("ValidateMountPointPath(/System/Volumes/Data) = %v, want ErrSystemVolumeRefused", err)
	}

	// Symlink under /Volumes pointing to / must be refused.
	host.mkdirAll(t, "/Volumes")
	if err := os.Symlink("/", filepath.Join(host.root, "/Volumes/FakeDev")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := ValidateVolumeTarget("/Volumes/FakeDev", disc, host.root); !errors.Is(err, ErrSystemVolumeRefused) {
		t.Errorf("symlink /Volumes/FakeDev returned %v, want ErrSystemVolumeRefused", err)
	}
}

func TestCheckFileProviderListsAllRootsAndFailsClosed(t *testing.T) {
	t.Parallel()
	host := newFakeIndexingHost(t)
	host.mkdirAll(t, "/Volumes/Dev/work/.CloudStorage")
	host.mkdirAll(t, "/Volumes/Dev/profile/Library/CloudStorage")
	host.fileProviderOut = strings.Join([]string{
		"Domain: com.example.drive.FileProvider",
		"  Root: /Volumes/Dev/Cloud Drive",
		"Domain: com.example.other.FileProvider Root: /Volumes/Dev/OtherSync",
	}, "\n")

	res, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: host, Root: host.root})
	if err != nil {
		t.Fatalf("CheckFileProvider: %v", err)
	}
	if !res.HasFileProvider() || len(res.CloudSyncRoots) < 4 {
		t.Fatalf("CloudSyncRoots = %+v, want >= 4 roots", res.CloudSyncRoots)
	}

	// Malformed or unrecognised fileproviderctl output must fail closed.
	host.fileProviderOut = "unexpected garbage line without path or known notice\n"
	if _, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: host, Root: host.root}); !errors.Is(err, ErrFileProviderScanIncomplete) {
		t.Fatalf("unrecognised fileproviderctl output returned %v, want ErrFileProviderScanIncomplete", err)
	}

	// Path value on Domain header or tab-delimited junk must not produce false root.
	host.fileProviderOut = "Domain: /Volumes/Dev/NotADomain\nDomain: com.example.x\tJunk: /Volumes/Dev/Junk\n"
	if _, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: host, Root: host.root}); !errors.Is(err, ErrFileProviderScanIncomplete) {
		t.Fatalf("malformed domain header returned %v, want ErrFileProviderScanIncomplete", err)
	}
}

func TestIndexingStateProviderApplyAndExactRestore(t *testing.T) {
	t.Parallel()
	host := newFakeIndexingHost(t)
	host.mkdirAll(t, "/Volumes/Dev/.git")
	host.mkdirAll(t, "/Volumes/Dev/.Spotlight-V100")

	prov := &IndexingStateProvider{
		Volume:     "/Volumes/Dev",
		Container:  "disk3",
		VolumeUUID: "11111111-2222-3333-4444-555555555555",
		Root:       host.root,
		Runner:     host,
	}

	beforeSnap, err := prov.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	if err := prov.Write(t.Context(), IndexingKeySpotlight, contract.State{Value: SpotlightOff}); err != nil {
		t.Fatalf("Write spotlight off: %v", err)
	}
	if err := EraseSpotlightIndex(t.Context(), host, defaultMdutilBin, "/Volumes/Dev"); err != nil {
		t.Fatalf("EraseSpotlightIndex: %v", err)
	}
	if err := prov.Write(t.Context(), IndexingKeyFSEventsNoLog, contract.State{Value: FSEventsNoLogPresent}); err != nil {
		t.Fatalf("Write no_log: %v", err)
	}
	if err := prov.Write(t.Context(), IndexingKeyTimeMachineExclusion, contract.State{Value: TimeMachineExcluded}); err != nil {
		t.Fatalf("Write tm exclusion: %v", err)
	}

	if host.fseventsRestarts != 1 {
		t.Fatalf("fseventsRestarts = %d, want 1", host.fseventsRestarts)
	}
	if HasSpotlightStore("/Volumes/Dev", host.root) {
		t.Fatal(".Spotlight-V100 still present after EraseSpotlightIndex")
	}

	// Restore must return Spotlight, .fseventsd/no_log, and Time Machine to exact pre-apply state.
	if err := prov.Restore(t.Context(), beforeSnap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !host.spotlight["/Volumes/Dev"] {
		t.Error("Spotlight was not restored to on")
	}
	if host.tmExcluded["/Volumes/Dev"] {
		t.Error("Time Machine exclusion was not removed on restore")
	}
	if _, err := os.Lstat(filepath.Join(host.root, "/Volumes/Dev/.fseventsd/no_log")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".fseventsd/no_log still exists after restore: %v", err)
	}
	if host.fseventsRestarts != 2 {
		t.Fatalf("fseventsRestarts after restore = %d, want 2", host.fseventsRestarts)
	}
}

func TestVerifySpotlightExcludedProbe(t *testing.T) {
	t.Parallel()
	host := newFakeIndexingHost(t)
	host.mkdirAll(t, "/workspace")
	host.mkdirAll(t, "/control")
	host.controlMatchAfterCalls = 1

	opts := ProbeOptions{
		Runner:                host,
		Root:                  host.root,
		ControlDir:            "/control",
		PollAttempts:          2,
		PollInterval:          time.Millisecond,
		WorkspacePollAttempts: 2,
		WorkspacePollInterval: time.Millisecond,
	}
	excluded, detail, err := VerifySpotlightExcludedProbe(t.Context(), "/workspace", opts)
	if err != nil || !excluded {
		t.Fatalf("expected excluded probe to pass, got excluded=%v detail=%q err=%v", excluded, detail, err)
	}

	// If Spotlight returns the workspace probe on a later poll, it must fail.
	host.workspaceCalls = 0
	host.workspaceMatchAtCall = 2
	excluded, detail, err = VerifySpotlightExcludedProbe(t.Context(), "/workspace", opts)
	if err != nil || excluded {
		t.Fatalf("expected leaked workspace probe to report excluded=false, got excluded=%v detail=%q err=%v", excluded, detail, err)
	}

	// If control probe is never indexed, fail closed with ErrSpotlightProbeInconclusive.
	host.controlMatchAfterCalls = -1
	host.workspaceMatchAtCall = 0
	if _, _, err := VerifySpotlightExcludedProbe(t.Context(), "/workspace", opts); !errors.Is(err, ErrSpotlightProbeInconclusive) {
		t.Fatalf("expected ErrSpotlightProbeInconclusive, got %v", err)
	}
}
