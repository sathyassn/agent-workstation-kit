package enginetest_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestNewRootEngineRejectsMissingScopeOrRoot(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	journalDir := filepath.Join(dir, "journal")
	fsRoot := filepath.Join(dir, "fsroot")
	for _, d := range []string{journalDir, fsRoot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	table := platformtest.NewProcessTable("boot-enginetest")
	base := engine.Options{
		JournalDir:  journalDir,
		HostLock:    filepath.Join(dir, "host.lock"),
		Containment: platformtest.NewContainment(table),
		Inspector:   table.Inspector(table.Spawn()),
	}

	userOpts := base
	userOpts.Scope = contract.ScopeUser
	userOpts.Root = fsRoot
	if _, err := enginetest.NewRootEngine(t, userOpts); !errors.Is(err, engine.ErrInvalidOptions) {
		t.Fatalf("ScopeUser got %v, want ErrInvalidOptions", err)
	}

	noRootOpts := base
	noRootOpts.Scope = contract.ScopeRoot
	if _, err := enginetest.NewRootEngine(t, noRootOpts); !errors.Is(err, engine.ErrInvalidOptions) {
		t.Fatalf("empty Root got %v, want ErrInvalidOptions", err)
	}

	validOpts := base
	validOpts.Scope = contract.ScopeRoot
	validOpts.Root = fsRoot
	validOpts.PublicExportDir = enginetest.SeedPublicBaselineReceipt(t, dir)
	eng, err := enginetest.NewRootEngine(t, validOpts)
	if err != nil {
		t.Fatalf("valid ScopeRoot with Root failed: %v", err)
	}
	if err := eng.CheckBaselineGate(contract.UnitSSH, contract.ScopeRoot); err != nil {
		t.Fatalf("CheckBaselineGate after SeedPublicBaselineReceipt: %v", err)
	}
}
