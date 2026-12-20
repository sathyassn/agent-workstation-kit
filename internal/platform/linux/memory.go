package linux

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Errors returned by Linux cgroup v2 memory inspection helpers.
var (
	ErrInvalidMemoryStat      = errors.New("invalid cgroup memory.stat")
	ErrInvalidCgroupValue     = errors.New("invalid cgroup numeric value")
	ErrCgroupUnavailable      = errors.New("cgroup memory statistics unavailable")
	ErrMemoryProtection       = errors.New("cgroup memory.low protection check failed")
	ErrSessionOOMGroupEnabled = errors.New("session scope has memory.oom.group enabled")
)

// CgroupPageSize is the standard 4 KiB fallback page granularity used when a
// target page size is unavailable.
const CgroupPageSize uint64 = 4096

// HostPageSize returns the running host's OS page size (e.g. 4096 on x86_64
// and 4 KiB arm64, or 65536 on 64 KiB arm64), falling back to CgroupPageSize.
func HostPageSize() uint64 {
	ps := os.Getpagesize()
	if ps <= 0 {
		return CgroupPageSize
	}
	return uint64(ps)
}

// AlignDownPageSize rounds bytes down to a multiple of pageSize, matching
// Linux cgroup v2 page_counter_memparse rounding (mm/page_counter.c). When
// pageSize is 0, HostPageSize() is used.
func AlignDownPageSize(bytes, pageSize uint64) uint64 {
	if pageSize == 0 {
		pageSize = HostPageSize()
	}
	if pageSize&(pageSize-1) == 0 {
		return bytes &^ (pageSize - 1)
	}
	return (bytes / pageSize) * pageSize
}

// AlignDownPage rounds bytes down to a multiple of the running host's page
// size, matching Linux cgroup v2 page_counter_memparse rounding.
func AlignDownPage(bytes uint64) uint64 {
	return AlignDownPageSize(bytes, HostPageSize())
}

const (
	cgroupMemoryStatFile     = "memory.stat"
	cgroupMemoryCurrentFile  = "memory.current"
	cgroupMemoryLowFile      = "memory.low"
	cgroupMemoryHighFile     = "memory.high"
	cgroupMemoryMaxFile      = "memory.max"
	cgroupMemoryEventsFile   = "memory.events"
	cgroupMemoryPressureFile = "memory.pressure"
	cgroupOOMGroupFile       = "memory.oom.group"
	cgroupFreezeFile         = "cgroup.freeze"
	cgroupValueMax           = "max"

	psiKindSome = "some"
	psiKindFull = "full"
	psiAvg10    = "avg10"
	psiAvg60    = "avg60"
	psiAvg300   = "avg300"
)

// MemoryStat holds selected counters from a cgroup v2 memory.stat file.
type MemoryStat struct {
	Anon              uint64
	File              uint64
	Kernel            uint64
	HasKernel         bool
	SlabReclaimable   uint64
	SlabUnreclaimable uint64
	KernelStack       uint64
	Pagetables        uint64
	Percpu            uint64
	Sock              uint64
}

// NonReclaimableBytes returns anonymous plus kernel memory in bytes, excluding
// file cache. On kernels without the aggregate "kernel" counter (older than
// 5.18), it sums the unreclaimable kernel sub-counters instead.
func (s MemoryStat) NonReclaimableBytes() uint64 {
	if s.HasKernel {
		return s.Anon + s.Kernel
	}
	return s.Anon + s.SlabUnreclaimable + s.KernelStack + s.Pagetables + s.Percpu + s.Sock
}

