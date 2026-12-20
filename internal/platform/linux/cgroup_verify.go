package linux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	defaultCgroupRoot = "/sys/fs/cgroup"
	runtimeDocker     = "docker"
	runtimePodman     = "podman"
	controllerMemory  = "memory"
	cgroupUnlimited   = "max"
)

// ErrCgroupEvidenceUnavailable reports missing or unreadable /proc or cgroup
// v2 hierarchy data so verification never silently reports OK without evidence.
var ErrCgroupEvidenceUnavailable = errors.New("cgroup or proc evidence unavailable")

// ContainerProcess describes one discovered rootless container process or supervisor.
type ContainerProcess struct {
	PID        int
	UID        int
	Comm       string
	Runtime    string
	CgroupPath string
	InSlice    bool
	ScopeName  string
}

// ContainerCgroupReport summarises where running rootless container workloads sit
// relative to agent-work.slice and whether the slice's memory limit covers them.
type ContainerCgroupReport struct {
	SlicePath               string
	SliceFound              bool
	MemoryControllerEnabled bool
	SliceMemoryMaxBytes     uint64
	SliceMemoryLimited      bool
	SliceMemoryCurrentBytes uint64
	Processes               []ContainerProcess
	OutsideSlice            []ContainerProcess
	Uncharged               []ContainerProcess
	OK                      bool
	Issues                  []string
}

// CgroupVerifier inspects /proc and /sys/fs/cgroup for rootless container placement.
type CgroupVerifier struct {
	ProcRoot   string
	CgroupRoot string
	TargetUID  int
	SliceName  string
}

func (v *CgroupVerifier) procRoot() string {
	if v.ProcRoot != "" {
		return v.ProcRoot
	}
	return defaultProcRoot
}

func (v *CgroupVerifier) cgroupRoot() string {
	if v.CgroupRoot != "" {
		return v.CgroupRoot
	}
	return defaultCgroupRoot
}

func (v *CgroupVerifier) sliceName() string {
	if v.SliceName != "" {
		return v.SliceName
	}
	return AgentWorkSlice
}

// AuthoritativeUserSlicePath returns the single canonical cgroup v2 path for
// slice under the user service manager of uid (systemd.slice(5) dashed
// hierarchy: e.g. agent-work.slice -> agent.slice/agent-work.slice).
func AuthoritativeUserSlicePath(uid int, slice string) string {
	base := strings.TrimSuffix(slice, ".slice")
	parts := strings.Split(base, "-")
	segs := []string{
		"user.slice",
		fmt.Sprintf("user-%d.slice", uid),
		fmt.Sprintf("user@%d.service", uid),
	}
	prefix := ""
	for i, part := range parts {
		if i == 0 {
			prefix = part
		} else {
			prefix += "-" + part
		}
		segs = append(segs, prefix+".slice")
	}
	return "/" + strings.Join(segs, "/")
}

