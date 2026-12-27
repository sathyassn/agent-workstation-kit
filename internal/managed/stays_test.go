package managed_test

import (
	"context"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
)

// An earlier apply wrote ownFile. The part no longer wants it, and Options.FileStays keeps it,
// as the accounts part does for the rule for polkit of an earlier version. The next apply leaves
// the file as it is, and so does the undo.
func TestAnApplyLeavesAFileThatStays(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mustApply(t, inputs(""))
	written := l.read(t, ownFile)
	all := l.want
	l.want = func(in contract.Inputs) managed.Want {
		w := all(in)
		w.Files = w.Files[1:] // without ownFile
		return w
	}
	l.stays = func(_ context.Context, path string) (string, error) {
		if path == ownFile {
			return "The file " + ownFile + " stays.", nil
		}
		return "", nil
	}
	l.mustApply(t, inputs(""))
	if got := l.read(t, ownFile); got != written {
		t.Errorf("after the apply %s = %q, want %q", ownFile, got, written)
	}
	if err := l.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if got := l.read(t, ownFile); got != written {
		t.Errorf("after the undo %s = %q, want %q", ownFile, got, written)
	}
}

// A part with Options.BlockedFails is never shown as in place while its preview would stop.
// After its apply, a person changes the machine: Want blocks, and the planner blocks a file that
// wskit did not write. VerifyCurrent fails with both reasons and Status names both. Without the
// switch, both stay as they were for every other part.
func TestAPartThatOnlyLooksFailsWhereItsPreviewStops(t *testing.T) {
	t.Parallel()
	const other = "/etc/lab.d/20-other.conf"
	const person = "A person sets the lab up first"
	for name, fails := range map[string]bool{"with the switch": true, "without it": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLab(t)
			l.blockedFails, l.paths = fails, []string{other}
			l.mustApply(t, inputs(""))
			l.write(t, other, "from somebody\n")
			all := l.want
			l.want = func(in contract.Inputs) managed.Want {
				w := all(in)
				w.Files = append(w.Files, managed.File{Path: other, Data: []byte("wanted\n")})
				w.Blocked = append(w.Blocked, person)
				return w
			}
			u := l.unit(t)
			res, err := u.VerifyCurrent(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			st, err := u.Status(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var detail string
			for _, c := range res.Checks {
				if c.Name == managed.CheckPrerequisites {
					detail = c.Detail
				}
			}
			drift := strings.Join(st.Drift, "\n")
			for _, want := range []string{person, other + " exists and wskit did not write it"} {
				if fails && (!strings.Contains(detail, want) || !strings.Contains(drift, want)) {
					t.Errorf("verify = %q, status = %q, want %q in both", detail, drift, want)
				}
			}
			if fails && res.Outcome != contract.OutcomeFailed {
				t.Errorf("outcome = %s", res.Outcome)
			}
			if !fails && (detail != "" || drift != "" || res.Outcome != contract.OutcomeVerified) {
				t.Errorf("without the switch: outcome = %s, verify = %q, status = %q", res.Outcome, detail, drift)
			}
		})
	}
}
