package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing/searchprivacy"
)

const explainSchemaVersion = 1

func indexingPart() machinePart {
	return machinePart{
		id: contract.UnitIndexing, keys: []contract.ConfigKey{searchprivacy.KeyFolders},
		root: newIndexingPart(searchprivacy.Options{}, planner.Selectors{}),
	}
}

// newIndexingPart connects the unit that leaves project folders out of the
// search of macOS. sel names another machine only in tests.
func newIndexingPart(options searchprivacy.Options, sel planner.Selectors) RootPart {
	return RootPart{
		New: func() (engine.RootUnit, error) { return searchprivacy.New(options), nil },
		Inputs: func(ctx context.Context, config string) (contract.Inputs, error) {
			planned, err := planPart(ctx, config, contract.UnitIndexing, sel)
			if err != nil {
				return contract.Inputs{}, err
			}
			in, err := planned.admitted()
			if err != nil {
				return contract.Inputs{}, err
			}
			return withProjectFolders(ctx, searchprivacy.New(options), in, planned.options)
		},
		Notes:     indexingNotes,
		UndoNotes: indexingUndoNotes,
		// The preview shows how each folder is now, and the plan no longer fits when
		// that changes.
		Drift: engine.DriftReapply,
		Verify: func(ctx context.Context, u engine.RootUnit) (contract.Result, error) {
			return withIndexing(u, func(s *searchprivacy.Unit) (contract.Result, error) { return s.VerifyCurrent(ctx) })
		},
		Status: func(ctx context.Context, u engine.RootUnit) (contract.Status, string, error) {
			st, err := withIndexing(u, func(s *searchprivacy.Unit) (contract.Status, error) { return s.Status(ctx) })
			line := "indexing is not applied."
			if st.Applied {
				line = "indexing is applied."
			}
			return st, line, err
		},
		Remembered: func(u engine.RootUnit) (map[contract.ConfigKey]string, error) {
			return withIndexing(u, func(s *searchprivacy.Unit) (map[contract.ConfigKey]string, error) {
				folders, found, err := s.Remembered()
				if err != nil || !found {
					return nil, err //nolint:wrapcheck // withIndexing gives it the words for a person
				}
				return map[contract.ConfigKey]string{searchprivacy.KeyFolders: folders}, nil
			})
		},
	}
}

// withProjectFolders adds the folders of the option. Without the option they are
// those of the last apply, so nobody names them twice.
func withProjectFolders(ctx context.Context, u *searchprivacy.Unit, in contract.Inputs, options map[contract.ConfigKey]string) (contract.Inputs, error) {
	folders, given := options[searchprivacy.KeyFolders]
	if !given {
		var err error
		if folders, _, err = u.Remembered(); err != nil {
			return contract.Inputs{}, indexingError(err)
		}
	}
	in.Config[searchprivacy.KeyFolders] = folders
	// A wrong folder is a mistake in the option, and not of the plan.
	if _, err := u.Assess(ctx, in); err != nil {
		return contract.Inputs{}, indexingError(err)
	}
	return in, nil
}

func withIndexing[T any](u engine.RootUnit, do func(*searchprivacy.Unit) (T, error)) (T, error) {
	s, ok := u.(*searchprivacy.Unit)
	if !ok {
		var none T
		return none, fmt.Errorf("%T is not the indexing unit", u)
	}
	out, err := do(s)
	return out, indexingError(err)
}

// indexingError gives the errors of the unit their exit codes.
func indexingError(err error) error {
	switch {
	case errors.Is(err, searchprivacy.ErrInvalidConfig):
		return NewError(ClassUsage, err)
	case errors.Is(err, searchprivacy.ErrNeedsAdministrator):
		return NewError(ClassPersonMustAct, fmt.Errorf("this needs an administrator. Run: %s", rootCommand(contract.UnitIndexing, contract.VerbStatus)))
	default:
		return err
	}
}