// VerifyContainerWorkloads checks cgroup ancestry and aggregate slice memory charging.
func (v *CgroupVerifier) VerifyContainerWorkloads(ctx context.Context) (ContainerCgroupReport, error) {
	if err := ctx.Err(); err != nil {
		return ContainerCgroupReport{}, fmt.Errorf("verify container cgroups: %w", err)
	}
	slice := v.sliceName()
	if err := ValidateSliceName(slice); err != nil {
		return ContainerCgroupReport{}, err
	}
	if err := requireReadableDir(v.procRoot(), "proc root"); err != nil {
		return ContainerCgroupReport{}, err
	}
	if err := requireReadableDir(v.cgroupRoot(), "cgroup root"); err != nil {
		return ContainerCgroupReport{}, err
	}
	if err := v.requireCgroupV2Hierarchy(); err != nil {
		return ContainerCgroupReport{}, err
	}

	authSlice := ""
	if v.TargetUID >= 0 {
		authSlice = AuthoritativeUserSlicePath(v.TargetUID, slice)
	}

	rep := ContainerCgroupReport{SlicePath: authSlice}
	seenPID := map[int]bool{}

	procs, sawProcCgroup, sawV2, err := v.scanProc(ctx, authSlice, slice, seenPID)
	if err != nil {
		return ContainerCgroupReport{}, err
	}
	if sawProcCgroup > 0 && sawV2 == 0 {
		return ContainerCgroupReport{}, fmt.Errorf("%w: proc entries have no cgroup v2 unified hierarchy (0::); legacy cgroups only", ErrCgroupEvidenceUnavailable)
	}
	rep.Processes = append(rep.Processes, procs...)

	scopeProcs, err := v.scanUserCgroupScopes(ctx, authSlice, slice, seenPID)
	if err != nil {
		return ContainerCgroupReport{}, err
	}
	rep.Processes = append(rep.Processes, scopeProcs...)

	slices.SortFunc(rep.Processes, func(a, b ContainerProcess) int {
		if a.PID != b.PID {
			return a.PID - b.PID
		}
		return strings.Compare(a.CgroupPath, b.CgroupPath)
	})

	if len(rep.Processes) == 0 {
		rep.OK = true
		return rep, nil
	}

	if authSlice == "" {
		// TargetUID < 0: require every matching in-slice process to share one unique slice path.
		var uniqueSlice string
		for _, p := range rep.Processes {
			if cand, ok := sliceAncestorPath(p.CgroupPath, slice); ok {
				if uniqueSlice == "" {
					uniqueSlice = cand
				} else if cand != uniqueSlice {
					rep.Issues = append(rep.Issues, fmt.Sprintf("multiple %s trees found: %s and %s", slice, uniqueSlice, cand))
				}
			}
		}
		authSlice = uniqueSlice
		rep.SlicePath = authSlice
		for i := range rep.Processes {
			rep.Processes[i].InSlice = authSlice != "" && isUnderCgroupPath(rep.Processes[i].CgroupPath, authSlice)
		}
	}

	var inSliceProcs []ContainerProcess
	for _, p := range rep.Processes {
		if !p.InSlice {
			rep.OutsideSlice = append(rep.OutsideSlice, p)
			scope := p.ScopeName
			if scope == "" {
				scope = p.CgroupPath
			}
			rep.Issues = append(rep.Issues, fmt.Sprintf(
				"%s container process pid=%d (%s) runs outside %s in %s (%s)",
				p.Runtime, p.PID, p.Comm, slice, scope, p.CgroupPath,
			))
			continue
		}
		inSliceProcs = append(inSliceProcs, p)
	}

	if len(inSliceProcs) > 0 {
		v.checkAuthoritativeSliceAccounting(&rep, authSlice, slice, inSliceProcs)
	}

	rep.OK = len(rep.Issues) == 0
	return rep, nil
}

func (v *CgroupVerifier) requireCgroupV2Hierarchy() error {
	ctrlPath := filepath.Join(v.cgroupRoot(), "cgroup.controllers")
	data, err := os.ReadFile(ctrlPath) //nolint:gosec // caller-scoped cgroup root
	if err != nil {
		return fmt.Errorf("%w: cgroup v2 unified hierarchy not available (read %s: %w)", ErrCgroupEvidenceUnavailable, ctrlPath, err)
	}
	controllers := strings.Fields(strings.TrimSpace(string(data)))
	if len(controllers) == 0 {
		return fmt.Errorf("%w: cgroup v2 root %s has empty cgroup.controllers", ErrCgroupEvidenceUnavailable, v.cgroupRoot())
	}
	return nil
}

func requireReadableDir(dir, label string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("%w: stat %s %s: %w", ErrCgroupEvidenceUnavailable, label, dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s %s is not a directory", ErrCgroupEvidenceUnavailable, label, dir)
	}
	if _, err := os.ReadDir(dir); err != nil {
		return fmt.Errorf("%w: read %s %s: %w", ErrCgroupEvidenceUnavailable, label, dir, err)
	}
	return nil
}