// ParseMemoryStat parses a cgroup v2 memory.stat payload into a MemoryStat.
func ParseMemoryStat(data []byte) (MemoryStat, error) {
	var st MemoryStat
	sc := bufio.NewScanner(bytes.NewReader(data))
	lines := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return MemoryStat{}, fmt.Errorf("%w: malformed line %q", ErrInvalidMemoryStat, line)
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return MemoryStat{}, fmt.Errorf("%w: key %q value %q: %w", ErrInvalidMemoryStat, fields[0], fields[1], err)
		}
		lines++
		switch fields[0] {
		case "anon":
			st.Anon = v
		case "file":
			st.File = v
		case "kernel":
			st.Kernel = v
			st.HasKernel = true
		case "slab_reclaimable":
			st.SlabReclaimable = v
		case "slab_unreclaimable":
			st.SlabUnreclaimable = v
		case "kernel_stack":
			st.KernelStack = v
		case "pagetables":
			st.Pagetables = v
		case "percpu":
			st.Percpu = v
		case "sock":
			st.Sock = v
		}
	}
	if err := sc.Err(); err != nil {
		return MemoryStat{}, fmt.Errorf("scan memory.stat: %w", err)
	}
	if lines == 0 {
		return MemoryStat{}, fmt.Errorf("%w: empty memory.stat", ErrInvalidMemoryStat)
	}
	return st, nil
}

// CgroupMemoryEvents holds parsed counters from a cgroup v2 memory.events file.
type CgroupMemoryEvents struct {
	Low          uint64
	High         uint64
	Max          uint64
	OOM          uint64
	OOMKill      uint64
	OOMGroupKill uint64
}

// ParseMemoryEvents parses a cgroup v2 memory.events payload.
func ParseMemoryEvents(data []byte) (CgroupMemoryEvents, error) {
	var ev CgroupMemoryEvents
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return CgroupMemoryEvents{}, fmt.Errorf("%w: malformed memory.events line %q", ErrInvalidCgroupValue, line)
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return CgroupMemoryEvents{}, fmt.Errorf("%w: memory.events %q: %w", ErrInvalidCgroupValue, fields[0], err)
		}
		switch fields[0] {
		case "low":
			ev.Low = v
		case "high":
			ev.High = v
		case "max":
			ev.Max = v
		case "oom":
			ev.OOM = v
		case "oom_kill":
			ev.OOMKill = v
		case "oom_group_kill":
			ev.OOMGroupKill = v
		}
	}
	if err := sc.Err(); err != nil {
		return CgroupMemoryEvents{}, fmt.Errorf("scan memory.events: %w", err)
	}
	return ev, nil
}

// CgroupMemoryState holds live memory control files from one cgroup directory.
type CgroupMemoryState struct {
	LowBytes  uint64
	HighBytes uint64
	HighIsMax bool
	MaxBytes  uint64
	MaxIsMax  bool
	OOMGroup  bool
	HasEvents bool
	Events    CgroupMemoryEvents
}

// ReadCgroupMemoryState reads memory.low, memory.high, memory.max,
// memory.oom.group, and memory.events from dir.
func ReadCgroupMemoryState(ctx context.Context, dir string) (CgroupMemoryState, error) {
	if err := ctx.Err(); err != nil {
		return CgroupMemoryState{}, fmt.Errorf("read cgroup state %q: %w", dir, err)
	}
	var st CgroupMemoryState
	if raw, ok, err := readOptionalCgroupFile(filepath.Join(dir, cgroupMemoryLowFile)); err != nil {
		return CgroupMemoryState{}, err
	} else if ok {
		v, isMax, err := parseCgroupLimit(raw)
		if err != nil {
			return CgroupMemoryState{}, fmt.Errorf("parse %s: %w", cgroupMemoryLowFile, err)
		}
		if !isMax {
			st.LowBytes = v
		}
	}
	if raw, ok, err := readOptionalCgroupFile(filepath.Join(dir, cgroupMemoryHighFile)); err != nil {
		return CgroupMemoryState{}, err
	} else if ok {
		v, isMax, err := parseCgroupLimit(raw)
		if err != nil {
			return CgroupMemoryState{}, fmt.Errorf("parse %s: %w", cgroupMemoryHighFile, err)
		}
		st.HighBytes, st.HighIsMax = v, isMax
	}
	if raw, ok, err := readOptionalCgroupFile(filepath.Join(dir, cgroupMemoryMaxFile)); err != nil {
		return CgroupMemoryState{}, err
	} else if ok {
		v, isMax, err := parseCgroupLimit(raw)
		if err != nil {
			return CgroupMemoryState{}, fmt.Errorf("parse %s: %w", cgroupMemoryMaxFile, err)
		}
		st.MaxBytes, st.MaxIsMax = v, isMax
	}
	if raw, ok, err := readOptionalCgroupFile(filepath.Join(dir, cgroupOOMGroupFile)); err != nil {
		return CgroupMemoryState{}, err
	} else if ok {
		val := strings.TrimSpace(string(raw))
		switch val {
		case "0":
			st.OOMGroup = false
		case "1":
			st.OOMGroup = true
		default:
			return CgroupMemoryState{}, fmt.Errorf("%w: %s=%q", ErrInvalidCgroupValue, cgroupOOMGroupFile, val)
		}
	}
	if raw, ok, err := readOptionalCgroupFile(filepath.Join(dir, cgroupMemoryEventsFile)); err != nil {
		return CgroupMemoryState{}, err
	} else if ok {
		ev, err := ParseMemoryEvents(raw)
		if err != nil {
			return CgroupMemoryState{}, err
		}
		st.HasEvents = true
		st.Events = ev
	}
	return st, nil
}

