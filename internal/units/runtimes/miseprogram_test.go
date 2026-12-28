package runtimes_test

import (
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// The real installer starts from its unpacked copy and finds its list of versions.
// Without --apply it downloads nothing. It works only on Linux and says so elsewhere.
func TestPlanMiseAsksTheRealInstaller(t *testing.T) {
	t.Parallel()
	const python = "/usr/bin/python3"
	if _, err := os.Stat(python); err != nil {
		t.Skip("this system has no " + python)
	}
	if os.Geteuid() == 0 {
		t.Skip("the installer refuses root")
	}
	home := t.TempDir()
	host := runtimes.NewOSHost("linux", home, runtimes.WithMiseSource(runtimes.MiseSource{
		Look: func(string) (string, error) { return "", os.ErrNotExist },
	}))
	got, err := host.PlanMise(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "linux" {
		if got.Version != "" || !strings.Contains(got.Blocked, "the installer of the kit stopped") {
			t.Errorf("the installer says %+v", got)
		}
		return
	}
	if got.Version != "2026.12.7" && !strings.Contains(got.Blocked, "mise already exists elsewhere on PATH") {
		t.Errorf("the installer says %+v", got)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("the preview made %v, %v", entries, err)
	}
}