func isDisappearingProcErr(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func (v *CgroupVerifier) userSlicePrefix() string {
	if v.TargetUID < 0 {
		return ""
	}
	return fmt.Sprintf("/user.slice/user-%d.slice", v.TargetUID)
}

func (v *CgroupVerifier) scanProc(ctx context.Context, authSlice, slice string, seenPID map[int]bool) (procs []ContainerProcess, sawCgroupFiles, sawV2Entries int, err error) {
	entries, err := os.ReadDir(v.procRoot())
	if err != nil {
		return nil, 0, 0, fmt.Errorf("%w: read proc root %s: %w", ErrCgroupEvidenceUnavailable, v.procRoot(), err)
	}
	userPref := v.userSlicePrefix()
	var out []ContainerProcess
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, fmt.Errorf("scan proc: %w", err)
		}
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		procDir := filepath.Join(v.procRoot(), entry.Name())
		cgPath, ok, err := readProcCgroupV2Path(filepath.Join(procDir, "cgroup"))
		if err != nil {
			if isDisappearingProcErr(err) {
				continue
			}
			return nil, 0, 0, fmt.Errorf("%w: read cgroup for pid %d: %w", ErrCgroupEvidenceUnavailable, pid, err)
		}
		sawCgroupFiles++
		if !ok {
			continue
		}
		sawV2Entries++
		uid, ok, err := readProcUID(procDir)
		if err != nil {
			if isDisappearingProcErr(err) {
				continue
			}
			return nil, 0, 0, fmt.Errorf("%w: read status for pid %d: %w", ErrCgroupEvidenceUnavailable, pid, err)
		}
		if !ok {
			continue
		}
		// Match processes owned by TargetUID OR subordinate-UID payloads inside
		// TargetUID's user slice tree.
		inUserTree := userPref != "" && isUnderCgroupPath(cgPath, userPref)
		if v.TargetUID >= 0 && uid != v.TargetUID && !inUserTree {
			continue
		}
		comm, err := readOptionalProcFile(filepath.Join(procDir, "comm"))
		if err != nil {
			if isDisappearingProcErr(err) {
				continue
			}
			return nil, 0, 0, fmt.Errorf("%w: read comm for pid %d: %w", ErrCgroupEvidenceUnavailable, pid, err)
		}
		cmdline, err := readOptionalProcRawFile(filepath.Join(procDir, "cmdline"))
		if err != nil {
			if isDisappearingProcErr(err) {
				continue
			}
			return nil, 0, 0, fmt.Errorf("%w: read cmdline for pid %d: %w", ErrCgroupEvidenceUnavailable, pid, err)
		}
		rt, scope, matched := classifyContainerProcess(strings.TrimSpace(comm), cmdline, cgPath)
		if !matched {
			continue
		}
		seenPID[pid] = true
		inSlice := false
		if authSlice != "" {
			inSlice = isUnderCgroupPath(cgPath, authSlice)
		} else {
			_, inSlice = sliceAncestorPath(cgPath, slice)
		}
		out = append(out, ContainerProcess{
			PID:        pid,
			UID:        uid,
			Comm:       strings.TrimSpace(comm),
			Runtime:    rt,
			CgroupPath: cgPath,
			InSlice:    inSlice,
			ScopeName:  scope,
		})
	}
	return out, sawCgroupFiles, sawV2Entries, nil
}

