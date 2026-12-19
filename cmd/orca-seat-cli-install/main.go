// Command orca-seat-cli-install is the install unit for orca-seat-cli: plan,
// apply, verify and revert one copy at ~/.local/bin/orca-seat-cli.
//
// The wrapper runs outside Claude Code's sandbox, so the file that runs must
// be one a sandboxed session cannot edit. This unit installs a copy (mode
// 755, owned by the account), never a link into a checkout, and checks that
// it still matches the orca-seat-cli build next to this command (or the one
// --source names).
//
//	orca-seat-cli-install plan     what apply would change (read-only)
//	orca-seat-cli-install apply    install or refresh the copy
//	orca-seat-cli-install verify   PASS or FAIL; exit 0 when current
//	orca-seat-cli-install revert   remove the copy if this unit manages it
//
// The unit replaces or removes only a file it manages: one identical to the
// source build, or one that carries the managed marker. Any other file at the
// destination is foreign and left alone. Every outcome is one line,
// STATUS<TAB>message (PASS, FAIL or INFO), exit 0 on success and 1 otherwise;
// control characters in the message are escaped. Linux and macOS.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/orcaseat"
)

const (
	prog  = orcaseat.Name + "-install"
	usage = "usage: " + prog + " plan|apply|verify|revert [--source PATH]"
)

var errUsage = errors.New("usage")

// env is what the command reads from the process, so tests can replace it.
type env struct {
	goos       string
	uid        int
	home       func(uid int) (string, error)
	executable func() (string, error)
}

func main() {
	e := env{goos: runtime.GOOS, uid: os.Getuid(), home: orcaseat.AccountHome, executable: os.Executable}
	os.Exit(int(run(os.Args[1:], e, os.Stdout, os.Stderr)))
}

type action func(u orcaseat.Unit) (orcaseat.Record, error)

func actions() map[string]action {
	return map[string]action{
		"plan":   orcaseat.Unit.Plan,
		"apply":  orcaseat.Unit.Apply,
		"verify": func(u orcaseat.Unit) (orcaseat.Record, error) { return u.Verify(prog) },
		"revert": orcaseat.Unit.Revert,
	}
}

// parse returns the action name and the --source value, if any.
func parse(args []string) (string, string, error) {
	switch {
	case len(args) == 1:
		return args[0], "", nil
	case len(args) == 3 && args[1] == "--source" && args[2] != "":
		return args[0], args[2], nil
	default:
		return "", "", errUsage
	}
}

func run(args []string, e env, stdout, stderr io.Writer) contract.ExitCode {
	name, source, err := parse(args)
	act, ok := actions()[name]
	if err != nil || !ok {
		_, _ = fmt.Fprintln(stderr, usage)
		return contract.ExitRefused
	}
	record := execute(name, act, source, e)
	_, _ = fmt.Fprintln(stdout, record.Line())
	if !record.OK() {
		return contract.ExitFailed
	}
	return contract.ExitDone
}

// execute runs one action and turns every error into one FAIL record, never
// a stack trace.
func execute(name string, act action, source string, e env) orcaseat.Record {
	if e.goos != "linux" && e.goos != "darwin" {
		return orcaseat.Record{Status: orcaseat.StatusFail, Message: orcaseat.Name + " supports Linux and macOS only"}
	}
	unit, err := newUnit(source, e)
	if err == nil {
		var record orcaseat.Record
		record, err = act(unit)
		if err == nil {
			return record
		}
	}
	return orcaseat.Record{Status: orcaseat.StatusFail, Message: name + ": " + err.Error()}
}

func newUnit(source string, e env) (orcaseat.Unit, error) {
	if source == "" {
		self, err := e.executable()
		if err != nil {
			return orcaseat.Unit{}, fmt.Errorf("find this command: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
		source = filepath.Join(filepath.Dir(self), orcaseat.Name)
	}
	data, err := os.ReadFile(source) //nolint:gosec // the source build is the operator's choice
	if err != nil {
		return orcaseat.Unit{}, fmt.Errorf("read source build: %w", err)
	}
	home, err := e.home(e.uid)
	if err != nil {
		return orcaseat.Unit{}, fmt.Errorf("find the account's home folder: %w", err)
	}
	unit := orcaseat.Unit{Dest: orcaseat.Destination(home), Source: data, SourceName: source, UID: e.uid}
	if err := unit.CheckSource(); err != nil {
		return orcaseat.Unit{}, fmt.Errorf("check source build: %w", err)
	}
	return unit, nil
}
