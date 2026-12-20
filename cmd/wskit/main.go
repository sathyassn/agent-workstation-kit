// Command wskit is the Agent Workstation Kit CLI.
package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(int(code))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) contract.ExitCode {
	err := cli.Execute(ctx, args, cli.Options{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
	return cli.ExitCodeFor(err)
}