func (v *CgroupVerifier) scanUserCgroupScopes(ctx context.Context, authSlice, slice string, seenPID map[int]bool) ([]ContainerProcess, error) {
	var root string
	if v.TargetUID >= 0 {
		root = filepath.Join(v.cgroupRoot(), "user.slice", fmt.Sprintf("user-%d.slice", v.TargetUID))
	} else {
		root = filepath.Join(v.cgroupRoot(), "user.slice")
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("%w: stat user cgroup subtree %s: %w", ErrCgroupEvidenceUnavailable, root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: user cgroup subtree %s is not a directory", ErrCgroupEvidenceUnavailable, root)
	}

	var out []ContainerProcess
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("%w: walk %s: %w", ErrCgroupEvidenceUnavailable, p, walkErr)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("walk cgroups: %w", err)
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(v.cgroupRoot(), p)
		if err != nil {
			return nil
		}
		cgPath := "/" + filepath.ToSlash(rel)
		rt, scopeName, ok := enclosingContainerScope(cgPath)
		if !ok {
			return nil
		}
		pids, err := readCgroupProcs(filepath.Join(p, "cgroup.procs"))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("%w: read cgroup.procs under %s: %w", ErrCgroupEvidenceUnavailable, cgPath, err)
		}
		if len(pids) == 0 {
			return nil
		}
		inSlice := false
		if authSlice != "" {
			inSlice = isUnderCgroupPath(cgPath, authSlice)
		} else {
			_, inSlice = sliceAncestorPath(cgPath, slice)
		}
		for _, pid := range pids {
			if seenPID[pid] {
				continue
			}
			seenPID[pid] = true
			comm, cerr := readOptionalProcFile(filepath.Join(v.procRoot(), strconv.Itoa(pid), "comm"))
			if cerr != nil && !isDisappearingProcErr(cerr) {
				return fmt.Errorf("%w: read comm for pid %d: %w", ErrCgroupEvidenceUnavailable, pid, cerr)
			}
			out = append(out, ContainerProcess{
				PID:        pid,
				UID:        v.TargetUID,
				Comm:       strings.TrimSpace(comm),
				Runtime:    rt,
				CgroupPath: cgPath,
				InSlice:    inSlice,
				ScopeName:  scopeName,
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk cgroup tree %s: %w", v.cgroupRoot(), err)
	}
	return out, nil
}

// checkAuthoritativeSliceAccounting verifies that the single authoritative
// slice path exists, has the memory controller enabled, enforces a finite
// memory.max, and exposes a readable numeric memory.current counter.
// In Linux cgroup v2, descendant cgroups below a capped ancestor are
// hierarchically charged to that ancestor even when intermediate
// cgroup.subtree_control is empty (an unsplit subtree).
func (v *CgroupVerifier) checkAuthoritativeSliceAccounting(
	rep *ContainerCgroupReport,
	authSlice, slice string,
	inSliceProcs []ContainerProcess,
) {
	sliceDir := filepath.Join(v.cgroupRoot(), filepath.FromSlash(strings.TrimPrefix(authSlice, "/")))
	rep.SlicePath = authSlice
	if info, err := os.Stat(sliceDir); err != nil || !info.IsDir() {
		rep.Uncharged = append(rep.Uncharged, inSliceProcs...)
		rep.Issues = append(rep.Issues, fmt.Sprintf(
			"authoritative %s cgroup folder %s does not exist",
			slice, authSlice,
		))
		return
	}
	rep.SliceFound = true

	var reasons []string

	ctrlRaw, ctrlErr := os.ReadFile(filepath.Join(sliceDir, "cgroup.controllers")) //nolint:gosec // path is under CgroupRoot
	if ctrlErr != nil {
		reasons = append(reasons, fmt.Sprintf("cannot read %s/cgroup.controllers: %v", slice, ctrlErr))
	} else {
		controllers := strings.Fields(strings.TrimSpace(string(ctrlRaw)))
		if slices.Contains(controllers, controllerMemory) {
			rep.MemoryControllerEnabled = true
		} else {
			reasons = append(reasons, "memory controller missing from "+slice+"/cgroup.controllers")
		}
	}

	memMaxRaw, maxErr := os.ReadFile(filepath.Join(sliceDir, "memory.max")) //nolint:gosec // path is under CgroupRoot
	if maxErr != nil {
		reasons = append(reasons, fmt.Sprintf("cannot read %s/memory.max: %v", slice, maxErr))
	} else {
		maxStr := strings.TrimSpace(string(memMaxRaw))
		if maxStr == "" || maxStr == cgroupUnlimited {
			reasons = append(reasons, slice+"/memory.max is not set to a finite limit")
		} else if n, perr := strconv.ParseUint(maxStr, 10, 64); perr != nil || n == 0 {
			reasons = append(reasons, fmt.Sprintf("%s/memory.max has invalid value %q", slice, maxStr))
		} else {
			rep.SliceMemoryMaxBytes = n
			rep.SliceMemoryLimited = true
		}
	}

	memCurRaw, curErr := os.ReadFile(filepath.Join(sliceDir, "memory.current")) //nolint:gosec // path is under CgroupRoot
	if curErr != nil {
		reasons = append(reasons, fmt.Sprintf("cannot read %s/memory.current: %v", slice, curErr))
	} else {
		curStr := strings.TrimSpace(string(memCurRaw))
		if n, perr := strconv.ParseUint(curStr, 10, 64); perr != nil {
			reasons = append(reasons, fmt.Sprintf("%s/memory.current has invalid value %q", slice, curStr))
		} else {
			rep.SliceMemoryCurrentBytes = n
		}
	}

	if len(reasons) > 0 {
		rep.Uncharged = append(rep.Uncharged, inSliceProcs...)
		for _, proc := range inSliceProcs {
			rep.Issues = append(rep.Issues, fmt.Sprintf(
				"%s container pid=%d is not charged under %s aggregate limit: %s",
				proc.Runtime, proc.PID, slice, strings.Join(reasons, "; "),
			))
		}
	}
}

func readProcUID(procDir string) (int, bool, error) {
	statusPath := filepath.Join(procDir, "status")
	data, err := os.ReadFile(statusPath) //nolint:gosec // path is under ProcRoot
	if err != nil {
		return 0, false, fmt.Errorf("read %s: %w", statusPath, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false, nil
		}
		uid, err := strconv.Atoi(fields[1])
		if err != nil {
			return 0, false, nil
		}
		return uid, true, nil
	}
	return 0, false, nil
}

func readProcCgroupV2Path(cgroupFile string) (string, bool, error) {
	data, err := os.ReadFile(cgroupFile) //nolint:gosec // path is under ProcRoot
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", cgroupFile, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "0::"); ok && rest != "" {
			return path.Clean("/" + strings.TrimPrefix(rest, "/")), true, nil
		}
	}
	return "", false, nil
}

