package darwin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	defaultFileProviderCtlBin = "/usr/bin/fileproviderctl"
	fileProviderDumpArg       = "dump"
	defaultMaxFPScanDepth     = 32
	defaultMaxFPScanEntries   = 200000
)

// CloudSyncSource names how a File Provider cloud sync root was detected.
type CloudSyncSource string

// Detection sources for File Provider cloud sync roots (EPC-033 AC-5).
const (
	CloudSyncFilesystem      CloudSyncSource = "filesystem"
	CloudSyncFileProviderCtl CloudSyncSource = "fileproviderctl"
)

// CloudSyncRoot describes one File Provider or cloud sync root found on a
// candidate volume.
type CloudSyncRoot struct {
	Source CloudSyncSource `json:"source"`
	Domain string          `json:"domain,omitempty"`
	Path   string          `json:"path"`
}

// String formats r concisely for preview and refusal output.
func (r CloudSyncRoot) String() string {
	if r.Domain != "" {
		return fmt.Sprintf("%s (%s, via %s)", r.Path, r.Domain, r.Source)
	}
	return fmt.Sprintf("%s (via %s)", r.Path, r.Source)
}

// FileProviderCheckResult holds every cloud sync root found on Volume.
type FileProviderCheckResult struct {
	Volume         string          `json:"volume"`
	CloudSyncRoots []CloudSyncRoot `json:"cloud_sync_roots"`
}

// HasFileProvider reports whether any File Provider data was found on Volume.
func (r FileProviderCheckResult) HasFileProvider() bool {
	return len(r.CloudSyncRoots) > 0
}

// FileProviderOptions configures File Provider checks.
type FileProviderOptions struct {
	Runner             platform.CommandRunner
	FileProviderCtlBin string
	// Root prefixes filesystem scans in tests; empty means the real root.
	Root string
	// VolumeUUID is the optional APFS volume UUID of the target volume, used to
	// match Volume UUID entries in fileproviderctl dump output.
	VolumeUUID string
	// MaxDepth limits directory recursion depth during the filesystem scan.
	// Zero uses defaultMaxFPScanDepth. Hitting the limit fails closed with
	// ErrFileProviderScanIncomplete.
	MaxDepth int
	// MaxEntries limits total entries visited during the filesystem scan.
	// Zero uses defaultMaxFPScanEntries. Hitting the limit fails closed with
	// ErrFileProviderScanIncomplete.
	MaxEntries int
	// statPath overrides unix.Stat in tests to simulate distinct devices without
	// requiring real mount points. Nil uses statFileIdentity (unix.Stat).
	statPath func(path string) (platform.FileID, error)
}

func statFileIdentity(path string) (platform.FileID, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return platform.FileID{}, fmt.Errorf("stat %q: %w", path, err)
	}
	return platform.FileIDFromStat(st), nil
}

func (o FileProviderOptions) stat(path string) (platform.FileID, error) {
	if o.statPath != nil {
		return o.statPath(path)
	}
	return statFileIdentity(path)
}

func (o FileProviderOptions) maxDepth() int {
	if o.MaxDepth > 0 {
		return o.MaxDepth
	}
	return defaultMaxFPScanDepth
}

func (o FileProviderOptions) maxEntries() int {
	if o.MaxEntries > 0 {
		return o.MaxEntries
	}
	return defaultMaxFPScanEntries
}

func (o FileProviderOptions) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if o.Runner != nil {
		return o.Runner
	}
	return platform.OSCommandRunner{}
}

func (o FileProviderOptions) bin() string {
	if o.FileProviderCtlBin != "" {
		return o.FileProviderCtlBin
	}
	return defaultFileProviderCtlBin
}

func (o FileProviderOptions) hostPath(abs string) string {
	if o.Root == "" {
		return abs
	}
	return filepath.Join(o.Root, abs)
}

