package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// SetIsRootForTest configures Options.isRoot in external package tests.
func SetIsRootForTest(o *Options, root bool) {
	o.isRoot = func() bool { return root }
}

func seedInternalAccountBaseline(t testing.TB, journalDir string) {
	t.Helper()
	path := filepath.Join(journalDir, BaselineRecordFile)
	if _, err := os.Stat(path); err == nil {
		return
	}
	view := contract.StateView{}
	dig, err := StateDigest(view)
	if err != nil {
		t.Fatalf("StateDigest: %v", err)
	}
	rec := contract.BaselineRecord{
		Version:     BaselineRecordVersion,
		Label:       contract.BaselineLabelPreKit,
		Scope:       contract.ScopeUser,
		CapturedAt:  time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		Coverage:    contract.BaselineCoverage(),
		StateDigest: dig,
		State:       view,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write baseline %s: %v", path, err)
	}
}