func readOptionalProcFile(p string) (string, error) {
	data, err := os.ReadFile(p) //nolint:gosec // caller-scoped proc root
	if err != nil {
		return "", fmt.Errorf("read %s: %w", p, err)
	}
	return string(data), nil
}

func readOptionalProcRawFile(p string) (string, error) {
	data, err := os.ReadFile(p) //nolint:gosec // caller-scoped proc root
	if err != nil {
		return "", fmt.Errorf("read %s: %w", p, err)
	}
	return string(data), nil
}

func readCgroupProcs(p string) ([]int, error) {
	data, err := os.ReadFile(p) //nolint:gosec // caller-scoped cgroup root
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return nil, nil
	}
	var pids []int
	for _, f := range strings.Fields(raw) {
		pid, err := strconv.Atoi(f)
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("invalid pid %q in %s", f, p)
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func runtimeFromScopeDir(name string) (string, bool) {
	switch {
	case strings.HasPrefix(name, "docker-") && strings.HasSuffix(name, ".scope"):
		return runtimeDocker, true
	case name == "docker.service":
		return runtimeDocker, true
	case (strings.HasPrefix(name, "libpod-") || strings.HasPrefix(name, "podman-")) && strings.HasSuffix(name, ".scope"):
		return runtimePodman, true
	case name == "podman.service":
		return runtimePodman, true
	default:
		return "", false
	}
}

func enclosingContainerScope(cgPath string) (runtime, scope string, ok bool) {
	segs := strings.Split(strings.Trim(cgPath, "/"), "/")
	for i := len(segs) - 1; i >= 0; i-- {
		if rt, matched := runtimeFromScopeDir(segs[i]); matched {
			return rt, segs[i], true
		}
	}
	return "", "", false
}

// classifyContainerProcess distinguishes live rootless Docker/Podman container
// supervisors and cgroup scopes from transient CLI invocations such as `podman ps`.
func classifyContainerProcess(comm, cmdline, cgPath string) (runtime, scope string, matched bool) {
	if rt, sc, ok := enclosingContainerScope(cgPath); ok {
		return rt, sc, true
	}

	// Next match only container runtime daemons/supervisors by exact comm (never plain `docker` or `podman` CLIs).
	switch comm {
	case "dockerd", "dockerd-rootless", "containerd", "containerd-shim", "containerd-shim-runc-v2":
		return runtimeDocker, path.Base(cgPath), true
	case "conmon":
		return runtimePodman, path.Base(cgPath), true
	case "rootlesskit":
		if strings.Contains(cmdline, runtimeDocker) {
			return runtimeDocker, path.Base(cgPath), true
		}
		if strings.Contains(cmdline, runtimePodman) {
			return runtimePodman, path.Base(cgPath), true
		}
	}
	return "", "", false
}

func isUnderCgroupPath(cgPath, ancestor string) bool {
	cleanPath := path.Clean("/" + strings.TrimPrefix(cgPath, "/"))
	cleanAnc := path.Clean("/" + strings.TrimPrefix(ancestor, "/"))
	return cleanPath == cleanAnc || strings.HasPrefix(cleanPath, cleanAnc+"/")
}

func sliceAncestorPath(cgPath, slice string) (string, bool) {
	clean := path.Clean("/" + strings.TrimPrefix(cgPath, "/"))
	segs := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	for i, seg := range segs {
		if seg == slice {
			return "/" + strings.Join(segs[:i+1], "/"), true
		}
	}
	return "", false
}
