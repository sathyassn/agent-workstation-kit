// Command wskit is the Agent Workstation Kit CLI.
package main

import (
	"context"
	"io"
	"os"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

func main() {
	code := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	os.Exit(int(code))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) contract.ExitCode {
	return runWithOptions(ctx, args, cli.Options{
		Stdin:                 stdin,
		Stdout:                stdout,
		Stderr:                stderr,
		OpenRootEngine:        openDefaultRootEngine,
		ResolveRootRevertStep: cli.NewIndexingRootRevertResolver(openDefaultRootEngine, indexing.Options{}),
	})
}

func runWithOptions(ctx context.Context, args []string, opts cli.Options) contract.ExitCode {
	err := cli.Execute(ctx, args, opts)
	return cli.ExitCodeFor(err)
}
