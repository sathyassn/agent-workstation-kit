package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// errStateFolder reports that the folder with the journals of an account cannot be
// found or made. All parts of the account share it.
var errStateFolder = errors.New("the state folder of wskit")

// openRunFirst puts four things around the preview and the apply of an account part.
// A preview says first that a run is open, because the list of changes after it
// would be wrong and no apply can start. An error about the folder that all parts
// share names the part that stopped. A full disk is named before all else. And an apply that somebody stopped, before it
// changed anything or with its files back, ends with the status for that.
func openRunFirst(unitCmd *cobra.Command, opts Options, f *sharedFlags, id contract.UnitID) {
	for _, cmd := range unitCmd.Commands() {
		apply := cmd.Name() == contract.VerbApply.String()
		if !apply && cmd.Name() != contract.VerbPlan.String() {
			continue
		}
		next := cmd.RunE
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if preview := !apply || !f.apply; preview && opts.effectiveUID() != 0 {
				if err := openRunOfAccount(cmd.Context(), opts, id); err != nil {
					return err
				}
			}
			s := opts.stopping
			if s != nil && apply && f.apply {
				ctx, end := s.begin(cmd.Context(), opts)
				defer end()
				cmd.SetContext(ctx)
			}
			err := next(cmd, args)
			switch {
			case errors.Is(err, syscall.ENOSPC):
				return diskFull(cmd.Context(), opts, id, err)
			case err != nil && s != nil && s.early():
				return NewError(ClassCancelled, fmt.Errorf("%s was not applied, and wskit changed nothing: %w", id, runtimes.ErrStopped))
			case errors.Is(err, errStateFolder):
				return NewError(ClassFailed, fmt.Errorf("%s was not changed: %w", id, err))
			case errors.Is(err, runtimes.ErrStopped) && !errors.Is(err, engine.ErrRestoreFailed) && !errors.Is(err, engine.ErrEmptinessUnknown):
				return NewError(ClassCancelled, err) // the files are as before
			}
			return err
		}
	}
}

// diskFull says first what a person has to know: the cause, and what became of the
// files. err stays at the end, and its class stays the exit status.
func diskFull(ctx context.Context, opts Options, id contract.UnitID, err error) error {
	class := ClassFailed
	var e *Error
	if errors.As(err, &e) {
		class = e.Class
	}
	state := "The files of the account are as before. Make room, and start again with the preview"
	if errors.Is(err, engine.ErrRestoreFailed) || runLeftOpen(context.WithoutCancel(ctx), opts, id) {
		state = fmt.Sprintf("wskit could not put everything back. Make room first, and then run `%s %s`", programName, putBackCommand.args)
	}
	return NewError(class, fmt.Errorf("%s. %s: %w", "The disk is full", state, err))
}

// runLeftOpen reports whether the part has a run that did not end. To this command
// its own run looks like one that still goes on, so an error counts as well.
func runLeftOpen(ctx context.Context, opts Options, id contract.UnitID) bool {
	sel := recoverySelection{opts: opts, part: id}
	journals, err := sel.journals()
	if err != nil {
		return true
	}
	inspector, err := sel.inspector()
	if err != nil {
		return true
	}
	for _, j := range journals {
		if _, found, err := engine.ReadInterruptedRun(ctx, j.dir, j.access(inspector)); found || err != nil {
			return true
		}
	}
	return false
}

// openRunOfAccount returns the error with the way on while a run of the part id, or
// of a part that can write the same files, is open. What else is wrong with the
// account is for the command itself to say.
func openRunOfAccount(ctx context.Context, opts Options, id contract.UnitID) error {
	err := interruptedFirst(ctx, opts, id, nil)
	if err == nil {
		home, pathErr := placementHome(opts)
		if pathErr != nil {
			return nil //nolint:nilerr // the command itself says what is wrong
		}
		_, hostLock, stateDir, pathErr := resolveAgentPlacementStatePaths(opts, home)
		if pathErr != nil {
			return nil //nolint:nilerr // the command itself says what is wrong
		}
		err = refuseOverInterrupted(ctx, opts, recoveryJournal{unit: id, hostLock: hostLock, stateDir: stateDir}, false)
		// The journal of another part cannot be read: the preview goes on and names that
		// part first. The apply and the undo stop at it (newUserEngine).
		if err != nil && !isOpenRun(err) {
			if opts.Stderr != nil {
				_, _ = io.WriteString(opts.Stderr, "Note: "+err.Error()+"\n")
			}
			return nil
		}
	}
	var e *Error
	if errors.As(err, &e) && e.Class == ClassRecovery {
		return err
	}
	return nil
}
