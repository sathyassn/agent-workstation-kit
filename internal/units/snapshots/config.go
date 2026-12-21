package snapshots

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted by snapshots.Unit.Plan.
const (
	ConfigKeyBackend    contract.ConfigKey = "snapshots.backend"
	ConfigKeyLabel      contract.ConfigKey = "snapshots.label"
	ConfigKeyTarget     contract.ConfigKey = "snapshots.target"
	ConfigKeyDestDir    contract.ConfigKey = "snapshots.dest_dir"
	ConfigKeyMaxKeep    contract.ConfigKey = "snapshots.max_keep"
	ConfigKeyZFSDataset contract.ConfigKey = "snapshots.zfs_dataset"
)

// Backend identifies a native copy-on-write snapshot backend.
type Backend string

// Supported backend values.
const (
	BackendAuto  Backend = "auto"
	BackendBtrfs Backend = "btrfs"
	BackendZFS   Backend = "zfs"
	BackendOff   Backend = "off"
	BackendNone  Backend = "none"
)

// Status records the non-fatal outcome of a snapshot attempt.
type Status string

// Recorded snapshot statuses (none of which ever change the exit code).
const (
	StatusTaken       Status = "taken"
	StatusSkipped     Status = "skipped"
	StatusUnsupported Status = "unsupported"
	StatusFailed      Status = "failed"
)

const (
	recordSchemaVersion = 1
	defaultLabel        = "baseline"
	defaultTarget       = "/"
	defaultDestDir      = "/.snapshots/wskit"
	defaultMaxKeep      = 10
	maxAllowedKeep      = 100
)

