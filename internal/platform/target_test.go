package platform

import (
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func TestLinuxTargetFacts(t *testing.T) {
	t.Parallel()
	const release = "NAME=\"Ubuntu\"\nID=ubuntu\nVERSION_ID=\"24.04\"\n"
	id, err := linuxID(release)
	if err != nil || id != "ubuntu-24.04" {
		t.Fatalf("linuxID = %q, %v", id, err)
	}
	for _, chassis := range []string{"8", "9", "10", "14", "30", "31", "32", ""} {
		if got := linuxFormFactor(chassis); got != contract.FormFactorPortable {
			t.Errorf("chassis %q = %s, want portable", chassis, got)
		}
	}
	for _, chassis := range []string{"3", "13", "23", "35"} {
		if got := linuxFormFactor(chassis); got != contract.FormFactorFixed {
			t.Errorf("chassis %q = %s, want fixed", chassis, got)
		}
	}
}