// MeasureNonAgentNonReclaimable sums non-reclaimable memory (anon + kernel,
// never file cache) across every top-level cgroup under cgroupRoot and
// subtracts the agent's agent.slice subtree for agentUID.
func MeasureNonAgentNonReclaimable(ctx context.Context, cgroupRoot string, agentUID int) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("measure non-agent memory: %w", err)
	}
	if agentUID < 0 {
		return 0, fmt.Errorf("%w: negative uid %d", ErrInvalidCgroupValue, agentUID)
	}
	entries, err := os.ReadDir(cgroupRoot)
	if err != nil {
		return 0, fmt.Errorf("read cgroup root %q: %w", cgroupRoot, err)
	}
	var total uint64
	found := false
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("measure non-agent memory: %w", err)
		}
		if !entry.IsDir() {
			continue
		}
		statPath := filepath.Join(cgroupRoot, entry.Name(), cgroupMemoryStatFile)
		raw, ok, err := readOptionalCgroupFile(statPath)
		if err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		st, err := ParseMemoryStat(raw)
		if err != nil {
			return 0, fmt.Errorf("parse %q: %w", statPath, err)
		}
		total += st.NonReclaimableBytes()
		found = true
	}
	if !found {
		return 0, fmt.Errorf("%w: no top-level %s files under %q", ErrCgroupUnavailable, cgroupMemoryStatFile, cgroupRoot)
	}
	agentStatPath := filepath.Join(userManagerCgroupDir(cgroupRoot, agentUID), AgentSliceName, cgroupMemoryStatFile)
	raw, ok, err := readOptionalCgroupFile(agentStatPath)
	if err != nil {
		return 0, err
	}
	if ok {
		st, err := ParseMemoryStat(raw)
		if err != nil {
			return 0, fmt.Errorf("parse %q: %w", agentStatPath, err)
		}
		agentBytes := st.NonReclaimableBytes()
		if agentBytes >= total {
			return 0, nil
		}
		total -= agentBytes
	}
	return total, nil
}

// MemoryLowCheckResult distinguishes slices whose live cgroup memory.low
// protection was verified from slices that have not yet been activated on
// cgroupfs (for example, on a clean first install before any workload runs).
type MemoryLowCheckResult struct {
	VerifiedSlices []string
	PendingSlices  []string
}

// PendingActivation reports whether one or more slices have not yet created a
// live cgroup directory.
func (r MemoryLowCheckResult) PendingActivation() bool {
	return len(r.PendingSlices) > 0
}

// VerifyMemoryLowProtection checks that session.slice, app.slice, and every
// required ancestor carry page-aligned memory.low protection using the running
// host's page size, while agent-work.slice keeps memory.low == 0.
func VerifyMemoryLowProtection(ctx context.Context, cgroupRoot string, agentUID int, wantSessionLow, wantAppLow uint64) error {
	_, err := VerifyMemoryLowProtectionWithPageSize(ctx, cgroupRoot, agentUID, wantSessionLow, wantAppLow, HostPageSize())
	return err
}

