package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// ruleLooseFolders is the rule that nobody else can change the journal of an
// account or a folder above it.
const ruleLooseFolders = "journal-below-closed-folders"

// plainPath is a path that a shell takes as it is.
var plainPath = regexp.MustCompile(`^[A-Za-z0-9/._+@%:,=-]+$`)

// unsafeFolders says why the engine would refuse a journal at dir because of a
// folder at or above it, and how a person changes that. It is empty when nothing
// stands in the way. dir does not have to exist. It only reads.
func unsafeFolders(dir string) string {
	there := filepath.Clean(dir)
	var missing []string // the names below there
	for there != "/" {
		if _, err := os.Lstat(there); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		missing = slices.Insert(missing, 0, filepath.Base(there))
		there = filepath.Dir(there)
	}
	if resolved, err := filepath.EvalSymlinks(there); err == nil {
		there = resolved
	}
	loose := platform.LooseFolders(there)
	if len(loose) == 0 {
		if err := platform.CheckTrustedAncestors(there); err != nil {
			return "wskit keeps its journal below a folder that is not safe for it: " + err.Error()
		}
		return ""
	}
	who, right := "the group of these folders", "g-w"
	if len(loose) == 1 {
		who = "the group of this folder"
	}
	if slices.ContainsFunc(loose, func(f platform.LooseFolder) bool { return f.Everybody }) {
		who, right = "everybody", "go-w"
	}
	var paths []string
	for _, f := range loose {
		paths = append(paths, shellWord(f.Path))
	}
	text := who + " can write there and could replace the journal of wskit below it. "
	first := ""
	// wskit makes its own folder closed. Another program can make the folders above it
	// before, and leaves them open like the ones that are there: mise does with
	// ~/.local/state.
	if own := slices.Index(missing, kitFolderName); own > 0 {
		for i := range own {
			paths = append(paths, shellWord(filepath.Join(there, filepath.Join(missing[:i+1]...))))
		}
		last := paths[len(paths)-1]
		text += last + " is not there yet. Another program can make it first, and open in the same way, so this command makes it. "
		first = "mkdir -p " + last + " && "
	}
	return text + "Take that right away first: " + first + "chmod " + right + " " + strings.Join(paths, " ")
}

// shellWord quotes a path that a shell would not take as it is.
func shellWord(path string) string {
	if plainPath.MatchString(path) {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// refuseLooseFolders refuses a change whose journal j is not safe.
func refuseLooseFolders(j recoveryJournal) error {
	if reason := unsafeFolders(j.dir); reason != "" {
		return NewRefusal(ruleLooseFolders, fmt.Errorf("%s did not start, and wskit changed nothing: %s", j.unit, reason))
	}
	return nil
}

// warnLooseFolders adds to a preview without a list of blockers that the change
// cannot start yet.
func warnLooseFolders(cmd *cobra.Command, dir string) {
	if reason := unsafeFolders(dir); reason != "" {
		cmd.PrintErrln("With --" + flagApply + " this cannot start yet: " + reason)
	}
}
