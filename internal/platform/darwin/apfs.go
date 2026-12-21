package darwin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	defaultDiskutilBin = "/usr/sbin/diskutil"
	diskutilSubAPFS    = "apfs"
	diskutilSubList    = "list"
	diskutilSubInfo    = "info"
	diskutilPlistFlag  = "-plist"
	volumesPrefix      = "/Volumes/"
	systemVolumesPref  = "/System/Volumes/"
	dataVolumeMount    = "/System/Volumes/Data"
	roleDataLower      = "data"

	maxDevScanDepth   = 3
	maxDevScanEntries = 2048
	maxVolumeNameLen  = 64
)

// Sentinel errors for macOS APFS volume detection, validation and File Provider
// checks. They are for errors.Is and are never reassigned.
var (
	// ErrSystemVolumeRefused reports an attempt to target the macOS system or
	// Data volume, which is never accepted for volume-level indexing changes.
	ErrSystemVolumeRefused = errors.New("system volume is never accepted for indexing suppression")
	// ErrInvalidVolumeTarget reports a mount point or volume name that is not
	// a valid dedicated APFS volume under /Volumes in the system container.
	ErrInvalidVolumeTarget = errors.New("invalid dedicated APFS development volume target")
	// ErrVolumeNotFound reports that no mounted APFS volume matches the
	// requested target in the system container.
	ErrVolumeNotFound = errors.New("APFS development volume not found")
	// ErrFileProviderPresent reports that a candidate volume holds File
	// Provider cloud storage data and is refused for volume-level settings.
	ErrFileProviderPresent = errors.New("volume holds File Provider cloud storage data")
	// ErrFileProviderScanIncomplete reports that File Provider detection could
	// not complete (for example an unreadable directory, scan cap, or
	// unrecognised fileproviderctl output) and refused fail-closed.
	ErrFileProviderScanIncomplete = errors.New("file provider inspection incomplete")
	// ErrVolumeIdentityMismatch reports that the mounted APFS volume at a path
	// no longer matches the recorded APFS container or VolumeUUID.
	ErrVolumeIdentityMismatch = errors.New("mounted APFS volume identity does not match recorded volume UUID")
	// ErrSpotlightProbeInconclusive reports that the Spotlight exclusion probe
	// could not confirm Spotlight indexing readiness via its control probe.
	ErrSpotlightProbeInconclusive = errors.New("spotlight exclusion probe could not confirm Spotlight indexing readiness")
)

