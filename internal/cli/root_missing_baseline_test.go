package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// Without the baseline an apply is refused, so there is no value to approve. The
// baseline itself, and a part that has nothing to do, keep their preview.
func TestPreviewNamesTheMissingBaseline(t *testing.T) {
	t.Parallel()
	const first = "sudo /opt/agent-workstation-kit/bin/wskit baseline apply"
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}})
	lab := newPartsLab(t)
	lab.command = u.change
	lab.parts.Parts[contract.UnitPackages] = packagesJourney(u, "").part(lab).connect()
	lab.parts.Parts[contract.UnitMachineIdentity] = managedPart{
		id: contract.UnitMachineIdentity, sel: planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed},
		new: func() (*managed.Unit, error) {
			return managed.New(managed.Options{
				Unit: contract.UnitMachineIdentity, Host: labHost(lab), Dir: "/var/lib/agent-workstation-kit/parts/machine-identity",
				Want: func(context.Context, contract.Inputs) (managed.Want, error) {
					return managed.Want{Skip: "This part has nothing to do here."}, nil
				},
			})
		},
	}.connect()

	if shown := lab.want(t, contract.ExitRefused, first, "packages", "apply"); strings.Contains(shown, "Approval value") {
		t.Errorf("the preview shows a value that no apply takes:\n%s", shown)
	}
	lab.want(t, contract.ExitDone, "nothing to do here", "machine-identity", "apply")
	lab.want(t, contract.ExitDone, "applied and checked", "baseline", "apply", "--apply", "--approve-plan",
		lab.preview(t, "baseline", "apply").ApprovalPhrase)

	// The baseline goes between the preview and the apply.
	phrase := lab.preview(t, "packages", "apply").ApprovalPhrase
	for _, name := range []string{labReceiptPath, labRecordPath} {
		if err := os.Remove(filepath.Join(lab.root, name)); err != nil {
			t.Fatal(err)
		}
	}
	lab.want(t, contract.ExitRefused, first, "packages", "apply", "--apply", "--approve-plan", phrase)
	if len(u.Changes()) != 0 {
		t.Errorf("the refused apply ran %q", u.Changes())
	}
}
