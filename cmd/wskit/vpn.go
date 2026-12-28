package main

import (
	"context"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/vpn"
)

// refreshVPN is what the job of the part vpn calls. It writes no address.
func refreshVPN(ctx context.Context, args []string, stderr io.Writer) contract.ExitCode {
	say := func(text string) { _, _ = io.WriteString(stderr, "wskit vpn: "+text+"\n") }
	if len(args) > 0 || runtime.GOOS != platform.Linux {
		say("only the job of the system calls this, on Ubuntu and without arguments")
		return contract.ExitRefused
	}
	if os.Geteuid() != 0 {
		say("this needs an administrator")
		return contract.ExitPersonMustAct
	}
	if err := (vpn.Job{}).Refresh(ctx); err != nil {
		say(strings.ReplaceAll(err.Error(), "\n", "; "))
		return contract.ExitFailed
	}
	return contract.ExitDone
}
