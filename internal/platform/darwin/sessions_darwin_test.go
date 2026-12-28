package darwin_test

import (
	"os"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

// The real list of this Mac has this test with the identity that the inspector
// gives it.
func TestRunningHasThisProcess(t *testing.T) {
	t.Parallel()
	self, err := darwin.NewProcessInspector().Self(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	all, err := darwin.ConnectionReader{}.Running(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range all {
		if p.PID != self.PID {
			continue
		}
		if p.ProcessIdentity != self || p.Parent != os.Getppid() || p.UID != os.Geteuid() || p.Name == "" || p.Started <= 0 {
			t.Errorf("this process = %+v, want %+v", p, self)
		}
		return
	}
	t.Errorf("process %d is not among %d", self.PID, len(all))
}
