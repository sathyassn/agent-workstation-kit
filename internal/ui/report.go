package ui

import (
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Report is what the final report shows when a run ends.
type Report struct {
	RunID     contract.RunID
	Code      contract.ExitCode
	Receipts  []contract.Receipt
	Failures  []contract.Failure
	Handovers []contract.Handover
	// LogPath is where the run's full log is kept.
	LogPath string
}

// exitMeaning is what each exit code tells the person (SPC-001 "Exit codes").
func exitMeaning(c contract.ExitCode) string {
	switch c {
	case contract.ExitDone:
		return "done"
	case contract.ExitFailed:
		return "a step failed"
	case contract.ExitRefused:
		return "refused"
	case contract.ExitPersonMustAct:
		return "a person must act"
	case contract.ExitRecoveryBlocks:
		return "blocked by recovery"
	case contract.ExitNotStagedRoot:
		return "not the staged binary as root"
	case contract.ExitDriftFound:
		return "drift found"
	case contract.ExitCancelled:
		return "cancelled"
	default:
		return "unknown exit code"
	}
}

// RenderReport renders the final report: the result, what each unit did,
// failures with their next step, and the open hand-overs.
func RenderReport(t Theme, r Report, width int) string {
	result := fmt.Sprintf("exit %d, %s", r.Code, exitMeaning(r.Code))
	var head string
	switch r.Code {
	case contract.ExitDone:
		head = t.Good.Render(result)
	case contract.ExitPersonMustAct, contract.ExitCancelled, contract.ExitDriftFound:
		head = t.Warn.Render(result)
	default:
		head = t.Bad.Render(result)
	}
	title := t.Title.Render("Run "+string(r.RunID)) + "  " + head

	var units strings.Builder
	units.WriteString(t.Heading.Render("Units") + "\n")
	if len(r.Receipts) == 0 {
		units.WriteString("  " + t.Dim.Render("no unit ran") + "\n")
	}
	for _, rc := range r.Receipts {
		backups := 0
		for _, c := range rc.Changes {
			if c.Backup != "" {
				backups++
			}
		}
		addf(&units, "  %-9s %s  %s, %d %s\n", rc.Outcome, rc.Unit,
			countChanges(len(rc.Changes)), backups, plural(backups, "backup", "backups"))
	}

	var failures string
	if len(r.Failures) > 0 {
		var b strings.Builder
		b.WriteString(t.Heading.Render("Failures") + "\n")
		for _, f := range r.Failures {
			addf(&b, "  %s %s at %s: %s\n", t.Bad.Render("failed"), f.Unit, f.Step, f.Message)
			if f.Suggested != "" {
				addf(&b, "    %s %s\n", t.Label.Render("next:"), f.Suggested)
			}
			if f.Log != "" {
				addf(&b, "    %s %s\n", t.Label.Render("log:"), f.Log)
			}
			if f.Backup != nil {
				addf(&b, "    %s %s\n", t.Label.Render("backup:"), *f.Backup)
			}
		}
		failures = b.String()
	}

	var cards []string
	for _, h := range r.Handovers {
		if h.Status != contract.HandoverDone {
			cards = append(cards, RenderHandover(t, h, width))
		}
	}
	var handovers string
	if len(cards) > 0 {
		handovers = t.Heading.Render("Waiting for a person") + "\n" + strings.Join(cards, "")
	}

	var log string
	if r.LogPath != "" {
		log = t.Label.Render("Full log: ") + r.LogPath
	}
	return sections(title, units.String(), failures, handovers, log)
}
