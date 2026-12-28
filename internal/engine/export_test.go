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

// SetFailSyncForTest makes the sync of a folder fail when fail says so.
func SetFailSyncForTest(o *Options, fail func(dir string) error) { o.failSync = fail }

// SetAfterWriteForTest calls after each time that the engine put a file or a
// folder in place, in the journal and outside it.
func SetAfterWriteForTest(o *Options, after func()) {
	o.traceFn = func(op, _, _ string) {
		if op == traceEntry {
			after()
		}
	}
}

// SetEngineAfterWriteForTest is SetAfterWriteForTest for an engine that is open.
func SetEngineAfterWriteForTest(e *Engine, after func()) { SetAfterWriteForTest(&e.opts, after) }

// SetHostPackageDBPrefixesForTest replaces the host package-DB roots that New
// walks when Root is empty, so an external test never scans the real host.
func SetHostPackageDBPrefixesForTest(o *Options, prefixes []string) {
	o.hostPackageDBPrefixes = prefixes
}

// SetEngineIsRootForTest changes the effective-root answer of an engine that
// New has already built. The startup package-database scan has then run with
// the test process's real privileges, so a test that is not UID 0 does not
// fail closed on host directories it cannot read (such as Ubuntu's 0700
// /var/lib/apt/lists/partial), while later admission checks see the simulated
// root process.
func SetEngineIsRootForTest(e *Engine, root bool) {
	e.opts.isRoot = func() bool { return root }
}

// seedInternalRootBaseline writes a verified root baseline receipt under
// baseDir and returns its folder for Options.PublicExportDir.
func seedInternalRootBaseline(t testing.TB, baseDir string) string {
	t.Helper()
	dig, err := StateDigest(contract.StateView{})
	if err != nil {
		t.Fatalf("StateDigest: %v", err)
	}
	data, err := json.MarshalIndent(contract.BaselineReceiptExport{
		Version:     BaselineRecordVersion,
		Unit:        contract.UnitBaseline,
		Label:       contract.BaselineLabelPreKit,
		StateDigest: dig,
		CapturedAt:  time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		Outcome:     contract.OutcomeVerified,
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal root baseline receipt: %v", err)
	}
	dir := filepath.Join(baseDir, "public")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, BaselineReceiptFile), append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write root baseline receipt: %v", err)
	}
	return dir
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
