package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/shell"
)

// An apply was cut off, a person changed a file that it had written, and the
// put-back left that file. The part never takes it for its own: every command
// names it and says why, no command shows what is in it, and the way that the
// message names works.
func TestPartsNameAFileThatAnUndoLeft(t *testing.T) {
	const reason = "it was changed after wskit wrote it"
	remark := func(wrote string) string { return wrote + "# TOKEN of somebody\n" }
	for name, tc := range map[string]struct {
		unit    contract.UnitID
		file    string
		edit    func(wrote string) string
		code    contract.ExitCode
		message []string
		after   string // the file as the person leaves it after the message, or empty when it is moved away
	}{
		"the plugins of shell": {
			contract.UnitShell, pluginsFile, remark, contract.ExitDriftFound, []string{"an earlier undo left ", "Move it away"}, "",
		},
		"the block of shell": {
			contract.UnitShell, ".zshrc", func(wrote string) string {
				return strings.Replace(wrote, shell.BlockEnd, madeUpLine+shell.BlockEnd, 1)
			}, contract.ExitDriftFound, []string{"An earlier undo left this file", "delete these lines"}, recoveryZshrc,
		},
		"the file of git-identity": {
			contract.UnitGitIdentity, gitIdentityFile, remark, contract.ExitRefused, []string{"an earlier undo left ", "Move it away"}, "",
		},
		"the block of git-identity": {
			contract.UnitGitIdentity, gitConfigFile, func(wrote string) string {
				return strings.Replace(wrote, "path = .gitconfig-wskit", "path = TOKEN", 1)
			}, contract.ExitRefused, []string{"lines 3 to 6", "An earlier undo left this file", "delete these lines"}, ownGitConfig,
		},
		"the record of workspace": {
			contract.UnitWorkspace, workspaceRecord, remark, contract.ExitRefused, []string{"an earlier undo left ", "Move it away"}, "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			part := func(verb string, more ...string) []string {
				args := append([]string{tc.unit.String(), verb}, more...)
				if tc.unit == contract.UnitGitIdentity {
					return h.withOptions(args...)
				}
				return args
			}
			apply := part("apply", "--apply")
			h.ok(t, apply...)
			h.openRun(t, tc.unit)
			h.editAfterCrash(t, tc.unit, tc.file, tc.edit(h.read(t, tc.file)))
			wants := append([]string{h.path(tc.file), reason, "wskit does not replace "}, tc.message...)
			h.unchanged(t, func() {
				texts := []string{h.fails(t, tc.code, append([]string{"wskit changed nothing"}, wants...), apply...).stderr}
				for _, args := range [][]string{part("plan"), part("apply")} {
					out := h.ok(t, args...)
					says(t, out, append([]string{"blocked: "}, wants...)...)
					texts = append(texts, out)
				}
				status := h.ok(t, tc.unit.String(), "status")
				says(t, status, "not in place", h.path(tc.file))
				verify := h.fails(t, contract.ExitFailed, nil, part("verify")...).stdout
				says(t, verify, h.path(tc.file))
				for _, text := range append(texts, status, verify) {
					for _, never := range []string{"no journal", "did not write it", "knows of no", "TOKEN"} {
						if strings.Contains(text, never) {
							t.Errorf("the text says %q:\n%s", never, text)
						}
					}
				}
			})
			if tc.after != "" {
				h.write(t, tc.file, tc.after)
			} else if err := os.Remove(h.path(tc.file)); err != nil {
				t.Fatal(err)
			}
			h.ok(t, apply...)
			says(t, h.ok(t, tc.unit.String(), "status"), "in place", "can take the changes back")
			h.ok(t, h.approved(t, []string{tc.unit.String(), "revert"})...)
			for file, want := range map[string]string{".zshrc": recoveryZshrc, pluginsFile: "(absent)", gitConfigFile: ownGitConfig, gitIdentityFile: "(absent)", workspaceRecord: "(absent)"} {
				if got := h.read(t, file); got != want {
					t.Errorf("%s after the undo = %q, want %q", file, got, want)
				}
			}
		})
	}
}

// git-identity asks for the name in the project folders too. While an undo left
// the record of them, it says so and not that the folders are known.
func TestGitPartNamesALeftRecordOfFolders(t *testing.T) {
	h := newGitHome(t)
	h.useGit(t)
	h.ok(t, applyWorkspace...)
	h.openRun(t, contract.UnitWorkspace)
	h.editAfterCrash(t, contract.UnitWorkspace, workspaceRecord, h.read(t, workspaceRecord)+"# mine\n")
	h.unchanged(t, func() {
		says(t, h.ok(t, h.withOptions("git-identity", "plan")...), "not checked in every project folder", "an earlier undo left "+h.path(workspaceRecord))
	})
}
