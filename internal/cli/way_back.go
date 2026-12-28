package cli

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

const (
	ruleNoStablePoint  = "no-stable-point"
	ruleAnotherMachine = "point-of-another-machine"

	accountsNotCovered = "The parts of the accounts are not covered. Each account sees its own parts with `" + programName + " doctor` and undoes them itself."
	// afterAnUndo is true also when nothing is on the list: the undo can be done already.
	afterAnUndo = "After an undo, a part that stays can wait for a check, and `sudo " + stagedExecutable + " doctor` names it with the command for the check."
)

// wayBackHelp is the part of the help of revert about the point stable.
const wayBackHelp = "revert --to stable lists the way back to the mark that `" + programName + " " + cmdRestorePoints + " " + cmdMarkStable + "` made, and changes nothing. " +
	"A person runs it as administrator, with the staged program. It names, in the right order, the undo commands of the parts for administrators " +
	"that were first applied after the mark. The person runs these steps, each with its own preview and approval. " +
	"A part that was applied again or taken out since the mark cannot go back to it, and the list says what to do instead and which options the part had at the mark. " +
	"After an undo, a part that stays can wait for a check, and the health check of the administrator names it. " +
	"The parts of the accounts are not covered. While something is on the list, the command ends with exit 3. It takes no --apply."

// wayBackDocument is the list of steps. Nothing on it is done.
type wayBackDocument struct {
	SchemaVersion   int             `json:"schema_version"`
	Changed         bool            `json:"changed"` // always false
	Point           engine.PointID  `json:"point"`
	MarkedAt        time.Time       `json:"marked_at"`
	Undo            []wayBackStep   `json:"undo"`
	CannotGoBack    []wayBackStayer `json:"cannot_go_back"`
	AfterAnUndo     string          `json:"after_an_undo"`    // always the same sentence
	AccountsCovered bool            `json:"accounts_covered"` // always false
}

type wayBackStep struct {
	Unit    contract.UnitID `json:"unit"`
	Command string          `json:"command"`
}

type wayBackStayer struct {
	Unit    contract.UnitID `json:"unit"`
	Reason  string          `json:"reason"`
	Instead string          `json:"instead"`
	// File are the lines for the file of --config with the options from the mark, and
	// FromPlan what followed at the mark from the purpose and the accounts in it.
	File     []string `json:"file"`
	FromPlan []string `json:"from_plan"`
}

// configFile stands for the file that the person writes.
const configFile = "FILE"

// newWayBackStayer names the way on for a part that has no way back. lead is what the
// person can do without an apply. options are those of the mark, or nil when the part
// takes none of its own.
func newWayBackStayer(id contract.UnitID, reason, lead string, options map[contract.ConfigKey]string) wayBackStayer {
	s := wayBackStayer{Unit: id, Reason: reason, File: []string{}, FromPlan: []string{}}
	if options == nil {
		s.Instead = lead + ", or apply it. The mark names no options of it: " + rootCommand(id, contract.VerbApply)
		return s
	}
	own, table := partKeys(), ""
	for _, key := range slices.Sorted(maps.Keys(options)) {
		value := strconv.Quote(redact.String(options[key]))
		if !slices.Contains(own, key) {
			s.FromPlan = append(s.FromPlan, string(key)+" = "+value)
			continue
		}
		// "ssh.port" is port in the table [ssh], and every value can be written as text.
		in, name, _ := strings.Cut(string(key), ".")
		if in != table {
			table = in
			s.File = append(s.File, "["+table+"]")
		}
		s.File = append(s.File, name+" = "+value)
	}
	// Without a file the part would take the options of its last apply.
	s.Instead = lead + ", or apply it with the options from the mark: " + rootCommand(id, contract.VerbApply, "--"+flagConfig, configFile)
	return s
}

func (s wayBackStayer) text() string {
	var b strings.Builder
	b.WriteString("  " + s.Unit.String() + ": " + s.Reason + "\n    " + s.Instead + "\n")
	for _, block := range []struct {
		before string
		lines  []string
	}{
		{"These options go into " + configFile + ", next to the purpose and the accounts:", s.File},
		{"At the mark this followed from the purpose and the accounts in " + configFile + ":", s.FromPlan},
	} {
		if len(block.lines) > 0 {
			b.WriteString("    " + block.before + "\n      " + strings.Join(block.lines, "\n      ") + "\n")
		}
	}
	return b.String()
}

func wayBackCommand() string {
	return strings.Join([]string{"sudo " + stagedExecutable, contract.VerbRevert.String(), "--" + flagTo, string(engine.PointStable)}, " ")
}

