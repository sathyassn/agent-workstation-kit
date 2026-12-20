package darwin

import (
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

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

type strictDarwinRunner struct {
	root            string
	apfsListPlist   string
	diskInfoPlists  map[string]string
	fpDumpOut       string
	fpDumpErr       string
	fpDumpExit      int
	fpRejectNonDump bool
	spotlight       map[string]bool
	tmHasDest       bool
	tmDestRawOut    string
	tmDestExit      int
	tmExcluded      map[string]bool
	tmRequireVolFlg bool
	mdutilCalls     [][]string
	tmutilCalls     [][]string
	fpCalls         [][]string
	diskutilCalls   [][]string
	fseventsKick    int
	failKickstart   bool
	onAddVolume     func(container, name string)
	mdutilLeaveDir  bool
}

func (r *strictDarwinRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if len(spec.Argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	base := filepath.Base(spec.Argv[0])
	switch base {
	case "diskutil":
		r.diskutilCalls = append(r.diskutilCalls, slices.Clone(spec.Argv))
		if len(spec.Argv) >= 4 && spec.Argv[1] == "apfs" && spec.Argv[2] == "list" && spec.Argv[3] == "-plist" {
			return platform.ExecResult{ExitCode: 0, Stdout: r.apfsListPlist}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "info" && spec.Argv[2] == "-plist" {
			target := spec.Argv[3]
			if plist, ok := r.diskInfoPlists[target]; ok {
				return platform.ExecResult{ExitCode: 0, Stdout: plist}, nil
			}
			return platform.ExecResult{ExitCode: 1, Stderr: "Could not find disk: " + target}, nil
		}
		if len(spec.Argv) >= 6 && spec.Argv[1] == "apfs" && spec.Argv[2] == "addVolume" {
			if r.onAddVolume != nil {
				r.onAddVolume(spec.Argv[3], spec.Argv[5])
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "Finished APFS operation\n"}, nil
		}
	case "fileproviderctl":
		r.fpCalls = append(r.fpCalls, slices.Clone(spec.Argv))
		if r.fpRejectNonDump && (len(spec.Argv) < 2 || spec.Argv[1] != "dump") {
			return platform.ExecResult{
				ExitCode: 64,
				Stderr:   "Error: unknown command '" + strings.Join(spec.Argv[1:], " ") + "'\nUSAGE: fileproviderctl <subcommand>\n",
			}, nil
		}
		return platform.ExecResult{ExitCode: r.fpDumpExit, Stdout: r.fpDumpOut, Stderr: r.fpDumpErr}, nil
	case "mdutil":
		r.mdutilCalls = append(r.mdutilCalls, slices.Clone(spec.Argv))
		if len(spec.Argv) >= 3 && spec.Argv[1] == "-s" {
			if r.spotlight[spec.Argv[2]] {
				return platform.ExecResult{ExitCode: 0, Stdout: spec.Argv[2] + ":\n\tIndexing enabled.\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: spec.Argv[2] + ":\n\tIndexing disabled.\n"}, nil
		}
		if len(spec.Argv) >= 4 && spec.Argv[1] == "-i" {
			r.spotlight[spec.Argv[3]] = spec.Argv[2] == "on"
			return platform.ExecResult{ExitCode: 0}, nil
		}
		if len(spec.Argv) >= 3 && spec.Argv[1] == "-X" {
			storeDir := filepath.Join(r.root, spec.Argv[2], ".Spotlight-V100")
			if r.mdutilLeaveDir {
				entries, _ := os.ReadDir(storeDir)
				for _, e := range entries {
					_ = os.RemoveAll(filepath.Join(storeDir, e.Name()))
				}
			} else {
				_ = os.RemoveAll(storeDir)
			}
			return platform.ExecResult{ExitCode: 0}, nil
		}
		if len(spec.Argv) >= 3 && spec.Argv[1] == "-E" {
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "tmutil":
		r.tmutilCalls = append(r.tmutilCalls, slices.Clone(spec.Argv))
		if len(spec.Argv) >= 2 && spec.Argv[1] == "destinationinfo" {
			if r.tmDestRawOut != "" || r.tmDestExit != 0 {
				return platform.ExecResult{ExitCode: r.tmDestExit, Stdout: r.tmDestRawOut}, nil
			}
			if !r.tmHasDest {
				return platform.ExecResult{ExitCode: 1, Stderr: "tmutil: No destinations configured.\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "Name : LabBackup\nKind : Local\nID : 1234\n"}, nil
		}
		if len(spec.Argv) >= 3 && spec.Argv[1] == "isexcluded" {
			if r.tmExcluded[spec.Argv[2]] {
				return platform.ExecResult{ExitCode: 0, Stdout: "[Excluded] " + spec.Argv[2] + "\n"}, nil
			}
			return platform.ExecResult{ExitCode: 0, Stdout: "[Included] " + spec.Argv[2] + "\n"}, nil
		}
		if len(spec.Argv) >= 3 && (spec.Argv[1] == "addexclusion" || spec.Argv[1] == "removeexclusion") {
			if r.tmRequireVolFlg && (len(spec.Argv) < 4 || spec.Argv[2] != "-v") {
				return platform.ExecResult{ExitCode: 1, Stderr: "volume exclusion requires -v"}, nil
			}
			vol := spec.Argv[len(spec.Argv)-1]
			r.tmExcluded[vol] = spec.Argv[1] == "addexclusion"
			return platform.ExecResult{ExitCode: 0}, nil
		}
	case "launchctl":
		if len(spec.Argv) >= 4 && spec.Argv[1] == "kickstart" && spec.Argv[3] == fseventsdService {
			if r.failKickstart {
				return platform.ExecResult{ExitCode: 1, Stderr: "kickstart failed"}, nil
			}
			r.fseventsKick++
			return platform.ExecResult{ExitCode: 0}, nil
		}
	}
	return platform.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("unexpected command %v", spec.Argv)}, nil
}

func diskInfoPlist(dev, parent, uuid, name, mount string) string {
	mountPart := ""
	if mount != "" {
		mountPart = fmt.Sprintf("<key>MountPoint</key><string>%s</string>", mount)
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>DeviceIdentifier</key><string>%s</string>
<key>ParentWholeDisk</key><string>%s</string>
<key>APFSVolumeUUID</key><string>%s</string>
<key>VolumeUUID</key><string>%s</string>
<key>VolumeName</key><string>%s</string>
%s
<key>FilesystemType</key><string>apfs</string>
</dict></plist>`, dev, parent, uuid, uuid, name, mountPart)
}

// B3: Real macOS diskutil apfs list -plist uses APFSVolumeUUID and may omit MountPoint.
// Also covers unmounted volumes and post-create validation.
func TestRegressionB3_APFSVolumeUUIDAndMissingMountPointResolvedViaInfo(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/repo/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	const devUUID = "11111111-2222-3333-4444-555555555555"
	const unmountedUUID = "77777777-2222-3333-4444-555555555555"
	const createdUUID = "99999999-8888-7777-6666-555555555555"

	listPlist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array><dict>
<key>ContainerReference</key><string>disk3</string>
<key>Volumes</key><array>
<dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>00000000-0000-0000-0000-000000000002</string><key>Name</key><string>Data</string><key>Roles</key><array><string>Data</string></array></dict>
<dict><key>DeviceIdentifier</key><string>disk3s7</string><key>APFSVolumeUUID</key><string>` + devUUID + `</string><key>Name</key><string>Dev</string><key>FileVault</key><true/><key>Roles</key><array/></dict>
<dict><key>DeviceIdentifier</key><string>disk3s8</string><key>APFSVolumeUUID</key><string>` + unmountedUUID + `</string><key>Name</key><string>Offline</string><key>Roles</key><array/></dict>
</array></dict></array></dict></plist>`

	runner := &strictDarwinRunner{
		root:          root,
		apfsListPlist: listPlist,
		diskInfoPlists: map[string]string{
			"/":                    diskInfoPlist("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"),
			"/System/Volumes/Data": diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"),
			"disk3s1":              diskInfoPlist("disk3s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", ""),
			"disk3s5":              diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"),
			"disk3s7":              diskInfoPlist("disk3s7", "disk3", devUUID, "Dev", "/Volumes/Dev"),
			"disk3s8":              diskInfoPlist("disk3s8", "disk3", unmountedUUID, "Offline", ""),
		},
	}

	disc, err := DetectDevVolumes(t.Context(), APFSOptions{Runner: runner, Root: root})
	if err != nil {
		t.Fatalf("DetectDevVolumes failed on real APFSVolumeUUID shape: %v", err)
	}
	if disc.SystemContainer != "disk3" {
		t.Fatalf("SystemContainer = %q, want disk3", disc.SystemContainer)
	}
	if len(disc.Candidates) != 1 || disc.Candidates[0].MountPoint != "/Volumes/Dev" || disc.Candidates[0].UUID != devUUID {
		t.Fatalf("Candidates = %+v, want [/Volumes/Dev uuid=%s]", disc.Candidates, devUUID)
	}

	// Post-create validation with APFSVolumeUUID and omitted MountPoint in apfs list.
	runner.onAddVolume = func(_, name string) {
		mount := "/Volumes/" + name
		_ = os.MkdirAll(filepath.Join(root, mount), 0o750)
		runner.apfsListPlist = strings.Replace(runner.apfsListPlist, "</array></dict></array>",
			`<dict><key>DeviceIdentifier</key><string>disk3s9</string><key>APFSVolumeUUID</key><string>`+createdUUID+`</string><key>Name</key><string>`+name+`</string><key>Roles</key><array/></dict></array></dict></array>`, 1)
		runner.diskInfoPlists["disk3s9"] = diskInfoPlist("disk3s9", "disk3", createdUUID, name, mount)
	}
	created, err := CreateDevVolume(t.Context(), "disk3", "DevNew", APFSOptions{Runner: runner, Root: root})
	if err != nil {
		t.Fatalf("CreateDevVolume with APFSVolumeUUID failed: %v", err)
	}
	if created.UUID != createdUUID || created.MountPoint != "/Volumes/DevNew" {
		t.Fatalf("created = %+v, want uuid=%s mount=/Volumes/DevNew", created, createdUUID)
	}
}

// H1: External macOS installation listed before boot container must NOT be chosen.
func TestRegressionH1_ExternalInstallationListedFirstAndAmbiguity(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/ExtDev/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/BootDev/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Personal"), 0o750); err != nil {
		t.Fatal(err)
	}

	listPlist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Containers</key><array>
<dict>
  <key>ContainerReference</key><string>disk2</string>
  <key>Volumes</key><array>
    <dict><key>DeviceIdentifier</key><string>disk2s1</string><key>APFSVolumeUUID</key><string>EXT-0001</string><key>Name</key><string>External Mac</string><key>MountPoint</key><string>/Volumes/External Mac</string><key>Roles</key><array><string>System</string></array></dict>
    <dict><key>DeviceIdentifier</key><string>disk2s2</string><key>APFSVolumeUUID</key><string>EXT-0002</string><key>Name</key><string>External Mac - Data</string><key>MountPoint</key><string>/Volumes/External Mac - Data</string><key>Roles</key><array><string>Data</string></array></dict>
    <dict><key>DeviceIdentifier</key><string>disk2s3</string><key>APFSVolumeUUID</key><string>EXT-DEV-1</string><key>Name</key><string>ExtDev</string><key>MountPoint</key><string>/Volumes/ExtDev</string><key>Roles</key><array/></dict>
  </array>
</dict>
<dict>
  <key>ContainerReference</key><string>disk3</string>
  <key>Volumes</key><array>
    <dict><key>DeviceIdentifier</key><string>disk3s1</string><key>APFSVolumeUUID</key><string>BOOT-0001</string><key>Name</key><string>Macintosh HD</string><key>Roles</key><array><string>System</string></array></dict>
    <dict><key>DeviceIdentifier</key><string>disk3s5</string><key>APFSVolumeUUID</key><string>BOOT-0002</string><key>Name</key><string>Data</string><key>MountPoint</key><string>/System/Volumes/Data</string><key>Roles</key><array><string>Data</string></array></dict>
    <dict><key>DeviceIdentifier</key><string>disk3s7</string><key>APFSVolumeUUID</key><string>BOOT-DEV-1</string><key>Name</key><string>BootDev</string><key>MountPoint</key><string>/Volumes/BootDev</string><key>Roles</key><array/></dict>
    <dict><key>DeviceIdentifier</key><string>disk3s8</string><key>APFSVolumeUUID</key><string>BOOT-PERS-1</string><key>Name</key><string>Personal</string><key>MountPoint</key><string>/Volumes/Personal</string><key>Roles</key><array/></dict>
  </array>
</dict>
</array></dict></plist>`

	runner := &strictDarwinRunner{
		root:          root,
		apfsListPlist: listPlist,
		diskInfoPlists: map[string]string{
			"/":                    diskInfoPlist("disk3s1s1", "disk3", "BOOT-0001", "Macintosh HD", "/"),
			"/System/Volumes/Data": diskInfoPlist("disk3s5", "disk3", "BOOT-0002", "Data", "/System/Volumes/Data"),
			"disk3s1":              diskInfoPlist("disk3s1", "disk3", "BOOT-0001", "Macintosh HD", ""),
			"disk3s5":              diskInfoPlist("disk3s5", "disk3", "BOOT-0002", "Data", "/System/Volumes/Data"),
			"disk3s7":              diskInfoPlist("disk3s7", "disk3", "BOOT-DEV-1", "BootDev", "/Volumes/BootDev"),
			"disk3s8":              diskInfoPlist("disk3s8", "disk3", "BOOT-PERS-1", "Personal", "/Volumes/Personal"),
		},
	}

	disc, err := DetectDevVolumes(t.Context(), APFSOptions{Runner: runner, Root: root})
	if err != nil {
		t.Fatalf("DetectDevVolumes: %v", err)
	}
	if disc.SystemContainer != "disk3" {
		t.Fatalf("SystemContainer = %q, want active boot container disk3 (not external disk2)", disc.SystemContainer)
	}
	if len(disc.Candidates) != 1 || disc.Candidates[0].MountPoint != "/Volumes/BootDev" {
		t.Fatalf("Candidates = %+v, want only /Volumes/BootDev", disc.Candidates)
	}

	// Ambiguity: / and /System/Volumes/Data disagree on container -> must fail closed.
	runner.diskInfoPlists["/System/Volumes/Data"] = diskInfoPlist("disk2s2", "disk2", "EXT-0002", "Data", "/System/Volumes/Data")
	if _, err := DetectDevVolumes(t.Context(), APFSOptions{Runner: runner, Root: root}); err == nil {
		t.Fatal("expected DetectDevVolumes to reject conflicting / and /System/Volumes/Data containers")
	}
}

// H2: File Provider uses supported `fileproviderctl dump`, catches case-mismatched / symlink roots,
// fails closed on unsupported commands & ambiguity, and retains discovered roots on incomplete scans.
func TestRegressionH2_FileProviderDumpCaseMismatchAndPartialScanRetention(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/proj/.git"), 0o750); err != nil {
		t.Fatal(err)
	}

	// 1. Must invoke `fileproviderctl dump`, NOT `domain list`.
	runner := &strictDarwinRunner{
		root:            root,
		fpRejectNonDump: true,
		fpDumpOut: strings.Join([]string{
			"=== FILE PROVIDER DAEMON STATE DUMP ===",
			"Domain: com.example.drive.FileProvider",
			"  Root Path (URL): file:///Volumes/Dev/Cloud%20Drive",
		}, "\n"),
	}
	res, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: runner, Root: root})
	if err != nil {
		t.Fatalf("CheckFileProvider with fileproviderctl dump failed: %v (calls=%v)", err, runner.fpCalls)
	}
	if !res.HasFileProvider() || len(res.CloudSyncRoots) != 1 || res.CloudSyncRoots[0].Path != "/Volumes/Dev/Cloud Drive" {
		t.Fatalf("CloudSyncRoots = %+v, want /Volumes/Dev/Cloud Drive", res.CloudSyncRoots)
	}
	if len(runner.fpCalls) == 0 || len(runner.fpCalls[0]) < 2 || runner.fpCalls[0][1] != "dump" {
		t.Fatalf("fileproviderctl argv = %v, want dump subcommand", runner.fpCalls)
	}

	// 2. Case-mismatched root `/Volumes/dev/Sync` for `/Volumes/Dev` must NEVER silently pass.
	runner2 := &strictDarwinRunner{
		root:            root,
		fpRejectNonDump: true,
		fpDumpOut:       "Domain: com.example.sync.FileProvider\n  Root: /Volumes/dev/Sync\n",
	}
	res2, err2 := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: runner2, Root: root})
	if err2 == nil && !res2.HasFileProvider() {
		t.Fatalf("case-mismatched root /Volumes/dev/Sync was silently discarded for /Volumes/Dev! res=%+v", res2)
	}

	// 3. Symlink alias pointing onto /Volumes/Dev resolved by filesystem identity.
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/RealSync"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "/srv/alias"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "/Volumes/Dev/RealSync"), filepath.Join(root, "/srv/alias/SyncAlias")); err != nil {
		t.Fatal(err)
	}
	runner3 := &strictDarwinRunner{
		root:            root,
		fpRejectNonDump: true,
		fpDumpOut:       "Domain: com.example.alias.FileProvider\n  Root: /srv/alias/SyncAlias\n",
	}
	res3, err3 := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: runner3, Root: root})
	if err3 != nil || !res3.HasFileProvider() {
		t.Fatalf("symlink alias pointing to /Volumes/Dev was missed: res=%+v err=%v", res3, err3)
	}

	// 4. Case-insensitive .cloudstorage folder detected.
	rootCase := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(rootCase, "/Volumes/Dev/sync/.cloudstorage"), 0o750); err != nil {
		t.Fatal(err)
	}
	runnerCase := &strictDarwinRunner{root: rootCase, fpRejectNonDump: true, fpDumpOut: ""}
	resCase, errCase := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: runnerCase, Root: rootCase})
	if errCase != nil || !resCase.HasFileProvider() {
		t.Fatalf("case-variant .cloudstorage was missed: res=%+v err=%v", resCase, errCase)
	}

	// 5. Incomplete scan retains already-discovered fs roots AND fileproviderctl roots.
	rootPartial := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(rootPartial, "/Volumes/Dev/a/.CloudStorage"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootPartial, "/Volumes/Dev/b/c/d/e"), 0o750); err != nil {
		t.Fatal(err)
	}
	runnerPartial := &strictDarwinRunner{
		root:            rootPartial,
		fpRejectNonDump: true,
		fpDumpOut:       "Domain: com.example.drive.FileProvider\n  Root: /Volumes/Dev/Drive\n",
	}
	resPartial, errPartial := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{
		Runner:   runnerPartial,
		Root:     rootPartial,
		MaxDepth: 1,
	})
	if !errors.Is(errPartial, ErrFileProviderScanIncomplete) {
		t.Fatalf("expected ErrFileProviderScanIncomplete, got %v", errPartial)
	}
	if len(resPartial.CloudSyncRoots) < 2 {
		t.Fatalf("incomplete scan dropped discovered roots: got %+v, want >=2 (fs + fileproviderctl)", resPartial.CloudSyncRoots)
	}
}

// H3: tmutil must use -v for volume exclusions, reject unknown destinationinfo output,
// and refuse incomplete undo when destination disappears.
func TestRegressionH3_TimeMachineVolumeFlagUnknownOutputAndDisappearingDest(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	const devUUID = "11111111-2222-3333-4444-555555555555"
	runner := &strictDarwinRunner{
		root:            root,
		apfsListPlist:   sampleAPFSPlistWithDev("/Volumes/Dev", devUUID),
		diskInfoPlists:  map[string]string{"/": diskInfoPlist("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"), "/System/Volumes/Data": diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"), "disk3s7": diskInfoPlist("disk3s7", "disk3", devUUID, "Dev", "/Volumes/Dev")},
		spotlight:       map[string]bool{"/Volumes/Dev": true},
		tmHasDest:       true,
		tmExcluded:      map[string]bool{"/Volumes/Dev": false},
		tmRequireVolFlg: true,
	}

	// 1. Unknown destinationinfo output must fail closed, not return (false, nil).
	runner.tmDestRawOut = "unexpected tmutil output format\n"
	if _, err := HasTimeMachineDestination(t.Context(), runner, defaultTmutilBin); err == nil {
		t.Fatal("expected unknown tmutil destinationinfo output to fail closed")
	}
	runner.tmDestRawOut = ""

	// 2. addexclusion / removeexclusion must pass -v flag.
	prov := &IndexingStateProvider{
		Volume:     "/Volumes/Dev",
		Container:  "disk3",
		VolumeUUID: devUUID,
		Root:       root,
		Runner:     runner,
	}
	snap, err := prov.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := prov.Write(t.Context(), IndexingKeyTimeMachineExclusion, contract.State{Value: TimeMachineExcluded}); err != nil {
		t.Fatalf("Write TM exclusion (requires -v): %v", err)
	}
	foundAddV := false
	for _, argv := range runner.tmutilCalls {
		if len(argv) == 4 && argv[1] == "addexclusion" && argv[2] == "-v" && argv[3] == "/Volumes/Dev" {
			foundAddV = true
		}
	}
	if !foundAddV {
		t.Fatalf("tmutil addexclusion did not pass -v: calls=%v", runner.tmutilCalls)
	}

	// 3. Destination disappears before Restore -> must refuse incomplete undo!
	runner.tmHasDest = false
	if err := prov.Restore(t.Context(), snap); err == nil {
		t.Fatal("Restore silently skipped Time Machine restore when destination disappeared")
	}

	// 4. Destination returns -> Restore succeeds using removeexclusion -v.
	runner.tmHasDest = true
	if err := prov.Restore(t.Context(), snap); err != nil {
		t.Fatalf("Restore after destination returned: %v", err)
	}
	foundRemV := false
	for _, argv := range runner.tmutilCalls {
		if len(argv) == 4 && argv[1] == "removeexclusion" && argv[2] == "-v" && argv[3] == "/Volumes/Dev" {
			foundRemV = true
		}
	}
	if !foundRemV {
		t.Fatalf("tmutil removeexclusion did not pass -v: calls=%v", runner.tmutilCalls)
	}
}

// H7: mdutil -X removes index store; CheckSpotlightStore accepts an empty leftover directory
// while rejecting populated index data.
func TestRegressionH7_SpotlightCleanupUsesXAndAcceptsEmptyLeftoverDir(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	storeFile := filepath.Join(root, "/Volumes/Dev/.Spotlight-V100/Store-V2/index.db")
	if err := os.MkdirAll(filepath.Dir(storeFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storeFile, []byte("index-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &strictDarwinRunner{
		root:           root,
		mdutilLeaveDir: true,
	}
	if err := EraseSpotlightIndex(t.Context(), runner, defaultMdutilBin, "/Volumes/Dev"); err != nil {
		t.Fatalf("EraseSpotlightIndex: %v", err)
	}
	if len(runner.mdutilCalls) != 1 || !slices.Equal(runner.mdutilCalls[0], []string{defaultMdutilBin, "-X", "/Volumes/Dev"}) {
		t.Fatalf("mdutil argv = %v, want [%s -X /Volumes/Dev]", runner.mdutilCalls, defaultMdutilBin)
	}
	// Directory remains but is empty: CheckSpotlightStore must report no active store!
	hasStore, err := CheckSpotlightStore("/Volumes/Dev", root)
	if err != nil {
		t.Fatalf("CheckSpotlightStore on empty leftover dir: %v", err)
	}
	if hasStore {
		t.Fatal("CheckSpotlightStore rejected an empty leftover .Spotlight-V100 directory")
	}
}

// M1: Mode 0000 restoration must preserve exact 0000 permissions (not turn into 0644),
// and oversized no_log reads must fail closed.
func TestRegressionM1_NoLogMode0000AndBoundedRead(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/.fseventsd"), 0o750); err != nil {
		t.Fatal(err)
	}
	noLogPath := filepath.Join(root, "/Volumes/Dev/.fseventsd/no_log")
	if err := os.WriteFile(noLogPath, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(noLogPath, 0o644); err != nil { //nolint:gosec // test starts from 0644 to verify exact 0000 restore
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(noLogPath, 0o600)
	})

	const devUUID = "11111111-2222-3333-4444-555555555555"
	runner := &strictDarwinRunner{
		root:           root,
		apfsListPlist:  sampleAPFSPlistWithDev("/Volumes/Dev", devUUID),
		diskInfoPlists: map[string]string{"/": diskInfoPlist("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"), "/System/Volumes/Data": diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"), "disk3s7": diskInfoPlist("disk3s7", "disk3", devUUID, "Dev", "/Volumes/Dev")},
		spotlight:      map[string]bool{"/Volumes/Dev": true},
		tmHasDest:      false,
		tmExcluded:     map[string]bool{},
	}
	prov := &IndexingStateProvider{
		Volume:     "/Volumes/Dev",
		Container:  "disk3",
		VolumeUUID: devUUID,
		Root:       root,
		Runner:     runner,
	}

	// Construct snapshot with exact mode 0000.
	snapPayload, err := json.Marshal(map[string]any{
		"version":                  indexingSnapshotVer,
		"volume":                   "/Volumes/Dev",
		"container":                "disk3",
		"volume_uuid":              devUUID,
		"spotlight_enabled":        true,
		"fsevents_dir_existed":     true,
		"fsevents_no_log_present":  true,
		"fsevents_no_log_mode":     0,
		"fsevents_no_log_mode_set": true,
		"time_machine_has_dest":    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := prov.Restore(t.Context(), contract.Snapshot{Provider: contract.ProviderIndexing, Data: snapPayload}); err != nil {
		t.Fatalf("Restore mode 0000: %v", err)
	}
	info, err := os.Lstat(noLogPath)
	if err != nil {
		t.Fatalf("lstat restored no_log: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o000 {
		t.Fatalf("restored no_log mode = %04o, want 0000", got)
	}

	// Oversized no_log (> 64 KiB) must be rejected by bounded read.
	if err := os.Chmod(noLogPath, 0o600); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 128*1024)
	if err := os.WriteFile(noLogPath, big, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Read(t.Context(), IndexingKeyFSEventsNoLog); !errors.Is(err, ErrMarkerChanged) {
		t.Fatalf("expected ErrMarkerChanged for oversized no_log, got %v", err)
	}
}

// M1: Concurrent replacement between stat and open fails closed; concurrent
// creation during initial write preserves the concurrently created marker.
func TestRegressionM1_ConcurrentReplacementAndNoReplaceCreation(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	fsDir := filepath.Join(root, "/Volumes/Dev/.fseventsd")
	if err := os.MkdirAll(fsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	noLogPath := filepath.Join(fsDir, "no_log")
	if err := os.WriteFile(noLogPath, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	const devUUID = "11111111-2222-3333-4444-555555555555"
	runner := &strictDarwinRunner{
		root:           root,
		apfsListPlist:  sampleAPFSPlistWithDev("/Volumes/Dev", devUUID),
		diskInfoPlists: map[string]string{"/": diskInfoPlist("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"), "/System/Volumes/Data": diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"), "disk3s7": diskInfoPlist("disk3s7", "disk3", devUUID, "Dev", "/Volumes/Dev")},
		spotlight:      map[string]bool{"/Volumes/Dev": true},
	}

	// 1. Swap file inode between Fstatat and Openat -> must fail with ErrMarkerChanged.
	prov := &IndexingStateProvider{
		Volume:     "/Volumes/Dev",
		Container:  "disk3",
		VolumeUUID: devUUID,
		Root:       root,
		Runner:     runner,
		afterNoLogStat: func() {
			tmp := filepath.Join(fsDir, "swapped")
			_ = os.WriteFile(tmp, []byte("swapped-content"), 0o600)
			_ = os.Rename(tmp, noLogPath)
		},
	}
	if _, err := prov.Read(t.Context(), IndexingKeyFSEventsNoLog); !errors.Is(err, ErrMarkerChanged) {
		t.Fatalf("concurrent inode swap returned %v, want ErrMarkerChanged", err)
	}

	// 2. Concurrent creation during initial write (replace=false) must NOT overwrite concurrent marker.
	if err := os.Remove(noLogPath); err != nil {
		t.Fatal(err)
	}
	prov2 := &IndexingStateProvider{
		Volume:     "/Volumes/Dev",
		Container:  "disk3",
		VolumeUUID: devUUID,
		Root:       root,
		Runner:     runner,
		beforeNoLogLink: func() {
			_ = os.WriteFile(noLogPath, []byte("concurrent-creator\n"), 0o600)
		},
	}
	changed, err := prov2.ensureFSEventsNoLog("/Volumes/Dev", nil, 0o644, false)
	if err != nil {
		t.Fatalf("ensureFSEventsNoLog with concurrent creator: %v", err)
	}
	if changed {
		t.Fatal("expected changed=false when concurrent creator won")
	}
	got, err := os.ReadFile(noLogPath) //nolint:gosec // test path under t.TempDir
	if err != nil || string(got) != "concurrent-creator\n" {
		t.Fatalf("concurrently created marker was overwritten: got %q (err=%v)", got, err)
	}
}

// H2: Unsupported-command output and domain-only output both fail closed.
func TestRegressionH2_UnsupportedCommandAndDomainOnlyFailClosed(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev"), 0o750); err != nil {
		t.Fatal(err)
	}

	runnerUnsupported := &strictDarwinRunner{
		root:       root,
		fpDumpExit: 64,
		fpDumpErr:  "Error: unknown command 'dump'\nUSAGE: fileproviderctl <subcommand>",
	}
	if _, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: runnerUnsupported, Root: root}); !errors.Is(err, ErrFileProviderScanIncomplete) {
		t.Fatalf("unsupported fileproviderctl command returned %v, want ErrFileProviderScanIncomplete", err)
	}

	runnerDomainOnly := &strictDarwinRunner{
		root:            root,
		fpRejectNonDump: true,
		fpDumpOut:       "Domain: com.example.orphan.FileProvider\n  State: Connected\n",
	}
	if _, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{Runner: runnerDomainOnly, Root: root}); !errors.Is(err, ErrFileProviderScanIncomplete) {
		t.Fatalf("domain-only root without path returned %v, want ErrFileProviderScanIncomplete", err)
	}
}

// M3: Scoped keep-Spotlight snapshot/restore touches only FSEvents and never
// reverts later operator changes to Spotlight or Time Machine.
func TestRegressionM3_ScopedRestorePreservesUnmanagedSettings(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	const devUUID = "11111111-2222-3333-4444-555555555555"
	runner := &strictDarwinRunner{
		root:            root,
		apfsListPlist:   sampleAPFSPlistWithDev("/Volumes/Dev", devUUID),
		diskInfoPlists:  map[string]string{"/": diskInfoPlist("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"), "/System/Volumes/Data": diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"), "disk3s7": diskInfoPlist("disk3s7", "disk3", devUUID, "Dev", "/Volumes/Dev")},
		spotlight:       map[string]bool{"/Volumes/Dev": true},
		tmHasDest:       true,
		tmExcluded:      map[string]bool{"/Volumes/Dev": false},
		tmRequireVolFlg: true,
	}
	prov := &IndexingStateProvider{
		Volume:      "/Volumes/Dev",
		Container:   "disk3",
		VolumeUUID:  devUUID,
		Root:        root,
		Runner:      runner,
		ManagedKeys: []contract.StateKey{IndexingKeyFSEventsNoLog},
	}
	snap, err := prov.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot keep-only: %v", err)
	}
	if err := prov.Write(t.Context(), IndexingKeyFSEventsNoLog, contract.State{Value: FSEventsNoLogPresent}); err != nil {
		t.Fatalf("Write no_log: %v", err)
	}
	// Operator changes Spotlight and Time Machine manually after keep-only apply.
	runner.spotlight["/Volumes/Dev"] = false
	runner.tmExcluded["/Volumes/Dev"] = true

	if err := prov.Restore(t.Context(), snap); err != nil {
		t.Fatalf("Restore keep-only: %v", err)
	}
	if runner.spotlight["/Volumes/Dev"] {
		t.Error("keep-only Restore reverted operator's Spotlight change")
	}
	if !runner.tmExcluded["/Volumes/Dev"] {
		t.Error("keep-only Restore reverted operator's Time Machine change")
	}
	if _, err := os.Lstat(filepath.Join(root, "/Volumes/Dev/.fseventsd/no_log")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no_log still present after restore: %v", err)
	}
}

// M6: Boot-container resolution must handle DeviceIdentifier-only responses
// (such as "disk3s1s1" and "disk12s1s2" without ParentWholeDisk/APFSContainerReference)
// and reject malformed DeviceIdentifier values fail-closed.
func TestRegressionM6_DeviceOnlyBootContainerFallbackAndMalformed(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/proj/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	const devUUID = "11111111-2222-3333-4444-555555555555"

	deviceOnlyPlist := func(dev, uuid, name, mount string) string {
		mountPart := ""
		if mount != "" {
			mountPart = fmt.Sprintf("<key>MountPoint</key><string>%s</string>", mount)
		}
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>DeviceIdentifier</key><string>%s</string>
<key>APFSVolumeUUID</key><string>%s</string>
<key>VolumeName</key><string>%s</string>
%s
<key>FilesystemType</key><string>apfs</string>
</dict></plist>`, dev, uuid, name, mountPart)
	}

	// 1. Device-only response for / ("disk3s1s1") and /System/Volumes/Data ("disk3s5").
	runner := &strictDarwinRunner{
		root:          root,
		apfsListPlist: sampleAPFSPlistWithDev("/Volumes/Dev", devUUID),
		diskInfoPlists: map[string]string{
			"/":                    deviceOnlyPlist("disk3s1s1", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"),
			"/System/Volumes/Data": deviceOnlyPlist("disk3s5", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"),
			"disk3s1":              deviceOnlyPlist("disk3s1", "00000000-0000-0000-0000-000000000001", "Macintosh HD", ""),
			"disk3s7":              deviceOnlyPlist("disk3s7", devUUID, "Dev", "/Volumes/Dev"),
		},
	}
	disc, err := DetectDevVolumes(t.Context(), APFSOptions{Runner: runner, Root: root})
	if err != nil {
		t.Fatalf("DetectDevVolumes with device-only disk3s1s1 failed: %v", err)
	}
	if disc.SystemContainer != "disk3" {
		t.Fatalf("SystemContainer = %q, want disk3", disc.SystemContainer)
	}
	if len(disc.Candidates) != 1 || disc.Candidates[0].MountPoint != "/Volumes/Dev" {
		t.Fatalf("Candidates = %+v, want [/Volumes/Dev]", disc.Candidates)
	}

	// 2. Multi-digit container device-only response ("disk12s1s2").
	list12 := strings.ReplaceAll(sampleAPFSPlistWithDev("/Volumes/Dev", devUUID), "disk3", "disk12")
	runner12 := &strictDarwinRunner{
		root:          root,
		apfsListPlist: list12,
		diskInfoPlists: map[string]string{
			"/":                    deviceOnlyPlist("disk12s1s2", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"),
			"/System/Volumes/Data": deviceOnlyPlist("disk12s5", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"),
			"disk12s1":             deviceOnlyPlist("disk12s1", "00000000-0000-0000-0000-000000000001", "Macintosh HD", ""),
			"disk12s7":             deviceOnlyPlist("disk12s7", devUUID, "Dev", "/Volumes/Dev"),
		},
	}
	disc12, err := DetectDevVolumes(t.Context(), APFSOptions{Runner: runner12, Root: root})
	if err != nil {
		t.Fatalf("DetectDevVolumes with device-only disk12s1s2 failed: %v", err)
	}
	if disc12.SystemContainer != "disk12" {
		t.Fatalf("SystemContainer = %q, want disk12", disc12.SystemContainer)
	}

	// 3. Malformed DeviceIdentifier values must fail closed.
	for _, badDev := range []string{"", "disk3", "disk3s", "disk3s1x", "disk3s1s", "rdisk3s1", "/dev/disk3s1", "nvme0n1p1", "di3s1"} {
		if got := containerRefFromDevice(badDev); got != "" {
			t.Errorf("containerRefFromDevice(%q) = %q, want empty", badDev, got)
		}
		badRunner := &strictDarwinRunner{
			root:          root,
			apfsListPlist: sampleAPFSPlistWithDev("/Volumes/Dev", devUUID),
			diskInfoPlists: map[string]string{
				"/": deviceOnlyPlist(badDev, "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"),
			},
		}
		if _, err := DetectDevVolumes(t.Context(), APFSOptions{Runner: badRunner, Root: root}); !errors.Is(err, ErrVolumeNotFound) {
			t.Errorf("DetectDevVolumes with malformed device %q returned %v, want ErrVolumeNotFound", badDev, err)
		}
	}
}

// H10: File Provider device checks must use a consistent stat API (not *unix.Stat_t
// asserted on os.Stat.Sys()), detect device-only matches under unrelated spellings,
// distinguish different devices, and fail closed when mount identity is unavailable.
func TestRegressionH10_FileProviderDeviceMatchDistinctAndUnavailableIdentity(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/proj/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "/System/Volumes/Data/CustomBind/OneDrive"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/OtherVol/OneDrive"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/dev/OneDrive"), 0o750); err != nil {
		t.Fatal(err)
	}

	// 1. Live unix.Stat check: same-directory hard-identity match works without
	// custom stat injection (on real unix.Stat, never failing *unix.Stat_t type assertion).
	liveStat, err := statFileIdentity(filepath.Join(root, "/Volumes/Dev"))
	if err != nil {
		t.Fatalf("statFileIdentity on real directory failed: %v", err)
	}
	if liveStat.Ino == 0 {
		t.Fatalf("statFileIdentity returned zero inode: %+v", liveStat)
	}

	// 2. Device-only match: reported root does NOT share path prefix, symlink target,
	// or case-folded volume name with /Volumes/Dev, ONLY the same device ID!
	runnerSameDev := &strictDarwinRunner{
		root:            root,
		fpRejectNonDump: true,
		fpDumpOut: strings.Join([]string{
			"=== FILE PROVIDER DAEMON STATE DUMP ===",
			"Domain: com.microsoft.OneDrive.FileProvider",
			"  Root Path (URL): file:///System/Volumes/Data/CustomBind/OneDrive",
		}, "\n"),
	}
	sameDevStat := func(path string) (platform.FileID, error) {
		switch path {
		case filepath.Join(root, "/Volumes/Dev"):
			return platform.FileID{Dev: 42, Ino: 100}, nil
		case filepath.Join(root, "/System/Volumes/Data/CustomBind/OneDrive"):
			return platform.FileID{Dev: 42, Ino: 999}, nil
		default:
			return platform.FileID{}, fs.ErrNotExist
		}
	}
	resSame, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{
		Runner:   runnerSameDev,
		Root:     root,
		statPath: sameDevStat,
	})
	if err != nil {
		t.Fatalf("CheckFileProvider device-only match returned err: %v", err)
	}
	if !resSame.HasFileProvider() || len(resSame.CloudSyncRoots) != 1 || resSame.CloudSyncRoots[0].Path != "/System/Volumes/Data/CustomBind/OneDrive" {
		t.Fatalf("device-only match missed same-device File Provider root: res=%+v", resSame)
	}

	// 3. Distinct device: both an unrelated mount AND a case-variant /Volumes/dev on
	// a provably distinct device must NOT match /Volumes/Dev.
	runnerDistinct := &strictDarwinRunner{
		root:            root,
		fpRejectNonDump: true,
		fpDumpOut: strings.Join([]string{
			"=== FILE PROVIDER DAEMON STATE DUMP ===",
			"Domain: com.microsoft.OneDrive.FileProvider",
			"  Root Path (URL): file:///Volumes/OtherVol/OneDrive",
			"Domain: com.example.CaseSensitive.FileProvider",
			"  Root Path (URL): file:///Volumes/dev/OneDrive",
		}, "\n"),
	}
	distinctDevStat := func(path string) (platform.FileID, error) {
		switch path {
		case filepath.Join(root, "/Volumes/Dev"):
			return platform.FileID{Dev: 42, Ino: 100}, nil
		case filepath.Join(root, "/Volumes/OtherVol/OneDrive"):
			return platform.FileID{Dev: 99, Ino: 200}, nil
		case filepath.Join(root, "/Volumes/dev/OneDrive"):
			return platform.FileID{Dev: 77, Ino: 300}, nil
		case filepath.Join(root, "/Volumes/dev"):
			return platform.FileID{Dev: 77, Ino: 301}, nil
		default:
			return platform.FileID{}, fs.ErrNotExist
		}
	}
	resDistinct, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{
		Runner:   runnerDistinct,
		Root:     root,
		statPath: distinctDevStat,
	})
	if err != nil {
		t.Fatalf("CheckFileProvider distinct devices failed: %v", err)
	}
	if resDistinct.HasFileProvider() {
		t.Fatalf("distinct devices falsely matched /Volumes/Dev: %+v", resDistinct.CloudSyncRoots)
	}

	// 4. Unavailable mount identity must fail closed with ErrFileProviderScanIncomplete.
	unavailStat := func(path string) (platform.FileID, error) {
		if path == filepath.Join(root, "/Volumes/Dev") {
			return platform.FileID{}, errors.New("stat mount unavailable")
		}
		return platform.FileID{Dev: 99, Ino: 200}, nil
	}
	if _, err := CheckFileProvider(t.Context(), "/Volumes/Dev", FileProviderOptions{
		Runner:   runnerDistinct,
		Root:     root,
		statPath: unavailStat,
	}); !errors.Is(err, ErrFileProviderScanIncomplete) {
		t.Fatalf("unavailable mount identity returned %v, want ErrFileProviderScanIncomplete", err)
	}
}

// H9 (provider layer): RestoreWithOptions and VerifyRestored must refuse keys
// that were not captured in the snapshot instead of treating zero-valued fields
// (e.g. SpotlightEnabled=false) as captured baseline values.
func TestRegressionH9_ProviderRefusesUncapturedKeyRestoreAndVerify(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	const devUUID = "11111111-2222-3333-4444-555555555555"
	runner := &strictDarwinRunner{
		root:            root,
		apfsListPlist:   sampleAPFSPlistWithDev("/Volumes/Dev", devUUID),
		diskInfoPlists:  map[string]string{"/": diskInfoPlist("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"), "/System/Volumes/Data": diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"), "disk3s7": diskInfoPlist("disk3s7", "disk3", devUUID, "Dev", "/Volumes/Dev")},
		spotlight:       map[string]bool{"/Volumes/Dev": false},
		tmHasDest:       true,
		tmExcluded:      map[string]bool{"/Volumes/Dev": false},
		tmRequireVolFlg: true,
	}
	prov := &IndexingStateProvider{
		Volume:     "/Volumes/Dev",
		Container:  "disk3",
		VolumeUUID: devUUID,
		Root:       root,
		Runner:     runner,
	}
	tmOnlySnap, err := prov.SnapshotKeys(t.Context(), []contract.StateKey{IndexingKeyTimeMachineExclusion})
	if err != nil {
		t.Fatalf("SnapshotKeys TM-only: %v", err)
	}
	if err := prov.RestoreWithOptions(t.Context(), tmOnlySnap, RestoreOptions{
		ManagedKeys: []contract.StateKey{IndexingKeySpotlight, IndexingKeyTimeMachineExclusion},
	}); err == nil {
		t.Fatal("RestoreWithOptions silently accepted uncaptured IndexingKeySpotlight from TM-only snapshot")
	}
	if err := prov.VerifyRestored(t.Context(), tmOnlySnap, []contract.StateKey{IndexingKeySpotlight}); err == nil {
		t.Fatal("VerifyRestored silently accepted uncaptured IndexingKeySpotlight from TM-only snapshot")
	}
}

// H11 (provider layer): IndexingStateProvider.Restore must durably persist a
// pending fseventsd restart so a fresh provider instance (as created during
// engine rollback recovery) replays launchctl kickstart even when no_log was
// already removed before the restart failure.
func TestRegressionH11_ProviderRestorePersistsPendingRestartAcrossFreshProvider(t *testing.T) {
	t.Parallel()
	root := canonicalTempDir(t)
	stateDir := "/private/var/db/agent-workstation-kit/indexing"
	if err := os.MkdirAll(filepath.Join(root, "/Volumes/Dev/.git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	const devUUID = "11111111-2222-3333-4444-555555555555"
	runner := &strictDarwinRunner{
		root:           root,
		apfsListPlist:  sampleAPFSPlistWithDev("/Volumes/Dev", devUUID),
		diskInfoPlists: map[string]string{"/": diskInfoPlist("disk3s1s1", "disk3", "00000000-0000-0000-0000-000000000001", "Macintosh HD", "/"), "/System/Volumes/Data": diskInfoPlist("disk3s5", "disk3", "00000000-0000-0000-0000-000000000002", "Data", "/System/Volumes/Data"), "disk3s7": diskInfoPlist("disk3s7", "disk3", devUUID, "Dev", "/Volumes/Dev")},
		spotlight:      map[string]bool{"/Volumes/Dev": true},
		tmHasDest:      false,
		tmExcluded:     map[string]bool{"/Volumes/Dev": false},
	}

	p1 := &IndexingStateProvider{
		Volume:      "/Volumes/Dev",
		Container:   "disk3",
		VolumeUUID:  devUUID,
		Root:        root,
		StateDir:    stateDir,
		Runner:      runner,
		ManagedKeys: []contract.StateKey{IndexingKeyFSEventsNoLog},
	}
	snap, err := p1.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := p1.Write(t.Context(), IndexingKeyFSEventsNoLog, contract.State{Value: FSEventsNoLogPresent}); err != nil {
		t.Fatalf("Write no_log: %v", err)
	}
	kicksAfterWrite := runner.fseventsKick

	// Interrupt rollback at kickstart: no_log is removed, kickstart fails.
	runner.failKickstart = true
	if err := p1.Restore(t.Context(), snap); err == nil {
		t.Fatal("expected Restore to fail when launchctl kickstart fails")
	}
	if _, statErr := os.Lstat(filepath.Join(root, "/Volumes/Dev/.fseventsd/no_log")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no_log removed before kickstart failure, got %v", statErr)
	}

	// Brand-new provider instance (empty in-memory map) resumes rollback.
	runner.failKickstart = false
	p2 := &IndexingStateProvider{
		Root:     root,
		StateDir: stateDir,
		Runner:   runner,
	}
	if err := p2.Restore(t.Context(), snap); err != nil {
		t.Fatalf("fresh-provider Restore failed: %v", err)
	}
	if runner.fseventsKick != kicksAfterWrite+1 {
		t.Fatalf("fresh-provider Restore lost fseventsd restart obligation: kicks=%d, want %d", runner.fseventsKick, kicksAfterWrite+1)
	}
}