// CheckFileProvider inspects mountPoint for File Provider data (EPC-033 AC-5):
// both `.CloudStorage` / `Library/CloudStorage` directories on the volume and
// File Provider domains reported by `fileproviderctl dump`. Every cloud sync
// root discovered by either check is retained even when one check is incomplete.
func CheckFileProvider(ctx context.Context, mountPoint string, opts FileProviderOptions) (FileProviderCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return FileProviderCheckResult{}, fmt.Errorf("check file provider: %w", err)
	}
	if err := ValidateMountPointPath(mountPoint); err != nil {
		return FileProviderCheckResult{}, err
	}

	fsRoots, fsErr := scanCloudStorageDirs(mountPoint, opts.hostPath(mountPoint), opts.maxDepth(), opts.maxEntries())
	fpRoots, fpErr := queryFileProviderCtl(ctx, mountPoint, opts)

	roots := dedupCloudSyncRoots(append(fsRoots, fpRoots...))
	combinedErr := errors.Join(fsErr, fpErr)
	return FileProviderCheckResult{
		Volume:         mountPoint,
		CloudSyncRoots: roots,
	}, combinedErr
}

func isLibraryRel(rel string) bool {
	if rel == "" {
		return false
	}
	if strings.EqualFold(rel, "Library") {
		return true
	}
	idx := strings.LastIndexByte(rel, '/')
	if idx < 0 {
		return false
	}
	return strings.EqualFold(rel[idx+1:], "Library")
}

