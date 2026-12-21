// Package enginetest provides test-only helpers for exercising root-scoped
// engine transactions (StageRootPlan, ApplyRoot, Resume) from external unit
// test packages without running `go test` as UID 0.
package enginetest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/internal/testroot"
)

// SeedPublicBaselineReceipt writes a valid non-secret root baseline receipt
// under a "public" subdirectory of baseDir (if not already present) and
// returns that public export directory path for engine.Options.PublicExportDir
// in unit tests.
func SeedPublicBaselineReceipt(t testing.TB, baseDir string) string {
	t.Helper()
	if !testing.Testing() {
		panic("enginetest.SeedPublicBaselineReceipt may only be called under go test")
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		t.Fatalf("open root %s: %v", baseDir, err)
	}
	defer func() { _ = root.Close() }()
	if err := root.MkdirAll("public", 0o750); err != nil {
		t.Fatalf("mkdir public under %s: %v", baseDir, err)
	}
	relPath := filepath.Join("public", engine.BaselineReceiptFile)
	if _, err := root.Stat(relPath); err == nil {
		return filepath.Join(baseDir, "public")
	}
	dig, err := engine.StateDigest(contract.StateView{})
	if err != nil {
		t.Fatalf("StateDigest: %v", err)
	}
	rec := contract.BaselineReceiptExport{
		Version:     engine.BaselineRecordVersion,
		Unit:        contract.UnitBaseline,
		Label:       contract.BaselineLabelPreKit,
		StateDigest: dig,
		CapturedAt:  time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		Outcome:     contract.OutcomeVerified,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatalf("marshal public receipt: %v", err)
	}
	if err := root.WriteFile(relPath, append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write public receipt %s: %v", filepath.Join(baseDir, relPath), err)
	}
	return filepath.Join(baseDir, "public")
}

// SeedAccountBaseline writes a valid account baseline into journalDir, creating
// the private folder if needed, so a test can apply a user-scope unit through
// an engine it does not build itself.
func SeedAccountBaseline(t testing.TB, journalDir string) {
	t.Helper()
	if !testing.Testing() {
		panic("enginetest.SeedAccountBaseline may only be called under go test")
	}
	if err := os.MkdirAll(journalDir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", journalDir, err)
	}
	digest, err := engine.StateDigest(contract.StateView{})
	if err != nil {
		t.Fatalf("StateDigest: %v", err)
	}
	data, err := json.MarshalIndent(contract.BaselineRecord{
		Version:     engine.BaselineRecordVersion,
		Label:       contract.BaselineLabelPreKit,
		Scope:       contract.ScopeUser,
		CapturedAt:  time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		Coverage:    contract.BaselineCoverage(),
		StateDigest: digest,
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal account baseline: %v", err)
	}
	path := filepath.Join(journalDir, engine.BaselineRecordFile)
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write account baseline %s: %v", path, err)
	}
}

// NewRootEngine constructs a ScopeRoot engine rooted under opts.Root that
// simulates effective root privileges for unit tests. It does not bypass root
// approval: direct Apply still fails with engine.ErrRootApprovalRequired, and
// callers must stage plans with StageRootPlan and apply them with ApplyRoot
// using engine.ApprovalPhrase(plan.Digest).
func NewRootEngine(t testing.TB, opts engine.Options) (*engine.Engine, error) {
	t.Helper()
	if !testing.Testing() {
		panic("enginetest.NewRootEngine may only be called under go test")
	}
	if opts.Scope != contract.ScopeRoot {
		return nil, fmt.Errorf("%w: enginetest.NewRootEngine requires ScopeRoot", engine.ErrInvalidOptions)
	}
	if opts.Root == "" {
		return nil, fmt.Errorf("%w: enginetest.NewRootEngine requires opts.Root", engine.ErrInvalidOptions)
	}
	eng, err := engine.NewWithSimulatedRoot(opts, testroot.NewToken())
	if err != nil {
		return nil, fmt.Errorf("new simulated-root engine: %w", err)
	}
	return eng, nil
}
