package linux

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
	"sort"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// systemd-oomd provider constants and vendor override section names.
const (
	// ProviderSystemdOOMD is the StateProviderName for systemd-oomd.service.
	ProviderSystemdOOMD contract.StateProviderName = "systemd-oomd"
	// StateKeyOOMDService is the StateKey naming systemd-oomd.service state.
	StateKeyOOMDService contract.StateKey = "systemd-oomd.service"
	// OOMDStateEnabledActive is the desired state when systemd-oomd is enabled and running.
	OOMDStateEnabledActive = "enabled:active"

	// OOMDSectionService is the INI section for user@.service drop-ins.
	OOMDSectionService = "Service"
	// OOMDSectionSlice is the INI section for -.slice drop-ins.
	OOMDSectionSlice = "Slice"

	defaultSystemctlBin = "/usr/bin/systemctl"
	oomdUnitName        = "systemd-oomd.service"
	oomdSnapshotVersion = 1

	userServiceDropDir = "user@.service.d"
	rootSliceDropDir   = "-.slice.d"
	vendorSystemdUsr   = "/usr/lib/systemd/system"
	vendorSystemdLib   = "/lib/systemd/system"

	propManagedOOMPressure      = "ManagedOOMMemoryPressure"
	propManagedOOMPressureLimit = "ManagedOOMMemoryPressureLimit"
	propManagedOOMSwap          = "ManagedOOMSwap"
	propArgOOMBasic             = "--property=ManagedOOMMemoryPressure,ManagedOOMSwap"
	propArgOOMWithLimit         = "--property=ManagedOOMMemoryPressure,ManagedOOMMemoryPressureLimit,ManagedOOMSwap"

	systemctlIsEnabled = "is-enabled"
	systemctlIsActive  = "is-active"
	systemctlShow      = "show"

	systemdStateEnabled        = "enabled"
	systemdStateEnabledRuntime = "enabled-runtime"
	systemdStateStatic         = "static"
	systemdStateAlias          = "alias"
	systemdStateDisabled       = "disabled"
	systemdStateIndirect       = "indirect"
	systemdStateMasked         = "masked"
	systemdStateNotFound       = "not-found"
	systemdActiveStateActive   = "active"
	systemdActiveStateInactive = "inactive"
)

func systemdEnv() []string { return []string{supervisorPath, hostnamectlLocaleEnv} }

// OOMDVendorDropIn describes a distro-shipped oomd drop-in under
// /etc/systemd/system together with its required systemd unit section
// ("Service" for user@.service.d, "Slice" for -.slice.d).
type OOMDVendorDropIn struct {
	OverridePath string
	Section      string
}

// SectionForVendorDropIn infers the required systemd INI section from an
// override path (OOMDSectionService for user@.service.d, OOMDSectionSlice for
// -.slice.d) and returns an error for unsupported targets.
func SectionForVendorDropIn(overridePath string) (string, error) {
	dir := filepath.Base(filepath.Dir(filepath.Clean(overridePath)))
	switch dir {
	case userServiceDropDir:
		return OOMDSectionService, nil
	case rootSliceDropDir:
		return OOMDSectionSlice, nil
	default:
		return "", fmt.Errorf("%w: unsupported vendor oomd drop-in parent %q", ErrInvalidScopeSpec, overridePath)
	}
}

