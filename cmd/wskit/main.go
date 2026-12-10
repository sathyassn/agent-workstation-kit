// Command wskit is the Agent Workstation Kit CLI.
package main

import (
	"context"
	"io"
	"os"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func main() {
	code := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	os.Exit(int(code))
}

func defaultOptions(stdin io.Reader, stdout, stderr io.Writer) cli.Options {
	opts := cli.Options{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	}
	opts.ResolveRootStep = cli.DefaultRootStepResolver(opts)
	return opts
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) contract.ExitCode {
	return runWithOptions(ctx, args, defaultOptions(stdin, stdout, stderr))
}

func runWithOptions(ctx context.Context, args []string, opts cli.Options) contract.ExitCode {
	if opts.ResolveRootStep == nil {
		opts.ResolveRootStep = cli.DefaultRootStepResolver(opts)
	}
	err := cli.Execute(ctx, args, opts)
	return cli.ExitCodeFor(err)
}