func scanCloudStorageDirs(mountPoint, hostRoot string, maxDepth, maxEntries int) ([]CloudSyncRoot, error) {
	info, err := os.Lstat(hostRoot)
	if err != nil {
		return nil, fmt.Errorf("%w: stat %s: %w", ErrFileProviderScanIncomplete, mountPoint, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is not a real directory", ErrFileProviderScanIncomplete, mountPoint)
	}

	var roots []CloudSyncRoot
	visited := 0
	var walk func(dir, rel string, depth int) error
	walk = func(dir, rel string, depth int) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			target := mountPoint
			if rel != "" {
				target = mountPoint + "/" + rel
			}
			return fmt.Errorf("%w: read %s: %w", ErrFileProviderScanIncomplete, target, err)
		}
		for _, en := range entries {
			if visited >= maxEntries {
				return fmt.Errorf("%w: scan entry limit (%d) exceeded on %s", ErrFileProviderScanIncomplete, maxEntries, mountPoint)
			}
			visited++
			if en.Type()&os.ModeSymlink != 0 {
				continue
			}
			name := en.Name()
			childRel := name
			if rel != "" {
				childRel = rel + "/" + name
			}
			absPath := mountPoint + "/" + childRel
			if strings.EqualFold(name, ".CloudStorage") {
				roots = append(roots, CloudSyncRoot{Source: CloudSyncFilesystem, Path: absPath})
				continue
			}
			if strings.EqualFold(name, "CloudStorage") && isLibraryRel(rel) {
				roots = append(roots, CloudSyncRoot{Source: CloudSyncFilesystem, Path: absPath})
				subEntries, subErr := os.ReadDir(filepath.Join(dir, name))
				if subErr != nil {
					return fmt.Errorf("%w: read %s: %w", ErrFileProviderScanIncomplete, absPath, subErr)
				}
				for _, sub := range subEntries {
					if visited >= maxEntries {
						return fmt.Errorf("%w: scan entry limit (%d) exceeded on %s", ErrFileProviderScanIncomplete, maxEntries, mountPoint)
					}
					visited++
					if sub.Type()&os.ModeSymlink != 0 || strings.HasPrefix(sub.Name(), ".") {
						continue
					}
					roots = append(roots, CloudSyncRoot{
						Source: CloudSyncFilesystem,
						Domain: sub.Name(),
						Path:   absPath + "/" + sub.Name(),
					})
				}
				continue
			}
			if en.IsDir() {
				if depth >= maxDepth {
					return fmt.Errorf("%w: scan depth limit (%d) exceeded at %s", ErrFileProviderScanIncomplete, maxDepth, absPath)
				}
				if err := walk(filepath.Join(dir, name), childRel, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(hostRoot, "", 0); err != nil {
		return roots, err
	}
	return roots, nil
}

func queryFileProviderCtl(ctx context.Context, mountPoint string, opts FileProviderOptions) ([]CloudSyncRoot, error) {
	res, err := opts.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{opts.bin(), fileProviderDumpArg},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: fileproviderctl dump: %w", ErrFileProviderScanIncomplete, err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%w: %w: fileproviderctl dump exited %d: %s",
			ErrFileProviderScanIncomplete, platform.ErrProviderCommandFailed, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	lowerOut := strings.ToLower(res.Stdout)
	//nolint:misspell // matches macOS US English CLI stderr/stdout text
	if strings.Contains(lowerOut, "usage:") || strings.Contains(lowerOut, "unknown command") || strings.Contains(lowerOut, "unrecognized command") {
		return nil, fmt.Errorf("%w: fileproviderctl dump returned unsupported-command output", ErrFileProviderScanIncomplete)
	}
	return parseFileProviderCtlOutput(res.Stdout, mountPoint, opts)
}

// parseFileProviderCtlOutput extracts File Provider domains and root paths
// located on mountPoint from `fileproviderctl dump` output. It resolves roots
// by filesystem identity and fails closed with ErrFileProviderScanIncomplete on
// unrecognised lines, domain-only entries lacking a root path, or ambiguous
// path casing.
func parseFileProviderCtlOutput(out, mountPoint string, opts FileProviderOptions) ([]CloudSyncRoot, error) {
	trimmedAll := strings.TrimSpace(out)
	if trimmedAll == "" {
		return nil, nil
	}
	var roots []CloudSyncRoot
	var currentDomain string
	currentHasPath := false
	sawDomain := false
	sawPath := false
	sawEmptyNotice := false

	for _, rawLine := range strings.Split(out, "\n") {
		line := stripTreePrefix(rawLine)
		if line == "" || isDumpBannerLine(line) {
			continue
		}
		if isEmptyFileProviderNotice(line) {
			sawEmptyNotice = true
			continue
		}

		// Handle Volume UUID mapping lines in dump output when opts.VolumeUUID is known.
		if key, val, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(key), "volume uuid") {
			uuidTok, _ := splitFirstWhitespaceToken(val)
			if opts.VolumeUUID != "" && uuidTok != "" && strings.EqualFold(uuidTok, opts.VolumeUUID) {
				roots = append(roots, CloudSyncRoot{
					Source: CloudSyncFileProviderCtl,
					Domain: currentDomain,
					Path:   mountPoint,
				})
				currentHasPath = true
				sawPath = true
			}
			continue
		}

		if key, val, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(key), "identifier") && currentDomain != "" && !currentHasPath {
			first, _ := splitFirstWhitespaceToken(val)
			cand := strings.Trim(first, `"'()[]`)
			if cand != "" && !strings.HasPrefix(cand, "/") && !strings.HasPrefix(strings.ToLower(cand), "file://") {
				currentDomain = cand
				continue
			}
			return roots, fmt.Errorf("%w: malformed fileproviderctl identifier line %q", ErrFileProviderScanIncomplete, line)
		}

		if dom := extractDomainName(line); dom != "" {
			if currentDomain != "" && !currentHasPath {
				return roots, fmt.Errorf("%w: fileproviderctl domain %q reported no root path", ErrFileProviderScanIncomplete, currentDomain)
			}
			currentDomain = dom
			currentHasPath = false
			sawDomain = true
			for _, p := range extractDomainHeaderPaths(line) {
				currentHasPath = true
				sawPath = true
				matched, matchErr := matchRootToVolume(p, mountPoint, opts)
				if matchErr != nil {
					return roots, matchErr
				}
				if matched {
					roots = append(roots, CloudSyncRoot{
						Source: CloudSyncFileProviderCtl,
						Domain: currentDomain,
						Path:   filepath.Clean(p),
					})
				}
			}
			continue
		}

		// Refuse malformed keyed domain headers (for example a path value where
		// a domain identifier belongs).
		if key, _, ok := strings.Cut(line, ":"); ok && isDomainKeyPrefix(key) {
			return roots, fmt.Errorf("%w: malformed fileproviderctl domain header %q", ErrFileProviderScanIncomplete, line)
		}

		paths, isRootKey := extractRootPathsFromLine(line)
		if len(paths) > 0 {
			currentHasPath = true
			sawPath = true
			for _, p := range paths {
				matched, matchErr := matchRootToVolume(p, mountPoint, opts)
				if matchErr != nil {
					return roots, matchErr
				}
				if matched {
					roots = append(roots, CloudSyncRoot{
						Source: CloudSyncFileProviderCtl,
						Domain: currentDomain,
						Path:   filepath.Clean(p),
					})
				}
			}
			continue
		}
		if isRootKey {
			return roots, fmt.Errorf("%w: unparseable fileproviderctl root path line %q", ErrFileProviderScanIncomplete, line)
		}
		if currentDomain != "" && isKnownFileProviderMetadataLine(line) {
			continue
		}
		return roots, fmt.Errorf("%w: unrecognised fileproviderctl line %q", ErrFileProviderScanIncomplete, line)
	}

	if currentDomain != "" && !currentHasPath {
		return roots, fmt.Errorf("%w: fileproviderctl domain %q reported no root path", ErrFileProviderScanIncomplete, currentDomain)
	}
	if !sawEmptyNotice && !sawDomain && !sawPath {
		return roots, fmt.Errorf("%w: unrecognised non-empty fileproviderctl output", ErrFileProviderScanIncomplete)
	}
	return roots, nil
}

func stripTreePrefix(raw string) string {
	s := strings.TrimSpace(raw)
	for {
		trimmed := s
		for _, pref := range []string{"├─", "└─", "│", "* ", "- "} {
			if strings.HasPrefix(trimmed, pref) {
				trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, pref))
			}
		}
		if trimmed == s {
			return s
		}
		s = trimmed
	}
}