// DiscoverOOMDVendorDropIns scans vendor systemd directories under root for
// oomd drop-ins targeting user@.service or -.slice, returning sorted /etc
// override paths paired with their required systemd INI section.
func DiscoverOOMDVendorDropIns(ctx context.Context, root string) ([]OOMDVendorDropIn, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("discover oomd vendor drop-ins: %w", err)
	}
	realPath := func(p string) string {
		if root == "" {
			return p
		}
		return filepath.Join(root, p)
	}
	seen := make(map[string]OOMDVendorDropIn)
	vendorRoots := []string{vendorSystemdUsr, vendorSystemdLib}
	unitDirs := []struct {
		dir     string
		section string
	}{
		{dir: rootSliceDropDir, section: OOMDSectionSlice},
		{dir: userServiceDropDir, section: OOMDSectionService},
	}
	for _, vroot := range vendorRoots {
		for _, udir := range unitDirs {
			entries, err := os.ReadDir(realPath(filepath.Join(vroot, udir.dir)))
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("read %s/%s: %w", vroot, udir.dir, err)
			}
			for _, ent := range entries {
				name := ent.Name()
				if ent.IsDir() || !strings.Contains(name, "oomd") || !strings.HasSuffix(name, ".conf") {
					continue
				}
				overridePath := filepath.Join("/etc/systemd/system", udir.dir, name)
				if _, exists := seen[overridePath]; !exists {
					seen[overridePath] = OOMDVendorDropIn{
						OverridePath: overridePath,
						Section:      udir.section,
					}
				}
			}
		}
	}
	out := make([]OOMDVendorDropIn, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OverridePath < out[j].OverridePath })
	return out, nil
}

// AllOOMDStates returns every canonical "<enable>:<active>" state string that
// OOMDProvider.Read can emit, for deterministic digest matching during revert.
func AllOOMDStates() []string {
	enables := []string{
		systemdStateEnabled,
		systemdStateEnabledRuntime,
		systemdStateStatic,
		systemdStateAlias,
		systemdStateDisabled,
		systemdStateIndirect,
		systemdStateMasked,
		systemdStateNotFound,
	}
	actives := []string{systemdActiveStateActive, systemdActiveStateInactive}
	out := make([]string, 0, len(enables)*len(actives))
	for _, en := range enables {
		for _, ac := range actives {
			out = append(out, en+":"+ac)
		}
	}
	return out
}

// ResolveOOMDStateByDigest finds the canonical "<enable>:<active>" state whose
// SHA-256 hex digest matches d.
func ResolveOOMDStateByDigest(d contract.Digest) (string, bool) {
	for _, st := range AllOOMDStates() {
		sum := sha256.Sum256([]byte(st))
		if contract.Digest(hex.EncodeToString(sum[:])) == d {
			return st, true
		}
	}
	return "", false
}

// EffectiveOOMDUnitProperties holds the resolved ManagedOOM properties for one
// systemd unit, combined from live manager state (when queried) and on-disk
// drop-in precedence.
type EffectiveOOMDUnitProperties struct {
	MemoryPressure      string
	MemoryPressureLimit string
	Swap                string
}

// EffectiveOOMDState holds effective ManagedOOM settings across the units that
// determine whether systemd-oomd targets only agent-work-jobs.slice (TSK-045 AC-4).
type EffectiveOOMDState struct {
	RootSlice      EffectiveOOMDUnitProperties
	UserService    EffectiveOOMDUnitProperties
	AgentWorkSlice EffectiveOOMDUnitProperties
	AgentJobsSlice EffectiveOOMDUnitProperties
}

