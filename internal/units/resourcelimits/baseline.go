package resourcelimits

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// BaselineSample is one recorded doctor non-agent memory baseline observation.
type BaselineSample struct {
	Timestamp time.Time      `json:"timestamp"`
	Bytes     uint64         `json:"bytes"`
	Source    BaselineSource `json:"source"`
	// AgentUID records which agent account's workload was excluded when
	// collecting this sample so separate-topology measurements never mix accounts.
	AgentUID *int `json:"agent_uid,omitempty"`
}

// BaselineStore persists doctor non-agent memory baseline samples in a
// no-follow JSON-lines file so `resource-limits` planning consumes trusted p95
// baselines across runs (TSK-045 AC-6, EPC-010 AC-8).
type BaselineStore struct {
	path string
	// SystemMode writes the root-owned shared store at mode 0644 (in a 0755
	// dir) so non-root planning can read trusted root measurements while only
	// root can write them.
	SystemMode bool
	// RequireOwnerUID, when non-nil, enforces owner and non-group/world-writable
	// checks on Load and LoadForAgent.
	RequireOwnerUID *int
}

// NewBaselineStore creates a BaselineStore backed by path.
func NewBaselineStore(path string) *BaselineStore {
	return &BaselineStore{path: path}
}

// Append writes one BaselineSample durably to the 0600 JSONL store.
func (s *BaselineStore) Append(ctx context.Context, sample BaselineSample) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("append baseline sample: %w", err)
	}
	if sample.Timestamp.IsZero() {
		sample.Timestamp = time.Now().UTC()
	} else {
		sample.Timestamp = sample.Timestamp.UTC()
	}
	if sample.Source == "" {
		sample.Source = BaselineNone
	}
	line, err := json.Marshal(sample)
	if err != nil {
		return fmt.Errorf("encode baseline sample: %w", err)
	}
	line = append(line, '\n')
	var f *os.File
	if s.SystemMode {
		f, err = openSystemBaselineAppendFile(s.path)
	} else {
		f, err = openPrivateAppendFile(s.path)
	}
	if err != nil {
		return fmt.Errorf("open baseline store %q: %w", s.path, err)
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("write baseline store %q: %w", s.path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync baseline store %q: %w", s.path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close baseline store %q: %w", s.path, err)
	}
	return nil
}

// Load reads every recorded BaselineSample and returns the aggregated Baseline
// for resource-limits planning. Returns an empty Baseline when no store exists.
func (s *BaselineStore) Load(ctx context.Context) (Baseline, error) {
	return s.loadFiltered(ctx, nil)
}

// LoadForAgent reads recorded samples matching agentUID (or untagged samples
// recorded without an explicit AgentUID) while enforcing ownership/permission
// trust checks when RequireOwnerUID is set.
func (s *BaselineStore) LoadForAgent(ctx context.Context, agentUID int) (Baseline, error) {
	return s.loadFiltered(ctx, &agentUID)
}

func (s *BaselineStore) loadFiltered(ctx context.Context, wantAgentUID *int) (Baseline, error) {
	if err := ctx.Err(); err != nil {
		return Baseline{}, fmt.Errorf("load baseline: %w", err)
	}
	var (
		f   *os.File
		err error
	)
	if s.RequireOwnerUID != nil {
		f, err = openTrustedBaselineReadFile(s.path, s.RequireOwnerUID)
	} else {
		f, err = openPrivateReadFile(s.path)
	}
	if err != nil {
		return Baseline{}, fmt.Errorf("open baseline store %q: %w", s.path, err)
	}
	if f == nil {
		return Baseline{Source: BaselineNone}, nil
	}
	defer func() { _ = f.Close() }()

	var out Baseline
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var sample BaselineSample
		if err := json.Unmarshal([]byte(raw), &sample); err != nil {
			return Baseline{}, fmt.Errorf("decode baseline sample: %w", err)
		}
		if wantAgentUID != nil && sample.AgentUID != nil && *sample.AgentUID != *wantAgentUID {
			continue
		}
		out.Samples = append(out.Samples, sample.Bytes)
		if sample.Source != "" && sample.Source != BaselineNone {
			out.Source = sample.Source
		}
	}
	if err := sc.Err(); err != nil {
		return Baseline{}, fmt.Errorf("scan baseline store %q: %w", s.path, err)
	}
	if out.Source == "" {
		out.Source = BaselineNone
	}
	return out, nil
}

// BaselineCollector is the doctor-side collector that samples non-agent memory
// on Linux (cgroup v2 anon+kernel excluding file cache and agent.slice) and
// macOS (ps RSS excluding agent CLIs and child jobs) and appends samples to a
// BaselineStore consumed by `resource-limits` planning.
type BaselineCollector struct {
	Store *BaselineStore
	Now   func() time.Time
}

// NewBaselineCollector creates a BaselineCollector writing to store.
func NewBaselineCollector(store *BaselineStore) *BaselineCollector {
	return &BaselineCollector{
		Store: store,
		Now:   time.Now,
	}
}

func (c *BaselineCollector) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

// RecordLinuxSample measures non-agent non-reclaimable memory under cgroupRoot
// (excluding file cache and agentUID's agent.slice) and persists the sample.
func (c *BaselineCollector) RecordLinuxSample(ctx context.Context, cgroupRoot string, agentUID int) (BaselineSample, error) {
	if c.Store == nil {
		return BaselineSample{}, fmt.Errorf("%w: baseline store is nil", ErrInvalidConfig)
	}
	bytes, err := linux.MeasureNonAgentNonReclaimable(ctx, cgroupRoot, agentUID)
	if err != nil {
		return BaselineSample{}, fmt.Errorf("measure Linux non-agent memory: %w", err)
	}
	uidCopy := agentUID
	sample := BaselineSample{
		Timestamp: c.now(),
		Bytes:     bytes,
		Source:    BaselineLinuxCgroup,
		AgentUID:  &uidCopy,
	}
	if err := c.Store.Append(ctx, sample); err != nil {
		return BaselineSample{}, err
	}
	return sample, nil
}