// listWayBack answers revert --to stable. It only reads.
func listWayBack(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	ctx, host := cmd.Context(), opts.StablePoint
	for _, name := range []string{flagApply, flagApprovePlan, flagJournal, flagDrift} {
		if cmd.Flags().Changed(name) {
			return NewError(ClassUsage, fmt.Errorf("%w: --%s %s takes no --%s, because it only lists the way back. Nothing was changed",
				ErrUsage, flagTo, engine.PointStable, name))
		}
	}
	switch {
	case opts.effectiveUID() != 0:
		return NewError(ClassPersonMustAct, fmt.Errorf("this needs an administrator, and nothing was changed. The command that lists the way back is: %s", wayBackCommand()))
	case host == nil:
		return NewError(ClassNotImplemented, fmt.Errorf("--%s %s on this system: %w", flagTo, engine.PointStable, ErrNotImplemented))
	}
	// Where no administrator part has run yet, there is nothing to open or to lock.
	eng, err := host.OpenToRead(ctx)
	if err == nil && eng != nil {
		eng, err = host.Open(ctx)
	}
	if err != nil {
		return err
	}
	noMark := NewRefusal(ruleNoStablePoint, fmt.Errorf("nothing was changed. This machine has no mark %s, so there is no way back to list. A person makes the mark with: %s",
		engine.PointStable, markStableCommand("")))
	if eng == nil {
		return noMark
	}
	way, err := eng.WayBack(ctx, engine.PointStable, host.Ready)
	switch {
	case errors.Is(err, engine.ErrPointNotFound):
		return noMark
	case errors.Is(err, engine.ErrCorruptRecord):
		return NewError(ClassFailed, fmt.Errorf("nothing was changed. The mark or the journal cannot be read, so there is no way back to list: %w", err))
	case err != nil:
		return underLockError(err)
	}
	here, err := host.Machine(ctx)
	switch {
	case err != nil:
		return NewError(ClassFailed, fmt.Errorf("nothing was changed. Whether the mark %s belongs to this machine is not known, so there is no way back to list: %w", way.Point.ID, err))
	case way.Point.Machine == "":
		return NewRefusal(ruleAnotherMachine, fmt.Errorf("nothing was changed. The mark %s does not say on which machine it was made, so there is no way back to list", way.Point.ID))
	case way.Point.Machine != here:
		return NewRefusal(ruleAnotherMachine, fmt.Errorf("nothing was changed. The mark %s was made on another machine, so there is no way back to list", way.Point.ID))
	}
	doc := wayBackOf(way)
	if err := configRenderer(cmd, f.json).WriteResult(doc, doc.text()); err != nil {
		return fmt.Errorf("write the way back: %w", err)
	}
	if len(doc.Undo)+len(doc.CannotGoBack) > 0 {
		return NewError(ClassPersonMustAct, errResultReported)
	}
	return nil
}

func wayBackOf(way engine.WayBack) wayBackDocument {
	doc := wayBackDocument{
		SchemaVersion: rootReportSchemaVersion, Point: way.Point.ID, MarkedAt: way.Point.Time.UTC(),
		Undo: []wayBackStep{}, CannotGoBack: []wayBackStayer{}, AfterAnUndo: afterAnUndo,
	}
	for _, id := range way.Undo {
		doc.Undo = append(doc.Undo, wayBackStep{Unit: id, Command: rootCommand(id, contract.VerbRevert)})
	}
	options := map[contract.UnitID]map[contract.ConfigKey]string{}
	for _, u := range way.Point.Units {
		options[u.Unit] = u.Options
	}
	for _, id := range way.Again {
		doc.CannotGoBack = append(doc.CannotGoBack, newWayBackStayer(id,
			"It was applied again after the mark, and its undo leads to the time before its first apply.", "Keep it as it is", options[id]))
	}
	for _, id := range way.Gone {
		doc.CannotGoBack = append(doc.CannotGoBack, newWayBackStayer(id,
			"It was taken out after the mark, and an undo brings no part in.", "Leave it out", options[id]))
	}
	return doc
}

func (d wayBackDocument) text() string {
	mark := string(d.Point) + ", marked as " + string(engine.PointStable) + " on " + d.MarkedAt.Format(time.RFC3339)
	if len(d.Undo)+len(d.CannotGoBack) == 0 {
		return "Nothing was changed, and there is no step to run. Since " + mark + ", no part for administrators was applied or taken out.\n" + d.AfterAnUndo + "\n" + accountsNotCovered + "\n"
	}
	var b strings.Builder
	b.WriteString("Nothing was changed. This is the way back to " + mark + ", and a person runs these steps.\n")
	if len(d.Undo) > 0 {
		b.WriteString("Undo these parts in this order. Each command first shows a preview, and the preview names the command that does it:\n")
		for i, s := range d.Undo {
			b.WriteString("  " + strconv.Itoa(i+1) + ". " + s.Command + "\n")
		}
	}
	if len(d.CannotGoBack) > 0 {
		b.WriteString("These parts cannot go back to the point:\n")
		for _, s := range d.CannotGoBack {
			b.WriteString(s.text())
		}
	}
	b.WriteString(d.AfterAnUndo + "\n" + accountsNotCovered + "\n")
	return b.String()
}
