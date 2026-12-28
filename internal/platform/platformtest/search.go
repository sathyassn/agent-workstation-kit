package platformtest

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	mdutilBin = "/usr/bin/mdutil"
	mdfindBin = "/usr/bin/mdfind"
)

// SearchState is the made-up search of a Mac for SearchRunner.
type SearchState struct {
	// Lists holds the entries of the list Search Privacy, by volume. A volume
	// without a key has an empty list.
	Lists map[string][]string
	// ListKey is the name of the list in the settings file; empty is the name
	// that macOS uses now.
	ListKey string
	// CutOff leaves out the last line of the settings file.
	CutOff bool
	// Off names the volumes without a search index.
	Off map[string]bool
	// Files is how many files the search finds, by folder.
	Files map[string]int
	// NotRoot makes mdutil refuse the list, as it does without administrator
	// rights.
	NotRoot bool
	// Garbled makes mdutil return something that is no settings file.
	Garbled bool
	// NoAnswer makes mdfind fail.
	NoAnswer bool
	// DieWhen makes a call fail when it returns true, as when a program cannot
	// start in the middle of a run.
	DieWhen func() bool
}

// ErrSearchRunnerDead is the failure of a call when SearchState.DieWhen says so.
var ErrSearchRunnerDead = errors.New("the made-up search stopped answering")

// SearchRunner is an in-memory platform.CommandRunner that answers as mdutil
// and mdfind do. It fails on every call that would change the search.
type SearchRunner struct {
	mu    sync.Mutex
	state SearchState
	calls []string
}

var _ platform.CommandRunner = (*SearchRunner)(nil)

// NewSearchRunner returns a SearchRunner with the given state.
func NewSearchRunner(state SearchState) *SearchRunner {
	if state.Lists == nil {
		state.Lists = map[string][]string{}
	}
	return &SearchRunner{state: state}
}

// Change edits the state, as a person does in System Settings.
func (r *SearchRunner) Change(edit func(*SearchState)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	edit(&r.state)
}

// Lists returns a copy of all entries, to compare before and after.
func (r *SearchRunner) Lists() map[string][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := maps.Clone(r.state.Lists)
	for volume, entries := range out {
		out[volume] = slices.Clone(entries)
	}
	return out
}

// Calls returns every command that ran, in order.
func (r *SearchRunner) Calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// Run answers one call.
func (r *SearchRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, fmt.Errorf("made-up search: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state.DieWhen != nil && r.state.DieWhen() {
		return platform.ExecResult{}, ErrSearchRunnerDead
	}
	r.calls = append(r.calls, strings.Join(spec.Argv, " "))
	switch {
	case len(spec.Argv) == 3 && spec.Argv[0] == mdutilBin && spec.Argv[1] == "-P":
		return r.list(spec.Argv[2]), nil
	case len(spec.Argv) == 3 && spec.Argv[0] == mdutilBin && spec.Argv[1] == "-s":
		text := "\tIndexing enabled. \n"
		if r.state.Off[spec.Argv[2]] {
			text = "\tIndexing disabled.\n"
		}
		return platform.ExecResult{Stdout: spec.Argv[2] + ":\n" + text}, nil
	case len(spec.Argv) == 5 && spec.Argv[0] == mdfindBin && spec.Argv[1] == "-count" && spec.Argv[2] == "-onlyin":
		if r.state.NoAnswer {
			return platform.ExecResult{ExitCode: 1, Stderr: "Failed to create query"}, nil
		}
		return platform.ExecResult{Stdout: strconv.Itoa(r.state.Files[spec.Argv[3]]) + "\n"}, nil
	}
	return platform.ExecResult{}, fmt.Errorf("the made-up search does not allow %q", spec.Argv)
}

func (r *SearchRunner) list(volume string) platform.ExecResult {
	if r.state.NotRoot {
		return platform.ExecResult{ExitCode: 1, Stderr: "Must be root to run this command\n"}
	}
	if r.state.Garbled {
		return platform.ExecResult{Stdout: "Spotlight directory not found\n"}
	}
	var b strings.Builder
	b.WriteString(xml.Header + "<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("\t<key>ConfigurationVersion</key>\n\t<integer>7</integer>\n")
	key := r.state.ListKey
	if key == "" {
		key = "Exclusions"
	}
	b.WriteString("\t<key>" + key + "</key>\n\t<array>\n")
	for _, entry := range r.state.Lists[volume] {
		b.WriteString("\t\t<string>")
		_ = xml.EscapeText(&b, []byte(entry))
		b.WriteString("</string>\n")
	}
	b.WriteString("\t</array>\n\t<key>Options</key>\n\t<dict/>\n</dict>\n")
	if !r.state.CutOff {
		b.WriteString("</plist>\n")
	}
	return platform.ExecResult{Stdout: b.String()}
}
