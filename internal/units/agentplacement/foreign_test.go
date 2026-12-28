package agentplacement

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// The engine asks for differences under its lock. A block, a wrapper or a launcher
// that no journal knows stops the apply there too.
func TestStatusNamesWhatNoJournalKnows(t *testing.T) {
	const line = "export TOKEN=made-up-value-1234\n"
	zsh := func(u *Unit) string {
		return blockBegin + "\n" + hookBody(shellZsh, u.wrapper()) + blockEnd
	}
	for name, tc := range map[string]struct {
		os, file string
		text     func(u *Unit) string
		want     string // empty when the apply goes on
	}{
		"a block with a line of a person": {linuxOS, ".zshrc", func(*Unit) string { return userZshrc + blockBegin + "\n" + line + blockEnd + "\n" }, "in lines "},
		"a block with one line more":      {linuxOS, ".zshrc", func(u *Unit) string { return strings.Replace(zsh(u), blockEnd, line+blockEnd, 1) }, "in lines 1 to "},
		"the block of the kit":            {linuxOS, ".zshrc", func(u *Unit) string { return zsh(u) + "\n" + userZshrc }, ""},
		"the block without a last break":  {linuxOS, ".zshrc", zsh, ""},
		"another wrapper":                 {linuxOS, ".local/bin/" + WrapperName, func(*Unit) string { return line }, "does not replace it"},
		"a launcher on a Mac":             {darwinOS, "Library/LaunchAgents/wskit.agent-placement.editor.plist", func(*Unit) string { return line }, "does not remove it"},
	} {
		t.Run(name, func(t *testing.T) {
			home, e := setupEngine(t)
			u := newUnit(t, Options{Home: home, OS: tc.os, Topology: contract.TopologySeparate})
			path := filepath.Join(home, tc.file)
			must(t, os.MkdirAll(filepath.Dir(path), 0o700))
			write(t, path, tc.text(u))
			status, err := u.StatusWithJournal(t.Context(), nil, nil)
			must(t, err)
			got := strings.Join(status.Drift, "; ")
			// An undo left the file: the text says so, and stops the same cases.
			status, err = u.StatusWithJournal(t.Context(), nil, []string{path})
			must(t, err)
			left := strings.Join(status.Drift, "; ")
			if (left == "") != (tc.want == "") || !strings.Contains(left, tc.want) || strings.Contains(left, "TOKEN") || strings.Contains(left, "no journal") {
				t.Fatalf("differences of a file that an undo left = %q, want %q and no word about an unknown file", left, tc.want)
			}
			if tc.want != "" && (!strings.Contains(left, path) || !strings.Contains(left, "n earlier undo left") || !strings.Contains(left, "changed after wskit wrote it")) {
				t.Fatalf("differences of a file that an undo left = %q, want %s and the reason", left, path)
			}
			if tc.want == "" {
				if got != "" {
					t.Fatalf("differences = %q, want none", got)
				}
				run(t, e, u, plan(t, e, u, contract.TopologySeparate))
				return
			}
			if !strings.Contains(got, path) || !strings.Contains(got, tc.want) || strings.Contains(got, "TOKEN") {
				t.Fatalf("differences = %q, want %s and %q", got, path, tc.want)
			}
			if e.e == nil {
				return // only the engine asks for the status
			}
			if err := e.apply(u, plan(t, e, u, contract.TopologySeparate)); err == nil {
				t.Fatal("the apply went on")
			}
			assertFile(t, path, tc.text(u))
		})
	}
}

// The block of 1.0.0-alpha.1 did not try the wrapper, the two blocks after it lost or
// passed on the command of a shell, and the next one started zsh -ie again without -e.
// This version still knows each of them as a
// block of the kit: with the journal of the earlier apply, and lines of the person
// beside the block, an update replaces it and an undo takes it out.
func TestTheEarlierBlockIsStillOurs(t *testing.T) {
	const later = "alias later=true\n"
	for name, path := range map[string]string{"zsh": ".zshrc", "bash": ".bashrc"} {
		kind := map[string]shellKind{"zsh": shellZsh, "bash": shellBash}[name]
		for version := 1; version <= 4; version++ {
			t.Run(name+strconv.Itoa(version), func(t *testing.T) {
				earlierBlockIsOurs(t, kind, path, version, later)
			})
		}
	}
}

func earlierBlockIsOurs(t *testing.T, kind shellKind, path string, version int, later string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	u := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySeparate})
	file := filepath.Join(home, path)
	bodies := hookBodies(kind, u.wrapper())
	earlier := string(render(bodies[version], false))
	if earlier == string(render(bodies[0], false)) || (version == 1) != !strings.Contains(earlier, triedWord) {
		t.Fatal("the blocks are not the earlier ones and the present one")
	}
	applied := earlier + userZshrc
	last := &contract.Receipt{Changes: []contract.AppliedChange{{Change: contract.Change{
		Target: file, Action: contract.ActionReplace, Before: digest([]byte(userZshrc)), After: digest([]byte(applied)),
	}}}}
	write(t, file, applied+later)
	for _, journal := range []*contract.Receipt{last, nil} {
		status, err := u.StatusWithJournal(t.Context(), journal, nil)
		must(t, err)
		if len(status.Drift) != 0 {
			t.Fatalf("differences = %q, want none", status.Drift)
		}
	}
	got, err := revertBlock([]byte(applied+later), []byte(userZshrc), bodies, digest([]byte(applied)), true)
	must(t, err)
	if string(got) != userZshrc+later {
		t.Fatalf("after the undo: %q", got)
	}
}

// A later version can write other contents. With its journal the apply goes on.
func TestAnUpdateReplacesWhatTheJournalKnows(t *testing.T) {
	home, e := setupEngine(t)
	write(t, filepath.Join(home, ".zshrc"), userZshrc)
	earlier := linux.DefaultWrapperPaths()
	earlier.SystemdRun = "/usr/local/bin/systemd-run"
	first := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySeparate, LinuxWrapper: &earlier})
	run(t, e, first, plan(t, e, first, contract.TopologySeparate))
	assertFile(t, first.wrapper(), string(linux.RenderShellWrapper(earlier)))

	now := newUnit(t, Options{Home: home, OS: linuxOS, Topology: contract.TopologySeparate})
	run(t, e, now, plan(t, e, now, contract.TopologySeparate))
	assertFile(t, now.wrapper(), string(linux.RenderShellWrapper(linux.DefaultWrapperPaths())))
}