// ResolveEffectiveOOMDStateOffline resolves effective ManagedOOM properties
// solely from on-disk systemd unit and drop-in precedence under root (vendor
// dirs shadowed by /etc in sorted basename order). Use only for explicit
// offline checks where no live systemd manager is reachable.
func ResolveEffectiveOOMDStateOffline(ctx context.Context, root string, agentUID int) (EffectiveOOMDState, error) {
	if err := ctx.Err(); err != nil {
		return EffectiveOOMDState{}, fmt.Errorf("resolve offline effective oomd state: %w", err)
	}
	var out EffectiveOOMDState
	diskRootSlice, err := resolveDiskOOMDUnit(root,
		[]string{"/usr/lib/systemd/system/-.slice.d", "/lib/systemd/system/-.slice.d", "/etc/systemd/system/-.slice.d"},
		"", OOMDSectionSlice)
	if err != nil {
		return EffectiveOOMDState{}, err
	}
	diskUserSvc, err := resolveDiskOOMDUnit(root,
		[]string{usrUserSvcDropDir, libUserSvcDropDir, etcUserSvcDropDir,
			fmt.Sprintf("/etc/systemd/system/user@%d.service.d", agentUID)},
		"", OOMDSectionService)
	if err != nil {
		return EffectiveOOMDState{}, err
	}
	diskWork, err := resolveDiskOOMDUnit(root,
		[]string{"/usr/lib/systemd/user/agent-work.slice.d", "/lib/systemd/user/agent-work.slice.d", "/etc/systemd/user/agent-work.slice.d"},
		"/etc/systemd/user/agent-work.slice", OOMDSectionSlice)
	if err != nil {
		return EffectiveOOMDState{}, err
	}
	diskJobs, err := resolveDiskOOMDUnit(root,
		[]string{"/usr/lib/systemd/user/agent-work-jobs.slice.d", "/lib/systemd/user/agent-work-jobs.slice.d", "/etc/systemd/user/agent-work-jobs.slice.d"},
		"/etc/systemd/user/agent-work-jobs.slice", OOMDSectionSlice)
	if err != nil {
		return EffectiveOOMDState{}, err
	}
	out.RootSlice = diskRootSlice
	out.UserService = diskUserSvc
	out.AgentWorkSlice = diskWork
	out.AgentJobsSlice = diskJobs
	return out, nil
}

// ResolveEffectiveOOMDState determines effective ManagedOOM properties for
// -.slice, user@<uid>.service, agent-work.slice, and agent-work-jobs.slice by
// requiring complete live systemd manager properties on active managers and
// failing on query errors or missing properties (never silently falling back
// to disk values). On-disk drop-in conflicts are also checked so un-reloaded
// broad kill drop-ins are never missed.
func ResolveEffectiveOOMDState(ctx context.Context, runner platform.CommandRunner, systemctlBin, root, agentUser string, agentUID int, userMgrActive bool) (EffectiveOOMDState, error) {
	if err := ctx.Err(); err != nil {
		return EffectiveOOMDState{}, fmt.Errorf("resolve effective oomd state: %w", err)
	}
	if runner == nil {
		return EffectiveOOMDState{}, fmt.Errorf("%w: live oomd verification requires a command runner", ErrResourceHostInvalid)
	}
	if systemctlBin == "" {
		systemctlBin = defaultSystemctlBin
	}
	disk, err := ResolveEffectiveOOMDStateOffline(ctx, root, agentUID)
	if err != nil {
		return EffectiveOOMDState{}, err
	}
	out := disk

	basicKeys := []string{propManagedOOMPressure, propManagedOOMSwap}
	limitKeys := []string{propManagedOOMPressure, propManagedOOMPressureLimit, propManagedOOMSwap}

	rootProps, err := showOOMDPropsRequired(ctx, runner,
		[]string{systemctlBin, systemctlShow, propArgOOMBasic, doubleDashArg, "-.slice"},
		"-.slice", basicKeys)
	if err != nil {
		return EffectiveOOMDState{}, err
	}
	out.RootSlice = mergeOOMDConflict(rootProps, disk.RootSlice)

	if agentUID >= 0 {
		unit := fmt.Sprintf("user@%d.service", agentUID)
		userSvcProps, err := showOOMDPropsRequired(ctx, runner,
			[]string{systemctlBin, systemctlShow, propArgOOMBasic, doubleDashArg, unit},
			unit, basicKeys)
		if err != nil {
			return EffectiveOOMDState{}, err
		}
		out.UserService = mergeOOMDConflict(userSvcProps, disk.UserService)
	}
	if userMgrActive && agentUser != "" {
		workProps, err := showOOMDPropsRequired(ctx, runner,
			[]string{systemctlBin, flagUser, "--machine=" + agentUser + "@", systemctlShow, propArgOOMBasic, doubleDashArg, AgentWorkSliceName},
			AgentWorkSliceName, basicKeys)
		if err != nil {
			return EffectiveOOMDState{}, err
		}
		out.AgentWorkSlice = mergeOOMDConflict(workProps, disk.AgentWorkSlice)

		jobsProps, err := showOOMDPropsRequired(ctx, runner,
			[]string{systemctlBin, flagUser, "--machine=" + agentUser + "@", systemctlShow, propArgOOMWithLimit, doubleDashArg, AgentJobsSliceName},
			AgentJobsSliceName, limitKeys)
		if err != nil {
			return EffectiveOOMDState{}, err
		}
		out.AgentJobsSlice = jobsProps
	}
	return out, nil
}

