// Package darwintest checks in a test what launchd would get.
package darwintest

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// jobLine is a line that the kit reads in the answer of launchctl print. That answer also
// has the arguments, line by line, so none of them may look like it.
var jobLine = regexp.MustCompile(`(?m)^\s*(state|pid|last exit code) = `)

// numberInFile is a sign that a file for launchd has as a number, such as &#xA;.
var numberInFile = regexp.MustCompile(`&#[0-9A-Za-z]+;`)

// WithJobFiles returns run for a made-up containment. For each command it first builds the
// real file for launchd, and reads it as launchd does. nil answers all with success.
func WithJobFiles(t testing.TB, run platformtest.RunFunc) platformtest.RunFunc {
	t.Helper()
	return func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		CheckJobFile(t, spec)
		if run == nil {
			return contract.CommandResult{}, nil
		}
		return run(ctx, spec)
	}
}

// CheckJobFile reports a command that launchd would not get whole.
func CheckJobFile(t testing.TB, spec platform.LaunchSpec) {
	t.Helper()
	file, err := darwin.RenderPlist(spec.Name, spec.Argv, spec.Env, spec.Dir, "/made/up/out", "/made/up/err")
	if err != nil {
		t.Errorf("no file for launchd with %q: %v", spec.Argv, err)
		return
	}
	if number := numberInFile.Find(file); number != nil {
		t.Errorf("a sign is written as %s, and launchd cuts a text at a line break in that form: %q", number, spec.Argv)
	}
	if got := platformtest.LaunchdReads(file, "ProgramArguments"); !slices.Equal(got, spec.Argv) {
		t.Errorf("launchd reads the arguments %q, want %q", got, spec.Argv)
	}
	values := make([]string, 0, len(spec.Env))
	for _, entry := range spec.Env {
		_, value, _ := strings.Cut(entry, "=")
		values = append(values, value)
	}
	if got := platformtest.LaunchdReads(file, "EnvironmentVariables"); !slices.Equal(got, values) {
		t.Errorf("launchd reads the variables %q, want %q", got, values)
	}
	if line := jobLine.FindString(strings.Join(spec.Argv, "\n")); line != "" {
		t.Errorf("the kit would take %q in %q for the state of the job", line, spec.Argv)
	}
}
