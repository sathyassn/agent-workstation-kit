package cli

import (
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// After a cut, the record of a part can say that everything is there. Only the
// journal knows that the apply never ended.
func TestEveryPartNamesACutRun(t *testing.T) {
	t.Parallel()
	u := newUbuntuPrograms(t, platformtest.AptState{Installed: map[string]string{"bash": "5.3-1"}})
	lab, _ := packagesJourney(u, "").lab(t)
	approved := func() []string {
		return []string{"packages", "apply", "--apply", "--approve-plan", lab.preview(t, "packages", "apply").ApprovalPhrase}
	}
	lab.cutOff(t, 1, approved()...)
	for _, part := range []string{"packages", "baseline"} {
		for verb, code := range map[string]contract.ExitCode{"status": contract.ExitDriftFound, "verify": contract.ExitFailed} {
			shown := lab.want(t, code, "The apply of packages was interrupted", part, verb)
			if strings.Count(shown, "sudo /opt/agent-workstation-kit/bin/wskit packages apply") != 1 {
				t.Errorf("%s %s does not name the way on once:\n%s", part, verb, shown)
			}
		}
	}
	lab.want(t, contract.ExitDone, "is closed", approved()...)
	lab.want(t, contract.ExitDone, "packages is not applied", "packages", "status")
	lab.want(t, contract.ExitDone, "is applied and checked", approved()...)
	lab.want(t, contract.ExitDone, "packages is applied", "packages", "status")
}