func isDumpBannerLine(line string) bool {
	if strings.HasPrefix(line, "===") && strings.HasSuffix(line, "===") {
		return true
	}
	if strings.HasPrefix(line, "--") && strings.HasSuffix(line, "--") {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(line))
	return lower == "active provider domains mapped to disk:"
}

// matchRootToVolume resolves whether reportedPath lies on mountPoint using
// canonical paths, symlink resolution, kernel device/inode identity, and
// fail-closed case-ambiguity checks for case-insensitive macOS APFS volumes.
func matchRootToVolume(reportedPath, mountPoint string, opts FileProviderOptions) (bool, error) {
	cleanPath := filepath.Clean(reportedPath)
	cleanMount := filepath.Clean(mountPoint)
	if cleanPath == cleanMount || strings.HasPrefix(cleanPath, cleanMount+"/") {
		return true, nil
	}

	hostMount := opts.hostPath(cleanMount)
	mountID, mountErr := opts.stat(hostMount)
	if mountErr != nil {
		return false, fmt.Errorf("%w: stat target volume %q: %w", ErrFileProviderScanIncomplete, cleanMount, mountErr)
	}
	// On real hosts (Root == "") or when tests inject device identities via
	// statPath, two paths sharing a filesystem device ID lie on the same volume.
	// In plain Root-prefixed temp-dir tests, all temp folders share the host /tmp
	// device, so only exact directory identity (Dev+Ino) or resolved path prefix
	// applies unless statPath is supplied.
	compareDevice := opts.Root == "" || opts.statPath != nil

	realMount := hostMount
	if resolved, err := filepath.EvalSymlinks(hostMount); err == nil {
		realMount = resolved
	}

	hostRep := opts.hostPath(cleanPath)
	repID, repErr := opts.stat(hostRep)
	switch {
	case repErr == nil:
		if resolved, err := filepath.EvalSymlinks(hostRep); err == nil {
			if resolved == realMount || strings.HasPrefix(resolved, realMount+"/") {
				return true, nil
			}
		}
		if compareDevice && repID.Dev == mountID.Dev {
			return true, nil
		}
		if repID == mountID {
			return true, nil
		}
	case !errors.Is(repErr, fs.ErrNotExist) && !errors.Is(repErr, unix.ENOENT):
		return false, fmt.Errorf("%w: stat file provider root %q: %w", ErrFileProviderScanIncomplete, cleanPath, repErr)
	default:
		// Path does not exist yet (e.g. unmaterialized root): walk up existing
		// ancestors before "/" and "/Volumes" to check filesystem identity.
		for anc := filepath.Dir(cleanPath); anc != "/" && anc != "." && !strings.EqualFold(anc, "/Volumes"); anc = filepath.Dir(anc) {
			hostAnc := opts.hostPath(anc)
			ancID, ancErr := opts.stat(hostAnc)
			if errors.Is(ancErr, fs.ErrNotExist) || errors.Is(ancErr, unix.ENOENT) {
				continue
			}
			if ancErr != nil {
				return false, fmt.Errorf("%w: stat ancestor %q of %q: %w", ErrFileProviderScanIncomplete, anc, cleanPath, ancErr)
			}
			if resolved, err := filepath.EvalSymlinks(hostAnc); err == nil {
				if resolved == realMount || strings.HasPrefix(resolved, realMount+"/") {
					return true, nil
				}
			}
			if compareDevice && ancID.Dev == mountID.Dev {
				return true, nil
			}
			if ancID == mountID {
				return true, nil
			}
			break
		}
	}

	// Case-insensitive volume-name check: on default macOS APFS, /Volumes/dev/Sync
	// and /Volumes/Dev refer to the same volume. Never silently discard a case
	// variant of mountPoint unless filesystem identity proves it is a distinct volume.
	if volSeg, ok := volumesFirstSegment(cleanPath); ok {
		mountBase := strings.TrimPrefix(cleanMount, volumesPrefix)
		if strings.EqualFold(volSeg, mountBase) {
			hostAlias := opts.hostPath(volumesPrefix + volSeg)
			aliasID, aliasErr := opts.stat(hostAlias)
			if aliasErr == nil {
				if resolved, err := filepath.EvalSymlinks(hostAlias); err == nil && resolved == realMount {
					return true, nil
				}
				if aliasID == mountID {
					return true, nil
				}
				if compareDevice && aliasID.Dev == mountID.Dev {
					return true, nil
				}
				// Provably a distinct existing directory/volume on a case-sensitive filesystem.
				return false, nil
			}
			return false, fmt.Errorf("%w: file provider root %q matches target volume %q case-insensitively and cannot be proven distinct",
				ErrFileProviderScanIncomplete, cleanPath, cleanMount)
		}
	}

	return false, nil
}