func mergeOOMDConflict(live, disk EffectiveOOMDUnitProperties) EffectiveOOMDUnitProperties {
	if disk.MemoryPressure == OOMPolicyKill && live.MemoryPressure != OOMPolicyKill {
		live.MemoryPressure = OOMPolicyKill
	}
	if disk.Swap == OOMPolicyKill && live.Swap != OOMPolicyKill {
		live.Swap = OOMPolicyKill
	}
	return live
}

func showOOMDPropsRequired(ctx context.Context, runner platform.CommandRunner, argv []string, unit string, requiredKeys []string) (EffectiveOOMDUnitProperties, error) {
	res, err := runner.Run(ctx, platform.ExecSpec{Argv: argv, Env: systemdEnv()})
	if err != nil {
		return EffectiveOOMDUnitProperties{}, fmt.Errorf("systemctl show %s: %w", unit, err)
	}
	if res.ExitCode != 0 {
		return EffectiveOOMDUnitProperties{}, fmt.Errorf("%w: systemctl show %s exited %d: %s",
			ErrResourceHostInvalid, unit, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	var props EffectiveOOMDUnitProperties
	seen := make(map[string]bool, len(requiredKeys))
	for _, line := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case propManagedOOMPressure:
			props.MemoryPressure = v
			seen[k] = true
		case propManagedOOMPressureLimit:
			props.MemoryPressureLimit = v
			seen[k] = true
		case propManagedOOMSwap:
			props.Swap = v
			seen[k] = true
		}
	}
	for _, req := range requiredKeys {
		if !seen[req] {
			return EffectiveOOMDUnitProperties{}, fmt.Errorf("%w: systemctl show %s omitted required property %s",
				ErrResourceHostInvalid, unit, req)
		}
	}
	return props, nil
}

// resolveDiskOOMDUnit resolves effective ManagedOOM* properties for one unit
// following systemd's unit + drop-in precedence: base unit file first, then
// drop-ins merged by basename (later directories override earlier ones, so
// /etc shadows /usr/lib and /lib) applied in lexicographical basename order.
func resolveDiskOOMDUnit(root string, dropDirs []string, baseUnitPath, wantSection string) (EffectiveOOMDUnitProperties, error) {
	realPath := func(p string) string {
		if root == "" {
			return p
		}
		return filepath.Join(root, p)
	}
	var props EffectiveOOMDUnitProperties
	if baseUnitPath != "" {
		raw, ok, err := readOptionalCgroupFile(realPath(baseUnitPath))
		if err != nil {
			return EffectiveOOMDUnitProperties{}, err
		}
		if ok {
			applyOOMDINI(&props, raw, wantSection)
		}
	}
	byName := make(map[string]string)
	for _, dir := range dropDirs {
		entries, err := os.ReadDir(realPath(dir))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return EffectiveOOMDUnitProperties{}, fmt.Errorf("read drop-in dir %s: %w", dir, err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".conf") {
				continue
			}
			byName[name] = realPath(filepath.Join(dir, name))
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		raw, ok, err := readOptionalCgroupFile(byName[name])
		if err != nil {
			return EffectiveOOMDUnitProperties{}, err
		}
		if ok {
			applyOOMDINI(&props, raw, wantSection)
		}
	}
	return props, nil
}