// indexingNotes shows each folder and the step that the apply leaves to a
// person. The reason of a skipped unit is already in the plan.
func indexingNotes(ctx context.Context, u engine.RootUnit, in contract.Inputs, _ contract.Plan) ([]string, error) {
	a, err := withIndexing(u, func(s *searchprivacy.Unit) (searchprivacy.Assessment, error) { return s.Assess(ctx, in) })
	if err != nil || a.Skip != "" {
		return nil, err
	}
	notes := []string{"Project folders and the search of macOS:"}
	for _, f := range a.Folders {
		text := "is in the search"
		switch {
		case f.State == searchprivacy.StateLeftOut && f.By != f.Path:
			text = "is left out by the entry " + searchprivacy.Shown(f.By) + ", so there is nothing to add"
		case f.State == searchprivacy.StateLeftOut:
			text = "is in the list already"
		case f.State == searchprivacy.StateNotKnown:
			text = "is not known"
		}
		notes = append(notes, "  "+searchprivacy.Shown(f.Path)+" "+text)
	}
	notes = append(notes, a.Notes...)
	if add := a.ToAdd(); len(add) > 0 {
		notes = append(notes,
			"The kit cannot change this list. The apply records which folders were left out before, and ends with status 3 for this step of a person: "+
				searchprivacy.AddStep(add))
	} else {
		notes = append(notes, searchprivacy.OnlyListChecked+".")
	}
	return notes, nil
}

// indexingUndoNotes says what the undo does. The questions to the person are in
// the plan.
func indexingUndoNotes(ctx context.Context, u engine.RootUnit, _ contract.Plan) ([]string, error) {
	undo, err := withIndexing(u, func(s *searchprivacy.Unit) (searchprivacy.Undo, error) { return s.PreviewUndo(ctx) })
	if err != nil {
		return nil, err
	}
	const what = "The undo removes the record of the kit."
	if len(undo.Questions()) == 0 {
		return []string{what + " No folder of the record is in the list."}, nil
	}
	return []string{what + " The kit cannot change the list " + searchprivacy.SettingsPlace +
		", so after the undo a person decides about each of its folders:"}, nil
}

func newExplainCommand(flags *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   contract.VerbExplain.String() + " [subject]",
		Short: "Explain a unit or a configuration field",
		Args:  cobra.MaximumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				switch subject := strings.TrimSpace(args[0]); subject {
				case contract.UnitIndexing.String(), string(searchprivacy.KeyFolders):
					return explainIndexing(cmd, flags, subject)
				}
			}
			return NewError(ClassNotImplemented, fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented))
		}),
	}
}

func explainIndexing(cmd *cobra.Command, flags *sharedFlags, subject string) error {
	sources, err := registry.LoadEmbeddedSources()
	if err != nil {
		return NewError(ClassFailed, fmt.Errorf("load sources: %w", err))
	}
	exp := contract.Explain{
		SchemaVersion: explainSchemaVersion,
		Subject:       subject,
		What:          "Leaves the folders with projects out of the search of macOS (Spotlight). The kit names the folders, checks the list and keeps a record for the undo. A person adds and removes them in " + searchprivacy.SettingsPlace + ".",
		Why:           "Files of projects change so often that the search keeps using processor time and memory for them.",
		Options: []string{
			string(searchprivacy.KeyFolders) + `: a list with the full path of each folder. Later commands remember it.`,
		},
		Default:          json.RawMessage(`[]`),
		Risk:             "The search of macOS finds no file in these folders any more, also not in Finder. Search tools of the terminal and of editors work as before.",
		Undo:             "Run `" + rootCommand(contract.UnitIndexing, contract.VerbRevert) + "`. The kit removes its record and names the folders that a person removes from the list. A folder that you want to keep out of the search for another reason stays there.",
		ManualEquivalent: searchprivacy.SettingsPlace + ": click + and add the folder.",
		Sources:          registry.SourcesForUnit(sources, contract.UnitIndexing),
	}
	text := fmt.Sprintf("%s\nWhat: %s\nWhy: %s\nRisk: %s\nUndo: %s\nManual: %s\n",
		exp.Subject, exp.What, exp.Why, exp.Risk, exp.Undo, exp.ManualEquivalent)
	for _, o := range exp.Options {
		text += "  - " + o + "\n"
	}
	for _, s := range exp.Sources {
		text += "Source: " + s.URL + " (" + s.Purpose + ")\n"
	}
	if err := configRenderer(cmd, flags.json).WriteResult(exp, strings.TrimSuffix(text, "\n")); err != nil {
		return fmt.Errorf("write explain: %w", err)
	}
	return nil
}