func volumesFirstSegment(cleanPath string) (string, bool) {
	if len(cleanPath) <= len(volumesPrefix) {
		return "", false
	}
	if !strings.EqualFold(cleanPath[:len(volumesPrefix)], volumesPrefix) {
		return "", false
	}
	rest := cleanPath[len(volumesPrefix):]
	if idx := strings.IndexByte(rest, '/'); idx >= 0 {
		rest = rest[:idx]
	}
	if rest == "" {
		return "", false
	}
	return rest, true
}

func isEmptyFileProviderNotice(line string) bool {
	lower := strings.ToLower(strings.TrimRight(strings.TrimSpace(line), "."))
	switch lower {
	case "no domains", "no domains found", "no file provider domains", "no file provider domains found", "0 domains", "none":
		return true
	default:
		return false
	}
}

func isKnownFileProviderMetadataLine(line string) bool {
	key, _, ok := strings.Cut(line, ":")
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "state", "status", "mode", "hidden", "replicated", "disconnected",
		"display name", "displayname", "uservisible", "user visible",
		wordEnabled, "version", "provider bundle", "working db path",
		"item count", "placements":
		return true
	default:
		return false
	}
}

func isFileProviderRootKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "root", "root path", "root path (url)", "rootpath", "path",
		"storage", "storage path", "storagepath", "location",
		"url", "root url", "rooturl", "mount", "mount point", "mountpoint":
		return true
	default:
		return false
	}
}

