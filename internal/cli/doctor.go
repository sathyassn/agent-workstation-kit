package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
)

const (
	doctorSchemaVersion = 2 // 2: ok can be null; status, scope and host_audit added
	ruleDoctorReadOnly  = "doctor-is-read-only"
	statusLabelPass     = "PASS"
	statusLabelSkip     = "SKIP"
	statusLabelFail     = "FAIL"

	// The command runs one check in this version. Its help and its output name
	// that scope and the script that audits the whole host.
	doctorScope     = "crash reports in " + doctor.DefaultCrashDir + " (Linux only)"
	doctorHostAudit = "sudo /bin/bash /opt/agent-workstation-kit/scripts/validate-host.sh AGENT_ACCOUNT"
)

// errResultReported marks an error whose structured or plain output was
// already written by the command, so Execute returns its exit code without
// writing a duplicate error line or second JSON object.
var errResultReported = errors.New("command result already written")

func isAlreadyReported(err error) bool {
	return errors.Is(err, errNextReported) || errors.Is(err, errResultReported)
}

// doctorJSONResult is the JSON form of the result. OK is null when the check
// was skipped, because a skipped check says nothing about the machine.
type doctorJSONResult struct {
	SchemaVersion int               `json:"schema_version"`
	OK            *bool             `json:"ok"`
	Scope         string            `json:"scope"`
	HostAudit     string            `json:"host_audit"`
	Checks        []doctorJSONCheck `json:"checks"`
}

type doctorJSONCheck struct {
	Name   contract.CheckName      `json:"name"`
	Status doctor.CrashCheckStatus `json:"status"`
	OK     *bool                   `json:"ok"`
	Detail string                  `json:"detail"`
}

func newDoctorCommand(opts Options, f *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbDoctor.String(),
		Short: "Check for " + doctorScope,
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
	healthy := rep.Status == doctor.CrashStatusOK
	ok := &healthy
	label := statusLabelPass
	switch rep.Status {
	case doctor.CrashStatusSkipped:
		label = statusLabelSkip
		ok = nil
	case doctor.CrashStatusAlarm:
		label = statusLabelFail
	}
	plain := fmt.Sprintf("%s %s: %s\nThis command checks only %s. For the full host audit, a person runs: %s",
		label, doctor.CheckCrashReportsName, rep.Detail, doctorScope, doctorHostAudit)
	payload := doctorJSONResult{
		SchemaVersion: doctorSchemaVersion,
		OK:            ok,
		Scope:         doctorScope,
		HostAudit:     doctorHostAudit,
		Checks: []doctorJSONCheck{{
			Name: doctor.CheckCrashReportsName, Status: rep.Status, OK: ok, Detail: rep.Detail,
		}},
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