// RecordDarwinPSSample filters agent work out of a `ps -axo pid=,ppid=,uid=,rss=,comm=,args=`
// snapshot before aggregating non-agent RSS and persists the approximate sample.
func (c *BaselineCollector) RecordDarwinPSSample(ctx context.Context, psOutput string, filter darwin.NonAgentPSFilter) (BaselineSample, error) {
	if c.Store == nil {
		return BaselineSample{}, fmt.Errorf("%w: baseline store is nil", ErrInvalidConfig)
	}
	bytes, err := darwin.ParseNonAgentPSRSSBytes(psOutput, filter)
	if err != nil {
		return BaselineSample{}, fmt.Errorf("measure macOS non-agent RSS: %w", err)
	}
	var uidPtr *int
	if filter.AgentUID != nil {
		u := *filter.AgentUID
		uidPtr = &u
	}
	sample := BaselineSample{
		Timestamp: c.now(),
		Bytes:     bytes,
		Source:    BaselineDarwinPSApprox,
		AgentUID:  uidPtr,
	}
	if err := c.Store.Append(ctx, sample); err != nil {
		return BaselineSample{}, err
	}
	return sample, nil
}

// DoctorBaselineOptions configures the production doctor baseline sampler that
// measures (and, unless MeasureOnly is set, records) non-agent memory
// observations into the store consumed by resource-limits planning (TSK-045 AC-6,
// EPC-010 AC-8).
type DoctorBaselineOptions struct {
	OS           string
	StorePath    string
	SystemMode   bool
	MeasureOnly  bool
	CgroupRoot   string
	AgentUID     int
	DarwinFilter darwin.NonAgentPSFilter
	PSBin        string
	Runner       platform.CommandRunner
	Now          func() time.Time
}

// SampleDoctorBaseline measures one non-agent memory sample for the target OS
// (cgroup v2 anon+kernel excluding file cache and agent.slice on Linux;
// filtered ps RSS excluding agent subtrees on macOS). When opts.MeasureOnly is
// false, it appends the sample to the shared BaselineStore read by OSHost
// during resource-limits planning; when opts.MeasureOnly is true, it performs
// a read-only measurement and writes nothing.
func SampleDoctorBaseline(ctx context.Context, opts DoctorBaselineOptions) (BaselineSample, error) {
	if err := ctx.Err(); err != nil {
		return BaselineSample{}, fmt.Errorf("doctor baseline sample: %w", err)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	var sample BaselineSample
	switch normaliseOS(opts.OS) {
	case osLinux:
		cgroupRoot := opts.CgroupRoot
		if cgroupRoot == "" {
			cgroupRoot = defaultCgroupRoot
		}
		bytes, err := linux.MeasureNonAgentNonReclaimable(ctx, cgroupRoot, opts.AgentUID)
		if err != nil {
			return BaselineSample{}, fmt.Errorf("measure Linux non-agent memory: %w", err)
		}
		uidCopy := opts.AgentUID
		sample = BaselineSample{
			Timestamp: nowFn().UTC(),
			Bytes:     bytes,
			Source:    BaselineLinuxCgroup,
			AgentUID:  &uidCopy,
		}
	case osDarwin:
		psBin := opts.PSBin
		if psBin == "" {
			psBin = "/bin/ps"
		}
		runner := opts.Runner
		if runner == nil {
			runner = platform.OSCommandRunner{}
		}
		res, err := runner.Run(ctx, platform.ExecSpec{
			Argv: []string{psBin, "-axo", "pid=,ppid=,uid=,rss=,comm=,args="},
		})
		if err != nil {
			return BaselineSample{}, fmt.Errorf("run ps for macOS baseline: %w", err)
		}
		if res.ExitCode != 0 {
			return BaselineSample{}, fmt.Errorf("ps exited %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		bytes, err := darwin.ParseNonAgentPSRSSBytes(res.Stdout, opts.DarwinFilter)
		if err != nil {
			return BaselineSample{}, fmt.Errorf("measure macOS non-agent RSS: %w", err)
		}
		var uidPtr *int
		if opts.DarwinFilter.AgentUID != nil {
			u := *opts.DarwinFilter.AgentUID
			uidPtr = &u
		}
		sample = BaselineSample{
			Timestamp: nowFn().UTC(),
			Bytes:     bytes,
			Source:    BaselineDarwinPSApprox,
			AgentUID:  uidPtr,
		}
	default:
		return BaselineSample{}, fmt.Errorf("%w: %q", ErrUnsupportedPlatform, opts.OS)
	}
	if opts.MeasureOnly {
		return sample, nil
	}
	storePath := opts.StorePath
	systemMode := opts.SystemMode
	if storePath == "" {
		if p := DefaultUserBaselinePath(os.Getenv("XDG_STATE_HOME"), os.Getenv("HOME")); p != "" && os.Geteuid() != 0 {
			storePath = p
		} else {
			storePath = DefaultBaselineStoreRelPath
			systemMode = true
		}
	}
	store := NewBaselineStore(storePath)
	store.SystemMode = systemMode
	if err := store.Append(ctx, sample); err != nil {
		return BaselineSample{}, err
	}
	return sample, nil
}