var (
	labelPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,47}$`)
	zfsDatasetPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
)

// Config is the validated snapshots unit configuration.
type Config struct {
	Backend    Backend
	Label      string
	Target     string
	DestDir    string
	MaxKeep    int
	ZFSDataset string
}

// Entry records one snapshot attempt in /etc/wskit/snapshots.toml.
type Entry struct {
	Label   string  `toml:"label"`
	Backend Backend `toml:"backend"`
	Target  string  `toml:"target"`
	Ref     string  `toml:"ref,omitempty"`
	Status  Status  `toml:"status"`
	Detail  string  `toml:"detail,omitempty"`
}

// Record is persisted at /etc/wskit/snapshots.toml.
type Record struct {
	SchemaVersion int     `toml:"schema_version"`
	Backend       Backend `toml:"backend"`
	Target        string  `toml:"target"`
	DestDir       string  `toml:"dest_dir"`
	MaxKeep       int     `toml:"max_keep"`
	Entries       []Entry `toml:"entries"`
}

// ParseConfig validates snapshot configuration inputs against defaults and
// fails closed on unknown keys or relative target/dest_dir paths.
func ParseConfig(raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	for k := range raw {
		switch k {
		case ConfigKeyBackend, ConfigKeyLabel, ConfigKeyTarget, ConfigKeyDestDir, ConfigKeyMaxKeep, ConfigKeyZFSDataset:
		default:
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}

	cfg := Config{
		Backend: BackendAuto,
		Label:   defaultLabel,
		Target:  defaultTarget,
		DestDir: defaultDestDir,
		MaxKeep: defaultMaxKeep,
	}
	var nonDefaults []contract.ConfigKey

	if v, ok := raw[ConfigKeyBackend]; ok {
		b := Backend(strings.ToLower(strings.TrimSpace(v)))
		switch b {
		case BackendAuto, BackendBtrfs, BackendZFS, BackendOff:
			cfg.Backend = b
			if b != BackendAuto {
				nonDefaults = append(nonDefaults, ConfigKeyBackend)
			}
		default:
			return Config{}, nil, fmt.Errorf("%w: %s=%q must be auto, btrfs, zfs, or off", ErrInvalidConfig, ConfigKeyBackend, v)
		}
	}

	if v, ok := raw[ConfigKeyLabel]; ok {
		trimmed := strings.TrimSpace(v)
		if !labelPattern.MatchString(trimmed) || strings.Contains(trimmed, "..") {
			return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyLabel, v)
		}
		cfg.Label = trimmed
		if trimmed != defaultLabel {
			nonDefaults = append(nonDefaults, ConfigKeyLabel)
		}
	}

	if v, ok := raw[ConfigKeyTarget]; ok {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || !filepath.IsAbs(trimmed) || containsControlChar(trimmed) || strings.HasPrefix(trimmed, "-") || hasTraversalSegment(trimmed) {
			return Config{}, nil, fmt.Errorf("%w: %s %q must be a clean absolute mount path", ErrInvalidConfig, ConfigKeyTarget, v)
		}
		cfg.Target = filepath.Clean(trimmed)
		if cfg.Target != defaultTarget {
			nonDefaults = append(nonDefaults, ConfigKeyTarget)
		}
	}

	if v, ok := raw[ConfigKeyDestDir]; ok {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || !filepath.IsAbs(trimmed) || containsControlChar(trimmed) || hasTraversalSegment(trimmed) {
			return Config{}, nil, fmt.Errorf("%w: %s %q must be a clean absolute path", ErrInvalidConfig, ConfigKeyDestDir, v)
		}
		cfg.DestDir = filepath.Clean(trimmed)
		if cfg.DestDir != defaultDestDir {
			nonDefaults = append(nonDefaults, ConfigKeyDestDir)
		}
	}

	if v, ok := raw[ConfigKeyMaxKeep]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 || n > maxAllowedKeep {
			return Config{}, nil, fmt.Errorf("%w: %s=%q must be an integer between 1 and %d", ErrInvalidConfig, ConfigKeyMaxKeep, v, maxAllowedKeep)
		}
		cfg.MaxKeep = n
		if n != defaultMaxKeep {
			nonDefaults = append(nonDefaults, ConfigKeyMaxKeep)
		}
	}

	if v, ok := raw[ConfigKeyZFSDataset]; ok {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			if !zfsDatasetPattern.MatchString(trimmed) || strings.Contains(trimmed, "..") || strings.Contains(trimmed, "@") {
				return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyZFSDataset, v)
			}
			cfg.ZFSDataset = trimmed
			nonDefaults = append(nonDefaults, ConfigKeyZFSDataset)
		}
	}

	return cfg, nonDefaults, nil
}

// ParseRecord parses /etc/wskit/snapshots.toml. Empty input returns an empty Record.
func ParseRecord(data []byte) (Record, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return Record{SchemaVersion: recordSchemaVersion}, nil
	}
	var rec Record
	if _, err := toml.Decode(string(data), &rec); err != nil {
		return Record{}, fmt.Errorf("%w: parse snapshots record: %w", ErrInvalidConfig, err)
	}
	if rec.SchemaVersion != 0 && rec.SchemaVersion != recordSchemaVersion {
		return Record{}, fmt.Errorf("%w: unsupported snapshots schema_version %d", ErrInvalidConfig, rec.SchemaVersion)
	}
	return rec, nil
}

// RenderRecord renders a deterministic /etc/wskit/snapshots.toml.
func RenderRecord(rec Record) []byte {
	entries := slices.Clone(rec.Entries)
	if rec.MaxKeep > 0 && len(entries) > rec.MaxKeep {
		entries = entries[len(entries)-rec.MaxKeep:]
	}
	var b strings.Builder
	b.WriteString("# Managed by wskit snapshots unit (EPC-020).\n")
	b.WriteString("schema_version = " + strconv.Itoa(recordSchemaVersion) + "\n")
	b.WriteString("backend = " + strconv.Quote(string(rec.Backend)) + "\n")
	b.WriteString("target = " + strconv.Quote(rec.Target) + "\n")
	b.WriteString("dest_dir = " + strconv.Quote(rec.DestDir) + "\n")
	b.WriteString("max_keep = " + strconv.Itoa(rec.MaxKeep) + "\n")
	for _, e := range entries {
		b.WriteString("\n[[entries]]\n")
		b.WriteString("label = " + strconv.Quote(e.Label) + "\n")
		b.WriteString("backend = " + strconv.Quote(string(e.Backend)) + "\n")
		b.WriteString("target = " + strconv.Quote(e.Target) + "\n")
		if e.Ref != "" {
			b.WriteString("ref = " + strconv.Quote(e.Ref) + "\n")
		}
		b.WriteString("status = " + strconv.Quote(string(e.Status)) + "\n")
		if e.Detail != "" {
			b.WriteString("detail = " + strconv.Quote(e.Detail) + "\n")
		}
	}
	return []byte(b.String())
}

func hasTraversalSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
