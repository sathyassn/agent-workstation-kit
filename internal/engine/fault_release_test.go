//go:build !faultinject

package engine

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The test binary links the release engine even before the CLI uses it.
func TestReleaseBuildHasNoFaultHook(t *testing.T) {
	t.Setenv("WSKIT_FAULT_KILL_AT", "1")
	e := &Engine{}
	configureFault(&e.opts)
	if e.opts.Fault != nil {
		t.Fatal("release engine read the injection environment")
	}
	e.opts.Fault = func(Point) { t.Fatal("release engine called a test callback") }
	e.fault(PointIntent)
}

// TestReleaseBinaryHasNoFaultHook verifies the release (!faultinject) build
// contract for internal/engine offline: `go list` selects fault_release.go
// (not fault_inject.go or _test.go files), and the compiled engine archive
// contains no fault-injection markers or test-only hook setters. Full CLI
// binary cross-build verification lives in tests/release (make go-release-check).
func TestReleaseBinaryHasNoFaultHook(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping release archive build in -short mode")
	}

	gorootCmd := exec.CommandContext(t.Context(), "go", "env", "GOROOT")
	gorootOut, err := gorootCmd.Output()
	if err != nil {
		t.Fatalf("go env GOROOT: %v", err)
	}
	goroot := strings.TrimSpace(string(gorootOut))
	goBin := filepath.Join(goroot, "bin", "go")
	offlineEnv := append(append([]string{}, os.Environ()...),
		"GOROOT="+goroot,
		"GOTOOLCHAIN=local",
		"GOPROXY=off",
		"GONOPROXY=none",
	)

	// #nosec G204,G702 -- GOROOT go binary with fixed arguments.
	listCmd := exec.CommandContext(t.Context(), goBin, "list", "-tags=", "-json", ".")
	listCmd.Env = offlineEnv
	listOut, err := listCmd.Output()
	if err != nil {
		t.Fatalf("go list -tags= -json .: %v", err)
	}
	var pkg struct {
		GoFiles        []string
		IgnoredGoFiles []string
	}
	if err := json.Unmarshal(listOut, &pkg); err != nil {
		t.Fatalf("decode go list output: %v", err)
	}
	if !slices.Contains(pkg.GoFiles, "fault_release.go") {
		t.Errorf("release GoFiles = %v, want fault_release.go", pkg.GoFiles)
	}
	if slices.Contains(pkg.GoFiles, "fault_inject.go") {
		t.Errorf("release GoFiles unexpectedly includes fault_inject.go: %v", pkg.GoFiles)
	}
	if !slices.Contains(pkg.IgnoredGoFiles, "fault_inject.go") {
		t.Errorf("release IgnoredGoFiles = %v, want fault_inject.go", pkg.IgnoredGoFiles)
	}
	if slices.Contains(pkg.GoFiles, "export_test.go") {
		t.Errorf("release GoFiles unexpectedly includes export_test.go: %v", pkg.GoFiles)
	}

	archivePath := filepath.Join(t.TempDir(), "engine.a")
	// #nosec G204,G702 -- GOROOT go binary with fixed package and temp output path.
	buildCmd := exec.CommandContext(t.Context(), goBin, "build", "-tags=", "-buildmode=archive", "-o", archivePath, ".")
	buildCmd.Env = offlineEnv
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build engine.a: %v\n%s", err, out)
	}
	data, err := os.ReadFile(archivePath) //nolint:gosec // output in this test's temporary folder
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{
		"WSKIT_FAULT_KILL_AT",
		"internal/engine.defaultFault",
		"internal/engine.parseKillAt",
		"SetPointHookForTest",
	} {
		if bytes.Contains(data, []byte(marker)) {
			t.Errorf("engine.a contains %q", marker)
		}
	}
}