// VerifyMemoryLowProtectionWithPageSize checks live cgroup v2 memory.low
// protection aligned to pageSize (4 KiB, 64 KiB, etc.). Slices whose cgroup
// directory does not exist yet on a clean install (no active workload or
// inactive user manager) are recorded in PendingSlices rather than failing as
// missing, while any existing cgroup directory with missing or insufficient
// memory.low (or non-zero memory.low on agent-work.slice) fails with
// ErrMemoryProtection.
func VerifyMemoryLowProtectionWithPageSize(ctx context.Context, cgroupRoot string, agentUID int, wantSessionLow, wantAppLow, pageSize uint64) (MemoryLowCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return MemoryLowCheckResult{}, fmt.Errorf("verify memory.low protection: %w", err)
	}
	wantSession := AlignDownPageSize(wantSessionLow, pageSize)
	wantApp := AlignDownPageSize(wantAppLow, pageSize)
	wantAncestors := wantSession + wantApp

	uidStr := strconv.Itoa(agentUID)
	userSliceDir := filepath.Join(cgroupRoot, UserSliceName)
	userUIDSliceDir := filepath.Join(userSliceDir, "user-"+uidStr+".slice")
	userMgrDir := filepath.Join(userUIDSliceDir, "user@"+uidStr+".service")

	var res MemoryLowCheckResult

	if !dirExists(cgroupRoot) {
		return res, fmt.Errorf("%w: cgroup root %q is missing or not a directory", ErrCgroupUnavailable, cgroupRoot)
	}
	ctrlRaw, ctrlOK, err := readOptionalCgroupFile(filepath.Join(cgroupRoot, "cgroup.controllers"))
	if err != nil {
		return res, fmt.Errorf("%w: read cgroup.controllers under %q: %w", ErrCgroupUnavailable, cgroupRoot, err)
	}
	if !ctrlOK {
		return res, fmt.Errorf("%w: %q is not a cgroup v2 hierarchy (cgroup.controllers missing)", ErrCgroupUnavailable, cgroupRoot)
	}
	hasMemoryCtrl := false
	for _, c := range strings.Fields(string(ctrlRaw)) {
		if c == "memory" {
			hasMemoryCtrl = true
			break
		}
	}
	if !hasMemoryCtrl {
		return res, fmt.Errorf("%w: cgroup v2 memory controller not available under %q", ErrCgroupUnavailable, cgroupRoot)
	}

	// If user@<uid>.service is not active yet (no live cgroup dir), check any
	// existing system-level ancestors and report user-manager slices as pending
	// activation rather than failing a clean first install.
	if !dirExists(userMgrDir) {
		for _, anc := range []struct {
			name string
			dir  string
		}{
			{name: UserSliceName, dir: userSliceDir},
			{name: "user-" + uidStr + ".slice", dir: userUIDSliceDir},
		} {
			if !dirExists(anc.dir) {
				res.PendingSlices = append(res.PendingSlices, anc.name)
				continue
			}
			ancLow, err := readCgroupLow(anc.dir)
			if err != nil {
				return res, fmt.Errorf("%w: ancestor %s: %w", ErrMemoryProtection, anc.name, err)
			}
			if ancLow < wantAncestors {
				return res, fmt.Errorf("%w: ancestor %s memory.low=%d, want at least %d so child memory.low is effective",
					ErrMemoryProtection, anc.name, ancLow, wantAncestors)
			}
			res.VerifiedSlices = append(res.VerifiedSlices, anc.name)
		}
		res.PendingSlices = append(res.PendingSlices, "user@"+uidStr+".service", SessionSliceName, AppSliceName, AgentWorkSliceName)
		return res, nil
	}

	for _, ancestor := range []struct {
		name string
		dir  string
	}{
		{name: UserSliceName, dir: userSliceDir},
		{name: "user-" + uidStr + ".slice", dir: userUIDSliceDir},
		{name: "user@" + uidStr + ".service", dir: userMgrDir},
	} {
		ancLow, err := readCgroupLow(ancestor.dir)
		if err != nil {
			return res, fmt.Errorf("%w: ancestor %s: %w", ErrMemoryProtection, ancestor.name, err)
		}
		if ancLow < wantAncestors {
			return res, fmt.Errorf("%w: ancestor %s memory.low=%d, want at least %d so child memory.low is effective",
				ErrMemoryProtection, ancestor.name, ancLow, wantAncestors)
		}
		res.VerifiedSlices = append(res.VerifiedSlices, ancestor.name)
	}

	for _, leaf := range []struct {
		name string
		dir  string
		want uint64
	}{
		{name: SessionSliceName, dir: filepath.Join(userMgrDir, SessionSliceName), want: wantSession},
		{name: AppSliceName, dir: filepath.Join(userMgrDir, AppSliceName), want: wantApp},
	} {
		if !dirExists(leaf.dir) {
			res.PendingSlices = append(res.PendingSlices, leaf.name)
			continue
		}
		low, err := readCgroupLow(leaf.dir)
		if err != nil {
			return res, fmt.Errorf("%w: %s: %w", ErrMemoryProtection, leaf.name, err)
		}
		if low < leaf.want {
			return res, fmt.Errorf("%w: %s memory.low=%d, want at least %d", ErrMemoryProtection, leaf.name, low, leaf.want)
		}
		res.VerifiedSlices = append(res.VerifiedSlices, leaf.name)
	}

	agentWorkDir := filepath.Join(userMgrDir, AgentSliceName, AgentWorkSliceName)
	if !dirExists(agentWorkDir) {
		res.PendingSlices = append(res.PendingSlices, AgentWorkSliceName)
		return res, nil
	}
	agentLow, err := readCgroupLow(agentWorkDir)
	if err != nil {
		return res, fmt.Errorf("%w: %s: %w", ErrMemoryProtection, AgentWorkSliceName, err)
	}
	if agentLow != 0 {
		return res, fmt.Errorf("%w: %s memory.low=%d, want 0 so agent work is reclaimed first", ErrMemoryProtection, AgentWorkSliceName, agentLow)
	}
	res.VerifiedSlices = append(res.VerifiedSlices, AgentWorkSliceName)
	return res, nil
}

