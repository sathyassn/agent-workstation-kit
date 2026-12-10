package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestReleaseBuildExcludesFaultInject verifies TSK-042 AC-4: default release
// builds of cmd/wskit and cmd/agentctl never link the faultinject build tag's
// kill-hook symbols or environment trigger, while a -tags faultinject compile
// of internal/engine does include them (positive control).
func TestReleaseBuildExcludesFaultInject(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	// Positive control: a -tags faultinject test binary for internal/engine must
	// contain parseKillAt so our symbol check cannot pass vacuously.
	fiBin := filepath.Join(dir, "engine.faultinject.test")
	cmd := exec.CommandContext(t.Context(), "go", "test", "-c", "-tags", "faultinject", "-o", fiBin, "./internal/engine") //nolint:gosec // fixed go toolchain invocation in test
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build faultinject positive control: %v\n%s", err, out)
	}
	nmFI := exec.CommandContext(t.Context(), "go", "tool", "nm", fiBin) //nolint:gosec // fixed go tool nm invocation on temp binary
	nmFI.Dir = repoRoot
	fiSyms, err := nmFI.CombinedOutput()
	if err != nil {
		t.Fatalf("go tool nm faultinject control: %v\n%s", err, fiSyms)
	}
	if !strings.Contains(string(fiSyms), "parseKillAt") {
		t.Fatalf("positive control missing parseKillAt symbol in -tags faultinject build")
	}

	// Untagged internal/engine build must exclude faultinject symbols even
	// before cmd/wskit links internal/engine.
	engDefaultBin := filepath.Join(dir, "engine.default.test")
	engDefault := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", engDefaultBin, "./internal/engine") //nolint:gosec // fixed go toolchain invocation in test
	engDefault.Dir = repoRoot
	if out, err := engDefault.CombinedOutput(); err != nil {
		t.Fatalf("build untagged internal/engine: %v\n%s", err, out)
	}
	nmDef := exec.CommandContext(t.Context(), "go", "tool", "nm", engDefaultBin) //nolint:gosec // fixed go tool nm invocation on temp binary
	nmDef.Dir = repoRoot
	defSyms, err := nmDef.CombinedOutput()
	if err != nil {
		t.Fatalf("go tool nm untagged internal/engine: %v\n%s", err, defSyms)
	}
	for _, forbidden := range []string{"parseKillAt", "EnvFaultKillAt"} {
		if strings.Contains(string(defSyms), forbidden) {
			t.Errorf("untagged internal/engine build unexpectedly contains faultinject symbol %q", forbidden)
		}
	}

	// Release binaries built without -tags faultinject must exclude both the
	// symbol and the WSKIT_FAULT_KILL_AT trigger string.
	for _, pkg := range []string{"./cmd/wskit", "./cmd/agentctl"} {
		name := filepath.Base(pkg)
		outBin := filepath.Join(dir, name)
		build := exec.CommandContext(t.Context(), "go", "build", "-o", outBin, pkg) //nolint:gosec // fixed go build invocation in test
		build.Dir = repoRoot
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build release %s: %v\n%s", pkg, err, out)
		}
		nm := exec.CommandContext(t.Context(), "go", "tool", "nm", outBin) //nolint:gosec // fixed go tool nm invocation on temp binary
		nm.Dir = repoRoot
		syms, err := nm.CombinedOutput()
		if err != nil {
			t.Fatalf("go tool nm %s: %v\n%s", pkg, err, syms)
		}
		for _, forbidden := range []string{"parseKillAt", "EnvFaultKillAt"} {
			if strings.Contains(string(syms), forbidden) {
				t.Errorf("release binary %s unexpectedly contains faultinject symbol %q", name, forbidden)
			}
		}
		raw, err := os.ReadFile(outBin) //nolint:gosec // reading temp binary just built by this test
		if err != nil {
			t.Fatalf("read release binary %s: %v", name, err)
		}
		if bytes.Contains(raw, []byte("WSKIT_FAULT_KILL_AT")) {
			t.Errorf("release binary %s unexpectedly embeds WSKIT_FAULT_KILL_AT", name)
		}
	}
}