func applyOOMDINI(props *EffectiveOOMDUnitProperties, data []byte, wantSection string) {
	curSection := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			curSection = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		if curSection != wantSection {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case propManagedOOMPressure:
			props.MemoryPressure = v
		case propManagedOOMPressureLimit:
			props.MemoryPressureLimit = v
		case propManagedOOMSwap:
			props.Swap = v
		}
	}
}

// OOMDProvider manages systemd-oomd.service enablement and active state
// through systemctl(1). It implements contract.StateProvider.
type OOMDProvider struct {
	Runner platform.CommandRunner
	// Systemctl is the absolute path to systemctl; empty uses /usr/bin/systemctl.
	Systemctl string
}

var _ contract.StateProvider = (*OOMDProvider)(nil)

// NewOOMDProvider returns an OOMDProvider wired to the real system systemctl
// binary after verifying it is root-owned and not writable by others.
func NewOOMDProvider() (*OOMDProvider, error) {
	if err := platform.CheckTrustedBinary(defaultSystemctlBin); err != nil {
		return nil, fmt.Errorf("linux oomd provider: %w", err)
	}
	return &OOMDProvider{
		Runner:    platform.OSCommandRunner{},
		Systemctl: defaultSystemctlBin,
	}, nil
}

// Name returns ProviderSystemdOOMD.
func (p *OOMDProvider) Name() contract.StateProviderName { return ProviderSystemdOOMD }

func (p *OOMDProvider) bin() string {
	if p.Systemctl != "" {
		return p.Systemctl
	}
	return defaultSystemctlBin
}

func (p *OOMDProvider) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if p.Runner != nil {
		return p.Runner
	}
	return platform.OSCommandRunner{}
}

// Read returns the current systemd-oomd.service state encoded as "<enable>:<active>".
func (p *OOMDProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if err := ctx.Err(); err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	if key != StateKeyOOMDService {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	en, ac, err := p.readUnitState(ctx)
	if err != nil {
		return contract.State{}, err
	}
	return contract.State{Value: en + ":" + ac}, nil
}

func (p *OOMDProvider) readUnitState(ctx context.Context) (string, string, error) {
	enRes, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), systemctlIsEnabled, oomdUnitName},
		Env:  systemdEnv(),
	})
	if err != nil {
		return "", "", fmt.Errorf("read %s enable state: %w", oomdUnitName, err)
	}
	en := normaliseEnableState(strings.TrimSpace(enRes.Stdout))

	acRes, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.bin(), systemctlIsActive, oomdUnitName},
		Env:  systemdEnv(),
	})
	if err != nil {
		return "", "", fmt.Errorf("read %s active state: %w", oomdUnitName, err)
	}
	ac := systemdActiveStateInactive
	if acRes.ExitCode == 0 || strings.TrimSpace(acRes.Stdout) == systemdActiveStateActive {
		ac = systemdActiveStateActive
	}
	return en, ac, nil
}

func normaliseEnableState(raw string) string {
	first, _, _ := strings.Cut(raw, "\n")
	first = strings.TrimSpace(first)
	switch first {
	case systemdStateEnabled, systemdStateEnabledRuntime, systemdStateStatic,
		systemdStateAlias, systemdStateDisabled, systemdStateIndirect,
		systemdStateMasked, systemdStateNotFound:
		return first
	default:
		return systemdStateDisabled
	}
}

func parseOOMDState(val string) (string, string, error) {
	en, ac, ok := strings.Cut(val, ":")
	if !ok {
		return "", "", fmt.Errorf("%w: %q must be <enable>:<active>", platform.ErrInvalidStateValue, val)
	}
	if !slices.Contains(AllOOMDStates(), val) {
		return "", "", fmt.Errorf("%w: unsupported oomd state %q", platform.ErrInvalidStateValue, val)
	}
	return en, ac, nil
}