func dirExists(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir()
}

// MemoryPressure holds parsed PSI averages from a cgroup v2 memory.pressure file.
type MemoryPressure struct {
	SomeAvg10  float64
	SomeAvg60  float64
	SomeAvg300 float64
	FullAvg10  float64
	FullAvg60  float64
	FullAvg300 float64
}

// ParseMemoryPressure parses a Linux PSI memory.pressure payload.
func ParseMemoryPressure(data []byte) (MemoryPressure, error) {
	var p MemoryPressure
	found := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return MemoryPressure{}, fmt.Errorf("%w: malformed memory.pressure line %q", ErrInvalidCgroupValue, line)
		}
		kind := fields[0]
		if kind != psiKindSome && kind != psiKindFull {
			continue
		}
		found = true
		for _, tok := range fields[1:] {
			k, v, ok := strings.Cut(tok, "=")
			if !ok {
				continue
			}
			switch k {
			case psiAvg10, psiAvg60, psiAvg300:
				f, err := strconv.ParseFloat(v, 64)
				if err != nil {
					return MemoryPressure{}, fmt.Errorf("%w: memory.pressure %s %s=%q: %w", ErrInvalidCgroupValue, kind, k, v, err)
				}
				switch {
				case kind == psiKindSome && k == psiAvg10:
					p.SomeAvg10 = f
				case kind == psiKindSome && k == psiAvg60:
					p.SomeAvg60 = f
				case kind == psiKindSome && k == psiAvg300:
					p.SomeAvg300 = f
				case kind == psiKindFull && k == psiAvg10:
					p.FullAvg10 = f
				case kind == psiKindFull && k == psiAvg60:
					p.FullAvg60 = f
				case kind == psiKindFull && k == psiAvg300:
					p.FullAvg300 = f
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return MemoryPressure{}, fmt.Errorf("scan memory.pressure: %w", err)
	}
	if !found {
		return MemoryPressure{}, fmt.Errorf("%w: empty memory.pressure", ErrInvalidCgroupValue)
	}
	return p, nil
}

// ReadCgroupMemoryPressure reads and parses memory.pressure from cgroup dir.
func ReadCgroupMemoryPressure(ctx context.Context, dir string) (MemoryPressure, error) {
	if err := ctx.Err(); err != nil {
		return MemoryPressure{}, fmt.Errorf("read memory.pressure %q: %w", dir, err)
	}
	raw, ok, err := readOptionalCgroupFile(filepath.Join(dir, cgroupMemoryPressureFile))
	if err != nil {
		return MemoryPressure{}, err
	}
	if !ok {
		return MemoryPressure{}, fmt.Errorf("%w: %s missing in %q", ErrCgroupUnavailable, cgroupMemoryPressureFile, dir)
	}
	return ParseMemoryPressure(raw)
}

// FreezeAction describes the state transition performed by PressureFreezeController.
type FreezeAction string

// PressureFreezeController actions.
const (
	FreezeActionNone   FreezeAction = ""
	FreezeActionFrozen FreezeAction = "frozen"
	FreezeActionThawed FreezeAction = "thawed"
)

// PressureFreezeController reads the persisted resource-limits.conf opt-in and
// drives JobFreezer freeze and thaw transitions from live cgroup v2
// memory.pressure readings (TSK-045 AC-7).
type PressureFreezeController struct {
	Policy       ResourcePolicyConfig
	JobsSliceDir string

	mu          sync.Mutex
	frozenScope string
	excluded    map[string]bool
}

// ExcludeScope marks scopeName as ineligible for freezing (for example while a
// cancelling job is shutting down alongside surviving jobs).
func (c *PressureFreezeController) ExcludeScope(scopeName string) {
	if scopeName == "" {
		return
	}
	c.mu.Lock()
	if c.excluded == nil {
		c.excluded = make(map[string]bool)
	}
	c.excluded[scopeName] = true
	c.mu.Unlock()
}

// ClearExcludedScope removes scopeName from the freeze exclusion set.
func (c *PressureFreezeController) ClearExcludedScope(scopeName string) {
	if scopeName == "" {
		return
	}
	c.mu.Lock()
	delete(c.excluded, scopeName)
	c.mu.Unlock()
}

// ThawScope thaws scopeName if it is currently frozen by this controller,
// without disturbing any other surviving scope.
func (c *PressureFreezeController) ThawScope(ctx context.Context, scopeName string) error {
	if scopeName == "" {
		return c.ThawAll(ctx)
	}
	c.mu.Lock()
	frozen := c.frozenScope
	c.mu.Unlock()
	if frozen != scopeName {
		return nil
	}
	return c.ThawAll(ctx)
}

// NewPressureFreezeControllerFromPolicy loads policyPath without following
// symlinks and constructs a PressureFreezeController targeting jobsSliceDir.
func NewPressureFreezeControllerFromPolicy(policyPath, jobsSliceDir string) (*PressureFreezeController, error) {
	cfg, err := ReadResourcePolicyConfig(policyPath)
	if err != nil {
		return nil, err
	}
	return &PressureFreezeController{
		Policy:       cfg,
		JobsSliceDir: jobsSliceDir,
	}, nil
}

// Reconcile reads memory.pressure from JobsSliceDir and, when
// Policy.PressureFreezeLargestJob is enabled, freezes the largest job scope
// when some avg10 reaches Policy.OOMDPressurePercent and thaws it once pressure
// falls to or below half the threshold. When opt-in is off, it leaves every
// scope untouched.
func (c *PressureFreezeController) Reconcile(ctx context.Context) (FreezeAction, string, error) {
	if err := ctx.Err(); err != nil {
		return FreezeActionNone, "", fmt.Errorf("reconcile pressure freeze: %w", err)
	}
	if !c.Policy.PressureFreezeLargestJob {
		return FreezeActionNone, "", nil
	}
	pressure, err := ReadCgroupMemoryPressure(ctx, c.JobsSliceDir)
	if err != nil {
		return FreezeActionNone, "", err
	}
	high := float64(c.Policy.OOMDPressurePercent)
	if high <= 0 {
		high = 60
	}
	low := high / 2

	c.mu.Lock()
	defer c.mu.Unlock()

	freezer := JobFreezer{Enabled: true, JobsSliceDir: c.JobsSliceDir, Exclude: c.excluded}
	if c.frozenScope == "" {
		if pressure.SomeAvg10 < high {
			return FreezeActionNone, "", nil
		}
		scope, froze, err := freezer.FreezeLargestJobScope(ctx, true)
		if err != nil {
			return FreezeActionNone, "", err
		}
		if !froze {
			return FreezeActionNone, "", nil
		}
		c.frozenScope = scope
		return FreezeActionFrozen, scope, nil
	}

	if pressure.SomeAvg10 <= low {
		scope := c.frozenScope
		if err := freezer.ThawJobScope(ctx, scope); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
				c.frozenScope = ""
				return FreezeActionNone, "", nil
			}
			return FreezeActionNone, "", err
		}
		c.frozenScope = ""
		return FreezeActionThawed, scope, nil
	}
	return FreezeActionNone, c.frozenScope, nil
}

