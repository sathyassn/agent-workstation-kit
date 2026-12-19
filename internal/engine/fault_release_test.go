//go:build !faultinject

package engine

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const FaultInjectionEnabledForTest = false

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

func TestReleaseBinaryHasNoFaultHook(t *testing.T) {
	for _, target := range []struct {
		name string
		args []string
	}{
		{"wskit", []string{"../../cmd/wskit"}},
		// The CLI does not link the engine yet. Build its production
		// archive too, so this test exercises the engine's file selection.
		{"engine.a", []string{"-buildmode=archive", "."}},
	} {
		path := filepath.Join(t.TempDir(), target.name)
		args := append([]string{"build", "-tags=", "-o", path}, target.args...)
		// #nosec G204,G702 -- targets are fixed packages and output stays in a temporary folder.
		cmd := exec.CommandContext(t.Context(), "go", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", target.name, err, out)
		}
		data, err := os.ReadFile(path) //nolint:gosec // output in this test's temporary folder
		if err != nil {
			t.Fatal(err)
		}
		for _, marker := range []string{"WSKIT_FAULT_KILL_AT", "internal/engine.defaultFault"} {
			if bytes.Contains(data, []byte(marker)) {
				t.Errorf("%s contains %q", target.name, marker)
			}
		}
	}
}
