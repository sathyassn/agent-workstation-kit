package shell_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/shell"
)

// The block in the ~/.zshrc of a person sets nothing about the history: an own
// HISTFILE stays, and without one zsh keeps its own. A ~/.zshrc that wskit makes uses
// ~/.zsh_history when it is there, and its own file only without it. A zsh started
// with the planned file says where its history goes.
func TestTheHistoryStaysWhereItIs(t *testing.T) {
	t.Parallel()
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed on test host")
	}
	osName := "linux"
	if runtime.GOOS == "darwin" {
		osName = "macos"
	}
	for name, tc := range map[string]struct {
		zshrc   string // empty: no ~/.zshrc
		history bool   // a ~/.zsh_history is there
		pre     string // what a file read before ~/.zshrc set
		want    string // HISTFILE below the home folder; empty: not set
		size    string // HISTSIZE afterwards; 30 is the default of zsh -f
		note    string
	}{
		"an own ~/.zshrc with its HISTFILE":  {zshrc: "HISTFILE=\"$HOME/mine\"\n", want: "mine", size: "30", note: "sets nothing about the history"},
		"an own ~/.zshrc without":            {zshrc: "alias ll='ls -l'\n", history: true, size: "30", note: "sets nothing about the history"},
		"a new one with ~/.zsh_history":      {history: true, want: ".zsh_history", size: "50000", note: "is a file of wskit"},
		"a new one without":                  {want: ".zsh_history.desktop", size: "50000", note: "is a file of wskit"},
		"a new one after the system default": {pre: `HISTFILE="$HOME/.zsh_history"; HISTSIZE=1000; `, want: ".zsh_history.desktop", size: "50000", note: "is a file of wskit"},
		"a new one after an own HISTFILE":    {pre: `HISTFILE="$HOME/set-before"; HISTSIZE=99999; `, want: "set-before", size: "99999", note: "is a file of wskit"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			zshrc := filepath.Join(home, shell.ZshrcFilename)
			if tc.zshrc != "" {
				writeFileT(t, zshrc, tc.zshrc)
			}
			if tc.history {
				writeFileT(t, filepath.Join(home, ".zsh_history"), ": 1:0;echo old\n")
			}
			u := shell.New(shell.NewOSHost(osName, home))
			p, err := u.Plan(context.Background(), contract.Inputs{Platform: contract.PlatformFacts{OS: osName}})
			if err != nil {
				t.Fatal(err)
			}
			notes, err := u.Notes(context.Background(), p)
			if err != nil || len(notes) != 1 || !strings.Contains(notes[0], tc.note) {
				t.Fatalf("notes %q, %v, want one with %q", notes, err, tc.note)
			}
			// The file that the plan writes.
			body, err := shell.RenderBlockBody(shell.PromptDefault)
			if tc.zshrc == "" {
				body, err = shell.RenderTemplateBody(shell.PromptDefault)
			}
			if err != nil {
				t.Fatal(err)
			}
			after, err := shell.ApplyManagedBlock(tc.zshrc, contract.ManagedBlock{ID: shell.BlockID, Begin: shell.BlockBegin, End: shell.BlockEnd, Body: body})
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte(after))
			if p.Changes[0].Target != zshrc || string(p.Changes[0].After) != hex.EncodeToString(sum[:]) {
				t.Fatalf("the plan writes another %s: %+v", zshrc, p.Changes[0])
			}
			if tc.zshrc != "" {
				for _, word := range []string{"HISTFILE", "HISTSIZE", "SAVEHIST", "HIST_"} {
					if strings.Contains(body, word) {
						t.Fatalf("the block in the file of a person names %s", word)
					}
				}
			}
			writeFileT(t, zshrc, after)

			// zsh -f reads no startup file of the machine, so HISTFILE is unset first.
			cmd := exec.CommandContext(t.Context(), zsh, "-f", "-i", "-c", tc.pre+`source "$1"; print -r -- "${HISTFILE:-}|$options[histignorealldups]|$HISTSIZE"`, "zsh", zshrc) // #nosec G204 -- test shell
			cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TERM=dumb"}
			cmd.Stdin = strings.NewReader("")
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("zsh: %v", err)
			}
			want := ""
			if tc.want != "" {
				want = filepath.Join(home, tc.want)
			}
			dups := "off"
			if tc.want == ".zsh_history.desktop" {
				dups = "on"
			}
			if got := strings.TrimSpace(lastLine(string(out))); got != want+"|"+dups+"|"+tc.size {
				t.Fatalf("HISTFILE|histignorealldups|HISTSIZE = %q, want %q", got, want+"|"+dups+"|"+tc.size)
			}
		})
	}
}

// An update of the block of earlier versions names the history file that it used and
// says that the file stays where it is.
func TestThePreviewNamesTheEarlierHistoryFile(t *testing.T) {
	t.Parallel()
	osName := "linux"
	if runtime.GOOS == "darwin" {
		osName = "macos"
	}
	bodies, err := shell.KnownBodies(shell.PromptDefault)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	writeFileT(t, filepath.Join(home, shell.ZshrcFilename), "alias ll='ls -l'\n"+shell.BlockBegin+"\n"+bodies[2]+shell.BlockEnd+"\n")
	u := shell.New(shell.NewOSHost(osName, home))
	p, err := u.Plan(context.Background(), contract.Inputs{Platform: contract.PlatformFacts{OS: osName}})
	if err != nil {
		t.Fatal(err)
	}
	notes, err := u.Notes(context.Background(), p)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "sets nothing about the history") ||
		!strings.Contains(notes[0], "~/.zsh_history.desktop") || !strings.Contains(notes[0], "stays where it is") ||
		!strings.Contains(notes[0], "zsh saves no history: add HISTFILE=~/.zsh_history and SAVEHIST=10000.") || strings.Contains(notes[0], "new entries go") {
		t.Fatalf("notes %q, %v", notes, err)
	}
}

func writeFileT(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return lines[len(lines)-1]
}
