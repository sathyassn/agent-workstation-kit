package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
)

const (
	doctorSchemaVersion = 1
	ruleDoctorReadOnly  = "doctor-is-read-only"
	statusLabelPass     = "PASS"
	statusLabelSkip     = "SKIP"
	statusLabelFail     = "FAIL"
)

// errResultReported marks an error whose structured or plain output was
// already written by the command, so Execute returns its exit code without
// writing a duplicate error line or second JSON object.
var errResultReported = errors.New("command result already written")

func isAlreadyReported(err error) bool {
	return errors.Is(err, errNextReported) || errors.Is(err, errResultReported)
}

type doctorJSONResult struct {
	SchemaVersion int                    `json:"schema_version"`
	OK            bool                   `json:"ok"`
	Checks        []contract.CheckResult `json:"checks"`
}

func newDoctorCommand(opts Options, f *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbDoctor.String(),
		Short: "Check the machine's health",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			return runDoctorCheck(cmd, opts, f)
		}),
	}
}

func runDoctorCheck(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	if f.apply {
		return NewRefusal(ruleDoctorReadOnly, errors.New("doctor does not accept --apply"))
	}
	rep, err := doctor.CheckCrashReports(cmd.Context(), opts.CrashCheck)
	if err != nil {
		return fmt.Errorf("run doctor crash check: %w", err)
	}
	check := rep.ToCheckResult()
	label := statusLabelPass
	switch rep.Status {
	case doctor.CrashStatusSkipped:
		label = statusLabelSkip
	case doctor.CrashStatusAlarm:
		label = statusLabelFail
	}
	plain := fmt.Sprintf("%s %s: %s", label, check.Name, check.Detail)
	payload := doctorJSONResult{
		SchemaVersion: doctorSchemaVersion,
		OK:            check.OK,
		Checks:        []contract.CheckResult{check},
	}
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(payload, plain); err != nil {
		return fmt.Errorf("write doctor result: %w", err)
	}
	if rep.Status == doctor.CrashStatusAlarm {
		return NewError(ClassFailed, errResultReported)
	}
	return nil
}
