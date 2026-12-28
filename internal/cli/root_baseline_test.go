package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The baseline has two files. These tests cover one of them without the other.

func (l *partsLab) applyBaseline(t *testing.T) []string {
	t.Helper()
	return []string{"baseline", "apply", "--apply", "--approve-plan", l.preview(t, "baseline", "apply").ApprovalPhrase}
}

// everyVerb runs the five commands that look at the baseline. Each has to end with its
// status and say text.
func (l *partsLab) everyVerb(t *testing.T, text string) {
	t.Helper()
	for _, tc := range []struct {
		verb contract.Verb
		code contract.ExitCode
	}{
		{contract.VerbPlan, contract.ExitRefused},
		{contract.VerbApply, contract.ExitRefused},
		{contract.VerbVerify, contract.ExitFailed},
		{contract.VerbStatus, contract.ExitDriftFound},
		{contract.VerbRevert, contract.ExitRefused},
	} {
		code, shown := l.run(t, "baseline", tc.verb.String())
		if code != tc.code || !strings.Contains(shown, text) {
			t.Errorf("baseline %s = %d, want %d with %q:\n%s", tc.verb, code, tc.code, text, shown)
		}
		for _, promise := range []string{"create ", "nothing to undo", "To save it"} {
			if strings.Contains(shown, promise) {
				t.Errorf("baseline %s says %q while a file is left alone:\n%s", tc.verb, promise, shown)
			}
		}
	}
}

// The apply ends when a file is on the disk and the journal does not say so yet. The
// recovery cannot tell who made the file and leaves it. From then on every command
// names the file and the command that deletes it, not only the first.
func TestAFileThatARecoveryLeftIsNamedEveryTime(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		path    string
		changes int
		edited  bool
	}{
		"record":         {labRecordPath, 1, false},
		"edited record":  {labRecordPath, 1, true},
		"receipt":        {labReceiptPath, 2, false},
		"edited receipt": {labReceiptPath, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := newPartsLab(t)
			file := filepath.Join(lab.root, tc.path)
			lab.cutOff(t, tc.changes, lab.applyBaseline(t)...)
			// While the run is open, its command looks after the file.
			for _, verb := range []string{"verify", "status"} {
				if _, shown := lab.run(t, "baseline", verb); strings.Contains(shown, "sudo rm") {
					t.Errorf("baseline %s with an open run tells to delete a file:\n%s", verb, shown)
				}
			}
			forgetPlacement(t, lab.journal, tc.path)
			if tc.edited {
				if err := os.WriteFile(file, []byte("edited\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			content, err := os.ReadFile(file) //nolint:gosec // test file
			if err != nil {
				t.Fatal(err)
			}
			// The apply gives words, no command (A22).
			lab.want(t, contract.ExitFailed, "remove "+tc.path+", which was not there before", lab.applyBaseline(t)...)

			for range 2 {
				lab.everyVerb(t, "sudo rm "+tc.path)
			}
			if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, content) { //nolint:gosec // test file
				t.Fatalf("the file did not stay as it was: %q, %v", data, err)
			}
			// The named command leads to a clean state.
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			lab.want(t, contract.ExitDone, "This machine has no baseline.", "baseline", "status")
			lab.want(t, contract.ExitDone, "nothing to undo", "baseline", "revert")
			lab.want(t, contract.ExitDone, "applied and checked", lab.applyBaseline(t)...)
		})
	}
}

// The journal knows an earlier baseline that was undone. It then expects no file, and
// a file that is there is one that nobody needs.
func TestAFileLeftAfterAnEarlierUndoIsNamed(t *testing.T) {
	t.Parallel()
	for _, path := range []string{labRecordPath, labReceiptPath} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()
			lab := newPartsLab(t)
			lab.want(t, contract.ExitDone, "applied and checked", lab.applyBaseline(t)...)
			file := filepath.Join(lab.root, path)
			content, err := os.ReadFile(file) //nolint:gosec // test file
			if err != nil {
				t.Fatal(err)
			}
			lab.want(t, contract.ExitDone, "baseline is undone",
				"baseline", "revert", "--apply", "--approve-plan", lab.preview(t, "baseline", "revert").ApprovalPhrase)
			if err := os.WriteFile(file, content, 0o600); err != nil { //nolint:gosec // test file
				t.Fatal(err)
			}
			lab.everyVerb(t, "sudo rm "+path)
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			lab.want(t, contract.ExitDone, "applied and checked", lab.applyBaseline(t)...)
		})
	}
}

// After a finished apply the journal holds both files. Deleting the second one too
// would end every way on, so nothing tells to do that.
func TestAFileDeletedAfterTheApplyIsPutBack(t *testing.T) {
	t.Parallel()
	for _, path := range []string{labRecordPath, labReceiptPath} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()
			lab := newPartsLab(t)
			lab.want(t, contract.ExitDone, "applied and checked", lab.applyBaseline(t)...)
			file := filepath.Join(lab.root, path)
			content, err := os.ReadFile(file) //nolint:gosec // test file
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			lab.everyVerb(t, "Put it back unchanged from a backup")
			for _, verb := range []string{"plan", "status", "revert"} {
				if _, shown := lab.run(t, "baseline", verb); strings.Contains(shown, "sudo rm") {
					t.Errorf("baseline %s tells to delete the other file:\n%s", verb, shown)
				}
			}
			if err := os.WriteFile(file, content, 0o600); err != nil { //nolint:gosec // test file
				t.Fatal(err)
			}
			lab.want(t, contract.ExitDone, "baseline is undone",
				"baseline", "revert", "--apply", "--approve-plan", lab.preview(t, "baseline", "revert").ApprovalPhrase)
		})
	}
}

// An account that cannot read the record cannot tell a whole baseline from a receipt
// alone, or no baseline from a record alone.
func TestStatusSaysWhenItCannotSeeBothFiles(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root can read every file")
	}
	for name, tc := range map[string]struct {
		gone []string
		says string
	}{
		"both files":    {nil, "sees only a public receipt of "},
		"record alone":  {[]string{labReceiptPath}, "sees no public receipt"},
		"receipt alone": {[]string{labRecordPath}, "sees only a public receipt of "},
		"no file":       {[]string{labReceiptPath, labRecordPath}, "sees no public receipt"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := newPartsLab(t)
			lab.want(t, contract.ExitDone, "applied and checked", lab.applyBaseline(t)...)
			for _, path := range tc.gone {
				if err := os.Remove(filepath.Join(lab.root, path)); err != nil {
					t.Fatal(err)
				}
			}
			folder := filepath.Dir(filepath.Join(lab.root, labRecordPath))
			if err := os.Chmod(folder, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(folder, 0o700) }) //nolint:gosec // for the clean-up of the test
			lab.admin = false
			for _, args := range [][]string{{"baseline", "status"}, {"baseline", "status", "--json"}} {
				shown := lab.want(t, contract.ExitPersonMustAct, "run: sudo /opt/agent-workstation-kit/bin/wskit baseline status", args...)
				if !strings.Contains(shown, tc.says) {
					t.Errorf("status does not say %q:\n%s", tc.says, shown)
				}
				for _, claim := range []string{"was recorded", "has no baseline", "damaged"} {
					if strings.Contains(shown, claim) {
						t.Errorf("status claims %q without seeing both files:\n%s", claim, shown)
					}
				}
			}
		})
	}
}
