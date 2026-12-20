package enginetest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// RootBaselineReceiptDir returns a new test folder holding a verified pre-kit
// root baseline receipt, for use as engine.Options.PublicExportDir. Root units
// fail closed without one, so tests that apply a root unit through the engine
// pass this folder instead of weakening the baseline gate.
func RootBaselineReceiptDir(t testing.TB) string {
	t.Helper()
	if !testing.Testing() {
		panic("enginetest.RootBaselineReceiptDir may only be called under go test")
	}
	dir := t.TempDir()
	digest, err := engine.StateDigest(contract.StateView{})
	if err != nil {
		t.Fatalf("state digest: %v", err)
	}
	rec := contract.BaselineReceiptExport{
		Version:     engine.BaselineRecordVersion,
		Unit:        contract.UnitBaseline,
		Label:       contract.BaselineLabelPreKit,
		StateDigest: digest,
		CapturedAt:  time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		Outcome:     contract.OutcomeVerified,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatalf("marshal root baseline receipt: %v", err)
	}
	path := filepath.Join(dir, engine.BaselineReceiptFile)
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write root baseline receipt %s: %v", path, err)
	}
	return dir
}