// FrozenScope returns the currently frozen scope name, if any.
func (c *PressureFreezeController) FrozenScope() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frozenScope
}

// ThawAll thaws any scope currently frozen by this controller so shutdown or
// recovery never leaves a job frozen indefinitely.
func (c *PressureFreezeController) ThawAll(ctx context.Context) error {
	c.mu.Lock()
	scope := c.frozenScope
	c.mu.Unlock()
	if scope == "" {
		return nil
	}
	freezer := JobFreezer{Enabled: true, JobsSliceDir: c.JobsSliceDir}
	if err := freezer.ThawJobScope(ctx, scope); err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
			c.mu.Lock()
			if c.frozenScope == scope {
				c.frozenScope = ""
			}
			c.mu.Unlock()
			return nil
		}
		return err
	}
	c.mu.Lock()
	if c.frozenScope == scope {
		c.frozenScope = ""
	}
	c.mu.Unlock()
	return nil
}

// JobFreezer implements the optional, off-by-default pressure-based freeze of
// the largest heavy job scope under agent-work-jobs.slice (TSK-045 AC-7).
type JobFreezer struct {
	Enabled      bool
	JobsSliceDir string
	// Exclude names scopes that must not be selected for freezing (for example
	// a cancelling scope shutting down while surviving jobs remain monitored).
	Exclude map[string]bool
}

