// Command orca-seat-cli runs the few Orca CLI calls an agent seat needs,
// outside Claude Code's sandbox, and nothing else.
//
// The managed Claude settings exclude `orca-seat-cli *` from the sandbox.
// This command passes on only six subcommand pairs, each with its own flag
// allowlist (internal/orcaseat), and refuses everything else with exit 2
// before it looks for the Orca CLI. An accepted call replaces this process
// with the Orca CLI through execve: no shell, so every value reaches Orca
// literally. The Orca CLI comes from fixed install paths under the account's
// home folder from the password database; PATH, HOME and ORCA_CLI_COMMAND
// never choose it. See docs/runbooks/orca-seat-cli.md.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/orcaseat"
)

const prog = orcaseat.Name

// resolveFunc finds the Orca CLI to run.
type resolveFunc func() (string, error)

// execFunc replaces the process; it returns only on failure.
type execFunc func(path string, argv, env []string) error

func main() {
	code := run(os.Args, os.Environ(), os.Stderr, resolveOrca, syscall.Exec)
	os.Exit(int(code))
}

// resolveOrca finds the trusted Orca CLI for the current account.
func resolveOrca() (string, error) {
	uid := os.Getuid()
	home, err := orcaseat.AccountHome(uid)
	if err != nil {
		return "", fmt.Errorf("%w: %w", orcaseat.ErrNoTrustedCLI, err)
	}
	layout, err := orcaseat.LayoutFor(runtime.GOOS, home)
	if err != nil {
		return "", fmt.Errorf("%w: %w", orcaseat.ErrNoTrustedCLI, err)
	}
	path, err := orcaseat.Resolve(layout, uid)
	if err != nil {
		return "", fmt.Errorf("%w (looked for %v; each must resolve to a file owned by this account or root, "+
			"not group- or world-writable, directly inside %v)", err, layout.Candidates, layout.TrustedDirs)
	}
	return path, nil
}

// run validates argv, finds the Orca CLI and execs it with a cleaned
// environment. It returns only when the call is refused or exec fails.
func run(argv, environ []string, stderr io.Writer, resolve resolveFunc, exec execFunc) contract.ExitCode {
	var args []string
	if len(argv) > 1 {
		args = argv[1:]
	}
	if err := orcaseat.Validate(args); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %s\n%s: see docs/runbooks/orca-seat-cli.md (%s)\n",
			prog, orcaseat.OneLine(err.Error()), prog, orcaseat.Marker)
		return contract.ExitRefused
	}
	orca, err := resolve()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %s\n", prog, orcaseat.OneLine(err.Error()))
		if errors.Is(err, orcaseat.ErrNoTrustedCLI) {
			return contract.ExitPersonMustAct
		}
		return contract.ExitFailed
	}
	full := append([]string{orca}, args...)
	if err := exec(orca, full, orcaseat.CleanEnv(environ)); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: run %s: %s\n", prog, orcaseat.OneLine(orca), orcaseat.OneLine(err.Error()))
		return contract.ExitFailed
	}
	return contract.ExitDone // reached only with a test exec
}
