package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer/sysjob"
)

// timerOptions gives the safety timer the folder, the job, the connections and the
// processes of this machine.
func timerOptions(context.Context) (safetytimer.Options, error) {
	l, err := administratorLayout()
	if err == nil {
		err = l.prepare()
	}
	if err != nil {
		return safetytimer.Options{}, err
	}
	return l.timerOptions()
}

// timerOptionsToRead is timerOptions for a command that changes nothing. It returns
// nil while the timer has no folder: then it has never guarded a change here.
func timerOptionsToRead(context.Context) (*safetytimer.Options, error) {
	l, err := administratorLayout()
	if err != nil {
		return nil, err
	}
	return l.timerOptionsToRead()
}

func (l rootLayout) timerOptionsToRead() (*safetytimer.Options, error) {
	if _, err := os.Lstat(l.timer); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err := l.each(checkFolder); err != nil {
		return nil, err
	}
	o, err := l.timerOptions()
	return &o, err
}

func (l rootLayout) timerOptions() (safetytimer.Options, error) {
	program, err := os.Executable()
	if err != nil {
		return safetytimer.Options{}, fmt.Errorf("find this program: %w", err)
	}
	job, connections, processes, err := timerAdapters(sysjob.Options{
		Dir: l.timer, Program: program, Installed: cli.StagedExecutable(),
	})
	if err != nil {
		return safetytimer.Options{}, err
	}
	return safetytimer.Options{
		Dir: l.timer, Job: job, Sessions: safetytimer.NewSessions(connections), Processes: processes,
	}, nil
}

// checkTimer is one call of the job of the system. The job runs a copy of wskit
// from the folder of the timer, after the system has compared it with its checksum
// (ADR 0005 section 6). So this comes before the rule that an administrator runs
// only the installed wskit. It can take a change back that nobody confirmed, and
// nothing else.
func checkTimer(ctx context.Context, args []string, stderr io.Writer) contract.ExitCode {
	say := func(text string) { _, _ = io.WriteString(stderr, "wskit safety timer: "+text+"\n") }
	if len(args) != 2 || args[0] != sysjob.FlagRun {
		say("only the job of the system calls this, with " + sysjob.FlagRun + " and a run")
		return contract.ExitRefused
	}
	if os.Geteuid() == 0 {
		self, err := os.Executable()
		if err == nil {
			err = platform.CheckTrustedBinary(self)
		}
		if err != nil {
			say(err.Error())
			return contract.ExitNotStagedRoot
		}
	}
	// A check that hangs holds its locks, so it ends here and the next one tries again.
	// systemd has the same limit, and launchd has none.
	stop := time.AfterFunc(checkLimit, func() {
		say("this check did not end in " + checkLimit.String() + ", so it stops")
		os.Exit(int(contract.ExitFailed))
	})
	defer stop.Stop()
	return checkRun(ctx, rootParts().Timer, contract.RunID(args[1]), say)
}

// checkLimit is longer than one attempt to take a change back can need.
const checkLimit = 20 * time.Minute

func checkRun(
	ctx context.Context, open func(context.Context) (*safetytimer.Timer, error), run contract.RunID, say func(string),
) contract.ExitCode {
	t, err := open(ctx)
	if errors.Is(err, engine.ErrRootApprovalRequired) {
		say("this needs an administrator")
		return contract.ExitPersonMustAct
	}
	var r *safetytimer.Result
	if err == nil {
		r, err = t.CheckByJob(ctx, run)
	}
	if r != nil {
		say(cli.TimerResult(*r))
	}
	if err != nil {
		say(err.Error())
		return contract.ExitFailed
	}
	return contract.ExitDone
}
