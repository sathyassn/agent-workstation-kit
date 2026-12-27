package packages

import (
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Only a machine that takes incoming access gets the SSH server. Nobody guesses it.
func TestWhoGetsAnSSHServer(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{"on": true, "true": true, "off": false, "false": false} {
		got, problem, err := wanted(contract.Inputs{Config: map[contract.ConfigKey]string{KeyRemoteAccess: text}})
		if err != nil || problem != "" || slices.Contains(got, linux.AptPackage{Name: sshServer}) != want {
			t.Errorf("%q: %v, %q, %v, want the SSH server = %t", text, got, problem, err, want)
		}
	}
	for _, text := range []string{"", "no", "yes", "0"} {
		got, problem, err := wanted(contract.Inputs{Config: map[contract.ConfigKey]string{KeyRemoteAccess: text}})
		if err != nil || len(got) != 0 || !strings.Contains(problem, string(KeyRemoteAccess)) {
			t.Errorf("%q: %v, %q, %v, want a refusal", text, got, problem, err)
		}
	}
}
