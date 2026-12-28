package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ErrNotAvailable marks a command that this version names but does not offer.
var ErrNotAvailable = errors.New("not available in this version")

// newUnmanageCommand and newAdoptCommand keep the two names so that an old
// invocation gets a clear answer (TSK-025). Both wait for the same two
// things: a unit has to report its state as configuration, and unmanage must
// not ship without the way back.
func newUnmanageCommand() *cobra.Command {
	return newUnavailableCommand(contract.VerbUnmanage,
		"To undo what a unit changed, use its own revert command, for example `wskit agent-placement revert`.")
}

func newAdoptCommand() *cobra.Command {
	return newUnavailableCommand(contract.VerbAdopt,
		"To put a unit's settings back in place, run its apply command again.")
}

// newUnavailableCommand accepts any arguments and flags, so every form of the
// command gives the same answer. It has no preview, because there is nothing
// to preview.
func newUnavailableCommand(verb contract.Verb, instead string) *cobra.Command {
	return &cobra.Command{
		Use:                verb.String(),
		Short:              "Not available in this version",
		Long:               fmt.Sprintf("%s is not available in this version. It changes nothing and exits with status 2. %s", verb, instead),
		FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
		Args:               cobra.ArbitraryArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s is %w. %s", cmd.CommandPath(), ErrNotAvailable, instead)}
		}),
	}
}
