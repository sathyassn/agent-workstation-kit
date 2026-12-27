package cli

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
)

const (
	ruleDoctorReadOnly = "doctor-is-read-only"
	statusLabelPass    = "PASS"
	statusLabelSkip    = "SKIP"
	statusLabelFail    = "FAIL"

	doctorShort     = "Check every part of the kit and this machine (changes nothing)"
	doctorHostAudit = "sudo /bin/bash /opt/agent-workstation-kit/scripts/validate-host.sh AGENT_ACCOUNT"
)

// errResultReported marks an error whose structured or plain output was
// already written by the command, so Execute returns its exit code without
// writing a duplicate error line or second JSON object.
var errResultReported = errors.New("command result already written")

func isAlreadyReported(err error) bool {
	var job *jobExitError
	return errors.Is(err, errNextReported) || errors.Is(err, errResultReported) || errors.As(err, &job)
}

// doctorDocument is the JSON form of the health check. HostAudit is the command
// for what the check does not cover.
type doctorDocument struct {
	doctor.Health
	HostAudit string `json:"host_audit"`
}

func newDoctorCommand(opts Options, f *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbDoctor.String(),
		Short: doctorShort,
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			return runDoctorCheck(cmd, opts, f)
		}),
	}
}

// wireDoctorVerb gives `wskit doctor VERB` its action. The other verbs keep
// theirs.
func wireDoctorVerb(cmd *cobra.Command, v contract.Verb, opts Options, f *sharedFlags) {
	switch v {
	case contract.VerbVerify:
		cmd.Short, cmd.Args = doctorShort, cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error { return runDoctorCheck(cmd, opts, f) })
	case contract.VerbApply, contract.VerbRevert:
		cmd.RunE = runE(func(*cobra.Command, []string) error {
			return NewRefusal(ruleDoctorReadOnly, errors.New("doctor changes nothing, so there is nothing to apply or to undo. Run: wskit doctor"))
		})
	}
}

// readHealth asks every check and every part, and changes nothing.
func readHealth(ctx context.Context, opts Options) (doctor.Health, error) {
	goos := opts.CrashCheck.OS
	if goos == "" {
		goos = runtime.GOOS
	}
	checks := []doctor.Check{doctor.SystemSupportCheck(opts.SystemSupport), doctor.CrashReportsCheck(opts.CrashCheck)}
	if opts.ReadSafetyTimer != nil && opts.effectiveUID() == 0 {
		checks = append(checks, safetyTimerCheck(opts.ReadSafetyTimer))
	}
	h, err := doctor.ReadHealth(ctx, checks, doctorParts(opts, goos), doctor.HealthOptions{
		Command: func(id contract.UnitID, v contract.Verb) string { return healthCommand(goos, id, v) },
		// The staged program checks the parts of an administrator.
		Administrator: "sudo " + stagedExecutable + " " + contract.VerbDoctor.String(),
		OtherAccount:  programName + " " + contract.VerbDoctor.String(),
	})
	if err != nil {
		return h, fmt.Errorf("run the health check: %w", err)
	}
	return h, nil
}

func runDoctorCheck(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	if f.apply {
		return NewRefusal(ruleDoctorReadOnly, errors.New("doctor does not accept --apply"))
	}
	h, err := readHealth(cmd.Context(), opts)
	if err != nil {
		return err
	}
	text := h.Text() + "\nThis checks the parts of the kit. For an audit of the whole machine, a person runs: " + doctorHostAudit
	if err := configRenderer(cmd, f.json).WriteResult(doctorDocument{Health: h, HostAudit: doctorHostAudit}, text); err != nil {
		return fmt.Errorf("write doctor result: %w", err)
	}
	switch h.Outcome {
	case doctor.HealthOK:
		return nil
	case doctor.HealthPersonNeeded:
		return NewError(ClassPersonMustAct, errResultReported)
	case doctor.HealthDrifted:
		return NewError(ClassDrift, errResultReported)
	default:
		return NewError(ClassFailed, errResultReported)
	}
}