// FreezeLargestJobScope freezes the .scope child under JobsSliceDir with the
// highest memory.current by writing "1\n" to its cgroup.freeze when Enabled
// and pressureExceeded are both true. When disabled or pressure is normal, it
// leaves every cgroup untouched and returns ("", false, nil).
func (f JobFreezer) FreezeLargestJobScope(ctx context.Context, pressureExceeded bool) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, fmt.Errorf("freeze largest job scope: %w", err)
	}
	if !f.Enabled || !pressureExceeded {
		return "", false, nil
	}
	if f.JobsSliceDir == "" {
		return "", false, fmt.Errorf("%w: jobs slice cgroup directory is empty", ErrCgroupUnavailable)
	}
	entries, err := os.ReadDir(f.JobsSliceDir)
	if err != nil {
		return "", false, fmt.Errorf("read jobs slice %q: %w", f.JobsSliceDir, err)
	}
	var largestScope string
	var largestBytes uint64
	found := false
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", false, fmt.Errorf("freeze largest job scope: %w", err)
		}
		name := entry.Name()
		if !entry.IsDir() || !strings.HasSuffix(name, ".scope") || f.Exclude[name] {
			continue
		}
		scopeDir := filepath.Join(f.JobsSliceDir, name)
		raw, ok, err := readOptionalCgroupFile(filepath.Join(scopeDir, cgroupMemoryCurrentFile))
		if err != nil {
			return "", false, err
		}
		if !ok {
			continue
		}
		curBytes, isMax, err := parseCgroupLimit(raw)
		if err != nil || isMax {
			continue
		}
		if !found || curBytes > largestBytes || (curBytes == largestBytes && name > largestScope) {
			largestScope = name
			largestBytes = curBytes
			found = true
		}
	}
	if !found {
		return "", false, nil
	}
	if err := writeCgroupControlFile(filepath.Join(f.JobsSliceDir, largestScope), cgroupFreezeFile, "1\n"); err != nil {
		return "", false, fmt.Errorf("freeze scope %s: %w", largestScope, err)
	}
	return largestScope, true, nil
}

