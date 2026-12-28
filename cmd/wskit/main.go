// Command wskit is the Agent Workstation Kit CLI.
package main

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer/sysjob"
	"github.com/sathyassn/agent-workstation-kit/internal/units/vpn"
)

func main() {
	code := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	os.Exit(int(code))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) contract.ExitCode {
	if len(args) > 0 {
		switch args[0] {
		case sysjob.CheckCommand:
			return checkTimer(ctx, args[1:], stderr)
		case vpn.RefreshCommand:
			return refreshVPN(ctx, args[1:], stderr)
		}
	}
	return runWithOptions(ctx, args, hostOptions(stdin, stdout, stderr))
}

// hostOptions connects the CLI to this machine.
func hostOptions(stdin io.Reader, stdout, stderr io.Writer) cli.Options {
	parts := rootParts()
	layout, _ := hostRootLayout() // empty on a system without one
	return cli.Options{
		PublicDir:             layout.public,
		Stdin:                 stdin,
		Stdout:                stdout,
		Stderr:                stderr,
		OpenSafetyTimer:       parts.Timer,
		ReadSafetyTimer:       parts.TimerToRead,
		OpenRootRun:           parts.OpenRun,
		ResolveRootStep:       parts.ResolveStep,
		ResolveRootRevertStep: cli.BaselineRevertStep(parts.RevertResolver(nil)),
		MachineParts:          parts.Parts,
		StablePoint:           parts.StablePointHost(machineState, thisMachine, releaseFile()),
		StaleWait:             parts.StaleWait,
	}
}

// releaseFile is the file of the release behind the staged program. It is empty where
// nothing is staged.
func releaseFile() string {
	path, err := filepath.EvalSymlinks(cli.StagedExecutable())
	if err != nil {
		return ""
	}
	return path
}

func runWithOptions(ctx context.Context, args []string, opts cli.Options) contract.ExitCode {
	err := cli.Execute(ctx, args, opts)
	return cli.ExitCodeFor(err)
}