func isDomainKeyPrefix(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "domain", "identifier", "provider":
		return true
	default:
		return false
	}
}

func splitFirstWhitespaceToken(s string) (first, rest string) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", ""
	}
	idx := strings.IndexFunc(trimmed, unicode.IsSpace)
	if idx < 0 {
		return trimmed, ""
	}
	return trimmed[:idx], strings.TrimSpace(trimmed[idx:])
}

func extractDomainName(line string) string {
	if key, rest, ok := strings.Cut(line, ":"); ok && isDomainKeyPrefix(key) {
		first, _ := splitFirstWhitespaceToken(rest)
		cand := strings.Trim(first, `"'()[]`)
		// In `fileproviderctl dump`, Identifier may look like "com.example.App/FPDomain-123".
		if cand != "" && !strings.HasPrefix(cand, "/") && !strings.HasPrefix(strings.ToLower(cand), "file://") {
			if strings.EqualFold(strings.TrimSpace(key), "identifier") || !strings.Contains(cand, "/") {
				return cand
			}
		}
		return ""
	}
	if !strings.HasPrefix(line, "/") && !strings.HasPrefix(line, "file://") {
		if first, _ := splitFirstWhitespaceToken(line); first != "" {
			clean := strings.TrimRight(first, ":")
			if strings.Count(clean, ".") >= 2 && !strings.Contains(clean, "/") && !strings.ContainsAny(clean, `"'()[]{}<>`) {
				return clean
			}
		}
	}
	return ""
}

// extractDomainHeaderPaths extracts an inline root path from a domain header
// line. Keyed headers ("Domain: id Root: /path") never treat the domain value
// itself as a path and require an exact root-key token immediately after the
// domain identifier. Bundle-ID headers ("com.example.cloud.FileProvider (Name): /path")
// accept an absolute path directly after the colon.
func extractDomainHeaderPaths(line string) []string {
	key, val, ok := strings.Cut(line, ":")
	if !ok {
		return nil
	}
	if isDomainKeyPrefix(key) {
		_, afterID := splitFirstWhitespaceToken(val)
		if afterID == "" {
			return nil
		}
		subKey, subVal, hasSub := strings.Cut(afterID, ":")
		if !hasSub || !isFileProviderRootKey(subKey) {
			return nil
		}
		if p, ok := cleanFilePathToken(strings.TrimSpace(subVal)); ok {
			return []string{p}
		}
		return nil
	}
	trimmedVal := strings.TrimSpace(val)
	if p, ok := cleanFilePathToken(trimmedVal); ok && !isKnownFileProviderMetadataLine(key+":") {
		return []string{p}
	}
	return nil
}

// extractRootPathsFromLine only accepts explicit root-path key lines
// (for example "Root: /Volumes/Dev/Cloud Drive") or bare absolute path lines
// starting directly with "/" or "file://".
func extractRootPathsFromLine(line string) (paths []string, isRootKey bool) {
	if p, ok := cleanFilePathToken(line); ok {
		return []string{p}, false
	}
	key, val, ok := strings.Cut(line, ":")
	if !ok || !isFileProviderRootKey(key) {
		return nil, false
	}
	trimmed := strings.TrimSpace(val)
	if p, ok := cleanFilePathToken(trimmed); ok {
		return []string{p}, true
	}
	return nil, true
}

func cleanFilePathToken(raw string) (string, bool) {
	s := strings.Trim(strings.TrimSpace(raw), `"'(),;`)
	if strings.HasPrefix(s, "file://") {
		u, err := url.Parse(s)
		if err != nil || u.Path == "" {
			return "", false
		}
		s = u.Path
	}
	if !strings.HasPrefix(s, "/") || len(s) < 2 {
		return "", false
	}
	return s, true
}

func dedupCloudSyncRoots(in []CloudSyncRoot) []CloudSyncRoot {
	slices.SortFunc(in, func(a, b CloudSyncRoot) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if c := strings.Compare(string(a.Source), string(b.Source)); c != 0 {
			return c
		}
		return strings.Compare(a.Domain, b.Domain)
	})
	return slices.Compact(in)
}