// Write transitions systemd-oomd.service to want.Value ("<enable>:<active>").
func (p *OOMDProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	if key != StateKeyOOMDService {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	wantEn, wantAc, err := parseOOMDState(want.Value)
	if err != nil {
		return err
	}
	return p.applyState(ctx, wantEn, wantAc)
}

func (p *OOMDProvider) applyState(ctx context.Context, wantEn, wantAc string) error {
	curEn, curAc, err := p.readUnitState(ctx)
	if err != nil {
		return err
	}
	wantEnabled := isEnabledUnitState(wantEn)
	curEnabled := isEnabledUnitState(curEn)
	wantActive := wantAc == systemdActiveStateActive
	curActive := curAc == systemdActiveStateActive

	switch {
	case wantEnabled && wantActive && (!curEnabled || !curActive):
		if curEn == systemdStateStatic || curEn == systemdStateAlias {
			return p.runSystemctl(ctx, "start", oomdUnitName)
		}
		return p.runSystemctl(ctx, "enable", "--now", oomdUnitName)
	case !wantEnabled && !wantActive && (curEnabled || curActive):
		if curEn == systemdStateStatic || curEn == systemdStateAlias {
			return p.runSystemctl(ctx, "stop", oomdUnitName)
		}
		return p.runSystemctl(ctx, "disable", "--now", oomdUnitName)
	default:
		if wantEnabled != curEnabled && curEn != systemdStateStatic && curEn != systemdStateAlias {
			verb := "disable"
			if wantEnabled {
				verb = "enable"
			}
			if err := p.runSystemctl(ctx, verb, oomdUnitName); err != nil {
				return err
			}
		}
		if wantActive != curActive {
			verb := "stop"
			if wantActive {
				verb = "start"
			}
			if err := p.runSystemctl(ctx, verb, oomdUnitName); err != nil {
				return err
			}
		}
		return nil
	}
}

func (p *OOMDProvider) runSystemctl(ctx context.Context, args ...string) error {
	argv := append([]string{p.bin()}, args...)
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env:  systemdEnv(),
	})
	if err != nil {
		return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl %s exited %d: %s",
			platform.ErrProviderCommandFailed, strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

type oomdSnapshot struct {
	Version     int    `json:"version"`
	EnableState string `json:"enable_state"`
	ActiveState string `json:"active_state"`
}

// DecodeOOMDSnapshot decodes a snapshot produced by OOMDProvider.Snapshot and
// returns its canonical "<enable>:<active>" state string.
func DecodeOOMDSnapshot(data []byte) (string, error) {
	var snap oomdSnapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return "", fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != oomdSnapshotVersion {
		return "", fmt.Errorf("%w: unsupported snapshot version %d", platform.ErrCorruptSnapshot, snap.Version)
	}
	val := snap.EnableState + ":" + snap.ActiveState
	if _, _, err := parseOOMDState(val); err != nil {
		return "", fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	return val, nil
}

// Snapshot captures systemd-oomd.service enablement and active state.
func (p *OOMDProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", p.Name(), err)
	}
	en, ac, err := p.readUnitState(ctx)
	if err != nil {
		return contract.Snapshot{}, err
	}
	snap := oomdSnapshot{
		Version:     oomdSnapshotVersion,
		EnableState: en,
		ActiveState: ac,
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal %s snapshot: %w", p.Name(), err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: data}, nil
}

// Restore returns systemd-oomd.service to the state recorded in s.
func (p *OOMDProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("restore %s: %w", p.Name(), err)
	}
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	val, err := DecodeOOMDSnapshot(s.Data)
	if err != nil {
		return err
	}
	en, ac, err := parseOOMDState(val)
	if err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	return p.applyState(ctx, en, ac)
}

func isEnabledUnitState(state string) bool {
	switch state {
	case systemdStateEnabled, systemdStateEnabledRuntime, systemdStateStatic, systemdStateAlias:
		return true
	default:
		return false
	}
}