var (
	validContainerRef  = regexp.MustCompile(`^disk[0-9]+$`)
	validAPFSDeviceRef = regexp.MustCompile(`^(disk[0-9]+)(?:s[0-9]+)+$`)
	validVolumeNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,63}$`)
)

// APFSVolume describes one APFS volume parsed from `diskutil apfs list -plist`.
type APFSVolume struct {
	Device     string   `json:"device"`
	Container  string   `json:"container"`
	UUID       string   `json:"uuid,omitempty"`
	Name       string   `json:"name"`
	MountPoint string   `json:"mount_point"`
	Roles      []string `json:"roles,omitempty"`
	FileVault  bool     `json:"file_vault"`
	DevMarkers []string `json:"dev_markers,omitempty"`
}

// DevVolumeDiscovery is the result of inspecting the macOS system APFS
// container for dedicated development volumes.
type DevVolumeDiscovery struct {
	SystemContainer     string       `json:"system_container"`
	AllContainerVolumes []APFSVolume `json:"all_container_volumes"`
	Candidates          []APFSVolume `json:"candidates"`
}

// APFSOptions configures APFS detection and creation. Zero values use the real
// system diskutil binary and root filesystem.
type APFSOptions struct {
	Runner      platform.CommandRunner
	DiskutilBin string
	// Root prefixes filesystem scans in tests; empty means the real root.
	Root string
}

func (o APFSOptions) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if o.Runner != nil {
		return o.Runner
	}
	return platform.OSCommandRunner{}
}

func (o APFSOptions) diskutil() string {
	if o.DiskutilBin != "" {
		return o.DiskutilBin
	}
	return defaultDiskutilBin
}

func (o APFSOptions) hostPath(abs string) string {
	if o.Root == "" {
		return abs
	}
	return filepath.Join(o.Root, abs)
}

func isSystemRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system", roleDataLower, "preboot", "recovery", "vm", "update", "xart", "hardware", "backup", "baseband data", "installer":
		return true
	default:
		return false
	}
}

func isSystemMountPoint(mount string) bool {
	if mount == "" {
		return false
	}
	clean := filepath.Clean(mount)
	return clean == "/" || clean == "/System" || strings.HasPrefix(clean, systemVolumesPref)
}

// IsSystemVolume reports whether v is a system/Data/internal macOS APFS volume.
func (v APFSVolume) IsSystemVolume() bool {
	if isSystemMountPoint(v.MountPoint) {
		return true
	}
	for _, r := range v.Roles {
		if isSystemRole(r) {
			return true
		}
	}
	return false
}

// ValidateMountPointPath verifies that mountPoint is a clean single-level path
// strictly under /Volumes/<Name> and never a system path.
func ValidateMountPointPath(mountPoint string) error {
	if strings.TrimSpace(mountPoint) == "" {
		return fmt.Errorf("%w: empty mount point", ErrInvalidVolumeTarget)
	}
	if strings.ContainsRune(mountPoint, 0) {
		return fmt.Errorf("%w: mount point contains NUL byte", ErrInvalidVolumeTarget)
	}
	clean := filepath.Clean(mountPoint)
	if clean != mountPoint {
		return fmt.Errorf("%w: mount point %q is not canonical (clean: %q)", ErrInvalidVolumeTarget, mountPoint, clean)
	}
	if isSystemMountPoint(clean) {
		return fmt.Errorf("%w: %q", ErrSystemVolumeRefused, clean)
	}
	if !strings.HasPrefix(clean, volumesPrefix) {
		return fmt.Errorf("%w: %q must be mounted directly under /Volumes/", ErrInvalidVolumeTarget, clean)
	}
	rest := strings.TrimPrefix(clean, volumesPrefix)
	if rest == "" || strings.Contains(rest, "/") || rest == "." || rest == ".." {
		return fmt.Errorf("%w: %q must be a single volume directly under /Volumes/", ErrInvalidVolumeTarget, clean)
	}
	if strings.HasPrefix(rest, "-") {
		return fmt.Errorf("%w: volume name %q must not start with '-'", ErrInvalidVolumeTarget, rest)
	}
	return nil
}

// ValidateNewVolumeName validates a volume name before creating a new APFS
// volume in the system container.
func ValidateNewVolumeName(name string) error {
	if len(name) == 0 || len(name) > maxVolumeNameLen {
		return fmt.Errorf("%w: volume name %q must be 1..%d characters", ErrInvalidVolumeTarget, name, maxVolumeNameLen)
	}
	if strings.TrimSpace(name) != name || !validVolumeNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("%w: volume name %q contains disallowed characters", ErrInvalidVolumeTarget, name)
	}
	if isSystemRole(name) || strings.EqualFold(name, "macintosh hd") || strings.EqualFold(name, "macintosh hd - data") {
		return fmt.Errorf("%w: volume name %q is reserved for system volumes", ErrSystemVolumeRefused, name)
	}
	return nil
}

type diskutilVolumeInfo struct {
	DeviceIdentifier string
	ContainerRef     string
	UUID             string
	VolumeName       string
	MountPoint       string
	FilesystemType   string
}

func containerRefFromDevice(dev string) string {
	m := validAPFSDeviceRef.FindStringSubmatch(dev)
	if len(m) != 2 {
		return ""
	}
	return m[1]
}

func extractUUIDFromDict(d map[string]any) (string, error) {
	apfsUUID := strings.TrimSpace(stringField(d, "APFSVolumeUUID"))
	volUUID := strings.TrimSpace(stringField(d, "VolumeUUID"))
	if apfsUUID != "" && volUUID != "" && !strings.EqualFold(apfsUUID, volUUID) {
		return "", fmt.Errorf("%w: conflicting APFSVolumeUUID %q and VolumeUUID %q", ErrVolumeIdentityMismatch, apfsUUID, volUUID)
	}
	if apfsUUID != "" {
		return apfsUUID, nil
	}
	return volUUID, nil
}

func queryDiskutilInfo(ctx context.Context, target string, opts APFSOptions) (diskutilVolumeInfo, error) {
	if err := ctx.Err(); err != nil {
		return diskutilVolumeInfo{}, fmt.Errorf("diskutil info %s: %w", target, err)
	}
	res, err := opts.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{opts.diskutil(), diskutilSubInfo, diskutilPlistFlag, target},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return diskutilVolumeInfo{}, fmt.Errorf("diskutil info %s: %w", target, err)
	}
	if res.ExitCode != 0 {
		return diskutilVolumeInfo{}, fmt.Errorf("%w: diskutil info %s exited %d: %s",
			platform.ErrProviderCommandFailed, target, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	dict, err := parsePlistXML([]byte(res.Stdout))
	if err != nil {
		return diskutilVolumeInfo{}, fmt.Errorf("parse diskutil info %s: %w", target, err)
	}
	uuid, err := extractUUIDFromDict(dict)
	if err != nil {
		return diskutilVolumeInfo{}, fmt.Errorf("diskutil info %s: %w", target, err)
	}
	dev := strings.TrimSpace(stringField(dict, "DeviceIdentifier"))
	container := strings.TrimSpace(stringField(dict, "APFSContainerReference"))
	if container == "" {
		if parent := strings.TrimSpace(stringField(dict, "ParentWholeDisk")); validContainerRef.MatchString(parent) {
			container = parent
		}
	}
	if container == "" {
		container = containerRefFromDevice(dev)
	}
	return diskutilVolumeInfo{
		DeviceIdentifier: dev,
		ContainerRef:     container,
		UUID:             uuid,
		VolumeName:       strings.TrimSpace(stringField(dict, "VolumeName")),
		MountPoint:       strings.TrimSpace(stringField(dict, "MountPoint")),
		FilesystemType:   strings.TrimSpace(stringField(dict, "FilesystemType")),
	}, nil
}

func hydrateContainerVolumes(ctx context.Context, cont *apfsContainer, opts APFSOptions) error {
	for i := range cont.Volumes {
		v := &cont.Volumes[i]
		if v.Device == "" || (v.MountPoint != "" && v.UUID != "") {
			continue
		}
		info, err := queryDiskutilInfo(ctx, v.Device, opts)
		if err != nil {
			return fmt.Errorf("hydrate APFS volume %s in %s: %w", v.Device, cont.Ref, err)
		}
		if info.ContainerRef != "" && info.ContainerRef != cont.Ref {
			return fmt.Errorf("%w: diskutil info for %s reported container %q, expected %q",
				ErrVolumeIdentityMismatch, v.Device, info.ContainerRef, cont.Ref)
		}
		if v.UUID != "" && info.UUID != "" && !strings.EqualFold(v.UUID, info.UUID) {
			return fmt.Errorf("%w: diskutil info for %s reported UUID %q, list reported %q",
				ErrVolumeIdentityMismatch, v.Device, info.UUID, v.UUID)
		}
		if v.UUID == "" {
			v.UUID = info.UUID
		}
		if v.MountPoint != "" && info.MountPoint != "" && v.MountPoint != info.MountPoint {
			return fmt.Errorf("%w: diskutil info for %s reported mount %q, list reported %q",
				ErrVolumeIdentityMismatch, v.Device, info.MountPoint, v.MountPoint)
		}
		if v.MountPoint == "" {
			v.MountPoint = info.MountPoint
		}
		if v.Name == "" {
			v.Name = info.VolumeName
		}
	}
	return nil
}

func listSystemContainer(ctx context.Context, opts APFSOptions) (*apfsContainer, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("detect APFS volumes: %w", err)
	}
	res, err := opts.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{opts.diskutil(), diskutilSubAPFS, diskutilSubList, diskutilPlistFlag},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return nil, fmt.Errorf("diskutil apfs list: %w", err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%w: diskutil apfs list exited %d: %s",
			platform.ErrProviderCommandFailed, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	containers, err := parseAPFSContainers([]byte(res.Stdout))
	if err != nil {
		return nil, fmt.Errorf("parse diskutil apfs list: %w", err)
	}

	// Resolve the active boot container authoritatively from `diskutil info -plist /`
	// and cross-check `/System/Volumes/Data` so an external macOS installation
	// listed first never wins.
	rootInfo, err := queryDiskutilInfo(ctx, "/", opts)
	if err != nil {
		return nil, fmt.Errorf("resolve active boot container from /: %w", err)
	}
	if rootInfo.MountPoint != "" && rootInfo.MountPoint != "/" {
		return nil, fmt.Errorf("%w: diskutil info / reported mount %q", ErrVolumeIdentityMismatch, rootInfo.MountPoint)
	}
	if !validContainerRef.MatchString(rootInfo.ContainerRef) {
		return nil, fmt.Errorf("%w: could not determine active APFS container from / (device %q)",
			ErrVolumeNotFound, rootInfo.DeviceIdentifier)
	}
	bootRef := rootInfo.ContainerRef

	dataInfo, dataErr := queryDiskutilInfo(ctx, dataVolumeMount, opts)
	if dataErr == nil {
		if dataInfo.MountPoint != "" && dataInfo.MountPoint != dataVolumeMount {
			return nil, fmt.Errorf("%w: diskutil info %s reported mount %q",
				ErrVolumeIdentityMismatch, dataVolumeMount, dataInfo.MountPoint)
		}
		if dataInfo.ContainerRef != "" && dataInfo.ContainerRef != bootRef {
			return nil, fmt.Errorf("%w: active boot root is in %q while %s is in %q",
				ErrVolumeIdentityMismatch, bootRef, dataVolumeMount, dataInfo.ContainerRef)
		}
	}

	var matched *apfsContainer
	for i := range containers {
		c := &containers[i]
		// Reject ambiguity if a non-boot container claims the live root or Data mount.
		if c.Ref != bootRef {
			for _, v := range c.Volumes {
				if v.MountPoint == "/" || v.MountPoint == dataVolumeMount {
					return nil, fmt.Errorf("%w: container %q claims %q while boot root is in %q",
						ErrVolumeIdentityMismatch, c.Ref, v.MountPoint, bootRef)
				}
			}
			continue
		}
		if matched != nil {
			return nil, fmt.Errorf("%w: duplicate APFS container entry for %q", ErrVolumeIdentityMismatch, bootRef)
		}
		matched = c
	}
	if matched == nil {
		return nil, fmt.Errorf("%w: active boot container %q not found in diskutil apfs list", ErrVolumeNotFound, bootRef)
	}
	if err := hydrateContainerVolumes(ctx, matched, opts); err != nil {
		return nil, err
	}
	return matched, nil
}

// DetectDevVolumes queries `diskutil apfs list -plist` and per-device
// `diskutil info -plist`, resolves the active boot APFS container, and inspects
// non-system mounted volumes under /Volumes for development markers (.git,
// .worktrees, node_modules).
func DetectDevVolumes(ctx context.Context, opts APFSOptions) (DevVolumeDiscovery, error) {
	sysContainer, err := listSystemContainer(ctx, opts)
	if err != nil {
		return DevVolumeDiscovery{}, err
	}
	disc := DevVolumeDiscovery{
		SystemContainer:     sysContainer.Ref,
		AllContainerVolumes: make([]APFSVolume, 0, len(sysContainer.Volumes)),
	}
	for _, v := range sysContainer.Volumes {
		if !v.IsSystemVolume() && v.MountPoint != "" &&
			ValidateMountPointPath(v.MountPoint) == nil &&
			!isMountSymlink(opts.hostPath(v.MountPoint)) {
			if markers, scanErr := scanDevMarkers(opts.hostPath(v.MountPoint)); scanErr == nil && len(markers) > 0 {
				v.DevMarkers = markers
				disc.Candidates = append(disc.Candidates, v)
			}
		}
		disc.AllContainerVolumes = append(disc.AllContainerVolumes, v)
	}
	slices.SortFunc(disc.Candidates, func(a, b APFSVolume) int {
		return strings.Compare(a.MountPoint, b.MountPoint)
	})
	return disc, nil
}

// VerifyVolumeIdentity queries `diskutil apfs list -plist` and per-device
// `diskutil info -plist` and confirms that mountPoint is a live, non-symlink,
// non-system APFS volume in the active boot container whose container and
// VolumeUUID match expectedContainer and expectedUUID when supplied.
func VerifyVolumeIdentity(ctx context.Context, mountPoint, expectedContainer, expectedUUID string, opts APFSOptions) (APFSVolume, error) {
	sysContainer, err := listSystemContainer(ctx, opts)
	if err != nil {
		return APFSVolume{}, err
	}
	disc := DevVolumeDiscovery{
		SystemContainer:     sysContainer.Ref,
		AllContainerVolumes: sysContainer.Volumes,
	}
	vol, err := ValidateVolumeTarget(mountPoint, disc, opts.Root)
	if err != nil {
		return APFSVolume{}, err
	}
	if vol.Device != "" {
		info, err := queryDiskutilInfo(ctx, vol.Device, opts)
		if err != nil {
			return APFSVolume{}, fmt.Errorf("verify APFS volume info for %s (%s): %w", mountPoint, vol.Device, err)
		}
		if info.ContainerRef != "" && info.ContainerRef != vol.Container {
			return APFSVolume{}, fmt.Errorf("%w: diskutil info for %s reported container %q, expected %q",
				ErrVolumeIdentityMismatch, vol.Device, info.ContainerRef, vol.Container)
		}
		if info.UUID != "" && !strings.EqualFold(info.UUID, vol.UUID) {
			return APFSVolume{}, fmt.Errorf("%w: diskutil info for %s reported UUID %q, expected %q",
				ErrVolumeIdentityMismatch, vol.Device, info.UUID, vol.UUID)
		}
		if info.MountPoint != mountPoint {
			return APFSVolume{}, fmt.Errorf("%w: diskutil info for %s reported mount %q, expected %q",
				ErrVolumeIdentityMismatch, vol.Device, info.MountPoint, mountPoint)
		}
	}
	if expectedContainer != "" && vol.Container != expectedContainer {
		return APFSVolume{}, fmt.Errorf("%w: %q is in container %q, expected %q",
			ErrVolumeIdentityMismatch, mountPoint, vol.Container, expectedContainer)
	}
	if expectedUUID != "" && !strings.EqualFold(vol.UUID, expectedUUID) {
		return APFSVolume{}, fmt.Errorf("%w: %q has volume UUID %q, expected %q",
			ErrVolumeIdentityMismatch, mountPoint, vol.UUID, expectedUUID)
	}
	return vol, nil
}

// ValidateAdoptionTarget verifies that mountPoint is a dedicated non-system
// APFS volume in the active boot container AND carries development adoption
// evidence (.git, .worktrees, or node_modules) so unrelated personal volumes
// cannot be adopted accidentally.
func ValidateAdoptionTarget(mountPoint string, discovery DevVolumeDiscovery, root string) (APFSVolume, error) {
	vol, err := ValidateVolumeTarget(mountPoint, discovery, root)
	if err != nil {
		return APFSVolume{}, err
	}
	if len(vol.DevMarkers) == 0 {
		hostPath := mountPoint
		if root != "" {
			hostPath = filepath.Join(root, mountPoint)
		}
		markers, scanErr := scanDevMarkers(hostPath)
		if scanErr != nil {
			return APFSVolume{}, fmt.Errorf("scan development markers on %q: %w", mountPoint, scanErr)
		}
		vol.DevMarkers = markers
	}
	if len(vol.DevMarkers) == 0 {
		return APFSVolume{}, fmt.Errorf("%w: %q has no development markers (.git, .worktrees, node_modules) to qualify for adoption",
			ErrInvalidVolumeTarget, mountPoint)
	}
	return vol, nil
}

// ValidateVolumeTarget verifies that mountPoint is a dedicated non-system APFS
// volume in discovery.SystemContainer with a non-empty VolumeUUID and not a
// symlink.
func ValidateVolumeTarget(mountPoint string, discovery DevVolumeDiscovery, root string) (APFSVolume, error) {
	if err := ValidateMountPointPath(mountPoint); err != nil {
		return APFSVolume{}, err
	}
	hostPath := mountPoint
	if root != "" {
		hostPath = filepath.Join(root, mountPoint)
	}
	if isMountSymlink(hostPath) {
		return APFSVolume{}, fmt.Errorf("%w: %q is a symbolic link", ErrSystemVolumeRefused, mountPoint)
	}
	for _, v := range discovery.AllContainerVolumes {
		if v.MountPoint != mountPoint {
			continue
		}
		if v.IsSystemVolume() {
			return APFSVolume{}, fmt.Errorf("%w: %q has system role", ErrSystemVolumeRefused, mountPoint)
		}
		if v.Container != discovery.SystemContainer {
			return APFSVolume{}, fmt.Errorf("%w: %q is in container %q, want system container %q",
				ErrInvalidVolumeTarget, mountPoint, v.Container, discovery.SystemContainer)
		}
		if strings.TrimSpace(v.UUID) == "" {
			return APFSVolume{}, fmt.Errorf("%w: %q has no VolumeUUID in diskutil apfs list output",
				ErrInvalidVolumeTarget, mountPoint)
		}
		return v, nil
	}
	return APFSVolume{}, fmt.Errorf("%w: %q is not a mounted APFS volume in container %q",
		ErrVolumeNotFound, mountPoint, discovery.SystemContainer)
}

// ListSystemContainerVolumeUUIDs returns the set of APFS VolumeUUIDs currently
// present in the system container and refuses if targetMountPoint is already
// occupied by a pre-existing volume or mount path.
func ListSystemContainerVolumeUUIDs(ctx context.Context, expectedContainer, targetMountPoint string, opts APFSOptions) (map[string]bool, error) {
	if err := ValidateMountPointPath(targetMountPoint); err != nil {
		return nil, err
	}
	sysContainer, err := listSystemContainer(ctx, opts)
	if err != nil {
		return nil, err
	}
	if expectedContainer != "" && sysContainer.Ref != expectedContainer {
		return nil, fmt.Errorf("%w: system container is %q, expected %q",
			ErrVolumeIdentityMismatch, sysContainer.Ref, expectedContainer)
	}
	uuids := make(map[string]bool, len(sysContainer.Volumes))
	for _, v := range sysContainer.Volumes {
		if v.MountPoint == targetMountPoint {
			return nil, fmt.Errorf("%w: mount point %q is already occupied by existing APFS volume %s (%s)",
				ErrInvalidVolumeTarget, targetMountPoint, v.Device, v.UUID)
		}
		if v.UUID != "" {
			uuids[v.UUID] = true
		}
	}
	if _, statErr := os.Lstat(opts.hostPath(targetMountPoint)); statErr == nil {
		return nil, fmt.Errorf("%w: mount path %q already exists on disk before volume creation",
			ErrInvalidVolumeTarget, targetMountPoint)
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("stat target mount point %q: %w", targetMountPoint, statErr)
	}
	return uuids, nil
}

// ValidateCreatedVolume queries `diskutil apfs list -plist` after
// `diskutil apfs addVolume`, identifies the newly created volume whose UUID
// was absent from beforeUUIDs, and confirms it is mounted at targetMountPoint
// in expectedContainer.
func ValidateCreatedVolume(
	ctx context.Context,
	expectedContainer, targetMountPoint string,
	beforeUUIDs map[string]bool,
	opts APFSOptions,
) (APFSVolume, error) {
	sysContainer, err := listSystemContainer(ctx, opts)
	if err != nil {
		return APFSVolume{}, err
	}
	if expectedContainer != "" && sysContainer.Ref != expectedContainer {
		return APFSVolume{}, fmt.Errorf("%w: system container is %q, expected %q",
			ErrVolumeIdentityMismatch, sysContainer.Ref, expectedContainer)
	}
	var created []APFSVolume
	for _, v := range sysContainer.Volumes {
		if v.IsSystemVolume() || v.UUID == "" || beforeUUIDs[v.UUID] {
			continue
		}
		created = append(created, v)
	}
	if len(created) == 0 {
		return APFSVolume{}, fmt.Errorf("%w: no newly created APFS volume UUID appeared in container %q",
			ErrVolumeIdentityMismatch, sysContainer.Ref)
	}
	if len(created) > 1 {
		return APFSVolume{}, fmt.Errorf("%w: multiple new APFS volumes appeared concurrently in container %q",
			ErrVolumeIdentityMismatch, sysContainer.Ref)
	}
	vol := created[0]
	if vol.MountPoint != targetMountPoint {
		return APFSVolume{}, fmt.Errorf("%w: created volume mounted at %q, expected %q",
			ErrVolumeIdentityMismatch, vol.MountPoint, targetMountPoint)
	}
	return VerifyVolumeIdentity(ctx, targetMountPoint, sysContainer.Ref, vol.UUID, opts)
}

// CreateDevVolume creates a dedicated APFS volume in container and verifies it
// is mounted under /Volumes/<name> with a brand-new VolumeUUID.
func CreateDevVolume(ctx context.Context, container, name string, opts APFSOptions) (APFSVolume, error) {
	if err := ctx.Err(); err != nil {
		return APFSVolume{}, fmt.Errorf("create APFS volume: %w", err)
	}
	if !validContainerRef.MatchString(container) {
		return APFSVolume{}, fmt.Errorf("%w: invalid APFS container %q", ErrInvalidVolumeTarget, container)
	}
	if err := ValidateNewVolumeName(name); err != nil {
		return APFSVolume{}, err
	}
	targetMount := volumesPrefix + name
	beforeUUIDs, err := ListSystemContainerVolumeUUIDs(ctx, container, targetMount, opts)
	if err != nil {
		return APFSVolume{}, err
	}
	res, err := opts.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{opts.diskutil(), diskutilSubAPFS, "addVolume", container, "APFS", name},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return APFSVolume{}, fmt.Errorf("diskutil apfs addVolume: %w", err)
	}
	if res.ExitCode != 0 {
		return APFSVolume{}, fmt.Errorf("%w: diskutil apfs addVolume %s APFS %s exited %d: %s",
			platform.ErrProviderCommandFailed, container, name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return ValidateCreatedVolume(ctx, container, targetMount, beforeUUIDs, opts)
}

type apfsContainer struct {
	Ref     string
	Volumes []APFSVolume
}

func parseAPFSContainers(plistBytes []byte) ([]apfsContainer, error) {
	root, err := parsePlistXML(plistBytes)
	if err != nil {
		return nil, err
	}
	rawContainers, ok := root["Containers"].([]any)
	if !ok {
		return nil, fmt.Errorf("%w: missing Containers array", ErrInvalidPlist)
	}
	out := make([]apfsContainer, 0, len(rawContainers))
	for _, item := range rawContainers {
		cDict, ok := item.(map[string]any)
		if !ok {
			continue
		}
		ref, _ := cDict["ContainerReference"].(string)
		if ref == "" {
			continue
		}
		cont := apfsContainer{Ref: ref}
		if rawVols, ok := cDict["Volumes"].([]any); ok {
			for _, vItem := range rawVols {
				vDict, ok := vItem.(map[string]any)
				if !ok {
					continue
				}
				uuid, err := extractUUIDFromDict(vDict)
				if err != nil {
					return nil, err
				}
				vol := APFSVolume{
					Device:     strings.TrimSpace(stringField(vDict, "DeviceIdentifier")),
					Container:  ref,
					UUID:       uuid,
					Name:       strings.TrimSpace(stringField(vDict, "Name")),
					MountPoint: strings.TrimSpace(stringField(vDict, "MountPoint")),
					FileVault:  boolField(vDict, "FileVault"),
				}
				if rawRoles, ok := vDict["Roles"].([]any); ok {
					for _, r := range rawRoles {
						if rs, ok := r.(string); ok && rs != "" {
							vol.Roles = append(vol.Roles, rs)
						}
					}
				}
				cont.Volumes = append(cont.Volumes, vol)
			}
		}
		out = append(out, cont)
	}
	return out, nil
}

func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func boolField(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func isMountSymlink(hostPath string) bool {
	info, err := os.Lstat(hostPath)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSymlink != 0
}

// scanDevMarkers looks for repositories (.git), worktrees (.worktrees) or
// node_modules under rootDir up to maxDevScanDepth without following symlinks.
func scanDevMarkers(rootDir string) ([]string, error) {
	info, err := os.Lstat(rootDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", rootDir, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil
	}
	var markers []string
	seen := map[string]bool{}
	visited := 0

	var walk func(dir, rel string, depth int)
	walk = func(dir, rel string, depth int) {
		if depth > maxDevScanDepth || visited >= maxDevScanEntries {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, en := range entries {
			if visited >= maxDevScanEntries {
				return
			}
			visited++
			name := en.Name()
			if en.Type()&os.ModeSymlink != 0 {
				continue
			}
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			switch name {
			case ".git", ".worktrees", "node_modules":
				if !seen[childRel] {
					seen[childRel] = true
					markers = append(markers, childRel)
				}
				continue
			}
			if en.IsDir() && depth < maxDevScanDepth && !strings.HasPrefix(name, ".") {
				walk(filepath.Join(dir, name), childRel, depth+1)
			}
		}
	}
	walk(rootDir, "", 0)
	slices.Sort(markers)
	return markers, nil
}