// ThawJobScope writes "0\n" to <JobsSliceDir>/<scopeName>/cgroup.freeze to
// resume a previously frozen job scope after pressure subsides.
func (f JobFreezer) ThawJobScope(ctx context.Context, scopeName string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("thaw job scope %q: %w", scopeName, err)
	}
	if !validTransientUnit.MatchString(scopeName) {
		return fmt.Errorf("%w: invalid scope name %q", ErrInvalidScopeSpec, scopeName)
	}
	if err := writeCgroupControlFile(filepath.Join(f.JobsSliceDir, scopeName), cgroupFreezeFile, "0\n"); err != nil {
		return fmt.Errorf("thaw scope %s: %w", scopeName, err)
	}
	return nil
}

func writeCgroupControlFile(dir, name, value string) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve cgroup dir %q: %w", dir, err)
	}
	d, err := platform.OpenDirNoFollow(absDir)
	if err != nil {
		return fmt.Errorf("open cgroup dir %q: %w", absDir, err)
	}
	defer func() { _ = d.Close() }()

	fd, err := unix.Openat(int(d.Fd()), name, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s/%s: %w", absDir, name, err)
	}
	file := os.NewFile(uintptr(fd), filepath.Join(absDir, name))
	info, statErr := file.Stat()
	if statErr != nil {
		_ = file.Close()
		return fmt.Errorf("stat %s/%s: %w", absDir, name, statErr)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return fmt.Errorf("%w: %s/%s is not a regular file", ErrInvalidCgroupValue, absDir, name)
	}
	if _, err := file.WriteString(value); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s/%s: %w", absDir, name, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s/%s: %w", absDir, name, err)
	}
	return nil
}

// VerifySessionOOMGroupOff confirms that memory.oom.group is 0 on a session
// scope so a single OOM event does not kill the whole agent session.
func VerifySessionOOMGroupOff(ctx context.Context, scopeCgroupDir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify memory.oom.group: %w", err)
	}
	raw, ok, err := readOptionalCgroupFile(filepath.Join(scopeCgroupDir, cgroupOOMGroupFile))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s missing in %q", ErrCgroupUnavailable, cgroupOOMGroupFile, scopeCgroupDir)
	}
	val := strings.TrimSpace(string(raw))
	if val == "0" {
		return nil
	}
	if val == "1" {
		return fmt.Errorf("%w: %q has %s=1", ErrSessionOOMGroupEnabled, scopeCgroupDir, cgroupOOMGroupFile)
	}
	return fmt.Errorf("%w: %q has %s=%q", ErrInvalidCgroupValue, scopeCgroupDir, cgroupOOMGroupFile, val)
}

func userManagerCgroupDir(cgroupRoot string, uid int) string {
	u := strconv.Itoa(uid)
	return filepath.Join(cgroupRoot, "user.slice", "user-"+u+".slice", "user@"+u+".service")
}

func readCgroupLow(dir string) (uint64, error) {
	raw, ok, err := readOptionalCgroupFile(filepath.Join(dir, cgroupMemoryLowFile))
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("%w: %s missing in %q", ErrCgroupUnavailable, cgroupMemoryLowFile, dir)
	}
	v, isMax, err := parseCgroupLimit(raw)
	if err != nil {
		return 0, err
	}
	if isMax {
		return 0, fmt.Errorf("%w: %s is max", ErrInvalidCgroupValue, cgroupMemoryLowFile)
	}
	return v, nil
}

func parseCgroupLimit(raw []byte) (uint64, bool, error) {
	text := strings.TrimSpace(string(raw))
	if text == cgroupValueMax {
		return 0, true, nil
	}
	v, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("%w: %q: %w", ErrInvalidCgroupValue, text, err)
	}
	return v, false, nil
}

func readOptionalCgroupFile(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lstat %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %q is not a regular file", ErrInvalidCgroupValue, path)
	}
	// #nosec G304 -- path is inspected with Lstat above and lives under the configured cgroup root.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("read %q: %w", path, err)
	}
	return data, true, nil
}
